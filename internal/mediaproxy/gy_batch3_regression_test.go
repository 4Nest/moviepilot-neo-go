package mediaproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestGY28_ResolveStrmFromHTTPURL_CrossCloudIsolation 验证 GY-28：
//  1. Emby 4.10 解包带 storage=guangya&path=... 的光鸭 URL 进入 PlaybackInfo 时，
//     即使后写入的 u115 记录共享同一 media_rel_path，也必须命中光鸭记录并签发光鸭 neo_sig；
//  2. 光鸭 URL（含 /s/guangya/ 或别名 /s/guangyapan/）file_id 未命中且仅 u115 有同 media_rel_path 记录时，
//     resolveStrmFromHTTPURL 必须 Fail-Closed 返回 nil，绝不跨云串播 u115。
func TestGY28_ResolveStrmFromHTTPURL_CrossCloudIsolation(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "gy28_isolation.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	defer func() { _ = database.Close() }()

	sharedRel := "电影/外语电影/Dune (2024)/Dune (2024).mkv"
	sharedCloud := "/media/" + sharedRel

	// 先写入光鸭记录，再写入同 media_rel_path 的 u115 记录（id 更大）
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/guangya/电影/外语电影/Dune (2024)/Dune (2024).strm",
		MediaRelPath: sharedRel,
		StorageSlug:  "guangya",
		RemoteFileID: "gy-fid-001",
		CloudPath:    sharedCloud,
		FileSize:     1000,
		Source:       "full_scan",
	}); err != nil {
		t.Fatalf("upsert guangya record failed: %v", err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/电影/外语电影/Dune (2024)/Dune (2024).strm",
		MediaRelPath: sharedRel,
		StorageSlug:  "u115",
		RemoteFileID: "u115-fid-999",
		PickCode:     "u115-pc-999",
		CloudPath:    sharedCloud,
		FileSize:     2000,
		Source:       "full_scan",
	}); err != nil {
		t.Fatalf("upsert u115 record failed: %v", err)
	}

	// 仅在 u115 存在的共享 relPath 记录，用于验证光鸭 miss 时绝不回退串盘到 u115
	u115OnlyRel := "Movies/Shared/NeoCross.mkv"
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/NeoCross.strm",
		MediaRelPath: u115OnlyRel,
		CloudPath:    "/u115/NeoCross.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "u115_rf_888",
		PickCode:     "pc_u115_888",
	}); err != nil {
		t.Fatalf("upsert u115 only rec failed: %v", err)
	}
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_u115_888",
		MediaRelPath: u115OnlyRel,
		PickCode:     "pc_u115_888",
		Container:    "mkv",
		ProbeStatus:  "ready",
		Streams:      []domain.MediaStream{{Index: 0, Type: "Video", Codec: "h264"}},
	}); err != nil {
		t.Fatalf("upsert u115 mi failed: %v", err)
	}

	unpackedGuangyaURL := "http://127.0.0.1:3801/redirect/Dune%20(2024).mkv?storage=guangya&path=" + url.QueryEscape(sharedRel)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"MediaSources": []map[string]any{
				{
					"Id":                   "ms-gy-1",
					"Path":                 unpackedGuangyaURL,
					"Protocol":             "Http",
					"SupportsDirectPlay":   true,
					"SupportsDirectStream": true,
					"DirectStreamUrl":      "/emby/Videos/7001/stream.mkv?MediaSourceId=ms-gy-1",
				},
			},
		})
	}))
	defer upstream.Close()

	const secret = "gy28-secret"
	proxy, err := NewProxy(Config{
		ListenAddr:     "127.0.0.1:0",
		ServerType:     "emby",
		UpstreamURL:    upstream.URL,
		DefaultStorage: "u115",
		SigningSecret:  secret,
		CloudResolver: &batch2DCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.example.com/" + req.StorageSlug + ".mkv"}, nil
		}},
		StrmStore: database,
	})
	if err != nil {
		t.Fatalf("NewProxy failed: %v", err)
	}
	defer proxy.Close()

	// 场景 1：PlaybackInfo 必须命中光鸭记录，绝不被后插入的 u115 记录劫持
	req := httptest.NewRequest(http.MethodPost, "/emby/Items/7001/PlaybackInfo?api_key=tok", bytes.NewBufferString(`{}`))
	rw := httptest.NewRecorder()
	proxy.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status=%d body=%s", rw.Code, rw.Body.String())
	}
	var pbResp struct {
		MediaSources []struct {
			DirectStreamUrl string `json:"DirectStreamUrl"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(rw.Body.Bytes(), &pbResp); err != nil || len(pbResp.MediaSources) != 1 {
		t.Fatalf("decode PlaybackInfo failed: err=%v body=%s", err, rw.Body.String())
	}
	u, err := url.Parse(pbResp.MediaSources[0].DirectStreamUrl)
	if err != nil {
		t.Fatalf("parse DirectStreamUrl failed: %v", err)
	}
	payload, err := VerifyNeoSig(secret, u.Query().Get("neo_sig"), time.Now())
	if err != nil {
		t.Fatalf("VerifyNeoSig failed: %v", err)
	}
	if payload.StorageSlug != "guangya" || payload.RemoteFileID != "gy-fid-001" || payload.PickCode != "" || !strings.Contains(payload.StrmPath, "guangya") {
		t.Fatalf("期望签发光鸭 neo_sig，绝不串盘 u115，实际 payload=%+v", payload)
	}

	// 场景 2：光鸭 URL（含路径段 /s/guangya/ 与别名 /s/guangyapan/）file_id 未命中，仅 u115 有同 relPath 时必须 Fail-Closed 返回 nil
	for _, gyURL := range []string{
		"http://mp.local/redirect/s/guangya/f/gy_missing_fid_999/NeoCross.mkv?path=" + url.QueryEscape(u115OnlyRel),
		"http://mp.local/redirect/s/guangyapan/f/gy_missing_fid_999/NeoCross.mkv?path=" + url.QueryEscape(u115OnlyRel),
		"http://mp.local/redirect/s/guangya/NeoCross.mkv?path=" + url.QueryEscape(u115OnlyRel),
	} {
		rec, mi := proxy.resolveStrmFromHTTPURL(ctx, gyURL)
		if rec != nil || mi != nil {
			t.Fatalf("光鸭 URL(%s) 未命中光鸭记录时必须 Fail-Closed 返回 nil，绝不串盘 u115; got rec=%+v mi=%+v", gyURL, rec, mi)
		}
	}

	// 场景 3：光鸭别名 URL（?storage=guangyapan&path=... 或 /s/gy/...）能正确归一化命中光鸭记录
	for _, aliasURL := range []string{
		"http://127.0.0.1:3801/redirect/Dune%20(2024).mkv?storage=guangyapan&path=" + url.QueryEscape(sharedRel),
		"http://127.0.0.1:3801/redirect/s/gy/Dune%20(2024).mkv?path=" + url.QueryEscape(sharedRel),
	} {
		rec, _ := proxy.resolveStrmFromHTTPURL(ctx, aliasURL)
		if rec == nil || rec.StorageSlug != "guangya" || rec.RemoteFileID != "gy-fid-001" {
			t.Fatalf("光鸭别名 URL(%s) 应命中光鸭记录，实际 rec=%+v", aliasURL, rec)
		}
	}
}
