package pluginsdk

import (
	"fmt"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Plugin API 版本与运行形态常量。
const (
	CurrentAPIVersion = 1
	RuntimeBinary     = "binary"

	DefaultProxyMaxBodyMB        = 64
	MaxProxyMaxBodyMB            = 256
	DefaultProxyMaxConcurrency   = 8
	MaxProxyMaxConcurrency       = 64
	DefaultMaxMemoryMB           = 512
	MaxActionRouteTimeoutSeconds = 600 // 动作路由声明式超时上限（10 分钟），与宿主 LongActionTimeout 保持一致

	// 公开 Webhook 回调路由（http_proxy.public_routes）路径约定、默认值与宿主不可突破硬上限。
	PublicRoutePathPrefix           = "/api/v1/plugin/public/"
	DefaultPublicRouteMaxBodyBytes  = int64(64 * 1024)   // 默认单次请求体上限：64 KiB
	MaxPublicRouteMaxBodyBytes      = int64(1024 * 1024) // 宿主不可突破硬上限：1 MiB
	DefaultPublicRouteRatePerMinute = 60                 // 默认每分钟限流：60 次/分钟（按插件+路由+客户端 IP）
	MaxPublicRouteRatePerMinute     = 300                // 宿主不可突破硬上限：300 次/分钟
	DefaultPublicRouteRateBurst     = 10                 // 默认突发令牌上限：10
	MaxPublicRouteRateBurst         = 60                 // 宿主不可突破突发上限：60
	MaxPublicRoutesPerPlugin        = 16                 // 单插件最多声明的公开路由数
	MaxPublicRouteAllowedHeaders    = 16                 // 单条公开路由最多允许的自定义头数量
)

// 插件信任等级常量（贯穿源分发、安装审批与前端安全隔离）。
const (
	TrustLevelOfficial  = "official"
	TrustLevelVerified  = "verified"
	TrustLevelCommunity = "community"
)

// 前端挂载协议常量。
const (
	MountProtocolMount       = "mount"        // 标准 mount(container, ctx) 协议
	MountProtocolLegacyReact = "legacy_react" // 兼容旧 official React 直挂导出
	MountProtocolIframe      = "iframe"       // community 级 sandbox iframe + postMessage 桥
)

// 标准插件最小权限声明常量（manifest.yaml 中显式声明，宿主按「manifest ∩ 用户授权快照」双校验）。
const (
	PermKVRead           = "kv:read"
	PermKVWrite          = "kv:write"
	PermConfigRead       = "config:read"
	PermConfigWrite      = "config:write"
	PermDownloaderRead   = "downloader:read"
	PermDownloaderWrite  = "downloader:write"
	PermMediaServerRead  = "mediaserver:read"
	PermMediaServerWrite = "mediaserver:write"
	PermTransferRead     = "transfer:read"
	PermTransferWrite    = "transfer:write"
	PermNotifyRead       = "notify:read"
	PermNotifySend       = "notify:send"
	PermSubscribeRead    = "subscribe:read"
	PermSubscribeWrite   = "subscribe:write"
	PermUserRead         = "user:read"
	PermUserWrite        = "user:write"
	PermEventEmit        = "event:emit"

	// Plugin API v1 新增海拉鲁级能力权限
	PermStorageRead    = "storage:read"
	PermStorageWrite   = "storage:write"
	PermStorageDelete  = "storage:delete"
	PermStorageMove    = "storage:move"
	PermMediaRecognize = "media:recognize"
	PermMetadataRead   = "metadata:read"
	PermNetFetch            = "net:fetch"
	PermSiteRead            = "site:read"
	PermSiteUserDataRead    = "site:userdata:read"
	PermSiteUserDataRefresh = "site:userdata:refresh"
	PermSiteFetch           = "site:fetch"
	PermUIESM            = "ui:esm"
	PermPublicRoute      = "public:route"

	// 动态跨插件调用权限前缀：仅允许精确目标 ID（plugin:call:<TargetID>），严禁通配符！
	PermPluginCallPrefix = "plugin:call:"
)

// PluginCallPermission 构造精确目标的跨插件调用权限标识。
func PluginCallPermission(targetPluginID string) string {
	return PermPluginCallPrefix + strings.TrimSpace(targetPluginID)
}

// 标准 Hook 名称常量。
const (
	HookAuthIntercept            = "auth.intercept"
	HookSubscribeIntercept       = "subscribe.intercept"
	HookMessageAction            = "message.action"
	HookTransferRename           = "transfer.rename"
	HookEpisodeRemap             = "episode.remap"
	HookSubscribeCompletionCheck = "subscribe.completion_check"
	HookSubscribeEpisodesRefresh = "subscribe.episodes_refresh"
	HookResourceSelection        = "resource.selection"
	HookResourceSubmit           = "resource.submit"
	HookResourceDownload         = "resource.download"
	HookTransferIntercept        = "transfer.intercept"
	HookPluginDataReset          = "plugin.data.reset"
	HookMediaRecognizeConvert    = "media.recognize_convert"
)

// 前端渲染模式常量。
const (
	RenderModeJSONSchema = "json_schema"
	RenderModeESM        = "esm"
	RenderModeHybrid     = "hybrid"
)

// 风险等级常量。
const (
	RiskLevelLow    = "low"
	RiskLevelMedium = "medium"
	RiskLevelHigh   = "high"
)

// PermissionRiskInfo 描述单项权限的中文名称、风险等级与审批提示，供安装/授权弹窗展示。
type PermissionRiskInfo struct {
	Permission  string `json:"permission"`
	Label       string `json:"label"`
	RiskLevel   string `json:"risk_level"` // low | medium | high
	Description string `json:"description"`
	HighRisk    bool   `json:"high_risk"`
}

var (
	validPluginIDRe           = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{1,63}$`)
	validIdentifierRe         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	validExportActionRe       = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,64}$`)
	validBinaryDepNameRe      = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	validMCPToolNameRe        = regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`)
	validPublicRouteSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	validHTTPHeaderTokenRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}[A-Za-z0-9]$|^[A-Za-z0-9]$`)
	nonMCPCharRe              = regexp.MustCompile(`[^A-Za-z0-9_-]`)
	knownStaticPermRisks  = []PermissionRiskInfo{
		{Permission: PermKVRead, Label: "读取插件私有键值", RiskLevel: RiskLevelLow, Description: "读取插件自身隔离命名空间内的键值数据。"},
		{Permission: PermKVWrite, Label: "写入插件私有键值", RiskLevel: RiskLevelLow, Description: "写入或删除插件自身隔离命名空间内的键值数据。"},
		{Permission: PermConfigRead, Label: "读取插件配置", RiskLevel: RiskLevelLow, Description: "读取当前插件自身的持久化配置项。"},
		{Permission: PermConfigWrite, Label: "修改插件配置", RiskLevel: RiskLevelLow, Description: "保存或更新当前插件自身的持久化配置项。"},
		{Permission: PermDownloaderRead, Label: "读取下载器状态", RiskLevel: RiskLevelLow, Description: "读取 qBittorrent / Transmission 的任务列表、做种与磁盘空间快照。"},
		{Permission: PermDownloaderWrite, Label: "操作下载器（含删种）", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：可向下载器发起删除种子甚至删除源文件的不可逆操作。"},
		{Permission: PermMediaServerRead, Label: "读取媒体服信息", RiskLevel: RiskLevelLow, Description: "读取 Emby / Jellyfin / Plex 媒体库及用户只读摘要（不暴露 API Key）。"},
		{Permission: PermMediaServerWrite, Label: "修改媒体服与触发刷新", RiskLevel: RiskLevelMedium, Description: "可触发媒体库局部/全局刷新或管理媒体服用户策略（API Key 留在宿主）。"},
		{Permission: PermTransferRead, Label: "读取整理历史与安全索引", RiskLevel: RiskLevelLow, Description: "按游标或过滤条件读取媒体整理历史记录及 115 上云安全锁状态。"},
		{Permission: PermTransferWrite, Label: "删除整理历史记录", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：可删除整理历史记录；如需联动删除源或目标文件，还必须同时获得 storage:delete 权限。"},
		{Permission: PermNotifyRead, Label: "读取系统通知事件", RiskLevel: RiskLevelMedium, Description: "订阅宿主发出的 notice.message 系统通知内容（含通知标题、正文与接收用户标识）。"},
		{Permission: PermNotifySend, Label: "发送与编辑系统通知", RiskLevel: RiskLevelMedium, Description: "通过宿主已配置的通知渠道发送或原地编辑消息卡片。"},
		{Permission: PermSubscribeRead, Label: "读取订阅列表", RiskLevel: RiskLevelLow, Description: "查询系统或用户的影视订阅列表。"},
		{Permission: PermSubscribeWrite, Label: "创建与删除订阅", RiskLevel: RiskLevelMedium, Description: "代表系统提交正式订阅、归档订阅历史或删除用户订阅。"},
		{Permission: PermUserRead, Label: "读取本地用户列表", RiskLevel: RiskLevelLow, Description: "读取 MoviePilot 本地用户摘要（不含密码哈希）。"},
		{Permission: PermUserWrite, Label: "修改本地用户", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：可启停、改名迁移或删除非超管本地用户。"},
		{Permission: PermEventEmit, Label: "发布系统事件", RiskLevel: RiskLevelMedium, Description: "向宿主内部事件总线广播标准业务事件。"},
		{Permission: PermStorageRead, Label: "读取媒体库与存储文件", RiskLevel: RiskLevelLow, Description: "列出已配置媒体库根目录下的文件，并支持流式 Range 读取或 115 短时流（不暴露凭据）。"},
		{Permission: PermStorageWrite, Label: "写入媒体库附属文件", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：可在已配置媒体库根目录内写入字幕、封面与 NFO（白名单扩展名且 ≤ 20MB）。"},
		{Permission: PermStorageDelete, Label: "删除已授权存储文件与目录", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：可在宿主已授权下载/媒体/转移根目录内执行受控文件或目录删除，或随整理记录联动删除源/目标文件（独立高危权限，绝不默认授予也不由 storage:write 隐式包含）。"},
		{Permission: PermStorageMove, Label: "受控移动本地存储文件与目录", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：可在宿主已配置的下载根目录与整理/监控目录根之间受控移动本地文件或目录（支持 dry-run、同盘防覆盖 rename 与跨盘校验复制替换；独立高危权限，绝不默认授予也不由 storage:write 或 storage:delete 隐式包含）。"},
		{Permission: PermMediaRecognize, Label: "调用媒体名称识别", RiskLevel: RiskLevelLow, Description: "调用宿主 NeoLex v2 媒体解析引擎识别文件名与路径。"},
		{Permission: PermMetadataRead, Label: "查询元数据缓存", RiskLevel: RiskLevelLow, Description: "复用宿主 TMDB 缓存与代理查询影视元数据（不暴露 API Key）。"},
		{Permission: PermNetFetch, Label: "外发公网 HTTP 请求", RiskLevel: RiskLevelMedium, Description: "通过宿主受 SSRF 保护的外网代发网关向公网地址发起 HTTP 请求（支持自定义方法、请求头与请求体，不携带站点 Cookie）。"},
		{Permission: PermSiteRead, Label: "读取站点脱敏列表", RiskLevel: RiskLevelLow, Description: "读取站点 ID、名称、域名、协议架构、启用态与凭据配置布尔状态（严禁包含 Cookie、UA、API Key、Token 或代理凭据明文）。"},
		{Permission: PermSiteUserDataRead, Label: "读取站点用户统计", RiskLevel: RiskLevelLow, Description: "读取当前受管站点脱敏后的最新用户统计快照（含用户名、UID、等级、上传下载量、分享率、积分、保种/下载数及体积、未读消息计数与更新时间，严禁包含 Cookie、Passkey、Token、API Key、代理、站内信正文或原始错误；独立只读权限，不由 site:read 隐式包含）。"},
		{Permission: PermSiteUserDataRefresh, Label: "触发刷新站点用户统计", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：允许插件受控触发宿主刷新指定或全部已启用站点的用户统计（受宿主冷却限流、并发合并与并发度上限保护，返回严格脱敏摘要，绝不泄露 Cookie/Passkey/URL 或原始错误；独立高危权限，绝不默认授予也不由 site:userdata:read、site:read 或 site:fetch 隐式包含）。"},
		{Permission: PermSiteFetch, Label: "代表站点发起受控请求", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：允许宿主代为向已配置站点域名或可信站点 API 发起 HTTP 请求并自动注入站点 Cookie/API Key 与代理（凭据永不出宿主，严格限制同源与 SSRF 防护）。"},
		{Permission: PermUIESM, Label: "加载自定义前端界面", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：在插件页加载自定义前端代码（official/verified 走 Shadow DOM，community 走无同源权限 sandbox iframe）。"},
		{Permission: PermPublicRoute, Label: "开放公开回调路由", RiskLevel: RiskLevelHigh, HighRisk: true, Description: "高危：允许外部系统免登录访问插件在 http_proxy.public_routes 中声明的公开 Webhook 回调路由（插件须自行校验自定义鉴权头或签名，宿主强制执行敏感头剥离、请求体上限与限流护栏；独立高危权限，绝不默认授予）。"},
	}
	knownPerms      map[string]PermissionRiskInfo
	knownHooks = map[string]struct{}{
		HookAuthIntercept:            {},
		HookSubscribeIntercept:       {},
		HookMessageAction:            {},
		HookTransferRename:           {},
		HookEpisodeRemap:             {},
		HookSubscribeCompletionCheck: {},
		HookSubscribeEpisodesRefresh: {},
		HookResourceSelection:        {},
		HookResourceSubmit:           {},
		HookResourceDownload:         {},
		HookTransferIntercept:        {},
		HookPluginDataReset:          {},
		HookMediaRecognizeConvert:    {},
	}
)

// IsKnownHook 判断指定 Hook 名称是否已被当前核心 SDK 白名单支持。
func IsKnownHook(hook string) bool {
	_, ok := knownHooks[strings.TrimSpace(hook)]
	return ok
}

func init() {
	knownPerms = make(map[string]PermissionRiskInfo, len(knownStaticPermRisks))
	for _, info := range knownStaticPermRisks {
		knownPerms[info.Permission] = info
	}
}

// PermissionRiskCatalog 返回所有标准权限及动态 plugin:call:<ID> 的中文风险目录，供前端审批弹窗与 CLI 报告展示。
func PermissionRiskCatalog() []PermissionRiskInfo {
	out := make([]PermissionRiskInfo, 0, len(knownStaticPermRisks)+1)
	out = append(out, knownStaticPermRisks...)
	out = append(out, PermissionRiskInfo{
		Permission:  PermPluginCallPrefix + "<ID>",
		Label:       "跨插件 RPC 调用",
		RiskLevel:   RiskLevelHigh,
		HighRisk:    true,
		Description: "高危：允许向指定目标插件的已导出动作发起跨插件 RPC 调用（禁止通配符，须逐个指定目标 ID）。",
	})
	return out
}

// DescribePermission 返回单个权限（含动态 plugin:call:<TargetID>）的中文风险信息。
func DescribePermission(perm string) PermissionRiskInfo {
	p := strings.TrimSpace(perm)
	if info, ok := knownPerms[p]; ok {
		return info
	}
	if strings.HasPrefix(p, PermPluginCallPrefix) {
		target := strings.TrimPrefix(p, PermPluginCallPrefix)
		return PermissionRiskInfo{
			Permission:  p,
			Label:       fmt.Sprintf("调用插件 %s 的导出动作", target),
			RiskLevel:   RiskLevelHigh,
			HighRisk:    true,
			Description: fmt.Sprintf("高危：允许向目标插件 %s 的 exports 白名单动作发起跨插件 RPC 调用。", target),
		}
	}
	return PermissionRiskInfo{
		Permission:  p,
		Label:       "未知权限 (" + p + ")",
		RiskLevel:   RiskLevelHigh,
		HighRisk:    true,
		Description: "未登记的权限声明，默认按高危拦截。",
	}
}

// DescribePermissions 批量返回一组权限的中文风险信息列表。
func DescribePermissions(perms []string) []PermissionRiskInfo {
	if len(perms) == 0 {
		return nil
	}
	out := make([]PermissionRiskInfo, 0, len(perms))
	for _, p := range perms {
		out = append(out, DescribePermission(p))
	}
	return out
}

// IsValidPermission 校验单个权限字符串是否合法（禁止 plugin:call:* 通配符）。
func IsValidPermission(perm string) bool {
	p := strings.TrimSpace(perm)
	if _, ok := knownPerms[p]; ok {
		return true
	}
	if strings.HasPrefix(p, PermPluginCallPrefix) {
		target := strings.TrimPrefix(p, PermPluginCallPrefix)
		if strings.ContainsAny(target, "*?") {
			return false
		}
		return validPluginIDRe.MatchString(target)
	}
	return false
}

// FormatMCPToolName 将插件 ID 与工具名规范化为符合各 MCP 客户端要求的名称：plugin_<id>_<tool>（仅 [a-zA-Z0-9_-]，≤ 64 字符）。
func FormatMCPToolName(pluginID, toolName string) string {
	cleanID := nonMCPCharRe.ReplaceAllString(strings.TrimSpace(pluginID), "_")
	cleanTool := nonMCPCharRe.ReplaceAllString(strings.TrimSpace(toolName), "_")
	full := "plugin_" + cleanID + "_" + cleanTool
	if len(full) > 64 {
		full = full[:64]
	}
	return full
}

// CronJobSpec 描述插件声明的定时巡检任务。
//
// 宿主动态 Cron 与 manifest 静态 Cron 均仅支持单一标准 5 段 Vixie Cron 语义（min hour dom mon dow）：
//   - 星期段（dow）：0 与 7 均代表周日、1=周一…6=周六，支持大小写不敏感英文缩写 sun..sat（含 mon-fri、sat-sun、fri-sun 等范围，禁止名称与数字混用如 mon-5）；
//   - 月份段（mon）：1..12，支持大小写不敏感英文缩写 jan..dec（单值、逗号列表、范围与合法步长）；
//   - 日期（dom）与星期（dow）同时为非通配（非 "*"）时遵循标准 Vixie 逻辑或（OR）语义；
//   - 不支持 APScheduler 3.x 特有语义（0=周一、DOM/DOW AND、last），从 MoviePilot V3 移植插件时需在插件侧完成转换；
//   - 非法表达式（含空表达式、步长越界或非法范围）在清单校验与动态注册/更新（Init）时会直接返回错误。
type CronJobSpec struct {
	ID          string `yaml:"id" json:"id"`
	Name        string `yaml:"name" json:"name"`
	Expr        string `yaml:"expr" json:"expr"`
	Action      string `yaml:"action,omitempty" json:"action,omitempty"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// SidebarNavItem 描述插件向主站侧栏注册的导航入口。
type SidebarNavItem struct {
	NavKey     string `yaml:"nav_key" json:"nav_key"`
	Title      string `yaml:"title" json:"title"`
	Icon       string `yaml:"icon" json:"icon"`
	Section    string `yaml:"section" json:"section"`       // discover | subscribe | organize | system | automation | cloud
	Permission string `yaml:"permission" json:"permission"` // admin | manage | user
	Order      int    `yaml:"order" json:"order"`
}

// HTTPProxyRouteSpec 描述透明代理中某个子路径前缀的最低角色放宽策略。
type HTTPProxyRouteSpec struct {
	Prefix  string `yaml:"prefix" json:"prefix"`     // 必须以 "/" 开头，如 "/upload"、"/subtitle/"
	MinRole string `yaml:"min_role" json:"min_role"` // admin | user（默认 admin）
}

// PublicRouteRateLimitSpec 描述单条公开回调路由的宿主边缘限流策略（按插件 + 路由 + 客户端 IP 维度强制执行，不允许关闭）。
type PublicRouteRateLimitSpec struct {
	RequestsPerMinute int `yaml:"requests_per_minute,omitempty" json:"requests_per_minute,omitempty"` // 默认 60，硬上限 300
	Burst             int `yaml:"burst,omitempty" json:"burst,omitempty"`                             // 默认 10，硬上限 60
}

// PublicRouteSpec 描述插件显式声明的一条 opt-in 公开 Webhook 回调路由。
// 仅当插件同时声明并获管理员授予高危权限 public:route，且插件处于已启用并运行状态时才会被宿主开放。
type PublicRouteSpec struct {
	Path           string                    `yaml:"path" json:"path"`                                           // 精确相对路径，如 "/webhook"、"/events/notify"
	Methods        []string                  `yaml:"methods,omitempty" json:"methods,omitempty"`                 // 方法白名单，默认 ["POST"]；仅允许 POST / GET / HEAD
	MaxBodyBytes   int64                     `yaml:"max_body_bytes,omitempty" json:"max_body_bytes,omitempty"`   // 请求体上限，默认 64 KiB，硬上限 1 MiB
	RateLimit      *PublicRouteRateLimitSpec `yaml:"rate_limit,omitempty" json:"rate_limit,omitempty"`           // 宿主边缘限流（省略或 0 使用安全默认值，不可关闭）
	AllowedHeaders []string                  `yaml:"allowed_headers,omitempty" json:"allowed_headers,omitempty"` // 显式允许透传的自定义鉴权/签名头白名单（禁止敏感/内部头）
}

// EffectiveMaxBodyBytes 返回单条公开路由生效的请求体字节上限（严格钳制在 1..MaxPublicRouteMaxBodyBytes）。
func (r PublicRouteSpec) EffectiveMaxBodyBytes() int64 {
	n := r.MaxBodyBytes
	if n <= 0 {
		n = DefaultPublicRouteMaxBodyBytes
	}
	if n > MaxPublicRouteMaxBodyBytes {
		n = MaxPublicRouteMaxBodyBytes
	}
	return n
}

// EffectiveRateLimit 返回单条公开路由生效的每分钟限流与突发值（严格钳制在宿主硬上限内，绝不允许关闭限流）。
func (r PublicRouteSpec) EffectiveRateLimit() (rpm int, burst int) {
	rpm = DefaultPublicRouteRatePerMinute
	burst = DefaultPublicRouteRateBurst
	if r.RateLimit != nil {
		if r.RateLimit.RequestsPerMinute > 0 {
			rpm = r.RateLimit.RequestsPerMinute
		}
		if r.RateLimit.Burst > 0 {
			burst = r.RateLimit.Burst
		} else if rpm < burst {
			burst = rpm
		}
	}
	if rpm > MaxPublicRouteRatePerMinute {
		rpm = MaxPublicRouteRatePerMinute
	}
	if burst > MaxPublicRouteRateBurst {
		burst = MaxPublicRouteRateBurst
	}
	if burst <= 0 {
		burst = 1
	}
	return rpm, burst
}

// EffectiveMethods 返回单条公开路由生效的 HTTP 方法白名单（默认仅 POST）。
func (r PublicRouteSpec) EffectiveMethods() []string {
	if len(r.Methods) == 0 {
		return []string{http.MethodPost}
	}
	out := make([]string, 0, len(r.Methods))
	for _, m := range r.Methods {
		if norm, err := ValidatePublicRouteMethod(m); err == nil {
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return []string{http.MethodPost}
	}
	return out
}

// AllowsMethod 判断给定 HTTP 方法是否在公开路由的方法白名单内（精确匹配，不隐式放宽）。
func (r PublicRouteSpec) AllowsMethod(method string) bool {
	want := strings.ToUpper(strings.TrimSpace(method))
	if want == "" {
		return false
	}
	for _, m := range r.EffectiveMethods() {
		if m == want {
			return true
		}
	}
	return false
}

var reservedPublicRouteFirstSegments = map[string]struct{}{
	"_internal":     {},
	"_proxy":        {},
	"_public":       {},
	"action":        {},
	"assets":        {},
	"assets-signed": {},
	"proxy":         {},
	"proxy-sign":    {},
	"public":        {},
	"admin":         {},
	"config":        {},
	"grants":        {},
	"install":       {},
	"rollback":      {},
	"start":         {},
	"stop":          {},
	"reset":         {},
	"reload":        {},
}

var forbiddenPublicRouteExactHeaders = map[string]struct{}{
	"authorization":       {},
	"proxy-authorization": {},
	"cookie":              {},
	"set-cookie":          {},
	"cookie2":             {},
	"host":                {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
	"forwarded":           {},
	"x-real-ip":           {},
	"true-client-ip":      {},
	"cf-connecting-ip":    {},
	"x-api-key":           {},
	"x-apikey":            {},
	"api-key":             {},
	"apikey":              {},
	"x-csrf-token":        {},
	"x-xsrf-token":        {},
	"content-length":      {},
	"content-type":        {},
	"origin":              {},
	"referer":             {},
}

var forbiddenPublicRouteHeaderPrefixes = []string{
	"x-auth-",
	"x-user-",
	"x-plugin-",
	"x-mp-",
	"x-forwarded-",
	"proxy-",
	"sec-",
}

// ValidatePublicRoutePath 严格校验公开 Webhook 回调路由的静态相对路径（Fail-Closed）。
// 要求以 "/" 开头、非根路径、无尾斜杠、无重复斜杠、无通配符/编码字符/控制字符/路径穿越，
// 且禁止与宿主内部或受保护管理路径首段混淆。
func ValidatePublicRoutePath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("http_proxy.public_routes.path 不能为空")
	}
	if raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("http_proxy.public_routes.path 禁止包含首尾空白字符: %q", raw)
	}
	if len(raw) > 128 {
		return "", fmt.Errorf("http_proxy.public_routes.path 长度超过 128 字符上限: %q", raw)
	}
	if !strings.HasPrefix(raw, "/") || raw == "/" {
		return "", fmt.Errorf("http_proxy.public_routes.path 必须以 '/' 开头且不能为根路径 '/': %q", raw)
	}
	if strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("http_proxy.public_routes.path 禁止以尾斜杠 '/' 结尾: %q", raw)
	}
	if strings.Contains(raw, "//") {
		return "", fmt.Errorf("http_proxy.public_routes.path 禁止包含重复斜杠 '//': %q", raw)
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f {
			return "", fmt.Errorf("http_proxy.public_routes.path 包含空白或控制/非 ASCII 字符: %q", raw)
		}
	}
	if strings.ContainsAny(raw, `\*?{}%#:`) {
		return "", fmt.Errorf("http_proxy.public_routes.path 禁止通配符、参数占位符或编码/保留字符: %q", raw)
	}
	segs := strings.Split(strings.TrimPrefix(raw, "/"), "/")
	if len(segs) == 0 || len(segs) > 6 {
		return "", fmt.Errorf("http_proxy.public_routes.path 路径段数超出允许范围 (1~6): %q", raw)
	}
	for i, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return "", fmt.Errorf("http_proxy.public_routes.path 禁止路径穿越段: %q", raw)
		}
		if !validPublicRouteSegmentRe.MatchString(seg) {
			return "", fmt.Errorf("http_proxy.public_routes.path 包含非法路径段 %q（仅允许 [A-Za-z0-9._-]）: %q", seg, raw)
		}
		if i == 0 {
			if _, reserved := reservedPublicRouteFirstSegments[strings.ToLower(seg)]; reserved {
				return "", fmt.Errorf("http_proxy.public_routes.path 禁止使用宿主保留或管理混淆首段 %q: %q", seg, raw)
			}
		}
	}
	clean := path.Clean(raw)
	if clean != raw {
		return "", fmt.Errorf("http_proxy.public_routes.path 必须为规范化路径: %q", raw)
	}
	return clean, nil
}

// ValidatePublicRouteMethod 严格校验公开路由 HTTP 方法白名单（仅允许 POST / GET / HEAD）。
func ValidatePublicRouteMethod(raw string) (string, error) {
	m := strings.ToUpper(strings.TrimSpace(raw))
	switch m {
	case http.MethodPost, http.MethodGet, http.MethodHead:
		return m, nil
	default:
		return "", fmt.Errorf("http_proxy.public_routes.methods 不支持的 HTTP 方法 %q（仅允许 POST、GET、HEAD）", raw)
	}
}

// ValidatePublicRouteAllowedHeader 严格校验公开路由 allowed_headers 白名单项，
// 拒绝畸形头名与全部敏感/鉴权/宿主内部/代理/逐跳请求头。
func ValidatePublicRouteAllowedHeader(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 64 {
		return "", fmt.Errorf("http_proxy.public_routes.allowed_headers 包含空或超长请求头名: %q", raw)
	}
	if !validHTTPHeaderTokenRe.MatchString(trimmed) {
		return "", fmt.Errorf("http_proxy.public_routes.allowed_headers 包含非法请求头名: %q", raw)
	}
	low := strings.ToLower(trimmed)
	if _, forbidden := forbiddenPublicRouteExactHeaders[low]; forbidden {
		return "", fmt.Errorf("http_proxy.public_routes.allowed_headers 禁止透传敏感或受保护请求头: %q", raw)
	}
	for _, pref := range forbiddenPublicRouteHeaderPrefixes {
		if strings.HasPrefix(low, pref) {
			return "", fmt.Errorf("http_proxy.public_routes.allowed_headers 禁止透传保留前缀请求头 %q（匹配 %s*）", raw, pref)
		}
	}
	return textproto.CanonicalMIMEHeaderKey(trimmed), nil
}

// ActionRouteSpec 描述插件动作（/api/v1/plugin/{id}/action/*）中某个子路径前缀的最低角色访问策略与超时声明。
// 未声明或未命中的动作路径一律 Fail-Closed 默认要求 admin；
// 禁止以根路径 "/" 或保留前缀（/_internal、/_proxy）声明 min_role: user，亦禁止在根路径 "/" 声明 timeout_seconds > 0。
// TimeoutSeconds 为 0 表示未显式声明，沿用宿主默认/内置兜底超时规则；合法显式范围为 1..MaxActionRouteTimeoutSeconds（600s）。
type ActionRouteSpec struct {
	Prefix         string `yaml:"prefix" json:"prefix"`                                       // 必须以 "/" 开头，如 "/status"、"/cleanup_history"
	MinRole        string `yaml:"min_role" json:"min_role"`                                   // admin | user（默认 admin）
	TimeoutSeconds int    `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"` // 可选动作超时秒数（0 表示沿用宿主默认/兜底，上限 600）
}

// ValidateActionRoutePrefix 严格校验并规范化 action_routes[].prefix。
// 要求以 "/" 开头，拒绝空路径、控制字符、反斜杠、query/fragment、编码穿越、"."/".." 段以及内部保留前缀（/_internal、/_proxy）。
func ValidateActionRoutePrefix(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("action_routes.prefix 必须以 '/' 开头: %q", raw)
	}
	if strings.ContainsAny(trimmed, "\\?#\x00\r\n") {
		return "", fmt.Errorf("action_routes.prefix 包含非法字符: %q", raw)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", fmt.Errorf("action_routes.prefix 包含控制字符: %q", raw)
		}
	}
	lowRaw := strings.ToLower(trimmed)
	for _, forbidden := range []string{"%2e", "%2f", "%5c", "%00", "%23", "%3f"} {
		if strings.Contains(lowRaw, forbidden) {
			return "", fmt.Errorf("action_routes.prefix 禁止编码穿越或编码保留字符: %q", raw)
		}
	}
	unescaped, err := url.PathUnescape(trimmed)
	if err != nil {
		return "", fmt.Errorf("action_routes.prefix 包含无效的百分号编码: %q", raw)
	}
	if strings.ContainsAny(unescaped, "\\?#\x00\r\n") {
		return "", fmt.Errorf("action_routes.prefix 解码后包含非法字符: %q", raw)
	}
	for i := 0; i < len(unescaped); i++ {
		if unescaped[i] < 0x20 || unescaped[i] == 0x7f {
			return "", fmt.Errorf("action_routes.prefix 解码后包含控制字符: %q", raw)
		}
	}
	for _, seg := range strings.Split(unescaped, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("action_routes.prefix 禁止路径穿越段: %q", raw)
		}
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("action_routes.prefix 禁止路径穿越段: %q", raw)
		}
	}
	clean := path.Clean(trimmed)
	if !strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return "", fmt.Errorf("action_routes.prefix 路径不安全: %q", raw)
	}
	firstSeg := strings.TrimPrefix(clean, "/")
	if idx := strings.IndexByte(firstSeg, '/'); idx >= 0 {
		firstSeg = firstSeg[:idx]
	}
	switch strings.ToLower(firstSeg) {
	case "_internal", "_proxy":
		return "", fmt.Errorf("action_routes.prefix 禁止使用内部保留前缀: %q", raw)
	}
	return clean, nil
}

// HTTPProxySpec 描述插件是否开启 UDS HTTP 透明代理（支持 Multipart 流式上传与大响应转发）及 opt-in 公开回调路由。
type HTTPProxySpec struct {
	Enabled        bool                 `yaml:"enabled" json:"enabled"`
	MaxBodyMB      int                  `yaml:"max_body_mb,omitempty" json:"max_body_mb,omitempty"`         // 默认 64，上限 256
	MaxConcurrency int                  `yaml:"max_concurrency,omitempty" json:"max_concurrency,omitempty"` // 默认 8，上限 64
	Routes         []HTTPProxyRouteSpec `yaml:"routes,omitempty" json:"routes,omitempty"`
	PublicRoutes   []PublicRouteSpec    `yaml:"public_routes,omitempty" json:"public_routes,omitempty"`
}

// WorkflowActionSpec 描述插件向 L3 工作流引擎注册的自定义动作节点（类型名：plugin.<ID>.<ActionID>）。
type WorkflowActionSpec struct {
	ID          string         `yaml:"id" json:"id"`
	Name        string         `yaml:"name" json:"name"`
	Description string         `yaml:"description,omitempty" json:"description,omitempty"`
	Action      string         `yaml:"action,omitempty" json:"action,omitempty"` // 对应插件动作路径，默认 /workflow/<id>
	Params      []UIFormField  `yaml:"params,omitempty" json:"params,omitempty"`
	InputSchema map[string]any `yaml:"input_schema,omitempty" json:"input_schema,omitempty"`
}

// MCPToolSpec 描述插件向 L4 MCP Server 动态注册的工具（工具名：plugin_<id>_<name>）。
type MCPToolSpec struct {
	Name        string         `yaml:"name" json:"name"`
	Description string         `yaml:"description,omitempty" json:"description,omitempty"`
	ReadOnly    bool           `yaml:"read_only,omitempty" json:"read_only,omitempty"` // 默认 false（adminOnly）；声明 true 且授权后普通 MCP 用户可用
	Action      string         `yaml:"action,omitempty" json:"action,omitempty"`       // 对应插件动作路径，默认 /mcp/<name>
	InputSchema map[string]any `yaml:"input_schema,omitempty" json:"input_schema,omitempty"`
}

// RequiresSpec 描述插件运行所需的外部依赖（如 ffmpeg、7z 等）。
type RequiresSpec struct {
	Binaries []string `yaml:"binaries,omitempty" json:"binaries,omitempty"`
}

// ResourcesSpec 描述插件进程组的资源配额。
type ResourcesSpec struct {
	MaxMemoryMB int `yaml:"max_memory_mb,omitempty" json:"max_memory_mb,omitempty"` // 默认 512 MB
}

// UISpec 描述插件的前端渲染声明。
type UISpec struct {
	Mode             string                `yaml:"mode" json:"mode"`                                         // json_schema | esm | hybrid
	ESMEntry         string                `yaml:"esm_entry,omitempty" json:"esm_entry,omitempty"`           // 相对插件目录，如 ui/dist/index.mjs
	ESMCSS           string                `yaml:"esm_css,omitempty" json:"esm_css,omitempty"`               // 相对插件目录，如 ui/dist/style.css
	IframeEntry      string                `yaml:"iframe_entry,omitempty" json:"iframe_entry,omitempty"`     // 相对插件目录，如 ui/panel.html 或 ui/index.html
	MountProtocol    string                `yaml:"mount_protocol,omitempty" json:"mount_protocol,omitempty"` // mount | legacy_react | iframe
	DashboardWidget  *DashboardWidgetSpec  `yaml:"dashboard_widget,omitempty" json:"dashboard_widget,omitempty"`
	DashboardWidgets []DashboardWidgetSpec `yaml:"dashboard_widgets,omitempty" json:"dashboard_widgets,omitempty"`
}

// Manifest 对应 <CONFIG_DIR>/plugins/<dir>/manifest.yaml 的 Plugin API v1 标准清单契约。
type Manifest struct {
	APIVersion       int                  `yaml:"api_version" json:"api_version"`
	Runtime          string               `yaml:"runtime,omitempty" json:"runtime"`
	ID               string               `yaml:"id" json:"id"`
	StorageNamespace string               `yaml:"storage_namespace,omitempty" json:"storage_namespace"`
	Name             string               `yaml:"name" json:"name"`
	Version          string               `yaml:"version" json:"version"`
	MinCoreVersion   string               `yaml:"min_core_version,omitempty" json:"min_core_version,omitempty"`
	MaxCoreVersion   string               `yaml:"max_core_version,omitempty" json:"max_core_version,omitempty"`
	Description      string               `yaml:"description,omitempty" json:"description,omitempty"`
	Author           string               `yaml:"author,omitempty" json:"author,omitempty"`
	AuthorURL        string               `yaml:"author_url,omitempty" json:"author_url,omitempty"`
	Icon             string               `yaml:"icon,omitempty" json:"icon,omitempty"`
	Label            string               `yaml:"label,omitempty" json:"label,omitempty"`
	Order            int                  `yaml:"order,omitempty" json:"order,omitempty"`
	AuthLevel        int                  `yaml:"auth_level,omitempty" json:"auth_level,omitempty"`
	Binary           string               `yaml:"binary" json:"binary"`
	Permissions      []string             `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	Hooks            []string             `yaml:"hooks,omitempty" json:"hooks,omitempty"`
	Events           []string               `yaml:"events,omitempty" json:"events,omitempty"`
	Commands         []PluginCommandSpec    `yaml:"commands,omitempty" json:"commands,omitempty"`
	NoticeTypes      []PluginNoticeTypeSpec `yaml:"notice_types,omitempty" json:"notice_types,omitempty"`
	HTTPProxy        HTTPProxySpec          `yaml:"http_proxy,omitempty" json:"http_proxy"`
	ActionRoutes     []ActionRouteSpec      `yaml:"action_routes,omitempty" json:"action_routes,omitempty"`
	Exports          []string             `yaml:"exports,omitempty" json:"exports,omitempty"`
	WorkflowActions  []WorkflowActionSpec `yaml:"workflow_actions,omitempty" json:"workflow_actions,omitempty"`
	MCPTools         []MCPToolSpec        `yaml:"mcp_tools,omitempty" json:"mcp_tools,omitempty"`
	Requires         RequiresSpec         `yaml:"requires,omitempty" json:"requires"`
	Resources        ResourcesSpec        `yaml:"resources,omitempty" json:"resources"`
	CronJobs         []CronJobSpec        `yaml:"cron_jobs,omitempty" json:"cron_jobs,omitempty"`
	SidebarNav       []SidebarNavItem     `yaml:"sidebar_nav,omitempty" json:"sidebar_nav,omitempty"`
	UI               UISpec               `yaml:"ui,omitempty" json:"ui"`
}

// LoadManifestFile 从指定文件路径读取并验证 manifest.yaml。
func LoadManifestFile(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 manifest 失败 (%s): %w", path, err)
	}
	return ParseManifest(raw)
}

// ParseManifest 解析 YAML 字节流并补全默认值与合法性校验。
func ParseManifest(raw []byte) (*Manifest, error) {
	var m Manifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("解析 manifest.yaml 失败: %w", err)
	}
	m.Normalize()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Normalize 填充默认运行形态、命名空间、代理限额、资源配额与渲染模式。
func (m *Manifest) Normalize() {
	m.ID = strings.TrimSpace(m.ID)
	m.Runtime = strings.ToLower(strings.TrimSpace(m.Runtime))
	if m.Runtime == "" {
		m.Runtime = RuntimeBinary
	}
	m.StorageNamespace = strings.TrimSpace(m.StorageNamespace)
	if m.StorageNamespace == "" {
		m.StorageNamespace = m.ID
	}
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		m.Name = m.ID
	}
	m.Version = strings.TrimSpace(m.Version)
	m.MinCoreVersion = strings.TrimSpace(m.MinCoreVersion)
	m.MaxCoreVersion = strings.TrimSpace(m.MaxCoreVersion)
	m.Binary = strings.TrimSpace(m.Binary)
	if m.Binary != "" && !strings.Contains(m.Binary, "..") && !strings.HasPrefix(m.Binary, "/") && !filepath.IsAbs(m.Binary) && !strings.ContainsAny(m.Binary, "\x00\\") {
		m.Binary = path.Clean(m.Binary)
	}

	m.UI.Mode = strings.ToLower(strings.TrimSpace(m.UI.Mode))
	if m.UI.Mode == "" {
		if strings.TrimSpace(m.UI.ESMEntry) != "" || strings.TrimSpace(m.UI.IframeEntry) != "" {
			m.UI.Mode = RenderModeHybrid
		} else {
			m.UI.Mode = RenderModeJSONSchema
		}
	}
	m.UI.ESMEntry = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(m.UI.ESMEntry)), "/")
	m.UI.ESMCSS = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(m.UI.ESMCSS)), "/")
	m.UI.IframeEntry = strings.TrimSpace(m.UI.IframeEntry)
	if m.UI.IframeEntry != "" && !strings.HasPrefix(m.UI.IframeEntry, "/") && !strings.Contains(m.UI.IframeEntry, `\`) && !strings.Contains(m.UI.IframeEntry, "://") {
		m.UI.IframeEntry = filepath.ToSlash(m.UI.IframeEntry)
	}
	m.UI.MountProtocol = strings.ToLower(strings.TrimSpace(m.UI.MountProtocol))
	m.normalizeDashboardWidgets()

	// HTTP 代理默认值
	if m.HTTPProxy.Enabled {
		if m.HTTPProxy.MaxBodyMB == 0 {
			m.HTTPProxy.MaxBodyMB = DefaultProxyMaxBodyMB
		}
		if m.HTTPProxy.MaxConcurrency == 0 {
			m.HTTPProxy.MaxConcurrency = DefaultProxyMaxConcurrency
		}
	}
	for i := range m.HTTPProxy.Routes {
		m.HTTPProxy.Routes[i].Prefix = strings.TrimSpace(m.HTTPProxy.Routes[i].Prefix)
		role := strings.ToLower(strings.TrimSpace(m.HTTPProxy.Routes[i].MinRole))
		if role == "" {
			role = "admin"
		}
		m.HTTPProxy.Routes[i].MinRole = role
	}

	// 公开回调路由默认值规范化（仅在零值时填充安全默认，负数与非法值留给 Validate 严格拒绝）
	for i := range m.HTTPProxy.PublicRoutes {
		rt := &m.HTTPProxy.PublicRoutes[i]
		if len(rt.Methods) == 0 {
			rt.Methods = []string{http.MethodPost}
		} else {
			normMethods := make([]string, 0, len(rt.Methods))
			seenMethod := make(map[string]struct{}, len(rt.Methods))
			for _, rawM := range rt.Methods {
				up := strings.ToUpper(strings.TrimSpace(rawM))
				if _, dup := seenMethod[up]; dup {
					continue
				}
				seenMethod[up] = struct{}{}
				normMethods = append(normMethods, up)
			}
			rt.Methods = normMethods
		}
		if rt.MaxBodyBytes == 0 {
			rt.MaxBodyBytes = DefaultPublicRouteMaxBodyBytes
		}
		if rt.RateLimit == nil {
			rt.RateLimit = &PublicRouteRateLimitSpec{
				RequestsPerMinute: DefaultPublicRouteRatePerMinute,
				Burst:             DefaultPublicRouteRateBurst,
			}
		} else {
			if rt.RateLimit.RequestsPerMinute == 0 {
				rt.RateLimit.RequestsPerMinute = DefaultPublicRouteRatePerMinute
			}
			if rt.RateLimit.Burst == 0 {
				defBurst := DefaultPublicRouteRateBurst
				if rt.RateLimit.RequestsPerMinute > 0 && rt.RateLimit.RequestsPerMinute < defBurst {
					defBurst = rt.RateLimit.RequestsPerMinute
				}
				rt.RateLimit.Burst = defBurst
			}
		}
		if len(rt.AllowedHeaders) > 0 {
			normHdrs := make([]string, 0, len(rt.AllowedHeaders))
			seenHdr := make(map[string]struct{}, len(rt.AllowedHeaders))
			for _, rawH := range rt.AllowedHeaders {
				trimmed := strings.TrimSpace(rawH)
				key := strings.ToLower(trimmed)
				if _, dup := seenHdr[key]; dup {
					continue
				}
				seenHdr[key] = struct{}{}
				if trimmed != "" && validHTTPHeaderTokenRe.MatchString(trimmed) {
					normHdrs = append(normHdrs, textproto.CanonicalMIMEHeaderKey(trimmed))
				} else {
					// 保留非法原值以便 Validate 给出精确错误
					normHdrs = append(normHdrs, rawH)
				}
			}
			rt.AllowedHeaders = normHdrs
		}
	}

	// 插件动作权限白名单规范化（保留原始 Prefix 留给 Validate 严格校验，缺省 min_role 归一为 admin）
	for i := range m.ActionRoutes {
		m.ActionRoutes[i].Prefix = strings.TrimSpace(m.ActionRoutes[i].Prefix)
		role := strings.ToLower(strings.TrimSpace(m.ActionRoutes[i].MinRole))
		if role == "" {
			role = "admin"
		}
		m.ActionRoutes[i].MinRole = role
	}

	// 资源看门狗默认值
	if m.Resources.MaxMemoryMB == 0 {
		m.Resources.MaxMemoryMB = DefaultMaxMemoryMB
	}

	// 工作流与 MCP 动作默认路径规范化
	for i := range m.WorkflowActions {
		m.WorkflowActions[i].ID = strings.TrimSpace(m.WorkflowActions[i].ID)
		m.WorkflowActions[i].Name = strings.TrimSpace(m.WorkflowActions[i].Name)
		if m.WorkflowActions[i].Name == "" {
			m.WorkflowActions[i].Name = m.WorkflowActions[i].ID
		}
		act := strings.TrimSpace(m.WorkflowActions[i].Action)
		if act == "" && m.WorkflowActions[i].ID != "" {
			act = "/workflow/" + m.WorkflowActions[i].ID
		}
		if act != "" && !strings.HasPrefix(act, "/") {
			act = "/" + act
		}
		m.WorkflowActions[i].Action = act
	}
	for i := range m.MCPTools {
		m.MCPTools[i].Name = strings.TrimSpace(m.MCPTools[i].Name)
		act := strings.TrimSpace(m.MCPTools[i].Action)
		if act == "" && m.MCPTools[i].Name != "" {
			act = "/mcp/" + m.MCPTools[i].Name
		}
		if act != "" && !strings.HasPrefix(act, "/") {
			act = "/" + act
		}
		m.MCPTools[i].Action = act
	}

	// 规范化静态定时任务声明
	for i := range m.CronJobs {
		m.CronJobs[i].ID = strings.TrimSpace(m.CronJobs[i].ID)
		m.CronJobs[i].Name = strings.TrimSpace(m.CronJobs[i].Name)
		m.CronJobs[i].Expr = strings.TrimSpace(m.CronJobs[i].Expr)
		m.CronJobs[i].Action = strings.TrimSpace(m.CronJobs[i].Action)
		m.CronJobs[i].Description = strings.TrimSpace(m.CronJobs[i].Description)
	}

	// 去重并规范化列表字段
	m.Permissions = dedupStrings(m.Permissions)
	m.Hooks = dedupStrings(m.Hooks)
	m.Events = dedupStrings(m.Events)
	m.Requires.Binaries = dedupStrings(m.Requires.Binaries)

	// 规范化插件命令声明
	for i := range m.Commands {
		cmd := strings.ToLower(strings.TrimSpace(m.Commands[i].Cmd))
		if cmd != "" && !strings.HasPrefix(cmd, "/") {
			cmd = "/" + cmd
		}
		m.Commands[i].Cmd = cmd
		m.Commands[i].Action = strings.TrimSpace(m.Commands[i].Action)
		if m.Commands[i].Action == "" && cmd != "" {
			m.Commands[i].Action = strings.TrimPrefix(cmd, "/")
		}
		m.Commands[i].Title = strings.TrimSpace(m.Commands[i].Title)
		m.Commands[i].Desc = strings.TrimSpace(m.Commands[i].Desc)
		if m.Commands[i].Title == "" && m.Commands[i].Desc != "" {
			m.Commands[i].Title = m.Commands[i].Desc
		}
		if m.Commands[i].Desc == "" && m.Commands[i].Title != "" {
			m.Commands[i].Desc = m.Commands[i].Title
		}
		m.Commands[i].Category = strings.TrimSpace(m.Commands[i].Category)
	}

	// 规范化插件自定义通知类型声明
	for i := range m.NoticeTypes {
		m.NoticeTypes[i].Type = strings.TrimSpace(m.NoticeTypes[i].Type)
		m.NoticeTypes[i].Name = strings.TrimSpace(m.NoticeTypes[i].Name)
		if m.NoticeTypes[i].Name == "" {
			m.NoticeTypes[i].Name = m.NoticeTypes[i].Type
		}
		m.NoticeTypes[i].Description = strings.TrimSpace(m.NoticeTypes[i].Description)
		for j := range m.NoticeTypes[i].Variables {
			m.NoticeTypes[i].Variables[j].Name = strings.TrimSpace(m.NoticeTypes[i].Variables[j].Name)
			m.NoticeTypes[i].Variables[j].Description = strings.TrimSpace(m.NoticeTypes[i].Variables[j].Description)
		}
		if m.NoticeTypes[i].Sample != nil && m.NoticeTypes[i].Sample.Content != nil {
			pol := strings.ToLower(strings.TrimSpace(m.NoticeTypes[i].Sample.Content.ImagePolicy))
			if pol != "" {
				m.NoticeTypes[i].Sample.Content.ImagePolicy = pol
			}
		}
	}

	if len(m.Exports) > 0 {
		cleaned := make([]string, 0, len(m.Exports))
		for _, exp := range m.Exports {
			v := strings.TrimPrefix(strings.TrimSpace(exp), "/")
			if v != "" {
				cleaned = append(cleaned, v)
			}
		}
		m.Exports = dedupStrings(cleaned)
	}
}

// Validate 校验 Plugin API v1 清单必填字段、版本兼容格式、路径安全性、权限与扩展声明范围。
func (m *Manifest) Validate() error {
	if m.APIVersion != CurrentAPIVersion {
		return fmt.Errorf("插件 %s 声明了不支持的 api_version: %d（当前宿主仅支持 %d）", m.ID, m.APIVersion, CurrentAPIVersion)
	}
	if m.Runtime != RuntimeBinary {
		return fmt.Errorf("插件 %s 声明了不支持的 runtime: %q（一期仅支持 %q）", m.ID, m.Runtime, RuntimeBinary)
	}
	if !validPluginIDRe.MatchString(m.ID) {
		return fmt.Errorf("非法插件 id %q（需以字母开头，2~64 位字母数字下划线或连字符）", m.ID)
	}
	if !validPluginIDRe.MatchString(m.StorageNamespace) {
		return fmt.Errorf("非法 storage_namespace %q", m.StorageNamespace)
	}
	if m.Version == "" {
		return fmt.Errorf("插件 %s 缺少 version 字段", m.ID)
	}
	if _, err := ParseSemver(m.Version); err != nil {
		return fmt.Errorf("插件 %s 的 version 必须为合法 SemVer: %w", m.ID, err)
	}
	if m.MinCoreVersion != "" {
		if _, err := ParseSemver(m.MinCoreVersion); err != nil {
			return fmt.Errorf("插件 %s 的 min_core_version 无效: %w", m.ID, err)
		}
	}
	if m.MaxCoreVersion != "" {
		if _, err := ParseSemver(m.MaxCoreVersion); err != nil {
			return fmt.Errorf("插件 %s 的 max_core_version 无效: %w", m.ID, err)
		}
	}
	if m.MinCoreVersion != "" && m.MaxCoreVersion != "" {
		if cmp, err := CompareSemver(m.MinCoreVersion, m.MaxCoreVersion); err == nil && cmp > 0 {
			return fmt.Errorf("插件 %s 的 min_core_version (%s) 大于 max_core_version (%s)", m.ID, m.MinCoreVersion, m.MaxCoreVersion)
		}
	}
	if m.Binary == "" || m.Binary == "." {
		return fmt.Errorf("插件 %s 缺少 binary 字段", m.ID)
	}
	if strings.Contains(m.Binary, "..") || filepath.IsAbs(m.Binary) || strings.ContainsAny(m.Binary, "\x00\\") {
		return fmt.Errorf("插件 %s 的 binary 路径不安全: %q", m.ID, m.Binary)
	}

	for _, perm := range m.Permissions {
		if !IsValidPermission(perm) {
			return fmt.Errorf("插件 %s 声明了未授权或非法的权限: %q（动态调用必须使用 plugin:call:<TargetID> 且禁止通配符）", m.ID, perm)
		}
	}
	for _, h := range m.Hooks {
		if _, ok := knownHooks[h]; !ok {
			return fmt.Errorf("插件 %s 声明了未知 Hook: %q", m.ID, h)
		}
	}
	for _, ev := range m.Events {
		if !IsKnownPluginEvent(ev) {
			return fmt.Errorf("插件 %s 声明了未知订阅事件: %q", m.ID, ev)
		}
	}

	// 插件命令注册校验：合法格式、拒绝覆盖内置保留命令、拒绝同插件重名碰撞
	seenCmds := make(map[string]struct{}, len(m.Commands))
	for _, cmd := range m.Commands {
		normCmd, err := NormalizePluginCommand(cmd.Cmd)
		if err != nil {
			return fmt.Errorf("插件 %s 声明了非法 commands.cmd: %w", m.ID, err)
		}
		if _, dup := seenCmds[normCmd]; dup {
			return fmt.Errorf("插件 %s 存在重复的 commands.cmd: %q", m.ID, normCmd)
		}
		seenCmds[normCmd] = struct{}{}
	}

	// 插件自定义通知类型校验：合法标识、拒绝覆盖内置类型、拒绝同插件重名、校验变量名与示例外链协议
	seenNoticeTypes := make(map[string]struct{}, len(m.NoticeTypes))
	for _, nt := range m.NoticeTypes {
		if !IsValidPluginNoticeShortType(nt.Type) {
			return fmt.Errorf("插件 %s 声明了非法或保留的 notice_types.type: %q", m.ID, nt.Type)
		}
		normKey := strings.ToLower(nt.Type)
		if _, dup := seenNoticeTypes[normKey]; dup {
			return fmt.Errorf("插件 %s 存在重复的 notice_types.type: %q", m.ID, nt.Type)
		}
		seenNoticeTypes[normKey] = struct{}{}
		seenVars := make(map[string]struct{}, len(nt.Variables))
		for _, v := range nt.Variables {
			if !validNoticeVarNameRe.MatchString(v.Name) {
				return fmt.Errorf("插件 %s 的通知类型 %s 包含非法变量名: %q", m.ID, nt.Type, v.Name)
			}
			if _, dup := seenVars[v.Name]; dup {
				return fmt.Errorf("插件 %s 的通知类型 %s 存在重复变量名: %q", m.ID, nt.Type, v.Name)
			}
			seenVars[v.Name] = struct{}{}
		}
		if nt.Sample != nil && nt.Sample.Content != nil {
			switch pol := nt.Sample.Content.ImagePolicy; pol {
			case "", NotificationImagePolicyAuto, NotificationImagePolicyOmit, NotificationImagePolicyPrefer:
			default:
				return fmt.Errorf("插件 %s 的通知类型 %s 示例包含无效 image_policy: %q", m.ID, nt.Type, pol)
			}
			for _, lk := range nt.Sample.Content.Links {
				if strings.TrimSpace(lk.URL) != "" && !IsSafeNotificationURL(lk.URL) {
					return fmt.Errorf("插件 %s 的通知类型 %s 示例包含不安全链接协议: %q", m.ID, nt.Type, lk.URL)
				}
			}
		}
	}

	// HTTP 透明代理配置校验
	if m.HTTPProxy.MaxBodyMB < 0 || m.HTTPProxy.MaxBodyMB > MaxProxyMaxBodyMB {
		return fmt.Errorf("插件 %s 的 http_proxy.max_body_mb 超出范围 (1~%d): %d", m.ID, MaxProxyMaxBodyMB, m.HTTPProxy.MaxBodyMB)
	}
	if m.HTTPProxy.MaxConcurrency < 0 || m.HTTPProxy.MaxConcurrency > MaxProxyMaxConcurrency {
		return fmt.Errorf("插件 %s 的 http_proxy.max_concurrency 超出范围 (1~%d): %d", m.ID, MaxProxyMaxConcurrency, m.HTTPProxy.MaxConcurrency)
	}
	for _, rt := range m.HTTPProxy.Routes {
		if !strings.HasPrefix(rt.Prefix, "/") || strings.Contains(rt.Prefix, "..") {
			return fmt.Errorf("插件 %s 的 http_proxy.routes.prefix 不安全: %q", m.ID, rt.Prefix)
		}
		if rt.MinRole != "admin" && rt.MinRole != "user" {
			return fmt.Errorf("插件 %s 的 http_proxy.routes.min_role 无效: %q（仅允许 admin 或 user）", m.ID, rt.MinRole)
		}
	}

	// 公开 Webhook 回调路由声明严格校验（Fail-Closed）
	if len(m.HTTPProxy.PublicRoutes) > MaxPublicRoutesPerPlugin {
		return fmt.Errorf("插件 %s 的 http_proxy.public_routes 数量超过上限 (%d): %d", m.ID, MaxPublicRoutesPerPlugin, len(m.HTTPProxy.PublicRoutes))
	}
	seenPublicPaths := make(map[string]struct{}, len(m.HTTPProxy.PublicRoutes))
	for _, rt := range m.HTTPProxy.PublicRoutes {
		cleanPath, err := ValidatePublicRoutePath(rt.Path)
		if err != nil {
			return fmt.Errorf("插件 %s 的 %v", m.ID, err)
		}
		dupKey := strings.ToLower(cleanPath)
		if _, dup := seenPublicPaths[dupKey]; dup {
			return fmt.Errorf("插件 %s 的 http_proxy.public_routes 存在重复路径: %q", m.ID, cleanPath)
		}
		seenPublicPaths[dupKey] = struct{}{}

		if len(rt.Methods) == 0 {
			return fmt.Errorf("插件 %s 的 http_proxy.public_routes[%s] 缺少合法的 methods 声明", m.ID, cleanPath)
		}
		for _, method := range rt.Methods {
			if _, mErr := ValidatePublicRouteMethod(method); mErr != nil {
				return fmt.Errorf("插件 %s 的公开路由 %s: %v", m.ID, cleanPath, mErr)
			}
		}

		if rt.MaxBodyBytes < 0 || rt.MaxBodyBytes > MaxPublicRouteMaxBodyBytes {
			return fmt.Errorf("插件 %s 的公开路由 %s 的 max_body_bytes 超出范围 (1~%d): %d", m.ID, cleanPath, MaxPublicRouteMaxBodyBytes, rt.MaxBodyBytes)
		}

		if rt.RateLimit != nil {
			if rt.RateLimit.RequestsPerMinute < 0 || rt.RateLimit.RequestsPerMinute > MaxPublicRouteRatePerMinute {
				return fmt.Errorf("插件 %s 的公开路由 %s 的 rate_limit.requests_per_minute 超出范围 (1~%d): %d", m.ID, cleanPath, MaxPublicRouteRatePerMinute, rt.RateLimit.RequestsPerMinute)
			}
			if rt.RateLimit.Burst < 0 || rt.RateLimit.Burst > MaxPublicRouteRateBurst {
				return fmt.Errorf("插件 %s 的公开路由 %s 的 rate_limit.burst 超出范围 (1~%d): %d", m.ID, cleanPath, MaxPublicRouteRateBurst, rt.RateLimit.Burst)
			}
		}

		if len(rt.AllowedHeaders) > MaxPublicRouteAllowedHeaders {
			return fmt.Errorf("插件 %s 的公开路由 %s 的 allowed_headers 数量超过上限 (%d): %d", m.ID, cleanPath, MaxPublicRouteAllowedHeaders, len(rt.AllowedHeaders))
		}
		for _, hdr := range rt.AllowedHeaders {
			if _, hErr := ValidatePublicRouteAllowedHeader(hdr); hErr != nil {
				return fmt.Errorf("插件 %s 的公开路由 %s: %v", m.ID, cleanPath, hErr)
			}
		}
	}

	// 插件动作路由校验（Fail-Closed：未声明 min_role 默认 admin；严禁根路径 "/" 或保留前缀声明 user；
	// timeout_seconds 仅允许 0（沿用宿主默认/兜底）或 1..MaxActionRouteTimeoutSeconds，且禁止在根路径 "/" 声明全局超时）
	for _, rt := range m.ActionRoutes {
		cleanPrefix, err := ValidateActionRoutePrefix(rt.Prefix)
		if err != nil {
			return fmt.Errorf("插件 %s 的 %v", m.ID, err)
		}
		role := strings.ToLower(strings.TrimSpace(rt.MinRole))
		if role == "" {
			role = "admin"
		}
		if role != "admin" && role != "user" {
			return fmt.Errorf("插件 %s 的 action_routes.min_role 无效: %q（仅允许 admin 或 user）", m.ID, rt.MinRole)
		}
		if cleanPrefix == "/" && role == "user" {
			return fmt.Errorf("插件 %s 的 action_routes 禁止以根路径 '/' 声明 min_role: user", m.ID)
		}
		if rt.TimeoutSeconds < 0 || rt.TimeoutSeconds > MaxActionRouteTimeoutSeconds {
			return fmt.Errorf("插件 %s 的 action_routes.timeout_seconds 超出范围 (0~%d): %d", m.ID, MaxActionRouteTimeoutSeconds, rt.TimeoutSeconds)
		}
		if cleanPrefix == "/" && rt.TimeoutSeconds > 0 {
			return fmt.Errorf("插件 %s 的 action_routes 禁止以根路径 '/' 声明 timeout_seconds（请使用具名路径前缀）", m.ID)
		}
	}

	// 跨插件导出动作校验
	for _, exp := range m.Exports {
		if strings.Contains(exp, "..") || !validExportActionRe.MatchString(exp) {
			return fmt.Errorf("插件 %s 声明了非法的导出动作: %q", m.ID, exp)
		}
	}

	// 工作流动作校验
	seenWF := make(map[string]struct{}, len(m.WorkflowActions))
	for _, wf := range m.WorkflowActions {
		if !validIdentifierRe.MatchString(wf.ID) {
			return fmt.Errorf("插件 %s 声明了非法 workflow_actions.id: %q", m.ID, wf.ID)
		}
		if _, dup := seenWF[wf.ID]; dup {
			return fmt.Errorf("插件 %s 存在重复的 workflow_actions.id: %q", m.ID, wf.ID)
		}
		seenWF[wf.ID] = struct{}{}
	}

	// MCP 工具校验
	seenMCP := make(map[string]struct{}, len(m.MCPTools))
	for _, tool := range m.MCPTools {
		if !validMCPToolNameRe.MatchString(tool.Name) {
			return fmt.Errorf("插件 %s 声明了非法 mcp_tools.name: %q（仅允许 [A-Za-z0-9_-]，≤48 字符）", m.ID, tool.Name)
		}
		if _, dup := seenMCP[tool.Name]; dup {
			return fmt.Errorf("插件 %s 存在重复的 mcp_tools.name: %q", m.ID, tool.Name)
		}
		if len("plugin_"+nonMCPCharRe.ReplaceAllString(m.ID, "_")+"_"+tool.Name) > 64 {
			return fmt.Errorf("插件 %s 的 MCP 工具完整名称超过 64 字符上限: %q", m.ID, tool.Name)
		}
		seenMCP[tool.Name] = struct{}{}
	}

	// 静态定时任务校验（标准 5 段 Vixie Cron，拒绝空 ID、重复 ID 与非法表达式）
	seenCron := make(map[string]struct{}, len(m.CronJobs))
	for i, job := range m.CronJobs {
		jobID := strings.TrimSpace(job.ID)
		if jobID == "" {
			return fmt.Errorf("插件 %s 的 cron_jobs[%d] 缺少 id 字段", m.ID, i)
		}
		if _, dup := seenCron[jobID]; dup {
			return fmt.Errorf("插件 %s 存在重复的 cron_jobs.id: %q", m.ID, jobID)
		}
		seenCron[jobID] = struct{}{}
		if err := ValidateCronExpr(job.Expr); err != nil {
			return fmt.Errorf("插件 %s 的 cron_jobs[%q] 表达式无效: %w", m.ID, jobID, err)
		}
	}

	// 外部二进制依赖名校验
	for _, bin := range m.Requires.Binaries {
		if !validBinaryDepNameRe.MatchString(bin) || strings.Contains(bin, "..") {
			return fmt.Errorf("插件 %s 声明了非法的外部二进制依赖名: %q", m.ID, bin)
		}
	}

	// 资源配额校验
	if m.Resources.MaxMemoryMB < 0 {
		return fmt.Errorf("插件 %s 的 resources.max_memory_mb 不能为负数: %d", m.ID, m.Resources.MaxMemoryMB)
	}

	// UI 声明校验
	switch m.UI.Mode {
	case RenderModeJSONSchema, RenderModeESM, RenderModeHybrid:
	default:
		return fmt.Errorf("插件 %s 的 ui.mode 无效: %q", m.ID, m.UI.Mode)
	}
	if m.UI.ESMEntry != "" && (strings.Contains(m.UI.ESMEntry, "..") || strings.HasPrefix(m.UI.ESMEntry, "/") || strings.Contains(m.UI.ESMEntry, `\`) || strings.Contains(m.UI.ESMEntry, "://")) {
		return fmt.Errorf("插件 %s 的 ui.esm_entry 路径不安全: %q", m.ID, m.UI.ESMEntry)
	}
	if m.UI.ESMCSS != "" && (strings.Contains(m.UI.ESMCSS, "..") || strings.HasPrefix(m.UI.ESMCSS, "/") || strings.Contains(m.UI.ESMCSS, `\`) || strings.Contains(m.UI.ESMCSS, "://")) {
		return fmt.Errorf("插件 %s 的 ui.esm_css 路径不安全: %q", m.ID, m.UI.ESMCSS)
	}
	if m.UI.IframeEntry != "" && (strings.Contains(m.UI.IframeEntry, "..") || strings.HasPrefix(m.UI.IframeEntry, "/") || strings.Contains(m.UI.IframeEntry, `\`) || strings.Contains(m.UI.IframeEntry, "://")) {
		return fmt.Errorf("插件 %s 的 ui.iframe_entry 路径不安全: %q", m.ID, m.UI.IframeEntry)
	}
	switch m.UI.MountProtocol {
	case "", MountProtocolMount, MountProtocolLegacyReact, MountProtocolIframe:
	default:
		return fmt.Errorf("插件 %s 的 ui.mount_protocol 无效: %q", m.ID, m.UI.MountProtocol)
	}
	if err := m.validateDashboardWidgets(); err != nil {
		return err
	}
	return nil
}

// HasPermission 判断清单是否声明了指定权限。
func (m *Manifest) HasPermission(perm string) bool {
	target := strings.TrimSpace(perm)
	if target == "" {
		return false
	}
	for _, p := range m.Permissions {
		if strings.TrimSpace(p) == target {
			return true
		}
	}
	return false
}

// DeclaresCustomUI 判断清单是否声明了自定义前端界面（ESM 或沙箱 iframe），
// 此类自定义前端代码加载受高危权限 ui:esm 门禁保护。
func (m *Manifest) DeclaresCustomUI() bool {
	if m == nil {
		return false
	}
	if m.UI.Mode == RenderModeESM || m.UI.Mode == RenderModeHybrid {
		return true
	}
	if strings.TrimSpace(m.UI.ESMEntry) != "" || strings.TrimSpace(m.UI.IframeEntry) != "" {
		return true
	}
	return m.HasCustomDashboardWidget()
}

// HasHook 判断清单是否声明了指定 Hook。
func (m *Manifest) HasHook(hook string) bool {
	for _, h := range m.Hooks {
		if h == hook {
			return true
		}
	}
	return false
}

// SubscribesEvent 判断清单是否在 events 或 hooks 中订阅了指定事件。
func (m *Manifest) SubscribesEvent(eventType string) bool {
	for _, ev := range m.Events {
		if ev == eventType {
			return true
		}
	}
	return m.HasHook(eventType)
}

// HasExport 判断清单的 exports 白名单是否导出了指定动作（自动忽略前导斜杠）。
func (m *Manifest) HasExport(action string) bool {
	target := strings.TrimPrefix(strings.TrimSpace(action), "/")
	if target == "" {
		return false
	}
	for _, exp := range m.Exports {
		if strings.TrimPrefix(strings.TrimSpace(exp), "/") == target {
			return true
		}
	}
	return false
}

// EffectiveMaxBodyBytes 返回透明代理单次请求体最大字节数（默认 64MB，上限 256MB）。
func (m *Manifest) EffectiveMaxBodyBytes() int64 {
	mb := m.HTTPProxy.MaxBodyMB
	if mb <= 0 {
		mb = DefaultProxyMaxBodyMB
	}
	if mb > MaxProxyMaxBodyMB {
		mb = MaxProxyMaxBodyMB
	}
	return int64(mb) * 1024 * 1024
}

// EffectiveMaxConcurrency 返回透明代理单插件最大并发请求数（默认 8，上限 64）。
func (m *Manifest) EffectiveMaxConcurrency() int {
	c := m.HTTPProxy.MaxConcurrency
	if c <= 0 {
		c = DefaultProxyMaxConcurrency
	}
	if c > MaxProxyMaxConcurrency {
		c = MaxProxyMaxConcurrency
	}
	return c
}

// EffectiveMaxMemoryMB 返回进程组内存看门狗上限（默认 512MB）。
func (m *Manifest) EffectiveMaxMemoryMB() int {
	if m.Resources.MaxMemoryMB <= 0 {
		return DefaultMaxMemoryMB
	}
	return m.Resources.MaxMemoryMB
}

// FindPublicRoute 按精确路径查找插件已声明的公开回调路由（不做前缀通配匹配）。
func (m *Manifest) FindPublicRoute(routePath string) (PublicRouteSpec, bool) {
	if m == nil {
		return PublicRouteSpec{}, false
	}
	cleanTarget, err := ValidatePublicRoutePath(routePath)
	if err != nil {
		return PublicRouteSpec{}, false
	}
	for _, rt := range m.HTTPProxy.PublicRoutes {
		if cleanDecl, dErr := ValidatePublicRoutePath(rt.Path); dErr == nil && cleanDecl == cleanTarget {
			return rt, true
		}
	}
	return PublicRouteSpec{}, false
}

// PublicRouteURLPath 返回插件指定公开路由在宿主上的相对回调路径（如 "/api/v1/plugin/public/<id>/webhook"）。
func (m *Manifest) PublicRouteURLPath(routePath string) string {
	if m == nil || m.ID == "" {
		return ""
	}
	cleanPath, err := ValidatePublicRoutePath(routePath)
	if err != nil {
		return ""
	}
	return PublicRoutePathPrefix + url.PathEscape(m.ID) + cleanPath
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
