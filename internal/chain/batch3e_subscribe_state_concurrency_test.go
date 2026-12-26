package chain

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func openBatch3ETestRepo(t *testing.T, name string) (*db.DB, *DBSubscribeRepository) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), name+".db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, NewDBSubscribeRepository(database)
}

type batch3EPassFilter struct{}

func (f *batch3EPassFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, _ *domain.TorrentInfo) (*domain.FilterDecision, error) {
	return &domain.FilterDecision{
		Passed:          true,
		TierCount:       2,
		TierIndex:       1, // 非顶档，用于验证 HoldForBest 转 H 态
		TierName:        "Standard",
		L3Score:         100,
		EncodedPriority: 2500,
	}, nil
}

type batch3ERecordDispatcher struct {
	dispatched []domain.TorrentInfo
	stalled    []StalledDownloadItem
	canceled   []string
}

func (d *batch3ERecordDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.dispatched = append(d.dispatched, tor)
	if tor.InfoHash != "" {
		return tor.InfoHash, nil
	}
	return shortHash(tor.Title), nil
}

func (d *batch3ERecordDispatcher) CancelDownload(_ context.Context, _ string, hash string, _ bool) error {
	d.canceled = append(d.canceled, hash)
	return nil
}

func (d *batch3ERecordDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return d.stalled, nil
}

// TestBatch3E_R14_01_VersionModeAnySplitCompletionArchives 验证：
// 1) VersionMode=="any" 下多版本分集互补集齐（v1 完 E01、v2 完 E02）后自动归档，不再永久死锁在 R 态；
// 2) 若参与版本启用 HoldForBest 且未达顶档，则互补集齐后转入 H 态待机洗版。
func TestBatch3E_R14_01_VersionModeAnySplitCompletionArchives(t *testing.T) {
	ctx := context.Background()
	database, repo := openBatch3ETestRepo(t, "batch3e_r14_01")
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: time.Now,
	})

	// 子场景 A：非洗版互补集齐 -> 自动归档
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Any Split Show",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          940101,
		Season:          1,
		TotalEpisode:    2,
		StartEpisode:    1,
		LackEpisode:     2,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           SubscribeStateRunning,
		VersionMode:     "any",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K", ReleaseGroup: "GroupA"},
			{VersionID: "v2", Name: "1080P", ReleaseGroup: "GroupB"},
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{1},
		VersionID:   "v1",
	}); err != nil {
		t.Fatalf("HandleIngestEvent v1 E01: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{2},
		VersionID:   "v2",
	}); err != nil {
		t.Fatalf("HandleIngestEvent v2 E02: %v", err)
	}

	got, err := repo.GetSubscribe(ctx, subID)
	if err != nil {
		t.Fatalf("GetSubscribe: %v", err)
	}
	if got != nil {
		t.Fatalf("期望 any 模式互补集齐后自动归档离开活跃表，实际滞留: state=%s lack=%d completed=%v",
			got.State, got.LackEpisode, got.CompletedEpisodes)
	}
	var histCount int
	if err := database.QueryRow(ctx, `SELECT COUNT(*) FROM subscribehistory WHERE tmdbid = 940101`).Scan(&histCount); err != nil {
		t.Fatalf("query subscribehistory: %v", err)
	}
	if histCount != 1 {
		t.Fatalf("期望 subscribehistory 写入 1 条归档记录，实际=%d", histCount)
	}

	// 子场景 B：参与版本启用 HoldForBest 且未达顶档 -> 互补集齐后进入 H 态而非误归档或滞留 R 态
	holdID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Any Split Hold Show",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          940102,
		Season:          1,
		TotalEpisode:    2,
		StartEpisode:    1,
		LackEpisode:     2,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           SubscribeStateRunning,
		VersionMode:     "any",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K", HoldForBest: true},
			{VersionID: "v2", Name: "1080P"},
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe hold: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: holdID,
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{1},
		VersionID:   "v1",
	}); err != nil {
		t.Fatalf("HandleIngestEvent hold v1 E01: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: holdID,
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{2},
		VersionID:   "v2",
	}); err != nil {
		t.Fatalf("HandleIngestEvent hold v2 E02: %v", err)
	}
	gotHold, err := repo.GetSubscribe(ctx, holdID)
	if err != nil || gotHold == nil {
		t.Fatalf("期望开启 HoldForBest 互补集齐后保留在活跃表进入 H 态: got=%+v err=%v", gotHold, err)
	}
	if gotHold.State != SubscribeStateHold || gotHold.DecisionSummary == nil || !gotHold.DecisionSummary.HoldMode {
		t.Fatalf("期望进入 H 态且 HoldMode=true，实际 state=%s ds=%+v", gotHold.State, gotHold.DecisionSummary)
	}
}

// TestBatch3E_R14_02_UnknownTotalEpisodeTVSubscribeAcceptsEpisodes 验证：
// TotalEpisode==0（未知总集数）剧集订阅在主动搜索与 RSS 中放行未入库分集，
// 入库回消后保持活跃（防误归档），已入库集不重复下单、后续新集继续正常放行。
func TestBatch3E_R14_02_UnknownTotalEpisodeTVSubscribeAcceptsEpisodes(t *testing.T) {
	ctx := context.Background()
	database, repo := openBatch3ETestRepo(t, "batch3e_r14_02")
	disp := &batch3ERecordDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:     &batch3EPassFilter{},
		Dispatcher: disp,
		NowFunc:    time.Now,
	})

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "Unknown Total Anime",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       940201,
		Season:       1,
		TotalEpisode: 0,
		StartEpisode: 1,
		State:        SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	// 1. 主动搜索命中 S01E01 应放行推送
	r1, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "MockSite",
				SiteDomain: "example.invalid",
				Title:      "Unknown.Total.Anime.S01E01.2026.1080p.WEB-DL.H264-DEMO",
				InfoHash:   "aa02000000000000000000000000000000000001",
				Size:       1 << 30,
				Seeders:    50,
			},
		},
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch r1: %v", err)
	}
	if r1.SelectedCount != 1 || len(disp.dispatched) != 1 {
		t.Fatalf("期望 TotalEpisode=0 放行 E01，实际 selected=%d dispatched=%d cands=%+v",
			r1.SelectedCount, len(disp.dispatched), r1.Candidates)
	}

	// 2. E01 入库回消：记录 CompletedEpisodes=[1]，但因 TotalEpisode==0 不得误归档
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Episodes:    []int{1},
	}); err != nil {
		t.Fatalf("HandleIngestEvent E01: %v", err)
	}
	afterIngest, err := repo.GetSubscribe(ctx, subID)
	if err != nil || afterIngest == nil {
		t.Fatalf("TotalEpisode==0 入库 E01 后不得误归档: sub=%+v err=%v", afterIngest, err)
	}
	if !reflect.DeepEqual(afterIngest.CompletedEpisodes, []int{1}) {
		t.Fatalf("期望 CompletedEpisodes=[1]，实际=%v", afterIngest.CompletedEpisodes)
	}
	var histCount int
	_ = database.QueryRow(ctx, `SELECT COUNT(*) FROM subscribehistory WHERE tmdbid = 940201`).Scan(&histCount)
	if histCount != 0 {
		t.Fatalf("TotalEpisode==0 不应写入 subscribehistory，实际=%d", histCount)
	}

	// 3. RSS 推送 E01（已入库，应跳过）与 E02（未入库，应放行推送）
	selectedRSS, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{
		{
			SiteName:   "MockSite",
			SiteDomain: "example.invalid",
			Title:      "Unknown.Total.Anime.S01E01.REPACK.2026.1080p.WEB-DL.H264-DEMO",
			InfoHash:   "aa02000000000000000000000000000000000002",
			Size:       1 << 30,
			Seeders:    50,
		},
		{
			SiteName:   "MockSite",
			SiteDomain: "example.invalid",
			Title:      "Unknown.Total.Anime.S01E02.2026.1080p.WEB-DL.H264-DEMO",
			InfoHash:   "aa02000000000000000000000000000000000003",
			Size:       1 << 30,
			Seeders:    50,
		},
	}, []*SubscribeRecord{afterIngest})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs: %v", err)
	}
	if selectedRSS != 1 || len(disp.dispatched) != 2 {
		t.Fatalf("期望 RSS 跳过已入库 E01 并放行 E02，实际 selectedRSS=%d totalDispatched=%d", selectedRSS, len(disp.dispatched))
	}
}

// TestBatch3E_R14_04_ArchiveSubscribeChecksRowsAffected 验证：
// DBSubscribeRepository.ArchiveSubscribe 对已删除的活跃订阅返回 ErrSubscribeNotFound，且事务回滚零幽灵历史。
func TestBatch3E_R14_04_ArchiveSubscribeChecksRowsAffected(t *testing.T) {
	ctx := context.Background()
	database, repo := openBatch3ETestRepo(t, "batch3e_r14_04_archive")

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "Deleted Before Archive",
		Year:   "2026",
		Type:   domain.MediaTypeMovie,
		TMDBID: 940499,
		State:  SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}
	snap, err := repo.GetSubscribe(ctx, subID)
	if err != nil || snap == nil {
		t.Fatalf("GetSubscribe: %v", err)
	}
	if err := database.DeleteSubscribeByID(ctx, subID); err != nil {
		t.Fatalf("DeleteSubscribeByID: %v", err)
	}
	if err := repo.ArchiveSubscribe(ctx, snap); !errors.Is(err, ErrSubscribeNotFound) {
		t.Fatalf("期望对已删订阅归档返回 ErrSubscribeNotFound，实际 err=%v", err)
	}
	var histCount int
	if err := database.QueryRow(ctx, `SELECT COUNT(*) FROM subscribehistory WHERE tmdbid = 940499`).Scan(&histCount); err != nil {
		t.Fatalf("query subscribehistory: %v", err)
	}
	if histCount != 0 {
		t.Fatalf("已删订阅不得写入幽灵归档记录，实际 histCount=%d", histCount)
	}
}

// TestBatch3E_R14_05_IngestFallbackMediaTypeGuard 验证：
// HandleIngestEvent 按 TMDBID 兜底回消时严格校验 MediaType，杜绝同 TMDBID 电影与剧集跨类型误归档。
func TestBatch3E_R14_05_IngestFallbackMediaTypeGuard(t *testing.T) {
	ctx := context.Background()
	database, repo := openBatch3ETestRepo(t, "batch3e_r14_05")
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		NowFunc: time.Now,
	})

	movieSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:        "Collision Movie",
		Year:        "1998",
		Type:        domain.MediaTypeMovie,
		TMDBID:      100,
		LackEpisode: 1,
		State:       SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe movie: %v", err)
	}
	tvSubID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Collision TV",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          100,
		Season:          1,
		TotalEpisode:    2,
		StartEpisode:    1,
		LackEpisode:     2,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe tv: %v", err)
	}

	// 1. 电视剧 S01E01 入库（显式 MediaType=电视剧）不得误归档同 TMDBID 电影订阅
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  0,
		TMDBID:       100,
		MediaType:    domain.MediaTypeTV,
		Title:        "Collision TV",
		Season:       1,
		Episodes:     []int{1},
		MediaRelPath: "TV/Collision TV/Season 01/S01E01.mkv",
	}); err != nil {
		t.Fatalf("HandleIngestEvent tv: %v", err)
	}
	movieStill, _ := repo.GetSubscribe(ctx, movieSubID)
	if movieStill == nil {
		t.Fatalf("TV 入库事件误归档了同 TMDBID 电影订阅")
	}
	tvAfter, _ := repo.GetSubscribe(ctx, tvSubID)
	if tvAfter == nil || !reflect.DeepEqual(tvAfter.CompletedEpisodes, []int{1}) {
		t.Fatalf("TV 入库事件应正常回消 TV 订阅 E01，实际=%+v", tvAfter)
	}

	// 2. 无 MediaType 但携带明确剧集特征 (Season=1, Episodes=[2]) 同样不得误归档电影订阅
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  0,
		TMDBID:       100,
		Season:       1,
		Episodes:     []int{2},
		MediaRelPath: "TV/Collision TV/Season 01/S01E02.mkv",
	}); err != nil {
		t.Fatalf("HandleIngestEvent tv untyped: %v", err)
	}
	movieStill2, _ := repo.GetSubscribe(ctx, movieSubID)
	if movieStill2 == nil {
		t.Fatalf("未传 MediaType 但带分集信息的 TV 入库事件误归档了电影订阅")
	}
	// TV 订阅已收齐 E01+E02 正常归档
	tvDone, _ := repo.GetSubscribe(ctx, tvSubID)
	if tvDone != nil {
		t.Fatalf("TV 订阅收齐后应正常归档，实际仍活跃=%+v", tvDone)
	}

	// 3. 电影入库事件（MediaType=电影）精准归档电影订阅且不撞击新建的同 TMDBID TV S01 订阅
	tvSub2ID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Collision TV 2",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          100,
		Season:          1,
		TotalEpisode:    1,
		StartEpisode:    1,
		LackEpisode:     1,
		MissingEpisodes: map[string][]int{"1": {1}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe tv2: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  0,
		TMDBID:       100,
		MediaType:    domain.MediaTypeMovie,
		Title:        "Collision Movie",
		MediaRelPath: "Movies/Collision Movie (1998)/movie.mkv",
	}); err != nil {
		t.Fatalf("HandleIngestEvent movie: %v", err)
	}
	movieDone, _ := repo.GetSubscribe(ctx, movieSubID)
	if movieDone != nil {
		t.Fatalf("电影入库事件应正常归档电影订阅")
	}
	tv2Still, _ := repo.GetSubscribe(ctx, tvSub2ID)
	if tv2Still == nil || tv2Still.LackEpisode != 1 {
		t.Fatalf("电影入库事件不得误撞击同 TMDBID 剧集订阅: tv2=%+v", tv2Still)
	}
	var movieHist int
	_ = database.QueryRow(ctx, `SELECT COUNT(*) FROM subscribehistory WHERE tmdbid = 100 AND type = '电影'`).Scan(&movieHist)
	if movieHist != 1 {
		t.Fatalf("期望电影历史记录=1，实际=%d", movieHist)
	}
}

// TestBatch3E_R14_06_ReapStalledDownloadsClearsPriorityAndUnblocksBackup 验证：
// SkipLibraryCheck=true 非洗版多版本订阅死种被 ReapStalledDownloads 回收后，
// 同步清理 vp.EpisodePriority，下轮备选种子顺利换源推送。
func TestBatch3E_R14_06_ReapStalledDownloadsClearsPriorityAndUnblocksBackup(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	_, repo := openBatch3ETestRepo(t, "batch3e_r14_06")
	disp := &batch3ERecordDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:             repo,
		Recognizer:       metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:           &batch3EPassFilter{},
		Dispatcher:       disp,
		StalledThreshold: 6 * time.Hour,
		NowFunc:          func() time.Time { return now },
	})

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:             "Stalled MultiVer Show",
		Year:             "2026",
		Type:             domain.MediaTypeTV,
		TMDBID:           940601,
		Season:           1,
		TotalEpisode:     2,
		StartEpisode:     1,
		LackEpisode:      2,
		MissingEpisodes:  map[string][]int{"1": {1, 2}},
		State:            SubscribeStateRunning,
		SkipLibraryCheck: true,
		BestVersion:      false,
		VersionMode:      "all",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "SubA", Include: "SubA"},
			{VersionID: "v2", Name: "SubB", Include: "SubB"},
		},
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	deadHash := "dead060000000000000000000000000000000001"
	backupHash := "back060000000000000000000000000000000002"

	r1, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "MockSite",
				SiteDomain: "example.invalid",
				Title:      "Stalled.MultiVer.Show.S01E01.2026.1080p.WEB-DL-SubA",
				InfoHash:   deadHash,
				Size:       1 << 30,
				Seeders:    5,
			},
		},
	})
	if err != nil || r1.SelectedCount != 1 {
		t.Fatalf("Round 1 失败: round=%+v err=%v", r1, err)
	}

	now = now.Add(7 * time.Hour)
	disp.stalled = []StalledDownloadItem{
		{
			Downloader:   "qb",
			DownloadHash: deadHash,
			Title:        "Stalled.MultiVer.Show.S01E01.2026.1080p.WEB-DL-SubA",
			Progress:     0,
			AddedAt:      now.Add(-7 * time.Hour),
			State:        "stalledDL",
		},
	}
	reaped, err := sc.ReapStalledDownloads(ctx)
	if err != nil || len(reaped) != 1 {
		t.Fatalf("ReapStalledDownloads 失败: reaped=%v err=%v", reaped, err)
	}

	afterReap, _ := repo.GetSubscribe(ctx, subID)
	if prio := afterReap.VersionProgress["v1"].EpisodePriority["1"]; prio != 0 {
		t.Fatalf("死种回收后应清理 vp[v1].EpisodePriority[1]，实际残留=%d", prio)
	}

	r2, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "MockSite",
				SiteDomain: "example.invalid",
				Title:      "Stalled.MultiVer.Show.S01E01.RERIP.2026.1080p.WEB-DL-SubA",
				InfoHash:   backupHash,
				Size:       1 << 30,
				Seeders:    40,
			},
		},
	})
	if err != nil {
		t.Fatalf("Round 2 失败: %v", err)
	}
	if r2.SelectedCount != 1 || len(disp.dispatched) != 2 || disp.dispatched[1].InfoHash != backupHash {
		t.Fatalf("期望死种回收后备选种子顺位换源成功: selected=%d dispatched=%d cands=%+v",
			r2.SelectedCount, len(disp.dispatched), r2.Candidates)
	}
}

// TestBatch3E_R14_09_ApplyPresenceMultiVersionAllAndHoldExpandToRunning 验证：
// 1) Movie VersionMode=="all" 仅 v1 入库时，applyPresenceResultToSub 不得误置主完成态；
// 2) TV VersionMode=="all" 仅 v1 完成时，媒体库存在不得覆写主聚合 CompletedEpisodes；
// 3) TV H 态跳档扩集新增缺集后，必须从 H 退回 R 态并关闭 HoldMode。
func TestBatch3E_R14_09_ApplyPresenceMultiVersionAllAndHoldExpandToRunning(t *testing.T) {
	ctx := context.Background()
	sc := NewSubscribeChain(SubscribeChainDeps{NowFunc: time.Now})

	// 子场景 A：Movie VersionMode=="all"，仅 v1 完成、v2 未完成
	movieSub := &SubscribeRecord{
		ID:          940701,
		Name:        "MultiVer All Movie",
		Type:        domain.MediaTypeMovie,
		TMDBID:      940701,
		State:       SubscribeStateRunning,
		VersionMode: "all",
		LackEpisode: 1,
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K"},
			{VersionID: "v2", Name: "1080P"},
		},
		VersionProgress: map[string]VersionProgress{
			"v1": {CompletedEpisodes: []int{0}, Completed: true, LackEpisode: 0},
			"v2": {CompletedEpisodes: nil, Completed: false, LackEpisode: 1},
		},
	}
	_, alreadyComplete := sc.ApplyPresenceResultToSub(ctx, movieSub, LibraryPresence{MovieExists: true})
	if alreadyComplete || movieSub.LackEpisode != 1 || len(movieSub.CompletedEpisodes) != 0 {
		t.Fatalf("Movie VersionMode=all 仅 v1 完成不得误置主完成态: alreadyComplete=%v lack=%d comp=%v",
			alreadyComplete, movieSub.LackEpisode, movieSub.CompletedEpisodes)
	}

	// 子场景 B：TV VersionMode=="all"，仅 v1 完成 E01、v2 未完成
	tvAllSub := &SubscribeRecord{
		ID:              940703,
		Name:            "MultiVer All TV",
		Type:            domain.MediaTypeTV,
		TMDBID:          940703,
		Season:          1,
		TotalEpisode:    2,
		StartEpisode:    1,
		LackEpisode:     2,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           SubscribeStateRunning,
		VersionMode:     "all",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K"},
			{VersionID: "v2", Name: "1080P"},
		},
		VersionProgress: map[string]VersionProgress{
			"v1": {CompletedEpisodes: []int{1}, LackEpisode: 1},
			"v2": {CompletedEpisodes: nil, LackEpisode: 2},
		},
	}
	_, tvAllComplete := sc.ApplyPresenceResultToSub(ctx, tvAllSub, LibraryPresence{
		SeasonEpisodes: map[int][]int{1: {1}},
	})
	if tvAllComplete || len(tvAllSub.CompletedEpisodes) != 0 || tvAllSub.LackEpisode != 2 {
		t.Fatalf("TV VersionMode=all 仅 v1 完成 E01 不得覆写主聚合: complete=%v comp=%v lack=%d",
			tvAllComplete, tvAllSub.CompletedEpisodes, tvAllSub.LackEpisode)
	}

	// 子场景 C：TV H 态扩集新增缺集 E13 -> 必须退回 R 态并关闭 HoldMode
	tvHoldSub := &SubscribeRecord{
		ID:                 940702,
		Name:               "Hold Expand Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             940702,
		Season:             1,
		TotalEpisode:       12,
		StartEpisode:       1,
		CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		LackEpisode:        0,
		HoldForBestVersion: true,
		State:              SubscribeStateHold,
		DecisionSummary:    &SubscribeDecisionHistory{HoldMode: true},
	}
	changed, holdComplete := sc.ApplyPresenceResultToSub(ctx, tvHoldSub, LibraryPresence{
		SeasonEpisodes: map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 14}},
	})
	sort.Ints(tvHoldSub.MissingEpisodes["1"])
	if !changed || holdComplete || tvHoldSub.TotalEpisode != 14 || tvHoldSub.LackEpisode != 1 {
		t.Fatalf("TV 扩集结果异常: changed=%v complete=%v total=%d lack=%d missing=%v",
			changed, holdComplete, tvHoldSub.TotalEpisode, tvHoldSub.LackEpisode, tvHoldSub.MissingEpisodes)
	}
	if tvHoldSub.State != SubscribeStateRunning || (tvHoldSub.DecisionSummary != nil && tvHoldSub.DecisionSummary.HoldMode) {
		t.Fatalf("TV H 态扩集新增缺集后必须退回 R 态并清 HoldMode: state=%s ds=%+v",
			tvHoldSub.State, tvHoldSub.DecisionSummary)
	}
}
