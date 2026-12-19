package metainfo

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestIssue120BIntlN0To6MatrixWithPrefixGroup(t *testing.T) {
	ctx := context.Background()
	techWords := []string{"WEB-DL", "1080p", "AVC", "8bit", "AAC", "MKV"}

	engines := []struct {
		name   string
		engine *Engine
	}{
		{name: "default", engine: NewEngine(ParseOptions{})},
		{name: "custom_bintl_group_configured", engine: NewEngine(ParseOptions{CustomReleaseGroups: []string{"B-Intl"}})},
		{name: "custom_prefix_and_bintl_configured", engine: NewEngine(ParseOptions{CustomReleaseGroups: []string{"AlphaTeam", "Beta-Studio", "B-Intl"}})},
	}

	prefixLayouts := []struct {
		name      string
		prefix    string
		body      string
		wantGroup string
	}{
		{name: "AlphaTeam_SxxExx", prefix: "[AlphaTeam]", body: "Sample Show S01E01", wantGroup: "AlphaTeam"},
		{name: "AlphaTeam_DashEp", prefix: "[AlphaTeam]", body: "Sample Anime - 04", wantGroup: "AlphaTeam"},
		{name: "BetaStudio_SxxExx", prefix: "[Beta-Studio]", body: "Sample Show S01E01", wantGroup: "Beta-Studio"},
		{name: "BetaStudio_DashEp", prefix: "[Beta-Studio]", body: "Sample Anime - 04", wantGroup: "Beta-Studio"},
	}

	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			for _, layout := range prefixLayouts {
				for n := 0; n <= len(techWords); n++ {
					inner := "B-Intl"
					if n > 0 {
						inner += " " + strings.Join(techWords[:n], " ")
					}
					filename := fmt.Sprintf("%s %s [%s].mkv", layout.prefix, layout.body, inner)
					t.Run(fmt.Sprintf("%s_N%d", layout.name, n), func(t *testing.T) {
						pm, err := eng.engine.Parse(ctx, filename, "", []string{"downloads", "anime"}, true)
						if err != nil {
							t.Fatalf("Parse(%q) err: %v", filename, err)
						}
						if pm.WebSource != "B-Intl" {
							t.Fatalf("WebSource=%q, want %q (filename=%q)", pm.WebSource, "B-Intl", filename)
						}
						if pm.ResourceTeam != layout.wantGroup {
							t.Fatalf("ResourceTeam=%q, want %q (filename=%q)", pm.ResourceTeam, layout.wantGroup, filename)
						}
						if pm.ReleaseGroupSource != layout.wantGroup {
							t.Fatalf("ReleaseGroupSource=%q, want %q (filename=%q)", pm.ReleaseGroupSource, layout.wantGroup, filename)
						}
					})
				}
			}
		})
	}

	t.Run("full_anime_sample_with_chinese_sub_bracket", func(t *testing.T) {
		p := NewEngine(ParseOptions{})
		filename := "[AlphaTeam] Sample Anime - 04 [B-Intl WEB-DL 1080P AVC 8Bit AAC MKV][简繁内封].mkv"
		pm, err := p.Parse(ctx, filename, "", []string{"downloads", "anime"}, true)
		if err != nil {
			t.Fatalf("Parse(%q) err: %v", filename, err)
		}
		if pm.WebSource != "B-Intl" {
			t.Fatalf("WebSource=%q, want B-Intl", pm.WebSource)
		}
		if pm.ResourceTeam != "AlphaTeam" || pm.ReleaseGroupSource != "AlphaTeam" {
			t.Fatalf("team/source=(%q, %q), want (AlphaTeam, AlphaTeam)", pm.ResourceTeam, pm.ReleaseGroupSource)
		}
		if pm.ResourcePix != "1080p" || pm.ResourceType != "WEB-DL" || pm.VideoEncode != "AVC" || pm.VideoBit != "8bit" || pm.AudioEncode != "AAC" {
			t.Fatalf("unexpected specs: pix=%q type=%q vcodec=%q bit=%q acodec=%q",
				pm.ResourcePix, pm.ResourceType, pm.VideoEncode, pm.VideoBit, pm.AudioEncode)
		}
	})
}

func TestIssue120BIntlWithoutPrefixGroupParity(t *testing.T) {
	p := NewEngine(ParseOptions{})
	ctx := context.Background()
	techWords := []string{"WEB-DL", "1080p", "AVC", "8bit", "AAC", "MKV"}

	platforms := []struct {
		token string
		want  string
	}{
		{token: "B-Intl", want: "B-Intl"},
		{token: "b-intl", want: "B-Intl"},
		{token: "B-Global", want: "B-Global"},
		{token: "Baha", want: "Baha"},
	}

	for _, plat := range platforms {
		for n := 0; n <= len(techWords); n++ {
			inner := plat.token
			if n > 0 {
				inner += " " + strings.Join(techWords[:n], " ")
			}
			for _, body := range []string{"Sample Show S01E01", "Sample Anime - 04"} {
				filename := fmt.Sprintf("%s [%s].mkv", body, inner)
				t.Run(fmt.Sprintf("%s_%s_N%d", plat.token, strings.ReplaceAll(body, " ", "_"), n), func(t *testing.T) {
					pm, err := p.Parse(ctx, filename, "", []string{"downloads", "anime"}, true)
					if err != nil {
						t.Fatalf("Parse(%q) err: %v", filename, err)
					}
					if pm.WebSource != plat.want {
						t.Fatalf("WebSource=%q, want %q (filename=%q)", pm.WebSource, plat.want, filename)
					}
					if pm.ResourceTeam != "" || pm.ReleaseGroupSource != "" {
						t.Fatalf("expected empty team/source without prefix group, got (%q, %q) for %q",
							pm.ResourceTeam, pm.ReleaseGroupSource, filename)
					}
				})
			}
		}
	}

	leadingAndSceneCases := []struct {
		name     string
		filename string
		wantWeb  string
		wantTeam string
	}{
		{name: "leading_bintl_bracket", filename: "[B-Intl] Sample Anime - 04 [1080p].mkv", wantWeb: "B-Intl"},
		{name: "leading_bintl_webdl_bracket", filename: "[B-Intl WEB-DL] Sample Anime - 04.mkv", wantWeb: "B-Intl"},
		{name: "leading_bglobal_bracket", filename: "[B-Global] Sample Anime - 04 [1080p].mkv", wantWeb: "B-Global"},
		{name: "leading_bglobal_webdl_bracket", filename: "[B-Global WEB-DL] Sample Anime - 04.mkv", wantWeb: "B-Global"},
		{name: "leading_bintl_before_group", filename: "[B-Intl][AlphaTeam] Sample Anime - 04 [1080p].mkv", wantWeb: "B-Intl", wantTeam: "AlphaTeam"},
		{name: "scene_dot_bintl", filename: "Sample.S01E01.1080p.B-Intl.WEB-DL.mkv", wantWeb: "B-Intl"},
		{name: "scene_dot_bintl_lowercase", filename: "Sample.S01E01.1080p.b-intl.WEB-DL.mkv", wantWeb: "B-Intl"},
	}

	for _, tc := range leadingAndSceneCases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := p.Parse(ctx, tc.filename, "", []string{"downloads", "anime"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err: %v", tc.filename, err)
			}
			if pm.WebSource != tc.wantWeb {
				t.Fatalf("WebSource=%q, want %q", pm.WebSource, tc.wantWeb)
			}
			if pm.ResourceTeam != tc.wantTeam || pm.ReleaseGroupSource != tc.wantTeam {
				t.Fatalf("team/source=(%q, %q), want (%q, %q)", pm.ResourceTeam, pm.ReleaseGroupSource, tc.wantTeam, tc.wantTeam)
			}
		})
	}
}

func TestIssue120PlatformTechNodesAndOrder(t *testing.T) {
	p := NewEngine(ParseOptions{})
	ctx := context.Background()

	cases := []struct {
		name       string
		filename   string
		opts       ParseOptions
		wantWeb    string
		wantTeam   string
		wantSource string
	}{
		{
			name:       "bintl_middle_of_tech_bracket",
			filename:   "[AlphaTeam] Sample Anime - 04 [1080p B-Intl WEB-DL].mkv",
			wantWeb:    "B-Intl",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "viu_webdl_1080p",
			filename:   "[AlphaTeam] Sample Anime - 04 [Viu WEB-DL 1080p].mkv",
			wantWeb:    "Viu",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "viu_standalone_no_prefix",
			filename:   "[Viu] Sample Anime - 04 [1080p].mkv",
			wantWeb:    "Viu",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "hidive_webdl_1080p",
			filename:   "[AlphaTeam] Sample Anime - 04 [HIDIVE WEB-DL 1080p].mkv",
			wantWeb:    "HIDIVE",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "hidive_standalone_no_prefix",
			filename:   "[HIDIVE] Sample Anime - 04 [1080p].mkv",
			wantWeb:    "HIDIVE",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "dsnp_webdl_1080p",
			filename:   "[AlphaTeam] Sample Anime - 04 [DSNP WEB-DL 1080p].mkv",
			wantWeb:    "DSNP",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "nf_webdl_1080p",
			filename:   "[AlphaTeam] Sample Anime - 04 [NF WEB-DL 1080p].mkv",
			wantWeb:    "NF",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "iqiyi_webdl_1080p",
			filename:   "[AlphaTeam] Sample Anime - 04 [iQIYI WEB-DL 1080p].mkv",
			wantWeb:    "iQIYI",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "wetv_webdl_1080p",
			filename:   "[AlphaTeam] Sample Anime - 04 [WeTV WEB-DL 1080p].mkv",
			wantWeb:    "WeTV",
			wantTeam:   "AlphaTeam",
			wantSource: "AlphaTeam",
		},
		{
			name:       "explicit_tail_bintl_at_group",
			filename:   "Sample.Anime.S01E01.1080p.WEB-DL.AAC-B-Intl@GammaEnc.mkv",
			opts:       ParseOptions{CustomReleaseGroups: []string{"GammaEnc"}},
			wantWeb:    "",
			wantTeam:   "GammaEnc",
			wantSource: "B-Intl@GammaEnc",
		},
		{
			name:       "explicit_tail_bintl_at_unknown_group",
			filename:   "Sample.Anime.S01E01.1080p.WEB-DL.AAC-B-Intl@GammaEnc.mkv",
			wantWeb:    "",
			wantTeam:   "GammaEnc",
			wantSource: "B-Intl@GammaEnc",
		},
		{
			name:       "explicit_tail_bintl_and_group_custom",
			filename:   "Sample.Anime.S01E01.1080p.WEB-DL.AAC-B-Intl@GammaEnc.mkv",
			opts:       ParseOptions{CustomReleaseGroups: []string{"B-Intl", "GammaEnc"}},
			wantWeb:    "",
			wantTeam:   "B-Intl@GammaEnc",
			wantSource: "B-Intl@GammaEnc",
		},
		{
			name:       "existing_platforms_control_bglobal_bg_baha_cr",
			filename:   "Sample.Anime.S01E01.1080p.BG.WEB-DL.AAC-BetaSub.mkv",
			wantWeb:    "B-Global",
			wantTeam:   "BetaSub",
			wantSource: "BetaSub",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := p
			if len(tc.opts.CustomReleaseGroups) > 0 {
				engine = NewEngine(tc.opts)
			}
			pm, err := engine.Parse(ctx, tc.filename, "", []string{"downloads", "anime"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err: %v", tc.filename, err)
			}
			if pm.WebSource != tc.wantWeb {
				t.Fatalf("WebSource=%q, want %q", pm.WebSource, tc.wantWeb)
			}
			if pm.ResourceTeam != tc.wantTeam {
				t.Fatalf("ResourceTeam=%q, want %q", pm.ResourceTeam, tc.wantTeam)
			}
			if pm.ReleaseGroupSource != tc.wantSource {
				t.Fatalf("ReleaseGroupSource=%q, want %q", pm.ReleaseGroupSource, tc.wantSource)
			}
		})
	}

	techPositive := []string{
		"B-Intl", "B-Intl WEB-DL", "B-Intl.WEB-DL", "B-Intl_WEB-DL", "1080p B-Intl WEB-DL",
		"Viu", "Viu WEB-DL", "Viu.WEB-DL", "Viu_WEB-DL",
		"NF", "NF WEB-DL", "NF.WEB-DL", "NF_WEB-DL",
		"HIDIVE", "HIDIVE WEB-DL",
		"DSNP", "DSNP WEB-DL",
		"iQIYI", "iQIYI WEB-DL",
		"WeTV", "WeTV WEB-DL",
	}
	for _, inner := range techPositive {
		if !isAnimeTechNode(inner) {
			t.Errorf("isAnimeTechNode(%q) = false, want true", inner)
		}
	}
}

func TestIssue120AntiFalsePositiveGuards(t *testing.T) {
	techNegative := []string{
		"NFT-Sub",
		"NFT-Sub WEB-DL",
		"NFGroup",
		"NFGroup WEB-DL",
		"ViolinClub",
		"ViolinClub WEB-DL",
		"ViuSub",
		"ViuSub WEB-DL",
		"B-IntlSub WEB-DL",
		"AlphaTeam",
		"Beta-Studio",
	}
	for _, inner := range techNegative {
		if isAnimeTechNode(inner) {
			t.Errorf("isAnimeTechNode(%q) = true, want false", inner)
		}
	}

	p := NewEngine(ParseOptions{})
	ctx := context.Background()
	cases := []struct {
		name      string
		filename  string
		wantGroup string
	}{
		{name: "nft_sub_sxxexx", filename: "[NFT-Sub] Sample Show S01E01 [1080p].mkv", wantGroup: "NFT-Sub"},
		{name: "nft_sub_dash", filename: "[NFT-Sub] Sample Anime - 04 [1080p].mkv", wantGroup: "NFT-Sub"},
		{name: "violin_club_sxxexx", filename: "[ViolinClub] Sample Show S01E01 [1080p].mkv", wantGroup: "ViolinClub"},
		{name: "violin_club_dash", filename: "[ViolinClub] Sample Anime - 04 [1080p].mkv", wantGroup: "ViolinClub"},
		{name: "nfgroup_webdl", filename: "[NFGroup] Sample Anime - 04 [WEB-DL].mkv", wantGroup: "NFGroup"},
		{name: "viusub_webdl", filename: "[ViuSub] Sample Anime - 04 [WEB-DL].mkv", wantGroup: "ViuSub"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := p.Parse(ctx, tc.filename, "", []string{"downloads", "anime"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err: %v", tc.filename, err)
			}
			if pm.WebSource != "" {
				t.Fatalf("expected empty WebSource for %q, got %q", tc.filename, pm.WebSource)
			}
			if pm.ResourceTeam != tc.wantGroup || pm.ReleaseGroupSource != tc.wantGroup {
				t.Fatalf("team/source=(%q, %q), want (%q, %q)", pm.ResourceTeam, pm.ReleaseGroupSource, tc.wantGroup, tc.wantGroup)
			}
		})
	}
}
