package cloudguangya

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirCacheExpirationReclaimsEntriesAndIDIndex(t *testing.T) {
	ctx := context.Background()

	var (
		mu       sync.Mutex
		nowClock = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return nowClock
	}
	advance := func(d time.Duration) {
		mu.Lock()
		nowClock = nowClock.Add(d)
		mu.Unlock()
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/userres/v1/file/get_file_list" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			ParentID string `json:"parentId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		list := make([]map[string]any, 0, 100)
		for i := 0; i < 100; i++ {
			list = append(list, map[string]any{
				"fileId":   fmt.Sprintf("%s-f-%03d", req.ParentID, i),
				"parentId": req.ParentID,
				"fileName": fmt.Sprintf("video_%03d.mkv", i),
				"fileSize": int64(1024 + i),
				"resType":  1,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{
				"total": len(list),
				"list":  list,
			},
		})
	}))
	defer upstream.Close()

	cli := NewClient(Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.nowFn = getNow
	cli.dirCacheMaxEntries = 64
	cli.idIndexMaxEntries = 2000
	cli.SyncCredential(Credential{AccessToken: "tok-1", RefreshToken: "rt-1"})

	// 1. 连续只读遍历 120 个目录（总计 12,000 个文件）：必须受容量上限约束，严禁无限增长
	for d := 0; d < 120; d++ {
		dirID := fmt.Sprintf("dir-%03d", d)
		dirPath := fmt.Sprintf("/Scan/%s", dirID)
		items, err := cli.ListDir(ctx, dirID, dirPath)
		if err != nil || len(items) != 100 {
			t.Fatalf("ListDir(%s) failed: err=%v len=%d", dirID, err, len(items))
		}
	}

	cli.cacheMu.RLock()
	dirCount := len(cli.dirCache)
	idCount := len(cli.idIndex)
	cli.cacheMu.RUnlock()
	if dirCount > 64 {
		t.Fatalf("expected dirCache bounded <= 64, got %d", dirCount)
	}
	if idCount > 2000 {
		t.Fatalf("expected idIndex bounded <= 2000, got %d", idCount)
	}
	if dirCount == 0 || idCount == 0 {
		t.Fatalf("expected non-empty active cache, got dirs=%d ids=%d", dirCount, idCount)
	}
	// 最新读取的目录及 ID 应命中
	if it, ok := cli.LookupCachedItemByID("dir-119-f-000"); !ok || it == nil || it.Path != "/Scan/dir-119/video_000.mkv" {
		t.Fatalf("expected newest item cached, got ok=%v it=%+v", ok, it)
	}
	// 最老目录已被 LRU 淘汰，其旧 ID 不应残留
	if _, ok := cli.LookupCachedItemByID("dir-000-f-000"); ok {
		t.Fatalf("expected evicted dir-000 file removed from idIndex")
	}

	// 2. 推进时钟超过 TTL：按 ID 查询应立即判过期并返回未命中，同时回收对应目录与 ID
	advance(defaultDirCacheTTL + time.Second)
	if _, ok := cli.LookupCachedItemByID("dir-119-f-000"); ok {
		t.Fatalf("expected expired ID lookup to miss")
	}

	// 逐个检查剩余缓存目录：未命中且彻底回收 dirCache 与 idIndex
	for d := 0; d < 120; d++ {
		dirID := fmt.Sprintf("dir-%03d", d)
		dirPath := fmt.Sprintf("/Scan/%s", dirID)
		if _, ok := cli.getCachedDir(dirCacheKey(dirID, dirPath), dirPath); ok {
			t.Fatalf("expected expired dir %s to miss", dirID)
		}
	}
	cli.cacheMu.RLock()
	afterDirs := len(cli.dirCache)
	afterIDs := len(cli.idIndex)
	cli.cacheMu.RUnlock()
	if afterDirs != 0 || afterIDs != 0 {
		t.Fatalf("expected all expired dirCache and idIndex reclaimed, got dirs=%d ids=%d", afterDirs, afterIDs)
	}
}

func TestDirCacheRefreshCleansStaleIDsAndPreservesMovedFiles(t *testing.T) {
	ctx := context.Background()

	var (
		mu       sync.Mutex
		nowClock = time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
		dirItems = map[string][]map[string]any{
			"dir-a": {
				{"fileId": "file-old", "parentId": "dir-a", "fileName": "old.mkv", "fileSize": 100, "resType": 1},
				{"fileId": "file-keep", "parentId": "dir-a", "fileName": "keep.mkv", "fileSize": 200, "resType": 1},
				{"fileId": "file-moved", "parentId": "dir-a", "fileName": "movie.mkv", "fileSize": 300, "resType": 1},
			},
			"dir-b": {},
		}
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			ParentID string `json:"parentId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		list := append([]map[string]any(nil), dirItems[req.ParentID]...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{"total": len(list), "list": list},
		})
	}))
	defer upstream.Close()

	cli := NewClient(Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return nowClock
	}
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// 1. 首次读 dir-a
	if _, err := cli.ListDir(ctx, "dir-a", "/A"); err != nil {
		t.Fatalf("ListDir dir-a failed: %v", err)
	}
	if it, ok := cli.LookupCachedItemByID("file-moved"); !ok || it.Path != "/A/movie.mkv" {
		t.Fatalf("expected file-moved under /A, got ok=%v it=%+v", ok, it)
	}

	// 2. 远端将 file-moved 移动到 dir-b（外部移动未触发本地 Move），30s 后读 dir-b 更新其映射
	mu.Lock()
	nowClock = nowClock.Add(30 * time.Second)
	dirItems["dir-b"] = []map[string]any{
		{"fileId": "file-moved", "parentId": "dir-b", "fileName": "movie.mkv", "fileSize": 300, "resType": 1},
	}
	dirItems["dir-a"] = []map[string]any{
		{"fileId": "file-keep", "parentId": "dir-a", "fileName": "keep_renamed.mkv", "fileSize": 250, "resType": 1},
		{"fileId": "file-new", "parentId": "dir-a", "fileName": "new.mkv", "fileSize": 400, "resType": 1},
	}
	mu.Unlock()

	if _, err := cli.ListDir(ctx, "dir-b", "/B"); err != nil {
		t.Fatalf("ListDir dir-b failed: %v", err)
	}
	if it, ok := cli.LookupCachedItemByID("file-moved"); !ok || it.Path != "/B/movie.mkv" || it.ParentID != "dir-b" {
		t.Fatalf("expected file-moved updated to /B, got ok=%v it=%+v", ok, it)
	}

	// 3. 再推进 35s：此时 dir-a（t=0）已过期，dir-b（t=30s）仍有效；刷新 dir-a
	mu.Lock()
	nowClock = nowClock.Add(35 * time.Second)
	mu.Unlock()

	refreshedA, err := cli.ListDir(ctx, "dir-a", "/A")
	if err != nil || len(refreshedA) != 2 {
		t.Fatalf("refresh dir-a failed: err=%v items=%+v", err, refreshedA)
	}

	// 3a. 旧 ID file-old 必须已清除，不再命中
	if it, ok := cli.LookupCachedItemByID("file-old"); ok {
		t.Fatalf("expected stale file-old purged after dir-a refresh, got %+v", it)
	}
	// 3b. file-keep 已更新，file-new 已入索引
	if it, ok := cli.LookupCachedItemByID("file-keep"); !ok || it.Name != "keep_renamed.mkv" || it.Size != 250 {
		t.Fatalf("expected updated file-keep, got ok=%v it=%+v", ok, it)
	}
	if it, ok := cli.LookupCachedItemByID("file-new"); !ok || it.Path != "/A/new.mkv" {
		t.Fatalf("expected file-new cached, got ok=%v it=%+v", ok, it)
	}
	// 3c. 已移动到 dir-b 的 file-moved 严禁被 dir-a 的过期清理/刷新误删！
	if it, ok := cli.LookupCachedItemByID("file-moved"); !ok || it.Path != "/B/movie.mkv" || it.ParentID != "dir-b" {
		t.Fatalf("moved file mapping in /B was wrongly purged by /A refresh: ok=%v it=%+v", ok, it)
	}

	// 4. 进一步验证：未过期条件下直接覆盖目录（通过 putCachedDir 模拟替换），同样只清旧 ID、不误删已移走的文件
	mu.Lock()
	dirItems["dir-c"] = []map[string]any{
		{"fileId": "file-new", "parentId": "dir-c", "fileName": "new_in_c.mkv", "fileSize": 400, "resType": 1},
	}
	mu.Unlock()
	if _, err := cli.ListDir(ctx, "dir-c", "/C"); err != nil {
		t.Fatalf("ListDir dir-c failed: %v", err)
	}
	// 手动触发 dir-a 被 LRU 淘汰（将容量设为 2 后写入 dir-d）
	cli.dirCacheMaxEntries = 2
	mu.Lock()
	dirItems["dir-d"] = []map[string]any{
		{"fileId": "file-d1", "parentId": "dir-d", "fileName": "d1.mkv", "fileSize": 500, "resType": 1},
	}
	mu.Unlock()
	// 先把 dir-a 标记为最老访问，确保被淘汰的是 dir-a
	cli.cacheMu.RLock()
	if ent := cli.dirCache[dirCacheKey("dir-a", "/A")]; ent != nil {
		ent.lastUsedNano.Store(1)
	}
	cli.cacheMu.RUnlock()

	if _, err := cli.ListDir(ctx, "dir-d", "/D"); err != nil {
		t.Fatalf("ListDir dir-d failed: %v", err)
	}
	// dir-a 被淘汰后，仍归属 dir-a 的 file-keep 被清理，而已迁到 dir-c 的 file-new 完好保留！
	if _, ok := cli.LookupCachedItemByID("file-keep"); ok {
		t.Fatalf("expected evicted dir-a file-keep removed")
	}
	if it, ok := cli.LookupCachedItemByID("file-new"); !ok || it.Path != "/C/new_in_c.mkv" {
		t.Fatalf("expected moved file-new in /C preserved after dir-a eviction, got ok=%v it=%+v", ok, it)
	}
}

func TestDirCacheInvalidateAndAccountSwitchRaceNeverPoisonsCache(t *testing.T) {
	ctx := context.Background()

	var (
		oldStarted   = make(chan struct{})
		releaseOld   = make(chan struct{})
		oldCalls     atomic.Int32
		newCalls     atomic.Int32
		oldOnce      sync.Once
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		auth := r.Header.Get("Authorization")
		if auth == "Bearer tok-account-A" {
			oldCalls.Add(1)
			oldOnce.Do(func() { close(oldStarted) })
			<-releaseOld
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list": []map[string]any{
						{"fileId": "file-acc-A", "parentId": "dir-shared", "fileName": "accountA.mkv", "fileSize": 111, "resType": 1},
					},
				},
			})
			return
		}
		newCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "success",
			"data": map[string]any{
				"total": 1,
				"list": []map[string]any{
					{"fileId": "file-acc-B", "parentId": "dir-shared", "fileName": "accountB.mkv", "fileSize": 222, "resType": 1},
				},
			},
		})
	}))
	defer upstream.Close()

	cli := NewClient(Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(Credential{AccessToken: "tok-account-A", RefreshToken: "rt-A", UserID: "user-A"})

	// 1. 账号 A 发起 ListDir 并在上游阻塞
	oldDone := make(chan struct{})
	var oldItems []FileItem
	var oldErr error
	go func() {
		defer close(oldDone)
		oldItems, oldErr = cli.ListDir(ctx, "dir-shared", "/Shared")
	}()
	<-oldStarted

	// 2. 在旧请求在途期间切换账号 B（SyncCredential 内部递增 cacheGen 并清空缓存）
	cli.SyncCredential(Credential{AccessToken: "tok-account-B", RefreshToken: "rt-B", UserID: "user-B"})

	// 3. 账号 B 并发请求同一目录：绝不能搭账号 A 旧 inflight 便车，必须发新请求拿到账号 B 数据
	newItems, err := cli.ListDir(ctx, "dir-shared", "/Shared")
	if err != nil {
		t.Fatalf("account B ListDir failed: %v", err)
	}
	if len(newItems) != 1 || newItems[0].FileID != "file-acc-B" {
		t.Fatalf("expected account B item, got %+v", newItems)
	}

	// 4. 放行迟到的账号 A 请求：绝不能写回覆盖账号 B 缓存
	close(releaseOld)
	<-oldDone
	if oldErr != nil || len(oldItems) != 1 || oldItems[0].FileID != "file-acc-A" {
		t.Fatalf("unexpected account A response: err=%v items=%+v", oldErr, oldItems)
	}

	// 校验缓存仍为账号 B 数据且无账号 A 残留
	cached, err := cli.ListDir(ctx, "dir-shared", "/Shared")
	if err != nil || len(cached) != 1 || cached[0].FileID != "file-acc-B" {
		t.Fatalf("cache poisoned by late account A response: err=%v items=%+v", err, cached)
	}
	if _, ok := cli.LookupCachedItemByID("file-acc-A"); ok {
		t.Fatalf("stale account A ID leaked into idIndex")
	}
	if it, ok := cli.LookupCachedItemByID("file-acc-B"); !ok || it.Name != "accountB.mkv" {
		t.Fatalf("account B ID missing from idIndex: ok=%v it=%+v", ok, it)
	}
	if oldCalls.Load() != 1 || newCalls.Load() != 1 {
		t.Fatalf("expected 1 old call and 1 new call (second B hit cache), got old=%d new=%d", oldCalls.Load(), newCalls.Load())
	}

	// 5. 同账号显式 InvalidateCache 与在途刷新的竞态验证
	var (
		invStarted = make(chan struct{})
		invRelease = make(chan struct{})
		invOnce    sync.Once
		version    atomic.Int32
	)
	upstream2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		v := version.Add(1)
		if v == 1 {
			invOnce.Do(func() { close(invStarted) })
			<-invRelease
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "success",
				"data": map[string]any{
					"total": 1,
					"list":  []map[string]any{{"fileId": "v1-file", "parentId": "dir-r", "fileName": "v1.mkv", "resType": 1}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0, "msg": "success",
			"data": map[string]any{
				"total": 1,
				"list":  []map[string]any{{"fileId": "v2-file", "parentId": "dir-r", "fileName": "v2.mkv", "resType": 1}},
			},
		})
	}))
	defer upstream2.Close()

	cli2 := NewClient(Config{APIBaseURL: upstream2.URL, HTTPClient: upstream2.Client(), AllowAnyHost: true})
	cli2.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	v1Done := make(chan struct{})
	go func() {
		defer close(v1Done)
		_, _ = cli2.ListDir(ctx, "dir-r", "/R")
	}()
	<-invStarted

	// 显式失效
	cli2.InvalidateCache()

	// 失效后再次查询直接拿到 v2
	v2Items, err := cli2.ListDir(ctx, "dir-r", "/R")
	if err != nil || len(v2Items) != 1 || v2Items[0].FileID != "v2-file" {
		t.Fatalf("expected v2-file after InvalidateCache, got err=%v items=%+v", err, v2Items)
	}
	// 放行 v1 晚返回，不得覆盖 v2 缓存
	close(invRelease)
	<-v1Done
	if _, ok := cli2.LookupCachedItemByID("v1-file"); ok {
		t.Fatalf("late v1 flight polluted idIndex after InvalidateCache")
	}
	if it, ok := cli2.LookupCachedItemByID("v2-file"); !ok || it.Name != "v2.mkv" {
		t.Fatalf("v2-file missing after late v1 flight: ok=%v it=%+v", ok, it)
	}
}

func TestListDirConcurrentCoalescingAndCallerCancelIsolation(t *testing.T) {
	var upstreamCalls atomic.Int32
	gate := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		upstreamCalls.Add(1)
		<-gate
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "success",
			"data": map[string]any{
				"total": 2,
				"list": []map[string]any{
					{"fileId": "cf-1", "parentId": "dir-hot", "fileName": "ep01.mkv", "fileSize": 1000, "resType": 1},
					{"fileId": "cf-2", "parentId": "dir-hot", "fileName": "ep02.mkv", "fileSize": 2000, "resType": 1},
				},
			},
		})
	}))
	defer upstream.Close()

	cli := NewClient(Config{
		APIBaseURL:   upstream.URL,
		HTTPClient:   upstream.Client(),
		AllowAnyHost: true,
	})
	cli.SyncCredential(Credential{AccessToken: "tok", RefreshToken: "rt"})

	// 1. 8 个并发请求查询同一冷目录，其中 2 个调用方提前取消 ctx
	const totalCallers = 8
	const canceledCallers = 2

	cancelCtxs := make([]context.CancelFunc, canceledCallers)
	errs := make([]error, totalCallers)
	results := make([][]FileItem, totalCallers)

	var wg sync.WaitGroup
	for i := 0; i < totalCallers; i++ {
		wg.Add(1)
		var reqCtx context.Context
		if i < canceledCallers {
			var cancel context.CancelFunc
			reqCtx, cancel = context.WithCancel(context.Background())
			cancelCtxs[i] = cancel
		} else {
			reqCtx = context.Background()
		}
		go func(idx int, c context.Context) {
			defer wg.Done()
			items, err := cli.ListDir(c, "dir-hot", "/Hot")
			errs[idx] = err
			results[idx] = items
		}(i, reqCtx)
	}

	// 等待共享上游请求发出
	deadline := time.Now().Add(2 * time.Second)
	for upstreamCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 inflight upstream call while waiting, got %d", upstreamCalls.Load())
	}

	// 给其余 goroutine 极短时间全部进入 singleflight 等待
	time.Sleep(25 * time.Millisecond)

	// 取消前 2 个调用方的 ctx（即使其中某个是 leader，也不得中断共享上游请求）
	for _, cancel := range cancelCtxs {
		cancel()
	}
	time.Sleep(20 * time.Millisecond)

	// 放行共享上游请求
	close(gate)
	wg.Wait()

	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 8 concurrent ListDir coalesced into 1 upstream call, got %d", upstreamCalls.Load())
	}
	for i := 0; i < canceledCallers; i++ {
		if !errors.Is(errs[i], context.Canceled) {
			t.Fatalf("caller %d expected context.Canceled, got err=%v", i, errs[i])
		}
	}
	for i := canceledCallers; i < totalCallers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d unexpectedly failed after sibling cancel: %v", i, errs[i])
		}
		if len(results[i]) != 2 || results[i][0].FileID != "cf-1" || results[i][1].FileID != "cf-2" {
			t.Fatalf("caller %d got unexpected items: %+v", i, results[i])
		}
		// 修改返回切片不得影响缓存
		results[i][0].Name = "mutated"
	}

	// 后续读取命中缓存，上游调用次数保持 1 且内容未被调用方污染
	cached, err := cli.ListDir(context.Background(), "dir-hot", "/Hot")
	if err != nil || len(cached) != 2 || cached[0].Name != "ep01.mkv" {
		t.Fatalf("expected pristine cached items, got err=%v items=%+v", err, cached)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected cache hit with 0 extra upstream calls, got %d", upstreamCalls.Load())
	}
}
