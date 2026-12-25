package chain

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// 真实识别词（user.db systemconfig.CustomIdentifiers index 32）：
// 把字幕组连续编号 [17] 改写成 S02E17，再用 >> EP-12 偏移回落为 S02E05。
const testLuluttoLillyApplyWord = `\[Billion Meta Lab] 魔法姐妹露露莉莉 Mahou no Shimai Rurutto Riryi \[\s*(\d{1,3}) => [Billion Meta Lab] Magical Sisters LuluttoLilly S02E\1 && S02E <> \[1080P >> EP-12`

func TestApplyTransferEpisodeRemap_IdentifierOverrideSkipsPlugin(t *testing.T) {
	ctx := context.Background()
	bs, es, be := 2, 2, 5
	orig := &domain.ParsedMedia{
		OrgString:     "[Billion Meta Lab] 魔法姐妹露露莉莉 Mahou no Shimai Rurutto Riryi [17][1080P][HEVC-10bit][简繁日内封].mkv",
		Type:          domain.MediaTypeTV,
		Title:         "Magical Sisters Luluttolilly",
		BeginSeason:   &bs,
		EndSeason:     &es,
		BeginEpisode:  &be,
		EpisodeList:   []int{5},
		SeasonEpisode: "S02E05",
		ApplyWords: []string{
			testLuluttoLillyApplyWord,
			`Billion Meta Lab|\bBML\b => 亿次研同好会`,
		},
	}
	// 插件试图按"制作周期"改写成 S01E17。
	s1, e17 := 1, 17
	hook := &customRemapHookFunc{
		fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
			return domain.EpisodeRemapHookResult{Results: []domain.EpisodeRemapItemResult{{
				Index:        0,
				Updated:      true,
				Source:       "CureTMDbAnime",
				BeginSeason:  &s1,
				BeginEpisode: &e17,
			}}}
		},
	}

	got, remapped := ApplyTransferEpisodeRemap(
		ctx, hook,
		"/QBDL/AniUP/[Billion Meta Lab] 魔法姐妹露露莉莉 Mahou no Shimai Rurutto Riryi [17][1080P][HEVC-10bit][简繁日内封].mkv",
		"", orig, nil, 0, nil, "",
	)

	if remapped {
		t.Fatalf("识别词已含 >> 集号偏移干预，不应让 episode.remap 插件改写季集")
	}
	if got != orig {
		t.Fatalf("识别词已干预时必须原样返回 parsed，实际 got=%+v", got)
	}
	if got.EpisodeRemapped {
		t.Fatalf("识别词已干预时不得置位 EpisodeRemapped")
	}
	if n := hook.calls.Load(); n != 0 {
		t.Fatalf("识别词已干预时不应调用 episode.remap 插件，实际调用 %d 次", n)
	}
	if got.BeginSeason == nil || *got.BeginSeason != 2 || got.BeginEpisode == nil || *got.BeginEpisode != 5 {
		t.Fatalf("识别词结果 S02E05 必须被保留，实际 season=%v episode=%v", got.BeginSeason, got.BeginEpisode)
	}
}

func TestApplyTransferEpisodeRemap_NoIdentifierOverrideAllowsPlugin(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name       string
		applyWords []string
	}{
		{name: "无任何识别词命中", applyWords: nil},
		{name: "识别词仅做组名替换不含偏移公式", applyWords: []string{`Billion Meta Lab|\bBML\b => 亿次研同好会`}},
		{name: "识别词仅做清晰度标记归一", applyWords: []string{`1080P => 1080p`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bs, es, be := 2, 2, 5
			orig := &domain.ParsedMedia{
				OrgString:     "Some.Show.S02E05.1080p.mkv",
				Type:          domain.MediaTypeTV,
				Title:         "Some Show",
				BeginSeason:   &bs,
				EndSeason:     &es,
				BeginEpisode:  &be,
				EpisodeList:   []int{5},
				SeasonEpisode: "S02E05",
				ApplyWords:    tc.applyWords,
			}
			s1, e17 := 1, 17
			hook := &customRemapHookFunc{
				fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
					return domain.EpisodeRemapHookResult{Results: []domain.EpisodeRemapItemResult{{
						Index:        0,
						Updated:      true,
						Source:       "CureTMDbAnime",
						BeginSeason:  &s1,
						BeginEpisode: &e17,
					}}}
				},
			}
			got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/Some.Show.S02E05.1080p.mkv", "", orig, nil, 0, nil, "")
			if n := hook.calls.Load(); n != 1 {
				t.Fatalf("识别词未干预季集时插件应被调用一次，实际 %d 次", n)
			}
			if !remapped {
				t.Fatalf("识别词未干预季集时插件改写应生效")
			}
			if got.EpisodeRemapped != true || got.BeginSeason == nil || *got.BeginSeason != 1 || got.BeginEpisode == nil || *got.BeginEpisode != 17 {
				t.Fatalf("期望插件把范围改为 S01E17，实际 season=%v episode=%v", got.BeginSeason, got.BeginEpisode)
			}
		})
	}
}

func TestApplyTransferEpisodeRemap_NilParsedWithIdentifierWordsStillInvokes(t *testing.T) {
	ctx := context.Background()
	s2, e5 := 2, 5
	hook := &customRemapHookFunc{
		fn: func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
			return domain.EpisodeRemapHookResult{Results: []domain.EpisodeRemapItemResult{{
				Index:        0,
				Updated:      true,
				Source:       "Stub",
				BeginSeason:  &s2,
				BeginEpisode: &e5,
			}}}
		},
	}
	// parsed 为 nil 时守卫必须安全返回 false（不 panic），也不得阻断插件。
	// 插件改写后宿主照旧由 ApplyEpisodeRemap 新建 parsed，这是既有行为，不由本守卫改变。
	got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/Some.Show.S02E05.mkv", "", nil, nil, 0, nil, "")
	if n := hook.calls.Load(); n != 1 {
		t.Fatalf("parsed 为 nil 时插件应被正常调用一次，实际 %d 次", n)
	}
	if !remapped {
		t.Fatalf("parsed 为 nil 时插件改写应照旧生效")
	}
	if got == nil || got.BeginSeason == nil || *got.BeginSeason != 2 || got.BeginEpisode == nil || *got.BeginEpisode != 5 {
		t.Fatalf("期望插件结果 S02E05 生效，实际 %+v", got)
	}
}

func TestHasIdentifierEpisodeOverride(t *testing.T) {
	cases := []struct {
		name string
		in   *domain.ParsedMedia
		want bool
	}{
		{name: "nil parsed", in: nil, want: false},
		{name: "空 ApplyWords", in: &domain.ParsedMedia{}, want: false},
		{name: "仅 => 组名替换", in: &domain.ParsedMedia{ApplyWords: []string{`A => B`}}, want: false},
		{name: "含 >> 偏移", in: &domain.ParsedMedia{ApplyWords: []string{`A => B && C <> D >> EP-12`}}, want: true},
		{name: "多词其中一条含 >>", in: &domain.ParsedMedia{ApplyWords: []string{`A => B`, `X >> EP+1`}}, want: true},
		{name: "结构化显式季集干预标记", in: &domain.ParsedMedia{IdentifierSeasonEpOverride: true}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasIdentifierEpisodeOverride(tc.in); got != tc.want {
				t.Fatalf("hasIdentifierEpisodeOverride()=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestApplyTransferEpisodeRemap_ReplaceAndAnchorOverrideSkipsPlugin(t *testing.T) {
	ctx := context.Background()

	mkOverwriteHook := func() *customRemapHookFunc {
		s1, e17 := 1, 17
		return &customRemapHookFunc{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{Results: []domain.EpisodeRemapItemResult{{
					Index:        0,
					Updated:      true,
					Source:       "StubAnimeRemap",
					BeginSeason:  &s1,
					BeginEpisode: &e17,
				}}}
			},
		}
	}

	t.Run("纯=>替换词显式改写无季编号为S02E05时跳过插件", func(t *testing.T) {
		eng := metainfo.NewEngine(metainfo.ParseOptions{
			CustomIdentifiers: []string{
				`\[ExampleSub\] Magic Sisters \[\s*(\d{1,3}) => [ExampleSub] Magic Sisters S02E\1`,
			},
		})
		rawFile := "[ExampleSub] Magic Sisters [05][1080P][HEVC-10bit].mkv"
		parsed, err := eng.Parse(ctx, rawFile, "", nil, true)
		if err != nil || parsed == nil {
			t.Fatalf("解析失败: %v", err)
		}
		if parsed.BeginSeason == nil || *parsed.BeginSeason != 2 || parsed.BeginEpisode == nil || *parsed.BeginEpisode != 5 {
			t.Fatalf("期望识别词解析出 S02E05，实际 S=%v E=%v", parsed.BeginSeason, parsed.BeginEpisode)
		}

		hook := mkOverwriteHook()
		got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/"+rawFile, "", parsed, nil, 0, nil, "")
		if hook.calls.Load() != 0 || remapped || got != parsed {
			t.Fatalf("纯 => 显式季集替换应跳过 episode.remap 插件，actual calls=%d remapped=%v", hook.calls.Load(), remapped)
		}
		if got.BeginSeason == nil || *got.BeginSeason != 2 || got.BeginEpisode == nil || *got.BeginEpisode != 5 {
			t.Fatalf("应保留识别词指定的 S02E05，实际 S=%v E=%v", got.BeginSeason, got.BeginEpisode)
		}
	})

	t.Run("纯=>替换词改写既有季集或硬编码写入S02E17时跳过插件", func(t *testing.T) {
		cases := []struct {
			name     string
			rule     string
			input    string
			wantSeas int
			wantEp   int
		}{
			{name: "硬编码写入S02E17", rule: "FooBar => FooBar S02E17", input: "FooBar [1080p].mkv", wantSeas: 2, wantEp: 17},
			{name: "改写原S01E05为S02E05", rule: "S01E05 => S02E05", input: "Some.Show.S01E05.1080p.mkv", wantSeas: 2, wantEp: 5},
			{name: "改写原S02E05为S01E05", rule: "S02E05 => S01E05", input: "Some.Show.S02E05.1080p.mkv", wantSeas: 1, wantEp: 5},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				eng := metainfo.NewEngine(metainfo.ParseOptions{CustomIdentifiers: []string{tc.rule}})
				parsed, err := eng.Parse(ctx, tc.input, "", nil, true)
				if err != nil || parsed == nil {
					t.Fatalf("解析失败: %v", err)
				}
				hook := mkOverwriteHook()
				got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/"+tc.input, "", parsed, &domain.MediaInfo{Type: domain.MediaTypeTV}, 0, nil, "")
				if hook.calls.Load() != 0 || remapped {
					t.Fatalf("期望跳过 episode.remap 插件，actual calls=%d remapped=%v", hook.calls.Load(), remapped)
				}
				if got.BeginSeason == nil || *got.BeginSeason != tc.wantSeas || got.BeginEpisode == nil || *got.BeginEpisode != tc.wantEp {
					t.Fatalf("期望保留 S%02dE%02d，实际 S=%v E=%v", tc.wantSeas, tc.wantEp, got.BeginSeason, got.BeginEpisode)
				}
			})
		}
	})

	t.Run("显式季集锚点跳过插件而纯tmdbid锚点不阻断插件", func(t *testing.T) {
		eng := metainfo.NewEngine(metainfo.ParseOptions{})
		rawWithSE := "Some.Anime.S01E17 {[tmdbid=990321;s=2;e=5]}.mkv"
		parsedSE, err := eng.Parse(ctx, rawWithSE, "", nil, true)
		if err != nil || parsedSE == nil {
			t.Fatalf("解析失败: %v", err)
		}
		hook1 := mkOverwriteHook()
		gotSE, remappedSE := ApplyTransferEpisodeRemap(ctx, hook1, "/downloads/"+rawWithSE, "", parsedSE, nil, 0, nil, "")
		if hook1.calls.Load() != 0 || remappedSE {
			t.Fatalf("显式季集锚点应跳过插件，actual calls=%d remapped=%v", hook1.calls.Load(), remappedSE)
		}
		if gotSE.BeginSeason == nil || *gotSE.BeginSeason != 2 || gotSE.BeginEpisode == nil || *gotSE.BeginEpisode != 5 {
			t.Fatalf("应保留锚点 S02E05，实际 S=%v E=%v", gotSE.BeginSeason, gotSE.BeginEpisode)
		}

		// 仅绑定 tmdbid 而未显式指定 s=/e= 时，不应阻断 episode.remap 插件
		rawTMDBOnly := "Some.Anime.S01E13 {[tmdbid=990321]}.mkv"
		parsedTMDB, err := eng.Parse(ctx, rawTMDBOnly, "", nil, true)
		if err != nil || parsedTMDB == nil {
			t.Fatalf("解析失败: %v", err)
		}
		hook2 := mkOverwriteHook()
		gotTMDB, remappedTMDB := ApplyTransferEpisodeRemap(ctx, hook2, "/downloads/"+rawTMDBOnly, "", parsedTMDB, nil, 0, nil, "")
		if hook2.calls.Load() != 1 || !remappedTMDB || gotTMDB.BeginEpisode == nil || *gotTMDB.BeginEpisode != 17 {
			t.Fatalf("仅绑定 tmdbid 锚点不应阻断 episode.remap 插件，calls=%d remapped=%v parsed=%+v", hook2.calls.Load(), remappedTMDB, gotTMDB)
		}
	})
}

func TestSubscribeAndTorrentClassify_IdentifierOverrideSkipsEpisodeRemap(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	const offsetWord = `\[ExampleSub\] Magic Sisters \[\s*(\d{1,3}) => [ExampleSub] Magic Sisters S02E\1 && S02E <> \[1080P >> EP-12`
	sub := &SubscribeRecord{
		Name:         "Magic Sisters",
		Type:         domain.MediaTypeTV,
		TMDBID:       990322,
		Season:       2,
		TotalEpisode: 12,
		StartEpisode: 1,
		LackEpisode:  12,
		CustomWords:  offsetWord,
		State:        SubscribeStateRunning,
	}
	subID, err := subRepo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}
	sub.ID = subID

	dispatcher := &issue224StubDispatcher{}
	s1, e17 := 1, 17
	remapHook := &customRemapHookFunc{
		fn: func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
			res := make([]domain.EpisodeRemapItemResult, 0, len(in.Items))
			for _, it := range in.Items {
				res = append(res, domain.EpisodeRemapItemResult{
					Index:        it.Index,
					Updated:      true,
					Source:       "StubAnimeRemap",
					BeginSeason:  &s1,
					BeginEpisode: &e17,
				})
			}
			return domain.EpisodeRemapHookResult{Results: res}
		},
	}

	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:             subRepo,
		Dispatcher:       dispatcher,
		Recognizer:       rec,
		EpisodeRemapHook: remapHook,
	})

	torTitle := "[ExampleSub] Magic Sisters [17][1080P][HEVC-10bit]"

	// 1. RSS 批处理：命中 >> 识别词时跳过 episode.remap，保留 S02E05 并成功命中第 2 季订阅
	rssTor := domain.TorrentInfo{
		SiteID:    1,
		SiteName:  "AnimeExample",
		Title:     torTitle,
		PubDate:   "2026-12-24 20:00:00",
		TMDBID:    990322,
		InfoHash:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Enclosure: "https://tracker.example.test/override-rss.torrent",
	}
	selected, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{rssTor}, []*SubscribeRecord{sub})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
	}
	if remapHook.calls.Load() != 0 {
		t.Fatalf("RSS 批处理对命中 >> 识别词的条目不得调用 episode.remap 插件，实际 calls=%d", remapHook.calls.Load())
	}
	if selected != 1 {
		t.Fatalf("RSS 批处理应保留 S02E05 并命中第 2 季订阅，实际 selected=%d", selected)
	}

	// 2. 订阅主动搜索执行（executeSubscribeSearchWithOpts）：命中识别词的条目同样跳过 episode.remap
	searchTor := domain.TorrentInfo{
		SiteID:    1,
		SiteName:  "AnimeExample",
		Title:     "[ExampleSub] Magic Sisters [18][1080P][HEVC-10bit]",
		PubDate:   "2026-12-24 21:00:00",
		TMDBID:    990322,
		InfoHash:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Enclosure: "https://tracker.example.test/override-search.torrent",
	}
	round, err := sc.executeSubscribeSearchWithOpts(
		ctx, sub.ID, "manual",
		[]indexer.SearchResultItem{{Torrent: searchTor}},
		subscribeSearchOpts{},
	)
	if err != nil {
		t.Fatalf("executeSubscribeSearchWithOpts 失败: %v", err)
	}
	if remapHook.calls.Load() != 0 {
		t.Fatalf("订阅搜索阶段对命中识别词的条目不得调用 episode.remap 插件，实际 calls=%d", remapHook.calls.Load())
	}
	if round.SelectedCount != 1 {
		t.Fatalf("订阅搜索应保留 S02E06 并命中下载，实际 selected=%d round=%+v", round.SelectedCount, round)
	}

	// 3. 种子内部文件分类（classifyTVTorrentFilesBatch）：跳过插件并准确归类为目标季第 5 集
	classified := classifyTVTorrentFilesBatch(ctx, []tvTorrentFileEntry{
		{Path: torTitle + ".mkv", Size: 500 * 1024 * 1024},
	}, sub, rec, remapHook)
	if remapHook.calls.Load() != 0 {
		t.Fatalf("种子文件分类对命中识别词的条目不得调用 episode.remap 插件，实际 calls=%d", remapHook.calls.Load())
	}
	if len(classified) != 1 || classified[0].Kind != tvFileTargetSeason || len(classified[0].Eps) != 1 || classified[0].Eps[0] != 5 {
		t.Fatalf("期望分类为目标季第 5 集，实际=%+v", classified)
	}
}
