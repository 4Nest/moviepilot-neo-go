package cache

import (
	"math"
	"testing"
)

func TestEffectiveMemoryBudgetForLimit(t *testing.T) {
	const (
		mib384 = 384 << 20
		mib128 = 128 << 20
		mib32  = 32 << 20
		mib16  = 16 << 20
		mib4   = 4 << 20
		gib2   = 2 << 30
	)

	// 无 GOMEMLIMIT 时保持默认上限
	if got := effectiveMemoryBudgetForLimit(mib128, 0.125, mib16, math.MaxInt64); got != mib128 {
		t.Fatalf("无 GOMEMLIMIT 期望 %d，实际 %d", mib128, got)
	}
	// 非法比例（NaN / Inf / <=0 / >=1）安全回退默认上限
	for _, badFrac := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, -0.5, 1.0, 1.5} {
		if got := effectiveMemoryBudgetForLimit(mib128, badFrac, mib16, mib384); got != mib128 {
			t.Fatalf("非法比例 %v 期望回退默认 %d，实际 %d", badFrac, mib128, got)
		}
	}
	// 384MiB 容器下图片默认 128MiB 应自动收敛为 48MiB
	if got := effectiveMemoryBudgetForLimit(mib128, 0.125, mib16, mib384); got != 48<<20 {
		t.Fatalf("384MiB 下图片预算期望 48MiB，实际 %d", got)
	}
	// 384MiB 容器下字幕默认 32MiB 按 4.2% 收敛约 16MiB
	if got := effectiveMemoryBudgetForLimit(mib32, 0.042, mib4, mib384); got < 15<<20 || got > 17<<20 {
		t.Fatalf("384MiB 下字幕预算异常: %d", got)
	}
	// 2GiB 大内存容器不应超过默认 128MiB
	if got := effectiveMemoryBudgetForLimit(mib128, 0.125, mib16, gib2); got != mib128 {
		t.Fatalf("2GiB 下预算不应超过默认 128MiB，实际 %d", got)
	}
	// 极小容器应守住 minBytes 下限
	if got := effectiveMemoryBudgetForLimit(mib128, 0.125, mib16, 64<<20); got != mib16 {
		t.Fatalf("极小容器期望保底 %d，实际 %d", mib16, got)
	}
}
