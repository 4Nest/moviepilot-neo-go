package cloud115

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// RateBucketKind 区分 115 OpenAPI 与 Cookie 通道各自独立的目录/通用 API 与直链 downurl 限流桶，
// 单通道严格守卫各自 QPS 红线，双通道并行工作时互不挤占排队。
type RateBucketKind int

const (
	BucketAPI RateBucketKind = iota
	BucketDownURL
	BucketCookieAPI
	BucketCookieDownURL
	rateBucketCount
)

type qosWaiter struct {
	priority domain.QoSPriority
	bucket   RateBucketKind
	ch       chan struct{}
	canceled bool
}

// tokenBucket 是轻量无外部依赖的平滑令牌桶。
type tokenBucket struct {
	mu       sync.Mutex
	rate     float64 // tokens per second
	capacity float64
	tokens   float64
	last     time.Time
}

func newTokenBucket(qps float64) *tokenBucket {
	if qps <= 0 {
		qps = 1
	}
	// 严格单令牌平滑桶（capacity=1.0），杜绝冷启动首秒多并发突刺撞 115 秒级流控
	return &tokenBucket{
		rate:     qps,
		capacity: 1.0,
		tokens:   1.0,
		last:     time.Now(),
	}
}

func (b *tokenBucket) setRate(qps float64) {
	if qps <= 0 {
		return
	}
	b.mu.Lock()
	b.rate = qps
	b.capacity = 1.0
	if b.tokens > b.capacity {
		b.tokens = b.capacity
	}
	b.mu.Unlock()
}

func (b *tokenBucket) rateVal() float64 {
	b.mu.Lock()
	r := b.rate
	b.mu.Unlock()
	return r
}

func (b *tokenBucket) tryTake(now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(b.capacity, b.tokens+elapsed*b.rate)
		b.last = now
	}
	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}
	need := (1.0 - b.tokens) / b.rate
	wait := time.Duration(need * float64(time.Second))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return false, wait
}

type asyncNotificationEnqueuer interface {
	Enqueue(msg domain.NotificationMessage) error
}

// QoSScheduler 实现 P0 > P1 > P2 严格三级抢占队列、双独立 QPS 令牌桶与 CloudGuard 风控护盾。
type QoSScheduler struct {
	storageSlug string
	cooldown    time.Duration
	publisher   domain.EventPublisher
	notifier    domain.NotificationSender
	logger      *slog.Logger

	mu        sync.Mutex
	queues    [rateBucketCount][3][]*qosWaiter // [bucket][priority]
	buckets   [rateBucketCount]*tokenBucket
	dispatchW [rateBucketCount]bool

	// CloudGuard 全局熔断与分通道阶梯冷却状态
	guardMu           sync.RWMutex
	guardUntil        time.Time
	guardReason       string
	guardActiveLogged bool
	guardRisk911      bool
	guardRisk911At    time.Time
	onGuardChange     func(PersistedGuardSnapshot)
	channelCoolMu     sync.RWMutex
	channelCool       map[string]time.Time           // openapi | cookie:<id> -> cooldown end
	channelState      map[string]*channelGuardRecord // 分通道阶梯冷却档位与原因

	// 整理通道（全局 + openapi）风控冷却结束自动唤醒器
	recoverMu     sync.Mutex
	onRecover     func(reason string)
	recoverTimer  *time.Timer
	recoverTarget time.Time
	recoverGrace  time.Duration

	// 911 软告警（proapi 失败 + webapi 911）30 分钟节流
	softRiskMu sync.Mutex
	softRiskAt time.Time

	// 非阻塞告警与异步防抖快照落盘，避免阻塞 P0 /redirect 热切路径
	notifSem    chan struct{}
	snapCh      chan struct{}
	snapDirty   atomic.Bool
	snapMu      sync.Mutex
	snapStarted bool
	snapClosed  bool
	snapWG      sync.WaitGroup

	// 可观测统计
	p0Count atomic.Int64
	p1Count atomic.Int64
	p2Count atomic.Int64
	frozen  atomic.Int64

	closed chan struct{}
	once   sync.Once

	nowFn func() time.Time
}

func (s *QoSScheduler) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// NewQoSScheduler 创建 115 三级 QoS 抢占调度器与 CloudGuard 护盾。
func NewQoSScheduler(storageSlug string, apiQPS, downURLQPS float64, cooldown time.Duration, pub domain.EventPublisher, notifier domain.NotificationSender) *QoSScheduler {
	if cooldown <= 0 {
		cooldown = DefaultGuardCooldown
	}
	return &QoSScheduler{
		storageSlug: storageSlug,
		cooldown:    cooldown,
		publisher:   pub,
		notifier:    notifier,
		buckets: [rateBucketCount]*tokenBucket{
			BucketAPI:           newTokenBucket(apiQPS),
			BucketDownURL:       newTokenBucket(downURLQPS),
			BucketCookieAPI:     newTokenBucket(apiQPS),
			BucketCookieDownURL: newTokenBucket(downURLQPS),
		},
		channelCool:  make(map[string]time.Time),
		channelState: make(map[string]*channelGuardRecord),
		recoverGrace: 2 * time.Second,
		notifSem:     make(chan struct{}, 16),
		snapCh:       make(chan struct{}, 1),
		closed:       make(chan struct{}),
	}
}

type channelGuardRecord struct {
	until           time.Time
	tier            int
	lastTripAt      time.Time
	lastNotifAt     time.Time
	reason          string
	stableSuccesses int
	stableSince     time.Time
}

const (
	// channelQuietResetWindow 通道冷却自然到期后，持续无新限流的最低稳定静默时长；
	// 衰减严格基于冷却截止时间（until）起算，且不少于当前冷却封顶，避免 L4（30m）到期后立刻归零回 L1。
	channelQuietResetWindow = 60 * time.Minute

	// channelStableSuccessMinCount 冷却到期后降档/归零所需的最低连续成功次数。
	channelStableSuccessMinCount = 5

	// channelStableSuccessMinWindow 冷却到期后连续成功需持续跨越的最低稳定时间窗口。
	channelStableSuccessMinWindow = 5 * time.Minute
)

// steppedCooldownLadder 定义 115 单通道限流阶梯退避时长（单次偶发 30s 自愈，持续触发逐档升至封顶）。
var steppedCooldownLadder = []time.Duration{
	30 * time.Second,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	60 * time.Minute,
}

func (s *QoSScheduler) currentMaxCooldown() time.Duration {
	if s == nil {
		return DefaultGuardCooldown
	}
	s.guardMu.RLock()
	cd := s.cooldown
	s.guardMu.RUnlock()
	if cd <= 0 {
		return DefaultGuardCooldown
	}
	return cd
}

func channelQuietResetDuration(maxCooldown time.Duration) time.Duration {
	if maxCooldown > channelQuietResetWindow {
		return maxCooldown
	}
	return channelQuietResetWindow
}

func maxTierForCooldown(maxCooldown time.Duration) int {
	if maxCooldown <= 0 {
		return len(steppedCooldownLadder)
	}
	for i, step := range steppedCooldownLadder {
		if step >= maxCooldown {
			return i + 1
		}
	}
	return len(steppedCooldownLadder)
}

func isChannelQuietlyReset(rec *channelGuardRecord, now time.Time, maxCooldown time.Duration) bool {
	if rec == nil || rec.tier <= 0 {
		return false
	}
	if now.Before(rec.until) {
		return false
	}
	ref := rec.until
	if ref.IsZero() {
		ref = rec.lastTripAt
	}
	if ref.IsZero() {
		return false
	}
	return now.Sub(ref) >= channelQuietResetDuration(maxCooldown)
}

// SetOnGuardChange 注册冷却状态变更持久化回调（由上层写入 systemconfig）。
func (s *QoSScheduler) SetOnGuardChange(fn func(PersistedGuardSnapshot)) {
	if s == nil {
		return
	}
	s.guardMu.Lock()
	s.onGuardChange = fn
	s.guardMu.Unlock()
}

// UpdatePolicy 动态热更新目录/直链 QPS 令牌速率与最大风控冷却封顶时长。
func (s *QoSScheduler) UpdatePolicy(apiQPS, downURLQPS float64, maxCooldown time.Duration) {
	if s == nil {
		return
	}
	if apiQPS > 0 {
		s.buckets[BucketAPI].setRate(apiQPS)
		s.buckets[BucketCookieAPI].setRate(apiQPS)
	}
	if downURLQPS > 0 {
		s.buckets[BucketDownURL].setRate(downURLQPS)
		s.buckets[BucketCookieDownURL].setRate(downURLQPS)
	}
	if maxCooldown > 0 {
		s.guardMu.Lock()
		s.cooldown = maxCooldown
		s.guardMu.Unlock()
	}
}

// CurrentPolicy 返回当前生效的目录 QPS、直链 QPS 与最大风控冷却封顶时长。
func (s *QoSScheduler) CurrentPolicy() (apiQPS, downURLQPS float64, maxCooldown time.Duration) {
	if s == nil {
		return DefaultAPIQPS, DefaultDownURLQPS, DefaultGuardCooldown
	}
	s.guardMu.RLock()
	cd := s.cooldown
	s.guardMu.RUnlock()
	return s.buckets[BucketAPI].rateVal(), s.buckets[BucketDownURL].rateVal(), cd
}

func (s *QoSScheduler) sendNotificationAsync(msg domain.NotificationMessage) {
	if s == nil || s.notifier == nil {
		return
	}
	if enq, ok := s.notifier.(asyncNotificationEnqueuer); ok {
		_ = enq.Enqueue(msg)
		return
	}
	if s.notifSem == nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _ = s.notifier.Send(ctx, msg)
		}()
		return
	}
	select {
	case s.notifSem <- struct{}{}:
		go func() {
			defer func() { <-s.notifSem }()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _ = s.notifier.Send(ctx, msg)
		}()
	default:
	}
}

func (s *QoSScheduler) startSnapshotWorkerLocked() {
	if s.snapStarted || s.snapClosed {
		return
	}
	s.snapStarted = true
	s.snapWG.Add(1)
	go func() {
		defer s.snapWG.Done()
		const debounce = 150 * time.Millisecond
		for {
			select {
			case <-s.closed:
				if s.snapDirty.Swap(false) {
					s.flushGuardSnapshotNow()
				}
				return
			case <-s.snapCh:
				timer := time.NewTimer(debounce)
				select {
				case <-s.closed:
					timer.Stop()
					if s.snapDirty.Swap(false) {
						s.flushGuardSnapshotNow()
					}
					return
				case <-timer.C:
				}
				if s.snapDirty.Swap(false) {
					s.flushGuardSnapshotNow()
				}
			}
		}
	}()
}

func (s *QoSScheduler) flushGuardSnapshotNow() {
	s.guardMu.RLock()
	fn := s.onGuardChange
	s.guardMu.RUnlock()
	if fn == nil {
		return
	}
	fn(s.ExportGuardSnapshot())
}

// FlushGuardSnapshot 立即同步落盘尚未刷出的冷却快照（供优雅停机或测试确定性校验使用）。
func (s *QoSScheduler) FlushGuardSnapshot() {
	if s == nil {
		return
	}
	if s.snapDirty.Swap(false) {
		s.flushGuardSnapshotNow()
	}
}

func (s *QoSScheduler) emitGuardSnapshot() {
	s.guardMu.RLock()
	hasCallback := s.onGuardChange != nil
	s.guardMu.RUnlock()
	if !hasCallback {
		return
	}
	s.snapMu.Lock()
	if s.snapClosed {
		s.snapMu.Unlock()
		return
	}
	s.snapDirty.Store(true)
	s.startSnapshotWorkerLocked()
	s.snapMu.Unlock()
	select {
	case s.snapCh <- struct{}{}:
	default:
	}
}

// ExportGuardSnapshot 导出当前未过期的全局与分通道冷却快照（用于重启持久化）。
func (s *QoSScheduler) ExportGuardSnapshot() PersistedGuardSnapshot {
	now := s.now()
	maxCD := s.currentMaxCooldown()
	snap := PersistedGuardSnapshot{
		Channels:  make(map[string]PersistedChannelGuard),
		UpdatedAt: now.UTC(),
	}
	s.guardMu.RLock()
	if now.Before(s.guardUntil) {
		snap.GlobalUntil = s.guardUntil.UTC()
		snap.GlobalReason = s.guardReason
	}
	if s.guardRisk911 {
		snap.GuardRisk911 = true
		snap.GuardRisk911At = s.guardRisk911At.UTC()
	}
	s.guardMu.RUnlock()

	s.channelCoolMu.RLock()
	for ch, rec := range s.channelState {
		if rec == nil {
			continue
		}
		if now.Before(rec.until) || (rec.tier > 0 && !isChannelQuietlyReset(rec, now, maxCD)) {
			snap.Channels[ch] = PersistedChannelGuard{
				Until:      rec.until.UTC(),
				Tier:       rec.tier,
				LastTripAt: rec.lastTripAt.UTC(),
				Reason:     rec.reason,
			}
		}
	}
	for ch, until := range s.channelCool {
		if _, has := snap.Channels[ch]; !has && now.Before(until) {
			snap.Channels[ch] = PersistedChannelGuard{
				Until: until.UTC(),
				Tier:  1,
			}
		}
	}
	s.channelCoolMu.RUnlock()
	return snap
}

// RestoreGuardSnapshot 在服务启动时恢复尚未过期的冷却态，避免容器重启清零状态立刻撞风控。
func (s *QoSScheduler) RestoreGuardSnapshot(snap PersistedGuardSnapshot) {
	if s == nil {
		return
	}
	now := s.now()
	maxCD := s.currentMaxCooldown()
	quietWindow := channelQuietResetDuration(maxCD)
	s.guardMu.Lock()
	if snap.GlobalUntil.After(now) {
		s.guardUntil = snap.GlobalUntil
		s.guardReason = snap.GlobalReason
		s.guardActiveLogged = true
	}
	if snap.GuardRisk911 {
		s.guardRisk911 = true
		s.guardRisk911At = snap.GuardRisk911At
		s.guardActiveLogged = true
	}
	s.guardMu.Unlock()

	s.channelCoolMu.Lock()
	for ch, rec := range snap.Channels {
		if ch == "" {
			continue
		}
		if rec.Until.After(now) {
			s.channelCool[ch] = rec.Until
			s.channelState[ch] = &channelGuardRecord{
				until:      rec.Until,
				tier:       rec.Tier,
				lastTripAt: rec.LastTripAt,
				reason:     rec.Reason,
			}
		} else if rec.Tier > 0 {
			ref := rec.Until
			if ref.IsZero() {
				ref = rec.LastTripAt
			}
			if !ref.IsZero() && now.Sub(ref) < quietWindow {
				s.channelState[ch] = &channelGuardRecord{
					until:      rec.Until,
					tier:       rec.Tier,
					lastTripAt: rec.LastTripAt,
					reason:     rec.Reason,
				}
			}
		}
	}
	s.channelCoolMu.Unlock()
	s.scheduleTransferGuardRecovery()
}

// Close 停止调度器内部唤醒协程，并同步刷出挂起的风控快照。
func (s *QoSScheduler) Close() {
	s.once.Do(func() {
		s.recoverMu.Lock()
		if s.recoverTimer != nil {
			s.recoverTimer.Stop()
			s.recoverTimer = nil
		}
		s.recoverTarget = time.Time{}
		s.recoverMu.Unlock()
		s.snapMu.Lock()
		s.snapClosed = true
		close(s.closed)
		s.snapMu.Unlock()
		s.snapWG.Wait()
		if s.snapDirty.Swap(false) {
			s.flushGuardSnapshotNow()
		}
	})
}

// SetOnTransferGuardRecovered 注册 115 整理通道（全局熔断或 openapi 通道）风控冷却结束后的自动唤醒回调。
// 冷却自然到期（附加极短安全缓冲）或手动解除风控时均会异步触发，供上层自动拉起待整理任务。
func (s *QoSScheduler) SetOnTransferGuardRecovered(fn func(reason string)) {
	if s == nil {
		return
	}
	s.recoverMu.Lock()
	s.onRecover = fn
	s.recoverMu.Unlock()
	s.scheduleTransferGuardRecovery()
}

// SetTransferGuardRecoverGrace 调整冷却自然到期后的恢复缓冲时长（默认 2s，测试可缩短加速验证）。
func (s *QoSScheduler) SetTransferGuardRecoverGrace(d time.Duration) {
	if s == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	s.recoverMu.Lock()
	s.recoverGrace = d
	s.recoverMu.Unlock()
	s.scheduleTransferGuardRecovery()
}

// TransferGuardStatus 返回 115 整理/上传通道（全局熔断 + openapi 通道）的实时风控冷却状态、最晚截止时间与原因。
func (s *QoSScheduler) TransferGuardStatus() (cooling bool, until time.Time, reason string) {
	if s == nil {
		return false, time.Time{}, ""
	}
	now := s.now()
	s.guardMu.RLock()
	if now.Before(s.guardUntil) {
		until = s.guardUntil
		reason = s.guardReason
	}
	s.guardMu.RUnlock()

	s.channelCoolMu.RLock()
	chUntil := s.channelCool["openapi"]
	chReason := ""
	if rec := s.channelState["openapi"]; rec != nil {
		if rec.until.After(chUntil) {
			chUntil = rec.until
		}
		chReason = rec.reason
	}
	s.channelCoolMu.RUnlock()

	if now.Before(chUntil) && chUntil.After(until) {
		until = chUntil
		if chReason != "" {
			reason = chReason
		}
	}
	if !until.IsZero() && now.Before(until) {
		return true, until, reason
	}
	return false, time.Time{}, ""
}

func (s *QoSScheduler) scheduleTransferGuardRecovery() {
	if s == nil {
		return
	}
	cooling, until, _ := s.TransferGuardStatus()
	if !cooling || until.IsZero() {
		return
	}
	select {
	case <-s.closed:
		return
	default:
	}

	s.recoverMu.Lock()
	defer s.recoverMu.Unlock()
	if s.onRecover == nil && s.publisher == nil {
		return
	}
	target := until.Add(s.recoverGrace)
	// 若已有目标时间不早于本次的活跃 timer，避免重复重建
	if s.recoverTimer != nil && !target.After(s.recoverTarget) {
		return
	}
	if s.recoverTimer != nil {
		s.recoverTimer.Stop()
	}
	s.recoverTarget = target
	wait := target.Sub(s.now())
	if wait < 10*time.Millisecond {
		wait = 10 * time.Millisecond
	}
	s.recoverTimer = time.AfterFunc(wait, func() {
		s.handleTransferGuardTimerFired()
	})
}

func (s *QoSScheduler) handleTransferGuardTimerFired() {
	select {
	case <-s.closed:
		return
	default:
	}
	// 若期间又触发了新的延长冷却，顺延重新武装 timer，绝不在冷却未结束时误唤醒
	if cooling, _, _ := s.TransferGuardStatus(); cooling {
		s.recoverMu.Lock()
		s.recoverTimer = nil
		s.recoverTarget = time.Time{}
		s.recoverMu.Unlock()
		s.scheduleTransferGuardRecovery()
		return
	}

	s.recoverMu.Lock()
	s.recoverTimer = nil
	s.recoverTarget = time.Time{}
	fn := s.onRecover
	s.recoverMu.Unlock()

	s.fireTransferGuardRecovered("cooldown_expired", fn)
}

func (s *QoSScheduler) fireTransferGuardRecovered(reason string, fn func(string)) {
	select {
	case <-s.closed:
		return
	default:
	}
	s.guardMu.RLock()
	logger := s.logger
	pub := s.publisher
	slug := s.storageSlug
	s.guardMu.RUnlock()

	if logger != nil {
		logger.Info("115 整理通道风控冷却已结束，自动唤醒待整理任务恢复入库",
			"storage", slug, "reason", reason)
	}
	if pub != nil {
		pub.Publish(context.Background(), domain.EventCloudGuardRecover, map[string]any{
			"storage_slug": slug,
			"reason":       reason,
			"recovered_at": time.Now().UTC().Format(time.RFC3339),
		})
	}
	if fn != nil {
		go fn(reason)
	}
}

// SetLogger 注入 115 云盘板块结构化日志记录器。
func (s *QoSScheduler) SetLogger(l *slog.Logger) {
	if s == nil {
		return
	}
	s.guardMu.Lock()
	s.logger = l
	s.guardMu.Unlock()
}

// Acquire 按优先级（P0 > P1 > P2）和目标桶获取一次 115 API 调用配额。
// 当 CloudGuard 处于全局熔断冷却期时，所有 P1/P2 立即返回 ErrCloudGuardFrozen 冻结保号，绝不消耗令牌。
func (s *QoSScheduler) Acquire(ctx context.Context, priority domain.QoSPriority, bucket RateBucketKind) error {
	if priority < domain.QoSP0Realtime {
		priority = domain.QoSP0Realtime
	}
	if priority > domain.QoSP2Backfill {
		priority = domain.QoSP2Backfill
	}
	if bucket < 0 || bucket >= rateBucketCount {
		bucket = BucketAPI
	}

	// 风控熔断检查：冻结 P1/P2
	if s.IsGlobalGuardActive() {
		if priority >= domain.QoSP1Transfer {
			s.frozen.Add(1)
			return ErrCloudGuardFrozen
		}
		// P0 同样不撞全局已触发的限流，交由调用方优先回退有效直链缓存
		return ErrCloudGuardTripped
	}

	// 若当前无更高优先级等待且令牌充足，快速直通（零协程开销）
	s.mu.Lock()
	if !s.hasHigherOrEqualWaitingLocked(bucket, priority) {
		if ok, _ := s.buckets[bucket].tryTake(time.Now()); ok {
			s.mu.Unlock()
			s.recordPriority(priority)
			return nil
		}
	}

	w := &qosWaiter{
		priority: priority,
		bucket:   bucket,
		ch:       make(chan struct{}),
	}
	s.queues[bucket][priority] = append(s.queues[bucket][priority], w)
	if !s.dispatchW[bucket] {
		s.dispatchW[bucket] = true
		go s.dispatchLoop(bucket)
	}
	s.mu.Unlock()

	select {
	case <-w.ch:
		// 唤醒后再次校验风控（等待期间可能已触发熔断）
		if s.IsGlobalGuardActive() {
			if priority >= domain.QoSP1Transfer {
				s.frozen.Add(1)
				return ErrCloudGuardFrozen
			}
			return ErrCloudGuardTripped
		}
		s.recordPriority(priority)
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		w.canceled = true
		s.mu.Unlock()
		return ctx.Err()
	case <-s.closed:
		return context.Canceled
	}
}

func (s *QoSScheduler) hasHigherOrEqualWaitingLocked(bucket RateBucketKind, p domain.QoSPriority) bool {
	for prio := domain.QoSP0Realtime; prio <= p; prio++ {
		if len(s.queues[bucket][prio]) > 0 {
			return true
		}
	}
	return false
}

func (s *QoSScheduler) dispatchLoop(bucket RateBucketKind) {
	for {
		s.mu.Lock()
		// 若全局熔断触发，立刻唤醒所有 P1/P2 等待者让其快速失败退出
		if s.IsGlobalGuardActive() {
			for prio := domain.QoSP0Realtime; prio <= domain.QoSP2Backfill; prio++ {
				for _, w := range s.queues[bucket][prio] {
					if !w.canceled {
						close(w.ch)
					}
				}
				s.queues[bucket][prio] = nil
			}
			s.dispatchW[bucket] = false
			s.mu.Unlock()
			return
		}

		// 严格按 P0 -> P1 -> P2 查找队首有效等待者
		var next *qosWaiter
		var nextPrio domain.QoSPriority
		for prio := domain.QoSP0Realtime; prio <= domain.QoSP2Backfill; prio++ {
			q := s.queues[bucket][prio]
			for len(q) > 0 && q[0].canceled {
				q = q[1:]
			}
			s.queues[bucket][prio] = q
			if len(q) > 0 {
				next = q[0]
				nextPrio = prio
				break
			}
		}

		if next == nil {
			s.dispatchW[bucket] = false
			s.mu.Unlock()
			return
		}

		ok, wait := s.buckets[bucket].tryTake(time.Now())
		if ok {
			s.queues[bucket][nextPrio] = s.queues[bucket][nextPrio][1:]
			close(next.ch)
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()

		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-s.closed:
			timer.Stop()
			return
		}
	}
}

func (s *QoSScheduler) recordPriority(p domain.QoSPriority) {
	switch p {
	case domain.QoSP0Realtime:
		s.p0Count.Add(1)
	case domain.QoSP1Transfer:
		s.p1Count.Add(1)
	default:
		s.p2Count.Add(1)
	}
}

// TripGuard 触发全局 CloudGuard 熔断冷却，冻结所有 P1/P2 保号并广播告警事件。
func (s *QoSScheduler) TripGuard(ctx context.Context, reason string, customCooldown time.Duration) {
	cd := customCooldown
	if cd <= 0 {
		cd = s.currentMaxCooldown()
	}
	now := s.now()
	until := now.Add(cd)

	s.guardMu.Lock()
	alreadyTripped := now.Before(s.guardUntil)
	if until.After(s.guardUntil) {
		s.guardUntil = until
	}
	s.guardReason = reason
	s.guardActiveLogged = true
	actualUntil := s.guardUntil
	logger := s.logger
	s.guardMu.Unlock()

	if !alreadyTripped {
		if logger != nil {
			logger.WarnContext(ctx, fmt.Sprintf("115 CloudGuard 风控冷却触发（冷却 %d 秒），已冻结 P1/P2 任务保号", int(cd.Seconds())),
				"storage", s.storageSlug,
				"reason", reason,
				"cooldown_sec", int(cd.Seconds()),
			)
		}
		state := domain.CloudGuardState{
			Tripped:     true,
			Reason:      reason,
			CooldownEnd: &actualUntil,
			FrozenP1P2:  true,
		}
		if s.publisher != nil {
			s.publisher.Publish(ctx, domain.EventCloudGuardTrip, map[string]any{
				"storage_slug": s.storageSlug,
				"state":        state,
			})
		}
		s.sendNotificationAsync(domain.NotificationMessage{
			MType:   "115风控",
			Title:   "115 CloudGuard 风控护盾触发",
			Text:    "存储 [" + s.storageSlug + "] 触发限流冷却（原因：" + reason + "），已自动冻结 P1/P2 后台任务保号，P0 播放优先使用直链缓存。",
		})
	}
	s.emitGuardSnapshot()
	s.scheduleTransferGuardRecovery()
}

// TripGuard911 标记 115 已触发 911 风控验证（app 人工解除类，非限流冷却）：
// 冻结 P1/P2、保持 24h 强制态，直到管理员在 115 App 点击任意文件夹人工解除后调用 ResetGuard。
// 首次触发时发送一条 115风控 卡片告警（节流由状态本身保证：同一轮只发一次）。
func (s *QoSScheduler) TripGuard911(ctx context.Context, detail string) {
	if s == nil {
		return
	}
	now := s.now()
	until := now.Add(24 * time.Hour)
	s.guardMu.Lock()
	first := !s.guardRisk911
	if first {
		s.guardRisk911 = true
		s.guardRisk911At = now
	}
	if until.After(s.guardUntil) {
		s.guardUntil = until
	}
	s.guardReason = "115 触发 911 风控验证"
	s.guardActiveLogged = true
	logger := s.logger
	s.guardMu.Unlock()

	if first {
		if logger != nil {
			logger.WarnContext(ctx, "115 触发 911 风控验证，已冻结 P1/P2 任务保号；请打开 115 App 点击任意文件夹人工解除风控",
				"storage", s.storageSlug, "detail", detail)
		}
		state := s.GuardState()
		if s.publisher != nil {
			s.publisher.Publish(ctx, domain.EventCloudGuardTrip, map[string]any{
				"storage_slug": s.storageSlug,
				"state":        state,
			})
		}
		s.sendNotificationAsync(domain.NotificationMessage{
			MType:   "115风控",
			Title:   "🚨 115 触发 911 风控 · 115",
			Text:    "📌 状态：触发 911 风控验证\n💡 建议：请打开 115 App 点击任意文件夹人工解除风控，或重新扫码登录",
		})
	}
	if first {
		s.emitGuardSnapshot()
	}
	s.scheduleTransferGuardRecovery()
}

// NotifyRisk911Observed 发送「直链双通道失败且 webapi 明确返回 911」的软告警：
// 仅 30 分钟节流发送 115风控 管理员通知，不置风险态、不冻结 P1/P2。
func (s *QoSScheduler) NotifyRisk911Observed(ctx context.Context, detail string) {
	if s == nil {
		return
	}
	now := s.now()
	s.softRiskMu.Lock()
	if !s.softRiskAt.IsZero() && now.Sub(s.softRiskAt) < 30*time.Minute {
		s.softRiskMu.Unlock()
		return
	}
	s.softRiskAt = now
	s.softRiskMu.Unlock()
	if s.logger != nil {
		s.logger.WarnContext(ctx, "115 直链双通道失败且 webapi 返回 911（软告警，不冻结）",
			"storage", s.storageSlug, "detail", detail)
	}
	s.sendNotificationAsync(domain.NotificationMessage{
		MType:     "115风控",
		AdminOnly: true,
		Title:     "⚠️ 115 风控告警 · 115",
		Text:      "📌 状态：解析直链时 proapi 失败，webapi 返回 911（账号异常，请登录手机App验证激活）\n💡 建议：请打开 115 App 点击任意文件夹人工解除风控，或重新扫码登录\n说明：本次为软告警，不冻结后台任务。",
	})
}

// ResetGuard 手动解除全局 CloudGuard 熔断及所有单通道冷却（用于管理台人工恢复或测试）。
func (s *QoSScheduler) ResetGuard() {
	transferWasCooling, _, _ := s.TransferGuardStatus()

	s.guardMu.Lock()
	wasActive := s.guardActiveLogged || time.Now().Before(s.guardUntil)
	logger := s.logger
	s.guardUntil = time.Time{}
	s.guardReason = ""
	s.guardActiveLogged = false
	s.guardRisk911 = false
	s.guardRisk911At = time.Time{}
	s.guardMu.Unlock()

	s.channelCoolMu.Lock()
	if len(s.channelCool) > 0 || len(s.channelState) > 0 {
		wasActive = true
	}
	s.channelCool = make(map[string]time.Time)
	s.channelState = make(map[string]*channelGuardRecord)
	s.channelCoolMu.Unlock()

	s.recoverMu.Lock()
	if s.recoverTimer != nil {
		s.recoverTimer.Stop()
		s.recoverTimer = nil
	}
	s.recoverTarget = time.Time{}
	recoverFn := s.onRecover
	s.recoverMu.Unlock()

	if wasActive && logger != nil {
		logger.Info("115 CloudGuard 全局与分通道风控冷却已手动解除，恢复正常调度",
			"storage", s.storageSlug, "reason", "manual_reset")
	}
	s.emitGuardSnapshot()
	if transferWasCooling {
		s.fireTransferGuardRecovered("manual_reset", recoverFn)
	}
}

// IsGlobalGuardActive 返回当前是否处于全局风控冷却期；冷却期刚自然结束时自动记录一次恢复日志。
func (s *QoSScheduler) IsGlobalGuardActive() bool {
	now := s.now()
	s.guardMu.RLock()
	active := now.Before(s.guardUntil) || s.guardRisk911
	needRecoverLog := !active && s.guardActiveLogged
	s.guardMu.RUnlock()

	if needRecoverLog {
		s.guardMu.Lock()
		stillRecovered := !s.now().Before(s.guardUntil) && !s.guardRisk911 && s.guardActiveLogged
		var logger *slog.Logger
		if stillRecovered {
			s.guardActiveLogged = false
			logger = s.logger
		}
		s.guardMu.Unlock()
		if stillRecovered && logger != nil {
			logger.Info("115 CloudGuard 风控冷却已结束，自动恢复正常调度",
				"storage", s.storageSlug, "reason", "cooldown_expired")
		}
	}
	return active
}

// GuardState 返回标准化 L0 CloudGuardState 快照。
func (s *QoSScheduler) GuardState() domain.CloudGuardState {
	s.guardMu.RLock()
	defer s.guardMu.RUnlock()
	now := s.now()
	if now.Before(s.guardUntil) {
		end := s.guardUntil
		st := domain.CloudGuardState{
			Tripped:     true,
			Reason:      s.guardReason,
			CooldownEnd: &end,
			FrozenP1P2:  true,
		}
		if s.guardRisk911 {
			at := s.guardRisk911At
			st.Risk911 = true
			st.Risk911At = &at
			st.Risk911Hint = "请打开 115 App 点击任意文件夹人工解除风控，或重新扫码登录"
		}
		return st
	}
	if s.guardRisk911 {
		at := s.guardRisk911At
		return domain.CloudGuardState{
			Tripped:     true,
			Reason:      "115 触发 911 风控验证",
			FrozenP1P2:  true,
			Risk911:     true,
			Risk911At:   &at,
			Risk911Hint: "请打开 115 App 点击任意文件夹人工解除风控，或重新扫码登录",
		}
	}
	return domain.CloudGuardState{Tripped: false}
}

// CoolChannel 标记单个通道（如 "openapi" 或 "cookie:<id>"）进入独立冷却，支持另一通道热切。
func (s *QoSScheduler) CoolChannel(channelKey string, d time.Duration) {
	if d <= 0 {
		d = s.currentMaxCooldown()
	}
	now := s.now()
	until := now.Add(d)
	s.channelCoolMu.Lock()
	wasCooling := now.Before(s.channelCool[channelKey])
	s.channelCool[channelKey] = until
	rec := s.channelState[channelKey]
	if rec == nil {
		rec = &channelGuardRecord{}
		s.channelState[channelKey] = rec
	}
	if until.After(rec.until) {
		rec.until = until
	}
	if rec.tier <= 0 {
		rec.tier = 1
	}
	rec.lastTripAt = now
	rec.stableSuccesses = 0
	rec.stableSince = time.Time{}
	s.channelCoolMu.Unlock()
	if !wasCooling {
		s.guardMu.RLock()
		logger := s.logger
		s.guardMu.RUnlock()
		if logger != nil {
			logger.Warn(fmt.Sprintf("115 通道[%s]触发限流，进入 %d 秒独立冷却", channelKey, int(d.Seconds())),
				"storage", s.storageSlug, "channel", channelKey, "cooldown_sec", int(d.Seconds()), "reason", "channel_rate_limited")
		}
	}
	s.emitGuardSnapshot()
	if channelKey == "openapi" {
		s.scheduleTransferGuardRecovery()
	}
}

// RecordChannelRateLimit 记录单通道限流并按阶梯退避计算本次冷却时长（30s -> 5m -> 15m -> 30m -> 60m，按 maxCooldown 封顶）。
// 仅在 2 级及以上冷却时发送防抖通知，避免偶发 30s 自愈触发告警噪音。
func (s *QoSScheduler) RecordChannelRateLimit(ctx context.Context, channelKey, reason string, maxCooldown time.Duration) (tier int, wait time.Duration) {
	if maxCooldown <= 0 {
		maxCooldown = s.currentMaxCooldown()
	}
	maxTier := maxTierForCooldown(maxCooldown)

	now := s.now()
	s.channelCoolMu.Lock()
	rec := s.channelState[channelKey]
	if rec == nil {
		rec = &channelGuardRecord{}
		s.channelState[channelKey] = rec
	}
	// 若当前通道已在冷却窗口内（多并发请求几乎同毫秒收到 429），复用现有档位与截止时间，防止单次突发被并发放大连跳多档
	if now.Before(rec.until) && now.Sub(rec.lastTripAt) < 5*time.Second {
		tier = rec.tier
		wait = rec.until.Sub(now)
		if wait < time.Second {
			wait = time.Second
		}
		s.channelCoolMu.Unlock()
		return tier, wait
	}
	// 仅当冷却自然到期后又持续经历足够长的无故障静默稳定期时，档位才归零重新从 L1 起步
	if isChannelQuietlyReset(rec, now, maxCooldown) {
		rec.tier = 0
	}
	rec.tier++
	if rec.tier > maxTier {
		rec.tier = maxTier
	}
	if rec.tier > len(steppedCooldownLadder) {
		rec.tier = len(steppedCooldownLadder)
	}
	wait = steppedCooldownLadder[rec.tier-1]
	if wait > maxCooldown {
		wait = maxCooldown
	}
	if wait <= 0 {
		wait = time.Second
	}
	rec.until = now.Add(wait)
	rec.lastTripAt = now
	rec.reason = reason
	rec.stableSuccesses = 0
	rec.stableSince = time.Time{}
	s.channelCool[channelKey] = rec.until
	tier = rec.tier
	shouldNotify := tier >= 2 && (rec.lastNotifAt.IsZero() || now.Sub(rec.lastNotifAt) >= 10*time.Minute)
	if shouldNotify {
		rec.lastNotifAt = now
	}
	s.channelCoolMu.Unlock()

	s.guardMu.RLock()
	logger := s.logger
	s.guardMu.RUnlock()
	if logger != nil {
		logger.WarnContext(ctx, fmt.Sprintf("115 通道[%s]触发限流（L%d 阶梯冷却 %d 秒）：%s", channelKey, tier, int(wait.Seconds()), reason),
			"storage", s.storageSlug,
			"channel", channelKey,
			"tier", tier,
			"cooldown_sec", int(wait.Seconds()),
			"reason", reason,
		)
	}
	if shouldNotify {
		s.sendNotificationAsync(domain.NotificationMessage{
			MType:   "115风控",
			Title:   fmt.Sprintf("115 通道[%s]阶梯冷却 L%d", channelKey, tier),
			Text: fmt.Sprintf("通道：%s\n档位：L%d（冷却 %d 分钟）\n原因：%s\n说明：其他健康通道与 P0 播放缓存不受影响，恢复后自动降档。",
				channelKey, tier, int(math.Ceil(wait.Minutes())), reason),
		})
	}
	s.emitGuardSnapshot()
	if channelKey == "openapi" {
		s.scheduleTransferGuardRecovery()
	}
	return tier, wait
}

// RecordChannelSuccess 记录通道成功请求，仅在冷却到期且满足稳定成功窗口（或静默衰减期）后逐步降档直至归零。
// 活跃冷却期内的在途并发收尾成功会被忽略，避免误清冷却或过早归零档位。
func (s *QoSScheduler) RecordChannelSuccess(channelKey string) {
	if s == nil || channelKey == "" {
		return
	}
	now := s.now()
	maxCD := s.currentMaxCooldown()
	changed := false
	newTier := 0

	s.channelCoolMu.Lock()
	rec, ok := s.channelState[channelKey]
	if ok && rec != nil {
		// 仍处于活跃冷却期内：严禁因并发在途收尾请求误清冷却或累积稳定成功
		if now.Before(rec.until) {
			s.channelCoolMu.Unlock()
			return
		}
		if coolUntil, has := s.channelCool[channelKey]; has && !now.Before(coolUntil) {
			delete(s.channelCool, channelKey)
		}
		if rec.tier > 0 {
			if isChannelQuietlyReset(rec, now, maxCD) {
				rec.tier = 0
				rec.until = time.Time{}
				rec.reason = ""
				rec.stableSuccesses = 0
				rec.stableSince = time.Time{}
				newTier = 0
				changed = true
			} else {
				if rec.stableSince.IsZero() || (!rec.until.IsZero() && rec.stableSince.Before(rec.until)) {
					rec.stableSince = now
					rec.stableSuccesses = 1
				} else {
					rec.stableSuccesses++
				}
				if rec.stableSuccesses >= channelStableSuccessMinCount && now.Sub(rec.stableSince) >= channelStableSuccessMinWindow {
					rec.tier--
					rec.stableSuccesses = 0
					rec.stableSince = time.Time{}
					if rec.tier <= 0 {
						rec.tier = 0
						rec.until = time.Time{}
						rec.reason = ""
					}
					newTier = rec.tier
					changed = true
				}
			}
		} else if !rec.until.IsZero() {
			rec.until = time.Time{}
			rec.reason = ""
			rec.stableSuccesses = 0
			rec.stableSince = time.Time{}
		}
	} else if coolUntil, has := s.channelCool[channelKey]; has && !now.Before(coolUntil) {
		delete(s.channelCool, channelKey)
		changed = true
	}
	s.channelCoolMu.Unlock()

	if changed {
		s.guardMu.RLock()
		logger := s.logger
		s.guardMu.RUnlock()
		if logger != nil {
			if newTier == 0 {
				logger.Info(fmt.Sprintf("115 通道[%s]请求持续稳定，阶梯冷却档位已归零", channelKey),
					"storage", s.storageSlug, "channel", channelKey, "tier", 0, "reason", "channel_recovered")
			} else {
				logger.Info(fmt.Sprintf("115 通道[%s]请求持续稳定，阶梯冷却档位已降至 L%d", channelKey, newTier),
					"storage", s.storageSlug, "channel", channelKey, "tier", newTier, "reason", "channel_tier_degraded")
			}
		}
		s.emitGuardSnapshot()
	}
}

// ResetChannelGuard 显式清空单个通道的冷却状态与阶梯档位（供换绑/清除凭据时使用）。
func (s *QoSScheduler) ResetChannelGuard(channelKey string) {
	if s == nil || channelKey == "" {
		return
	}
	changed := false
	s.channelCoolMu.Lock()
	if _, ok := s.channelState[channelKey]; ok {
		delete(s.channelState, channelKey)
		changed = true
	}
	if _, has := s.channelCool[channelKey]; has {
		delete(s.channelCool, channelKey)
		changed = true
	}
	s.channelCoolMu.Unlock()
	if changed {
		s.emitGuardSnapshot()
	}
}

// ChannelGuardInfo 返回指定通道的实时冷却状态、剩余时长、阶梯档位、截止时间与原因。
func (s *QoSScheduler) ChannelGuardInfo(channelKey string) (cooling bool, remaining time.Duration, tier int, until time.Time, reason string) {
	now := s.now()
	maxCD := s.currentMaxCooldown()
	s.channelCoolMu.RLock()
	rec := s.channelState[channelKey]
	rawUntil := s.channelCool[channelKey]
	if rec != nil {
		if rec.until.After(rawUntil) {
			rawUntil = rec.until
		}
		if now.Before(rawUntil) || !isChannelQuietlyReset(rec, now, maxCD) {
			tier = rec.tier
			reason = rec.reason
		}
	}
	s.channelCoolMu.RUnlock()
	if now.Before(rawUntil) {
		return true, rawUntil.Sub(now), tier, rawUntil, reason
	}
	return false, 0, tier, time.Time{}, reason
}

// AllChannelGuardStatus 返回全部已记录通道的冷却状态快照（供管理台接口展示）。
func (s *QoSScheduler) AllChannelGuardStatus() map[string]ChannelGuardStatus {
	now := s.now()
	maxCD := s.currentMaxCooldown()
	out := make(map[string]ChannelGuardStatus)
	s.channelCoolMu.RLock()
	for ch, rec := range s.channelState {
		if rec == nil {
			continue
		}
		effTier := rec.tier
		effReason := rec.reason
		if !now.Before(rec.until) && isChannelQuietlyReset(rec, now, maxCD) {
			effTier = 0
			effReason = ""
		}
		st := ChannelGuardStatus{
			Channel: ch,
			Tier:    effTier,
			Reason:  effReason,
		}
		if now.Before(rec.until) {
			u := rec.until
			st.Cooling = true
			st.CooldownEnd = &u
		}
		out[ch] = st
	}
	for ch, until := range s.channelCool {
		if _, exists := out[ch]; !exists && now.Before(until) {
			u := until
			out[ch] = ChannelGuardStatus{
				Channel:     ch,
				Cooling:     true,
				Tier:        1,
				CooldownEnd: &u,
			}
		}
	}
	s.channelCoolMu.RUnlock()
	return out
}

// IsChannelCooling 返回指定通道是否处于独立冷却期。
func (s *QoSScheduler) IsChannelCooling(channelKey string) bool {
	s.channelCoolMu.RLock()
	until := s.channelCool[channelKey]
	s.channelCoolMu.RUnlock()
	return s.now().Before(until)
}

// Stats 返回调度器执行统计。
type QoSStats struct {
	P0Executed int64 `json:"p0_executed"`
	P1Executed int64 `json:"p1_executed"`
	P2Executed int64 `json:"p2_executed"`
	FrozenHits int64 `json:"frozen_hits"`
}

func (s *QoSScheduler) Stats() QoSStats {
	return QoSStats{
		P0Executed: s.p0Count.Load(),
		P1Executed: s.p1Count.Load(),
		P2Executed: s.p2Count.Load(),
		FrozenHits: s.frozen.Load(),
	}
}
