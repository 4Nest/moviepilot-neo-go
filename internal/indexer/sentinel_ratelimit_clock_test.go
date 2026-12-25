package indexer

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestSentinelWaitRateLimit_FrozenClockNeverReleases429Early 验证：
// 注入时钟冻结时，429 冷却在逻辑时钟视角下仍未到期，WaitRateLimit 等待后复查必须返回 limited=true，
// 严禁提前放行，且不得空转耗尽 maxWait。
func TestSentinelWaitRateLimit_FrozenClockNeverReleases429Early(t *testing.T) {
	s := NewSiteHealthSentinel(nil)
	fixed := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	s.nowFunc = func() time.Time { return fixed }

	domainRaw := "frozen-429.example.test"
	norm := NormalizeDomain(domainRaw)
	until := fixed.Add(60 * time.Millisecond)
	s.mu.Lock()
	s.states[norm] = &siteHealthState{rateLimitedUntil: &until}
	s.mu.Unlock()

	start := time.Now()
	limited, reason := s.WaitRateLimit(context.Background(), domainRaw, 0, 0, 0, 5*time.Second)
	elapsed := time.Since(start)

	if !limited {
		t.Fatalf("冻结时钟下 429 冷却未解除，绝不能提前放行，实际 limited=false")
	}
	if reason == "" {
		t.Fatalf("预期返回明确的 429 限流原因")
	}
	if elapsed > 1*time.Second {
		t.Fatalf("冻结时钟检测到停滞后应立即 Fail-Closed 返回，不应耗尽 5s maxWait，实际耗时=%v", elapsed)
	}
}

// TestSentinelWaitRateLimit_429CooldownExpiresAndReChecksExtension 验证：
// 1. 正常时钟下 429 冷却到期后复查通过并返回 limited=false；
// 2. 若睡眠期间被并发 429 续期超出 maxWait，复查必须返回 limited=true 而不提前放行。
func TestSentinelWaitRateLimit_429CooldownExpiresAndReChecksExtension(t *testing.T) {
	t.Run("cooldown_expires_normally", func(t *testing.T) {
		s := NewSiteHealthSentinel(nil)
		domainRaw := "expire-429.example.test"
		norm := NormalizeDomain(domainRaw)
		until := time.Now().Add(50 * time.Millisecond)
		s.mu.Lock()
		s.states[norm] = &siteHealthState{rateLimitedUntil: &until}
		s.mu.Unlock()

		limited, reason := s.WaitRateLimit(context.Background(), domainRaw, 0, 0, 0, time.Second)
		if limited {
			t.Fatalf("冷却到期后应放行，实际 limited=true reason=%q", reason)
		}
	})

	t.Run("cooldown_extended_concurrently_rechecks_and_blocks", func(t *testing.T) {
		s := NewSiteHealthSentinel(nil)
		domainRaw := "extend-429.example.test"
		norm := NormalizeDomain(domainRaw)
		until := time.Now().Add(50 * time.Millisecond)
		s.mu.Lock()
		s.states[norm] = &siteHealthState{rateLimitedUntil: &until}
		s.mu.Unlock()

		go func() {
			time.Sleep(20 * time.Millisecond)
			extended := time.Now().Add(5 * time.Second)
			s.mu.Lock()
			s.states[norm] = &siteHealthState{rateLimitedUntil: &extended}
			s.mu.Unlock()
		}()

		limited, reason := s.WaitRateLimit(context.Background(), domainRaw, 0, 0, 0, 200*time.Millisecond)
		if !limited {
			t.Fatalf("并发 429 续期超出 maxWait 后复查必须拒绝放行，实际 limited=false")
		}
		if reason == "" {
			t.Fatalf("预期返回限流原因")
		}
	})
}

// TestSentinelWaitRateLimit_SkewedClockRespectsRealContextDeadline 验证：
// 当注入时钟相对真实墙钟偏移 +2h（但正常随真实时间推进）时：
// 1. 需等待 1s 且真实 ctx 超时 5s -> 不得误判 deadline，等待约 1s 后成功放行；
// 2. 需等待 5s 且真实 ctx 超时 1s -> 正确按真实墙钟快速拒绝。
func TestSentinelWaitRateLimit_SkewedClockRespectsRealContextDeadline(t *testing.T) {
	s := NewSiteHealthSentinel(nil)
	s.nowFunc = func() time.Time { return time.Now().Add(2 * time.Hour) }

	t.Run("within_real_deadline_waits_and_passes", func(t *testing.T) {
		domainRaw := "skew-pass.example.test"
		norm := NormalizeDomain(domainRaw)
		s.rateMu.Lock()
		s.rateLogs[norm] = []time.Time{s.nowFunc().Add(-850 * time.Millisecond)}
		s.rateMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		limited, reason := s.WaitRateLimit(ctx, domainRaw, 0, 0, 1, 3*time.Second)
		elapsed := time.Since(start)
		if limited {
			t.Fatalf("偏移时钟下仅需等待 ~150ms（远小于 5s 真实 deadline），不应误判超时，实际 reason=%q elapsed=%v", reason, elapsed)
		}
		if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
			t.Fatalf("预期等待约 150ms 后放行，实际耗时=%v", elapsed)
		}
	})

	t.Run("exceeds_real_deadline_rejects_immediately", func(t *testing.T) {
		domainRaw := "skew-reject.example.test"
		norm := NormalizeDomain(domainRaw)
		s.rateMu.Lock()
		s.rateLogs[norm] = []time.Time{s.nowFunc()}
		s.rateMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()

		start := time.Now()
		limited, _ := s.WaitRateLimit(ctx, domainRaw, 0, 0, 5, 10*time.Second)
		elapsed := time.Since(start)
		if !limited {
			t.Fatalf("真实等待 5s 超出 1s 真实 deadline，应立即返回 limited=true")
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("超出真实 deadline 应快速拒绝，实际耗时=%v", elapsed)
		}
	})
}

// TestSentinelWaitRateLimit_FrozenClockWindowDoesNotSpinForever 验证冻结时钟进入流控等待后不会死循环。
func TestSentinelWaitRateLimit_FrozenClockWindowDoesNotSpinForever(t *testing.T) {
	s := NewSiteHealthSentinel(nil)
	var mu sync.Mutex
	cur := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	s.nowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}

	domainRaw := "frozen-window.example.test"
	norm := NormalizeDomain(domainRaw)
	s.rateMu.Lock()
	s.rateLogs[norm] = []time.Time{cur.Add(-950 * time.Millisecond)}
	s.rateMu.Unlock()

	start := time.Now()
	limited, _ := s.WaitRateLimit(context.Background(), domainRaw, 0, 0, 1, 5*time.Second)
	elapsed := time.Since(start)
	if !limited {
		t.Fatalf("冻结时钟下窗口未推进时不应放行")
	}
	if elapsed > 1*time.Second {
		t.Fatalf("冻结时钟检测到停滞应立即退出而非死循环，实际耗时=%v", elapsed)
	}
}
