package auth

import (
	"strings"
	"sync"
	"time"
)

type rateKey struct {
	dim   string // "ip" | "account"
	scope string
	val   string
}

// RateLimiter 提供线程安全、按客户端 IP 与账号双维度的认证与 MFA 防爆破滑动窗口限流器。
type RateLimiter struct {
	mu                 sync.Mutex
	window             time.Duration
	maxAccountFailures int
	maxIPFailures      int
	maxBuckets         int
	buckets            map[rateKey][]time.Time
}

// NewRateLimiter 创建滑动窗口限流器（默认 5 分钟窗口、单账号 8 次、单 IP 25 次）。
func NewRateLimiter(window time.Duration, maxAccountFailures, maxIPFailures int) *RateLimiter {
	if window <= 0 {
		window = 5 * time.Minute
	}
	if maxAccountFailures <= 0 {
		maxAccountFailures = 8
	}
	if maxIPFailures <= 0 {
		maxIPFailures = 25
	}
	return &RateLimiter{
		window:             window,
		maxAccountFailures: maxAccountFailures,
		maxIPFailures:      maxIPFailures,
		maxBuckets:         4096,
		buckets:            make(map[rateKey][]time.Time),
	}
}

func (l *RateLimiter) prune(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	if i == 0 {
		return ts
	}
	return append(ts[:0], ts[i:]...)
}

func (l *RateLimiter) limitForKey(k rateKey) int {
	if k.dim == "ip" {
		return l.maxIPFailures
	}
	return l.maxAccountFailures
}

func (l *RateLimiter) pruneAllLocked(cutoff time.Time) {
	for k, ts := range l.buckets {
		pruned := l.prune(ts, cutoff)
		if len(pruned) == 0 {
			delete(l.buckets, k)
		} else {
			l.buckets[k] = pruned
		}
	}
}

// evictIdleIfNeededLocked 仅淘汰过期桶或最旧的非锁定空闲桶；严禁淘汰处于活跃锁定状态的桶。
// 返回 true 表示当前存在可用容量（len(l.buckets) < l.maxBuckets），返回 false 表示全部桶均为活跃锁定且容量已满。
func (l *RateLimiter) evictIdleIfNeededLocked(now time.Time) bool {
	if len(l.buckets) < l.maxBuckets {
		return true
	}
	l.pruneAllLocked(now.Add(-l.window))
	for len(l.buckets) >= l.maxBuckets {
		var (
			victimKey  rateKey
			victimTime time.Time
			victimLen  int
			found      bool
		)
		for k, ts := range l.buckets {
			if len(ts) >= l.limitForKey(k) {
				// 活跃锁定桶严禁被淘汰
				continue
			}
			lastAt := ts[len(ts)-1]
			if !found || lastAt.Before(victimTime) || (lastAt.Equal(victimTime) && len(ts) < victimLen) {
				victimKey = k
				victimTime = lastAt
				victimLen = len(ts)
				found = true
			}
		}
		if !found {
			return false
		}
		delete(l.buckets, victimKey)
	}
	return true
}

func (l *RateLimiter) minLockedRetryAfterLocked(now time.Time) int {
	minWait := 0
	for k, ts := range l.buckets {
		if len(ts) < l.limitForKey(k) || len(ts) == 0 {
			continue
		}
		rem := int(l.window.Seconds() - now.Sub(ts[0]).Seconds())
		if rem < 1 {
			rem = 1
		}
		if minWait == 0 || rem < minWait {
			minWait = rem
		}
	}
	if minWait < 1 {
		minWait = 1
	}
	return minWait
}

// Check 检查是否触发限流；若被限流或限流桶全被活跃锁定占满（fail-closed）返回 (false, retryAfterSeconds)。
func (l *RateLimiter) Check(scope, clientIP, account string) (allowed bool, retryAfter int) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	type checkItem struct {
		key   rateKey
		limit int
	}
	var checks []checkItem
	if ip := strings.TrimSpace(clientIP); ip != "" {
		checks = append(checks, checkItem{key: rateKey{"ip", scope, ip}, limit: l.maxIPFailures})
	}
	if acc := strings.ToLower(strings.TrimSpace(account)); acc != "" {
		checks = append(checks, checkItem{key: rateKey{"account", scope, acc}, limit: l.maxAccountFailures})
	}

	maxWait := 0
	hasUnseenKey := false
	for _, c := range checks {
		ts, ok := l.buckets[c.key]
		if !ok {
			hasUnseenKey = true
			continue
		}
		ts = l.prune(ts, cutoff)
		if len(ts) == 0 {
			delete(l.buckets, c.key)
			hasUnseenKey = true
			continue
		}
		l.buckets[c.key] = ts
		if len(ts) >= c.limit {
			rem := int(l.window.Seconds() - now.Sub(ts[0]).Seconds())
			if rem < 1 {
				rem = 1
			}
			if rem > maxWait {
				maxWait = rem
			}
		}
	}
	if maxWait > 0 {
		return false, maxWait
	}
	// 容量被活跃锁定桶占满且无法再追踪新来源/新账号时，执行 fail-closed 拒绝，杜绝洪水驱逐绕过
	if hasUnseenKey && len(l.buckets) >= l.maxBuckets {
		l.pruneAllLocked(cutoff)
		if len(l.buckets) >= l.maxBuckets {
			hasIdle := false
			for k, ts := range l.buckets {
				if len(ts) < l.limitForKey(k) {
					hasIdle = true
					break
				}
			}
			if !hasIdle {
				return false, l.minLockedRetryAfterLocked(now)
			}
		}
	}
	return true, 0
}

// RecordFailure 记录一次失败的登录或 MFA 尝试。
func (l *RateLimiter) RecordFailure(scope, clientIP, account string) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	recordKey := func(k rateKey) {
		if ts, exists := l.buckets[k]; exists {
			l.buckets[k] = append(l.prune(ts, cutoff), now)
			return
		}
		if !l.evictIdleIfNeededLocked(now) {
			// 所有现有桶均处于活跃锁定，拒绝驱逐以保护活跃锁定状态
			return
		}
		l.buckets[k] = []time.Time{now}
	}

	if ip := strings.TrimSpace(clientIP); ip != "" {
		recordKey(rateKey{"ip", scope, ip})
	}
	if acc := strings.ToLower(strings.TrimSpace(account)); acc != "" {
		recordKey(rateKey{"account", scope, acc})
	}
}

// RecordSuccess 登录成功后仅清理账号维度失败计数（保留 IP 维度防分布式撞库）。
func (l *RateLimiter) RecordSuccess(scope, account string) {
	acc := strings.ToLower(strings.TrimSpace(account))
	if acc == "" {
		return
	}
	l.mu.Lock()
	delete(l.buckets, rateKey{"account", scope, acc})
	l.mu.Unlock()
}

// Reset 清空全部限流桶（用于单测隔离）。
func (l *RateLimiter) Reset() {
	l.mu.Lock()
	clear(l.buckets)
	l.mu.Unlock()
}
