package filter

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestDiagnoseStructuredFilterProfiles_DetectsRealConflictsAndRedundancy(t *testing.T) {
	profiles := []domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				RequireChineseSub: true,
				BlockedSources:    []string{"BLU", "CAM", "HDRip"},
				BlockedResolutions: []string{"720p"},
				BlockDVP5:         true,
				ExcludePatterns:   []string{"CAM|HDTC|BDMV|DIY原盘|HDRip|720p"},
			},
		},
		{
			Name:      "华语电影",
			Enabled:   true,
			MediaType: "电影",
			Category:  "华语电影",
			L1: domain.L1HardGates{
				MinSizeGBPerEpisode: 10,
				MaxSizeGBPerEpisode: 2,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "Tier 0: 720p 兜底", Resolutions: []string{"720p"}},
				{Name: "Tier 1: 4K 宽档", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
				{Name: "Tier 2: 4K HEVC 窄档", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}, VideoCodecs: []string{"H.265"}},
				{Name: "Tier 3: 仅 DVP5", Dynamic: []string{"DVP5"}},
			},
		},
		{
			Name:      "华语电影重复组",
			Enabled:   true,
			MediaType: "电影",
			Category:  "华语电影",
			L2Tiers: []domain.L2QualityTier{
				{Name: "Tier 0: 4K", Resolutions: []string{"2160p"}},
			},
		},
	}

	report := DiagnoseStructuredFilterProfiles(profiles, nil)
	if report.Summary.ProfileCount != 3 || report.Summary.EnabledCount != 3 {
		t.Fatalf("unexpected summary counts: %+v", report.Summary)
	}

	hasCode := func(code, profile string) bool {
		for _, it := range report.Issues {
			if it.Code == code && (profile == "" || it.Profile == profile) {
				return true
			}
		}
		return false
	}

	for _, want := range []struct {
		code    string
		profile string
	}{
		{"PREFILTER_SUB_CONFLICT", "华语电影"},
		{"REDUNDANT_EXCLUDE_REGEX", "全局前置"},
		{"RISKY_DIY_REGEX", "全局前置"},
		{"INVALID_SIZE_RANGE", "华语电影"},
		{"TIER_BLOCKED_BY_L1", "华语电影"},
		{"TIER_SHADOWED_BY_PREV", "华语电影"},
		{"CATEGORY_ROUTING_OVERLAP", "华语电影重复组"},
	} {
		if !hasCode(want.code, want.profile) {
			t.Fatalf("expected diagnostic code %s for %s, got issues=%+v", want.code, want.profile, report.Issues)
		}
	}
	if report.Summary.Errors == 0 || report.Summary.Warnings == 0 {
		t.Fatalf("expected both errors and warnings, got %+v", report.Summary)
	}
}

func TestDiagnoseStructuredFilterProfiles_CleanConfigZeroIssues(t *testing.T) {
	profiles := []domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				BlockedSources:     []string{"BLU", "CAM", "DVD", "DVDRip", "HDRip"},
				BlockedResolutions: []string{"720p", "480p"},
				BlockDVP5:          true,
				ExcludePatterns:    []string{"SAMPLE|预告|花絮"},
			},
		},
		{
			Name:      "欧美电影",
			Enabled:   true,
			MediaType: "电影",
			Category:  "外语电影",
			L1: domain.L1HardGates{
				RequireChineseSub: true,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K REMUX", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
				{Name: "4K WEB-DL HEVC", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}, VideoCodecs: []string{"H.265"}},
				{Name: "4K WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
				{Name: "1080p 兜底", Resolutions: []string{"1080p"}},
			},
		},
	}

	report := DiagnoseStructuredFilterProfiles(profiles, nil)
	if report.Summary.Total != 0 {
		t.Fatalf("expected clean config to have 0 issues, got %+v", report.Issues)
	}
}
