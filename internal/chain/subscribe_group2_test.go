package chain

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestGroup2_SubscribeChainBugs_062_063_064_089_121_122_123_124_207(t *testing.T) {
	// BUG-062: 重复显式 version_id 拒绝，自动生成 ID 不冲突且唯一
	if err := ValidateAndNormalizeVersionRules([]VersionRule{
		{VersionID: "dup", Name: "a"},
		{VersionID: "dup", Name: "b"},
	}); err == nil {
		t.Fatal("BUG-062: 重复 version_id 必须拒绝")
	}
	autoRules := []VersionRule{
		{VersionID: "v-2", Name: "explicit v-2"},
		{Name: "auto second"},
		{Name: "auto third"},
	}
	if err := ValidateAndNormalizeVersionRules(autoRules); err != nil {
		t.Fatalf("BUG-062: 自动生成避让已有 ID 不应失败: %v", err)
	}
	seen := map[string]bool{}
	for i, r := range autoRules {
		id := r.ResolvedID(i)
		if id == "" || seen[id] {
			t.Fatalf("BUG-062: 规范化后自动 ID 仍冲突或为空: rules=%+v", autoRules)
		}
		seen[id] = true
	}

	// BUG-063: version_mode 枚举校验
	if _, err := ValidateVersionMode("bogus"); err == nil {
		t.Fatal("BUG-063: 非法 version_mode 必须拒绝")
	}
	for _, okMode := range []string{"", "all", "ALL", "any", "Any"} {
		if _, err := ValidateVersionMode(okMode); err != nil {
			t.Fatalf("BUG-063: 合法 version_mode=%q 不应失败: %v", okMode, err)
		}
	}

	// BUG-064: include_variant_types 白名单校验
	if _, err := ValidateIncludeVariantTypes([]string{"bogus"}); err == nil {
		t.Fatal("BUG-064: 未知变体类型必须拒绝")
	}
	if got, err := ValidateIncludeVariantTypes([]string{"plus", "Special", "OVA"}); err != nil || len(got) != 3 {
		t.Fatalf("BUG-064: 合法变体类型不应失败: got=%v err=%v", got, err)
	}

	// BUG-089: 禁用第一条版本规则后，聚合与缺集计算必须保留原数组下标 v-2，绝不错位为 v-1
	disabled := false
	enabled := true
	sub := &SubscribeRecord{
		Name:         "测试多版本",
		Type:         domain.MediaTypeTV,
		Season:       1,
		TotalEpisode: 2,
		StartEpisode: 1,
		VersionMode:  "all",
		VersionRules: []VersionRule{
			{Name: "规则1(禁用)", Enabled: &disabled}, // 原下标 0 -> v-1
			{Name: "规则2(启用)", Enabled: &enabled},  // 原下标 1 -> v-2
		},
		VersionProgress: map[string]VersionProgress{
			"v-2": {CompletedEpisodes: []int{1, 2}},
		},
	}
	if rule := findVersionRuleByID(sub, "v-2"); rule == nil || rule.Name != "规则2(启用)" {
		t.Fatalf("BUG-089: findVersionRuleByID(v-2) 应命中第 2 条规则，实际=%+v", rule)
	}
	reconcileMultiVersionAggregate(sub, "1")
	if _, wrongKey := sub.VersionProgress["v-1"]; wrongKey {
		t.Fatalf("BUG-089: 禁用前置规则后不应误写入 v-1 进度: %+v", sub.VersionProgress)
	}
	if !sub.VersionProgress["v-2"].Completed || sub.VersionProgress["v-2"].LackEpisode != 0 {
		t.Fatalf("BUG-089: v-2 应完成且缺集为 0，实际=%+v", sub.VersionProgress["v-2"])
	}
	if len(sub.CompletedEpisodes) != 2 {
		t.Fatalf("BUG-089: 聚合完成集应为 [1,2]，实际=%v", sub.CompletedEpisodes)
	}
	if effMissing := getEffectiveMissingEpisodes(sub); len(effMissing) != 0 {
		t.Fatalf("BUG-089: 禁用前置规则后有效缺集应为空，实际=%v", effMissing)
	}

	// BUG-121: 非法正则校验
	if err := ValidateSubscribeRegex("include", "["); err == nil {
		t.Fatal("BUG-121: 非法 include 正则必须拒绝")
	}
	if err := ValidateSubscribeRegex("exclude", "("); err == nil {
		t.Fatal("BUG-121: 非法 exclude 正则必须拒绝")
	}

	// BUG-122: 非法 episode_offset 校验
	if err := ValidateEpisodeOffset("EP**NOPE"); err == nil {
		t.Fatal("BUG-122: 非法 episode_offset 必须拒绝")
	}
	for _, validOff := range []string{"", "EP-12", "EP+1", "2*EP-1", "EP*2+1", "-12", "+3"} {
		if err := ValidateEpisodeOffset(validOff); err != nil {
			t.Fatalf("BUG-122: 合法 episode_offset=%q 不应失败: %v", validOff, err)
		}
	}

	// BUG-123: 负 upgrade_min_delta 校验
	if err := validateSubscribeCoreBounds(&SubscribeRecord{Name: "neg", Type: domain.MediaTypeMovie, UpgradeMinDelta: -7}); err == nil {
		t.Fatal("BUG-123: 顶层负 upgrade_min_delta 必须拒绝")
	}
	if err := validateSubscribeCoreBounds(&SubscribeRecord{
		Name:         "neg-vr",
		Type:         domain.MediaTypeMovie,
		VersionRules: []VersionRule{{VersionID: "v1", UpgradeMinDelta: -9}},
	}); err == nil {
		t.Fatal("BUG-123: 版本规则负 upgrade_min_delta 必须拒绝")
	}

	// BUG-124: 年份范围校验
	for _, badYear := range []string{"-9223372036854775808", "1e100", "1700", "2999", "abcd"} {
		if _, err := ValidateSubscribeYear(badYear); err == nil {
			t.Fatalf("BUG-124: 非法年份 %q 必须拒绝", badYear)
		}
	}
	if y, err := ValidateSubscribeYear("2025"); err != nil || y != "2025" {
		t.Fatalf("BUG-124: 合法年份 2025 校验异常: y=%q err=%v", y, err)
	}

	// BUG-207: BuildSubscribeFormPreset 保留特别季 0
	sc := NewSubscribeChain(SubscribeChainDeps{})
	preset0 := sc.BuildSubscribeFormPreset(context.Background(), &domain.MediaInfo{Title: "SP", Type: domain.MediaTypeTV, TMDBID: 1}, 0)
	if preset0.Season != 0 {
		t.Fatalf("BUG-207: season=0 特别季不应被改写为 1，实际=%d", preset0.Season)
	}
}
