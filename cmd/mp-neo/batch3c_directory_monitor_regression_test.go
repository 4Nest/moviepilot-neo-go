package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type batch3CCountingLocalExec struct {
	mu           sync.Mutex
	calls        []string
	sizesSeen    []int64
	rename       bool
	onTransferFn func()
}

func (e *batch3CCountingLocalExec) TransferLocal(_ context.Context, src, dst string, mode chain.TransferMode) error {
	sz := int64(-1)
	if st, err := os.Stat(src); err == nil {
		sz = st.Size()
	}
	e.mu.Lock()
	e.calls = append(e.calls, string(mode)+":"+src+"->"+dst)
	e.sizesSeen = append(e.sizesSeen, sz)
	e.mu.Unlock()
	if e.onTransferFn != nil {
		e.onTransferFn()
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if e.rename {
		return os.Rename(src, dst)
	}
	payload, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, payload, 0o644)
}

func (e *batch3CCountingLocalExec) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

type batch3CSlowMetadataGW struct {
	byTitle map[string]*domain.MediaInfo
	onRecog func()
}

func (g *batch3CSlowMetadataGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *batch3CSlowMetadataGW) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if g.onRecog != nil {
		g.onRecog()
	}
	if parsed != nil && g.byTitle != nil {
		if m, ok := g.byTitle[strings.ToLower(strings.TrimSpace(parsed.Title))]; ok {
			cp := *m
			return &cp, nil
		}
	}
	return nil, nil
}

func (g *batch3CSlowMetadataGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *batch3CSlowMetadataGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *batch3CSlowMetadataGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *batch3CSlowMetadataGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

// TestBatch3C_H20R0502_SymlinkRootSubdirAndLoopSafety 验证 H20-R05-02：
// 1. 监控根目录本身为指向合法目录的 symlink 时正常扫描并入库；
// 2. 监控根下的合法 symlink 子目录正常穿透并入库；
// 3. 指向根目录 "/"、敏感目录（如 "/etc"）、媒体库目录以及循环软链（自指/互指）均被安全跳过且绝不死循环。
func TestBatch3C_H20R0502_SymlinkRootSubdirAndLoopSafety(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	realRoot := filepath.Join(base, "real_watch")
	symlinkRoot := filepath.Join(base, "symlink_watch")
	realSub := filepath.Join(base, "external_sub")
	normalWatch := filepath.Join(base, "normal_watch")
	symlinkSub := filepath.Join(normalWatch, "linked_series")
	libDir := filepath.Join(base, "library")
	loopDirA := filepath.Join(normalWatch, "loop_a")
	loopDirB := filepath.Join(normalWatch, "loop_b")

	for _, d := range []string{realRoot, realSub, normalWatch, libDir, loopDirA, loopDirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatalf("创建 symlinkRoot 失败: %v", err)
	}
	if err := os.Symlink(realSub, symlinkSub); err != nil {
		t.Fatalf("创建 symlinkSub 失败: %v", err)
	}
	// 注入循环软链（自指 + 双向互指）、指向根目录 "/"、指向 "/etc" 与指向媒体库的危险软链
	_ = os.Symlink(normalWatch, filepath.Join(normalWatch, "self_loop"))
	_ = os.Symlink(loopDirB, filepath.Join(loopDirA, "to_b"))
	_ = os.Symlink(loopDirA, filepath.Join(loopDirB, "to_a"))
	_ = os.Symlink("/", filepath.Join(normalWatch, "escape_root"))
	_ = os.Symlink("/etc", filepath.Join(normalWatch, "escape_etc"))
	_ = os.Symlink(libDir, filepath.Join(normalWatch, "linked_library"))

	oldTime := time.Now().Add(-5 * time.Minute)
	f1 := filepath.Join(realRoot, "SymlinkRoot.Show.S01E01.1080p.mkv")
	f2 := filepath.Join(realSub, "SymlinkSub.Show.S01E02.1080p.mkv")
	libExisting := filepath.Join(libDir, "Already.In.Library.S01E99.1080p.mkv")
	for _, f := range []string{f1, f2, libExisting} {
		if err := os.WriteFile(f, []byte("symlink-video-payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "symlink_root_rule",
			"priority":                0,
			"download_path":           symlinkRoot,
			"library_storage":         "local",
			"library_path":            libDir,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "normal_root_with_symlink_sub",
			"priority":                1,
			"download_path":           normalWatch,
			"library_storage":         "local",
			"library_path":            libDir,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	mc := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"symlinkroot show":   {Type: domain.MediaTypeTV, Title: "SymlinkRoot Show", Year: "2026", TMDBID: 950101},
				"symlinksub show":    {Type: domain.MediaTypeTV, Title: "SymlinkSub Show", Year: "2026", TMDBID: 950102},
				"already in library": {Type: domain.MediaTypeTV, Title: "Already In Library", Year: "2026", TMDBID: 950103},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       mc,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: libDir,
	}

	var out scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
		OnOutcome:           func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("runDirectoryMonitorWithOptions 失败: %v", err)
	}

	rows, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || !out.Changed {
		t.Fatalf("期望软链根与软链子目录各入库 1 个文件（且跳过指向媒体库与危险软链），实际 total=%d out=%+v rows=%+v", total, out, rows)
	}
	for _, r := range rows {
		if strings.Contains(r.Src, "Already.In.Library") {
			t.Fatalf("指向媒体库的符号链接不应被扫描入库: %+v", r)
		}
	}

	// 二次扫描应幂等 0 变更
	var out2 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
		OnOutcome:           func(o scheduler.JobOutcome) { out2 = o },
	}); err != nil {
		t.Fatalf("二次扫描失败: %v", err)
	}
	if out2.Changed {
		t.Fatalf("二次扫描软链目录应幂等 0 变更，实际 out2=%+v", out2)
	}
}

// TestBatch3C_H20R0503_SharedPathNotHijackedByDownloaderOrManualRule 验证 H20-R05-03：
// 同一 download_path 同时存在更高优先级的 downloader / manual 规则与 monitor 规则时，
// 本地目录监控仅解析 IsDirectoryMonitorScanEnabled 规则，绝不被 downloader/manual 劫持。
func TestBatch3C_H20R0503_SharedPathNotHijackedByDownloaderOrManualRule(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	sharedDL := filepath.Join(base, "downloads", "shared")
	btLib := filepath.Join(base, "library", "bt_downloader")
	manualLib := filepath.Join(base, "library", "manual_only")
	monLib := filepath.Join(base, "library", "dir_monitor")
	for _, d := range []string{sharedDL, btLib, manualLib, monLib} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srcFile := filepath.Join(sharedDL, "Shared.Route.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("shared-route-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(srcFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "bt_downloader_rule",
			"priority":                0,
			"download_path":           sharedDL,
			"library_storage":         "local",
			"library_path":            btLib,
			"monitor_type":            "downloader",
			"transfer_type":           "link",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "manual_rule",
			"priority":                1,
			"download_path":           sharedDL,
			"library_storage":         "local",
			"library_path":            manualLib,
			"monitor_type":            "manual",
			"transfer_type":           "move",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "dir_monitor_rule",
			"priority":                2,
			"download_path":           sharedDL,
			"library_storage":         "local",
			"library_path":            monLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	mc := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"shared route show": {Type: domain.MediaTypeTV, Title: "Shared Route Show", Year: "2026", TMDBID: 950201},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       mc,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: filepath.Join(base, "fallback_lib"),
	}

	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
	}); err != nil {
		t.Fatalf("runDirectoryMonitorWithOptions 失败: %v", err)
	}

	rows, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total != 1 {
		t.Fatalf("期望写入 1 条整理历史，实际 total=%d err=%v", total, err)
	}
	if !strings.HasPrefix(rows[0].Dest, monLib+string(filepath.Separator)) || rows[0].Mode != "copy" {
		t.Fatalf("目录监控必须命中 monitor 规则（Dest=%s, Mode=copy），实际 Dest=%q Mode=%q", monLib, rows[0].Dest, rows[0].Mode)
	}
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("copy 模式下源文件应保留（不得被 manual move 劫持删源）: %v", err)
	}
}

// TestBatch3C_H20R0504_ConcurrentTransferAndMonitorNoDoubleOrganize 验证 H20-R05-04：
// JobTransfer 与 JobDirectoryMonitor 并发处理同一 monitor_type="all" 文件时：
// 1. 共享源路径在途互斥保证 TransferLocal 严格仅执行 1 次；
// 2. JobTransfer 完成后同步写入目录监控指纹，后续监控扫描不重复整理且不以空 download_hash 覆写历史。
func TestBatch3C_H20R0504_ConcurrentTransferAndMonitorNoDoubleOrganize(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	dlRoot := filepath.Join(base, "downloads")
	libRoot := filepath.Join(base, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	torHash := "aaaa1111bbbb2222cccc3333dddd4444eeee5555"
	srcFile := filepath.Join(dlRoot, "Concurrent.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("concurrent-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(srcFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "all_rule",
			"priority":                0,
			"download_path":           dlRoot,
			"library_storage":         "local",
			"library_path":            libRoot,
			"monitor_type":            "all",
			"transfer_type":           "copy",
			"overwrite_mode":          "always",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-b3c", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
		PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlRoot}},
	}, &stubDownloaderDriver{
		name: "qb-b3c",
		torrents: []downloader.TorrentItem{
			{
				Hash:        torHash,
				Name:        "Concurrent.Show.S01E01.1080p.mkv",
				Progress:    100,
				IsCompleted: true,
				SavePath:    "/dl",
				ContentPath: "/dl/Concurrent.Show.S01E01.1080p.mkv",
				Tags:        []string{"MoviePilot"},
			},
		},
	})

	localExec := &batch3CCountingLocalExec{}
	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		LocalExec:    localExec,
		HistoryStore: chain.NewDBTransferHistoryStore(app.DB),
		Projector:    domain.PathProjector{LocalRoot: libRoot},
	})

	recogStarted := make(chan struct{})
	var recogStartOnce sync.Once
	gw := &batch3CSlowMetadataGW{
		byTitle: map[string]*domain.MediaInfo{
			"concurrent show": {Type: domain.MediaTypeTV, Title: "Concurrent Show", Year: "2026", TMDBID: 950301},
		},
		onRecog: func() {
			recogStartOnce.Do(func() { close(recogStarted) })
			// 拉长识别窗口，确保并发触发的目录监控在此期间撞上共享源路径互斥锁
			time.Sleep(150 * time.Millisecond)
		},
	}
	mc := chain.NewMediaChain(app.APIServer.Deps().Recognizer, gw)

	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		Downloader:       dlMgr,
		MediaChain:       mc,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    tfChain,
		DefaultMediaRoot: libRoot,
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var errJobTransfer, errDirMon error
	go func() {
		defer wg.Done()
		errJobTransfer = runTransferJob(ctx, tfDeps, nil)
	}()
	go func() {
		defer wg.Done()
		select {
		case <-recogStarted:
		case <-time.After(3 * time.Second):
		}
		errDirMon = runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: -1,
		})
	}()
	wg.Wait()
	if errJobTransfer != nil || errDirMon != nil {
		t.Fatalf("并发任务返回异常: jobTransfer=%v dirMon=%v", errJobTransfer, errDirMon)
	}

	if localExec.count() != 1 {
		t.Fatalf("并发执行必须仅整理 1 次（禁止双路重复整理），实际 calls=%d", localExec.count())
	}

	// 随后再跑一轮目录监控：必须命中 JobTransfer 写入的指纹跳过，且历史仍保留原 download_hash
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
	}); err != nil {
		t.Fatalf("后续目录监控扫描失败: %v", err)
	}
	if localExec.count() != 1 {
		t.Fatalf("后续目录监控扫描不应重复整理，实际 calls=%d", localExec.count())
	}
	rows, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total != 1 {
		t.Fatalf("期望仅保留 1 条整理历史，实际 total=%d err=%v", total, err)
	}
	if !strings.EqualFold(rows[0].DownloadHash, torHash) {
		t.Fatalf("整理历史必须保留 JobTransfer 写入的 download_hash=%q，不得被空 hash 覆写，实际=%q", torHash, rows[0].DownloadHash)
	}
}

// TestBatch3C_H20R0505_CaseInsensitiveOverlapAndExcludedLibraryBlocked 验证 H20-R05-05：
// 在大小写不敏感文件系统上，download_path 与 library_path 仅大小写不同（或嵌套包含）时：
// 1. collectDirectoryMonitorScanPlan 准确检出重叠并写入 SkippedOverlaps；
// 2. 遍历父目录时 ExcludedLibraryRoots 阻断进入不同大小写的媒体库子目录，0 文件自循环重整。
func TestBatch3C_H20R0505_CaseInsensitiveOverlapAndExcludedLibraryBlocked(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	upperMedia := filepath.Join(base, "Media")
	upperLib := filepath.Join(upperMedia, "Movies")
	if err := os.MkdirAll(upperLib, 0o755); err != nil {
		t.Fatal(err)
	}
	lowerMedia := filepath.Join(base, "media")
	infoUpper, errU := os.Stat(upperMedia)
	infoLower, errL := os.Stat(lowerMedia)
	if errU != nil || errL != nil || !os.SameFile(infoUpper, infoLower) {
		t.Skip("当前测试目录位于大小写敏感文件系统，跳过大小写不敏感重叠回归校验")
	}

	libVideo := filepath.Join(upperLib, "Sample.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(libVideo, []byte("existing-library-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	stableTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)
	if err := os.Chtimes(libVideo, stableTime, stableTime); err != nil {
		t.Fatal(err)
	}

	// Case A: download_path 为小写 media/Movies，library_path 为大写 Media（子目录重叠）
	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "case-overlap-root",
			"priority":                0,
			"download_path":           filepath.Join(lowerMedia, "Movies"),
			"library_storage":         "local",
			"library_path":            upperMedia,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}
	planA := collectDirectoryMonitorScanPlan(ctx, app.DB, upperMedia)
	if len(planA.SkippedOverlaps) != 1 || len(planA.ScanRoots) != 0 {
		t.Fatalf("大小写不敏感 FS 上重叠目录必须被拦截: planA=%+v", planA)
	}

	// Case B: download_path 为小写 media，library_path 为大写 Media/Movies（媒体库位于监控根内）
	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "case-walk-escape",
			"priority":                0,
			"download_path":           lowerMedia,
			"library_storage":         "local",
			"library_path":            upperLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"sample show": {Type: domain.MediaTypeTV, Title: "Sample Show", Year: "2026", TMDBID: 990318},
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
		DefaultMediaRoot: upperLib,
	}

	var out scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:               func() time.Time { return stableTime.Add(5 * time.Minute) },
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
		OnOutcome:           func(o scheduler.JobOutcome) { out = o },
	}); err != nil {
		t.Fatalf("目录监控执行失败: %v", err)
	}

	if cnt, _ := out.Metrics["count"].(int); cnt != 0 || out.Changed {
		t.Fatalf("必须跳过不同大小写的媒体库子目录，禁止自循环重整，实际 out=%+v", out)
	}
}

// TestBatch3C_H20R0506_PreservedMtimeGrowingFileWaitsUntilStable 验证 H20-R05-06：
// cp -p / rsync -t 保留旧 mtime 持续写入大文件时，体积复核拦截提前 move；
// 待写入完全停止静止后，下一轮扫描正常完整入库。
func TestBatch3C_H20R0506_PreservedMtimeGrowingFileWaitsUntilStable(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dlDir := filepath.Join(tmp, "downloads")
	libDir := filepath.Join(tmp, "library")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h06.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "h06-move-rule",
			"storage":         "local",
			"download_path":   dlDir,
			"library_storage": "local",
			"library_path":    libDir,
			"transfer_type":   "move",
			"monitor_type":    "monitor",
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(dlDir, "Growing.Copy.2024.1080p.mkv")
	const chunkSize = 4096
	const totalChunks = 30
	if err := os.WriteFile(src, make([]byte, chunkSize), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-15 * time.Minute)
	if err := os.Chtimes(src, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	lexec := &batch3CCountingLocalExec{rename: true}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		LocalExec: lexec,
		Projector: domain.PathProjector{LocalRoot: libDir},
	})

	f, err := os.OpenFile(src, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer f.Close()
		for range totalChunks - 1 {
			_, _ = f.Write(make([]byte, chunkSize))
			_ = os.Chtimes(src, oldTime, oldTime)
			time.Sleep(20 * time.Millisecond)
		}
	}()

	time.Sleep(40 * time.Millisecond)
	var outDuring scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, MediaChain: newTestMatchedMediaChain(nil), TransferChain: tc, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 150 * time.Millisecond,
		OnOutcome:           func(o scheduler.JobOutcome) { outDuring = o },
	}); err != nil {
		<-writerDone
		t.Fatalf("写入期间监控返回错误: %v", err)
	}
	callsDuringWrite := lexec.count()
	<-writerDone

	if callsDuringWrite != 0 {
		t.Fatalf("保留旧 mtime 写入中文件不得被提前 move，实际 calls=%d out=%+v", callsDuringWrite, outDuring)
	}
	if unstable, _ := outDuring.Metrics["unstable"].(int); unstable < 1 {
		t.Fatalf("写入中文件应计入 unstable 跳过，实际 out=%+v", outDuring)
	}

	// 写入完成静止后再次扫描：应将完整文件一次性 move 入库
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, MediaChain: newTestMatchedMediaChain(nil), TransferChain: tc, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 80 * time.Millisecond,
	}); err != nil {
		t.Fatalf("静止后监控失败: %v", err)
	}
	if lexec.count() != 1 {
		t.Fatalf("静止后应完整整理 1 次，实际 calls=%d", lexec.count())
	}
	expectedFinalSize := int64(chunkSize * totalChunks)
	lexec.mu.Lock()
	gotSize := lexec.sizesSeen[0]
	lexec.mu.Unlock()
	if gotSize != expectedFinalSize {
		t.Fatalf("静止后转移文件体积应为完整大小 %d，实际=%d", expectedFinalSize, gotSize)
	}
}

// TestBatch3C_H20R0507_CorruptStateJSONFailClosedPreservesDB 验证 H20-R05-07：
// DirectoryMonitorProcessedState JSON 损坏或为 null 时，loadDirectoryMonitorState 严格 Fail-Closed 返回错误，
// 不置 loaded=true，不整理新文件且绝不覆写清空 DB 原始状态；ClearProcessedState 仍可显式重置恢复。
func TestBatch3C_H20R0507_CorruptStateJSONFailClosedPreservesDB(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dlB := filepath.Join(tmp, "downloads_b")
	libDir := filepath.Join(tmp, "library")
	_ = os.MkdirAll(dlB, 0o755)
	_ = os.MkdirAll(libDir, 0o755)

	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h07.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "h07-rule",
			"storage":         "local",
			"download_path":   dlB,
			"library_storage": "local",
			"library_path":    libDir,
			"transfer_type":   "copy",
			"monitor_type":    "monitor",
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	corruptRaw := `{"corrupt_key": {"size": 88, "mtime_unix_nano":`
	if err := d.SetConfig(ctx, directoryMonitorStateConfigKey, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE systemconfig SET value = ? WHERE key = ?`, corruptRaw, directoryMonitorStateConfigKey); err != nil {
		t.Fatal(err)
	}

	newFile := filepath.Join(dlB, "Brand.New.Movie.2024.1080p.mkv")
	if err := os.WriteFile(newFile, []byte("brand-new-payload-123456"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(newFile, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour))

	lexec := &batch3CCountingLocalExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		LocalExec: lexec,
		Projector: domain.PathProjector{LocalRoot: libDir},
	})

	runErr := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, MediaChain: newTestMatchedMediaChain(nil), TransferChain: tc, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
		StableWindow:        time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
	})
	if runErr == nil {
		t.Fatalf("状态 JSON 损坏时必须 Fail-Closed 返回错误，实际返回 nil")
	}
	if lexec.count() != 0 {
		t.Fatalf("状态 JSON 损坏时不得整理新文件覆写状态，实际 calls=%d", lexec.count())
	}

	rawAfter, ok, rawErr := d.GetConfigRaw(ctx, directoryMonitorStateConfigKey)
	if rawErr != nil || !ok || rawAfter != corruptRaw {
		t.Fatalf("DB 原始损坏值必须保持原样不得被覆盖，实际 ok=%v err=%v raw=%q", ok, rawErr, rawAfter)
	}

	// 校验显式 ClearProcessedState 可在损坏后人工重置恢复
	if err := newDirectoryMonitorStateForgetter(d).ClearProcessedState(ctx); err != nil {
		t.Fatalf("显式 ClearProcessedState 应能重置损坏状态: %v", err)
	}
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, MediaChain: newTestMatchedMediaChain(nil), TransferChain: tc, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
		StableWindow:        time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
	}); err != nil {
		t.Fatalf("清空重置后目录监控应恢复正常: %v", err)
	}
	if lexec.count() != 1 {
		t.Fatalf("重置后期望整理新文件 1 次，实际 calls=%d", lexec.count())
	}
}

// TestBatch3C_H20R0508_UnmountENOENTProtectedAgainstAvalancheReprocess 验证 H20-R05-08：
// 监控根在线但子挂载点（或监控根本身）掉盘退回空目录导致子树指纹全报 ENOENT 时：
// 1. collectMissingDirectoryMonitorEntries 触发掉盘保护，0 条历史指纹被误裁剪；
// 2. 重新挂载恢复后原文件全部命中指纹跳过，0 条发生雪崩重整；
// 3. 正常非空目录下删除单个旧文件仍可即时裁剪。
func TestBatch3C_H20R0508_UnmountENOENTProtectedAgainstAvalancheReprocess(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dlDir := filepath.Join(tmp, "downloads")
	mountDir := filepath.Join(dlDir, "nas_share")
	libDir := filepath.Join(tmp, "library")
	_ = os.MkdirAll(mountDir, 0o755)
	_ = os.MkdirAll(libDir, 0o755)

	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h08.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "h08-rule",
			"storage":         "local",
			"download_path":   dlDir,
			"library_storage": "local",
			"library_path":    libDir,
			"transfer_type":   "copy",
			"monitor_type":    "monitor",
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	const nFiles = 5
	paths := make([]string, 0, nFiles)
	sizes := make(map[string]int64, nFiles)
	mtimes := make(map[string]int64, nFiles)
	seed := map[string]directoryMonitorFileFingerprint{}
	missingPaths := map[string]bool{}
	for i := range nFiles {
		p := filepath.Join(mountDir, fmt.Sprintf("Nas.Movie.%d.2021.1080p.mkv", i))
		sz := int64(1000 + i*17)
		mt := time.Unix(1700000000+int64(i)*60, 0)
		paths = append(paths, p)
		sizes[p] = sz
		mtimes[p] = mt.UnixNano()
		missingPaths[filepath.Clean(p)] = true
		seed[db.NormalizeTransferSrcKey(p)] = directoryMonitorFileFingerprint{
			Path: p, Size: sz, MtimeUnixNano: mt.UnixNano(), ProcessedAt: time.Now().Add(-time.Hour).Unix(),
		}
	}
	// 同时在 dlDir 顶层放一个存活文件 + 一个已正常删除的单文件，验证正常单文件裁剪不受影响
	aliveTop := filepath.Join(dlDir, "Local.Alive.2022.1080p.mkv")
	if err := os.WriteFile(aliveTop, []byte("alive-top-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	aliveTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(aliveTop, aliveTime, aliveTime)
	aliveInfo, err := os.Stat(aliveTop)
	if err != nil {
		t.Fatal(err)
	}
	seed[db.NormalizeTransferSrcKey(aliveTop)] = directoryMonitorFileFingerprint{
		Path: aliveTop, Size: aliveInfo.Size(), MtimeUnixNano: aliveInfo.ModTime().UnixNano(), ProcessedAt: time.Now().Add(-time.Hour).Unix(),
	}
	deletedSingle := filepath.Join(dlDir, "Deleted.Single.2020.1080p.mkv")
	deletedSingleKey := db.NormalizeTransferSrcKey(deletedSingle)
	seed[deletedSingleKey] = directoryMonitorFileFingerprint{
		Path: deletedSingle, Size: 2048, MtimeUnixNano: 1700000000000000000, ProcessedAt: time.Now().Add(-time.Hour).Unix(),
	}

	if err := d.SetConfig(ctx, directoryMonitorStateConfigKey, seed); err != nil {
		t.Fatal(err)
	}

	unmountedStat := func(p string) (os.FileInfo, error) {
		if missingPaths[filepath.Clean(p)] {
			return nil, &os.PathError{Op: "stat", Path: p, Err: syscall.ENOENT}
		}
		return os.Stat(p)
	}

	lexec1 := &batch3CCountingLocalExec{}
	tc1 := chain.NewTransferChain(chain.TransferChainDeps{LocalExec: lexec1, Projector: domain.PathProjector{LocalRoot: libDir}})
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, TransferChain: tc1, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
		StableWindow:        time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
		StatFn:              unmountedStat,
	}); err != nil {
		t.Fatalf("掉盘期间扫描失败: %v", err)
	}

	rawAfter, _, _ := d.GetConfigRaw(ctx, directoryMonitorStateConfigKey)
	persistedAfter := map[string]directoryMonitorFileFingerprint{}
	_ = json.Unmarshal([]byte(rawAfter), &persistedAfter)

	for _, p := range paths {
		if _, ok := persistedAfter[db.NormalizeTransferSrcKey(p)]; !ok {
			t.Fatalf("掉盘挂载点下的指纹被错误裁剪: %s (persisted=%d)", p, len(persistedAfter))
		}
	}
	if _, stillHasDeleted := persistedAfter[deletedSingleKey]; stillHasDeleted {
		t.Fatalf("非空根目录下的正常单条已删文件指纹应被裁剪")
	}

	// 模拟 NAS 重新挂载恢复：原 5 个文件以相同 size 和 mtime 回归
	for _, p := range paths {
		if err := os.WriteFile(p, make([]byte, sizes[p]), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := time.Unix(0, mtimes[p])
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	lexec2 := &batch3CCountingLocalExec{}
	tc2 := chain.NewTransferChain(chain.TransferChainDeps{LocalExec: lexec2, Projector: domain.PathProjector{LocalRoot: libDir}})
	if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, TransferChain: tc2, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
		StableWindow:        time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
	}); err != nil {
		t.Fatalf("重新挂载后扫描失败: %v", err)
	}
	if lexec2.count() != 0 {
		t.Fatalf("重新挂载后原文件必须命中保留指纹 0 重整，实际重整=%d", lexec2.count())
	}
}

// TestBatch3C_H20R0509_CrossLibraryBatchRelPathIsolated 验证 H20-R05-09：
// 1. 不同目标库（libA / libB）同轮整理同名影片互不干扰，空目标库不加 -part2；
// 2. 同一目标库内两个不同源文件撞名时仍正常追加 -part2 防覆盖。
func TestBatch3C_H20R0509_CrossLibraryBatchRelPathIsolated(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	dlA := filepath.Join(base, "dlA")
	dlB := filepath.Join(base, "dlB")
	libA := filepath.Join(base, "libA")
	libB := filepath.Join(base, "libB")
	for _, d := range []string{dlA, dlB, libA, libB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name": "monA", "priority": 0,
			"download_path": dlA, "library_storage": "local", "library_path": libA,
			"monitor_type": "monitor", "transfer_type": "copy",
			"library_type_folder": false, "library_category_folder": false,
		},
		map[string]any{
			"name": "monB", "priority": 1,
			"download_path": dlB, "library_storage": "local", "library_path": libB,
			"monitor_type": "monitor", "transfer_type": "copy",
			"library_type_folder": false, "library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	fileTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)
	now := fileTime.Add(2 * time.Minute)
	subA2 := filepath.Join(dlA, "dup")
	_ = os.MkdirAll(subA2, 0o755)
	for _, p := range []string{
		filepath.Join(dlA, "Ocean.Voyage.2024.1080p.mkv"),
		filepath.Join(subA2, "Ocean.Voyage.2024.1080p.mkv"), // 与 dlA 内首文件同库撞名
		filepath.Join(dlB, "Ocean.Voyage.2024.1080p.mkv"),   // 独立目标库 libB
	} {
		if err := os.WriteFile(p, []byte("mock-media-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, fileTime, fileTime); err != nil {
			t.Fatal(err)
		}
	}

	offlineMC := chain.NewMediaChain(app.APIServer.Deps().Recognizer, &offlineMetadataGateway{
		byTitle: map[string]*domain.MediaInfo{
			"ocean voyage": {Type: domain.MediaTypeMovie, Title: "Ocean Voyage", Year: "2024", TMDBID: 990101},
		},
	})
	tfDeps := transferJobDeps{
		DB: app.DB, Config: app.Config, MediaChain: offlineMC,
		Recognizer: app.APIServer.Deps().Recognizer, CategoryMatcher: app.APIServer.Deps().CategoryMatcher,
		TransferChain: app.TransferChain, DefaultMediaRoot: filepath.Join(base, "default_media"),
	}
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:               func() time.Time { return now },
		StableWindow:        30 * time.Second,
		SizeRecheckInterval: 20 * time.Millisecond,
	}); err != nil {
		t.Fatalf("directory monitor 失败: %v", err)
	}

	// 1. libB 必须得到干净无 -part2 后缀的目标文件
	var libBMKVs []string
	_ = filepath.WalkDir(libB, func(p string, d os.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && filepath.Ext(p) == ".mkv" {
			libBMKVs = append(libBMKVs, filepath.Base(p))
		}
		return nil
	})
	if len(libBMKVs) != 1 || strings.Contains(libBMKVs[0], "-part") {
		t.Fatalf("独立目标库 libB 不应附加 -part2 后缀，实际 files=%v", libBMKVs)
	}

	// 2. 同目标库 libA 内两个撞名文件应分别落盘原名与 -part2
	var libAMKVs []string
	_ = filepath.WalkDir(libA, func(p string, d os.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && filepath.Ext(p) == ".mkv" {
			libAMKVs = append(libAMKVs, filepath.Base(p))
		}
		return nil
	})
	if len(libAMKVs) != 2 {
		t.Fatalf("同目标库 libA 内两个撞名文件应全部保留防覆盖，实际 files=%v", libAMKVs)
	}
	hasPart2InA := false
	for _, name := range libAMKVs {
		if strings.Contains(name, "-part2") {
			hasPart2InA = true
		}
	}
	if !hasPart2InA {
		t.Fatalf("同目标库 libA 撞名应生成 -part2，实际 files=%v", libAMKVs)
	}
}

// TestBatch3C_H20R0510_SkippedRuleChangeRecoveryAndSiblingTempCompanionGuard 验证 H20-R05-10：
// (a) Skipped 指纹绑定规则签名：同规则复扫保持跳过，修改 overwrite_mode="always" 或切换 library_path 后立即解除跳过重整；
// (b) 普通视频同目录存在同文件/同 stem 的 .part / .!qB / .PART 临时伴生文件时主片暂缓不被移走，同时同目录无关视频正常整理；待临时文件移除后正常入库。
func TestBatch3C_H20R0510_SkippedRuleChangeRecoveryAndSiblingTempCompanionGuard(t *testing.T) {
	t.Run("skipped_recovers_after_overwrite_mode_change", func(t *testing.T) {
		ctx := context.Background()
		app, _, _, cleanup := newTestAppAndAuth(t)
		defer cleanup()

		base := t.TempDir()
		watchDL := filepath.Join(base, "downloads", "watch")
		libA := filepath.Join(base, "library_a")
		for _, d := range []string{watchDL, libA} {
			_ = os.MkdirAll(d, 0o755)
		}

		srcFile := filepath.Join(watchDL, "Sample.Show.S01E01.1080p.mkv")
		oldSeed := filepath.Join(base, "seed", "Sample.Show.S01E01.720p.mkv")
		_ = os.MkdirAll(filepath.Dir(oldSeed), 0o755)
		oldContent := []byte("old-720p-content")
		newContent := []byte("new-1080p-remux-content-larger")
		_ = os.WriteFile(oldSeed, oldContent, 0o644)
		_ = os.WriteFile(srcFile, newContent, 0o644)
		stableTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)
		_ = os.Chtimes(srcFile, stableTime, stableTime)

		offlineMC := chain.NewMediaChain(
			app.APIServer.Deps().Recognizer,
			&offlineMetadataGateway{
				byTitle: map[string]*domain.MediaInfo{
					"sample show": {Type: domain.MediaTypeTV, Title: "Sample Show", Year: "2026", TMDBID: 990318},
				},
			},
		)
		var transferCalls atomic.Int32
		countingExec := &batch3CCountingLocalExec{
			onTransferFn: func() { transferCalls.Add(1) },
		}
		customTC := chain.NewTransferChain(chain.TransferChainDeps{
			Projector:    domain.PathProjector{LocalRoot: libA},
			LocalExec:    countingExec,
			HistoryStore: chain.NewDBTransferHistoryStore(app.DB),
		})
		defer customTC.Close()

		relPath, err := domain.NewMediaRelPath("Sample Show (2026) {tmdb-990318}/Season 01/Sample Show - S01E01 - 1080p.mkv")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := customTC.Execute(ctx, chain.TransferTask{
			SrcStorage:   "local",
			SrcPath:      oldSeed,
			DestStorage:  "local",
			DestRoot:     libA,
			MediaRelPath: relPath,
			Mode:         chain.TransferModeLocalCopy,
			Media:        &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Sample Show", Year: "2026", TMDBID: 990318},
		}); err != nil {
			t.Fatal(err)
		}
		existingLibAFile := filepath.Join(libA, filepath.FromSlash(relPath.String()))
		transferCalls.Store(0)

		setRule := func(libPath, overwriteMode string) {
			t.Helper()
			if err := app.DB.SetConfig(ctx, "Directories", []any{
				map[string]any{
					"name":                    "watch-tv",
					"priority":                0,
					"download_path":           watchDL,
					"library_storage":         "local",
					"library_path":            libPath,
					"monitor_type":            "monitor",
					"transfer_type":           "copy",
					"overwrite_mode":          overwriteMode,
					"media_type":              "电视剧",
					"library_type_folder":     false,
					"library_category_folder": false,
				},
			}); err != nil {
				t.Fatal(err)
			}
		}

		tfDeps := transferJobDeps{
			DB:               app.DB,
			Config:           app.Config,
			MediaChain:       offlineMC,
			Recognizer:       app.APIServer.Deps().Recognizer,
			CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
			TransferChain:    customTC,
			DefaultMediaRoot: libA,
		}

		// Round 1: overwrite_mode="never" 命中目标已存在跳过，记录 Skipped 指纹
		setRule(libA, "never")
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:               func() time.Time { return stableTime.Add(5 * time.Minute) },
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
		}); err != nil {
			t.Fatal(err)
		}
		if transferCalls.Load() != 0 {
			t.Fatalf("overwrite_mode=never 跳过时不应调用 TransferLocal，实际=%d", transferCalls.Load())
		}
		st, _ := loadDirectoryMonitorState(ctx, app.DB)
		fp := st[db.NormalizeTransferSrcKey(srcFile)]
		if !fp.Skipped || fp.RuleSignature == "" {
			t.Fatalf("Skipped 后应写入带 RuleSignature 的指纹，实际 fp=%+v", fp)
		}

		// Round 2: 同规则复扫仍静默跳过
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:               func() time.Time { return stableTime.Add(6 * time.Minute) },
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
		}); err != nil {
			t.Fatal(err)
		}
		if transferCalls.Load() != 0 {
			t.Fatalf("同规则复扫应继续跳过，实际 calls=%d", transferCalls.Load())
		}

		// Round 3: 将规则改为 overwrite_mode="always"，立即解除跳过并覆盖 libA
		setRule(libA, "always")
		var outAlways scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:               func() time.Time { return stableTime.Add(10 * time.Minute) },
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
			OnOutcome:           func(o scheduler.JobOutcome) { outAlways = o },
		}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(existingLibAFile)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, newContent) || !outAlways.Changed {
			t.Fatalf("修改 overwrite_mode=always 后必须覆写目标文件，实际 content=%q out=%+v", got, outAlways)
		}
	})

	t.Run("skipped_recovers_after_library_path_change", func(t *testing.T) {
		ctx := context.Background()
		app, _, _, cleanup := newTestAppAndAuth(t)
		defer cleanup()

		base := t.TempDir()
		watchDL := filepath.Join(base, "downloads", "watch")
		libA := filepath.Join(base, "library_a")
		libB := filepath.Join(base, "library_b")
		for _, d := range []string{watchDL, libA, libB} {
			_ = os.MkdirAll(d, 0o755)
		}

		srcFile := filepath.Join(watchDL, "Sample.Show.S01E02.1080p.mkv")
		oldSeed := filepath.Join(base, "seed", "Sample.Show.S01E02.720p.mkv")
		_ = os.MkdirAll(filepath.Dir(oldSeed), 0o755)
		_ = os.WriteFile(oldSeed, []byte("old-ep2"), 0o644)
		_ = os.WriteFile(srcFile, []byte("new-ep2-payload"), 0o644)
		stableTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)
		_ = os.Chtimes(srcFile, stableTime, stableTime)

		offlineMC := chain.NewMediaChain(
			app.APIServer.Deps().Recognizer,
			&offlineMetadataGateway{
				byTitle: map[string]*domain.MediaInfo{
					"sample show": {Type: domain.MediaTypeTV, Title: "Sample Show", Year: "2026", TMDBID: 990318},
				},
			},
		)
		relPath, err := domain.NewMediaRelPath("Sample Show (2026) {tmdb-990318}/Season 01/Sample Show - S01E02 - 1080p.mkv")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.TransferChain.Execute(ctx, chain.TransferTask{
			SrcStorage:   "local",
			SrcPath:      oldSeed,
			DestStorage:  "local",
			DestRoot:     libA,
			MediaRelPath: relPath,
			Mode:         chain.TransferModeLocalCopy,
			Media:        &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Sample Show", Year: "2026", TMDBID: 990318},
		}); err != nil {
			t.Fatal(err)
		}

		setRule := func(libPath string) {
			t.Helper()
			if err := app.DB.SetConfig(ctx, "Directories", []any{
				map[string]any{
					"name":                    "watch-tv-lib-switch",
					"priority":                0,
					"download_path":           watchDL,
					"library_storage":         "local",
					"library_path":            libPath,
					"monitor_type":            "monitor",
					"transfer_type":           "copy",
					"overwrite_mode":          "never",
					"media_type":              "电视剧",
					"library_type_folder":     false,
					"library_category_folder": false,
				},
			}); err != nil {
				t.Fatal(err)
			}
		}

		tfDeps := transferJobDeps{
			DB:               app.DB,
			Config:           app.Config,
			MediaChain:       offlineMC,
			Recognizer:       app.APIServer.Deps().Recognizer,
			CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
			TransferChain:    app.TransferChain,
			DefaultMediaRoot: libA,
		}

		// Round 1: 在 libA 下因 overwrite_mode=never 跳过
		setRule(libA)
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:               func() time.Time { return stableTime.Add(5 * time.Minute) },
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
		}); err != nil {
			t.Fatal(err)
		}
		st1, err := loadDirectoryMonitorState(ctx, app.DB)
		if err != nil {
			t.Fatal(err)
		}
		if fp1 := st1[db.NormalizeTransferSrcKey(srcFile)]; !fp1.Skipped || fp1.RuleSignature == "" {
			t.Fatalf("Round 1 预期命中 overwrite_mode=never 跳过并写入 Skipped 指纹，实际 fp=%+v", fp1)
		}

		// Round 2: 切换目标库到全新 libB，立即解除跳过并入库 libB
		setRule(libB)
		var outB scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:               func() time.Time { return stableTime.Add(10 * time.Minute) },
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
			OnOutcome:           func(o scheduler.JobOutcome) { outB = o },
		}); err != nil {
			t.Fatal(err)
		}
		var libBFiles []string
		_ = filepath.WalkDir(libB, func(p string, d os.DirEntry, werr error) error {
			if werr == nil && !d.IsDir() && filepath.Ext(p) == ".mkv" {
				libBFiles = append(libBFiles, p)
			}
			return nil
		})
		if len(libBFiles) != 1 || !outB.Changed {
			t.Fatalf("切换 library_path 到 libB 后应解除 Skipped 并整理入库，实际 libBFiles=%v out=%+v", libBFiles, outB)
		}
	})

	t.Run("sibling_temp_companion_blocks_main_video_only", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		dlDir := filepath.Join(tmp, "downloads")
		libDir := filepath.Join(tmp, "library")
		_ = os.MkdirAll(dlDir, 0o755)
		_ = os.MkdirAll(libDir, 0o755)

		d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h10b.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		if err := d.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "h10b-rule",
				"storage":         "local",
				"download_path":   dlDir,
				"library_storage": "local",
				"library_path":    libDir,
				"transfer_type":   "move",
				"monitor_type":    "monitor",
				"enabled":         true,
			},
		}); err != nil {
			t.Fatal(err)
		}

		oldTime := time.Now().Add(-10 * time.Minute)
		blockedSrc := filepath.Join(dlDir, "Partial.Companion.2024.1080p.mkv")
		partPath := blockedSrc + ".part"
		stemBlockedSrc := filepath.Join(dlDir, "Stem.Companion.2024.1080p.mkv")
		stemPartPath := filepath.Join(dlDir, "Stem.Companion.2024.1080p.PART")
		unrelatedSrc := filepath.Join(dlDir, "Ready.Movie.2024.1080p.mkv")

		for _, p := range []string{blockedSrc, stemBlockedSrc, unrelatedSrc} {
			if err := os.WriteFile(p, []byte("video-payload-2024"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(p, oldTime, oldTime)
		}
		_ = os.WriteFile(partPath, []byte("active-part"), 0o644)
		_ = os.WriteFile(stemPartPath, []byte("active-stem-part"), 0o644)

		lexec := &batch3CCountingLocalExec{rename: true}
		tc := chain.NewTransferChain(chain.TransferChainDeps{LocalExec: lexec, Projector: domain.PathProjector{LocalRoot: libDir}})
		var out1 scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, MediaChain: newTestMatchedMediaChain(nil), TransferChain: tc, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
			OnOutcome:           func(o scheduler.JobOutcome) { out1 = o },
		}); err != nil {
			t.Fatalf("监控执行失败: %v", err)
		}

		if _, err := os.Stat(blockedSrc); err != nil {
			t.Fatalf("存在同文件 .part 伴生临时文件的主视频不得被提前 move: %v", err)
		}
		if _, err := os.Stat(stemBlockedSrc); err != nil {
			t.Fatalf("存在同 stem .PART 伴生临时文件的主视频不得被提前 move: %v", err)
		}
		if _, err := os.Stat(unrelatedSrc); !os.IsNotExist(err) {
			t.Fatalf("同目录无关就绪视频应正常被 move，实际 stat err=%v", err)
		}
		if lexec.count() != 1 {
			t.Fatalf("仅无关就绪视频应整理 1 次，实际 calls=%d out=%+v", lexec.count(), out1)
		}

		// 移除临时伴生文件后，两部主视频在下一轮全部正常入库
		_ = os.Remove(partPath)
		_ = os.Remove(stemPartPath)
		if err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{DB: d, MediaChain: newTestMatchedMediaChain(nil), TransferChain: tc, DefaultMediaRoot: libDir}, nil, directoryMonitorOptions{
			StableWindow:        30 * time.Second,
			SizeRecheckInterval: 20 * time.Millisecond,
		}); err != nil {
			t.Fatalf("移除 .part 后二次扫描失败: %v", err)
		}
		if lexec.count() != 3 {
			t.Fatalf("移除伴生临时文件后应累计整理 3 个文件，实际 calls=%d", lexec.count())
		}
	})
}
