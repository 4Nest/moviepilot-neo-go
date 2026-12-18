package filter

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestL1AndCustomRulePatternsMatchTorrentLabels(t *testing.T) {
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "anime-label-profile",
			Enabled: true,
			L1: domain.L1HardGates{
				IncludePatterns: []string{"动画"},
				ExcludePatterns: []string{"禁转"},
			},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
		{
			Name:    "custom-rule-label-profile",
			Enabled: true,
			L1: domain.L1HardGates{
				IncludeRuleIDs: []string{"ANIME_TAG"},
			},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
	})
	eng.SetCustomRules([]domain.CustomFilterRule{
		{ID: "ANIME_TAG", Name: "动画标签", Include: "动画", Exclude: "x264"},
	})

	animeTor := &domain.TorrentInfo{
		Title:       "Sample Anime S01 2026 1080p BluRay x265 10bit-TestGroup",
		Description: "示例番剧 第一季 [01-12Fin]",
		Labels:      []string{"官方", "中字", "动画", "完结"},
	}
	dramaTor := &domain.TorrentInfo{
		Title:       "Sample Drama S01 2026 1080p BluRay x265 10bit-TestGroup",
		Description: "示例剧集 第一季 [01-12Fin]",
		Labels:      []string{"官方", "中字", "完结"},
	}
	noRepostAnime := &domain.TorrentInfo{
		Title:       "Sample Anime S01 2026 1080p BluRay x265 10bit-TestGroup",
		Description: "示例番剧 第一季",
		Labels:      []string{"动画", "禁转"},
	}

	dec, err := eng.Evaluate(context.Background(), "anime-label-profile", &domain.ParsedMedia{Title: "Sample Anime"}, animeTor)
	if err != nil || !dec.Passed {
		t.Fatalf("带「动画」标签的种子应通过 L1 IncludePatterns，实际 passed=%v reason=%s err=%v", dec.Passed, dec.RejectReason, err)
	}
	decDrama, err := eng.Evaluate(context.Background(), "anime-label-profile", &domain.ParsedMedia{Title: "Sample Drama"}, dramaTor)
	if err != nil || decDrama.Passed {
		t.Fatalf("无「动画」标签的种子应被 L1 IncludePatterns 拦截，实际 passed=%v err=%v", decDrama.Passed, err)
	}
	decNoRepost, err := eng.Evaluate(context.Background(), "anime-label-profile", &domain.ParsedMedia{Title: "Sample Anime"}, noRepostAnime)
	if err != nil || decNoRepost.Passed {
		t.Fatalf("带「禁转」标签的种子应被 L1 ExcludePatterns 拦截，实际 passed=%v err=%v", decNoRepost.Passed, err)
	}

	decCustom, err := eng.Evaluate(context.Background(), "custom-rule-label-profile", &domain.ParsedMedia{Title: "Sample Anime"}, animeTor)
	if err != nil || !decCustom.Passed {
		t.Fatalf("自定义过滤规则 Include 应命中站点标签「动画」，实际 passed=%v reason=%s err=%v", decCustom.Passed, decCustom.RejectReason, err)
	}
}
