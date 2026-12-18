package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type mockMediaInfoResolver struct {
	mu      sync.Mutex
	url     string
	calls   []domain.CloudLinkRequest
	onProbe func(ctx context.Context, req domain.CloudLinkRequest)
}

func (m *mockMediaInfoResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	m.mu.Lock()
	m.calls = append(m.calls, req)
	cb := m.onProbe
	m.mu.Unlock()
	if cb != nil {
		cb(ctx, req)
	}
	return &domain.CloudDirectLink{
		URL: m.url,
	}, nil
}

func (m *mockMediaInfoResolver) PrewarmDirectLink(_ context.Context, _ domain.CloudLinkRequest) error {
	return nil
}

func (m *mockMediaInfoResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (m *mockMediaInfoResolver) snapshotCalls() []domain.CloudLinkRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.CloudLinkRequest, len(m.calls))
	copy(out, m.calls)
	return out
}

func newTestMP4HeaderServer(t *testing.T) *httptest.Server {
	t.Helper()
	// 最小合法 ISOBMFF ftyp box，供轻量纯 Go 容器头兜底探测识别
	mp4Header := []byte{
		0x00, 0x00, 0x00, 0x18,
		'f', 't', 'y', 'p',
		'i', 's', 'o', 'm',
		0x00, 0x00, 0x02, 0x00,
		'i', 's', 'o', 'm', 'i', 's', 'o', '2',
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(mp4Header)
	}))
}

func newTestDatabase(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "strm_wiring_mi.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func newTestCloud139WithAuth() *cloud139.Client {
	raw := base64.StdEncoding.EncodeToString([]byte("personal_new:13800000000:dummy_token_placeholder"))
	c := cloud139.NewClient(cloud139.Config{})
	c.SyncCredential(cloud139.Credential{
		Authorization: "Basic " + raw,
		Mode:          cloud139.ModePersonalNew,
	})
	return c
}

func newTestCloud115WithCookie() *cloud115.Client {
	return cloud115.NewClient(cloud115.Config{
		Cookies: []cloud115.CookieCredential{
			{ID: "ck-test", Cookie: "UID=test_uid; CID=test_cid; SEID=test_seid", App: cloud115.AppWeb},
		},
	})
}

func TestRunPendingMediaInfoBackfill_HealthyStorageNotStarved(t *testing.T) {
	ctx := context.Background()
	d := newTestDatabase(t)
	srv := newTestMP4HeaderServer(t)
	defer srv.Close()

	// 先插入 1 条较早的已授权 u139 记录
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u139/EarlyHealthy.strm",
		MediaRelPath:  "Movies/EarlyHealthy/EarlyHealthy.mp4",
		StorageSlug:   "u139",
		RemoteFileID:  "u139_file_001",
		CloudPath:     "/cloud139/EarlyHealthy.mp4",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	// 再插入 20 条较新的不可用 u115 记录
	for i := 1; i <= 20; i++ {
		if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      fmt.Sprintf("/strm/u115/Starve_%02d.strm", i),
			MediaRelPath:  fmt.Sprintf("Movies/Starve_%02d/Starve_%02d.mp4", i, i),
			StorageSlug:   "u115",
			PickCode:      fmt.Sprintf("pc_115_%02d", i),
			CloudPath:     fmt.Sprintf("/cloud115/Starve_%02d.mp4", i),
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(ctx, `UPDATE strm_record SET updated_at = ? WHERE storage_slug = 'u139'`, time.Now().UTC().Add(-1*time.Hour)); err != nil {
		t.Fatal(err)
	}

	resolver := &mockMediaInfoResolver{url: srv.URL + "/video.mp4"}
	prober := strm.NewMediaInfoProber(d, resolver)
	prober.HTTPClient = srv.Client()

	// u115 无凭证不可用，u139 已授权可用
	u115Unavailable := cloud115.NewClient(cloud115.Config{})
	u139Healthy := newTestCloud139WithAuth()

	probed, failed := runPendingMediaInfoBackfill(ctx, d, prober, u115Unavailable, u139Healthy, 20, nil)
	if probed != 1 || failed != 0 {
		t.Fatalf("expected probed=1 failed=0, got probed=%d failed=%d", probed, failed)
	}
	calls := resolver.snapshotCalls()
	if len(calls) != 1 || calls[0].StorageSlug != "u139" || calls[0].RemoteFileID != "u139_file_001" {
		t.Fatalf("expected only u139 record to be probed, got calls=%+v", calls)
	}
}

func TestRunPendingMediaInfoBackfill_MidBatchCircuitBreakRecheck(t *testing.T) {
	ctx := context.Background()
	d := newTestDatabase(t)
	srv := newTestMP4HeaderServer(t)
	defer srv.Close()

	// 写入 3 条 u115 记录与 1 条 u139 记录
	for i := 1; i <= 3; i++ {
		if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      fmt.Sprintf("/strm/u115/Batch_%02d.strm", i),
			MediaRelPath:  fmt.Sprintf("Movies/Batch_%02d/Batch_%02d.mp4", i, i),
			StorageSlug:   "u115",
			PickCode:      fmt.Sprintf("pc_batch_%02d", i),
			CloudPath:     fmt.Sprintf("/cloud115/Batch_%02d.mp4", i),
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u139/Healthy.strm",
		MediaRelPath:  "Movies/Healthy/Healthy.mp4",
		StorageSlug:   "u139",
		RemoteFileID:  "u139_healthy_01",
		CloudPath:     "/cloud139/Healthy.mp4",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE strm_record SET updated_at = ? WHERE storage_slug = 'u139'`, time.Now().UTC().Add(-1*time.Hour)); err != nil {
		t.Fatal(err)
	}

	u115Client := newTestCloud115WithCookie()
	u139Client := newTestCloud139WithAuth()

	resolver := &mockMediaInfoResolver{
		url: srv.URL + "/video.mp4",
		onProbe: func(ctx context.Context, req domain.CloudLinkRequest) {
			// 第 1 次探测 u115 时触发熔断，后续同批 u115 记录应在探测前被复核拦截
			if req.StorageSlug == "u115" {
				u115Client.QoS().TripGuard(ctx, "mid_batch_trip", time.Minute)
			}
		},
	}
	prober := strm.NewMediaInfoProber(d, resolver)
	prober.HTTPClient = srv.Client()

	probed, failed := runPendingMediaInfoBackfill(ctx, d, prober, u115Client, u139Client, 20, nil)
	if probed != 2 || failed != 0 {
		t.Fatalf("expected 1 u115 + 1 u139 probed (probed=2, failed=0), got probed=%d failed=%d", probed, failed)
	}
	calls := resolver.snapshotCalls()
	u115Calls, u139Calls := 0, 0
	for _, c := range calls {
		switch c.StorageSlug {
		case "u115":
			u115Calls++
		case "u139":
			u139Calls++
		}
	}
	if u115Calls != 1 || u139Calls != 1 {
		t.Fatalf("expected u115Calls=1 and u139Calls=1, got u115=%d u139=%d", u115Calls, u139Calls)
	}
}

func TestRunPendingMediaInfoBackfill_SkipsSafelyWhenNoStorageAvailable(t *testing.T) {
	ctx := context.Background()
	d := newTestDatabase(t)
	srv := newTestMP4HeaderServer(t)
	defer srv.Close()

	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u115/Pending.strm",
		MediaRelPath:  "Movies/Pending/Pending.mp4",
		StorageSlug:   "u115",
		PickCode:      "pc_pending_01",
		CloudPath:     "/cloud115/Pending.mp4",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	resolver := &mockMediaInfoResolver{url: srv.URL + "/video.mp4"}
	prober := strm.NewMediaInfoProber(d, resolver)
	prober.HTTPClient = srv.Client()

	// 1. 均无凭据
	probed, failed := runPendingMediaInfoBackfill(ctx, d, prober, cloud115.NewClient(cloud115.Config{}), cloud139.NewClient(cloud139.Config{}), 20, nil)
	if probed != 0 || failed != 0 {
		t.Fatalf("expected 0/0 when all storages unavailable, got %d/%d", probed, failed)
	}

	// 2. u115 有凭据但已熔断，u139 无凭据
	tripped115 := newTestCloud115WithCookie()
	tripped115.QoS().TripGuard(ctx, "already_tripped", time.Minute)
	probed, failed = runPendingMediaInfoBackfill(ctx, d, prober, tripped115, nil, 20, nil)
	if probed != 0 || failed != 0 {
		t.Fatalf("expected 0/0 when u115 tripped and u139 nil, got %d/%d", probed, failed)
	}
	if len(resolver.snapshotCalls()) != 0 {
		t.Fatalf("expected 0 probe calls when no storage available, got %d", len(resolver.snapshotCalls()))
	}
}
