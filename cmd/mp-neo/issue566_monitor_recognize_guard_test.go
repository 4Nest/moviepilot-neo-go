package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

// issue566AlwaysMatchGateway 为既有目录监控测试夹具提供离线有效外部元数据身份。
type issue566AlwaysMatchGateway struct{}

func (issue566AlwaysMatchGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (issue566AlwaysMatchGateway) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if parsed == nil {
		return nil, nil
	}
	mType := parsed.Type
	if mType == "" || mType == domain.MediaTypeUnknown {
		if parsed.BeginSeason != nil || parsed.BeginEpisode != nil || len(parsed.EpisodeList) > 0 {
			mType = domain.MediaTypeTV
		} else {
			mType = domain.MediaTypeMovie
		}
	}
	tmdbID := 900566
	if parsed.ExplicitTMDBID != nil && *parsed.ExplicitTMDBID > 0 {
		tmdbID = *parsed.ExplicitTMDBID
	}
	title := strings.TrimSpace(parsed.Title)
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(parsed.OrgString), filepath.Ext(parsed.OrgString))
	}
	return &domain.MediaInfo{
		Source: metadata.SourceTMDB,
		Type:   mType,
		Title:  title,
		Year:   strings.TrimSpace(parsed.Year),
		TMDBID: tmdbID,
	}, nil
}
func (issue566AlwaysMatchGateway) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (issue566AlwaysMatchGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (issue566AlwaysMatchGateway) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (issue566AlwaysMatchGateway) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func issue566ListFilesRecursive(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		out = append(out, p)
		return nil
	})
	return out
}

func issue566SrcFileItemMap(t *testing.T, raw any) map[string]any {
	t.Helper()
	switch v := raw.(type) {
	case map[string]any:
		return v
	case string:
		var m map[string]any
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			t.Fatalf("解析 src_fileitem JSON 失败: %v (raw=%q)", err, v)
		}
		return m
	default:
		t.Fatalf("未知的 src_fileitem 类型: %T (%v)", raw, raw)
		return nil
	}
}

func newTestMatchedMediaChain(rec domain.MediaRecognizer) *chain.MediaChain {
	if rec == nil {
		rec = metainfo.NewEngine(metainfo.ParseOptions{})
	}
	return chain.NewMediaChain(rec, issue566AlwaysMatchGateway{})
}

type issue566SwitchableGateway struct {
	mu    sync.Mutex
	media *domain.MediaInfo
	err   error
	calls atomic.Int32
}

func (g *issue566SwitchableGateway) set(media *domain.MediaInfo, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.media = media
	g.err = err
}

func (g *issue566SwitchableGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *issue566SwitchableGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	g.calls.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	if g.media == nil {
		return nil, nil
	}
	cp := *g.media
	return &cp, nil
}
func (g *issue566SwitchableGateway) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *issue566SwitchableGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *issue566SwitchableGateway) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *issue566SwitchableGateway) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

// TestIssue566_U115MonitorBlocksUnrecognizedMetadataAndPreservesSource 验证 Issue #566：
// 1. 外部元数据多源识别失败（ErrNoMetadataResult 或无有效外部 ID 的空壳 MediaInfo）时，
//    115 目录监控禁止改名、禁止移动、禁止写 STRM，保留原始云端路径与文件标识；
// 2. 在 transferhistory 写入 status=false 失败记录（含原始路径、fileid/pickcode、明确失败原因且 tmdbid=0），
//    且不会重入 pending 陷入无限重试死循环；
// 3. 当外部元数据命中有效外部 ID（如 TMDB/Douban）后，正常执行云端改名、移动、写 STRM 并记录成功历史。
func TestIssue566_U115MonitorBlocksUnrecognizedMetadataAndPreservesSource(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": strmRoot,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "115目录监控",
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
			"library_type_folder":     true,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	gw := &issue566SwitchableGateway{err: metadata.ErrNoMetadataResult}
	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	mc := chain.NewMediaChain(engine, gw)

	curNow := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	mon := newU115DirectoryMonitor(transferJobDeps{
		DB:                     database,
		MediaChain:             mc,
		Recognizer:             engine,
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return curNow },
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	rawPath := "/待整理/20261230_0099_未命名记录片段_高码率版.mkv"
	ev := cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-unrec-566",
		PickCode:     "pc-unrec-566",
		SHA1:         "aa56600000000000000000000000000000000566",
		CloudPath:    rawPath,
		FileSize:     512 * 1024 * 1024,
	}

	// 1. 多源识别失败（ErrNoMetadataResult）：必须阻止改名/移动/STRM 并写入失败历史
	mon.OnLifeEvent(ctx, ev)
	st1, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow error: %v", err)
	}
	if st1.Processed != 0 || st1.Failed != 1 || mon.PendingCount() != 0 {
		t.Fatalf("多源未命中时必须失败拦截且不重入 pending，实际 stats=%+v pending=%d", st1, mon.PendingCount())
	}
	if len(spyExec.renameCalls) != 0 || len(spyExec.moveCalls) != 0 {
		t.Fatalf("识别失败时严禁执行云端改名或移动，实际 rename=%v move=%v", spyExec.renameCalls, spyExec.moveCalls)
	}
	strmFiles := issue566ListFilesRecursive(t, strmRoot)
	if len(strmFiles) != 0 {
		t.Fatalf("识别失败时严禁写入 STRM 文件，实际=%v", strmFiles)
	}

	// 再次 FlushDue 不应死循环重复触发元数据识别
	callsBeforeIdle := gw.calls.Load()
	curNow = curNow.Add(10 * time.Minute)
	stIdle, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue idle error: %v", err)
	}
	if stIdle.Failed != 0 || stIdle.Processed != 0 || gw.calls.Load() != callsBeforeIdle {
		t.Fatalf("失败收敛后后续轮询不得重复报错或重调识别，stats=%+v calls=%d->%d", stIdle, callsBeforeIdle, gw.calls.Load())
	}

	// 核验 transferhistory 失败记录完整性（status=false、保留原路径与 fileid/pickcode、明确失败原因、tmdbid=0）
	rows, total, err := database.ListTransferHistory(ctx, "", nil, 1, 10)
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("期望写入 1 条整理失败历史，实际 total=%d err=%v", total, err)
	}
	h := rows[0]
	if h.Status || h.Src != rawPath || h.SrcStorage != "u115" || h.Dest != "" || h.TMDBID != 0 {
		t.Fatalf("失败历史核心字段不符预期: %+v", h)
	}
	if !strings.Contains(h.ErrMsg, "元数据识别失败或超时，已阻止未识别文件名入库") {
		t.Fatalf("失败原因应包含明确中文阻断提示，实际=%q", h.ErrMsg)
	}
	srcItem := issue566SrcFileItemMap(t, h.SrcFileItem)
	if srcItem["fileid"] != "fid-unrec-566" || srcItem["pickcode"] != "pc-unrec-566" || srcItem["path"] != rawPath {
		t.Fatalf("失败历史 src_fileitem 应保留 fileid/pickcode/path，实际=%+v", srcItem)
	}

	// 2. 元数据网关返回无外部 ID 的空壳 MediaInfo：同样必须拦截
	gw.set(&domain.MediaInfo{Title: "未命名记录片段", Year: "2026", Type: domain.MediaTypeMovie}, nil)
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-bare-566",
		PickCode:     "pc-bare-566",
		CloudPath:    "/待整理/Bare.Shell.2026.mkv",
		FileSize:     256 * 1024 * 1024,
	})
	stBare, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow bare error: %v", err)
	}
	if stBare.Processed != 0 || stBare.Failed != 1 || len(spyExec.renameCalls) != 0 || len(spyExec.moveCalls) != 0 {
		t.Fatalf("无有效外部 ID 的空壳 MediaInfo 同样必须拦截，stats=%+v rename=%v move=%v", stBare, spyExec.renameCalls, spyExec.moveCalls)
	}

	// 3. 用户在 115 云端将未识别文件改名为规范片名后，命中有效 TMDB 元数据：正常改名、移动、写 STRM
	gw.set(&domain.MediaInfo{
		Source: metadata.SourceTMDB,
		Type:   domain.MediaTypeMovie,
		Title:  "星际穿越",
		Year:   "2014",
		TMDBID: 157336,
	}, nil)
	renamedPath := "/待整理/Interstellar.2014.1080p.mkv"
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeRename,
		StorageSlug:  "u115",
		RemoteFileID: "fid-unrec-566",
		PickCode:     "pc-unrec-566",
		SHA1:         "aa56600000000000000000000000000000000566",
		OldCloudPath: rawPath,
		CloudPath:    renamedPath,
		FileSize:     512 * 1024 * 1024,
	})
	stOK, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow recognized error: %v", err)
	}
	if stOK.Processed != 1 || stOK.Failed != 0 {
		t.Fatalf("改名并命中有效外部元数据后应正常整理成功，实际 stats=%+v", stOK)
	}
	if len(spyExec.renameCalls) != 1 || len(spyExec.moveCalls) != 1 {
		t.Fatalf("命中有效外部元数据后应执行云端改名与移动各 1 次，实际 rename=%v move=%v", spyExec.renameCalls, spyExec.moveCalls)
	}
	if !strings.Contains(spyExec.renameCalls[0], "星际穿越") {
		t.Fatalf("改名目标应使用识别出的标准中文片名，实际=%v", spyExec.renameCalls)
	}
	strmFilesAfter := issue566ListFilesRecursive(t, strmRoot)
	if len(strmFilesAfter) != 1 || !strings.HasSuffix(strmFilesAfter[0], ".strm") {
		t.Fatalf("有效识别入库后应生成 1 个 STRM 文件，实际=%v", strmFilesAfter)
	}
}

// TestIssue566_U115MonitorTransientMetadataErrorRetriesAndConverges 验证：
// 外部元数据遭遇瞬时上游超时错误时，阻止未识别入库并写入失败历史，按退避受控重试并在恢复后自动入库；
// 若持续超时达到最大重试上限则彻底收敛退出 pending，不死循环且不刷重复历史。
func TestIssue566_U115MonitorTransientMetadataErrorRetriesAndConverges(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "115目录监控",
			"storage":                 "u115",
			"download_path":           "/待整理",
			"monitor_type":            "monitor",
			"transfer_type":           "move",
			"library_storage":         "u115",
			"library_path":            "/媒体库",
			"strm_output_dir":         strmRoot,
			"renaming":                true,
			"scraping":                false,
			"library_type_folder":     true,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	gw := &issue566SwitchableGateway{err: errors.New("upstream metadata timeout")}
	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	mc := chain.NewMediaChain(engine, gw)

	curNow := time.Date(2026, 12, 30, 2, 0, 0, 0, time.UTC)
	mon := newU115DirectoryMonitor(transferJobDeps{
		DB:                     database,
		MediaChain:             mc,
		Recognizer:             engine,
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return curNow },
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-timeout-566",
		PickCode:     "pc-timeout-566",
		CloudPath:    "/待整理/Timeout.Movie.2024.1080p.mkv",
		FileSize:     1024 * 1024,
	})

	// 1. 首次超时：禁止入库、记录失败历史，并按退避重入 pending
	st1, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("first FlushNow error: %v", err)
	}
	if st1.Processed != 0 || st1.Failed != 1 || mon.PendingCount() != 1 || len(spyExec.moveCalls) != 0 {
		t.Fatalf("瞬时元数据超时应阻断入库并重入 pending，stats=%+v pending=%d moves=%v", st1, mon.PendingCount(), spyExec.moveCalls)
	}

	// 2. 元数据恢复并越过退避后自动重试成功入库，且覆盖清理旧失败历史
	gw.set(&domain.MediaInfo{
		Source: metadata.SourceTMDB,
		Type:   domain.MediaTypeMovie,
		Title:  "超时恢复测试片",
		Year:   "2024",
		TMDBID: 566001,
	}, nil)
	curNow = curNow.Add(2 * time.Minute)
	st2, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue recovery error: %v", err)
	}
	if st2.Processed != 1 || mon.PendingCount() != 0 || len(spyExec.moveCalls) != 1 {
		t.Fatalf("元数据恢复后应自动重试成功入库，stats=%+v pending=%d moves=%v", st2, mon.PendingCount(), spyExec.moveCalls)
	}
	rows, total, err := database.ListTransferHistory(ctx, "", nil, 1, 10)
	if err != nil || total != 1 || !rows[0].Status || rows[0].TMDBID != 566001 {
		t.Fatalf("重试成功后应仅留 1 条成功历史，实际 total=%d rows=%+v err=%v", total, rows, err)
	}

	// 3. 持续超时超过最大重试次数后彻底退出 pending，不死循环
	gw.set(nil, errors.New("persistent upstream 503"))
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-poison-meta-566",
		PickCode:     "pc-poison-meta-566",
		CloudPath:    "/待整理/Persistent.Error.2025.mkv",
		FileSize:     1024 * 1024,
	})
	for attempt := 0; attempt <= u115MonitorMaxTransientRetries; attempt++ {
		_, _ = mon.FlushNow(ctx)
	}
	if mon.PendingCount() != 0 {
		t.Fatalf("超过最大重试次数后必须退出 pending，实际 pending=%d", mon.PendingCount())
	}
}

// TestIssue566_LocalDirectoryMonitorBlocksUnrecognizedAndBacksOff 验证同构的本地目录监控：
// 1. 外部元数据识别失败时禁止移动/重命名，保留源文件与目录结构；
// 2. 写入 status=false 失败整理历史，并通过退避指纹避免高频轮询死循环；
// 3. 命中有效外部元数据后正常完成入库。
func TestIssue566_LocalDirectoryMonitorBlocksUnrecognizedAndBacksOff(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	dlDir := filepath.Join(base, "watch")
	libDir := filepath.Join(base, "library")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "local-monitor-guard",
			"priority":                0,
			"storage":                 "local",
			"download_path":           dlDir,
			"library_storage":         "local",
			"library_path":            libDir,
			"monitor_type":            "monitor",
			"transfer_type":           "move",
			"renaming":                true,
			"scraping":                false,
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srcPath := filepath.Join(dlDir, "998877_未知编号视频_原始片源.mkv")
	if err := os.WriteFile(srcPath, []byte("local-unrecognized-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileTime := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(srcPath, fileTime, fileTime); err != nil {
		t.Fatal(err)
	}

	gw := &issue566SwitchableGateway{err: metadata.ErrNoMetadataResult}
	mc := chain.NewMediaChain(app.APIServer.Deps().Recognizer, gw)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       mc,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libDir,
	}

	// 1. 首次扫描：外部元数据未命中，禁止移动与改名，写失败历史并进入退避
	now1 := fileTime.Add(5 * time.Minute)
	var out1 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return now1 },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out1 = o },
	}); err != nil {
		t.Fatalf("第 1 轮本地目录监控报错: %v", err)
	}
	if out1.Metrics["count"] != 0 || out1.Metrics["failed"] != 1 {
		t.Fatalf("本地目录监控识别失败应拦截记 failed=1，实际 outcome=%+v", out1)
	}
	if _, err := os.Stat(srcPath); err != nil {
		t.Fatalf("识别失败时必须保留原文件与原路径: %v", err)
	}
	if libFiles := issue566ListFilesRecursive(t, libDir); len(libFiles) != 0 {
		t.Fatalf("识别失败时不得写入媒体库目录，实际=%v", libFiles)
	}

	rows, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	if err != nil || total != 1 || rows[0].Status || rows[0].Src != srcPath || rows[0].TMDBID != 0 {
		t.Fatalf("应记录 1 条 status=false 的本地失败历史，实际 total=%d rows=%+v err=%v", total, rows, err)
	}
	if !strings.Contains(rows[0].ErrMsg, "元数据识别失败或超时，已阻止未识别文件名入库") {
		t.Fatalf("失败原因不符预期: %q", rows[0].ErrMsg)
	}

	// 2. 退避窗口内再次扫描：命中退避跳过，不重复触发识别也不报错
	callsAfterFirst := gw.calls.Load()
	now2 := now1.Add(30 * time.Second)
	var out2 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return now2 },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out2 = o },
	}); err != nil {
		t.Fatalf("第 2 轮本地目录监控报错: %v", err)
	}
	if out2.Metrics["backoff_skipped"] != 1 || out2.Metrics["failed"] != 0 || gw.calls.Load() != callsAfterFirst {
		t.Fatalf("退避窗口内应直接跳过防死循环，实际 outcome=%+v calls=%d->%d", out2, callsAfterFirst, gw.calls.Load())
	}

	// 3. 退避到期后元数据命中有效 TMDBID：正常移动入库
	gw.set(&domain.MediaInfo{
		Source: metadata.SourceTMDB,
		Type:   domain.MediaTypeMovie,
		Title:  "星际穿越",
		Year:   "2014",
		TMDBID: 157336,
	}, nil)
	now3 := now1.Add(10 * time.Minute)
	var out3 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return now3 },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out3 = o },
	}); err != nil {
		t.Fatalf("第 3 轮本地目录监控报错: %v", err)
	}
	if out3.Metrics["count"] != 1 || out3.Metrics["failed"] != 0 {
		t.Fatalf("识别恢复后应正常整理入库，实际 outcome=%+v", out3)
	}
	if _, err := os.Stat(srcPath); !os.IsNotExist(err) {
		t.Fatalf("move 模式入库成功后源文件应已移走，实际 err=%v", err)
	}
	libFiles := issue566ListFilesRecursive(t, libDir)
	if len(libFiles) != 1 || !strings.Contains(libFiles[0], "星际穿越") {
		t.Fatalf("媒体库应生成标准命名文件，实际=%v", libFiles)
	}
}

// TestIssue566_WorkflowTransferBlocksBareMediaWithoutExternalID 验证工作流整理对无外部 ID 空壳 MediaInfo 的拦截。
func TestIssue566_WorkflowTransferBlocksBareMediaWithoutExternalID(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	srcPath := filepath.Join(base, "Unidentified.Workflow.Clip.mkv")
	if err := os.WriteFile(srcPath, []byte("workflow-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	gw := &issue566SwitchableGateway{
		media: &domain.MediaInfo{Title: "Unidentified Workflow Clip", Type: domain.MediaTypeMovie},
	}
	wfGW := &workflowTransferGateway{
		mediaChain:       chain.NewMediaChain(app.APIServer.Deps().Recognizer, gw),
		transferChain:    app.TransferChain,
		database:         app.DB,
		catMatcher:       app.APIServer.Deps().CategoryMatcher,
		defaultMediaRoot: filepath.Join(base, "media"),
	}

	_, err := wfGW.transferSingleFileWithOutcome(ctx, workflow.FileItem{
		Storage: "local",
		Path:    srcPath,
		Size:    14,
	})
	if err == nil {
		t.Fatalf("无有效外部 ID 的空壳 MediaInfo 必须在工作流整理中被拦截")
	}
	if _, statErr := os.Stat(srcPath); statErr != nil {
		t.Fatalf("工作流拦截后源文件必须完整保留: %v", statErr)
	}
	rows, total, lerr := app.DB.ListTransferHistory(ctx, "", nil, 1, 10)
	if lerr != nil || total != 1 || rows[0].Status || rows[0].Src != srcPath {
		t.Fatalf("工作流拦截后应写入 1 条失败整理历史，实际 total=%d rows=%+v err=%v", total, rows, lerr)
	}
}
