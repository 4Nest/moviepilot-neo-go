package metainfo

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestTrailingHyphenPlatformAndBGlobalGroup(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name       string
		input      string
		opts       ParseOptions
		wantTitle  string
		wantSeason int
		wantEp     int
		wantWeb    string
		wantTeam   string
		wantSource string
	}{
		{
			name:       "tail_hyphen_bglobal_webdl",
			input:      "Show.S01E01.1080p.WEB-DL-B-Global.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "B-Global",
			wantSource: "B-Global",
		},
		{
			name:       "tail_hyphen_bglobal_after_aac",
			input:      "Show.S01E01.1080p.WEB-DL.H264.AAC-B-Global.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "B-Global",
			wantSource: "B-Global",
		},
		{
			name:       "tail_hyphen_bglobal_no_ext",
			input:      "Show.S01E01.1080p.WEB-DL-B-Global",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "B-Global",
			wantSource: "B-Global",
		},
		{
			name:       "tail_hyphen_bglobal_custom_group",
			input:      "Show.S01E01.1080p.WEB-DL-B-Global.mkv",
			opts:       ParseOptions{CustomReleaseGroups: []string{"B-Global"}},
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "B-Global",
			wantSource: "B-Global",
		},
		{
			name:       "tail_dot_bglobal_is_websource_not_global_team",
			input:      "Show.S01E01.1080p.WEB-DL.B-Global.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "B-Global",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "middle_dot_bglobal_with_explicit_group",
			input:      "Show.S01E01.1080p.B-Global.WEB-DL.H264.AAC-TestWeb.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "B-Global",
			wantTeam:   "TestWeb",
			wantSource: "TestWeb",
		},
		{
			name:       "tail_hyphen_bintl_webdl",
			input:      "Show.S01E01.1080p.WEB-DL-B-Intl.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "B-Intl",
			wantSource: "B-Intl",
		},
		{
			name:       "tail_dot_bintl_is_websource_not_intl_team",
			input:      "Show.S01E01.1080p.WEB-DL.B-Intl.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "B-Intl",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "tail_hyphen_atx_webdl",
			input:      "Show.S01E01.1080p.WEB-DL-AT-X.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "AT-X",
			wantSource: "AT-X",
		},
		{
			name:       "tail_dot_atx_is_websource_not_x_team",
			input:      "Show.S01E01.1080p.WEB-DL.AT-X.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "AT-X",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "tail_hyphen_unext_webdl",
			input:      "Show.S01E01.1080p.WEB-DL-U-NEXT.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "U-NEXT",
			wantSource: "U-NEXT",
		},
		{
			name:       "tail_dot_unext_is_websource_not_next_team",
			input:      "Show.S01E01.1080p.WEB-DL.U-NEXT.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "U-NEXT",
			wantTeam:   "",
			wantSource: "",
		},
		{
			name:       "tail_at_chain_bglobal_preserved",
			input:      "Show.S01E01.1080p.WEB-DL.AAC-B-Global@GammaEnc.mkv",
			wantTitle:  "Show",
			wantSeason: 1,
			wantEp:     1,
			wantWeb:    "",
			wantTeam:   "GammaEnc",
			wantSource: "B-Global@GammaEnc",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := NewEngine(tc.opts)
			pm, err := eng.Parse(ctx, tc.input, "", nil, false)
			if err != nil {
				t.Fatalf("Parse(%q) err=%v", tc.input, err)
			}
			if pm.Title != tc.wantTitle {
				t.Fatalf("Title=%q want=%q", pm.Title, tc.wantTitle)
			}
			if pm.BeginSeason == nil || *pm.BeginSeason != tc.wantSeason {
				t.Fatalf("BeginSeason=%v want=%d", pm.BeginSeason, tc.wantSeason)
			}
			if pm.BeginEpisode == nil || *pm.BeginEpisode != tc.wantEp {
				t.Fatalf("BeginEpisode=%v want=%d", pm.BeginEpisode, tc.wantEp)
			}
			if pm.WebSource != tc.wantWeb {
				t.Fatalf("WebSource=%q want=%q", pm.WebSource, tc.wantWeb)
			}
			if pm.ResourceTeam != tc.wantTeam {
				t.Fatalf("ResourceTeam=%q want=%q", pm.ResourceTeam, tc.wantTeam)
			}
			if pm.ReleaseGroupSource != tc.wantSource {
				t.Fatalf("ReleaseGroupSource=%q want=%q", pm.ReleaseGroupSource, tc.wantSource)
			}
		})
	}
}

func TestParenSlashEpisodeAndPathSplitGuard(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{})

	t.Run("LooksLikeFilePath保护括号内斜杠且不伤真实路径", func(t *testing.T) {
		notPaths := []string{
			"某番剧 (12/60) 1080p.mkv",
			"Sample Show (12/60) 1080p.mkv",
			"某番剧 - 12 (12/60) 1080p.mkv",
			"某番剧 [12/60] 1080p.mkv",
			"Sample Show [12/60] 1080p.mkv",
			"某番剧（12/60）1080p.mkv",
			"某番剧【12/60】1080p.mkv",
			"Sample Show (CHS/CHT) 1080p.mkv",
		}
		for _, s := range notPaths {
			if LooksLikeFilePath(s) {
				t.Errorf("LooksLikeFilePath(%q) = true, want false", s)
			}
		}

		realPaths := []string{
			"/Anime/Show (2024)/S01E01.mkv",
			"Anime/Show (2024)/S01E01.mkv",
			"/Anime/Show (2024)/Season 01/Show - S01E01.mkv",
			"Anime/日番/示例番剧 (2024)/Season 01/示例番剧 - S01E01.mkv",
			"/Anime/Show (2024)/某番剧 (12/60) 1080p.mkv",
		}
		for _, s := range realPaths {
			if !LooksLikeFilePath(s) {
				t.Errorf("LooksLikeFilePath(%q) = false, want true", s)
			}
		}
	})

	t.Run("括号分数集号全方言正确提取且不截断片名", func(t *testing.T) {
		cases := []struct {
			name       string
			input      string
			wantTitle  string
			wantSeason *int
			wantEp     int
			wantPix    string
			wantTeam   string
			wantDirs   int
		}{
			{
				name:      "cn_paren_fraction_1080p",
				input:     "某番剧 (12/60) 1080p.mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "en_paren_fraction_1080p",
				input:     "Sample Show (12/60) 1080p.mkv",
				wantTitle: "Sample Show",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "cn_dash_ep_plus_paren_fraction",
				input:     "某番剧 - 12 (12/60) 1080p.mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "cn_square_bracket_fraction",
				input:     "某番剧 [12/60] 1080p.mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "en_square_bracket_fraction",
				input:     "Sample Show [12/60] 1080p.mkv",
				wantTitle: "Sample Show",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "cn_fullwidth_paren_fraction",
				input:     "某番剧（12/60）1080p.mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "cn_fullwidth_bracket_fraction",
				input:     "某番剧【12/60】1080p.mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
			},
			{
				name:      "fansub_group_paren_fraction",
				input:     "[SubGroup] 某番剧 (12/60) [1080p].mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
				wantTeam:  "SubGroup",
			},
			{
				name:      "fansub_group_square_fraction",
				input:     "[SubGroup] 某番剧 [12/60] [1080p].mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
				wantTeam:  "SubGroup",
			},
			{
				name:       "cn_with_season_and_fraction",
				input:      "某番剧 S02 (12/60) 1080p.mkv",
				wantTitle:  "某番剧",
				wantSeason: intPtr(2),
				wantEp:     12,
				wantPix:    "1080p",
			},
			{
				name:       "en_with_season_and_fraction",
				input:      "Sample Show S02 (12/60) 1080p.mkv",
				wantTitle:  "Sample Show",
				wantSeason: intPtr(2),
				wantEp:     12,
				wantPix:    "1080p",
			},
			{
				name:      "cn_paren_fraction_no_ext",
				input:     "某番剧 (12/60)",
				wantTitle: "某番剧",
				wantEp:    12,
			},
			{
				name:      "real_path_with_paren_fraction_filename",
				input:     "/Anime/Show (2024)/某番剧 (12/60) 1080p.mkv",
				wantTitle: "某番剧",
				wantEp:    12,
				wantPix:   "1080p",
				wantDirs:  2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pm, err := eng.Parse(ctx, tc.input, "", nil, false)
				if err != nil {
					t.Fatalf("Parse(%q) err=%v", tc.input, err)
				}
				if pm.Title != tc.wantTitle {
					t.Fatalf("Title=%q want=%q (DirChain=%v)", pm.Title, tc.wantTitle, pm.DirChain)
				}
				if pm.Type != domain.MediaTypeTV {
					t.Fatalf("Type=%q want=%q", pm.Type, domain.MediaTypeTV)
				}
				if tc.wantSeason == nil {
					if pm.BeginSeason != nil {
						t.Fatalf("BeginSeason=%v want=nil", *pm.BeginSeason)
					}
				} else if pm.BeginSeason == nil || *pm.BeginSeason != *tc.wantSeason {
					t.Fatalf("BeginSeason=%v want=%d", pm.BeginSeason, *tc.wantSeason)
				}
				if pm.BeginEpisode == nil || *pm.BeginEpisode != tc.wantEp {
					t.Fatalf("BeginEpisode=%v want=%d", pm.BeginEpisode, tc.wantEp)
				}
				if pm.EndEpisode != nil {
					t.Fatalf("EndEpisode=%v want=nil", *pm.EndEpisode)
				}
				if pm.TotalEpisode != 1 {
					t.Fatalf("TotalEpisode=%d want=1", pm.TotalEpisode)
				}
				if pm.ResourcePix != tc.wantPix {
					t.Fatalf("ResourcePix=%q want=%q", pm.ResourcePix, tc.wantPix)
				}
				if pm.ResourceTeam != tc.wantTeam {
					t.Fatalf("ResourceTeam=%q want=%q", pm.ResourceTeam, tc.wantTeam)
				}
				if len(pm.DirChain) != tc.wantDirs {
					t.Fatalf("DirChain=%v len=%d want=%d", pm.DirChain, len(pm.DirChain), tc.wantDirs)
				}
			})
		}
	})

	t.Run("真实带年份括号目录路径保持原语义", func(t *testing.T) {
		pm, err := eng.Parse(ctx, "/Anime/Show (2024)/S01E01.mkv", "", nil, false)
		if err != nil {
			t.Fatalf("Parse err=%v", err)
		}
		if pm.Title != "Show" || pm.Year != "2024" {
			t.Fatalf("Title=%q Year=%q want Show/2024", pm.Title, pm.Year)
		}
		if pm.BeginSeason == nil || *pm.BeginSeason != 1 || pm.BeginEpisode == nil || *pm.BeginEpisode != 1 {
			t.Fatalf("S/E=(%v,%v) want (1,1)", pm.BeginSeason, pm.BeginEpisode)
		}
		if len(pm.DirChain) != 2 || pm.DirChain[0] != "Anime" || pm.DirChain[1] != "Show (2024)" {
			t.Fatalf("DirChain=%v want [Anime Show (2024)]", pm.DirChain)
		}
	})

	t.Run("非法分数与技术比例绝不误判为集号", func(t *testing.T) {
		rejects := []string{
			"16/9",
			"4/3",
			"60/12",
			"1080/60",
			"720/1080",
			"1280/720",
			"1920/1080",
			"2024/2025",
			"00/12",
			"1/1",
			"24000/1001",
		}
		for _, tok := range rejects {
			if ep, ok := parseBracketFractionEpisodeInner(tok); ok {
				t.Errorf("parseBracketFractionEpisodeInner(%q) = (%d, true), want false", tok, ep)
			}
		}
	})
}
