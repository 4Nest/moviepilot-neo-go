package strm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type stubProxyStreamResolver struct {
	fn func(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error)
}

func (s *stubProxyStreamResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	return s.fn(ctx, req)
}

func (s *stubProxyStreamResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := s.fn(ctx, req)
	return err
}

func (s *stubProxyStreamResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func TestRedirectHandler_ProxyStream_RangeHeadAuthRetryAndZeroTokenLeak(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 4096) // 64 KiB
	var (
		authEpoch       atomic.Int32
		upstreamAuthReq atomic.Int32
		canceledCh      = make(chan struct{}, 1)
	)
	authEpoch.Store(1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth := r.Header.Get("Authorization")
		if r.URL.Path == "/slow-cancel" {
			w.Header().Set("Content-Type", "video/x-matroska")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("chunk-0"))
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				select {
				case canceledCh <- struct{}{}:
				default:
				}
			case <-time.After(3 * time.Second):
			}
			return
		}
		if r.URL.Path == "/auth-retry" {
			n := upstreamAuthReq.Add(1)
			if gotAuth == "Bearer expired-token-secret" && n == 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="gdrive", error="invalid_token"`)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
				return
			}
			if gotAuth != "Bearer fresh-token-secret" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		} else if gotAuth != "Bearer gdrive-secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		// 故意塞入敏感响应头验证代理层过滤
		w.Header().Set("Set-Cookie", "GDRIVE_SID=secret")
		w.Header().Set("WWW-Authenticate", "Bearer secret")
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")

		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(payload)
			}
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil || start < 0 || start >= len(payload) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(payload)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= len(payload) {
			end = len(payload) - 1
		}
		sub := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(sub)))
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_, _ = w.Write(sub)
		}
	}))
	defer upstream.Close()

	store := NewMemoryStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StrmPath:     "/strm/gdrive/Movies/Disney+ & Fast/Film.strm",
		MediaRelPath: "Movies/Disney+ & Fast/Film.mkv",
		StorageSlug:  "gdrive",
		RemoteFileID: "gd-fid-100",
		CloudPath:    "/Movies/Disney+ & Fast/Film.mkv",
		FileSize:     int64(len(payload)),
	})

	var lastResolved domain.CloudLinkRequest
	var retryHookCalls atomic.Int32
	h := NewRedirectHandler(&stubProxyStreamResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			lastResolved = req
			switch req.RemoteFileID {
			case "gd-fid-retry":
				tok := "expired-token-secret"
				if authEpoch.Load() >= 2 {
					tok = "fresh-token-secret"
				}
				return &domain.CloudDirectLink{
					URL:         upstream.URL + "/auth-retry",
					ProxyStream: true,
					MimeType:    "video/x-matroska",
					Headers:     map[string]string{"Authorization": "Bearer " + tok},
				}, nil
			case "gd-fid-cancel":
				return &domain.CloudDirectLink{
					URL:         upstream.URL + "/slow-cancel",
					ProxyStream: true,
					Headers:     map[string]string{"Authorization": "Bearer gdrive-secret-token"},
				}, nil
			default:
				return &domain.CloudDirectLink{
					URL:         upstream.URL + "/media",
					ProxyStream: true,
					MimeType:    "video/x-matroska",
					Headers:     map[string]string{"Authorization": "Bearer gdrive-secret-token"},
				}, nil
			}
		},
	}, store, nil, "")
	h.StreamHTTPClientProvider = func(_ context.Context, slug string) (*http.Client, error) {
		if slug != "gdrive" {
			return nil, fmt.Errorf("unexpected slug %s", slug)
		}
		return upstream.Client(), nil
	}
	h.StreamAuthRetryHook = func(_ context.Context, slug string, status int) bool {
		if slug == "gdrive" && status == http.StatusUnauthorized {
			retryHookCalls.Add(1)
			authEpoch.Store(2)
			return true
		}
		return false
	}

	// 1. 206 Partial Content + 别名 googldrive 归一化 + 零 Token / 敏感头泄露
	req206 := httptest.NewRequest(http.MethodGet, "/redirect/s/googledrive/f/gd-fid-100/Disney+%20&%20Fast.mkv", nil)
	req206.Header.Set("Range", "bytes=16-47")
	rr206 := httptest.NewRecorder()
	h.ServeHTTP(rr206, req206)
	if rr206.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d body=%s", rr206.Code, rr206.Body.String())
	}
	if lastResolved.StorageSlug != "gdrive" {
		t.Fatalf("expected normalized storage gdrive, got %q", lastResolved.StorageSlug)
	}
	if !bytes.Equal(rr206.Body.Bytes(), payload[16:48]) {
		t.Fatalf("206 range body mismatch")
	}
	if rr206.Header().Get("X-MP-Stream-Mode") != "PROXY-STREAM" {
		t.Fatalf("missing X-MP-Stream-Mode header")
	}
	if rr206.Header().Get("Location") != "" || rr206.Header().Get("Authorization") != "" || rr206.Header().Get("Set-Cookie") != "" || rr206.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("sensitive header leaked: %+v", rr206.Header())
	}

	// 2. HEAD 请求不返回 body 且带精确 Content-Length
	reqHead := httptest.NewRequest(http.MethodHead, "/redirect?storage=gdrive&file_id=gd-fid-100", nil)
	rrHead := httptest.NewRecorder()
	h.ServeHTTP(rrHead, reqHead)
	if rrHead.Code != http.StatusOK || rrHead.Body.Len() != 0 || rrHead.Header().Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("HEAD failed: code=%d len=%d cl=%s", rrHead.Code, rrHead.Body.Len(), rrHead.Header().Get("Content-Length"))
	}

	// 3. 416 Range Not Satisfiable 正确透传
	req416 := httptest.NewRequest(http.MethodGet, "/redirect?storage=gdrive&file_id=gd-fid-100", nil)
	req416.Header.Set("Range", "bytes=999999-1000000")
	rr416 := httptest.NewRecorder()
	h.ServeHTTP(rr416, req416)
	if rr416.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416, got %d", rr416.Code)
	}

	// 4. 上游首包 401 -> 触发 StreamAuthRetryHook 刷新 Token 后透明重试返回 206
	reqRetry := httptest.NewRequest(http.MethodGet, "/redirect?storage=gdrive&file_id=gd-fid-retry", nil)
	reqRetry.Header.Set("Range", "bytes=0-15")
	rrRetry := httptest.NewRecorder()
	h.ServeHTTP(rrRetry, reqRetry)
	if rrRetry.Code != http.StatusPartialContent || !bytes.Equal(rrRetry.Body.Bytes(), payload[:16]) {
		t.Fatalf("401 retry failed: code=%d body=%q", rrRetry.Code, rrRetry.Body.String())
	}
	if retryHookCalls.Load() != 1 {
		t.Fatalf("expected 1 auth retry hook call, got %d", retryHookCalls.Load())
	}

	// 5. 客户端中途断流必须立即取消上游请求
	proxySrv := httptest.NewServer(h)
	defer proxySrv.Close()
	cctx, cancel := context.WithCancel(context.Background())
	reqCancel, _ := http.NewRequestWithContext(cctx, http.MethodGet, proxySrv.URL+"/redirect?storage=gdrive&file_id=gd-fid-cancel", nil)
	respCancel, err := http.DefaultClient.Do(reqCancel)
	if err != nil {
		t.Fatalf("cancel test request failed: %v", err)
	}
	buf := make([]byte, 7)
	_, _ = io.ReadFull(respCancel.Body, buf)
	cancel()
	_ = respCancel.Body.Close()
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected upstream request context to be canceled when client disconnects")
	}
}

func TestMediaInfoProber_UsesPerStorageHTTPClientAndFailClosed(t *testing.T) {
	// 构造含合法 MKV EBML 魔数头的测试流
	mkvHeader := append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01}, []byte("matroskaV_MPEGH/ISO/HEVC")...)
	mkvPayload := append(mkvHeader, bytes.Repeat([]byte{0x01}, 4096)...)

	var sawProxyHeader atomic.Bool
	var sawBearer atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Proxy-Route") == "gdrive-proxy" {
			sawProxyHeader.Store(true)
		}
		if r.Header.Get("Authorization") == "Bearer gdrive-probe-token" {
			sawBearer.Store(true)
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(mkvPayload)-1, len(mkvPayload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(mkvPayload)
	}))
	defer srv.Close()

	store := NewMemoryStore()
	prober := NewMediaInfoProber(store, &stubProxyStreamResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:         srv.URL + "/probe.mkv",
				ProxyStream: true,
				FileSize:    int64(len(mkvPayload)),
				Headers:     map[string]string{"Authorization": "Bearer gdrive-probe-token"},
			}, nil
		},
	})
	// 置空外部二进制以便纯 Go 快速测试按存储代理客户端链路
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ""
	prober.HTTPClientForStorage = func(_ context.Context, slug string) (*http.Client, error) {
		if slug == "gdrive" {
			baseTr := srv.Client().Transport
			return &http.Client{
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					r2 := r.Clone(r.Context())
					r2.Header.Set("X-Test-Proxy-Route", "gdrive-proxy")
					return baseTr.RoundTrip(r2)
				}),
			}, nil
		}
		return nil, nil
	}

	rec := &domain.StrmRecord{
		StrmPath:     "/strm/gdrive/Movies/Test.strm",
		MediaRelPath: "Movies/Test.mkv",
		StorageSlug:  "gdrive",
		RemoteFileID: "gd-probe-1",
		CloudPath:    "/Movies/Test.mkv",
		FileSize:     int64(len(mkvPayload)),
	}
	info, err := prober.BackfillCloudMediaInfo(context.Background(), rec)
	if err != nil {
		t.Fatalf("BackfillCloudMediaInfo failed: %v", err)
	}
	if !sawProxyHeader.Load() || !sawBearer.Load() {
		t.Fatalf("expected probe to use per-storage proxy client and Bearer header (proxy=%v bearer=%v)", sawProxyHeader.Load(), sawBearer.Load())
	}
	if info.StorageSlug != "gdrive" || info.MediaKey != "file:gd-probe-1" || info.Container != "mkv" {
		t.Fatalf("unexpected MediaInfo: %+v", info)
	}

	// Fail-Closed 验证：当代理配置非法时绝不降级直连
	prober.HTTPClientForStorage = func(_ context.Context, slug string) (*http.Client, error) {
		return nil, errors.New("proxy scheme unsupported")
	}
	rec2 := *rec
	rec2.RemoteFileID = "gd-probe-failclosed"
	if _, err := prober.BackfillCloudMediaInfo(context.Background(), &rec2); err == nil || !strings.Contains(err.Error(), "proxy scheme unsupported") {
		t.Fatalf("expected Fail-Closed proxy error, got %v", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
