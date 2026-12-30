package pluginhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// 编译期断言：Manager 完整实现 L0 domain.PluginHostGateway 窄接口。
var _ domain.PluginHostGateway = (*Manager)(nil)

// 插件 UDS 调用分级超时与响应上限常量（替代原 http.Client 35s 一刀切硬超时）。
const (
	DefaultActionTimeout       = 60 * time.Second
	LongActionTimeout          = time.Duration(pluginsdk.MaxActionRouteTimeoutSeconds) * time.Second
	DefaultCronTimeout         = 10 * time.Minute
	DefaultInternalCallTimeout = 30 * time.Second
	MaxActionResponseBytes     = 16 << 20
)

var (
	// ErrManagerClosed 标识插件宿主已经关停，拒绝新的启停/安装/重载/卸载操作（BUG-250）。
	ErrManagerClosed = errors.New("插件宿主已关闭")
	// ErrCronJobRunning 标识目标插件定时任务正在执行中，单飞跳过本次重入（BUG-256）。
	ErrCronJobRunning = errors.New("插件定时任务正在执行中，跳过重入")
	// ErrConfigRevisionConflict 标识插件配置写入携带的修订版本（If-Match / X-Config-Revision）已过期，拒绝覆盖更新的配置。
	ErrConfigRevisionConflict = errors.New("插件配置版本冲突，请重新读取最新配置后再保存")
)

// pluginConfigState 维护单个 storage_namespace 的短持配置序列化锁与单调递增提交版本号。
// 锁序约束：opLock -> configState.mu -> mp.mu；严禁持有 configState.mu 跨 UDS/HTTP 调用插件 RPC，
// 从而保证 Init 内回调 /host/v1/config 以及插件持内部锁调 /host/v1/config 均绝不死锁。
type pluginConfigState struct {
	mu  sync.Mutex
	rev uint64
}

type configWriteCondition struct {
	enforced bool
	wildcard bool
	revs     []uint64
}

// ConfigRevisionConflictError 表示插件配置写入因 If-Match / X-Config-Revision 不匹配或非法而被拒绝，
// 同时携带服务端当前最新修订版本 Current，并包装 ErrConfigRevisionConflict。
type ConfigRevisionConflictError struct {
	Current uint64
}

func (e *ConfigRevisionConflictError) Error() string {
	return fmt.Sprintf("%s (current_revision=%d)", ErrConfigRevisionConflict.Error(), e.Current)
}

func (e *ConfigRevisionConflictError) Unwrap() error {
	return ErrConfigRevisionConflict
}

func actionTimeoutFor(cleanAction string) time.Duration {
	a := strings.ToLower(strings.TrimSpace(cleanAction))
	switch {
	case a == "/run" || strings.HasPrefix(a, "/run/"),
		a == "/dry-run" || strings.HasPrefix(a, "/dry-run/"),
		strings.HasPrefix(a, "/workflow/"),
		a == "/scan" || strings.HasPrefix(a, "/scan/"),
		a == "/sync" || strings.HasPrefix(a, "/sync/"),
		a == "/backfill" || strings.HasPrefix(a, "/backfill/"),
		a == "/refresh" || strings.HasPrefix(a, "/refresh/"),
		a == "/execute" || strings.HasPrefix(a, "/execute/"),
		a == "/test" || strings.HasPrefix(a, "/test/"),
		a == "/cleanup" || strings.HasPrefix(a, "/cleanup/"),
		a == "/cleanup_history" || strings.HasPrefix(a, "/cleanup_history/"):
		return LongActionTimeout
	default:
		return DefaultActionTimeout
	}
}

// ResolveActionTimeout 解析插件动作（/api/v1/plugin/{id}/action/*）的宿主执行超时预算。
//
// 解析优先级与安全语义：
//  1. 路径经 SanitizePluginActionPath 严格规范化，非法、穿越或保留前缀（/_internal、/_proxy）一律 Fail-Closed 返回 DefaultActionTimeout；
//  2. 优先匹配已加载插件 manifest.ActionRoutes 中显式声明 timeout_seconds > 0 的合法具名规则（跳过非法前缀、保留前缀、根路径 "/" 与 timeout_seconds <= 0 项），
//     采用与 ResolveActionMinRole 一致的路径段边界最长前缀匹配（例如 /cleanup 仅匹配 /cleanup 与 /cleanup/...，绝不误匹配 /cleanup-other）；
//  3. 同等前缀长度冲突时取更保守（较小）超时值，并在运行时施加 <= LongActionTimeout 的二次上限钳制防绕过；
//  4. 仅配置 min_role 而省略 timeout_seconds（== 0）的规则会被跳过，绝不遮蔽父前缀超时或宿主内置长动作兜底；
//  5. 未命中任何显式声明规则或插件未加载时，回退至内置长动作兜底白名单（actionTimeoutFor）。
func (m *Manager) ResolveActionTimeout(pluginID, actionPath string) time.Duration {
	cleanAction, err := SanitizePluginActionPath(actionPath)
	if err != nil {
		return DefaultActionTimeout
	}
	if m == nil {
		return actionTimeoutFor(cleanAction)
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return actionTimeoutFor(cleanAction)
	}
	return resolveActionTimeoutForManifest(mp.getManifest(), cleanAction)
}

func resolveActionTimeoutForManifest(manifest pluginsdk.Manifest, cleanAction string) time.Duration {
	bestLen := -1
	var bestTimeout time.Duration
	for _, rt := range manifest.ActionRoutes {
		if rt.TimeoutSeconds <= 0 {
			continue
		}
		normPrefix, pErr := pluginsdk.ValidateActionRoutePrefix(rt.Prefix)
		if pErr != nil || normPrefix == "/" {
			continue
		}
		matched := cleanAction == normPrefix ||
			strings.HasPrefix(cleanAction, normPrefix+"/")
		if !matched {
			continue
		}
		sec := rt.TimeoutSeconds
		if sec > pluginsdk.MaxActionRouteTimeoutSeconds {
			sec = pluginsdk.MaxActionRouteTimeoutSeconds
		}
		d := time.Duration(sec) * time.Second
		if d > LongActionTimeout {
			d = LongActionTimeout
		}
		if len(normPrefix) > bestLen {
			bestLen = len(normPrefix)
			bestTimeout = d
		} else if len(normPrefix) == bestLen && d < bestTimeout {
			// 同等前缀长度冲突时取更保守（较小）超时值
			bestTimeout = d
		}
	}
	if bestLen >= 0 {
		return bestTimeout
	}
	return actionTimeoutFor(cleanAction)
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline || d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// PluginDetail 是面向管理端与前端工作台的完整插件运行状态视图（覆盖阶段 A/B/C/D 全量字段）。
type PluginDetail struct {
	domain.PluginInfo
	APIVersion         int                            `json:"api_version"`
	Runtime            string                         `json:"runtime"`
	Author             string                         `json:"author,omitempty"`
	AuthorURL          string                         `json:"author_url,omitempty"`
	Icon               string                         `json:"icon,omitempty"`
	Label              string                         `json:"label,omitempty"`
	Order              int                            `json:"order"`
	AuthLevel          int                            `json:"auth_level"`
	Enabled            bool                           `json:"enabled"`
	RenderMode         string                         `json:"render_mode"`
	ESMCSS             string                         `json:"esm_css,omitempty"`
	IframeEntry        string                         `json:"iframe_entry,omitempty"`
	MountProtocol      string                         `json:"mount_protocol,omitempty"`
	UIESMAuthorized    bool                           `json:"ui_esm_authorized"`
	UIESMBlocked       bool                           `json:"ui_esm_blocked,omitempty"`
	AssetsVersion      string                         `json:"assets_version,omitempty"`
	TrustLevel         string                         `json:"trust_level"`                   // official | verified | community
	Publisher          string                         `json:"publisher,omitempty"`
	RegistryID         string                         `json:"registry_id,omitempty"`
	GrantStatus        string                         `json:"grant_status"`                  // granted | pending_grant
	GrantedPermissions []string                       `json:"granted_permissions,omitempty"`
	PendingPermissions []string                       `json:"pending_permissions,omitempty"`
	MissingBinaries    []string                       `json:"missing_binaries,omitempty"`
	BackupVersions     []string                       `json:"backup_versions,omitempty"`
	CanRollback        bool                           `json:"can_rollback"`
	Backups            []PluginBackupInfo             `json:"backups,omitempty"`
	WorkflowRefs       []WorkflowReference            `json:"workflow_refs,omitempty"`
	HTTPProxy          pluginsdk.HTTPProxySpec        `json:"http_proxy"`
	ActionRoutes       []pluginsdk.ActionRouteSpec    `json:"action_routes,omitempty"`
	Hooks              []string                       `json:"hooks,omitempty"`
	Events             []string                       `json:"events,omitempty"`
	Exports            []string                       `json:"exports,omitempty"`
	WorkflowActions    []pluginsdk.WorkflowActionSpec `json:"workflow_actions,omitempty"`
	MCPTools           []pluginsdk.MCPToolSpec        `json:"mcp_tools,omitempty"`
	SidebarNav         []pluginsdk.SidebarNavItem     `json:"sidebar_nav,omitempty"`
	DashboardWidgets   []pluginsdk.DashboardWidgetSpec `json:"dashboard_widgets,omitempty"`
	CronJobs           []pluginsdk.CronJobSpec        `json:"cron_jobs,omitempty"`
	ConsecutiveCrashes int                            `json:"consecutive_crashes"`
	LastError          string                         `json:"last_error,omitempty"`
	ConfigRevision     string                         `json:"config_revision"`
}

// RegisteredWorkflowAction 描述插件注册给 L3 工作流引擎的自定义节点（类型名：plugin.<ID>.<ActionID>）。
type RegisteredWorkflowAction struct {
	Type        string                       `json:"type"` // plugin.<PluginID>.<ActionID>
	PluginID    string                       `json:"plugin_id"`
	PluginName  string                       `json:"plugin_name"`
	Running     bool                         `json:"running"`
	Enabled     bool                         `json:"enabled"`
	Spec        pluginsdk.WorkflowActionSpec `json:"spec"`
}

// RegisteredMCPTool 描述插件注册给 L4 MCP Server 的动态工具（名称：plugin_<id>_<tool>，≤64 字符）。
type RegisteredMCPTool struct {
	FullName       string                `json:"full_name"` // plugin_<id>_<tool>
	PluginID       string                `json:"plugin_id"`
	PluginName     string                `json:"plugin_name"`
	Running        bool                  `json:"running"`
	Enabled        bool                  `json:"enabled"`
	ReadOnly       bool                  `json:"read_only"`
	AllowedForUser bool                  `json:"allowed_for_user"` // 仅当 read_only=true 且插件权限已授权时为 true
	Spec           pluginsdk.MCPToolSpec `json:"spec"`
}

// SidebarNavEntry 是聚合后提供给前端主界面的侧栏插件入口。
type SidebarNavEntry struct {
	PluginID string `json:"plugin_id"`
	pluginsdk.SidebarNavItem
}

// ActionContext 携带发起插件动作的当前操作者、角色、跨插件调用方与链路追踪信息。
type ActionContext struct {
	Actor        string
	Role         string // admin | user | plugin
	IsSuperuser  bool
	TraceID      string
	CallerPlugin string
	CallDepth    int
}

type actionContextKey struct{}

// WithActionContext 在 ctx 中附带当前操作者身份（供 L4 API 路由与跨插件 RPC 调用 InvokeAction 时透传）。
func WithActionContext(ctx context.Context, ac ActionContext) context.Context {
	return context.WithValue(ctx, actionContextKey{}, ac)
}

func actionContextFrom(ctx context.Context) ActionContext {
	if ctx == nil {
		return ActionContext{}
	}
	if v, ok := ctx.Value(actionContextKey{}).(ActionContext); ok {
		return v
	}
	return ActionContext{}
}

// Manager 是 Go 外挂插件宿主内核，管理插件发现、授权快照、孤儿回收、子进程与内存看门狗、透明代理、
// /host/v1/* 海拉鲁级能力桥、L1 事件扇出与去中心化源分发引擎。
type Manager struct {
	cfg             Config
	caps            Capabilities
	memStore        *memoryKVConfigStore
	registryCacheMu sync.Mutex
	registryCfgMu   sync.Mutex
	runDir         string
	pidDir         string
	hostSocketPath string
	hostListener   net.Listener
	hostServer     *http.Server
	proxySignKey   []byte

	mu                sync.RWMutex
	plugins           map[string]*managedPlugin // key: normalizePluginIDKey(Manifest.ID)（统一小写规范键）
	namespaceOwners   map[string]string         // key: lower(storage_namespace) -> canonical plugin ID（BUG-245）
	tokenIndex        map[string]*managedPlugin // key: active scoped token
	installLocks         map[string]*sync.Mutex        // key: canonical plugin ID
	opLocks              map[string]*sync.Mutex        // key: lower(pluginID) 每插件生命周期互斥锁（BUG-212/249）
	configStates         map[string]*pluginConfigState // key: normalizeNamespaceKey(ns) 每命名空间配置序列化与版本号边界
	inFlightInstalls     map[string]struct{}           // key: lower(pluginID) 单飞安装标记（冲突返回 409）
	discoveryDiagnostics []DiscoveryDiagnostic         // 最近一次 Discover 收集的异常/不兼容目录诊断（每次 Discover 覆盖刷新）
	lifecycleListener       func(pluginID, event string)
	extraLifecycleListeners []func(pluginID, event string)
	closed            bool
	shutdownDone      chan struct{}
	inFlightOps       sync.WaitGroup // 追踪在途生命周期操作，供 Shutdown 同步收尾（BUG-250）

	eventSeq      atomic.Uint64
	eventBusUnsub func()

	cronCancel        context.CancelFunc
	cronDone          chan struct{}
	cronTickInterval  time.Duration // 默认 30s，测试可覆写
	cronInFlightMu    sync.Mutex
	cronInFlightSeq   uint64
	cronInFlight      map[string]cronFlightEntry // key: lower(pluginID)+":"+jobID 单飞表（BUG-256 / LOOP1-06）
	cronWarnMu        sync.Mutex
	cronWarnCooldown  time.Duration // 非法 Cron 告警去重冷却窗口（默认 30m，测试可覆写）
	cronInvalidWarned map[string]cronInvalidWarnEntry

	mediaConvertInFlightMu     sync.Mutex
	mediaConvertInFlight       map[string]int // key: lower(pluginID) 当前正在执行 media.recognize_convert 的并发计数，防自重入死锁
	mediaConvertSourceInFlight map[string]int // key: lower(pluginID)+"|"+lower(source) 同插件同来源并发计数，精准防丢弃 ctx 重入同源

	safetySnapshots              *transferSafetySnapshotStore
	publicRateLimiter            *publicRouteRateLimiter
	siteUserDataRefreshGuardOnce sync.Once
	siteUserDataRefreshGuard     *siteUserDataRefreshGuard
	commandReplySessionsOnce     sync.Once
	commandReplySessions         *commandReplySessionStore

	storageMoveMu    sync.Mutex
	storageMoveHooks *storageMoveHooks // 仅供包内单测注入 EXDEV/失败钩子，生产为 nil

	httpClientMu       sync.Mutex
	cachedHTTPClient   *http.Client
	cachedHTTPTrans    *http.Transport
	cachedHTTPProxyKey string
}

// NewManager 创建插件宿主，启动宿主侧 /host/v1/* UDS 能力桥，回收上次残留孤儿进程组并清理过期临时文件。
func NewManager(cfg Config, caps Capabilities) (*Manager, error) {
	cfg.applyDefaults()
	runDir, pidDir, err := prepareRunAndPIDDirs(cfg.RunDir, cfg.PluginsDir)
	if err != nil {
		return nil, err
	}

	signKey := cfg.ProxySignSecret
	if len(signKey) == 0 {
		signKey = make([]byte, 32)
		if _, rErr := rand.Read(signKey); rErr != nil {
			return nil, fmt.Errorf("生成代理签名密钥失败: %w", rErr)
		}
	}

	m := &Manager{
		cfg:              cfg,
		caps:             caps,
		memStore:         newMemoryKVConfigStore(),
		runDir:           runDir,
		pidDir:           pidDir,
		proxySignKey:     signKey,
		plugins:          make(map[string]*managedPlugin),
		namespaceOwners:  make(map[string]string),
		tokenIndex:       make(map[string]*managedPlugin),
		installLocks:     make(map[string]*sync.Mutex),
		opLocks:          make(map[string]*sync.Mutex),
		configStates:     make(map[string]*pluginConfigState),
		inFlightInstalls: make(map[string]struct{}),
		cronTickInterval:           30 * time.Second,
		cronInFlight:               make(map[string]cronFlightEntry),
		cronWarnCooldown:           defaultCronInvalidWarnCooldown,
		cronInvalidWarned:          make(map[string]cronInvalidWarnEntry),
		mediaConvertInFlight:       make(map[string]int),
		mediaConvertSourceInFlight: make(map[string]int),
		safetySnapshots:            newTransferSafetySnapshotStore(),
		publicRateLimiter:          newPublicRouteRateLimiter(),
		siteUserDataRefreshGuard:   newSiteUserDataRefreshGuard(),
		commandReplySessions:       newCommandReplySessionStore(),
	}

	// 将宿主真实的 ConfigDir 与 PluginsDir 同步给下载器网关，确保自定义插件目录同样受硬底线保护
	if binder, ok := caps.Downloader.(DownloaderHostPathBinder); ok && binder != nil {
		binder.BindHostPaths(m.cfg.ConfigDir, m.cfg.PluginsDir)
	}

	// A5 启动时安全回收前次崩溃残留的孤儿插件进程组
	ReapOrphanProcesses(m.pidDir, m.logHost)

	// B3 启动时清理 24 小时前的插件临时文件
	if cfgDir := m.configDir(); cfgDir != "" {
		cleanupStaleTempFiles(filepath.Join(cfgDir, "plugin_tmp"), 24*time.Hour)
	}

	m.hostSocketPath = filepath.Join(runDir, "host.sock")
	_ = os.Remove(m.hostSocketPath)
	ln, err := net.Listen("unix", m.hostSocketPath)
	if err != nil {
		return nil, fmt.Errorf("监听宿主插件能力桥 Socket 失败 (%s): %w", m.hostSocketPath, err)
	}
	_ = os.Chmod(m.hostSocketPath, 0o600)
	m.hostListener = ln
	m.hostServer = &http.Server{
		Handler:           m.buildHostBridgeHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = m.hostServer.Serve(ln)
	}()

	// B1 自动订阅 L1 EventBus 并按白名单有界队列扇出到插件
	bus := caps.EventBus
	if bus == nil && caps.Events != nil {
		if eb, ok := caps.Events.(domain.EventBus); ok {
			bus = eb
		}
	}
	if bus != nil {
		m.eventBusUnsub = m.BindEventBus(bus)
	}

	if cfg.EnableInternalCron {
		cronCtx, cancel := context.WithCancel(context.Background())
		m.cronCancel = cancel
		m.cronDone = make(chan struct{})
		go m.runCronLoop(cronCtx)
	}

	return m, nil
}

// SetLifecycleListener 注册插件生命周期事件回调（供 L4 MCP Server 在插件启停/安装/授权变更时推送 tools/list_changed）。
func (m *Manager) SetLifecycleListener(fn func(pluginID, event string)) {
	m.mu.Lock()
	m.lifecycleListener = fn
	m.mu.Unlock()
}

// AddLifecycleListener 追加插件生命周期监听回调（不覆盖已有监听器，供 Telegram Bot 命令同步等模块订阅）。
func (m *Manager) AddLifecycleListener(fn func(pluginID, event string)) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	m.extraLifecycleListeners = append(m.extraLifecycleListeners, fn)
	m.mu.Unlock()
}

func (m *Manager) notifyLifecycle(pluginID, event string) {
	m.mu.RLock()
	fn := m.lifecycleListener
	var extras []func(pluginID, event string)
	if len(m.extraLifecycleListeners) > 0 {
		extras = make([]func(pluginID, event string), len(m.extraLifecycleListeners))
		copy(extras, m.extraLifecycleListeners)
	}
	m.mu.RUnlock()
	if fn != nil {
		fn(pluginID, event)
	}
	for _, cb := range extras {
		if cb != nil {
			cb(pluginID, event)
		}
	}
}

func (m *Manager) commandReplyStore() *commandReplySessionStore {
	if m == nil {
		return nil
	}
	m.commandReplySessionsOnce.Do(func() {
		if m.commandReplySessions == nil {
			m.commandReplySessions = newCommandReplySessionStore()
		}
	})
	return m.commandReplySessions
}

// PIDDir 返回当前宿主存放孤儿回收 pidfile 的目录路径。
func (m *Manager) PIDDir() string {
	return m.pidDir
}

func (m *Manager) configDir() string {
	if strings.TrimSpace(m.cfg.ConfigDir) != "" {
		return m.cfg.ConfigDir
	}
	if strings.TrimSpace(m.cfg.PluginsDir) != "" {
		return filepath.Dir(m.cfg.PluginsDir)
	}
	return m.runDir
}

func (m *Manager) pluginInstallLock(pluginID string) *sync.Mutex {
	key := normalizePluginIDKey(pluginID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if lk, ok := m.installLocks[key]; ok {
		return lk
	}
	lk := &sync.Mutex{}
	m.installLocks[key] = lk
	return lk
}

// pluginOpLock 返回单个插件专属的生命周期串行互斥锁（大小写归一化，绝不持有 Manager.mu 跨网络或阻塞操作）。
func (m *Manager) pluginOpLock(pluginID string) *sync.Mutex {
	key := strings.ToLower(strings.TrimSpace(pluginID))
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.opLocks == nil {
		m.opLocks = make(map[string]*sync.Mutex)
	}
	if lk, ok := m.opLocks[key]; ok {
		return lk
	}
	lk := &sync.Mutex{}
	m.opLocks[key] = lk
	return lk
}

// configState 返回单个 storage_namespace 共享的配置序列化锁与修订版本状态。
func (m *Manager) configState(ns string) *pluginConfigState {
	key := normalizeNamespaceKey(ns)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.configStates == nil {
		m.configStates = make(map[string]*pluginConfigState)
	}
	if st, ok := m.configStates[key]; ok {
		return st
	}
	st := &pluginConfigState{}
	m.configStates[key] = st
	return st
}

func (m *Manager) configRevision(ns string) uint64 {
	st := m.configState(ns)
	st.mu.Lock()
	rev := st.rev
	st.mu.Unlock()
	return rev
}

// FormatConfigETag 将配置修订版本号格式化为标准 HTTP ETag 值（如 "cfg-rev-1"）。
func FormatConfigETag(rev uint64) string {
	return fmt.Sprintf(`"cfg-rev-%d"`, rev)
}

func formatConfigETag(rev uint64) string {
	return FormatConfigETag(rev)
}

func parseConfigRevisionToken(token string) (uint64, bool) {
	t := strings.TrimSpace(token)
	if t == "" {
		return 0, false
	}
	if strings.HasPrefix(t, "W/") || strings.HasPrefix(t, "w/") {
		t = strings.TrimSpace(t[2:])
	}
	t = strings.Trim(t, `"`)
	t = strings.TrimSpace(t)
	if strings.HasPrefix(strings.ToLower(t), "cfg-rev-") {
		t = t[len("cfg-rev-"):]
	}
	rev, err := strconv.ParseUint(t, 10, 64)
	if err != nil {
		return 0, false
	}
	return rev, true
}

func parseConfigWriteCondition(ifMatch, revHeader string) configWriteCondition {
	raw := strings.TrimSpace(ifMatch)
	if raw == "" {
		raw = strings.TrimSpace(revHeader)
	}
	if raw == "" {
		return configWriteCondition{}
	}
	cond := configWriteCondition{enforced: true}
	if raw == "*" {
		cond.wildcard = true
		return cond
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "*" {
			cond.wildcard = true
			return cond
		}
		if rev, ok := parseConfigRevisionToken(p); ok {
			cond.revs = append(cond.revs, rev)
		}
	}
	return cond
}

func (c configWriteCondition) matches(current uint64) bool {
	if !c.enforced || c.wildcard {
		return true
	}
	for _, r := range c.revs {
		if r == current {
			return true
		}
	}
	return false
}

func (m *Manager) isClosed() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed
}

// beginLifecycleOp 在 Manager.mu 读锁内原子检查 closed 并登记在途操作，保证与 Shutdown 的 closed=true 严格互斥。
func (m *Manager) beginLifecycleOp() error {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ErrManagerClosed
	}
	m.inFlightOps.Add(1)
	m.mu.RUnlock()
	return nil
}

func (m *Manager) endLifecycleOp() {
	m.inFlightOps.Done()
}

func (m *Manager) cancelPluginStarting(mp *managedPlugin) {
	if mp == nil {
		return
	}
	mp.mu.Lock()
	mp.wantRunning = false
	mp.launchAborted = true
	cancel := mp.launchCancel
	mp.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func normalizePluginIDKey(pluginID string) string {
	return strings.ToLower(strings.TrimSpace(pluginID))
}

func normalizeNamespaceKey(ns string) string {
	return strings.ToLower(strings.TrimSpace(ns))
}

// findPluginByLowerKeyLocked 在已持有 m.mu 锁的前提下，按小写规范键查找插件（同时兼容白盒测试直接写入的混合大小写键）。
func (m *Manager) findPluginByLowerKeyLocked(id string) (string, *managedPlugin) {
	clean := strings.TrimSpace(id)
	if clean == "" {
		return "", nil
	}
	lower := normalizePluginIDKey(clean)
	if mp, ok := m.plugins[lower]; ok {
		return lower, mp
	}
	if mp, ok := m.plugins[clean]; ok {
		return clean, mp
	}
	for k, mp := range m.plugins {
		if strings.EqualFold(k, clean) {
			return k, mp
		}
	}
	return "", nil
}

func (m *Manager) checkNamespaceConflictLocked(pluginID, ns string) error {
	nsKey := normalizeNamespaceKey(ns)
	if nsKey == "" {
		return fmt.Errorf("插件 %s 声明了空的 storage_namespace", pluginID)
	}
	if owner, exists := m.namespaceOwners[nsKey]; exists && owner != pluginID {
		return fmt.Errorf("storage_namespace %q 已被插件 %s 占用，拒绝插件 %s 复用", ns, owner, pluginID)
	}
	for key, existing := range m.plugins {
		existingID := key
		var existingNS string
		if existing != nil {
			mf := existing.getManifest()
			if mf.ID != "" {
				existingID = mf.ID
			}
			existingNS = mf.StorageNamespace
		}
		if existingID == pluginID {
			continue
		}
		if strings.EqualFold(existingID, pluginID) {
			return fmt.Errorf("插件 ID 大小写冲突：已存在插件 %q，拒绝注册变体 %q", existingID, pluginID)
		}
		if normalizeNamespaceKey(existingNS) == nsKey {
			return fmt.Errorf("storage_namespace %q 已被插件 %s 占用，拒绝插件 %s 复用", ns, existingID, pluginID)
		}
	}
	return nil
}

func (m *Manager) checkNamespaceConflict(pluginID, ns string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.checkNamespaceConflictLocked(pluginID, ns)
}

func (m *Manager) claimNamespaceLocked(pluginID, ns string) error {
	if err := m.checkNamespaceConflictLocked(pluginID, ns); err != nil {
		return err
	}
	if m.namespaceOwners == nil {
		m.namespaceOwners = make(map[string]string)
	}
	nsKey := normalizeNamespaceKey(ns)
	for k, owner := range m.namespaceOwners {
		if owner == pluginID && k != nsKey {
			delete(m.namespaceOwners, k)
		}
	}
	m.namespaceOwners[nsKey] = pluginID
	return nil
}

func (m *Manager) releaseNamespaceLocked(pluginID string) {
	for k, owner := range m.namespaceOwners {
		if owner == pluginID {
			delete(m.namespaceOwners, k)
		}
	}
}

func (m *Manager) isNamespaceOwnedBy(ns, pluginID string) bool {
	nsKey := normalizeNamespaceKey(ns)
	if nsKey == "" || strings.TrimSpace(pluginID) == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	owner, ok := m.namespaceOwners[nsKey]
	return ok && owner == pluginID
}

func normalizeInstallFlightKey(pluginID string) string {
	return strings.ToLower(strings.TrimSpace(pluginID))
}

func (m *Manager) tryAcquireInstallFlight(pluginID string) (string, bool) {
	key := normalizeInstallFlightKey(pluginID)
	if key == "" {
		return "", true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlightInstalls == nil {
		m.inFlightInstalls = make(map[string]struct{})
	}
	if _, busy := m.inFlightInstalls[key]; busy {
		return key, false
	}
	m.inFlightInstalls[key] = struct{}{}
	return key, true
}

func (m *Manager) releaseInstallFlight(key string) {
	if key == "" {
		return
	}
	m.mu.Lock()
	delete(m.inFlightInstalls, key)
	m.mu.Unlock()
}

// prepareRunAndPIDDirs 确保 UDS Socket 目录符合 macOS 104 字节上限，同时让 pids 目录保持跨重启确定性以便孤儿回收。
func prepareRunAndPIDDirs(preferredRunDir, pluginsDir string) (runDir, pidDir string, err error) {
	pref := strings.TrimSpace(preferredRunDir)
	if pref != "" {
		pidDir = filepath.Join(pref, "pids")
		if len(pref) <= 64 {
			runDir = pref
		} else {
			h := sha256.Sum256([]byte(pref))
			runDir = filepath.Join("/tmp", "mp-ph-"+hex.EncodeToString(h[:6]))
		}
	} else {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", pluginsDir, os.Getpid(), time.Now().UnixNano())))
		runDir = filepath.Join("/tmp", "mp-ph-"+hex.EncodeToString(h[:6]))
		if strings.TrimSpace(pluginsDir) != "" {
			pidDir = filepath.Join(filepath.Dir(pluginsDir), "run", "plugin_pids")
		} else {
			pidDir = filepath.Join(runDir, "pids")
		}
	}
	if err = os.MkdirAll(runDir, 0o700); err != nil {
		return "", "", fmt.Errorf("创建插件运行时 Socket 目录失败 (%s): %w", runDir, err)
	}
	if err = os.MkdirAll(pidDir, 0o700); err != nil {
		return "", "", fmt.Errorf("创建插件 PID 目录失败 (%s): %w", pidDir, err)
	}
	return runDir, pidDir, nil
}

// Discover 扫描 <CONFIG_DIR>/plugins/<dir>/manifest.yaml 并注册全部合法外挂插件（同时加载授权快照、校验命名空间唯一归属与探测外部依赖）。
// 对缺失 manifest.yaml、包含不兼容清单（如 manifest.json）或 manifest.yaml 校验失败的插件目录，输出脱敏结构化告警并记录诊断快照。
func (m *Manager) Discover(ctx context.Context) ([]pluginsdk.Manifest, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return nil, err
	}
	defer m.endLifecycleOp()

	if strings.TrimSpace(m.cfg.PluginsDir) == "" {
		m.setDiscoveryDiagnostics(nil)
		return nil, nil
	}
	entries, err := os.ReadDir(m.cfg.PluginsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.setDiscoveryDiagnostics(nil)
			return nil, nil
		}
		return nil, fmt.Errorf("扫描插件目录失败 (%s): %w", m.cfg.PluginsDir, err)
	}

	pluginsRootReal := resolveRealDirPath(m.cfg.PluginsDir)
	nowStr := currentDiagnosticTimestamp()
	var (
		discovered []pluginsdk.Manifest
		diags      []DiscoveryDiagnostic
	)
	recordDiag := func(d DiscoveryDiagnostic) {
		diags = append(diags, d)
		m.logDiscoveryDiagnostic(d)
	}

	for _, entry := range entries {
		dirName := entry.Name()
		pluginDir := filepath.Join(m.cfg.PluginsDir, dirName)
		if isIgnoredHostPluginSubdir(dirName, pluginDir, m.runDir, m.pidDir) {
			continue
		}

		isSymlink := entry.Type()&os.ModeSymlink != 0
		if !entry.IsDir() && !isSymlink {
			continue
		}
		var pluginDirReal string
		if isSymlink {
			targetReal, evalErr := filepath.EvalSymlinks(pluginDir)
			if evalErr != nil {
				recordDiag(DiscoveryDiagnostic{
					Directory:  dirName,
					Code:       DiagnosticCodeManifestUnsafePath,
					Expected:   expectedNeoGoManifestContract,
					Detected:   []string{"symlink_outside_plugins_dir"},
					Reason:     "插件目录为无效或悬空符号链接，已出于安全原因拒绝扫描",
					Suggestion: "请移除该符号链接，并将合法的 Neo-Go 插件目录直接置于 plugins 目录下。",
					DetectedAt: nowStr,
				})
				continue
			}
			st, statErr := os.Stat(targetReal)
			if statErr != nil || !st.IsDir() {
				// 指向普通文件的符号链接按非目录静默跳过，不产生误报。
				continue
			}
			if !isStrictSubpath(targetReal, pluginsRootReal) {
				recordDiag(DiscoveryDiagnostic{
					Directory:  dirName,
					Code:       DiagnosticCodeManifestUnsafePath,
					Expected:   expectedNeoGoManifestContract,
					Detected:   []string{"symlink_outside_plugins_dir"},
					Reason:     "插件目录为指向插件根目录之外的符号链接，已出于安全原因拒绝扫描",
					Suggestion: "请移除目录外符号链接，并将合法的 Neo-Go 插件目录直接置于 plugins 目录下。",
					DetectedAt: nowStr,
				})
				continue
			}
			pluginDirReal = filepath.Clean(targetReal)
		} else {
			pluginDirReal = resolveRealDirPath(pluginDir)
		}

		rawManifest, status := safeReadFileWithinDir(pluginDirReal, pluginDir, "manifest.yaml", maxPluginManifestYAMLBytes)
		switch status {
		case probeFileNotFound:
			recordDiag(diagnoseMissingManifestYAML(dirName, pluginDirReal, pluginDir, nowStr))
			continue
		case probeFileUnsafeSymlink:
			recordDiag(DiscoveryDiagnostic{
				Directory:  dirName,
				Code:       DiagnosticCodeManifestUnsafePath,
				Expected:   expectedNeoGoManifestContract,
				Detected:   []string{"manifest.yaml", "symlink_outside_plugin_dir"},
				Reason:     "manifest.yaml 为指向插件目录之外的符号链接，已出于安全原因拒绝读取与加载",
				Suggestion: "请移除不安全的符号链接并提供插件目录内的合法 manifest.yaml。",
				DetectedAt: nowStr,
			})
			continue
		case probeFileTruncated:
			recordDiag(DiscoveryDiagnostic{
				Directory:  dirName,
				Code:       DiagnosticCodeInvalidManifest,
				Expected:   expectedNeoGoManifestContract,
				Detected:   []string{"manifest.yaml", "manifest.yaml_oversized"},
				Reason:     "manifest.yaml 超过大小上限（256 KiB），已出于安全原因拒绝加载",
				Suggestion: "请检查 manifest.yaml 是否损坏或被异常填充，并恢复标准 Neo-Go Plugin API v1 清单。",
				DetectedAt: nowStr,
			})
			continue
		case probeFileNotRegular, probeFileReadError:
			recordDiag(DiscoveryDiagnostic{
				Directory:  dirName,
				Code:       DiagnosticCodeInvalidManifest,
				Expected:   expectedNeoGoManifestContract,
				Detected:   []string{"manifest.yaml"},
				Reason:     "manifest.yaml 无法作为普通文件读取，已拒绝加载",
				Suggestion: "请检查插件目录中 manifest.yaml 的文件类型与权限。",
				DetectedAt: nowStr,
			})
			continue
		}

		manifest, err := pluginsdk.ParseManifest(rawManifest)
		if err != nil {
			recordDiag(diagnoseInvalidManifestYAML(dirName, rawManifest, err, nowStr, m.cfg.PluginsDir, pluginsRootReal, pluginDir, pluginDirReal))
			continue
		}

		var mp *managedPlugin
		var nsErr error
		lowerID := normalizePluginIDKey(manifest.ID)
		m.mu.Lock()
		existingKey, existing := m.findPluginByLowerKeyLocked(manifest.ID)
		if existing != nil {
			existing.mu.RLock()
			existingID := existing.manifest.ID
			existingDir := existing.dir
			existing.mu.RUnlock()
			if existingID != manifest.ID {
				nsErr = fmt.Errorf("插件 ID 大小写冲突：已加载插件 %q，拒绝加载变体 %q", existingID, manifest.ID)
			} else if existingDir != "" && filepath.Clean(existingDir) != filepath.Clean(pluginDir) {
				if _, statErr := os.Stat(existingDir); statErr == nil {
					nsErr = fmt.Errorf("插件 ID %q 重复：已在目录 %s 加载，拒绝从 %s 重复加载", manifest.ID, filepath.Base(existingDir), dirName)
				}
			}
		}
		if nsErr == nil {
			if err := m.claimNamespaceLocked(manifest.ID, manifest.StorageNamespace); err != nil {
				nsErr = err
			} else if existing != nil {
				if existingKey != lowerID {
					delete(m.plugins, existingKey)
					m.plugins[lowerID] = existing
				}
				existing.mu.Lock()
				existing.dir = pluginDir
				existing.manifest = *manifest
				existing.uninstalled = false
				existing.invalidateAssetsCacheLocked()
				existing.mu.Unlock()
				mp = existing
			} else {
				mp = newManagedPlugin(pluginDir, *manifest)
				m.plugins[lowerID] = mp
			}
		}
		m.mu.Unlock()

		if nsErr != nil {
			cleanErr := sanitizeDiagnosticText(nsErr.Error(), m.cfg.PluginsDir, pluginsRootReal, pluginDir, pluginDirReal)
			recordDiag(DiscoveryDiagnostic{
				Directory:  dirName,
				Code:       DiagnosticCodeNamespaceConflict,
				Expected:   expectedNeoGoManifestContract,
				Detected:   []string{"manifest.yaml", "namespace_conflict"},
				Reason:     cleanErr,
				Suggestion: "请移除重复的插件目录，确保每个插件 ID 与 storage_namespace 全局唯一。",
				DetectedAt: nowStr,
			})
			continue
		}

		// 加载或迁移授权快照与信任元数据
		m.ensureInitialGrantsAndMeta(ctx, mp)

		// 预探测外部二进制依赖，使未启动前列表即可感知依赖缺失
		resolvedBins, missingBins := probeRequiredBinaries(pluginDir, manifest.Requires.Binaries)
		mp.mu.Lock()
		mp.resolvedBins = resolvedBins
		mp.missingBinaries = missingBins
		if len(missingBins) > 0 && mp.state != StateRunning {
			mp.state = StateMissingDeps
			mp.lastError = "依赖缺失：" + strings.Join(missingBins, ", ")
		}
		mp.mu.Unlock()

		discovered = append(discovered, *manifest)
	}
	m.setDiscoveryDiagnostics(diags)
	sort.Slice(discovered, func(i, j int) bool {
		if discovered[i].Order != discovered[j].Order {
			return discovered[i].Order < discovered[j].Order
		}
		return discovered[i].ID < discovered[j].ID
	})
	return discovered, nil
}

func (m *Manager) registerOrUpdateManagedPlugin(dir string, manifest pluginsdk.Manifest, grantRec *PluginGrantRecord, meta InstalledPluginMeta) (*managedPlugin, error) {
	if err := validateCronJobs(manifest.CronJobs, false); err != nil {
		return nil, fmt.Errorf("插件 %s 清单定时任务无效: %w", manifest.ID, err)
	}
	lowerID := normalizePluginIDKey(manifest.ID)
	m.mu.Lock()
	existingKey, existing := m.findPluginByLowerKeyLocked(manifest.ID)
	if existing != nil {
		if existingID := existing.getManifest().ID; existingID != "" && existingID != manifest.ID {
			m.mu.Unlock()
			return nil, fmt.Errorf("插件 ID 大小写冲突：已存在插件 %q，拒绝注册变体 %q", existingID, manifest.ID)
		}
	}
	if err := m.claimNamespaceLocked(manifest.ID, manifest.StorageNamespace); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	mp := existing
	if mp == nil {
		mp = newManagedPlugin(dir, manifest)
		m.plugins[lowerID] = mp
	} else if existingKey != lowerID {
		delete(m.plugins, existingKey)
		m.plugins[lowerID] = mp
	}
	m.mu.Unlock()

	resolvedBins, missingBins := probeRequiredBinaries(dir, manifest.Requires.Binaries)

	mp.mu.Lock()
	mp.dir = dir
	mp.manifest = manifest
	mp.uninstalled = false
	mp.invalidateAssetsCacheLocked()
	mp.sidebarNav = append([]pluginsdk.SidebarNavItem(nil), manifest.SidebarNav...)
	mp.cronJobs = append([]pluginsdk.CronJobSpec(nil), manifest.CronJobs...)
	mp.proxySem = make(chan struct{}, manifest.EffectiveMaxConcurrency())
	mp.meta = meta
	if grantRec != nil {
		cp := *grantRec
		cp.Granted = append([]string(nil), grantRec.Granted...)
		mp.grants = &cp
	} else {
		mp.grants = nil
	}
	mp.resolvedBins = resolvedBins
	mp.missingBinaries = missingBins
	mp.mu.Unlock()
	return mp, nil
}

func (m *Manager) removePluginFromMemory(pluginID string) {
	clean := strings.TrimSpace(pluginID)
	if clean == "" {
		return
	}
	m.mu.Lock()
	key, mp := m.findPluginByLowerKeyLocked(clean)
	canonicalID := clean
	if mp != nil {
		mp.mu.Lock()
		if mp.manifest.ID != "" {
			canonicalID = mp.manifest.ID
		}
		mp.uninstalled = true
		mp.wantRunning = false
		mp.mu.Unlock()
		delete(m.plugins, key)
	}
	m.releaseNamespaceLocked(canonicalID)
	if canonicalID != clean {
		m.releaseNamespaceLocked(clean)
	}
	m.mu.Unlock()
}

// StartAll 启动所有已发现的插件（单插件启动失败仅标错不拖死其他插件）。
func (m *Manager) StartAll(ctx context.Context) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	if _, err := m.Discover(ctx); err != nil {
		return err
	}
	m.mu.RLock()
	ids := make([]string, 0, len(m.plugins))
	for key, mp := range m.plugins {
		if mp != nil {
			if id := mp.getManifest().ID; id != "" {
				ids = append(ids, id)
				continue
			}
		}
		ids = append(ids, key)
	}
	m.mu.RUnlock()
	sort.Strings(ids)

	for _, id := range ids {
		if m.isClosed() {
			return ErrManagerClosed
		}
		if err := m.StartPlugin(ctx, id); err != nil {
			if errors.Is(err, ErrManagerClosed) {
				return err
			}
			m.logHost("ERROR", "plugin:"+id, "自动启动插件失败", map[string]any{"error": err.Error()})
		}
	}
	return nil
}

// StartPlugin 启动单个插件（每插件串行锁保证幂等不重复拉起进程，若先前触发连崩熔断则复位熔断计数）。
func (m *Manager) StartPlugin(ctx context.Context, pluginID string) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return ErrManagerClosed
	}
	// 拿到锁后重新确认插件仍在内存注册且未被卸载（防止并发 Uninstall 后复活登记）
	current := m.findPlugin(canonicalID)
	if current == nil || current != mp {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	return m.startPluginLocked(ctx, current, pluginsdk.InitReasonStartup)
}

// startPluginLocked 假定调用方已持有 canonicalID 对应的 pluginOpLock 与生命周期计数。
func (m *Manager) startPluginLocked(ctx context.Context, mp *managedPlugin, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = pluginsdk.InitReasonStartup
	}
	if m.isClosed() {
		return ErrManagerClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	mp.mu.Lock()
	if mp.uninstalled {
		mp.mu.Unlock()
		return fmt.Errorf("插件 %s 已被卸载", mp.manifest.ID)
	}
	if mp.state == StateRunning && mp.runtime != nil {
		mp.mu.Unlock()
		return nil
	}
	oldCancel := mp.watchdogCancel
	oldDone := mp.watchdogDone
	mp.watchdogCancel = nil
	mp.watchdogDone = nil
	mp.consecutiveCrashes = 0
	mp.wantRunning = true
	mp.launchAborted = false
	mp.state = StateStarting
	mp.lastError = ""
	launchCtx, launchCancel := context.WithCancel(ctx)
	mp.launchCancel = launchCancel
	mp.mu.Unlock()

	defer func() {
		launchCancel()
		mp.mu.Lock()
		mp.launchCancel = nil
		mp.mu.Unlock()
	}()

	if oldCancel != nil {
		oldCancel()
		if oldDone != nil {
			<-oldDone
		}
	}

	wdCtx, wdCancel := context.WithCancel(context.Background())
	wdDone := make(chan struct{})

	waitCh, err := m.launchOnce(launchCtx, mp, reason)
	if err != nil {
		wdCancel()
		mp.mu.Lock()
		aborted := mp.launchAborted || mp.uninstalled || m.isClosed()
		if aborted {
			mp.state = StateStopped
			mp.wantRunning = false
			mp.lastError = ""
		} else if !errors.Is(err, ErrMissingDependencies) {
			mp.state = StateCrashed
			mp.wantRunning = false
			mp.lastError = err.Error()
		} else {
			mp.wantRunning = false
		}
		mp.mu.Unlock()
		return err
	}

	mp.mu.Lock()
	if mp.launchAborted || mp.uninstalled || m.isClosed() || launchCtx.Err() != nil {
		mp.mu.Unlock()
		wdCancel()
		m.stopChildProcess(mp, waitCh)
		if m.isClosed() {
			return ErrManagerClosed
		}
		return context.Canceled
	}
	mp.watchdogCancel = wdCancel
	mp.watchdogDone = wdDone
	pid := mp.manifest.ID
	mp.mu.Unlock()

	go m.runWatchdog(wdCtx, mp, waitCh, wdDone)
	m.notifyLifecycle(pid, "started")
	return nil
}

// StopPlugin 优雅停止单个插件子进程（若正处于启动握手中则立即取消并回收子进程，不触发 Watchdog 自动重启）。
func (m *Manager) StopPlugin(ctx context.Context, pluginID string) error {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID

	// 先中断可能正在 /health 或 /init 阻塞中的 launchOnce，避免等待 opLock 卡死（BUG-249）
	m.cancelPluginStarting(mp)

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	// 若期间已被卸载，仍对捕获到的旧 mp 执行防御性停止确保无残留子进程
	target := m.findPlugin(canonicalID)
	if target == nil {
		m.stopPluginLocked(ctx, mp)
		return nil
	}
	m.stopPluginLocked(ctx, target)
	return nil
}

// stopPluginLocked 假定调用方已持有 pluginOpLock；彻底取消 Watchdog/在途启动并回收子进程与 Cron 单飞态。
func (m *Manager) stopPluginLocked(_ context.Context, mp *managedPlugin) {
	if mp == nil {
		return
	}
	mp.mu.Lock()
	mp.wantRunning = false
	mp.launchAborted = true
	lCancel := mp.launchCancel
	cancel := mp.watchdogCancel
	done := mp.watchdogDone
	mp.watchdogCancel = nil
	mp.watchdogDone = nil
	pid := mp.manifest.ID
	mp.mu.Unlock()

	if lCancel != nil {
		lCancel()
	}
	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
	// 无论 Watchdog 是否此前已因连崩熔断/缺依赖主动退出，均执行幂等回收并将状态复位为 stopped
	m.stopChildProcess(mp, nil)
	mp.mu.Lock()
	mp.state = StateStopped
	mp.consecutiveCrashes = 0
	mp.lastError = ""
	mp.mu.Unlock()
	m.clearPluginCronInFlight(pid)
	m.notifyLifecycle(pid, "stopped")
}

// ReloadPlugin 热重载单个插件：先解析并校验磁盘新 manifest.yaml（含 ID 不变性与 storage_namespace 归属），
// 校验失败时保持原运行进程不动且不发布 plugin.reloaded；校验通过后再重启加载新清单。
func (m *Manager) ReloadPlugin(ctx context.Context, pluginID string) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	mp := m.findPlugin(pluginID)
	if mp == nil {
		if _, err := m.Discover(ctx); err != nil {
			return err
		}
		mp = m.findPlugin(pluginID)
		if mp == nil {
			return fmt.Errorf("未找到插件: %s", pluginID)
		}
	}
	canonicalID := mp.getManifest().ID

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return ErrManagerClosed
	}
	mp = m.findPlugin(canonicalID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}

	// BUG-254：在停止旧进程前先解析并完整校验新 manifest.yaml，失败直接返回并保持旧进程运行。
	mp.mu.RLock()
	manifestPath := filepath.Join(mp.dir, "manifest.yaml")
	mp.mu.RUnlock()

	updated, err := pluginsdk.LoadManifestFile(manifestPath)
	if err != nil {
		return fmt.Errorf("重新加载插件 %s 清单失败: %w", canonicalID, err)
	}
	if updated.ID != canonicalID {
		return fmt.Errorf("重新加载插件 %s 失败：manifest.id 不允许变更 (%s -> %s)", canonicalID, canonicalID, updated.ID)
	}
	if err := m.checkNamespaceConflict(canonicalID, updated.StorageNamespace); err != nil {
		return fmt.Errorf("重新加载插件 %s 失败: %w", canonicalID, err)
	}
	if ok, reason := pluginsdk.IsCoreVersionCompatible(m.cfg.CoreVersion, updated.MinCoreVersion, updated.MaxCoreVersion); !ok {
		return fmt.Errorf("重新加载插件 %s 失败：%s", canonicalID, reason)
	}

	m.stopPluginLocked(ctx, mp)

	// 原子更新命名空间归属与内存 manifest
	m.mu.Lock()
	if err := m.claimNamespaceLocked(canonicalID, updated.StorageNamespace); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("重新加载插件 %s 命名空间冲突: %w", canonicalID, err)
	}
	m.mu.Unlock()

	mp.mu.Lock()
	mp.manifest = *updated
	mp.sidebarNav = append([]pluginsdk.SidebarNavItem(nil), updated.SidebarNav...)
	mp.cronJobs = append([]pluginsdk.CronJobSpec(nil), updated.CronJobs...)
	mp.proxySem = make(chan struct{}, updated.EffectiveMaxConcurrency())
	mp.invalidateAssetsCacheLocked()
	mp.mu.Unlock()

	m.ensureInitialGrantsAndMeta(ctx, mp)

	if err := m.startPluginLocked(ctx, mp, pluginsdk.InitReasonReload); err != nil {
		return err
	}
	if m.caps.Events != nil {
		m.caps.Events.Publish(ctx, domain.EventPluginReloaded, map[string]any{"plugin_id": canonicalID})
	}
	return nil
}

// ResetPlugin 清空单个插件配置与命名空间 KV 数据并重启；任意删除失败均返回明确错误，绝不静默吞错重启。
func (m *Manager) ResetPlugin(ctx context.Context, pluginID string) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID
	m.cancelPluginStarting(mp)

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return ErrManagerClosed
	}
	mp = m.findPlugin(canonicalID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	manifest := mp.getManifest()
	// #6：清空插件数据前先向目标运行中插件发送 plugin.data.reset 前置同步回调（短超时 fail-open，绝不阻断重置）
	m.invokePluginDataResetLocked(ctx, mp, "reset", "plugin_reset")
	m.stopPluginLocked(ctx, mp)

	// BUG-251：收集 Config 与 KV 清理错误，任一失败立即返回错误而不假装重启成功
	var delErrs []error
	if err := m.deleteConfig(ctx, manifest.StorageNamespace); err != nil {
		delErrs = append(delErrs, fmt.Errorf("清理插件配置失败: %w", err))
	}
	if err := m.deleteAllKV(ctx, manifest.StorageNamespace); err != nil {
		delErrs = append(delErrs, fmt.Errorf("清理插件 KV 数据失败: %w", err))
	}
	if len(delErrs) > 0 {
		return fmt.Errorf("重置插件 %s 数据失败: %w", manifest.ID, errors.Join(delErrs...))
	}
	return m.startPluginLocked(ctx, mp, pluginsdk.InitReasonReload)
}

// Shutdown 优雅收割全部插件子进程、解绑事件总线并关闭宿主能力桥（关停后拒绝所有新启动并等待在途生命周期操作退出）。
func (m *Manager) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		done := m.shutdownDone
		m.mu.Unlock()
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	m.closed = true
	done := make(chan struct{})
	m.shutdownDone = done
	initialList := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		initialList = append(initialList, mp)
	}
	unsub := m.eventBusUnsub
	m.eventBusUnsub = nil
	m.mu.Unlock()
	defer close(done)

	// 1. 立即取消全部处于 starting 阶段的启动协程，解除在途操作阻塞
	for _, mp := range initialList {
		m.cancelPluginStarting(mp)
	}

	if unsub != nil {
		unsub()
	}
	if m.cronCancel != nil {
		m.cronCancel()
		if m.cronDone != nil {
			<-m.cronDone
		}
	}

	// 2. 等待所有在途生命周期操作退出（带上限超时保护防外部调用方死等）
	opsDone := make(chan struct{})
	go func() {
		m.inFlightOps.Wait()
		close(opsDone)
	}()
	waitLimit := time.NewTimer(10 * time.Second)
	defer waitLimit.Stop()
	select {
	case <-opsDone:
	case <-ctx.Done():
	case <-waitLimit.C:
		m.logHost("WARN", "plugin", "等待在途插件生命周期操作退出超时，继续强制收割全部子进程", nil)
	}

	// 3. 在 m.closed=true 且在途操作退出后，重新快照 m.plugins 确保覆盖关停窗口刚登记的插件
	m.mu.RLock()
	finalList := make([]*managedPlugin, 0, len(m.plugins))
	seen := make(map[*managedPlugin]struct{}, len(m.plugins)+len(initialList))
	for _, mp := range m.plugins {
		finalList = append(finalList, mp)
		seen[mp] = struct{}{}
	}
	for _, mp := range initialList {
		if _, ok := seen[mp]; !ok {
			finalList = append(finalList, mp)
		}
	}
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for _, mp := range finalList {
		wg.Add(1)
		go func(target *managedPlugin) {
			defer wg.Done()
			m.cancelPluginStarting(target)
			opLock := m.pluginOpLock(target.getManifest().ID)
			opLock.Lock()
			defer opLock.Unlock()
			m.stopPluginLocked(ctx, target)
		}(mp)
	}
	wg.Wait()

	if m.hostServer != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = m.hostServer.Shutdown(shutCtx)
		cancel()
	}
	if m.hostSocketPath != "" {
		_ = os.Remove(m.hostSocketPath)
	}
	m.RefreshProxyConfig()
	return nil
}

// pluginRuntimeSnapshot 是纯内存轻快照，供 Cron 调度、侧栏导航、工作流动作与 MCP 工具发现使用，零 DB、零磁盘 I/O。
type pluginRuntimeSnapshot struct {
	id              string
	name            string
	version         string
	description     string
	order           int
	state           string
	enabled         bool
	storageNS       string
	permissions     []string
	hasESM          bool
	esmEntry        string
	grantStatus     string
	workflowActions []pluginsdk.WorkflowActionSpec
	mcpTools        []pluginsdk.MCPToolSpec
	commands        []pluginsdk.PluginCommandSpec
	noticeTypes     []pluginsdk.PluginNoticeTypeSpec
	sidebarNav      []pluginsdk.SidebarNavItem
	cronJobs        []pluginsdk.CronJobSpec
}

// resolvePluginAssetsCached 懒探测并缓存插件静态 UI 资源与版本哈希，避免高频读取重复 os.Stat 与 SHA-256。
// 通过 assetsGen 代数守卫防止并发 Reload/Install/Rollback 时旧 I/O 结果回写毒化缓存。
func resolvePluginAssetsCached(mp *managedPlugin) (hasESM bool, esmEntry, esmCSS, iframeEntry, assetsVer, icon string) {
	mp.mu.RLock()
	if mp.assetsCached {
		hasESM = mp.cachedHasESM
		esmEntry = mp.cachedESMEntry
		esmCSS = mp.cachedESMCSS
		iframeEntry = mp.cachedIframeEntry
		assetsVer = mp.cachedAssetsV
		icon = mp.cachedIcon
		mp.mu.RUnlock()
		return
	}
	gen := mp.assetsGen
	manifest := mp.manifest
	pluginDir := mp.dir
	mp.mu.RUnlock()

	if manifest.UI.ESMEntry != "" {
		if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(manifest.UI.ESMEntry))); err == nil && info.Mode().IsRegular() {
			hasESM = true
			esmEntry = "/api/v1/plugin/assets/" + manifest.ID + "/" + manifest.UI.ESMEntry
		}
	}
	effectiveESMCSS := strings.TrimSpace(manifest.UI.ESMCSS)
	if effectiveESMCSS == "" && hasESM {
		// 约定优于配置：若插件包内自带 ui/dist/style.css，自动暴露给宿主加载，无需强制手写 manifest.ui.esm_css
		const defaultESMCSS = "ui/dist/style.css"
		if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(defaultESMCSS))); err == nil && info.Mode().IsRegular() {
			effectiveESMCSS = defaultESMCSS
			esmCSS = "/api/v1/plugin/assets/" + manifest.ID + "/" + defaultESMCSS
		}
	} else if effectiveESMCSS != "" {
		if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(effectiveESMCSS))); err == nil && info.Mode().IsRegular() {
			esmCSS = "/api/v1/plugin/assets/" + manifest.ID + "/" + effectiveESMCSS
		}
	}
	if manifest.UI.IframeEntry != "" {
		cleanRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+manifest.UI.IframeEntry)), "/")
		if cleanRel != "" && cleanRel != "." && !strings.HasPrefix(cleanRel, "..") {
			if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(cleanRel))); err == nil && info.Mode().IsRegular() {
				iframeEntry = "/api/v1/plugin/assets/" + manifest.ID + "/" + cleanRel
			}
		}
	} else {
		if info, err := os.Stat(filepath.Join(pluginDir, "ui", "index.html")); err == nil && info.Mode().IsRegular() {
			iframeEntry = "/api/v1/plugin/assets/" + manifest.ID + "/ui/index.html"
		}
	}
	assetsVer = ComputePluginAssetsVersion(pluginDir, manifest.Version, manifest.UI.ESMEntry, effectiveESMCSS, manifest.UI.IframeEntry)
	icon = resolvePluginIcon(pluginDir, manifest.Icon)

	mp.mu.Lock()
	if mp.assetsGen == gen {
		mp.cachedHasESM = hasESM
		mp.cachedESMEntry = esmEntry
		mp.cachedESMCSS = esmCSS
		mp.cachedIframeEntry = iframeEntry
		mp.cachedAssetsV = assetsVer
		mp.cachedIcon = icon
		mp.assetsCached = true
	}
	mp.mu.Unlock()
	return
}

func (m *Manager) listPluginRuntimeSnapshots() []pluginRuntimeSnapshot {
	m.mu.RLock()
	list := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		list = append(list, mp)
	}
	m.mu.RUnlock()

	out := make([]pluginRuntimeSnapshot, 0, len(list))
	for _, mp := range list {
		mp.mu.RLock()
		manifest := mp.manifest
		state := mp.state
		enabled := mp.enabled
		grants := mp.grants
		sidebarNav := append([]pluginsdk.SidebarNavItem(nil), mp.sidebarNav...)
		cronJobs := append([]pluginsdk.CronJobSpec(nil), mp.cronJobs...)
		cachedHasESM := mp.cachedHasESM
		cachedESMEntry := mp.cachedESMEntry
		assetsCached := mp.assetsCached
		mp.mu.RUnlock()

		hasESM, esmEntry := cachedHasESM, cachedESMEntry
		if !assetsCached {
			hasESM, esmEntry, _, _, _, _ = resolvePluginAssetsCached(mp)
		}
		uiESMAuthorized := manifest.HasPermission(pluginsdk.PermUIESM) && isPermissionInRecord(grants, pluginsdk.PermUIESM)
		if !uiESMAuthorized {
			hasESM = false
			esmEntry = ""
		}
		grantStatus, _, _ := computeGrantState(manifest, grants)
		out = append(out, pluginRuntimeSnapshot{
			id:              manifest.ID,
			name:            manifest.Name,
			version:         manifest.Version,
			description:     manifest.Description,
			order:           manifest.Order,
			state:           state,
			enabled:         enabled,
			storageNS:       manifest.StorageNamespace,
			permissions:     append([]string(nil), manifest.Permissions...),
			hasESM:          hasESM,
			esmEntry:        esmEntry,
			grantStatus:     grantStatus,
			workflowActions: append([]pluginsdk.WorkflowActionSpec(nil), manifest.WorkflowActions...),
			mcpTools:        append([]pluginsdk.MCPToolSpec(nil), manifest.MCPTools...),
			commands:        append([]pluginsdk.PluginCommandSpec(nil), manifest.Commands...),
			noticeTypes:     append([]pluginsdk.PluginNoticeTypeSpec(nil), manifest.NoticeTypes...),
			sidebarNav:      sidebarNav,
			cronJobs:        cronJobs,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].order != out[j].order {
			return out[i].order < out[j].order
		}
		return out[i].id < out[j].id
	})
	return out
}

// ListPlugins 实现 domain.PluginHostGateway，返回全部插件运行态摘要（纯内存零 DB/磁盘开销）。
func (m *Manager) ListPlugins(_ context.Context) []domain.PluginInfo {
	snaps := m.listPluginRuntimeSnapshots()
	out := make([]domain.PluginInfo, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, domain.PluginInfo{
			ID:               s.id,
			Name:             s.name,
			Version:          s.version,
			Description:      s.description,
			State:            s.state,
			Permissions:      s.permissions,
			HasESMUI:         s.hasESM,
			ESMEntry:         s.esmEntry,
			StorageNamespace: s.storageNS,
		})
	}
	return out
}

// GetPluginDetail 返回单个插件的完整运行态详情（大小写不敏感匹配 ID）。
func (m *Manager) GetPluginDetail(pluginID string) *PluginDetail {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil
	}
	d := m.buildPluginDetail(mp)
	return &d
}

// PluginMemberView 是面向普通登录成员（sidebar_nav 声明 permission=="user"）的最小只读前端挂载元数据，
// 物理剥离备份版本、崩溃堆栈、工作流引用、完整权限清单与运维字段。
type PluginMemberView struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	Version         string   `json:"version"`
	Enabled         bool     `json:"enabled"`
	Running         bool     `json:"running"`
	Health          string   `json:"health"`
	State           string   `json:"state"`
	RenderMode      string   `json:"render_mode"`
	ESMEntry        string   `json:"esm_entry,omitempty"`
	ESMCSS          string   `json:"esm_css,omitempty"`
	IframeEntry     string   `json:"iframe_entry,omitempty"`
	MountProtocol   string   `json:"mount_protocol,omitempty"`
	UIESMAuthorized bool     `json:"ui_esm_authorized"`
	AssetsVersion   string   `json:"assets_version,omitempty"`
	TrustLevel      string   `json:"trust_level"`
	GrantStatus     string   `json:"grant_status"`
	Permissions     []string `json:"permissions"`
	GrantedPerms    []string `json:"granted_permissions"`
}

// GetPluginMemberView 严格按 Fail-Closed 校验目标插件是否允许普通成员挂载前端界面：
// 必须同时满足 StateRunning && enabled、已声明并获授 ui:esm、且当前运行态 sidebarNav 含 permission=="user"（非 system 分组）。
func (m *Manager) GetPluginMemberView(pluginID string) *PluginMemberView {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil
	}
	mp.mu.RLock()
	state := mp.state
	enabled := mp.enabled
	sidebarNav := append([]pluginsdk.SidebarNavItem(nil), mp.sidebarNav...)
	mp.mu.RUnlock()

	if state != StateRunning || !enabled {
		return nil
	}
	allowsMember := false
	for _, nav := range sidebarNav {
		if strings.EqualFold(strings.TrimSpace(nav.Permission), "user") &&
			!strings.EqualFold(strings.TrimSpace(nav.Section), "system") {
			allowsMember = true
			break
		}
	}
	if !allowsMember {
		return nil
	}

	d := m.buildPluginDetail(mp)
	if !d.UIESMAuthorized || (d.ESMEntry == "" && d.IframeEntry == "") {
		return nil
	}
	return &PluginMemberView{
		ID:              d.ID,
		Name:            d.Name,
		Description:     d.Description,
		Version:         d.Version,
		Enabled:         true,
		Running:         true,
		Health:          "healthy",
		State:           string(StateRunning),
		RenderMode:      d.RenderMode,
		ESMEntry:        d.ESMEntry,
		ESMCSS:          d.ESMCSS,
		IframeEntry:     d.IframeEntry,
		MountProtocol:   d.MountProtocol,
		UIESMAuthorized: true,
		AssetsVersion:   d.AssetsVersion,
		TrustLevel:      d.TrustLevel,
		GrantStatus:     "granted",
		Permissions:     []string{pluginsdk.PermUIESM},
		GrantedPerms:    []string{pluginsdk.PermUIESM},
	}
}

// ListPluginDetails 返回包含信任等级、授权状态、依赖缺失、资产版本指纹、工作流/MCP 声明与备份在内的完整详情列表。
func (m *Manager) ListPluginDetails() []PluginDetail {
	m.mu.RLock()
	list := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		list = append(list, mp)
	}
	m.mu.RUnlock()

	out := make([]PluginDetail, 0, len(list))
	for _, mp := range list {
		out = append(out, m.buildPluginDetail(mp))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// resolvePluginIcon 只对外暴露真实可用的插件图标：远程/data URI 原样返回；本地相对路径仅在插件目录内确有该文件时返回，
// 否则回退到约定的 icon.png（存在时）或空串，避免前端为 manifest 声明但未随包分发的图标发起必然 404 的请求。
func resolvePluginIcon(pluginDir, icon string) string {
	icon = strings.TrimSpace(icon)
	lower := strings.ToLower(icon)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:image/") {
		return icon
	}
	localAssetExists := func(rel string) bool {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+rel)), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
			return false
		}
		st, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(clean)))
		return err == nil && !st.IsDir()
	}
	if icon != "" && localAssetExists(icon) {
		return icon
	}
	if localAssetExists("icon.png") {
		return "icon.png"
	}
	return ""
}

// isSafeUnprivilegedIconAsset 判断目标文件是否精确为该插件在未获 ui:esm 授权时仍可只读展示的卡片光栅图标。
// 严格白名单纯光栅图片格式（排除 SVG/HTML/JS/CSS 等一切主动内容），且必须精确匹配 resolvePluginIcon 结果。
func isSafeUnprivilegedIconAsset(baseReal, manifestIcon, realFile string) bool {
	switch strings.ToLower(filepath.Ext(realFile)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".ico":
	default:
		return false
	}
	resolved := strings.TrimSpace(resolvePluginIcon(baseReal, manifestIcon))
	if resolved == "" {
		return false
	}
	lower := strings.ToLower(resolved)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") {
		return false
	}
	cleanIcon := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+resolved)), "/")
	if cleanIcon == "" || cleanIcon == "." || strings.HasPrefix(cleanIcon, "..") {
		return false
	}
	iconReal, err := filepath.EvalSymlinks(filepath.Join(baseReal, filepath.FromSlash(cleanIcon)))
	if err != nil {
		return false
	}
	return iconReal == realFile
}

func (m *Manager) buildPluginDetail(mp *managedPlugin) PluginDetail {
	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	enabled := mp.enabled
	grants := mp.grants
	meta := mp.meta
	missingBins := append([]string(nil), mp.missingBinaries...)
	sidebarNav := append([]pluginsdk.SidebarNavItem(nil), mp.sidebarNav...)
	cronJobs := append([]pluginsdk.CronJobSpec(nil), mp.cronJobs...)
	crashes := mp.consecutiveCrashes
	lastErr := mp.lastError
	mp.mu.RUnlock()

	hasESM, esmEntry, esmCSS, iframeEntry, assetsVer, icon := resolvePluginAssetsCached(mp)
	uiESMAuthorized := manifest.HasPermission(pluginsdk.PermUIESM) && isPermissionInRecord(grants, pluginsdk.PermUIESM)
	rawHasCustomUI := (hasESM || iframeEntry != "" || manifest.HasCustomDashboardWidget()) && manifest.UI.Mode != pluginsdk.RenderModeJSONSchema
	if !rawHasCustomUI && manifest.HasCustomDashboardWidget() {
		rawHasCustomUI = true
	}
	uiESMBlocked := false
	if !uiESMAuthorized {
		hasESM = false
		esmEntry = ""
		esmCSS = ""
		iframeEntry = ""
		uiESMBlocked = rawHasCustomUI
	}
	trustLevel := meta.TrustLevel
	if shouldPromoteBuiltinOfficialMeta(manifest.ID, &meta) {
		trustLevel = pluginsdk.TrustLevelOfficial
	} else if trustLevel == "" {
		if isBuiltinOfficialPlugin(manifest.ID) {
			trustLevel = pluginsdk.TrustLevelOfficial
		} else {
			trustLevel = pluginsdk.TrustLevelCommunity
		}
	}
	mountProtocol := manifest.UI.MountProtocol
	if mountProtocol == "" {
		if trustLevel == pluginsdk.TrustLevelCommunity {
			mountProtocol = pluginsdk.MountProtocolIframe
		} else if isBuiltinOfficialPlugin(manifest.ID) {
			mountProtocol = pluginsdk.MountProtocolLegacyReact
		} else {
			mountProtocol = pluginsdk.MountProtocolMount
		}
	}

	grantStatus, grantedPerms, pendingPerms := computeGrantState(manifest, grants)
	backups, _ := m.ListBackups(manifest.ID)
	backupVersions := make([]string, 0, len(backups))
	for _, b := range backups {
		backupVersions = append(backupVersions, b.Version)
	}
	var wfRefs []WorkflowReference
	if m.caps.WorkflowRefs != nil {
		wfRefs, _ = m.caps.WorkflowRefs.FindPluginWorkflowRefs(context.Background(), manifest.ID)
	}

	detailWidgets := manifest.EffectiveDashboardWidgets()
	if !uiESMAuthorized && len(detailWidgets) > 0 {
		for i := range detailWidgets {
			if detailWidgets[i].Mode == pluginsdk.DashboardWidgetModeESM {
				detailWidgets[i].Entry = ""
				detailWidgets[i].ESMEntry = ""
				detailWidgets[i].ESMCSS = ""
				detailWidgets[i].IframeEntry = ""
			}
		}
	}

	// 在已释放 mp.mu 之后读取命名空间配置修订版本，严格遵守锁序约束（opLock -> configState.mu -> mp.mu）。
	cfgRev := m.configRevision(manifest.StorageNamespace)

	return PluginDetail{
		PluginInfo: domain.PluginInfo{
			ID:               manifest.ID,
			Name:             manifest.Name,
			Version:          manifest.Version,
			Description:      manifest.Description,
			State:            state,
			Permissions:      append([]string(nil), manifest.Permissions...),
			HasESMUI:         hasESM,
			ESMEntry:         esmEntry,
			StorageNamespace: manifest.StorageNamespace,
		},
		APIVersion:         manifest.APIVersion,
		Runtime:            manifest.Runtime,
		Author:             manifest.Author,
		AuthorURL:          manifest.AuthorURL,
		Icon:               icon,
		Label:              manifest.Label,
		Order:              manifest.Order,
		AuthLevel:          manifest.AuthLevel,
		Enabled:            enabled,
		RenderMode:         manifest.UI.Mode,
		ESMCSS:             esmCSS,
		IframeEntry:        iframeEntry,
		MountProtocol:      mountProtocol,
		UIESMAuthorized:    uiESMAuthorized,
		UIESMBlocked:       uiESMBlocked,
		AssetsVersion:      assetsVer,
		TrustLevel:         trustLevel,
		Publisher:          meta.Publisher,
		RegistryID:         meta.RegistryID,
		GrantStatus:        grantStatus,
		GrantedPermissions: grantedPerms,
		PendingPermissions: pendingPerms,
		MissingBinaries:    missingBins,
		BackupVersions:     backupVersions,
		CanRollback:        len(backups) > 0,
		Backups:            backups,
		WorkflowRefs:       wfRefs,
		HTTPProxy:          manifest.HTTPProxy,
		ActionRoutes:       append([]pluginsdk.ActionRouteSpec(nil), manifest.ActionRoutes...),
		Hooks:              append([]string(nil), manifest.Hooks...),
		Events:             append([]string(nil), manifest.Events...),
		Exports:            append([]string(nil), manifest.Exports...),
		WorkflowActions:    append([]pluginsdk.WorkflowActionSpec(nil), manifest.WorkflowActions...),
		MCPTools:           append([]pluginsdk.MCPToolSpec(nil), manifest.MCPTools...),
		SidebarNav:         sidebarNav,
		DashboardWidgets:   detailWidgets,
		CronJobs:           cronJobs,
		ConsecutiveCrashes: crashes,
		LastError:          lastErr,
		ConfigRevision:     strconv.FormatUint(cfgRev, 10),
	}
}

// GetSidebarNav 聚合已启用运行中插件声明的侧栏导航项（纯内存读取，非超管自动过滤 admin/manage 与 system 分组）。
func (m *Manager) GetSidebarNav(isSuperuser bool) []SidebarNavEntry {
	snaps := m.listPluginRuntimeSnapshots()
	var items []SidebarNavEntry
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled {
			continue
		}
		for _, nav := range s.sidebarNav {
			if !isSuperuser && (nav.Permission == "admin" || nav.Permission == "manage" || nav.Section == "system") {
				continue
			}
			items = append(items, SidebarNavEntry{
				PluginID:       s.id,
				SidebarNavItem: nav,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Order != items[j].Order {
			return items[i].Order < items[j].Order
		}
		return items[i].PluginID < items[j].PluginID
	})
	return items
}

// ---------------- L3 工作流与 L4 MCP 生态挂点 ----------------

// ListWorkflowActions 返回全部已安装插件声明的工作流自定义动作（纯内存读取，节点类型：plugin.<ID>.<ActionID>）。
func (m *Manager) ListWorkflowActions() []RegisteredWorkflowAction {
	snaps := m.listPluginRuntimeSnapshots()
	var out []RegisteredWorkflowAction
	for _, s := range snaps {
		for _, spec := range s.workflowActions {
			out = append(out, RegisteredWorkflowAction{
				Type:       "plugin." + s.id + "." + spec.ID,
				PluginID:   s.id,
				PluginName: s.name,
				Running:    s.state == StateRunning,
				Enabled:    s.state == StateRunning && s.enabled,
				Spec:       spec,
			})
		}
	}
	return out
}

// InvokeWorkflowAction 执行插件声明的工作流动作；若插件未安装或未启用，返回明确错误「插件 X 未启用」。
func (m *Manager) InvokeWorkflowAction(ctx context.Context, pluginID, actionID string, params map[string]any, wfCtx map[string]any) (map[string]any, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("插件 %s 未启用", pluginID)
	}
	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	enabled := mp.enabled
	mp.mu.RUnlock()

	if state != StateRunning || !enabled {
		return nil, fmt.Errorf("插件 %s 未启用", manifest.ID)
	}
	var matched *pluginsdk.WorkflowActionSpec
	for i := range manifest.WorkflowActions {
		if manifest.WorkflowActions[i].ID == actionID {
			matched = &manifest.WorkflowActions[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("插件 %s 未注册工作流动作 %s", manifest.ID, actionID)
	}
	body, err := json.Marshal(map[string]any{
		"action_id": actionID,
		"params":    params,
		"context":   wfCtx,
	})
	if err != nil {
		return nil, err
	}
	status, respRaw, _, err := m.InvokeAction(ctx, manifest.ID, matched.Action, http.MethodPost, body, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("插件工作流动作返回 HTTP %d: %s", status, strings.TrimSpace(string(respRaw)))
	}
	var out map[string]any
	if len(respRaw) > 0 && json.Unmarshal(respRaw, &out) == nil {
		if okVal, exists := out["success"]; exists {
			if okBool, isBool := okVal.(bool); isBool && !okBool {
				msg, _ := out["message"].(string)
				if msg == "" {
					msg = "插件工作流动作执行失败"
				}
				return out, errors.New(msg)
			}
		}
		return out, nil
	}
	return map[string]any{"raw": string(respRaw)}, nil
}

// ListMCPTools 返回全部已运行插件声明的 MCP 工具列表（纯内存读取，名称严格符合 [a-zA-Z0-9_-] 且 ≤ 64 字符）。
func (m *Manager) ListMCPTools() []RegisteredMCPTool {
	snaps := m.listPluginRuntimeSnapshots()
	var out []RegisteredMCPTool
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled {
			continue
		}
		fullyGranted := s.grantStatus == GrantStatusGranted
		for _, spec := range s.mcpTools {
			out = append(out, RegisteredMCPTool{
				FullName:       pluginsdk.FormatMCPToolName(s.id, spec.Name),
				PluginID:       s.id,
				PluginName:     s.name,
				Running:        true,
				Enabled:        true,
				ReadOnly:       spec.ReadOnly,
				AllowedForUser: spec.ReadOnly && fullyGranted,
				Spec:           spec,
			})
		}
	}
	return out
}

// InvokeMCPTool 执行插件声明的 MCP 工具。
func (m *Manager) InvokeMCPTool(ctx context.Context, pluginID, toolName string, args map[string]any, actor ProxyActor) (any, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("插件 %s 未运行", pluginID)
	}
	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	enabled := mp.enabled
	mp.mu.RUnlock()

	if state != StateRunning || !enabled {
		return nil, fmt.Errorf("插件 %s 未启用", manifest.ID)
	}
	var matched *pluginsdk.MCPToolSpec
	for i := range manifest.MCPTools {
		if manifest.MCPTools[i].Name == toolName {
			matched = &manifest.MCPTools[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("插件 %s 未声明 MCP 工具 %s", manifest.ID, toolName)
	}
	body, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	callCtx := WithActionContext(ctx, ActionContext{
		Actor:       actor.Username,
		Role:        actor.Role,
		IsSuperuser: actor.IsSuperuser,
		TraceID:     actor.TraceID,
	})
	status, respRaw, _, err := m.InvokeAction(callCtx, manifest.ID, matched.Action, http.MethodPost, body, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("插件 MCP 工具返回 HTTP %d: %s", status, strings.TrimSpace(string(respRaw)))
	}
	var parsed any
	if len(respRaw) > 0 && json.Unmarshal(respRaw, &parsed) == nil {
		return parsed, nil
	}
	return string(respRaw), nil
}

// ---------------- 同步拦截 Hook（800ms 硬超时熔断）与事件同步派发 ----------------

// InvokeAuthIntercept 实现 domain.PluginHookInvoker：超管无条件跳过，800ms 硬超时自动放行。
func (m *Manager) InvokeAuthIntercept(ctx context.Context, username string, isSuperuser bool, clientIP string, extra map[string]any) domain.HookDecision {
	if isSuperuser || strings.TrimSpace(username) == m.cfg.Superuser {
		return domain.HookDecision{Allow: true}
	}

	targets := m.runningHookPlugins(pluginsdk.HookAuthIntercept)
	channel := ""
	service := ""
	if extra != nil {
		if v, ok := extra["channel"].(string); ok {
			channel = v
		}
		if v, ok := extra["service"].(string); ok {
			service = v
		}
	}

	req := pluginsdk.AuthInterceptRequest{
		Username:    username,
		Channel:     channel,
		Service:     service,
		ClientIP:    clientIP,
		IsSuperuser: false,
		Extra:       extra,
	}

	var anyTimedOut bool
	var firstTimedOutPluginID string
	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, m.cfg.HookTimeout)
		var resp pluginsdk.HookResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/auth", req, &resp)
		cancel()

		if err != nil {
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
			m.logHost("WARN", "plugin:"+pid, "AuthIntercept Hook 超时或异常，跳过当前插件并继续评估后续拦截器", map[string]any{
				"timed_out": timedOut,
				"error":     err.Error(),
			})
			if timedOut && !anyTimedOut {
				anyTimedOut = true
				firstTimedOutPluginID = pid
			}
			continue
		}
		if !resp.Allow {
			return domain.HookDecision{
				Allow:           false,
				Reason:          resp.Reason,
				ModifiedPayload: resp.ModifiedPayload,
				PluginID:        pid,
			}
		}
	}
	return domain.HookDecision{
		Allow:    true,
		TimedOut: anyTimedOut,
		PluginID: firstTimedOutPluginID,
	}
}

// InvokeSubscribeIntercept 实现 domain.PluginHookInvoker：超管无条件跳过，800ms 硬超时自动放行。
func (m *Manager) InvokeSubscribeIntercept(ctx context.Context, username string, isSuperuser bool, payload map[string]any) domain.HookDecision {
	if isSuperuser || strings.TrimSpace(username) == m.cfg.Superuser {
		return domain.HookDecision{Allow: true}
	}

	targets := m.runningHookPlugins(pluginsdk.HookSubscribeIntercept)
	req := pluginsdk.SubscribeInterceptRequest{
		Username:    username,
		IsSuperuser: false,
		Payload:     payload,
	}
	if payload != nil {
		if mi, ok := payload["mediainfo"].(map[string]any); ok {
			req.MediaInfo = mi
		}
		if eg, ok := payload["episode_group"].(string); ok {
			req.EpisodeGrp = eg
		}
		switch sv := payload["season"].(type) {
		case int:
			s := sv
			req.Season = &s
		case float64:
			s := int(sv)
			req.Season = &s
		}
	}

	var anyTimedOut bool
	var firstTimedOutPluginID string
	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, m.cfg.HookTimeout)
		var resp pluginsdk.HookResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/subscribe", req, &resp)
		cancel()

		if err != nil {
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
			m.logHost("WARN", "plugin:"+pid, "SubscribeIntercept Hook 超时或异常，跳过当前插件并继续评估后续拦截器", map[string]any{
				"timed_out": timedOut,
				"error":     err.Error(),
			})
			if timedOut && !anyTimedOut {
				anyTimedOut = true
				firstTimedOutPluginID = pid
			}
			continue
		}
		if !resp.Allow {
			return domain.HookDecision{
				Allow:           false,
				Reason:          resp.Reason,
				ModifiedPayload: resp.ModifiedPayload,
				PluginID:        pid,
			}
		}
	}
	return domain.HookDecision{
		Allow:    true,
		TimedOut: anyTimedOut,
		PluginID: firstTimedOutPluginID,
	}
}

// InvokeTransferRename 实现 domain.TransferRenameHookInvoker：按 manifest.Order 升序依次调用
// 全部声明了 transfer.rename Hook 的运行中插件，支持链式叠加 updated_str/rename_dict，单插件 800ms 硬超时自动熔断跳过。
func (m *Manager) InvokeTransferRename(ctx context.Context, in domain.TransferRenameHookInput) domain.TransferRenameHookResult {
	if m == nil || strings.TrimSpace(in.RenderStr) == "" {
		return domain.TransferRenameHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookTransferRename)
	if len(targets) == 0 {
		return domain.TransferRenameHookResult{}
	}
	// 按 manifest.Order 升序、同序按 ID 稳定排序，确保多插件链式执行确定性
	sort.SliceStable(targets, func(i, j int) bool {
		mi := targets[i].getManifest()
		mj := targets[j].getManifest()
		if mi.Order != mj.Order {
			return mi.Order < mj.Order
		}
		return mi.ID < mj.ID
	})

	curDict := make(map[string]any, len(in.RenameDict))
	for k, v := range in.RenameDict {
		if strings.HasPrefix(k, "_") {
			continue
		}
		curDict[k] = v
	}
	state := domain.TransferRenameHookResult{}
	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}
		req := pluginsdk.TransferRenameRequest{
			TemplateString: in.TemplateString,
			RenameDict:     curDict,
			RenderStr:      in.RenderStr,
			Updated:        state.Updated,
			UpdatedStr:     state.UpdatedStr,
			Source:         state.Source,
			Category:       in.Category,
			TMDBID:         in.TMDBID,
			MediaType:      in.MediaType,
			DryRun:         in.DryRun,
			Stage:          in.Stage,
		}
		hCtx, cancel := context.WithTimeout(ctx, m.cfg.HookTimeout)
		var resp pluginsdk.TransferRenameResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/transfer-rename", req, &resp)
		cancel()
		if err != nil {
			var httpErr *pluginHTTPStatusError
			if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
				m.logHost("WARN", "plugin:"+pid, "插件未实现 /_internal/hook/transfer-rename 端点（请检查插件 SDK 版本或路由注册）", map[string]any{
					"status_code": httpErr.StatusCode,
					"error":       err.Error(),
				})
				continue
			}
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
			m.logHost("WARN", "plugin:"+pid, "TransferRename Hook 超时或异常，熔断跳过该插件", map[string]any{
				"timed_out": timedOut,
				"error":     err.Error(),
			})
			continue
		}
		if len(resp.RenameDict) > 0 {
			for k, v := range resp.RenameDict {
				if !strings.HasPrefix(k, "_") {
					curDict[k] = v
				}
			}
		}
		if resp.Updated && strings.TrimSpace(resp.UpdatedStr) != "" {
			state.Updated = true
			state.UpdatedStr = strings.TrimSpace(resp.UpdatedStr)
			if strings.TrimSpace(resp.Source) != "" {
				state.Source = strings.TrimSpace(resp.Source)
			} else {
				state.Source = pid
			}
		}
	}
	return state
}

const (
	episodeRemapBatchLimit      = 200
	episodeRemapMinBatchTimeout = 2 * time.Second
)

var _ domain.EpisodeRemapHookInvoker = (*Manager)(nil)

// InvokeEpisodeRemap 实现 domain.EpisodeRemapHookInvoker：
// - 无运行中声明 episode.remap 的插件时 O(1) 零开销返回；
// - 按 manifest.Order 升序、同序按 ID 稳定排序依次链式执行，上游插件修正后的季集自动透传给下一插件；
// - 单次请求最多 200 条自动分片，单批执行 max(HookTimeout, 2s) 且尊重上游 ctx 的超时熔断，单插件异常或 404 绝不阻塞主流程。
func (m *Manager) InvokeEpisodeRemap(ctx context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	if m == nil || len(in.Items) == 0 {
		return domain.EpisodeRemapHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookEpisodeRemap)
	if len(targets) == 0 {
		return domain.EpisodeRemapHookResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sort.SliceStable(targets, func(i, j int) bool {
		mi := targets[i].getManifest()
		mj := targets[j].getManifest()
		if mi.Order != mj.Order {
			return mi.Order < mj.Order
		}
		return mi.ID < mj.ID
	})

	curItems := make([]domain.EpisodeRemapItemInput, len(in.Items))
	indexToPos := make(map[int]int, len(in.Items))
	for i, it := range in.Items {
		curItems[i] = cloneDomainEpisodeRemapInput(it)
		indexToPos[it.Index] = i
	}

	batchTimeout := m.cfg.HookTimeout
	if batchTimeout < episodeRemapMinBatchTimeout {
		batchTimeout = episodeRemapMinBatchTimeout
	}
	scene := strings.TrimSpace(in.Scene)
	if scene == "" {
		scene = "search"
	}

	resultsByPos := make(map[int]domain.EpisodeRemapItemResult)
	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		for start := 0; start < len(curItems); start += episodeRemapBatchLimit {
			if ctx.Err() != nil {
				break
			}
			end := start + episodeRemapBatchLimit
			if end > len(curItems) {
				end = len(curItems)
			}
			sdkItems := make([]pluginsdk.EpisodeRemapItem, 0, end-start)
			for _, it := range curItems[start:end] {
				sdkItems = append(sdkItems, toSDKEpisodeRemapItem(it))
			}
			req := pluginsdk.EpisodeRemapRequest{
				Scene: scene,
				Items: sdkItems,
			}

			hCtx, cancel := context.WithTimeout(ctx, batchTimeout)
			var resp pluginsdk.EpisodeRemapResponse
			err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/episode-remap", req, &resp)
			cancel()

			if err != nil {
				var httpErr *pluginHTTPStatusError
				if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
					m.logHost("WARN", "plugin:"+pid, "插件未实现 /_internal/hook/episode-remap 端点（请检查插件 SDK 版本或路由注册）", map[string]any{
						"scene":       scene,
						"batch_size":  len(sdkItems),
						"status_code": httpErr.StatusCode,
						"error":       err.Error(),
					})
					break
				}
				timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
				m.logHost("WARN", "plugin:"+pid, "EpisodeRemap Hook 超时或异常，熔断跳过该插件", map[string]any{
					"scene":      scene,
					"batch_size": len(sdkItems),
					"timed_out":  timedOut,
					"error":      err.Error(),
				})
				break
			}

			for _, r := range resp.Results {
				pos, ok := indexToPos[r.Index]
				if !ok || !r.Updated {
					continue
				}
				domRes := fromSDKEpisodeRemapResult(r, pid)
				norm, valid := domain.NormalizeEpisodeRemapResult(domRes)
				if !valid {
					continue
				}
				if prev, has := resultsByPos[pos]; has {
					norm = domain.MergeEpisodeRemapResult(prev, norm)
				}
				resultsByPos[pos] = norm
				curItems[pos] = domain.ApplyEpisodeRemapResultToInput(curItems[pos], norm)
			}
		}
	}

	if len(resultsByPos) == 0 {
		return domain.EpisodeRemapHookResult{}
	}
	out := make([]domain.EpisodeRemapItemResult, 0, len(resultsByPos))
	for i := range curItems {
		if res, ok := resultsByPos[i]; ok {
			out = append(out, res)
		}
	}
	return domain.EpisodeRemapHookResult{Results: out}
}

func cloneDomainEpisodeRemapInput(in domain.EpisodeRemapItemInput) domain.EpisodeRemapItemInput {
	out := in
	if in.TargetSeason != nil {
		v := *in.TargetSeason
		out.TargetSeason = &v
	}
	if in.BeginSeason != nil {
		v := *in.BeginSeason
		out.BeginSeason = &v
	}
	if in.EndSeason != nil {
		v := *in.EndSeason
		out.EndSeason = &v
	}
	if len(in.SeasonList) > 0 {
		out.SeasonList = append([]int(nil), in.SeasonList...)
	}
	if in.BeginEpisode != nil {
		v := *in.BeginEpisode
		out.BeginEpisode = &v
	}
	if in.EndEpisode != nil {
		v := *in.EndEpisode
		out.EndEpisode = &v
	}
	if len(in.EpisodeList) > 0 {
		out.EpisodeList = append([]int(nil), in.EpisodeList...)
	}
	return out
}

func toSDKEpisodeRemapItem(in domain.EpisodeRemapItemInput) pluginsdk.EpisodeRemapItem {
	return pluginsdk.EpisodeRemapItem{
		Index:        in.Index,
		Title:        in.Title,
		Subtitle:     in.Subtitle,
		Path:         in.Path,
		MediaType:    in.MediaType,
		TMDBID:       in.TMDBID,
		TVDBID:       in.TVDBID,
		IMDBID:       in.IMDBID,
		DoubanID:     in.DoubanID,
		BangumiID:    in.BangumiID,
		MediaTitle:   in.MediaTitle,
		Year:         in.Year,
		SubscribeID:  in.SubscribeID,
		TargetSeason: in.TargetSeason,
		EpisodeGroup: in.EpisodeGroup,
		PublishTime:  in.PublishTime,
		BeginSeason:  in.BeginSeason,
		EndSeason:    in.EndSeason,
		SeasonList:   in.SeasonList,
		BeginEpisode: in.BeginEpisode,
		EndEpisode:   in.EndEpisode,
		EpisodeList:  in.EpisodeList,
		TotalEpisode: in.TotalEpisode,
	}
}

func fromSDKEpisodeRemapResult(in pluginsdk.EpisodeRemapResult, pluginID string) domain.EpisodeRemapItemResult {
	src := strings.TrimSpace(in.Source)
	if src == "" {
		src = pluginID
	}
	var segs []domain.EpisodeRemapSegment
	if len(in.Segments) > 0 {
		segs = make([]domain.EpisodeRemapSegment, 0, len(in.Segments))
		for _, s := range in.Segments {
			segs = append(segs, domain.EpisodeRemapSegment{
				Season:   s.Season,
				Episodes: append([]int(nil), s.Episodes...),
			})
		}
	}
	return domain.EpisodeRemapItemResult{
		Index:        in.Index,
		Updated:      in.Updated,
		Source:       src,
		BeginSeason:  in.BeginSeason,
		EndSeason:    in.EndSeason,
		SeasonList:   append([]int(nil), in.SeasonList...),
		BeginEpisode: in.BeginEpisode,
		EndEpisode:   in.EndEpisode,
		EpisodeList:  append([]int(nil), in.EpisodeList...),
		TotalEpisode: in.TotalEpisode,
		Segments:     segs,
		Skip:         in.Skip,
	}
}

// DispatchEvent 向声明订阅了对应事件（hooks 或 events）的运行中插件同步投递事件（带单调 seq 与 2s 超时）。
func (m *Manager) DispatchEvent(ctx context.Context, ev pluginsdk.PluginEvent) {
	if ev.Seq == 0 {
		ev.Seq = m.eventSeq.Add(1)
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	targets := m.runningEventPlugins(ev.Type)
	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		evCtx, cancel := context.WithTimeout(ctx, EventDeliveryTimeout)
		err := callPluginJSON(evCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/event", ev, nil)
		cancel()
		if err != nil {
			m.logHost("WARN", "plugin:"+pid, "派发插件事件失败", map[string]any{
				"event_type": ev.Type,
				"error":      err.Error(),
			})
		}
	}
}

// GetPluginUISchema 实现 domain.PluginHostGateway，拉取插件最新声明式 JSON UI Schema。
func (m *Manager) GetPluginUISchema(ctx context.Context, pluginID string) (map[string]any, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("未找到插件: %s", pluginID)
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	manifest := mp.manifest
	mp.mu.RUnlock()

	uiESMAuthorized := m.hasUIESMAccess(mp)
	if state != StateRunning || rt == nil || rt.Client() == nil {
		renderMode := manifest.UI.Mode
		if !uiESMAuthorized && renderMode != pluginsdk.RenderModeJSONSchema {
			renderMode = pluginsdk.RenderModeJSONSchema
		}
		return map[string]any{
			"schema_version":    pluginsdk.UISchemaVersion,
			"plugin_id":         manifest.ID,
			"title":             manifest.Name,
			"subtitle":          manifest.Description,
			"render_mode":       renderMode,
			"ui_esm_authorized": uiESMAuthorized,
			"state":             state,
		}, nil
	}

	callCtx, cancel := withDefaultTimeout(ctx, DefaultInternalCallTimeout)
	defer cancel()
	var schema map[string]any
	if err := callPluginJSON(callCtx, rt.Client(), rt.Token(), http.MethodGet, "/_internal/ui-schema", nil, &schema); err != nil {
		return nil, err
	}
	if schema != nil {
		// 强制对齐 plugin_id 为宿主清单真值，防止插件伪造跨插件标识
		schema["plugin_id"] = manifest.ID
		if !uiESMAuthorized {
			// Fail-Closed：未获 ui:esm 授权时剥离插件在声明式 Schema 中私自注入的任何前端脚本/iframe 入口
			delete(schema, "esm_entry")
			delete(schema, "esm_css")
			delete(schema, "iframe_entry")
			delete(schema, "mount_protocol")
			if rm, ok := schema["render_mode"].(string); ok {
				switch strings.ToLower(strings.TrimSpace(rm)) {
				case pluginsdk.RenderModeESM, pluginsdk.RenderModeHybrid:
					schema["render_mode"] = pluginsdk.RenderModeJSONSchema
				}
			}
			schema["ui_esm_authorized"] = false
		}
		// 覆盖全部声明式 Schema 返回路径（正常声明式与降级声明式）：Fail-Closed 校验并剥离越界动作字段
		if stripped := sanitizePluginUISchema(manifest.ID, schema); stripped > 0 {
			m.logHost("WARN", "plugin:"+manifest.ID, "声明式 UI Schema 包含越界动作路径，已 Fail-Closed 剥离", map[string]any{
				"stripped_actions": stripped,
			})
		}
	}
	return schema, nil
}

// SanitizeDeclarativeActionPath 校验声明式 UI Schema 中的动作路径，严格约束在当前插件命名空间内：
// - 允许本插件相对动作路径（支持合法 query，如 /config?format=schema、config/get）；
// - 允许本插件完整动作路径 /api/v1/plugin/<id>/action/<rel>（归一化为 /<rel>[?query]）；
// - 允许本插件完整代理路径 /api/v1/plugin/proxy/<id>/<rel>；
// - 严格拒绝任意宿主 /api/*、跨插件路径、协议 URL、// 协议相对 URL、# hash、编码穿越及 _internal/_proxy 内部端点。
func SanitizeDeclarativeActionPath(pluginID, raw string) (string, error) {
	pid := strings.TrimSpace(pluginID)
	if pid == "" || pid == "." || pid == ".." || strings.ContainsAny(pid, "/\\?#\x00\r\n") {
		return "", errors.New("非法的插件标识")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("插件声明式动作路径不能为空")
	}
	if strings.HasPrefix(trimmed, "//") || strings.ContainsAny(trimmed, "\\#\x00\r\n") {
		return "", errors.New("插件声明式动作越界：包含禁止前缀或字符")
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", errors.New("插件声明式动作越界：包含控制字符")
		}
	}
	if hasURLSchemePrefix(trimmed) {
		return "", errors.New("插件声明式动作越界：禁止使用外站或协议 URL")
	}

	pathPart := trimmed
	queryPart := ""
	if qIdx := strings.IndexByte(trimmed, '?'); qIdx >= 0 {
		pathPart = trimmed[:qIdx]
		queryPart = trimmed[qIdx:]
	}
	if pathPart == "" {
		return "", errors.New("插件声明式动作越界：缺少路径段")
	}

	escapedID := url.PathEscape(pid)
	if strings.HasPrefix(strings.ToLower(pathPart), "/api/") {
		// 1. 本插件 proxy 命名空间：/api/v1/plugin/proxy/<id>[/<sub...>]
		proxyPrefixes := []string{
			"/api/v1/plugin/proxy/" + escapedID,
			"/api/v1/plugin/proxy/" + pid,
		}
		if sub, matched := matchPluginScopedPrefix(pathPart, proxyPrefixes); matched {
			cleanSub, err := SanitizePluginActionPath(sub)
			if err != nil {
				return "", fmt.Errorf("插件声明式代理动作越界: %w", err)
			}
			if cleanSub == "/" {
				return "/api/v1/plugin/proxy/" + escapedID + queryPart, nil
			}
			return "/api/v1/plugin/proxy/" + escapedID + cleanSub + queryPart, nil
		}

		// 2. 本插件 action 命名空间：/api/v1/plugin/<id>/action/<sub...>
		actionPrefixes := []string{
			"/api/v1/plugin/" + escapedID + "/action",
			"/api/v1/plugin/" + pid + "/action",
		}
		if sub, matched := matchPluginScopedPrefix(pathPart, actionPrefixes); matched {
			cleanSub, err := SanitizePluginActionPath(sub)
			if err != nil || cleanSub == "/" {
				return "", errors.New("插件声明式动作越界：缺少合法动作子路径")
			}
			return cleanSub + queryPart, nil
		}

		return "", errors.New("插件声明式动作越界：禁止访问非本插件命名空间接口")
	}

	cleanSub, err := SanitizePluginActionPath(pathPart)
	if err != nil || cleanSub == "/" {
		return "", errors.New("插件声明式动作越界：非法的相对动作路径")
	}
	return cleanSub + queryPart, nil
}

func hasURLSchemePrefix(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func matchPluginScopedPrefix(pathPart string, prefixes []string) (string, bool) {
	for _, prefix := range prefixes {
		if pathPart == prefix {
			return "", true
		}
		if strings.HasPrefix(pathPart, prefix+"/") {
			return pathPart[len(prefix):], true
		}
	}
	return "", false
}

// sanitizePluginUISchema 递归清洗声明式 UI Schema 中的所有动作字段（data_action、submit_action、actions[].action、
// header_actions[].action 及嵌套组件中的同名动作字段），对越界动作执行 Fail-Closed 剥离。
func sanitizePluginUISchema(pluginID string, schema map[string]any) int {
	if schema == nil {
		return 0
	}
	return sanitizeUISchemaNode(pluginID, schema, false)
}

func sanitizeUISchemaNode(pluginID string, node any, isActionList bool) int {
	stripped := 0
	switch v := node.(type) {
	case map[string]any:
		for _, field := range []string{"data_action", "submit_action", "action"} {
			rawVal, exists := v[field]
			if !exists || rawVal == nil {
				continue
			}
			strVal, ok := rawVal.(string)
			if !ok {
				delete(v, field)
				if field == "submit_action" {
					delete(v, "submit_method")
				}
				stripped++
				continue
			}
			if strings.TrimSpace(strVal) == "" {
				delete(v, field)
				if field == "submit_action" {
					delete(v, "submit_method")
				}
				continue
			}
			clean, err := SanitizeDeclarativeActionPath(pluginID, strVal)
			if err != nil {
				delete(v, field)
				if field == "submit_action" {
					delete(v, "submit_method")
				}
				stripped++
				continue
			}
			v[field] = clean
		}

		for k, child := range v {
			// 表格展示行（rows）与选项列表（options）属于纯展示数据而非动作定义，跳过避免误杀同名业务列
			if k == "rows" || k == "options" {
				continue
			}
			if k == "actions" || k == "header_actions" {
				if arr, ok := child.([]any); ok {
					filtered := make([]any, 0, len(arr))
					for _, item := range arr {
						btn, ok := item.(map[string]any)
						if !ok {
							stripped++
							continue
						}
						rawAct, hasAct := btn["action"]
						strAct, isStr := rawAct.(string)
						if !hasAct || !isStr {
							stripped++
							continue
						}
						cleanAct, err := SanitizeDeclarativeActionPath(pluginID, strAct)
						if err != nil {
							stripped++
							continue
						}
						btn["action"] = cleanAct
						stripped += sanitizeUISchemaNode(pluginID, btn, false)
						filtered = append(filtered, btn)
					}
					v[k] = filtered
					continue
				}
			}
			stripped += sanitizeUISchemaNode(pluginID, child, false)
		}
	case []any:
		if isActionList {
			return stripped
		}
		for _, item := range v {
			stripped += sanitizeUISchemaNode(pluginID, item, false)
		}
	}
	return stripped
}

// SanitizePluginActionPath 严格规范化并校验插件动作路径，彻底阻断 ..、编码斜杠/反斜杠及 _internal/_proxy 穿越。
func SanitizePluginActionPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return "/", nil
	}
	if strings.ContainsAny(trimmed, "\\?#\x00\r\n") {
		return "", errors.New("非法的插件动作路径：包含禁止字符")
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", errors.New("非法的插件动作路径：包含控制字符")
		}
	}
	lowRaw := strings.ToLower(trimmed)
	if strings.Contains(lowRaw, "%2e") || strings.Contains(lowRaw, "%2f") || strings.Contains(lowRaw, "%5c") {
		return "", errors.New("非法的插件动作路径：禁止编码穿越或编码分隔符")
	}
	if unescaped, err := url.PathUnescape(trimmed); err == nil {
		if strings.ContainsAny(unescaped, "\\?#\x00\r\n") {
			return "", errors.New("非法的插件动作路径：解码后包含禁止字符")
		}
		for _, seg := range strings.Split(unescaped, "/") {
			if seg == "." || seg == ".." {
				return "", errors.New("非法的插件动作路径：禁止路径穿越段")
			}
		}
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "." || seg == ".." {
			return "", errors.New("非法的插件动作路径：禁止路径穿越段")
		}
	}
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	if !strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return "", errors.New("非法的插件动作路径")
	}
	firstSeg := strings.TrimPrefix(clean, "/")
	if idx := strings.IndexByte(firstSeg, '/'); idx >= 0 {
		firstSeg = firstSeg[:idx]
	}
	lowFirst := strings.ToLower(firstSeg)
	if lowFirst == "_internal" || lowFirst == "_proxy" {
		return "", errors.New("禁止通过动作代理访问插件内部端点")
	}
	return clean, nil
}

// InvokeAction 实现 domain.PluginHostGateway，将 /api/v1/plugin/{id}/action/* 或跨插件 RPC 透传至插件 UDS。
// allowedPluginActionForwardReqHeaders 严格限定允许从 HTTP 网关透传至插件 UDS /action/* 的入站请求头白名单。
var allowedPluginActionForwardReqHeaders = []string{
	pluginsdk.HeaderIfMatch,
	pluginsdk.HeaderConfigRevision,
	"If-None-Match",
	"Accept",
}

// allowedPluginActionForwardRespHeaders 严格限定允许从插件 UDS /action/* 透传回 HTTP 网关的响应头白名单。
var allowedPluginActionForwardRespHeaders = []string{
	pluginsdk.HeaderETag,
	pluginsdk.HeaderConfigRevision,
}

func (m *Manager) InvokeAction(ctx context.Context, pluginID, action string, method string, body []byte, query map[string]string) (int, []byte, string, error) {
	status, respBody, ct, _, err := m.InvokeActionWithHeaders(ctx, pluginID, action, method, body, query, nil)
	return status, respBody, ct, err
}

// InvokeActionWithHeaders 在保持 InvokeAction 语义与超时策略完全一致的基础上，
// 按严格白名单透传入站条件/协商头（If-Match / X-Config-Revision / If-None-Match / Accept / Content-Type），
// 并将插件返回的 ETag / X-Config-Revision 响应头与真实 HTTP 状态码（含 412）完整返回。
func (m *Manager) InvokeActionWithHeaders(ctx context.Context, pluginID, action string, method string, body []byte, query map[string]string, reqHeaders http.Header) (int, []byte, string, http.Header, error) {
	cleanAction, aerr := SanitizePluginActionPath(action)
	if aerr != nil {
		return http.StatusBadRequest, []byte(`{"success":false,"message":"非法的插件动作路径"}`), "application/json; charset=utf-8", nil, aerr
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return http.StatusNotFound, []byte(`{"success":false,"message":"插件不存在"}`), "application/json; charset=utf-8", nil, fmt.Errorf("插件不存在: %s", pluginID)
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	pid := mp.manifest.ID
	manifest := mp.manifest
	mp.mu.RUnlock()

	if state != StateRunning || rt == nil || rt.Client() == nil {
		return http.StatusServiceUnavailable, []byte(`{"success":false,"message":"插件未运行"}`), "application/json; charset=utf-8", nil, fmt.Errorf("插件 %s 当前未运行 (%s)", pid, state)
	}

	targetPath := "/action" + cleanAction
	if cleanedTarget := path.Clean(targetPath); cleanedTarget != "/action" && !strings.HasPrefix(cleanedTarget, "/action/") {
		return http.StatusBadRequest, []byte(`{"success":false,"message":"非法的插件动作路径"}`), "application/json; charset=utf-8", nil, errors.New("动作路径越界拦截")
	}
	targetURL := "http://plugin" + targetPath
	if len(query) > 0 {
		qv := url.Values{}
		for k, v := range query {
			qv.Set(k, v)
		}
		targetURL += "?" + qv.Encode()
	}

	if method == "" {
		method = http.MethodGet
	}
	callCtx, cancel := withDefaultTimeout(ctx, resolveActionTimeoutForManifest(manifest, cleanAction))
	defer cancel()

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(callCtx, method, targetURL, bodyReader)
	if err != nil {
		return http.StatusInternalServerError, nil, "", nil, err
	}
	if reqHeaders != nil {
		for _, hdr := range allowedPluginActionForwardReqHeaders {
			if val := strings.TrimSpace(reqHeaders.Get(hdr)); val != "" && !strings.ContainsAny(val, "\r\n\x00") {
				req.Header.Set(hdr, val)
			}
		}
		if ct := strings.TrimSpace(reqHeaders.Get("Content-Type")); ct != "" && !strings.ContainsAny(ct, "\r\n\x00") {
			req.Header.Set("Content-Type", ct)
		}
	}
	req.Header.Set(pluginsdk.HeaderPluginToken, rt.Token())
	req.Header.Set(pluginsdk.HeaderMPPluginToken, rt.Token())
	if len(body) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	ac := actionContextFrom(ctx)
	if ac.Actor != "" {
		req.Header.Set(pluginsdk.HeaderActor, ac.Actor)
	}
	role := strings.ToLower(strings.TrimSpace(ac.Role))
	if role == "" && (ac.Actor != "" || ac.IsSuperuser) {
		if ac.IsSuperuser {
			role = "admin"
		} else {
			role = "user"
		}
	}
	if role != "" {
		req.Header.Set(pluginsdk.HeaderRole, role)
	}
	if ac.IsSuperuser {
		req.Header.Set(pluginsdk.HeaderIsSuperuser, "true")
	} else if role != "" {
		req.Header.Set(pluginsdk.HeaderIsSuperuser, "false")
	}
	if ac.TraceID != "" {
		req.Header.Set(pluginsdk.HeaderTraceID, ac.TraceID)
	}
	if ac.CallerPlugin != "" {
		req.Header.Set(pluginsdk.HeaderCallerPlugin, ac.CallerPlugin)
	}
	if ac.CallDepth > 0 {
		req.Header.Set(pluginsdk.HeaderCallDepth, strconv.Itoa(ac.CallDepth))
	}

	resp, err := rt.Client().Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return http.StatusGatewayTimeout, []byte(`{"success":false,"message":"插件动作执行超时"}`), "application/json; charset=utf-8", nil, fmt.Errorf("插件 %s 动作 %s 执行超时: %w", pid, cleanAction, err)
		}
		return http.StatusBadGateway, []byte(`{"success":false,"message":"插件进程通信失败"}`), "application/json; charset=utf-8", nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxActionResponseBytes+1))
	if err != nil {
		return http.StatusBadGateway, nil, "", nil, err
	}
	if int64(len(respBody)) > MaxActionResponseBytes {
		limitErr := fmt.Errorf("插件 %s 动作 %s 响应体超过上限 (%d bytes)", pid, cleanAction, MaxActionResponseBytes)
		return http.StatusBadGateway, []byte(`{"success":false,"message":"插件动作响应体超过 16MiB 上限"}`), "application/json; charset=utf-8", nil, limitErr
	}
	m.syncPluginRuntimeStatusIfDirty(mp, rt, resp.StatusCode)
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	var forwardedRespHeaders http.Header
	for _, hdr := range allowedPluginActionForwardRespHeaders {
		if val := strings.TrimSpace(resp.Header.Get(hdr)); val != "" && !strings.ContainsAny(val, "\r\n\x00") {
			if forwardedRespHeaders == nil {
				forwardedRespHeaders = make(http.Header, len(allowedPluginActionForwardRespHeaders))
			}
			forwardedRespHeaders.Set(hdr, val)
		}
	}
	return resp.StatusCode, respBody, ct, forwardedRespHeaders, nil
}

// syncPluginRuntimeStatusIfDirty 在响应成功（2xx/3xx）且配置能力桥已置位 runtimeStatusDirty 时，
// 原子消费脏标记并使用独立超时上下文立即拉取 /_internal/health 同步运行态。
func (m *Manager) syncPluginRuntimeStatusIfDirty(mp *managedPlugin, rt pluginRuntime, statusCode int) {
	if mp == nil || rt == nil || statusCode < http.StatusOK || statusCode >= http.StatusBadRequest {
		return
	}
	if !mp.runtimeStatusDirty.Swap(false) {
		return
	}
	m.syncPluginRuntimeStatus(context.Background(), mp, rt)
}

// syncPluginRuntimeStatus 在插件通过能力桥更新配置后即时拉取 /_internal/health 同步 enabled / sidebar_nav / cron_jobs，
// 避免宿主需等待下一轮 15s 健康心跳才感知启用态变更；同时校验配置版本与实例代际，防止旧健康响应覆写更新的 Init 状态。
func (m *Manager) syncPluginRuntimeStatus(ctx context.Context, mp *managedPlugin, rt pluginRuntime) {
	if mp == nil || rt == nil || rt.Client() == nil {
		return
	}
	mp.mu.RLock()
	same := !mp.uninstalled && mp.runtime == rt && mp.state == StateRunning
	gen := mp.runtimeGen
	ns := mp.manifest.StorageNamespace
	pid := mp.manifest.ID
	mp.mu.RUnlock()
	if !same {
		return
	}
	preRev := m.configRevision(ns)

	hCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var hResp pluginsdk.HealthResponse
	if err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodGet, "/_internal/health", nil, &hResp); err != nil || !hResp.OK {
		return
	}

	var invalidCronErr error
	if hResp.CronJobs != nil {
		invalidCronErr = validateCronJobs(hResp.CronJobs, true)
	}

	st := m.configState(ns)
	st.mu.Lock()
	curRev := st.rev
	if curRev != preRev {
		// 探测期间已有更新的配置提交，绝不拿旧健康响应覆盖运行态；若存在高于 preRev 的未同步脏版本，确保脏标记不被吞掉。
		if mp.runtimeStatusDirtyRev.Load() > preRev {
			mp.runtimeStatusDirty.Store(true)
		}
		st.mu.Unlock()
		return
	}
	var changed bool
	var cronUpdated bool
	mp.mu.Lock()
	if !mp.uninstalled && mp.runtime == rt && mp.runtimeGen == gen && mp.state == StateRunning && curRev >= mp.runtimeStatusRev {
		changed = mp.enabled != hResp.Enabled
		mp.enabled = hResp.Enabled
		if hResp.SidebarNav != nil {
			mp.sidebarNav = hResp.SidebarNav
		}
		if hResp.CronJobs != nil && invalidCronErr == nil {
			mp.cronJobs = append([]pluginsdk.CronJobSpec(nil), hResp.CronJobs...)
			cronUpdated = true
		}
		mp.runtimeStatusRev = curRev
	}
	mp.mu.Unlock()
	st.mu.Unlock()
	if invalidCronErr != nil {
		m.warnInvalidCron("health", pid, "", "", invalidCronErr, time.Now())
	} else if cronUpdated {
		m.clearPluginCronInvalidWarns(pid)
	}
	if changed {
		m.notifyLifecycle(pid, "config_updated")
	}
}

// ServeAsset 安全托管插件静态资产（/api/v1/plugin/assets/{id}/{relPath...}），支持 ?v=<version>-<sha8> 强缓存。
func (m *Manager) ServeAsset(w http.ResponseWriter, r *http.Request, pluginID, relPath string) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		http.Error(w, "plugin not found", http.StatusNotFound)
		return
	}
	if strings.Contains(relPath, "..") || strings.Contains(pluginID, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	mp.mu.RLock()
	pluginDir := mp.dir
	manifest := mp.manifest
	mp.mu.RUnlock()

	cleanRel := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(strings.TrimSpace(relPath))), "/")
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// 严禁对外暴露插件二进制与 manifest 清单本身（统一 path.Clean 归一化，拦截 ./ 等前缀变体）
	cleanBin := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(strings.TrimSpace(manifest.Binary))), "/")
	if cleanRel == "manifest.yaml" || (cleanBin != "" && cleanBin != "." && cleanRel == cleanBin) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	baseReal, err := filepath.EvalSymlinks(pluginDir)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fullPath := filepath.Join(baseReal, filepath.FromSlash(cleanRel))
	realFile, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		http.Error(w, "asset not found", http.StatusNotFound)
		return
	}
	relCheck, err := filepath.Rel(baseReal, realFile)
	if err != nil || strings.HasPrefix(relCheck, "..") || filepath.IsAbs(relCheck) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	asset, err := os.Open(realFile)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer asset.Close()
	info, err := asset.Stat()
	if err != nil || info.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// 二次文件实体校验（防止大小写不敏感文件系统或硬/软链接别名绕过 manifest.yaml / binary 拦截）
	if mInfo, mErr := os.Stat(filepath.Join(baseReal, "manifest.yaml")); mErr == nil && os.SameFile(info, mInfo) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if cleanBin != "" && cleanBin != "." {
		if bInfo, bErr := os.Stat(filepath.Join(baseReal, filepath.FromSlash(cleanBin))); bErr == nil && os.SameFile(info, bInfo) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}

	// 高危权限 ui:esm 强校验（Fail-Closed）：
	// 除精确匹配 manifest.Icon 的纯光栅卡片图标（不含 SVG/HTML/脚本等主动内容）外，
	// 其余所有自定义前端资产（JS/MJS/CSS/HTML/SVG/JSON/WASM 等）必须同时在 manifest 中声明并获授 ui:esm 权限。
	if !isSafeUnprivilegedIconAsset(baseReal, manifest.Icon, realFile) && !m.hasUIESMAccess(mp) {
		m.logHost("WARN", "plugin:"+manifest.ID, "拦截未获 ui:esm 授权的插件自定义前端资产访问", map[string]any{
			"path":     cleanRel,
			"declared": manifest.HasPermission(pluginsdk.PermUIESM),
		})
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
		http.Error(w, "plugin lacks ui:esm permission", http.StatusForbidden)
		return
	}

	ext := strings.ToLower(filepath.Ext(realFile))
	ct := mime.TypeByExtension(ext)
	isHTML := false
	isActiveContent := false
	switch ext {
	case ".js", ".mjs":
		ct = "application/javascript; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	case ".html", ".htm", ".xhtml", ".shtml":
		ct = "text/html; charset=utf-8"
		isHTML = true
	case ".json", ".map":
		ct = "application/json; charset=utf-8"
	case ".svg", ".svgz":
		ct = "image/svg+xml"
		isActiveContent = true
	case ".xml", ".mht", ".mhtml", ".swf":
		isActiveContent = true
		if ct == "" {
			ct = "application/octet-stream"
		}
	default:
		if ct == "" {
			ct = "application/octet-stream"
		}
	}

	_, _, _, _, assetsVer, _ := resolvePluginAssetsCached(mp)
	etag := fmt.Sprintf(`W/"%s-%d-%d"`, assetsVer, info.Size(), info.ModTime().Unix())
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	if w.Header().Get("Access-Control-Allow-Origin") == "" {
		// 仅允许匿名跨域读取只读静态资产，严禁设置 Access-Control-Allow-Credentials: true
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	// BUG-091：HTML 允许 inline 供沙箱 iframe 渲染并运行 bridge 脚本，但严格保持无 allow-same-origin 的 opaque origin CSP（即使直接新标签打开也无法执行主站同源脚本）；
	// SVG/XML 等其他主动内容仍强制隔离沙盒与附件下载；正常 .mjs/.js/.css/图片不受影响。
	if isHTML {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms")
		w.Header().Set("Content-Disposition", "inline")
	} else if isActiveContent {
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(realFile)))
	}
	w.Header().Set("ETag", etag)
	qv := r.URL.Query().Get("v")
	if qv != "" && (qv == assetsVer || qv == manifest.Version) {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	// ServeFile canonicalizes URLs ending in /index.html to ./, but plugin
	// asset URLs identify individual files and do not expose directory indexes.
	// ServeContent keeps the URL intact and handles conditional/range requests.
	http.ServeContent(w, r, info.Name(), info.ModTime(), asset)
}

type cronFlightEntry struct {
	token  uint64
	cancel context.CancelFunc
}

func cronFlightKey(pluginID, jobID string) string {
	return strings.ToLower(strings.TrimSpace(pluginID)) + ":" + strings.TrimSpace(jobID)
}

func (m *Manager) tryAcquireCronFlight(pluginID, jobID string, cancel context.CancelFunc) (string, uint64, bool) {
	key := cronFlightKey(pluginID, jobID)
	m.cronInFlightMu.Lock()
	defer m.cronInFlightMu.Unlock()
	if m.cronInFlight == nil {
		m.cronInFlight = make(map[string]cronFlightEntry)
	}
	if _, busy := m.cronInFlight[key]; busy {
		return key, 0, false
	}
	m.cronInFlightSeq++
	tok := m.cronInFlightSeq
	m.cronInFlight[key] = cronFlightEntry{
		token:  tok,
		cancel: cancel,
	}
	return key, tok, true
}

func (m *Manager) releaseCronFlight(key string, token uint64) {
	m.cronInFlightMu.Lock()
	if entry, ok := m.cronInFlight[key]; ok && entry.token == token {
		delete(m.cronInFlight, key)
	}
	m.cronInFlightMu.Unlock()
}

func (m *Manager) clearPluginCronInFlight(pluginID string) {
	m.clearPluginCronInvalidWarns(pluginID)
	prefix := strings.ToLower(strings.TrimSpace(pluginID)) + ":"
	if prefix == ":" {
		return
	}
	var cancels []context.CancelFunc
	m.cronInFlightMu.Lock()
	for k, entry := range m.cronInFlight {
		if strings.HasPrefix(k, prefix) {
			if entry.cancel != nil {
				cancels = append(cancels, entry.cancel)
			}
			delete(m.cronInFlight, k)
		}
	}
	m.cronInFlightMu.Unlock()
	for _, c := range cancels {
		c()
	}
}

const defaultCronInvalidWarnCooldown = 30 * time.Minute

type cronInvalidWarnEntry struct {
	expr       string
	errMsg     string
	lastLogged time.Time
}

func (m *Manager) warnInvalidCron(source, pluginID, jobID, expr string, err error, now time.Time) {
	if err == nil {
		return
	}
	var ve *cronJobValidationError
	if errors.As(err, &ve) {
		if jobID == "" {
			jobID = ve.JobID
		}
		if expr == "" {
			expr = ve.Expr
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	normPID := strings.ToLower(strings.TrimSpace(pluginID))
	key := source + ":" + normPID + ":" + strings.TrimSpace(jobID)
	errMsg := err.Error()

	m.cronWarnMu.Lock()
	if m.cronInvalidWarned == nil {
		m.cronInvalidWarned = make(map[string]cronInvalidWarnEntry)
	}
	cooldown := m.cronWarnCooldown
	if cooldown <= 0 {
		cooldown = defaultCronInvalidWarnCooldown
	}
	if prev, ok := m.cronInvalidWarned[key]; ok && prev.expr == expr && prev.errMsg == errMsg && now.Sub(prev.lastLogged) < cooldown {
		m.cronWarnMu.Unlock()
		return
	}
	m.cronInvalidWarned[key] = cronInvalidWarnEntry{
		expr:       expr,
		errMsg:     errMsg,
		lastLogged: now,
	}
	m.cronWarnMu.Unlock()

	msg := "定时任务 Cron 表达式无效，已跳过调度"
	if source == "health" {
		msg = "插件心跳上报的定时任务 Cron 表达式无效，已拒绝覆盖现有调度"
	}
	m.logHost("WARN", "plugin:"+pluginID, msg, map[string]any{
		"source": source,
		"job_id": jobID,
		"expr":   expr,
		"error":  errMsg,
	})
}

func (m *Manager) clearCronInvalidWarn(source, pluginID, jobID string) {
	key := source + ":" + strings.ToLower(strings.TrimSpace(pluginID)) + ":" + strings.TrimSpace(jobID)
	m.cronWarnMu.Lock()
	delete(m.cronInvalidWarned, key)
	m.cronWarnMu.Unlock()
}

func (m *Manager) clearPluginCronInvalidWarns(pluginID string) {
	needle := ":" + strings.ToLower(strings.TrimSpace(pluginID)) + ":"
	if needle == "::" {
		return
	}
	m.cronWarnMu.Lock()
	for k := range m.cronInvalidWarned {
		if strings.Contains(k, needle) {
			delete(m.cronInvalidWarned, k)
		}
	}
	m.cronWarnMu.Unlock()
}

// TriggerCron 立即触发指定插件的某个定时任务（按 pluginID+jobID 单飞互斥，运行中跳过重入）。
func (m *Manager) TriggerCron(ctx context.Context, pluginID, jobID string) error {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	canonicalID := mp.manifest.ID
	mp.mu.RUnlock()
	if state != StateRunning || rt == nil || rt.Client() == nil {
		return fmt.Errorf("插件 %s 未运行", pluginID)
	}
	callCtx, cancel := withDefaultTimeout(ctx, DefaultCronTimeout)
	flightKey, flightToken, acquired := m.tryAcquireCronFlight(canonicalID, jobID, cancel)
	if !acquired {
		cancel()
		m.logHost("WARN", "plugin:"+canonicalID, "定时任务正在执行中，跳过并发重入", map[string]any{
			"job_id":  jobID,
			"skipped": true,
		})
		return fmt.Errorf("%w: %s/%s", ErrCronJobRunning, canonicalID, jobID)
	}
	defer func() {
		cancel()
		m.releaseCronFlight(flightKey, flightToken)
	}()
	return callPluginJSON(callCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/cron/"+url.PathEscape(jobID), pluginsdk.CronTriggerRequest{
		JobID:     jobID,
		Triggered: time.Now().Format(time.RFC3339),
	}, nil)
}

func (m *Manager) runCronLoop(ctx context.Context) {
	defer close(m.cronDone)
	interval := m.cronTickInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastFiredMinute := make(map[string]string)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			m.tickCronOnce(ctx, now, lastFiredMinute)
		}
	}
}

// tickCronOnce 执行单次 Cron 调度扫描（按分钟去重并按 (pluginID, jobID) 单飞防跨分钟重入）。
func (m *Manager) tickCronOnce(ctx context.Context, now time.Time, lastFiredMinute map[string]string) {
	minuteKey := now.Format("200601021504")
	snaps := m.listPluginRuntimeSnapshots()
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled {
			continue
		}
		for _, job := range s.cronJobs {
			trimmedExpr := strings.TrimSpace(job.Expr)
			if trimmedExpr == "" {
				continue
			}
			sched, err := parseCronExpr(trimmedExpr)
			if err != nil {
				m.warnInvalidCron("tick", s.id, job.ID, job.Expr, err, now)
				continue
			}
			m.clearCronInvalidWarn("tick", s.id, job.ID)
			if !sched.Matches(now) {
				continue
			}
			fireKey := s.id + ":" + job.ID
			if lastFiredMinute[fireKey] == minuteKey {
				continue
			}

			mp := m.findPlugin(s.id)
			if mp == nil {
				continue
			}
			mp.mu.RLock()
			rt := mp.runtime
			state := mp.state
			enabled := mp.enabled
			canonicalID := mp.manifest.ID
			mp.mu.RUnlock()
			if state != StateRunning || !enabled || rt == nil || rt.Client() == nil {
				continue
			}

			cCtx, cancel := context.WithTimeout(ctx, DefaultCronTimeout)
			flightKey, flightToken, acquired := m.tryAcquireCronFlight(canonicalID, job.ID, cancel)
			lastFiredMinute[fireKey] = minuteKey
			if !acquired {
				cancel()
				m.logHost("WARN", "plugin:"+canonicalID, "定时任务上一轮仍在执行中，跳过本次跨分钟触发", map[string]any{
					"job_id":  job.ID,
					"minute":  minuteKey,
					"skipped": true,
				})
				continue
			}
			go func(pid, jid, fKey string, fTok uint64, runRT pluginRuntime, runCtx context.Context, runCancel context.CancelFunc) {
				defer func() {
					runCancel()
					m.releaseCronFlight(fKey, fTok)
				}()
				if err := callPluginJSON(runCtx, runRT.Client(), runRT.Token(), http.MethodPost, "/_internal/cron/"+url.PathEscape(jid), pluginsdk.CronTriggerRequest{
					JobID:     jid,
					Triggered: now.Format(time.RFC3339),
				}, nil); err != nil {
					if ctx.Err() == nil {
						m.logHost("ERROR", "plugin:"+pid, "定时任务执行失败", map[string]any{
							"job_id": jid,
							"error":  err.Error(),
						})
					}
				}
			}(canonicalID, job.ID, flightKey, flightToken, rt, cCtx, cancel)
		}
	}
}

// GetPluginConfig 读取指定插件配置（供 L4 /api/v1/plugin/{id} GET 兼容使用）。
func (m *Manager) GetPluginConfig(ctx context.Context, pluginID string) (map[string]any, error) {
	cfg, _, err := m.GetPluginConfigWithRevision(ctx, pluginID)
	return cfg, err
}

// GetPluginConfigWithRevision 读取指定插件配置及其当前单调修订版本号（与 /host/v1/config 共享同一 configState）。
func (m *Manager) GetPluginConfigWithRevision(ctx context.Context, pluginID string) (map[string]any, uint64, error) {
	ns := pluginID
	if mp := m.findPlugin(pluginID); mp != nil {
		ns = mp.getManifest().StorageNamespace
	}
	return m.getConfigWithRev(ctx, ns)
}

// SavePluginConfig 保存配置并实时向运行中插件重发 Init 热生效；若 Init 失败自动回滚至旧配置并恢复健康态。
// 未携带条件头时保持 100% 向后兼容的无条件覆盖语义；需乐观锁（CAS）校验请调用 SavePluginConfigWithCondition。
func (m *Manager) SavePluginConfig(ctx context.Context, pluginID string, cfg map[string]any) error {
	_, _, err := m.SavePluginConfigWithCondition(ctx, pluginID, cfg, "", "")
	return err
}

// SavePluginConfigWithCondition 支持可选 If-Match / X-Config-Revision 条件头的插件配置保存与热更新：
//   - 与 /host/v1/config 复用同一 per-storage-namespace 的短持 configState 锁与单调修订版本 rev（锁序 opLock -> configState.mu -> mp.mu）；
//   - 若携带条件头且不匹配或格式非法，在 configState.mu 临界区内原子拒绝，绝不落盘、绝不触发 /_internal/init，并返回 *ConfigRevisionConflictError 与当前最新 rev；
//   - 未携带条件头时保持无条件保存；保存成功返回最终落盘版本号（含 Init 期间并发追赶后的最新 rev）。
func (m *Manager) SavePluginConfigWithCondition(ctx context.Context, pluginID string, cfg map[string]any, ifMatch, revHeader string) (uint64, uint64, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return 0, 0, err
	}
	defer m.endLifecycleOp()

	cond := parseConfigWriteCondition(ifMatch, revHeader)

	canonicalID := strings.TrimSpace(pluginID)
	if initial := m.findPlugin(pluginID); initial != nil {
		canonicalID = initial.getManifest().ID
	}
	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return 0, 0, ErrManagerClosed
	}

	mp := m.findPlugin(canonicalID)
	ns := canonicalID
	if mp != nil {
		ns = mp.getManifest().StorageNamespace
	}
	st := m.configState(ns)

	// 在短持 configState.mu 临界区内原子完成“CAS 校验 + 读旧快照 + 写新配置 + 推进版本号”，调用插件 Init 前立即释放以杜绝死锁。
	st.mu.Lock()
	if !cond.matches(st.rev) {
		cur := st.rev
		st.mu.Unlock()
		return 0, cur, &ConfigRevisionConflictError{Current: cur}
	}
	// BUG-252：读取旧配置快照失败时必须 fail-closed 立即中止保存，严禁以空 map 作为回滚快照覆盖持久化旧配置。
	oldCfg, oldErr := m.getConfigLocked(ctx, ns)
	if oldErr != nil {
		cur := st.rev
		st.mu.Unlock()
		return 0, cur, fmt.Errorf("读取插件 %s 旧配置快照失败，中止保存: %w", pluginID, oldErr)
	}
	if oldCfg == nil {
		oldCfg = map[string]any{}
	}
	oldSnapshot := deepCloneJSONMap(oldCfg)
	committedCfg := deepCloneJSONMap(cfg)
	if err := m.saveConfigLocked(ctx, ns, committedCfg); err != nil {
		cur := st.rev
		st.mu.Unlock()
		return 0, cur, err
	}
	st.rev++
	writeRev := st.rev
	st.mu.Unlock()

	if mp == nil {
		return writeRev, writeRev, nil
	}
	mp.mu.RLock()
	rt := mp.runtime
	gen := mp.runtimeGen
	state := mp.state
	manifest := mp.manifest
	uninstalled := mp.uninstalled
	mpDir := mp.dir
	mp.mu.RUnlock()
	if uninstalled {
		return writeRev, writeRev, nil
	}
	if state == StateRunning && rt != nil && rt.Client() != nil {
		dataDir, tempDir, _ := ensurePluginPrivateDirs(m.configDir(), manifest.ID)
		applyInit := func(targetCfg map[string]any, reason string) (pluginsdk.InitResponse, error) {
			initCtx, initCancel := withDefaultTimeout(ctx, DefaultInternalCallTimeout)
			defer initCancel()
			var resp pluginsdk.InitResponse
			if err := callPluginJSON(initCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/init", pluginsdk.InitRequest{
				PluginID:         manifest.ID,
				StorageNamespace: manifest.StorageNamespace,
				Superuser:        m.cfg.Superuser,
				CoreVersion:      m.cfg.CoreVersion,
				DataDir:          dataDir,
				TempDir:          tempDir,
				Config:           targetCfg,
				HostFeatures:     m.HostFeatures(),
				Reason:           reason,
			}, &resp); err != nil {
				return resp, err
			}
			if !resp.OK {
				// BUG-255：热更新 InitResponse.OK == false 明确视为拒绝配置并回滚
				msg := strings.TrimSpace(resp.Message)
				if msg == "" {
					msg = "插件拒绝应用新配置 (ok=false)"
				}
				return resp, fmt.Errorf("插件 %s 配置热更新被拒绝: %s", manifest.ID, msg)
			}
			if resp.CronJobs != nil {
				if err := validateCronJobs(resp.CronJobs, false); err != nil {
					return resp, fmt.Errorf("插件 %s 配置热更新返回的定时任务无效: %w", manifest.ID, err)
				}
			}
			return resp, nil
		}

		appliedCfg := committedCfg
		appliedRev := writeRev
		initResp, initFailErr := applyInit(appliedCfg, pluginsdk.InitReasonUserSave)

		// 校验 runtime 实例指针与代际；初始化失败时无论插件是否因坏配置崩溃退出，只要未卸载且宿主未关闭，
		// 在确认期间未被并发 /host/v1/config 新写入覆盖（CAS: st.rev == writeRev）的前提下回滚旧配置并恢复健康态。
		if initFailErr != nil {
			mp.mu.RLock()
			sameRuntime := !mp.uninstalled && mp.runtime == rt && mp.runtimeGen == gen && mp.state == StateRunning
			shouldRollback := !mp.uninstalled && !m.isClosed() && !mp.launchAborted
			mp.mu.RUnlock()
			if !shouldRollback {
				return 0, m.configRevision(ns), initFailErr
			}

			st.mu.Lock()
			superseded := st.rev != writeRev
			var (
				rbErr              error
				latestAfterFail    map[string]any
				latestRevAfterFail uint64
			)
			if !superseded {
				// BUG-106 / BUG-252 / H20-R10-03：仅在无更新并发写覆盖时回滚持久化旧配置；回滚失败合并报错告警，不静默吞错
				rbErr = m.saveConfigLocked(context.Background(), ns, oldSnapshot)
				if rbErr == nil {
					st.rev++
				}
			} else {
				latestAfterFail, _ = m.getConfigLocked(context.Background(), ns)
			}
			latestRevAfterFail = st.rev
			st.mu.Unlock()

			if !superseded && rbErr != nil {
				m.logHost("ERROR", "plugin:"+manifest.ID, "热更新配置失败且回滚旧配置失败", map[string]any{
					"init_error":     initFailErr.Error(),
					"rollback_error": rbErr.Error(),
				})
				return 0, latestRevAfterFail, fmt.Errorf("%w（且回滚旧配置失败: %v）", initFailErr, rbErr)
			}

			needRestartRecover := !sameRuntime
			if !needRestartRecover && strings.TrimSpace(mpDir) != "" {
				// 防止子进程刚 os.Exit 导致连接 EOF 先于 Watchdog cleanupAfterExit 到达：做一次快速健康探测确认进程是否存活
				hCtx, hCancel := context.WithTimeout(context.Background(), 1*time.Second)
				var hResp pluginsdk.HealthResponse
				hErr := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodGet, "/_internal/health", nil, &hResp)
				hCancel()
				if hErr != nil || !hResp.OK {
					needRestartRecover = true
				}
			}
			if needRestartRecover && strings.TrimSpace(mpDir) != "" {
				m.stopPluginLocked(context.Background(), mp)
				if recErr := m.startPluginLocked(context.Background(), mp, pluginsdk.InitReasonReload); recErr != nil && !errors.Is(recErr, ErrMissingDependencies) {
					m.logHost("ERROR", "plugin:"+manifest.ID, "配置回滚后恢复插件健康态失败", map[string]any{
						"init_error":    initFailErr.Error(),
						"recover_error": recErr.Error(),
					})
					return 0, m.configRevision(ns), fmt.Errorf("%w（已回滚旧配置，但恢复插件运行失败: %v）", initFailErr, recErr)
				}
			} else if superseded && sameRuntime && latestAfterFail != nil {
				// 期间已有更新的 /host/v1/config 提交且进程仍健康存活：尽力将最新落盘配置同步回运行时，避免内存残留被拒配置。
				if syncResp, syncErr := applyInit(latestAfterFail, pluginsdk.InitReasonConfigConvergence); syncErr == nil {
					st.mu.Lock()
					if st.rev == latestRevAfterFail {
						if m.commitRuntimeInitStateLocked(mp, rt, gen, latestRevAfterFail, syncResp, true) {
							st.mu.Unlock()
							m.notifyLifecycle(manifest.ID, "config_updated")
							return 0, latestRevAfterFail, initFailErr
						}
					}
					st.mu.Unlock()
				}
			}
			return 0, m.configRevision(ns), initFailErr
		}

		// Init 成功：若在 Init 飞行期间插件内部 /host/v1/config 提交了更新配置（st.rev != appliedRev），
		// 在有界轮次内追赶最新落盘配置，确保插件运行态（Init / enabled / sidebar_nav / cron_jobs / dirty）与持久化完全一致。
		const maxConfigSyncRounds = 3
		for round := 0; round < maxConfigSyncRounds; round++ {
			st.mu.Lock()
			curRev := st.rev
			if curRev == appliedRev {
				sameRuntime := m.commitRuntimeInitStateLocked(mp, rt, gen, appliedRev, initResp, true)
				st.mu.Unlock()
				if sameRuntime {
					m.notifyLifecycle(manifest.ID, "config_updated")
				}
				return appliedRev, appliedRev, nil
			}
			latestCfg, readErr := m.getConfigLocked(ctx, ns)
			st.mu.Unlock()
			if readErr != nil {
				return curRev, curRev, nil
			}
			if latestCfg == nil {
				latestCfg = map[string]any{}
			}
			// 若新提交的配置内容与刚成功 Init 的配置语义等价（如插件在 Init 内原样回写），直接收敛，无需重复发 Init。
			if jsonMapsEqual(appliedCfg, latestCfg) {
				st.mu.Lock()
				if st.rev == curRev {
					sameRuntime := m.commitRuntimeInitStateLocked(mp, rt, gen, curRev, initResp, true)
					st.mu.Unlock()
					if sameRuntime {
						m.notifyLifecycle(manifest.ID, "config_updated")
					}
					return curRev, curRev, nil
				}
				st.mu.Unlock()
				appliedCfg = deepCloneJSONMap(latestCfg)
				appliedRev = curRev
				continue
			}

			mp.mu.RLock()
			stillSame := !mp.uninstalled && mp.runtime == rt && mp.runtimeGen == gen && mp.state == StateRunning
			mp.mu.RUnlock()
			if !stillSame {
				return curRev, curRev, nil
			}

			nextResp, nextErr := applyInit(latestCfg, pluginsdk.InitReasonConfigConvergence)
			if nextErr != nil {
				m.logHost("WARN", "plugin:"+manifest.ID, "同步并发更新的最新配置至运行时失败", map[string]any{
					"error": nextErr.Error(),
				})
				return 0, m.configRevision(ns), nextErr
			}
			appliedCfg = deepCloneJSONMap(latestCfg)
			appliedRev = curRev
			initResp = nextResp
		}

		// 达到最大追赶轮次（例如插件每次 Init 都会主动写入变动字段）：应用最后一次成功响应，且仅清理 <= appliedRev 的脏标记。
		st.mu.Lock()
		finalRev := st.rev
		sameRuntime := m.commitRuntimeInitStateLocked(mp, rt, gen, appliedRev, initResp, finalRev == appliedRev)
		st.mu.Unlock()
		if sameRuntime {
			m.notifyLifecycle(manifest.ID, "config_updated")
		}
		return finalRev, finalRev, nil
	}
	return writeRev, writeRev, nil
}

// commitRuntimeInitStateLocked 假定调用方已持有对应 namespace 的 configState.mu（锁序：opLock -> configState.mu -> mp.mu）。
func (m *Manager) commitRuntimeInitStateLocked(mp *managedPlugin, rt pluginRuntime, gen uint64, appliedRev uint64, initResp pluginsdk.InitResponse, clearDirty bool) bool {
	var updatedPluginID string
	mp.mu.Lock()
	sameRuntime := !mp.uninstalled && mp.runtime == rt && mp.runtimeGen == gen && mp.state == StateRunning
	if sameRuntime && appliedRev >= mp.runtimeStatusRev {
		mp.enabled = initResp.Enabled
		if initResp.SidebarNav != nil {
			mp.sidebarNav = initResp.SidebarNav
		}
		if initResp.CronJobs != nil {
			mp.cronJobs = append([]pluginsdk.CronJobSpec(nil), initResp.CronJobs...)
			updatedPluginID = mp.manifest.ID
		}
		mp.runtimeStatusRev = appliedRev
	}
	mp.mu.Unlock()
	if updatedPluginID != "" {
		m.clearPluginCronInvalidWarns(updatedPluginID)
	}
	if sameRuntime && clearDirty {
		mp.clearRuntimeStatusDirtyUpTo(appliedRev)
	}
	return sameRuntime
}

func jsonMapsEqual(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ba, bb)
}

func deepCloneJSONMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return map[string]any{}
	}
	raw, err := json.Marshal(src)
	if err != nil {
		cp := make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
		return cp
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// ---------------- 内部辅助方法 ----------------

func (m *Manager) findPlugin(id string) *managedPlugin {
	clean := strings.TrimSpace(id)
	if clean == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, mp := m.findPluginByLowerKeyLocked(clean)
	return mp
}

func (m *Manager) runningHookPlugins(hook string) []*managedPlugin {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var targets []*managedPlugin
	for _, mp := range m.plugins {
		mp.mu.RLock()
		ok := mp.state == StateRunning && mp.enabled && mp.runtime != nil && mp.manifest.HasHook(hook)
		mp.mu.RUnlock()
		if ok {
			targets = append(targets, mp)
		}
	}
	sort.Slice(targets, func(i, j int) bool {
		mi := targets[i].getManifest()
		mj := targets[j].getManifest()
		if mi.Order != mj.Order {
			return mi.Order < mj.Order
		}
		return mi.ID < mj.ID
	})
	return targets
}

func (m *Manager) registerPluginToken(mp *managedPlugin, token string) {
	m.mu.Lock()
	m.tokenIndex[token] = mp
	m.mu.Unlock()
}

func (m *Manager) unregisterPluginToken(token string) {
	m.mu.Lock()
	delete(m.tokenIndex, token)
	m.mu.Unlock()
}

func (m *Manager) logHost(level, scope, msg string, fields map[string]any) {
	if m.caps.LogSink != nil {
		m.caps.LogSink.WritePluginLog(scope, level, SanitizeLogText(msg), sanitizeFields(fields))
	}
}

func (m *Manager) getKV(ctx context.Context, ns, key string) (any, bool, error) {
	if m.caps.KV != nil {
		return m.caps.KV.GetPluginData(ctx, ns, key)
	}
	v, ok := m.memStore.GetPluginData(ns, key)
	return v, ok, nil
}

func (m *Manager) setKV(ctx context.Context, ns, key string, val any) error {
	if m.caps.KV != nil {
		return m.caps.KV.SetPluginData(ctx, ns, key, val)
	}
	m.memStore.SetPluginData(ns, key, val)
	return nil
}

func (m *Manager) deleteKV(ctx context.Context, ns, key string) error {
	if m.caps.KV != nil {
		return m.caps.KV.DeletePluginData(ctx, ns, key)
	}
	m.memStore.DeletePluginData(ns, key)
	return nil
}

func (m *Manager) deleteAllKV(ctx context.Context, ns string) error {
	if m.caps.KV != nil {
		return m.caps.KV.DeleteAllPluginData(ctx, ns)
	}
	m.memStore.DeleteAllPluginData(ns)
	return nil
}

func (m *Manager) getConfigLocked(ctx context.Context, ns string) (map[string]any, error) {
	if m.caps.Config != nil {
		cfg, err := m.caps.Config.GetPluginConfig(ctx, ns)
		if err != nil {
			return nil, err
		}
		if cfg == nil {
			return map[string]any{}, nil
		}
		return cfg, nil
	}
	return m.memStore.GetPluginConfig(ns), nil
}

func (m *Manager) saveConfigLocked(ctx context.Context, ns string, cfg map[string]any) error {
	if cfg == nil {
		cfg = map[string]any{}
	}
	if m.caps.Config != nil {
		return m.caps.Config.SavePluginConfig(ctx, ns, cfg)
	}
	m.memStore.SavePluginConfig(ns, cfg)
	return nil
}

func (m *Manager) deleteConfigLocked(ctx context.Context, ns string) error {
	if m.caps.Config != nil {
		return m.caps.Config.DeletePluginConfig(ctx, ns)
	}
	m.memStore.DeletePluginConfig(ns)
	return nil
}

func (m *Manager) getConfigWithRev(ctx context.Context, ns string) (map[string]any, uint64, error) {
	st := m.configState(ns)
	st.mu.Lock()
	defer st.mu.Unlock()
	cfg, err := m.getConfigLocked(ctx, ns)
	if err != nil {
		return nil, st.rev, err
	}
	return cfg, st.rev, nil
}

func (m *Manager) getConfig(ctx context.Context, ns string) (map[string]any, error) {
	cfg, _, err := m.getConfigWithRev(ctx, ns)
	return cfg, err
}

func (m *Manager) saveConfig(ctx context.Context, ns string, cfg map[string]any) error {
	st := m.configState(ns)
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := m.saveConfigLocked(ctx, ns, deepCloneJSONMap(cfg)); err != nil {
		return err
	}
	st.rev++
	return nil
}

// saveConfigBridge 供内部 /host/v1/config 写路径调用：与 L4 SavePluginConfig 共享同一 per-storage-namespace 锁与修订版本，
// 支持可选 If-Match / X-Config-Revision CAS 校验，并在同一临界区内原子推进版本号与置位 runtimeStatusDirty。
func (m *Manager) saveConfigBridge(ctx context.Context, mp *managedPlugin, ns string, cfg map[string]any, cond configWriteCondition) (uint64, uint64, error) {
	st := m.configState(ns)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !cond.matches(st.rev) {
		return 0, st.rev, &ConfigRevisionConflictError{Current: st.rev}
	}
	if err := m.saveConfigLocked(ctx, ns, deepCloneJSONMap(cfg)); err != nil {
		return 0, st.rev, err
	}
	st.rev++
	newRev := st.rev
	mp.markRuntimeStatusDirty(newRev)
	return newRev, newRev, nil
}

func (m *Manager) deleteConfig(ctx context.Context, ns string) error {
	st := m.configState(ns)
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := m.deleteConfigLocked(ctx, ns); err != nil {
		return err
	}
	st.rev++
	return nil
}
