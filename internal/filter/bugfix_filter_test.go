package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBug013_ValidateStructuredFilterProfileAndPK(t *testing.T) {
	// 1. 空名称必须拒绝
	if err := ValidateStructuredFilterProfile(domain.StructuredFilterProfile{Name: "   "}); err == nil {
		t.Fatal("空名称规则组必须校验失败")
	}

	// 2. 未知 media_type 必须拒绝
	if err := ValidateStructuredFilterProfile(domain.StructuredFilterProfile{Name: "p1", MediaType: "bogus"}); err == nil {
		t.Fatal("未知 media_type 必须校验失败")
	}

	// 3. L1 ExcludePatterns / IncludePatterns / L2 MatchRegex / L3 Regex 非法正则（如 "[("）必须明确返回错误
	badCases := []struct {
		name string
		prof domain.StructuredFilterProfile
	}{
		{
			name: "bad_l1_exclude",
			prof: domain.StructuredFilterProfile{
				Name: "bad_exc",
				L1:   domain.L1HardGates{ExcludePatterns: []string{"[("}},
			},
		},
		{
			name: "bad_l1_include",
			prof: domain.StructuredFilterProfile{
				Name: "bad_inc",
				L1:   domain.L1HardGates{IncludePatterns: []string{"[("}},
			},
		},
		{
			name: "bad_l2_match_regex",
			prof: domain.StructuredFilterProfile{
				Name:    "bad_l2",
				L2Tiers: []domain.L2QualityTier{{Name: "T0", MatchRegex: "[("}},
			},
		},
		{
			name: "bad_l3_regex",
			prof: domain.StructuredFilterProfile{
				Name:      "bad_l3",
				L3Weights: []domain.L3WeightRule{{ID: "w1", Regex: "[(", Weight: 10}},
			},
		},
		{
			name: "bad_l3_seeders_expr",
			prof: domain.StructuredFilterProfile{
				Name:      "bad_l3_seeders",
				L3Weights: []domain.L3WeightRule{{ID: "w1", Feature: "seeders>=notnum", Weight: 10}},
			},
		},
	}

	for _, tc := range badCases {
		if err := ValidateStructuredFilterProfile(tc.prof); err == nil {
			t.Fatalf("%s: 期望 ValidateStructuredFilterProfile 返回错误，实际为 nil", tc.name)
		}
		if err := ValidateStructuredFilterProfiles([]domain.StructuredFilterProfile{DefaultStructuredProfile(), tc.prof}); err == nil {
			t.Fatalf("%s: 期望 ValidateStructuredFilterProfiles 返回错误，实际为 nil", tc.name)
		}
	}

	// 4. EvaluatePK 遇到含非法正则的 inline profile 必须立即返回错误，不能静默全部放行
	eng := NewEngine([]domain.StructuredFilterProfile{DefaultStructuredProfile()})
	cands := []RankedCandidate{
		{Torrent: &domain.TorrentInfo{Title: "Fight.Club.1999.1080p.BluRay.x264", Seeders: 50}},
	}
	if _, err := eng.EvaluatePK(domain.StructuredFilterProfile{
		Name: "bad_inline",
		L1:   domain.L1HardGates{ExcludePatterns: []string{"[("}},
	}, cands); err == nil {
		t.Fatal("Engine.EvaluatePK 对非法正则必须返回 error")
	}
	if _, err := EvaluatePK(domain.StructuredFilterProfile{
		Name: "bad_inline_pkg",
		L1:   domain.L1HardGates{ExcludePatterns: []string{"[("}},
	}, cands); err == nil {
		t.Fatal("包级 EvaluatePK 对非法正则必须返回 error")
	}

	// 合法 profile 调用 EvaluatePK 正常通过
	ranked, err := eng.EvaluatePK(DefaultStructuredProfile(), cands)
	if err != nil || len(ranked) != 1 || !ranked[0].Decision.Passed {
		t.Fatalf("合法 profile EvaluatePK 异常: err=%v ranked=%+v", err, ranked)
	}
}

func TestBug013_EvaluateForMediaMissingProfileAndFailClosedExcludeRegex(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "known_prof",
			Enabled: true,
			L1:      domain.L1HardGates{ExcludePatterns: []string{"[("}}, // 模拟历史遗留未校验入库的坏排他正则
		},
	})

	// 1. 不存在的规则组（单个或逗号拼接）必须返回明确错误
	for _, missing := range []string{"no_such_profile", "no_such_a,no_such_b"} {
		dec, err := eng.EvaluateForMedia(ctx, missing, domain.FilterMediaContext{}, nil, &domain.TorrentInfo{
			Title:   "Fight.Club.1999.1080p.BluRay.x264",
			Seeders: 100,
		})
		if err == nil || dec != nil {
			t.Fatalf("规则组 %q 不存在时应返回错误且 decision=nil，实际 dec=%+v err=%v", missing, dec, err)
		}
	}

	// 2. 即便绕过前置保存校验进入编译器的坏 ExcludePatterns，热路径也必须 fail-closed 拦截而非静默放行
	dec, err := eng.EvaluateForMedia(ctx, "known_prof", domain.FilterMediaContext{}, nil, &domain.TorrentInfo{
		Title:   "Fight.Club.1999.1080p.BluRay.x264",
		Seeders: 100,
	})
	if err != nil {
		t.Fatalf("known_prof 存在不应报未找到错误: %v", err)
	}
	if dec.Passed || !strings.Contains(dec.RejectReason, "正则") {
		t.Fatalf("坏 ExcludePatterns 应执行安全拦截而非静默放行: %+v", dec)
	}

	// 3. 自定义原子规则校验
	if err := ValidateCustomFilterRules([]domain.CustomFilterRule{
		{ID: "r1", Name: "坏自定义排除", Exclude: "[("},
	}); err == nil {
		t.Fatal("含非法正则的 CustomFilterRule 应校验失败")
	}
}

func TestGroup2_FilterEngineBugs_084_085_125_130_131_132_165_166(t *testing.T) {
	ctx := context.Background()

	// BUG-085: 无 ID 自定义规则保存必须被拒绝
	if err := ValidateCustomFilterRule(domain.CustomFilterRule{Name: "x", Include: "foo"}); err == nil {
		t.Fatal("BUG-085: 空 ID 的 CustomFilterRule 必须校验失败")
	}
	if err := ValidateCustomFilterRules([]domain.CustomFilterRule{{ID: "   ", Name: "x", Include: "foo"}}); err == nil {
		t.Fatal("BUG-085: 仅空白 ID 的 CustomFilterRule 必须校验失败")
	}

	// BUG-130: 自定义规则重复 ID 必须拒绝
	if err := ValidateCustomFilterRules([]domain.CustomFilterRule{
		{ID: "dup-id", Name: "first", Include: "foo"},
		{ID: "dup-id", Name: "second", Include: "bar"},
	}); err == nil {
		t.Fatal("BUG-130: 重复 ID 的 CustomFilterRules 必须校验失败")
	}

	// BUG-125: 非法 size_range / seeders 保存必须拒绝，且编译器遇非法表达式必须 fail-closed 返回错误
	badSizeExprs := []string{"abc", "10-5", "-5", "1-2-3", "GB", ">=0", "<=-1", ">=>=5", "abc-10", "0-"}
	for _, expr := range badSizeExprs {
		if err := ValidateCustomFilterRule(domain.CustomFilterRule{ID: "r-size", Name: "bad size", SizeRange: expr}); err == nil {
			t.Fatalf("BUG-125: 非法 size_range=%q 应校验失败", expr)
		}
	}
	goodSizeExprs := []string{"1-80", "1GB-80GB", ">=5", ">5", "<=20", "<20", "5", "5-", "0-10", "1.5-10.5"}
	for _, expr := range goodSizeExprs {
		if err := ValidateCustomFilterRule(domain.CustomFilterRule{ID: "r-size", Name: "good size", SizeRange: expr}); err != nil {
			t.Fatalf("BUG-125: 合法 size_range=%q 不应失败: %v", expr, err)
		}
	}

	badSeedExprs := []string{"bogus", "-5", ">=-1", ">>5", "<=10", ">=abc"}
	for _, expr := range badSeedExprs {
		if err := ValidateCustomFilterRule(domain.CustomFilterRule{ID: "r-seed", Name: "bad seed", Seeders: expr}); err == nil {
			t.Fatalf("BUG-125: 非法 seeders=%q 应校验失败", expr)
		}
	}
	goodSeedExprs := []string{"0", "2", ">=10", ">5"}
	for _, expr := range goodSeedExprs {
		if err := ValidateCustomFilterRule(domain.CustomFilterRule{ID: "r-seed", Name: "good seed", Seeders: expr}); err != nil {
			t.Fatalf("BUG-125: 合法 seeders=%q 不应失败: %v", expr, err)
		}
	}

	// BUG-125 运行时编译器：即使绕过前置保存校验，坏 size_range / seeders 绝不能退化为全通过
	engBadCustom := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "strict_size_prof",
			Enabled: true,
			L1:      domain.L1HardGates{IncludeRuleIDs: []string{"BAD_SIZE"}},
		},
	})
	engBadCustom.SetCustomRules([]domain.CustomFilterRule{
		{ID: "BAD_SIZE", Name: "坏门槛", SizeRange: "not-a-range", Seeders: "not-a-number"},
	})
	decBadSize, errBadSize := engBadCustom.Evaluate(ctx, "strict_size_prof", nil, &domain.TorrentInfo{
		Title: "Movie.2024.1080p.WEB-DL", Size: 1, Seeders: 0,
	})
	if errBadSize == nil || (decBadSize != nil && decBadSize.Passed) {
		t.Fatalf("BUG-125: 坏 size_range/seeders 运行时必须返回配置错误且拒绝放行，实际 dec=%+v err=%v", decBadSize, errBadSize)
	}

	// BUG-084: L3 权重缺失自定义规则引用：保存拒绝 + 运行时返回配置错误
	profMissingL3 := domain.StructuredFilterProfile{
		Name:    "missing_l3_ref",
		Enabled: true,
		L3Weights: []domain.L3WeightRule{
			{ID: "w_miss", Label: "缺失引用", RuleID: "does-not-exist", Weight: 30},
		},
	}
	if err := ValidateStructuredFilterProfilesWithCustomRules([]domain.StructuredFilterProfile{profMissingL3}, nil); err == nil {
		t.Fatal("BUG-084: L3 RuleID 引用不存在自定义规则必须校验失败")
	}
	profMissingL3Feat := domain.StructuredFilterProfile{
		Name:    "missing_l3_feat_ref",
		Enabled: true,
		L3Weights: []domain.L3WeightRule{
			{ID: "w_miss2", Label: "缺失rule前缀", Feature: "rule:does-not-exist", Weight: 20},
		},
	}
	if err := ValidateStructuredFilterProfilesWithCustomRules([]domain.StructuredFilterProfile{profMissingL3Feat}, nil); err == nil {
		t.Fatal("BUG-084: L3 Feature rule:<id> 引用不存在自定义规则必须校验失败")
	}
	engMissingL3 := NewEngine([]domain.StructuredFilterProfile{profMissingL3})
	decL3, errL3 := engMissingL3.Evaluate(ctx, "missing_l3_ref", nil, &domain.TorrentInfo{
		Title: "Movie.2024.1080p.BluRay", Seeders: 10,
	})
	if errL3 == nil || (decL3 != nil && decL3.Passed) {
		t.Fatalf("BUG-084: L3 缺失自定义规则运行时必须返回配置错误且不静默得 0 分放行，实际 dec=%+v err=%v", decL3, errL3)
	}

	// BUG-165: L3 未知 feature 白名单校验
	if err := ValidateStructuredFilterProfile(domain.StructuredFilterProfile{
		Name: "bad_l3_feat",
		L3Weights: []domain.L3WeightRule{
			{ID: "w1", Feature: "bt4e_nonexistent_feature", Weight: 100},
		},
	}); err == nil {
		t.Fatal("BUG-165: L3 未知 feature 必须被白名单拒绝")
	}
	if err := ValidateStructuredFilterProfile(domain.StructuredFilterProfile{
		Name: "bad_l3_team_empty",
		L3Weights: []domain.L3WeightRule{
			{ID: "w1", Feature: "team:   ", Weight: 10},
		},
	}); err == nil {
		t.Fatal("BUG-165: L3 空 team: 表达式必须拒绝")
	}

	// BUG-166: L1.MaxDownloadFactor < 0 拒绝
	if err := ValidateStructuredFilterProfile(domain.StructuredFilterProfile{
		Name: "neg_dl_factor",
		L1:   domain.L1HardGates{MaxDownloadFactor: -1},
	}); err == nil {
		t.Fatal("BUG-166: 负 max_download_factor 必须拒绝")
	}

	// BUG-131: 场景规则组引用不存在配置：保存校验拒绝 + 运行时不静默回退默认规则
	profs := []domain.StructuredFilterProfile{
		{Name: "电影主力", Enabled: true},
	}
	if err := ValidateScenarioFilterRuleGroups("SubscribeFilterRuleGroups", []string{"GHOST"}, profs); err == nil {
		t.Fatal("BUG-131: 引用不存在规则组的场景配置必须校验失败")
	}
	if err := ValidateScenarioFilterRuleGroups("SubscribeFilterRuleGroups", []string{"电影主力", "默认 4K 洗版"}, profs); err != nil {
		t.Fatalf("BUG-131: 合法场景配置不应失败: %v", err)
	}
	engGhostScene := NewEngine(profs)
	engGhostScene.SetSceneRuleGroups("subscribe", []string{"GHOST"})
	decGhost, errGhost := engGhostScene.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeMovie,
		Scene:     "subscribe",
	}, nil, &domain.TorrentInfo{Title: "Movie.2024.1080p.BluRay", Seeders: 10})
	if errGhost == nil || decGhost != nil {
		t.Fatalf("BUG-131: 场景规则组引用不存在配置时不能静默回退默认，应返回错误，实际 dec=%+v err=%v", decGhost, errGhost)
	}

	// BUG-132: EvaluatePK 拒绝空标题、负体积、负做种候选
	engPK := NewEngine([]domain.StructuredFilterProfile{DefaultStructuredProfile()})
	pkBadCases := []RankedCandidate{
		{Torrent: &domain.TorrentInfo{Title: "   ", Size: 1024, Seeders: 1}},
		{Torrent: &domain.TorrentInfo{Title: "Valid.Title.1080p", Size: -100, Seeders: 1}},
		{Torrent: &domain.TorrentInfo{Title: "Valid.Title.1080p", Size: 1024, Seeders: -3}},
	}
	for i, bc := range pkBadCases {
		if _, err := engPK.EvaluatePK(DefaultStructuredProfile(), []RankedCandidate{bc}); err == nil {
			t.Fatalf("BUG-132: 非法 PK 候选[%d] 应返回错误", i)
		}
		if _, err := EvaluatePK(DefaultStructuredProfile(), []RankedCandidate{bc}); err == nil {
			t.Fatalf("BUG-132: 包级 EvaluatePK 非法候选[%d] 应返回错误", i)
		}
	}
}
