package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"net/http"
	"net/http/httptest"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

// TestIssue116_DisabledStrmJobPersistedAcrossBootstrap 验证：
// 持久化的 SchedulerDisabledJobs 在 BuildApp 启动期通过 BuiltinOverride 接通，
// 使 strm_audit_and_life_event 默认暂停自动调度但仍支持按需启用。
func TestIssue116_DisabledStrmJobPersistedAcrossBootstrap(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	envContent := `HOST=127.0.0.1
PORT=13831
SECRET_KEY=issue116_secret_key_0001
RESOURCE_SECRET_KEY=issue116_res_key_0001
API_TOKEN=issue116_api_token_0001
SUPERUSER=admin
SUPERUSER_PASSWORD=Issue116Admin@2026!
`
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	preDB, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "user.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.SetSchedulerJobDisabled(ctx, preDB, scheduler.JobStrmAuditAndLifeSync, true); err != nil {
		t.Fatal(err)
	}
	_ = preDB.Close()

	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:      tmpDir,
		EchoStderr:     false,
		DisablePlugins: true,
	})
	if err != nil {
		t.Fatalf("BuildApp 失败: %v", err)
	}
	defer func() {
		if errs := RunDeterministicShutdown(app.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("优雅停机存在错误: %v", errs)
		}
	}()

	if app.Scheduler.IsJobEnabled(scheduler.JobStrmAuditAndLifeSync) {
		t.Fatalf("持久化禁用后，启动期 %s 应处于暂停自动调度态", scheduler.JobStrmAuditAndLifeSync)
	}
	if !app.Scheduler.SetJobEnabled(scheduler.JobStrmAuditAndLifeSync, true) {
		t.Fatalf("应支持通过 SetJobEnabled 重新恢复 %s 的默认触发器", scheduler.JobStrmAuditAndLifeSync)
	}
	if !app.Scheduler.IsJobEnabled(scheduler.JobStrmAuditAndLifeSync) {
		t.Fatalf("恢复后 %s 应处于 enabled 状态", scheduler.JobStrmAuditAndLifeSync)
	}
}

// TestIssue116_StrmAuditExpiredCookieQuietSkipAndManualProbe 验证：
// 1. 仅配置过期 115 Cookie 时，自动调度首轮 990001 触发退避后，后续自动轮次安静跳过（0 实网请求、0 WARN）；
// 2. 手动 RunNow 仍绕过退避发起显式探活并透出清晰失败原因；
// 3. 更新有效 Cookie 后自动清除过期标记并恢复正常同步。
func TestIssue116_StrmAuditExpiredCookieQuietSkipAndManualProbe(t *testing.T) {
	ctx := context.Background()
	var lifeCalls atomic.Int32
	var validCookie atomic.Bool

	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/behavior/detail" {
			lifeCalls.Add(1)
			if !validCookie.Load() {
				_, _ = w.Write([]byte(`{"state":false,"errno":990001,"error":"登录超时，请重新登录。"}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":true,"data":{"count":0,"next_page":false,"list":[]}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mock115.Close()

	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	cloudLog := app.Logs.Logger(domain.ScopeCloud115)
	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:       "u115",
		WebAPIBaseURL:     mock115.URL,
		OpenAPIBaseURL:    mock115.URL,
		APIQPS:            50,
		DownURLQPS:        50,
		CookieAuthBackoff: 6 * time.Hour,
		Logger:            cloudLog,
		Cookies: []cloud115.CookieCredential{
			{ID: "ck-tv", App: cloud115.AppTV, Cookie: "UID=100010_I1_1700000001; CID=synth_c; SEID=synth_s"},
		},
	})
	defer cli.Close()
	ts := cloud115.NewTreeSynchronizer(cli, nil)
	ts.SetLogger(cloudLog)

	// 复刻 app.go 中 strm_audit_and_life_event 对过期 Cookie 自动/手动双路径的处理
	var scheduledRuns atomic.Int32
	jobFn := func(runCtx context.Context, _ scheduler.ProgressReporter) error {
		manual := scheduler.IsManualTrigger(runCtx)
		if !manual && !cli.HasOpenAPIChannel() && cli.HasCookieChannel() && cli.IsCookieAuthInBackoff() {
			cloudLog.DebugContext(runCtx, "115 Cookie 会话已过期且处于退避窗口，安静跳过本次 STRM 与目录树巡检",
				"reason", "cookie_auth_expired_backoff")
			scheduler.SetJobOutcome(runCtx, scheduler.JobOutcome{
				Changed: false,
				Summary: "115 Cookie 已过期且处于退避窗口，已安静跳过本次云盘巡检",
			})
			return nil
		}
		var err error
		if manual {
			_, err = ts.SyncIncrementalForce(runCtx)
			if err != nil {
				return err
			}
		} else {
			_, _ = ts.SyncIncremental(runCtx)
		}
		return nil
	}

	// 1. 模拟自动定时触发（短间隔跑 3 轮）：首轮打 1 次 LifeEvent 并转入退避，后续 2 轮安静跳过
	autoTrig, err := scheduler.NewIntervalTrigger(25*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	realSched := scheduler.New(scheduler.Options{
		Logger: app.Logs.Logger,
	})
	if err := realSched.Register(scheduler.JobConfig{
		ID:       scheduler.JobStrmAuditAndLifeSync,
		Name:     "STRM审计与云盘增量同步",
		LogScope: domain.ScopeCloud115,
		Trigger:  autoTrig,
		Fn: func(runCtx context.Context, rep scheduler.ProgressReporter) error {
			err := jobFn(runCtx, rep)
			if !scheduler.IsManualTrigger(runCtx) {
				scheduledRuns.Add(1)
			}
			return err
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := realSched.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for scheduledRuns.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	_ = realSched.Stop(ctx)

	if scheduledRuns.Load() < 3 {
		t.Fatalf("期望自动调度至少执行 3 轮，实际 %d", scheduledRuns.Load())
	}
	if calls := lifeCalls.Load(); calls != 1 {
		t.Fatalf("自动调度在 990001 后应立即退避止血，期望仅 1 次实网请求，实际 %d 次", calls)
	}

	logRes, err := app.Logs.Query(domain.LogQueryParams{Scope: domain.ScopeCloud115, Limit: 200})
	if err != nil {
		t.Fatalf("查询 cloud115 日志失败: %v", err)
	}
	warnCount := 0
	for _, item := range logRes.Items {
		if strings.EqualFold(item.Level, "WARN") {
			warnCount++
		}
	}
	if warnCount != 1 {
		t.Fatalf("多轮自动调度遇到 990001 应仅输出 1 条 WARN，实际 %d 条", warnCount)
	}

	// 2. 手动 RunNow 应绕过退避发起显式探活，且因仍失效返回清晰错误
	manualSched := scheduler.New(scheduler.Options{Logger: app.Logs.Logger})
	if err := manualSched.Register(scheduler.JobConfig{
		ID:       scheduler.JobStrmAuditAndLifeSync,
		Name:     "STRM审计与云盘增量同步",
		LogScope: domain.ScopeCloud115,
		Fn:       jobFn,
	}); err != nil {
		t.Fatal(err)
	}
	manualRes := manualSched.RunNow(ctx, scheduler.JobStrmAuditAndLifeSync)
	if manualRes.Status != scheduler.StatusFailed || manualRes.Err == nil || !cloud115.IsCookieAuthExpiredError(manualRes.Err) {
		t.Fatalf("手动执行在 Cookie 仍过期时应返回明确失效错误，实际=%+v", manualRes)
	}
	if calls := lifeCalls.Load(); calls != 2 {
		t.Fatalf("手动执行应绕过退避发起第 2 次实网探活，实际 %d", calls)
	}

	// 3. 更新有效 Cookie 后手动/自动同步恢复正常
	validCookie.Store(true)
	cli.UpdateCookies([]cloud115.CookieCredential{
		{ID: "ck-tv", App: cloud115.AppTV, Cookie: "UID=100010_I1_1700000002; CID=synth_c2; SEID=synth_s2"},
	})
	recovered := manualSched.RunNow(ctx, scheduler.JobStrmAuditAndLifeSync)
	if recovered.Status != scheduler.StatusSuccess {
		t.Fatalf("更新有效 Cookie 后应恢复同步成功，实际=%+v", recovered)
	}
	if cli.IsCookieAuthExpired() {
		t.Fatalf("恢复后 CookieAuthExpired 应为 false")
	}
}
