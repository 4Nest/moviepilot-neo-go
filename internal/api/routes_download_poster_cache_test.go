package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type stubPosterDownloadDriver struct {
	items []downloader.TorrentItem
}

func (d *stubPosterDownloadDriver) Name() string                         { return "qb-poster-test" }
func (d *stubPosterDownloadDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *stubPosterDownloadDriver) Ping(context.Context) (string, error) { return "v5.0", nil }
func (d *stubPosterDownloadDriver) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *stubPosterDownloadDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *stubPosterDownloadDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *stubPosterDownloadDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *stubPosterDownloadDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *stubPosterDownloadDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *stubPosterDownloadDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *stubPosterDownloadDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *stubPosterDownloadDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *stubPosterDownloadDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *stubPosterDownloadDriver) Reannounce(context.Context, []string) error { return nil }
func (d *stubPosterDownloadDriver) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return d.items, nil
}

func newTestTMDBAggregator(t *testing.T, srv *httptest.Server) *metadata.Aggregator {
	t.Helper()
	cli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL + "/3",
		HTTPClient:    srv.Client(),
	})
	return metadata.NewAggregator(metadata.AggregatorConfig{TMDB: cli})
}

func TestDownloadPosterCache_NegativeCacheAndSingleflight(t *testing.T) {
	t.Run("TMDB503退避负缓存与并发去重期间0次重复回源", func(t *testing.T) {
		var hits atomic.Int32
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer tmdbSrv.Close()

		srv := NewServer(Dependencies{
			Cache:    cache.NewShardedLRU(128, 4),
			Metadata: newTestTMDBAggregator(t, tmdbSrv),
		})
		t.Cleanup(srv.CloseDownloadBackfill)

		hash := "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"
		histMap := map[string]db.DownloadHistoryRow{
			hash: {
				ID:           101,
				Type:         string(domain.MediaTypeMovie),
				Title:        "Example Film 503",
				TMDBID:       910001,
				DownloadHash: hash,
				Poster:       "",
				Image:        "",
			},
		}

		// 并发触发 6 次同步解析，应通过 singleflight 合并为单次上游调用（含 TMDB 客户端最多 1 次重试）
		var wg sync.WaitGroup
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ov := srv.resolveDownloadMediaOverlay(context.Background(), "qb-poster-test", hash, "Example.Film.2026", histMap)
				if ov == nil || ov.Title != "Example Film 503" {
					t.Errorf("预期返回基础 overlay，实际=%+v", ov)
				}
			}()
		}
		wg.Wait()

		hitsAfterFirstWave := hits.Load()
		if hitsAfterFirstWave == 0 || hitsAfterFirstWave > 2 {
			t.Fatalf("预期并发去重后仅触发 1 轮上游请求（<=2 HTTP 次含重试），实际=%d", hitsAfterFirstWave)
		}

		// 负缓存退避期内连续调用 5 次，必须达到 0 次新增 HTTP 回源
		for i := range 5 {
			ov := srv.resolveDownloadMediaOverlay(context.Background(), "qb-poster-test", hash, "Example.Film.2026", histMap)
			if ov == nil || ov.Poster != "" {
				t.Fatalf("第 %d 次调用预期命中空海报负缓存，实际=%+v", i, ov)
			}
		}
		if got := hits.Load(); got != hitsAfterFirstWave {
			t.Fatalf("退避期内不允许再次回源: before=%d after=%d", hitsAfterFirstWave, got)
		}
	})

	t.Run("上游返回200但海报为空时同样命中缓存不再重复回源", func(t *testing.T) {
		var hits atomic.Int32
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/3/movie/910002" {
				hits.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            910002,
				"title":         "Example Empty Poster",
				"release_date":  "2026-01-01",
				"poster_path":   "",
				"backdrop_path": "",
			})
		}))
		defer tmdbSrv.Close()

		srv := NewServer(Dependencies{
			Cache:    cache.NewShardedLRU(128, 4),
			Metadata: newTestTMDBAggregator(t, tmdbSrv),
		})
		t.Cleanup(srv.CloseDownloadBackfill)

		hash := "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
		histMap := map[string]db.DownloadHistoryRow{
			hash: {
				ID:           102,
				Type:         string(domain.MediaTypeMovie),
				Title:        "Example Empty Poster",
				TMDBID:       910002,
				DownloadHash: hash,
			},
		}

		for range 4 {
			ov := srv.resolveDownloadMediaOverlay(context.Background(), "qb-poster-test", hash, "Example.Empty.2026", histMap)
			if ov == nil || ov.Poster != "" {
				t.Fatalf("预期返回空海报 overlay，实际=%+v", ov)
			}
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("上游已返回空海报结果应缓存命中，期望仅 1 次请求，实际=%d", got)
		}
	})

	t.Run("上游正常返回海报时写入缓存并被后续命中", func(t *testing.T) {
		var hits atomic.Int32
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/3/movie/910003" {
				hits.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            910003,
				"title":         "Example Valid Poster",
				"release_date":  "2026-02-02",
				"poster_path":   "/example_poster_910003.jpg",
				"backdrop_path": "/example_backdrop_910003.jpg",
			})
		}))
		defer tmdbSrv.Close()

		srv := NewServer(Dependencies{
			Cache:    cache.NewShardedLRU(128, 4),
			Metadata: newTestTMDBAggregator(t, tmdbSrv),
		})
		t.Cleanup(srv.CloseDownloadBackfill)

		hash := "cccc3333cccc3333cccc3333cccc3333cccc3333"
		histMap := map[string]db.DownloadHistoryRow{
			hash: {
				ID:           103,
				Type:         string(domain.MediaTypeMovie),
				Title:        "Example Valid Poster",
				TMDBID:       910003,
				DownloadHash: hash,
			},
		}

		ov1 := srv.resolveDownloadMediaOverlay(context.Background(), "qb-poster-test", hash, "Example.Valid.2026", histMap)
		if ov1 == nil || !strings.Contains(ov1.Poster, "example_poster_910003.jpg") {
			t.Fatalf("首次调用应获取到正常海报，实际=%+v", ov1)
		}
		ov2 := srv.resolveDownloadMediaOverlay(context.Background(), "qb-poster-test", hash, "Example.Valid.2026", histMap)
		if ov2 == nil || ov2.Poster != ov1.Poster {
			t.Fatalf("二次调用应命中缓存海报，actual=%+v want=%q", ov2, ov1.Poster)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("期望仅回源 1 次，实际=%d", got)
		}
	})
}

func TestDownloadList_NonBlockingAsyncBackfillAndNegativeCache(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3819,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "test_dl_poster_secret_key_001",
		ResourceSecretKey:                "test_dl_poster_res_secret_001",
		APIToken:                         "test_dl_poster_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "TestPass@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	bus := eventbus.New(32)
	defer bus.Close()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	var slowHits atomic.Int32
	var failHits atomic.Int32
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/movie/920001":
			slowHits.Add(1)
			time.Sleep(300 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            920001,
				"title":         "Slow Success Movie",
				"release_date":  "2026-03-03",
				"poster_path":   "/slow_success_920001.jpg",
				"backdrop_path": "/slow_backdrop_920001.jpg",
			})
		case strings.HasPrefix(r.URL.Path, "/3/movie/920001/"):
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case strings.Contains(r.URL.Path, "/movie/920002"):
			failHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	hashSuccess := "dddd4444dddd4444dddd4444dddd4444dddd4444"
	hashFail := "eeee5555eeee5555eeee5555eeee5555eeee5555"

	if _, err := database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads/slow_success",
		Type:         string(domain.MediaTypeMovie),
		Title:        "Slow Success Movie",
		TMDBID:       920001,
		Downloader:   "qb-poster-test",
		DownloadHash: hashSuccess,
		TorrentName:  "Slow.Success.Movie.2026.1080p",
		TorrentSite:  "example.com",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/downloads/fail_503",
		Type:         string(domain.MediaTypeMovie),
		Title:        "Fail 503 Movie",
		TMDBID:       920002,
		Downloader:   "qb-poster-test",
		DownloadHash: hashFail,
		TorrentName:  "Fail.503.Movie.2026.1080p",
		TorrentSite:  "example.com",
	}); err != nil {
		t.Fatal(err)
	}

	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-poster-test", Type: downloader.TypeQBittorrent, Enabled: true,
	}, &stubPosterDownloadDriver{
		items: []downloader.TorrentItem{
			{Hash: hashSuccess, Name: "Slow.Success.Movie.2026.1080p", Progress: 50, State: "downloading"},
			{Hash: hashFail, Name: "Fail.503.Movie.2026.1080p", Progress: 30, State: "downloading"},
		},
	})

	srv := NewServer(Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Cache:      cache.NewShardedLRU(128, 4),
		Bus:        bus,
		Auth:       authSvc,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Downloader: dlMgr,
		Metadata:   newTestTMDBAggregator(t, tmdbSrv),
	})
	t.Cleanup(srv.CloseDownloadBackfill)

	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	tokenResp, err := http.Post(apiSrv.URL+"/api/v1/login/access-token", "application/x-www-form-urlencoded",
		strings.NewReader("username=admin&password=TestPass%402026%21"))
	if err != nil {
		t.Fatal(err)
	}
	var tokenPayload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(tokenResp.Body).Decode(&tokenPayload); err != nil {
		tokenResp.Body.Close()
		t.Fatal(err)
	}
	tokenResp.Body.Close()
	if tokenPayload.AccessToken == "" {
		t.Fatalf("登录未返回 access_token")
	}

	fetchList := func() ([]map[string]any, time.Duration) {
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/v1/download?include_all_tags=true", nil)
		req.Header.Set("Authorization", "Bearer "+tokenPayload.AccessToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/download status=%d", resp.StatusCode)
		}
		var rows []map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
			t.Fatal(err)
		}
		return rows, time.Since(start)
	}

	// 1. 首次请求列表不得被 300ms 慢上游阻塞
	rows1, elapsed1 := fetchList()
	if len(rows1) != 2 {
		t.Fatalf("期望返回 2 条下载任务，实际=%d", len(rows1))
	}
	if elapsed1 >= 200*time.Millisecond {
		t.Fatalf("下载列表被慢上游阻塞: elapsed=%v", elapsed1)
	}

	// 等待异步后台回填完成（正常海报写入缓存，503 写入负缓存）
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, okSuccess := srv.getDownloadOverlayCache(downloadPosterCacheKey(string(domain.MediaTypeMovie), 920001))
		_, okFail := srv.getDownloadOverlayCache(downloadPosterCacheKey(string(domain.MediaTypeMovie), 920002))
		if okSuccess && okFail {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	slowAfterBackfill := slowHits.Load()
	failAfterBackfill := failHits.Load()
	if slowAfterBackfill != 1 {
		t.Fatalf("正常条目期望后台回填 1 次，实际=%d", slowAfterBackfill)
	}
	if failAfterBackfill == 0 || failAfterBackfill > 2 {
		t.Fatalf("503 条目期望后台仅尝试 1 轮（<=2 HTTP 次含重试），实际=%d", failAfterBackfill)
	}

	// 2. 后续连续多次刷新列表：正常条目展示已回填海报，503 条目在负缓存期内 0 次回源
	for i := range 3 {
		rows, elapsed := fetchList()
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("第 %d 次刷新列表耗时过长: %v", i+1, elapsed)
		}
		var gotSuccessPoster string
		for _, r := range rows {
			if r["hash"] == hashSuccess {
				if p, ok := r["poster"].(string); ok {
					gotSuccessPoster = p
				}
			}
		}
		if !strings.Contains(gotSuccessPoster, "slow_success_920001.jpg") {
			t.Fatalf("第 %d 次刷新应命中已回填海报，实际 poster=%q", i+1, gotSuccessPoster)
		}
	}

	if got := slowHits.Load(); got != slowAfterBackfill {
		t.Fatalf("已缓存海报条目后续刷新不应再回源: before=%d after=%d", slowAfterBackfill, got)
	}
	if got := failHits.Load(); got != failAfterBackfill {
		t.Fatalf("503 负缓存退避期内后续刷新应为 0 次回源: before=%d after=%d", failAfterBackfill, got)
	}
}

func TestDownloadBackfill_ConcurrentEnqueueCloseAndPanicRecovery(t *testing.T) {
	t.Run("多goroutine高频并发enqueue与CloseDownloadBackfill无竞态", func(t *testing.T) {
		for round := range 60 {
			srv := NewServer(Dependencies{
				Cache: cache.NewShardedLRU(32, 4),
			})

			var wg sync.WaitGroup
			start := make(chan struct{})

			// 多生产者高频并发入队
			for g := range 8 {
				wg.Add(1)
				go func(worker int) {
					defer wg.Done()
					<-start
					for i := range 20 {
						key := fmt.Sprintf("race-key-%d-%d", round, (worker*20+i)%12)
						srv.enqueueDownloadBackfill(key, func(bgCtx context.Context) {
							select {
							case <-bgCtx.Done():
							case <-time.After(2 * time.Millisecond):
							}
						})
					}
				}(g)
			}

			// 多个关闭调用者并发触发 CloseDownloadBackfill
			for range 3 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					time.Sleep(time.Duration(round%3) * 100 * time.Microsecond)
					srv.CloseDownloadBackfill()
				}()
			}

			close(start)
			wg.Wait()
			srv.CloseDownloadBackfill()
		}
	})

	t.Run("任务fn发生panic时正常恢复并释放信号量与队列", func(t *testing.T) {
		srv := NewServer(Dependencies{
			Cache: cache.NewShardedLRU(32, 4),
		})
		t.Cleanup(srv.CloseDownloadBackfill)

		// 连续触发超过并发上限（downloadOverlayBackfillMaxCon）的 panic 任务，验证信号量无泄漏
		totalPanicTasks := downloadOverlayBackfillMaxCon + 3
		for i := range totalPanicTasks {
			done := make(chan struct{})
			key := fmt.Sprintf("panic-task-%d", i)
			srv.enqueueDownloadBackfill(key, func(context.Context) {
				defer close(done)
				panic("simulated backfill panic")
			})
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("第 %d 个 panic 任务未执行完成（疑似信号量泄漏）", i)
			}
		}

		// 等待后台 goroutine 完成 defer 队列清理后，同 key 应可再次入队并正常执行
		const reuseKey = "panic-task-0"
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			srv.dlBackfillMu.Lock()
			_, stillQueued := srv.dlBackfillQueued[reuseKey]
			srv.dlBackfillMu.Unlock()
			if !stillQueued {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		ranAfterPanic := make(chan struct{})
		srv.enqueueDownloadBackfill(reuseKey, func(context.Context) {
			close(ranAfterPanic)
		})
		select {
		case <-ranAfterPanic:
		case <-time.After(2 * time.Second):
			t.Fatalf("panic 后同 key 未能重新入队执行（dlBackfillQueued 未清理或信号量未释放）")
		}

		// 最终 CloseDownloadBackfill 必须正常等待并退出
		closedCh := make(chan struct{})
		go func() {
			srv.CloseDownloadBackfill()
			close(closedCh)
		}()
		select {
		case <-closedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("CloseDownloadBackfill 阻塞超时（疑似 WaitGroup 未 Done）")
		}
	})
}
