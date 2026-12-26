package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type issue368ToggleLocalExec struct {
	mu       sync.Mutex
	failErr  error
	attempts atomic.Int32
	delegate *localTransferExecutor
}

func (e *issue368ToggleLocalExec) SetFail(err error) {
	e.mu.Lock()
	e.failErr = err
	e.mu.Unlock()
}

func (e *issue368ToggleLocalExec) Attempts() int32 {
	return e.attempts.Load()
}

func (e *issue368ToggleLocalExec) TransferLocal(ctx context.Context, srcPath, destPath string, mode chain.TransferMode) error {
	e.attempts.Add(1)
	e.mu.Lock()
	err := e.failErr
	e.mu.Unlock()
	if err != nil {
		return err
	}
	return e.delegate.TransferLocal(ctx, srcPath, destPath, mode)
}

type issue368SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *issue368SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *issue368SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *issue368SyncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func setupIssue368MonitorEnv(t *testing.T) (
	ctx context.Context,
	app *App,
	watchDL string,
	watchLib string,
	exec *issue368ToggleLocalExec,
	tfDeps transferJobDeps,
	logBuf *issue368SyncBuffer,
	failedNotifyCount *atomic.Int32,
	cleanup func(),
) {
	t.Helper()
	ctx = context.Background()
	app, _, _, appCleanup := newTestAppAndAuth(t)

	base := t.TempDir()
	watchDL = filepath.Join(base, "downloads", "watch")
	watchLib = filepath.Join(base, "library", "tv")
	if err := os.MkdirAll(watchDL, 0o755); err != nil {
		appCleanup()
		t.Fatal(err)
	}
	if err := os.MkdirAll(watchLib, 0o755); err != nil {
		appCleanup()
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "watch-tv-issue368",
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
		appCleanup()
		t.Fatal(err)
	}

	exec = &issue368ToggleLocalExec{
		delegate: &localTransferExecutor{
			configDir: app.Bootstrap.ConfigDir,
		},
	}

	logBuf = &issue368SyncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	failedNotifyCount = &atomic.Int32{}
	unsubFail := app.Bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, _ domain.Event) {
		failedNotifyCount.Add(1)
	})

	customTC := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: watchLib},
		LocalExec:    exec,
		HistoryStore: chain.NewDBTransferHistoryStore(app.DB),
		Events:       app.Bus,
		Logger:       logger,
	})

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"sample show": {
					Type:   domain.MediaTypeTV,
					Title:  "Sample Show",
					Year:   "2026",
					TMDBID: 990368,
				},
			},
		},
	)

	tfDeps = transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       offlineMC,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    customTC,
		EventBus:         app.Bus,
		Logger:           logger,
		DefaultMediaRoot: watchLib,
	}

	cleanup = func() {
		unsubFail()
		customTC.Close()
		appCleanup()
	}
	return ctx, app, watchDL, watchLib, exec, tfDeps, logBuf, failedNotifyCount, cleanup
}

// TestIssue368_FailureBackoffScheduleAndErrorTruncation 验证退避阶梯封顶与 UTF-8 多字节安全截断。
func TestIssue368_FailureBackoffScheduleAndErrorTruncation(t *testing.T) {
	cases := []struct {
		failedCount int
		want        time.Duration
	}{
		{0, 2 * time.Minute},
		{1, 2 * time.Minute},
		{2, 8 * time.Minute},
		{3, 30 * time.Minute},
		{4, 2 * time.Hour},
		{5, 12 * time.Hour},
		{6, 12 * time.Hour},
		{99, 12 * time.Hour},
	}
	for _, tc := range cases {
		if got := directoryMonitorFailureBackoff(tc.failedCount); got != tc.want {
			t.Fatalf("failedCount=%d: 期望退避 %v，实际=%v", tc.failedCount, tc.want, got)
		}
	}

	// 验证首尾空白修整与 UTF-8 多字节 rune 安全截断（含中文与 Emoji）
	if got := truncateDirectoryMonitorError("   \t\n  ", directoryMonitorMaxLastErrorRunes); got != "" {
		t.Fatalf("纯空白错误应截断为空字符串，实际=%q", got)
	}
	short := "  写入目标文件失败: input/output error  "
	if got := truncateDirectoryMonitorError(short, directoryMonitorMaxLastErrorRunes); got != "写入目标文件失败: input/output error" {
		t.Fatalf("短错误应仅修整首尾空白，实际=%q", got)
	}

	longUTF8 := "  " + strings.Repeat("磁盘配额耗尽⚠️测试", 40) + "  "
	truncated := truncateDirectoryMonitorError(longUTF8, directoryMonitorMaxLastErrorRunes)
	if !utf8.ValidString(truncated) {
		t.Fatalf("截断结果出现非法 UTF-8 字节序列: %q", truncated)
	}
	if rc := utf8.RuneCountInString(truncated); rc != directoryMonitorMaxLastErrorRunes {
		t.Fatalf("超长 UTF-8 错误应截断至 %d rune，实际=%d", directoryMonitorMaxLastErrorRunes, rc)
	}
	if !strings.HasSuffix(truncated, "…") {
		t.Fatalf("超长截断结果应以省略号结尾，实际=%q", truncated)
	}
}

// TestIssue368_DirectoryMonitorBackoffLifecycleAndNotifyDedup 端到端验证：
// 1. 首次失败：写入退避指纹（failed_count=1, next_retry_at=+2m, last_error 非空），发送 1 次失败通知；
// 2. 退避未到期：直接跳过（backoff_skipped=1, failed=0, count=0），不重投、不发通知、输出摘要日志；
// 3. 退避到期后再次失败：退避升级（failed_count=2, next_retry_at=+8m）且抑制重复失败通知；
// 4. 继续升级验证 30m -> 2h -> 12h 封顶且持续抑制通知；
// 5. 退避到期后故障恢复并成功整理：指纹恢复稳态归零（failed_count=0, next_retry_at=0, last_error=""），后续扫描稳态跳过。
func TestIssue368_DirectoryMonitorBackoffLifecycleAndNotifyDedup(t *testing.T) {
	ctx, app, watchDL, watchLib, exec, tfDeps, logBuf, failedNotifyCount, cleanup := setupIssue368MonitorEnv(t)
	defer cleanup()

	fileTime := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	srcFile := filepath.Join(watchDL, "Sample.Show.S01E09.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("episode-09-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcFile, fileTime, fileTime); err != nil {
		t.Fatal(err)
	}
	srcKey := db.NormalizeTransferSrcKey(srcFile)

	exec.SetFail(errors.New("write target failed: input/output error"))

	runAt := func(ts time.Time) scheduler.JobOutcome {
		t.Helper()
		var out scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:        func() time.Time { return ts },
			StableWindow: 30 * time.Second,
			OnOutcome:    func(o scheduler.JobOutcome) { out = o },
		}); err != nil {
			t.Fatalf("目录监控运行失败 @ %v: %v", ts, err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = app.Bus.WaitIdle(waitCtx)
		cancel()
		return out
	}

	// 第 1 轮：首次失败 -> 写退避指纹（2m）+ 发送首次失败通知
	t1 := fileTime.Add(1 * time.Minute)
	out1 := runAt(t1)
	if failed, _ := out1.Metrics["failed"].(int); failed != 1 {
		t.Fatalf("第 1 轮期望 failed=1，实际 outcome=%+v", out1)
	}
	if exec.Attempts() != 1 {
		t.Fatalf("第 1 轮期望执行 1 次整理，实际=%d", exec.Attempts())
	}
	if failedNotifyCount.Load() != 1 {
		t.Fatalf("首次失败必须发送 1 次失败通知，实际=%d", failedNotifyCount.Load())
	}
	state1, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatal(err)
	}
	fp1, ok := state1[srcKey]
	if !ok || fp1.FailedCount != 1 || fp1.NextRetryAt != t1.Add(2*time.Minute).Unix() || !strings.Contains(fp1.LastError, "input/output error") {
		t.Fatalf("首次失败指纹不符合预期: ok=%v fp=%+v", ok, fp1)
	}
	if !strings.Contains(logBuf.String(), "failed_count=1") || !strings.Contains(logBuf.String(), "next_retry_at=") {
		t.Fatalf("单文件失败日志应包含 failed_count 与 next_retry_at，实际日志=%s", logBuf.String())
	}

	// 第 2 轮：退避未到期（t1 + 1m < t1 + 2m）-> 直接跳过，不重投、不发通知、汇总含 backoff_skipped
	logBuf.Reset()
	t2 := t1.Add(1 * time.Minute)
	out2 := runAt(t2)
	if bs, _ := out2.Metrics["backoff_skipped"].(int); bs != 1 {
		t.Fatalf("退避未到期应递增 backoff_skipped=1，实际 outcome=%+v", out2)
	}
	if failed, _ := out2.Metrics["failed"].(int); failed != 0 {
		t.Fatalf("退避未到期不应再次计入 failed，实际 outcome=%+v", out2)
	}
	if count, _ := out2.Metrics["count"].(int); count != 0 {
		t.Fatalf("退避未到期 count 应为 0，实际 outcome=%+v", out2)
	}
	if exec.Attempts() != 1 {
		t.Fatalf("退避未到期不应重投整理，实际 attempts=%d", exec.Attempts())
	}
	if failedNotifyCount.Load() != 1 {
		t.Fatalf("退避未到期不应发送通知，实际=%d", failedNotifyCount.Load())
	}
	if !strings.Contains(out2.Summary, "失败退避") || !strings.Contains(logBuf.String(), "backoff_skipped=1") {
		t.Fatalf("全轮退避跳过应输出清晰摘要与日志，summary=%q logs=%s", out2.Summary, logBuf.String())
	}

	// 第 3~6 轮：退避到期后连续再次失败 -> 验证 8m -> 30m -> 2h -> 12h 升级，且全程抑制重复失败通知
	expectedSteps := []struct {
		at          time.Time
		wantCount   int
		wantBackoff time.Duration
	}{
		{t1.Add(2 * time.Minute), 2, 8 * time.Minute},
		{t1.Add(10 * time.Minute), 3, 30 * time.Minute},
		{t1.Add(40 * time.Minute), 4, 2 * time.Hour},
		{t1.Add(160 * time.Minute), 5, 12 * time.Hour},
	}
	prevAttempts := exec.Attempts()
	for _, step := range expectedSteps {
		out := runAt(step.at)
		if failed, _ := out.Metrics["failed"].(int); failed != 1 {
			t.Fatalf("第 %d 次重试失败期望 failed=1，实际 outcome=%+v", step.wantCount, out)
		}
		prevAttempts++
		if exec.Attempts() != prevAttempts {
			t.Fatalf("第 %d 次重试期望 attempts=%d，实际=%d", step.wantCount, prevAttempts, exec.Attempts())
		}
		if failedNotifyCount.Load() != 1 {
			t.Fatalf("退避重试再次失败应抑制重复通知（保持 1 次），实际=%d", failedNotifyCount.Load())
		}
		st, lerr := loadDirectoryMonitorState(ctx, app.DB)
		if lerr != nil {
			t.Fatal(lerr)
		}
		fp := st[srcKey]
		if fp.FailedCount != step.wantCount || fp.NextRetryAt != step.at.Add(step.wantBackoff).Unix() {
			t.Fatalf("第 %d 次失败退避状态不符: fp=%+v wantRetry=%d", step.wantCount, fp, step.at.Add(step.wantBackoff).Unix())
		}
	}

	// 故障恢复后，第 5 次失败退避到期（+12h）放行并成功整理 -> 指纹恢复稳态归零
	exec.SetFail(nil)
	tRecover := t1.Add(160*time.Minute + 12*time.Hour)
	outRecover := runAt(tRecover)
	if count, _ := outRecover.Metrics["count"].(int); count != 1 {
		t.Fatalf("退避到期恢复后期望成功整理 1 个文件，实际 outcome=%+v", outRecover)
	}
	stAfter, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatal(err)
	}
	fpSettled, ok := stAfter[srcKey]
	if !ok || fpSettled.FailedCount != 0 || fpSettled.NextRetryAt != 0 || fpSettled.LastError != "" || fpSettled.ProcessedAt != tRecover.Unix() {
		t.Fatalf("整理成功后指纹应恢复稳态归零，实际 ok=%v fp=%+v", ok, fpSettled)
	}

	// 验证稳态归零后目标库已落盘，且后续扫描维持稳态跳过（不重投、backoff_skipped=0）
	var destCount int
	_ = filepath.WalkDir(watchLib, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".mkv" {
			destCount++
		}
		return nil
	})
	if destCount != 1 {
		t.Fatalf("期望目标库落盘 1 个文件，实际=%d", destCount)
	}
	attemptsBeforeSteady := exec.Attempts()
	outSteady := runAt(tRecover.Add(5 * time.Minute))
	if exec.Attempts() != attemptsBeforeSteady {
		t.Fatalf("稳态指纹后续扫描不应重投，实际 attempts=%d", exec.Attempts())
	}
	if bs, _ := outSteady.Metrics["backoff_skipped"].(int); bs != 0 {
		t.Fatalf("稳态跳过不应计入 backoff_skipped，实际=%d", bs)
	}
}

// TestIssue368_FileChangeDuringBackoffResetsAndRetries 验证退避期间文件 mtime 或 size 变化时：
// 立即绕过退避放行重试，且重置退避计数（若仍失败计数回 1 并恢复首次失败通知）。
func TestIssue368_FileChangeDuringBackoffResetsAndRetries(t *testing.T) {
	ctx, app, watchDL, _, exec, tfDeps, _, failedNotifyCount, cleanup := setupIssue368MonitorEnv(t)
	defer cleanup()

	baseTime := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	srcFile := filepath.Join(watchDL, "Sample.Show.S01E10.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("payload-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcFile, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}
	srcKey := db.NormalizeTransferSrcKey(srcFile)

	exec.SetFail(errors.New("temporary write error"))

	runAt := func(ts time.Time) scheduler.JobOutcome {
		t.Helper()
		var out scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:        func() time.Time { return ts },
			StableWindow: 30 * time.Second,
			OnOutcome:    func(o scheduler.JobOutcome) { out = o },
		}); err != nil {
			t.Fatalf("目录监控运行失败: %v", err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = app.Bus.WaitIdle(waitCtx)
		cancel()
		return out
	}

	// 首次失败（t0+1m）-> 退避至 t0+3m；到期后二次失败（t0+3m）-> FailedCount=2，退避至 t0+11m
	_ = runAt(baseTime.Add(1 * time.Minute))
	_ = runAt(baseTime.Add(3 * time.Minute))
	if failedNotifyCount.Load() != 1 {
		t.Fatalf("二次同指纹失败应抑制通知，期望=1，实际=%d", failedNotifyCount.Load())
	}

	// 场景 A：仍在 8m 退避期内（t0+5m），仅改变 mtime（同 size）-> 必须立即放行且重置退避计数回 1，并恢复发送首次失败通知
	newMtime := baseTime.Add(4 * time.Minute)
	if err := os.Chtimes(srcFile, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}
	tMtimeScan := baseTime.Add(5 * time.Minute)
	outMtime := runAt(tMtimeScan)
	if failed, _ := outMtime.Metrics["failed"].(int); failed != 1 {
		t.Fatalf("mtime 变更应在退避期内立即放行重试，实际 outcome=%+v", outMtime)
	}
	if failedNotifyCount.Load() != 2 {
		t.Fatalf("mtime 变更视为新文件，首次失败应恢复发送通知（总计=2），实际=%d", failedNotifyCount.Load())
	}
	stA, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatal(err)
	}
	if fp := stA[srcKey]; fp.FailedCount != 1 || fp.NextRetryAt != tMtimeScan.Add(2*time.Minute).Unix() {
		t.Fatalf("mtime 变更后失败计数应重置为 1、退避重置为 2m，实际 fp=%+v", fp)
	}

	// 场景 B：再次处于 2m 退避期内（t0+6m），改变文件 size 并恢复执行成功 -> 立即放行整理并归零稳态
	exec.SetFail(nil)
	if err := os.WriteFile(srcFile, []byte("payload-v2-larger-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcFile, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}
	tSizeScan := baseTime.Add(6 * time.Minute)
	outSize := runAt(tSizeScan)
	if count, _ := outSize.Metrics["count"].(int); count != 1 {
		t.Fatalf("size 变更应在退避期内立即放行并整理成功，实际 outcome=%+v", outSize)
	}
	stB, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatal(err)
	}
	if fp := stB[srcKey]; fp.FailedCount != 0 || fp.NextRetryAt != 0 || fp.LastError != "" {
		t.Fatalf("size 变更整理成功后应写回干净稳态指纹，实际 fp=%+v", fp)
	}
}

// TestIssue368_SelfHealPruneAndLegacyJSONCompat 验证：
// 1. 自愈逻辑不误删处于失败退避态的指纹（即使 mtime 晚于 processed_at + 5s）；
// 2. 缺失文件裁剪保留存活退避条目、准确裁剪已从磁盘删除的退避条目；
// 3. 旧版 4 字段 JSON 反序列化后被识别为稳态成功指纹，正常跳过不误重整。
func TestIssue368_SelfHealPruneAndLegacyJSONCompat(t *testing.T) {
	ctx, app, watchDL, _, exec, tfDeps, _, _, cleanup := setupIssue368MonitorEnv(t)
	defer cleanup()

	baseTime := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)

	// 文件 1：旧版 4 字段 JSON 稳态指纹
	legacyFile := filepath.Join(watchDL, "Sample.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(legacyFile, []byte("legacy-settled-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacyFile, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}
	legacyInfo, err := os.Stat(legacyFile)
	if err != nil {
		t.Fatal(err)
	}

	// 文件 2：存活退避中指纹，且刻意构造 mtime > processed_at + 60s 测试自愈绝不误清退避指纹
	backoffAliveFile := filepath.Join(watchDL, "Sample.Show.S01E02.1080p.mkv")
	if err := os.WriteFile(backoffAliveFile, []byte("backoff-alive-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	skewMtime := baseTime.Add(60 * time.Second)
	if err := os.Chtimes(backoffAliveFile, skewMtime, skewMtime); err != nil {
		t.Fatal(err)
	}
	backoffAliveInfo, err := os.Stat(backoffAliveFile)
	if err != nil {
		t.Fatal(err)
	}

	// 文件 3：磁盘已删除的退避条目（应被缺失裁剪安全清理）
	backoffDeletedFile := filepath.Join(watchDL, "Sample.Show.S01E03.1080p.mkv")

	scanNow := baseTime.Add(5 * time.Minute)
	legacyKey := db.NormalizeTransferSrcKey(legacyFile)
	aliveKey := db.NormalizeTransferSrcKey(backoffAliveFile)
	deletedKey := db.NormalizeTransferSrcKey(backoffDeletedFile)

	// 直接写入原始 JSON 结构（包含旧版 4 字段条目与新版退避条目），再校验磁盘 JSON 与反序列化兼容
	rawState := map[string]map[string]any{
		legacyKey: {
			"path":            legacyFile,
			"size":            legacyInfo.Size(),
			"mtime_unix_nano": legacyInfo.ModTime().UnixNano(),
			"processed_at":    baseTime.Add(10 * time.Second).Unix(),
		},
		aliveKey: {
			"path":            backoffAliveFile,
			"size":            backoffAliveInfo.Size(),
			"mtime_unix_nano": backoffAliveInfo.ModTime().UnixNano(),
			"processed_at":    baseTime.Unix(), // mtime 比 processed_at 晚 60s，检验自愈不误删退避指纹
			"failed_count":    2,
			"next_retry_at":   scanNow.Add(8 * time.Minute).Unix(),
			"last_error":      "disk full",
		},
		deletedKey: {
			"path":            backoffDeletedFile,
			"size":            1234,
			"mtime_unix_nano": baseTime.UnixNano(),
			"processed_at":    baseTime.Unix(),
			"failed_count":    1,
			"next_retry_at":   scanNow.Add(2 * time.Minute).Unix(),
			"last_error":      "i/o error",
		},
	}
	if err := app.DB.SetConfig(ctx, directoryMonitorStateConfigKey, rawState); err != nil {
		t.Fatal(err)
	}
	rawJSON, okRaw, err := app.DB.GetConfigRaw(ctx, directoryMonitorStateConfigKey)
	if err != nil || !okRaw {
		t.Fatalf("读取原始配置失败: ok=%v err=%v", okRaw, err)
	}
	var verifyRaw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawJSON), &verifyRaw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(verifyRaw[legacyKey]), "failed_count") {
		t.Fatalf("旧版 4 字段条目不应包含 failed_count: %s", string(verifyRaw[legacyKey]))
	}

	var out scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return scanNow },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("扫描失败: %v", err)
	}

	if exec.Attempts() != 0 {
		t.Fatalf("旧版 4 字段稳态文件与未到期退避文件均不应触发整理，实际 attempts=%d", exec.Attempts())
	}
	if bs, _ := out.Metrics["backoff_skipped"].(int); bs != 1 {
		t.Fatalf("存活退避文件应计入 backoff_skipped=1，实际 outcome=%+v", out)
	}

	after, err := loadDirectoryMonitorState(ctx, app.DB)
	if err != nil {
		t.Fatal(err)
	}
	if fp, ok := after[legacyKey]; !ok || !fp.isSettledSuccess() {
		t.Fatalf("旧版 4 字段稳态指纹应保持完好，实际 ok=%v fp=%+v", ok, fp)
	}
	if fp, ok := after[aliveKey]; !ok || fp.FailedCount != 2 || fp.NextRetryAt != scanNow.Add(8*time.Minute).Unix() {
		t.Fatalf("退避中存活指纹不应被自愈或裁剪误删，实际 ok=%v fp=%+v", ok, fp)
	}
	if _, ok := after[deletedKey]; ok {
		t.Fatalf("磁盘已删除的退避条目应被缺失裁剪清理")
	}
}
