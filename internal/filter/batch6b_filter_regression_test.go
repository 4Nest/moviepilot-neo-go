package filter

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatch6B_PriorityClampNoWashLoop 回归验证 H10-R23-02：
// 引擎评估出高分 L3（> 1499）后，ShouldUpgrade 绝不触发自洗版或劣质候选反向洗版死循环。
func TestBatch6B_PriorityClampNoWashLoop(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:            "HighWeightProfile",
		Enabled:         true,
		UpgradeMinDelta: 15,
		L2Tiers: []domain.L2QualityTier{
			{Name: "4K", Resolutions: []string{"2160p"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "w1", Label: "4K", Feature: "4k", Weight: 1000},
			{ID: "w2", Label: "HEVC", Feature: "hevc", Weight: 520},
			{ID: "w3", Label: "中字", Feature: "chinese_sub", Weight: 80},
		},
	}
	if err := ValidateStructuredFilterProfile(prof); err != nil {
		t.Fatalf("合法高权规则组校验失败: %v", err)
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	decA, err := eng.Evaluate(ctx, "HighWeightProfile", nil, &domain.TorrentInfo{
		Title:   "Movie.2026.2160p.WEB-DL.HEVC.CHS-GRP",
		Seeders: 10,
	})
	if err != nil || !decA.Passed {
		t.Fatalf("期望 decA 通过，实际 err=%v dec=%+v", err, decA)
	}
	decB, err := eng.Evaluate(ctx, "HighWeightProfile", nil, &domain.TorrentInfo{
		Title:   "Movie.2026.2160p.WEB-DL.HEVC-GRP",
		Seeders: 10,
	})
	if err != nil || !decB.Passed {
		t.Fatalf("期望 decB 通过，实际 err=%v dec=%+v", err, decB)
	}
	if decA.EncodedPriority != 3999 || decB.EncodedPriority != 3999 {
		t.Fatalf("编码上限应均为 3999，实际 A=%d B=%d", decA.EncodedPriority, decB.EncodedPriority)
	}
	if domain.ShouldUpgrade(*decA, decA.EncodedPriority, prof.UpgradeMinDelta) {
		t.Fatalf("候选 A 不应对自身编码优先级触发自洗版")
	}
	if domain.ShouldUpgrade(*decB, decA.EncodedPriority, prof.UpgradeMinDelta) {
		t.Fatalf("劣质候选 B 不应反向洗版优质候选 A")
	}
	if domain.ShouldUpgrade(*decA, decB.EncodedPriority, prof.UpgradeMinDelta) {
		t.Fatalf("同在编码上限时不应触发往复洗版循环")
	}
}

// TestBatch6B_MultiGroupOrderedEnforcesPreFilter 回归验证 H10-R23-03：
// 多规则组订阅（OrderedRuleNames >= 2 或逗号分隔）与单组保持完全一致的前置门禁契约：
// 1. 场景池含全局前置时，多规则组未手选前置组仍自动叠加该场景前置门禁；
// 2. 未配置场景池时，回退默认池并叠加全局前置门禁；
// 3. OrderedRuleNames 显式包含自定义前置组时，优先尊重显式前置组；
// 4. 场景显式配置为不含前置组时，严格尊重场景配置不强行叠加全局前置。
func TestBatch6B_MultiGroupOrderedEnforcesPreFilter(t *testing.T) {
	ctx := context.Background()
	pre := domain.StructuredFilterProfile{
		Name:        "全局前置",
		Enabled:     true,
		IsPreFilter: true,
		L1:          domain.L1HardGates{BlockedSources: []string{"CAM"}},
	}
	customPre := domain.StructuredFilterProfile{
		Name:        "自定义前置",
		Enabled:     true,
		IsPreFilter: true,
		L1:          domain.L1HardGates{ExcludePatterns: []string{`(?i)CUSTOMBLOCK`}},
	}
	mkMain := func(name string) domain.StructuredFilterProfile {
		return domain.StructuredFilterProfile{
			Name:      name,
			Enabled:   true,
			MediaType: "电影",
			L2Tiers:   []domain.L2QualityTier{{Name: "All"}},
		}
	}
	pm := &domain.ParsedMedia{Type: domain.MediaTypeMovie, ResourcePix: "1080p"}
	camTor := &domain.TorrentInfo{Title: "Sample.2024.1080p.CAM.x264-GRP", Size: 2 << 30}
	cleanTor := &domain.TorrentInfo{Title: "Sample.2024.1080p.WEB-DL.x264-GRP", Size: 2 << 30}
	customBlockTor := &domain.TorrentInfo{Title: "Sample.2024.1080p.WEB-DL.CUSTOMBLOCK.x264-GRP", Size: 2 << 30}

	t.Run("SceneWithPreFilter_MultiGroupAndCommaEnforcePreFilter", func(t *testing.T) {
		eng := NewEngine([]domain.StructuredFilterProfile{pre, mkMain("MovieA"), mkMain("MovieB")})
		eng.SetSceneRuleGroups("subscribe", []string{"全局前置", "MovieA", "MovieB"})

		decOrdered, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeMovie,
			Scene:            "subscribe",
			OrderedRuleNames: []string{"MovieA", "MovieB"},
		}, pm, camTor)
		if err != nil || decOrdered.Passed || !strings.Contains(decOrdered.RejectReason, "全局前置") {
			t.Fatalf("多规则组 OrderedRuleNames 必须触发场景全局前置拦截 CAM，实际 err=%v dec=%+v", err, decOrdered)
		}

		decComma, err := eng.EvaluateForMedia(ctx, "MovieA,MovieB", domain.FilterMediaContext{
			MediaType: domain.MediaTypeMovie,
			Scene:     "subscribe",
		}, pm, camTor)
		if err != nil || decComma.Passed || !strings.Contains(decComma.RejectReason, "全局前置") {
			t.Fatalf("逗号分隔多规则组必须触发场景全局前置拦截 CAM，实际 err=%v dec=%+v", err, decComma)
		}

		decClean, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeMovie,
			Scene:            "subscribe",
			OrderedRuleNames: []string{"MovieA", "MovieB"},
		}, pm, cleanTor)
		if err != nil || !decClean.Passed {
			t.Fatalf("合规种子应通过多规则组与全局前置，实际 err=%v dec=%+v", err, decClean)
		}
	})

	t.Run("DefaultPoolFallback_MultiGroupEnforcesPreFilter", func(t *testing.T) {
		eng := NewEngine([]domain.StructuredFilterProfile{pre, mkMain("MovieA"), mkMain("MovieB")})
		dec, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeMovie,
			Scene:            "subscribe",
			OrderedRuleNames: []string{"MovieA", "MovieB"},
		}, pm, camTor)
		if err != nil || dec.Passed || !strings.Contains(dec.RejectReason, "全局前置") {
			t.Fatalf("未配场景池时多规则组应回退默认池并触发全局前置，实际 err=%v dec=%+v", err, dec)
		}
	})

	t.Run("ExplicitCustomPreFilterInOrdered_TakesPrecedence", func(t *testing.T) {
		eng := NewEngine([]domain.StructuredFilterProfile{pre, customPre, mkMain("MovieA"), mkMain("MovieB")})
		eng.SetSceneRuleGroups("subscribe", []string{"全局前置", "MovieA", "MovieB"})

		decCustom, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeMovie,
			Scene:            "subscribe",
			OrderedRuleNames: []string{"自定义前置", "MovieA", "MovieB"},
		}, pm, customBlockTor)
		if err != nil || decCustom.Passed || !strings.Contains(decCustom.RejectReason, "自定义前置") {
			t.Fatalf("显式指定自定义前置时应生效拦截 CUSTOMBLOCK，实际 err=%v dec=%+v", err, decCustom)
		}
		// 显式指定了自定义前置后不再叠加场景池中的全局前置
		decCam, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeMovie,
			Scene:            "subscribe",
			OrderedRuleNames: []string{"自定义前置", "MovieA", "MovieB"},
		}, pm, camTor)
		if err != nil || !decCam.Passed {
			t.Fatalf("显式指定自定义前置时不应额外叠加场景全局前置，实际 err=%v dec=%+v", err, decCam)
		}
	})

	t.Run("SceneConfiguredWithoutPreFilter_RespectsScenePool", func(t *testing.T) {
		eng := NewEngine([]domain.StructuredFilterProfile{pre, mkMain("MovieA"), mkMain("MovieB")})
		eng.SetSceneRuleGroups("search", []string{"MovieA", "MovieB"})

		dec, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
			MediaType:        domain.MediaTypeMovie,
			Scene:            "search",
			OrderedRuleNames: []string{"MovieA", "MovieB"},
		}, pm, camTor)
		if err != nil || !dec.Passed {
			t.Fatalf("场景显式未包含全局前置时，多规则组应尊重场景配置放行，实际 err=%v dec=%+v", err, dec)
		}
	})
}

// TestBatch6B_HDRMatchUsesLazyScanText 回归验证 H10-R23-04：
// 标题含不相关中文否定字（如「不止不休」）且无前置 L1 正则时，
// HDR10+/HDR/HLG/HDR Vivid 特性匹配与 L2 动态范围档位均稳定命中，不因 scanText 未初始化发生漂移。
func TestBatch6B_HDRMatchUsesLazyScanText(t *testing.T) {
	ctx := context.Background()
	baseProfile := domain.StructuredFilterProfile{
		Name:    "hdr-l3",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		L3Weights: []domain.L3WeightRule{
			{ID: "h10p", Feature: "hdr10p", Weight: 15},
			{ID: "h", Feature: "hdr", Weight: 10},
			{ID: "hlg", Feature: "hlg", Weight: 8},
			{ID: "vivid", Feature: "hdrvivid", Weight: 12},
		},
	}
	engNoL1 := NewEngine([]domain.StructuredFilterProfile{baseProfile})
	profWithL1 := baseProfile
	profWithL1.L1 = domain.L1HardGates{ExcludePatterns: []string{`ZZZ_NEVER_MATCH_SENTINEL`}}
	engWithL1 := NewEngine([]domain.StructuredFilterProfile{profWithL1})

	pm := &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL"}
	cases := []struct {
		name      string
		title     string
		wantScore int
	}{
		{"HDR10Plus_NegZH", "不止不休.2024.2160p.HDR10+.WEB-DL.H265-GRP", 25},
		{"HLG_NegZH", "不止不休.2024.2160p.HLG.WEB-DL.H265-GRP", 8},
		{"HDRVivid_NegZH", "不止不休.2024.2160p.HDR.Vivid.WEB-DL.H265-GRP", 22},
		{"HDRVivid_NoNegZH", "Sample.2024.2160p.HDR.Vivid.WEB-DL.H265-GRP", 22},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tor := &domain.TorrentInfo{Title: tc.title}
			decA, errA := engNoL1.Evaluate(ctx, "hdr-l3", pm, tor)
			decB, errB := engWithL1.Evaluate(ctx, "hdr-l3", pm, tor)
			if errA != nil || !decA.Passed || errB != nil || !decB.Passed {
				t.Fatalf("评估失败: errA=%v decA=%+v errB=%v decB=%+v", errA, decA, errB, decB)
			}
			if decA.L3Score != tc.wantScore || decB.L3Score != tc.wantScore {
				t.Fatalf("L3 分数漂移或未命中: want=%d noL1=%d withL1=%d", tc.wantScore, decA.L3Score, decB.L3Score)
			}
			if decA.EncodedPriority != decB.EncodedPriority {
				t.Fatalf("有无无关 L1 正则时编码优先级必须一致: noL1=%d withL1=%d", decA.EncodedPriority, decB.EncodedPriority)
			}
		})
	}

	// 验证 L2 dynamic_ranges: ["HDR10+"] 在含否定字片名下准确落入 HDR10P Tier
	profL2 := domain.StructuredFilterProfile{
		Name:    "hdr-l2",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "HDR10P Tier", Resolutions: []string{"2160p"}, Dynamic: []string{"HDR10+"}},
			{Name: "Fallback Tier"},
		},
	}
	engL2 := NewEngine([]domain.StructuredFilterProfile{profL2})
	decL2, err := engL2.Evaluate(ctx, "hdr-l2", pm, &domain.TorrentInfo{Title: "不止不休.2024.2160p.HDR10+.WEB-DL.H265-GRP"})
	if err != nil || !decL2.Passed || decL2.TierIndex != 0 || decL2.TierName != "HDR10P Tier" {
		t.Fatalf("HDR10+ 种子应稳定落入 HDR10P Tier，实际 err=%v dec=%+v", err, decL2)
	}
}

// TestBatch6B_NameBasedPreFilterEnforcedAcrossPaths 回归验证 H10-R23-06：
// 名称型前置规则组（IsPreFilter=false，名称为「全局前置」等）在自动路由、显式单组、多组及 PK 模拟下均统一生效。
func TestBatch6B_NameBasedPreFilterEnforcedAcrossPaths(t *testing.T) {
	ctx := context.Background()
	namePre := domain.StructuredFilterProfile{
		Name:        "全局前置",
		Enabled:     true,
		IsPreFilter: false,
		L1: domain.L1HardGates{
			BlockDVP5:      true,
			BlockedSources: []string{"CAM"},
		},
	}
	mainProf := domain.StructuredFilterProfile{
		Name:      "4K主力",
		Enabled:   true,
		MediaType: "电影",
		L2Tiers: []domain.L2QualityTier{
			{Name: "4K WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{namePre, mainProf})

	dvp5Parsed := &domain.ParsedMedia{
		Title:        "Sample Movie",
		Type:         domain.MediaTypeMovie,
		ResourcePix:  "2160p",
		ResourceType: "WEB-DL",
		VideoEncode:  "H265",
	}
	dvp5Tor := &domain.TorrentInfo{
		Title:   "Sample.Movie.2026.2160p.WEB-DL.DV.H265-GRP",
		Seeders: 20,
	}

	decAuto, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{MediaType: domain.MediaTypeMovie}, dvp5Parsed, dvp5Tor)
	if err != nil || decAuto.Passed || !strings.Contains(decAuto.RejectReason, "全局前置") {
		t.Fatalf("自动路由应由名称型全局前置拦截 DVP5，实际 err=%v dec=%+v", err, decAuto)
	}

	decExplicit, err := eng.EvaluateForMedia(ctx, "4K主力", domain.FilterMediaContext{MediaType: domain.MediaTypeMovie}, dvp5Parsed, dvp5Tor)
	if err != nil || decExplicit.Passed || !strings.Contains(decExplicit.RejectReason, "全局前置") {
		t.Fatalf("显式单规则组路径应由名称型全局前置拦截 DVP5，实际 err=%v dec=%+v", err, decExplicit)
	}

	ranked, err := eng.EvaluatePK(mainProf, []RankedCandidate{{Torrent: dvp5Tor, Parsed: dvp5Parsed}})
	if err != nil || len(ranked) != 1 || ranked[0].Decision.Passed || !strings.Contains(ranked[0].Decision.RejectReason, "全局前置") {
		t.Fatalf("PK 模拟路径同样应由名称型全局前置拦截 DVP5，实际 err=%v ranked=%+v", err, ranked)
	}
}

// TestBatch6B_MultiGroupPartiallyDisabledFailsClosed 回归验证 H10-R23-07：
// 显式多规则组（OrderedRuleNames 或逗号分隔）包含部分已禁用规则组时必须 Fail-Closed 报错，不得静默剔除放行。
func TestBatch6B_MultiGroupPartiallyDisabledFailsClosed(t *testing.T) {
	ctx := context.Background()
	enabledA := domain.StructuredFilterProfile{
		Name:      "启用主组A",
		Enabled:   true,
		MediaType: "电影",
		L2Tiers:   []domain.L2QualityTier{{Name: "All"}},
	}
	disabledB := domain.StructuredFilterProfile{
		Name:      "禁用主组B",
		Enabled:   false,
		MediaType: "电影",
		L2Tiers:   []domain.L2QualityTier{{Name: "All"}},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{enabledA, disabledB})
	pm := &domain.ParsedMedia{Type: domain.MediaTypeMovie, ResourcePix: "1080p"}
	tor := &domain.TorrentInfo{Title: "Movie.2024.1080p.WEB-DL", Size: 2 << 30}

	if dec, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeMovie,
		OrderedRuleNames: []string{"启用主组A", "禁用主组B"},
	}, pm, tor); err == nil || !strings.Contains(err.Error(), "禁用主组B") {
		t.Fatalf("OrderedRuleNames 包含已禁用规则组必须 Fail-Closed 返回错误，实际 err=%v dec=%+v", err, dec)
	}

	if dec, err := eng.EvaluateForMedia(ctx, "启用主组A,禁用主组B", domain.FilterMediaContext{
		MediaType: domain.MediaTypeMovie,
	}, pm, tor); err == nil || !strings.Contains(err.Error(), "禁用主组B") {
		t.Fatalf("逗号分隔多规则组包含已禁用规则组必须 Fail-Closed 返回错误，实际 err=%v dec=%+v", err, dec)
	}
}

// TestBatch6B_InertSeedersKeepsExcludePolarity 回归验证 H10-R23-08：
// 惰性等效 seeders=">=0" / "0" 不翻转 custom rule 的 excludeOnly 极性，
// 同时非法 seeders 仍 Fail-Closed 报错、有效 seeders=">=5" 维持复合谓词语义。
func TestBatch6B_InertSeedersKeepsExcludePolarity(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "p-exclude-only",
			Enabled: true,
			L1:      domain.L1HardGates{ExcludeRuleIDs: []string{"EX_A"}},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
		{
			Name:    "p-exclude-inert-seeders",
			Enabled: true,
			L1:      domain.L1HardGates{ExcludeRuleIDs: []string{"EX_B"}},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
		{
			Name:    "p-exclude-bad-seeders",
			Enabled: true,
			L1:      domain.L1HardGates{ExcludeRuleIDs: []string{"EX_BAD"}},
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
	})
	eng.SetCustomRules([]domain.CustomFilterRule{
		{ID: "EX_A", Name: "Block CAM", Exclude: "CAM"},
		{ID: "EX_B", Name: "Block CAM with inert >=0 seeders", Exclude: "CAM", Seeders: ">=0"},
		{ID: "EX_BAD", Name: "Invalid seeders", Exclude: "CAM", Seeders: "invalid_expr"},
	})

	pm := &domain.ParsedMedia{ResourcePix: "1080p"}
	camTor := &domain.TorrentInfo{Title: "Sample.2024.1080p.CAM.x264", Size: 2 << 30}
	webTor := &domain.TorrentInfo{Title: "Sample.2024.1080p.WEB-DL.x264", Size: 2 << 30}

	decACam, err := eng.Evaluate(ctx, "p-exclude-only", pm, camTor)
	decAWeb, err2 := eng.Evaluate(ctx, "p-exclude-only", pm, webTor)
	if err != nil || err2 != nil || decACam.Passed || !decAWeb.Passed {
		t.Fatalf("对照组 EX_A 异常: cam=(%v,%v) web=(%v,%v)", decACam.Passed, err, decAWeb.Passed, err2)
	}

	decBCam, err := eng.Evaluate(ctx, "p-exclude-inert-seeders", pm, camTor)
	decBWeb, err2 := eng.Evaluate(ctx, "p-exclude-inert-seeders", pm, webTor)
	if err != nil || err2 != nil || decBCam.Passed || !decBWeb.Passed {
		t.Fatalf("惰性 seeders='>=0' 必须保持与纯 Exclude 一致极性（拦截 CAM、放行 WEB-DL），实际 cam=(%v,%v) web=(%v,%v,reason=%s)",
			decBCam.Passed, err, decBWeb.Passed, err2, decBWeb.RejectReason)
	}

	// 非法 seeders 配置仍必须 Fail-Closed 返回配置错误
	decBad, badErr := eng.Evaluate(ctx, "p-exclude-bad-seeders", pm, webTor)
	if badErr == nil || decBad.Passed {
		t.Fatalf("非法 seeders 配置必须 Fail-Closed 报错，实际 err=%v dec=%+v", badErr, decBad)
	}
}

// TestBatch6B_ExtremeL3WeightOverflowProtection 回归验证 H10-R23-09：
// 1. ValidateStructuredFilterProfile / EvaluatePK 拒绝超过上下界（±1,000,000）的异常权重；
// 2. 直接通过 SimulatePK 评估极大权重或多条大权重累加时，饱和加法与安全 EncodePriority 确保高分稳赢 PK。
func TestBatch6B_ExtremeL3WeightOverflowProtection(t *testing.T) {
	overflowProf := domain.StructuredFilterProfile{
		Name:    "overflow-pk",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		L3Weights: []domain.L3WeightRule{
			{ID: "huge1", Label: "Huge bonus 1", Regex: `HUGEBONUS`, Weight: math.MaxInt},
			{ID: "huge2", Label: "Huge bonus 2", Regex: `HUGEBONUS`, Weight: math.MaxInt},
			{ID: "tiny", Label: "Tiny bonus", Regex: `TINYBONUS`, Weight: 10},
		},
	}

	cands := []RankedCandidate{
		{Torrent: &domain.TorrentInfo{Title: "Movie.2024.2160p.HUGEBONUS.WEB-DL", Seeders: 10}},
		{Torrent: &domain.TorrentInfo{Title: "Movie.2024.2160p.TINYBONUS.WEB-DL", Seeders: 10}},
	}

	// 1. 入口校验拒绝越界权重
	if err := ValidateStructuredFilterProfile(overflowProf); err == nil {
		t.Fatalf("ValidateStructuredFilterProfile 应拒绝超限 Weight=%d", math.MaxInt)
	}
	if _, err := EvaluatePK(overflowProf, cands); err == nil {
		t.Fatalf("EvaluatePK 应拒绝超限 Weight=%d", math.MaxInt)
	}

	// 2. 即使直接进入 SimulatePK，饱和累加 + 防溢出 EncodePriority 也必须让 HUGEBONUS 稳定胜出
	ranked := SimulatePK(overflowProf, cands)
	if len(ranked) != 2 {
		t.Fatalf("期望 2 条排序结果，实际 %d", len(ranked))
	}
	if !strings.Contains(ranked[0].Torrent.Title, "HUGEBONUS") {
		t.Fatalf("HUGEBONUS 必须赢得 PK，实际胜者=%s dec=%+v", ranked[0].Torrent.Title, ranked[0].Decision)
	}
	if ranked[0].Decision.EncodedPriority != 3999 || ranked[1].Decision.EncodedPriority != 2510 {
		t.Fatalf("编码优先级异常: winner=%d loser=%d", ranked[0].Decision.EncodedPriority, ranked[1].Decision.EncodedPriority)
	}
}

// TestBatch6B_PKSimulateRespectsScenePreFilterConfig 回归验证 H10-R23-10：
// PK 模拟器遵循场景规则组配置，不强行叠加场景外全局前置组，同时支持显式指定 scene。
func TestBatch6B_PKSimulateRespectsScenePreFilterConfig(t *testing.T) {
	ctx := context.Background()
	pre := domain.StructuredFilterProfile{
		Name:        "自定义全局门禁",
		Enabled:     true,
		IsPreFilter: true,
		L1:          domain.L1HardGates{BlockedSources: []string{"CAM"}},
	}
	mainProf := domain.StructuredFilterProfile{
		Name:      "无前置搜索主组",
		Enabled:   true,
		MediaType: "电影",
		L2Tiers:   []domain.L2QualityTier{{Name: "All"}},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{pre, mainProf})
	eng.SetSceneRuleGroups("search", []string{"无前置搜索主组"})

	pm := &domain.ParsedMedia{Type: domain.MediaTypeMovie, ResourcePix: "1080p"}
	camTor := &domain.TorrentInfo{Title: "Movie.2024.1080p.CAM.x264", Size: 2 << 30}
	cands := []RankedCandidate{{Torrent: camTor, Parsed: pm}}

	prodDec, err := eng.EvaluateForMedia(ctx, "无前置搜索主组", domain.FilterMediaContext{
		MediaType: domain.MediaTypeMovie,
		Scene:     "search",
	}, pm, camTor)
	if err != nil || !prodDec.Passed {
		t.Fatalf("前置条件：生产 search 场景无前置时应放行 CAM，实际 err=%v dec=%+v", err, prodDec)
	}

	// 1. 默认调用 EvaluatePK 自动识别规则组所属已配置场景（search），不再叠加场景外前置组
	rankedDefault, err := eng.EvaluatePK(mainProf, cands)
	if err != nil || len(rankedDefault) != 1 || !rankedDefault[0].Decision.Passed {
		t.Fatalf("EvaluatePK 应与所属 search 场景一致放行 CAM，实际 err=%v ranked=%+v", err, rankedDefault)
	}

	// 2. 同时配置含前置的 subscribe 场景时，EvaluatePKForScene 可精确按场景区分结果
	eng.SetSceneRuleGroups("subscribe", []string{"自定义全局门禁", "无前置搜索主组"})

	rankedSearch, err := eng.EvaluatePKForScene(mainProf, "search", cands)
	if err != nil || len(rankedSearch) != 1 || !rankedSearch[0].Decision.Passed {
		t.Fatalf("EvaluatePKForScene(search) 应尊重无前置配置放行 CAM，实际 err=%v ranked=%+v", err, rankedSearch)
	}
	rankedSub, err := eng.EvaluatePKForScene(mainProf, "subscribe", cands)
	if err != nil || len(rankedSub) != 1 || rankedSub[0].Decision.Passed || !strings.Contains(rankedSub[0].Decision.RejectReason, "自定义全局门禁") {
		t.Fatalf("EvaluatePKForScene(subscribe) 应叠加自定义全局门禁拦截 CAM，实际 err=%v ranked=%+v", err, rankedSub)
	}
}
