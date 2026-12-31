package pluginsdk

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// 宿主向插件子进程注入的标准环境变量。
const (
	EnvPluginID      = "MP_PLUGIN_ID"
	EnvPluginSocket  = "MP_PLUGIN_SOCKET"
	EnvHostSocket    = "MP_HOST_SOCKET"
	EnvHostToken     = "MP_HOST_TOKEN"
	EnvPluginDir     = "MP_PLUGIN_DIR"
	EnvParentWatch   = "MP_PARENT_WATCH"    // 宿主设为 "stdin" 时，SDK 监听 stdin EOF 自动优雅退出
	EnvPluginDataDir = "MP_PLUGIN_DATA_DIR" // 插件持久化私有目录 <CONFIG_DIR>/plugin_data/<id>
	EnvPluginTempDir = "MP_PLUGIN_TEMP_DIR" // 插件临时工作目录 <CONFIG_DIR>/plugin_tmp/<id>（启动时清 24h 前文件）
	EnvCoreVersion   = "MP_CORE_VERSION"    // 当前宿主核心版本号（如 v1.0.16、v1.0.16-dev.<sha> 或 dev）
	EnvPluginBinPref = "MP_PLUGIN_BIN_"     // 探测到的外部依赖二进制路径环境变量前缀（如 MP_PLUGIN_BIN_FFMPEG）
)

// 内部 HTTP 头名称（所有入站 X-MP-* 与 Authorization/Cookie 均由宿主透明代理清洗后重新注入）。
const (
	HeaderPluginToken       = "X-Plugin-Token"
	HeaderMPPluginToken     = "X-MP-Plugin-Token"
	HeaderActor             = "X-MP-Actor"
	HeaderRole              = "X-MP-Role" // admin | user
	HeaderIsSuperuser       = "X-MP-Is-Superuser"
	HeaderTraceID           = "X-MP-Trace-ID"
	HeaderPublicRoute       = "X-MP-Public-Route" // 公开回调路由来源标记（宿主强制覆写为 "true"）
	HeaderClientIP          = "X-MP-Client-IP"    // 公开回调路由经宿主可信代理解析后的客户端真实 IP
	HeaderPluginID          = "X-MP-Plugin-ID"    // 公开回调路由命中的规范插件 ID
	HeaderCallerPlugin      = "X-MP-Caller-Plugin"
	HeaderCallDepth         = "X-MP-Call-Depth"
	HeaderMediaConvertDepth = "X-MP-Media-Convert-Depth" // 动态媒体来源跨源转换递归深度（防重入死循环）
	HeaderMediaConvertTrail = "X-MP-Media-Convert-Trail" // 动态媒体来源跨源转换已访问来源/插件链路标记
	HeaderHostRejectReason  = "X-MP-Host-Reject-Reason"  // 区分宿主 403 拒绝类型：auth（权限/令牌）| policy（SSRF/安全策略）
	HeaderConfigRevision    = "X-Config-Revision"        // 插件配置单调递增修订版本号（十进制无符号整数）
	HeaderETag              = "ETag"                     // 插件配置乐观锁实体标签（如 "cfg-rev-1"）
	HeaderIfMatch           = "If-Match"                 // 插件配置条件写入乐观锁请求头
)

// 宿主能力桥 403 拒绝原因标准枚举（写入 HeaderHostRejectReason）。
const (
	HostRejectReasonAuth   = "auth"
	HostRejectReasonPolicy = "policy"
)

// 宿主能力桥结构化错误码枚举。
const (
	HostErrorCodeRateLimited      = "rate_limited"
	HostErrorCodeResponseTooLarge = "response_too_large"
)

// MaxNetFetchResponseBytes 为宿主 /host/v1/net/fetch 单次允许读取的上游响应体最大字节数（8 MiB）。
const MaxNetFetchResponseBytes int64 = 8 << 20

// MaxNetFetchSetCookies 为宿主 /host/v1/net/fetch 单次响应允许返回的最大 Set-Cookie 条数上限。
const MaxNetFetchSetCookies = 64

// MaxNetFetchSetCookieBytes 为宿主 /host/v1/net/fetch 单条 Set-Cookie 值的最大字节上限（4 KiB）。
const MaxNetFetchSetCookieBytes = 4 << 10

// MaxNetFetchLocationBytes 为宿主 /host/v1/net/fetch 禁跟随 3xx 场景下清洗后 Location 的最大字节上限（4 KiB）。
const MaxNetFetchLocationBytes = 4 << 10

// APIResponse 是 MoviePilot 插件动作标准响应信封。
type APIResponse struct {
	Success bool   `json:"success"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

// HostRateLimitErrorResponse 是宿主能力桥返回 HTTP 429 限流拒绝时的结构化错误载荷（向后兼容 APIResponse）。
type HostRateLimitErrorResponse struct {
	Success    bool   `json:"success"`
	Code       string `json:"code"`
	Message    string `json:"message,omitempty"`
	RetryAfter int    `json:"retry_after,omitempty"`
}

// 宿主运行时能力特性标识（通过 InitRequest.HostFeatures 与 GET /host/v1/capabilities 暴露，
// 供插件按特性探测并优雅降级，避免为小增量能力一刀切抬高 min_core_version）。
const (
	HostFeatureCapabilitiesEndpoint = "host.capabilities.v1"
	HostFeatureSiteFetch            = "site.fetch.v1"
	HostFeatureSiteFetchAPI         = "site.fetch.api.v1"
	HostFeatureSiteFetchTorrent     = "site.fetch_torrent.v1"
	HostFeatureSiteRateLimit        = "site.rate_limit.v1"
	// HostFeatureSiteBrowse 表示宿主支持 POST /host/v1/sites/browse，按站点 Schema 浏览最新候选种子（空 keyword）或站内搜索。
	HostFeatureSiteBrowse = "site.browse.v1"
	// HostFeatureSiteBrowseTicket 表示 BrowseSite 候选项可携带短时 DownloadTicket，供 FetchSiteTorrent 安全解析（签名下载链接不出宿主）。
	HostFeatureSiteBrowseTicket = "site.browse.ticket.v1"
	// HostFeatureSiteUserData 表示宿主支持 GET /host/v1/sites/user-data 脱敏只读每站点最新用户统计接口（需独立只读权限 site:userdata:read）。
	HostFeatureSiteUserData = "site.userdata.v1"
	// HostFeatureSiteUserDataStatus 表示 SiteUserDataItem 暴露脱敏刷新状态（last_refresh_ok/last_refresh_at/last_error_code/seeding_size_known）、失败最小投影及 site.userdata.refreshed 事件。
	HostFeatureSiteUserDataStatus = "site.userdata_status.v1"
	// HostFeatureSiteUserDataRefresh 表示宿主支持受控 POST /host/v1/sites/user-data/refresh 插件触发刷新接口（需独立高危权限 site:userdata:refresh，含冷却限流与并发合并）。
	HostFeatureSiteUserDataRefresh = "site.userdata_refresh.v1"
	// HostFeatureSiteSummaryURL 表示 SiteSummary 包含经严格脱敏（剥离 userinfo/query/fragment，仅 http/https）的 url 字段。
	HostFeatureSiteSummaryURL             = "site.summary_url.v1"
	HostFeatureSubscribeSkipNotify        = "subscribe.skip_notify.v1"
	HostFeatureSubscribeControl           = "subscribe.control.v1"
	HostFeatureSubscribeMutation          = "subscribe.mutation.v1"
	HostFeatureSubscribeRollbackEpisodes  = "subscribe.rollback_episodes.v1"
	HostFeatureSubscribeResolveMissing    = "subscribe.resolve_missing.v1"
	HostFeatureSubscribeCRUD              = "subscribe.crud.v1"
	HostFeatureSubscribeCandidateEvidence = "subscribe.candidate_evidence.v1"
	HostFeatureLibraryLite                = "library.lite.v1"
	HostFeatureTransferSafetyPaging       = "transfer.safety_index.paging.v1"
	HostFeatureTransferHistoryDelete      = "transfer.history_delete.v1"
	// HostFeatureTransferHistoryDeleteGuard 表示插件桥 POST /host/v1/transfer/history/delete 遵循安全删除契约：
	// delete_src=true 仅删除源文件本身而不隐式联动删种，并支持显式 delete_strm 独立控制关联 STRM 删除。
	HostFeatureTransferHistoryDeleteGuard   = "transfer.history_delete_guard.v1"
	HostFeatureHistoryRead                  = "history.read.v1"
	HostFeatureTransferRenameHook           = "hook.transfer_rename.v1"
	HostFeatureEpisodeRemapHook             = "hook.episode_remap.v1"
	HostFeatureSubscribeCompletionCheckHook = "hook.subscribe_completion_check.v1"
	HostFeatureSubscribeEpisodesRefreshHook = "hook.subscribe_episodes_refresh.v1"
	HostFeatureResourcePipelineHooks        = "hook.resource_pipeline.v1"
	HostFeatureTransferInterceptHook        = "hook.transfer_intercept.v1"
	HostFeaturePluginDataResetHook          = "hook.plugin_data_reset.v1"
	HostFeatureTMDBTVEpisodes               = "metadata.tmdb_episodes.v1"
	// HostFeatureMetadataSearchIMDB 表示宿主 SearchMedia / GetDetail 支持 imdb 源及 imdb_id 字段转换并返回标准化影视详情（含 TMDB ID）。
	HostFeatureMetadataSearchIMDB = "metadata.search.imdb.v1"
	// HostFeatureTMDBEpisodeGroup 表示宿主支持在 GET /host/v1/metadata/tmdb/tv/{id}/episodes 上传入可选 episode_group 参数获取剧集分组季集列表。
	HostFeatureTMDBEpisodeGroup = "metadata.tmdb_episode_group.v1"
	// HostFeatureMetadataReleaseDate 表示宿主在 TMDBMetadataResponse 与 MediaRecognizeResponse 中投影规范化的 release_date（YYYY-MM-DD）字段。
	HostFeatureMetadataReleaseDate = "metadata.release_date.v1"
	// HostFeatureMetadataIdentityConvertSeason 表示宿主 SearchMedia 支持可选 Season 参数并在非 TMDB 身份转换与兜底匹配中按季匹配 TMDB 条目。
	HostFeatureMetadataIdentityConvertSeason = "metadata.identity_convert.season.v1"
	// HostFeatureMetadataIdentityConvertDynamic 表示宿主支持通过 media.recognize_convert 同步钩子执行受控的插件动态 MediaSource 跨源身份转换。
	HostFeatureMetadataIdentityConvertDynamic = "metadata.identity_convert.dynamic.v1"
	HostFeatureDownloadContext                = "download.context.v1"
	HostFeatureNetFetch                       = "net.fetch.v1"
	// HostFeatureNetFetchPut 表示宿主 /host/v1/net/fetch 支持 PUT 方法及请求体。
	HostFeatureNetFetchPut = "net.fetch.put.v1"
	// HostFeatureNetFetchNoRedirect 表示宿主 /host/v1/net/fetch 支持 NetFetchRequest.FollowRedirects=false 禁用重定向跟随。
	HostFeatureNetFetchNoRedirect = "net.fetch.no_redirect.v1"
	// HostFeatureNetFetchResponseHeaders 表示宿主 /host/v1/net/fetch 响应头白名单包含安全诊断头（X-Request-Id、X-Trace-Id、CF-Ray）。
	HostFeatureNetFetchResponseHeaders = "net.fetch.response_headers.v1"
	// HostFeatureNetFetchCookies 表示宿主 /host/v1/net/fetch 支持 NetFetchRequest.IncludeResponseCookies=true 显式 opt-in 返回响应 SetCookies 列表。
	HostFeatureNetFetchCookies = "net.fetch.cookies.v1"
	// HostFeatureNetFetchRedirectLocation 表示宿主 /host/v1/net/fetch 在 FollowRedirects=false 且返回 3xx 时返回清洗后的 Location 字段。
	HostFeatureNetFetchRedirectLocation = "net.fetch.redirect_location.v1"
	HostFeatureStorageBridge            = "storage.bridge.v1"
	HostFeatureStorageDelete            = "storage.delete.v1"
	// HostFeatureStorageMove 表示宿主支持 POST /host/v1/storage/move 受控本地文件/目录移动（需独立高危权限 storage:move）。
	HostFeatureStorageMove    = "storage.move.v1"
	HostFeatureMediaRecognize = "media.recognize.v1"
	// HostFeatureMediaRecognizeIdentity 表示宿主 /host/v1/media/recognize 响应显式区分「元数据识别成功」与「仅本地解析」，
	// 提供 recognized、规范化 media_source / media_id，以及元数据查询瞬时异常降级信号 degraded / error_code。
	HostFeatureMediaRecognizeIdentity = "media.recognize.identity.v1"
	// HostFeatureMediaScrapeLocal 表示宿主支持 POST /host/v1/media/scrape/local 受控本地媒体刮削（复用高危权限 storage:write，支持请求级 mode 覆盖模式）。
	HostFeatureMediaScrapeLocal   = "media.scrape.local.v1"
	HostFeatureMediaServerRefresh = "mediaserver.refresh.v1"
	HostFeatureCrossPluginRPC     = "plugin.call.v1"
	// HostFeatureActionMinRole 表示宿主支持 manifest.action_routes 动作级 min_role 白名单，
	// 并在转发至插件 UDS /action/* 时剥离伪造入站头、注入宿主权威的 X-MP-Actor 与 X-MP-Role。
	HostFeatureActionMinRole = "plugin.action_min_role.v1"
	// HostFeatureActionTimeout 表示宿主支持 manifest.action_routes[].timeout_seconds 动作级声明式超时（上限 600s）。
	HostFeatureActionTimeout = "plugin.action_timeout.v1"
	// HostFeaturePublicRoutes 表示宿主支持 manifest.http_proxy.public_routes（需 public:route 高危权限授权）的公开 Webhook 回调路由。
	HostFeaturePublicRoutes = "plugin.public_routes.v1"
	HostFeatureUIESMCSS     = "ui.esm_css.v1"
	// HostFeatureUIDirectoryPicker 表示宿主社区 iframe Bridge v2 支持受限白名单（configured_roots）宿主渲染目录选择器 pickDirectory（需插件声明并获授 storage:read）。
	HostFeatureUIDirectoryPicker = "ui.directory_picker.v1"
	// HostFeatureDashboardWidgets 表示宿主支持插件通过 manifest.ui.dashboard_widget(s) 注册声明式或自定义 ESM 仪表盘组件。
	HostFeatureDashboardWidgets  = "ui.dashboard_widgets.v1"
	HostFeatureAnnualStats       = "stats.annual.v1"
	HostFeatureDownloaderControl = "downloader.control.v1"
	// HostFeatureDownloaderDeleteGuard 表示宿主会按 DeleteTorrentRequest.AddedOn 执行删种代际校验（不匹配即拒绝删除）。
	HostFeatureDownloaderDeleteGuard = "downloader.delete_guard.v1"
	// HostFeatureDownloaderTrackers 表示下载器快照（及按需单种上下文）暴露严格脱敏的 trackers 列表（仅保留 scheme://host[:port]，去重保序，全量快照零 N+1 放大）。
	// Transmission、rTorrent 及 qBittorrent >= 5.1（Web API >= 2.11.4，经 /api/v2/torrents/info?includeTrackers=true）快照返回全量脱敏 trackers；
	// 旧版 qBittorrent 快照平稳回退单条 info.tracker；GetDownloadContext 仅对命中下载历史行的任务按需补查全量 trackers。
	HostFeatureDownloaderTrackers = "downloader.trackers.v1"
	// HostFeatureDownloaderFileSelection 表示下载器快照零额外 RPC 暴露部分勾选与整包完整度字段（total_size / selected_size / has_unwanted_files / all_files_complete），
	// 且 TransferTorrent 默认继承源下载器的未勾选文件状态。
	HostFeatureDownloaderFileSelection = "downloader.file_selection.v1"
	// HostFeatureDownloaderTransferWarningCode 表示 TransferTorrentResponse 通过可选 warning_code
	// 结构化表达转种部分成功与文件勾选护栏告警语义。
	HostFeatureDownloaderTransferWarningCode = "downloader.transfer.warning_code.v1"
	// HostFeatureDownloaderFiles 表示宿主支持 POST /host/v1/downloaders/files 读取指定种子的文件清单（qBittorrent / Transmission / rTorrent 通用，需 downloader:read）。
	HostFeatureDownloaderFiles = "downloader.files.v1"
	// HostFeatureDownloaderAddSkipSystemTags 表示宿主加种接口尊重 skip_system_tags 字段（为 true 时不追加系统必需标签 TORRENT_TAG）。
	HostFeatureDownloaderAddSkipSystemTags = "downloader.add.skip_system_tags.v1"
	// HostFeatureEventDownloadAddedContext 表示 download.added 事件携带脱敏站点名、媒体类型、题材 ID 及规范媒体身份上下文（零额外阻塞 IO）。
	HostFeatureEventDownloadAddedContext = "event.download_added.context.v1"
	// HostFeatureEventDownloadAddedTitleFallback 表示 download.added 事件支持 title_is_fallback 标记，
	// 用于区分真实元数据标题（false/省略）与未识别回退标题（metainfo 干净片名或种子资源名，true）。
	HostFeatureEventDownloadAddedTitleFallback = "event.download_added.title_fallback.v1"
	// HostFeatureHistoryMediaIdentity 表示 DownloadHistoryItem 暴露只读规范媒体身份投影（media_source / media_id）。
	HostFeatureHistoryMediaIdentity = "history.media_identity.v1"
	// HostFeatureTransferHistoryContext 表示整理历史桥（GET /host/v1/transfer/history 游标与过滤模式）在 TransferHistoryEntry 中暴露只读规范媒体身份（media_source / media_id）与剧集组（episode_group）。
	HostFeatureTransferHistoryContext = "transfer.history_context.v1"
	// HostFeatureTransferHistoryFilterIdentity 表示整理历史桥（GET /host/v1/transfer/history 过滤模式）支持按规范投影媒体身份（media_source / media_id）、可选 tmdbid 与 type（movie / tv）过滤。
	HostFeatureTransferHistoryFilterIdentity = "transfer.history_filter_identity.v1"
	// HostFeatureEventTransferCompleteContext 表示 transfer.complete 事件在 TransferCompleteEventData 中零额外 IO 透传规范媒体身份（media_source / media_id）与剧集组（episode_group）。
	HostFeatureEventTransferCompleteContext = "event.transfer_complete.context.v1"
	// HostFeatureDownloaderTagInventory 表示宿主支持受控下载器标签清册查询与标签定义删除（仅 qBittorrent 支持）。
	HostFeatureDownloaderTagInventory = "downloader.tag_inventory.v1"
	// HostFeatureDownloaderSyncChanges 表示宿主支持受控下载器删种/增量变更游标查询（仅 qBittorrent 支持，严格脱敏投影）。
	HostFeatureDownloaderSyncChanges = "downloader.sync_changes.v1"
	// HostFeatureMediaServerLibraryMedia 表示宿主支持受控 Emby/Jellyfin 媒体服务器列表、媒体库列表、媒体库条目列表及条目图片原始字节只读桥接（需 mediaserver:read）。
	HostFeatureMediaServerLibraryMedia = "mediaserver.library_media.v1"
	// HostFeatureMediaServerLibraryArtworkWrite 表示宿主支持受控 Emby/Jellyfin 媒体库主封面上传桥接（复用 mediaserver:write）。
	HostFeatureMediaServerLibraryArtworkWrite = "mediaserver.library_artwork.write.v1"
	// HostFeatureEventMediaScrapedDetails 表示 media.scraped 事件向后兼容携带脱敏可选字段（media_source/media_id/generated_files/items，零本地目录路径与凭据）。
	HostFeatureEventMediaScrapedDetails = "event.media_scraped.details.v1"
	// HostFeatureMediaExistsLibraries 表示 POST /host/v1/media/exists 支持 media_source/media_id/media_type 兼容入参，并返回 exists 与 Emby/Jellyfin 脱敏媒体库定位字段（server_id/library_ids/locations）。
	HostFeatureMediaExistsLibraries = "mediaserver.exists.libraries.v1"
)

// InitRequest.Reason 触发原因枚举：用于区分宿主下发 /_internal/init 的来源，
// 便于插件在 config_convergence 轮保持幂等，避免误取消同轮刚安排的一次性任务（onlyonce）。
// 旧版宿主下发时该字段为空字符串 ""，插件应保持向后兼容。
const (
	InitReasonStartup           = "startup"            // 进程首次启动 / 手动启动 / 首次安装拉起 / 看门狗崩溃退避拉起
	InitReasonUserSave          = "user_save"          // 管理员/API/MCP 通过宿主配置保存触发的热更新初始化
	InitReasonConfigConvergence = "config_convergence" // Init 期间检测到 /host/v1/config 回写配置变化后，宿主为收敛运行态补发的二次 Init
	InitReasonReload            = "reload"             // 管理员显式重载（ReloadPlugin）、重置重启（ResetPlugin）、升级/回滚重启或配置失败回滚恢复重启
)

// InitRequest 由宿主在握手后下发给插件，包含当前持久化配置与运行环境上下文。
type InitRequest struct {
	PluginID         string         `json:"plugin_id"`
	StorageNamespace string         `json:"storage_namespace"`
	Superuser        string         `json:"superuser"`
	CoreVersion      string         `json:"core_version,omitempty"`
	DataDir          string         `json:"data_dir,omitempty"`
	TempDir          string         `json:"temp_dir,omitempty"`
	Config           map[string]any `json:"config,omitempty"`
	HostFeatures     []string       `json:"host_features,omitempty"`
	Reason           string         `json:"reason,omitempty"`
}

// HasHostFeature 判断宿主在初始化阶段是否已宣告支持指定能力特性（大小写不敏感）。
func (r InitRequest) HasHostFeature(feature string) bool {
	return containsFeature(r.HostFeatures, feature)
}

// HostCapabilitiesResponse 是 GET /host/v1/capabilities 的宿主运行时能力探测响应。
type HostCapabilitiesResponse struct {
	CoreVersion        string   `json:"core_version"`
	APIVersion         int      `json:"api_version"`
	Features           []string `json:"features"`
	GrantedPermissions []string `json:"granted_permissions,omitempty"`
	PublicRoutePrefix  string   `json:"public_route_prefix,omitempty"`
}

// HasFeature 判断当前宿主是否支持指定能力特性（大小写不敏感）。
func (c *HostCapabilitiesResponse) HasFeature(feature string) bool {
	if c == nil {
		return false
	}
	return containsFeature(c.Features, feature)
}

// HasGrantedPermission 判断当前插件是否已获得指定权限授权。
func (c *HostCapabilitiesResponse) HasGrantedPermission(perm string) bool {
	if c == nil {
		return false
	}
	want := strings.TrimSpace(perm)
	if want == "" {
		return false
	}
	for _, p := range c.GrantedPermissions {
		if strings.TrimSpace(p) == want {
			return true
		}
	}
	return false
}

func containsFeature(features []string, target string) bool {
	want := strings.TrimSpace(target)
	if want == "" {
		return false
	}
	for _, f := range features {
		if strings.EqualFold(strings.TrimSpace(f), want) {
			return true
		}
	}
	return false
}

// InitResponse 是插件初始化响应。
// 语义约定：
//   - OK=false 表示初始化失败（宿主将中止启动并清理进程，或回滚热更新配置），Message 用于说明失败原因；
//   - OK=true 且 Enabled=false 表示初始化成功但插件处于合法禁用态（不执行自动 Hook/事件/Cron，保留配置管理接口以便重新启用）；
//   - CronJobs 支持三态语义：nil（或旧插件缺省 cron_jobs 字段）保留宿主现有/manifest 动态 cron；
//     非 nil 空切片 []CronJobSpec{} 显式清空动态 cron；非空切片正常覆盖（宿主按标准 5 段 Vixie Cron 严格校验，包含空/非法表达式时直接返回错误并拒绝覆盖）。
type InitResponse struct {
	OK         bool             `json:"ok"`
	Enabled    bool             `json:"enabled"`
	Message    string           `json:"message,omitempty"`
	SidebarNav []SidebarNavItem `json:"sidebar_nav,omitempty"`
	CronJobs   []CronJobSpec    `json:"cron_jobs"`
}

// HealthResponse 是插件健康心跳响应。
// CronJobs 支持与 InitResponse 一致的三态语义：nil（或旧插件缺省 cron_jobs 字段）不覆盖宿主现有动态 cron；
// 非 nil 空切片 []CronJobSpec{} 显式清空动态 cron；非空切片经标准 5 段 Vixie Cron 校验通过后覆盖（包含非法非空表达式时宿主拒绝覆盖并记录去重告警）。
type HealthResponse struct {
	OK         bool             `json:"ok"`
	PluginID   string           `json:"plugin_id"`
	Version    string           `json:"version"`
	APIVersion int              `json:"api_version,omitempty"`
	Enabled    bool             `json:"enabled"`
	UptimeSec  int64            `json:"uptime_sec"`
	SidebarNav []SidebarNavItem `json:"sidebar_nav,omitempty"`
	CronJobs   []CronJobSpec    `json:"cron_jobs"`
}

// AuthInterceptRequest 是宿主派发给插件的同步登录拦截入参（超管已由宿主无条件豁免）。
type AuthInterceptRequest struct {
	Username    string         `json:"username"`
	Channel     string         `json:"channel"` // Emby | Local | ...
	Service     string         `json:"service,omitempty"`
	ClientIP    string         `json:"client_ip,omitempty"`
	IsSuperuser bool           `json:"is_superuser,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
}

// HookResponse 是同步拦截 Hook（AuthIntercept / SubscribeIntercept）的统一响应。
type HookResponse struct {
	Allow           bool           `json:"allow"`
	Reason          string         `json:"reason,omitempty"`
	Source          string         `json:"source,omitempty"`
	ModifiedPayload map[string]any `json:"modified_payload,omitempty"`
}

// SubscribeInterceptRequest 是宿主派发给插件的同步订阅拦截入参。
type SubscribeInterceptRequest struct {
	Username    string         `json:"username"`
	IsSuperuser bool           `json:"is_superuser,omitempty"`
	Season      *int           `json:"season,omitempty"`
	EpisodeGrp  string         `json:"episode_group,omitempty"`
	MediaInfo   map[string]any `json:"mediainfo,omitempty"`
	Payload     map[string]any `json:"payload,omitempty"`
}

// TransferRenameRequest 是宿主派发给插件的同步链式重命名 Hook 入参（对齐旧版 ChainEventType.TransferRename）。
type TransferRenameRequest struct {
	TemplateString string         `json:"template_string"`
	RenameDict     map[string]any `json:"rename_dict"`
	RenderStr      string         `json:"render_str"`
	Updated        bool           `json:"updated,omitempty"`
	UpdatedStr     string         `json:"updated_str,omitempty"`
	Source         string         `json:"source,omitempty"`
	Category       string         `json:"category,omitempty"`
	TMDBID         int            `json:"tmdb_id,omitempty"`
	MediaType      string         `json:"media_type,omitempty"`
	DryRun         bool           `json:"dry_run,omitempty"`
	Stage          string         `json:"stage,omitempty"` // "preview" | "dry_run" | "execute"
}

// TransferRenameResponse 是同步链式重命名 Hook 的单插件返回结果。
type TransferRenameResponse struct {
	Updated    bool           `json:"updated"`
	UpdatedStr string         `json:"updated_str,omitempty"`
	Source     string         `json:"source,omitempty"`
	RenameDict map[string]any `json:"rename_dict,omitempty"`
}

// EpisodeRemapSegment 表达单季或跨季的结构化季集映射片段
// （例如 S01E01-E24 → [{Season:1, Episodes:[1..12]}, {Season:2, Episodes:[1..12]}]）。
type EpisodeRemapSegment struct {
	Season   int   `json:"season"`
	Episodes []int `json:"episodes,omitempty"`
}

// EpisodeRemapItem 是宿主批量派发给 episode.remap 插件的单条待修正候选/文件上下文。
type EpisodeRemapItem struct {
	Index        int    `json:"index"`
	Title        string `json:"title"`
	Subtitle     string `json:"subtitle,omitempty"`
	Path         string `json:"path,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	TVDBID       int    `json:"tvdb_id,omitempty"`
	IMDBID       string `json:"imdb_id,omitempty"`
	DoubanID     string `json:"douban_id,omitempty"`
	BangumiID    string `json:"bangumi_id,omitempty"`
	MediaTitle   string `json:"media_title,omitempty"`
	Year         string `json:"year,omitempty"`
	SubscribeID  int64  `json:"subscribe_id,omitempty"`
	TargetSeason *int   `json:"target_season,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
	PublishTime  string `json:"publish_time,omitempty"`
	BeginSeason  *int   `json:"begin_season,omitempty"`
	EndSeason    *int   `json:"end_season,omitempty"`
	SeasonList   []int  `json:"season_list,omitempty"`
	BeginEpisode *int   `json:"begin_episode,omitempty"`
	EndEpisode   *int   `json:"end_episode,omitempty"`
	EpisodeList  []int  `json:"episode_list,omitempty"`
	TotalEpisode int    `json:"total_episode,omitempty"`
}

// EpisodeRemapRequest 是宿主触发 episode.remap 同步批量 Hook 的入参。
// Scene 取值："search" | "rss" | "subscribe" | "transfer" | "recognize"。
type EpisodeRemapRequest struct {
	Scene string             `json:"scene"`
	Items []EpisodeRemapItem `json:"items"`
}

// EpisodeRemapResult 是单条候选/文件经插件修正后的结构化季集结果。
type EpisodeRemapResult struct {
	Index        int                   `json:"index"`
	Updated      bool                  `json:"updated"`
	Source       string                `json:"source,omitempty"`
	BeginSeason  *int                  `json:"begin_season,omitempty"`
	EndSeason    *int                  `json:"end_season,omitempty"`
	SeasonList   []int                 `json:"season_list,omitempty"`
	BeginEpisode *int                  `json:"begin_episode,omitempty"`
	EndEpisode   *int                  `json:"end_episode,omitempty"`
	EpisodeList  []int                 `json:"episode_list,omitempty"`
	TotalEpisode *int                  `json:"total_episode,omitempty"`
	Segments     []EpisodeRemapSegment `json:"segments,omitempty"`
	Skip         bool                  `json:"skip,omitempty"`
}

// EpisodeRemapResponse 是 episode.remap 批量 Hook 的返回结果。
type EpisodeRemapResponse struct {
	Results []EpisodeRemapResult `json:"results,omitempty"`
}

// CronTriggerRequest 是宿主触发插件声明的定时任务时传入的载荷。
type CronTriggerRequest struct {
	JobID     string `json:"job_id"`
	Triggered string `json:"triggered"`
}

// ---------------- 宿主受权能力 DTO（/host/v1/*） ----------------

// KVEntry 表示 plugindata 命名空间中的一条键值记录。
type KVEntry struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	Found bool   `json:"found"`
}

// DownloaderSnapshot 表示单个下载器实例的实时种子与磁盘空间快照（GET /host/v1/downloaders）。
//
// Torrents 中每个元素为非敏感运行态字典（也可反序列化为 DownloaderTorrent），标准字段包含：
//   - hash (string): 下载器实例的主索引 hash（保留向后兼容；qBittorrent 5.x 对 BEP-52 Hybrid 种子返回 40 位 v2 截断 hash）
//   - infohash_v1 (string, 可选): 规范化小写 40 位 BitTorrent v1 InfoHash（空值省略）
//   - infohash_v2 (string, 可选): 规范化小写 64 位 BitTorrent v2 SHA-256 InfoHash（空值省略）
//   - name (string), size (int64), progress (float64, 0~100), ratio (float64)
//   - total_size (int64, 可选, 整包字节总数；metadata 未就绪或未知时省略)
//   - selected_size (int64, 可选, 已勾选文件字节数；0 表示全不选，未知时省略；能力位 downloader.file_selection.v1)
//   - has_unwanted_files (bool, 可选, 是否存在未勾选的非零字节文件；未知时省略；能力位 downloader.file_selection.v1)
//   - all_files_complete (bool, 可选, 整包所有文件是否均已完整下载；未知时省略；能力位 downloader.file_selection.v1)
//   - state (string): 兼容归一化状态（downloading | seeding | paused | stalled；历史兼容下 qB stalledUP 仍映射为 stalled）
//   - raw_state (string): 下载器原始状态字符串（如 qBittorrent 的 queuedDL/stalledUP/stalledDL/pausedDL/uploading，
//     Transmission 的 download_pending/downloading/seed_pending/seeding/stopped，rTorrent 的 started/complete/stopped）
//   - completed (bool): 宿主统一判定的下载完成/做种态标记（未完成下载即便已有部分已下载字节仍为 false，stalledUP 稳定为 true）
//   - queue_waiting (bool): 宿主统一判定的下载排队等待标记（覆盖 qBittorrent queuedDL、Transmission download_pending/download pending
//     及未完成任务的通用 queued；做种排队 queuedUP/seed_pending 恒为 false）
//   - save_path (string), content_path (string), tags ([]string), category (string)
//   - added_on (int64), completion_on (int64), seeding_time (int64), upspeed (int64), dlspeed (int64)
//   - tracker (string, 已脱敏仅保留协议与主机端口), trackers ([]string, 可选, 已脱敏去重保序仅保留协议与主机端口；Transmission/rTorrent 及 qBittorrent >= 5.1 返回全量，旧版 qB 回退单条 info.tracker), tracker_msg (string), error_string (string)
//
// BEP-52 Hybrid 跨下载器对账：建议使用 DownloaderTorrent.HashCandidates / MatchesHash / MatchesTorrent
// 或 TorrentMapHashCandidates / TorrentMapMatchesHash 按全部候选（hash、infohash_v1、infohash_v2 及 64->40 截断）比对；
// 向宿主发起删种/控制/转种等写操作时仍应优先传入主索引 hash。
//
// 向后兼容：若连接旧版宿主未返回 infohash_v1 / infohash_v2 或 raw_state / completed / queue_waiting，
// 插件可在缺失字段时安全退化至 hash 及 state / progress / completion_on 兜底。
type DownloaderSnapshot struct {
	Name          string           `json:"name"`
	Type          string           `json:"type"` // qbittorrent | transmission | rtorrent
	FreeSpace     *float64         `json:"free_space,omitempty"`
	TotalSpace    *float64         `json:"total_space,omitempty"`
	DownloadSpeed float64          `json:"download_speed"`
	UploadSpeed   float64          `json:"upload_speed"`
	Torrents      []map[string]any `json:"torrents"`
	Error         string           `json:"error,omitempty"`
}

// DownloaderFilesRequest 请求宿主读取指定下载器种子的文件清单（仅用于路径独占/硬链接核对）。
type DownloaderFilesRequest struct {
	Downloader string `json:"downloader"`
	Hash       string `json:"hash"`
}

// DownloaderFileItem 是下载器种子文件清单的受控投影，只保留索引、相对路径与大小。
type DownloaderFileItem struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
}

// DownloaderFilesResponse 是种子文件清单响应。
type DownloaderFilesResponse struct {
	Downloader string               `json:"downloader"`
	Hash       string               `json:"hash"`
	Files      []DownloaderFileItem `json:"files"`
}

// DeleteTorrentRequest 表示请求宿主通过下载器删除单个种子。
//
// AddedOn 为可选代际校验（能力标识 HostFeatureDownloaderDeleteGuard），用于避免扫描后同 hash 任务被删除重加时误删新任务：
//   - nil：沿用仅按 downloader + hash 删除的既有语义；
//   - 非 nil：须传入 ListDownloaders 快照中的 added_on 原值（Unix 秒，必须 > 0），宿主在删除前重新读取当前任务并精确比对，
//     不一致或下载器未提供 added_on 时拒绝删除（Deleted=false，Message 给出原因）。
//
// 快照中 added_on 缺失或为 0 时，自动化插件应放弃删除，切勿退化为不带 AddedOn 的 hash-only 删除。
// rTorrent 的 added_on 是任务载入当前进程的时间，重启后会变化；因此不匹配时应重新获取快照并确认任务，勿持久化旧值反复重试。
// 校验与删除是两次下载器调用（下载器均无条件删除接口），只能缩小竞态窗口，无法完全消除。
//
// DeleteFiles=false 仅移除下载器任务，不删除任何磁盘文件（含已被移动到其他目录的文件）。
type DeleteTorrentRequest struct {
	Downloader  string `json:"downloader"`
	Hash        string `json:"hash"`
	AddedOn     *int64 `json:"added_on,omitempty"`
	DeleteFiles bool   `json:"delete_files"`
}

// DeleteTorrentResponse 是删种结果。
type DeleteTorrentResponse struct {
	Deleted bool   `json:"deleted"`
	Message string `json:"message,omitempty"`
}

// 下载器控制动作与标签更新模式标准枚举。
const (
	DownloaderActionStart      = "start"
	DownloaderActionStop       = "stop"
	DownloaderActionRecheck    = "recheck"
	DownloaderActionReannounce = "reannounce"

	TorrentTagModeSet    = "set"
	TorrentTagModeAppend = "append"
	TorrentTagModeRemove = "remove"
)

// ControlTorrentsRequest 请求宿主对指定下载器的一批种子执行启停/重检/汇报操作。
type ControlTorrentsRequest struct {
	Downloader string   `json:"downloader"`
	Hashes     []string `json:"hashes"`
	Action     string   `json:"action"` // start | stop | recheck | reannounce
}

// ControlTorrentsResponse 是种子控制操作的响应摘要。
type ControlTorrentsResponse struct {
	Success    bool   `json:"success"`
	Downloader string `json:"downloader,omitempty"`
	Action     string `json:"action,omitempty"`
	Affected   int    `json:"affected"`
	Message    string `json:"message,omitempty"`
}

// SetTorrentTagsRequest 请求宿主批量更新指定种子的标签或分类。
// Category 为指针语义：nil 表示不修改分类，非 nil（含空串）表示修改或清空分类。
type SetTorrentTagsRequest struct {
	Downloader string   `json:"downloader"`
	Hashes     []string `json:"hashes"`
	Tags       []string `json:"tags,omitempty"`
	Mode       string   `json:"mode,omitempty"` // set | append | remove
	Category   *string  `json:"category,omitempty"`
}

// SetTorrentTagsResponse 是更新种子标签/分类的响应摘要。
type SetTorrentTagsResponse struct {
	Success    bool   `json:"success"`
	Downloader string `json:"downloader,omitempty"`
	Affected   int    `json:"affected"`
	Message    string `json:"message,omitempty"`
}

// ListDownloaderTagsResponse 表示 GET /host/v1/downloaders/tags/list 返回的下载器全局标签定义清册。
type ListDownloaderTagsResponse struct {
	Downloader string   `json:"downloader"`
	Type       string   `json:"type,omitempty"`
	Tags       []string `json:"tags"`
	Total      int      `json:"total"`
	Truncated  bool     `json:"truncated,omitempty"`
}

// DeleteDownloaderTagsRequest 请求宿主删除指定下载器的标签定义（POST /host/v1/downloaders/tags/delete，需 downloader:write）。
// UnusedOnly 为 true 时，宿主会先核验当前种子占用集合，跳过仍在使用的标签，仅删除真正未被引用的标签定义。
type DeleteDownloaderTagsRequest struct {
	Downloader string   `json:"downloader"`
	Tags       []string `json:"tags"`
	UnusedOnly bool     `json:"unused_only,omitempty"`
}

// DeleteDownloaderTagsResponse 是删除下载器标签定义的结果摘要。
type DeleteDownloaderTagsResponse struct {
	Success    bool     `json:"success"`
	Downloader string   `json:"downloader,omitempty"`
	Deleted    []string `json:"deleted"`
	Skipped    []string `json:"skipped,omitempty"`
	Message    string   `json:"message,omitempty"`
}

// SyncDownloaderChangesRequest 请求宿主基于隔离游标增量拉取指定下载器的种子删除与变更摘要（GET /host/v1/downloaders/changes，需 downloader:read）。
// Cursor 默认为 0（建立基线并触发 full_update=true），严禁传入负数；Limit 可选，超出宿主上限将被拒绝。
type SyncDownloaderChangesRequest struct {
	Downloader string `json:"downloader"`
	Cursor     int64  `json:"cursor,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// SyncDownloaderChangesResponse 是受控脱敏后的下载器增量变更摘要。
// 仅白名单投影游标、全量重置标记及规范化小写种子 hash 列表，严禁包含 server_state、preferences、路径、tracker 或任何凭据。
type SyncDownloaderChangesResponse struct {
	Downloader    string   `json:"downloader"`
	Type          string   `json:"type,omitempty"`
	NextCursor    int64    `json:"next_cursor"`
	FullUpdate    bool     `json:"full_update"`
	RemovedHashes []string `json:"removed_hashes"`
	UpdatedHashes []string `json:"updated_hashes,omitempty"`
	Truncated     bool     `json:"truncated,omitempty"`
}

// AddTorrentRequest 请求宿主向指定下载器添加种子（torrent_base64 / magnet / url 三选一）。
type AddTorrentRequest struct {
	Downloader    string   `json:"downloader"`
	TorrentBase64 string   `json:"torrent_base64,omitempty"`
	Magnet        string   `json:"magnet,omitempty"`
	URL           string   `json:"url,omitempty"`
	FileName      string   `json:"file_name,omitempty"`
	SavePath      string   `json:"save_path,omitempty"`
	Paused        bool     `json:"paused,omitempty"`
	SkipChecking  bool     `json:"skip_checking,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	Category      string   `json:"category,omitempty"`
	AutoTMM       *bool    `json:"auto_tmm,omitempty"`
	// UploadLimitBytes / DownloadLimitBytes 为单种限速（字节/秒，0 或省略=不限制）。
	UploadLimitBytes   int64 `json:"upload_limit_bytes,omitempty"`
	DownloadLimitBytes int64 `json:"download_limit_bytes,omitempty"`
	// SkipSystemTags 为 true 时宿主不向该种子附加系统必需标签（TORRENT_TAG）；
	// 刷流 / 保种等不应进入自动整理与死种巡检的插件任务应置为 true。
	SkipSystemTags bool `json:"skip_system_tags,omitempty"`
}

// AddTorrentResponse 是添加种子后的响应摘要。
type AddTorrentResponse struct {
	Success       bool   `json:"success"`
	Downloader    string `json:"downloader,omitempty"`
	Hash          string `json:"hash,omitempty"`
	Name          string `json:"name,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
	Unconfirmed   bool   `json:"unconfirmed,omitempty"`
	Message       string `json:"message,omitempty"`
}

// TransferTorrentRequest 请求宿主在进程内部将源下载器的种子安全转种至目标下载器（原始 .torrent 绝不离开宿主进程）。
type TransferTorrentRequest struct {
	SourceDownloader string   `json:"source_downloader"`
	TargetDownloader string   `json:"target_downloader"`
	Hash             string   `json:"hash"`
	SavePath         string   `json:"save_path,omitempty"`
	Paused           bool     `json:"paused,omitempty"`
	SkipChecking     bool     `json:"skip_checking,omitempty"`
	Tags             []string `json:"tags,omitempty"`
	Category         string   `json:"category,omitempty"`
	AutoTMM          *bool    `json:"auto_tmm,omitempty"`
	Recheck          bool     `json:"recheck,omitempty"`
	StopSource       bool     `json:"stop_source,omitempty"`
}

// TransferTorrentResponse.WarningCode 稳定告警码枚举。
// 多类告警并发时，宿主按安全优先级收敛返回最关键的单个告警码：
//
//	selection_guard_failed > already_exists_selection_kept > start_failed > recheck_failed
//
// 普通成功（含源端全选的 already_exists）或仅存在下载器通用提示且无上述 4 类告警时，
// WarningCode 保持为空字符串 ""（JSON omitempty 省略）。
const (
	// TransferWarningSelectionGuardFailed 表示非原子排除路径文件清单轮询、路径映射或应用未勾选任一环节失败，
	// 目标种子保持暂停、未 recheck 且未自动启动（最高优先级，与 recheck/start 互斥）。
	TransferWarningSelectionGuardFailed = "selection_guard_failed"
	// TransferWarningAlreadyExistsSelectionKept 表示目标种子已存在且源端含未勾选文件，
	// 宿主保留目标原有文件勾选状态未覆盖。
	TransferWarningAlreadyExistsSelectionKept = "already_exists_selection_kept"
	// TransferWarningStartFailed 表示非原子排除路径已完成入种与文件勾选继承，但恢复启动失败。
	TransferWarningStartFailed = "start_failed"
	// TransferWarningRecheckFailed 表示显式请求 recheck=true 时目标驱动不支持或触发 recheck 失败。
	TransferWarningRecheckFailed = "recheck_failed"
)

// TransferTorrentResponse 是宿主内部跨下载器转种的结果摘要（不含原始 .torrent 字节或 tracker 凭据）。
type TransferTorrentResponse struct {
	Success          bool   `json:"success"`
	SourceDownloader string `json:"source_downloader,omitempty"`
	TargetDownloader string `json:"target_downloader,omitempty"`
	SourceHash       string `json:"source_hash,omitempty"`
	Hash             string `json:"hash,omitempty"`
	Name             string `json:"name,omitempty"`
	AlreadyExists    bool   `json:"already_exists,omitempty"`
	SourceStopped    bool   `json:"source_stopped,omitempty"`
	Rechecked        bool   `json:"rechecked,omitempty"`
	WarningCode      string `json:"warning_code,omitempty"`
	Message          string `json:"message,omitempty"`
}

// TransferSafetyItem 表示宿主单次 SQL（transferhistory LEFT JOIN strm_record）返回的已整理安全记录。
type TransferSafetyItem struct {
	TransferID    int64  `json:"transfer_id"`
	DownloadHash  string `json:"download_hash,omitempty"`
	SrcPath       string `json:"src_path"`
	DestPath      string `json:"dest_path,omitempty"`
	DestStorage   string `json:"dest_storage"`
	CloudUploaded bool   `json:"cloud_uploaded"`
	CloudPath     string `json:"cloud_path,omitempty"`
	StrmPath      string `json:"strm_path,omitempty"`
	Status        bool   `json:"status"`
}

// TransferSafetyPage 表示 /host/v1/transfer/safety-index 分页与一致快照响应。
// 保留 items 字段名以兼容历史单次响应解析逻辑。
type TransferSafetyPage struct {
	Items      []TransferSafetyItem `json:"items"`
	SnapshotID string               `json:"snapshot_id,omitempty"`
	NextCursor string               `json:"next_cursor,omitempty"`
	HasMore    bool                 `json:"has_more"`
	Total      int                  `json:"total,omitempty"`
}

// EmbyFolder 表示 Emby 媒体库文件夹信息。
type EmbyFolder struct {
	ID    string `json:"id"`
	RawID string `json:"raw_id,omitempty"`
	Name  string `json:"name"`
}

// EmbyUserSummary 表示 Emby 用户详细或摘要视图。
type EmbyUserSummary struct {
	ID                      string         `json:"id"`
	Name                    string         `json:"name"`
	HasPassword             bool           `json:"has_password"`
	IsAdmin                 bool           `json:"is_admin"`
	IsDisabled              bool           `json:"is_disabled"`
	IsHidden                bool           `json:"is_hidden"`
	EnableAllFolders        bool           `json:"enable_all_folders"`
	EnabledFolders          []string       `json:"enabled_folders"`
	EnableRemoteAccess      bool           `json:"enable_remote_access"`
	EnableDownloading       bool           `json:"enable_downloading"`
	EnableVideoTranscoding  bool           `json:"enable_video_transcoding"`
	EnableAudioTranscoding  bool           `json:"enable_audio_transcoding"`
	SimultaneousStreamLimit int            `json:"simultaneous_stream_limit"`
	LastLoginDate           *string        `json:"last_login_date,omitempty"`
	LastActivityDate        *string        `json:"last_activity_date,omitempty"`
	RawPolicy               map[string]any `json:"raw_policy,omitempty"`
}

// EmbyServerInfo 表示单个 Emby 服务器的用户与媒体库快照。
type EmbyServerInfo struct {
	Name    string            `json:"name"`
	Users   []EmbyUserSummary `json:"users"`
	Folders []EmbyFolder      `json:"folders"`
}

// CreateEmbyUserRequest 请求宿主在 Emby 上新建用户。
type CreateEmbyUserRequest struct {
	Server         string         `json:"server,omitempty"`
	Name           string         `json:"name"`
	Password       string         `json:"password,omitempty"`
	CopyFromUserID string         `json:"copy_from_user_id,omitempty"`
	PolicyUpdates  map[string]any `json:"policy_updates,omitempty"`
}

// CreateEmbyUserResponse 创建 Emby 用户返回。
type CreateEmbyUserResponse struct {
	Success bool             `json:"success"`
	Message string           `json:"message,omitempty"`
	Server  string           `json:"server,omitempty"`
	User    *EmbyUserSummary `json:"user,omitempty"`
}

// UpdateEmbyUserRequest 请求宿主更新 Emby 用户的名称、密码或策略。
type UpdateEmbyUserRequest struct {
	Server         string         `json:"server,omitempty"`
	UserID         string         `json:"user_id"`
	NewName        string         `json:"new_name,omitempty"`
	ChangePassword bool           `json:"change_password,omitempty"`
	NewPassword    string         `json:"new_password,omitempty"`
	PolicyUpdates  map[string]any `json:"policy_updates,omitempty"`
}

// DeleteEmbyUserRequest 请求宿主从 Emby 删除指定用户。
type DeleteEmbyUserRequest struct {
	Server string `json:"server"`
	UserID string `json:"user_id"`
}

// MPUserSummary 表示本地 MoviePilot 用户摘要（不含密码哈希）。
type MPUserSummary struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	IsActive    bool   `json:"is_active"`
	IsSuperuser bool   `json:"is_superuser"`
}

// SetMPUserStatusRequest 启用或禁用本地用户。
type SetMPUserStatusRequest struct {
	Username string `json:"username"`
	IsActive bool   `json:"is_active"`
}

// RenameMPUserRequest 改名全表级联迁移请求。
type RenameMPUserRequest struct {
	OldUsername string `json:"old_username"`
	NewUsername string `json:"new_username"`
}

// DeleteMPUserRequest 删除本地用户请求。
type DeleteMPUserRequest struct {
	Username string `json:"username"`
}

// SubscribeVersionProgress 表示多版本订阅下单个版本的只读运行态优先级与集数进度摘要。
// 字段命名与 REST GET /api/v1/subscribe 的 version_progress 对齐，严格仅投影非敏感只读摘要，
// 绝不包含 existing_rel_paths 等本机路径或任何凭据信息；写入仍须走受控 mutation 接口。
type SubscribeVersionProgress struct {
	CurrentPriority              int            `json:"current_priority,omitempty"`
	EpisodePriority              map[string]int `json:"episode_priority,omitempty"`
	CompletedEpisodes            []int          `json:"completed_episodes,omitempty"`
	MissingEpisodes              []int          `json:"missing_episodes,omitempty"`
	LackEpisode                  int            `json:"lack_episode,omitempty"`
	Completed                    bool           `json:"completed,omitempty"`
	State                        string         `json:"state,omitempty"`
	BestVersionSatisfied         bool           `json:"best_version_satisfied,omitempty"`
	BestVersionSatisfiedEpisodes []int          `json:"best_version_satisfied_episodes,omitempty"`
}

// SubscribeItem 表示订阅记录摘要。
type SubscribeItem struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Year        string `json:"year,omitempty"`
	Type        string `json:"type"` // 电影 | 电视剧
	Keyword     string `json:"keyword,omitempty"`
	TMDBID      int    `json:"tmdbid,omitempty"`
	IMDBID      string `json:"imdbid,omitempty"`
	DoubanID    string `json:"doubanid,omitempty"`
	BangumiID   int    `json:"bangumiid,omitempty"`
	MediaSource string `json:"media_source,omitempty"`
	MediaID     string `json:"media_id,omitempty"`
	// Season 为与宿主 subscribeSeasonKey 对齐的有效季号：
	//   - 电影订阅恒为 nil（JSON 省略）；
	//   - 电视剧显式第 0 季 / 特别篇（S00）返回 &0；
	//   - 电视剧常规季返回对应正整数季号（&1、&2...）；
	//   - 电视剧未显式指定季号（DB 默认 0 且非显式 S00）按宿主默认语义归一化返回 &1。
	Season                       *int     `json:"season,omitempty"`
	EpisodeGroup                 string   `json:"episode_group,omitempty"`
	Poster                       string   `json:"poster,omitempty"`
	Backdrop                     string   `json:"backdrop,omitempty"`
	Description                  string   `json:"description,omitempty"`
	Vote                         float64  `json:"vote,omitempty"`
	State                        string   `json:"state,omitempty"`
	TotalEpisode                 *int     `json:"total_episode,omitempty"`
	ManualTotalEpisode           bool     `json:"manual_total_episode,omitempty"`
	StartEpisode                 *int     `json:"start_episode,omitempty"`
	LackEpisode                  *int     `json:"lack_episode,omitempty"`
	CompletedEpisodes            []int    `json:"completed_episodes,omitempty"`
	Sites                        []int64  `json:"sites,omitempty"`
	Downloader                   string   `json:"downloader,omitempty"`
	SavePath                     string   `json:"save_path,omitempty"`
	TargetStorage                string   `json:"target_storage,omitempty"`
	Filter                       string   `json:"filter,omitempty"`
	FilterGroups                 []string `json:"filter_groups,omitempty"`
	Include                      string   `json:"include,omitempty"`
	Exclude                      string   `json:"exclude,omitempty"`
	Quality                      string   `json:"quality,omitempty"`
	Resolution                   string   `json:"resolution,omitempty"`
	Effect                       string   `json:"effect,omitempty"`
	ReleaseGroup                 string   `json:"release_group,omitempty"`
	EpisodeOffset                string   `json:"episode_offset,omitempty"`
	CustomWords                  string   `json:"custom_words,omitempty"`
	UpgradeMinDelta              int      `json:"upgrade_min_delta,omitempty"`
	BestVersion                  bool     `json:"best_version,omitempty"`
	BestVersionFull              bool     `json:"best_version_full,omitempty"`
	BestVersionTimeoutDays       *int     `json:"best_version_timeout_days,omitempty"`
	BestVersionSatisfied         bool     `json:"best_version_satisfied"`
	BestVersionSatisfiedEpisodes []int    `json:"best_version_satisfied_episodes,omitempty"`
	// 以下 3 个运行态字段为只读投影（对齐 REST GET /api/v1/subscribe），写入须经宿主受控 mutation 接口。
	CurrentPriority     int                                 `json:"current_priority,omitempty"`
	EpisodePriority     map[string]int                      `json:"episode_priority,omitempty"`
	VersionProgress     map[string]SubscribeVersionProgress `json:"version_progress,omitempty"`
	ReplaceOldOnUpgrade bool                                `json:"replace_old_on_upgrade,omitempty"`
	HoldForBestVersion  bool                                `json:"hold_for_best_version,omitempty"`
	SkipLibraryCheck    bool                                `json:"skip_library_check,omitempty"`
	SearchIMDBID        bool                                `json:"search_imdbid,omitempty"`
	MediaCategory       string                              `json:"media_category,omitempty"`
	IncludeVariants     bool                                `json:"include_variants,omitempty"`
	IncludeVariantTypes []string                            `json:"include_variant_types,omitempty"`
	VersionMode         string                              `json:"version_mode,omitempty"`
	UserNote            string                              `json:"user_note,omitempty"`
	Date                string                              `json:"date,omitempty"`
	LastUpdate          string                              `json:"last_update,omitempty"`
	Username            string                              `json:"username,omitempty"`
}

// SubscribeHistoryItem 表示已归档完成的订阅历史摘要（含海报/背景图与订阅用户）。
type SubscribeHistoryItem struct {
	ID                     int64  `json:"id"`
	Name                   string `json:"name"`
	Year                   string `json:"year,omitempty"`
	Type                   string `json:"type"`
	TMDBID                 int    `json:"tmdbid,omitempty"`
	Season                 int    `json:"season,omitempty"`
	Poster                 string `json:"poster,omitempty"`
	Backdrop               string `json:"backdrop,omitempty"`
	Date                   string `json:"date,omitempty"`
	Username               string `json:"username,omitempty"`
	EpisodeGroup           string `json:"episode_group,omitempty"`
	TotalEpisode           int    `json:"total_episode,omitempty"`
	BestVersionTimeoutDays *int   `json:"best_version_timeout_days,omitempty"`
	ArchiveReason          string `json:"archive_reason,omitempty"`
}

// SubscribeExistsRequest 校验用户是否已存在同媒体订阅。
type SubscribeExistsRequest struct {
	Username     string `json:"username"`
	Type         string `json:"type"`
	TMDBID       *int   `json:"tmdbid,omitempty"`
	DoubanID     string `json:"doubanid,omitempty"`
	BangumiID    *int   `json:"bangumiid,omitempty"`
	AniListID    *int   `json:"anilistid,omitempty"`
	MediaSource  string `json:"media_source,omitempty"`
	MediaID      string `json:"media_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
}

// AddSubscribeRequest 请求宿主正式提交订阅（带 skip_intercept 防止递归审批，带 skip_notify 可跳过核心 subscribeAdded 默认通知）。
type AddSubscribeRequest struct {
	Title                  string   `json:"title"`
	Year                   string   `json:"year,omitempty"`
	Type                   string   `json:"type"`
	Keyword                string   `json:"keyword,omitempty"`
	TMDBID                 *int     `json:"tmdbid,omitempty"`
	IMDBID                 string   `json:"imdbid,omitempty"`
	TVDBID                 *int     `json:"tvdbid,omitempty"`
	DoubanID               string   `json:"doubanid,omitempty"`
	BangumiID              *int     `json:"bangumiid,omitempty"`
	AniListID              *int     `json:"anilistid,omitempty"`
	MediaIDRaw             string   `json:"mediaid,omitempty"`
	MediaSource            string   `json:"media_source,omitempty"`
	MediaID                string   `json:"media_id,omitempty"`
	EpisodeGroup           string   `json:"episode_group,omitempty"`
	Season                 *int     `json:"season,omitempty"`
	Poster                 string   `json:"poster,omitempty"`
	Backdrop               string   `json:"backdrop,omitempty"`
	Vote                   *float64 `json:"vote,omitempty"`
	Description            string   `json:"description,omitempty"`
	TotalEpisode           *int     `json:"total_episode,omitempty"`
	ManualTotalEpisode     *bool    `json:"manual_total_episode,omitempty"`
	StartEpisode           *int     `json:"start_episode,omitempty"`
	Sites                  []int64  `json:"sites,omitempty"`
	Filter                 string   `json:"filter,omitempty"`
	FilterGroups           []string `json:"filter_groups,omitempty"`
	Downloader             string   `json:"downloader,omitempty"`
	SavePath               string   `json:"save_path,omitempty"`
	TargetStorage          string   `json:"target_storage,omitempty"`
	Quality                string   `json:"quality,omitempty"`
	Resolution             string   `json:"resolution,omitempty"`
	Effect                 string   `json:"effect,omitempty"`
	ReleaseGroup           string   `json:"release_group,omitempty"`
	EpisodeOffset          string   `json:"episode_offset,omitempty"`
	Include                string   `json:"include,omitempty"`
	Exclude                string   `json:"exclude,omitempty"`
	CustomWords            string   `json:"custom_words,omitempty"`
	UpgradeMinDelta        int      `json:"upgrade_min_delta,omitempty"`
	BestVersion            int      `json:"best_version,omitempty"`
	BestVersionFull        bool     `json:"best_version_full,omitempty"`
	BestVersionTimeoutDays *int     `json:"best_version_timeout_days,omitempty"`
	HoldForBestVersion     bool     `json:"hold_for_best_version,omitempty"`
	ReplaceOldOnUpgrade    bool     `json:"replace_old_on_upgrade,omitempty"`
	SearchIMDBID           bool     `json:"search_imdbid,omitempty"`
	SkipLibraryCheck       bool     `json:"skip_library_check,omitempty"`
	MediaCategory          string   `json:"media_category,omitempty"`
	IncludeVariants        bool     `json:"include_variants,omitempty"`
	IncludeVariantTypes    []string `json:"include_variant_types,omitempty"`
	VersionMode            string   `json:"version_mode,omitempty"`
	State                  string   `json:"state,omitempty"`
	UserNote               string   `json:"user_note,omitempty"`
	Username               string   `json:"username"`
	ExistOK                bool     `json:"exist_ok"`
	OwnerScope             bool     `json:"owner_scope"`
	SkipIntercept          bool     `json:"skip_intercept"`
	SkipNotify             bool     `json:"skip_notify,omitempty"`
}

// SetSubscribeStateRequest 批量暂停或恢复指定订阅 ID。
type SetSubscribeStateRequest struct {
	IDs   []int64 `json:"ids"`
	State string  `json:"state"` // R | S
}

// SetSubscribeStateResponse 返回状态更新结果。
type SetSubscribeStateResponse struct {
	UpdatedIDs []int64          `json:"updated_ids,omitempty"`
	FailedIDs  map[int64]string `json:"failed_ids,omitempty"`
}

// RemoveSubscribesRequest 按订阅 ID 批量取消订阅。
type RemoveSubscribesRequest struct {
	IDs []int64 `json:"ids"`
}

// RemoveSubscribesResponse 返回按 ID 删除订阅结果。
type RemoveSubscribesResponse struct {
	DeletedIDs []int64          `json:"deleted_ids,omitempty"`
	FailedIDs  map[int64]string `json:"failed_ids,omitempty"`
}

// 宿主受控订阅洗版语义动作枚举（由宿主统一维护内部 EncodePriority 编码与状态机一致性）。
const (
	SubscribeBestVersionActionMarkSatisfied = "mark_satisfied" // 标记整部或指定分集已洗版达标（写入宿主顶档优先级）
	SubscribeBestVersionActionRollback      = "rollback"       // 回滚整部或指定分集洗版优先级以恢复重洗
)

// RefreshSubscribeProgressRequest 请求宿主重算指定订阅进度（复用宿主媒体库核验、元数据季集数与整理历史逻辑）。
type RefreshSubscribeProgressRequest struct {
	SubscribeID int64 `json:"subscribe_id"`
}

// BackfillSubscribeEpisodesRequest 请求宿主受控回填指定订阅的已入库集数（绝不由插件直接裸拼运行态字段）。
type BackfillSubscribeEpisodesRequest struct {
	SubscribeID       int64  `json:"subscribe_id"`
	Episodes          []int  `json:"episodes,omitempty"`            // 电视剧必填（正整数集号）；电影可留空或传 [0]
	VersionID         string `json:"version_id,omitempty"`          // 可选：多版本订阅目标版本 ID
	MarkBestSatisfied bool   `json:"mark_best_satisfied,omitempty"` // 可选：回填同时将目标集标记为洗版达标（仅启用洗版时生效）
}

// RollbackSubscribeEpisodesRequest 请求宿主受控回退指定订阅的已完成集数并同步清理受影响集洗版态（绝不由插件直接裸写 completed_episodes）。
type RollbackSubscribeEpisodesRequest struct {
	SubscribeID int64  `json:"subscribe_id"`
	Episodes    []int  `json:"episodes,omitempty"`   // 电视剧必填（正整数集号）；电影可留空或传 [0]
	VersionID   string `json:"version_id,omitempty"` // 可选：多版本订阅目标版本 ID
}

// RollbackSubscribeEpisodesResponse 是受控回退订阅已完成集数的响应。
type RollbackSubscribeEpisodesResponse struct {
	Success         bool           `json:"success"`
	Message         string         `json:"message,omitempty"`
	Changed         bool           `json:"changed"`
	RemovedEpisodes []int          `json:"removed_episodes,omitempty"`
	Subscribe       *SubscribeItem `json:"subscribe,omitempty"`
}

// MutateSubscribeBestVersionRequest 请求宿主执行受控洗版达标或优先级回滚动作。
type MutateSubscribeBestVersionRequest struct {
	SubscribeID       int64  `json:"subscribe_id"`
	Action            string `json:"action"`                        // mark_satisfied | rollback
	Episodes          []int  `json:"episodes,omitempty"`            // 电视剧可选指定分集（为空表示整部）；电影可留空或传 [0]
	VersionID         string `json:"version_id,omitempty"`          // 可选：多版本订阅目标版本 ID
	ArchiveIfComplete bool   `json:"archive_if_complete,omitempty"` // 仅 mark_satisfied 生效：整部集齐且洗版达标时由宿主自动归档
}

// SubscribeMutationResponse 是受控订阅进度/洗版变更的统一响应。
type SubscribeMutationResponse struct {
	Success   bool           `json:"success"`
	Message   string         `json:"message,omitempty"`
	Archived  bool           `json:"archived,omitempty"`
	Subscribe *SubscribeItem `json:"subscribe,omitempty"`
}

// MediaLibraryExistsRequest 请求宿主核验某影视或指定季是否已在媒体库存在。
type MediaLibraryExistsRequest struct {
	Type         string `json:"type"` // 电影 | 电视剧
	Title        string `json:"title,omitempty"`
	Year         string `json:"year,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	IMDBID       string `json:"imdb_id,omitempty"`
	DoubanID     string `json:"douban_id,omitempty"`
	BangumiID    int    `json:"bangumi_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	TotalEpisode int    `json:"total_episode,omitempty"`
}

// MediaLibraryExistsResponse 返回媒体库存在性详情。
type MediaLibraryExistsResponse struct {
	Exists           bool   `json:"exists"`   // 电影已存在，或剧集目标季已有至少 1 集入库
	Complete         bool   `json:"complete"` // 电影已存在，或剧集目标季已完整覆盖 total_episode
	ExistingEpisodes []int  `json:"existing_episodes,omitempty"`
	Verified         bool   `json:"verified"`                 // 本次是否真正完成了可信媒体库核验（实时媒体服可达或本地快照非空）
	LibrarySource    string `json:"library_source,omitempty"` // mediaserver_live | mediaserver_cache | transfer_history | unavailable
	Reason           string `json:"reason,omitempty"`         // 核验结果或不可用原因说明
}

// MetadataOptionsResponse 返回插件配置弹窗所需的宿主只读选项（不含任何凭据）。
type MetadataOptionsResponse struct {
	FilterGroups     []string `json:"filter_groups,omitempty"`
	Downloaders      []string `json:"downloaders,omitempty"`
	TargetStorages   []string `json:"target_storages,omitempty"`
	ProxyEnabled     bool     `json:"proxy_enabled"`
	LibraryReady     bool     `json:"library_ready"`
	LibraryItemCount int64    `json:"library_item_count"`
	MediaServerCount int      `json:"media_server_count"`
}

// MediaSearchRequest 请求宿主复用内置元数据通道搜索或按外部 ID 解析详情；
// 当 Source 为合法插件动态来源（^[a-z][a-z0-9._-]{0,63}$ 且非内置源）且提供 MediaID 时，
// 宿主将按受控安全护栏派发 media.recognize_convert 同步钩子完成跨源转换。
type MediaSearchRequest struct {
	Source    string `json:"source,omitempty"` // ""(自动) | tmdb | imdb | douban | tvdb | bangumi | anilist | 插件动态来源
	MediaID   string `json:"media_id,omitempty"`
	Keyword   string `json:"keyword,omitempty"`
	Type      string `json:"type,omitempty"` // 电影 | 电视剧
	Year      string `json:"year,omitempty"`
	Season    *int   `json:"season,omitempty"` // 可选：剧集季号（>= 0），用于非 TMDB 剧集按季匹配 TMDB 条目及动态来源转换
	TMDBID    int    `json:"tmdb_id,omitempty"`
	IMDBID    string `json:"imdb_id,omitempty"`
	DoubanID  string `json:"douban_id,omitempty"`
	BangumiID int    `json:"bangumi_id,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// MediaCandidate 描述标准化影视识别/搜索候选条目。
type MediaCandidate struct {
	Title         string         `json:"title"`
	OriginalTitle string         `json:"original_title,omitempty"`
	Year          string         `json:"year,omitempty"`
	Type          string         `json:"type"` // 电影 | 电视剧
	TMDBID        int            `json:"tmdb_id,omitempty"`
	IMDBID        string         `json:"imdb_id,omitempty"`
	DoubanID      string         `json:"douban_id,omitempty"`
	BangumiID     int            `json:"bangumi_id,omitempty"`
	Poster        string         `json:"poster,omitempty"`
	Backdrop      string         `json:"backdrop,omitempty"`
	Overview      string         `json:"overview,omitempty"`
	Vote          float64        `json:"vote,omitempty"`
	Genres        []string       `json:"genres,omitempty"`
	Seasons       map[int][]int  `json:"seasons,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
}

// MediaSearchResponse 返回候选列表。
type MediaSearchResponse struct {
	Items []MediaCandidate `json:"items"`
}

// NetFetchRequest 请求宿主代发受控外网 HTTP 请求（SSRF 护栏，可选复用宿主全局代理，不携带站点 Cookie，需 net:fetch 权限）。
type NetFetchRequest struct {
	Method                 string            `json:"method,omitempty"` // GET | POST | PUT（缺省为 GET）
	URL                    string            `json:"url"`
	Headers                map[string]string `json:"headers,omitempty"`
	Body                   string            `json:"body,omitempty"`
	UseProxy               bool              `json:"use_proxy,omitempty"`
	TimeoutSeconds         int               `json:"timeout_seconds,omitempty"`
	FollowRedirects        *bool             `json:"follow_redirects,omitempty"`         // nil 或 true 时跟随最多 5 次重定向；false 时不跟随并直接返回 3xx 响应
	IncludeResponseCookies bool              `json:"include_response_cookies,omitempty"` // 默认 false；显式为 true 时在响应 SetCookies 中逐条返回上游 Set-Cookie（绝不混入 Headers）
}

// ShouldFollowRedirects 返回本次外网代发请求是否跟随 HTTP 重定向（缺省或显式为 true 时跟随）。
func (r NetFetchRequest) ShouldFollowRedirects() bool {
	return r.FollowRedirects == nil || *r.FollowRedirects
}

// NetFetchResponse 返回外网代发响应。
type NetFetchResponse struct {
	StatusCode  int               `json:"status_code"`
	ContentType string            `json:"content_type,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	SetCookies  []string          `json:"set_cookies,omitempty"` // 仅在 req.IncludeResponseCookies=true 时按安全护栏逐条返回上游 Set-Cookie
	Location    string            `json:"location,omitempty"`    // 仅在 req.FollowRedirects=false 且返回 3xx 时返回清洗后的 Location（剥离 userinfo）
	Body        string            `json:"body"`
}

// AddSubscribeResponse 正式提交订阅返回。
type AddSubscribeResponse struct {
	Success     bool   `json:"success"`
	SubscribeID int64  `json:"subscribe_id,omitempty"`
	Message     string `json:"message,omitempty"`
}

// DeleteUserSubscribesRequest 删除指定用户的全部个人订阅并广播 SubscribeDeleted。
type DeleteUserSubscribesRequest struct {
	Username string `json:"username"`
}

// DeleteUserSubscribesResponse 返回清理条数与已删 ID 列表。
type DeleteUserSubscribesResponse struct {
	DeletedCount int     `json:"deleted_count"`
	DeletedIDs   []int64 `json:"deleted_ids,omitempty"`
}

// NotifyButton 描述消息交互内联按钮。
type NotifyButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

// NotifyMessageRequest 发送或原地编辑通知请求。
type NotifyMessageRequest struct {
	Channel      string               `json:"channel,omitempty"` // telegram | wechat | apppush | webhook
	Source       string               `json:"source,omitempty"`
	MType        string               `json:"mtype,omitempty"`
	Title        string               `json:"title"`
	Text         string               `json:"text"`
	Content      *NotificationContent `json:"content,omitempty"`       // 可选：结构化通知内容（字段/块/折叠明细/链接/页脚/图片策略）
	NoticeType   string               `json:"notice_type,omitempty"`   // 可选：插件自定义通知类型（短名或 plugin:<id>:<type>）
	TemplateVars map[string]any       `json:"template_vars,omitempty"` // 可选：模板渲染变量（由宿主按基础 JSON 类型白名单清洗）
	Image        string               `json:"image,omitempty"`
	ImageData    []byte               `json:"image_data,omitempty"` // 可选：直接上传的二进制图片字节（PNG/JPEG/WebP），无需外网 URL
	ImageName    string               `json:"image_name,omitempty"` // 可选：图片文件名，如 annual-report.png
	ForcePlain   bool                 `json:"force_plain,omitempty"`
	Link         string               `json:"link,omitempty"`
	UserID       string               `json:"userid,omitempty"`
	ChatID       string               `json:"chat_id,omitempty"`
	MessageID    string               `json:"message_id,omitempty"`
	Buttons      [][]NotifyButton     `json:"buttons,omitempty"`
}

// NotifySendResponse 返回发信渠道与用于后续原地编辑的 message_id。
type NotifySendResponse struct {
	Success   bool   `json:"success"`
	Source    string `json:"source,omitempty"`
	ChatID    string `json:"chat_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Delivered int    `json:"delivered,omitempty"`
	Message   string `json:"message,omitempty"`
}

// CheckTGApproverRequest 请求宿主判定某个 Telegram 点击者是否具备审批管理员权限。
type CheckTGApproverRequest struct {
	UserID       string `json:"userid"`
	Username     string `json:"username,omitempty"`
	Source       string `json:"source,omitempty"`
	PluginChatID string `json:"plugin_chat_id,omitempty"`
}

// CheckTGApproverResponse 审批权限核验结果。
type CheckTGApproverResponse struct {
	Authorized bool `json:"authorized"`
}

// ---------------- 阶段 B：海拉鲁级能力桥 DTO ----------------

// DirectoryMapping 表示宿主已配置的下载/媒体库/STRM 目录映射（只含路径与存储类型，不含任何凭据）。
type DirectoryMapping struct {
	Name           string `json:"name"`
	Storage        string `json:"storage"`                   // local | u115 | ...
	LibraryStorage string `json:"library_storage,omitempty"` // local | u115 | ...
	DownloadPath   string `json:"download_path,omitempty"`
	LibraryPath    string `json:"library_path,omitempty"`
	StrmPath       string `json:"strm_path,omitempty"`
	MediaType      string `json:"media_type,omitempty"`
	MediaCategory  string `json:"media_category,omitempty"`
	MonitorType    string `json:"monitor_type,omitempty"`
	TransferType   string `json:"transfer_type,omitempty"`
}

// StorageEntry 表示媒体库/存储目录中的单个文件或目录条目。
type StorageEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	IsDir    bool   `json:"is_dir"`
	Size     int64  `json:"size,omitempty"`
	ModTime  int64  `json:"mod_time,omitempty"` // Unix 秒
	Storage  string `json:"storage,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	PickCode string `json:"pick_code,omitempty"`
}

// StorageReadURLResponse 表示 115 等云端存储由宿主签发的短时 Range 流 URL（有效期 ≤ 5 分钟，经 Neo-Warp 转发，不含 Cookie）。
type StorageReadURLResponse struct {
	URL         string `json:"url"`
	ExpiresAt   int64  `json:"expires_at"` // Unix 秒
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Storage     string `json:"storage,omitempty"`
}

// StorageWriteTarget 枚举。
const (
	StorageWriteTargetLibraryLocal = "library_local"
	StorageWriteTargetStrmDir      = "strm_dir"
	StorageWriteTargetCloud        = "cloud"
)

// StorageWriteRequest 表示向媒体库根目录写入字幕、封面或 NFO 的请求（扩展名白名单 + ≤20MB + 根内校验）。
type StorageWriteRequest struct {
	Target        string `json:"target"`                   // library_local | strm_dir | cloud
	Storage       string `json:"storage,omitempty"`        // cloud 写入时可选存储 slug（如 u115）
	Path          string `json:"path"`                     // 目标绝对路径（必须位于已配置对应根内且禁止 ..）
	ContentBase64 string `json:"content_base64,omitempty"` // JSON 模式传入内容
	Overwrite     bool   `json:"overwrite,omitempty"`
}

// StorageWriteResponse 写回结果。
type StorageWriteResponse struct {
	Success bool   `json:"success"`
	Path    string `json:"path"`
	Target  string `json:"target"`
	Size    int64  `json:"size"`
	Message string `json:"message,omitempty"`
}

// MediaRecognizeRequest 请求宿主调用 NeoLex v2 识别文件名或路径（可选补充年份/类型/TMDBID/豆瓣ID/季数）。
type MediaRecognizeRequest struct {
	Title     string   `json:"title"`
	Subtitle  string   `json:"subtitle,omitempty"`
	Path      string   `json:"path,omitempty"`
	DirChain  []string `json:"dir_chain,omitempty"`
	IsFile    bool     `json:"is_file,omitempty"`
	Year      string   `json:"year,omitempty"`
	MediaType string   `json:"media_type,omitempty"` // 电影 | 电视剧 | movie | tv
	TMDBID    int      `json:"tmdb_id,omitempty"`
	DoubanID  string   `json:"douban_id,omitempty"`
	Season    *int     `json:"season,omitempty"`
}

// MediaRecognize 降级错误码枚举（仅在 Recognized=false 且 Degraded=true 时填充，严禁透出原始 URL/IP/凭据等敏感细节）。
const (
	MediaRecognizeErrTimeout       = "timeout"
	MediaRecognizeErrCanceled      = "canceled"
	MediaRecognizeErrRateLimited   = "rate_limited"
	MediaRecognizeErrUpstreamError = "upstream_error"
	MediaRecognizeErrUnavailable   = "unavailable"
)

// MediaRecognizeResponse 返回 NeoLex v2 识别后的结构化媒体信息。
//
// 识别语义（能力标识 HostFeatureMediaRecognizeIdentity）：
//   - 元数据命中有效身份：Recognized=true，同时填充规范化 MediaSource 与 MediaID，Degraded=false、ErrorCode=""；
//   - 仅本地解析且确认无匹配：Recognized=false、Degraded=false、ErrorCode=""，仍返回本地解析字段（Title/Year/Type/Season/Episode 等）；
//   - 未命中元数据且元数据查询发生瞬时异常或不可用：Recognized=false、Degraded=true，并填充脱敏 ErrorCode 枚举。
type MediaRecognizeResponse struct {
	Recognized      bool             `json:"recognized"`
	MediaSource     string           `json:"media_source,omitempty"`
	MediaID         string           `json:"media_id,omitempty"`
	Degraded        bool             `json:"degraded,omitempty"`
	ErrorCode       string           `json:"error_code,omitempty"`
	Title           string           `json:"title,omitempty"`
	EnTitle         string           `json:"en_title,omitempty"`
	OriginalTitle   string           `json:"original_title,omitempty"`
	Year            string           `json:"year,omitempty"`
	ReleaseDate     string           `json:"release_date,omitempty"`
	Type            string           `json:"type,omitempty"` // 电影 | 电视剧
	Season          *int             `json:"season,omitempty"`
	Episode         *int             `json:"episode,omitempty"`
	EpisodeEnd      *int             `json:"episode_end,omitempty"`
	Resolution      string           `json:"resolution,omitempty"`
	VideoCodec      string           `json:"video_codec,omitempty"`
	AudioCodec      string           `json:"audio_codec,omitempty"`
	ReleaseGroup    string           `json:"release_group,omitempty"`
	TMDBID          int              `json:"tmdb_id,omitempty"`
	IMDBID          string           `json:"imdb_id,omitempty"`
	DoubanID        string           `json:"douban_id,omitempty"`
	Poster          string           `json:"poster,omitempty"`
	Backdrop        string           `json:"backdrop,omitempty"`
	Overview        string           `json:"overview,omitempty"`
	VoteAverage     float64          `json:"vote_average,omitempty"`
	NumberOfSeasons int              `json:"number_of_seasons,omitempty"`
	Seasons         []map[string]any `json:"seasons,omitempty"`
	Genres          []string         `json:"genres,omitempty"`
	GenreIDs        []int            `json:"genre_ids,omitempty"`
	Category        string           `json:"category,omitempty"`
	Extra           map[string]any   `json:"extra,omitempty"`
}

// 本地刮削请求级覆盖模式枚举（仅作用于当次请求，绝不修改宿主持久化 ScrapingSwitchs）。
const (
	LocalScrapeModeDefault     = ""             // 沿用宿主系统 ScrapingSwitchs 策略
	LocalScrapeModeMissingOnly = "missing_only" // 仅补齐缺失 NFO/图片（保留已有文件）
	LocalScrapeModeForceAll    = "force_all"    // 强制覆盖已有 NFO/图片（保留已禁用的 skip 项）
)

// LocalMediaScrapeRequest 请求宿主对受控本地媒体库/STRM 目录内的单个文件或目录执行受控本地刮削（需 storage:write 权限）。
type LocalMediaScrapeRequest struct {
	Path         string `json:"path"`
	Type         string `json:"type,omitempty"`          // 可选：电影 | 电视剧 | movie | tv（兼容插件常用字段名）
	TypeName     string `json:"type_name,omitempty"`     // 可选：与 REST /api/v1/media/scrape/local 对齐的类型提示（优先级高于 type）
	MediaSource  string `json:"media_source,omitempty"`  // 可选：themoviedb/tmdb | douban | bangumi | anilist
	MediaID      string `json:"media_id,omitempty"`      // 可选：配合 media_source 指定精确外部 ID
	TMDBID       int    `json:"tmdbid,omitempty"`        // 可选：精确指定 TMDB ID
	DoubanID     string `json:"doubanid,omitempty"`      // 可选：精确指定豆瓣 ID
	BangumiID    int    `json:"bangumiid,omitempty"`     // 可选：精确指定 Bangumi ID
	EpisodeGroup string `json:"episode_group,omitempty"` // 可选：剧集分组 ID
	Title        string `json:"title,omitempty"`         // 可选：显式覆盖标题
	Year         string `json:"year,omitempty"`          // 可选：显式覆盖年份
	Season       *int   `json:"season,omitempty"`        // 可选：显式季号（支持 0 表示 Specials）
	Episode      *int   `json:"episode,omitempty"`       // 可选：显式集号（支持 0 表示 E00）
	Mode         string `json:"mode,omitempty"`          // 可选：""(沿用宿主系统策略) | "missing_only" | "force_all"
}

// LocalMediaScrapeMediaSummary 描述本地刮削命中的精简媒体摘要（不含任何上游凭据或私密字段）。
type LocalMediaScrapeMediaSummary struct {
	Title         string `json:"title,omitempty"`
	OriginalTitle string `json:"original_title,omitempty"`
	Year          string `json:"year,omitempty"`
	Type          string `json:"type,omitempty"`
	TMDBID        int    `json:"tmdbid,omitempty"`
	IMDBID        string `json:"imdbid,omitempty"`
	TVDBID        string `json:"tvdbid,omitempty"`
	DoubanID      string `json:"doubanid,omitempty"`
	BangumiID     int    `json:"bangumiid,omitempty"`
}

// LocalMediaScrapeResponse 返回受控本地刮削结果摘要。
type LocalMediaScrapeResponse struct {
	Success              bool                          `json:"success"`
	Message              string                        `json:"message,omitempty"`
	Path                 string                        `json:"path,omitempty"`
	Mode                 string                        `json:"mode,omitempty"`
	NFOPath              string                        `json:"nfo_path,omitempty"`
	NFOFiles             []string                      `json:"nfo_files,omitempty"`
	WrittenFiles         []string                      `json:"written_files,omitempty"`
	SkippedFiles         []string                      `json:"skipped_files,omitempty"`
	Warnings             []string                      `json:"warnings,omitempty"`
	Errors               []string                      `json:"errors,omitempty"`
	PosterPath           string                        `json:"poster_path,omitempty"`
	PosterDownloaded     bool                          `json:"poster_downloaded,omitempty"`
	PosterError          string                        `json:"poster_error,omitempty"`
	MediaServerRefreshed bool                          `json:"media_server_refreshed,omitempty"`
	RefreshedPaths       []string                      `json:"refreshed_paths,omitempty"`
	Media                *LocalMediaScrapeMediaSummary `json:"media,omitempty"`
}

// TMDBMetadataResponse 返回复用宿主 TMDB 缓存与代理查得的元数据（严禁包含 API Key）。
//
// Seasons 中每个元素为非敏感单季摘要字典（保持 []map[string]any 向后兼容，也可反序列化为 TMDBSeasonSummary），
// 标准白名单字段包含：
//   - season_number (int): 季号（0 表示特别篇）
//   - episodes ([]int): 该季已知集号列表（预播/待开播季可能为空数组 []）
//   - episode_count (int): 该季集数
//   - air_date (string, 可选): 规范化逐季开播日期（YYYY-MM-DD）；TMDB 未提供或日期无效时省略，
//     绝不回退填入整剧 release_date/first_air_date。
type TMDBMetadataResponse struct {
	MediaType        string           `json:"media_type"` // movie | tv
	TMDBID           int              `json:"tmdb_id"`
	Title            string           `json:"title"`
	OriginalTitle    string           `json:"original_title,omitempty"`
	Year             string           `json:"year,omitempty"`
	ReleaseDate      string           `json:"release_date,omitempty"`
	Status           string           `json:"status,omitempty"`
	Overview         string           `json:"overview,omitempty"`
	PosterPath       string           `json:"poster_path,omitempty"`
	BackdropPath     string           `json:"backdrop_path,omitempty"`
	VoteAverage      float64          `json:"vote_average,omitempty"`
	IMDBID           string           `json:"imdb_id,omitempty"`
	Genres           []string         `json:"genres,omitempty"`
	GenreIDs         []int            `json:"genre_ids,omitempty"`
	NumberOfSeasons  int              `json:"number_of_seasons,omitempty"`
	Seasons          []map[string]any `json:"seasons,omitempty"`
	NextEpisodeToAir *TMDBEpisodeItem `json:"next_episode_to_air,omitempty"`
	LastEpisodeToAir *TMDBEpisodeItem `json:"last_episode_to_air,omitempty"`
	Raw              map[string]any   `json:"raw,omitempty"`
}

// TMDBSeasonSummary 描述 TMDBMetadataResponse.Seasons 与 MediaRecognizeResponse.Seasons 中的单季摘要强类型视图。
// AirDate 为可选规范化逐季开播日期（YYYY-MM-DD，omitempty），TMDB 未提供或日期无效时为空字符串并在 JSON 中省略，
// 绝不回退整剧首播日期。
type TMDBSeasonSummary struct {
	SeasonNumber int    `json:"season_number"`
	Episodes     []int  `json:"episodes,omitempty"`
	EpisodeCount int    `json:"episode_count"`
	AirDate      string `json:"air_date,omitempty"`
}

// TMDBEpisodeItem 描述 TMDB TV 单集公开元数据（严禁包含 API Key 或代理凭据）。
type TMDBEpisodeItem struct {
	ID            int     `json:"id,omitempty"`
	SeasonNumber  int     `json:"season_number"`
	EpisodeNumber int     `json:"episode_number"`
	Name          string  `json:"name,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	AirDate       string  `json:"air_date,omitempty"`
	Runtime       int     `json:"runtime,omitempty"`
	StillPath     string  `json:"still_path,omitempty"`
	VoteAverage   float64 `json:"vote_average,omitempty"`
	EpisodeType   string  `json:"episode_type,omitempty"`
}

// TMDBSeasonEpisodes 描述 TMDB TV 单季摘要及其逐集列表。
type TMDBSeasonEpisodes struct {
	SeasonNumber int               `json:"season_number"`
	Name         string            `json:"name,omitempty"`
	Overview     string            `json:"overview,omitempty"`
	AirDate      string            `json:"air_date,omitempty"`
	PosterPath   string            `json:"poster_path,omitempty"`
	EpisodeCount int               `json:"episode_count"`
	Episodes     []TMDBEpisodeItem `json:"episodes"`
}

// TMDBTVEpisodesOptions 定义 GET /host/v1/metadata/tmdb/tv/{id}/episodes 的可选查询参数。
type TMDBTVEpisodesOptions struct {
	Season       *int   `json:"season,omitempty"`
	Language     string `json:"language,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
}

const maxTMDBEpisodeGroupLen = 64

// ValidateTMDBEpisodeGroup 校验并规范化可选 TMDB episode_group ID：
// 空串表示未指定分组（沿用默认分组逻辑）；非空仅允许 1..64 位以字母或数字开头的 [A-Za-z0-9_-]，防止路径穿越与注入。
func ValidateTMDBEpisodeGroup(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > maxTMDBEpisodeGroupLen {
		return "", errors.New("episode_group 长度不能超过 64 字符")
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if i == 0 {
			if !isAlphaNum {
				return "", errors.New("episode_group 仅允许字母或数字开头，且仅包含字母、数字、下划线与连字符")
			}
			continue
		}
		if !isAlphaNum && ch != '_' && ch != '-' {
			return "", errors.New("episode_group 包含非法字符，仅允许字母、数字、下划线与连字符")
		}
	}
	return s, nil
}

// TMDBTVEpisodesResponse 是 GET /host/v1/metadata/tmdb/tv/{id}/episodes 的脱敏只读响应。
type TMDBTVEpisodesResponse struct {
	TMDBID        int                  `json:"tmdb_id"`
	Name          string               `json:"name,omitempty"`
	OriginalName  string               `json:"original_name,omitempty"`
	Season        *int                 `json:"season,omitempty"`
	EpisodeGroup  string               `json:"episode_group,omitempty"`
	TotalSeasons  int                  `json:"total_seasons,omitempty"`
	Truncated     bool                 `json:"truncated,omitempty"`
	Seasons       []TMDBSeasonEpisodes `json:"seasons"`
	Episodes      []TMDBEpisodeItem    `json:"episodes"`
	PartialErrors map[string]string    `json:"partial_errors,omitempty"`
}

// DownloadContextResponse 是 GET /host/v1/download/context?hash=... 的严格脱敏只读下载上下文响应。
// 仅对命中宿主下载历史行的任务返回白名单安全上下文并按需补查全量脱敏 trackers（无下载历史行的辅种不经此接口返回）；
// 严禁暴露宿主机本地路径、下载器信息、私有站点域名/URL、种子下载链接及任何凭据明文。
type DownloadContextResponse struct {
	DownloadHash       string   `json:"download_hash"`
	Title              string   `json:"title,omitempty"`
	Year               string   `json:"year,omitempty"`
	Type               string   `json:"type,omitempty"`
	TMDBID             int      `json:"tmdbid,omitempty"`
	MediaSource        string   `json:"media_source,omitempty"`
	MediaID            string   `json:"media_id,omitempty"`
	Seasons            string   `json:"seasons,omitempty"`
	Episodes           string   `json:"episodes,omitempty"`
	TorrentName        string   `json:"torrent_name,omitempty"`
	TorrentDescription string   `json:"torrent_description,omitempty"`
	Date               string   `json:"date,omitempty"`
	CreatedAt          string   `json:"created_at,omitempty"`
	MediaCategory      string   `json:"media_category,omitempty"`
	Trackers           []string `json:"trackers,omitempty"`
}

// MediaExistsLocation 表示单台 Emby/Jellyfin 媒体服务器上的脱敏媒体库定位结果（严禁包含本地路径、地址、内网 IP 或凭据）。
type MediaExistsLocation struct {
	ServerID   string   `json:"server_id"`
	LibraryIDs []string `json:"library_ids"`
}

// MediaExistsRequest 查询媒体库（Emby/Jellyfin/本地快照/近期整理）是否已存在影片或缺失集数，并可选返回 Emby/Jellyfin 脱敏媒体库定位信息。
// 支持传入 tmdb_id、imdb_id 或归一化外部身份 media_source + media_id（兼容 tmdb/imdb/douban/bangumi/anilist/tvdb 等，media_id 支持 "source:id" 前缀）：
// 宿主优先按精确外部 ProviderId 查询媒体服务器，未命中时按需经宿主元数据映射换算标准 ID；
// 当请求携带明确外部身份且未精确命中时，标题兜底会启用防串台保护，跳过已绑定其他外部身份的同名异作品。
type MediaExistsRequest struct {
	Type                string `json:"type,omitempty"`       // 电影 | 电视剧 | movie | tv
	MediaType           string `json:"media_type,omitempty"` // 可选别名：type 为空时回退读取
	Title               string `json:"title,omitempty"`
	Year                string `json:"year,omitempty"`
	TMDBID              int    `json:"tmdb_id,omitempty"`
	IMDBID              string `json:"imdb_id,omitempty"`
	MediaSource         string `json:"media_source,omitempty"` // 外部身份来源（tmdb/imdb/douban/bangumi/anilist/tvdb 等）
	MediaID             string `json:"media_id,omitempty"`     // 外部身份 ID（支持携带 "source:id" 前缀）
	Season              *int   `json:"season,omitempty"`
	RaiseOnQueryFailure bool   `json:"raise_on_query_failure,omitempty"` // 为 true 且媒体库查询失败时由宿主返回明确 502/503 错误
}

// MediaExistsResponse 返回媒体库存在性快照（电影存在标识、剧集每季已有集号列表、Emby/Jellyfin 脱敏库定位及查询健康状态）。
type MediaExistsResponse struct {
	Exists         bool                  `json:"exists"`
	MovieExists    bool                  `json:"movie_exists"`
	SeasonEpisodes map[int][]int         `json:"season_episodes,omitempty"`
	ServerID       string                `json:"server_id,omitempty"`
	LibraryIDs     []string              `json:"library_ids"`
	Locations      []MediaExistsLocation `json:"locations"`
	QueriedLive    bool                  `json:"queried_live,omitempty"`
	QueryFailed    bool                  `json:"query_failed,omitempty"` // 明确区分「媒体库查询失败」与「未找到」
	QueryError     string                `json:"query_error,omitempty"`
}

// DoubanMetadataResponse 返回复用宿主 DoubanClient 查得的豆瓣条目详情与限流信号。
type DoubanMetadataResponse struct {
	DoubanID      string   `json:"douban_id"`
	Title         string   `json:"title,omitempty"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Year          string   `json:"year,omitempty"`
	ReleaseDate   string   `json:"release_date,omitempty"`
	MediaType     string   `json:"media_type,omitempty"` // movie | tv
	PosterPath    string   `json:"poster_path,omitempty"`
	Overview      string   `json:"overview,omitempty"`
	VoteAverage   float64  `json:"vote_average,omitempty"`
	IMDBID        string   `json:"imdb_id,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	RateLimited   bool     `json:"rate_limited,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// TMDBMatchRequest 按标题、年份、媒体类型与季数在宿主 TMDB 侧匹配最佳条目详情。
type TMDBMatchRequest struct {
	Name      string `json:"name"`
	Year      string `json:"year,omitempty"`
	MediaType string `json:"media_type,omitempty"` // movie | tv | 电影 | 电视剧
	Season    *int   `json:"season,omitempty"`
}

// RSSFetchRequest 请求宿主抓取 RSS XML（use_proxy=true 时复用系统 PROXY_HOST，凭据不出宿主）。
type RSSFetchRequest struct {
	URL        string `json:"url"`
	UseProxy   bool   `json:"use_proxy,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// RSSFetchResponse 返回抓取到的 RSS 原始文本内容。
type RSSFetchResponse struct {
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type,omitempty"`
	Body        string `json:"body"`
}

// TransferHistoryEntry 表示整理历史游标分页的单条记录（供事件丢失补偿）。
type TransferHistoryEntry struct {
	ID            int64  `json:"id"`
	SrcPath       string `json:"src_path"`
	SrcStorage    string `json:"src_storage,omitempty"`
	DestPath      string `json:"dest_path,omitempty"`
	DestStorage   string `json:"dest_storage,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Type          string `json:"type,omitempty"`
	Title         string `json:"title,omitempty"`
	Year          string `json:"year,omitempty"`
	TMDBID        int    `json:"tmdb_id,omitempty"`
	IMDBID        string `json:"imdb_id,omitempty"`
	MediaSource   string `json:"media_source,omitempty"`
	MediaID       string `json:"media_id,omitempty"`
	Season        string `json:"season,omitempty"`
	Episode       string `json:"episode,omitempty"`
	EpisodeGroup  string `json:"episode_group,omitempty"`
	Status        bool   `json:"status"`
	ErrMsg        string `json:"errmsg,omitempty"`
	Date          string `json:"date,omitempty"`
	DownloadHash  string `json:"download_hash,omitempty"`
	StrmPath      string `json:"strm_path,omitempty"`
	CloudPath     string `json:"cloud_path,omitempty"`
	CloudUploaded bool   `json:"cloud_uploaded,omitempty"`
}

// TransferHistoryPage 是 GET /host/v1/transfer/history 的分页/游标响应。
type TransferHistoryPage struct {
	Items   []TransferHistoryEntry `json:"items"`
	LastID  int64                  `json:"last_id"`
	HasMore bool                   `json:"has_more"`
	Total   int                    `json:"total,omitempty"`
	Page    int                    `json:"page,omitempty"`
	Count   int                    `json:"count,omitempty"`
}

// SiteSummary 是脱敏后的站点摘要（强类型白名单投影：严禁包含 Cookie、UA、Token、APIKey、Proxy、Passkey、RSS URL）。
type SiteSummary struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Domain        string `json:"domain"`
	URL           string `json:"url,omitempty"` // 严格脱敏后的站点地址（仅 scheme://host[:port][path]，剥离 userinfo/query/fragment，仅 http/https）
	Enabled       bool   `json:"enabled"`
	Public        bool   `json:"public,omitempty"`
	RSS           bool   `json:"rss,omitempty"`
	Schema        string `json:"schema,omitempty"`         // 站点协议架构标识（如 NexusPhp / SunnyPT / MTorrent），脱敏非凭据
	SupportsAPI   bool   `json:"supports_api"`             // 站点 Schema 是否支持 SiteFetch(TargetAPI) 通道（与宿主 resolveSiteAPIAuth 单一数据源一致）
	APIURLHost    string `json:"api_url_host,omitempty"`   // 脱敏后的站点 API 主机名（仅 host，绝不含 path/query/userinfo）
	HasAPIKey     bool   `json:"has_api_key,omitempty"`    // 宿主是否已为该站点配置 API Key（仅布尔状态，绝不暴露凭据）
	HasCookie     bool   `json:"has_cookie,omitempty"`     // 宿主是否已为该站点配置 Cookie（仅布尔状态，绝不暴露凭据）
	LimitInterval int    `json:"limit_interval,omitempty"` // 站点访问频率流控周期（秒，非敏感整数配置）
	LimitCount    int    `json:"limit_count,omitempty"`    // 站点访问频率单位周期最大请求次数（非敏感整数配置）
	LimitSeconds  int    `json:"limit_seconds,omitempty"`  // 站点单次请求最小间隔（秒，非敏感整数配置）
}

// 站点用户数据刷新失败固定脱敏错误码白名单（严禁输出原始 ErrMsg 原文）。
const (
	SiteUserDataErrorAuthFailed   = "auth_failed"
	SiteUserDataErrorTimeout      = "timeout"
	SiteUserDataErrorNetworkError = "network_error"
	SiteUserDataErrorRateLimited  = "rate_limited"
	SiteUserDataErrorParseError   = "parse_error"
	SiteUserDataErrorSiteDisabled = "site_disabled"
	SiteUserDataErrorUnsupported  = "unsupported"
	SiteUserDataErrorUnknown      = "unknown"
)

// IsKnownSiteUserDataErrorCode 判断错误码是否属于站点用户数据脱敏固定枚举白名单。
func IsKnownSiteUserDataErrorCode(code string) bool {
	switch code {
	case SiteUserDataErrorAuthFailed,
		SiteUserDataErrorTimeout,
		SiteUserDataErrorNetworkError,
		SiteUserDataErrorRateLimited,
		SiteUserDataErrorParseError,
		SiteUserDataErrorSiteDisabled,
		SiteUserDataErrorUnsupported,
		SiteUserDataErrorUnknown:
		return true
	default:
		return false
	}
}

// ClassifySiteUserDataErrorCode 将任意站点刷新原始错误信息映射为固定脱敏枚举错误码，
// 绝不透传原始 ErrMsg、站点域名、Cookie、Passkey、Token 或堆栈文本。
func ClassifySiteUserDataErrorCode(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return SiteUserDataErrorUnknown
	}
	if IsKnownSiteUserDataErrorCode(low) {
		return low
	}
	// 1. 限流 / 熔断 / 人机验证质询优先于通用 403 鉴权判定，防止 Cloudflare 403 质询误判为凭据失效
	for _, kw := range []string{
		"429", "too many requests", "rate limit", "rate_limit", "ratelimit",
		"限流", "频繁", "頻繁", "熔断", "circuit",
		"cloudflare", "人机验证", "人機驗證", "质询", "質詢", "challenge", "captcha",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorRateLimited
		}
	}
	// 2. 鉴权/登录失效
	for _, kw := range []string{
		"401", "403", "unauthorized", "unauthenticated", "forbidden",
		"invalid token", "token expired", "invalid_token", "token_expired",
		"bad credentials", "invalid credentials", "invalid api", "api key",
		"not logged in", "login required", "please login", "cookie",
		"鉴权", "鑒權", "认证", "認證", "未授权", "未授權", "登录", "登錄", "令牌", "凭证", "憑證",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorAuthFailed
		}
	}
	// 3. 超时
	for _, kw := range []string{
		"deadline exceeded", "context deadline", "timeout", "timed out", "i/o timeout",
		"超时", "超時", "逾时", "逾時",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorTimeout
		}
	}
	// 4. 站点停用 / 未启用
	for _, kw := range []string{
		"site_disabled", "disabled", "inactive", "停用", "禁用", "未启用", "未啟用",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorSiteDisabled
		}
	}
	// 5. 不支持 / 公开站无个人数据
	for _, kw := range []string{
		"unsupported", "公开站", "公開站", "不支持", "不支援", "无个人做种", "無個人做種",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorUnsupported
		}
	}
	// 6. 解析 / 空页面异常
	for _, kw := range []string{
		"parse", "unmarshal", "invalid character", "syntax error",
		"解析", "未提取到有效用户信息", "空壳", "空殼", "非 json", "非json",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorParseError
		}
	}
	// 7. 网络 / 传输层 / 上游网关错误
	for _, kw := range []string{
		"dial ", "connection refused", "connection reset", "broken pipe", "eof",
		"no such host", "lookup ", "dns", "tls", "x509", "ssl", "network",
		"502", "503", "504", "bad gateway", "service unavailable", "gateway timeout",
		"网络", "網絡", "连接", "連接", "连通", "連通", "读取响应失败", "讀取響應失敗",
	} {
		if strings.Contains(low, kw) {
			return SiteUserDataErrorNetworkError
		}
	}
	return SiteUserDataErrorUnknown
}

// SiteUserDataItem 是脱敏后的单站点最新用户统计快照（强类型白名单投影：
// 严禁包含 Cookie、Passkey、Token、APIKey、UA、Proxy、URL 凭据、站内信正文或原始错误）。
// 其中 SiteID 对应当前受管站点主键 site.id，SiteUserID 对应宿主 SiteUserData.UserID（siteuserdata.userid）。
//
// 做种体积未知保护语义：
//   - SeedingSizeKnown == &true：SeedingSize 为真实字节数（含确实 0 做种时的 0）；
//   - SeedingSizeKnown == &false：做种体积无法获取、发生分页截断或该站尚无成功快照，JSON 序列化省略 seeding_size 键，避免伪造 0；
//   - SeedingSizeKnown == nil：旧宿主向后兼容态，按原样序列化 seeding_size。
//
// 刷新状态与失败最小投影语义：
//   - LastRefreshOK == &true：最近一次刷新成功；
//   - LastRefreshOK == &false：最近一次尝试失败，LastRefreshAt 为最近尝试时间，LastErrorCode 为固定脱敏枚举；
//     若存在历史成功快照则保留其数值字段与 UpdatedAt；若从未成功则仅返回站点身份 + 刷新状态最小投影（UpdatedAt 为空）。
type SiteUserDataItem struct {
	SiteID           int64   `json:"site_id"`
	Name             string  `json:"name"`
	Domain           string  `json:"domain"`
	SiteUserID       string  `json:"site_user_id"`
	Username         string  `json:"username"`
	UserLevel        string  `json:"user_level"`
	JoinAt           string  `json:"join_at"`
	Bonus            float64 `json:"bonus"`
	Upload           int64   `json:"upload"`
	Download         int64   `json:"download"`
	Ratio            float64 `json:"ratio"`
	Seeding          int     `json:"seeding"`
	SeedingSize      int64   `json:"seeding_size"`
	SeedingSizeKnown *bool   `json:"seeding_size_known,omitempty"`
	Leeching         int     `json:"leeching"`
	LeechingSize     int64   `json:"leeching_size"`
	MessageUnread    int     `json:"message_unread"`
	UpdatedDay       string  `json:"updated_day,omitempty"`
	UpdatedTime      string  `json:"updated_time,omitempty"`
	UpdatedAt        string  `json:"updated_at,omitempty"`
	LastRefreshOK    *bool   `json:"last_refresh_ok,omitempty"`
	LastRefreshAt    string  `json:"last_refresh_at,omitempty"`
	LastErrorCode    string  `json:"last_error_code,omitempty"`
}

// MarshalJSON 在明确标记做种体积未知（SeedingSizeKnown != nil && !*SeedingSizeKnown）时省略 seeding_size 键，
// 避免桥接层向插件伪造 "seeding_size":0，同时在其余场景保持完全向后兼容。
func (it SiteUserDataItem) MarshalJSON() ([]byte, error) {
	if it.SeedingSizeKnown != nil && !*it.SeedingSizeKnown {
		type alias struct {
			SiteID           int64   `json:"site_id"`
			Name             string  `json:"name"`
			Domain           string  `json:"domain"`
			SiteUserID       string  `json:"site_user_id"`
			Username         string  `json:"username"`
			UserLevel        string  `json:"user_level"`
			JoinAt           string  `json:"join_at"`
			Bonus            float64 `json:"bonus"`
			Upload           int64   `json:"upload"`
			Download         int64   `json:"download"`
			Ratio            float64 `json:"ratio"`
			Seeding          int     `json:"seeding"`
			SeedingSizeKnown *bool   `json:"seeding_size_known,omitempty"`
			Leeching         int     `json:"leeching"`
			LeechingSize     int64   `json:"leeching_size"`
			MessageUnread    int     `json:"message_unread"`
			UpdatedDay       string  `json:"updated_day,omitempty"`
			UpdatedTime      string  `json:"updated_time,omitempty"`
			UpdatedAt        string  `json:"updated_at,omitempty"`
			LastRefreshOK    *bool   `json:"last_refresh_ok,omitempty"`
			LastRefreshAt    string  `json:"last_refresh_at,omitempty"`
			LastErrorCode    string  `json:"last_error_code,omitempty"`
		}
		return json.Marshal(alias{
			SiteID:           it.SiteID,
			Name:             it.Name,
			Domain:           it.Domain,
			SiteUserID:       it.SiteUserID,
			Username:         it.Username,
			UserLevel:        it.UserLevel,
			JoinAt:           it.JoinAt,
			Bonus:            it.Bonus,
			Upload:           it.Upload,
			Download:         it.Download,
			Ratio:            it.Ratio,
			Seeding:          it.Seeding,
			SeedingSizeKnown: it.SeedingSizeKnown,
			Leeching:         it.Leeching,
			LeechingSize:     it.LeechingSize,
			MessageUnread:    it.MessageUnread,
			UpdatedDay:       it.UpdatedDay,
			UpdatedTime:      it.UpdatedTime,
			UpdatedAt:        it.UpdatedAt,
			LastRefreshOK:    it.LastRefreshOK,
			LastRefreshAt:    it.LastRefreshAt,
			LastErrorCode:    it.LastErrorCode,
		})
	}
	type plain SiteUserDataItem
	return json.Marshal(plain(it))
}

// SiteUserDataResponse 是 GET /host/v1/sites/user-data 的只读脱敏响应。
// 当尚未采集到任何当前受管站点的用户统计时，返回 Ready=false 与空切片 Items=[]（绝不序列化为 null）。
type SiteUserDataResponse struct {
	Ready bool               `json:"ready"`
	Items []SiteUserDataItem `json:"items"`
}

// SiteUserDataRefreshRequest 是 POST /host/v1/sites/user-data/refresh 的请求参数。
// SiteIDs 为空或省略时表示刷新全部已启用的非公开受管站点；非空时按上限校验、去重并逐站刷新。
type SiteUserDataRefreshRequest struct {
	SiteIDs []int64 `json:"site_ids,omitempty"`
}

// SiteUserDataRefreshSiteResult 描述单站点本次刷新尝试的严格脱敏结果摘要。
type SiteUserDataRefreshSiteResult struct {
	SiteID    int64  `json:"site_id"`
	OK        bool   `json:"ok"`
	ErrorCode string `json:"error_code,omitempty"`
}

// SiteUserDataRefreshResponse 是 POST /host/v1/sites/user-data/refresh 的严格脱敏响应。
// 严禁包含 Cookie、Passkey、URL、HTML 片段或原始错误文本。
type SiteUserDataRefreshResponse struct {
	Scope          string                          `json:"scope"` // "all" | "site" | "sites"
	RequestedCount int                             `json:"requested_count"`
	SucceededCount int                             `json:"succeeded_count"`
	FailedCount    int                             `json:"failed_count"`
	SkippedCount   int                             `json:"skipped_count"`
	Coalesced      bool                            `json:"coalesced,omitempty"`
	RefreshedAt    string                          `json:"refreshed_at"`
	Results        []SiteUserDataRefreshSiteResult `json:"results"`
}

// SiteFetch 目标通道常量。
const (
	SiteFetchTargetWeb = "web" // 默认：使用站点主地址 URL，注入站点 Cookie 与 UA
	SiteFetchTargetAPI = "api" // API 通道：使用宿主可信站点 APIURL 基址，仅注入站点 API 凭据（不发送 Cookie）
)

// SiteFetchRequest 请求宿主代表指定站点发起受控 HTTP 请求（自动注入站点 Cookie/API Key、UA 与代理，凭据永不出宿主）。
type SiteFetchRequest struct {
	SiteID         int64             `json:"site_id"`
	Method         string            `json:"method,omitempty"` // GET | POST（默认 GET）
	Target         string            `json:"target,omitempty"` // web（默认）| api
	URL            string            `json:"url,omitempty"`    // 相对路径或同源完整 URL；空值默认站点主地址或 API 基址
	Headers        map[string]string `json:"headers,omitempty"`
	Body           string            `json:"body,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
}

// SiteFetch 响应体编码标识常量。
const (
	SiteFetchBodyEncodingText   = "text"   // 合法 UTF-8 文本响应，正文在 Body 字段
	SiteFetchBodyEncodingBase64 = "base64" // 二进制或非 UTF-8 响应，原始字节经标准 Base64 编码后在 BodyBase64 字段
)

// SiteFetchResponse 返回站点代发响应（已剥离 Set-Cookie 等敏感响应头；FinalURL 仅含脱敏后的 scheme://host/path）。
type SiteFetchResponse struct {
	StatusCode   int               `json:"status_code"`
	FinalURL     string            `json:"final_url,omitempty"`
	ContentType  string            `json:"content_type,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Body         string            `json:"body,omitempty"`
	BodyBase64   string            `json:"body_base64,omitempty"`
	BodyEncoding string            `json:"body_encoding,omitempty"` // text | base64
}

// RawBody 返回原始响应体字节：当 BodyEncoding 为 "base64" 或 BodyBase64 非空时按标准 Base64 解码，
// 否则返回 []byte(r.Body)。
func (r *SiteFetchResponse) RawBody() ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if strings.EqualFold(strings.TrimSpace(r.BodyEncoding), SiteFetchBodyEncodingBase64) || r.BodyBase64 != "" {
		return base64.StdEncoding.DecodeString(r.BodyBase64)
	}
	return []byte(r.Body), nil
}

// SiteFetchTorrentRequest 请求宿主代表指定站点安全抓取 .torrent 种子文件字节（凭据、passkey、rsskey 与一次性换票 URL 永不出宿主）。
// TorrentID 与 DownloadURL 至少提供一个。
type SiteFetchTorrentRequest struct {
	SiteID         int64  `json:"site_id"`
	TorrentID      string `json:"torrent_id,omitempty"`      // 站点种子 ID（可选；API 换票 / UNIT3D 等通用模板站点适用）
	DownloadURL    string `json:"download_url,omitempty"`    // 插件解析出的相对路径或同站下载 URL（可选；严格同站校验）
	DownloadTicket string `json:"download_ticket,omitempty"` // 宿主 BrowseSite 签发的短时下载票据（可选；替代下载链接，避免向插件暴露签名/凭据）
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"` // 单次抓取超时（秒，可选；同时尊重 ctx deadline）
}

// SiteFetchTorrentResponse 返回宿主校验通过的 .torrent 原始字节。
// HTTP JSON 传输层以标准 Base64 编码在 DataBase64 中传输，HostClient.FetchSiteTorrent 会自动解码填充 Data。
type SiteFetchTorrentResponse struct {
	Data        []byte `json:"-"`                      // 解码后的完整无损 .torrent 原始字节
	DataBase64  string `json:"data_base64,omitempty"`  // HTTP JSON 传输层标准 Base64 编码的 .torrent 字节
	Filename    string `json:"filename,omitempty"`     // 安全脱敏后的文件名（不含路径分隔符或凭据）
	ContentType string `json:"content_type,omitempty"` // 上游响应 Content-Type
	StatusCode  int    `json:"status_code"`            // 上游响应 HTTP 状态码
}

// SiteBrowseRequest 请求宿主按站点 Schema 浏览候选项（keyword 为空表示浏览最新；非空表示站内搜索）。
// 宿主复用自身 Spider 与站点流控/健康哨兵，返回脱敏候选项；凭据与带 passkey 的下载链接不会出宿主。
type SiteBrowseRequest struct {
	SiteID   int64  `json:"site_id"`
	Keyword  string `json:"keyword,omitempty"`  // 为空=浏览最新；非空=站内搜索
	Category string `json:"category,omitempty"` // 可选：站点分类过滤（schema 自己的分类参数）
	Page     int    `json:"page,omitempty"`     // 从 0 开始
}

// SiteBrowseItem 是脱敏后的单个种子候选。不包含 Cookie、UA、APIKey、passkey 与原始 enclosure。
// TorrentID 可直接传给 SiteFetchTorrent 取 .torrent（NexusPhp / MTorrent 等 schema 通用）。
type SiteBrowseItem struct {
	SiteID               int64    `json:"site_id"`
	Title                string   `json:"title"`
	Description          string   `json:"description,omitempty"`
	Size                 int64    `json:"size,omitempty"`
	Seeders              int      `json:"seeders,omitempty"`
	Peers                int      `json:"peers,omitempty"`
	PubDate              string   `json:"pubdate,omitempty"`
	FreeDate             string   `json:"freedate,omitempty"`
	DownloadVolumeFactor float64  `json:"downloadvolumefactor"`
	UploadVolumeFactor   float64  `json:"uploadvolumefactor"`
	HitAndRun            bool     `json:"hit_and_run,omitempty"`
	Category             string   `json:"category,omitempty"`
	Labels               []string `json:"labels,omitempty"`
	PageURL              string   `json:"page_url,omitempty"`
	TorrentID            string   `json:"torrent_id,omitempty"`
	DownloadTicket       string   `json:"download_ticket,omitempty"` // 宿主侧短时下载票据，可传给 FetchSiteTorrent.DownloadTicket
}

// SiteBrowseResponse 是站点浏览响应。
type SiteBrowseResponse struct {
	SiteID  int64            `json:"site_id,omitempty"`
	Items   []SiteBrowseItem `json:"items"`
	HasMore bool             `json:"has_more,omitempty"`
}

// 媒体服刷新模式常量。
const (
	RefreshModeByPath        = "by_path"
	RefreshModeItem          = "item"
	RefreshModeLibrary       = "library"
	RefreshModeScheduledTask = "scheduled_task"
)

// MediaServerRefreshRequest 请求宿主刷新 Emby / Jellyfin / Plex（API Key 留在宿主）。
type MediaServerRefreshRequest struct {
	Server    string `json:"server,omitempty"`
	Mode      string `json:"mode"` // by_path | item | library | scheduled_task
	Path      string `json:"path,omitempty"`
	ItemID    string `json:"item_id,omitempty"`
	LibraryID string `json:"library_id,omitempty"`
	TaskName  string `json:"task_name,omitempty"` // 如 ScanExternalTrackTask
	MediaType string `json:"media_type,omitempty"`
}

// MediaServerRefreshResponse 媒体服刷新执行结果。
type MediaServerRefreshResponse struct {
	Success bool   `json:"success"`
	Server  string `json:"server,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Message string `json:"message,omitempty"`
}

// ---------------- 轻量只读媒体库聚合、文件目标与沙箱安全封面契约 ----------------

// LibraryMediaQuery 描述插件只读媒体库作品分页查询参数（基于宿主现有记录，不触发扫盘）。
type LibraryMediaQuery struct {
	Type     string `json:"type,omitempty"`      // movie | tv | ""
	Query    string `json:"query,omitempty"`     // 标题或年份关键词过滤
	Page     int    `json:"page,omitempty"`      // 默认 1
	PageSize int    `json:"page_size,omitempty"` // 默认 30，上限 100
}

// LibraryMediaItem 表示按作品聚合的只读媒体摘要（严禁包含任何物理文件路径）。
type LibraryMediaItem struct {
	MediaID     string `json:"media_id"` // 宿主稳定作品 ID（优先 tmdb:<type>:<id>，无 TMDB ID 时按类型+规范化标题+年份确定性生成）
	Type        string `json:"type"`     // movie | tv
	Title       string `json:"title"`
	Year        string `json:"year,omitempty"`
	TMDBID      int    `json:"tmdb_id,omitempty"`
	IMDBID      string `json:"imdb_id,omitempty"`
	PosterURL   string `json:"poster_url,omitempty"`   // 封面引用（可传入 ResolveLibraryArtwork）
	BackdropURL string `json:"backdrop_url,omitempty"` // 背景图引用（可传入 ResolveLibraryArtwork）
	ArtworkRef  string `json:"artwork_ref,omitempty"`  // 推荐用于 ResolveLibraryArtwork 的首选封面引用
	FileCount   int    `json:"file_count"`
	SeasonCount int    `json:"season_count,omitempty"`
	Seasons     []int  `json:"seasons,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// LibraryMediaPage 是 GET /host/v1/library/media 的分页响应。
type LibraryMediaPage struct {
	Items    []LibraryMediaItem `json:"items"`
	Total    int                `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
	HasMore  bool               `json:"has_more"`
	Source   string             `json:"source"` // 标注数据来源于宿主既有记录（不触发扫盘）
}

// LibraryTargetQuery 描述查询单部作品授权文件目标的分页与季号筛选参数。
type LibraryTargetQuery struct {
	MediaID  string `json:"media_id"`
	Season   *int   `json:"season,omitempty"`    // 可选按季筛选
	Page     int    `json:"page,omitempty"`      // 默认 1
	PageSize int    `json:"page_size,omitempty"` // 默认 100，上限 200
}

// LibraryTargetItem 表示单部作品下位于当前授权目录内的文件目标（可直接传给 HostClient.ReadStorageStream）。
type LibraryTargetItem struct {
	FileID     string `json:"file_id"`             // 确定性稳定文件标识
	Storage    string `json:"storage"`             // local | u115 | u139 | ...
	Path       string `json:"path"`                // 仅限授权目录内路径
	PickCode   string `json:"pick_code,omitempty"` // 云盘句柄（绝不含 Cookie/Token/长期直链）
	FileName   string `json:"file_name"`
	Size       int64  `json:"size,omitempty"`
	Season     *int   `json:"season,omitempty"`
	Episode    *int   `json:"episode,omitempty"`
	TransferID int64  `json:"transfer_id,omitempty"`
	IsSTRM     bool   `json:"is_strm,omitempty"`
	UpdatedAt  string `json:"updated_at,omitempty"`
}

// LibraryTargetPage 是 GET /host/v1/library/media/{id}/targets 的分页响应。
type LibraryTargetPage struct {
	MediaID  string              `json:"media_id"`
	Items    []LibraryTargetItem `json:"items"`
	Total    int                 `json:"total"`
	Page     int                 `json:"page"`
	PageSize int                 `json:"page_size"`
	HasMore  bool                `json:"has_more"`
}

// ResolveLibraryArtworkRequest 请求宿主将受控封面引用解析为沙箱 iframe 可直接 <img src> 加载的短时安全只读 URL。
type ResolveLibraryArtworkRequest struct {
	ArtworkRef string `json:"artwork_ref,omitempty"` // 首选封面引用（TMDB 图片路径或受控媒体服务器图片引用）
	PosterURL  string `json:"poster_url,omitempty"`  // 兼容别名：未提供 artwork_ref 时回退读取
	Kind       string `json:"kind,omitempty"`        // poster | backdrop（可选）
	Width      int    `json:"width,omitempty"`       // 可选期望宽度（宿主按安全档位夹逼）
}

// ResolveLibraryArtworkResponse 返回短时安全封面只读 URL（无图或不支持来源时返回空 URL）。
type ResolveLibraryArtworkResponse struct {
	URL       string `json:"url"`
	ExpiresAt int64  `json:"expires_at,omitempty"` // Unix 秒
}
