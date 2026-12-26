package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

// TestBatch4D_R17_01_HotReloadRespectsSchedulerDisabledJobs 验证 H20-R17-01：
// 1. 当内置任务位于 SchedulerDisabledJobs 暂停名单时，applyBuiltinIntervalOverrideHot 与 applySiteNetworkConfig
//    热重载更新间隔或站点网络策略不得误启该任务，且应静默更新其 defaultTrigger 供下次手动启用生效；
// 2. 不在 SchedulerDisabledJobs 中、仅因间隔=0 禁用的任务，改回正间隔后仍可正常自动恢复启用。
func TestBatch4D_R17_01_HotReloadRespectsSchedulerDisabledJobs(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "r17_01.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(&config.BootstrapConfig{ProjectName: "MoviePilot"}, database)
	sched := scheduler.New(scheduler.Options{})
	defer sched.Stop(ctx)

	initTrig, err := scheduler.NewIntervalTrigger(30*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	noop := func(context.Context, scheduler.ProgressReporter) error { return nil }
	for _, jobID := range []string{
		scheduler.JobCookieCloud,
		scheduler.JobSubscribeRefresh,
		scheduler.JobSiteMessageCheck,
		scheduler.JobSubscribeSearch,
	} {
		if err := sched.Register(scheduler.JobConfig{
			ID:             jobID,
			Name:           jobID,
			Trigger:        initTrig,
			DefaultTrigger: initTrig,
			Fn:             noop,
		}); err != nil {
			t.Fatalf("Register %s failed: %v", jobID, err)
		}
	}

	// 将 cookiecloud、subscribe_refresh、site_message_check 显式暂停并写入 SchedulerDisabledJobs
	for _, jobID := range []string{
		scheduler.JobCookieCloud,
		scheduler.JobSubscribeRefresh,
		scheduler.JobSiteMessageCheck,
	} {
		if !sched.SetJobEnabled(jobID, false) {
			t.Fatalf("SetJobEnabled(%s, false) failed", jobID)
		}
		if err := api.SetSchedulerJobDisabled(ctx, database, jobID, true); err != nil {
			t.Fatalf("SetSchedulerJobDisabled(%s) failed: %v", jobID, err)
		}
	}

	// 热更新间隔与 SiteNetwork 配置
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{
		"COOKIECLOUD_INTERVAL":   90,
		"SUBSCRIBE_RSS_INTERVAL": 120,
		"SITE_MESSAGE_INTERVAL":  45,
	}); err != nil {
		t.Fatalf("UpdateEnv failed: %v", err)
	}
	if err := database.SetConfig(ctx, "SiteNetwork", map[string]any{
		"site_message_enabled":  true,
		"site_message_interval": 45,
	}); err != nil {
		t.Fatalf("SetConfig SiteNetwork failed: %v", err)
	}

	applyBuiltinIntervalOverrideHot(ctx, cfgMgr, database, sched, scheduler.JobCookieCloud, "COOKIECLOUD_INTERVAL", "", "", time.Minute)
	applyBuiltinIntervalOverrideHot(ctx, cfgMgr, database, sched, scheduler.JobSubscribeRefresh, "SUBSCRIBE_RSS_INTERVAL", "", "subscribe_rss_interval", time.Minute)
	applySiteNetworkConfig(ctx, database, cfgMgr, nil, sched)

	// 三个被手动暂停的任务必须全部保持禁用态
	for _, jobID := range []string{
		scheduler.JobCookieCloud,
		scheduler.JobSubscribeRefresh,
		scheduler.JobSiteMessageCheck,
	} {
		if sched.IsJobEnabled(jobID) {
			t.Fatalf("热重载后已禁用任务 %s 不应被误启", jobID)
		}
	}

	// 手动重新启用后，应立即使用热更新后的新间隔触发器（90m / 120m / 45m）
	wantTriggers := map[string]string{
		scheduler.JobCookieCloud:      "1h30m0s",
		scheduler.JobSubscribeRefresh: "2h0m0s",
		scheduler.JobSiteMessageCheck: "45m0s",
	}
	for jobID, wantSub := range wantTriggers {
		if !sched.SetJobEnabled(jobID, true) {
			t.Fatalf("重新启用 %s 失败", jobID)
		}
		jb := findScheduledJob(t, sched, jobID)
		if !strings.Contains(jb.Trigger, wantSub) {
			t.Fatalf("重新启用 %s 后应使用新间隔触发器 %q，实际=%q", jobID, wantSub, jb.Trigger)
		}
	}

	// 对照组：subscribe_search 不在 SchedulerDisabledJobs 中，因间隔=0 禁用后再改回 12h 应自动恢复启用
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_SEARCH_INTERVAL": 0}); err != nil {
		t.Fatal(err)
	}
	applyBuiltinIntervalOverrideHot(ctx, cfgMgr, database, sched, scheduler.JobSubscribeSearch, "SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval", time.Hour)
	if sched.IsJobEnabled(scheduler.JobSubscribeSearch) {
		t.Fatal("SUBSCRIBE_SEARCH_INTERVAL=0 应关闭定时补搜")
	}
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"SUBSCRIBE_SEARCH_INTERVAL": 12}); err != nil {
		t.Fatal(err)
	}
	applyBuiltinIntervalOverrideHot(ctx, cfgMgr, database, sched, scheduler.JobSubscribeSearch, "SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval", time.Hour)
	if !sched.IsJobEnabled(scheduler.JobSubscribeSearch) {
		t.Fatal("未在 SchedulerDisabledJobs 中的任务改回正间隔后应自动恢复启用")
	}
}
