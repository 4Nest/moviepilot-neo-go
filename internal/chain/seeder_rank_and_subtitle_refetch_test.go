package chain

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type seederTestDispatcher struct {
	dispatched []domain.TorrentInfo
}

func (d *seederTestDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.dispatched = append(d.dispatched, tor)
	return "hash_" + strings.ToLower(strings.TrimSpace(tor.InfoHash)), nil
}

func (d *seederTestDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *seederTestDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func TestSubscribeChain_DeprioritizesDeadAndSingleSeederOverHealthy(t *testing.T) {
	ctx := context.Background()
	repo := newMockSubRepo()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	flt := filter.NewEngine([]domain.StructuredFilterProfile{filter.DefaultStructuredProfile()})
	disp := &seederTestDispatcher{}

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "Demo Film",
		Year:   "2023",
		Type:   domain.MediaTypeMovie,
		TMDBID: 778899,
		State:  SubscribeStateNew,
	})
	if err != nil {
		t.Fatal(err)
	}

	candidates := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:             "SiteA",
				SiteDomain:           "sitea.example.test",
				Title:                "Demo.Film.2023.2160p.WEB-DL.H265.DV.HDR.Atmos-GroupA",
				Description:          "中文字幕 官方压制",
				Enclosure:            "https://sitea.example.test/dl/dead",
				InfoHash:             "dead0001",
				Size:                 9 * 1024 * 1024 * 1024,
				Seeders:              0,
				SeedersKnown:         true,
				DownloadVolumeFactor: 0,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:             "SiteA",
				SiteDomain:           "sitea.example.test",
				Title:                "Demo.Film.2023.2160p.WEB-DL.H265.DV.HDR.Atmos-GroupA",
				Description:          "中文字幕 官方压制",
				Enclosure:            "https://sitea.example.test/dl/single",
				InfoHash:             "single01",
				Size:                 9 * 1024 * 1024 * 1024,
				Seeders:              1,
				SeedersKnown:         true,
				DownloadVolumeFactor: 0,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:             "SiteB",
				SiteDomain:           "siteb.example.test",
				Title:                "Demo.Film.2023.2160p.WEB-DL.H265-GroupB",
				Description:          "多做种健康版本",
				Enclosure:            "https://siteb.example.test/dl/healthy",
				InfoHash:             "healthy24",
				Size:                 10 * 1024 * 1024 * 1024,
				Seeders:              24,
				SeedersKnown:         true,
				DownloadVolumeFactor: 1,
			},
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: rec,
		Filter:     flt,
		Dispatcher: disp,
	})

	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "immediate", candidates); err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if len(disp.dispatched) != 1 {
		t.Fatalf("期望推送 1 条最优电影种子，实际 %d 条", len(disp.dispatched))
	}
	if disp.dispatched[0].Seeders != 24 {
		t.Fatalf("应跳过 0 做种断种与 1 保种老种，优先选中健康多做种(24)，实际选中 title=%q seeders=%d",
			disp.dispatched[0].Title, disp.dispatched[0].Seeders)
	}
}

func TestSubscribeChain_PlainRSSUnknownSeedersNotPenalized(t *testing.T) {
	ctx := context.Background()
	repo := newMockSubRepo()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	flt := filter.NewEngine([]domain.StructuredFilterProfile{filter.DefaultStructuredProfile()})
	disp := &seederTestDispatcher{}

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "Demo RSS Film",
		Year:   "2024",
		Type:   domain.MediaTypeMovie,
		TMDBID: 778900,
		State:  SubscribeStateNew,
	})
	if err != nil {
		t.Fatal(err)
	}

	candidates := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:     "SiteA",
				SiteDomain:   "sitea.example.test",
				Title:        "Demo.RSS.Film.2024.2160p.WEB-DL.H265.HDR-GroupA",
				Description:  "普通 RSS 未上报做种数",
				Enclosure:    "https://sitea.example.test/dl/rss1",
				InfoHash:     "rss0001",
				Size:         10 * 1024 * 1024 * 1024,
				Seeders:      0,
				SeedersKnown: false,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:     "SiteB",
				SiteDomain:   "siteb.example.test",
				Title:        "Demo.RSS.Film.2024.1080p.WEB-DL.H264-GroupB",
				Description:  "1 保种低画质",
				Enclosure:    "https://siteb.example.test/dl/single1",
				InfoHash:     "single02",
				Size:         4 * 1024 * 1024 * 1024,
				Seeders:      1,
				SeedersKnown: true,
			},
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: rec,
		Filter:     flt,
		Dispatcher: disp,
	})

	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", candidates); err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if len(disp.dispatched) != 1 {
		t.Fatalf("期望推送 1 条种子，实际 %d", len(disp.dispatched))
	}
	if disp.dispatched[0].InfoHash != "rss0001" {
		t.Fatalf("未上报做种数的普通高画质 RSS 不应被误降权给 1 保种低画质，实际选中 %q", disp.dispatched[0].InfoHash)
	}
}

func TestSubscribeChain_MovieSelectedRefetchesTruncatedSubtitleForNotification(t *testing.T) {
	ctx := context.Background()
	repo := newMockSubRepo()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	flt := filter.NewEngine([]domain.StructuredFilterProfile{filter.DefaultStructuredProfile()})
	disp := &seederTestDispatcher{}
	evBus := &issue366RecordingEventBus{}

	fullSub := "示例电影/别名 | 4K 高码 HDR | 国韩双音轨/简中硬字幕 | 类型:剧情/动作/冒险 | 主演:演员甲/演员乙"
	truncSub := "示例电影/别名 | 4K 高码 HDR | 国韩双音轨/简中硬字幕 | 类型:剧情/动作/冒.."

	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "Sample Movie",
		Year:   "2013",
		Type:   domain.MediaTypeMovie,
		TMDBID: 778901,
		State:  SubscribeStateNew,
	})
	if err != nil {
		t.Fatal(err)
	}

	var fetchCalls int32
	candidates := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:     "SiteA",
				SiteDomain:   "sitea.example.test",
				Title:        "Sample.Movie.2013.2160p.WEB-DL.H265.HDR-GroupA",
				Description:  truncSub,
				Enclosure:    "https://sitea.example.test/dl/2013",
				PageURL:      "https://sitea.example.test/details.php?id=2013",
				InfoHash:     "movie2013",
				Size:         10 * 1024 * 1024 * 1024,
				Seeders:      24,
				SeedersKnown: true,
			},
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: rec,
		Filter:     flt,
		Dispatcher: disp,
		Events:     evBus,
		DetailSubtitleFetcher: func(_ context.Context, tor domain.TorrentInfo) (string, error) {
			atomic.AddInt32(&fetchCalls, 1)
			return fullSub, nil
		},
	})

	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "immediate", candidates); err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if atomic.LoadInt32(&fetchCalls) != 1 {
		t.Fatalf("期望对选中电影的截断副标题按需补抓详情页 1 次，实际 %d 次", atomic.LoadInt32(&fetchCalls))
	}

	var downloadAddedDesc string
	for _, ev := range evBus.snapshot() {
		if ev.Type == domain.EventDownloadAdded {
			if m, ok := ev.Payload.(map[string]any); ok {
				downloadAddedDesc, _ = m["description"].(string)
			}
		}
	}
	if downloadAddedDesc != fullSub {
		t.Fatalf("通知事件中的 description 应已恢复完整副标题，got=%q want=%q", downloadAddedDesc, fullSub)
	}
}
