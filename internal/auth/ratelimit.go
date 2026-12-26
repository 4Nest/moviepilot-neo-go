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

// RateLimitOutcome 描述一次通过 Reserve 预占的认证尝试最终结算结果。
type RateLimitOutcome uint8

const (
	// RateLimitNeutral 仅释放并发在途预占，不记录失败也不清理历史失败（如请求参数无效或 MFA 首阶段提示）。
	RateLimitNeutral RateLimitOutcome = iota
	// RateLimitFailure 原子释放在途预占并转为正式失败计数。
	RateLimitFailure
	// RateLimitSuccess 原子释放在途预占并清空账号维度失败计数（保留 IP 维度防分布式撞库）。
	RateLimitSuccess
)

// RateLimiter 提供线程安全、按客户端 IP 与账号双维度的认证与 MFA 防爆破滑动窗口限流器，
// 支持并发在途原子配额预占（Reserve）以彻底消除慢速 bcrypt/外部认证引发的 Check-then-RecordFailure TOCTOU 绕过。
type RateLimiter struct {
	mu                 sync.Mutex
	window             time.Duration
	maxAccountFailures int
	maxIPFailures      int
	maxBuckets         int
	scopeIPLimits      map[string]int
	buckets            map[rateKey][]time.Time
	inFlight           map[rateKey]int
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
		scopeIPLimits:      make(map[string]int),
		buckets:            make(map[rateKey][]time.Time),
		inFlight:           make(map[rateKey]int),
	}
}

// SetScopeIPLimit 为特定 scope 设置独立的单 IP 窗口上限（如匿名挑战签发入口更紧凑的防刷阈值）。
func (l *RateLimiter) SetScopeIPLimit(scope string, limit int) {
	if l == nil || strings.TrimSpace(scope) == "" || limit <= 0 {
		return
	}
	l.mu.Lock()
	if l.scopeIPLimits == nil {
		l.scopeIPLimits = make(map[string]int)
	}
	l.scopeIPLimits[scope] = limit
	l.mu.Unlock()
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

func (l *RateLimiter) ipLimitForScopeLocked(scope string) int {
	if l.scopeIPLimits != nil {
		if lim, ok := l.scopeIPLimits[scope]; ok && lim > 0 {
			return lim
		}
	}
	return l.maxIPFailures
}

func (l *RateLimiter) limitForKey(k rateKey) int {
	if k.dim == "ip" {
		return l.ipLimitForScopeLocked(k.scope)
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

// evictIdleIfNeededLocked 仅淘汰过期桶或最旧的非锁定空闲桶；严禁淘汰处于活跃锁定或在途状态的桶。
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
			if len(ts)+l.inFlight[k] >= l.limitForKey(k) || l.inFlight[k] > 0 {
				// 活跃锁定或有并发在途预占的桶严禁被淘汰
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
		if len(ts)+l.inFlight[k] < l.limitForKey(k) || len(ts) == 0 {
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

type rateCheckItem struct {
	key   rateKey
	limit int
}

func (l *RateLimiter) buildCheckItemsLocked(scope, clientIP, account string) []rateCheckItem {
	var checks []rateCheckItem
	if ip := strings.TrimSpace(clientIP); ip != "" {
		checks = append(checks, rateCheckItem{key: rateKey{"ip", scope, ip}, limit: l.ipLimitForScopeLocked(scope)})
	}
	if acc := strings.ToLower(strings.TrimSpace(account)); acc != "" {
		checks = append(checks, rateCheckItem{key: rateKey{"account", scope, acc}, limit: l.maxAccountFailures})
	}
	return checks
}

func (l *RateLimiter) checkLocked(checks []rateCheckItem, now time.Time) (allowed bool, retryAfter int) {
	cutoff := now.Add(-l.window)
	maxWait := 0
	hasUnseenKey := false
	for _, c := range checks {
		ts, ok := l.buckets[c.key]
		if ok {
			ts = l.prune(ts, cutoff)
			if len(ts) == 0 {
				delete(l.buckets, c.key)
				ok = false
			} else {
				l.buckets[c.key] = ts
			}
		}
		inFlight := l.inFlight[c.key]
		if !ok && inFlight == 0 {
			hasUnseenKey = true
			continue
		}
		if len(ts)+inFlight >= c.limit {
			rem := 1
			if len(ts) > 0 {
				rem = int(l.window.Seconds() - now.Sub(ts[0]).Seconds())
				if rem < 1 {
					rem = 1
				}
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
	if hasUnseenKey && len(l.buckets)+len(l.inFlight) >= l.maxBuckets {
		l.pruneAllLocked(cutoff)
		if len(l.buckets)+len(l.inFlight) >= l.maxBuckets {
			hasIdle := false
			for k, ts := range l.buckets {
				if len(ts)+l.inFlight[k] < l.limitForKey(k) && l.inFlight[k] == 0 {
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

func (l *RateLimiter) recordKeyLocked(k rateKey, now, cutoff time.Time) {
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

// Check 检查是否触发限流；若被限流或限流桶全被活跃锁定占满（fail-closed）返回 (false, retryAfterSeconds)。
func (l *RateLimiter) Check(scope, clientIP, account string) (allowed bool, retryAfter int) {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()
	checks := l.buildCheckItemsLocked(scope, clientIP, account)
	return l.checkLocked(checks, now)
}

// Reserve 原子检查并预占一次并发在途认证额度（failures + inFlight < limit）。
// 调用方须在认证流程结束时调用返回的 release(outcome)（可配合 defer release(RateLimitNeutral) 防止泄漏）：
//   - RateLimitFailure：在同一把锁内原子释放预占并写入正式失败时间戳；
//   - RateLimitSuccess：在同一把锁内原子释放预占并清空账号维度失败计数；
//   - RateLimitNeutral：仅释放预占。
func (l *RateLimiter) Reserve(scope, clientIP, account string) (allowed bool, retryAfter int, release func(RateLimitOutcome)) {
	now := time.Now()

	l.mu.Lock()
	checks := l.buildCheckItemsLocked(scope, clientIP, account)
	if ok, wait := l.checkLocked(checks, now); !ok {
		l.mu.Unlock()
		return false, wait, func(RateLimitOutcome) {}
	}
	if l.inFlight == nil {
		l.inFlight = make(map[rateKey]int)
	}
	for _, c := range checks {
		l.inFlight[c.key]++
	}
	l.mu.Unlock()

	var once sync.Once
	return true, 0, func(outcome RateLimitOutcome) {
		once.Do(func() {
			doneAt := time.Now()
			cutoff := doneAt.Add(-l.window)
			l.mu.Lock()
			defer l.mu.Unlock()
			for _, c := range checks {
				if n := l.inFlight[c.key]; n <= 1 {
					delete(l.inFlight, c.key)
				} else {
					l.inFlight[c.key] = n - 1
				}
				switch outcome {
				case RateLimitFailure:
					l.recordKeyLocked(c.key, doneAt, cutoff)
				case RateLimitSuccess:
					if c.key.dim == "account" {
						delete(l.buckets, c.key)
					}
				}
			}
		})
	}
}

// Consume 原子检查并立即消费一次限流配额（适用于按请求频次限流的无状态入口，如匿名 Passkey challenge 签发）。
func (l *RateLimiter) Consume(scope, clientIP, account string) (allowed bool, retryAfter int) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()
	checks := l.buildCheckItemsLocked(scope, clientIP, account)
	if ok, wait := l.checkLocked(checks, now); !ok {
		return false, wait
	}
	for _, c := range checks {
		l.recordKeyLocked(c.key, now, cutoff)
	}
	return true, 0
}

// RecordFailure 记录一次失败的登录或 MFA 尝试。
func (l *RateLimiter) RecordFailure(scope, clientIP, account string) {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	if ip := strings.TrimSpace(clientIP); ip != "" {
		l.recordKeyLocked(rateKey{"ip", scope, ip}, now, cutoff)
	}
	if acc := strings.ToLower(strings.TrimSpace(account)); acc != "" {
		l.recordKeyLocked(rateKey{"account", scope, acc}, now, cutoff)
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

// Reset 清空全部限流桶与在途预占（用于单测隔离）。
func (l *RateLimiter) Reset() {
	l.mu.Lock()
	clear(l.buckets)
	clear(l.inFlight)
	l.mu.Unlock()
}

