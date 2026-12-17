package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func newDashboardStatTestServer(t *testing.T, msMgr *mediaserver.Manager) (*api.Server, *db.DB, string, func()) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3809,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "dash_stat_test_secret_001",
		ResourceSecretKey:                "dash_stat_test_res_secret_001",
		APIToken:                         "dash_stat_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(32)
	lru := cache.NewShardedLRU(128, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	srv := api.NewServer(api.Dependencies{
		Config:      cfgMgr,
		DB:          database,
		Logs:        logMgr,
		Cache:       lru,
		Bus:         bus,
		Auth:        authSvc,
		MediaServer: msMgr,
	})
	ts := httptest.NewServer(srv.Handler())

	cleanup := func() {
		ts.Close()
		if msMgr != nil {
			_ = msMgr.Close(context.Background())
		}
		bus.Close()
		_ = logMgr.Close(context.Background())
		_ = database.Close()
	}
	return srv, database, ts.URL, cleanup
}

func fetchDashboardStatErr(baseURL string) (map[string]any, error) {
	resp, err := http.Get(baseURL + "/api/v1/dashboard/statistic2?token=dash_stat_api_token_001")
	if err != nil {
		return nil, fmt.Errorf("GET dashboard/statistic2 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET dashboard/statistic2 状态码=%d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析 dashboard/statistic2 响应失败: %w", err)
	}
	return out, nil
}

func fetchDashboardStat(t *testing.T, baseURL string) map[string]any {
	t.Helper()
	out, err := fetchDashboardStatErr(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDashboardStatisticComputesEpisodesFromDBAndFallbacksToLiveMediaServer(t *testing.T) {
	ctx := context.Background()

	// 场景 1：空库且无媒体服务器 -> episode_count 应为 0（而非 null 导致「暂未统计」）
	srv1, db1, url1, cleanup1 := newDashboardStatTestServer(t, nil)
	defer cleanup1()

	emptyStat := fetchDashboardStat(t, url1)
	if emptyStat["episode_count"] != float64(0) {
		t.Fatalf("空库场景 episode_count 应为 0，实际=%#v", emptyStat["episode_count"])
	}
	if emptyStat["user_count"] != float64(1) {
		t.Fatalf("无媒体服时应回退本地用户数=1，实际=%#v", emptyStat["user_count"])
	}

	// 写入双服同步剧集与季集快照 + 本月入库记录，清缓存后验证集数去重与本月增量
	if err := db1.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{Server: "Emby", ItemID: "m-1", ItemType: "电影", Title: "沙丘", TMDBID: 438631},
		{Server: "Emby", ItemID: "tv-1", ItemType: "电视剧", Title: "雪中悍刀行", TMDBID: 20001, SeasonInfo: map[int][]int{1: {1, 2, 3, 4}}},
		{Server: "Plex", ItemID: "p-tv-1", ItemType: "电视剧", Title: "雪中悍刀行", TMDBID: 20001, SeasonInfo: map[int][]int{1: {3, 4, 5}}},
		{Server: "Emby", ItemID: "tv-2", ItemType: "电视剧", Title: "龙珠超", TMDBID: 20002, SeasonInfo: map[int][]int{1: {1, 2, 3}}},
	}); err != nil {
		t.Fatal(err)
	}
	nowDate := time.Now().Format("2006-01-02 15:04:05")
	if _, err := db1.Exec(ctx,
		`INSERT INTO transferhistory (src, dest, type, title, status, date) VALUES ('/a','/b','tv','雪中悍刀行',1,?), ('/c','/d','电视剧','雪中悍刀行',1,?)`,
		nowDate, nowDate,
	); err != nil {
		t.Fatal(err)
	}
	srv1.ClearRuntimeCaches()

	dbStat := fetchDashboardStat(t, url1)
	if dbStat["movie_count"] != float64(1) || dbStat["tv_count"] != float64(2) || dbStat["episode_count"] != float64(8) {
		t.Fatalf("本地季集快照汇总异常: got %+v, want movie=1 tv=2 episode=8", dbStat)
	}
	if dbStat["tv_count_month"] != float64(1) || dbStat["episode_count_month"] != float64(2) {
		t.Fatalf("本月入库统计异常: got %+v, want tv_month=1 ep_month=2", dbStat)
	}

	// 场景 2：库中剧集缺少 seasoninfo（或空库），自动回退至 Emby 实时 /Items/Counts 与 /Users
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Items/Counts":
			_, _ = w.Write([]byte(`{"MovieCount":1147,"SeriesCount":2376,"EpisodeCount":42815}`))
		case "/emby/Users":
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin"},{"Id":"u2","Name":"family"},{"Id":"u3","Name":"guest"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "MainEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "test-key",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv2, db2, url2, cleanup2 := newDashboardStatTestServer(t, msMgr)
	defer cleanup2()

	// 2a. 本地 mediaserveritem 尚为空 -> 直接取实时 Emby 计数与用户数
	liveEmptyStat := fetchDashboardStat(t, url2)
	if liveEmptyStat["movie_count"] != float64(1147) ||
		liveEmptyStat["tv_count"] != float64(2376) ||
		liveEmptyStat["episode_count"] != float64(42815) ||
		liveEmptyStat["user_count"] != float64(3) {
		t.Fatalf("空库实时 Emby 兜底统计异常: got %+v", liveEmptyStat)
	}

	// 2b. 本地 mediaserveritem 有剧集但 seasoninfo 全为空 -> 保留本地电影/剧集数，并用实时 Emby 补全总集数和用户数
	if _, err := db2.Exec(ctx,
		`INSERT INTO mediaserveritem (server, item_id, item_type, title, tmdbid, seasoninfo) VALUES ('MainEmby','m1','电影','电影A',10,'{}'), ('MainEmby','t1','电视剧','剧集A',20,'{}'), ('MainEmby','t2','电视剧','剧集B',21,'{}')`,
	); err != nil {
		t.Fatal(err)
	}
	srv2.ClearRuntimeCaches()

	backfillStat := fetchDashboardStat(t, url2)
	if backfillStat["movie_count"] != float64(1) ||
		backfillStat["tv_count"] != float64(2) ||
		backfillStat["episode_count"] != float64(42815) ||
		backfillStat["user_count"] != float64(3) {
		t.Fatalf("缺 seasoninfo 实时补全异常: got %+v", backfillStat)
	}
}

func TestDashboardStatisticSingleflightCoalescesConcurrentRequests(t *testing.T) {
	ctx := context.Background()
	var userHits atomic.Int32
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/emby/Users" {
			userHits.Add(1)
			time.Sleep(80 * time.Millisecond)
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin"},{"Id":"u2","Name":"u2"},{"Id":"u3","Name":"u3"}]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "MainEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	_, database, baseURL, cleanup := newDashboardStatTestServer(t, msMgr)
	defer cleanup()

	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{Server: "MainEmby", ItemID: "tv1", ItemType: "电视剧", Title: "雪中悍刀行", TMDBID: 20001, SeasonInfo: map[int][]int{1: {1, 2, 3}}},
	}); err != nil {
		t.Fatal(err)
	}

	// 8 个并发请求同时冷启动穿透 -> singleflight 合流为仅 1 次 Emby /Users 请求
	const workers = 8
	results := make([]map[string]any, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = fetchDashboardStatErr(baseURL)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发请求 #%d 失败: %v", i, err)
		}
	}

	if hits := userHits.Load(); hits != 1 {
		t.Fatalf("期望 8 个并发请求合流为 1 次 Emby /Users 请求，实际 hits=%d", hits)
	}
	for i, res := range results {
		if res["tv_count"] != float64(1) || res["episode_count"] != float64(3) || res["user_count"] != float64(3) {
			t.Fatalf("并发请求 #%d 返回数据异常: %+v", i, res)
		}
	}
}
