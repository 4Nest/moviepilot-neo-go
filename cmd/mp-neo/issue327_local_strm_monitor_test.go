package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type issue327MonitorSpyProber struct {
	calls atomic.Int32
}

func (p *issue327MonitorSpyProber) ProbeLocal(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	p.calls.Add(1)
	return &domain.StrmMediaInfo{Container: "mkv"}, nil
}

type issue327MonitorSpyScraper struct {
	mu      sync.Mutex
	targets []string
}

func (s *issue327MonitorSpyScraper) ScrapeAfterTransfer(_ context.Context, _ chain.TransferTask, outcome *chain.TransferOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if outcome != nil {
		s.targets = append(s.targets, outcome.DestPath)
	}
	return nil
}

type issue327MonitorSpyRefresher struct {
	mu      sync.Mutex
	targets []string
}

func (r *issue327MonitorSpyRefresher) ScheduleRefresh(_ context.Context, _, targetPath string, _ domain.MediaType) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append(r.targets, targetPath)
	return nil
}

type issue327MonitorSpyCloudExec struct {
	uploadCalls atomic.Int32
}

func (e *issue327MonitorSpyCloudExec) UploadToCloud(_ context.Context, _, _, _ string) (*chain.CloudUploadResult, error) {
	e.uploadCalls.Add(1)
	return &chain.CloudUploadResult{RemoteFileID: "unexpected"}, nil
}

func (e *issue327MonitorSpyCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return nil
}

func (e *issue327MonitorSpyCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{}, nil
}

func TestIssue327_DirectoryMonitorLocalStrmEndToEnd(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)

	base := t.TempDir()
	strmSrcRoot := filepath.Join(base, "strm_source")
	libRoot := filepath.Join(base, "library")
	movieSubDir := filepath.Join(strmSrcRoot, "Collection", "Demo Movie (2024)")
	if err := os.MkdirAll(movieSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	const strmURL = "https://example.invalid/stream/demo-movie-2024"
	movieStrm := filepath.Join(movieSubDir, "Demo Movie (2024) {tmdb-12345}.2160p.HDR10.H265.strm")
	movieSub := filepath.Join(movieSubDir, "Demo Movie (2024) {tmdb-12345}.2160p.HDR10.H265.zh.ass")
	noiseStrm := filepath.Join(movieSubDir, "Demo.Movie.2024.Sample.strm")
	excludedStrm := filepath.Join(movieSubDir, "Demo.BlockedKeyword.2024.strm")

	oldTime := time.Now().Add(-5 * time.Minute)
	for p, content := range map[string]string{
		movieStrm:    strmURL,
		movieSub:     "[Script Info]\nTitle: demo-zh\n",
		noiseStrm:    "https://example.invalid/stream/sample",
		excludedStrm: "https://example.invalid/stream/blocked",
	} {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	if err := database.SetConfig(ctx, "TransferExcludeWords", []any{"BlockedKeyword"}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "local-strm-movies",
			"priority":                0,
			"storage":                 "local",
			"download_path":           strmSrcRoot,
			"library_storage":         "local",
			"library_path":            libRoot,
			"monitor_type":            "monitor",
			"monitor_mode":            "compatibility",
			"transfer_type":           "copy",
			"renaming":                true,
			"scraping":                true,
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	prober := &issue327MonitorSpyProber{}
	scraper := &issue327MonitorSpyScraper{}
	refresher := &issue327MonitorSpyRefresher{}
	cloudExec := &issue327MonitorSpyCloudExec{}

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: libRoot, CloudRoot: "/media", StrmRoot: filepath.Join(base, "strm_out")},
		LocalExec:    &localTransferExecutor{},
		CloudExec:    cloudExec,
		Prober:       prober,
		StrmStore:    database,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Scraper:      scraper,
		Refresher:    refresher,
	})
	defer tc.Close()

	deps := transferJobDeps{
		DB:               database,
		MediaChain:       newTestMatchedMediaChain(nil),
		TransferChain:    tc,
		DefaultMediaRoot: libRoot,
	}

	var firstOutcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		NowFn:        time.Now,
		StableWindow: time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { firstOutcome = o },
	}); err != nil {
		t.Fatalf("首轮目录监控整理本地 .strm 失败: %v", err)
	}
	if !firstOutcome.Changed {
		t.Fatalf("期望首轮目录监控产出变更，实际=%+v", firstOutcome)
	}
	if got := firstOutcome.Metrics["count"]; got != 1 {
		t.Fatalf("期望仅入库 1 个正片 .strm，实际 count=%v metrics=%+v", got, firstOutcome.Metrics)
	}
	if prober.calls.Load() != 0 {
		t.Fatalf("本地 .strm 目录监控严禁调用 ProbeLocal，实际调用=%d", prober.calls.Load())
	}
	if cloudExec.uploadCalls.Load() != 0 {
		t.Fatalf("本地 .strm 目录监控严禁触发云端上传，实际调用=%d", cloudExec.uploadCalls.Load())
	}

	// 校验 transferhistory 已落库，目标文件与伴生字幕正确落盘，且刮削与局部刷新均已触发
	histories, total, err := database.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(histories) != 1 {
		t.Fatalf("期望写入 1 条 transferhistory，实际 total=%d items=%+v", total, histories)
	}
	h := histories[0]
	if !h.Status || h.Src != movieStrm || h.DestStorage != "local" || !strings.HasSuffix(strings.ToLower(h.Dest), ".strm") {
		t.Fatalf("transferhistory 记录异常: %+v", h)
	}
	data, err := os.ReadFile(h.Dest)
	if err != nil || string(data) != strmURL {
		t.Fatalf("目标 .strm 文件内容异常: dest=%s err=%v got=%q", h.Dest, err, string(data))
	}
	// 源 .strm 在 copy 模式下必须完好保留
	if _, err := os.Stat(movieStrm); err != nil {
		t.Fatalf("copy 模式下源 .strm 应保留: %v", err)
	}
	// 同名伴生字幕应随同复制到目标目录并对齐新 stem
	destSub := strings.TrimSuffix(h.Dest, filepath.Ext(h.Dest)) + ".zh.ass"
	if _, err := os.Stat(destSub); err != nil {
		t.Fatalf("期望伴生字幕同步落盘 %s: %v", destSub, err)
	}
	if len(scraper.targets) != 1 || scraper.targets[0] != h.Dest {
		t.Fatalf("期望 scraping:true 触发刮削目标 %q，实际=%+v", h.Dest, scraper.targets)
	}
	if len(refresher.targets) != 1 || refresher.targets[0] != h.Dest {
		t.Fatalf("期望触发媒体服务器局部刷新目标 %q，实际=%+v", h.Dest, refresher.targets)
	}
	// 验证 {tmdb-id} 与 [tmdb=xxx] 命名风格的 .strm 均能正确解析出标题、年份与规格
	for _, sample := range []struct {
		name      string
		wantYear  string
		wantPix   string
	}{
		{name: "Demo Movie (2024) {tmdb-12345}.2160p.HDR10.H265.strm", wantYear: "2024", wantPix: "2160p"},
		{name: "Another Film (2023) [tmdb=54321].1080p.WEB-DL.strm", wantYear: "2023", wantPix: "1080p"},
	} {
		pm := metainfo.ParsePath(sample.name)
		if pm == nil || pm.Year != sample.wantYear || !strings.EqualFold(pm.ResourcePix, sample.wantPix) {
			t.Fatalf("解析 .strm 样本 %q 异常: got=%+v", sample.name, pm)
		}
	}

	// 验证二次扫描幂等（写入了 DirectoryMonitorProcessedState 指纹后不再重复整理）
	var secondOutcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		NowFn:        time.Now,
		StableWindow: time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { secondOutcome = o },
	}); err != nil {
		t.Fatalf("次轮目录监控失败: %v", err)
	}
	if secondOutcome.Changed {
		t.Fatalf("已整理过的 .strm 次轮扫描应幂等 0 变更，实际=%+v", secondOutcome)
	}
}

func TestIssue327_DirectoryMonitorLocalStrmMoveAndCloudRuleBlocked(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)

	base := t.TempDir()
	moveSrcRoot := filepath.Join(base, "strm_move_src")
	moveLibRoot := filepath.Join(base, "library_move")
	cloudSrcRoot := filepath.Join(base, "strm_cloud_src")

	moveStrm := filepath.Join(moveSrcRoot, "Demo.Show.S01", "Demo.Show.S01E01.strm")
	cloudStrm := filepath.Join(cloudSrcRoot, "Demo.Movie.2025.strm")
	for _, p := range []string{moveStrm, cloudStrm} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("https://example.invalid/stream/item"), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-5 * time.Minute)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(moveLibRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "local-strm-move",
			"priority":                0,
			"storage":                 "local",
			"download_path":           moveSrcRoot,
			"library_storage":         "local",
			"library_path":            moveLibRoot,
			"monitor_type":            "monitor",
			"monitor_mode":            "fast",
			"transfer_type":           "move",
			"renaming":                true,
			"scraping":                false,
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":            "local-strm-to-u115-forbidden",
			"priority":        1,
			"storage":         "local",
			"download_path":   cloudSrcRoot,
			"library_storage": "u115",
			"library_path":    "/media/cloud",
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
		},
	}); err != nil {
		t.Fatal(err)
	}

	cloudExec := &issue327MonitorSpyCloudExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: moveLibRoot, CloudRoot: "/media/cloud"},
		LocalExec:    &localTransferExecutor{},
		CloudExec:    cloudExec,
		StrmStore:    database,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	defer tc.Close()

	warnLog := &spyWarnLogger{}
	var outcome scheduler.JobOutcome
	err := runDirectoryMonitorWithOptions(ctx, transferJobDeps{
		DB:               database,
		MediaChain:       newTestMatchedMediaChain(nil),
		TransferChain:    tc,
		DefaultMediaRoot: moveLibRoot,
		Logger:           warnLog,
	}, nil, directoryMonitorOptions{
		NowFn:        time.Now,
		StableWindow: time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { outcome = o },
	})
	if err != nil {
		t.Fatalf("目录监控执行失败: %v", err)
	}
	if outcome.Metrics["count"] != 1 {
		t.Fatalf("期望仅 move 规则成功入库 1 个 .strm，实际 metrics=%+v", outcome.Metrics)
	}
	if _, err := os.Stat(moveStrm); !os.IsNotExist(err) {
		t.Fatalf("move 模式下源 .strm 应被移走，实际 err=%v", err)
	}
	if _, err := os.Stat(cloudStrm); err != nil {
		t.Fatalf("指向云盘的本地 .strm 必须被拦截且保持原件不动: %v", err)
	}
	if cloudExec.uploadCalls.Load() != 0 {
		t.Fatalf("指向云盘的本地 .strm 严禁触发云端上传，实际调用=%d", cloudExec.uploadCalls.Load())
	}
}

func TestIssue327_EnsureUniqueBatchRelPathPreservesStrmExt(t *testing.T) {
	used := make(map[string]int)
	rel1, err := domain.NewMediaRelPath("Movies/Demo Movie (2024)/Demo Movie (2024).strm")
	if err != nil {
		t.Fatal(err)
	}
	got1 := ensureUniqueBatchRelPath(rel1, used, "/media/strm/a.strm", "/media/strm")
	got2 := ensureUniqueBatchRelPath(rel1, used, "/media/strm/b.strm", "/media/strm")
	if got1.String() != rel1.String() {
		t.Fatalf("首个路径不应改动: got=%s", got1.String())
	}
	if got2.String() != "Movies/Demo Movie (2024)/Demo Movie (2024)-part2.strm" {
		t.Fatalf("冲突去重应保留 .strm 扩展名在末尾，实际 got=%s", got2.String())
	}
}

func TestIssue327_LocalProberAdapterSkipsStrmGracefully(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	strmPath := filepath.Join(t.TempDir(), "Demo.Movie.2024.strm")
	if err := os.WriteFile(strmPath, []byte(srv.URL+"/stream/demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	adapter := &localProberAdapter{prober: metainfo.NewLocalProber(metainfo.ProbeOptions{})}
	info, err := adapter.ProbeLocal(context.Background(), strmPath)
	if err != nil || info != nil {
		t.Fatalf("期望 localProberAdapter 对 .strm 优雅返回 nil, nil，实际 info=%+v err=%v", info, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("严禁对 .strm 内部 URL 发起请求，实际命中=%d", hits.Load())
	}
}

func TestIssue327_U115DirectoryMonitorIgnoresCloudStrm(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	if err := database.SetConfig(ctx, api.CloudSuiteEnabledKey, true); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "u115-watch",
			"priority":        0,
			"storage":         "u115",
			"download_path":   "/inbox",
			"library_storage": "u115",
			"library_path":    "/library",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
		},
	}); err != nil {
		t.Fatal(err)
	}

	strmRoot := filepath.Join(t.TempDir(), "strm_out")
	cloudExec := newSpyCloudExec()
	tc, _, _ := newIssue296TransferEnv(t, database, cloudExec, strmRoot)
	defer tc.Close()

	now := time.Now()
	mon := newU115DirectoryMonitor(transferJobDeps{
		DB:              database,
		TransferChain:   tc,
		DefaultStrmRoot: strmRoot,
	}, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return now },
		StableWindow:     time.Second,
		DisableAutoTimer: true,
	})
	defer mon.Close(ctx)

	// 1. 直接推送云端 .strm 变更事件：必须直接忽略，0 入队
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		StorageSlug:  "u115",
		Kind:         cloud115.TreeChangeAdd,
		RemoteFileID: "fid-cloud-strm",
		PickCode:     "pc-cloud-strm",
		CloudPath:    "/inbox/Demo.Movie.2024.strm",
		FileSize:     128,
		IsDir:        false,
	})
	if mon.PendingCount() != 0 {
		t.Fatalf("115 目录监控收到云端 .strm 事件不应入队，实际 PendingCount=%d", mon.PendingCount())
	}

	// 2. 在云端缓存树目录下同时放 .strm 与 .mkv，验证 expandFromTreeCache 严格过滤 .strm 只保留 .mkv
	if err := database.UpsertCloudFileCacheBatch(ctx, []db.CloudFileCacheRecord{
		{
			StorageSlug:  "u115",
			RemoteFileID: "cid-dir-1",
			ParentCID:    "0",
			CloudPath:    "/inbox/Pack/",
			IsDir:        true,
			UpdatedAt:    now,
		},
		{
			StorageSlug:  "u115",
			RemoteFileID: "fid-strm-in-dir",
			ParentCID:    "cid-dir-1",
			PickCode:     "pc-strm-in-dir",
			CloudPath:    "/inbox/Pack/Demo.Movie.2024.strm",
			FileSize:     128,
			IsDir:        false,
			UpdatedAt:    now,
		},
		{
			StorageSlug:  "u115",
			RemoteFileID: "fid-mkv-in-dir",
			ParentCID:    "cid-dir-1",
			PickCode:     "pc-mkv-in-dir",
			CloudPath:    "/inbox/Pack/Demo.Movie.2024.mkv",
			FileSize:     1024 * 1024 * 500,
			IsDir:        false,
			UpdatedAt:    now,
		},
	}); err != nil {
		t.Fatal(err)
	}

	cands, hasChild := mon.expandFromCloudFileCache(ctx, "cid-dir-1", "/inbox/Pack", "/inbox", make(map[string][]cloud115.FileItem))
	if !hasChild || len(cands) != 1 || cands[0].Name != "Demo.Movie.2024.mkv" {
		t.Fatalf("115 目录监控展开云端目录时应严格跳过 .strm 仅保留真实视频，实际=%+v", cands)
	}
}
