package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func findScheduledJob(t *testing.T, sched *scheduler.Scheduler, jobID string) scheduler.JobInfo {
	t.Helper()
	for _, jb := range sched.List() {
		if jb.ID == jobID {
			return jb
		}
	}
	t.Fatalf("未找到调度任务 %s", jobID)
	return scheduler.JobInfo{}
}

func TestSubscribeSearchInterval_UsesHoursOnStartupAndHotReload(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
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
			t.Errorf("停机失败: %v", errs)
		}
	}()

	// 1. 默认 SUBSCRIBE_SEARCH_INTERVAL=24 必须按小时注册（24h），严禁按分钟（24m）
	searchJob := findScheduledJob(t, app.Scheduler, scheduler.JobSubscribeSearch)
	if !strings.Contains(searchJob.Trigger, "24h0m0s") || strings.Contains(searchJob.Trigger, "24m0s") {
		t.Fatalf("默认 JobSubscribeSearch 应为 24h 间隔，实际 trigger=%q", searchJob.Trigger)
	}
	// 同时确认 SUBSCRIBE_RSS_INTERVAL 保持分钟单位（默认 30m）
	rssJob := findScheduledJob(t, app.Scheduler, scheduler.JobSubscribeRefresh)
	if !strings.Contains(rssJob.Trigger, "30m0s") {
		t.Fatalf("默认 JobSubscribeRefresh 应为 30m 间隔，实际 trigger=%q", rssJob.Trigger)
	}

	// 2. 热更新 72 / 168 / 0 / 24 小时
	cases := []struct {
		val      int
		wantTrig string
		disabled bool
	}{
		{72, "72h0m0s", false},
		{168, "168h0m0s", false},
		{0, "", true},
		{24, "24h0m0s", false},
	}
	for _, tc := range cases {
		if _, _, _, err := app.Config.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_SEARCH_INTERVAL": tc.val}); err != nil {
			t.Fatalf("UpdateEnv(%d) 失败: %v", tc.val, err)
		}
		applyBuiltinIntervalOverrideHot(
			ctx, app.Config, app.DB, app.Scheduler,
			scheduler.JobSubscribeSearch,
			"SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval",
			time.Hour,
		)
		jb := findScheduledJob(t, app.Scheduler, scheduler.JobSubscribeSearch)
		if tc.disabled {
			if jb.NextRunAt != nil || !isSubscribeSearchDisabled(ctx, app.Config, app.DB) {
				t.Fatalf("SUBSCRIBE_SEARCH_INTERVAL=0 热更新后应关闭定时补搜，实际 trigger=%q nextRun=%v", jb.Trigger, jb.NextRunAt)
			}
		} else {
			if !strings.Contains(jb.Trigger, tc.wantTrig) {
				t.Fatalf("SUBSCRIBE_SEARCH_INTERVAL=%d 热更新后期望包含 %q，实际 trigger=%q", tc.val, tc.wantTrig, jb.Trigger)
			}
			if isSubscribeSearchDisabled(ctx, app.Config, app.DB) {
				t.Fatalf("SUBSCRIBE_SEARCH_INTERVAL=%d 不应被判为关闭", tc.val)
			}
		}
	}
}

func TestSubscribeSearchInterval_LegacySubscribeSearchFalseCompat(t *testing.T) {
	ctx := context.Background()

	// 场景 A：首次从旧版 app.env 吸收 SUBSCRIBE_SEARCH=false（即使同时存在空的 SUBSCRIBE_SEARCH_INTERVAL=）
	tmpDirA := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDirA, "app.env"), []byte("SUBSCRIBE_SEARCH=false\nSUBSCRIBE_SEARCH_INTERVAL=\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appA, err := BuildApp(ctx, AppOptions{
		ConfigDir:      tmpDirA,
		EchoStderr:     false,
		DisablePlugins: true,
	})
	if err != nil {
		t.Fatalf("BuildApp(A) 失败: %v", err)
	}
	defer func() {
		if errs := RunDeterministicShutdown(appA.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("停机(A)失败: %v", errs)
		}
	}()

	// 启动即禁用时任务仍应以 Trigger=nil 注册（NextRunAt==nil），从而支持免重启热开启与手动触发
	jbA := findScheduledJob(t, appA.Scheduler, scheduler.JobSubscribeSearch)
	if jbA.NextRunAt != nil {
		t.Fatalf("旧版 app.env SUBSCRIBE_SEARCH=false 启动后应关闭定时补搜，实际 trigger=%q nextRun=%v", jbA.Trigger, jbA.NextRunAt)
	}
	if !isSubscribeSearchDisabled(ctx, appA.Config, appA.DB) {
		t.Fatal("旧版 app.env SUBSCRIBE_SEARCH=false 启动后 isSubscribeSearchDisabled 应为 true")
	}
	if proj, err := appA.Config.EnvProjection(ctx, true); err != nil {
		t.Fatalf("EnvProjection 失败: %v", err)
	} else if got := proj["SUBSCRIBE_SEARCH_INTERVAL"]; got != float64(0) && got != int64(0) && got != 0 {
		t.Fatalf("旧版 SUBSCRIBE_SEARCH=false 时 EnvProjection[SUBSCRIBE_SEARCH_INTERVAL] 应为 0，实际=%#v", got)
	}

	// 验证启动即禁用 -> 运行期热开启（免重启）能够真实激活 24h 触发器
	if _, _, _, err := appA.Config.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_SEARCH_INTERVAL": 24}); err != nil {
		t.Fatal(err)
	}
	applyBuiltinIntervalOverrideHot(
		ctx, appA.Config, appA.DB, appA.Scheduler,
		scheduler.JobSubscribeSearch,
		"SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval",
		time.Hour,
	)
	jbAEnabled := findScheduledJob(t, appA.Scheduler, scheduler.JobSubscribeSearch)
	if jbAEnabled.NextRunAt == nil || !strings.Contains(jbAEnabled.Trigger, "24h0m0s") {
		t.Fatalf("启动禁用后热开启应激活 24h0m0s 触发器，实际 trigger=%q nextRun=%v", jbAEnabled.Trigger, jbAEnabled.NextRunAt)
	}

	// 场景 B：已升级存量库中仅存在 Env:SUBSCRIBE_SEARCH=false（尚未写 Env:SUBSCRIBE_SEARCH_INTERVAL）
	tmpDirB := t.TempDir()
	appB, err := BuildApp(ctx, AppOptions{
		ConfigDir:      tmpDirB,
		EchoStderr:     false,
		DisablePlugins: true,
	})
	if err != nil {
		t.Fatalf("BuildApp(B) 失败: %v", err)
	}
	defer func() {
		if errs := RunDeterministicShutdown(appB.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("停机(B)失败: %v", errs)
		}
	}()
	if err := appB.DB.SetConfig(ctx, "Env:SUBSCRIBE_SEARCH", false); err != nil {
		t.Fatal(err)
	}
	if !isSubscribeSearchDisabled(ctx, appB.Config, appB.DB) {
		t.Fatal("存量库仅含 Env:SUBSCRIBE_SEARCH=false 时应判定定时补搜关闭")
	}
	if proj, err := appB.Config.EnvProjection(ctx, true); err != nil {
		t.Fatalf("EnvProjection(B) 失败: %v", err)
	} else if got := proj["SUBSCRIBE_SEARCH_INTERVAL"]; got != 0 && got != int64(0) && got != float64(0) {
		t.Fatalf("存量库仅含 Env:SUBSCRIBE_SEARCH=false 时 EnvProjection[SUBSCRIBE_SEARCH_INTERVAL] 应为 0，实际=%#v", got)
	}

	// 用户显式设置 SUBSCRIBE_SEARCH_INTERVAL=72 后重新启用并按 72h 调度
	if _, _, _, err := appB.Config.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_SEARCH_INTERVAL": 72}); err != nil {
		t.Fatal(err)
	}
	applyBuiltinIntervalOverrideHot(
		ctx, appB.Config, appB.DB, appB.Scheduler,
		scheduler.JobSubscribeSearch,
		"SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval",
		time.Hour,
	)
	jbB := findScheduledJob(t, appB.Scheduler, scheduler.JobSubscribeSearch)
	if isSubscribeSearchDisabled(ctx, appB.Config, appB.DB) || !strings.Contains(jbB.Trigger, "72h0m0s") {
		t.Fatalf("显式配置 72 后应覆盖旧开关并按 72h 调度，实际 trigger=%q", jbB.Trigger)
	}
}
