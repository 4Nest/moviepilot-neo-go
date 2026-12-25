package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestNegationFastPath_NoFalsePositiveAndTrueNegationsPreserved(t *testing.T) {
	// 1. 日语助词 "no" + Frieren/Hero/Time/Dark 等普通词绝不触发否定误判
	safeTitles := []struct {
		title string
		sub   string
	}{
		{"[LoliHouse] 葬送的芙莉莲 / Sousou no Frieren - 01 [WebRip 1080p HEVC-10bit AAC][简繁日内封字幕]", "备注：简中 / 繁中 / 内封字幕"},
		{"[ANi] Boku no Hero Academia S07E01 [1080p][简繁中字].mkv", "无损音轨 | 禁转"},
		{"[VCB-Studio] Kimetsu no Yaiba - 01 [Ma10p_1080p][FLAC].mkv", "无水印原盘压制"},
		{"无职转生 第二季 第01集 1080p WEB-DL H265 AAC.mkv", "无删减版"},
	}
	for _, tc := range safeTitles {
		res := AnalyzeNegationAndDescription(tc.title, tc.sub)
		if res.Negated.NoChineseSub || res.Negated.NoDV || res.Negated.NoHDR || res.Negated.NoDIY || res.Negated.NoMandarin {
			t.Fatalf("unexpected false negation for %q / %q: %+v", tc.title, tc.sub, res.Negated)
		}
	}

	// 2. 真实否定与链式否定 100% 保留准确识别
	negRes := AnalyzeNegationAndDescription(
		"Movie.2025.2160p.WEB-DL.no-DV.mkv",
		"不含国语/中字 | 非DIY | 无HDR",
	)
	if !negRes.Negated.NoDV || !negRes.Negated.NoMandarin || !negRes.Negated.NoChineseSub || !negRes.Negated.NoDIY || !negRes.Negated.NoHDR {
		t.Fatalf("expected all true negations preserved, got %+v", negRes.Negated)
	}
}

func TestVariantSubtitleFastPath_PreservesTrueVariants(t *testing.T) {
	m := GetContentVariantMatcher(nil)
	if v := m.MatchSubtitleSafe("备注：简中 / 繁中 / CHS&CHT / 中日双语 / 内封字幕"); v != domain.VariantMain {
		t.Fatalf("expected VariantMain for plain subtitle, got %q", v)
	}
	if v := m.MatchSubtitleSafe("类型：真人秀 | 加更版"); v != domain.VariantPlus {
		t.Fatalf("expected VariantPlus for 加更版 after metadata pipe, got %q", v)
	}
	if v := m.MatchSubtitleSafe("花絮碟 蓝光原盘"); v != domain.VariantExtra {
		t.Fatalf("expected VariantExtra for standalone bonus disc, got %q", v)
	}
}

func TestNegationFastPath_SimplifiedTraditionalChainedNegation(t *testing.T) {
	negCases := []struct {
		name  string
		title string
		sub   string
	}{
		{"不含简体/繁体", "Some.Show.2024.1080p.WEB-DL", "不含简体/繁体"},
		{"无简体、繁体", "Some.Show.2024.1080p.WEB-DL", "无简体、繁体"},
		{"没有簡體/繁體", "Some.Show.2024.1080p.WEB-DL", "没有簡體/繁體"},
		{"不含簡繁", "Some.Show.2024.1080p.WEB-DL", "不含簡繁/国语"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeNegationAndDescription(tc.title, tc.sub)
			if !res.Negated.NoChineseSub {
				t.Fatalf("AnalyzeNegationAndDescription(%q, %q) expected NoChineseSub=true, got %+v", tc.title, tc.sub, res.Negated)
			}
		})
	}

	// 正向简繁声明不得误判为否定
	posRes := AnalyzeNegationAndDescription("Some.Show.2024.1080p.WEB-DL", "内封简体/繁体双语")
	if posRes.Negated.NoChineseSub {
		t.Fatalf("unexpected NoChineseSub for positive simplified/traditional subtitle: %+v", posRes.Negated)
	}
}

func TestNegationFastPath_WhitespaceDelimiters(t *testing.T) {
	cases := []struct {
		name  string
		input string
		check func(n domain.NegatedFeatures) bool
	}{
		{"no LF dv", "Movie.2024.No\nDV.1080p", func(n domain.NegatedFeatures) bool { return n.NoDV }},
		{"not CRLF hdr", "Movie.2024.Not\r\nHDR10.2160p", func(n domain.NegatedFeatures) bool { return n.NoHDR }},
		{"no LF chinese sub", "Movie.2024.no\n中字.1080p", func(n domain.NegatedFeatures) bool { return n.NoChineseSub }},
		{"no FF remux", "Movie.2024.No\fRemux.1080p", func(n domain.NegatedFeatures) bool { return n.NoRemux }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !hasAdjacentNegTrigger(tc.input, false) {
				t.Fatalf("hasAdjacentNegTrigger(%q) expected true", tc.input)
			}
			res := AnalyzeNegationAndDescription(tc.input, "")
			if !tc.check(res.Negated) {
				t.Fatalf("AnalyzeNegationAndDescription(%q) missed expected negation, got %+v", tc.input, res.Negated)
			}
		})
	}
}
