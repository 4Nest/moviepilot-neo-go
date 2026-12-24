package indexer

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type dedupSeasonFuncAdapter struct {
	name string
	fn   func(ctx context.Context, site *ResolvedSite, keyword string, mtype domain.MediaType, category string, page int) (SpiderResult, error)
}

func (a *dedupSeasonFuncAdapter) Name() string  { return a.name }
func (a *dedupSeasonFuncAdapter) PageSize() int { return 50 }
func (a *dedupSeasonFuncAdapter) Supports(site *ResolvedSite) bool {
	return site != nil && site.Def.Schema == a.name
}
func (a *dedupSeasonFuncAdapter) Search(ctx context.Context, site *ResolvedSite, keyword string, mtype domain.MediaType, category string, page int) (SpiderResult, error) {
	return a.fn(ctx, site, keyword, mtype, category, page)
}

type dedupFreeFilter struct {
	requireFree bool
}

func (f dedupFreeFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, tor *domain.TorrentInfo) (*domain.FilterDecision, error) {
	if f.requireFree && tor != nil && tor.DownloadVolumeFactor != 0 {
		return &domain.FilterDecision{
			Passed:       false,
			RejectReason: "仅限免费种",
			TierCount:    1,
		}, nil
	}
	return &domain.FilterDecision{
		Passed:          true,
		TierCount:       1,
		TierIndex:       0,
		EncodedPriority: 2500,
	}, nil
}

type seasonEarlyStopStubRecognizer struct{}

var (
	reSeasonEarlyStopSE     = regexp.MustCompile(`(?i)S(\d{2})E(\d{2})`)
	reSeasonEarlyStopBareEp = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])E(\d{2})(?:$|[^A-Z0-9])`)
)

func (seasonEarlyStopStubRecognizer) Parse(_ context.Context, title, subtitle string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	pm := &domain.ParsedMedia{
		OrgString:    title,
		Subtitle:     subtitle,
		Title:        "星辰物语",
		ENName:       "Starlight Chronicles",
		Type:         domain.MediaTypeTV,
		ResourcePix:  "1080p",
		ResourceType: "WEB-DL",
	}
	if m := reSeasonEarlyStopSE.FindStringSubmatch(title); len(m) == 3 {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		pm.BeginSeason = &s
		pm.EndSeason = &s
		pm.BeginEpisode = &e
		pm.EndEpisode = &e
		pm.EpisodeList = []int{e}
	} else if m := reSeasonEarlyStopBareEp.FindStringSubmatch(title); len(m) == 2 {
		// 无季号单集（如 星辰物语.E01.1080p.WEB-DL），BeginSeason 保持 nil
		e, _ := strconv.Atoi(m[1])
		pm.BeginEpisode = &e
		pm.EndEpisode = &e
		pm.EpisodeList = []int{e}
	}
	return pm, nil
}

func (r seasonEarlyStopStubRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		pm, err := r.Parse(ctx, it.Title, it.Subtitle, it.Labels, it.IsFile)
		if err != nil {
			return nil, err
		}
		out[i] = pm
	}
	return out, nil
}

type seasonlessRemapToS2Hook struct{}

func (seasonlessRemapToS2Hook) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	var results []domain.EpisodeRemapItemResult
	for _, it := range in.Items {
		if strings.Contains(it.Title, "E13") {
			results = append(results, domain.EpisodeRemapItemResult{
				Index:   it.Index,
				Updated: true,
				Source:  "RemapSeasonlessTest",
				Segments: []domain.EpisodeRemapSegment{
					{Season: 2, Episodes: []int{1}},
				},
			})
		}
	}
	return domain.EpisodeRemapHookResult{Results: results}
}

func assertLogIntField(t *testing.T, fields map[string]any, key string, want int) {
	t.Helper()
	raw, ok := fields[key]
	if !ok {
		t.Fatalf("日志缺少字段 %q: %+v", key, fields)
	}
	var got int
	switch v := raw.(type) {
	case int:
		got = v
	case int64:
		got = int(v)
	case float64:
		got = int(v)
	default:
		t.Fatalf("日志字段 %q 类型异常: %T (%v)", key, raw, raw)
	}
	if got != want {
		t.Fatalf("日志字段 %q = %d, want %d", key, got, want)
	}
}

// TestCrossSiteDedup_PassingFreeReplacesRejectedNonFreeDeterministic 验证跨站同 InfoHash 聚合去重：
// 被 L1 拒绝的非免费站先完成占位后，后到达的他站通过 L1 的免费副本应择优替换原槽位，
// 最终仅返回 1 条且为免费通过副本，同时正确递减 l1_filtered 并保持 dup_skipped 准确。
func TestCrossSiteDedup_PassingFreeReplacesRejectedNonFreeDeterministic(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	spiders := NewSpiderRegistry(nil, nil)
	eng := NewSearchEngine(spiders, NewSiteHealthSentinel(nil))
	eng.SetLogger(logMgr.Logger(domain.ScopeSearch))

	siteA := &ResolvedSite{
		Def:     SiteDefinition{ID: "dedup-site-a", Name: "SiteA", Domain: "site-a.example", URL: "https://site-a.example/", Schema: "dedup-site-a"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "SiteA", Domain: "site-a.example", IsActive: true, Timeout: 5},
	}
	siteB := &ResolvedSite{
		Def:     SiteDefinition{ID: "dedup-site-b", Name: "SiteB", Domain: "site-b.example", URL: "https://site-b.example/", Schema: "dedup-site-b"},
		Runtime: RuntimeSiteConfig{ID: 2, Name: "SiteB", Domain: "site-b.example", IsActive: true, Timeout: 5},
	}

	const sharedHash = "deadbeef00112233445566778899aabbccddeeff"
	releaseB := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseB) }) }
	defer release()

	// SiteA：非免费（1.0x，被 L1 拒绝），立即返回
	spiders.register(&dedupSeasonFuncAdapter{
		name: "dedup-site-a",
		fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			return SpiderResult{
				PageSize: 50,
				Torrents: []domain.TorrentInfo{
					{
						SiteID:               1,
						SiteName:             "SiteA",
						SiteDomain:           "site-a.example",
						Title:                "Sample.Movie.2026.2160p.WEB-DL.H265-DEMO",
						InfoHash:             sharedHash,
						Enclosure:            "https://site-a.example/dl/1",
						Size:                 4 << 30,
						DownloadVolumeFactor: 1.0,
						Seeders:              30,
					},
				},
			}, nil
		},
	})

	// SiteB：同 InfoHash 免费种（0.0x，通过 L1），确定性等待 SiteA 完成记录后再返回
	spiders.register(&dedupSeasonFuncAdapter{
		name: "dedup-site-b",
		fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			select {
			case <-releaseB:
			case <-ctx.Done():
				return SpiderResult{}, ctx.Err()
			}
			return SpiderResult{
				PageSize: 50,
				Torrents: []domain.TorrentInfo{
					{
						SiteID:               2,
						SiteName:             "SiteB",
						SiteDomain:           "site-b.example",
						Title:                "Sample.Movie.2026.2160p.WEB-DL.H265-DEMO",
						InfoHash:             sharedHash,
						Enclosure:            "https://site-b.example/dl/1",
						Size:                 4 << 30,
						Freeleech:            "免费",
						DownloadVolumeFactor: 0.0,
						Seeders:              20,
					},
				},
			}, nil
		},
	})

	items := eng.Search(context.Background(), SearchRequest{
		Keywords:          []string{"Sample Movie"},
		MediaType:         domain.MediaTypeMovie,
		Sites:             []*ResolvedSite{siteA, siteB},
		Filter:            dedupFreeFilter{requireFree: true},
		FilterProfileName: "free-only",
		MaxPagesPerSite:   1,
		MaxConcurrency:    2,
	}, func(ev SearchSSEEvent) {
		if ev.Event == SSEEventProgress && ev.Site == "site-a.example" {
			release()
		}
	})

	if len(items) != 1 {
		t.Fatalf("跨站同 InfoHash 去重后应保留 1 条最优代表，实际=%d", len(items))
	}
	got := items[0]
	if got.Torrent.SiteName != "SiteB" {
		t.Fatalf("应由 L1 通过的免费站 SiteB 替换 SiteA，实际保留=%s", got.Torrent.SiteName)
	}
	if got.Decision == nil || !got.Decision.Passed {
		t.Fatalf("最终保留代表必须通过 L1 过滤，实际 decision=%+v", got.Decision)
	}
	if got.Torrent.DownloadVolumeFactor != 0 {
		t.Fatalf("最终保留代表应为免费种 (0.0x)，实际=%v", got.Torrent.DownloadVolumeFactor)
	}

	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	foundSummary := false
	for _, rec := range qRes.Items {
		if strings.Contains(rec.Message, "多站聚合搜索完成") {
			foundSummary = true
			assertLogIntField(t, rec.Fields, "count", 1)
			assertLogIntField(t, rec.Fields, "passed", 1)
			assertLogIntField(t, rec.Fields, "l1_filtered", 0)
			assertLogIntField(t, rec.Fields, "dup_skipped", 1)
			assertLogIntField(t, rec.Fields, "raw_count", 2)
		}
	}
	if !foundSummary {
		t.Fatalf("未找到搜索汇总日志，items=%+v", qRes.Items)
	}
}

// TestCrossSiteDedup_PreferFreeAndHigherSeedersAndSSEReplaceSync 验证：
// 1. 双站均通过 L1 且相同优先级时，后到达的免费站（0.0x）替换先到达的非免费站（1.0x）；
//    若旧槽位已先通过 SSE append 发出，最终 replace 事件应下发最新 Items 同步前端；
// 2. DisableFilter=true（订阅搜索路径）时，同样按免费度（0.0x > 0.5x > 1.0x）与做种数择优，且劣质副本后到不会反向覆盖。
func TestCrossSiteDedup_PreferFreeAndHigherSeedersAndSSEReplaceSync(t *testing.T) {
	t.Run("both_pass_free_replaces_nonfree_and_syncs_flushed_sse", func(t *testing.T) {
		const sharedHash = "11223344556677889900aabbccddeeff00112233"
		spiders := NewSpiderRegistry(nil, nil)
		eng := NewSearchEngine(spiders, nil)

		releaseB := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseB) }) }
		defer release()

		spiders.register(&dedupSeasonFuncAdapter{
			name: "dedup-pass-a",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteID:               1,
							SiteName:             "NonFreePassA",
							SiteDomain:           "nonfree-a.example",
							Title:                "Dune.Sample.2026.2160p.WEB-DL.H265-DEMO",
							InfoHash:             sharedHash,
							Enclosure:            "https://nonfree-a.example/dl/1",
							DownloadVolumeFactor: 1.0,
							Seeders:              80,
						},
					},
				}, nil
			},
		})
		spiders.register(&dedupSeasonFuncAdapter{
			name: "dedup-pass-b",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				select {
				case <-releaseB:
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteID:               2,
							SiteName:             "FreePassB",
							SiteDomain:           "free-b.example",
							Title:                "Dune.Sample.2026.2160p.WEB-DL.H265-DEMO",
							InfoHash:             sharedHash,
							Enclosure:            "https://free-b.example/dl/1",
							Freeleech:            "免费",
							DownloadVolumeFactor: 0.0,
							Seeders:              20,
						},
					},
				}, nil
			},
		})

		siteA := &ResolvedSite{
			Def:     SiteDefinition{ID: "dedup-pass-a", Name: "NonFreePassA", Domain: "nonfree-a.example", Schema: "dedup-pass-a"},
			Runtime: RuntimeSiteConfig{ID: 1, Name: "NonFreePassA", Domain: "nonfree-a.example", IsActive: true, Timeout: 5},
		}
		siteB := &ResolvedSite{
			Def:     SiteDefinition{ID: "dedup-pass-b", Name: "FreePassB", Domain: "free-b.example", Schema: "dedup-pass-b"},
			Runtime: RuntimeSiteConfig{ID: 2, Name: "FreePassB", Domain: "free-b.example", IsActive: true, Timeout: 5},
		}

		var (
			appended      []SearchResultItem
			replaceEvent  *SearchSSEEvent
		)
		items := eng.Search(context.Background(), SearchRequest{
			Keywords:        []string{"Dune Sample"},
			MediaType:       domain.MediaTypeMovie,
			Sites:           []*ResolvedSite{siteA, siteB},
			Filter:          dedupFreeFilter{requireFree: false},
			MaxPagesPerSite: 1,
			MaxConcurrency:  2,
			FlushBatchSize:  1, // 确保 SiteA 完成后立刻通过 SSE append 发出
			FlushInterval:   5 * time.Millisecond,
		}, func(ev SearchSSEEvent) {
			switch ev.Event {
			case SSEEventAppend:
				appended = append(appended, ev.Items...)
			case SSEEventProgress:
				if ev.Site == "nonfree-a.example" {
					release()
				}
			case SSEEventReplace:
				cp := ev
				replaceEvent = &cp
			}
		})

		if len(items) != 1 || items[0].Torrent.SiteName != "FreePassB" || items[0].Torrent.DownloadVolumeFactor != 0 {
			t.Fatalf("双站均通过时应择优保留免费站 FreePassB (0.0x)，实际=%+v", items)
		}
		if len(appended) != 1 || appended[0].Torrent.SiteName != "NonFreePassA" {
			t.Fatalf("预期 SiteA 先被 append 发出，实际 appended=%+v", appended)
		}
		if replaceEvent == nil || len(replaceEvent.Items) != 1 || len(replaceEvent.Order) != 0 {
			t.Fatalf("已 flush 槽位被替换后，replace 应下发完整 Items 而非旧 Order，实际=%+v", replaceEvent)
		}
		if replaceEvent.Items[0].Torrent.SiteName != "FreePassB" {
			t.Fatalf("replace.Items 应同步为替换后的 FreePassB，实际=%s", replaceEvent.Items[0].Torrent.SiteName)
		}
	})

	t.Run("disable_filter_prefers_lower_volume_factor_and_higher_seeders_without_regression", func(t *testing.T) {
		const sharedHash = "22334455667788990011aabbccddeeff00112233"
		spiders := NewSpiderRegistry(nil, nil)
		eng := NewSearchEngine(spiders, nil)

		releaseHalf := make(chan struct{})
		releaseFree := make(chan struct{})
		releaseWorse := make(chan struct{})
		var onceHalf, onceFree, onceWorse sync.Once
		defer func() {
			onceHalf.Do(func() { close(releaseHalf) })
			onceFree.Do(func() { close(releaseFree) })
			onceWorse.Do(func() { close(releaseWorse) })
		}()

		spiders.register(&dedupSeasonFuncAdapter{
			name: "df-nonfree",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				return SpiderResult{PageSize: 50, Torrents: []domain.TorrentInfo{{
					SiteID: 1, SiteName: "NonFree1", SiteDomain: "s1.example", Title: "Show.S01E01.1080p", InfoHash: sharedHash,
					Enclosure: "https://s1.example/dl/1", DownloadVolumeFactor: 1.0, Seeders: 100,
				}}}, nil
			},
		})
		spiders.register(&dedupSeasonFuncAdapter{
			name: "df-half",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				select {
				case <-releaseHalf:
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
				return SpiderResult{PageSize: 50, Torrents: []domain.TorrentInfo{{
					SiteID: 2, SiteName: "HalfFree2", SiteDomain: "s2.example", Title: "Show.S01E01.1080p", InfoHash: sharedHash,
					Enclosure: "https://s2.example/dl/1", DownloadVolumeFactor: 0.5, Seeders: 50,
				}}}, nil
			},
		})
		spiders.register(&dedupSeasonFuncAdapter{
			name: "df-free-high-seed",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				select {
				case <-releaseFree:
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
				return SpiderResult{PageSize: 50, Torrents: []domain.TorrentInfo{{
					SiteID: 3, SiteName: "FreeHighSeed3", SiteDomain: "s3.example", Title: "Show.S01E01.1080p", InfoHash: sharedHash,
					Enclosure: "https://s3.example/dl/1", DownloadVolumeFactor: 0.0, Seeders: 40,
				}}}, nil
			},
		})
		spiders.register(&dedupSeasonFuncAdapter{
			name: "df-free-low-seed",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				select {
				case <-releaseWorse:
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
				return SpiderResult{PageSize: 50, Torrents: []domain.TorrentInfo{{
					SiteID: 4, SiteName: "FreeLowSeed4", SiteDomain: "s4.example", Title: "Show.S01E01.1080p", InfoHash: sharedHash,
					Enclosure: "https://s4.example/dl/1", DownloadVolumeFactor: 0.0, Seeders: 10,
				}}}, nil
			},
		})

		sites := []*ResolvedSite{
			{Def: SiteDefinition{ID: "df-nonfree", Name: "NonFree1", Domain: "s1.example", Schema: "df-nonfree"}, Runtime: RuntimeSiteConfig{ID: 1, Timeout: 5}},
			{Def: SiteDefinition{ID: "df-half", Name: "HalfFree2", Domain: "s2.example", Schema: "df-half"}, Runtime: RuntimeSiteConfig{ID: 2, Timeout: 5}},
			{Def: SiteDefinition{ID: "df-free-high-seed", Name: "FreeHighSeed3", Domain: "s3.example", Schema: "df-free-high-seed"}, Runtime: RuntimeSiteConfig{ID: 3, Timeout: 5}},
			{Def: SiteDefinition{ID: "df-free-low-seed", Name: "FreeLowSeed4", Domain: "s4.example", Schema: "df-free-low-seed"}, Runtime: RuntimeSiteConfig{ID: 4, Timeout: 5}},
		}

		items := eng.Search(context.Background(), SearchRequest{
			Keywords:        []string{"Show"},
			MediaType:       domain.MediaTypeTV,
			Sites:           sites,
			DisableFilter:   true,
			MaxPagesPerSite: 1,
			MaxConcurrency:  4,
		}, func(ev SearchSSEEvent) {
			if ev.Event != SSEEventProgress {
				return
			}
			switch ev.Site {
			case "s1.example":
				onceHalf.Do(func() { close(releaseHalf) })
			case "s2.example":
				onceFree.Do(func() { close(releaseFree) })
			case "s3.example":
				onceWorse.Do(func() { close(releaseWorse) })
			}
		})

		if len(items) != 1 || items[0].Torrent.SiteName != "FreeHighSeed3" {
			t.Fatalf("应按免费度与做种数保留 FreeHighSeed3 且不被低做种 FreeLowSeed4 覆盖，实际=%+v", items)
		}
	})
}

// TestSeason2EarlyStop_SeasonlessCandidateDoesNotTriggerEarlyStop 验证：
// RequireSeason >= 2 且设置 RequireEpisodes 时，首关键词返回的无季号候选（BeginSeason == nil）
// 绝不会计入合格命中或 coveredRequiredEps 触发早停，搜索引擎会继续检索后续别名并命中真正的 S02E01。
func TestSeason2EarlyStop_SeasonlessCandidateDoesNotTriggerEarlyStop(t *testing.T) {
	var mu sync.Mutex
	var calledKeywords []string

	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&dedupSeasonFuncAdapter{
		name: "s2-earlystop-site",
		fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			mu.Lock()
			calledKeywords = append(calledKeywords, kw)
			mu.Unlock()
			switch kw {
			case "星辰物语":
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteID:     1,
							SiteDomain: "season-site.example",
							SiteName:   "SeasonSite",
							Title:      "星辰物语.E01.1080p.WEB-DL.H265-DEMO", // 无季号（实际第1季）
							InfoHash:   "1111111111111111111111111111111111111001",
							Seeders:    50,
						},
					},
				}, nil
			case "Starlight Chronicles":
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteID:     1,
							SiteDomain: "season-site.example",
							SiteName:   "SeasonSite",
							Title:      "Starlight.Chronicles.S02E01.1080p.WEB-DL.H265-DEMO", // 真正的 S02E01
							InfoHash:   "2222222222222222222222222222222222222002",
							Seeders:    60,
						},
					},
				}, nil
			default:
				return SpiderResult{PageSize: 50}, nil
			}
		},
	})

	site := &ResolvedSite{
		Def:     SiteDefinition{ID: "s2-earlystop-site", Name: "SeasonSite", Domain: "season-site.example", Schema: "s2-earlystop-site", Language: "zh"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "SeasonSite", Domain: "season-site.example", IsActive: true, Timeout: 5},
	}
	eng := NewSearchEngine(spiders, nil)
	s2 := 2
	items := eng.Search(context.Background(), SearchRequest{
		Keywords:        []string{"星辰物语", "Starlight Chronicles", "tt7700100"},
		MediaType:       domain.MediaTypeTV,
		Sites:           []*ResolvedSite{site},
		MaxPagesPerSite: 1,
		DisableFilter:   false,
		Filter:          dedupFreeFilter{requireFree: false},
		RequireSeason:   &s2,
		RequireEpisodes: []int{1},
		ExpectedMedia: &domain.MediaInfo{
			Type:    domain.MediaTypeTV,
			Title:   "星辰物语",
			EnTitle: "Starlight Chronicles",
			Year:    "2025",
			TMDBID:  77001,
		},
		Recognizer: seasonEarlyStopStubRecognizer{},
	}, nil)

	if len(calledKeywords) != 2 || calledKeywords[0] != "星辰物语" || calledKeywords[1] != "Starlight Chronicles" {
		t.Fatalf("无季号 E01 不应触发 S02 早停，期望依次请求中英双词并在命中 S02E01 后早停跳过 IMDb，实际=%v", calledKeywords)
	}
	foundS02E01 := false
	for _, it := range items {
		if strings.Contains(it.Torrent.Title, "S02E01") {
			foundS02E01 = true
			break
		}
	}
	if !foundS02E01 {
		t.Fatalf("结果中必须包含第二关键词命中的真正 S02E01，实际 items=%+v", items)
	}

	// 单元测试防御性核验：collectCoveredEpisodes 对 RequireSeason > 1 且无季号/S00 候选绝不计入覆盖集
	ep1 := 1
	s0 := 0
	required := map[int]struct{}{1: {}}
	covered := make(map[int]struct{})
	collectCoveredEpisodes(&domain.ParsedMedia{BeginEpisode: &ep1, EpisodeList: []int{1}}, &s2, required, covered)
	collectCoveredEpisodes(&domain.ParsedMedia{BeginSeason: &s0, BeginEpisode: &ep1, EpisodeList: []int{1}}, &s2, required, covered)
	if len(covered) != 0 {
		t.Fatalf("RequireSeason=2 时无季号与 S00 候选不应被计入 coveredRequiredEps，实际=%v", covered)
	}
}

// TestSeasonEarlyStop_Season1AndRemappedSeasonEpisodesStillWork 验证：
// 1. RequireSeason = 1 时无季号候选仍按默认 S01 正常计入早停（不误杀 S01）；
// 2. RequireSeason = 2 时经 EpisodeRemapHook 产出 RemappedSeasonEpisodes[2] 的无季号绝对集数仍正常计入早停。
func TestSeasonEarlyStop_Season1AndRemappedSeasonEpisodesStillWork(t *testing.T) {
	t.Run("season1_seasonless_still_triggers_earlystop", func(t *testing.T) {
		var calledKeywords []string
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&dedupSeasonFuncAdapter{
			name: "s1-seasonless-site",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calledKeywords = append(calledKeywords, kw)
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteID:     1,
							SiteDomain: "s1-site.example",
							SiteName:   "S1Site",
							Title:      "星辰物语.E01.1080p.WEB-DL.H265-DEMO",
							InfoHash:   "3333333333333333333333333333333333333001",
							Seeders:    40,
						},
					},
				}, nil
			},
		})

		site := &ResolvedSite{
			Def:     SiteDefinition{ID: "s1-seasonless-site", Name: "S1Site", Domain: "s1-site.example", Schema: "s1-seasonless-site", Language: "zh"},
			Runtime: RuntimeSiteConfig{ID: 1, Name: "S1Site", Domain: "s1-site.example", IsActive: true, Timeout: 5},
		}
		eng := NewSearchEngine(spiders, nil)
		s1 := 1
		items := eng.Search(context.Background(), SearchRequest{
			Keywords:        []string{"星辰物语", "Starlight Chronicles"},
			MediaType:       domain.MediaTypeTV,
			Sites:           []*ResolvedSite{site},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			RequireSeason:   &s1,
			RequireEpisodes: []int{1},
			ExpectedMedia: &domain.MediaInfo{
				Type:    domain.MediaTypeTV,
				Title:   "星辰物语",
				EnTitle: "Starlight Chronicles",
				Year:    "2025",
				TMDBID:  77001,
			},
			Recognizer: seasonEarlyStopStubRecognizer{},
		}, nil)

		if len(calledKeywords) != 1 || calledKeywords[0] != "星辰物语" {
			t.Fatalf("RequireSeason=1 时无季号 E01 仍应正常触发早停，实际请求=%v", calledKeywords)
		}
		if len(items) != 1 {
			t.Fatalf("期望返回 1 条 S01 无季号 E01 结果，实际=%d", len(items))
		}
	})

	t.Run("season2_remapped_season_episodes_still_triggers_earlystop", func(t *testing.T) {
		var calledKeywords []string
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&dedupSeasonFuncAdapter{
			name: "s2-remap-site",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calledKeywords = append(calledKeywords, kw)
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteID:     1,
							SiteDomain: "s2-remap.example",
							SiteName:   "S2RemapSite",
							Title:      "星辰物语.E13.1080p.WEB-DL.H265-DEMO", // 原始无季号，remap 映射为 S02E01
							InfoHash:   "4444444444444444444444444444444444444001",
							Seeders:    45,
						},
					},
				}, nil
			},
		})

		site := &ResolvedSite{
			Def:     SiteDefinition{ID: "s2-remap-site", Name: "S2RemapSite", Domain: "s2-remap.example", Schema: "s2-remap-site", Language: "zh"},
			Runtime: RuntimeSiteConfig{ID: 1, Name: "S2RemapSite", Domain: "s2-remap.example", IsActive: true, Timeout: 5},
		}
		eng := NewSearchEngine(spiders, nil)
		s2 := 2
		items := eng.Search(context.Background(), SearchRequest{
			Keywords:         []string{"星辰物语", "Starlight Chronicles"},
			MediaType:        domain.MediaTypeTV,
			Sites:            []*ResolvedSite{site},
			MaxPagesPerSite:  1,
			DisableFilter:    true,
			RequireSeason:    &s2,
			RequireEpisodes:  []int{1},
			EpisodeRemapHook: seasonlessRemapToS2Hook{},
			ExpectedMedia: &domain.MediaInfo{
				Type:    domain.MediaTypeTV,
				Title:   "星辰物语",
				EnTitle: "Starlight Chronicles",
				Year:    "2025",
				TMDBID:  77001,
			},
			Recognizer: seasonEarlyStopStubRecognizer{},
		}, nil)

		if len(calledKeywords) != 1 || calledKeywords[0] != "星辰物语" {
			t.Fatalf("RemappedSeasonEpisodes 显式覆盖 S02E01 时应正常早停，实际请求=%v", calledKeywords)
		}
		if len(items) != 1 || items[0].Parsed == nil || len(items[0].Parsed.RemappedSeasonEpisodes[2]) != 1 {
			t.Fatalf("期望保留 remap 后的 S02E01 结果，实际=%+v", items)
		}
	})
}
