package mediaproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type gdMPResolver struct {
	calls   atomic.Int32
	resolve func(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error)
}

func (r *gdMPResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.calls.Add(1)
	return r.resolve(ctx, req)
}

func (r *gdMPResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (r *gdMPResolver) PrewarmDirectLink(_ context.Context, _ domain.CloudLinkRequest) error {
	return nil
}

// TestAuditRegression_GD15_InvalidateByStorage 回归覆盖 GD-15：
// LinkCache.InvalidateByStorage("gdrive") 原子驱逐全部 gdrive 缓存，且不影响其他云盘缓存。
func TestAuditRegression_GD15_InvalidateByStorage(t *testing.T) {
	ctx := context.Background()
	res := &gdMPResolver{
		resolve: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:         "https://example.invalid/" + req.StorageSlug + "/" + req.RemoteFileID,
				ProxyStream: req.StorageSlug == "gdrive",
				Headers:     map[string]string{"Authorization": "Bearer tok-" + req.RemoteFileID},
				ExpiresAt:   time.Now().Add(30 * time.Minute),
			}, nil
		},
	}
	lc := NewLinkCache(res, IPBucketServerEgress, nil, 60*time.Second, 30*time.Minute, nil)
	if _, _, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{StorageSlug: "gdrive", RemoteFileID: "g-1"}, "egress"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "p-1"}, "egress"); err != nil {
		t.Fatal(err)
	}
	if removed := lc.InvalidateByStorage("gdrive"); removed != 1 {
		t.Fatalf("GD-15: expected 1 gdrive link removed, got %d", removed)
	}
	// gdrive 再次解析必须回源（calls 从 2 增至 3），u115 仍命中缓存（calls 保持 3）
	if _, fromCache, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{StorageSlug: "gdrive", RemoteFileID: "g-1"}, "egress"); err != nil || fromCache {
		t.Fatalf("GD-15: gdrive link should miss cache after InvalidateByStorage, fromCache=%v err=%v", fromCache, err)
	}
	if _, fromCache, err := lc.GetOrResolve(ctx, domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "p-1"}, "egress"); err != nil || !fromCache {
		t.Fatalf("GD-15: u115 link must remain cached, fromCache=%v err=%v", fromCache, err)
	}
}

// TestAuditRegression_GD17_ServeProxyStreamPassesFailedAuth 回归覆盖 GD-17：
// serveProxyStream 首包遇 403 时优先调用 StreamAuthRetryHookEx 并传入触发失败的 Authorization 头。
func TestAuditRegression_GD17_ServeProxyStreamPassesFailedAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-sa-2" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("OK-STREAM"))
	}))
	defer srv.Close()

	res := &gdMPResolver{
		resolve: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			tok := "Bearer tok-sa-1"
			if req.ForceRefresh {
				tok = "Bearer tok-sa-2"
			}
			return &domain.CloudDirectLink{
				URL:         srv.URL + "/media",
				ProxyStream: true,
				Headers:     map[string]string{"Authorization": tok},
				ExpiresAt:   time.Now().Add(30 * time.Minute),
			}, nil
		},
	}
	var gotFailedAuth string
	p, err := NewProxy(Config{
		Enabled:       true,
		ListenAddr:    "127.0.0.1:0",
		ServerType:    "emby",
		UpstreamURL:   "http://127.0.0.1:8096",
		SigningSecret: "test-secret",
		CloudResolver: res,
		StreamAuthRetryHookEx: func(_ context.Context, slug string, statusCode int, failedAuth string) bool {
			if slug == "gdrive" && statusCode == http.StatusForbidden {
				gotFailedAuth = failedAuth
				return true
			}
			return false
		},
	})
	if err != nil {
		t.Fatalf("NewProxy failed: %v", err)
	}
	defer p.Close()

	req := httptest.NewRequest(http.MethodGet, "/Videos/1/stream", nil)
	rec := httptest.NewRecorder()
	initLink := &domain.CloudDirectLink{
		URL:         srv.URL + "/media",
		ProxyStream: true,
		Headers:     map[string]string{"Authorization": "Bearer tok-sa-1"},
	}
	p.serveProxyStream(rec, req, "1", "gdrive", initLink, domain.CloudLinkRequest{StorageSlug: "gdrive", RemoteFileID: "f-1"}, "egress", false, time.Now())
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "OK-STREAM" {
		t.Fatalf("GD-17: expected 206 OK-STREAM after Ex retry, got %d %q", rec.Code, rec.Body.String())
	}
	if gotFailedAuth != "Bearer tok-sa-1" {
		t.Fatalf("GD-17: expected failedAuth='Bearer tok-sa-1', got %q", gotFailedAuth)
	}
}
