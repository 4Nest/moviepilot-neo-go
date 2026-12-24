package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func setupIssue318MonitorEnv(t *testing.T) (context.Context, *App, func(method, path string, body any) *http.Response, string, string, transferJobDeps, func()) {
	t.Helper()
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)

	base := t.TempDir()
	watchDL := filepath.Join(base, "downloads", "watch")
	watchLib := filepath.Join(base, "library", "tv")
	if err := os.MkdirAll(watchDL, 0o755); err != nil {
		cleanup()
		t.Fatal(err)
	}
	if err := os.MkdirAll(watchLib, 0o755); err != nil {
		cleanup()
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "watch-tv",
			"priority":                0,
			"download_path":           watchDL,
			"library_storage":         "local",
			"library_path":            watchLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"overwrite_mode":          "always",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		cleanup()
		t.Fatal(err)
	}

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"sample show": {
					Type:   domain.MediaTypeTV,
					Title:  "Sample Show",
					Year:   "2026",
					TMDBID: 990318,
				},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       offlineMC,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
	}
	return ctx, app, authReq, watchDL, watchLib, tfDeps, cleanup
}

// TestIssue318_BackfillRespectsHistoryTimestamp 验证补录分支严格按历史成功时间比对：
// 1. 未建状态文件 mtime <= histAt + 2s：补录指纹并跳过本轮整理；
// 2. 未建状态文件同名同大小但 mtime > histAt + 2s（重下/覆盖更新）：不得补录跳过，必须触发本轮整理。
func TestIssue318_BackfillRespectsHistoryTimestamp(t *testing.T) {
	ctx, app, _, watchDL, watchLib, tfDeps, cleanup := setupIssue318MonitorEnv(t)
	defer cleanup()

	histAt := time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)
	payload := []byte("same-size-video-payload-v1")

	// 文件 A：mtime 落在 histAt + 1s（<= 2s 时钟容差内），应补录指纹并跳过
	oldFile := filepath.Join(watchDL, "Sample.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(oldFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	oldMtime := histAt.Add(1 * time.Second)
	if err := os.Chtimes(oldFile, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	// 文件 B：同名同大小，但 mtime 比历史成功时间晚 10 分钟（> 2s 容差），模拟重新下载覆盖且无旧指纹
	redownloadedFile := filepath.Join(watchDL, "Sample.Show.S01E02.1080p.mkv")
	if err := os.WriteFile(redownloadedFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	newerMtime := histAt.Add(10 * time.Minute)
	if err := os.Chtimes(redownloadedFile, newerMtime, newerMtime); err != nil {
		t.Fatal(err)
	}

	histStore := chain.NewDBTransferHistoryStore(app.DB)
	idOldA, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         oldFile,
		SrcStorage:  "local",
		Dest:        filepath.Join(watchLib, "Sample Show (2026)", "Season 01", filepath.Base(oldFile)),
		DestStorage: "local",
		Mode:        "copy",
		Status:      true,
		Date:        histAt.Format("2006-01-02 15:04:05"),
	})
	if err != nil {
		t.Fatal(err)
	}
	idOldB, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         redownloadedFile,
		SrcStorage:  "local",
		Dest:        filepath.Join(watchLib, "Sample Show (2026)", "Season 01", filepath.Base(redownloadedFile)),
		DestStorage: "local",
		Mode:        "copy",
		Status:      true,
		Date:        histAt.Format("2006-01-02 15:04:05"),
	})
	if err != nil {
		t.Fatal(err)
	}

	var out scheduler.JobOutcome
	scanNow := newerMtime.Add(2 * time.Minute)
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return scanNow },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("目录监控扫描失败: %v", err)
	}

	if !out.Changed {
		t.Fatalf("重下覆盖的文件应触发整理，不应被补录分支跳过: %+v", out)
	}
	if count, _ := out.Metrics["count"].(int); count != 1 {
		t.Fatalf("期望仅整理 1 个重下覆盖文件（旧文件跳过），实际 count=%v outcome=%+v", out.Metrics["count"], out)
	}

	// 验证状态表：文件 A 补录了旧 mtime 指纹，文件 B 写入了整理后的新指纹
	state, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatalf("读取目录监控状态失败: %v", err)
	}
	fpOld, okOld := state[db.NormalizeTransferSrcKey(oldFile)]
	if !okOld || fpOld.MtimeUnixNano != oldMtime.UnixNano() {
		t.Fatalf("文件 A 应已补录指纹，实际 ok=%v fp=%+v", okOld, fpOld)
	}
	fpNew, okNew := state[db.NormalizeTransferSrcKey(redownloadedFile)]
	if !okNew || fpNew.MtimeUnixNano != newerMtime.UnixNano() {
		t.Fatalf("文件 B 整理完成后应写入新指纹，实际 ok=%v fp=%+v", okNew, fpNew)
	}

	// 验证 transferhistory：文件 A 仍保留原旧记录 idOldA（未重整）；文件 B 已被新整理记录替换（id > idOldB），且目标库仅落盘 1 个文件
	var curIDA, curIDB int64
	if err := app.DB.QueryRow(ctx, `SELECT id FROM transferhistory WHERE src = ? AND status = ? ORDER BY id DESC LIMIT 1`, oldFile, true).Scan(&curIDA); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.QueryRow(ctx, `SELECT id FROM transferhistory WHERE src = ? AND status = ? ORDER BY id DESC LIMIT 1`, redownloadedFile, true).Scan(&curIDB); err != nil {
		t.Fatal(err)
	}
	if curIDA != idOldA {
		t.Fatalf("旧文件 A 不应被重整，历史 ID 应保持 %d，实际=%d", idOldA, curIDA)
	}
	if curIDB <= idOldB {
		t.Fatalf("重下覆盖文件 B 应写入新的整理历史（ID > %d），实际=%d", idOldB, curIDB)
	}
	var destFiles []string
	_ = filepath.WalkDir(watchLib, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".mkv" {
			destFiles = append(destFiles, p)
		}
		return nil
	})
	if len(destFiles) != 1 {
		t.Fatalf("期望目标库仅落盘 1 个重下覆盖文件，实际 files=%v", destFiles)
	}
}

// TestIssue318_ForgetterAndHistoryDeleteEnableRetransfer 验证：
// 1. ForgetProcessedPaths（单条/批量/未规范化路径）与 ClearProcessedState 同步更新内存与 DB 状态；
// 2. 通过真实 API DELETE /api/v1/history/transfer 删除整理历史后，目录监控指纹同步移除，再次扫描即可重新整理。
func TestIssue318_ForgetterAndHistoryDeleteEnableRetransfer(t *testing.T) {
	ctx, app, authReq, watchDL, _, tfDeps, cleanup := setupIssue318MonitorEnv(t)
	defer cleanup()

	f1 := filepath.Join(watchDL, "Sample.Show.S01E03.1080p.mkv")
	f2 := filepath.Join(watchDL, "Sample.Show.S01E04.1080p.mkv")
	f3 := filepath.Join(watchDL, "Sample.Show.S01E05.1080p.mkv")
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)
	for _, p := range []string{f1, f2, f3} {
		if err := os.WriteFile(p, []byte("episode-content-v1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, t0, t0); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 首次扫描，3 个文件全部整理并写入指纹
	var out1 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return t0.Add(2 * time.Minute) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out1 = o },
	}); err != nil {
		t.Fatalf("首次扫描失败: %v", err)
	}
	if count, _ := out1.Metrics["count"].(int); count != 3 {
		t.Fatalf("首次扫描期望整理 3 个文件，实际 count=%v", out1.Metrics["count"])
	}

	// 2. 查出 f1 的 transferhistory ID，通过真实 HTTP DELETE /api/v1/history/transfer 仅删历史记录
	var histID int64
	if err := app.DB.QueryRow(ctx, `SELECT id FROM transferhistory WHERE src = ? ORDER BY id DESC LIMIT 1`, f1).Scan(&histID); err != nil {
		t.Fatalf("查询 f1 历史记录 ID 失败: %v", err)
	}
	resp := authReq(http.MethodDelete, "/api/v1/history/transfer?id="+strconv.FormatInt(histID, 10), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/history/transfer 失败: status=%d", resp.StatusCode)
	}

	// 校验内存快照与持久化 DB 均已移除 f1，且 f2/f3 仍在
	memSnap, err := snapshotDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatalf("读取内存快照失败: %v", err)
	}
	diskSnap, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatalf("读取持久化状态失败: %v", err)
	}
	if _, ok := memSnap[db.NormalizeTransferSrcKey(f1)]; ok {
		t.Fatalf("删历史后内存状态应已移除 f1")
	}
	if _, ok := diskSnap[db.NormalizeTransferSrcKey(f1)]; ok {
		t.Fatalf("删历史后持久化状态应已移除 f1")
	}
	if _, ok := diskSnap[db.NormalizeTransferSrcKey(f2)]; !ok {
		t.Fatalf("删 f1 历史不应误删 f2 指纹")
	}

	// 3. 再次扫描：f1 必须被重新整理（即使 size/mtime 完全没变），f2/f3 保持跳过
	var out2 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return t0.Add(5 * time.Minute) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out2 = o },
	}); err != nil {
		t.Fatalf("删历史后再次扫描失败: %v", err)
	}
	if count, _ := out2.Metrics["count"].(int); count != 1 {
		t.Fatalf("删历史后再次扫描期望仅重整 f1（1 个），实际 count=%v", out2.Metrics["count"])
	}

	// 4. 批量 ForgetProcessedPaths（含多余斜杠未规范化路径）与 ClearProcessedState 验证
	forgetter := newDirectoryMonitorStateForgetter(app.DB)
	uncleanF2 := watchDL + string(filepath.Separator) + string(filepath.Separator) + filepath.Base(f2)
	if err := forgetter.ForgetProcessedPaths(ctx, []string{uncleanF2, f3}); err != nil {
		t.Fatalf("批量 ForgetProcessedPaths 失败: %v", err)
	}
	memAfterBatch, _ := snapshotDirectoryMonitorState(ctx, app.DB)
	diskAfterBatch, _ := loadDirectoryMonitorState(ctx, app.DB)
	for _, removed := range []string{f2, f3} {
		k := db.NormalizeTransferSrcKey(removed)
		if _, ok := memAfterBatch[k]; ok {
			t.Fatalf("批量清理后内存仍残留 %s", removed)
		}
		if _, ok := diskAfterBatch[k]; ok {
			t.Fatalf("批量清理后持久化仍残留 %s", removed)
		}
	}
	if _, ok := diskAfterBatch[db.NormalizeTransferSrcKey(f1)]; !ok {
		t.Fatalf("批量清理 f2/f3 不应误删 f1")
	}

	if err := forgetter.ClearProcessedState(ctx); err != nil {
		t.Fatalf("ClearProcessedState 失败: %v", err)
	}
	memAfterClear, _ := snapshotDirectoryMonitorState(ctx, app.DB)
	diskAfterClear, _ := loadDirectoryMonitorState(ctx, app.DB)
	if len(memAfterClear) != 0 || len(diskAfterClear) != 0 {
		t.Fatalf("ClearProcessedState 后内存与持久化均应为空，实际 mem=%d disk=%d", len(memAfterClear), len(diskAfterClear))
	}
}

// TestIssue318_ContradictoryFingerprintSelfHealBoundaries 验证自愈清理边界：
// 1. 正常指纹（mtime <= processed_at）、同秒纳秒截断指纹（mtime = processed_at + 900ms）、以及 ProcessedAt == 0 的存量旧指纹绝不误清；
// 2. 自相矛盾指纹（ProcessedAt > 0 且 mtime > processed_at + 5s）自动清理并恢复整理。
func TestIssue318_ContradictoryFingerprintSelfHealBoundaries(t *testing.T) {
	ctx, app, _, watchDL, _, tfDeps, cleanup := setupIssue318MonitorEnv(t)
	defer cleanup()

	baseTime := time.Date(2026, 12, 22, 10, 0, 0, 0, time.Local)
	fNormal := filepath.Join(watchDL, "Sample.Show.S01E06.1080p.mkv")
	fSubSec := filepath.Join(watchDL, "Sample.Show.S01E07.1080p.mkv")
	fLegacyZero := filepath.Join(watchDL, "Sample.Show.S01E08.1080p.mkv")
	fContradict := filepath.Join(watchDL, "Sample.Show.S01E09.1080p.mkv")

	writeWithTime := func(p string, mt time.Time) os.FileInfo {
		t.Helper()
		if err := os.WriteFile(p, []byte("self-heal-test-payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}

	infoNormal := writeWithTime(fNormal, baseTime)
	infoSubSec := writeWithTime(fSubSec, baseTime.Add(900*time.Millisecond))
	infoLegacyZero := writeWithTime(fLegacyZero, baseTime)
	infoContradict := writeWithTime(fContradict, baseTime.Add(60*time.Second))

	seed := map[string]directoryMonitorFileFingerprint{
		db.NormalizeTransferSrcKey(fNormal): {
			Path:          fNormal,
			Size:          infoNormal.Size(),
			MtimeUnixNano: infoNormal.ModTime().UnixNano(),
			ProcessedAt:   baseTime.Add(10 * time.Second).Unix(),
		},
		db.NormalizeTransferSrcKey(fSubSec): {
			Path:          fSubSec,
			Size:          infoSubSec.Size(),
			MtimeUnixNano: infoSubSec.ModTime().UnixNano(),
			ProcessedAt:   baseTime.Unix(), // 同秒截断，差值 < 1s，属正常指纹
		},
		db.NormalizeTransferSrcKey(fLegacyZero): {
			Path:          fLegacyZero,
			Size:          infoLegacyZero.Size(),
			MtimeUnixNano: infoLegacyZero.ModTime().UnixNano(),
			ProcessedAt:   0, // 存量旧数据，严禁误清触发全量重整
		},
		db.NormalizeTransferSrcKey(fContradict): {
			Path:          fContradict,
			Size:          infoContradict.Size(),
			MtimeUnixNano: infoContradict.ModTime().UnixNano(), // 比 ProcessedAt 晚 60s -> 自相矛盾
			ProcessedAt:   baseTime.Unix(),
		},
	}
	if err := saveDirectoryMonitorState(ctx, app.DB, seed); err != nil {
		t.Fatalf("预置目录监控状态失败: %v", err)
	}

	scanNow := baseTime.Add(5 * time.Minute)
	var out scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return scanNow },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("自愈扫描失败: %v", err)
	}

	if count, _ := out.Metrics["count"].(int); count != 1 {
		t.Fatalf("期望仅自愈重整 1 个矛盾指纹文件（其余 3 个正常/旧指纹绝不误触），实际 count=%v outcome=%+v", out.Metrics["count"], out)
	}

	after, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatalf("加载扫描后状态失败: %v", err)
	}
	// 正常与旧数据指纹保持原值不变
	if got := after[db.NormalizeTransferSrcKey(fLegacyZero)]; got.ProcessedAt != 0 {
		t.Fatalf("ProcessedAt==0 的存量旧指纹不应被修改或清理，实际=%+v", got)
	}
	if got := after[db.NormalizeTransferSrcKey(fNormal)]; got.ProcessedAt != baseTime.Add(10*time.Second).Unix() {
		t.Fatalf("正常指纹不应被修改，实际=%+v", got)
	}
	if got := after[db.NormalizeTransferSrcKey(fSubSec)]; got.ProcessedAt != baseTime.Unix() {
		t.Fatalf("同秒截断正常指纹不应被误清，实际=%+v", got)
	}
	// 自相矛盾指纹重整后刷新为有效的 ProcessedAt
	healed := after[db.NormalizeTransferSrcKey(fContradict)]
	if healed.ProcessedAt != scanNow.Unix() {
		t.Fatalf("矛盾指纹自愈重整后应更新 ProcessedAt=%d，实际=%+v", scanNow.Unix(), healed)
	}
	if isContradictoryDirectoryMonitorFingerprint(healed) {
		t.Fatalf("重整后的指纹不应再处于自相矛盾状态: %+v", healed)
	}
	_ = fmt.Sprintf("verified %d entries", len(after))
}
