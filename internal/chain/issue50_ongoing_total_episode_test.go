package chain

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type issue50DynamicMetaGW struct {
	mu          sync.Mutex
	detail      *domain.MediaInfo
	err         error
	detailHits  atomic.Int32
	refreshHits atomic.Int32
}

func (g *issue50DynamicMetaGW) setState(detail *domain.MediaInfo, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.detail = detail
	g.err = err
}

func (g *issue50DynamicMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	g.detailHits.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	if g.detail == nil {
		return nil, nil
	}
	cp := *g.detail
	return &cp, nil
}

func (g *issue50DynamicMetaGW) RefreshMediaDetail(ctx context.Context, source, id string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	g.refreshHits.Add(1)
	return g.GetMediaDetail(ctx, source, id, mtype)
}

func (g *issue50DynamicMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type issue50StubLibraryChecker struct {
	mu       sync.Mutex
	episodes []int
}

func (l *issue50StubLibraryChecker) setEpisodes(eps ...int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.episodes = append([]int(nil), eps...)
}

func (l *issue50StubLibraryChecker) CheckLibraryPresence(_ context.Context, sub *SubscribeRecord) (LibraryPresence, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	season := 1
	if sub != nil && sub.Season > 0 {
		season = sub.Season
	}
	return LibraryPresence{
		SeasonEpisodes: map[int][]int{
			season: append([]int(nil), l.episodes...),
		},
		LiveQueried: true,
	}, nil
}

type issue50StubDispatcher struct {
	mu        sync.Mutex
	submitted []string
}

func (d *issue50StubDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.submitted = append(d.submitted, tor.Title)
	return "dl-" + tor.Title, nil
}

func (d *issue50StubDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *issue50StubDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func (d *issue50StubDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.submitted)
}

func makeTVDetail(tmdbID int, seasons map[int][]int, numSeasons int, status string, inProd bool) *domain.MediaInfo {
	return &domain.MediaInfo{
		Title:           "Frieren Test",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          tmdbID,
		NumberOfSeasons: numSeasons,
		Seasons:         seasons,
		Extra: map[string]any{
			"status":        status,
			"in_production": inProd,
		},
	}
}

func makeEpisodeTorrent(title string, season, ep int) indexer.SearchResultItem {
	return indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "TestSite",
			Title:     title,
			Enclosure: "https://example.com/" + title + ".torrent",
			Size:      1 << 30,
			Seeders:   20,
		},
		Parsed: &domain.ParsedMedia{
			Title:       "Frieren Test",
			Year:        "2026",
			Type:        domain.MediaTypeTV,
			BeginSeason: intPtr(season),
			EpisodeList: []int{ep},
		},
	}
}

func intPtr(v int) *int { return &v }

// 1. TMDB 初始 4 集，后增至 6 集：第 4 集入库时不误归档，自动扩容至 6 集并可继续匹配第 5 集。
func TestIssue50_OngoingSeriesTMDBExpands4To6OnEp4IngestAndMatchesEp5(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900501, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	dlGW := &issue50StubDispatcher{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
		Dispatcher: dlGW,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Frieren Test",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 900501,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 4 || sub.LackEpisode != 4 {
		t.Fatalf("expected initial total=4 lack=4, got total=%d lack=%d", sub.TotalEpisode, sub.LackEpisode)
	}

	// 1-3 集入库
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900501,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("ingest 1-3 failed: %v", err)
	}

	// TMDB 上游更新为 6 集，随后第 4 集入库
	metaGW.setState(makeTVDetail(900501, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900501,
		Season:      1,
		Episodes:    []int{4},
	}); err != nil {
		t.Fatalf("ingest 4 failed: %v", err)
	}

	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("expected subscribe to remain active after ep4 ingest, but it was archived")
	}
	if sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode expanded to 6, got %d", sub.TotalEpisode)
	}
	if sub.LackEpisode != 2 {
		t.Fatalf("expected lack_episode=2 (ep5, ep6), got %d", sub.LackEpisode)
	}
	if metaGW.refreshHits.Load() == 0 {
		t.Fatalf("expected RefreshMediaDetail to be called before completion check")
	}

	// 第 5 集种子出现，搜索应成功匹配并提交下载
	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		makeEpisodeTorrent("Frieren.Test.S01E05.1080p.WEB-DL", 1, 5),
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SelectedCount != 1 || dlGW.count() != 1 {
		t.Fatalf("expected ep5 to be matched and downloaded, got selected=%d downloads=%d skip=%q", round.SelectedCount, dlGW.count(), round.SkipReason)
	}
}

// 2. 连载中剧集暂未列出第 5 集时：第 4 集入库不误归档，不死循环搜索；后续 TMDB 增至 6 集时搜索可自动扩容并匹配第 5 集；完结后集齐正常归档。
func TestIssue50_OngoingSeriesNotYetListedEp5DoesNotArchiveAndResumesWhenUpdated(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900502, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	lib := &issue50StubLibraryChecker{}
	dlGW := &issue50StubDispatcher{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     NewMediaChain(nil, metaGW),
		LibraryChecker: lib,
		Dispatcher:     dlGW,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "Frieren Test",
		Year:               "2026",
		Type:               domain.MediaTypeTV,
		TMDBID:             900502,
		Season:             1,
		State:              SubscribeStateRunning,
		HoldForBestVersion: true, // 即便开启 HoldForBestVersion，连载中也不应误判完结转 Hold
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 1-4 集全部入库，此时 TMDB 仍只有 4 集但状态为 Returning Series
	lib.setEpisodes(1, 2, 3, 4)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900502,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("ingest 1-4 failed: %v", err)
	}

	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("ongoing series should NOT be archived when ep5 is not listed yet")
	}
	if sub.State != SubscribeStateRunning {
		t.Fatalf("ongoing series should remain in state R, got %q", sub.State)
	}

	// 定时搜索与媒体库同步也不应误归档，且 LackEpisode==0 时应跳过站点搜索避免死循环
	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "schedule", nil)
	if err != nil {
		t.Fatalf("schedule search failed: %v", err)
	}
	if round.SkipReason == "" {
		t.Fatalf("expected schedule search with lack=0 to skip site search, got selected=%d", round.SelectedCount)
	}
	if _, archived := sc.SyncActiveSubscribesWithLibrary(ctx); archived != 0 {
		t.Fatalf("expected SyncActiveSubscribesWithLibrary not to archive ongoing series, got archived=%d", archived)
	}
	if sub, _ = repo.GetSubscribe(ctx, subID); sub == nil {
		t.Fatalf("subscribe disappeared after library sync")
	}

	// 随后 TMDB 更新到 6 集，定时搜索应自动扩容并匹配第 5 集
	metaGW.setState(makeTVDetail(900502, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)
	round, err = sc.ExecuteSubscribeSearch(ctx, subID, "schedule", []indexer.SearchResultItem{
		makeEpisodeTorrent("Frieren.Test.S01E05.1080p.WEB-DL", 1, 5),
	})
	if err != nil {
		t.Fatalf("schedule search after TMDB update failed: %v", err)
	}
	if round.SelectedCount != 1 {
		t.Fatalf("expected ep5 selected after TMDB expansion, got selected=%d skip=%q", round.SelectedCount, round.SkipReason)
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode=6, got %d", sub.TotalEpisode)
	}

	// 5-6 集入库，且 TMDB 标记为 Ended 后，取消 Hold 应正常自动归档
	sub.HoldForBestVersion = false
	_ = repo.SaveSubscribe(ctx, sub)
	lib.setEpisodes(1, 2, 3, 4, 5, 6)
	metaGW.setState(makeTVDetail(900502, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Ended", false), nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900502,
		Season:      1,
		Episodes:    []int{5, 6},
	}); err != nil {
		t.Fatalf("ingest 5-6 failed: %v", err)
	}
	if sub, _ = repo.GetSubscribe(ctx, subID); sub != nil {
		t.Fatalf("expected ended series to archive after all episodes collected, still present: %+v", sub)
	}
}

// 3. 已完结剧集 & 已完结的过往季（主剧仍在连载但订阅第 1 季且已有第 2 季）：集齐正常自动归档。
func TestIssue50_EndedSeriesAndPastSeasonArchiveNormally(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
	})

	// Case A: Ended 剧集
	metaGW.setState(makeTVDetail(900503, map[int][]int{1: {1, 2, 3}}, 1, "Ended", false), nil)
	idEnded, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Ended Show",
		Type:   domain.MediaTypeTV,
		TMDBID: 900503,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe Ended failed: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: idEnded,
		TMDBID:      900503,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("ingest ended failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, idEnded); s != nil {
		t.Fatalf("ended series should be archived after all episodes collected")
	}

	// Case B: 主剧 Returning Series，已有第 2 季，订阅的是过往第 1 季
	metaGW.setState(makeTVDetail(900504, map[int][]int{1: {1, 2, 3}, 2: {1, 2}}, 2, "Returning Series", true), nil)
	idPast, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Past Season Show",
		Type:   domain.MediaTypeTV,
		TMDBID: 900504,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe past season failed: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: idPast,
		TMDBID:      900504,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("ingest past season failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, idPast); s != nil {
		t.Fatalf("past season of ongoing series should be archived after all episodes collected")
	}
}

// 4. ManualTotalEpisode=true：不被 TMDB/RSS/媒体库同步覆盖，达到设定总集数时正常归档。
func TestIssue50_ManualTotalEpisodePreservedAndArchivesAtManualTarget(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900505, map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8}}, 1, "Returning Series", true), nil)
	lib := &issue50StubLibraryChecker{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     NewMediaChain(nil, metaGW),
		LibraryChecker: lib,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "Manual Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             900505,
		Season:             1,
		TotalEpisode:       4,
		ManualTotalEpisode: true,
		State:              SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe manual failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 4 {
		t.Fatalf("manual total_episode=4 should not be overwritten by TMDB(8), got %d", sub.TotalEpisode)
	}

	// RSS 遇到第 5 集也不应覆盖 ManualTotalEpisode
	sc.expandTotalEpisodeForRSS(ctx, subID, []indexer.SearchResultItem{
		makeEpisodeTorrent("Manual.Show.S01E05.1080p", 1, 5),
	})
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 4 {
		t.Fatalf("RSS expand must not overwrite manual total_episode=4, got %d", sub.TotalEpisode)
	}

	// 达到手动设定的 4 集后应正常归档
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900505,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("ingest manual 1-4 failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, subID); s != nil {
		t.Fatalf("manual_total_episode=4 should archive once ep 1-4 are collected")
	}
}

// 5. 数据源临时减少不回退 + TMDB 查询失败安全降级不误归档。
func TestIssue50_MonotonicTotalAndTMDBFailureSafeDegrade(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900506, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Degrade Show",
		Type:   domain.MediaTypeTV,
		TMDBID: 900506,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 数据源临时减少为 4 集，总集数不得从 6 回退为 4
	metaGW.setState(makeTVDetail(900506, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900506,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("ingest 1-4 failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub == nil || sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode to remain 6 (monotonic), got %+v", sub)
	}

	// TMDB 查询失败，5-6 集入库时安全降级、不误归档
	metaGW.setState(nil, errors.New("tmdb 502 bad gateway"))
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900506,
		Season:      1,
		Episodes:    []int{5, 6},
	}); err != nil {
		t.Fatalf("ingest 5-6 failed: %v", err)
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("expected subscribe NOT to archive when TMDB refresh fails")
	}
	if sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode to remain 6 on TMDB failure, got %d", sub.TotalEpisode)
	}
}
