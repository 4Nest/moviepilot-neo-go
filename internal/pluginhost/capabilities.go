package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// DefaultHookTimeout 是同步拦截 Hook（AuthIntercept / SubscribeIntercept）的硬超时熔断上限。
const DefaultHookTimeout = 800 * time.Millisecond

// DefaultSyncHookTimeout 是 Phase 3 同步链式业务 Hook（completion_check / episodes_refresh / resource.* / transfer.intercept）的默认单插件超时上限。
const DefaultSyncHookTimeout = 3 * time.Second

// DefaultPluginDataResetHookTimeout 是 plugin.data.reset 前置同步 Hook 的默认严格短超时上限。
const DefaultPluginDataResetHookTimeout = 5 * time.Second

// DefaultMediaConvertHookTimeout 是 media.recognize_convert 动态来源转换同步 Hook 的默认单插件超时上限。
const DefaultMediaConvertHookTimeout = 3 * time.Second

// MaxMediaConvertHookTimeout 是 media.recognize_convert 单插件超时的硬上限（避免慢插件拖死调用方）。
const MaxMediaConvertHookTimeout = 10 * time.Second

// MaxMediaConvertTotalTimeout 是单次动态来源跨源转换遍历所有候选插件的总超时上限。
const MaxMediaConvertTotalTimeout = 10 * time.Second

// MaxMediaConvertDepth 限制动态媒体来源跨源转换的最大嵌套深度，防止跨插件递归死循环。
const MaxMediaConvertDepth = 2

// KVStore 封装 plugindata 表的按 plugin_id 隔离读写（由 L4 装配 internal/db 实现）。
type KVStore interface {
	GetPluginData(ctx context.Context, pluginID, key string) (any, bool, error)
	SetPluginData(ctx context.Context, pluginID, key string, value any) error
	DeletePluginData(ctx context.Context, pluginID, key string) error
	DeleteAllPluginData(ctx context.Context, pluginID string) error
}

// ConfigStore 封装单个插件配置的持久化读写（对应存量 systemconfig 中 PluginConfig:<id>）。
type ConfigStore interface {
	GetPluginConfig(ctx context.Context, pluginID string) (map[string]any, error)
	SavePluginConfig(ctx context.Context, pluginID string, cfg map[string]any) error
	DeletePluginConfig(ctx context.Context, pluginID string) error
}

// DownloaderGateway 为 SeedCleaner 等插件提供下载器快照与删种能力。
type DownloaderGateway interface {
	ListDownloaders(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error)
	DeleteTorrent(ctx context.Context, req pluginsdk.DeleteTorrentRequest) (bool, string, error)
}

// DownloaderDeleteGuard 为 DownloaderGateway 的可选标记接口：
// 表示 DeleteTorrent 会在 req.AddedOn 非 nil 时对当前任务的 added_on 做精确代际校验，不匹配即拒绝删除。
// 未实现该接口时 Host Bridge 不宣告 downloader.delete_guard.v1，并直接拒绝携带 added_on 的删种请求。
type DownloaderDeleteGuard interface {
	GuardsDeleteByAddedOn() bool
}

// DownloaderControlGateway 为 DownloaderGateway 的可选扩展子接口，提供种子控制、标签/分类更新、安全加种与宿主内跨下载器转种能力。
// 严禁向插件暴露原始 .torrent 导出接口；AddTorrent 的 decodedTorrent 参数由宿主桥解码或经 SSRF 护栏下载后在内存传入。
type DownloaderControlGateway interface {
	ControlTorrents(ctx context.Context, req pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error)
	SetTorrentTags(ctx context.Context, req pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error)
	AddTorrent(ctx context.Context, req pluginsdk.AddTorrentRequest, decodedTorrent []byte) (*pluginsdk.AddTorrentResponse, error)
	TransferTorrent(ctx context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error)
}

// DownloaderTagInventoryGateway 为 DownloaderGateway 的可选扩展子接口，
// 提供下载器全局标签清册查询与标签定义删除能力（仅 qBittorrent 支持，不支持的下载器返回 ErrDownloaderUnsupported）。
type DownloaderTagInventoryGateway interface {
	ListDownloaderTags(ctx context.Context, downloader string, limit int) (*pluginsdk.ListDownloaderTagsResponse, error)
	DeleteDownloaderTags(ctx context.Context, req pluginsdk.DeleteDownloaderTagsRequest) (*pluginsdk.DeleteDownloaderTagsResponse, error)
}

// DownloaderSyncChangesGateway 为 DownloaderGateway 的可选扩展子接口，
// 提供下载器删种与增量变更的受控脱敏游标拉取能力（仅 qBittorrent 支持，不支持的下载器返回 ErrDownloaderUnsupported）。
type DownloaderSyncChangesGateway interface {
	SyncDownloaderChanges(ctx context.Context, req pluginsdk.SyncDownloaderChangesRequest) (*pluginsdk.SyncDownloaderChangesResponse, error)
}

// DownloaderFilesGateway 为 DownloaderGateway 的可选扩展子接口，
// 提供下载器种子文件清单读取（仅 qBittorrent 支持，用于容量预演的文件路径独占核对）。
type DownloaderFilesGateway interface {
	ListDownloaderFiles(ctx context.Context, req pluginsdk.DownloaderFilesRequest) (*pluginsdk.DownloaderFilesResponse, error)
}

// DownloaderAwareSavePathValidator 为 DownloaderControlGateway 的可选标记接口：
// 表示该实现内部自行承担下载器感知 save_path 完整校验（硬底线 + 默认 PathGuard + 白名单豁免），
// Host Bridge 入口仅做基础词法与硬底线校验后交由实现结合下载器配置与快照裁决；
// 未实现该接口时 Host Bridge 回退执行原有宿主全量 PathGuard 校验。
type DownloaderAwareSavePathValidator interface {
	ValidatesDownloaderSavePath() bool
}

// DownloaderHostPathBinder 为 DownloaderGateway 的可选绑定接口：
// 供 pluginhost.Manager 在初始化时将宿主 ConfigDir 与 PluginsDir 注入下载器网关，确保硬底线保护一致。
type DownloaderHostPathBinder interface {
	BindHostPaths(configDir, pluginsDir string)
}

// DownloaderLocalRootProvider 为 DownloaderGateway 的可选扩展接口：
// 返回宿主全部已启用下载器配置的宿主机本地下载根目录（save_path / bt_save_path / download_root / path_mapping 本地前缀），
// 供 /host/v1/storage/move 构建受控本地目录白名单边界。
type DownloaderLocalRootProvider interface {
	ListDownloaderLocalRoots(ctx context.Context) ([]string, error)
}

// TransferSafetyProvider 为 SeedCleaner 提供单次 SQL 整理安全锁记录（可由 domain.TransferSafetyChecker 适配）。
type TransferSafetyProvider interface {
	ListSafeTransferredItems(ctx context.Context) ([]pluginsdk.TransferSafetyItem, error)
}

// EmbyUserGateway 为 EmbyUserManager 提供多实例 Emby 用户与媒体库 CRUD 能力。
type EmbyUserGateway interface {
	ListEmbyServers(ctx context.Context) ([]pluginsdk.EmbyServerInfo, error)
	GetEmbyUser(ctx context.Context, server, userID string) (string, *pluginsdk.EmbyUserSummary, []pluginsdk.EmbyFolder, error)
	CreateEmbyUser(ctx context.Context, req pluginsdk.CreateEmbyUserRequest) (*pluginsdk.CreateEmbyUserResponse, error)
	UpdateEmbyUser(ctx context.Context, req pluginsdk.UpdateEmbyUserRequest) error
	DeleteEmbyUser(ctx context.Context, server, userID string) error
}

// MediaServerLibraryGateway 为插件提供受控的 Emby/Jellyfin 媒体服务器列表、媒体库目录、
// 媒体库条目列表与条目图片原始字节只读能力（能力标识 mediaserver.library_media.v1）。
type MediaServerLibraryGateway interface {
	ListMediaServers(ctx context.Context) ([]pluginsdk.MediaServerSummary, error)
	ListMediaServerLibraries(ctx context.Context, server string) ([]pluginsdk.MediaServerLibrary, error)
	ListMediaServerLibraryItems(ctx context.Context, server, libraryID string, query pluginsdk.MediaServerLibraryItemsQuery) (*pluginsdk.MediaServerLibraryItemsResponse, error)
	FetchMediaServerItemImage(ctx context.Context, server, itemID string, query pluginsdk.MediaServerItemImageQuery) (data []byte, contentType string, err error)
}

// MediaServerLibraryArtworkWriter 为 MediaServerLibraryGateway 的可选扩展写子接口，
// 提供受控的 Emby/Jellyfin 媒体库主封面上传能力（能力标识 mediaserver.library_artwork.write.v1，复用 mediaserver:write）。
type MediaServerLibraryArtworkWriter interface {
	SetMediaServerLibraryPrimaryImage(ctx context.Context, server, libraryID string, data []byte, contentType string) error
}

// LocalUserGateway 为 EmbyUserManager 提供本地非超管用户状态、改名全表级联迁移与删除能力。
type LocalUserGateway interface {
	ListMPUsers(ctx context.Context) ([]pluginsdk.MPUserSummary, error)
	SetMPUserStatus(ctx context.Context, username string, isActive bool) error
	RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error
	DeleteMPUser(ctx context.Context, username string) error
}

// SubscribeGateway 为插件提供订阅查询、提交、手动入库历史与删除订阅能力。
type SubscribeGateway interface {
	ListSubscribes(ctx context.Context, username string) ([]pluginsdk.SubscribeItem, error)
	UserHasSubscribe(ctx context.Context, req pluginsdk.SubscribeExistsRequest) (bool, error)
	AddSubscribe(ctx context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error)
	AddSubscribeHistory(ctx context.Context, req pluginsdk.AddSubscribeRequest) error
	DeleteUserSubscribes(ctx context.Context, username string) (*pluginsdk.DeleteUserSubscribesResponse, error)
}

// SubscribeAllLister 为 SubscribeGateway 的可选扩展子接口，支持查询包含暂停(S)/待定(P)在内的全部未归档订阅。
type SubscribeAllLister interface {
	ListAllSubscribes(ctx context.Context, username string) ([]pluginsdk.SubscribeItem, error)
}

// SubscribeControlGateway 为 SubscribeGateway 的可选扩展子接口，提供按 ID 暂停/恢复与按 ID 批量取消订阅。
type SubscribeControlGateway interface {
	SetSubscribeState(ctx context.Context, req pluginsdk.SetSubscribeStateRequest) (*pluginsdk.SetSubscribeStateResponse, error)
	RemoveSubscribes(ctx context.Context, ids []int64) (*pluginsdk.RemoveSubscribesResponse, error)
}

// SubscribeMutationGateway 为 SubscribeGateway 的可选扩展子接口，
// 提供由宿主全权维护内部优先级编码（EncodePriority）与状态机一致性的高层受控订阅进度与洗版变更能力。
// 严禁开放裸写 username 或任意运行态覆盖。
type SubscribeMutationGateway interface {
	RefreshSubscribeProgress(ctx context.Context, pluginID string, req pluginsdk.RefreshSubscribeProgressRequest) (*pluginsdk.SubscribeMutationResponse, error)
	BackfillSubscribeEpisodes(ctx context.Context, pluginID string, req pluginsdk.BackfillSubscribeEpisodesRequest) (*pluginsdk.SubscribeMutationResponse, error)
	MutateSubscribeBestVersion(ctx context.Context, pluginID string, req pluginsdk.MutateSubscribeBestVersionRequest) (*pluginsdk.SubscribeMutationResponse, error)
}

// SubscribeEpisodeRollbackGateway 为 SubscribeGateway 的可选扩展子接口，
// 提供由宿主持锁执行的受控已完成集数回退能力（同步清理受影响集洗版态并重算缺集进度）。
type SubscribeEpisodeRollbackGateway interface {
	RollbackSubscribeEpisodes(ctx context.Context, pluginID string, req pluginsdk.RollbackSubscribeEpisodesRequest) (*pluginsdk.RollbackSubscribeEpisodesResponse, error)
}

// MediaLibraryExistsGateway 提供媒体库存在性检查能力（复用宿主 LibraryChecker 与 mediaserveritem 索引）。
type MediaLibraryExistsGateway interface {
	CheckMediaLibraryExists(ctx context.Context, req pluginsdk.MediaLibraryExistsRequest) (*pluginsdk.MediaLibraryExistsResponse, error)
}

// ErrLibraryPolicyDenied 表示插件媒体库或封面解析请求触发宿主安全策略拦截（如 SSRF/非法外链/越权路径）。
var ErrLibraryPolicyDenied = errors.New("媒体库安全策略拒绝访问")

// ErrMetadataInvalidParam 表示元数据查询参数非法（如无效 IMDB ID，Host Bridge 映射为 HTTP 400）。
var ErrMetadataInvalidParam = errors.New("元数据查询参数无效")

// ErrMetadataNotFound 表示请求的 TMDB 剧集或指定季不存在（Host Bridge 映射为 HTTP 404）。
var ErrMetadataNotFound = errors.New("未找到对应元数据条目")

// ErrMetadataUnavailable 表示宿主未配置或暂不可用的元数据提供者（Host Bridge 映射为 HTTP 503）。
var ErrMetadataUnavailable = errors.New("元数据提供者未配置或暂不可用")

// ErrMediaConvertRecursion 表示动态媒体来源转换检测到重入、环路或超过递归深度上限（Host Bridge 映射为 HTTP 429）。
var ErrMediaConvertRecursion = errors.New("检测到动态媒体来源转换递归或重入，已拦截")

// ErrDownloadContextNotFound 表示指定 download_hash 在下载历史中无匹配记录（Host Bridge 映射为 HTTP 404）。
var ErrDownloadContextNotFound = errors.New("未找到对应下载上下文记录")

// ErrDownloadContextUnavailable 表示宿主下载上下文查询网关未配置（Host Bridge 映射为 HTTP 503）。
var ErrDownloadContextUnavailable = errors.New("下载上下文查询网关未配置")

// ErrDownloaderBadRequest 表示下载器控制请求参数非法（Host Bridge 映射为 HTTP 400）。
var ErrDownloaderBadRequest = errors.New("下载器请求参数无效")

// ErrDownloaderPolicyDenied 表示下载器控制请求触发宿主安全策略拦截（Host Bridge 映射为 HTTP 403 policy）。
var ErrDownloaderPolicyDenied = errors.New("下载器安全策略拒绝访问")

// ErrDownloaderNotFound 表示目标下载器实例或指定种子不存在（Host Bridge 映射为 HTTP 404）。
var ErrDownloaderNotFound = errors.New("未找到对应下载器或种子任务")

// ErrDownloaderUnsupported 表示目标下载器驱动不支持所请求的操作（如远端导出 .torrent，Host Bridge 映射为 HTTP 501）。
var ErrDownloaderUnsupported = errors.New("当前下载器不支持该操作")

// ErrDownloaderUnavailable 表示宿主下载器网关未配置或不可用（Host Bridge 映射为 HTTP 503）。
var ErrDownloaderUnavailable = errors.New("下载器网关未配置或不可用")

// ErrSuperuserProtected 表示插件尝试修改、改名或删除超级管理员账号被宿主拦截（Host Bridge 映射为 HTTP 403）。
var ErrSuperuserProtected = errors.New("不允许修改超级管理员账号")

// ErrSubscribeBadRequest 表示插件受控订阅变更请求参数非法或状态不满足前置条件（Host Bridge 映射为 HTTP 400）。
var ErrSubscribeBadRequest = errors.New("订阅变更参数无效")

// ErrSubscribeNotFound 表示目标订阅不存在或已归档（Host Bridge 映射为 HTTP 404）。
var ErrSubscribeNotFound = errors.New("订阅不存在")

// ErrSubscribeUnavailable 表示宿主订阅变更网关未配置或不可用（Host Bridge 映射为 HTTP 503）。
var ErrSubscribeUnavailable = errors.New("宿主订阅变更网关未配置或不可用")

// ErrLibraryQueryFailed 表示媒体库实时/快照查询发生故障，与「未找到/缺集」严格区分（Host Bridge 映射为 HTTP 502）。
var ErrLibraryQueryFailed = errors.New("媒体库查询失败")

// ErrSubscribeProtectedFields 表示订阅更新请求尝试修改受保护运行态或归属字段（Host Bridge 映射为 HTTP 422）。
var ErrSubscribeProtectedFields = errors.New("不允许修改受保护的订阅运行态或归属字段")

// SubscribeProtectedFieldsError 携带触发 422 拦截的受保护字段名列表。
type SubscribeProtectedFieldsError struct {
	Fields []string
}

func (e *SubscribeProtectedFieldsError) Error() string {
	return fmt.Sprintf("%s: %s", ErrSubscribeProtectedFields.Error(), strings.Join(e.Fields, ", "))
}

func (e *SubscribeProtectedFieldsError) Unwrap() error {
	return ErrSubscribeProtectedFields
}

// ErrStoragePolicyDenied 表示受控存储删除触发路径越界、符号链接逃逸或系统敏感目录保护拦截（Host Bridge 映射为 HTTP 403 policy）。
var ErrStoragePolicyDenied = errors.New("存储安全策略拒绝访问")

// ErrStorageNotFound 表示目标存储文件或目录不存在（Host Bridge 映射为 HTTP 404）。
var ErrStorageNotFound = errors.New("目标存储文件或目录不存在")

// 社区插件目录选择器（Bridge v2 pickDirectory）哨兵错误（均保持脱敏，不泄露凭据或宿主内部路径）。
var (
	ErrDirectoryPickerBadRequest       = errors.New("目录选择器请求参数无效")
	ErrDirectoryPickerPluginNotFound   = errors.New("目标插件不存在")
	ErrDirectoryPickerPermissionDenied = errors.New("插件未获授权 storage:read 权限")
	ErrDirectoryPickerPolicyDenied     = errors.New("目录选择器安全策略拒绝访问")
	ErrDirectoryPickerNotFound         = errors.New("目标目录不存在")
	ErrDirectoryPickerUnavailable      = errors.New("目标存储网关未配置或不可用")
)

// ErrTransferNotFound 表示目标整理历史记录不存在（Host Bridge 映射为 HTTP 404）。
var ErrTransferNotFound = errors.New("整理历史记录不存在")

// ErrMediaScrapeBadRequest 表示受控本地刮削请求参数无效（Host Bridge 映射为 HTTP 400）。
var ErrMediaScrapeBadRequest = errors.New("本地刮削请求参数无效")

// ErrMediaScrapeUnavailable 表示宿主本地刮削网关未配置或暂不可用（Host Bridge 映射为 HTTP 503）。
var ErrMediaScrapeUnavailable = errors.New("本地刮削网关未配置或暂不可用")

// 媒体服务器媒体库素材与主封面桥接哨兵错误（均保持严格脱敏，绝不携带上游地址/凭据）。
var (
	ErrMediaServerBadRequest           = errors.New("媒体服务器请求参数无效")
	ErrMediaServerNotFound             = errors.New("目标媒体服务器、媒体库或条目不存在")
	ErrMediaServerDisabled             = errors.New("目标媒体服务器未启用")
	ErrMediaServerUnsupported          = errors.New("不支持的媒体服务器类型，仅支持 Emby 与 Jellyfin")
	ErrMediaServerImageTooLarge        = errors.New("媒体服务器图片体积超过安全上限")
	ErrMediaServerPrimaryImageTooLarge = errors.New("封面图片超过大小上限（本地或媒体服务器拒绝）")
	ErrMediaServerUpstream             = errors.New("媒体服务器上游请求失败")
	ErrMediaServerUnavailable          = errors.New("媒体服务器媒体库桥接网关未配置")
)

// MediaServerUpstreamStatusError 表示上游媒体服务器返回非 2xx HTTP 状态码（仅携带安全状态码，严禁暴露地址/凭据/响应正文）。
type MediaServerUpstreamStatusError struct {
	StatusCode int
}

func (e *MediaServerUpstreamStatusError) Error() string {
	if e == nil || e.StatusCode < 100 || e.StatusCode > 599 {
		return ErrMediaServerUpstream.Error()
	}
	return fmt.Sprintf("%s（媒体服务器返回 HTTP %d）", ErrMediaServerUpstream.Error(), e.StatusCode)
}

func (e *MediaServerUpstreamStatusError) Unwrap() error {
	return ErrMediaServerUpstream
}

// SubscribeMissingResolver 为 SubscribeGateway 的可选扩展子接口，提供主程序同源缺集口径只读计算。
type SubscribeMissingResolver interface {
	ResolveSubscribeMissing(ctx context.Context, req pluginsdk.ResolveSubscribeMissingRequest) (*pluginsdk.ResolveSubscribeMissingResponse, error)
}

// SubscribeCRUDGateway 为 SubscribeGateway 的可选扩展子接口，提供单订阅查询、受控创建/更新、强制搜索、决策摘要与默认 TV 配置只读能力。
type SubscribeCRUDGateway interface {
	GetSubscribe(ctx context.Context, id int64) (*pluginsdk.SubscribeItem, error)
	CreateSubscribe(ctx context.Context, pluginID string, req pluginsdk.CreateSubscribeRequest) (*pluginsdk.CreateSubscribeResponse, error)
	UpdateSubscribe(ctx context.Context, pluginID string, id int64, req pluginsdk.UpdateSubscribeRequest) (*pluginsdk.UpdateSubscribeResponse, error)
	ForceSearchSubscribe(ctx context.Context, pluginID string, id int64) (*pluginsdk.ForceSearchSubscribeResponse, error)
	GetSubscribeDecisions(ctx context.Context, id int64) (*pluginsdk.SubscribeDecisionsResponse, error)
	GetDefaultTVSubscribeConfig(ctx context.Context) (*pluginsdk.DefaultTVSubscribeConfigResponse, error)
}

// SubscribeHistoryPageReader 为 SubscribeGateway 的可选扩展子接口，支持按媒体类型与分页查询订阅完成历史。
type SubscribeHistoryPageReader interface {
	ListSubscribeHistoryPage(ctx context.Context, req pluginsdk.ListSubscribeHistoryRequest) (*pluginsdk.SubscribeHistoryPage, error)
}

// SubscribeCandidateEvidenceGateway 为 SubscribeGateway 的可选扩展子接口，提供订阅相关站点候选证据脱敏只读查询。
type SubscribeCandidateEvidenceGateway interface {
	ListSubscribeCandidateEvidence(ctx context.Context, subscribeID int64) (*pluginsdk.SubscribeCandidateEvidenceResponse, error)
}

// DownloadHistoryGateway 提供严格脱敏的下载历史分页过滤只读能力（不含站点凭据或 passkey URL）。
type DownloadHistoryGateway interface {
	ListDownloadHistory(ctx context.Context, req pluginsdk.ListDownloadHistoryRequest) (*pluginsdk.DownloadHistoryPage, error)
}

// TransferHistoryFilterGateway 为 TransferHistoryGateway 的可选扩展子接口，支持按 subscribe_id/download_hash/status 等过滤分页查询。
type TransferHistoryFilterGateway interface {
	ListTransferHistoryFiltered(ctx context.Context, req pluginsdk.ListTransferHistoryRequest) (*pluginsdk.TransferHistoryPage, error)
}

// TransferHistoryDeleter 为 TransferHistoryGateway 的可选扩展子接口，提供受控整理记录与源/目标文件联动删除能力。
type TransferHistoryDeleter interface {
	DeleteTransferHistory(ctx context.Context, pluginID string, req pluginsdk.DeleteTransferHistoryRequest) (*pluginsdk.DeleteTransferHistoryResponse, error)
}

// TransferHistoryDeleteGuard 为 TransferHistoryDeleter 的可选标记接口：
// 表示插件桥 DeleteTransferHistory 已落实安全删除守卫契约：
//   - delete_src=true 仅删除源文件本身，绝不隐式联动删除下载器种子；
//   - 支持显式 delete_strm 字段独立控制关联 STRM 删除（delete_strm=false 时不隐式删 .strm，仅解绑 strm_record.transfer_id）。
// 未实现该接口时 Host Bridge 不宣告 transfer.history_delete_guard.v1，并在遇到 delete_src=true 或 delete_strm=true 时返回 501 fail-closed。
type TransferHistoryDeleteGuard interface {
	GuardsTransferHistoryDelete() bool
}

// StorageDeleteGateway 为 StorageGateway 的可选扩展子接口，提供经宿主路径守卫校验后的文件/目录受控删除能力。
type StorageDeleteGateway interface {
	DeleteFile(ctx context.Context, storage, cleanPath string) (*pluginsdk.StorageDeleteResponse, error)
	DeleteDirectory(ctx context.Context, storage, cleanPath string, recursive bool) (*pluginsdk.StorageDeleteResponse, error)
}

// LastSearchGateway 提供严格脱敏的最近搜索结果摘要只读能力（严禁包含 passkey/cookie/私有下载链）。
type LastSearchGateway interface {
	GetLastSearchResults(ctx context.Context) (*pluginsdk.LastSearchResultsResponse, error)
}

// LibraryRequestContext 携带单次媒体库只读能力桥调用的实时插件身份与实时授权目录边界。
type LibraryRequestContext struct {
	PluginID    string
	AllowedDirs []pluginsdk.DirectoryMapping
}

// LibraryGateway 提供轻量只读媒体库聚合分页、授权文件目标查询与沙箱安全封面 URL 解析能力。
type LibraryGateway interface {
	ListLibraryMedia(ctx context.Context, rctx LibraryRequestContext, query pluginsdk.LibraryMediaQuery) (*pluginsdk.LibraryMediaPage, error)
	ListLibraryTargets(ctx context.Context, rctx LibraryRequestContext, query pluginsdk.LibraryTargetQuery) (*pluginsdk.LibraryTargetPage, error)
	ResolveLibraryArtwork(ctx context.Context, rctx LibraryRequestContext, req pluginsdk.ResolveLibraryArtworkRequest) (*pluginsdk.ResolveLibraryArtworkResponse, error)
}

// MetadataOptionsGateway 提供宿主只读下拉选项（过滤规则组、下载器、存储、代理开关，零凭据）。
type MetadataOptionsGateway interface {
	GetMetadataOptions(ctx context.Context) (*pluginsdk.MetadataOptionsResponse, error)
}

// MediaSearchGateway 复用宿主聚合元数据通道（TMDB/IMDB/Douban/TVDB/Bangumi/AniList）进行外部 ID 解析或关键词检索。
type MediaSearchGateway interface {
	SearchMedia(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error)
}

// NetFetchGateway 供插件委托宿主代发受控外网 HTTP 请求（可选复用宿主全局代理，凭据不出宿主）。
type NetFetchGateway interface {
	NetFetch(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error)
}

// SubscribeHistoryReader 可选窄接口：供微信消息转发等插件按 id 倒序只读查询已完成订阅历史。
type SubscribeHistoryReader interface {
	ListSubscribeHistory(ctx context.Context, limit int) ([]pluginsdk.SubscribeHistoryItem, error)
}

// NotifyGateway 封装发送与原地编辑通知（含 Telegram 海报 + 三按钮及审批人鉴权）。
type NotifyGateway interface {
	SendMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) (*pluginsdk.NotifySendResponse, error)
	EditMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) error
	CheckTGApprover(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error)
}

// LogSink 接收宿主捕获的插件 stdout/stderr 日志并写入 NeoLog v2 独立板块 plugin:<id>。
type LogSink interface {
	WritePluginLog(scope string, level string, msg string, fields map[string]any)
}

// ---------------- 阶段 B：海拉鲁级能力桥窄接口 ----------------

// DirectoryGateway 提供宿主已配置的下载/媒体库/STRM 目录映射（仅路径与存储类型，无凭据）。
type DirectoryGateway interface {
	ListDirectories(ctx context.Context) ([]pluginsdk.DirectoryMapping, error)
}

// StorageReadRequest 描述宿主代读文件或签发 115 短时 Range 流 URL 的入参。
type StorageReadRequest struct {
	Storage     string // local | u115 | ...
	Path        string
	PickCode    string
	Mode        string // stream | url
	RangeHeader string
}

// StorageReadResult 描述读取结果：
// - 若 Stream != nil，宿主直接流式透传（支持本地 ReadSeekCloser 自动 Range 处理）；
// - 若 ShortURL != nil，宿主返回 5 分钟短时 Range 流 URL（经 Neo-Warp 转发，不含 115 Cookie）。
type StorageReadResult struct {
	Stream      io.ReadCloser // 若同时实现 io.ReadSeeker，host_bridge 自动用 http.ServeContent 支持 Range
	Name        string
	Size        int64
	ModTime     time.Time
	ContentType string
	StatusCode  int    // 可选：透传远端 Range 206 状态码
	ContentRange string // 可选：透传远端 Content-Range
	ShortURL    *pluginsdk.StorageReadURLResponse
}

// StorageWriteFileRequest 描述校验通过后的文件写入请求（宿主已完成扩展名白名单、≤20MB 与媒体库根校验）。
type StorageWriteFileRequest struct {
	Target    string // library_local | strm_dir | cloud
	Storage   string // cloud 写入时可选存储 slug（如 u115）
	Path      string // 已规范化的目标绝对路径
	Size      int64
	Overwrite bool
}

// StorageGateway 为插件提供受控的媒体库目录列举、流式 Range 读取、115 短时流与附属文件写回能力。
type StorageGateway interface {
	ListFiles(ctx context.Context, storage, dirPath string) ([]pluginsdk.StorageEntry, error)
	OpenRead(ctx context.Context, req StorageReadRequest) (*StorageReadResult, error)
	WriteFile(ctx context.Context, req StorageWriteFileRequest, content io.Reader) (*pluginsdk.StorageWriteResponse, error)
}

// MediaRecognizeGateway 封装 NeoLex v2 媒体名称识别与元数据身份识别能力（能力标识 media.recognize.v1、media.recognize.identity.v1）。
// 响应通过 Recognized、MediaSource/MediaID 与 Degraded/ErrorCode 严格区分「元数据识别成功」、「仅本地解析无匹配」与「元数据瞬时查询异常」。
type MediaRecognizeGateway interface {
	Recognize(ctx context.Context, req pluginsdk.MediaRecognizeRequest) (*pluginsdk.MediaRecognizeResponse, error)
}

// LocalMediaScrapeExecRequest 描述通过宿主权限与路径守卫后交付给刮削执行层的受控本地刮削请求。
type LocalMediaScrapeExecRequest struct {
	PluginID     string
	AllowedRoots []string
	Request      pluginsdk.LocalMediaScrapeRequest
}

// MediaScrapeGateway 为插件提供受控本地媒体刮削能力（复用高危权限 storage:write，能力标识 media.scrape.local.v1）。
// 宿主桥在调用本接口前已完成权限交集校验、参数规范化、敏感路径拦截、受控根目录白名单与符号链接逃逸校验。
type MediaScrapeGateway interface {
	ScrapeLocalMedia(ctx context.Context, req LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error)
}

// MetadataGateway 复用宿主 TMDB 缓存与代理（API Key 永不出宿主）。
type MetadataGateway interface {
	GetTMDB(ctx context.Context, mediaType string, tmdbID int, language string) (*pluginsdk.TMDBMetadataResponse, error)
}

// DoubanMetadataGateway 可选元数据扩展接口：复用宿主 DoubanClient 查询豆瓣条目详情与限流状态。
type DoubanMetadataGateway interface {
	GetDouban(ctx context.Context, doubanID string, mediaType string) (*pluginsdk.DoubanMetadataResponse, error)
}

// TMDBMatchGateway 可选元数据扩展接口：按标题/年份/类型/季数匹配最佳 TMDB 条目详情。
type TMDBMatchGateway interface {
	MatchTMDB(ctx context.Context, req pluginsdk.TMDBMatchRequest) (*pluginsdk.TMDBMetadataResponse, error)
}

// TMDBEpisodesGateway 可选元数据扩展接口：复用宿主 TMDB 缓存与代理按剧集（可选指定季）查询逐集公开元数据。
type TMDBEpisodesGateway interface {
	GetTMDBTVEpisodes(ctx context.Context, tmdbID int, season *int, language string) (*pluginsdk.TMDBTVEpisodesResponse, error)
}

// TMDBEpisodeGroupGateway 可选元数据扩展接口：在 TMDBEpisodesGateway 基础上支持按可选 episode_group 查询剧集分组重排后的季集公开元数据。
type TMDBEpisodeGroupGateway interface {
	GetTMDBTVEpisodesWithGroup(ctx context.Context, tmdbID int, season *int, language, episodeGroup string) (*pluginsdk.TMDBTVEpisodesResponse, error)
}

// DownloadContextGateway 为插件提供按 download_hash 查询严格脱敏只读下载上下文的能力。
type DownloadContextGateway interface {
	GetDownloadContext(ctx context.Context, hash string) (*pluginsdk.DownloadContextResponse, error)
}

// RSSFetchGateway 可选元数据扩展接口：通过宿主 HTTP 客户端（可选复用系统 PROXY_HOST）抓取 RSS XML。
type RSSFetchGateway interface {
	FetchRSS(ctx context.Context, req pluginsdk.RSSFetchRequest) (*pluginsdk.RSSFetchResponse, error)
}

// MediaPresenceGateway 封装媒体库存在性查询（组合实时 Emby/Jellyfin + 本地快照 + 近期整理缓冲）。
type MediaPresenceGateway interface {
	CheckMediaExists(ctx context.Context, req pluginsdk.MediaExistsRequest) (*pluginsdk.MediaExistsResponse, error)
}

// TransferHistoryGateway 为插件提供按 id 递增游标分页的整理历史查询（用于事件丢失补偿）。
type TransferHistoryGateway interface {
	ListTransferHistorySince(ctx context.Context, sinceID int64, limit int) ([]pluginsdk.TransferHistoryEntry, bool, error)
}

// SiteGateway 提供脱敏后的站点摘要列表（结构层面不含 Cookie/UA/Token/代理凭据）。
type SiteGateway interface {
	ListSites(ctx context.Context) ([]pluginsdk.SiteSummary, error)
}

// SiteBrowseProvider 为 SiteGateway 的可选扩展接口，按站点 Schema 浏览候选种子（keyword 为空=浏览最新）。
// 宿主内部复用 indexer Spider，返回强类型脱敏候选项（不含 Cookie/APIKey/passkey/带凭据链接）。
type SiteBrowseProvider interface {
	BrowseSite(ctx context.Context, req pluginsdk.SiteBrowseRequest) (*pluginsdk.SiteBrowseResponse, error)
}

// SiteBrowseDownloadTicketResolver 为 SiteBrowseProvider 的可选配套接口：
// 将 BrowseSite 签发的短时票据解析为真实下载地址（可能带一次性签名/passkey），解析结果只在宿主内使用。
type SiteBrowseDownloadTicketResolver interface {
	ResolveSiteBrowseDownloadTicket(ticket string, siteID int64) (downloadURL string, ok bool)
}

// SiteUserDataProvider 为 SiteGateway 的可选扩展接口，向宿主能力桥提供当前受管站点脱敏后的最新每站点用户统计。
type SiteUserDataProvider interface {
	ListSiteUserData(ctx context.Context) ([]pluginsdk.SiteUserDataItem, error)
}

// SiteUserDataRefreshValidationError 表示 POST /host/v1/sites/user-data/refresh 入参业务校验失败（应返回 HTTP 400）。
type SiteUserDataRefreshValidationError struct {
	Message string
}

func (e *SiteUserDataRefreshValidationError) Error() string {
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "无效的站点刷新请求参数"
	}
	return e.Message
}

// SiteUserDataRefresher 为 SiteGateway 的可选扩展接口，供宿主能力桥受控触发指定或全部已启用非公开站点的用户统计刷新。
type SiteUserDataRefresher interface {
	RefreshSiteUserData(ctx context.Context, siteIDs []int64) (*pluginsdk.SiteUserDataRefreshResponse, error)
}

// SiteFetchProfile 描述宿主内部用于站点代发的站点配置与凭据（严禁序列化或暴露给插件）。
type SiteFetchProfile struct {
	ID            int64
	Name          string
	Domain        string
	URL           string
	APIURL        string // 站点可信 API 基址（仅 target=api 时生效）
	RSS           string // 宿主站点已配置的 RSS URL（仅宿主内存提取 rsskey/passkey，严禁暴露给插件）
	Passkey       string // 宿主站点可选显式 Passkey（仅宿主内存使用，严禁暴露给插件）
	Schema        string // 站点协议架构标识（如 SunnyPT / MTorrent / NexusPhp）
	UA            string
	Cookie        string
	APIKey        string
	Token         string
	Proxy         bool
	ProxyURL      string
	Timeout       int
	LimitInterval int // 站点访问频率流控周期（秒）
	LimitCount    int // 站点访问频率单位周期最大请求次数
	LimitSeconds  int // 站点单次请求最小间隔（秒）
	Enabled       bool
}

// SiteProfileProvider 为 SiteGateway 的可选扩展接口，供宿主内部代发引擎按 site_id 读取站点配置与凭据。
type SiteProfileProvider interface {
	GetSiteFetchProfile(ctx context.Context, siteID int64) (*SiteFetchProfile, error)
}

// SiteRateLimiter 为 SiteGateway 的可选扩展接口，由 L4 桥接到宿主共享 SiteHealthSentinel，
// 使插件站点代发（SiteFetch / FetchSiteTorrent）与宿主自有链路共享站点访问频率流控与 HTTP 429 冷却窗口。
type SiteRateLimiter interface {
	WaitSiteRateLimit(ctx context.Context, domain string, limitInterval, limitCount, limitSeconds int, maxWait time.Duration) (limited bool, reason string, retryAfter time.Duration)
	RecordSiteRateLimit(ctx context.Context, domain string, retryAfter time.Duration, reason string) time.Duration
}

// MediaServerRefreshGateway 封装 Emby / Jellyfin / Plex 刷新能力（API Key 永不出宿主）。
type MediaServerRefreshGateway interface {
	Refresh(ctx context.Context, req pluginsdk.MediaServerRefreshRequest) (*pluginsdk.MediaServerRefreshResponse, error)
}

// MPAnnualBridgeScope 传递当前插件对 MoviePilot 年度统计各数据分块的实时授权状态。
type MPAnnualBridgeScope struct {
	AllowTransfer    bool
	AllowSubscribe   bool
	AllowSite        bool
	AllowMediaServer bool
}

// AnnualStatsGateway 为 AnnualReport 等插件提供 MoviePilot / Emby / Plex 三源只读年度统计聚合能力（凭据与原始库连接永不出宿主）。
type AnnualStatsGateway interface {
	ListAnnualMediaServers(ctx context.Context) ([]pluginsdk.AnnualMediaServerOverview, error)
	GetMPAnnualStats(ctx context.Context, query pluginsdk.MPAnnualStatsQuery, scope MPAnnualBridgeScope) (*pluginsdk.MPAnnualStatsResponse, error)
	GetEmbyAnnualStats(ctx context.Context, query pluginsdk.EmbyAnnualStatsQuery) (*pluginsdk.EmbyAnnualStatsResponse, error)
	GetPlexAnnualStats(ctx context.Context, query pluginsdk.PlexAnnualStatsQuery) (*pluginsdk.PlexAnnualStatsResponse, error)
}

// WorkflowReference 表示引用某个插件节点的工作流摘要（卸载前展示预警）。
type WorkflowReference struct {
	WorkflowID   int64  `json:"workflow_id"`
	WorkflowName string `json:"workflow_name"`
	NodeID       string `json:"node_id,omitempty"`
	ActionType   string `json:"action_type"`
}

// WorkflowRefFinder 供卸载插件前查询哪些工作流引用了该插件的自定义节点。
type WorkflowRefFinder interface {
	FindPluginWorkflowRefs(ctx context.Context, pluginID string) ([]WorkflowReference, error)
}

// ---------------- L0 领域接口适配器 ----------------

// DomainTransferSafetyAdapter 将 L0 domain.TransferSafetyChecker 适配为 pluginhost.TransferSafetyProvider。
type DomainTransferSafetyAdapter struct {
	Checker domain.TransferSafetyChecker
}

// ListSafeTransferredItems 转换 domain.TransferSafetyItem 到 pluginsdk.TransferSafetyItem。
func (a DomainTransferSafetyAdapter) ListSafeTransferredItems(ctx context.Context) ([]pluginsdk.TransferSafetyItem, error) {
	if a.Checker == nil {
		return nil, nil
	}
	items, err := a.Checker.ListSafeTransferredItems(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.TransferSafetyItem, 0, len(items))
	for _, it := range items {
		out = append(out, pluginsdk.TransferSafetyItem{
			TransferID:    it.TransferID,
			DownloadHash:  it.DownloadHash,
			SrcPath:       it.SrcPath,
			DestPath:      it.DestPath,
			DestStorage:   it.DestStorage,
			CloudUploaded: it.CloudUploaded,
			CloudPath:     it.CloudPath,
			StrmPath:      it.StrmPath,
			Status:        it.Status,
		})
	}
	return out, nil
}

// RenderedPluginTemplate 表示由宿主自定义通知模板渲染出的最终通知字段。
type RenderedPluginTemplate struct {
	Title        string
	Text         string
	Image        string
	Link         string
	ParseMode    string
	RichHTML     string
	RichMarkdown string
}

// PluginNoticeTemplateRenderer 供 L4 注入模板渲染器（按 plugin:<id>:<type> 查找用户配置模板并用清洗后变量渲染），
// 保持 L2 pluginhost 与 L2 notify 零同层互导。
type PluginNoticeTemplateRenderer func(ctx context.Context, noticeType string, vars map[string]any) (*RenderedPluginTemplate, bool, error)

// WebMessageInput 描述经插件桥写入 Web 消息中心（message 表）的一条回执消息。
type WebMessageInput struct {
	Channel string
	Source  string
	MType   string
	Title   string
	Text    string
	Image   string
	Link    string
	UserID  string
	Action  int
}

// WebMessageWriter 供 L4 注入 Web 消息中心持久化回调（仅写 message 表，严禁再触发消息或命令事件回环）。
type WebMessageWriter func(ctx context.Context, msg WebMessageInput) error

// DomainNotifyAdapter 将 L0 domain.NotificationSender 适配为 pluginhost.NotifyGateway。
type DomainNotifyAdapter struct {
	Sender           domain.NotificationSender
	ApproverFunc     func(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error)
	TemplateRenderer PluginNoticeTemplateRenderer
	WebMessageWriter WebMessageWriter
}

type notifyCallerPluginIDCtxKey struct{}

func withNotifyCallerPluginID(ctx context.Context, pluginID string) context.Context {
	if strings.TrimSpace(pluginID) == "" {
		return ctx
	}
	return context.WithValue(ctx, notifyCallerPluginIDCtxKey{}, strings.TrimSpace(pluginID))
}

func notifyCallerPluginID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(notifyCallerPluginIDCtxKey{}).(string)
	return strings.TrimSpace(v)
}

type skipNotifyDispatchCtxKey struct{}

func withSkipNotifyDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipNotifyDispatchCtxKey{}, true)
}

func shouldSkipNotifyDispatch(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipNotifyDispatchCtxKey{}).(bool)
	return v
}

type externalNoticeForwarderCtxKey struct{}

func withExternalNoticeForwarder(ctx context.Context) context.Context {
	return context.WithValue(ctx, externalNoticeForwarderCtxKey{}, true)
}

func hasExternalNoticeForwarder(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(externalNoticeForwarderCtxKey{}).(bool)
	return v
}

type authorizedCommandReplyCtxKey struct{}

func withAuthorizedCommandReply(ctx context.Context) context.Context {
	return context.WithValue(ctx, authorizedCommandReplyCtxKey{}, true)
}

func isAuthorizedCommandReply(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(authorizedCommandReplyCtxKey{}).(bool)
	return v
}

type notificationStatsSender interface {
	SendWithStats(ctx context.Context, msg domain.NotificationMessage) (string, int, error)
}

type notificationDispatchStatsSender interface {
	SendWithDispatchStats(ctx context.Context, msg domain.NotificationMessage) (string, int, bool, error)
}

type notificationOutcomeSender interface {
	SendWithOutcome(ctx context.Context, msg domain.NotificationMessage) (domain.NotificationSendOutcome, error)
}

// enrichNotifyOutcomeFailure 为未走外部转发兜底的失败/零投递结果补充外部转发插件上下文说明，
// 同时严格保留 domain.ErrNotifyChannelNotFound 哨兵包装（errors.Is 兼容）。
func enrichNotifyOutcomeFailure(
	ctx context.Context,
	nmsg domain.NotificationMessage,
	outcome domain.NotificationSendOutcome,
	err error,
) (string, error) {
	if err != nil {
		if errors.Is(err, domain.ErrNotifyChannelNotFound) {
			switch outcome.Reason {
			case domain.NotifyReasonNoChannel:
				if !nmsg.CommandReply {
					if nmsg.SkipDispatchHook {
						e := fmt.Errorf("未配置可用内置通知渠道，且本次调用已跳过 notice.message 外部插件转发（%w）", domain.ErrNotifyChannelNotFound)
						return e.Error(), e
					}
					if !hasExternalNoticeForwarder(ctx) {
						e := fmt.Errorf("未配置可用内置通知渠道，且当前无运行中的 notice.message 外部转发插件（%w）", domain.ErrNotifyChannelNotFound)
						return e.Error(), e
					}
				}
			case domain.NotifyReasonExplicitChannelNotFound:
				if channelSupportsExternalNoticeForwarder(nmsg.Channel) && outcome.NoticeDispatchable && !hasExternalNoticeForwarder(ctx) {
					e := fmt.Errorf("指定通知渠道「%s」未注册或未启用，且当前无运行中的 notice.message 外部转发插件（%w）", strings.TrimSpace(nmsg.Channel), domain.ErrNotifyChannelNotFound)
					return e.Error(), e
				}
			}
		}
		return err.Error(), err
	}
	msg := strings.TrimSpace(outcome.Message)
	if msg == "" {
		msg = "没有匹配的可发送通知渠道（目标渠道未启用或未勾选对应消息分类开关）"
	}
	if outcome.Reason == domain.NotifyReasonChannelFiltered &&
		channelSupportsExternalNoticeForwarder(nmsg.Channel) &&
		outcome.NoticeDispatchable &&
		!hasExternalNoticeForwarder(ctx) {
		msg += "，且当前无运行中的 notice.message 外部转发插件"
	}
	return msg, nil
}

// channelSupportsExternalNoticeForwarder 判定在内置渠道未注册时，当前目标渠道是否可交由
// notice.message 外部转发插件承接（与 internal/notify shouldDispatchNotice 语义对齐）。
func channelSupportsExternalNoticeForwarder(channel string) bool {
	ch := strings.ToLower(strings.TrimSpace(channel))
	return ch == "" || ch == "wechat" || ch == "wecom"
}

func canFallbackToExternalNoticeForwarder(ctx context.Context, nmsg domain.NotificationMessage, noticeDispatchable bool, err error) bool {
	if !hasExternalNoticeForwarder(ctx) || nmsg.SkipDispatchHook || nmsg.CommandReply || !noticeDispatchable {
		return false
	}
	return errors.Is(err, domain.ErrNotifyChannelNotFound)
}

const maxPluginNotifyCallbackDataBytes = 64

func sanitizePluginNotifyButtons(rows [][]pluginsdk.NotifyButton) ([][]domain.ActionButton, int) {
	if len(rows) == 0 {
		return nil, 0
	}
	buttons := make([][]domain.ActionButton, 0, len(rows))
	droppedCallbacks := 0
	for _, row := range rows {
		drow := make([]domain.ActionButton, 0, len(row))
		for _, b := range row {
			cb := strings.TrimSpace(b.CallbackData)
			if len(cb) > maxPluginNotifyCallbackDataBytes {
				droppedCallbacks++
				if strings.TrimSpace(b.URL) == "" {
					continue
				}
				cb = ""
			}
			drow = append(drow, domain.ActionButton{
				Text:         b.Text,
				CallbackData: cb,
				URL:          b.URL,
			})
		}
		if len(drow) > 0 {
			buttons = append(buttons, drow)
		}
	}
	if len(buttons) == 0 {
		return nil, droppedCallbacks
	}
	return buttons, droppedCallbacks
}

// SendMessage 转换并发信。
func (a DomainNotifyAdapter) SendMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) (*pluginsdk.NotifySendResponse, error) {
	isWebChannel := strings.EqualFold(strings.TrimSpace(req.Channel), "web")
	if !isWebChannel && a.Sender == nil {
		return &pluginsdk.NotifySendResponse{Success: false, Message: "通知网关未配置"}, nil
	}
	buttons, droppedCallbacks := sanitizePluginNotifyButtons(req.Buttons)
	targetChat := strings.TrimSpace(req.ChatID)
	targetUser := strings.TrimSpace(req.UserID)
	if targetUser == "" {
		targetUser = targetChat
	}
	// 插件未显式声明分类时默认归入「插件」；若传入自定义非内置 MType，保留原值供显式策略匹配与日志追踪，
	// 同时由 Dispatcher 按 Fail-Closed 自动继承「插件 -> 系统（默认 admin）」全局基线，严防绕过直发公开渠道或外部转发 hook。
	mtype := strings.TrimSpace(req.MType)
	if mtype == "" {
		mtype = "插件"
	}

	callerID := notifyCallerPluginID(ctx)
	normNoticeType, hasNoticeType := NormalizePluginNoticeTypeForCaller(callerID, req.NoticeType)
	commandReply := isAuthorizedCommandReply(ctx) && targetChat != "" && isPluginCommandReplyMType(mtype)

	nmsg := domain.NotificationMessage{
		Channel:          req.Channel,
		MType:            mtype,
		NoticeType:       normNoticeType,
		Title:            req.Title,
		Text:             req.Text,
		Image:            req.Image,
		ImageData:        req.ImageData,
		ImageName:        strings.TrimSpace(req.ImageName),
		ForcePlain:       req.ForcePlain,
		Link:             req.Link,
		UserID:           targetUser,
		ChatID:           targetChat,
		Buttons:          buttons,
		SkipDispatchHook: shouldSkipNotifyDispatch(ctx) || commandReply,
		CommandReply:     commandReply,
	}

	// 若携带结构化 content，先完成安全转换与纯文本兜底（防止自定义模板未命中或无富排版渠道丢失正文）
	var domainContent *domain.NotificationContent
	if req.Content != nil {
		domainContent = ConvertPluginNotificationContent(req.Content)
		if strings.TrimSpace(nmsg.Title) == "" && strings.TrimSpace(domainContent.Title) != "" {
			nmsg.Title = domainContent.Title
		}
		if strings.TrimSpace(nmsg.Text) == "" {
			if plain := req.Content.PlainText(); plain != "" {
				nmsg.Text = plain
			}
		}
		if strings.TrimSpace(nmsg.Link) == "" && len(domainContent.Links) > 0 {
			nmsg.Link = domainContent.Links[0].URL
		}
		if domainContent.ImagePolicy == pluginsdk.NotificationImagePolicyOmit {
			nmsg.Image = ""
			nmsg.ImageData = nil
			nmsg.ImageName = ""
		}
		nmsg.Content = domainContent
	}

	// 若插件声明了合法 notice_type 且宿主为该类型配置了自定义模板，使用白名单清洗后的 template_vars 安全渲染；
	// 未配置自定义模板时无缝回退到上方结构化 content 或纯文本 title/text。
	if hasNoticeType && a.TemplateRenderer != nil {
		cleanVars := SanitizeTemplateVars(req.TemplateVars)
		if _, exists := cleanVars["title"]; !exists && strings.TrimSpace(nmsg.Title) != "" {
			cleanVars["title"] = nmsg.Title
		}
		if _, exists := cleanVars["text"]; !exists && strings.TrimSpace(nmsg.Text) != "" {
			cleanVars["text"] = nmsg.Text
		}
		if callerID != "" {
			cleanVars["plugin_id"] = callerID
		}
		cleanVars["notice_type"] = normNoticeType
		if rendered, matched, rerr := a.TemplateRenderer(ctx, normNoticeType, cleanVars); rerr == nil && matched && rendered != nil {
			if strings.TrimSpace(rendered.Title) != "" {
				nmsg.Title = rendered.Title
			}
			if strings.TrimSpace(rendered.Text) != "" {
				nmsg.Text = rendered.Text
			}
			if strings.TrimSpace(rendered.Image) != "" {
				nmsg.Image = rendered.Image
			}
			if strings.TrimSpace(rendered.Link) != "" {
				nmsg.Link = rendered.Link
			}
			if strings.TrimSpace(rendered.ParseMode) != "" {
				nmsg.ParseMode = rendered.ParseMode
			}
			if strings.TrimSpace(rendered.RichHTML) != "" {
				nmsg.RichHTML = rendered.RichHTML
			}
			if strings.TrimSpace(rendered.RichMarkdown) != "" {
				nmsg.RichMarkdown = rendered.RichMarkdown
			}
			// 命中自定义模板时以用户模板结果为准，避免旧结构化内容覆写用户定制的富文本排版
			nmsg.Content = nil
		}
	}

	if isWebChannel {
		return a.sendWebMessage(ctx, req, nmsg, callerID, targetUser)
	}
	var (
		msgID     string
		delivered int
		err       error
	)
	respChatID := targetUser
	if commandReply && targetChat != "" {
		respChatID = targetChat
	}
	switch sender := a.Sender.(type) {
	case notificationOutcomeSender:
		var outcome domain.NotificationSendOutcome
		outcome, err = sender.SendWithOutcome(ctx, nmsg)
		msgID = outcome.MessageID
		delivered = outcome.Delivered
		if err != nil {
			if canFallbackToExternalNoticeForwarder(ctx, nmsg, outcome.NoticeDispatchable, err) {
				err = nil
				delivered = 0
			} else {
				failMsg, failErr := enrichNotifyOutcomeFailure(ctx, nmsg, outcome, err)
				return &pluginsdk.NotifySendResponse{
					Success: false,
					Source:  req.Source,
					ChatID:  respChatID,
					Message: failMsg,
				}, failErr
			}
		} else if delivered == 0 && !(hasExternalNoticeForwarder(ctx) && outcome.NoticeDispatchable) {
			failMsg, _ := enrichNotifyOutcomeFailure(ctx, nmsg, outcome, nil)
			return &pluginsdk.NotifySendResponse{
				Success: false,
				Source:  req.Source,
				ChatID:  respChatID,
				Message: failMsg,
			}, nil
		}
	case notificationDispatchStatsSender:
		var noticeDispatchable bool
		msgID, delivered, noticeDispatchable, err = sender.SendWithDispatchStats(ctx, nmsg)
		if err != nil {
			if canFallbackToExternalNoticeForwarder(ctx, nmsg, noticeDispatchable, err) {
				err = nil
				delivered = 0
			} else {
				return &pluginsdk.NotifySendResponse{Success: false, Message: err.Error()}, err
			}
		} else if delivered == 0 && !(hasExternalNoticeForwarder(ctx) && noticeDispatchable) {
			return &pluginsdk.NotifySendResponse{
				Success: false,
				Source:  req.Source,
				ChatID:  respChatID,
				Message: "没有匹配的可发送通知渠道（目标渠道未启用或未勾选对应消息分类开关）",
			}, nil
		}
	case notificationStatsSender:
		msgID, delivered, err = sender.SendWithStats(ctx, nmsg)
		if err != nil {
			if canFallbackToExternalNoticeForwarder(ctx, nmsg, channelSupportsExternalNoticeForwarder(req.Channel), err) {
				err = nil
				delivered = 0
			} else {
				return &pluginsdk.NotifySendResponse{Success: false, Message: err.Error()}, err
			}
		} else if delivered == 0 && !(hasExternalNoticeForwarder(ctx) && !nmsg.SkipDispatchHook && !nmsg.CommandReply) {
			return &pluginsdk.NotifySendResponse{
				Success: false,
				Source:  req.Source,
				ChatID:  respChatID,
				Message: "没有匹配的可发送通知渠道（目标渠道未启用或未勾选对应消息分类开关）",
			}, nil
		}
	default:
		msgID, err = a.Sender.Send(ctx, nmsg)
		if err != nil {
			if canFallbackToExternalNoticeForwarder(ctx, nmsg, channelSupportsExternalNoticeForwarder(req.Channel), err) {
				err = nil
				delivered = 0
			} else {
				return &pluginsdk.NotifySendResponse{Success: false, Message: err.Error()}, err
			}
		} else {
			delivered = 1
		}
	}
	resp := &pluginsdk.NotifySendResponse{
		Success:   true,
		Source:    req.Source,
		ChatID:    respChatID,
		MessageID: msgID,
		Delivered: delivered,
	}
	if droppedCallbacks > 0 {
		resp.Message = fmt.Sprintf("已拦截 %d 个超过 %d 字节上限的 callback_data 按钮", droppedCallbacks, maxPluginNotifyCallbackDataBytes)
	}
	return resp, nil
}

// sendWebMessage 将 channel="web" 的插件回执直接持久化至 Web 消息中心（message 表），
// 跳过外部通知 Dispatcher 渠道解析且绝不重新发布命令或消息事件。
func (a DomainNotifyAdapter) sendWebMessage(
	ctx context.Context,
	req pluginsdk.NotifyMessageRequest,
	nmsg domain.NotificationMessage,
	callerID string,
	targetUser string,
) (*pluginsdk.NotifySendResponse, error) {
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = callerID
	}
	if source == "" {
		source = "plugin"
	}
	if a.WebMessageWriter == nil {
		return &pluginsdk.NotifySendResponse{
			Success: false,
			Source:  source,
			ChatID:  targetUser,
			Message: "Web 消息存储未配置",
		}, nil
	}
	title := strings.TrimSpace(nmsg.Title)
	text := strings.TrimSpace(nmsg.Text)
	if title == "" && text == "" {
		return &pluginsdk.NotifySendResponse{
			Success: false,
			Source:  source,
			ChatID:  targetUser,
			Message: "消息标题和内容不能同时为空",
		}, nil
	}
	if err := a.WebMessageWriter(ctx, WebMessageInput{
		Channel: "web",
		Source:  source,
		MType:   nmsg.MType,
		Title:   title,
		Text:    text,
		Image:   strings.TrimSpace(nmsg.Image),
		Link:    strings.TrimSpace(nmsg.Link),
		UserID:  targetUser,
		Action:  1,
	}); err != nil {
		return &pluginsdk.NotifySendResponse{
			Success: false,
			Source:  source,
			ChatID:  targetUser,
			Message: err.Error(),
		}, err
	}
	return &pluginsdk.NotifySendResponse{
		Success:   true,
		Source:    source,
		ChatID:    targetUser,
		Delivered: 1,
	}, nil
}

// EditMessage 原地编辑消息。
func (a DomainNotifyAdapter) EditMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) error {
	if a.Sender == nil {
		return nil
	}
	targetChat := strings.TrimSpace(req.ChatID)
	targetUser := strings.TrimSpace(req.UserID)
	if targetUser == "" {
		targetUser = targetChat
	}
	buttons, _ := sanitizePluginNotifyButtons(req.Buttons)
	return a.Sender.Edit(ctx, domain.NotificationMessage{
		Channel:   req.Channel,
		MType:     strings.TrimSpace(req.MType),
		Title:     req.Title,
		Text:      req.Text,
		Image:     req.Image,
		UserID:    targetUser,
		ChatID:    targetChat,
		MessageID: req.MessageID,
		Buttons:   buttons,
	})
}

// CheckTGApprover 校验 Telegram 审批管理员。
func (a DomainNotifyAdapter) CheckTGApprover(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error) {
	if a.ApproverFunc == nil {
		return false, nil
	}
	return a.ApproverFunc(ctx, req)
}

// Capabilities 聚合宿主注入给插件内核的全部受权能力（均通过 L0/L2 窄接口解耦）。
type Capabilities struct {
	KV                 KVStore
	Config             ConfigStore
	SystemConfig       domain.SystemConfigStore // 存取 PluginGrants:<id>、PluginRegistries、PluginDownloadProxy、PluginMeta:<id>
	Downloader         DownloaderGateway
	DownloadContext    DownloadContextGateway
	DownloadHistory    DownloadHistoryGateway
	TransferSafety     TransferSafetyProvider
	TransferHistory    TransferHistoryGateway
	EmbyUsers          EmbyUserGateway
	MediaServerRefresh MediaServerRefreshGateway
	MediaServerLibrary MediaServerLibraryGateway
	LocalUsers         LocalUserGateway
	Subscribes         SubscribeGateway
	LastSearch         LastSearchGateway
	Notify             NotifyGateway
	Directories        DirectoryGateway
	Storage            StorageGateway
	MediaRecognize     MediaRecognizeGateway
	MediaScrape        MediaScrapeGateway
	MediaPresence      MediaPresenceGateway
	Metadata           MetadataGateway
	MetadataOptions    MetadataOptionsGateway
	MediaSearch        MediaSearchGateway
	LibraryExists      MediaLibraryExistsGateway
	Library            LibraryGateway
	NetFetch           NetFetchGateway
	Sites              SiteGateway
	AnnualStats        AnnualStatsGateway
	WorkflowRefs       WorkflowRefFinder
	Events             domain.EventPublisher
	EventBus           domain.EventBus // 若为空且 Events 实现了 domain.EventBus，则自动复用
	LogSink            LogSink
}

// Config 定义插件宿主运行期参数。
type Config struct {
	PluginsDir            string        // 扫描目录：<CONFIG_DIR>/plugins
	ConfigDir             string        // <CONFIG_DIR>，用于 plugin_data/、plugin_tmp/、plugin_backups/（空则取 PluginsDir 父目录）
	RunDir                string        // Unix Socket 与 pids 存放目录（Socket 路径过长自动回退到 /tmp 短路径）
	CoreVersion           string        // 当前核心版本号（注入 MP_CORE_VERSION，默认 "dev"）
	Superuser             string        // 本地超级管理员用户名（默认 "admin"）
	HookTimeout                time.Duration // 同步拦截 Hook 硬超时上限（默认 800ms）
	SyncHookTimeout            time.Duration // 同步链式业务 Hook 单插件硬超时上限（默认 3s）
	PluginDataResetHookTimeout time.Duration // plugin.data.reset 前置同步 Hook 单插件硬超时上限（默认 5s）
	MediaConvertHookTimeout    time.Duration // media.recognize_convert 单插件硬超时上限（默认 3s，上限 10s）
	HealthInterval        time.Duration // Watchdog 心跳间隔（默认 10s）
	ResourceCheckInterval time.Duration // 进程组 RSS 资源看门狗采样间隔（默认 15s）
	HealthFailThreshold   int           // 连续健康检查失败触发重启次数（默认 3）
	RestartBaseBackoff    time.Duration // 崩溃指数退避初始时长（默认 500ms）
	RestartMaxBackoff     time.Duration // 崩溃退避上限（默认 10s）
	MaxConsecutiveCrashes int           // 连续秒崩触发熔断次数（默认 3）
	CrashResetWindow      time.Duration // 稳定运行超过该时长后重置崩溃计数（默认 30s）
	StartTimeout          time.Duration // 子进程启动就绪等待超时（默认 8s）
	StopTimeout           time.Duration // 子进程优雅退出等待超时（默认 3s）
	EnableInternalCron    bool          // 是否启用内置轻量 5 段 Cron 触发器
	OfficialRegistryURL   string        // 内置官方源 registry.json URL（空则使用默认内置地址）
	OfficialPublicKey         string        // 内置官方源 ed25519 公钥 hex（空则使用内置常量）
	ProxySignSecret           []byte                         // 短时代理 URL 签名 HMAC 密钥（空则每次启动随机生成 32 字节）
	HTTPClient                *http.Client                   // 拉取插件源与下载安装包的 HTTP 客户端（可选，供测试覆盖）
	ProxyURLProvider          func(context.Context) string   // 动态全局网络代理提供函数（如 PROXY_HOST；空则回退环境变量 HTTP_PROXY/HTTPS_PROXY/NO_PROXY）
	GitHubProxyProvider       func(context.Context) string   // 动态系统 GitHub 加速前缀提供函数（如 GITHUB_PROXY；PluginDownloadProxy 留空时自动回退）
	AllowLocalRegistryForTest bool                           // 仅单测使用：允许本地 httptest.NewServer 作为插件源与下载代理
}

func (c *Config) applyDefaults() {
	if c.Superuser == "" {
		c.Superuser = "admin"
	}
	if c.CoreVersion == "" {
		c.CoreVersion = "dev"
	}
	if c.HookTimeout <= 0 {
		c.HookTimeout = DefaultHookTimeout
	}
	if c.SyncHookTimeout <= 0 {
		c.SyncHookTimeout = DefaultSyncHookTimeout
	}
	if c.PluginDataResetHookTimeout <= 0 {
		c.PluginDataResetHookTimeout = DefaultPluginDataResetHookTimeout
	}
	if c.MediaConvertHookTimeout <= 0 {
		c.MediaConvertHookTimeout = DefaultMediaConvertHookTimeout
	} else if c.MediaConvertHookTimeout > MaxMediaConvertHookTimeout {
		c.MediaConvertHookTimeout = MaxMediaConvertHookTimeout
	}
	if c.HealthInterval <= 0 {
		c.HealthInterval = 10 * time.Second
	}
	if c.ResourceCheckInterval <= 0 {
		c.ResourceCheckInterval = 15 * time.Second
	}
	if c.HealthFailThreshold <= 0 {
		c.HealthFailThreshold = 3
	}
	if c.RestartBaseBackoff <= 0 {
		c.RestartBaseBackoff = 500 * time.Millisecond
	}
	if c.RestartMaxBackoff <= 0 {
		c.RestartMaxBackoff = 10 * time.Second
	}
	if c.MaxConsecutiveCrashes <= 0 {
		c.MaxConsecutiveCrashes = 3
	}
	if c.CrashResetWindow <= 0 {
		c.CrashResetWindow = 30 * time.Second
	}
	if c.StartTimeout <= 0 {
		c.StartTimeout = 8 * time.Second
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = 3 * time.Second
	}
	if c.OfficialRegistryURL == "" {
		c.OfficialRegistryURL = DefaultOfficialRegistryURL
	}
	if c.OfficialPublicKey == "" {
		c.OfficialPublicKey = OfficialRegistryPublicKeyHex
	}
}
