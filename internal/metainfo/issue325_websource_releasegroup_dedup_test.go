package metainfo

import (
	"path"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	issue325TVAtFormat    = "{{title}}{% if year %} ({{year}}){% endif %}/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}{% if webSource %}.{{webSource}}{% endif %}{% if releaseGroup %}{% if webSource %}@{% else %}.{% endif %}{{releaseGroup}}{% endif %}{{fileExt}}"
	issue325MovieAtFormat = "{{title}}{% if year %} ({{year}}){% endif %}/{{title}}{% if year %} ({{year}}){% endif %} - {{videoFormat}}{% if webSource %}.{{webSource}}{% endif %}{% if releaseGroup %}{% if webSource %}@{% else %}.{% endif %}{{releaseGroup}}{% endif %}{{fileExt}}"
)

func TestIssue325TrimRedundantWebSourcePrefixUnit(t *testing.T) {
	cases := []struct {
		name         string
		releaseGroup string
		webSource    string
		want         string
	}{
		{name: "exact_short_code", releaseGroup: "NF@ADWeb", webSource: "NF", want: "ADWeb"},
		{name: "lowercase_variant", releaseGroup: "nf@ADWeb", webSource: "NF", want: "ADWeb"},
		{name: "mixed_case_variant", releaseGroup: "bAha@ADWeb", webSource: "Baha", want: "ADWeb"},
		{name: "multi_segment_chain_preserved", releaseGroup: "NF@ADWeb@SEEE", webSource: "NF", want: "ADWeb@SEEE"},
		{name: "multi_segment_encoder_chain", releaseGroup: "NF@BiVerse@ADWeb", webSource: "NF", want: "BiVerse@ADWeb"},
		{name: "polluted_double_prefix_healed", releaseGroup: "NF@NF@ADWeb", webSource: "NF", want: "ADWeb"},
		{name: "polluted_triple_prefix_healed", releaseGroup: "NF@nf@NF@ADWeb@SEEE", webSource: "NF", want: "ADWeb@SEEE"},
		{name: "alias_netflix_matches_nf", releaseGroup: "Netflix@ADWeb", webSource: "NF", want: "ADWeb"},
		{name: "alias_amazon_matches_amzn", releaseGroup: "Amazon@ADWeb", webSource: "AMZN", want: "ADWeb"},
		{name: "alias_bg_upper_matches_bglobal", releaseGroup: "BG@ADWeb", webSource: "B-Global", want: "ADWeb"},
		{name: "alias_bg_lower_not_stripped", releaseGroup: "bg@ADWeb", webSource: "B-Global", want: "bg@ADWeb"},
		{name: "alias_bili_matches_bilibili", releaseGroup: "Bili@ADWeb", webSource: "Bilibili", want: "ADWeb"},
		{name: "alias_iq_matches_iqiyi", releaseGroup: "IQ@ADWeb", webSource: "iQIYI", want: "ADWeb"},
		{name: "alias_unxt_matches_unext", releaseGroup: "UNXT@ADWeb", webSource: "U-NEXT", want: "ADWeb"},
		{name: "alias_mixed_polluted_chain", releaseGroup: "Netflix@NF@ADWeb", webSource: "NF", want: "ADWeb"},
		{name: "all_redundant_platform_becomes_empty", releaseGroup: "NF@NF", webSource: "NF", want: ""},
		{name: "all_redundant_alias_becomes_empty", releaseGroup: "Netflix@NF", webSource: "NF", want: ""},
		{name: "trailing_at_after_platform_becomes_empty", releaseGroup: "NF@", webSource: "NF", want: ""},
		{name: "empty_gap_after_platform_stripped", releaseGroup: "NF@@ADWeb", webSource: "NF", want: "ADWeb"},
		{name: "leading_at_without_platform_untouched", releaseGroup: "@ADWeb", webSource: "NF", want: "@ADWeb"},
		{name: "different_platform_not_stripped", releaseGroup: "CR@ADWeb", webSource: "NF", want: "CR@ADWeb"},
		{name: "different_hyphen_platform_not_stripped", releaseGroup: "B-Global@GammaEnc", webSource: "CR", want: "B-Global@GammaEnc"},
		{name: "normal_encoder_at_group_not_stripped", releaseGroup: "BiVerse@ADWeb", webSource: "NF", want: "BiVerse@ADWeb"},
		{name: "empty_websource_not_stripped", releaseGroup: "B-Global@GammaEnc", webSource: "", want: "B-Global@GammaEnc"},
		{name: "single_segment_without_at_untouched", releaseGroup: "NF", webSource: "NF", want: "NF"},
		{name: "ampersand_bridge_untouched", releaseGroup: "NF&ADWeb", webSource: "NF", want: "NF&ADWeb"},
		{name: "it_exact_case_stripped", releaseGroup: "iT@ADWeb", webSource: "iT", want: "ADWeb"},
		{name: "it_wrong_case_not_stripped", releaseGroup: "It@ADWeb", webSource: "iT", want: "It@ADWeb"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trimRedundantWebSourcePrefix(tc.releaseGroup, tc.webSource); got != tc.want {
				t.Fatalf("trimRedundantWebSourcePrefix(%q, %q) = %q, want %q", tc.releaseGroup, tc.webSource, got, tc.want)
			}
		})
	}
}

func TestIssue325AllPlatformsDedupAndIdempotentRename(t *testing.T) {
	tvMedia := &domain.MediaInfo{
		Title:  "Grotesqqque",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		Season: intPtr(1),
		TMDBID: 346893,
	}

	platforms := []struct {
		name        string
		inputToken  string
		wantWeb     string
		wantGroup   string
		wantAtEnd   string
		wantColTail string
	}{
		{name: "NF", inputToken: "NF", wantWeb: "NF", wantGroup: "ADWeb", wantAtEnd: "1080p.NF@ADWeb.mkv", wantColTail: "[1080p].NF-ADWeb.mkv"},
		{name: "CR", inputToken: "CR", wantWeb: "CR", wantGroup: "ADWeb", wantAtEnd: "1080p.CR@ADWeb.mkv", wantColTail: "[1080p].CR-ADWeb.mkv"},
		{name: "Baha", inputToken: "Baha", wantWeb: "Baha", wantGroup: "ADWeb", wantAtEnd: "1080p.Baha@ADWeb.mkv", wantColTail: "[1080p].Baha-ADWeb.mkv"},
		{name: "LINETV", inputToken: "LINETV", wantWeb: "LINETV", wantGroup: "ADWeb", wantAtEnd: "1080p.LINETV@ADWeb.mkv", wantColTail: "[1080p].LINETV-ADWeb.mkv"},
		{name: "AMZN", inputToken: "AMZN", wantWeb: "AMZN", wantGroup: "ADWeb", wantAtEnd: "1080p.AMZN@ADWeb.mkv", wantColTail: "[1080p].AMZN-ADWeb.mkv"},
		{name: "DSNP", inputToken: "DSNP", wantWeb: "DSNP", wantGroup: "ADWeb", wantAtEnd: "1080p.DSNP@ADWeb.mkv", wantColTail: "[1080p].DSNP-ADWeb.mkv"},
		{name: "ATVP", inputToken: "ATVP", wantWeb: "ATVP", wantGroup: "ADWeb", wantAtEnd: "1080p.ATVP@ADWeb.mkv", wantColTail: "[1080p].ATVP-ADWeb.mkv"},
		{name: "iQIYI", inputToken: "iQIYI", wantWeb: "iQIYI", wantGroup: "ADWeb", wantAtEnd: "1080p.iQIYI@ADWeb.mkv", wantColTail: "[1080p].iQIYI-ADWeb.mkv"},
		{name: "B-Global", inputToken: "B-Global", wantWeb: "B-Global", wantGroup: "ADWeb", wantAtEnd: "1080p.B-Global@ADWeb.mkv", wantColTail: "[1080p].B-Global-ADWeb.mkv"},
		{name: "B-Intl", inputToken: "B-Intl", wantWeb: "B-Intl", wantGroup: "ADWeb", wantAtEnd: "1080p.B-Intl@ADWeb.mkv", wantColTail: "[1080p].B-Intl-ADWeb.mkv"},
		{name: "AT-X", inputToken: "AT-X", wantWeb: "AT-X", wantGroup: "ADWeb", wantAtEnd: "1080p.AT-X@ADWeb.mkv", wantColTail: "[1080p].AT-X-ADWeb.mkv"},
		{name: "U-NEXT", inputToken: "U-NEXT", wantWeb: "U-NEXT", wantGroup: "ADWeb", wantAtEnd: "1080p.U-NEXT@ADWeb.mkv", wantColTail: "[1080p].U-NEXT-ADWeb.mkv"},
		{name: "lowercase_nf", inputToken: "nf", wantWeb: "NF", wantGroup: "ADWeb", wantAtEnd: "1080p.NF@ADWeb.mkv", wantColTail: "[1080p].NF-ADWeb.mkv"},
		{name: "lowercase_cr", inputToken: "cr", wantWeb: "CR", wantGroup: "ADWeb", wantAtEnd: "1080p.CR@ADWeb.mkv", wantColTail: "[1080p].CR-ADWeb.mkv"},
		{name: "alias_Netflix", inputToken: "Netflix", wantWeb: "NF", wantGroup: "ADWeb", wantAtEnd: "1080p.NF@ADWeb.mkv", wantColTail: "[1080p].NF-ADWeb.mkv"},
		{name: "alias_Amazon", inputToken: "Amazon", wantWeb: "AMZN", wantGroup: "ADWeb", wantAtEnd: "1080p.AMZN@ADWeb.mkv", wantColTail: "[1080p].AMZN-ADWeb.mkv"},
		{name: "alias_BG", inputToken: "BG", wantWeb: "B-Global", wantGroup: "ADWeb", wantAtEnd: "1080p.B-Global@ADWeb.mkv", wantColTail: "[1080p].B-Global-ADWeb.mkv"},
		{name: "alias_Bili", inputToken: "Bili", wantWeb: "Bilibili", wantGroup: "ADWeb", wantAtEnd: "1080p.Bilibili@ADWeb.mkv", wantColTail: "[1080p].Bilibili-ADWeb.mkv"},
		{name: "alias_IQ", inputToken: "IQ", wantWeb: "iQIYI", wantGroup: "ADWeb", wantAtEnd: "1080p.iQIYI@ADWeb.mkv", wantColTail: "[1080p].iQIYI-ADWeb.mkv"},
		{name: "alias_UNXT", inputToken: "UNXT", wantWeb: "U-NEXT", wantGroup: "ADWeb", wantAtEnd: "1080p.U-NEXT@ADWeb.mkv", wantColTail: "[1080p].U-NEXT-ADWeb.mkv"},
	}

	for _, tc := range platforms {
		t.Run(tc.name, func(t *testing.T) {
			filename := "GROTESQQQUE S01E01 1080p." + tc.inputToken + "@ADWeb.mkv"
			pm := ParsePath(filename)
			if pm.WebSource != tc.wantWeb {
				t.Fatalf("ParsePath(%q).WebSource = %q, want %q", filename, pm.WebSource, tc.wantWeb)
			}
			// 解析层保留原始 ReleaseGroupSource，不回退 #115 双轨语义
			if pm.ReleaseGroupSource != tc.inputToken+"@ADWeb" {
				t.Fatalf("ParsePath(%q).ReleaseGroupSource = %q, want %q", filename, pm.ReleaseGroupSource, tc.inputToken+"@ADWeb")
			}

			ctx := BuildRenameContext(pm, tvMedia, ".mkv")
			if gotWS, _ := ctx["webSource"].(string); gotWS != tc.wantWeb {
				t.Fatalf("ctx[webSource] = %q, want %q", gotWS, tc.wantWeb)
			}
			if gotRG, _ := ctx["releaseGroup"].(string); gotRG != tc.wantGroup {
				t.Fatalf("ctx[releaseGroup] = %q, want %q", gotRG, tc.wantGroup)
			}

			out1, err := RenderRenamePath(issue325TVAtFormat, ctx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(pass1) err = %v", err)
			}
			wantOut := "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 " + tc.wantAtEnd
			if out1 != wantOut {
				t.Fatalf("pass1 = %q, want %q", out1, wantOut)
			}

			// 二次整理幂等性验证
			pm2 := ParsePath(path.Base(out1))
			ctx2 := BuildRenameContext(pm2, tvMedia, ".mkv")
			out2, err := RenderRenamePath(issue325TVAtFormat, ctx2, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(pass2) err = %v", err)
			}
			if out2 != out1 {
				t.Fatalf("二次整理不幂等: pass1=%q pass2=%q", out1, out2)
			}

			// 收藏版模板同样不出现 .NF-NF@ADWeb 重复
			colOut, err := RenderRenamePath(TVCollectorFormat, ctx, "")
			if err != nil {
				t.Fatalf("RenderRenamePath(TVCollectorFormat) err = %v", err)
			}
			if !strings.HasSuffix(colOut, tc.wantColTail) {
				t.Fatalf("TVCollectorFormat = %q, want suffix %q", colOut, tc.wantColTail)
			}
		})
	}
}

func TestIssue325MultiSegmentChainsSelfHealAndControls(t *testing.T) {
	tvMedia := &domain.MediaInfo{
		Title:  "Grotesqqque",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		Season: intPtr(1),
		TMDBID: 346893,
	}
	movieMedia := &domain.MediaInfo{
		Title:  "Some Movie",
		Year:   "2024",
		Type:   domain.MediaTypeMovie,
		TMDBID: 12345,
	}

	t.Run("multi_segment_at_chain_retains_tail_segments", func(t *testing.T) {
		pm := ParsePath("GROTESQQQUE S01E01 1080p.NF@ADWeb@SEEE.mkv")
		ctx := BuildRenameContext(pm, tvMedia, ".mkv")
		if gotRG, _ := ctx["releaseGroup"].(string); gotRG != "ADWeb@SEEE" {
			t.Fatalf("ctx[releaseGroup] = %q, want %q", gotRG, "ADWeb@SEEE")
		}
		out, err := RenderRenamePath(issue325TVAtFormat, ctx, "")
		if err != nil {
			t.Fatalf("RenderRenamePath err = %v", err)
		}
		want := "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF@ADWeb@SEEE.mkv"
		if out != want {
			t.Fatalf("out = %q, want %q", out, want)
		}
		// 二次整理仍幂等
		pm2 := ParsePath(path.Base(out))
		out2, err := RenderRenamePath(issue325TVAtFormat, BuildRenameContext(pm2, tvMedia, ".mkv"), "")
		if err != nil {
			t.Fatalf("RenderRenamePath(pass2) err = %v", err)
		}
		if out2 != want {
			t.Fatalf("pass2 = %q, want %q", out2, want)
		}
	})

	t.Run("polluted_stock_file_self_heals_in_one_pass_then_idempotent", func(t *testing.T) {
		pm1 := ParsePath("GROTESQQQUE S01E01 1080p.NF@NF@ADWeb.mkv")
		out1, err := RenderRenamePath(issue325TVAtFormat, BuildRenameContext(pm1, tvMedia, ".mkv"), "")
		if err != nil {
			t.Fatalf("pass1 err = %v", err)
		}
		want := "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF@ADWeb.mkv"
		if out1 != want {
			t.Fatalf("存量污染自愈失败: got %q, want %q", out1, want)
		}

		pm2 := ParsePath(path.Base(out1))
		out2, err := RenderRenamePath(issue325TVAtFormat, BuildRenameContext(pm2, tvMedia, ".mkv"), "")
		if err != nil {
			t.Fatalf("pass2 err = %v", err)
		}
		if out2 != want {
			t.Fatalf("自愈后二次整理不幂等: got %q, want %q", out2, want)
		}
	})

	t.Run("movie_format_dedup_and_idempotent", func(t *testing.T) {
		pm1 := ParsePath("Some Movie 2024 1080p.NF@ADWeb.mkv")
		ctx1 := BuildRenameContext(pm1, movieMedia, ".mkv")
		out1, err := RenderRenamePath(issue325MovieAtFormat, ctx1, "")
		if err != nil {
			t.Fatalf("movie pass1 err = %v", err)
		}
		want := "Some Movie (2024)/Some Movie (2024) - 1080p.NF@ADWeb.mkv"
		if out1 != want {
			t.Fatalf("movie pass1 = %q, want %q", out1, want)
		}
		pm2 := ParsePath(path.Base(out1))
		out2, err := RenderRenamePath(issue325MovieAtFormat, BuildRenameContext(pm2, movieMedia, ".mkv"), "")
		if err != nil {
			t.Fatalf("movie pass2 err = %v", err)
		}
		if out2 != want {
			t.Fatalf("movie pass2 = %q, want %q", out2, want)
		}

		colOut, err := RenderRenamePath(MovieCollectorFormat, ctx1, "")
		if err != nil {
			t.Fatalf("MovieCollectorFormat err = %v", err)
		}
		if !strings.HasSuffix(colOut, "[1080p].NF-ADWeb.mkv") {
			t.Fatalf("MovieCollectorFormat = %q, want suffix %q", colOut, "[1080p].NF-ADWeb.mkv")
		}
	})

	t.Run("control_cases_unchanged", func(t *testing.T) {
		controls := []struct {
			name    string
			input   string
			wantWeb string
			wantRG  string
			wantOut string
		}{
			{
				name:    "standalone_nf_without_group",
				input:   "GROTESQQQUE S01E01 1080p.NF.mkv",
				wantWeb: "NF",
				wantRG:  "",
				wantOut: "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF.mkv",
			},
			{
				name:    "ampersand_bridge_nf_and_adweb",
				input:   "GROTESQQQUE S01E01 1080p.NF&ADWeb.mkv",
				wantWeb: "NF",
				wantRG:  "ADWeb",
				wantOut: "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF@ADWeb.mkv",
			},
			{
				name:    "platform_at_same_platform",
				input:   "GROTESQQQUE S01E01 1080p.NF@NF.mkv",
				wantWeb: "NF",
				wantRG:  "",
				wantOut: "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF.mkv",
			},
			{
				name:    "normal_encoder_at_group_with_platform",
				input:   "GROTESQQQUE.S01E01.1080p.NF.WEB-DL.H264-BiVerse@ADWeb.mkv",
				wantWeb: "NF",
				wantRG:  "BiVerse@ADWeb",
				wantOut: "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF@BiVerse@ADWeb.mkv",
			},
		}

		for _, tc := range controls {
			t.Run(tc.name, func(t *testing.T) {
				pm := ParsePath(tc.input)
				ctx := BuildRenameContext(pm, tvMedia, ".mkv")
				if gotWS, _ := ctx["webSource"].(string); gotWS != tc.wantWeb {
					t.Fatalf("ctx[webSource] = %q, want %q", gotWS, tc.wantWeb)
				}
				if gotRG, _ := ctx["releaseGroup"].(string); gotRG != tc.wantRG {
					t.Fatalf("ctx[releaseGroup] = %q, want %q", gotRG, tc.wantRG)
				}
				out, err := RenderRenamePath(issue325TVAtFormat, ctx, "")
				if err != nil {
					t.Fatalf("RenderRenamePath err = %v", err)
				}
				if out != tc.wantOut {
					t.Fatalf("out = %q, want %q", out, tc.wantOut)
				}
			})
		}
	})

	t.Run("synthetic_nf_at_nf_never_leaves_trailing_at_or_dup", func(t *testing.T) {
		pm := &domain.ParsedMedia{
			Title:              "Grotesqqque",
			Year:               "2026",
			Type:               domain.MediaTypeTV,
			BeginSeason:        intPtr(1),
			BeginEpisode:       intPtr(1),
			ResourcePix:        "1080p",
			WebSource:          "NF",
			ReleaseGroupSource: "NF@NF",
		}
		ctx := BuildRenameContext(pm, tvMedia, ".mkv")
		if gotRG, _ := ctx["releaseGroup"].(string); gotRG != "" {
			t.Fatalf("ctx[releaseGroup] = %q, want empty", gotRG)
		}
		out, err := RenderRenamePath(issue325TVAtFormat, ctx, "")
		if err != nil {
			t.Fatalf("RenderRenamePath err = %v", err)
		}
		want := "Grotesqqque (2026)/Season 1/Grotesqqque S01E01 1080p.NF.mkv"
		if out != want {
			t.Fatalf("out = %q, want %q", out, want)
		}
	})

	t.Run("issue115_multi_segment_group_protection", func(t *testing.T) {
		opts := ParseOptions{CustomReleaseGroups: []string{"AlphaTeam", "BetaSub", "GammaEnc"}}
		pm := ParseWithOptions("Some.Anime.S01E11.1080p.CR.WEB-DL.AAC-B-Global@GammaEnc.mkv", "", nil, true, opts)
		ctx := BuildRenameContext(pm, tvMedia, ".mkv")
		if gotWS, _ := ctx["webSource"].(string); gotWS != "CR" {
			t.Fatalf("ctx[webSource] = %q, want CR", gotWS)
		}
		if gotRG, _ := ctx["releaseGroup"].(string); gotRG != "B-Global@GammaEnc" {
			t.Fatalf("ctx[releaseGroup] = %q, want B-Global@GammaEnc", gotRG)
		}
	})
}
