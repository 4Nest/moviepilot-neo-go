package metainfo

import (
	"context"
	"path"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue498AppleTVWebSourcePositive(t *testing.T) {
	p := NewEngine(ParseOptions{})
	ctx := context.Background()

	cases := []struct {
		name        string
		title       string
		wantWeb     string
		wantResType string
	}{
		{
			name:        "scene_dot_Apple_TV_plus",
			title:       "Severance.S01E01.2022.1080p.Apple TV+.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "Apple TV+",
			wantResType: "WEB-DL",
		},
		{
			name:        "scene_space_Apple_TV_plus",
			title:       "Severance S01E01 2022 1080p Apple TV+ WEB-DL H264-ADWeb.mkv",
			wantWeb:     "Apple TV+",
			wantResType: "WEB-DL",
		},
		{
			name:        "anime_bracket_Apple_TV_plus",
			title:       "[Test] Some Anime - 01 [2021.1080p.Apple TV+.WEB-DL.H.264.AAC-ADWeb].mkv",
			wantWeb:     "Apple TV+",
			wantResType: "WEB-DL",
		},
		{
			name:        "anime_standalone_bracket_Apple_TV_plus",
			title:       "[Test] Some Anime - 01 [1080p][Apple TV+][WEB-DL].mkv",
			wantWeb:     "Apple TV+",
			wantResType: "WEB-DL",
		},
		{
			name:        "scene_dot_Apple_TV_no_plus",
			title:       "Severance.S01E01.2022.1080p.Apple TV.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "Apple TV",
			wantResType: "WEB-DL",
		},
		{
			name:        "scene_space_Apple_TV_with_tech_neighbors",
			title:       "Severance S01E01 2022 1080p Apple TV WEB-DL H264-ADWeb.mkv",
			wantWeb:     "Apple TV",
			wantResType: "WEB-DL",
		},
		{
			name:        "anime_standalone_bracket_Apple_TV",
			title:       "[Test] Some Anime - 01 [1080p][Apple TV][WEB-DL].mkv",
			wantWeb:     "Apple TV",
			wantResType: "WEB-DL",
		},
		{
			name:        "compact_AppleTV_plus",
			title:       "Severance.S01E01.2022.1080p.AppleTV+.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "Apple TV+",
			wantResType: "WEB-DL",
		},
		{
			name:        "compact_AppleTV",
			title:       "Severance.S01E01.2022.1080p.AppleTV.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "Apple TV",
			wantResType: "WEB-DL",
		},
		{
			name:        "lowercase_apple_tv_plus_not_truncated_by_short_match",
			title:       "Severance.S01E01.2022.1080p.apple tv+.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "Apple TV+",
			wantResType: "WEB-DL",
		},
		{
			name:        "existing_ATVP_unchanged",
			title:       "Severance.S01E01.2022.1080p.ATVP.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "ATVP",
			wantResType: "WEB-DL",
		},
		{
			name:        "existing_DSNP_unchanged",
			title:       "Show.S01E01.2022.1080p.DSNP.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "DSNP",
			wantResType: "WEB-DL",
		},
		{
			name:        "existing_NF_unchanged",
			title:       "Show.S01E01.2022.1080p.NF.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "NF",
			wantResType: "WEB-DL",
		},
		{
			name:        "existing_AMZN_unchanged",
			title:       "Show.S01E01.2022.1080p.AMZN.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "AMZN",
			wantResType: "WEB-DL",
		},
		{
			name:        "existing_HMAX_unchanged",
			title:       "Show.S01E01.2022.1080p.HMAX.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "HMAX",
			wantResType: "WEB-DL",
		},
		{
			name:        "existing_CR_unchanged",
			title:       "Show.S01E01.2022.1080p.CR.WEB-DL.H264.AAC-ADWeb.mkv",
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := p.Parse(ctx, tc.title, "", []string{"downloads", "tv"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err = %v", tc.title, err)
			}
			if pm.WebSource != tc.wantWeb {
				t.Fatalf("Parse(%q).WebSource = %q, want %q", tc.title, pm.WebSource, tc.wantWeb)
			}
			if pm.ResourceType != tc.wantResType {
				t.Fatalf("Parse(%q).ResourceType = %q, want %q", tc.title, pm.ResourceType, tc.wantResType)
			}
		})
	}
}

func TestIssue498AppleTVCustomIdentifierRewrite(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name  string
		rules []string
		title string
		want  string
	}{
		{
			name:  "plain_ATVP_to_Apple_TV_plus",
			rules: []string{"ATVP => Apple TV+"},
			title: "[Test] Some Anime - 01 [2021.1080p.ATVP.WEB-DL.H.264.AAC-ADWeb].mkv",
			want:  "Apple TV+",
		},
		{
			name:  "regex_lookaround_ATVP_to_Apple_TV_plus",
			rules: []string{`(?<=[\W_])ATVP(?=[\W_]) => Apple TV+`},
			title: "[Test] Some Anime - 01 [2021.1080p.ATVP.WEB-DL.H.264.AAC-ADWeb].mkv",
			want:  "Apple TV+",
		},
		{
			name:  "scene_ATVP_to_Apple_TV_plus",
			rules: []string{"ATVP => Apple TV+"},
			title: "Severance.S01E01.2022.1080p.ATVP.WEB-DL.H264.AAC-ADWeb.mkv",
			want:  "Apple TV+",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewEngine(ParseOptions{CustomIdentifiers: tc.rules})
			pm, err := p.Parse(ctx, tc.title, "", []string{"downloads", "tv"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err = %v", tc.title, err)
			}
			if pm.WebSource != tc.want {
				t.Fatalf("Parse(%q) with rules %v: WebSource = %q, want %q", tc.title, tc.rules, pm.WebSource, tc.want)
			}
		})
	}
}

func TestIssue498AppleTVWebSourceNegatives(t *testing.T) {
	p := NewEngine(ParseOptions{})
	ctx := context.Background()

	negatives := []struct {
		name  string
		title string
	}{
		{"plain_apple_title", "Apple.2020.1080p.WEB-DL.H264-TestWeb.mkv"},
		{"separate_apple_and_tv", "Apple.Pie.2020.1080p.TV.Show.H264-TestWeb.mkv"},
		{"word_substring_left_Pineapple_TV", "Show.S01E01.1080p.Pineapple TV.WEB-DL.H264-TestWeb.mkv"},
		{"word_substring_left_MyApple_TV", "Show.S01E01.1080p.MyApple TV.WEB-DL.H264-TestWeb.mkv"},
		{"word_substring_right_Apple_TVShow", "Show.S01E01.1080p.Apple TVShow.WEB-DL.H264-TestWeb.mkv"},
		{"hyphen_right_Apple_TV_Series", "Show.S01E01.1080p.Apple TV-Series.WEB-DL.H264-TestWeb.mkv"},
		{"hyphen_left_Big_Apple_TV", "Show.S01E01.1080p.Big-Apple TV.WEB-DL.H264-TestWeb.mkv"},
		{"plus_followed_by_digit", "Show.S01E01.1080p.Apple TV+1.WEB-DL.H264-TestWeb.mkv"},
		{"double_plus", "Show.S01E01.1080p.Apple TV++.WEB-DL.H264-TestWeb.mkv"},
		{"scene_title_with_Apple_TV", "The Apple TV Show 2024 1080p WEB-DL H264-TestWeb.mkv"},
		{"anime_title_with_Big_Apple_TV_Show", "[TestSub] Big Apple TV Show - 01 [1080p][WEB-DL].mkv"},
		{"anime_title_adjacent_close_bracket", "[TestSub]Apple TV Story - 01 [1080p][WEB-DL].mkv"},
	}

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := p.Parse(ctx, tc.title, "", []string{"downloads", "tv"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err = %v", tc.title, err)
			}
			if pm.WebSource != "" {
				t.Fatalf("expected empty WebSource for %q, got %q", tc.title, pm.WebSource)
			}
		})
	}
}

func TestIssue498AppleTVPlusIdempotentRenameWithAtGroup(t *testing.T) {
	tvMedia := &domain.MediaInfo{
		Title:  "Severance",
		Year:   "2022",
		Type:   domain.MediaTypeTV,
		Season: intPtr(1),
		TMDBID: 95396,
	}

	pm1 := ParsePath("Severance S01E01 1080p.Apple TV+@ADWeb.mkv")
	if pm1.WebSource != "Apple TV+" {
		t.Fatalf("ParsePath WebSource = %q, want Apple TV+", pm1.WebSource)
	}
	ctx1 := BuildRenameContext(pm1, tvMedia, ".mkv")
	if gotRG, _ := ctx1["releaseGroup"].(string); gotRG != "ADWeb" {
		t.Fatalf("ctx[releaseGroup] = %q, want ADWeb", gotRG)
	}
	out1, err := RenderRenamePath(issue325TVAtFormat, ctx1, "")
	if err != nil {
		t.Fatalf("RenderRenamePath(pass1) err = %v", err)
	}
	want := "Severance (2022)/Season 1/Severance S01E01 1080p.Apple TV+@ADWeb.mkv"
	if out1 != want {
		t.Fatalf("pass1 = %q, want %q", out1, want)
	}

	pm2 := ParsePath(path.Base(out1))
	out2, err := RenderRenamePath(issue325TVAtFormat, BuildRenameContext(pm2, tvMedia, ".mkv"), "")
	if err != nil {
		t.Fatalf("RenderRenamePath(pass2) err = %v", err)
	}
	if out2 != out1 {
		t.Fatalf("二次整理不幂等: pass1=%q pass2=%q", out1, out2)
	}
}
