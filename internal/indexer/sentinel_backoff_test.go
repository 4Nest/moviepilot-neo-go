package indexer

import (
	"context"
	"testing"
	"time"
)

func TestSiteHealthSentinel_ExponentialBackoff_Debounce_AndRateLimitIsolation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)

	s := NewSiteHealthSentinel(nil)
	s.nowFunc = func() time.Time { return now }
	s.Configure(true, 3, 10*time.Minute)
	s.SetFailureDebounce(3 * time.Second)

	// 1. 并发 3s 窗口内同站连续 3 次网络报错应合并计 1 次，不被单次瞬断秒熔断
	s.RecordFailure(ctx, "hdwing.org", "dial timeout 1", false)
	now = now.Add(500 * time.Millisecond)
	s.RecordFailure(ctx, "hdwing.org", "dial timeout 2", false)
	now = now.Add(500 * time.Millisecond)
	s.RecordFailure(ctx, "hdwing.org", "dial timeout 3", false)
	st := s.GetStatus("hdwing.org")
	if st.CircuitOpen || st.ConsecutiveFails != 1 {
		t.Fatalf("3s 并发防抖应合并为 1 次失败且未熔断，实际: %+v", st)
	}

	// 2. 跨防抖窗口连续达到阈值 3 次 -> 第 1 阶熔断冷却 10 分钟
	now = now.Add(5 * time.Second)
	s.RecordFailure(ctx, "hdwing.org", "522 timeout", false)
	now = now.Add(5 * time.Second)
	if !s.RecordFailure(ctx, "hdwing.org", "522 timeout", false) {
		t.Fatalf("第 3 次有效失败应触发熔断告警")
	}
	st = s.GetStatus("hdwing.org")
	if !st.CircuitOpen || st.CircuitKind != "network" || st.TripCount != 1 || st.CircuitUntil == nil {
		t.Fatalf("第 1 阶熔断状态异常: %+v", st)
	}
	if d := st.CircuitUntil.Sub(now); d != 10*time.Minute {
		t.Fatalf("第 1 阶熔断冷却期望 10m，实际 %v", d)
	}

	// 3. 10m 冷却到期进入半开试探，期间 GetStatus 暴露 half_open=true；若试探失败升级第 2 阶 20 分钟
	now = now.Add(10*time.Minute + time.Second)
	if open, _ := s.IsCircuitOpen("hdwing.org", true); open {
		t.Fatalf("冷却到期应放行 1 个半开试探令牌")
	}
	stHalf := s.GetStatus("hdwing.org")
	if !stHalf.HalfOpen || stHalf.CircuitKind != "half_open" {
		t.Fatalf("半开试探中应暴露 half_open 状态: %+v", stHalf)
	}
	s.RecordFailure(ctx, "hdwing.org", "probe 522", false)
	st2 := s.GetStatus("hdwing.org")
	if st2.TripCount != 2 || st2.CircuitUntil == nil || st2.CircuitUntil.Sub(now) != 20*time.Minute {
		t.Fatalf("第 2 阶熔断冷却期望 20m (trip=2)，实际: %+v", st2)
	}

	// 4. 即使半开试探临时成功 1 次，2 小时抖动窗口内再次触发仍按阶梯退避升级至第 3 阶 40 分钟
	now = now.Add(20*time.Minute + time.Second)
	if open, _ := s.IsCircuitOpen("hdwing.org", true); open {
		t.Fatalf("第 2 阶冷却到期应放行半开试探")
	}
	s.RecordSuccess("hdwing.org")
	for i := 0; i < 3; i++ {
		now = now.Add(5 * time.Second)
		s.RecordFailure(ctx, "hdwing.org", "flap again", false)
	}
	st3 := s.GetStatus("hdwing.org")
	if st3.TripCount != 3 || st3.CircuitUntil == nil || st3.CircuitUntil.Sub(now) != 40*time.Minute {
		t.Fatalf("第 3 阶熔断冷却期望 40m (trip=3)，实际: %+v", st3)
	}

	// 5. 手动 ClearState 清空历史阶梯记忆
	s.ClearState("hdwing.org")
	for i := 0; i < 3; i++ {
		now = now.Add(5 * time.Second)
		s.RecordFailure(ctx, "hdwing.org", "fresh trip", false)
	}
	stFresh := s.GetStatus("hdwing.org")
	if stFresh.TripCount != 1 || stFresh.CircuitUntil == nil || stFresh.CircuitUntil.Sub(now) != 10*time.Minute {
		t.Fatalf("ClearState 后应从第 1 阶 10m 重新开始，实际: %+v", stFresh)
	}

	// 6. HTTP 429 限流独立走 rateLimitedUntil 退避，不累加常规故障 consecutiveFails 误升级为网络故障熔断
	for i := 0; i < 3; i++ {
		s.RecordRateLimit(ctx, "rl.example.org", 0, "HTTP 429")
	}
	rlSt := s.GetStatus("rl.example.org")
	if !rlSt.CircuitOpen || rlSt.CircuitKind != "rate_limit" {
		t.Fatalf("429 限流应归类为 rate_limit，实际: %+v", rlSt)
	}
	if rlSt.ConsecutiveFails != 0 {
		t.Fatalf("429 限流不应累加常规故障 consecutiveFails，实际=%d", rlSt.ConsecutiveFails)
	}
	if rlSt.RateLimitedUntil == nil || rlSt.RateLimitedUntil.Sub(now) != 5*time.Minute {
		t.Fatalf("第 3 次 429 阶梯退避期望 5m，实际: %+v", rlSt.RateLimitedUntil)
	}
}
