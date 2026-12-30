// Package mcp 实现 MoviePilot-Neo-Go L4 层的 MCP 2.0 Streamable HTTP 协议服务、
// 全部 33 个内建业务工具（含云盘离线/受控文件管理及过滤/识别/分类/目录规则管理）、4 个只读资源、3 个提示词模板，
// 以及 mpm_ 个人令牌安全体系与 REST 403 硬隔离中间件。
package mcp

import (
	"context"
	"encoding/json"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// SupportedProtocolVersions 支持协商的 MCP 协议版本（默认首位最新）。
var SupportedProtocolVersions = []string{
	"2025-11-25",
	"2025-06-18",
	"2024-11-05",
}

// DefaultProtocolVersion 默认协商的 MCP 协议版本。
const DefaultProtocolVersion = "2025-11-25"

// JSON-RPC 2.0 标准错误码。
const (
	RPCErrParseError     = -32700
	RPCErrInvalidRequest = -32600
	RPCErrMethodNotFound = -32601
	RPCErrInvalidParams  = -32602
	RPCErrInternalError  = -32603
	RPCErrForbidden      = -32003
)

// MCP 个人密钥标准权限范围（Scopes）。
const (
	ScopeRead      = "read"
	ScopeSubscribe = "subscribe"
	ScopeDownload  = "download"
	ScopeAdmin     = "admin"
)

// AllScopes 管理员与全局 API_TOKEN 拥有的完整权限范围。
var AllScopes = []string{ScopeRead, ScopeSubscribe, ScopeDownload, ScopeAdmin}

// DefaultUserScopes 普通非管理员用户默认授予的权限范围。
var DefaultUserScopes = []string{ScopeRead, ScopeSubscribe, ScopeDownload}

// ValidateAndNormalizeScopes 校验并去重归一化 MCP scopes 列表。
// 要求非空且每个元素必须属于 read|subscribe|download|admin 白名单；非管理员禁止包含 admin。
func ValidateAndNormalizeScopes(raw []string, allowAdmin bool) ([]string, error) {
	if len(raw) == 0 {
		return nil, ErrInvalidScopeEmpty
	}
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		switch item {
		case ScopeRead, ScopeSubscribe, ScopeDownload:
			seen[item] = struct{}{}
		case ScopeAdmin:
			if !allowAdmin {
				return nil, ErrAdminScopeForbidden
			}
			seen[item] = struct{}{}
		default:
			return nil, &InvalidScopeError{Scope: item}
		}
	}
	// 按固定标准顺序输出，保持响应确定性
	out := make([]string, 0, len(seen))
	for _, std := range AllScopes {
		if _, ok := seen[std]; ok {
			out = append(out, std)
		}
	}
	return out, nil
}

// InvalidScopeError 表示传入了未知的 MCP scope。
type InvalidScopeError struct {
	Scope string
}

func (e *InvalidScopeError) Error() string {
	return "不支持的 MCP 权限范围: " + e.Scope + "（仅支持 read, subscribe, download, admin）"
}

// Scope 校验错误定义。
var (
	ErrInvalidScopeEmpty   = &scopeStaticError{"MCP 权限范围 scopes 不能为空数组"}
	ErrAdminScopeForbidden = &scopeStaticError{"普通用户无权申请 admin 权限范围"}
)

type scopeStaticError struct {
	msg string
}

func (e *scopeStaticError) Error() string { return e.msg }

// Principal 表示已通过 MCP 鉴权的实时主体（区分全局 API_TOKEN 与个人 mpm_ 令牌）。
type Principal struct {
	AuthType       string   `json:"auth_type"` // global_api_token | personal_mcp_key
	IsAdmin        bool     `json:"is_admin"`
	Username       string   `json:"username"`
	UserID         int64    `json:"user_id,omitempty"`
	KeyID          string   `json:"key_id,omitempty"`
	Scopes         []string `json:"scopes,omitempty"`
	ScopesExplicit bool     `json:"-"` // 标记 scopes 已由密钥显式配置，即便过滤后为空也绝不回退默认权限
}

type principalContextKey struct{}

// ContextWithPrincipal 将已认证的 MCP 调用主体写入 context，供下游适配器读取真实权限。
func ContextWithPrincipal(ctx context.Context, p *Principal) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext 从 context 中读取当前 MCP 调用主体。
func PrincipalFromContext(ctx context.Context) (*Principal, bool) {
	if ctx == nil {
		return nil, false
	}
	p, ok := ctx.Value(principalContextKey{}).(*Principal)
	return p, ok && p != nil
}

// EffectiveScopes 返回主体当前生效的权限范围列表（兼容未显式填充 Scopes 的历史调用）。
func (p *Principal) EffectiveScopes() []string {
	if p == nil {
		return nil
	}
	if p.AuthType == "global_api_token" {
		return append([]string(nil), AllScopes...)
	}
	// 仅在未配置 scopes（nil 且未显式声明）时回退默认权限；已配置但被过滤为空必须 fail-closed 返回 0 权限
	if !p.ScopesExplicit && p.Scopes == nil {
		if p.IsAdmin {
			return append([]string(nil), AllScopes...)
		}
		return append([]string(nil), DefaultUserScopes...)
	}
	out := make([]string, 0, len(p.Scopes))
	for _, sc := range p.Scopes {
		switch sc {
		case ScopeRead, ScopeSubscribe, ScopeDownload:
			out = append(out, sc)
		case ScopeAdmin:
			if p.IsAdmin {
				out = append(out, sc)
			}
		}
	}
	return out
}

// HasScope 判断当前主体是否拥有指定 MCP 权限范围。
// admin 范围仅当主体同时具备 IsAdmin 身份且拥有 admin scope 时生效，且 admin scope 可覆盖所有子范围。
func (p *Principal) HasScope(required string) bool {
	if p == nil {
		return false
	}
	if required == "" {
		return true
	}
	effective := p.EffectiveScopes()
	hasAdmin := false
	hasTarget := false
	for _, sc := range effective {
		if sc == ScopeAdmin && p.IsAdmin {
			hasAdmin = true
		}
		if sc == required {
			hasTarget = true
		}
	}
	if required == ScopeAdmin {
		return p.IsAdmin && hasAdmin
	}
	return hasTarget || hasAdmin
}

// ToolAnnotations 对齐 MCP 2.0 工具行为注解规范。
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// ToolInfo 表示对外返回的单个 MCP 工具摘要。
type ToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations ToolAnnotations `json:"annotations"`
}

// ResourceInfo 表示对外返回的单个 MCP 只读资源摘要。
type ResourceInfo struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

// PromptArgument 表示提示词模板参数定义。
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// PromptInfo 表示对外返回的提示词模板摘要。
type PromptInfo struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Arguments   []PromptArgument `json:"arguments"`
}

// JSONRPCRequest 表示 JSON-RPC 2.0 请求帧。
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// JSONRPCErrorBody 表示 JSON-RPC 2.0 错误体。
type JSONRPCErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// JSONRPCResponse 表示 JSON-RPC 2.0 统一响应帧。
type JSONRPCResponse struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      any               `json:"id"`
	Result  any               `json:"result,omitempty"`
	Error   *JSONRPCErrorBody `json:"error,omitempty"`
}

// ==================== 后端业务窄接口（供 L4 internal/api 与 cmd/mp-neo 装配） ====================

// MediaExistResult 描述媒体库库存查询结果。
type MediaExistResult struct {
	Exists     bool             `json:"exists"`
	Recognized bool             `json:"recognized"`
	Server     string           `json:"server,omitempty"`
	ServerType string           `json:"server_type,omitempty"`
	ItemID     string           `json:"item_id,omitempty"`
	Media      *domain.MediaInfo `json:"media,omitempty"`
	Seasons    map[int][]int    `json:"seasons,omitempty"`
}

// MediaBackend 抽象媒体搜索、识别与库存检查业务能力。
type MediaBackend interface {
	Search(ctx context.Context, title, source string) (*domain.ParsedMedia, []domain.MediaInfo, error)
	Recognize(ctx context.Context, title, subtitle, source string) (*domain.ParsedMedia, *domain.MediaInfo, error)
	Exists(ctx context.Context, title string, tmdbID int, mtype domain.MediaType, season *int, server string) (*MediaExistResult, error)
}

// MediaSearchWithTypeBackend 为 MediaBackend 的可选扩展接口，支持在媒体搜索时透传显式媒体类型筛选。
type MediaSearchWithTypeBackend interface {
	SearchWithType(ctx context.Context, title, source string, mtype domain.MediaType) (*domain.ParsedMedia, []domain.MediaInfo, error)
}

// TorrentSearchItem 表示种子搜索结果项。
type TorrentSearchItem struct {
	Torrent domain.TorrentInfo  `json:"torrent"`
	Meta    *domain.ParsedMedia `json:"meta,omitempty"`
}

// TorrentSearchRequest 表示种子搜索参数。
type TorrentSearchRequest struct {
	Title      string           `json:"title,omitempty"`
	TMDBID     int              `json:"tmdbid,omitempty"`
	DoubanID   string           `json:"doubanid,omitempty"`
	BangumiID  int              `json:"bangumiid,omitempty"`
	Type       domain.MediaType `json:"type,omitempty"`
	Season     *int             `json:"season,omitempty"`
	Sites      []int64          `json:"sites,omitempty"`
	RuleGroups []string         `json:"rule_groups,omitempty"`
}

// TorrentBackend 抽象站点种子检索业务能力。
type TorrentBackend interface {
	Search(ctx context.Context, req TorrentSearchRequest) ([]TorrentSearchItem, error)
}

// SubscribeRecord 表示订阅完整记录（用于列表、归属校验与局部更新）。
type SubscribeRecord struct {
	ID                  int64    `json:"id"`
	Name                string   `json:"name"`
	Year                string   `json:"year,omitempty"`
	Type                string   `json:"type,omitempty"`
	Season              *int     `json:"season,omitempty"`
	TMDBID              int      `json:"tmdbid,omitempty"`
	DoubanID            string   `json:"doubanid,omitempty"`
	BangumiID           int      `json:"bangumiid,omitempty"`
	IMDBID              string   `json:"imdbid,omitempty"`
	MediaSource         string   `json:"media_source,omitempty"`
	MediaID             string   `json:"media_id,omitempty"`
	SearchIMDBID        int      `json:"search_imdbid,omitempty"`
	Username            string   `json:"username,omitempty"`
	State               string   `json:"state,omitempty"`
	TotalEpisode        int      `json:"total_episode"`
	StartEpisode        int      `json:"start_episode"`
	LackEpisode         int      `json:"lack_episode"`
	BestVersion            int      `json:"best_version"`
	BestVersionFull        int      `json:"best_version_full,omitempty"`
	BestVersionTimeoutDays *int     `json:"best_version_timeout_days,omitempty"`
	UpgradeMinDelta        int      `json:"upgrade_min_delta,omitempty"`
	SkipLibraryCheck    int      `json:"skip_library_check,omitempty"`
	IncludeVariants     int      `json:"include_variants,omitempty"`
	IncludeVariantTypes []string `json:"include_variant_types,omitempty"`
	VersionMode         string   `json:"version_mode,omitempty"`
	Quality             string   `json:"quality"`
	Resolution          string   `json:"resolution"`
	Effect              string   `json:"effect"`
	Include             string   `json:"include"`
	Exclude             string   `json:"exclude"`
	Filter              string   `json:"filter,omitempty"`
	FilterGroups        []string `json:"filter_groups"`
	Sites               []int64  `json:"sites"`
	SavePath            string   `json:"save_path"`
	TargetStorage       string   `json:"target_storage,omitempty"`
	Downloader          string   `json:"downloader"`
	ReleaseGroup        string   `json:"release_group,omitempty"`
	EpisodeOffset       string   `json:"episode_offset,omitempty"`
	Poster              string   `json:"poster,omitempty"`
	CustomWords         string   `json:"custom_words"`
	Keyword             string   `json:"keyword"`
	EpisodeGroup        string   `json:"episode_group,omitempty"`
	MediaCategory       string   `json:"media_category"`
	LastUpdate          string   `json:"last_update,omitempty"`
}

// SubscribeBackend 抽象订阅全生命周期读写与异步搜索触发能力。
type SubscribeBackend interface {
	List(ctx context.Context, state string) ([]SubscribeRecord, error)
	Get(ctx context.Context, id int64) (*SubscribeRecord, error)
	Add(ctx context.Context, username string, args map[string]any) (id int64, message string, err error)
	Update(ctx context.Context, id int64, safePatch map[string]any) (*SubscribeRecord, error)
	Delete(ctx context.Context, id int64) error
	TriggerSearch(ctx context.Context, id *int64, forceSearch bool) error
}

// DownloadItem 表示活跃下载任务。
type DownloadItem struct {
	Hash       string  `json:"hash"`
	Name       string  `json:"name"`
	Title      string  `json:"title,omitempty"`
	State      string  `json:"state,omitempty"`
	Progress   float64 `json:"progress"`
	Size       int64   `json:"size,omitempty"`
	Downloader string  `json:"downloader,omitempty"`
	SavePath   string  `json:"save_path,omitempty"`
}

// DownloadHistoryItem 表示下载历史记录。
type DownloadHistoryItem struct {
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	Year         string `json:"year,omitempty"`
	Type         string `json:"type,omitempty"`
	Seasons      string `json:"seasons,omitempty"`
	Episodes     string `json:"episodes,omitempty"`
	TorrentName  string `json:"torrent_name,omitempty"`
	TorrentSite  string `json:"torrent_site,omitempty"`
	Downloader   string `json:"downloader,omitempty"`
	DownloadHash string `json:"download_hash,omitempty"`
	Date         string `json:"date,omitempty"`
}

// DownloadBackend 抽象下载列表、任务控制、添加与历史查询能力。
type DownloadBackend interface {
	List(ctx context.Context, downloader string) ([]DownloadItem, error)
	Control(ctx context.Context, hash, action, downloader string) (bool, error)
	Add(ctx context.Context, username string, args map[string]any) (success bool, message string, data any, err error)
	History(ctx context.Context, page, count int) ([]DownloadHistoryItem, error)
}

// TransferHistoryItem 表示文件整理历史记录。
type TransferHistoryItem struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Year     string `json:"year,omitempty"`
	Type     string `json:"type,omitempty"`
	Seasons  string `json:"seasons,omitempty"`
	Episodes string `json:"episodes,omitempty"`
	Mode     string `json:"mode,omitempty"`
	Status   bool   `json:"status"`
	ErrMsg   string `json:"errmsg,omitempty"`
	Src      string `json:"src,omitempty"`
	Dest     string `json:"dest,omitempty"`
	Date     string `json:"date,omitempty"`
}

// TransferQueueTask 表示整理队列中的单个任务。
type TransferQueueTask struct {
	Name           string  `json:"name,omitempty"`
	Path           string  `json:"path,omitempty"`
	Size           int64   `json:"size,omitempty"`
	State          string  `json:"state,omitempty"`
	Mode           string  `json:"mode,omitempty"`
	Progress       float64 `json:"progress,omitempty"`
	StageLabel     string  `json:"stage_label,omitempty"`
	ContentVariant string  `json:"content_variant,omitempty"`
}

// TransferQueueJob 表示整理队列中按剧/季分组的任务组。
type TransferQueueJob struct {
	Title  string              `json:"title,omitempty"`
	Season *int                `json:"season,omitempty"`
	Tasks  []TransferQueueTask `json:"tasks,omitempty"`
}

// TransferBackend 抽象重命名预览、整理历史、队列查询与触发整理能力。
type TransferBackend interface {
	Preview(ctx context.Context, args map[string]any) (success bool, message string, data any, err error)
	History(ctx context.Context, title string, status *bool, page, count int) ([]TransferHistoryItem, error)
	Queue(ctx context.Context) ([]TransferQueueJob, error)
	RunAsync(ctx context.Context) error
}

// SiteSummary 表示严格脱敏后的站点摘要（严禁包含 Cookie/UA/APIKey/Token）。
type SiteSummary struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Domain           string `json:"domain"`
	IsActive         bool   `json:"is_active"`
	Pri              int    `json:"pri"`
	Public           bool   `json:"public"`
	RSSConfigured    bool   `json:"rss_configured"`
	CookieConfigured bool   `json:"cookie_configured"`
	LimitInterval    int    `json:"limit_interval,omitempty"`
	LimitCount       int    `json:"limit_count,omitempty"`
	LimitSeconds     int    `json:"limit_seconds,omitempty"`
}

// SiteBackend 抽象脱敏站点列表查询能力。
type SiteBackend interface {
	List(ctx context.Context, activeOnly bool) ([]SiteSummary, error)
}

// WorkflowSummary 表示工作流状态摘要。
type WorkflowSummary struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	State         string `json:"state,omitempty"`
	TriggerType   string `json:"trigger_type,omitempty"`
	Timer         string `json:"timer,omitempty"`
	EventType     string `json:"event_type,omitempty"`
	RunCount      int    `json:"run_count"`
	Result        string `json:"result,omitempty"`
	CurrentAction string `json:"current_action,omitempty"`
}

// WorkflowBackend 抽象工作流列表查询与执行触发能力。
type WorkflowBackend interface {
	List(ctx context.Context) ([]WorkflowSummary, error)
	Get(ctx context.Context, id int64) (*WorkflowSummary, error)
	Run(ctx context.Context, id int64, fromBegin bool) (success bool, message string, err error)
}

// LogQueryResult 表示结构化日志查询结果。
type LogQueryResult struct {
	HasMore bool               `json:"has_more"`
	Items   []domain.LogRecord `json:"items"`
}

// LogBackend 抽象结构化日志查询能力（对接 NeoLog v2）。
type LogBackend interface {
	Query(ctx context.Context, params domain.LogQueryParams) (*LogQueryResult, error)
}

// PluginToolSpec 描述由已运行插件动态挂载的 MCP 工具。
type PluginToolSpec struct {
	FullName       string         `json:"full_name"` // plugin_<id>_<tool>（仅 [a-zA-Z0-9_-]，≤ 64 字符）
	PluginID       string         `json:"plugin_id"`
	ToolName       string         `json:"tool_name"`
	Description    string         `json:"description,omitempty"`
	InputSchema    map[string]any `json:"input_schema,omitempty"`
	ReadOnly       bool           `json:"read_only"`
	AllowedForUser bool           `json:"allowed_for_user"` // 仅声明 read_only 且获用户授权快照后对普通 MCP 用户开放
}

// PluginToolBackend 抽象插件动态 MCP 工具发现与调用能力（由 L4 装配 pluginhost.Manager 适配）。
type PluginToolBackend interface {
	ListTools() []PluginToolSpec
	InvokeTool(ctx context.Context, pluginID, toolName string, args map[string]any, principal *Principal) (any, error)
}

// CloudOfflineTask 表示 115 离线下载任务追踪记录。
type CloudOfflineTask struct {
	StorageSlug   string  `json:"storage_slug,omitempty"`
	InfoHash      string  `json:"info_hash"`
	Name          string  `json:"name,omitempty"`
	WPPathID      string  `json:"wp_path_id,omitempty"`
	TargetCID     string  `json:"target_cid,omitempty"`
	Status        int     `json:"status"`
	Percent       float64 `json:"percent"`
	TransferState string  `json:"transfer_state,omitempty"`
	Retries       int     `json:"retries,omitempty"`
	LastError     string  `json:"last_error,omitempty"`
	UpdatedAt     string  `json:"updated_at,omitempty"`
}

// CloudOfflineSubmitItem 表示单条离线链接的提交结果。
type CloudOfflineSubmitItem struct {
	URL           string `json:"url"`
	InfoHash      string `json:"info_hash,omitempty"`
	Name          string `json:"name,omitempty"`
	WPPathID      string `json:"wp_path_id,omitempty"`
	TargetCID     string `json:"target_cid,omitempty"`
	TransferState string `json:"transfer_state,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// CloudOfflineSubmitResult 汇总批量提交 115 离线任务的分类结果。
type CloudOfflineSubmitResult struct {
	Submitted  []CloudOfflineSubmitItem `json:"submitted"`
	Duplicated []CloudOfflineSubmitItem `json:"duplicated"`
	Failed     []CloudOfflineSubmitItem `json:"failed"`
	WPPathID   string                   `json:"wp_path_id,omitempty"`
	TargetCID  string                   `json:"target_cid,omitempty"`
	Quota      map[string]any           `json:"quota,omitempty"`
}

// CloudFileItem 表示脱敏后的云盘文件/目录条目（严禁包含凭据）。
type CloudFileItem struct {
	Storage    string `json:"storage"`
	Type       string `json:"type"` // file | dir
	FileID     string `json:"fileid"`
	Name       string `json:"name"`
	Path       string `json:"path,omitempty"`
	Extension  string `json:"extension,omitempty"`
	Size       int64  `json:"size"`
	ModifyTime int64  `json:"modify_time,omitempty"`
}

// CloudDeletePreview 描述受控云盘删除的第一阶段（dry_run）目标快照。
type CloudDeletePreview struct {
	Storage            string `json:"storage"`
	FileID             string `json:"fileid"`
	Name               string `json:"name,omitempty"`
	Path               string `json:"path"`
	IsDir              bool   `json:"is_dir"`
	Size               int64  `json:"size,omitempty"`
	ChildCount         int    `json:"child_count,omitempty"`
	ChildCountTruncate bool   `json:"child_count_truncated,omitempty"`
}

// CloudDeleteResult 描述受控云盘删除的第二阶段执行结果。
type CloudDeleteResult struct {
	Success    bool   `json:"success"`
	Storage    string `json:"storage"`
	FileID     string `json:"fileid"`
	Path       string `json:"path"`
	IsDir      bool   `json:"is_dir"`
	RecycleBin bool   `json:"recycle_bin"`
	Message    string `json:"message"`
}

// CloudBackend 抽象 115 离线下载与 u115/u139/guangya 受控云盘文件浏览/删除能力（严禁暴露 local 存储）。
type CloudBackend interface {
	SubmitOffline(ctx context.Context, links []string, wpPathID, savePath, targetCID string) (*CloudOfflineSubmitResult, error)
	ListOfflineTasks(ctx context.Context, status string, refresh bool, limit int) (items []CloudOfflineTask, refreshed bool, quota map[string]any, err error)
	ListCloudFiles(ctx context.Context, storage, path, fileID string, limit int) ([]CloudFileItem, error)
	PreviewDeleteCloudFile(ctx context.Context, storage, path, fileID string, allowDir bool) (*CloudDeletePreview, error)
	DeleteCloudFile(ctx context.Context, actor, keyID, storage, fileID, path string, isDir bool) (*CloudDeleteResult, error)
}

// ==================== 规则与策略管理窄接口（过滤规则 / 识别词 / 二级分类 / 目录规则） ====================

// FilterRuleSceneBindings 表示搜索/订阅/洗版三个场景绑定的有序过滤规则组名称列表。
type FilterRuleSceneBindings struct {
	Search      []string `json:"search"`
	Subscribe   []string `json:"subscribe"`
	BestVersion []string `json:"best_version"`
}

// FilterRulesSnapshot 汇总当前生效的过滤规则与默认过滤/订阅策略快照。
type FilterRulesSnapshot struct {
	Section                string                           `json:"section"`
	Profiles               []domain.StructuredFilterProfile `json:"profiles,omitempty"`
	CustomRules            []domain.CustomFilterRule        `json:"custom_rules,omitempty"`
	SceneBindings          *FilterRuleSceneBindings         `json:"scene_bindings,omitempty"`
	SubscribeCategoryRules []map[string]any                 `json:"subscribe_category_rules,omitempty"`
	Defaults               map[string]any                   `json:"defaults,omitempty"`
}

// FilterRulesUpdateRequest 描述对过滤规则与策略的编辑请求（支持 replace/upsert/delete 与 dry_run 校验预览）。
type FilterRulesUpdateRequest struct {
	Target                 string                           `json:"target"` // profiles | custom_rules | scene_bindings | subscribe_category_rules | defaults
	Action                 string                           `json:"action"` // replace | upsert | delete
	DryRun                 bool                             `json:"dry_run,omitempty"`
	Profiles               []domain.StructuredFilterProfile `json:"profiles,omitempty"`
	Profile                *domain.StructuredFilterProfile  `json:"profile,omitempty"`
	CustomRules            []domain.CustomFilterRule        `json:"custom_rules,omitempty"`
	CustomRule             *domain.CustomFilterRule         `json:"custom_rule,omitempty"`
	SceneBindings          map[string][]string              `json:"scene_bindings,omitempty"`
	SubscribeCategoryRules []map[string]any                 `json:"subscribe_category_rules,omitempty"`
	Defaults               map[string]any                   `json:"defaults,omitempty"`
	ID                     string                           `json:"id,omitempty"`
	Name                   string                           `json:"name,omitempty"`
}

// FilterRulesUpdateResult 返回规则编辑结果、受影响键名与可选体检报告。
type FilterRulesUpdateResult struct {
	Success     bool           `json:"success"`
	DryRun      bool           `json:"dry_run"`
	Target      string         `json:"target"`
	Action      string         `json:"action"`
	UpdatedKeys []string       `json:"updated_keys,omitempty"`
	Count       int            `json:"count,omitempty"`
	Message     string         `json:"message"`
	Diagnostics any            `json:"diagnostics,omitempty"`
	Snapshot    map[string]any `json:"snapshot,omitempty"`
}

// FilterRuleTestCandidate 描述规则 PK 测试中的单条种子候选。
type FilterRuleTestCandidate struct {
	Title       string  `json:"title"`
	Subtitle    string  `json:"subtitle,omitempty"`
	SizeBytes   int64   `json:"size_bytes,omitempty"`
	Seeders     int     `json:"seeders,omitempty"`
	SiteName    string  `json:"site_name,omitempty"`
	FreePercent float64 `json:"free_percent,omitempty"`
}

// FilterRuleTestRequest 描述单种子测试（single）、多候选排序（pk）或规则健康体检（diagnose）请求。
type FilterRuleTestRequest struct {
	Mode          string                           `json:"mode"` // single | pk | diagnose
	ProfileName   string                           `json:"profile_name,omitempty"`
	Scene         string                           `json:"scene,omitempty"`
	MediaType     string                           `json:"media_type,omitempty"`
	Category      string                           `json:"category,omitempty"`
	Title         string                           `json:"title,omitempty"`
	Subtitle      string                           `json:"subtitle,omitempty"`
	Seeders       int                              `json:"seeders,omitempty"`
	FreePercent   float64                          `json:"free_percent,omitempty"`
	HasFree       bool                             `json:"-"`
	InlineProfile *domain.StructuredFilterProfile  `json:"inline_profile,omitempty"`
	Candidates    []FilterRuleTestCandidate        `json:"candidates,omitempty"`
	Profiles      []domain.StructuredFilterProfile `json:"profiles,omitempty"`
	HasProfiles   bool                             `json:"-"`
	CustomRules   []domain.CustomFilterRule        `json:"custom_rules,omitempty"`
	HasCustom     bool                             `json:"-"`
}

// RecognitionWordsSnapshot 汇总 NeoLex 识别词、制作组、变体/集数规则、整理屏蔽词与重命名模板。
type RecognitionWordsSnapshot struct {
	Section              string           `json:"section"`
	CustomIdentifiers    []string         `json:"custom_identifiers,omitempty"`
	CustomReleaseGroups  []string         `json:"custom_release_groups,omitempty"`
	ContentVariantRules  []string         `json:"content_variant_rules,omitempty"`
	EpisodeFormatRules   []map[string]any `json:"episode_format_rules,omitempty"`
	TransferExcludeWords []string         `json:"transfer_exclude_words,omitempty"`
	TransferExcludeTags  []string         `json:"transfer_exclude_tags,omitempty"`
	Customization        []string         `json:"customization,omitempty"`
	CustomizationMarkers []string         `json:"customization_markers,omitempty"`
	MovieRenameFormat    string           `json:"movie_rename_format,omitempty"`
	TVRenameFormat       string           `json:"tv_rename_format,omitempty"`
}

// RecognitionWordsUpdateRequest 描述识别词与整理/重命名规则更新请求。
type RecognitionWordsUpdateRequest struct {
	Target            string           `json:"target"` // custom_identifiers | custom_release_groups | content_variant_rules | episode_format_rules | transfer_exclude_words | transfer_exclude_tags | customization | customization_markers | rename_formats
	Mode              string           `json:"mode"`   // replace | append | remove
	DryRun            bool             `json:"dry_run,omitempty"`
	Items             []string         `json:"items,omitempty"`
	EpisodeRules      []map[string]any `json:"episode_format_rules,omitempty"`
	MovieRenameFormat *string          `json:"movie_rename_format,omitempty"`
	TVRenameFormat    *string          `json:"tv_rename_format,omitempty"`
}

// RecognitionWordsUpdateResult 描述识别词/整理规则更新结果。
type RecognitionWordsUpdateResult struct {
	Success     bool           `json:"success"`
	DryRun      bool           `json:"dry_run"`
	Target      string         `json:"target"`
	Mode        string         `json:"mode"`
	UpdatedKeys []string       `json:"updated_keys,omitempty"`
	Count       int            `json:"count,omitempty"`
	Message     string         `json:"message"`
	Snapshot    map[string]any `json:"snapshot,omitempty"`
}

// CategoryRulesSnapshot 描述二级分类策略（结构化 + YAML）及可选目录整理规则。
type CategoryRulesSnapshot struct {
	Source      string           `json:"source"`
	YAML        string           `json:"yaml"`
	Config      map[string]any   `json:"config"`
	Directories []map[string]any `json:"directories,omitempty"`
}

// CategoryRulesUpdateRequest 描述二级分类策略或目录整理规则（Directories）更新请求。
type CategoryRulesUpdateRequest struct {
	Target      string           `json:"target"` // category | directories
	Action      string           `json:"action"` // replace | upsert | delete
	DryRun      bool             `json:"dry_run,omitempty"`
	YAML        string           `json:"yaml,omitempty"`
	Movie       any              `json:"movie,omitempty"`
	TV          any              `json:"tv,omitempty"`
	Directories []map[string]any `json:"directories,omitempty"`
	Directory   map[string]any   `json:"directory,omitempty"`
	Name        string           `json:"name,omitempty"`
}

// CategoryRulesUpdateResult 描述二级分类/目录规则更新结果。
type CategoryRulesUpdateResult struct {
	Success     bool           `json:"success"`
	DryRun      bool           `json:"dry_run"`
	Target      string         `json:"target"`
	Action      string         `json:"action"`
	UpdatedKeys []string       `json:"updated_keys,omitempty"`
	Count       int            `json:"count,omitempty"`
	Message     string         `json:"message"`
	Snapshot    map[string]any `json:"snapshot,omitempty"`
}

// RuleBackend 抽象过滤规则、规则测试/体检、识别词/重命名模板与二级分类/目录规则的统一读写能力。
type RuleBackend interface {
	GetFilterRules(ctx context.Context, section string) (*FilterRulesSnapshot, error)
	UpdateFilterRules(ctx context.Context, actor string, req FilterRulesUpdateRequest) (*FilterRulesUpdateResult, error)
	TestFilterRules(ctx context.Context, req FilterRuleTestRequest) (map[string]any, error)
	GetRecognitionWords(ctx context.Context, section string) (*RecognitionWordsSnapshot, error)
	UpdateRecognitionWords(ctx context.Context, actor string, req RecognitionWordsUpdateRequest) (*RecognitionWordsUpdateResult, error)
	GetCategoryRules(ctx context.Context, includeDirectories bool) (*CategoryRulesSnapshot, error)
	UpdateCategoryRules(ctx context.Context, actor string, req CategoryRulesUpdateRequest) (*CategoryRulesUpdateResult, error)
}

// Backend 汇总 MCP Server 所需的全部业务窄接口。
type Backend struct {
	Version                  string
	Superuser                string
	TVRenameFormatHasVariant func() bool

	Media     MediaBackend
	Torrent   TorrentBackend
	Subscribe SubscribeBackend
	Download  DownloadBackend
	Transfer  TransferBackend
	Site      SiteBackend
	Workflow  WorkflowBackend
	Logs      LogBackend
	Cloud     CloudBackend
	Rules     RuleBackend
	Plugins   PluginToolBackend
	Events    domain.EventPublisher

	Clock func() time.Time
}

func (b *Backend) version() string {
	if b != nil && b.Version != "" {
		return b.Version
	}
	return "dev"
}

func (b *Backend) superuser() string {
	if b != nil && b.Superuser != "" {
		return b.Superuser
	}
	return "admin"
}
