package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestSingleProfileWithOrderedRuleNamesStillAppliesGlobalPreFilter 验证：
// 显式指定单个目标规则组且同时携带未含前置组的 OrderedRuleNames 时，
// resolveProfilesForMedia 仍能从对应场景池或默认池收集适用的 IsPreFilter 前置门禁，
// 同时尊重显式自定义前置组及未配置前置组的自定义场景池。
func TestSingleProfileWithOrderedRuleNamesStillAppliesGlobalPreFilter(t *testing.T) {
	ctx := context.Background()

	profiles := []domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				BlockDVP5:      true,
				BlockedSources: []string{"CAM"},
			},
		},
		{
			Name:        "自定义前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				ExcludePatterns: []string{`(?i)CUSTOMBLOCK`},
			},
		},
		{
			Name:      "日番",
			Enabled:   true,
			MediaType: "电视剧",
			Category:  "日番",
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
			},
		},
	}

	dvp5Parsed := &domain.ParsedMedia{
		Title:        "Anime Sample",
		Type:         domain.MediaTypeTV,
		ResourcePix:  "2160p",
		ResourceType: "WEB-DL",
		VideoEncode:  "H265",
	}
	dvp5Tor := &domain.TorrentInfo{
		Title:       "Anime.Sample.S01E01.2025.2160p.CR.WEB-DL.DV.H265-DEMO",
		Description: "纯流媒体无HDR兼容",
	}
	validTor := &domain.TorrentInfo{
		Title: "Anime.Sample.S01E01.2025.2160p.WEB-DL.H265-DEMO",
	}
	customBlockedTor := &domain.TorrentInfo{
		Title: "Anime.Sample.S01E01.2025.2160p.WEB-DL.CUSTOMBLOCK.H265-DEMO",
	}

	t.Run("ScenePool_SingleGroupAndOrderedNames_EnforcesGlobalPreFilter", func(t *testing.T) {
		eng := NewEngine(profiles)
		eng.SetSceneRuleGroups("subscribe", []string{"全局前置", "日番"})

		decDVP5, err := eng.EvaluateForMedia(ctx, "日番", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "日番",
			OrderedRuleNames: []string{"日番"},
			Scene:            "subscribe",
		}, dvp5Parsed, dvp5Tor)
		if err != nil || decDVP5.Passed || !strings.Contains(decDVP5.RejectReason, "全局前置") {
			t.Fatalf("单选规则组携带 OrderedRuleNames 时仍须触发全局前置拦截 DVP5，实际 err=%v dec=%+v", err, decDVP5)
		}

		decValid, err := eng.EvaluateForMedia(ctx, "日番", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "日番",
			OrderedRuleNames: []string{"日番"},
			Scene:            "subscribe",
		}, dvp5Parsed, validTor)
		if err != nil || !decValid.Passed {
			t.Fatalf("合规种子应正常放行，实际 err=%v dec=%+v", err, decValid)
		}
	})

	t.Run("DefaultPoolFallback_EnforcesGlobalPreFilter", func(t *testing.T) {
		eng := NewEngine(profiles)

		decDVP5, err := eng.EvaluateForMedia(ctx, "日番", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "日番",
			OrderedRuleNames: []string{"日番"},
			Scene:            "subscribe",
		}, dvp5Parsed, dvp5Tor)
		if err != nil || decDVP5.Passed || !strings.Contains(decDVP5.RejectReason, "全局前置") {
			t.Fatalf("未单独配场景池时应回退默认池并触发全局前置拦截 DVP5，实际 err=%v dec=%+v", err, decDVP5)
		}
	})

	t.Run("ExplicitCustomPreFilterInOrdered_TakesPrecedence", func(t *testing.T) {
		eng := NewEngine(profiles)
		eng.SetSceneRuleGroups("subscribe", []string{"全局前置", "日番"})

		decCustom, err := eng.EvaluateForMedia(ctx, "日番", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "日番",
			OrderedRuleNames: []string{"自定义前置", "日番"},
			Scene:            "subscribe",
		}, dvp5Parsed, customBlockedTor)
		if err != nil || decCustom.Passed || !strings.Contains(decCustom.RejectReason, "自定义前置") {
			t.Fatalf("OrderedRuleNames 显式包含自定义前置时应生效，实际 err=%v dec=%+v", err, decCustom)
		}
	})

	t.Run("SceneConfiguredWithoutPreFilter_RespectsScenePool", func(t *testing.T) {
		eng := NewEngine(profiles)
		eng.SetSceneRuleGroups("search", []string{"日番"})

		dec, err := eng.EvaluateForMedia(ctx, "日番", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "日番",
			OrderedRuleNames: []string{"日番"},
			Scene:            "search",
		}, dvp5Parsed, dvp5Tor)
		if err != nil || !dec.Passed {
			t.Fatalf("场景显式未包含全局前置时应遵循该场景配置放行，实际 err=%v dec=%+v", err, dec)
		}
	})
}
