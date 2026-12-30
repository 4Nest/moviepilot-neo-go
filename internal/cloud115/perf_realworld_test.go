package cloud115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloud115_RealWorld_DualChannelIndependentBuckets_FlatIncremental_CacheGetItem(t *testing.T) {
	// 1. 验证 OpenAPI 桶与 Cookie 桶独立并行放行（单通道 1 QPS 下，双通道首请求同时 0 阻塞放行）
	qos := NewQoSScheduler("u115", 1.0, 1.0, 5*time.Minute, nil, nil)
	defer qos.Close()

	ctx := context.Background()
	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := qos.Acquire(ctx, domain.QoSP1Transfer, BucketAPI); err != nil {
			t.Errorf("BucketAPI acquire failed: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := qos.Acquire(ctx, domain.QoSP1Transfer, BucketCookieAPI); err != nil {
			t.Errorf("BucketCookieAPI acquire failed: %v", err)
		}
	}()
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("OpenAPI and Cookie buckets must acquire independently in parallel, elapsed=%v", elapsed)
	}

	// 2. 验证 OpenAPI show_dir=0&cur=0&o=user_utime&asc=0 扁平高速增量、GetItem 缓存命中、Cookie record_open_time=0 & limit=1150
	var (
		openGetInfoCalls atomic.Int32
		flatCalls        atomic.Int32
		cookieRecordOpen atomic.Value
		cookieLimitSeen  atomic.Value
	)
	nowTS := time.Now().Unix()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/ufile/files":
			flatCalls.Add(1)
			q := r.URL.Query()
			if q.Get("show_dir") == "0" && q.Get("o") == "user_utime" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": []map[string]any{
						{"fid": "f-new", "pid": "100", "fn": "NewEp.mkv", "fc": "1", "fs": 1000, "pc": "pc_new", "upt": nowTS},
						{"fid": "f-old", "pid": "100", "fn": "OldEp.mkv", "fc": "1", "fs": 1000, "pc": "pc_old", "upt": nowTS - 500},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": []any{}})
		case "/open/folder/get_info":
			openGetInfoCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true, "code": 0,
				"data": map[string]any{
					"file_id":   "100",
					"file_name": "Movies",
					"file_category": "0",
					"paths":     []map[string]any{{"file_id": "0", "file_name": "根目录"}},
				},
			})
		case "/files":
			cookieRecordOpen.Store(r.URL.Query().Get("record_open_time"))
			cookieLimitSeen.Store(r.URL.Query().Get("limit"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true, "count": 1,
				"data": []map[string]any{
					{"fid": "200", "cid": "100", "n": "Ep01.mkv", "s": 1234, "pc": "pc200", "te": nowTS},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		APIQPS:         10,
		DownURLQPS:     10,
	})
	defer cli.Close()
	cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "at-115-test", ExpiresIn: 7200, RefreshTime: time.Now().Unix()})
	cli.UpdateCookies([]CookieCredential{{ID: "web1", App: CookieChannelApp("web"), Cookie: "UID=1; CID=2; SEID=3"}})

	// 2a. 扁平增量：游标 ahead 时 0 变更 1 次请求短路
	items0, _, _, err := cli.ListFlatRecentFiles(ctx, "0", nowTS+100, 3)
	if err != nil || len(items0) != 0 || flatCalls.Load() != 1 {
		t.Fatalf("expected 0 changes in 1 call, items=%d calls=%d err=%v", len(items0), flatCalls.Load(), err)
	}
	// 2b. 扁平增量：游标在旧文件之后仅抓出新文件 f-new
	items1, nextCur, _, err := cli.ListFlatRecentFiles(ctx, "0", nowTS-100, 3)
	if err != nil || len(items1) != 1 || items1[0].FileID != "f-new" || nextCur != nowTS {
		t.Fatalf("expected 1 new item f-new, got=%+v nextCur=%d err=%v", items1, nextCur, err)
	}

	// 2c. GetItem 第二次应命中 folderCache，零额外 /open/folder/get_info 请求
	if _, err := cli.GetItem(ctx, "/Movies"); err != nil {
		t.Fatalf("first GetItem failed: %v", err)
	}
	if _, err := cli.GetItem(ctx, "/Movies"); err != nil {
		t.Fatalf("second GetItem failed: %v", err)
	}
	if openGetInfoCalls.Load() != 1 {
		t.Fatalf("expected second GetItem hit folderCache (total 1 upstream call), got %d", openGetInfoCalls.Load())
	}

	// 2d. Cookie 列表验证 record_open_time=0 与 limit=1150
	cli.UpdateRuntimePolicy(PriorityCookieOnly, 10, 10, 5*time.Minute)
	if _, err := cli.ListDir(ctx, domain.QoSP2Backfill, "100", "/Movies"); err != nil {
		t.Fatalf("cookie ListDir failed: %v", err)
	}
	if v, _ := cookieRecordOpen.Load().(string); v != "0" {
		t.Fatalf("expected cookie record_open_time=0, got %q", v)
	}
	if v, _ := cookieLimitSeen.Load().(string); v != "1150" {
		t.Fatalf("expected cookie limit=1150, got %q", v)
	}
}
