package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// TestBatch6A_H10R2201_RunExecutesShutdownOnHTTPBindError 验证 H10-R22-01：
// HTTP 服务监听异常退出（如端口被占用）时，run() 必须执行完整的 6 步确定性优雅停机，
// 释放 Neo-Warp 反代端口与 DB/插件等所有已启动资源，同时返回携带原始监听错误的非零错误。
func TestBatch6A_H10R2201_RunExecutesShutdownOnHTTPBindError(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. 先占用 HTTP 端口，迫使 run() 内的 httpServer.ListenAndServe 立即返回 bind error
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen occupied port: %v", err)
	}
	defer occupiedLn.Close()
	httpPort := occupiedLn.Addr().(*net.TCPAddr).Port

	// 2. 预分配空闲端口供 Neo-Warp 302 反代自动拉起
	nwTmpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe free port for neowarp: %v", err)
	}
	nwAddr := nwTmpLn.Addr().String()
	_ = nwTmpLn.Close()

	// 3. 初始化 DB 并开启 CloudSuiteEnabled 与 NeoWarpConfig
	dbPath := filepath.Join(tmpDir, "user.db")
	initDB, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("open init db: %v", err)
	}
	if err := initDB.Migrate(ctx); err != nil {
		_ = initDB.Close()
		t.Fatalf("migrate init db: %v", err)
	}
	if err := initDB.SetConfig(ctx, "CloudSuiteEnabled", true); err != nil {
		_ = initDB.Close()
		t.Fatalf("set CloudSuiteEnabled: %v", err)
	}
	if err := initDB.SetConfig(ctx, "NeoWarpConfig", map[string]any{
		"enabled":      true,
		"server_type":  "emby",
		"upstream_url": "http://127.0.0.1:8096",
		"listen_addr":  nwAddr,
	}); err != nil {
		_ = initDB.Close()
		t.Fatalf("set NeoWarpConfig: %v", err)
	}
	_ = initDB.TruncateAndClose(ctx)

	envContent := fmt.Sprintf(`HOST=127.0.0.1
PORT=%d
SECRET_KEY=batch6a_run_secret_key_0001
RESOURCE_SECRET_KEY=batch6a_run_res_key_0001
API_TOKEN=batch6a_run_token_0001
SUPERUSER=admin
SUPERUSER_PASSWORD=Batch6aAdmin@2026!
`, httpPort)
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatalf("write app.env: %v", err)
	}
	t.Setenv("CONFIG_DIR", tmpDir)
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("PORT", strconv.Itoa(httpPort))
	t.Setenv("NEO_WARP_LISTEN", nwAddr)

	// 4. 调用 run(tmpDir)，必须返回 HTTP 绑定异常错误
	runErr := run(tmpDir)
	if runErr == nil || !strings.Contains(runErr.Error(), "HTTP 服务异常退出") {
		t.Fatalf("期望 run() 返回 HTTP 监听异常退出错误，实际: %v", runErr)
	}

	// 5. 正向断言：优雅停机已完整执行，Neo-Warp 监听端口已释放且可立即重新绑定
	rebindLn, rebindErr := net.Listen("tcp", nwAddr)
	if rebindErr != nil {
		t.Fatalf("run() 异常退出后 Neo-Warp 端口 %s 应已释放，但重新绑定失败: %v", nwAddr, rebindErr)
	}
	_ = rebindLn.Close()
}

// TestBatch6A_H10R2202_ShutdownStepsClosesDownloadBackfillBeforeDBClose 验证 H10-R22-02：
// 6 步确定性优雅停机必须在 Step 6 关闭数据库前调用 APIServer.CloseDownloadBackfillContext，
// 取消并等待 GET /api/v1/download/ 派生的在途后台回填协程退出，避免关库后写库竞态与协程悬空。
func TestBatch6A_H10R2202_ShutdownStepsClosesDownloadBackfillBeforeDBClose(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	const dlHash = "aaaa111122223333444455556666777788889999"
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-batch6a"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":     dlHash,
					"name":     "Sample.Movie.2025.1080p",
					"state":    "downloading",
					"progress": 0.5,
					"size":     1024 * 1024,
					"dlspeed":  1024,
				},
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer qbSrv.Close()

	tmdbStarted := make(chan struct{})
	allowTMDB := make(chan struct{})
	var startOnce sync.Once
	var reqCtxCancelled atomic.Bool
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(tmdbStarted) })
		select {
		case <-allowTMDB:
		case <-r.Context().Done():
			reqCtxCancelled.Store(true)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            12345,
			"title":         "Sample Movie",
			"release_date":  "2025-01-01",
			"poster_path":   "/batch6a-poster.jpg",
			"backdrop_path": "/batch6a-backdrop.jpg",
		})
	}))
	defer tmdbSrv.Close()

	dbPath := filepath.Join(tmpDir, "user.db")
	initDB, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("open init db: %v", err)
	}
	if err := initDB.Migrate(ctx); err != nil {
		_ = initDB.Close()
		t.Fatalf("migrate init db: %v", err)
	}
	_ = initDB.SetConfig(ctx, "Downloaders", []any{
		map[string]any{
			"name":    "qb-batch6a",
			"type":    "qbittorrent",
			"enabled": true,
			"default": true,
			"config":  map[string]any{"host": qbSrv.URL},
		},
	})
	_ = initDB.SetConfig(ctx, "Env:TMDB_API_DOMAIN", tmdbSrv.URL)
	_ = initDB.SetConfig(ctx, "Env:TMDB_API_KEY", "batch6a_dummy_tmdb_key")
	_, err = initDB.Exec(ctx, `INSERT INTO downloadhistory (path, type, title, year, tmdbid, poster, image, downloader, download_hash, torrent_name, date)
		VALUES (?, '电影', 'Sample Movie', '2025', 12345, '', '', 'qb-batch6a', ?, 'Sample.Movie.2025.1080p', '2026-01-01 00:00:00')`,
		"/downloads/Sample.Movie.2025.1080p", dlHash)
	if err != nil {
		_ = initDB.Close()
		t.Fatalf("insert downloadhistory: %v", err)
	}
	_ = initDB.TruncateAndClose(ctx)

	envContent := `HOST=127.0.0.1
PORT=13926
SECRET_KEY=batch6a_bf_secret_key_0001
RESOURCE_SECRET_KEY=batch6a_bf_res_key_0001
API_TOKEN=batch6a_bf_token_0001
SUPERUSER=admin
SUPERUSER_PASSWORD=Batch6aAdmin@2026!
`
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatalf("write app.env: %v", err)
	}

	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:               tmpDir,
		EchoStderr:              false,
		DisablePlugins:          true,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("BuildApp: %v", err)
	}
	ts := httptest.NewServer(app.APIServer.Handler())

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Batch6aAdmin@2026!")
	loginRes, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil || loginRes.StatusCode != http.StatusOK {
		ts.Close()
		close(allowTMDB)
		_ = RunDeterministicShutdown(app.ShutdownStepsFor(nil))
		t.Fatalf("admin login failed: resp=%v err=%v", loginRes, err)
	}
	var loginPayload struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(loginRes.Body).Decode(&loginPayload)
	_ = loginRes.Body.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/download/?include_all_tags=true&status=all", nil)
	req.Header.Set("Authorization", "Bearer "+loginPayload.AccessToken)
	dlRes, err := http.DefaultClient.Do(req)
	if err != nil {
		ts.Close()
		close(allowTMDB)
		_ = RunDeterministicShutdown(app.ShutdownStepsFor(nil))
		t.Fatalf("GET /api/v1/download/ failed: %v", err)
	}
	_ = dlRes.Body.Close()
	if dlRes.StatusCode != http.StatusOK {
		ts.Close()
		close(allowTMDB)
		_ = RunDeterministicShutdown(app.ShutdownStepsFor(nil))
		t.Fatalf("unexpected download list status: %d", dlRes.StatusCode)
	}

	select {
	case <-tmdbStarted:
	case <-time.After(3 * time.Second):
		ts.Close()
		close(allowTMDB)
		_ = RunDeterministicShutdown(app.ShutdownStepsFor(nil))
		t.Fatalf("dlBackfill did not start TMDB scrape within 3s")
	}

	ts.Close()
	shutdownStart := time.Now()
	shutdownErrs := RunDeterministicShutdown(app.ShutdownStepsFor(nil))
	shutdownElapsed := time.Since(shutdownStart)
	close(allowTMDB)

	if len(shutdownErrs) != 0 {
		t.Fatalf("期望 6 步优雅停机零报错排空 download backfill，实际: %v", shutdownErrs)
	}
	if shutdownElapsed > 3*time.Second {
		t.Fatalf("停机应立即取消在途 TMDB 请求并快速退出，实际耗时 %v", shutdownElapsed)
	}
	if !reqCtxCancelled.Load() {
		t.Fatalf("期望 CloseDownloadBackfillContext 取消在途 TMDB 请求 ctx，但远端未观察到取消信号")
	}
	// 再次幂等调用 CloseDownloadBackfillContext 必须瞬间返回 nil
	checkCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := app.APIServer.CloseDownloadBackfillContext(checkCtx); err != nil {
		t.Fatalf("停机后再次幂等调用 CloseDownloadBackfillContext 不应报错: %v", err)
	}
}

// TestBatch6A_H10R2206_ShutdownStepTimeoutCancelAndWaitWithContext 验证 H10-R22-06：
// 1. RunDeterministicShutdown 强制执行单步超时预算，即使步骤闭包忽略 ctx 也不会无限阻塞后续步骤（特别是第 6 步 WAL 落盘）；
// 2. RunDeterministicShutdownContext 支持父上下文取消（停机期二次信号），可立即打断阻塞步骤退出；
// 3. waitWithContext 在子任务卡死时受 ctx 超时保护且无竞态。
func TestBatch6A_H10R2206_ShutdownStepTimeoutCancelAndWaitWithContext(t *testing.T) {
	t.Run("StepTimeoutEnforcedAndSubsequentStepsRun", func(t *testing.T) {
		blockStep := make(chan struct{})
		defer close(blockStep)
		var step6Ran atomic.Bool

		start := time.Now()
		errs := RunDeterministicShutdown(ShutdownSteps{
			StopScheduler: func(ctx context.Context) error {
				<-blockStep // 故意忽略 ctx 取消
				return nil
			},
			TruncateAndClose: func(ctx context.Context) error {
				step6Ran.Store(true)
				return nil
			},
		})
		elapsed := time.Since(start)

		if elapsed < 2800*time.Millisecond || elapsed > 4*time.Second {
			t.Fatalf("StopScheduler(3s 预算) 应在 3s 边界超时返回，实际耗时=%v", elapsed)
		}
		if !step6Ran.Load() {
			t.Fatal("第 2 步超时后仍必须继续执行第 6 步 TruncateAndClose")
		}
		if len(errs) == 0 || !errors.Is(errs[0], context.DeadlineExceeded) {
			t.Fatalf("期望返回 DeadlineExceeded 步骤错误，实际: %v", errs)
		}
	})

	t.Run("ParentCancelInterruptsBlockedStepImmediately", func(t *testing.T) {
		blockStep := make(chan struct{})
		defer close(blockStep)
		var step2Ran atomic.Bool

		parentCtx, cancelParent := context.WithCancel(context.Background())
		go func() {
			time.Sleep(120 * time.Millisecond)
			cancelParent()
		}()

		start := time.Now()
		errs := RunDeterministicShutdownContext(parentCtx, ShutdownSteps{
			DrainHTTP: func(ctx context.Context) error {
				<-blockStep // 故意忽略 ctx 取消，模拟停机期被二次信号打断
				return nil
			},
			StopScheduler: func(ctx context.Context) error {
				step2Ran.Store(true)
				return nil
			},
		})
		elapsed := time.Since(start)

		if elapsed > 1*time.Second {
			t.Fatalf("父上下文取消后应立即打断阻塞步骤，实际耗时=%v", elapsed)
		}
		if step2Ran.Load() {
			t.Fatal("父上下文取消后不应继续执行后续停机步骤")
		}
		if len(errs) == 0 || !errors.Is(errs[0], context.Canceled) {
			t.Fatalf("期望返回 context.Canceled 错误，实际: %v", errs)
		}
	})

	t.Run("WaitWithContextBoundedAndRaceFree", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := waitWithContext(ctx, &wg)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望 waitWithContext 超时返回 DeadlineExceeded，实际: %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("waitWithContext 未及时受 ctx 边界保护，耗时=%v", elapsed)
		}

		// 正常路径验证
		var wg2 sync.WaitGroup
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			time.Sleep(15 * time.Millisecond)
		}()
		ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
		defer cancel2()
		if err := waitWithContext(ctx2, &wg2); err != nil {
			t.Fatalf("正常完成路径不应报错，实际: %v", err)
		}
	})
}
