package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type batch7DCopyLocalExec struct{}

func (batch7DCopyLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ chain.TransferMode) error {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

type batch7DCloudExecNoop struct{}

func (batch7DCloudExecNoop) UploadToCloud(context.Context, string, string, string) (*chain.CloudUploadResult, error) {
	return nil, nil
}
func (batch7DCloudExecNoop) RenameCloudFile(context.Context, string, string, string) error {
	return nil
}
func (batch7DCloudExecNoop) MoveCloudFile(context.Context, string, string, string) (*chain.CloudUploadResult, error) {
	return nil, nil
}

func batch7DContainsInt(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// TestBatch7D_H10R3001_UpgradeReplacePreservesOtherCloudStrm 验证 u139 洗版替旧不会跨云错取并误删 u115 存活 STRM 文件与 DB 记录。
func TestBatch7D_H10R3001_UpgradeReplacePreservesOtherCloudStrm(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "batch7d_upgrade.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	strm115Root := filepath.Join(tmp, "strm_u115")
	strm139Root := filepath.Join(tmp, "strm_u139")
	defaultStrmRoot := filepath.Join(tmp, "strm_default")
	localLibRoot := filepath.Join(tmp, "local_lib")

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "115 媒体库",
			"library_storage": "u115",
			"library_path":    "/media",
			"strm_output_dir": strm115Root,
			"enabled":         true,
		},
		{
			"name":            "139 媒体库",
			"library_storage": "u139",
			"library_path":    "/media",
			"strm_output_dir": strm139Root,
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	proj := domain.PathProjector{LocalRoot: localLibRoot, CloudRoot: "/media", StrmRoot: defaultStrmRoot}
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		AllowedStrmRoots: []string{
			strm115Root, strm139Root, defaultStrmRoot,
		},
		Store: database,
	})

	sharedCloudPath := "/media/Movies/Dune (2024)/Dune.2024.1080p.mkv"
	u115StrmPath := filepath.Join(strm115Root, "Movies", "Dune (2024)", "Dune.2024.1080p.strm")
	if err := os.MkdirAll(filepath.Dir(u115StrmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u115StrmPath, []byte("http://127.0.0.1:3801/redirect?pick_code=u115\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      u115StrmPath,
		MediaRelPath:  "Movies/Dune (2024)/Dune.2024.1080p.mkv",
		StorageSlug:   "u115",
		RemoteFileID:  "u115-live-fid",
		PickCode:      "u115-live-pc",
		CloudPath:     sharedCloudPath,
		FileSize:      1000,
		Source:        "organize",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	// u139 旧版 1080p 成功历史（无关联 strm_record）
	if _, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, dest_fileitem,
			mode, type, title, year, tmdbid, seasons, episodes, status, date
		) VALUES (?, 'local', ?, 'u139', ?, 'upload_139', '电影', '沙丘2', '2024', 693134, '', '', 1, '2026-01-01 12:00:00')`,
		"/downloads/old/Dune.2024.1080p.mkv", sharedCloudPath, `{"fileid":"fid139-old","size":1000}`,
	); err != nil {
		t.Fatal(err)
	}

	transferChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:  proj,
		PathMutex:  keylock.NewPathMutex(),
		LocalExec:  batch7DCopyLocalExec{},
		CloudExec:  batch7DCloudExecNoop{},
		StrmWriter: &strmWriterAdapter{writer: strmWriter},
		StrmPathResolver: func(cloudPath string, rel domain.MediaRelPath, p domain.PathProjector) string {
			cfg := api.LoadStrmRuntimeConfig(context.Background(), database, defaultStrmRoot, "http://127.0.0.1:3801/redirect")
			return api.ResolveStrmPathForCloud(cloudPath, rel, cfg, p)
		},
		StrmPathResolverForStorage: func(storageSlug, cloudPath string, rel domain.MediaRelPath, p domain.PathProjector) string {
			cfg := api.LoadStrmRuntimeConfig(context.Background(), database, defaultStrmRoot, "http://127.0.0.1:3801/redirect")
			return api.ResolveStrmPathForCloudForStorage(storageSlug, cloudPath, rel, cfg, p)
		},
		StrmStore:        database,
		HistoryStore:     chain.NewDBTransferHistoryStore(database),
		ShouldProbeLocal: func(context.Context) bool { return false },
	})

	sub := &chain.SubscribeRecord{
		ID:                  101,
		Name:                "沙丘2",
		Type:                domain.MediaTypeMovie,
		TMDBID:              693134,
		BestVersion:         true,
		ReplaceOldOnUpgrade: true,
	}
	media := &domain.MediaInfo{Type: domain.MediaTypeMovie, TMDBID: 693134, Title: "沙丘2", Year: "2024"}
	parsed := &domain.ParsedMedia{Type: domain.MediaTypeMovie, ResourcePix: "2160p"}
	relPath, err := domain.NewMediaRelPath("Movies/Dune (2024)/Dune.2024.2160p.mkv")
	if err != nil {
		t.Fatal(err)
	}
	dirRule := resolvedDirectoryPolicy{
		DestStorage: "u139",
		DestRoot:    "/media",
		Mode:        chain.TransferModeCloud115Move,
	}

	snaps := collectUpgradeReplaceOldTargets(
		ctx, transferJobDeps{DB: database, TransferChain: transferChain}, sub, media, parsed,
		dirRule, relPath, "/tmp/new-src.mkv", 0, []int{0}, "", 1, false, false, false, false,
	)
	if len(snaps) != 1 {
		t.Fatalf("期望收集到 1 条 u139 旧目标替旧快照，实际=%d (%+v)", len(snaps), snaps)
	}
	snap := snaps[0]
	if snap.DestStorage != "u139" {
		t.Fatalf("期望快照 DestStorage=u139，实际=%q", snap.DestStorage)
	}
	if snap.StrmPath == u115StrmPath || strings.HasPrefix(snap.StrmPath, strm115Root) {
		t.Fatalf("u139 快照绝不能指向 u115 STRM 目录，实际 StrmPath=%q", snap.StrmPath)
	}
	expected139Strm := filepath.Join(strm139Root, "Movies", "Dune (2024)", "Dune.2024.1080p.strm")
	if snap.StrmPath != expected139Strm {
		t.Fatalf("期望 u139 快照 StrmPath=%q，实际=%q", expected139Strm, snap.StrmPath)
	}

	// 执行真实 TransferChain.Execute 驱动 cleanupReplacedOldTargets，确认 u115 存活 STRM 文件与 DB 行均完好
	srcFile := filepath.Join(tmp, "src", "Dune.2024.2160p.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("fake-video-2160p"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := transferChain.Execute(ctx, chain.TransferTask{
		SrcStorage:        "local",
		SrcPath:           srcFile,
		DestStorage:       "local",
		DestRoot:          localLibRoot,
		Mode:              chain.TransferModeLocalCopy,
		MediaRelPath:      relPath,
		Media:             media,
		ReplaceOldTargets: snaps,
		ReplaceReason:     "upgrade",
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("本地 TransferChain.Execute 执行失败: out=%+v err=%v", out, err)
	}

	if _, statErr := os.Stat(u115StrmPath); statErr != nil {
		t.Fatalf("u115 存活 STRM 文件被误删，statErr=%v", statErr)
	}
	recAfter, dbErr := database.GetStrmByPath(ctx, u115StrmPath)
	if dbErr != nil || recAfter == nil {
		t.Fatalf("u115 strm_record 数据库行被误删，rec=%+v err=%v", recAfter, dbErr)
	}

	// 纵深防御验证：即便手工传入指向 u115 STRM 的错误 u139 快照，cleanupReplacedOldTargets 也必须拒绝删除他云 STRM
	out2, err := transferChain.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		DestRoot:     localLibRoot,
		Mode:         chain.TransferModeLocalCopy,
		MediaRelPath: relPath,
		Media:        media,
		ReplaceOldTargets: []chain.ReplacedTargetSnapshot{{
			Dest:        sharedCloudPath,
			DestStorage: "u139",
			CloudPath:   sharedCloudPath,
			StrmPath:    u115StrmPath,
		}},
		ReplaceReason: "upgrade",
	})
	if err != nil || out2 == nil || !out2.Status {
		t.Fatalf("纵深防御测试 Execute 失败: out=%+v err=%v", out2, err)
	}
	if _, statErr := os.Stat(u115StrmPath); statErr != nil {
		t.Fatalf("纵深防御失效：跨云 STRM 被误删，statErr=%v", statErr)
	}
	if recAfter2, _ := database.GetStrmByPath(ctx, u115StrmPath); recAfter2 == nil {
		t.Fatalf("纵深防御失效：u115 strm_record 被误删")
	}
}

// TestBatch7D_H10R3004_SubscribeBindEventsHandlesStrmAndCloudStructs 验证 BindEvents 兼容 *domain.StrmRecord、TreeChangeEvent 与 *cloud115.FileItem，并拦截 delete 误消。
func TestBatch7D_H10R3004_SubscribeBindEventsHandlesStrmAndCloudStructs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "batch7d_sub_events.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	strmRoot := filepath.Join(tmp, "strm115")
	defaultStrmRoot := filepath.Join(tmp, "strm_default")
	redirectURL := "http://127.0.0.1:3801/redirect"

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "115 媒体库",
			"library_storage": "u115",
			"library_path":    "/media",
			"strm_output_dir": strmRoot,
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.New(64)
	defer bus.Close()

	proj := domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot}
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: redirectURL,
		AllowedStrmRoots: []string{
			strmRoot, defaultStrmRoot,
		},
		Store:     database,
		Publisher: bus,
	})

	unbindLife := bindCloudLifeEventToStrm(bus, database, defaultStrmRoot, redirectURL, strmWriter, nil)
	defer unbindLife()

	subRepo := chain.NewDBSubscribeRepository(database)
	sc := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:    subRepo,
		Events:  bus,
		SubLock: keylock.NewSubscribeLock(),
	})
	unbindSub := sc.BindEvents(bus)
	defer unbindSub()

	// 订阅 1：通过 LifeEvent -> bindCloudLifeEventToStrm -> EventStrmUpdated(*domain.StrmRecord) 闭环回消 E5，同时确保 delete 事件绝不误消 E6
	sub1ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "外部云入库剧",
		Type:            domain.MediaTypeTV,
		TMDBID:          998877,
		Season:          1,
		TotalEpisode:    6,
		LackEpisode:     2,
		State:           chain.SubscribeStateRunning,
		MissingEpisodes: map[string][]int{"1": {5, 6}},
	})
	if err != nil || sub1ID <= 0 {
		t.Fatalf("创建订阅 1 失败: subID=%d err=%v", sub1ID, err)
	}

	// 订阅 2：分别通过 strm.Writer(*domain.StrmRecord) 回消 E1，以及 *cloud115.FileItem 回消 E2
	sub2ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "TestShow",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       889900,
		Season:       1,
		TotalEpisode: 12,
		LackEpisode:  12,
		State:        chain.SubscribeStateRunning,
	})
	if err != nil || sub2ID <= 0 {
		t.Fatalf("创建订阅 2 失败: subID=%d err=%v", sub2ID, err)
	}

	// 1. 发布真实 LifeEvent (add E5 + delete E6)
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid-ext-5",
		PickCode:     "pc-ext-5",
		CloudPath:    "/media/TV/外部云入库剧/Season 01/外部云入库剧.S01E05.1080p.mkv",
		FileSize:     1000,
		EventTime:    1700000000,
	})
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeDelete,
		StorageSlug:  "u115",
		RemoteFileID: "fid-ext-6",
		PickCode:     "pc-ext-6",
		CloudPath:    "/media/TV/外部云入库剧/Season 01/外部云入库剧.S01E06.1080p.mkv",
		FileSize:     1000,
		EventTime:    1700000001,
	})

	// 2. 真实通过 strm.Writer 写入 TestShow E01（发布 *domain.StrmRecord）
	rel1, err := domain.NewMediaRelPath("TV/TestShow (2026)/Season 01/TestShow - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strmWriter.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath: rel1,
		StorageSlug:  "u115",
		RemoteFileID: "fid-ts-01",
		PickCode:     "pc-ts-01",
		Source:       "life_event",
		MediaType:    domain.MediaTypeTV,
	}); err != nil {
		t.Fatalf("strmWriter.WriteAtomic 失败: %v", err)
	}

	// 3. 发布真实 *cloud115.FileItem（TestShow E02）
	bus.Publish(ctx, domain.EventCloudUploaded, &cloud115.FileItem{
		Storage:  "u115",
		FileID:   "fid-ts-02",
		PickCode: "pc-ts-02",
		Name:     "TestShow - S01E02.mkv",
		Path:     "/media/TV/TestShow (2026)/Season 01/TestShow - S01E02.mkv",
		Size:     2048,
	})

	bus.WaitIdle(ctx)

	// 验证 LifeEvent 真实生成了 STRM
	var strmFiles []string
	_ = filepath.WalkDir(strmRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(p), ".strm") {
			strmFiles = append(strmFiles, p)
		}
		return nil
	})
	if len(strmFiles) < 2 {
		t.Fatalf("期望至少生成 2 个 STRM 文件，实际=%d (%v)", len(strmFiles), strmFiles)
	}

	// 验证订阅 1：E5 已回消，delete E6 未被误消
	got1, err := subRepo.GetSubscribe(ctx, sub1ID)
	if err != nil || got1 == nil {
		t.Fatalf("查询订阅 1 失败: %v", err)
	}
	if batch7DContainsInt(got1.MissingEpisodes["1"], 5) {
		t.Fatalf("订阅 1 E5 应已通过 LifeEvent/STRM 回消，实际 missing=%v", got1.MissingEpisodes)
	}
	if !batch7DContainsInt(got1.MissingEpisodes["1"], 6) || got1.LackEpisode != 1 {
		t.Fatalf("订阅 1 delete 事件不应误消 E6，期望 missing=[6] lack=1，实际 missing=%v lack=%d", got1.MissingEpisodes, got1.LackEpisode)
	}

	// 验证订阅 2：E1（*domain.StrmRecord）与 E2（*cloud115.FileItem）均已回消
	got2, err := subRepo.GetSubscribe(ctx, sub2ID)
	if err != nil || got2 == nil {
		t.Fatalf("查询订阅 2 失败: %v", err)
	}
	if got2.LackEpisode != 10 || !batch7DContainsInt(got2.CompletedEpisodes, 1) || !batch7DContainsInt(got2.CompletedEpisodes, 2) {
		t.Fatalf("订阅 2 期望 LackEpisode=10 且 Completed 包含 [1,2]，实际 Lack=%d Completed=%v", got2.LackEpisode, got2.CompletedEpisodes)
	}
}

// TestBatch7D_H10R3006_MediaScrapedPublishedOnTransferAndWorkflowScrape 验证整理刮削与工作流刮削成功落盘后均发布标准 media.scraped 事件。
func TestBatch7D_H10R3006_MediaScrapedPublishedOnTransferAndWorkflowScrape(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "batch7d_scrape.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	bus := eventbus.New(64)
	defer bus.Close()

	var mu sync.Mutex
	var events []domain.Event
	unsub := bus.Subscribe(domain.EventMediaScraped, func(_ context.Context, ev domain.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	defer unsub()

	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{})
	adapter := &transferScraperAdapter{
		scraper:  localScraper,
		database: database,
		events:   bus,
	}

	movieFile := filepath.Join(tmp, "library", "Movies", "Dune (2024)", "Dune (2024).mkv")
	if err := os.MkdirAll(filepath.Dir(movieFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(movieFile, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := adapter.ScrapeAfterTransfer(ctx, chain.TransferTask{
		Media: &domain.MediaInfo{
			Type:     domain.MediaTypeMovie,
			TMDBID:   693134,
			Title:    "沙丘2",
			Year:     "2024",
			Overview: "Paul Atreides unites with the Fremen.",
		},
		Scraping: true,
	}, &chain.TransferOutcome{
		Status:      true,
		DestPath:    movieFile,
		DestStorage: "local",
	}); err != nil {
		t.Fatalf("ScrapeAfterTransfer 失败: %v", err)
	}

	// 工作流刮削入口同步验证（TV 单集）
	epFile := filepath.Join(tmp, "library", "TV", "Frieren (2023)", "Season 01", "Frieren - S01E03.mkv")
	if err := os.MkdirAll(filepath.Dir(epFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(epFile, []byte("fake-tv-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	s1, e3 := 1, 3
	wfGW := &workflowMediaGateway{
		localScraper: localScraper,
		database:     database,
		events:       bus,
	}
	if err := wfGW.ScrapeMetadata(ctx, workflow.FileItem{Storage: "local", Path: epFile}, &domain.ParsedMedia{
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s1,
		BeginEpisode: &e3,
	}, &domain.MediaInfo{
		Type:   domain.MediaTypeTV,
		TMDBID: 209867,
		Title:  "葬送的芙莉莲",
		Year:   "2023",
	}); err != nil {
		t.Fatalf("workflow ScrapeMetadata 失败: %v", err)
	}

	bus.WaitIdle(ctx)

	mu.Lock()
	got := append([]domain.Event(nil), events...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("期望发布 2 条 media.scraped 事件（整理刮削 + 工作流刮削），实际=%d", len(got))
	}
	if string(got[0].Type) != pluginsdk.EventMediaScraped {
		t.Fatalf("期望事件类型为 %q，实际=%q", pluginsdk.EventMediaScraped, got[0].Type)
	}

	raw0, _ := json.Marshal(got[0].Payload)
	var dto0 pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(raw0, &dto0); err != nil {
		t.Fatalf("反序列化 movie media.scraped 载荷失败: %v", err)
	}
	if dto0.TargetPath != movieFile || dto0.TMDBID != 693134 || dto0.Title != "沙丘2" || dto0.Year != "2024" {
		t.Fatalf("movie media.scraped 载荷不符合预期: %+v", dto0)
	}

	raw1, _ := json.Marshal(got[1].Payload)
	var dto1 pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(raw1, &dto1); err != nil {
		t.Fatalf("反序列化 tv media.scraped 载荷失败: %v", err)
	}
	if dto1.TargetPath != epFile || dto1.TMDBID != 209867 || dto1.Season == nil || *dto1.Season != 1 || dto1.Episode == nil || *dto1.Episode != 3 {
		t.Fatalf("tv media.scraped 载荷不符合预期: %+v (raw=%s)", dto1, string(raw1))
	}

	_ = time.Now()
}
