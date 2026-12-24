package chain

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type regMemSubRepo struct {
	mu       sync.Mutex
	nextID   int64
	subs     map[int64]*SubscribeRecord
	archived map[int64]*SubscribeRecord
}

func newRegMemSubRepo() *regMemSubRepo {
	return &regMemSubRepo{
		nextID:   1,
		subs:     make(map[int64]*SubscribeRecord),
		archived: make(map[int64]*SubscribeRecord),
	}
}

func (r *regMemSubRepo) GetSubscribe(_ context.Context, id int64) (*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.subs[id]
	if !ok {
		return nil, nil
	}
	cp := *s
	return &cp, nil
}

func (r *regMemSubRepo) ListActiveSubscribes(_ context.Context) ([]*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*SubscribeRecord
	for _, s := range r.subs {
		if s.State == SubscribeStateNew || s.State == SubscribeStateRunning || s.State == SubscribeStateHold {
			cp := *s
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *regMemSubRepo) CreateSubscribe(_ context.Context, sub *SubscribeRecord) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id := r.nextID
	r.nextID++
	cp := *sub
	cp.ID = id
	r.subs[id] = &cp
	return id, nil
}

func (r *regMemSubRepo) SaveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *sub
	r.subs[sub.ID] = &cp
	return nil
}

func (r *regMemSubRepo) ArchiveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *sub
	r.archived[sub.ID] = &cp
	delete(r.subs, sub.ID)
	return nil
}

func (r *regMemSubRepo) RecordDownloadFailure(_ context.Context, _ DownloadFailureRecord) error {
	return nil
}

func (r *regMemSubRepo) IsDownloadBlacklisted(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, nil
}

type regDispatchedRecord struct {
	Hash  string
	Title string
}

type regMockDispatcher struct {
	mu         sync.Mutex
	dispatched []regDispatchedRecord
}

func (d *regMockDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	hash := tor.InfoHash
	if hash == "" {
		hash = "reghash-" + tor.Title
	}
	d.dispatched = append(d.dispatched, regDispatchedRecord{Hash: hash, Title: tor.Title})
	return hash, nil
}

func (d *regMockDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *regMockDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

type regStaticLibChecker struct {
	presence LibraryPresence
}

func (l regStaticLibChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	return l.presence, nil
}

type regStubMetaGW struct {
	detail *domain.MediaInfo
}

func (g regStubMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g regStubMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g regStubMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return g.detail, nil
}
func (g regStubMetaGW) RefreshMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return g.detail, nil
}
func (g regStubMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}
func (g regStubMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}
func (g regStubMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func regPtrInt(v int) *int { return &v }

// TestHoldForBestVersionLibraryCompleteTransitionsToHoldAndUnlocksUpgrade 验证：
// 开启 HoldForBestVersion 且媒体库已完整存在时，SyncActiveSubscribesWithLibrary 与 ExecuteSubscribeSearch Step 0
// 均能将订阅推进至 State="H" 并完整落盘 DecisionSummary.HoldMode=true，后续洗版搜索不再被误跳过。
func TestHoldForBestVersionLibraryCompleteTransitionsToHoldAndUnlocksUpgrade(t *testing.T) {
	prof := domain.StructuredFilterProfile{
		Name:            "hold_upgrade_profile",
		Enabled:         true,
		UpgradeMinDelta: 10,
		L2Tiers: []domain.L2QualityTier{
			{Name: "4K REMUX", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
			{Name: "1080p WEB-DL", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL"}},
		},
	}

	makeUpgradeCand := func() indexer.SearchResultItem {
		return indexer.SearchResultItem{
			Torrent: domain.TorrentInfo{
				SiteID:    1,
				SiteName:  "ExampleTracker",
				Title:     "Hold.Sample.Movie.2025.2160p.BluRay.REMUX.HEVC-DEMO",
				InfoHash:  "1111111111111111111111111111111111111111",
				Enclosure: "https://example.invalid/dl/1",
				Size:      40 << 30,
				Seeders:   50,
			},
			Parsed: &domain.ParsedMedia{
				Title:        "Hold Sample Movie",
				Year:         "2025",
				Type:         domain.MediaTypeMovie,
				ResourcePix:  "2160p",
				ResourceType: "REMUX",
			},
		}
	}

	t.Run("SyncActiveSubscribesWithLibrary_TransitionsToHoldAndPersistsHoldMode", func(t *testing.T) {
		ctx := context.Background()
		database, err := db.Open(ctx, db.Config{
			Type:       "sqlite",
			SQLitePath: filepath.Join(t.TempDir(), "hold_sync.db"),
			WALEnable:  true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()

		repo := NewDBSubscribeRepository(database)
		disp := &regMockDispatcher{}
		metaGW := regStubMetaGW{
			detail: &domain.MediaInfo{
				Title:  "Hold Sample Movie",
				Year:   "2025",
				Type:   domain.MediaTypeMovie,
				TMDBID: 660001,
				Extra:  map[string]any{"status": "Released"},
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:           repo,
			Dispatcher:     disp,
			Filter:         filter.NewEngine([]domain.StructuredFilterProfile{prof}),
			MediaChain:     NewMediaChain(nil, metaGW),
			LibraryChecker: regStaticLibChecker{presence: LibraryPresence{MovieExists: true, LiveQueried: true}},
		})

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "Hold Sample Movie",
			Year:               "2025",
			Type:               domain.MediaTypeMovie,
			TMDBID:             660001,
			State:              SubscribeStateNew,
			BestVersion:        false,
			HoldForBestVersion: true,
			FilterGroups:       []string{"hold_upgrade_profile"},
			CurrentPriority:    domain.EncodePriority(2, 1, 0),
		})
		if err != nil {
			t.Fatalf("CreateSubscribe failed: %v", err)
		}

		updated, archived := sc.SyncActiveSubscribesWithLibrary(ctx)
		if archived != 0 || updated != 1 {
			t.Fatalf("期望媒体库同步推进至 H 态且不归档 (updated=1, archived=0)，实际 updated=%d archived=%d", updated, archived)
		}

		fullSub, err := repo.GetSubscribe(ctx, subID)
		if err != nil || fullSub == nil {
			t.Fatalf("GetSubscribe failed: err=%v sub=%v", err, fullSub)
		}
		if fullSub.State != SubscribeStateHold {
			t.Fatalf("期望同步后状态为 %q，实际 %q", SubscribeStateHold, fullSub.State)
		}
		if fullSub.DecisionSummary == nil || !fullSub.DecisionSummary.HoldMode {
			t.Fatalf("期望完整落盘 DecisionSummary.HoldMode=true，实际 %+v", fullSub.DecisionSummary)
		}

		liteSub, err := repo.GetSubscribeLite(ctx, subID)
		if err != nil || liteSub == nil {
			t.Fatalf("GetSubscribeLite failed: err=%v sub=%v", err, liteSub)
		}
		if liteSub.State != SubscribeStateHold {
			t.Fatalf("期望轻量读取状态为 %q，实际 state=%q", SubscribeStateHold, liteSub.State)
		}

		// 幂等复查：已处于 H 且 HoldMode=true 时再次同步不应重复写库
		updated2, archived2 := sc.SyncActiveSubscribesWithLibrary(ctx)
		if updated2 != 0 || archived2 != 0 {
			t.Fatalf("期望已处于 H 态时二次同步零写库，实际 updated=%d archived=%d", updated2, archived2)
		}

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{makeUpgradeCand()})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SkipReason != "" || round.SelectedCount != 1 || len(disp.dispatched) != 1 {
			t.Fatalf("H 态应正常放行高档洗版候选，实际 selected=%d dispatched=%d skip=%q",
				round.SelectedCount, len(disp.dispatched), round.SkipReason)
		}
	})

	t.Run("ExecuteSubscribeSearch_Step0TransitionsToHoldAndDispatchesUpgradeDirectly", func(t *testing.T) {
		ctx := context.Background()
		database, err := db.Open(ctx, db.Config{
			Type:       "sqlite",
			SQLitePath: filepath.Join(t.TempDir(), "hold_step0.db"),
			WALEnable:  true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()

		repo := NewDBSubscribeRepository(database)
		disp := &regMockDispatcher{}
		metaGW := regStubMetaGW{
			detail: &domain.MediaInfo{
				Title:  "Hold Sample Movie",
				Year:   "2025",
				Type:   domain.MediaTypeMovie,
				TMDBID: 660002,
				Extra:  map[string]any{"status": "Released"},
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:           repo,
			Dispatcher:     disp,
			Filter:         filter.NewEngine([]domain.StructuredFilterProfile{prof}),
			MediaChain:     NewMediaChain(nil, metaGW),
			LibraryChecker: regStaticLibChecker{presence: LibraryPresence{MovieExists: true, LiveQueried: true}},
		})

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "Hold Sample Movie",
			Year:               "2025",
			Type:               domain.MediaTypeMovie,
			TMDBID:             660002,
			State:              SubscribeStateNew,
			BestVersion:        false,
			HoldForBestVersion: true,
			FilterGroups:       []string{"hold_upgrade_profile"},
			CurrentPriority:    domain.EncodePriority(2, 1, 0),
		})
		if err != nil {
			t.Fatalf("CreateSubscribe failed: %v", err)
		}

		// 不先调 SyncActiveSubscribesWithLibrary，直接进 ExecuteSubscribeSearch Step 0
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{makeUpgradeCand()})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SkipReason != "" || round.SelectedCount != 1 || len(disp.dispatched) != 1 {
			t.Fatalf("Step 0 推进为 H 态后应直接拉起洗版搜索并选中 4K REMUX，实际 selected=%d dispatched=%d skip=%q",
				round.SelectedCount, len(disp.dispatched), round.SkipReason)
		}

		subAfter, err := repo.GetSubscribe(ctx, subID)
		if err != nil || subAfter == nil {
			t.Fatalf("GetSubscribe failed: err=%v sub=%v", err, subAfter)
		}
		if subAfter.State != SubscribeStateHold {
			t.Fatalf("期望 Step 0 后状态为 %q，实际 %q", SubscribeStateHold, subAfter.State)
		}
		if subAfter.DecisionSummary == nil || !subAfter.DecisionSummary.HoldMode {
			t.Fatalf("期望 Step 0 落盘 HoldMode=true，实际 %+v", subAfter.DecisionSummary)
		}
	})

	t.Run("OngoingTVWithHoldForBestVersion_DoesNotEnterHoldPrematurely", func(t *testing.T) {
		ctx := context.Background()
		repo := newRegMemSubRepo()
		metaGW := regStubMetaGW{
			detail: &domain.MediaInfo{
				Title:           "Ongoing Sample Show",
				Year:            "2026",
				Type:            domain.MediaTypeTV,
				TMDBID:          660003,
				NumberOfSeasons: 1,
				Seasons:         map[int][]int{1: {1, 2}},
				Extra:           map[string]any{"status": "Returning Series", "in_production": true},
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			MediaChain: NewMediaChain(nil, metaGW),
			LibraryChecker: regStaticLibChecker{presence: LibraryPresence{
				SeasonEpisodes: map[int][]int{1: {1, 2}},
				LiveQueried:    true,
			}},
		})

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "Ongoing Sample Show",
			Year:               "2026",
			Type:               domain.MediaTypeTV,
			TMDBID:             660003,
			Season:             1,
			TotalEpisode:       2,
			StartEpisode:       1,
			LackEpisode:        2,
			MissingEpisodes:    map[string][]int{"1": {1, 2}},
			State:              SubscribeStateRunning,
			HoldForBestVersion: true,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe failed: %v", err)
		}

		_, archived := sc.SyncActiveSubscribesWithLibrary(ctx)
		if archived != 0 {
			t.Fatalf("连载中剧集不应归档，实际 archived=%d", archived)
		}
		subAfter, _ := repo.GetSubscribe(ctx, subID)
		if subAfter == nil || subAfter.State != SubscribeStateRunning {
			t.Fatalf("连载中剧集不应提前进入 H 态，实际 %+v", subAfter)
		}
	})
}

// TestTVUnknownTotalEpisodeDoesNotArchivePrematurely 验证：
// TotalEpisode==0（未知总集数）的剧集在首集入库后保持活跃继续追更；
// TotalEpisode==1 的单集剧集入库后仍正常自动归档。
func TestTVUnknownTotalEpisodeDoesNotArchivePrematurely(t *testing.T) {
	t.Run("TotalEpisodeZero_RemainsActiveAfterEp1Ingest", func(t *testing.T) {
		ctx := context.Background()
		repo := newRegMemSubRepo()
		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "Unknown Total Show",
			Year:         "2025",
			Type:         domain.MediaTypeTV,
			DoubanID:     "36009999",
			Season:       1,
			TotalEpisode: 0,
			State:        SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe failed: %v", err)
		}

		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subID,
			Title:        "Unknown Total Show",
			MediaType:    domain.MediaTypeTV,
			Season:       1,
			Episodes:     []int{1},
			MediaRelPath: "Unknown Total Show/Season 01/S01E01.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent failed: %v", err)
		}

		active, _ := repo.GetSubscribe(ctx, subID)
		if active == nil {
			t.Fatal("TotalEpisode==0 剧集首集入库后不应提前归档，应留在活跃表中")
		}
		if _, archived := repo.archived[subID]; archived {
			t.Fatal("TotalEpisode==0 剧集首集入库后不应出现在归档表中")
		}
		if active.State != SubscribeStateRunning {
			t.Fatalf("期望订阅保持活跃态 %q，实际 %q", SubscribeStateRunning, active.State)
		}
		if len(active.CompletedEpisodes) != 1 || active.CompletedEpisodes[0] != 1 {
			t.Fatalf("期望 CompletedEpisodes=[1]，实际 %v", active.CompletedEpisodes)
		}
	})

	t.Run("TotalEpisodeOne_ArchivesNormallyAfterEp1Ingest", func(t *testing.T) {
		ctx := context.Background()
		repo := newRegMemSubRepo()
		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Single Episode Mini",
			Year:            "2025",
			Type:            domain.MediaTypeTV,
			Season:          1,
			TotalEpisode:    1,
			StartEpisode:    1,
			LackEpisode:     1,
			MissingEpisodes: map[string][]int{"1": {1}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe failed: %v", err)
		}

		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subID,
			Title:        "Single Episode Mini",
			MediaType:    domain.MediaTypeTV,
			Season:       1,
			Episodes:     []int{1},
			MediaRelPath: "Single Episode Mini/Season 01/S01E01.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent failed: %v", err)
		}

		active, _ := repo.GetSubscribe(ctx, subID)
		if active != nil {
			t.Fatalf("TotalEpisode==1 的 1 集剧集入库后应正常归档，但仍在活跃表: %+v", active)
		}
		if _, archived := repo.archived[subID]; !archived {
			t.Fatal("TotalEpisode==1 的 1 集剧集入库后应写入归档表")
		}
	})
}

// TestSingleFilterGroupSubscribeEnforcesGlobalPreFilter 验证：
// 订阅显式单选规则组（FilterGroups: ["日番"]）时，全局前置门禁（如 BlockDVP5）依然严格生效拦截违规种子，
// 且合规种子正常放行推送。
func TestSingleFilterGroupSubscribeEnforcesGlobalPreFilter(t *testing.T) {
	ctx := context.Background()
	repo := newRegMemSubRepo()
	disp := &regMockDispatcher{}

	profiles := []domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				BlockDVP5:      true,
				BlockedSources: []string{"CAM"},
			},
		},
		{
			Name:      "日番",
			Enabled:   true,
			MediaType: "电视剧",
			Category:  "日番",
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
			},
		},
	}
	flt := filter.NewEngine(profiles)
	flt.SetSceneRuleGroups("subscribe", []string{"全局前置", "日番"})

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		Filter:     flt,
	})
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Anime Sample",
		Year:            "2025",
		Type:            domain.MediaTypeTV,
		TMDBID:          660004,
		MediaCategory:   "日番",
		Season:          1,
		TotalEpisode:    12,
		StartEpisode:    1,
		LackEpisode:     12,
		MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		FilterGroups:    []string{"日番"},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}

	dvp5Item := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:      1,
			SiteName:    "ExampleTracker",
			Title:       "Anime.Sample.S01E01.2025.2160p.CR.WEB-DL.DV.H265-DEMO",
			Description: "纯流媒体无HDR兼容",
			InfoHash:    "2222222222222222222222222222222222222222",
			Enclosure:   "https://example.invalid/dl/dvp5",
			Size:        2 << 30,
			Seeders:     20,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Anime Sample",
			Year:         "2025",
			Type:         domain.MediaTypeTV,
			BeginSeason:  regPtrInt(1),
			BeginEpisode: regPtrInt(1),
			EndEpisode:   regPtrInt(1),
			EpisodeList:  []int{1},
			ResourcePix:  "2160p",
			ResourceType: "WEB-DL",
			VideoEncode:  "H265",
		},
	}
	validItem := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "ExampleTracker",
			Title:     "Anime.Sample.S01E02.2025.2160p.WEB-DL.H265-DEMO",
			InfoHash:  "3333333333333333333333333333333333333333",
			Enclosure: "https://example.invalid/dl/ok",
			Size:      2 << 30,
			Seeders:   25,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Anime Sample",
			Year:         "2025",
			Type:         domain.MediaTypeTV,
			BeginSeason:  regPtrInt(1),
			BeginEpisode: regPtrInt(2),
			EndEpisode:   regPtrInt(2),
			EpisodeList:  []int{2},
			ResourcePix:  "2160p",
			ResourceType: "WEB-DL",
			VideoEncode:  "H265",
		},
	}

	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{dvp5Item, validItem})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SelectedCount != 1 || len(disp.dispatched) != 1 {
		t.Fatalf("期望拦截 DVP5 并仅推送 1 条合规种子，实际 selected=%d dispatched=%+v", round.SelectedCount, disp.dispatched)
	}
	if !strings.Contains(disp.dispatched[0].Title, "S01E02") {
		t.Fatalf("推送种子应为合规的 S01E02，实际 %q", disp.dispatched[0].Title)
	}
	if round.RejectedL1Count < 1 {
		t.Fatalf("期望 DVP5 被全局前置 L1 拦截，实际 RejectedL1Count=%d", round.RejectedL1Count)
	}
}

// TestAutoExpandRejectsWrongYearRemakeAndAllowsSameYearUpdate 验证：
// 主动搜索与 RSS 自动扩集均校验年份冲突——1989 旧版翻拍 24 集绝不撑爆 2024 年 12 集新番，
// 而同年份 2024 年 16 集合法连载更新仍正常自动扩集并推送下载。
func TestAutoExpandRejectsWrongYearRemakeAndAllowsSameYearUpdate(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "auto_expand_remake.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	disp := &regMockDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
	})

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Remake Sample",
		Year:            "2024",
		Type:            domain.MediaTypeTV,
		TMDBID:          660006,
		Season:          1,
		TotalEpisode:    12,
		StartEpisode:    1,
		LackEpisode:     12,
		MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}

	oldRemake := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "ExampleTracker",
			Title:     "Remake.Sample.1989.S01E01-E24.1080p.WEB-DL.H264-OLD",
			InfoHash:  "4444444444444444444444444444444444444444",
			Enclosure: "https://example.invalid/dl/old1989",
			Size:      10 << 30,
			Seeders:   10,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Remake Sample",
			CNName:       "Remake Sample",
			Year:         "1989",
			Type:         domain.MediaTypeTV,
			BeginSeason:  regPtrInt(1),
			BeginEpisode: regPtrInt(1),
			EndEpisode:   regPtrInt(24),
			EpisodeList:  []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24},
		},
	}

	// 1. 主动搜索收到 1989 老番翻拍：候选被拒且 TotalEpisode / LackEpisode 均不被污染
	rOld, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{oldRemake})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch(oldRemake) failed: %v", err)
	}
	if rOld.SelectedCount != 0 || len(disp.dispatched) != 0 {
		t.Fatalf("1989 旧番翻拍候选必须被拒绝，实际 selected=%d dispatched=%d", rOld.SelectedCount, len(disp.dispatched))
	}
	subAfterOld, err := repo.GetSubscribe(ctx, subID)
	if err != nil || subAfterOld == nil {
		t.Fatalf("GetSubscribe failed: err=%v sub=%v", err, subAfterOld)
	}
	if subAfterOld.TotalEpisode != 12 || subAfterOld.LackEpisode != 12 {
		t.Fatalf("被拒旧番翻拍绝不能扩集，期望 TotalEpisode=12 LackEpisode=12，实际 total=%d lack=%d",
			subAfterOld.TotalEpisode, subAfterOld.LackEpisode)
	}

	// 2. RSS 扩集路径同样拦截 1989 旧番翻拍
	sc.expandTotalEpisodeForRSS(ctx, subID, []indexer.SearchResultItem{oldRemake})
	subAfterRSS, _ := repo.GetSubscribe(ctx, subID)
	if subAfterRSS == nil || subAfterRSS.TotalEpisode != 12 {
		t.Fatalf("RSS 扩集也不应被 1989 旧番撑爆，实际 %+v", subAfterRSS)
	}

	// 3. 同年份 2024 年 16 集更新：正常自动扩集至 16 并选中推送 E16
	sameYearEp16 := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "ExampleTracker",
			Title:     "Remake.Sample.2024.S01E16.1080p.WEB-DL.H264-DEMO",
			InfoHash:  "5555555555555555555555555555555555555555",
			Enclosure: "https://example.invalid/dl/ep16",
			Size:      1 << 30,
			Seeders:   30,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Remake Sample",
			CNName:       "Remake Sample",
			Year:         "2024",
			Type:         domain.MediaTypeTV,
			BeginSeason:  regPtrInt(1),
			BeginEpisode: regPtrInt(16),
			EndEpisode:   regPtrInt(16),
			EpisodeList:  []int{16},
		},
	}

	rNew, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{sameYearEp16})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch(sameYearEp16) failed: %v", err)
	}
	if rNew.SelectedCount != 1 || len(disp.dispatched) != 1 {
		t.Fatalf("同年份第 16 集更新应被选中推送，实际 selected=%d dispatched=%d", rNew.SelectedCount, len(disp.dispatched))
	}
	subAfterNew, err := repo.GetSubscribe(ctx, subID)
	if err != nil || subAfterNew == nil {
		t.Fatalf("GetSubscribe failed: err=%v sub=%v", err, subAfterNew)
	}
	if subAfterNew.TotalEpisode != 16 {
		t.Fatalf("同年份更新应正常自动扩集至 16，实际 TotalEpisode=%d", subAfterNew.TotalEpisode)
	}
}
