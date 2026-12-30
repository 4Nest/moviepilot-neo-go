// Package cloudkit 是 L1 跨云盘共享高性能基础设施层：
// 提供自适应令牌桶限流、多代际泛型缓存与单飞、HTTP/2 + DNS 缓存连接池、
// 并发分片上传与单次多哈希指纹缓存、并发分页拉取与异步退避轮询。
// 本包仅可依赖 internal/domain 与 Go 标准库及基础并发原语，供所有 L2 云盘驱动共享。
package cloudkit

import (
	"context"
	"math"
	"sync"
	"time"
)

// AdaptiveLimiter 提供按桶隔离的平滑令牌桶限流器，支持：
//   - Burst 突发吸收（仅当 burst > 1 时启用，QPS <= 1 或单槽模式保持严格平滑不突刺）；
//   - 热更新速率时即时唤醒等待者（零槽位债务，取消/超时不消耗配额）；
//   - AIMD 429 自适应退避（遇到限流乘性降速并进入短冷却，连续成功后逐步恢复目标速率）。
type AdaptiveLimiter struct {
	mu           sync.Mutex
	defaultQPS   float64
	defaultBurst float64
	buckets      map[string]*limiterBucket
	notify       chan struct{}
}

type limiterBucket struct {
	targetQPS      float64
	effectiveQPS   float64
	burst          float64
	tokens         float64
	lastRefill     time.Time
	lastGrant      time.Time
	cooldownUntil  time.Time
	successStreak  int
	initialized    bool
}

// NewAdaptiveLimiter 创建多桶自适应限流器。
// defaultQPS <= 0 表示默认不限流；defaultBurst <= 1 表示严格单令牌平滑间隔。
func NewAdaptiveLimiter(defaultQPS, defaultBurst float64) *AdaptiveLimiter {
	if defaultBurst < 1 {
		defaultBurst = 1
	}
	return &AdaptiveLimiter{
		defaultQPS:   defaultQPS,
		defaultBurst: defaultBurst,
		buckets:      make(map[string]*limiterBucket),
		notify:       make(chan struct{}),
	}
}

func (l *AdaptiveLimiter) getOrInitLocked(name string, now time.Time) *limiterBucket {
	b, ok := l.buckets[name]
	if ok {
		return b
	}
	qps := l.defaultQPS
	burst := effectiveBurstForQPS(qps, l.defaultBurst)
	b = &limiterBucket{
		targetQPS:    qps,
		effectiveQPS: qps,
		burst:        burst,
		tokens:       burst,
		lastRefill:   now,
		initialized:  true,
	}
	l.buckets[name] = b
	return b
}

func effectiveBurstForQPS(qps, configuredBurst float64) float64 {
	if qps <= 0 {
		return 1
	}
	if configuredBurst <= 1 {
		return 1
	}
	// 低速模式下严格收敛 burst=1，防止首秒突刺触发上游秒级风控
	if qps < 2.0 {
		return 1
	}
	if configuredBurst > qps {
		return math.Max(1, math.Floor(qps))
	}
	return configuredBurst
}

// SetBucketRate 热更新指定桶的目标速率与突发容量，并立即唤醒阻塞中的等待者重新评估等待时长。
// qps <= 0 表示不限流；burst <= 0 时沿用默认突发配置。
func (l *AdaptiveLimiter) SetBucketRate(name string, qps, burst float64) {
	if l == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	if burst <= 0 {
		burst = l.defaultBurst
	}
	eb := effectiveBurstForQPS(qps, burst)
	b, ok := l.buckets[name]
	if !ok {
		b = &limiterBucket{
			targetQPS:    qps,
			effectiveQPS: qps,
			burst:        eb,
			tokens:       eb,
			lastRefill:   now,
			initialized:  true,
		}
		l.buckets[name] = b
	} else {
		b.targetQPS = qps
		b.effectiveQPS = qps
		b.burst = eb
		if b.tokens > eb {
			b.tokens = eb
		}
		if b.lastRefill.After(now) {
			b.lastRefill = now
		}
		if b.lastGrant.After(now) {
			b.lastGrant = now
		}
		b.cooldownUntil = time.Time{}
		b.successStreak = 0
	}
	l.broadcastLocked()
	l.mu.Unlock()
}

// BucketQPS 返回指定桶当前生效的 QPS（0 表示不限流）。
func (l *AdaptiveLimiter) BucketQPS(name string) float64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.buckets[name]; ok {
		return b.effectiveQPS
	}
	return l.defaultQPS
}

// BucketTargetQPS 返回指定桶配置的目标 QPS。
func (l *AdaptiveLimiter) BucketTargetQPS(name string) float64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.buckets[name]; ok {
		return b.targetQPS
	}
	return l.defaultQPS
}

// Wait 在指定桶申请 1 个令牌。仅在真正放行瞬间扣减令牌，ctx 取消或超时零槽位债务。
func (l *AdaptiveLimiter) Wait(ctx context.Context, bucket string) error {
	if l == nil {
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		l.mu.Lock()
		b := l.getOrInitLocked(bucket, now)
		if b.effectiveQPS <= 0 && !now.Before(b.cooldownUntil) {
			l.mu.Unlock()
			return nil
		}

		// 若处于 429 冷却期，优先等待冷却结束
		if now.Before(b.cooldownUntil) {
			wait := b.cooldownUntil.Sub(now)
			notifyCh := l.notify
			l.mu.Unlock()
			if err := sleepOrNotify(ctx, wait, notifyCh); err != nil {
				return err
			}
			continue
		}

		// burst == 1 时采用精确单槽间隔模式，保证严格最小间隔且首请求零延迟
		if b.burst <= 1.0 {
			interval := time.Duration(float64(time.Second) / b.effectiveQPS)
			var wait time.Duration
			if !b.lastGrant.IsZero() {
				if next := b.lastGrant.Add(interval); next.After(now) {
					wait = next.Sub(now)
				}
			}
			if wait <= 0 {
				b.lastGrant = now
				l.mu.Unlock()
				return nil
			}
			notifyCh := l.notify
			l.mu.Unlock()
			if err := sleepOrNotify(ctx, wait, notifyCh); err != nil {
				return err
			}
			continue
		}

		// burst > 1 时使用平滑令牌桶，吸收瞬时并发同时约束稳态平均 QPS
		elapsed := now.Sub(b.lastRefill).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(b.burst, b.tokens+elapsed*b.effectiveQPS)
			b.lastRefill = now
		}
		if b.tokens >= 1.0 {
			b.tokens -= 1.0
			b.lastGrant = now
			l.mu.Unlock()
			return nil
		}
		need := (1.0 - b.tokens) / b.effectiveQPS
		wait := time.Duration(need * float64(time.Second))
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		notifyCh := l.notify
		l.mu.Unlock()
		if err := sleepOrNotify(ctx, wait, notifyCh); err != nil {
			return err
		}
	}
}

// RecordThrottle 在上游返回 HTTP 429 或业务频控时触发 AIMD 乘性降速并设置短冷却窗口。
func (l *AdaptiveLimiter) RecordThrottle(bucket string, retryAfter time.Duration) {
	if l == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	b := l.getOrInitLocked(bucket, now)
	if b.effectiveQPS > 0 {
		// CK-17: 低速桶（targetQPS < 0.5）遇 429 必须严格降速而非反向抬升至 0.5 QPS
		minFloor := 0.5
		if b.targetQPS > 0 && b.targetQPS*0.5 < minFloor {
			minFloor = math.Max(0.05, b.targetQPS*0.5)
		}
		nextQPS := b.effectiveQPS * 0.5
		if nextQPS < minFloor {
			nextQPS = minFloor
		}
		b.effectiveQPS = nextQPS
		b.burst = effectiveBurstForQPS(nextQPS, b.burst)
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
	}
	b.successStreak = 0
	if retryAfter <= 0 {
		retryAfter = 2 * time.Second
	}
	if retryAfter > 30*time.Second {
		retryAfter = 30 * time.Second
	}
	if until := now.Add(retryAfter); until.After(b.cooldownUntil) {
		b.cooldownUntil = until
	}
	l.broadcastLocked()
	l.mu.Unlock()
}

// RecordSuccess 在请求成功时累加健康计数，若先前发生过 AIMD 降速则每连续成功 8 次线性回升 15% 直至目标 QPS。
func (l *AdaptiveLimiter) RecordSuccess(bucket string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	b, ok := l.buckets[bucket]
	if !ok || b.targetQPS <= 0 || b.effectiveQPS >= b.targetQPS {
		l.mu.Unlock()
		return
	}
	b.successStreak++
	if b.successStreak >= 8 {
		b.successStreak = 0
		step := math.Max(0.25, b.targetQPS*0.15)
		b.effectiveQPS = math.Min(b.targetQPS, b.effectiveQPS+step)
		b.burst = effectiveBurstForQPS(b.effectiveQPS, l.defaultBurst)
		l.broadcastLocked()
	}
	l.mu.Unlock()
}

func (l *AdaptiveLimiter) broadcastLocked() {
	if l.notify != nil {
		close(l.notify)
	}
	l.notify = make(chan struct{})
}

func sleepOrNotify(ctx context.Context, wait time.Duration, notifyCh <-chan struct{}) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-notifyCh:
		return nil
	case <-timer.C:
		return nil
	}
}
