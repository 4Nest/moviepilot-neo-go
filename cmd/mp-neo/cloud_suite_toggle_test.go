package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestCloudSuiteMasterSwitch_GatesOfflineSyncLifeEventAndSyncDelete(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "cloud_suite.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	// 1. 默认未配置时保持 true（向下兼容已有云盘/STRM 用户）
	if !api.IsCloudSuiteEnabled(ctx, database) {
		t.Fatalf("默认未设置 CloudSuiteEnabled 时应为 true")
	}

	// 2. 关闭总开关后：IsCloudSuiteEnabled=false，离线同步安静跳过，LifeEvent 不写 STRM，同步删除策略停用
	if err := database.SetConfig(ctx, api.CloudSuiteEnabledKey, false); err != nil {
		t.Fatalf("写入 CloudSuiteEnabled=false 失败: %v", err)
	}
	if api.IsCloudSuiteEnabled(ctx, database) {
		t.Fatalf("写入 false 后 IsCloudSuiteEnabled 应为 false")
	}

	// 2a. 离线同步任务在总开关关闭时安静跳过（0 API 调用）
	sched := scheduler.New(scheduler.Options{})
	if err := sched.Register(scheduler.JobConfig{
		ID:   scheduler.JobCloud115OfflineSync,
		Name: "115 离线同步测试",
		Fn: func(jobCtx context.Context, report scheduler.ProgressReporter) error {
			return runCloud115OfflineSyncJob(jobCtx, offlineSyncJobDeps{
				Transfer: transferJobDeps{DB: database},
			}, report)
		},
	}); err != nil {
		t.Fatalf("注册离线同步测试任务失败: %v", err)
	}
	res := sched.RunNow(ctx, scheduler.JobCloud115OfflineSync)
	if res.Err != nil || res.Status != "success" {
		t.Fatalf("总开关关闭时离线同步应安静成功跳过: %+v", res)
	}
	recs, err := sched.JobHistory(ctx, scheduler.JobCloud115OfflineSync, 5)
	if err != nil || len(recs) == 0 || !recs[0].Success {
		t.Fatalf("期望离线同步记录成功跳过历史，实际 err=%v recs=%+v", err, recs)
	}

	// 2b. LifeEvent 监听在总开关关闭时不写入 STRM
	strmRoot := filepath.Join(tmpDir, "strm")
	bus := eventbus.New(4)
	writer := strm.NewWriter(strm.WriterConfig{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		},
		RedirectBaseURL: "http://127.0.0.1:8097",
		Store:           database,
	})
	unsub := bindCloudLifeEventToStrm(bus, database, strmRoot, "http://127.0.0.1:8097", writer, nil)
	defer unsub()

	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid123456",
		CloudPath:    "/media/Movies/Demo (2025)/Demo (2025).mkv",
		PickCode:     "pc123456",
	})
	time.Sleep(60 * time.Millisecond)
	if rows, _ := database.ListStrmByPathPrefix(ctx, strmRoot); len(rows) != 0 {
		t.Fatalf("总开关关闭时 LifeEvent 不应写入 STRM，实际写入 %d 条", len(rows))
	}

	// 2c. 同步删除策略在总开关关闭时被强制置为未启用，重开后恢复原配置
	if err := database.SetConfig(ctx, api.SyncDeleteConfigKey, map[string]any{
		"enabled": true,
		"mode":    "confirm",
	}); err != nil {
		t.Fatalf("写入 SyncDeleteConfig 失败: %v", err)
	}
	webhookProc := &mediaserver.WebhookProcessor{}
	syncStrmPathGuardsAndDeletePolicy(ctx, database, tmpDir, dbPath, strmRoot, "http://127.0.0.1:8097", writer, webhookProc)
	if webhookProc.DeleteConfirmEnabled {
		t.Fatalf("总开关关闭时同步删除策略应停用")
	}

	// 3. 重新开启总开关后，同步删除策略自动恢复为启用（原始配置未丢失）
	if err := database.SetConfig(ctx, api.CloudSuiteEnabledKey, true); err != nil {
		t.Fatalf("写入 CloudSuiteEnabled=true 失败: %v", err)
	}
	syncStrmPathGuardsAndDeletePolicy(ctx, database, tmpDir, dbPath, strmRoot, "http://127.0.0.1:8097", writer, webhookProc)
	if !webhookProc.DeleteConfirmEnabled {
		t.Fatalf("重新开启总开关后同步删除策略应自动恢复启用")
	}
}
