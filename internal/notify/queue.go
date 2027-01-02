// Package notify 提供 MoviePilot-Neo-Go L2 通知中心、1000 容量有界异步队列、
// Telegram Rich HTML 卡片与双向交互、企业微信、AppPush 通用推送及通知模板安全沙箱。
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// DefaultQueueCapacity 默认有界异步队列容量（复用 NesutoMediaSys 1000 规格）。
	DefaultQueueCapacity = 1000
	// DefaultDrainTimeout 停机默认优雅排空预算（5s）。
	DefaultDrainTimeout = 5 * time.Second
	// DefaultMaxRetries 网络/5xx/429 默认最大重试次数（不含首次尝试）。
	DefaultMaxRetries = 3
	// DefaultBaseRetryDelay 指数退避初始等待时长。
	DefaultBaseRetryDelay = 1 * time.Second
	// DefaultMaxRetryDelay 单次重试等待上限。
	DefaultMaxRetryDelay = 30 * time.Second
)

var (
	// ErrQueueFull 表示异步通知队列已满（非阻塞入队被丢弃）。
	ErrQueueFull = errors.New("通知队列已满")
	// ErrDispatcherClosed 表示分发器正在关闭或已停止接受新消息。
	ErrDispatcherClosed = errors.New("通知分发器已关闭")
	// ErrChannelNotFound 表示目标通知渠道未注册（与 L0 domain.ErrNotifyChannelNotFound 为同一哨兵实例）。
	ErrChannelNotFound = domain.ErrNotifyChannelNotFound
)

type nonRetryableNotifyError string

func (e nonRetryableNotifyError) Error() string      { return string(e) }
func (e nonRetryableNotifyError) NonRetryable() bool { return true }

// HTTPStatusError 表示通知上游返回非 2xx HTTP 状态码（供队列精确区分 4xx/429/5xx 重试策略）。
type HTTPStatusError struct {
	Channel    string
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	prefix := "HTTP"
	if e.Channel != "" {
		prefix = fmt.Sprintf("[%s] HTTP", e.Channel)
	}
	if strings.TrimSpace(e.Body) != "" {
		return fmt.Sprintf("%s %d: %s", prefix, e.StatusCode, strings.TrimSpace(e.Body))
	}
	return fmt.Sprintf("%s %d", prefix, e.StatusCode)
}

// PartialSendError 表示多段通知已成功送达部分分片，但在后续分片发送失败。
// 若 Resume 非空且 NoReplay 为 false，Dispatcher 在满足可重试条件时仅续发剩余未送达分片；
// 否则 Dispatcher 绝不整条重放已送达首段，避免重复轰炸，并将结构化错误上报调用方。
type PartialSendError struct {
	Channel       string
	SentSegments  int
	TotalSegments int
	LastMessageID string
	NoReplay      bool
	Err           error
	Resume        func(ctx context.Context) (string, error)
}

func (e *PartialSendError) Error() string {
	prefix := "部分分段发送失败"
	if strings.TrimSpace(e.Channel) != "" {
		prefix = fmt.Sprintf("[%s] %s", e.Channel, prefix)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s（已送达 %d/%d 段）: %v", prefix, e.SentSegments, e.TotalSegments, e.Err)
	}
	return fmt.Sprintf("%s（已送达 %d/%d 段）", prefix, e.SentSegments, e.TotalSegments)
}

func (e *PartialSendError) Unwrap() error {
	return e.Err
}

// AmbiguousDeliveryError 表示请求已完整写出到服务端传输层，但未收到完整可判定的响应
// （例如响应超时、连接被重置或响应体读取/解析中断）。
// 此时服务端可能已完成投递，严禁自动降级重发或由队列自动重放，以免产生重复通知。
type AmbiguousDeliveryError struct {
	Channel string
	Method  string
	Err     error
}

func (e *AmbiguousDeliveryError) Error() string {
	prefix := "通知投递结果不明（请求已写出但响应丢失）"
	if strings.TrimSpace(e.Channel) != "" && strings.TrimSpace(e.Method) != "" {
		prefix = fmt.Sprintf("[%s] %s %s", e.Channel, e.Method, prefix)
	} else if strings.TrimSpace(e.Method) != "" {
		prefix = fmt.Sprintf("%s %s", e.Method, prefix)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", prefix, e.Err)
	}
	return prefix
}

func (e *AmbiguousDeliveryError) Unwrap() error {
	return e.Err
}

// AmbiguousDelivery 标记该错误属于投递结果不明场景，供上层降级与重试分类器识别。
func (e *AmbiguousDeliveryError) AmbiguousDelivery() bool {
	return true
}

func isAmbiguousDeliveryError(err error) bool {
	if err == nil {
		return false
	}
	var marker interface {
		AmbiguousDelivery() bool
	}
	if errors.As(err, &marker) && marker.AmbiguousDelivery() {
		return true
	}
	var ade *AmbiguousDeliveryError
	return errors.As(err, &ade)
}

// ParseRetryAfter 解析 HTTP Retry-After 响应头（兼容纯秒数与 RFC1123 HTTP-Date）。
func ParseRetryAfter(headerVal string, now time.Time) time.Duration {
	v := strings.TrimSpace(headerVal)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
		return time.Duration(math.Ceil(secs * float64(time.Second)))
	}
	if t, err := http.ParseTime(v); err == nil {
		if now.IsZero() {
			now = time.Now()
		}
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// ChannelDriver 定义单个通知渠道的同步发送与原地编辑驱动契约。
type ChannelDriver interface {
	Name() string
	Send(ctx context.Context, msg domain.NotificationMessage) (string, error)
	Edit(ctx context.Context, msg domain.NotificationMessage) error
}

// IdleConnectionCloser 定义可选的通知驱动空闲连接池清理接口，
// 用于在热重载替换、渠道注销或分发器关闭时安全释放旧驱动的空闲 HTTP 连接池。
type IdleConnectionCloser interface {
	CloseIdleConnections()
}

func sameChannelDriver(a, b ChannelDriver) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Kind() == reflect.Pointer {
		return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
	}
	if ta.Comparable() {
		return a == b
	}
	return false
}

func driverReferencedInMap(target ChannelDriver, m map[string]ChannelDriver) bool {
	for _, cand := range m {
		if sameChannelDriver(target, cand) {
			return true
		}
	}
	return false
}

func closeDriverIdleConnections(drv ChannelDriver) {
	if drv == nil {
		return
	}
	if closer, ok := drv.(IdleConnectionCloser); ok {
		closer.CloseIdleConnections()
		return
	}
	if closer, ok := drv.(io.Closer); ok {
		_ = closer.Close()
	}
}

func closeUnusedDrivers(candidates []ChannelDriver, active map[string]ChannelDriver) {
	var closed []ChannelDriver
	for _, drv := range candidates {
		if drv == nil || driverReferencedInMap(drv, active) {
			continue
		}
		dup := false
		for _, prev := range closed {
			if sameChannelDriver(drv, prev) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		closed = append(closed, drv)
		closeDriverIdleConnections(drv)
	}
}

// NotificationScope 定义全局场景通知开关的投递范围。
type NotificationScope string

const (
	// NotificationScopeAll 允许向渠道默认目标推送（缺省行为）。
	NotificationScopeAll NotificationScope = "all"
	// NotificationScopeAdmin 仅向已校验的管理员专属目标定向推送（无有效目标时 Fail-Closed 跳过，绝不回退群组/频道）。
	NotificationScopeAdmin NotificationScope = "admin"
	// NotificationScopeOff 全局关闭该分类通知（所有渠道及外部转发观察者均不推送）。
	NotificationScopeOff NotificationScope = "off"
)

// DefaultGlobalNotificationScopes 返回与前端「场景通知开关」面板一致的默认全局范围基线：
// 站点、115风控、媒体服务器、系统默认仅通知管理员（Fail-Closed，严禁在未手动保存前泄露到公开群组/频道）；
// 「插件」「智能体」「手动处理」在未显式配置时自动继承「系统」范围（默认同为 admin），
// 既与前端面板「插件」默认 admin 一致，也保证仅配置过「系统」的旧版 NotificationSwitchs 平滑继承。
func DefaultGlobalNotificationScopes() map[string]NotificationScope {
	return map[string]NotificationScope{
		"资源下载":  NotificationScopeAll,
		"整理入库":  NotificationScopeAll,
		"订阅":    NotificationScopeAll,
		"站点":    NotificationScopeAdmin,
		"115风控": NotificationScopeAdmin,
		"媒体服务器": NotificationScopeAdmin,
		"系统":    NotificationScopeAdmin,
	}
}

// AdminRecipients 表示当前活跃超管（is_superuser=true && is_active=true）个人资料中绑定的各渠道定向 ID。
type AdminRecipients struct {
	TelegramUserIDs []string
	WeComUserIDs    []string
}

// AdminRecipientsResolver 动态查询当前活跃超管的个人资料定向 ID（支持运行期增删改超管零重启生效）。
type AdminRecipientsResolver func(ctx context.Context) AdminRecipients

// AdminTargetedDriver 是支持定向投递给管理员账号的通知渠道驱动可选扩展接口。
// 未实现该接口的公共/广播渠道（如 Webhook/Bark/Gotify/PushPlus）在命中 admin 分类时将 Fail-Closed 跳过。
type AdminTargetedDriver interface {
	ResolveAdminTargets(extra AdminRecipients) []string
}

type adminTargetMatcher interface {
	MatchAdminTarget(rawUserID string, adminTargets []string) (string, bool)
}

// QueueOptions 配置通知分发队列容量、重试策略与错误回调。
type QueueOptions struct {
	Capacity       int
	MaxRetries     int
	BaseRetryDelay time.Duration
	MaxRetryDelay  time.Duration
	DrainTimeout   time.Duration
	OnError        func(channel string, msg domain.NotificationMessage, err error)
	OnDispatch     func(msg domain.NotificationMessage)
	Logger         *slog.Logger
}

type queuedTask struct {
	msg domain.NotificationMessage
}

type channelWorker struct {
	key     string
	queue   chan queuedTask
	running bool
	stopCh  chan struct{}
	doneCh  chan struct{}
	cancel  context.CancelFunc
}

// ChannelRegistration 封装通知驱动及其允许接收的业务分类开关（switchs 为空表示接收全部分类）。
type ChannelRegistration struct {
	Driver   ChannelDriver
	Type     string   // telegram | wechat | apppush | webhook ...
	Switches []string // 如 ["资源下载", "整理入库", "订阅"]；为空表示接收全部
}

type workerHandle struct {
	stopCh     chan struct{}
	doneCh     chan struct{}
	cancel     context.CancelFunc
	stopClosed bool
}

// Dispatcher 实现 domain.NotificationSender 窄接口、多渠道分发与按渠道隔离的有界异步重试队列。
type Dispatcher struct {
	opts QueueOptions

	mu                sync.RWMutex
	channels          map[string]ChannelDriver
	channelTypes      map[string]string
	channelSwitchs    map[string]map[string]bool
	globalSwitchs     map[string]bool // 显式配置为关闭（off）的分类
	globalAdminOnly   map[string]bool // 显式配置为仅管理员（admin）的分类
	globalAllExplicit map[string]bool // 显式配置为全员（all）的分类（供插件/智能体/手动处理及自定义分类独立覆盖「系统」继承用）
	adminResolver     AdminRecipientsResolver
	workers           map[string]*channelWorker
	detached          []workerHandle
	running           bool
	closed            bool
	baseCtx           context.Context
}

// 编译期断言 Dispatcher 满足 L0 domain.NotificationSender 窄接口。
var _ domain.NotificationSender = (*Dispatcher)(nil)

// NewDispatcher 创建多渠道通知分发器（每渠道独立有界队列与独立 worker，故障隔离零队头阻塞）。
func NewDispatcher(opts QueueOptions) *Dispatcher {
	if opts.Capacity <= 0 {
		opts.Capacity = DefaultQueueCapacity
	}
	if opts.MaxRetries < 0 {
		opts.MaxRetries = 0
	}
	if opts.MaxRetries == 0 && opts.BaseRetryDelay == 0 {
		opts.MaxRetries = DefaultMaxRetries
	}
	if opts.BaseRetryDelay <= 0 {
		opts.BaseRetryDelay = DefaultBaseRetryDelay
	}
	if opts.MaxRetryDelay <= 0 {
		opts.MaxRetryDelay = DefaultMaxRetryDelay
	}
	if opts.DrainTimeout <= 0 {
		opts.DrainTimeout = DefaultDrainTimeout
	}
	return &Dispatcher{
		opts:              opts,
		channels:          make(map[string]ChannelDriver),
		channelTypes:      make(map[string]string),
		channelSwitchs:    make(map[string]map[string]bool),
		globalSwitchs:     make(map[string]bool),
		globalAdminOnly:   make(map[string]bool),
		globalAllExplicit: make(map[string]bool),
		workers:           make(map[string]*channelWorker),
	}
}

// SetAdminRecipientsResolver 注入运行期活跃超管定向 ID 解析器（如从数据库用户快照缓存动态读取）。
func (d *Dispatcher) SetAdminRecipientsResolver(fn AdminRecipientsResolver) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.adminResolver = fn
	d.mu.Unlock()
}

// SetLogger 注入消息通知板块结构化日志记录器（由 L4 装配 ScopeNotification）。
func (d *Dispatcher) SetLogger(l *slog.Logger) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.opts.Logger = l
	d.mu.Unlock()
}

// SetOnDispatch 注入通知分发观察回调（每条消息在 Enqueue / Send 时至多触发一次，用于发布 notice.message 事件供插件转发）。
func (d *Dispatcher) SetOnDispatch(fn func(msg domain.NotificationMessage)) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.opts.OnDispatch = fn
	d.mu.Unlock()
}

// EmitDispatch 在未配置主通知渠道但存在观察者（如 WeChatForward 插件）时，按全局分类开关安全广播通知事件。
// 命中全局关闭（off）、仅管理员（admin）分类或消息级 AdminOnly 时按 Fail-Closed 策略跳过广播，防止泄露至外部公共转发插件。
func (d *Dispatcher) EmitDispatch(msg domain.NotificationMessage) {
	if d == nil || msg.SkipDispatchHook || msg.CommandReply {
		return
	}
	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return
	}
	normCat := normalizeNotificationCategory(msg.MType)
	scope := effectiveNotificationScope(d.resolveGlobalScopeLocked(normCat), msg.AdminOnly)
	if scope == NotificationScopeOff || scope == NotificationScopeAdmin {
		logger := d.opts.Logger
		d.mu.RUnlock()
		if scope == NotificationScopeAdmin && logger != nil {
			logger.Warn("仅管理员通知跳过外部事件广播（Fail-Closed）",
				"mtype", msg.MType,
				"category", normCat,
				"admin_only", msg.AdminOnly,
				"title", msg.Title,
				"reason", "admin_only_dispatch_hook_blocked",
			)
		}
		return
	}
	cb := d.opts.OnDispatch
	dispatchMsg := d.prepareDispatchMsgLocked(msg)
	d.mu.RUnlock()
	if cb != nil {
		cb(dispatchMsg)
	}
}

func (d *Dispatcher) activeLogger() *slog.Logger {
	d.mu.RLock()
	l := d.opts.Logger
	d.mu.RUnlock()
	return l
}

func (d *Dispatcher) ensureWorkerLocked(key string) *channelWorker {
	if d.workers == nil {
		d.workers = make(map[string]*channelWorker)
	}
	cw, ok := d.workers[key]
	if !ok {
		cw = &channelWorker{
			key:   key,
			queue: make(chan queuedTask, d.opts.Capacity),
		}
		d.workers[key] = cw
	}
	if d.running && !d.closed && !cw.running {
		d.startChannelWorkerLocked(cw)
	}
	return cw
}

func (d *Dispatcher) startChannelWorkerLocked(cw *channelWorker) {
	parent := d.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	wCtx, wCancel := context.WithCancel(parent)
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	cw.running = true
	cw.stopCh = stopCh
	cw.doneCh = doneCh
	cw.cancel = wCancel
	go d.runChannelWorker(wCtx, cw.key, cw.queue, stopCh, doneCh)
}

// Register 注册通知渠道驱动（按小写渠道名索引）。
func (d *Dispatcher) Register(driver ChannelDriver) {
	if driver == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(driver.Name()))
	if key == "" {
		return
	}
	d.mu.Lock()
	old := d.channels[key]
	d.channels[key] = driver
	d.ensureWorkerLocked(key)
	shouldCloseOld := old != nil && !driverReferencedInMap(old, d.channels)
	d.mu.Unlock()
	if shouldCloseOld {
		closeDriverIdleConnections(old)
	}
}

func (d *Dispatcher) detachWorkerLocked(cw *channelWorker) (workerHandle, bool) {
	if cw == nil || !cw.running {
		return workerHandle{}, false
	}
	h := workerHandle{
		stopCh:     cw.stopCh,
		doneCh:     cw.doneCh,
		cancel:     cw.cancel,
		stopClosed: true,
	}
	cw.running = false
	cw.stopCh = nil
	cw.doneCh = nil
	cw.cancel = nil
	// 顺带清理已退出的历史 detached worker，防止高频热重载无限累积
	kept := d.detached[:0]
	for _, old := range d.detached {
		select {
		case <-old.doneCh:
		default:
			kept = append(kept, old)
		}
	}
	d.detached = append(kept, h)
	return h, true
}

func stopDetachedHandle(h workerHandle) {
	if h.stopCh != nil {
		close(h.stopCh)
	}
	if h.cancel != nil {
		h.cancel()
	}
}

// Unregister 注销指定名称的通知渠道。
func (d *Dispatcher) Unregister(name string) {
	key := strings.ToLower(strings.TrimSpace(name))
	var (
		detached       workerHandle
		hasDet         bool
		removedDriver  ChannelDriver
		shouldCloseOld bool
	)
	d.mu.Lock()
	removedDriver = d.channels[key]
	delete(d.channels, key)
	delete(d.channelTypes, key)
	delete(d.channelSwitchs, key)
	if removedDriver != nil && !driverReferencedInMap(removedDriver, d.channels) {
		shouldCloseOld = true
	}
	if cw, ok := d.workers[key]; ok {
		delete(d.workers, key)
		detached, hasDet = d.detachWorkerLocked(cw)
	}
	d.mu.Unlock()
	if hasDet {
		stopDetachedHandle(detached)
	}
	if shouldCloseOld {
		closeDriverIdleConnections(removedDriver)
	}
}

// ReplaceAll 原子替换全部已注册通知渠道（用于配置热更新，零空窗期）。
func (d *Dispatcher) ReplaceAll(drivers []ChannelDriver) {
	regs := make([]ChannelRegistration, 0, len(drivers))
	for _, drv := range drivers {
		if drv != nil {
			regs = append(regs, ChannelRegistration{Driver: drv})
		}
	}
	d.ReplaceAllWithMeta(regs, nil)
}

// ReplaceAllWithMeta 原子替换全部渠道驱动、渠道级 switchs 及全局分类开关（globalDisabled 为 true 表示该分类全局关闭）。
func (d *Dispatcher) ReplaceAllWithMeta(regs []ChannelRegistration, globalDisabled map[string]bool) {
	scopes := make(map[string]NotificationScope, len(globalDisabled))
	for cat, disabled := range globalDisabled {
		if disabled {
			scopes[cat] = NotificationScopeOff
		}
	}
	d.ReplaceAllWithScopes(regs, scopes)
}

func buildGlobalScopeMaps(globalScopes map[string]NotificationScope) (disabled, adminOnly, allExplicit map[string]bool) {
	disabled = make(map[string]bool)
	adminOnly = make(map[string]bool)
	allExplicit = make(map[string]bool)
	for cat, scope := range globalScopes {
		norm := normalizeNotificationCategory(cat)
		if norm == "" {
			continue
		}
		switch scope {
		case NotificationScopeOff:
			disabled[norm] = true
			delete(adminOnly, norm)
			delete(allExplicit, norm)
		case NotificationScopeAdmin:
			adminOnly[norm] = true
			delete(disabled, norm)
			delete(allExplicit, norm)
		case NotificationScopeAll:
			allExplicit[norm] = true
			delete(disabled, norm)
			delete(adminOnly, norm)
		}
	}
	return disabled, adminOnly, allExplicit
}

// SetGlobalScopes 原子热更新全局场景通知开关（all / admin / off），不重建通知渠道驱动与长轮询连接。
func (d *Dispatcher) SetGlobalScopes(globalScopes map[string]NotificationScope) {
	if d == nil {
		return
	}
	nextDisabled, nextAdminOnly, nextAllExplicit := buildGlobalScopeMaps(globalScopes)
	d.mu.Lock()
	d.globalSwitchs = nextDisabled
	d.globalAdminOnly = nextAdminOnly
	d.globalAllExplicit = nextAllExplicit
	d.mu.Unlock()
}

// ReplaceAllWithScopes 原子替换全部渠道驱动、渠道级 switchs 及全局场景通知范围（all / admin / off）。
func (d *Dispatcher) ReplaceAllWithScopes(regs []ChannelRegistration, globalScopes map[string]NotificationScope) {
	next := make(map[string]ChannelDriver, len(regs))
	nextTypes := make(map[string]string, len(regs))
	nextSwitches := make(map[string]map[string]bool, len(regs))
	for _, reg := range regs {
		if reg.Driver == nil {
			continue
		}
		baseKey := strings.ToLower(strings.TrimSpace(reg.Driver.Name()))
		if baseKey == "" {
			continue
		}
		key := baseKey
		if _, exists := next[key]; exists {
			// 禁止静默覆盖已注册渠道：为后续重名驱动分配稳定隔离键（如 name#2），避免先注册渠道被吞及交互 Bot split-brain
			for seq := 2; ; seq++ {
				cand := fmt.Sprintf("%s#%d", baseKey, seq)
				if _, taken := next[cand]; !taken {
					key = cand
					break
				}
			}
			if d.opts.Logger != nil {
				d.opts.Logger.Warn("检测到重名通知渠道，已隔离注册键避免覆盖",
					"channel", baseKey,
					"isolated_key", key,
					"type", reg.Type,
				)
			}
		}
		next[key] = reg.Driver
		if tp := strings.ToLower(strings.TrimSpace(reg.Type)); tp != "" {
			nextTypes[key] = tp
		}
		if len(reg.Switches) > 0 {
			swSet := make(map[string]bool, len(reg.Switches))
			for _, sw := range reg.Switches {
				if norm := normalizeNotificationCategory(sw); norm != "" {
					swSet[norm] = true
				}
			}
			if len(swSet) > 0 {
				nextSwitches[key] = swSet
			}
		}
	}
	nextDisabled, nextAdminOnly, nextAllExplicit := buildGlobalScopeMaps(globalScopes)
	var (
		removed    []workerHandle
		oldDrivers []ChannelDriver
	)
	d.mu.Lock()
	if len(d.channels) > 0 {
		oldDrivers = make([]ChannelDriver, 0, len(d.channels))
		for _, drv := range d.channels {
			if drv != nil {
				oldDrivers = append(oldDrivers, drv)
			}
		}
	}
	d.channels = next
	d.channelTypes = nextTypes
	d.channelSwitchs = nextSwitches
	d.globalSwitchs = nextDisabled
	d.globalAdminOnly = nextAdminOnly
	d.globalAllExplicit = nextAllExplicit
	for k, cw := range d.workers {
		if _, keep := next[k]; !keep {
			delete(d.workers, k)
			if h, ok := d.detachWorkerLocked(cw); ok {
				removed = append(removed, h)
			}
		}
	}
	for k := range next {
		d.ensureWorkerLocked(k)
	}
	d.mu.Unlock()
	for _, h := range removed {
		stopDetachedHandle(h)
	}
	if len(oldDrivers) > 0 {
		closeUnusedDrivers(oldDrivers, next)
	}
}

// NormalizeNotificationCategory 归一化通知分类别名，确保面板分类（含「系统」「115风控」「媒体服务器」等）
// 与各业务模块实际 MType、旧版渠道 switchs 完整互通。
func NormalizeNotificationCategory(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	switch strings.ToLower(s) {
	case "下载", "资源下载", "download", "downloadadded":
		return "资源下载"
	case "整理", "整理入库", "入库", "organize", "organizesuccess", "transfer", "strm":
		return "整理入库"
	case "订阅", "订阅动态", "subscribe", "subscribeadded", "subscribecomplete":
		return "订阅"
	case "站点", "站点与签到", "站点签到", "site", "sitemessage":
		return "站点"
	case "115风控", "115 风控", "115", "cloudguard", "cloud115", "u115", "cloud139", "u139", "cloudguangya", "guangya", "cloudgdrive", "gdrive", "googledrive":
		return "115风控"
	case "媒体服务器", "媒体库", "媒体库通知", "媒体播放", "媒体入库", "mediaserver", "media_server", "emby", "jellyfin", "plex":
		return "媒体服务器"
	case "手动处理", "manual":
		return "手动处理"
	case "插件", "插件消息", "plugin":
		return "插件"
	case "智能体", "agent", "aiagent", "ai_agent":
		return "智能体"
	case "系统", "系统通知", "系统与插件", "system", "其它", "其他", "other", "工作流", "workflow", "告警", "alert":
		return "系统"
	default:
		return s
	}
}

// normalizeNotificationCategory 为包内别名，保持调用精简。
func normalizeNotificationCategory(raw string) string {
	return NormalizeNotificationCategory(raw)
}

// IsKnownNotificationCategory 判断给定通知分类（含别名）是否属于内置标准通知分类。
func IsKnownNotificationCategory(raw string) bool {
	return isKnownNotificationCategory(NormalizeNotificationCategory(raw))
}

func isKnownNotificationCategory(normCat string) bool {
	switch normCat {
	case "资源下载", "整理入库", "订阅", "站点", "115风控", "媒体服务器", "手动处理", "插件", "智能体", "系统":
		return true
	default:
		return false
	}
}

func (d *Dispatcher) resolveGlobalScopeLocked(normCat string) NotificationScope {
	if normCat == "" {
		return NotificationScopeAll
	}
	if d.globalSwitchs[normCat] {
		return NotificationScopeOff
	}
	if d.globalAdminOnly[normCat] {
		return NotificationScopeAdmin
	}
	if d.globalAllExplicit[normCat] {
		return NotificationScopeAll
	}
	// 非内置自定义分类（常见于第三方插件自定义 MType）：
	// 若管理员未在 NotificationSwitchs 中为该自定义 MType 显式配置策略，
	// 则严格按 Fail-Closed 继承「插件 -> 系统」全局策略（默认基线为 admin），绝不因未知分类默认泄向公开渠道或外部转发 hook。
	if !isKnownNotificationCategory(normCat) {
		if d.globalSwitchs["插件"] {
			return NotificationScopeOff
		}
		if d.globalAdminOnly["插件"] {
			return NotificationScopeAdmin
		}
		if d.globalAllExplicit["插件"] {
			return NotificationScopeAll
		}
		if d.globalSwitchs["系统"] {
			return NotificationScopeOff
		}
		if d.globalAdminOnly["系统"] {
			return NotificationScopeAdmin
		}
		return NotificationScopeAll
	}
	// 向后兼容回退「系统」：
	// 当未对「插件」「智能体」「手动处理」单独配置全局开关时，统一继承「系统」范围（默认 admin，Fail-Closed）；
	// 其中「插件」支持在前端场景面板单独配置，显式配置时已在上方优先命中。
	switch normCat {
	case "插件", "智能体", "手动处理":
		if d.globalSwitchs["系统"] {
			return NotificationScopeOff
		}
		if d.globalAdminOnly["系统"] {
			return NotificationScopeAdmin
		}
		if d.globalAllExplicit["系统"] {
			return NotificationScopeAll
		}
	}
	return NotificationScopeAll
}

func channelAllowsCategory(swSet map[string]bool, normCat string) bool {
	if normCat == "" || len(swSet) == 0 {
		return true
	}
	if swSet[normCat] {
		return true
	}
	// 兼容未单独勾选「115风控」「插件」「智能体」「手动处理」的渠道 switchs（含「系统」/「其它」）：
	// 回退至「系统」开关，避免默认 MType="插件"(Plugin) 及 Agent/Manual 通知被静默丢弃；
	// 若渠道仅配置了精确业务白名单（不含对应分类且不含「系统」），则仍严格过滤。
	switch normCat {
	case "115风控", "插件", "智能体", "手动处理":
		if swSet["系统"] {
			return true
		}
	}
	// 自定义/未知分类（常见于插件自定义 MType）依次兼容渠道的「插件」与「系统」开关
	if !isKnownNotificationCategory(normCat) && (swSet["插件"] || swSet["系统"]) {
		return true
	}
	return false
}

// Channels 返回已注册渠道名列表。
func (d *Dispatcher) Channels() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]string, 0, len(d.channels))
	for k := range d.channels {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Start 启动所有已注册渠道的独立后台异步发送 worker（幂等）。
func (d *Dispatcher) Start(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.running {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	d.baseCtx = ctx
	d.running = true
	d.closed = false
	for k := range d.channels {
		d.ensureWorkerLocked(k)
	}
	for _, cw := range d.workers {
		if !cw.running {
			d.startChannelWorkerLocked(cw)
		}
	}
}

// Close 停止接收新入队消息，并在 ctx 期限内（默认 5s）并发排空所有渠道的独立队列（单渠道故障绝不拖累健康渠道排空）。
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	wasRunning := d.running
	d.running = false
	snapshot := make([]workerHandle, 0, len(d.workers)+len(d.detached))
	if wasRunning {
		for _, cw := range d.workers {
			if cw != nil && cw.running {
				snapshot = append(snapshot, workerHandle{
					stopCh: cw.stopCh,
					doneCh: cw.doneCh,
					cancel: cw.cancel,
				})
				cw.running = false
				cw.stopCh = nil
				cw.doneCh = nil
				cw.cancel = nil
			}
		}
	}
	if len(d.detached) > 0 {
		snapshot = append(snapshot, d.detached...)
		d.detached = nil
	}
	var allDrivers []ChannelDriver
	if len(d.channels) > 0 {
		allDrivers = make([]ChannelDriver, 0, len(d.channels))
		for _, drv := range d.channels {
			if drv != nil {
				allDrivers = append(allDrivers, drv)
			}
		}
	}
	d.mu.Unlock()

	defer func() {
		if len(allDrivers) > 0 {
			closeUnusedDrivers(allDrivers, nil)
		}
	}()

	if len(snapshot) == 0 {
		return nil
	}

	for _, h := range snapshot {
		if !h.stopClosed && h.stopCh != nil {
			close(h.stopCh)
		}
	}

	drainCtx := ctx
	var cancel context.CancelFunc
	if drainCtx == nil {
		drainCtx, cancel = context.WithTimeout(context.Background(), d.opts.DrainTimeout)
		defer cancel()
	} else if _, hasDeadline := drainCtx.Deadline(); !hasDeadline {
		drainCtx, cancel = context.WithTimeout(drainCtx, d.opts.DrainTimeout)
		defer cancel()
	}

	allDone := make(chan struct{})
	go func() {
		for _, h := range snapshot {
			if h.doneCh != nil {
				<-h.doneCh
			}
		}
		close(allDone)
	}()

	select {
	case <-allDone:
		for _, h := range snapshot {
			if h.cancel != nil {
				h.cancel()
			}
		}
		return nil
	case <-drainCtx.Done():
		for _, h := range snapshot {
			if h.cancel != nil {
				h.cancel()
			}
		}
		<-allDone
		return fmt.Errorf("通知队列排空超时，剩余 %d 条: %w", d.QueueLen(), drainCtx.Err())
	}
}

// QueueLen 返回所有渠道独立队列中待处理消息总数。
func (d *Dispatcher) QueueLen() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	total := 0
	for _, cw := range d.workers {
		total += len(cw.queue)
	}
	return total
}

func (d *Dispatcher) prepareDispatchMsgLocked(msg domain.NotificationMessage) domain.NotificationMessage {
	ch := strings.ToLower(strings.TrimSpace(msg.Channel))
	if ch == "" {
		return msg
	}
	if tp := strings.TrimSpace(d.channelTypes[ch]); tp != "" {
		msg.Channel = tp
	}
	return msg
}

func effectiveNotificationScope(globalScope NotificationScope, adminOnly bool) NotificationScope {
	if globalScope == NotificationScopeOff {
		return NotificationScopeOff
	}
	if adminOnly {
		return NotificationScopeAdmin
	}
	return globalScope
}

func shouldDispatchNotice(msg domain.NotificationMessage, resolveErr error, scope NotificationScope) bool {
	if msg.SkipDispatchHook || msg.AdminOnly || msg.CommandReply || scope == NotificationScopeOff || scope == NotificationScopeAdmin {
		return false
	}
	if resolveErr == nil {
		return true
	}
	if errors.Is(resolveErr, ErrChannelNotFound) {
		ch := strings.ToLower(strings.TrimSpace(msg.Channel))
		return ch == "" || ch == "wechat" || ch == "wecom"
	}
	return false
}

func isAuthorizedCommandChatReply(msg domain.NotificationMessage, scope NotificationScope) bool {
	return msg.CommandReply &&
		!msg.AdminOnly &&
		scope == NotificationScopeAdmin &&
		strings.TrimSpace(msg.ChatID) != ""
}

func resolveCommandReplyMessagesForDriver(
	drv ChannelDriver,
	msg domain.NotificationMessage,
	logger *slog.Logger,
) []domain.NotificationMessage {
	if drv == nil {
		return nil
	}
	if _, ok := drv.(AdminTargetedDriver); !ok {
		if logger != nil {
			logger.Warn("命令会话回执已跳过不支持会话定向的公共推送渠道（Fail-Closed）",
				"channel", drv.Name(),
				"mtype", msg.MType,
				"title", msg.Title,
				"reason", "command_reply_channel_unsupported",
			)
		}
		return nil
	}
	clone := msg
	clone.ChatID = strings.TrimSpace(msg.ChatID)
	clone.SkipDispatchHook = true
	return []domain.NotificationMessage{clone}
}

type channelDeliveryPlan struct {
	key    string
	driver ChannelDriver
	msgs   []domain.NotificationMessage
}

type adminResolveFailureKind int

const (
	adminResolveOK adminResolveFailureKind = iota
	adminResolveChannelUnsupported
	adminResolveNoValidRecipients
	adminResolveNonAdminTarget
)

func resolveAdminMessagesForDriver(
	drv ChannelDriver,
	msg domain.NotificationMessage,
	extra AdminRecipients,
	logger *slog.Logger,
) ([]domain.NotificationMessage, adminResolveFailureKind) {
	if drv == nil {
		return nil, adminResolveChannelUnsupported
	}
	targeted, ok := drv.(AdminTargetedDriver)
	if !ok {
		if logger != nil {
			logger.Warn("仅管理员通知已跳过不支持管理员定向的公共推送渠道（Fail-Closed）",
				"channel", drv.Name(),
				"mtype", msg.MType,
				"admin_only", msg.AdminOnly,
				"title", msg.Title,
				"reason", "admin_only_channel_unsupported",
			)
		}
		return nil, adminResolveChannelUnsupported
	}
	adminTargets := targeted.ResolveAdminTargets(extra)
	if len(adminTargets) == 0 {
		if logger != nil {
			logger.Warn("仅管理员通知已跳过：未找到有效管理员私聊/定向目标（Fail-Closed，严禁回退公开群组/频道）",
				"channel", drv.Name(),
				"mtype", msg.MType,
				"admin_only", msg.AdminOnly,
				"title", msg.Title,
				"reason", "admin_only_no_valid_recipients",
			)
		}
		return nil, adminResolveNoValidRecipients
	}

	explicitUser := strings.TrimSpace(msg.UserID)
	if explicitUser != "" {
		var (
			matchedID string
			matched   bool
		)
		if matcher, ok := drv.(adminTargetMatcher); ok {
			matchedID, matched = matcher.MatchAdminTarget(explicitUser, adminTargets)
		} else {
			for _, allowed := range adminTargets {
				if allowed == explicitUser {
					matchedID = allowed
					matched = true
					break
				}
			}
		}
		if !matched {
			if logger != nil {
				logger.Warn("仅管理员通知已拦截非管理员定向目标（Fail-Closed）",
					"channel", drv.Name(),
					"mtype", msg.MType,
					"admin_only", msg.AdminOnly,
					"title", msg.Title,
					"reason", "admin_only_non_admin_target",
				)
			}
			return nil, adminResolveNonAdminTarget
		}
		clone := msg
		clone.UserID = matchedID
		clone.ChatID = ""
		return []domain.NotificationMessage{clone}, adminResolveOK
	}

	out := make([]domain.NotificationMessage, 0, len(adminTargets))
	for _, uid := range adminTargets {
		clone := msg
		clone.UserID = uid
		clone.ChatID = ""
		out = append(out, clone)
	}
	return out, adminResolveOK
}

func formatNotificationCategorySubject(normCat string) string {
	if normCat == "" {
		return "当前通知"
	}
	return fmt.Sprintf("通知分类「%s」", normCat)
}

func formatAdminNoTargetMessage(normCat string, sawNonAdmin, sawNoRecipients, sawUnsupported bool) string {
	subject := formatNotificationCategorySubject(normCat)
	const policyNote = "作用域为「仅管理员」（按安全策略不向 notice.message 外部插件转发）"
	switch {
	case sawNonAdmin:
		return fmt.Sprintf("%s%s，指定接收目标不是有效管理员", subject, policyNote)
	case sawNoRecipients:
		return fmt.Sprintf("%s%s，当前内置通知渠道未配置有效的管理员接收目标", subject, policyNote)
	case sawUnsupported:
		return fmt.Sprintf("%s%s，当前内置通知渠道均不支持管理员定向投递", subject, policyNote)
	default:
		return fmt.Sprintf("%s%s，缺少可用内置通知渠道或有效管理员接收目标", subject, policyNote)
	}
}

func (d *Dispatcher) resolveAdminRecipients(ctx context.Context, resolver AdminRecipientsResolver) AdminRecipients {
	if resolver == nil {
		return AdminRecipients{}
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	return resolver(ctx)
}

// Enqueue 非阻塞按目标渠道拆路压入各自独立有界队列；单渠道慢/故障绝不阻塞其他健康渠道。
func (d *Dispatcher) Enqueue(msg domain.NotificationMessage) error {
	type fullDrop struct {
		key  string
		qLen int
		qCap int
	}
	type candidate struct {
		key string
		drv ChannelDriver
	}
	var (
		enqueued     int
		attempted    int
		fullDrops    []fullDrop
		logger       *slog.Logger
		onDispatch   func(domain.NotificationMessage)
		onError      func(string, domain.NotificationMessage, error)
		resolver     AdminRecipientsResolver
		dispatchMsg  domain.NotificationMessage
		fireDispatch bool
		scope        NotificationScope
		candidates   []candidate
	)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDispatcherClosed
	}
	onDispatch = d.opts.OnDispatch
	onError = d.opts.OnError
	logger = d.opts.Logger
	resolver = d.adminResolver
	targetKeys, scope, err := d.resolveTargetKeysLocked(msg.Channel, msg.MType, msg.AdminOnly)
	dispatchMsg = d.prepareDispatchMsgLocked(msg)
	fireDispatch = onDispatch != nil && shouldDispatchNotice(dispatchMsg, err, scope)
	if err != nil {
		d.mu.Unlock()
		if fireDispatch {
			onDispatch(dispatchMsg)
		}
		if onError != nil {
			onError(msg.Channel, msg, err)
		}
		return nil
	}
	if len(targetKeys) == 0 {
		d.mu.Unlock()
		if fireDispatch {
			onDispatch(dispatchMsg)
		}
		return nil
	}
	if scope != NotificationScopeAdmin {
		// 普通全员（all）路径：在持锁临界区内直接非阻塞入队，杜绝与 Close/Unregister/ReplaceAllWithScopes 的竞态遗漏
		for _, k := range targetKeys {
			cw := d.ensureWorkerLocked(k)
			attempted++
			select {
			case cw.queue <- queuedTask{msg: msg}:
				enqueued++
			default:
				fullDrops = append(fullDrops, fullDrop{
					key:  cw.key,
					qLen: len(cw.queue),
					qCap: cap(cw.queue),
				})
			}
		}
		d.mu.Unlock()
	} else {
		// 仅管理员（admin）路径：先快照候选驱动，锁外动态解析最新超管目标并展开定向消息，再加锁入队
		candidates = make([]candidate, 0, len(targetKeys))
		for _, k := range targetKeys {
			if drv, ok := d.channels[k]; ok && drv != nil {
				candidates = append(candidates, candidate{key: k, drv: drv})
			}
		}
		d.mu.Unlock()

		var plans []channelDeliveryPlan
		if isAuthorizedCommandChatReply(msg, scope) {
			plans = make([]channelDeliveryPlan, 0, len(candidates))
			for _, cand := range candidates {
				msgs := resolveCommandReplyMessagesForDriver(cand.drv, msg, logger)
				if len(msgs) > 0 {
					plans = append(plans, channelDeliveryPlan{key: cand.key, driver: cand.drv, msgs: msgs})
				}
			}
		} else {
			extra := d.resolveAdminRecipients(nil, resolver)
			plans = make([]channelDeliveryPlan, 0, len(candidates))
			for _, cand := range candidates {
				msgs, _ := resolveAdminMessagesForDriver(cand.drv, msg, extra, logger)
				if len(msgs) > 0 {
					plans = append(plans, channelDeliveryPlan{key: cand.key, driver: cand.drv, msgs: msgs})
				}
			}
		}
		if len(plans) == 0 {
			return nil
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return ErrDispatcherClosed
		}
		for _, plan := range plans {
			if _, ok := d.channels[plan.key]; !ok {
				continue
			}
			cw := d.ensureWorkerLocked(plan.key)
			for _, m := range plan.msgs {
				attempted++
				select {
				case cw.queue <- queuedTask{msg: m}:
					enqueued++
				default:
					fullDrops = append(fullDrops, fullDrop{
						key:  cw.key,
						qLen: len(cw.queue),
						qCap: cap(cw.queue),
					})
				}
			}
		}
		d.mu.Unlock()
	}

	if logger != nil {
		for _, fd := range fullDrops {
			logger.Warn("异步通知队列已满，消息被丢弃",
				"channel", fd.key,
				"mtype", msg.MType,
				"title", msg.Title,
				"queue_len", fd.qLen,
				"capacity", fd.qCap,
				"reason", "queue_full",
			)
		}
	}
	// 单主渠道队满不应拖累外部通知插件观察者
	if fireDispatch {
		onDispatch(dispatchMsg)
	}
	if attempted > 0 && enqueued == 0 {
		return ErrQueueFull
	}
	return nil
}

// Send 同步发送通知消息（含 4xx 不重试、网络/5xx/429 退避重试），实现 domain.NotificationSender。
func (d *Dispatcher) Send(ctx context.Context, msg domain.NotificationMessage) (string, error) {
	id, _, err := d.SendWithStats(ctx, msg)
	return id, err
}

// SendWithStats 同步发送通知消息并返回实际送达的渠道数量（供测试端点区分"全部被过滤"与"成功送达"）。
func (d *Dispatcher) SendWithStats(ctx context.Context, msg domain.NotificationMessage) (string, int, error) {
	id, delivered, _, err := d.SendWithDispatchStats(ctx, msg)
	return id, delivered, err
}

// SendWithDispatchStats 同步发送通知消息，并返回实际送达的内置渠道数以及策略上是否允许交由
// notice.message 外部转发插件承接（与 shouldDispatchNotice 判定保持完全一致）。
func (d *Dispatcher) SendWithDispatchStats(ctx context.Context, msg domain.NotificationMessage) (string, int, bool, error) {
	outcome, err := d.SendWithOutcome(ctx, msg)
	return outcome.MessageID, outcome.Delivered, outcome.NoticeDispatchable, err
}

// SendWithOutcome 同步发送通知消息，并返回细化的投递结果、策略转发标记及面向调用方的中文诊断说明。
func (d *Dispatcher) SendWithOutcome(ctx context.Context, msg domain.NotificationMessage) (domain.NotificationSendOutcome, error) {
	normCat := normalizeNotificationCategory(msg.MType)
	rawChannel := strings.TrimSpace(msg.Channel)
	outcome := domain.NotificationSendOutcome{
		Category: normCat,
		Channel:  rawChannel,
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return outcome, err
		}
	}

	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return outcome, ErrDispatcherClosed
	}
	onDispatch := d.opts.OnDispatch
	onError := d.opts.OnError
	logger := d.opts.Logger
	resolver := d.adminResolver
	targetKeys, scope, reason, reasonMsg, err := d.resolveTargetsDetailedLocked(msg.Channel, msg.MType, msg.AdminOnly, msg.CommandReply)
	dispatchMsg := d.prepareDispatchMsgLocked(msg)
	noticeDispatchable := shouldDispatchNotice(dispatchMsg, err, scope)
	outcome.NoticeDispatchable = noticeDispatchable
	outcome.Reason = reason
	outcome.Message = reasonMsg
	fireDispatch := onDispatch != nil && noticeDispatchable
	var plans []channelDeliveryPlan
	if err == nil && len(targetKeys) > 0 {
		plans = make([]channelDeliveryPlan, 0, len(targetKeys))
		for _, k := range targetKeys {
			if drv, ok := d.channels[k]; ok && drv != nil {
				plans = append(plans, channelDeliveryPlan{key: k, driver: drv})
			}
		}
	}
	d.mu.RUnlock()

	if err != nil {
		if fireDispatch {
			onDispatch(dispatchMsg)
		}
		if outcome.Message == "" {
			outcome.Message = err.Error()
		}
		return outcome, err
	}
	if len(plans) == 0 {
		if fireDispatch {
			onDispatch(dispatchMsg)
		}
		return outcome, nil
	}

	if scope == NotificationScopeAdmin {
		if isAuthorizedCommandChatReply(msg, scope) {
			filtered := plans[:0]
			for _, plan := range plans {
				msgs := resolveCommandReplyMessagesForDriver(plan.driver, msg, logger)
				if len(msgs) > 0 {
					plan.msgs = msgs
					filtered = append(filtered, plan)
				}
			}
			plans = filtered
			if len(plans) == 0 {
				outcome.NoticeDispatchable = false
				outcome.Reason = domain.NotifyReasonAdminNoTarget
				outcome.Message = "命令会话回执未匹配支持会话定向的内置通知渠道（按安全策略不向 notice.message 外部插件转发）"
				return outcome, nil
			}
		} else {
			extra := d.resolveAdminRecipients(ctx, resolver)
			filtered := plans[:0]
			var (
				sawNonAdmin     bool
				sawNoRecipients bool
				sawUnsupported  bool
			)
			for _, plan := range plans {
				msgs, failKind := resolveAdminMessagesForDriver(plan.driver, msg, extra, logger)
				if len(msgs) > 0 {
					plan.msgs = msgs
					filtered = append(filtered, plan)
					continue
				}
				switch failKind {
				case adminResolveNonAdminTarget:
					sawNonAdmin = true
				case adminResolveNoValidRecipients:
					sawNoRecipients = true
				case adminResolveChannelUnsupported:
					sawUnsupported = true
				}
			}
			plans = filtered
			if len(plans) == 0 {
				outcome.NoticeDispatchable = false
				outcome.Reason = domain.NotifyReasonAdminNoTarget
				outcome.Message = formatAdminNoTargetMessage(normCat, sawNonAdmin, sawNoRecipients, sawUnsupported)
				return outcome, nil
			}
		}
	} else {
		for i := range plans {
			plans[i].msgs = []domain.NotificationMessage{msg}
		}
	}

	if fireDispatch {
		onDispatch(dispatchMsg)
	}
	if len(plans) == 1 && len(plans[0].msgs) == 1 {
		id, serr := d.sendWithRetry(ctx, plans[0].driver, plans[0].msgs[0])
		outcome.MessageID = id
		if serr != nil {
			outcome.Message = serr.Error()
			return outcome, serr
		}
		outcome.Delivered = 1
		outcome.Reason = domain.NotifyReasonDelivered
		outcome.Message = ""
		return outcome, nil
	}

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		firstID   string
		firstErr  error
		succeeded int
	)
	for _, plan := range plans {
		wg.Add(1)
		go func(p channelDeliveryPlan) {
			defer wg.Done()
			for _, m := range p.msgs {
				id, serr := d.sendWithRetry(ctx, p.driver, m)
				if serr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = serr
					}
					mu.Unlock()
					if onError != nil {
						onError(p.driver.Name(), m, serr)
					}
					continue
				}
				mu.Lock()
				succeeded++
				if firstID == "" && id != "" {
					firstID = id
				}
				mu.Unlock()
			}
		}(plan)
	}
	wg.Wait()

	if succeeded == 0 && firstErr != nil {
		outcome.Message = firstErr.Error()
		return outcome, firstErr
	}
	outcome.MessageID = firstID
	outcome.Delivered = succeeded
	if succeeded > 0 {
		outcome.Reason = domain.NotifyReasonDelivered
		outcome.Message = ""
	}
	return outcome, nil
}

// Edit 原地更新已发送消息（实现 domain.NotificationSender）。
func (d *Dispatcher) Edit(ctx context.Context, msg domain.NotificationMessage) error {
	targets, err := d.resolveTargets(msg.Channel)
	if err != nil {
		return err
	}
	var firstErr error
	for _, drv := range targets {
		if err := d.editWithRetry(ctx, drv, msg); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (d *Dispatcher) resolveTargetKeysLocked(channel, mtype string, adminOnly bool) ([]string, NotificationScope, error) {
	keys, scope, _, _, err := d.resolveTargetsDetailedLocked(channel, mtype, adminOnly, false)
	return keys, scope, err
}

func (d *Dispatcher) resolveTargetsDetailedLocked(
	channel, mtype string,
	adminOnly bool,
	commandReply bool,
) ([]string, NotificationScope, domain.NotificationDeliveryReason, string, error) {
	normCat := normalizeNotificationCategory(mtype)
	subject := formatNotificationCategorySubject(normCat)
	scope := effectiveNotificationScope(d.resolveGlobalScopeLocked(normCat), adminOnly)
	if scope == NotificationScopeOff {
		return nil, NotificationScopeOff, domain.NotifyReasonScopeOff,
			fmt.Sprintf("%s已在「场景通知开关」中关闭", subject), nil
	}

	rawCh := strings.TrimSpace(channel)
	ch := strings.ToLower(rawCh)
	if ch != "" {
		if _, ok := d.channels[ch]; ok {
			if !channelAllowsCategory(d.channelSwitchs[ch], normCat) {
				if scope == NotificationScopeAdmin {
					return nil, scope, domain.NotifyReasonAdminNoChannel,
						fmt.Sprintf("指定内置通知渠道「%s」未启用或未勾选对应分类开关，且%s作用域为「仅管理员」（按安全策略不向 notice.message 外部插件转发）", rawCh, subject), nil
				}
				return nil, scope, domain.NotifyReasonChannelFiltered,
					formatChannelFilteredMessage(rawCh, normCat), nil
			}
			return []string{ch}, scope, "", "", nil
		}
		names := make([]string, 0)
		matchedByType := false
		for k, tp := range d.channelTypes {
			if strings.EqualFold(strings.TrimSpace(tp), ch) {
				matchedByType = true
				names = append(names, k)
			}
		}
		if matchedByType {
			sort.Strings(names)
			out := make([]string, 0, len(names))
			for _, k := range names {
				if !channelAllowsCategory(d.channelSwitchs[k], normCat) {
					continue
				}
				if _, ok := d.channels[k]; ok {
					out = append(out, k)
				}
			}
			if len(out) == 0 {
				if scope == NotificationScopeAdmin {
					return nil, scope, domain.NotifyReasonAdminNoChannel,
						fmt.Sprintf("指定内置通知渠道「%s」未启用或未勾选对应分类开关，且%s作用域为「仅管理员」（按安全策略不向 notice.message 外部插件转发）", rawCh, subject), nil
				}
				return nil, scope, domain.NotifyReasonChannelFiltered,
					formatChannelFilteredMessage(rawCh, normCat), nil
			}
			return out, scope, "", "", nil
		}
		if scope == NotificationScopeAdmin && !commandReply {
			err := fmt.Errorf("指定通知渠道「%s」未注册或未启用，且%s作用域为「仅管理员」（按安全策略不向 notice.message 外部插件转发）（%w）", rawCh, subject, ErrChannelNotFound)
			return nil, scope, domain.NotifyReasonExplicitChannelNotFound, err.Error(), err
		}
		err := fmt.Errorf("指定通知渠道「%s」未注册或未启用（%w）", rawCh, ErrChannelNotFound)
		return nil, scope, domain.NotifyReasonExplicitChannelNotFound, err.Error(), err
	}
	if len(d.channels) == 0 {
		if commandReply {
			err := fmt.Errorf("未配置可用内置通知渠道，命令回执不向 notice.message 外部插件转发（%w）", ErrChannelNotFound)
			return nil, scope, domain.NotifyReasonNoChannel, err.Error(), err
		}
		if scope == NotificationScopeAdmin {
			err := fmt.Errorf("%s作用域为「仅管理员」（按安全策略不向 notice.message 外部插件转发），当前未配置可用内置通知渠道（%w）", subject, ErrChannelNotFound)
			return nil, scope, domain.NotifyReasonAdminNoChannel, err.Error(), err
		}
		err := fmt.Errorf("未配置可用内置通知渠道（%w）", ErrChannelNotFound)
		return nil, scope, domain.NotifyReasonNoChannel, err.Error(), err
	}
	names := make([]string, 0, len(d.channels))
	for k := range d.channels {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, k := range names {
		if !channelAllowsCategory(d.channelSwitchs[k], normCat) {
			continue
		}
		out = append(out, k)
	}
	if len(out) == 0 {
		if scope == NotificationScopeAdmin {
			return nil, scope, domain.NotifyReasonAdminNoChannel,
				fmt.Sprintf("%s作用域为「仅管理员」（按安全策略不向 notice.message 外部插件转发），已配置内置通知渠道均未启用或未勾选该分类开关", subject), nil
		}
		return nil, scope, domain.NotifyReasonChannelFiltered,
			formatChannelFilteredMessage("", normCat), nil
	}
	return out, scope, "", "", nil
}

func formatChannelFilteredMessage(rawChannel, normCat string) string {
	switch {
	case rawChannel != "" && normCat != "":
		return fmt.Sprintf("没有匹配的可发送通知渠道：指定内置通知渠道「%s」未启用或未勾选「%s」分类开关", rawChannel, normCat)
	case rawChannel != "":
		return fmt.Sprintf("没有匹配的可发送通知渠道：指定内置通知渠道「%s」未启用", rawChannel)
	case normCat != "":
		return fmt.Sprintf("没有匹配的可发送通知渠道：已配置内置通知渠道均未启用或未勾选「%s」分类开关", normCat)
	default:
		return "没有匹配的可发送通知渠道（目标渠道未启用或未勾选对应消息分类开关）"
	}
}

func (d *Dispatcher) resolveTargetsForMessage(channel, mtype string) ([]ChannelDriver, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	keys, _, err := d.resolveTargetKeysLocked(channel, mtype, false)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	out := make([]ChannelDriver, 0, len(keys))
	for _, k := range keys {
		if drv, ok := d.channels[k]; ok {
			out = append(out, drv)
		}
	}
	return out, nil
}

func (d *Dispatcher) resolveTargets(channel string) ([]ChannelDriver, error) {
	return d.resolveTargetsForMessage(channel, "")
}

func (d *Dispatcher) runChannelWorker(ctx context.Context, channelKey string, queue <-chan queuedTask, stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	for {
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			// 停机优雅排空：清空当前渠道队列中全部存量消息，直至队空或上层 drainCtx 超时取消 ctx
			for {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case task := <-queue:
					d.processChannelTask(ctx, channelKey, task)
				default:
					return
				}
			}
		case task := <-queue:
			d.processChannelTask(ctx, channelKey, task)
		}
	}
}

func (d *Dispatcher) processChannelTask(ctx context.Context, channelKey string, task queuedTask) {
	d.mu.RLock()
	drv := d.channels[channelKey]
	d.mu.RUnlock()
	if drv == nil {
		return
	}
	if _, err := d.sendWithRetry(ctx, drv, task.msg); err != nil && d.opts.OnError != nil {
		d.opts.OnError(drv.Name(), task.msg, err)
	}
}

func (d *Dispatcher) sendWithRetry(ctx context.Context, driver ChannelDriver, msg domain.NotificationMessage) (string, error) {
	startAt := time.Now()
	logger := d.activeLogger()
	var lastErr error
	var lastID string
	sendFn := func(callCtx context.Context) (string, error) {
		return driver.Send(callCtx, msg)
	}
	for attempt := 0; attempt <= d.opts.MaxRetries; attempt++ {
		id, err := sendFn(ctx)
		if err == nil {
			if logger != nil {
				logger.InfoContext(ctx, fmt.Sprintf("通知发送成功[%s]：%s", driver.Name(), msg.Title),
					"channel", driver.Name(),
					"mtype", msg.MType,
					"title", msg.Title,
					"attempts", attempt+1,
					"span_ms", time.Since(startAt).Milliseconds(),
				)
			}
			return id, nil
		}
		if id != "" {
			lastID = id
		}
		lastErr = err
		retry, wait := d.classifyRetry(err, attempt)
		var partialErr *PartialSendError
		if errors.As(err, &partialErr) {
			if partialErr.LastMessageID != "" {
				lastID = partialErr.LastMessageID
			}
			if partialErr.Resume != nil && !partialErr.NoReplay {
				// 仅续发剩余未送达分片，绝不从第 0 片重复发送已送达内容
				sendFn = partialErr.Resume
			} else {
				// 首段已送达且驱动不支持断点续发，严禁整条重放
				retry = false
			}
		}
		if !retry || attempt >= d.opts.MaxRetries {
			if logger != nil {
				logger.ErrorContext(ctx, fmt.Sprintf("通知发送失败[%s]：%s", driver.Name(), msg.Title),
					"channel", driver.Name(),
					"mtype", msg.MType,
					"title", msg.Title,
					"attempts", attempt+1,
					"span_ms", time.Since(startAt).Milliseconds(),
					"error", err.Error(),
				)
			}
			return lastID, err
		}
		if logger != nil {
			logger.WarnContext(ctx, fmt.Sprintf("通知渠道[%s]发送异常，准备重试（第 %d 次）", driver.Name(), attempt+1),
				"channel", driver.Name(),
				"title", msg.Title,
				"attempt", attempt+1,
				"retry_in_ms", wait.Milliseconds(),
				"error", err.Error(),
			)
		}
		if err := sleepWithContext(ctx, wait); err != nil {
			return lastID, err
		}
	}
	return lastID, lastErr
}

func (d *Dispatcher) editWithRetry(ctx context.Context, driver ChannelDriver, msg domain.NotificationMessage) error {
	startAt := time.Now()
	logger := d.activeLogger()
	var lastErr error
	for attempt := 0; attempt <= d.opts.MaxRetries; attempt++ {
		err := driver.Edit(ctx, msg)
		if err == nil {
			if logger != nil {
				logger.DebugContext(ctx, fmt.Sprintf("通知消息原地更新成功[%s]", driver.Name()),
					"channel", driver.Name(), "title", msg.Title, "span_ms", time.Since(startAt).Milliseconds())
			}
			return nil
		}
		lastErr = err
		retry, wait := d.classifyRetry(err, attempt)
		if !retry || attempt >= d.opts.MaxRetries {
			if logger != nil {
				logger.WarnContext(ctx, fmt.Sprintf("通知消息原地更新失败[%s]：%s", driver.Name(), msg.Title),
					"channel", driver.Name(), "title", msg.Title, "attempts", attempt+1,
					"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
			}
			return err
		}
		if err := sleepWithContext(ctx, wait); err != nil {
			return err
		}
	}
	return lastErr
}

// classifyRetry 按铁律判定：4xx（除 429）绝不重试；429 严格尊重 Retry-After；网络错误与 5xx 指数退避重试。
func (d *Dispatcher) classifyRetry(err error, attempt int) (bool, time.Duration) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}
	if isAmbiguousDeliveryError(err) {
		// 请求已写出但响应丢失（结果不明）：严禁自动重试重放，防止重复通知
		return false, 0
	}
	var nonRetryable interface {
		NonRetryable() bool
	}
	if errors.As(err, &nonRetryable) && nonRetryable.NonRetryable() {
		return false, 0
	}

	backoff := d.opts.BaseRetryDelay * time.Duration(1<<min(attempt, 6))
	if backoff > d.opts.MaxRetryDelay {
		backoff = d.opts.MaxRetryDelay
	}

	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.StatusCode == http.StatusTooManyRequests:
			// 严格尊重服务端 Retry-After，MaxRetryDelay 仅限制本地指数退避，绝不向下截断服务端退避要求
			if statusErr.RetryAfter > 0 {
				return true, statusErr.RetryAfter
			}
			return true, backoff
		case statusErr.StatusCode >= 400 && statusErr.StatusCode < 500:
			// 4xx 客户端错误绝不重试
			return false, 0
		case statusErr.StatusCode >= 500:
			return true, backoff
		default:
			return false, 0
		}
	}
	// 非 HTTP 状态类错误（如连接重置、超时、DNS 抖动）执行退避重试
	return true, backoff
}

func sleepWithContext(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
