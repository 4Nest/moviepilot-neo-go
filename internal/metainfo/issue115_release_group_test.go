package metainfo

import (
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue115ReleaseGroupAtChainAndHyphen(t *testing.T) {
	opts := ParseOptions{
		CustomReleaseGroups: []string{"AlphaTeam", "BetaSub", "GammaEnc", "T-Rex"},
	}

	cases := []struct {
		name       string
		title      string
		opts       ParseOptions
		wantTeam   string
		wantSource string
	}{
		// 1. 多段 @ 链正例
		{
			name:       "three_segment_at_tail_known",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-EncA@SubB@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "EncA@SubB@GammaEnc",
		},
		{
			name:       "three_segment_at_all_known",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-AlphaTeam@BetaSub@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam@BetaSub@GammaEnc",
			wantSource: "AlphaTeam@BetaSub@GammaEnc",
		},
		{
			name:       "three_segment_at_outer_known_mid_unknown",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-AlphaTeam@MidSub@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam@MidSub@GammaEnc",
			wantSource: "AlphaTeam@MidSub@GammaEnc",
		},
		{
			name:       "three_segment_at_mid_known",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-EncA@BetaSub@SubC.mkv",
			opts:       opts,
			wantTeam:   "BetaSub",
			wantSource: "EncA@BetaSub@SubC",
		},
		{
			name:       "three_segment_at_head_known",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-AlphaTeam@SubB@SubC.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam@SubB@SubC",
		},
		{
			name:       "four_segment_at_chain",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-EncA@SubB@SubC@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "EncA@SubB@SubC@GammaEnc",
		},
		{
			name:       "three_segment_at_all_unknown_fallback",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-EncA@SubB@UnknownC.mkv",
			opts:       ParseOptions{},
			wantTeam:   "UnknownC",
			wantSource: "EncA@SubB@UnknownC",
		},
		{
			name:       "normal_two_segment_at_unchanged",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-EncA@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "EncA@GammaEnc",
		},
		// 1b. 不带前导 CR. 平台标记的干净对照用例
		{
			name:       "clean_no_platform_three_segment_at_tail_known",
			title:      "Sample.Anime.S01E11.1080p.WEB-DL.AAC-EncA@SubB@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "EncA@SubB@GammaEnc",
		},
		{
			name:       "clean_no_platform_three_segment_at_outer_known",
			title:      "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam@MidSub@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam@MidSub@GammaEnc",
			wantSource: "AlphaTeam@MidSub@GammaEnc",
		},
		{
			name:       "clean_no_platform_hyphen_bglobal_at_group",
			title:      "Sample.Anime.S01E11.1080p.WEB-DL.AAC-B-Global@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "B-Global@GammaEnc",
		},
		{
			name:       "clean_no_platform_two_segment_baha_control",
			title:      "Sample.Anime.S01E11.1080p.WEB-DL.AAC-Baha@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "Baha@GammaEnc",
		},

		// 2. 组内含 '-' 前缀 + '@'
		{
			name:       "hyphen_platform_prefix_at_known_group",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "B-Global@GammaEnc",
		},
		{
			name:       "hyphen_platform_in_custom_groups",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@GammaEnc.mkv",
			opts:       ParseOptions{CustomReleaseGroups: []string{"B-Global", "GammaEnc"}},
			wantTeam:   "B-Global@GammaEnc",
			wantSource: "B-Global@GammaEnc",
		},
		{
			name:       "hyphen_atx_platform_prefix",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AT-X@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "AT-X@GammaEnc",
		},
		{
			name:       "hyphen_unext_platform_prefix",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-U-NEXT@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "U-NEXT@GammaEnc",
		},
		{
			name:       "hyphen_custom_group_prefix",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-T-Rex@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "T-Rex@GammaEnc",
			wantSource: "T-Rex@GammaEnc",
		},
		{
			name:       "hyphen_builtin_anime_group_prefix",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-VCB-Studio@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "VCB-Studio@GammaEnc",
			wantSource: "VCB-Studio@GammaEnc",
		},
		{
			name:       "hyphen_prefix_in_three_segment_at_chain",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@SubB@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "B-Global@SubB@GammaEnc",
		},
		{
			name:       "hyphen_mid_segment_in_three_segment_at_chain",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-AlphaTeam@B-Global@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam@B-Global@GammaEnc",
			wantSource: "AlphaTeam@B-Global@GammaEnc",
		},
		{
			name:       "hyphen_platform_prefix_at_unknown_tail_group",
			title:      "Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@UnknownGroup.mkv",
			opts:       ParseOptions{},
			wantTeam:   "UnknownGroup",
			wantSource: "B-Global@UnknownGroup",
		},

		// 3. '-' 分隔的双已知发布组（严格要求两侧均为已知非技术发布组）
		{
			name:       "hyphen_two_known_groups",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-BetaSub.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam-BetaSub",
			wantSource: "AlphaTeam-BetaSub",
		},
		{
			name:       "hyphen_builtin_hyphen_group_plus_known_group",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-VCB-Studio-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "VCB-Studio-GammaEnc",
			wantSource: "VCB-Studio-GammaEnc",
		},
		{
			name:       "hyphen_composite_group_with_part_suffix",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-BetaSub-Part1.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam-BetaSub",
			wantSource: "AlphaTeam-BetaSub",
		},
		{
			name:       "single_known_group_with_part_suffix_not_swallowed",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Part1.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "single_known_group_with_v2_suffix_not_swallowed",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-v2.mkv",
			opts:       opts,
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		// 3b. '-' 连接未知普通后缀词防误拼负例（绝不可合并为 AlphaTeam-*）
		{
			name:       "guard_hyphen_unknown_subgroup_not_merged",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-SubUnit.mkv",
			opts:       opts,
			wantTeam:   "SubUnit",
			wantSource: "SubUnit",
		},
		{
			name:       "guard_hyphen_chinese_suffix_not_merged",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Chinese.srt",
			opts:       opts,
			wantTeam:   "Chinese",
			wantSource: "Chinese",
		},
		{
			name:       "guard_hyphen_final_suffix_not_merged",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Final.mkv",
			opts:       opts,
			wantTeam:   "Final",
			wantSource: "Final",
		},
		{
			name:       "guard_hyphen_bonus_suffix_not_merged",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Bonus.mkv",
			opts:       opts,
			wantTeam:   "Bonus",
			wantSource: "Bonus",
		},
		{
			name:       "guard_hyphen_dual_suffix_not_merged",
			title:      "Some.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-Dual.mkv",
			opts:       opts,
			wantTeam:   "Dual",
			wantSource: "Dual",
		},

		// 4. 负例防误吞护栏：技术参数与普通标题词绝不可误吞
		{
			name:       "guard_aac_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.WEB-DL.AAC-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_webdl_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.WEB-DL-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_webrip_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.WEBRip-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_dtshd_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.BluRay.DTS-HD-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_bluray_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.Blu-Ray-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_x265_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.WEB-DL.x265-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_h265_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.WEB-DL.H.265-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_ddp51_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.WEB-DL.DDP5.1-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_1080p_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_10bit_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.x265.10bit-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_flac_prefix_not_swallowed",
			title:      "Some.Show.S01E01.1080p.BluRay.FLAC-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_s01e11_prefix_not_swallowed",
			title:      "Some.Show.S01E11-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_title_word_prefix_not_swallowed",
			title:      "My.Show.Title.Word-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_hyphen_title_word_not_swallowed",
			title:      "My-Title-GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_at_chain_does_not_swallow_webdl_prefix",
			title:      "Some.Show.S01E01.1080p.WEB-DL-EncA@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "EncA@GammaEnc",
		},
		{
			name:       "guard_at_chain_rejects_diy_encoder",
			title:      "Some.Show.S01E01.2160p.BluRay.HEVC-DIY@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_at_chain_rejects_right_tech_token",
			title:      "Some.Show.S01E01.1080p.WEB-DL.AAC-GammaEnc@1080p.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
		{
			name:       "guard_hyphen_tail_rejects_right_tech_token",
			title:      "Some.Show.S01E01.1080p.WEB-DL.AAC-GammaEnc-HEVC.mkv",
			opts:       opts,
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "guard_at_chain_rejects_season_episode_segment",
			title:      "Some.Show.1080p.WEB-DL.AAC-S01E11@GammaEnc.mkv",
			opts:       opts,
			wantTeam:   "GammaEnc",
			wantSource: "GammaEnc",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParseWithOptions(tc.title, "", nil, true, tc.opts)
			if pm.ResourceTeam != tc.wantTeam || pm.ReleaseGroupSource != tc.wantSource {
				t.Fatalf("title=%q\ngot  team=%q source=%q\nwant team=%q source=%q",
					tc.title, pm.ResourceTeam, pm.ReleaseGroupSource, tc.wantTeam, tc.wantSource)
			}
		})
	}
}

func TestIssue115AtChainVariantMasking(t *testing.T) {
	matcher := GetContentVariantMatcher(nil)

	noVariantCases := []string{
		"Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-Remux@Mini@GammaEnc.mkv",
		"Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-SubA@SubB@Plus.mkv",
		"Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-SubA@Pure@GammaEnc.mkv",
		"Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-Extra@Preview@GammaEnc.mkv",
		"Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@Pure@GammaEnc.mkv",
		"Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@GammaEnc.mkv",
	}
	for _, title := range noVariantCases {
		if got := matcher.Match(title); got != domain.VariantMain {
			t.Fatalf("多段 @ 发布组链不应误触发变体: title=%q got=%q", title, got)
		}
	}

	// 真实变体紧邻发布组分隔符 '-' 左侧时，绝不可被 @ 链遮罩误吞
	realVariantTitle := "Some.Show.S01E01.2026.1080p.WEB-DL.Plus-EncA@SubB@GammaEnc.mkv"
	if got := matcher.Match(realVariantTitle); got != domain.VariantPlus {
		t.Fatalf("真实变体 Plus 不应被 @ 链遮罩误吞: title=%q got=%q want=%q", realVariantTitle, got, domain.VariantPlus)
	}
}

func TestIssue115AtChainSegmentBoundSafety(t *testing.T) {
	opts := ParseOptions{CustomReleaseGroups: []string{"GammaEnc"}}
	// 异常超长 10 段 @ 链，验证不崩溃且受最大段数约束
	longChain := "Some.Anime.S01E01.1080p.WEB-DL.AAC-N1@N2@N3@N4@N5@N6@N7@N8@N9@GammaEnc.mkv"
	pm := ParseWithOptions(longChain, "", nil, true, opts)
	segs := strings.Split(pm.ReleaseGroupSource, "@")
	if len(segs) != maxAtChainSegments {
		t.Fatalf("超长 @ 链未按最大段数有界截断: source=%q segs=%d want=%d", pm.ReleaseGroupSource, len(segs), maxAtChainSegments)
	}
	if !strings.HasSuffix(pm.ReleaseGroupSource, "@GammaEnc") {
		t.Fatalf("超长 @ 链丢失尾组: source=%q", pm.ReleaseGroupSource)
	}
}

func TestIssue115RenameTemplateRendersReleaseGroupWithoutPlaceholders(t *testing.T) {
	opts := ParseOptions{
		CustomReleaseGroups: []string{"AlphaTeam", "BetaSub", "GammaEnc"},
	}
	tpl := "{{title}} - {{season_episode}} - {{videoFormat}}{% if releaseGroup %}.{{releaseGroup}}{% endif %}{{fileExt}}"
	media := &domain.MediaInfo{Title: "Sample Anime", Type: domain.MediaTypeTV}

	cases := []struct {
		name      string
		filename  string
		wantGroup string
	}{
		{"clean_at_three_tail_known", "Sample.Anime.S01E11.1080p.WEB-DL.AAC-EncA@SubB@GammaEnc.mkv", "EncA@SubB@GammaEnc"},
		{"clean_at_three_outer_known", "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam@MidSub@GammaEnc.mkv", "AlphaTeam@MidSub@GammaEnc"},
		{"clean_hyphen_bglobal", "Sample.Anime.S01E11.1080p.WEB-DL.AAC-B-Global@GammaEnc.mkv", "B-Global@GammaEnc"},
		{"clean_two_segment_baha_control", "Sample.Anime.S01E11.1080p.WEB-DL.AAC-Baha@GammaEnc.mkv", "Baha@GammaEnc"},
		{"hyphen_two_known_groups", "Sample.Anime.S01E11.1080p.WEB-DL.AAC-AlphaTeam-BetaSub.mkv", "AlphaTeam-BetaSub"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParseWithOptions(tc.filename, "", nil, true, opts)
			ctxMap := BuildRenameContext(pm, media, ".mkv")
			if gotRG, _ := ctxMap["releaseGroup"].(string); gotRG != tc.wantGroup {
				t.Fatalf("ctx[releaseGroup]=%q want=%q", gotRG, tc.wantGroup)
			}
			rendered, err := RenderRenamePath(tpl, ctxMap, "")
			if err != nil {
				t.Fatalf("RenderRenamePath err=%v", err)
			}
			wantSuffix := "." + tc.wantGroup + ".mkv"
			if !strings.HasSuffix(rendered, wantSuffix) {
				t.Fatalf("rendered=%q want suffix=%q", rendered, wantSuffix)
			}
		})
	}
}
