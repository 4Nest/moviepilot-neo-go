package metainfo

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue540_BracketTechSegmentNotVariant(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		// Issue #540 复现样本与多组英文技术词 + 中文噪声混合段
		{"hotel_webrip_mixed", "[LoliHouse] HOTEL INHUMANS S02E14 [WebRip 1080p HEVC-10bit AAC 简繁内封].mkv"},
		{"generic_mixed", "[Group] Some Anime S01E05 [WebRip 1080p HEVC-10bit AAC 简繁内封].mkv"},
		{"baha_1080p_aac_mixed", "[Group] Some Anime S01E05 [Baha 1080p AAC 简日双语].mkv"},
		{"baha_zh_noise_only", "[Group] Some Anime S01E05 [Baha 简日双语].mkv"},
		{"baha_single_platform", "[ANi] Some Anime S01E05 [Baha].mkv"},
		{"bglobal_zh_noise", "[Group] Some Anime S01E05 [B-Global 简繁内封].mkv"},
		{"bdrip_flac_mixed", "[Group] Some Anime S01E05 [BDRip 1080p x265 FLAC 简繁].mkv"},
		{"h265_dot_mixed", "[Group] Some Anime S01E05 [H.265 简繁内封].mkv"},
		{"ddp51_mixed", "[Group] Some Anime S01E05 [DDP5.1 简繁中字].mkv"},
		{"aac20_mixed", "[Group] Some Anime S01E05 [AAC2.0 简中].mkv"},
		{"hevc10bit_tight_mixed", "[Group] Some Anime S01E05 [HEVC10bit 简繁].mkv"},
		{"srtx2_mixed", "[Group] Some Anime S01E05 [SRTx2 简繁内封].mkv"},
		{"mp4_mixed", "[Group] Some Anime S01E05 [MP4 简中].mkv"},
		{"unknown_ascii_pure_zh_noise", "[Group] Some Anime S01E05 [SubLab 简繁内封].mkv"},

		// 技术词与中文紧邻无空格 / 特殊符号连接
		{"tight_1080p_zh", "[Group] Some Anime S01E05 [1080p简繁内封].mkv"},
		{"tight_webrip_zh", "[Group] Some Anime S01E05 [WebRip简繁内封].mkv"},
		{"tight_hevc_10bit_zh", "[Group] Some Anime S01E05 [HEVC-10bit简繁].mkv"},
		{"tight_zh_1080p", "[Group] Some Anime S01E05 [简繁内封1080p].mkv"},
		{"tight_4k_zh", "[Group] Some Anime S01E05 [4K中字].mkv"},
		{"tight_h265_zh", "[Group] Some Anime S01E05 [H.265简繁].mkv"},
		{"slash_1080p_zh", "[Group] Some Anime S01E05 [1080p/简繁内封].mkv"},
		{"plus_1080p_zh", "[Group] Some Anime S01E05 [1080p+AAC+简繁].mkv"},

		// 多段纯中文字幕/压制/音轨噪声组合
		{"zh_multi_space", "[Group] Some Anime S01E05 [简繁内封 字幕].mkv"},
		{"zh_multi_dunhao", "[Group] Some Anime S01E05 [简繁、内封].mkv"},
		{"zh_multi_pipe", "[Group] Some Anime S01E05 [简繁|中字].mkv"},
		{"zh_multi_fullwidth_slash", "[Group] Some Anime S01E05 [简繁／双语].mkv"},
		{"zh_multi_cn_jp_sub", "[Group] Some Anime S01E05 [简繁日内封字幕].mkv"},
		{"zh_official_sub", "[Group] Some Anime S01E05 [内封官中].mkv"},
		{"zh_soft_sub", "[Group] Some Anime S01E05 [简繁软字幕].mkv"},
		{"zh_dual_audio", "[Group] Some Anime S01E05 [国粤双音轨].mkv"},
		{"zh_jp_en_dual", "[Group] Some Anime S01E05 [日英双语].mkv"},
		{"zh_internal_hang", "[Group] Some Anime S01E05 [简繁内挂].mkv"},
	}

	vm := GetContentVariantMatcher(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := vm.Match(tc.in); got != domain.VariantMain {
				t.Errorf("Match(%q) = %q, want empty", tc.in, got)
			}
			pm := ParsePath(tc.in)
			if pm == nil {
				t.Fatalf("ParsePath(%q) returned nil", tc.in)
			}
			if pm.ContentVariant != domain.VariantMain {
				t.Errorf("ParsePath(%q).ContentVariant = %q, want empty", tc.in, pm.ContentVariant)
			}
		})
	}
}

func TestIssue540_LegitBracketVariantsPreserved(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want domain.ContentVariant
	}{
		{"zh_unreleased", "[Group] Some Anime S01E05 [未播].mkv", "未播"},
		{"zh_special_tokuten", "[Group] Some Anime S01E05 [特典].mkv", "特典"},
		{"zh_extra_huaxu", "[Group] Some Anime S01E05 [花絮].mkv", "花絮"},
		{"zh_preview_changxian", "[Group] Some Anime S01E05 [尝鲜].mkv", "尝鲜"},
		{"zh_pure_version", "[Group] Some Anime S01E05 [纯享版].mkv", "纯享版"},
		{"mixed_vip_plus", "[Group] Some Anime S01E05 [会员Plus版].mkv", "会员Plus版"},
		{"mixed_vip_extra", "[Group] Some Anime S01E05 [VIP花絮].mkv", "VIP花絮"},
		{"zh_numbered_custom", "[Group] Some Anime S01E05 [未播2].mkv", "未播2"},
		{"en_bonus", "[Group] Some Anime S01E05 [Bonus].mkv", "Bonus"},
		{"en_pure", "[Group] Some Anime S01E05 [Pure].mkv", "Pure"},
		{"en_plus", "[Group] Some Anime S01E05 [Plus].mkv", "Plus"},
		{"en_camel_slot", "大侦探 - S10E01 - [2160p] [FriendNight].WeTV.WEB-DL.H265-ADWeb.mkv", "FriendNight"},
		{"en_title_slot", "大侦探 - S10E01 - [2160p] [Airport]-BiVerse@ADWeb.mkv", "Airport"},
		{"renamed_zh_unreleased", "现在就出发 - S04E01 - 2160p [未播].mkv", "未播"},
		// 混合技术词与真实变体词时，P1b 拒绝整段技术串，后续 P2/P4 仍准确提取规范变体
		{"tech_plus_real_zh_variant_fallback", "[Group] Some Anime S01E05 [1080p 花絮].mkv", "Extra"},
		{"real_en_variant_plus_zh_noise_fallback", "[Group] Some Anime S01E05 [Bonus 简繁内封].mkv", "Bonus"},
	}

	vm := GetContentVariantMatcher(nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := vm.Match(tc.in); got != tc.want {
				t.Errorf("Match(%q) = %q, want %q", tc.in, got, tc.want)
			}
			pm := ParsePath(tc.in)
			if pm == nil {
				t.Fatalf("ParsePath(%q) returned nil", tc.in)
			}
			if pm.ContentVariant != tc.want {
				t.Errorf("ParsePath(%q).ContentVariant = %q, want %q", tc.in, pm.ContentVariant, tc.want)
			}
		})
	}
}

func TestIssue540_EndToEndIdentifierRewriteAndRenameRender(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		CustomIdentifiers: []string{
			`\[LoliHouse\] HOTEL INHUMANS -\s*(1[4-9]|2[0-6]) => [LoliHouse] HOTEL INHUMANS S02E\1 && S02E <> \[WebRip >> EP-13`,
			`SRTx2 => 简繁内封`,
		},
		CustomizationMarkers: []string{"简繁内封"},
	})

	pm, err := eng.Parse(ctx, "[LoliHouse] HOTEL INHUMANS - 14 [WebRip 1080p HEVC-10bit AAC SRTx2].mkv", "", nil, true)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if pm.ContentVariant != domain.VariantMain {
		t.Fatalf("expected empty ContentVariant, got %q", pm.ContentVariant)
	}
	if pm.BeginSeason == nil || *pm.BeginSeason != 2 || pm.BeginEpisode == nil || *pm.BeginEpisode != 1 {
		t.Fatalf("unexpected S/E: S=%v E=%v", pm.BeginSeason, pm.BeginEpisode)
	}

	media := &domain.MediaInfo{
		Title: "杀手旅店",
		Year:  "2025",
		Type:  domain.MediaTypeTV,
	}
	customTpl := `{{title}} ({{year}})/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}{% if customization %}.{{customization}}{% endif %}{% if webSource or releaseGroup %}.{% if webSource %}{{webSource}}{% endif %}{% if webSource and releaseGroup %}@{% endif %}{% if releaseGroup %}{{releaseGroup}}{% endif %}{% endif %}{{fileExt}}`

	gotCustom, err := RenderRenamePath(customTpl, BuildRenameContext(pm, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("RenderRenamePath(customTpl) failed: %v", err)
	}
	wantCustom := "杀手旅店 (2025)/Season 2/杀手旅店 S02E01 1080p.简繁内封.LoliHouse.mkv"
	if gotCustom != wantCustom {
		t.Fatalf("custom rename mismatch:\n got: %q\nwant: %q", gotCustom, wantCustom)
	}

	// 内置模板同样不应追加技术元数据方括号
	gotStd, err := RenderRenamePath(TVStandardFormat, BuildRenameContext(pm, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("RenderRenamePath(TVStandardFormat) failed: %v", err)
	}
	if strings.Contains(gotStd, "WebRip 1080p") || strings.Contains(gotStd, "[") {
		t.Fatalf("TVStandardFormat unexpectedly appended bracket tag: %q", gotStd)
	}

	// 对照：合法中文变体标签在不含 variant 的自定义模板下仍应正常追加 [特典]
	pmBonus := ParsePath("[LoliHouse] HOTEL INHUMANS S02E01 [特典].mkv")
	if pmBonus.ContentVariant != "特典" {
		t.Fatalf("expected ContentVariant=特典, got %q", pmBonus.ContentVariant)
	}
	gotBonus, err := RenderRenamePath(customTpl, BuildRenameContext(pmBonus, media, ".mkv"), "")
	if err != nil {
		t.Fatalf("RenderRenamePath(customTpl, bonus) failed: %v", err)
	}
	if !strings.HasSuffix(gotBonus, " [特典].mkv") {
		t.Fatalf("expected legit variant suffix [特典], got %q", gotBonus)
	}
}
