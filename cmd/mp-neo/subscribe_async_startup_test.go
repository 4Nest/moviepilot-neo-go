package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBuildAppManualSearchWorkersSurviveStartupCtxCancel 回归测试：
// main.go 向 BuildApp 传入 30s 启动超时 startupCtx，并在装配完成后立即 cancelStartup()；
// 手动订阅搜索后台工作池绝不能绑定该短超时 ctx，否则服务启动 30s 后将永久拒绝手动搜索。
func TestBuildAppManualSearchWorkersSurviveStartupCtxCancel(t *testing.T) {
	tmpDir := t.TempDir()
	envContent := `HOST=127.0.0.1
PORT=13891
SECRET_KEY=startup_ctx_regression_secret_key_01
RESOURCE_SECRET_KEY=startup_ctx_regression_res_key_01
API_TOKEN=startup_ctx_regression_token_01
SUPERUSER=admin
SUPERUSER_PASSWORD=StartupAdmin@2026!
`
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	app, err := BuildApp(startupCtx, AppOptions{
		ConfigDir:      tmpDir,
		EchoStderr:     false,
		DisablePlugins: true,
	})
	if err != nil {
		cancelStartup()
		t.Fatalf("BuildApp 失败: %v", err)
	}
	// 立即取消 startupCtx（模拟 main.go 的 defer cancelStartup() 或 30s 启动超时到期）
	cancelStartup()

	defer func() {
		if errs := RunDeterministicShutdown(app.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("确定性优雅停机失败: %v", errs)
		}
	}()

	subID, err := app.SubscribeRepo.CreateSubscribe(context.Background(), &chain.SubscribeRecord{
		Name:            "PostStartupShow",
		Type:            domain.MediaTypeTV,
		TMDBID:          77777,
		Season:          1,
		TotalEpisode:    4,
		LackEpisode:     4,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}

	done := make(chan error, 1)
	res, err := app.SubscribeChain.EnqueueSubscribeSearch(subID, "manual", func(_ int64, _ *chain.DecisionRoundSummary, rerr error) {
		done <- rerr
	})
	if err != nil {
		t.Fatalf("startupCtx 取消后 EnqueueSubscribeSearch 仍应正常工作，实际失败: %v", err)
	}
	if res.Status != chain.SubscribeSearchStatusQueued {
		t.Fatalf("期望状态 queued，实际=%+v", res)
	}
	select {
	case rerr := <-done:
		if rerr != nil {
			t.Fatalf("后台手动搜索执行失败: %v", rerr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startupCtx 取消后后台手动搜索 worker 未能完成任务")
	}
}
