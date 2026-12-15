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
