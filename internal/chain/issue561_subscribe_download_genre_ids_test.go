package chain

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue561StubMetadataGateway struct {
	detail      *domain.MediaInfo
	detailCalls atomic.Int32
}

func (g *issue561StubMetadataGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue561StubMetadataGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return g.detail, nil
}

func (g *issue561StubMetadataGateway) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	g.detailCalls.Add(1)
	return g.detail, nil
}

func (g *issue561StubMetadataGateway) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}

func (g *issue561StubMetadataGateway) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue561StubMetadataGateway) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue561_SubscribeDownloadAddedGenreIDsTriState(t *testing.T) {
	runCase := func(t *testing.T, withMediaChain bool, detail *domain.MediaInfo) (map[string]any, int32) {
		t.Helper()
		ctx := context.Background()
		repo := newMockSubRepo()
		rec := metainfo.NewEngine(metainfo.ParseOptions{})
		evBus := &issue366RecordingEventBus{}

		qbDrv := &issue366StubQBDriver{
			captureDownloaderDriver: captureDownloaderDriver{name: "qb_561"},
			next:                    "5610561056105610561056105610561056105610",
		}
		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name:    "qb_561",
			Type:    downloader.TypeQBittorrent,
			Enabled: true,
			Default: true,
		}, qbDrv)
		dlAdapter := NewDownloaderDispatcherAdapter(dlMgr).WithDownloadDirResolver(func(_ context.Context, _ *SubscribeRecord, _ domain.TorrentInfo) string {
			return "local:/downloads/tv/561"
		})

		deps := SubscribeChainDeps{
			Repo:       repo,
			Recognizer: rec,
			Dispatcher: dlAdapter,
			Events:     evBus,
		}
		var gw *issue561StubMetadataGateway
		if withMediaChain {
			gw = &issue561StubMetadataGateway{detail: detail}
			deps.MediaChain = NewMediaChain(rec, gw)
		}

		sc := NewSubscribeChain(deps)
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "星尘物语",
			Year:         "2026",
			Type:         domain.MediaTypeTV,
			TMDBID:       561001,
			Season:       1,
			TotalEpisode: 12,
			LackEpisode:  12,
			State:        SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe 失败: %v", err)
		}

		tor := domain.TorrentInfo{
			SiteName:  "ExampleIndexer",
			Title:     "星尘物语 S01E01 2026 1080p WEB-DL H265-SampleSub",
			Enclosure: "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			InfoHash:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Size:      1073741824,
			Seeders:   20,
		}

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{{Torrent: tor}})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		if round.SelectedCount != 1 {
			t.Fatalf("期望命中 1 个候选，实际 selected=%d", round.SelectedCount)
		}

		var dlPayload map[string]any
		for _, ev := range evBus.snapshot() {
			if ev.Type == domain.EventDownloadAdded {
				if m, ok := ev.Payload.(map[string]any); ok {
					dlPayload = m
				}
			}
		}
		if dlPayload == nil {
			t.Fatalf("未收到 EventDownloadAdded 事件")
		}
		var calls int32
		if gw != nil {
			calls = gw.detailCalls.Load()
		}
		return dlPayload, calls
	}

	t.Run("known_non_empty_genre_ids", func(t *testing.T) {
		payload, calls := runCase(t, true, &domain.MediaInfo{
			Title:    "星尘物语",
			TMDBID:   561001,
			Type:     domain.MediaTypeTV,
			GenreIDs: []int{16, 10759},
		})
		got, ok := payload["genre_ids"].([]int)
		if !ok || !slices.Equal(got, []int{16, 10759}) {
			t.Fatalf("genre_ids = %#v, want []int{16, 10759}", payload["genre_ids"])
		}
		if calls != 1 {
			t.Fatalf("应复用已有搜索上下文详情（1 次），不得在事件发射时新增请求，实际 calls=%d", calls)
		}
	})

	t.Run("known_empty_genre_ids_preserved_non_nil", func(t *testing.T) {
		payload, calls := runCase(t, true, &domain.MediaInfo{
			Title:    "星尘物语",
			TMDBID:   561001,
			Type:     domain.MediaTypeTV,
			GenreIDs: []int{},
		})
		raw, exists := payload["genre_ids"]
		if !exists {
			t.Fatalf("已知空题材列表必须写入 genre_ids 键，实际缺失: %+v", payload)
		}
		got, ok := raw.([]int)
		if !ok || got == nil || len(got) != 0 {
			t.Fatalf("genre_ids 应为非 nil 空 []int{}，实际=%#v", raw)
		}
		if calls != 1 {
			t.Fatalf("应复用已有搜索上下文详情（1 次），实际 calls=%d", calls)
		}
	})

	t.Run("unknown_genre_ids_omitted_when_detail_nil_genre_ids", func(t *testing.T) {
		payload, _ := runCase(t, true, &domain.MediaInfo{
			Title:    "星尘物语",
			TMDBID:   561001,
			Type:     domain.MediaTypeTV,
			GenreIDs: nil,
		})
		if _, exists := payload["genre_ids"]; exists {
			t.Fatalf("详情未提供 genre_ids 时必须省略该键，实际=%#v", payload["genre_ids"])
		}
	})

	t.Run("unknown_genre_ids_omitted_without_media_chain", func(t *testing.T) {
		payload, _ := runCase(t, false, nil)
		if _, exists := payload["genre_ids"]; exists {
			t.Fatalf("无 MediaChain 时必须省略 genre_ids 键，实际=%#v", payload["genre_ids"])
		}
	})
}
