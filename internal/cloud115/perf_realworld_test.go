package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

	// 2c. GetCloudItem 第二次应命中带 TTL 的 folderCache，零额外 /open/folder/get_info 请求；GetItem 保持强一致回源
	if _, err := cli.GetCloudItem(ctx, "/Movies"); err != nil {
		t.Fatalf("first GetCloudItem failed: %v", err)
	}
	if _, err := cli.GetCloudItem(ctx, "/Movies"); err != nil {
		t.Fatalf("second GetCloudItem failed: %v", err)
	}
	if openGetInfoCalls.Load() != 1 {
		t.Fatalf("expected second GetCloudItem hit folderCache (total 1 upstream call), got %d", openGetInfoCalls.Load())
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

func TestCloud115_AuditRegressions_CK02_CK04_CK08_CK12(t *testing.T) {
	ctx := context.Background()
	nowTS := time.Now().Unix()

	// CK-02: GetItem / GetCloudItem 绝不读取无 TTL 的 treeStore 返回外部已删除僵尸节点
	{
		var openCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			openCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 404, "message": "not found"})
		}))
		defer srv.Close()

		ts := NewMemoryTreeStore()
		_ = ts.UpsertNode(ctx, CloudTreeNode{
			StorageSlug:  "u115",
			RemoteFileID: "stale-fid-72h",
			PickCode:     "stale-pc",
			CloudPath:    "/Deleted/Movie.mkv",
			IsDir:        false,
			UpdatedAt:    time.Now().Add(-72 * time.Hour),
		})
		cli := NewClient(Config{
			OpenAPIBaseURL: srv.URL,
			WebAPIBaseURL:  srv.URL,
			APIQPS:         100,
			DownURLQPS:     100,
			TreeStore:      ts,
		})
		defer cli.Close()
		cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "at-ck02", ExpiresIn: 7200, RefreshTime: nowTS})

		if it, err := cli.GetItem(ctx, "/Deleted/Movie.mkv"); err == nil || it != nil {
			t.Fatalf("CK-02: GetItem must not return stale deleted treeStore node, got=%+v err=%v", it, err)
		}
		if it, err := cli.GetCloudItem(ctx, "/Deleted/Movie.mkv"); err == nil || it != nil {
			t.Fatalf("CK-02: GetCloudItem must not return stale deleted treeStore node, got=%+v err=%v", it, err)
		}
		if openCalls.Load() < 2 {
			t.Fatalf("CK-02: expected remote strict lookups, calls=%d", openCalls.Load())
		}
	}

	// CK-04: ResolveDirectLink / linkSF / putCachedLink 凭据代际隔离，切号后在途旧请求不串号回填
	{
		acctAStarted := make(chan struct{})
		releaseAcctA := make(chan struct{})
		var openDownCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/open/ufile/downurl" {
				n := openDownCalls.Add(1)
				if n == 1 {
					close(acctAStarted)
					<-releaseAcctA
					_ = json.NewEncoder(w).Encode(map[string]any{
						"state": true, "code": 0,
						"data": map[string]any{
							"f1": map[string]any{
								"file_name": "SecretA.mkv",
								"file_size": 1000,
								"pick_code": "pc_shared",
								"url":       map[string]any{"url": "https://cdn-a.115.com/secret-a.mkv"},
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"f1": map[string]any{
							"file_name": "VideoB.mkv",
							"file_size": 1000,
							"pick_code": "pc_shared",
							"url":       map[string]any{"url": "https://cdn-b.115.com/video-b.mkv"},
						},
					},
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cli := NewClient(Config{
			OpenAPIBaseURL: srv.URL,
			WebAPIBaseURL:  srv.URL,
			APIQPS:         100,
			DownURLQPS:     100,
		})
		defer cli.Close()
		cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "acct-A-token", ExpiresIn: 7200, RefreshTime: nowTS})

		doneA := make(chan struct{})
		go func() {
			defer close(doneA)
			_, _ = cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_shared"})
		}()
		<-acctAStarted
		// 切号至账号 B，放行账号 A 在途请求
		cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "acct-B-token", ExpiresIn: 7200, RefreshTime: nowTS + 1})
		close(releaseAcctA)
		<-doneA

		linkB, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_shared"})
		if err != nil || linkB == nil || !strings.Contains(linkB.URL, "cdn-b.115.com") {
			t.Fatalf("CK-04: account B must receive its own direct link, not leaked account A link: link=%+v err=%v", linkB, err)
		}
	}

	// CK-08: ListFlatRecentFiles 页内出现旧 upt 条目时不可提前 break 跳过同页与下一页新文件
	{
		sinceTS := nowTS - 1000
		cutoff := sinceTS - 15
		headNewTS := sinceTS + 500
		midNewTS := sinceTS + 400
		page2NewTS := sinceTS + 300
		var page2Calls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/open/ufile/files" {
				http.NotFound(w, r)
				return
			}
			off := r.URL.Query().Get("offset")
			entries := make([]map[string]any, 0, 200)
			switch off {
			case "0", "":
				entries = append(entries,
					map[string]any{"fid": "f-head", "pid": "100", "fn": "Head.mkv", "fc": "1", "fs": 100, "pc": "pc0", "upt": headNewTS},
					map[string]any{"fid": "f-old", "pid": "100", "fn": "Old.mkv", "fc": "1", "fs": 100, "pc": "pc1", "upt": cutoff - 500},
				)
				for i := 2; i < 200; i++ {
					entries = append(entries, map[string]any{
						"fid": fmt.Sprintf("f-mid-%03d", i), "pid": "100", "fn": fmt.Sprintf("Mid%d.mkv", i),
						"fc": "1", "fs": 100, "pc": fmt.Sprintf("pcm%d", i), "upt": midNewTS,
					})
				}
			case "200":
				page2Calls.Add(1)
				for i := 0; i < 200; i++ {
					entries = append(entries, map[string]any{
						"fid": fmt.Sprintf("f-p2-%03d", i), "pid": "100", "fn": fmt.Sprintf("P2_%d.mkv", i),
						"fc": "1", "fs": 100, "pc": fmt.Sprintf("pcp%d", i), "upt": page2NewTS,
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": entries})
		}))
		defer srv.Close()

		cli := NewClient(Config{OpenAPIBaseURL: srv.URL, WebAPIBaseURL: srv.URL, APIQPS: 200, DownURLQPS: 200})
		defer cli.Close()
		cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "at-ck08", ExpiresIn: 7200, RefreshTime: nowTS})

		events, nextCur, needFull, err := cli.PollCloudChanges(ctx, sinceTS)
		if err != nil {
			t.Fatalf("CK-08: PollCloudChanges failed: %v", err)
		}
		if len(events) != 399 || page2Calls.Load() != 1 || nextCur != headNewTS || needFull {
			t.Fatalf("CK-08: expected all 399 new files across 2 pages, got events=%d page2=%d nextCur=%d needFull=%v",
				len(events), page2Calls.Load(), nextCur, needFull)
		}
		// 若达到 maxPages 截断，游标不得前推
		_, truncCur, truncated, err := cli.ListFlatRecentFiles(ctx, "0", sinceTS, 1)
		if err != nil || !truncated || truncCur != sinceTS {
			t.Fatalf("CK-08: truncated scan must keep cursor=%d and truncated=true, got cur=%d truncated=%v err=%v",
				sinceTS, truncCur, truncated, err)
		}
	}

	// CK-12: Cookie 写通道 doCookieAPIRequest 必须走 BucketCookieAPI 与 Cookie 列表共享同一限流桶
	{
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/files":
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "count": 0, "data": []any{}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "errno": 0})
			}
		}))
		defer srv.Close()

		cli := NewClient(Config{
			OpenAPIBaseURL: srv.URL,
			WebAPIBaseURL:  srv.URL,
			APIQPS:         1.2, // 每槽位 ~833ms
			DownURLQPS:     1.2,
		})
		defer cli.Close()
		cli.UpdateCookies([]CookieCredential{{ID: "c1", App: CookieChannelApp("web"), Cookie: "UID=1; CID=2; SEID=3"}})
		cli.UpdateRuntimePolicy(PriorityCookieOnly, 1.2, 1.2, 5*time.Minute)

		start := time.Now()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = cli.ListDir(ctx, domain.QoSP1Transfer, "0", "/")
		}()
		go func() {
			defer wg.Done()
			ck := &CookieCredential{ID: "c1", App: CookieChannelApp("web"), Cookie: "UID=1; CID=2; SEID=3"}
			_, _ = cli.doCookieAPIRequest(ctx, ck, http.MethodPost, srv.URL+"/files/edit", "application/x-www-form-urlencoded", nil, "")
		}()
		wg.Wait()
		if elapsed := time.Since(start); elapsed < 650*time.Millisecond {
			t.Fatalf("CK-12: Cookie write and Cookie list must share BucketCookieAPI pacing, elapsed=%v", elapsed)
		}
		_ = errors.New
	}

	// OSSClient buildURL 兼容 endpoint 已自带 <bucket>. 前缀，不产生双前缀
	{
		oc := NewOSSClient(OSSCredentials{Endpoint: "https://fhnfile.oss-cn-shenzhen.aliyuncs.com"}, "fhnfile", nil)
		got, err := oc.buildURL("u/demo.mkv", nil)
		if err != nil || got != "https://fhnfile.oss-cn-shenzhen.aliyuncs.com/u/demo.mkv" {
			t.Fatalf("115 OSS buildURL should not duplicate bucket prefix, got=%q err=%v", got, err)
		}
		oc2 := NewOSSClient(OSSCredentials{Endpoint: "https://oss-cn-shenzhen.aliyuncs.com"}, "fhnfile", nil)
		got2, err := oc2.buildURL("u/demo.mkv", nil)
		if err != nil || got2 != "https://fhnfile.oss-cn-shenzhen.aliyuncs.com/u/demo.mkv" {
			t.Fatalf("115 OSS buildURL standard endpoint mismatch, got=%q err=%v", got2, err)
		}
	}
}
