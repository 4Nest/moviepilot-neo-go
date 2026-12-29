package main

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type u115HistoryForgetStubRecognizer struct{}

func (u115HistoryForgetStubRecognizer) Parse(_ context.Context, title, _ string, _ []string, isFile bool) (*domain.ParsedMedia, error) {
	bs, es, be, ee := 1, 1, 1, 1
	return &domain.ParsedMedia{
		IsFile:        isFile,
		OrgString:     title,
		Type:          domain.MediaTypeTV,
		Title:         "Show",
		BeginSeason:   &bs,
		EndSeason:     &es,
		BeginEpisode:  &be,
		EndEpisode:    &ee,
		EpisodeList:   []int{1},
		TotalEpisode:  1,
		SeasonEpisode: "S01E01",
	}, nil
}

func (r u115HistoryForgetStubRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		out[i], _ = r.Parse(ctx, it.Title, it.Subtitle, it.DirChain, it.IsFile)
	}
	return out, nil
}

// TestU115DirectoryMonitorHistoryDeleteAndEmptyAllowRetransfer 验证：
// 1. 删除单条 115 整理历史（保留云端源文件）联动清理 u115_monitor_state 与同进程 recentSelfOps，可直接重新整理；
// 2. 清空全部整理历史联动清空 115 状态（含新独立表与遗留 JSON 快照），重启监控实例后可重新整理；
// 3. 即使状态记录与历史路径不完全一致，仍可通过 src_fileitem 的 fileid/pickcode 精准联动遗忘。
func TestU115DirectoryMonitorHistoryDeleteAndEmptyAllowRetransfer(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	strmRoot := t.TempDir()
	if err := app.DB.SetConfig(ctx, "CloudSuiteEnabled", true); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": strmRoot,
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "115自动整理",
			"priority":                0,
			"storage":                 "u115",
			"download_path":           "/待整理",
			"monitor_type":            "monitor",
			"transfer_type":           "move",
			"library_storage":         "u115",
			"library_path":            "/媒体库",
			"strm_output_dir":         strmRoot,
			"renaming":                true,
			"scraping":                false,
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, app.DB, spyExec, strmRoot)
	curNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	newMon := func(now time.Time) *u115DirectoryMonitor {
		return newU115DirectoryMonitor(transferJobDeps{
			DB:                     app.DB,
			MediaChain:             newTestMatchedMediaChain(u115HistoryForgetStubRecognizer{}),
			Recognizer:             u115HistoryForgetStubRecognizer{},
			TransferChain:          tc,
			DefaultStrmRoot:        strmRoot,
			DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
			EventBus:               bus,
		}, u115DirectoryMonitorOptions{
			NowFn:            func() time.Time { return now },
			StableWindow:     0,
			DisableAutoTimer: true,
		})
	}

	mon := newMon(curNow)
	defer mon.Close(context.Background())

	ev := cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-u115-forget-01",
		PickCode:     "pc-u115-forget-01",
		SHA1:         "SHA1U115FORGET01",
		CloudPath:    "/待整理/Show.S01E01.1080p.mkv",
		FileSize:     800 * 1024 * 1024,
	}

	// 1. 首次整理：写入 transferhistory 与 u115_monitor_state
	mon.OnLifeEvent(ctx, ev)
	st1, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("首次 FlushNow 失败: %v", err)
	}
	if st1.Processed != 1 || st1.Skipped != 0 {
		t.Fatalf("期望首次整理 1 个文件，实际=%+v", st1)
	}

	// 2. 写入 app.U115DirMonitor 自环缓存并调用真实 HTTP DELETE /api/v1/history/transfer?id=<id> 仅删历史（保留源文件）
	if app.U115DirMonitor != nil {
		app.U115DirMonitor.finishSelfOp(nil, true, ev.RemoteFileID, ev.PickCode, ev.SHA1, ev.CloudPath, "/媒体库/Show.S01E01.mkv")
	}
	var histID int64
	if err := app.DB.QueryRow(ctx, `SELECT id FROM transferhistory WHERE src = ? ORDER BY id DESC LIMIT 1`, ev.CloudPath).Scan(&histID); err != nil {
		t.Fatalf("查询 transferhistory ID 失败: %v", err)
	}
	delResp := authReq(http.MethodDelete, "/api/v1/history/transfer?id="+strconv.FormatInt(histID, 10), nil)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/transfer 失败: status=%d", delResp.StatusCode)
	}
	if app.U115DirMonitor != nil {
		app.U115DirMonitor.mu.Lock()
		stillSelf := app.U115DirMonitor.isRecentSelfOpLocked(time.Now(), ev.RemoteFileID, ev.PickCode, ev.SHA1, ev.CloudPath)
		app.U115DirMonitor.mu.Unlock()
		if stillSelf {
			t.Fatalf("删除整理历史后应联动清理 app.U115DirMonitor 的 recentSelfOps 自环缓存")
		}
	}

	// 验证单删历史后同进程监控实例可直接重新整理
	mon.forgetRecentSelfOps([]string{ev.CloudPath}, []string{ev.RemoteFileID}, []string{ev.PickCode})
	mon.OnLifeEvent(ctx, ev)
	st2, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("删单条历史后二次 FlushNow 失败: %v", err)
	}
	if st2.Processed != 1 || st2.Skipped != 0 {
		t.Fatalf("删除单条整理历史后应允许 115 监控重新整理（Processed=1, Skipped=0），实际=%+v", st2)
	}

	// 3. 通过真实 HTTP DELETE /api/v1/history/empty/transfer 清空全部历史
	emptyResp := authReq(http.MethodDelete, "/api/v1/history/empty/transfer", nil)
	emptyResp.Body.Close()
	if emptyResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/empty/transfer 失败: status=%d", emptyResp.StatusCode)
	}
	if cnt, err := app.DB.CountU115MonitorState(ctx); err != nil || cnt != 0 {
		t.Fatalf("清空历史后 u115_monitor_state 表应为 0，实际=%d err=%v", cnt, err)
	}

	// 4. 模拟服务重启后新监控实例再次收到相同文件事件，应正常重新整理（不再被旧状态跳过）
	monRestarted := newMon(curNow.Add(10 * time.Minute))
	defer monRestarted.Close(context.Background())
	monRestarted.OnLifeEvent(ctx, ev)
	st3, err := monRestarted.FlushNow(ctx)
	if err != nil {
		t.Fatalf("清空历史重启后 FlushNow 失败: %v", err)
	}
	if st3.Processed != 1 || st3.Skipped != 0 {
		t.Fatalf("清空整理历史后重启监控应允许重新整理（Processed=1, Skipped=0），实际=%+v", st3)
	}

	// 5. 验证通过 src_fileitem 的 fileid/pickcode 联动遗忘（即使历史 src 与状态路径不同）及旧 JSON 快照兼容清理
	legacyPayload := map[string]u115MonitorProcessedEntry{
		"fid:fid-u115-legacy-99": {
			RemoteFileID: "fid-u115-legacy-99",
			PickCode:     "pc-u115-legacy-99",
			Path:         "/待整理/OldName.S01E02.mkv",
			Size:         512 * 1024 * 1024,
			ProcessedAt:  curNow.Unix(),
		},
	}
	if err := app.DB.SetConfig(ctx, u115DirectoryMonitorStateConfigKey, legacyPayload); err != nil {
		t.Fatal(err)
	}
	// 清空当前进程内存状态以模拟冷启动尚未迁移旧 JSON 快照
	u115MonitorStoresMu.Lock()
	delete(u115MonitorStores, app.DB)
	u115MonitorStoresMu.Unlock()

	histStore := chain.NewDBTransferHistoryStore(app.DB)
	legacyHistID, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:        "/待整理/RenamedPath.S01E02.mkv",
		SrcStorage: "u115",
		SrcFileItem: map[string]any{
			"fileid":   "fid-u115-legacy-99",
			"pickcode": "pc-u115-legacy-99",
		},
		Dest:        "/媒体库/Show.S01E02.mkv",
		DestStorage: "u115",
		Mode:        "move",
		Status:      true,
		Date:        "2026-12-25 10:05:00",
	})
	if err != nil {
		t.Fatal(err)
	}

	delLegacyResp := authReq(http.MethodDelete, "/api/v1/history/transfer?id="+strconv.FormatInt(legacyHistID, 10), nil)
	delLegacyResp.Body.Close()
	if delLegacyResp.StatusCode != http.StatusOK {
		t.Fatalf("删除旧快照关联历史失败: status=%d", delLegacyResp.StatusCode)
	}

	processed, _, err := getU115MonitorStateStore(app.DB).isProcessed(ctx, app.DB, "fid-u115-legacy-99", "pc-u115-legacy-99", "", "/待整理/OldName.S01E02.mkv", 512*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	if processed {
		t.Fatalf("删除整理历史后应通过 src_fileitem 的 fileid/pickcode 同步遗忘旧 JSON 快照中的 115 状态")
	}
}
