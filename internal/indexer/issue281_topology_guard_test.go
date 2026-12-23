package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func makeEpisodeRange(n int) []int {
	eps := make([]int, n)
	for i := 0; i < n; i++ {
		eps[i] = i + 1
	}
	return eps
}

func issue281LongAnimeMedia() *domain.MediaInfo {
	return &domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		Title:            "示例长篇动画",
		EnTitle:          "Example Star",
		OriginalTitle:    "示例长篇动画",
		Year:             "2020",
		TMDBID:           990281,
		NumberOfSeasons:  1,
		NumberOfEpisodes: 260,
		Seasons: map[int][]int{
			1: makeEpisodeRange(260),
		},
	}
}

func TestIssue281_SingleSeasonLongRunningAnimeTopologyGuard(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	longAnime := issue281LongAnimeMedia()

	// 1. 真实词法引擎解析：主标题无季号(E255) + 副标题含「第4季 总第255集」
	t.Run("真实解析_单季260集长篇遇到第4季总第255集放行", func(t *testing.T) {
		tor := domain.TorrentInfo{
			Title:       "Example Star 2021 E255 2160p WEB-DL H265 AAC-DemoGroup",
			Description: "示例长篇动画 第4季 总第255集 *4K版*",
		}
		parsed := metainfo.ParseTitle(tor.Title, tor.Description)
		if parsed.BeginSeason == nil || *parsed.BeginSeason != 4 {
			t.Fatalf("期望解析出 BeginSeason=4，实际=%v", parsed.BeginSeason)
		}
		if parsed.BeginEpisode == nil || *parsed.BeginEpisode != 255 {
			t.Fatalf("期望解析出 BeginEpisode=255，实际=%v", parsed.BeginEpisode)
		}
		if isTorrentSeasonEpisodeTopologyMismatchWithTorrent(tor, parsed, longAnime) {
			t.Fatalf("单季 260 集长篇连载遇到 第4季 总第255集 不应触发拓扑误杀")
		}
		if isTorrentSeasonEpisodeTopologyMismatch(parsed, longAnime) {
			t.Fatalf("直接调用 isTorrentSeasonEpisodeTopologyMismatch(BeginSeason=4, BeginEpisode=255) 亦应放行")
		}
		if !matchesExpectedMediaChecked(tor, parsed, longAnime, false) {
			t.Fatalf("matchesExpectedMediaChecked 应放行单季 260 集长篇连载的第4季 总第255集")
		}
	})

	// 2. 显式 S04E255 绝对集号放行
	t.Run("显式S04E255绝对集号放行", func(t *testing.T) {
		tor := domain.TorrentInfo{
			Title:       "Example.Star.S04E255.2025.2160p.WEB-DL.H265.AAC-DemoGroup",
			Description: "示例长篇动画 第4季 第255集",
		}
		parsed := metainfo.ParseTitle(tor.Title, tor.Description)
		if !matchesExpectedMediaChecked(tor, parsed, longAnime, false) {
			t.Fatalf("单季 260 集长篇连载遇到显式 S04E255 应放行，parsed=%+v", parsed)
		}
	})

	// 3. 小幅超出现有 TMDB 集数余量的新更集（E262）放行
	t.Run("新更集E262小幅超出260集余量放行", func(t *testing.T) {
		tor := domain.TorrentInfo{
			Title:       "Example Star 2021 E262 2160p WEB-DL H265 AAC-DemoGroup",
			Description: "示例长篇动画 第4季 总第262集 *4K版*",
		}
		parsed := metainfo.ParseTitle(tor.Title, tor.Description)
		if !matchesExpectedMediaChecked(tor, parsed, longAnime, false) {
			t.Fatalf("新更集 E262 落在单季长篇新更余量内应放行")
		}
	})

	// 4. 跨多年无季号绝对集号新更集（2025 E255）放行；但老剧(2015 E255)和翻拍首集(2025 S01E01)仍拦截
	t.Run("跨年无季号绝对集号放行与异年老剧翻拍拦截", func(t *testing.T) {
		ongoingTor := domain.TorrentInfo{
			Title:       "Example Star 2025 E255 2160p WEB-DL H265 AAC-DemoGroup",
			Description: "示例长篇动画 总第255集",
		}
		if !matchesExpectedMediaChecked(ongoingTor, metainfo.ParseTitle(ongoingTor.Title, ongoingTor.Description), longAnime, false) {
			t.Fatalf("2020 开播的 260 集长篇连载在 2025 年发布的 E255 应放行")
		}

		oldShowTor := domain.TorrentInfo{
			Title:       "Example Star 2015 E255 1080p WEB-DL H264-DemoGroup",
			Description: "示例长篇动画 总第255集",
		}
		if matchesExpectedMediaChecked(oldShowTor, metainfo.ParseTitle(oldShowTor.Title, oldShowTor.Description), longAnime, false) {
			t.Fatalf("早于首播年 5 年的 2015 同名老剧必须拦截")
		}

		remakeEp1Tor := domain.TorrentInfo{
			Title:       "Example.Star.2025.S01E01.1080p.WEB-DL.H265-DemoGroup",
			Description: "示例长篇动画 第1季 第1集",
		}
		if matchesExpectedMediaChecked(remakeEp1Tor, metainfo.ParseTitle(remakeEp1Tor.Title, remakeEp1Tor.Description), longAnime, false) {
			t.Fatalf("2025 年 S01E01 无绝对集号强信号应按首季异年拦截防翻拍撞车")
		}
	})

	// 5. 单季 260 集长篇连载遇到极端越界集号（E999）与远超余量的分季越界集号（S04E400）仍拦截
	t.Run("极端越界集号E999与超余量S04E400仍拦截", func(t *testing.T) {
		extremeTor := domain.TorrentInfo{
			Title:       "Example Star 2021 E999 2160p WEB-DL H265 AAC-DemoGroup",
			Description: "示例长篇动画 第4季 总第999集",
		}
		if matchesExpectedMediaChecked(extremeTor, metainfo.ParseTitle(extremeTor.Title, extremeTor.Description), longAnime, false) {
			t.Fatalf("极端越界集号 E999 必须被拦截")
		}

		overSlackParsed := &domain.ParsedMedia{
			Type:         domain.MediaTypeTV,
			Title:        "Example Star",
			ENName:       "Example Star",
			Year:         "2025",
			BeginSeason:  intPtr(4),
			BeginEpisode: intPtr(400),
		}
		if matchesExpectedMediaChecked(domain.TorrentInfo{Title: "Example.Star.S04E400.2025"}, overSlackParsed, longAnime, false) {
			t.Fatalf("分季 S04E400 远超单季 260 集新更余量上限应被拦截")
		}
	})

	// 6. 单季长篇整季包：同片名+年份合理放行；跨作品蹭副标题或老剧早年季包拦截
	t.Run("单季长篇整季包安全放行与跨作品拦截", func(t *testing.T) {
		validPackTor := domain.TorrentInfo{
			Title:       "Example.Star.S04.Complete.2024.2160p.WEB-DL.H265-DemoGroup",
			Description: "示例长篇动画 第4季 全52集",
		}
		if !matchesExpectedMediaChecked(validPackTor, metainfo.ParseTitle(validPackTor.Title, validPackTor.Description), longAnime, false) {
			t.Fatalf("同片名且年份合理的单季长篇第4季合集包应放行")
		}

		oldPackParsed := &domain.ParsedMedia{
			Type:        domain.MediaTypeTV,
			Title:       "Example Star",
			ENName:      "Example Star",
			Year:        "2018",
			BeginSeason: intPtr(4),
		}
		if matchesExpectedMediaChecked(domain.TorrentInfo{Title: "Example.Star.S04.Complete.2018"}, oldPackParsed, longAnime, false) {
			t.Fatalf("早于目标首播年的 2018 第4季合集包必须拦截")
		}

		crossWorkPackParsed := &domain.ParsedMedia{
			Type:           domain.MediaTypeTV,
			Title:          "Unrelated Chronicle",
			ENName:         "Unrelated Chronicle",
			SubtitleCNName: "示例长篇动画",
			Year:           "2024",
			BeginSeason:    intPtr(4),
		}
		crossWorkPackTor := domain.TorrentInfo{
			Title:       "Unrelated.Chronicle.S04.Complete.2024.1080p.WEB-DL-DemoGroup",
			Description: "无关作品 / 示例长篇动画联动 第4季",
		}
		if matchesExpectedMediaChecked(crossWorkPackTor, crossWorkPackParsed, longAnime, false) {
			t.Fatalf("主标题不匹配、仅靠副标题蹭名的跨作品第4季合集包必须拦截")
		}
	})

	// 7. 仅通过 Seasons 映射（NumberOfSeasons/NumberOfEpisodes 为 0）同样准确识别单季长篇
	t.Run("仅Seasons映射推导单季260集长篇", func(t *testing.T) {
		seasonsOnly := &domain.MediaInfo{
			Type:    domain.MediaTypeTV,
			Title:   "示例长篇动画",
			EnTitle: "Example Star",
			Year:    "2020",
			Seasons: map[int][]int{
				0: {1, 2, 3},
				1: makeEpisodeRange(260),
			},
		}
		tor := domain.TorrentInfo{
			Title:       "Example Star 2021 E255 2160p WEB-DL H265 AAC-DemoGroup",
			Description: "示例长篇动画 第4季 总第255集",
		}
		if !matchesExpectedMediaChecked(tor, metainfo.ParseTitle(tor.Title, tor.Description), seasonsOnly, false) {
			t.Fatalf("仅填充 Seasons={0:..., 1:1..260} 时亦应识别为单季长篇并放行 E255")
		}
	})
}

func TestIssue281_ShortAndMultiSeasonAntiCollisionGuardrailsPreserved(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	short12 := &domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		Title:            "示例短剧十二",
		EnTitle:          "Short Drama",
		Year:             "2024",
		NumberOfSeasons:  1,
		NumberOfEpisodes: 12,
		Seasons:          map[int][]int{1: makeEpisodeRange(12)},
	}
	short24 := &domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		Title:            "示例短剧二四",
		EnTitle:          "Short Drama",
		Year:             "2024",
		NumberOfSeasons:  1,
		NumberOfEpisodes: 24,
		Seasons:          map[int][]int{1: makeEpisodeRange(24)},
	}
	regular40 := &domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		Title:            "示例常规剧四十",
		EnTitle:          "Regular Drama",
		Year:             "2024",
		NumberOfSeasons:  1,
		NumberOfEpisodes: 40,
		Seasons:          map[int][]int{1: makeEpisodeRange(40)},
	}
	twoSeason24 := &domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		Title:            "示例双季剧",
		EnTitle:          "Dual Season Show",
		Year:             "2024",
		NumberOfSeasons:  2,
		NumberOfEpisodes: 24,
		Seasons: map[int][]int{
			1: makeEpisodeRange(12),
			2: makeEpisodeRange(12),
		},
	}

	cases := []struct {
		name      string
		media     *domain.MediaInfo
		tor       domain.TorrentInfo
		parsed    *domain.ParsedMedia
		wantAllow bool
	}{
		{
			name:  "1季12集短剧拦截S04E05",
			media: short12,
			tor:   domain.TorrentInfo{Title: "Short.Drama.S04E05.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Short Drama", ENName: "Short Drama",
				Year: "2024", BeginSeason: intPtr(4), BeginEpisode: intPtr(5),
			},
			wantAllow: false,
		},
		{
			name:  "1季12集短剧拦截S08E01",
			media: short12,
			tor:   domain.TorrentInfo{Title: "Short.Drama.S08E01.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Short Drama", ENName: "Short Drama",
				Year: "2024", BeginSeason: intPtr(8), BeginEpisode: intPtr(1),
			},
			wantAllow: false,
		},
		{
			name:  "1季12集短剧拦截S01E150",
			media: short12,
			tor:   domain.TorrentInfo{Title: "Short.Drama.S01E150.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Short Drama", ENName: "Short Drama",
				Year: "2024", BeginSeason: intPtr(1), BeginEpisode: intPtr(150),
			},
			wantAllow: false,
		},
		{
			name:  "1季24集短剧拦截S04E05",
			media: short24,
			tor:   domain.TorrentInfo{Title: "Short.Drama.S04E05.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Short Drama", ENName: "Short Drama",
				Year: "2024", BeginSeason: intPtr(4), BeginEpisode: intPtr(5),
			},
			wantAllow: false,
		},
		{
			name:  "1季24集短剧拦截S08E01",
			media: short24,
			tor:   domain.TorrentInfo{Title: "Short.Drama.S08E01.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Short Drama", ENName: "Short Drama",
				Year: "2024", BeginSeason: intPtr(8), BeginEpisode: intPtr(1),
			},
			wantAllow: false,
		},
		{
			name:  "1季24集短剧拦截S01E150",
			media: short24,
			tor:   domain.TorrentInfo{Title: "Short.Drama.S01E150.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Short Drama", ENName: "Short Drama",
				Year: "2024", BeginSeason: intPtr(1), BeginEpisode: intPtr(150),
			},
			wantAllow: false,
		},
		{
			name:  "1季40集常规剧拦截同名多季剧S04E05",
			media: regular40,
			tor:   domain.TorrentInfo{Title: "Regular.Drama.S04E05.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Regular Drama", ENName: "Regular Drama",
				Year: "2024", BeginSeason: intPtr(4), BeginEpisode: intPtr(5),
			},
			wantAllow: false,
		},
		{
			name:  "1季40集常规剧拦截同名多季剧S04整季包",
			media: regular40,
			tor:   domain.TorrentInfo{Title: "Regular.Drama.S04.Complete.2024.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Regular Drama", ENName: "Regular Drama",
				Year: "2024", BeginSeason: intPtr(4),
			},
			wantAllow: false,
		},
		{
			name:  "2季24集普通剧集拦截S05E03",
			media: twoSeason24,
			tor:   domain.TorrentInfo{Title: "Dual.Season.Show.S05E03.2025.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Dual Season Show", ENName: "Dual Season Show",
				Year: "2025", BeginSeason: intPtr(5), BeginEpisode: intPtr(3),
			},
			wantAllow: false,
		},
		{
			name:  "2季24集普通剧集保留S03E01的+1续季容错",
			media: twoSeason24,
			tor:   domain.TorrentInfo{Title: "Dual.Season.Show.S03E01.2025.1080p.WEB-DL-DemoGroup"},
			parsed: &domain.ParsedMedia{
				Type: domain.MediaTypeTV, Title: "Dual Season Show", ENName: "Dual Season Show",
				Year: "2025", BeginSeason: intPtr(3), BeginEpisode: intPtr(1),
			},
			wantAllow: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := matchesExpectedMediaChecked(tc.tor, tc.parsed, tc.media, false)
			if got != tc.wantAllow {
				t.Fatalf("matchesExpectedMediaChecked() = %v, want %v", got, tc.wantAllow)
			}
		})
	}
}

func TestIssue281_EndToEndSearchByMediaBatchAndRequireSeasonS01(t *testing.T) {
	ctx := context.Background()
	longAnime := issue281LongAnimeMedia()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	var torrents []domain.TorrentInfo
	// 1. 批量模拟第4季总第241~262集（共 22 条，含超出 TMDB 260 集的 261/262）
	for ep := 241; ep <= 262; ep++ {
		torrents = append(torrents, domain.TorrentInfo{
			Title:       fmt.Sprintf("Example Star 2021 E%d 2160p WEB-DL H265 AAC-DemoGroup", ep),
			Description: fmt.Sprintf("示例长篇动画 第4季 总第%d集 *4K版*", ep),
			Enclosure:   fmt.Sprintf("https://demo.example.test/download.php?id=%d", 1000+ep),
			Seeders:     20,
		})
	}
	// 2. 补充第1季合集包、第4季合集包、分季重置小集号 S04E05、极端越界 E999 与无关作品
	torrents = append(torrents,
		domain.TorrentInfo{
			Title:       "Example.Star.S01.Complete.2020.2160p.WEB-DL.H265-DemoGroup",
			Description: "示例长篇动画 第1季 全集",
			Enclosure:   "https://demo.example.test/download.php?id=2001",
			Seeders:     30,
		},
		domain.TorrentInfo{
			Title:       "Example.Star.S04.Complete.2024.2160p.WEB-DL.H265-DemoGroup",
			Description: "示例长篇动画 第4季 全集",
			Enclosure:   "https://demo.example.test/download.php?id=2002",
			Seeders:     25,
		},
		domain.TorrentInfo{
			Title:       "Example.Star.S04E05.2024.2160p.WEB-DL.H265-DemoGroup",
			Description: "示例长篇动画 第4季 第5集",
			Enclosure:   "https://demo.example.test/download.php?id=2003",
			Seeders:     15,
		},
		domain.TorrentInfo{
			Title:       "Example Star 2021 E999 2160p WEB-DL H265 AAC-DemoGroup",
			Description: "示例长篇动画 第4季 总第999集",
			Enclosure:   "https://demo.example.test/download.php?id=2004",
			Seeders:     10,
		},
		domain.TorrentInfo{
			Title:       "Completely.Different.Show.S04E05.2024.1080p.WEB-DL-DemoGroup",
			Description: "完全无关的剧集 第4季 第5集",
			Enclosure:   "https://demo.example.test/download.php?id=2005",
			Seeders:     10,
		},
	)

	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&bug226FuncAdapter{
		name: "demo-tracker",
		fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			return SpiderResult{PageSize: 100, Torrents: torrents}, nil
		},
	})
	site := &ResolvedSite{
		Def:     SiteDefinition{Name: "DemoSite", Domain: "demo.example.test", Schema: "demo-tracker"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "DemoSite", Domain: "demo.example.test"},
	}

	// 场景 A：不限定 season 的带媒体上下文搜索（对应 UI 点选媒体芯片触发 /api/v1/search/media/tmdb:...）
	engineA := NewSearchEngine(spiders, nil)
	itemsA := engineA.Search(ctx, SearchRequest{
		Keywords:      []string{"示例长篇动画", "Example Star"},
		MediaType:     domain.MediaTypeTV,
		Sites:         []*ResolvedSite{site},
		DisableFilter: true,
		ExpectedMedia: longAnime,
		Recognizer:    rec,
	}, nil)
	// 期望：22 条 E241-E262 + S01 整季包 + S04 整季包 + S04E05 = 25 条全部保留；E999 与无关剧集被淘汰
	if len(itemsA) != 25 {
		t.Fatalf("带媒体上下文搜索期望保留 25 条（不再误杀第4季单集），实际=%d", len(itemsA))
	}

	// 场景 B：限定 RequireSeason=1（对应按 S01 搜索或订阅 S01 缺失集 [255, 262]）
	s1 := 1
	engineB := NewSearchEngine(spiders, nil)
	itemsB := engineB.Search(ctx, SearchRequest{
		Keywords:        []string{"示例长篇动画", "Example Star"},
		MediaType:       domain.MediaTypeTV,
		Sites:           []*ResolvedSite{site},
		DisableFilter:   true,
		RequireSeason:   &s1,
		RequireEpisodes: []int{255, 262},
		ExpectedMedia:   longAnime,
		Recognizer:      rec,
	}, nil)
	// 期望：22 条绝对集号 E241-E262 + 1 条 S01 整季包 = 23 条；
	// S04 整季包与分季重置小集号 S04E05（无「总第」绝对集号信号）必须被 RequireSeason=1 拦截，防止污染 S01！
	if len(itemsB) != 23 {
		t.Fatalf("RequireSeason=1 搜索期望保留 23 条（22条绝对集号 + S01包，拦截 S04包/S04E05/E999），实际=%d", len(itemsB))
	}
	found255, found262 := false, false
	for _, it := range itemsB {
		if it.Torrent.Title == "Example.Star.S04.Complete.2024.2160p.WEB-DL.H265-DemoGroup" {
			t.Fatalf("RequireSeason=1 不应放行无集号的 S04 整季包")
		}
		if it.Torrent.Title == "Example.Star.S04E05.2024.2160p.WEB-DL.H265-DemoGroup" {
			t.Fatalf("RequireSeason=1 不应放行分季重置小集号 S04E05")
		}
		if it.Parsed != nil && it.Parsed.BeginEpisode != nil {
			if *it.Parsed.BeginEpisode == 255 {
				found255 = true
			}
			if *it.Parsed.BeginEpisode == 262 {
				found262 = true
			}
		}
	}
	if !found255 || !found262 {
		t.Fatalf("RequireSeason=1 必须命中目标绝对集号 E255 与 E262，实际 found255=%v found262=%v", found255, found262)
	}
}
