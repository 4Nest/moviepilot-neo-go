package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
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
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type spyU115Guard struct {
	mu      sync.Mutex
	cooling bool
	until   time.Time
	reason  string
}

func (g *spyU115Guard) TransferGuardStatus() (bool, time.Time, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cooling, g.until, g.reason
}

func (g *spyU115Guard) SetCooling(cooling bool, until time.Time, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cooling = cooling
	g.until = until
	g.reason = reason
}

type spyCloudExec struct {
	mu           sync.Mutex
	renameCalls  []string
	moveCalls    []string
	movedByID    map[string]string
	renamedByID  map[string]string
	moveErr      error
	statByPath   map[string]*chain.CloudFileStat
}

func newSpyCloudExec() *spyCloudExec {
	return &spyCloudExec{
		movedByID:   make(map[string]string),
		renamedByID: make(map[string]string),
		statByPath:  make(map[string]*chain.CloudFileStat),
	}
}

func (s *spyCloudExec) UploadToCloud(context.Context, string, string, string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{}, nil
}

func (s *spyCloudExec) RenameCloudFile(_ context.Context, _ string, remoteFileID, newFileName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renameCalls = append(s.renameCalls, remoteFileID+"->"+newFileName)
	s.renamedByID[remoteFileID] = newFileName
	return nil
}

func (s *spyCloudExec) MoveCloudFile(_ context.Context, _ string, remoteFileID, targetCloudDir string) (*chain.CloudUploadResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moveErr != nil {
		return nil, s.moveErr
	}
	name := s.renamedByID[remoteFileID]
	if name == "" {
		name = remoteFileID + ".mkv"
	}
	finalPath := path.Join(targetCloudDir, name)
	s.moveCalls = append(s.moveCalls, remoteFileID+"->"+finalPath)
	s.movedByID[remoteFileID] = finalPath
	return &chain.CloudUploadResult{
		RemoteFileID: remoteFileID,
		PickCode:     "pc-" + remoteFileID,
		CloudPath:    finalPath,
		FileSize:     1024 * 1024 * 500,
	}, nil
}

func (s *spyCloudExec) StatCloudPath(_ context.Context, _ string, cloudPath string) (*chain.CloudFileStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.statByPath[cloudPath]; ok {
		return st, nil
	}
	return nil, nil
}

func (s *spyCloudExec) DeleteCloudFile(context.Context, string, string, string, bool) error {
	return nil
}

type spyWarnLogger struct {
	mu    sync.Mutex
	warns []string
}

func (l *spyWarnLogger) DebugContext(context.Context, string, ...any) {}
func (l *spyWarnLogger) InfoContext(context.Context, string, ...any)  {}
func (l *spyWarnLogger) WarnContext(_ context.Context, msg string, _ ...any) {
	l.mu.Lock()
	l.warns = append(l.warns, msg)
	l.mu.Unlock()
}

func openIssue296TestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func newIssue296TransferEnv(t *testing.T, database *db.DB, cloudExec chain.CloudTransferExecutor, strmRoot string) (*chain.TransferChain, *strm.Writer, *eventbus.Bus) {
	t.Helper()
	bus := eventbus.New(4)
	t.Cleanup(bus.Close)

	proj := domain.PathProjector{
		LocalRoot: filepath.Join(t.TempDir(), "local_media"),
		CloudRoot: "/媒体库",
		StrmRoot:  strmRoot,
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           database,
	})

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:  proj,
		CloudExec:  cloudExec,
		StrmWriter: &strmWriterAdapter{writer: writer},
		StrmPathResolver: func(cloudPath string, rel domain.MediaRelPath, p domain.PathProjector) string {
			curCfg := api.LoadStrmRuntimeConfig(context.Background(), database, strmRoot, "http://127.0.0.1:3801/redirect")
			return api.ResolveStrmPathForCloud(cloudPath, rel, curCfg, p)
		},
		StrmStore:    database,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Events:       bus,
	})
	return tc, writer, bus
}

// TestIssue296_U115MonitorScanPlanSelfLoopAndNestedSpecificity 验证：
// 1. 仅收集 storage=="u115" 且 monitor_type 为 monitor/all 的启用规则；
// 2. 与 115 媒体库路径或 STRM 映射目录重合、互为父子路径、根目录 "/" 全部跳过并记入 SkippedOverlaps；
// 3. 嵌套父子监控目录按最具体路径优先匹配且去重；
// 4. resolveDirectoryRuleForStorageMediaSource 与 resolveU115MonitorDirectoryPolicy 严格隔离 local/u115 不串库。
func TestIssue296_U115MonitorScanPlanSelfLoopAndNestedSpecificity(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": strmRoot,
		"custom_mappings": []map[string]any{
			{
				"storage_slug": "u115",
				"cloud_dir":    "/STRM映射库",
				"strm_dir":     filepath.Join(strmRoot, "strm_mapped"),
				"enabled":      true,
				"auto_sync":    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "Directories", []any{
		// 有效：父监控目录
		map[string]any{
			"name":            "115通用待整理",
			"priority":        0,
			"storage":         "u115",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/媒体库",
		},
		// 有效：嵌套子监控目录（最具体路径优先）
		map[string]any{
			"name":            "115动漫待整理",
			"priority":        1,
			"storage":         "u115",
			"download_path":   "/待整理/动漫",
			"monitor_type":    "all",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/动漫库",
		},
		// 冲突 1：源目录与媒体库路径重合
		map[string]any{
			"name":            "重合自循环",
			"priority":        2,
			"storage":         "u115",
			"download_path":   "/媒体库",
			"monitor_type":    "monitor",
			"library_storage": "u115",
			"library_path":    "/媒体库",
		},
		// 冲突 2：源目录是媒体库子路径
		map[string]any{
			"name":            "子路径自循环",
			"priority":        3,
			"storage":         "u115",
			"download_path":   "/媒体库/未整理",
			"monitor_type":    "monitor",
			"library_storage": "u115",
			"library_path":    "/独立库",
		},
		// 冲突 3：源目录是媒体库父路径
		map[string]any{
			"name":            "父路径自循环",
			"priority":        4,
			"storage":         "u115",
			"download_path":   "/影视总目录",
			"monitor_type":    "monitor",
			"library_storage": "u115",
			"library_path":    "/影视总目录/媒体库",
		},
		// 冲突 4：源目录与 STRM 自定义映射重合
		map[string]any{
			"name":            "STRM映射重叠",
			"priority":        5,
			"storage":         "u115",
			"download_path":   "/STRM映射库/子目录",
			"monitor_type":    "monitor",
			"library_storage": "u115",
			"library_path":    "/独立库2",
		},
		// 冲突 5：根目录 "/"
		map[string]any{
			"name":            "根目录监控",
			"priority":        6,
			"storage":         "u115",
			"download_path":   "/",
			"monitor_type":    "monitor",
			"library_storage": "u115",
			"library_path":    "/媒体库",
		},
		// 应忽略：非监控类型 / u139 / local 同名路径
		map[string]any{
			"name":            "115手动目录",
			"priority":        7,
			"storage":         "u115",
			"download_path":   "/手动待整理",
			"monitor_type":    "manual",
			"library_storage": "u115",
			"library_path":    "/媒体库",
		},
		map[string]any{
			"name":            "139目录",
			"priority":        8,
			"storage":         "u139",
			"download_path":   "/139待整理",
			"monitor_type":    "monitor",
			"library_storage": "u139",
			"library_path":    "/139媒体库",
		},
		map[string]any{
			"name":            "本地同名目录",
			"priority":        9,
			"storage":         "local",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "link",
			"library_storage": "local",
			"library_path":    "/local_media",
		},
	}); err != nil {
		t.Fatal(err)
	}

	plan := collectU115DirectoryMonitorScanPlan(ctx, database, strmRoot, "http://127.0.0.1:3801/redirect")
	if len(plan.WatchRoots) != 2 || plan.WatchRoots[0] != "/待整理/动漫" || plan.WatchRoots[1] != "/待整理" {
		t.Fatalf("期望 WatchRoots=[/待整理/动漫 /待整理]，实际=%v", plan.WatchRoots)
	}
	if len(plan.SkippedOverlaps) != 5 {
		t.Fatalf("期望 5 条自循环/冲突目录被跳过，实际=%+v", plan.SkippedOverlaps)
	}

	// 嵌套子目录命中时最具体路径优先
	if root, ok := matchU115MonitorRoot("/待整理/动漫/Test.Show.S01E01.mkv", plan); !ok || root != "/待整理/动漫" {
		t.Fatalf("嵌套监控目录应最具体路径优先，got root=%q ok=%v", root, ok)
	}
	if root, ok := matchU115MonitorRoot("/待整理/Movie.2025.mkv", plan); !ok || root != "/待整理" {
		t.Fatalf("普通监控目录应命中 /待整理，got root=%q ok=%v", root, ok)
	}
	if _, ok := matchU115MonitorRoot("/媒体库/Movie.2025.mkv", plan); ok {
		t.Fatalf("媒体库目录文件绝不能命中监控根")
	}

	// 验证规则解析按 storage 隔离不串库且返回 TransferModeCloud115Move
	polAnime, ok := resolveU115MonitorDirectoryPolicy(ctx, database, "/待整理/动漫/Test.Show.S01E01.mkv", domain.MediaTypeTV, "", api.DefaultStagingPrefixes, plan)
	if !ok || polAnime.DestStorage != "u115" || polAnime.DestRoot != "/动漫库" || polAnime.Mode != chain.TransferModeCloud115Move {
		t.Fatalf("115 嵌套监控目录策略解析异常: ok=%v pol=%+v", ok, polAnime)
	}
	polLocal := resolveDirectoryRuleForStorageMediaSource(ctx, database, "local", "/待整理/Movie.2025.mkv", domain.MediaTypeMovie, "", "/fallback")
	if polLocal.DestStorage != "local" || polLocal.DestRoot != "/local_media" {
		t.Fatalf("本地同名目录不应串库到 115 规则: got=%+v", polLocal)
	}
	polU115Direct := resolveDirectoryRuleForStorageMediaSource(ctx, database, "u115", "/待整理/Movie.2025.mkv", domain.MediaTypeMovie, "", "/fallback")
	if polU115Direct.DestStorage != "u115" || polU115Direct.DestRoot != "/媒体库" || polU115Direct.Mode != chain.TransferModeCloud115Move {
		t.Fatalf("resolveDirectoryRuleForStorageMediaSource(u115) 应解析为云端移动模式: got=%+v", polU115Direct)
	}
}

// TestIssue296_U115LifeEventSingleFileBatchDedupDebounceAndStrmLoopGuard 验证：
// 1. 批量重复 LifeEvent 合并去重与延迟稳定窗口；
// 2. 到期后自动执行云端整理（改名+移动）并联动生成 .strm 与 transferhistory；
// 3. 整理自身触发的 Rename/Move LifeEvent 及重启后重放事件均被防回环与持久化状态拦截。
func TestIssue296_U115LifeEventSingleFileBatchDedupDebounceAndStrmLoopGuard(t *testing.T) {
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
			"library_type_folder":     true,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	curNow := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	deps := transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}
	mon := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
		NowFn:            nowFn,
		StableWindow:     15 * time.Second,
		MaxBatchWait:     60 * time.Second,
		DisableAutoTimer: true,
	})
	unsub := mon.Bind(bus)
	defer func() {
		unsub()
		mon.Close(context.Background())
	}()

	// 连续发布 3 条指向同一文件的重复/微调事件（模拟批量转存与元信息刷新）
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-movie-1",
		PickCode:     "pc-movie-1",
		SHA1:         "SHA1MOVIE1",
		CloudPath:    "/待整理/Example.Movie.2024.1080p.mkv",
		FileSize:     1024 * 1024 * 800,
		IsDir:        false,
	})
	advance(5 * time.Second)
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-movie-1",
		PickCode:     "pc-movie-1",
		SHA1:         "SHA1MOVIE1",
		CloudPath:    "/待整理/Example.Movie.2024.1080p.mkv",
		FileSize:     1024 * 1024 * 800,
		IsDir:        false,
	})
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:        cloud115.TreeChangeAdd,
		StorageSlug: "u115",
		CloudPath:   "/待整理/Example.Movie.2024.1080p.mkv",
		IsDir:       false,
	})
	_ = bus.WaitIdle(ctx)

	if got := mon.PendingCount(); got != 1 {
		t.Fatalf("同文件重复事件必须合并去重为 1 项，实际 PendingCount=%d", got)
	}

	// 稳定窗口未到期（仅过了 10s < 15s）不应提前触发整理
	advance(10 * time.Second)
	stEarly, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue early error: %v", err)
	}
	if stEarly.Processed != 0 || mon.PendingCount() != 1 {
		t.Fatalf("稳定窗口未满前不应触发整理，got stats=%+v pending=%d", stEarly, mon.PendingCount())
	}

	// 推进越过稳定窗口后触发云端整理 + STRM 生成
	advance(10 * time.Second)
	stDone, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue error: %v", err)
	}
	if stDone.Processed != 1 || stDone.Failed != 0 {
		t.Fatalf("期望成功整理 1 个文件，实际=%+v", stDone)
	}
	if len(spyExec.moveCalls) != 1 || !strings.HasPrefix(spyExec.movedByID["fid-movie-1"], "/媒体库/") {
		t.Fatalf("期望文件已移动至 /媒体库 下，实际 moveCalls=%v", spyExec.moveCalls)
	}

	// 验证 .strm 文件已联动生成在 strmRoot 下
	var foundStrm string
	_ = filepath.WalkDir(strmRoot, func(p string, d os.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(p), ".strm") {
			foundStrm = p
		}
		return nil
	})
	if foundStrm == "" {
		t.Fatalf("期望在 %s 下自动生成 .strm 文件", strmRoot)
	}

	// 模拟整理改名/移动本身回流的 LifeEvent（防自循环第一/二层防线）
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeRename,
		StorageSlug:  "u115",
		RemoteFileID: "fid-movie-1",
		PickCode:     "pc-movie-1",
		CloudPath:    "/待整理/Example Movie (2024).mkv",
	})
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeMove,
		StorageSlug:  "u115",
		RemoteFileID: "fid-movie-1",
		PickCode:     "pc-movie-1",
		CloudPath:    spyExec.movedByID["fid-movie-1"],
		OldCloudPath: "/待整理/Example.Movie.2024.1080p.mkv",
	})
	_ = bus.WaitIdle(ctx)
	if mon.PendingCount() != 0 {
		t.Fatalf("整理自身产生的回环事件必须被拦截，实际 PendingCount=%d", mon.PendingCount())
	}

	// 模拟服务重启（全新实例，内存 recentSelfOps 为空），重放相同事件仍被持久化状态 + transferhistory 拦截
	monRestarted := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
		NowFn:            nowFn,
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer monRestarted.Close(context.Background())
	monRestarted.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-movie-1",
		PickCode:     "pc-movie-1",
		SHA1:         "SHA1MOVIE1",
		CloudPath:    "/待整理/Example.Movie.2024.1080p.mkv",
		FileSize:     1024 * 1024 * 800,
	})
	stReplay, err := monRestarted.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow after restart failed: %v", err)
	}
	if stReplay.Processed != 0 || len(spyExec.moveCalls) != 1 {
		t.Fatalf("重启后重放已整理事件不得重复整理，got stats=%+v moveCalls=%d", stReplay, len(spyExec.moveCalls))
	}
}

// TestIssue296_U115LifeEventFolderTransferCacheAndAPIFallbackExpand 验证整文件夹转存：
// 1. 本地 cloud_file_cache 命中时零 API 消耗展开正片与伴生字幕，跳过 Sample 噪音与 BDMV 碎流，并与直接单文件事件去重；
// 2. 本地缓存缺失时按需受控列举 115 API 展开并回写缓存。
func TestIssue296_U115LifeEventFolderTransferCacheAndAPIFallbackExpand(t *testing.T) {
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
			"name":                    "115整目录监控",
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

	// Mock 115 OpenAPI（用于统计 API 调用并支持缓存缺失时的受控列举）
	var listAPICalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/open/ufile/files") {
			listAPICalls.Add(1)
			cid := r.URL.Query().Get("cid")
			if cid == "dir-nocache" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": []map[string]any{
						{
							"fid":  "fid-api-1",
							"pid":  "dir-nocache",
							"fn":   "Fallback.Movie.2025.2160p.mkv",
							"pc":   "pc-api-1",
							"sha1": "SHA1API1",
							"fs":   2048000,
							"fc":   "1",
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{}})
	}))
	defer srv.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
		TreeStore:      api.NewDBCloudTreeStore(database),
	})
	t.Cleanup(cli.Close)

	// 场景 A：预置本地 cloud_file_cache 整文件夹（含 2 集正片 + 1 条伴生字幕 + 1 个 Sample 噪音 + 1 个命中屏蔽词文件 + 1 个 BDMV 原盘子目录）
	if err := database.SetConfig(ctx, "TRANSFER_EXCLUDE_WORDS", "CAMRip"); err != nil {
		t.Fatal(err)
	}
	seed := []db.CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "dir-show", ParentCID: "dir-watch", CloudPath: "/待整理/Demo.Show.S01/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "fid-ep1", ParentCID: "dir-show", PickCode: "pc-ep1", CloudPath: "/待整理/Demo.Show.S01/Demo.Show.S01E01.mkv", FileSize: 1000, IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "fid-sub1", ParentCID: "dir-show", PickCode: "pc-sub1", CloudPath: "/待整理/Demo.Show.S01/Demo.Show.S01E01.chs.ass", FileSize: 100, IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "fid-ep2", ParentCID: "dir-show", PickCode: "pc-ep2", CloudPath: "/待整理/Demo.Show.S01/Demo.Show.S01E02.mkv", FileSize: 1000, IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "fid-sample", ParentCID: "dir-show", PickCode: "pc-smp", CloudPath: "/待整理/Demo.Show.S01/Demo.Show.Sample.mkv", FileSize: 100, IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "fid-excl", ParentCID: "dir-show", PickCode: "pc-excl", CloudPath: "/待整理/Demo.Show.S01/Demo.Show.S01E03.CAMRip.mkv", FileSize: 100, IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "dir-bdroot", ParentCID: "dir-show", CloudPath: "/待整理/Demo.Show.S01/BonusDisc/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "dir-bdmv", ParentCID: "dir-bdroot", CloudPath: "/待整理/Demo.Show.S01/BonusDisc/BDMV/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "fid-m2ts", ParentCID: "dir-bdmv", CloudPath: "/待整理/Demo.Show.S01/BonusDisc/BDMV/00001.m2ts", FileSize: 5000, IsDir: false},
	}
	if err := database.UpsertCloudFileCacheBatch(ctx, seed); err != nil {
		t.Fatal(err)
	}

	mon := newU115DirectoryMonitor(transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		Cloud115:               cli,
		CloudGuardChecker:      cli,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}, u115DirectoryMonitorOptions{
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	// 同时收到目录事件 + 其中一集的单文件事件，应合并去重且零 API 列举
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "dir-show",
		CloudPath:    "/待整理/Demo.Show.S01",
		IsDir:        true,
	})
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-ep1",
		PickCode:     "pc-ep1",
		CloudPath:    "/待整理/Demo.Show.S01/Demo.Show.S01E01.mkv",
		FileSize:     1000,
		IsDir:        false,
	})

	stA, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("场景 A FlushNow 失败: %v", err)
	}
	if listAPICalls.Load() != 0 {
		t.Fatalf("本地 cloud_file_cache 命中时不应调用 115 列举 API，实际调用=%d", listAPICalls.Load())
	}
	if stA.Processed != 2 || stA.Excluded != 2 {
		t.Fatalf("期望整理 2 集正片、过滤 2 个（Sample 噪音 + 屏蔽词，且跳过 BDMV），实际=%+v", stA)
	}
	if _, movedSub := spyExec.movedByID["fid-sub1"]; !movedSub {
		t.Fatalf("期望同目录伴生字幕 fid-sub1 同步改名并移动，实际 movedByID=%v", spyExec.movedByID)
	}
	if _, movedM2TS := spyExec.movedByID["fid-m2ts"]; movedM2TS {
		t.Fatalf("BDMV 原盘内部 m2ts 不得被拆流整理")
	}

	// 场景 B：本地缓存无子节点的整文件夹，触发按需受控 API 列举并回写缓存
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "dir-nocache",
		CloudPath:    "/待整理/NoCache.Movie",
		IsDir:        true,
	})
	stB, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("场景 B FlushNow 失败: %v", err)
	}
	if listAPICalls.Load() != 1 || stB.Processed != 1 {
		t.Fatalf("期望受控 API 列举 1 次并整理 1 个文件，实际 apiCalls=%d stats=%+v", listAPICalls.Load(), stB)
	}
	if cached, cerr := database.GetCloudFileCacheByID(ctx, "u115", "fid-api-1"); cerr != nil || cached == nil {
		t.Fatalf("受控列举结果应回写 cloud_file_cache，err=%v cached=%+v", cerr, cached)
	}
}

// TestIssue296_U115MonitorCloudGuardDeferAndResume 验证风控冷却期内暂缓待处理项（不丢弃、不高频重试），冷却恢复后自动续跑整理。
func TestIssue296_U115MonitorCloudGuardDeferAndResume(t *testing.T) {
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
			"name":            "115风控测试",
			"storage":         "u115",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/媒体库",
			"strm_output_dir": strmRoot,
			"scraping":        false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	curNow := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
	guard := &spyU115Guard{
		cooling: true,
		until:   curNow.Add(5 * time.Minute),
		reason:  "40140125 rate limit",
	}

	mon := newU115DirectoryMonitor(transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		CloudGuardChecker:      guard,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return curNow },
		StableWindow:     10 * time.Second,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-guard-1",
		PickCode:     "pc-guard-1",
		CloudPath:    "/待整理/Guarded.Movie.2025.mkv",
		FileSize:     2048,
	})

	// 超过稳定窗口但仍在风控冷却期内：暂缓且保留在 pending 中
	curNow = curNow.Add(20 * time.Second)
	stCooling, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue during cooldown error: %v", err)
	}
	if stCooling.Deferred != 1 || stCooling.Processed != 0 || mon.PendingCount() != 1 || len(spyExec.moveCalls) != 0 {
		t.Fatalf("冷却期内应暂缓保留待处理项且不调用移动，stats=%+v pending=%d moves=%d", stCooling, mon.PendingCount(), len(spyExec.moveCalls))
	}

	// 冷却结束后推进时钟到恢复时间之后，立即自动整理入库
	guard.SetCooling(false, time.Time{}, "")
	curNow = curNow.Add(6 * time.Minute)
	stResumed, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue after cooldown error: %v", err)
	}
	if stResumed.Processed != 1 || mon.PendingCount() != 0 || len(spyExec.moveCalls) != 1 {
		t.Fatalf("冷却恢复后应自动整理暂缓项，stats=%+v pending=%d moves=%d", stResumed, mon.PendingCount(), len(spyExec.moveCalls))
	}
}

// TestIssue296_U115MonitorWithoutStrmAutoSyncAndNo115SilentSkip 验证：
// 1. 未配置 115 时运行目录监控零 WARN 静默跳过；
// 2. 配置 115 目录监控 + 115 凭证但未开启任何 STRM 自动同步映射时，applyStrmRuntimeConfig 仍将监控目录纳入 treeSync.WatchRoots，
//    且 runDirectoryMonitorJob 可按需驱动 LifeEvent 增量拉取并完成整理。
func TestIssue296_U115MonitorWithoutStrmAutoSyncAndNo115SilentSkip(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, writer, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)
	warnLog := &spyWarnLogger{}

	// 1. 未配置 115 凭证时，即使有 115 目录监控规则，也必须零 WARN 静默跳过
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "仅115监控",
			"storage":         "u115",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/媒体库",
			"scraping":        false,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := runDirectoryMonitorJob(ctx, transferJobDeps{
		DB:                     database,
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Logger:                 warnLog,
	}, nil); err != nil {
		t.Fatalf("未配置 115 运行目录监控不应报错: %v", err)
	}
	if len(warnLog.warns) != 0 {
		t.Fatalf("未配置 115 应零 WARN 静默跳过，实际 warns=%v", warnLog.warns)
	}

	// 2. 关闭自定义 STRM 映射自动同步，仅保留 115 目录监控 + Cookie LifeEvent
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": strmRoot,
		"custom_mappings": []map[string]any{
			{
				"storage_slug": "u115",
				"cloud_dir":    "/媒体库",
				"strm_dir":     strmRoot,
				"enabled":      true,
				"auto_sync":    false,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// 预置父目录缓存，方便 LifeEvent 还原路径 /待整理/NoAutoSync.2025.mkv
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "cid-inbox",
		ParentCID:    "0",
		CloudPath:    "/待整理/",
		IsDir:        true,
	}); err != nil {
		t.Fatal(err)
	}

	var behaviorCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/behavior/detail") {
			behaviorCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"count":     1,
					"next_page": false,
					"list": []map[string]any{
						{
							"id":            "ev-296-1",
							"type":          14, // receive_files 分享转存
							"file_id":       "fid-life-296",
							"parent_id":     "cid-inbox",
							"file_name":     "AutoDriven.Movie.2025.mkv",
							"pick_code":     "pc-life-296",
							"sha1":          "SHA1LIFE296",
							"file_size":     409600,
							"file_category": 1,
							"update_time":   time.Now().Unix(),
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{}})
	}))
	defer srv.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		Cookies:        []cloud115.CookieCredential{{ID: "ck1", Cookie: "UID=1_A1_1; CID=abc; SEID=def", App: cloud115.AppWeb}},
		APIQPS:         100,
		TreeStore:      api.NewDBCloudTreeStore(database),
		EventPublisher: bus,
	})
	t.Cleanup(cli.Close)
	treeSync := cloud115.NewTreeSynchronizer(cli, nil)

	applyStrmRuntimeConfig(ctx, database, strmRoot, "http://127.0.0.1:3801/redirect", "", writer, nil, treeSync, tc)
	roots := treeSync.WatchRoots()
	foundInboxRoot := false
	for _, wr := range roots {
		if wr.CloudPath == "/待整理" && wr.CID == "cid-inbox" {
			foundInboxRoot = true
		}
	}
	if !foundInboxRoot {
		t.Fatalf("未开启 STRM 自动同步时，applyStrmRuntimeConfig 仍应把 115 监控目录纳入 WatchRoots，实际=%+v", roots)
	}

	deps := transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		Cloud115:               cli,
		CloudGuardChecker:      cli,
		TreeSync:               treeSync,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
		Logger:                 warnLog,
	}
	mon := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	deps.U115Monitor = mon
	unsub := mon.Bind(bus)
	defer func() {
		unsub()
		mon.Close(context.Background())
	}()

	var gotOutcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, deps, nil, directoryMonitorOptions{
		OnOutcome: func(out scheduler.JobOutcome) { gotOutcome = out },
	}); err != nil {
		t.Fatalf("runDirectoryMonitorWithOptions failed: %v", err)
	}
	if behaviorCalls.Load() < 1 {
		t.Fatalf("应按需驱动 115 LifeEvent 增量拉取，实际调用=%d", behaviorCalls.Load())
	}
	if !gotOutcome.Changed || len(spyExec.moveCalls) != 1 {
		t.Fatalf("期望按需驱动 LifeEvent 后自动完成云端整理，outcome=%+v moves=%v", gotOutcome, spyExec.moveCalls)
	}
}

// TestIssue296_U115MonitorTimerAndCloseRaceFree 验证并发 OnLifeEvent 触发极短 auto timer 与 Close() 交错时，
// 不会触发 sync.WaitGroup Add/Wait DATA RACE 或运行时 panic。
func TestIssue296_U115MonitorTimerAndCloseRaceFree(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "115并发关闭测试",
			"storage":         "u115",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/媒体库",
			"scraping":        false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	deps := transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}

	for round := 0; round < 30; round++ {
		mon := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
			StableWindow:     1 * time.Millisecond,
			MaxBatchWait:     5 * time.Millisecond,
			DisableAutoTimer: false,
		})
		var wg sync.WaitGroup
		wg.Add(2)
		go func(r int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
					Kind:         cloud115.TreeChangeAdd,
					StorageSlug:  "u115",
					RemoteFileID: "fid-race-" + string(rune('a'+r%26)) + "-" + string(rune('0'+i%10)),
					CloudPath:    "/待整理/Race.Movie.2025.mkv",
					FileSize:     1024,
				})
				time.Sleep(time.Millisecond)
			}
		}(round)
		go func() {
			defer wg.Done()
			time.Sleep(5 * time.Millisecond)
			closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			mon.Close(closeCtx)
		}()
		wg.Wait()
	}
}

// TestIssue296_U115MonitorReTransferSameSHA1PathNewRemoteFileIDAllowed 验证：
// 同一路径、同一 SHA1 的文件整理完成后，若用户删后通过 115 秒传重新转存得到全新 RemoteFileID，
// 无论在近期内存防回环窗口内还是服务重启后，都必须放行重新整理，而不被旧 sha1:/path: 或 transferhistory 误杀。
func TestIssue296_U115MonitorReTransferSameSHA1PathNewRemoteFileIDAllowed(t *testing.T) {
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
			"name":                    "115重转存测试",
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

	curNow := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)
	deps := transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}
	mon := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return curNow },
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	// 第 1 次转存与整理
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-v1",
		PickCode:     "pc-v1",
		SHA1:         "SAME_SHA1_HASH",
		CloudPath:    "/待整理/ReTransfer.Movie.2025.mkv",
		FileSize:     4096,
	})
	st1, err := mon.FlushNow(ctx)
	if err != nil || st1.Processed != 1 {
		t.Fatalf("第 1 次整理应成功，err=%v stats=%+v", err, st1)
	}

	// 同 RemoteFileID 再次到达仍应被拦截
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-v1",
		PickCode:     "pc-v1",
		SHA1:         "SAME_SHA1_HASH",
		CloudPath:    "/待整理/ReTransfer.Movie.2025.mkv",
		FileSize:     4096,
	})
	if mon.PendingCount() != 0 {
		t.Fatalf("相同 RemoteFileID 重放仍应被防回环拦截，pending=%d", mon.PendingCount())
	}

	// 第 2 次（同 SelfOpTTL 窗口内）：同 SHA1 + 同路径 + 全新 RemoteFileID，必须放行重新整理
	curNow = curNow.Add(1 * time.Minute)
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-v2",
		PickCode:     "pc-v2",
		SHA1:         "SAME_SHA1_HASH",
		CloudPath:    "/待整理/ReTransfer.Movie.2025.mkv",
		FileSize:     4096,
	})
	st2, err := mon.FlushNow(ctx)
	if err != nil || st2.Processed != 1 {
		t.Fatalf("同 SHA1 + 同路径 + 全新 RemoteFileID(fid-v2) 必须放行重整，err=%v stats=%+v", err, st2)
	}

	// 第 3 次（模拟重启后全新实例）：同 SHA1 + 同路径 + 又一全新 RemoteFileID，必须通过持久化状态与 transferhistory 校验放行
	monRestarted := newU115DirectoryMonitor(deps, u115DirectoryMonitorOptions{
		NowFn:            func() time.Time { return curNow.Add(30 * time.Minute) },
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer monRestarted.Close(context.Background())
	monRestarted.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-v3",
		PickCode:     "pc-v3",
		SHA1:         "SAME_SHA1_HASH",
		CloudPath:    "/待整理/ReTransfer.Movie.2025.mkv",
		FileSize:     4096,
	})
	st3, err := monRestarted.FlushNow(ctx)
	if err != nil || st3.Processed != 1 {
		t.Fatalf("重启后同 SHA1 + 同路径 + 全新 RemoteFileID(fid-v3) 必须放行重整，err=%v stats=%+v", err, st3)
	}
	if len(spyExec.moveCalls) != 3 {
		t.Fatalf("期望 3 次不同 RemoteFileID 均完成移动，实际=%v", spyExec.moveCalls)
	}
}
