package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	DefaultCircuitThreshold        = 3
	DefaultCircuitCooldown         = 30 * time.Minute
	DefaultSiteCircuitBaseCooldown = 10 * time.Minute
	MaxCircuitCooldown             = 60 * time.Minute
	DefaultFailureDebounce         = 3 * time.Second
	DefaultHalfOpenProbeTimeout    = 120 * time.Second
	DefaultRateLimitCooldown       = 60 * time.Second
	MaxRateLimitCooldown           = 30 * time.Minute
	circuitTripDecayWindow         = 2 * time.Hour
)

// SentinelStatus 对外展示的站点熔断实时状态快照。
type SentinelStatus struct {
	Domain           string     `json:"domain"`
	ConsecutiveFails int        `json:"consecutive_fails"`
	CircuitOpen      bool       `json:"circuit_open"`
	CircuitKind      string     `json:"circuit_kind,omitempty"` // rate_limit | auth | network | half_open
	HalfOpen         bool       `json:"half_open,omitempty"`
	TripCount        int        `json:"trip_count,omitempty"`
	CircuitUntil     *time.Time `json:"circuit_until,omitempty"`
	RateLimitedUntil *time.Time `json:"rate_limited_until,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	AuthFailed       bool       `json:"auth_failed,omitempty"`
}

type recentTripRecord struct {
	count         int
	lastTrippedAt time.Time
}

type siteHealthState struct {
	consecutiveFails  int
	lastFailAt        time.Time
	lastRawFailAt     time.Time
	tripCount         int
	circuitUntil      *time.Time
	rateLimitedUntil  *time.Time
	rateLimitHits     int
	lastRateLimitAt   time.Time
	lastError         string
	authFailed        bool
	alerted           bool
	halfOpenInFlight  bool
	halfOpenStartedAt *time.Time
	halfOpenPending   bool
}

// isFailCountDecayedLocked 判断未处于熔断/半开状态的非鉴权失败计数是否已超过滑窗冷却期而应衰减清零。
func (s *SiteHealthSentinel) isFailCountDecayedLocked(st *siteHealthState, now time.Time) bool {
	if st == nil || st.authFailed || st.consecutiveFails <= 0 || st.lastFailAt.IsZero() {
		return false
	}
	if st.circuitUntil != nil || st.halfOpenInFlight || st.halfOpenPending {
		return false
	}
	return now.Sub(st.lastFailAt) > s.cooldown
}

// SiteHealthSentinel 维护线程安全的站点连续失败熔断、半开单试探防惊群及鉴权失效即时止损。
type SiteHealthSentinel struct {
	mu              sync.Mutex
	enabled         bool
	threshold       int
	cooldown        time.Duration
	failDebounce    time.Duration
	halfOpenTimeout time.Duration
	nowFunc         func() time.Time
	events          domain.EventPublisher
	logger          *slog.Logger
	persistHook     func(domain string, ok bool, errMsg string)
	resetHook       func(domain string)
	states          map[string]*siteHealthState
	recentTrips     map[string]recentTripRecord

	// 单站滑动窗口限流记录: domain -> 请求时间戳列表
	rateMu   sync.Mutex
	rateLogs map[string][]time.Time
}

// NewSiteHealthSentinel 创建站点健康哨兵实例。
func NewSiteHealthSentinel(events domain.EventPublisher) *SiteHealthSentinel {
	return &SiteHealthSentinel{
		enabled:         true,
		threshold:       DefaultCircuitThreshold,
		cooldown:        DefaultCircuitCooldown,
		halfOpenTimeout: DefaultHalfOpenProbeTimeout,
		nowFunc:         time.Now,
		events:          events,
		states:          make(map[string]*siteHealthState),
		recentTrips:     make(map[string]recentTripRecord),
		rateLogs:        make(map[string][]time.Time),
	}
}

// SetFailureDebounce 配置同站并发非鉴权网络失败防抖合并窗（如 3s 内并发失败合并计 1 次，防止单次瞬断被并发搜索秒熔断）。
func (s *SiteHealthSentinel) SetFailureDebounce(d time.Duration) {
	if s == nil {
		return
	}
	if d < 0 {
		d = 0
	}
	s.mu.Lock()
	s.failDebounce = d
	s.mu.Unlock()
}

// Configure 热更新熔断开关、失败阈值与冷却时长；切换启停状态或禁用时重置历史失败计数与告警标记。
func (s *SiteHealthSentinel) Configure(enabled bool, threshold int, cooldown time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled != enabled || !enabled {
		s.states = make(map[string]*siteHealthState)
		s.recentTrips = make(map[string]recentTripRecord)
	}
	s.enabled = enabled
	if threshold >= 1 {
		s.threshold = threshold
	}
	if cooldown >= time.Minute {
		s.cooldown = cooldown
	}
}

// SetLogger 注入站点健康哨兵日志记录器（由 L4 装配 ScopeSearch）。
func (s *SiteHealthSentinel) SetLogger(l *slog.Logger) {
	if s != nil {
		s.mu.Lock()
		s.logger = l
		s.mu.Unlock()
	}
}

// SetPersistHook 注册可选的统计持久化回调，在 RecordSuccess / RecordFailure 时将结果同步写入 sitestatistic。
func (s *SiteHealthSentinel) SetPersistHook(fn func(domain string, ok bool, errMsg string)) {
	if s != nil {
		s.mu.Lock()
		s.persistHook = fn
		s.mu.Unlock()
	}
}

// SetResetHook 注册可选的重置回调，在 ClearState / ResetAll 时同步丢弃尚未刷盘的旧站点统计增量。
func (s *SiteHealthSentinel) SetResetHook(fn func(domain string)) {
	if s != nil {
		s.mu.Lock()
		s.resetHook = fn
		s.mu.Unlock()
	}
}

// ClearState 仅清除内存中的异常与熔断状态（不触发统计持久化回调，供已自行写入统计的调用方使用）。
func (s *SiteHealthSentinel) ClearState(domainRaw string) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return
	}
	s.mu.Lock()
	prev := s.states[norm]
	hadTripped := prev != nil && (prev.circuitUntil != nil || prev.alerted)
	logger := s.logger
	resetHook := s.resetHook
	delete(s.states, norm)
	delete(s.recentTrips, norm)
	s.mu.Unlock()
	if resetHook != nil {
		resetHook(norm)
	}
	if hadTripped && logger != nil {
		logger.Info(fmt.Sprintf("站点[%s]恢复健康，已解除熔断", norm), "site", norm, "reason", "recovered")
	}
}

// RecordSuccess 清除站点常规异常与熔断状态，并同步持久化成功状态。
// 若该站点仍处于未过期的 HTTP 429 限流冷却（rateLimitedUntil），绝不抹除限流冷却窗口与限流计数，
// 避免穿插的 RSS 200 响应吞掉刚吃到的 429 退避保护。
func (s *SiteHealthSentinel) RecordSuccess(domainRaw string) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return
	}
	now := s.nowFunc()
	s.mu.Lock()
	prev := s.states[norm]
	hadTripped := prev != nil && (prev.circuitUntil != nil || prev.alerted)
	prevAlerted := prev != nil && prev.alerted
	prevAuthFailed := prev != nil && prev.authFailed
	prevReason := ""
	prevFails := 0
	if prev != nil {
		prevReason = prev.lastError
		prevFails = prev.consecutiveFails
	}
	logger := s.logger
	hook := s.persistHook
	events := s.events
	if prev != nil && prev.rateLimitedUntil != nil && now.Before(*prev.rateLimitedUntil) {
		// 保留未过期的 429 限流冷却与失败基线，仅清除鉴权/半开标记
		prev.authFailed = false
		prev.halfOpenInFlight = false
		prev.halfOpenStartedAt = nil
		prev.halfOpenPending = false
		hadTripped = false
		prevAlerted = false
	} else {
		delete(s.states, norm)
	}
	s.mu.Unlock()
	if hadTripped && logger != nil {
		logger.Info(fmt.Sprintf("站点[%s]恢复健康，已解除熔断", norm), "site", norm, "reason", "recovered")
	}
	if prevAlerted && events != nil {
		events.Publish(context.Background(), domain.EventSiteHealthRecovered, map[string]any{
			"domain":            norm,
			"prev_auth_failed":  prevAuthFailed,
			"prev_reason":       prevReason,
			"consecutive_fails": prevFails,
			"recovered_at":      time.Now().UTC().Format(time.RFC3339),
		})
	}
	if hook != nil {
		hook(norm, true, "")
	}
}

// RecordRateLimit 记录站点 HTTP 429 限流并立即开启跨链路冷却窗口（尊重服务端 Retry-After，且设最小下限与连续 429 阶梯退避）。
func (s *SiteHealthSentinel) RecordRateLimit(ctx context.Context, domainRaw string, retryAfter time.Duration, reason string) time.Duration {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return 0
	}
	now := s.nowFunc()
	if reason == "" {
		reason = "站点返回 HTTP 429 限流"
	}

	s.mu.Lock()
	if !s.enabled {
		s.mu.Unlock()
		return 0
	}
	st := s.states[norm]
	if st == nil {
		st = &siteHealthState{}
		s.states[norm] = st
	}
	// 15 分钟窗口内连续 429 按 60s -> 2m -> 5m -> 10m -> 15m 阶梯升级，始终不低于服务端 Retry-After；
	// 429 限流独立走 rateLimitedUntil 退避，不累加常规故障 consecutiveFails，避免被误升级为 30 分钟连接故障熔断。
	if !st.lastRateLimitAt.IsZero() && now.Sub(st.lastRateLimitAt) > 15*time.Minute {
		st.rateLimitHits = 0
	}
	st.rateLimitHits++
	st.lastRateLimitAt = now
	backoff := DefaultRateLimitCooldown
	switch {
	case st.rateLimitHits >= 5:
		backoff = 15 * time.Minute
	case st.rateLimitHits == 4:
		backoff = 10 * time.Minute
	case st.rateLimitHits == 3:
		backoff = 5 * time.Minute
	case st.rateLimitHits == 2:
		backoff = 2 * time.Minute
	}
	if retryAfter > backoff {
		backoff = retryAfter
	}
	if backoff > MaxRateLimitCooldown {
		backoff = MaxRateLimitCooldown
	}
	until := now.Add(backoff)
	if st.rateLimitedUntil == nil || until.After(*st.rateLimitedUntil) {
		st.rateLimitedUntil = &until
	}
	st.halfOpenInFlight = false
	st.halfOpenStartedAt = nil
	st.halfOpenPending = false
	st.lastError = reason
	logger := s.logger
	hook := s.persistHook
	hits := st.rateLimitHits
	effUntil := *st.rateLimitedUntil
	s.mu.Unlock()

	if hook != nil {
		hook(norm, false, reason)
	}
	if logger != nil {
		logger.WarnContext(ctx, fmt.Sprintf("站点[%s]触发 HTTP 429 限流冷却（退避 %s，连续第 %d 次）", norm, backoff.Round(time.Second), hits),
			"site", norm,
			"reason", reason,
			"retry_after_sec", int(retryAfter.Seconds()),
			"backoff_sec", int(backoff.Seconds()),
			"rate_limit_hits", hits,
			"until", effUntil.Format(time.RFC3339),
		)
	}
	return backoff
}

// RateLimitedUntil 返回站点当前是否处于 HTTP 429 限流冷却及截止时间。
func (s *SiteHealthSentinel) RateLimitedUntil(domainRaw string) (bool, *time.Time) {
	if s == nil {
		return false, nil
	}
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false, nil
	}
	now := s.nowFunc()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.enabled {
		return false, nil
	}
	st := s.states[norm]
	if st == nil || st.rateLimitedUntil == nil {
		return false, nil
	}
	if now.Before(*st.rateLimitedUntil) {
		cp := *st.rateLimitedUntil
		return true, &cp
	}
	return false, nil
}

// RecordFailure 记录站点失败；若 authFailed=true 则立即熔断止损（严防过期 Cookie 狂撞风控封号）。
// 返回值表示本轮连续故障是否需要触发首次告警。
func (s *SiteHealthSentinel) RecordFailure(ctx context.Context, domainRaw, reason string, authFailed bool) bool {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false
	}
	now := s.nowFunc()

	s.mu.Lock()
	if !s.enabled {
		s.mu.Unlock()
		return false
	}
	st := s.states[norm]
	if st == nil {
		st = &siteHealthState{}
		s.states[norm] = st
	}
	// 非鉴权失败滑窗衰减：若距离上次失败已超过冷却窗口且当前未处于熔断/半开试探期，
	// 先清零陈旧计数再从 1 重新计数，避免相隔数小时的偶发故障无限累积触发误熔断。
	if !authFailed && s.isFailCountDecayedLocked(st, now) {
		st.consecutiveFails = 0
		st.alerted = false
		st.authFailed = false
	}

	// 同站并发非鉴权失败防抖合并：生产启用 failDebounce 时，短窗内并发超时/闪断仅记 1 次有效失败（半开试探失败不防抖）
	if !authFailed && s.failDebounce > 0 && !st.halfOpenInFlight && st.circuitUntil == nil &&
		!st.lastRawFailAt.IsZero() && now.Sub(st.lastRawFailAt) < s.failDebounce {
		if reason != "" {
			st.lastError = reason
		}
		st.lastRawFailAt = now
		hook := s.persistHook
		s.mu.Unlock()
		if hook != nil {
			hook(norm, false, reason)
		}
		return false
	}

	st.halfOpenInFlight = false
	st.halfOpenStartedAt = nil
	st.halfOpenPending = false
	st.consecutiveFails++
	st.lastFailAt = now
	st.lastRawFailAt = now
	if reason != "" {
		st.lastError = reason
	}
	if authFailed {
		st.authFailed = true
	}

	effCooldown := s.cooldown
	tripCount := 0
	if authFailed || st.consecutiveFails >= s.threshold {
		if authFailed {
			if effCooldown < DefaultCircuitCooldown {
				effCooldown = DefaultCircuitCooldown
			}
			tripCount = 1
		} else {
			prevTrip := s.recentTrips[norm]
			if !prevTrip.lastTrippedAt.IsZero() && now.Sub(prevTrip.lastTrippedAt) <= circuitTripDecayWindow {
				tripCount = prevTrip.count + 1
			} else {
				tripCount = 1
			}
			s.recentTrips[norm] = recentTripRecord{count: tripCount, lastTrippedAt: now}
			effCooldown = computeBackoffCooldown(s.cooldown, tripCount)
		}
		st.tripCount = tripCount
		until := now.Add(effCooldown)
		st.circuitUntil = &until
	}

	shouldAlert := authFailed || st.consecutiveFails >= s.threshold
	alertDue := shouldAlert && !st.alerted
	if alertDue {
		st.alerted = true
	}
	untilCopy := st.circuitUntil
	fails := st.consecutiveFails
	cooldownMin := int(effCooldown.Minutes())
	if cooldownMin < 1 {
		cooldownMin = 1
	}
	logger := s.logger
	hook := s.persistHook
	s.mu.Unlock()

	if hook != nil {
		hook(norm, false, reason)
	}

	if alertDue && logger != nil {
		logger.WarnContext(ctx, fmt.Sprintf("站点[%s]触发健康熔断（第 %d 阶冷却 %d 分钟）", norm, max(1, tripCount), cooldownMin),
			"site", norm,
			"reason", reason,
			"auth_failed", authFailed,
			"fails", fails,
			"trip_count", tripCount,
			"cooldown_min", cooldownMin,
		)
	}
	if alertDue && s.events != nil {
		s.events.Publish(ctx, domain.EventSiteHealthTripped, map[string]any{
			"domain":            norm,
			"reason":            reason,
			"auth_failed":       authFailed,
			"consecutive_fails": fails,
			"trip_count":        tripCount,
			"circuit_until":     untilCopy,
			"cooldown_minutes":  cooldownMin,
		})
	}
	return alertDue
}

func computeBackoffCooldown(base time.Duration, tripCount int) time.Duration {
	if base < time.Minute {
		base = DefaultSiteCircuitBaseCooldown
	}
	maxCap := MaxCircuitCooldown
	if base > maxCap {
		maxCap = base
	}
	if tripCount <= 1 {
		return base
	}
	mult := 1 << min(tripCount-1, 3) // 2x, 4x, 8x
	d := base * time.Duration(mult)
	if d > maxCap {
		return maxCap
	}
	return d
}

// ReleaseHalfOpen 半开试探未真正发出请求（例如命中站点流控）时释放占位并保留护栏防惊群。
func (s *SiteHealthSentinel) ReleaseHalfOpen(domainRaw string) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.states[norm]; st != nil && st.halfOpenInFlight {
		st.halfOpenInFlight = false
		st.halfOpenStartedAt = nil
		st.halfOpenPending = true
	}
}

// IsCircuitOpen 判断站点是否处于熔断期；冷却到期后仅放行单个半开试探令牌。
func (s *SiteHealthSentinel) IsCircuitOpen(domainRaw string, consumeHalfOpen bool) (bool, *time.Time) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false, nil
	}
	now := s.nowFunc()

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.enabled {
		return false, nil
	}
	st := s.states[norm]
	if st == nil {
		return false, nil
	}
	// 优先执行跨链路 HTTP 429 限流冷却：无论是否消耗半开名额，限流冷却期内一律拦截
	if st.rateLimitedUntil != nil && now.Before(*st.rateLimitedUntil) {
		cp := *st.rateLimitedUntil
		return true, &cp
	}
	if st.circuitUntil != nil {
		if now.Before(*st.circuitUntil) {
			cp := *st.circuitUntil
			return true, &cp
		}
		// 冷却刚到期：仅 consumeHalfOpen=true 的唯一试探者可申领令牌，非消费检查一律保守拦住防并发穿孔
		if !consumeHalfOpen {
			until := now.Add(s.halfOpenTimeout)
			return true, &until
		}
		st.circuitUntil = nil
		if s.threshold > 1 {
			st.consecutiveFails = s.threshold - 1
		} else {
			st.consecutiveFails = 0
		}
		st.halfOpenInFlight = true
		started := now
		st.halfOpenStartedAt = &started
		st.halfOpenPending = false
		return false, nil
	}
	if st.halfOpenInFlight {
		if st.halfOpenStartedAt != nil && now.Sub(*st.halfOpenStartedAt) < s.halfOpenTimeout {
			until := st.halfOpenStartedAt.Add(s.halfOpenTimeout)
			return true, &until
		}
		if !consumeHalfOpen {
			until := now.Add(s.halfOpenTimeout)
			return true, &until
		}
		started := now
		st.halfOpenStartedAt = &started
		return false, nil
	}
	if st.halfOpenPending {
		if !consumeHalfOpen {
			until := now.Add(s.halfOpenTimeout)
			return true, &until
		}
		st.halfOpenPending = false
		st.halfOpenInFlight = true
		started := now
		st.halfOpenStartedAt = &started
		return false, nil
	}
	return false, nil
}

// buildSentinelStatusLocked 在持锁状态下构造对外状态快照。
func (s *SiteHealthSentinel) buildSentinelStatusLocked(norm string, st *siteHealthState, now time.Time) SentinelStatus {
	rateOpen := s.enabled && st.rateLimitedUntil != nil && now.Before(*st.rateLimitedUntil)
	circuitOpen := s.enabled && st.circuitUntil != nil && now.Before(*st.circuitUntil)
	halfOpen := s.enabled && !circuitOpen && !rateOpen && (st.halfOpenInFlight || st.halfOpenPending)
	open := rateOpen || circuitOpen

	kind := ""
	switch {
	case st.authFailed && open:
		kind = "auth"
	case rateOpen && !circuitOpen:
		kind = "rate_limit"
	case circuitOpen:
		kind = "network"
	case halfOpen:
		kind = "half_open"
	}

	out := SentinelStatus{
		Domain:           norm,
		ConsecutiveFails: st.consecutiveFails,
		CircuitOpen:      open,
		CircuitKind:      kind,
		HalfOpen:         halfOpen,
		TripCount:        st.tripCount,
		LastError:        st.lastError,
		AuthFailed:       st.authFailed,
	}
	if circuitOpen {
		cp := *st.circuitUntil
		out.CircuitUntil = &cp
	}
	if rateOpen {
		cp := *st.rateLimitedUntil
		out.RateLimitedUntil = &cp
		if out.CircuitUntil == nil || cp.After(*out.CircuitUntil) {
			cp2 := cp
			out.CircuitUntil = &cp2
		}
	}
	return out
}

// GetStatus 获取单个站点的熔断快照。
func (s *SiteHealthSentinel) GetStatus(domainRaw string) SentinelStatus {
	norm := NormalizeDomain(domainRaw)
	now := s.nowFunc()

	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.states[norm]
	if st == nil || s.isFailCountDecayedLocked(st, now) {
		return SentinelStatus{Domain: norm}
	}
	return s.buildSentinelStatusLocked(norm, st, now)
}

// Snapshot 返回当前所有存在失败或熔断记录的站点状态快照（按规范化域名索引）。
func (s *SiteHealthSentinel) Snapshot() map[string]SentinelStatus {
	if s == nil {
		return nil
	}
	now := s.nowFunc()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]SentinelStatus, len(s.states))
	for norm, st := range s.states {
		if st == nil || s.isFailCountDecayedLocked(st, now) {
			continue
		}
		out[norm] = s.buildSentinelStatusLocked(norm, st, now)
	}
	return out
}

// ResetAll 清空全部站点的熔断状态，返回清理数量。
func (s *SiteHealthSentinel) ResetAll() int {
	s.mu.Lock()
	n := len(s.states)
	resetHook := s.resetHook
	s.states = make(map[string]*siteHealthState)
	s.recentTrips = make(map[string]recentTripRecord)
	s.mu.Unlock()
	if resetHook != nil {
		resetHook("")
	}
	return n
}

// CheckRateLimit 检查站点滑动窗口流控（limitInterval 秒内最多 limitCount 次，每次至少间隔 limitSeconds 秒）。
// 返回 limited=true 表示应限流跳过。
func (s *SiteHealthSentinel) CheckRateLimit(domainRaw string, limitInterval, limitCount, limitSeconds int) (bool, string) {
	return s.WaitRateLimit(context.Background(), domainRaw, limitInterval, limitCount, limitSeconds, 0)
}

func (s *SiteHealthSentinel) currentTime() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

// WaitRateLimit 检查站点滑动窗口流控并在短窗口内平滑等待退避：
// - 若立即可放行：记录本次时间戳并返回 limited=false；
// - 若距下次放行时间 <= maxWait 且不超出 ctx 截止时间：在锁外按 ctx 可取消地等待后再重判；
// - 若需等待时间超过 maxWait、ctx 被取消、或逻辑时钟停滞/回拨导致冷却未解除：返回 limited=true 及原因，避免提前放行或长阻塞。
func (s *SiteHealthSentinel) WaitRateLimit(
	ctx context.Context,
	domainRaw string,
	limitInterval, limitCount, limitSeconds int,
	maxWait time.Duration,
) (bool, string) {
	limited, reason, _ := s.WaitRateLimitWithRetryAfter(ctx, domainRaw, limitInterval, limitCount, limitSeconds, maxWait)
	return limited, reason
}

// WaitRateLimitWithRetryAfter 与 WaitRateLimit 行为一致，并在被限流拒绝时额外返回建议重试等待时长
// （基于 HTTP 429 冷却剩余时间或滑动窗口下次放行时间；若因外部 ctx 提前取消则返回 0）。
func (s *SiteHealthSentinel) WaitRateLimitWithRetryAfter(
	ctx context.Context,
	domainRaw string,
	limitInterval, limitCount, limitSeconds int,
	maxWait time.Duration,
) (bool, string, time.Duration) {
	hasWindow := limitInterval > 0 && limitCount > 0
	hasInterval := limitSeconds > 0
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false, "", 0
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// 统一以真实单调墙钟起点核算本次等待总预算，与 ctx.Deadline()/time.NewTimer 保持同一物理时间轴；
	// 哨兵逻辑状态（429 冷却截止与滑动窗口日志）统一基于 s.currentTime()（nowFunc）计算相对剩余时长。
	waitStart := time.Now()

	// 先检查跨链路 HTTP 429 限流冷却，确保即使站点未配置 Limit* 参数也受 429 退避保护；
	// 等待结束后必须复查冷却状态，防止冻结时钟或期间并发 429 续期导致提前放行。
	for {
		if ctx.Err() != nil {
			return true, "context_cancelled", 0
		}
		rlActive, rlUntil := s.RateLimitedUntil(norm)
		if !rlActive || rlUntil == nil {
			break
		}
		now := s.currentTime()
		rem := rlUntil.Sub(now)
		if rem <= 0 {
			break
		}
		if maxWait <= 0 {
			return true, "站点处于 HTTP 429 限流冷却中", rem
		}
		budgetLeft := maxWait - time.Since(waitStart)
		if budgetLeft <= 0 || rem > budgetLeft {
			return true, "站点处于 HTTP 429 限流冷却中", rem
		}
		if dl, hasDL := ctx.Deadline(); hasDL && !time.Now().Add(rem).Before(dl) {
			return true, "站点处于 HTTP 429 限流冷却中", rem
		}
		timer := time.NewTimer(rem)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return true, "context_cancelled", 0
		}
		// 若睡眠后逻辑时钟未前进（冻结/回拨时钟）且 429 冷却仍处于激活态，立即 Fail-Closed 拒绝而非提前放行或空转耗尽预算
		if !s.currentTime().After(now) {
			if stillActive, stillUntil := s.RateLimitedUntil(norm); stillActive {
				if stillUntil != nil {
					if stillRem := stillUntil.Sub(s.currentTime()); stillRem > 0 {
						rem = stillRem
					}
				}
				return true, "站点处于 HTTP 429 限流冷却中", rem
			}
			break
		}
	}
	if !hasWindow && !hasInterval {
		return false, "", 0
	}

	for {
		if ctx.Err() != nil {
			return true, "context_cancelled", 0
		}

		s.rateMu.Lock()
		now := s.currentTime()
		logs := s.rateLogs[norm]
		if hasWindow {
			cutoff := now.Add(-time.Duration(limitInterval) * time.Second)
			kept := logs[:0]
			for _, ts := range logs {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			logs = kept
		} else if hasInterval && len(logs) > 1 {
			// 仅配置最小间隔时原地保留最近一条，避免切片容量收缩触发反复堆分配
			logs[0] = logs[len(logs)-1]
			logs = logs[:1]
		}

		var wait time.Duration
		limReason := ""
		if hasInterval && len(logs) > 0 {
			nextAllowed := logs[len(logs)-1].Add(time.Duration(limitSeconds) * time.Second)
			if nextAllowed.After(now) {
				wait = nextAllowed.Sub(now)
				limReason = "触发站点最小请求间隔流控"
			}
		}
		if hasWindow && len(logs) >= limitCount {
			oldestActive := logs[len(logs)-limitCount]
			nextAllowed := oldestActive.Add(time.Duration(limitInterval) * time.Second)
			if nextAllowed.After(now) {
				if w := nextAllowed.Sub(now); w > wait {
					wait = w
					limReason = "触发站点时间窗口次数流控"
				}
			}
		}

		if wait <= 0 {
			if ctx.Err() != nil {
				s.rateLogs[norm] = logs
				s.rateMu.Unlock()
				return true, "context_cancelled", 0
			}
			if !hasWindow && hasInterval {
				s.rateLogs[norm] = append(logs[:0], now)
			} else {
				s.rateLogs[norm] = append(logs, now)
			}
			s.rateMu.Unlock()
			return false, "", 0
		}

		s.rateLogs[norm] = logs
		s.rateMu.Unlock()

		if maxWait <= 0 {
			return true, limReason, wait
		}
		remaining := maxWait - time.Since(waitStart)
		if remaining <= 0 || wait > remaining {
			return true, limReason, wait
		}
		// ctx.Deadline() 始终基于真实墙钟，统一用真实墙钟叠加相对等待时长 wait 比较，避免偏移 nowFunc 误判超时
		if dl, hasDL := ctx.Deadline(); hasDL && !time.Now().Add(wait).Before(dl) {
			return true, limReason, wait
		}

		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return true, "context_cancelled", 0
		}
		// 逻辑时钟停滞/回拨保护：睡眠结束后逻辑时间未推进则直接限流返回，杜绝死循环
		if !s.currentTime().After(now) {
			return true, limReason, wait
		}
	}
}

// HTTPStatusError 表示远端站点返回非预期 HTTP 状态码，供健康哨兵精确区分 401/403 鉴权失效、429 限流（含 Retry-After）与 5xx/404 故障。
type HTTPStatusError struct {
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// AuthFailed 仅 HTTP 401/403 视为鉴权失效；5xx/404/429 等均不属于鉴权失败。
func (e *HTTPStatusError) AuthFailed() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
}

// ParseRetryAfterHeader 解析 HTTP Retry-After 响应头（支持整数秒与 HTTP-Date），并钳制在 [0, MaxRateLimitCooldown]。
func ParseRetryAfterHeader(raw string, now time.Time) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > MaxRateLimitCooldown {
			return MaxRateLimitCooldown
		}
		return d
	}
	if ts, err := http.ParseTime(s); err == nil {
		d := ts.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > MaxRateLimitCooldown {
			return MaxRateLimitCooldown
		}
		return d
	}
	return 0
}

// IsRateLimitError 判断错误是否属于 HTTP 429 站点限流，并返回提取出的 Retry-After 建议等待时长。
func IsRateLimitError(err error) (bool, time.Duration) {
	if err == nil {
		return false, 0
	}
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests {
		return true, httpErr.RetryAfter
	}
	low := strings.ToLower(stripURLsFromErrorText(err.Error()))
	if strings.Contains(low, "http 429") ||
		strings.Contains(low, "status 429") ||
		strings.Contains(low, "too many requests") ||
		strings.Contains(low, "rate_limited") ||
		strings.Contains(low, "429 限流") {
		return true, 0
	}
	return false, 0
}

// IsAuthFailedError 精确判定错误是否属于明确的站点鉴权失效（HTTP 401/403、登录页跳转或明确未登录业务错误）。
// 先检查结构化错误并剥离 *url.Error，严禁对包含完整 URL 的错误文本做裸 "401"/"403" 子串匹配，防止 ?cat401=1 等参数在超时/EOF 时误判。
func IsAuthFailedError(err error) bool {
	if err == nil {
		return false
	}
	var authErr interface{ AuthFailed() bool }
	if errors.As(err, &authErr) {
		return authErr.AuthFailed()
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return false
		}
		return IsAuthFailedError(urlErr.Err)
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return false
	}

	low := strings.ToLower(stripURLsFromErrorText(err.Error()))
	if strings.Contains(low, "cloudflare") || strings.Contains(low, "质询") || strings.Contains(low, "challenge") {
		return false
	}
	return strings.Contains(low, "未登录") ||
		strings.Contains(low, "鉴权失效") ||
		strings.Contains(low, "鉴权失败") ||
		strings.Contains(low, "cookie 可能已失效") ||
		strings.Contains(low, "http 401") ||
		strings.Contains(low, "http 403") ||
		strings.Contains(low, "status 401") ||
		strings.Contains(low, "status 403") ||
		strings.Contains(low, "401 unauthorized") ||
		strings.Contains(low, "403 forbidden")
}

func stripURLsFromErrorText(raw string) string {
	if !strings.Contains(raw, "http://") && !strings.Contains(raw, "https://") {
		return raw
	}
	parts := strings.Fields(raw)
	for i, p := range parts {
		if !strings.Contains(p, "http://") && !strings.Contains(p, "https://") {
			continue
		}
		trimmed := strings.Trim(p, `"'():;,`)
		if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			parts[i] = strings.Replace(p, trimmed, u.String(), 1)
		}
	}
	return strings.Join(parts, " ")
}
