package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func openIssue495TestDB(t *testing.T, name string) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), name),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	t.Cleanup(func() {
		clearAllServerSyncStates(context.Background(), database)
		_ = database.Close()
	})
	return database
}

func newSyntheticEmbyServer(t *testing.T, itemPrefix string, tmdbBase int, delay time.Duration, onItemEnter, onItemLeave func()) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib-1", "Name": "Library", "CollectionType": "movies"}},
			})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			if onItemEnter != nil {
				onItemEnter()
			}
			if onItemLeave != nil {
				defer onItemLeave()
			}
			if delay > 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(delay):
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":             itemPrefix + "-m1",
						"ParentId":       "lib-1",
						"Type":           "Movie",
						"Name":           "Synthetic Movie " + itemPrefix,
						"ProductionYear": 2025,
						"ProviderIds":    map[string]string{"Tmdb": fmt.Sprintf("%d", tmdbBase)},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestIssue495_MultiServerIsolatedTimeoutAndFailClosed(t *testing.T) {
	ctx := context.Background()
	database := openIssue495TestDB(t, "issue495_isolated_timeout.db")

	// 预置慢服务器旧快照，验证超时后严格 Fail-Closed 保留旧数据
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{
			Server:   "ServerSlow",
			Library:  "Library",
			ItemID:   "slow-legacy-1",
			ItemType: "电影",
			Title:    "Legacy Movie",
			TMDBID:   910001,
		},
	}); err != nil {
		t.Fatal(err)
	}

	slowSrv := newSyntheticEmbyServer(t, "slow", 910101, 2*time.Second, nil, nil)
	fastSrvA := newSyntheticEmbyServer(t, "fastA", 910201, 20*time.Millisecond, nil, nil)
	fastSrvB := newSyntheticEmbyServer(t, "fastB", 910301, 20*time.Millisecond, nil, nil)

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	for _, cfg := range []mediaserver.ServerConfig{
		{Name: "ServerSlow", Type: mediaserver.ServerTypeEmby, Host: slowSrv.URL, APIKey: "k-slow", Enabled: true},
		{Name: "ServerFastA", Type: mediaserver.ServerTypeEmby, Host: fastSrvA.URL, APIKey: "k-a", Enabled: true},
		{Name: "ServerFastB", Type: mediaserver.ServerTypeEmby, Host: fastSrvB.URL, APIKey: "k-b", Enabled: true},
	} {
		if _, err := msMgr.Register(cfg); err != nil {
			t.Fatal(err)
		}
	}

	parentCtx, parentCancel := context.WithTimeout(ctx, 5*time.Second)
	defer parentCancel()

	// 单服独立超时 150ms：ServerSlow 必超时，但不影响 ServerFastA / ServerFastB 正常同步落库
	synced := doSyncAllMediaServersToDBWithConfig(parentCtx, msMgr, database, nil, mediaServerSyncOptions{
		reconcileInterval: defaultFullReconcileInterval,
		perServerTimeout:  150 * time.Millisecond,
		maxConcurrency:    3,
	})
	if synced != 2 {
		t.Fatalf("应成功同步其余 2 台健康服务器共 2 条条目，实际 synced=%d", synced)
	}

	// 验证 ServerSlow 旧快照被 Fail-Closed 完整保留，且 ServerFastA/B 新条目已落库
	for _, tc := range []struct {
		server string
		tmdbID int
	}{
		{"ServerSlow", 910001},
		{"ServerFastA", 910201},
		{"ServerFastB", 910301},
	} {
		pres, err := database.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, tc.tmdbID, "", "", "", tc.server)
		if err != nil || !pres.MovieExists {
			t.Fatalf("服务器 %s 预期电影 TMDB=%d 应存在: pres=%+v err=%v", tc.server, tc.tmdbID, pres, err)
		}
	}
}

func TestIssue495_MultiServerBoundedConcurrency(t *testing.T) {
	ctx := context.Background()
	database := openIssue495TestDB(t, "issue495_bounded_conc.db")

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)
	onEnter := func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
	}
	onLeave := func() { inFlight.Add(-1) }

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	const totalServers = 5
	for i := 1; i <= totalServers; i++ {
		srv := newSyntheticEmbyServer(t, fmt.Sprintf("s%d", i), 920000+i, 60*time.Millisecond, onEnter, onLeave)
		if _, err := msMgr.Register(mediaserver.ServerConfig{
			Name:    fmt.Sprintf("SyntheticSrv-%d", i),
			Type:    mediaserver.ServerTypeEmby,
			Host:    srv.URL,
			APIKey:  "k-demo",
			Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	synced := doSyncAllMediaServersToDBWithConfig(ctx, msMgr, database, nil, mediaServerSyncOptions{
		reconcileInterval: defaultFullReconcileInterval,
		perServerTimeout:  5 * time.Second,
		maxConcurrency:    3,
	})
	if synced != totalServers {
		t.Fatalf("5 台服务器应全部同步成功: got %d, want %d", synced, totalServers)
	}
	peak := maxInFlight.Load()
	if peak < 2 || peak > 3 {
		t.Fatalf("多服并发同步峰值应在 [2, 3] 范围内，实际=%d", peak)
	}
}

func TestIssue495_RestartRebuildsBaselineFromDBAndIncrementalSync(t *testing.T) {
	ctx := context.Background()
	database := openIssue495TestDB(t, "issue495_restart_baseline.db")

	const totalShows = 10
	var (
		batchReqs   atomic.Int32
		perShowReqs atomic.Int32
		show1Ep2    atomic.Bool
	)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib-tv", "Name": "Shows", "CollectionType": "tvshows"}},
			})
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				batchReqs.Add(1)
				eps := make([]map[string]any, 0, totalShows+1)
				for i := 1; i <= totalShows; i++ {
					eps = append(eps, map[string]any{
						"Type":              "Episode",
						"SeriesId":          fmt.Sprintf("tv-%02d", i),
						"ParentIndexNumber": 1,
						"IndexNumber":       1,
						"LocationType":      "FileSystem",
					})
					if i == 1 && show1Ep2.Load() {
						eps = append(eps, map[string]any{
							"Type":              "Episode",
							"SeriesId":          "tv-01",
							"ParentIndexNumber": 1,
							"IndexNumber":       2,
							"LocationType":      "FileSystem",
						})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": len(eps),
					"Items":            eps,
				})
				return
			}
			items := make([]map[string]any, 0, totalShows)
			for i := 1; i <= totalShows; i++ {
				cc := 1
				etag := fmt.Sprintf("etag-%02d-v1", i)
				if i == 1 && show1Ep2.Load() {
					cc = 2
					etag = "etag-01-v2"
				}
				items = append(items, map[string]any{
					"Id":                 fmt.Sprintf("tv-%02d", i),
					"ParentId":           "lib-tv",
					"Type":               "Series",
					"Name":               fmt.Sprintf("Show %02d", i),
					"ProductionYear":     2025,
					"ProviderIds":        map[string]string{"Tmdb": fmt.Sprintf("%d", 93000+i)},
					"DateLastMediaAdded": "2026-01-01T00:00:00Z",
					"ChildCount":         cc,
					"RecursiveItemCount": cc,
					"Etag":               etag,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": totalShows,
				"Items":            items,
			})
		default:
			if r.URL.Path == "/emby/Shows/tv-01/Episodes" {
				perShowReqs.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"},
						{"ParentIndexNumber": 1, "IndexNumber": 2, "LocationType": "FileSystem"},
					},
				})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	const srvName = "RestartTestEmby"
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    srvName,
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  "k-restart",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 冷启动无快照：正常走全量并建立 DB 基线（note.sync_fp + MediaServerSyncState）
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != totalShows {
		t.Fatalf("冷启动同步条数异常: got %d, want %d", synced, totalShows)
	}
	if batchReqs.Load() != 1 || perShowReqs.Load() != 0 {
		t.Fatalf("冷启动应走 1 次全量批量同步: batch=%d perShow=%d", batchReqs.Load(), perShowReqs.Load())
	}

	// 验证 MediaServerSyncState 已被 runtimeStateConfigKeys 隔离，不会混入常规 ListConfigs 全表快照
	allCfg, err := database.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("ListConfigs 失败: %v", err)
	}
	if _, leaked := allCfg[mediaServerSyncStateConfigKey]; leaked {
		t.Fatalf("MediaServerSyncState 不得出现在常规 ListConfigs 快照中")
	}
	if ts := loadPersistedServerReconcileTime(ctx, database, srvName); ts.IsZero() {
		t.Fatalf("首次全量完成后应持久化 lastFullReconcileAt 时间戳")
	}

	// 2. 模拟进程重启：清空内存 msSyncStates
	clearMemSyncState := func() {
		msSyncStateMu.Lock()
		for k := range msSyncStates {
			if k.database == database {
				delete(msSyncStates, k)
			}
		}
		msSyncStateMu.Unlock()
	}
	clearMemSyncState()

	// 重启后首次同步（默认 6h 周期内）：应自动从 DB 重建基线走增量，0 次 Episodes 请求
	batchReqs.Store(0)
	perShowReqs.Store(0)
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != totalShows {
		t.Fatalf("重启增量同步条数异常: got %d, want %d", synced, totalShows)
	}
	if batchReqs.Load() != 0 || perShowReqs.Load() != 0 {
		t.Fatalf("重启后已有基线且无变更时不得退化为全量拉取: batch=%d perShow=%d", batchReqs.Load(), perShowReqs.Load())
	}

	// 3. 模拟超过 6h 周期后重启：
	//    - 事件/启动路径（skipPeriodicFullReconcile）仍优先走增量，不阻塞事件；
	//    - 定时同步路径（defaultFullReconcileInterval）按周期触发一次全量校准并刷新时间戳。
	staleTS := time.Now().Add(-8 * time.Hour)
	persistServerReconcileTime(ctx, database, srvName, staleTS)
	clearMemSyncState()

	batchReqs.Store(0)
	if synced := syncAllMediaServersToDBWithConfig(ctx, msMgr, database, nil, mediaServerSyncOptions{
		reconcileInterval: skipPeriodicFullReconcile,
	}); synced != totalShows {
		t.Fatalf("事件增量优先同步条数异常: got %d", synced)
	}
	if batchReqs.Load() != 0 {
		t.Fatalf("事件增量优先同步在已有基线时不应因周期到期触发全量重拉，实际 batch=%d", batchReqs.Load())
	}

	// 定时同步（6h 周期）看到超过 6h 未校对，应执行一次全量校准并更新持久化时间
	show1Ep2.Store(true)
	batchReqs.Store(0)
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != totalShows {
		t.Fatalf("定时周期全量校准条数异常: got %d", synced)
	}
	if batchReqs.Load() != 1 {
		t.Fatalf("超过 6h 周期的定时同步应触发 1 次全量校准，实际 batch=%d", batchReqs.Load())
	}
	refreshedTS := loadPersistedServerReconcileTime(ctx, database, srvName)
	if !refreshedTS.After(staleTS) {
		t.Fatalf("全量校准后应刷新持久化时间戳: old=%v new=%v", staleTS, refreshedTS)
	}
	pres, err := database.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 93001, "", "", "", srvName)
	if err != nil || !reflect.DeepEqual(pres.SeasonEpisodes[1], []int{1, 2}) {
		t.Fatalf("全量校准后 tv-01 季集应为 [1,2]: pres=%+v err=%v", pres, err)
	}
}

func TestIssue495_MediaServerSnapshotSyncerTimeoutAndDebounce(t *testing.T) {
	// 1. 验证超时预算计算函数彻底解除 5 分钟硬截断，并按服务器数与并发度合理封顶 2 小时
	if got := calcMediaServerSyncTimeout(1, 0, 0); got != 45*time.Minute {
		t.Fatalf("1 台服务器预算应为 45m，实际=%v", got)
	}
	if got := calcMediaServerSyncTimeout(3, 0, 0); got != 45*time.Minute {
		t.Fatalf("3 台服务器（3 并发 = 1 轮）预算应为 45m，实际=%v", got)
	}
	if got := calcMediaServerSyncTimeout(4, 0, 0); got != 90*time.Minute {
		t.Fatalf("4 台服务器（3 并发 = 2 轮）预算应为 90m，实际=%v", got)
	}
	if got := calcMediaServerSyncTimeout(10, 0, 0); got != 2*time.Hour {
		t.Fatalf("10 台服务器预算应封顶 2h，实际=%v", got)
	}

	// 2. 验证 mediaServerSnapshotSyncer 实际传入的 ctx deadline 不再受 5m 截断，且多事件防抖合并正常
	database := openIssue495TestDB(t, "issue495_syncer_timeout.db")
	srv := newSyntheticEmbyServer(t, "syncer", 940001, 0, nil, nil)
	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "SyncerEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "k-syncer",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		observedRemains []time.Duration
		observedOpts    []mediaServerSyncOptions
		runCount        atomic.Int32
		firstStarted    = make(chan struct{})
		releaseFirst    = make(chan struct{})
		secondDone      = make(chan struct{})
	)
	syncer := newMediaServerSnapshotSyncer(msMgr, database, nil)
	syncer.syncFn = func(ctx context.Context, opts mediaServerSyncOptions) int {
		n := runCount.Add(1)
		dl, ok := ctx.Deadline()
		if !ok {
			t.Errorf("runWorker 应为同步上下文设置超时 deadline")
		} else {
			mu.Lock()
			observedRemains = append(observedRemains, time.Until(dl))
			observedOpts = append(observedOpts, opts)
			mu.Unlock()
		}
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
		} else if n == 2 {
			close(secondDone)
		}
		return 1
	}

	// 防抖窗口内连续触发 5 次：应合并为第 1 次执行
	for i := 0; i < 5; i++ {
		syncer.TriggerAsyncThrottled(25*time.Millisecond, 0)
	}
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待首次防抖触发超时")
	}

	// 执行期间再连续触发 3 次：应合并为 1 次后续补跑
	for i := 0; i < 3; i++ {
		syncer.TriggerAsyncThrottled(15*time.Millisecond, 0)
	}
	close(releaseFirst)

	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待执行中事件合并补跑超时")
	}
	syncer.Close()

	if got := runCount.Load(); got != 2 {
		t.Fatalf("两波防抖事件应精确合并为 2 次同步执行，实际=%d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, rem := range observedRemains {
		if rem < 40*time.Minute {
			t.Fatalf("第 %d 次执行上下文超时应 >= 40m（已解除 5m 硬限制），实际=%v", i+1, rem)
		}
		if observedOpts[i].reconcileInterval != skipPeriodicFullReconcile {
			t.Fatalf("第 %d 次后台事件同步应使用增量优先模式 (reconcileInterval=%v)，实际=%v",
				i+1, skipPeriodicFullReconcile, observedOpts[i].reconcileInterval)
		}
	}
}
