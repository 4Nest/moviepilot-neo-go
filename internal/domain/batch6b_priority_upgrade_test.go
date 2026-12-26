package domain_test

import (
	"math"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatch6B_PriorityClampSymmetryAndOverflowGuard 回归验证 H10-R23-02 与 H10-R23-09：
// 1. EncodePriority 先截断再加偏置，严防正/负 int 溢出回绕；
// 2. ShouldUpgradeWithTierCount 对 candidate.L3Score 使用与 EncodePriority 严格一致的截断区间，
//    消除高分规则（L3Score > 1499）自洗版与劣质候选反向洗版死循环。
func TestBatch6B_PriorityClampSymmetryAndOverflowGuard(t *testing.T) {
	// H10-R23-09: 极值正/负 L3Score 编码绝不发生 int 溢出回绕
	maxEncoded := domain.EncodePriority(1, 0, math.MaxInt)
	nearMaxEncoded := domain.EncodePriority(1, 0, math.MaxInt-100)
	clampedTop := domain.EncodePriority(1, 0, 1499)
	normalEncoded := domain.EncodePriority(1, 0, 10)
	minEncoded := domain.EncodePriority(1, 0, math.MinInt)
	clampedBottom := domain.EncodePriority(1, 0, -500)

	if maxEncoded != 3999 || nearMaxEncoded != 3999 || clampedTop != 3999 {
		t.Fatalf("正极大 L3Score 应稳定截断至 3999，实际 max=%d nearMax=%d top=%d", maxEncoded, nearMaxEncoded, clampedTop)
	}
	if maxEncoded <= normalEncoded {
		t.Fatalf("正极大 L3Score 编码(%d)必须严格大于普通分(%d)", maxEncoded, normalEncoded)
	}
	if minEncoded != 2000 || clampedBottom != 2000 {
		t.Fatalf("负极大 L3Score 应稳定截断至 2000，实际 min=%d bottom=%d", minEncoded, clampedBottom)
	}

	// H10-R23-02: L3Score 超过 1499 时严禁自洗版与劣质候选反向降级死循环
	candA := domain.FilterDecision{
		Passed:          true,
		TierCount:       1,
		TierIndex:       0,
		L3Score:         1600,
		EncodedPriority: domain.EncodePriority(1, 0, 1600),
	}
	candB := domain.FilterDecision{
		Passed:          true,
		TierCount:       1,
		TierIndex:       0,
		L3Score:         1520,
		EncodedPriority: domain.EncodePriority(1, 0, 1520),
	}

	if domain.ShouldUpgrade(candA, candA.EncodedPriority, 15) {
		t.Fatalf("候选 A (L3=1600) 绝不能对自身编码优先级 (%d) 触发自洗版", candA.EncodedPriority)
	}
	if domain.ShouldUpgrade(candB, candA.EncodedPriority, 15) {
		t.Fatalf("劣质候选 B (L3=1520) 绝不能反向洗版替换优质候选 A (L3=1600)")
	}
	if domain.ShouldUpgrade(candA, candB.EncodedPriority, 15) {
		t.Fatalf("双方均已达编码上限 1499 时同档编码差为 0，不应触发往复洗版循环")
	}

	// H10-R23-02 + H10-R23-09: 极值 candidate.L3Score 在 ShouldUpgradeWithTierCount 中同样不溢出、不自洗版
	candMax := domain.FilterDecision{
		Passed:          true,
		TierCount:       2,
		TierIndex:       0,
		L3Score:         math.MaxInt,
		EncodedPriority: domain.EncodePriority(2, 0, math.MaxInt),
	}
	candMin := domain.FilterDecision{
		Passed:          true,
		TierCount:       2,
		TierIndex:       0,
		L3Score:         math.MinInt,
		EncodedPriority: domain.EncodePriority(2, 0, math.MinInt),
	}
	if domain.ShouldUpgradeWithTierCount(candMax, candMax.EncodedPriority, 2, 10) {
		t.Fatalf("math.MaxInt 候选绝不能触发自洗版")
	}
	if !domain.ShouldUpgradeWithTierCount(candMax, domain.EncodePriority(2, 0, 100), 2, 10) {
		t.Fatalf("math.MaxInt 候选截断至 1499 后相对 100 分差为 1399 >= 10，应允许正常升级")
	}
	if domain.ShouldUpgradeWithTierCount(candMin, candMin.EncodedPriority, 2, 10) {
		t.Fatalf("math.MinInt 候选绝不能触发自洗版")
	}
	if domain.ShouldUpgradeWithTierCount(candMin, domain.EncodePriority(2, 0, 100), 2, 10) {
		t.Fatalf("math.MinInt 候选绝不能升级高于它的 100 分记录")
	}
}
