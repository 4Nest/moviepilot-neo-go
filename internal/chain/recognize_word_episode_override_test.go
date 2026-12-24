package chain

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasIdentifierEpisodeOverride(tc.in); got != tc.want {
				t.Fatalf("hasIdentifierEpisodeOverride()=%v, want %v", got, tc.want)
			}
		})
	}
}
