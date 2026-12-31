package pluginhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// MaxStorageWriteBytes 限制插件通过 /host/v1/storage/write 写入的单文件大小上限（20 MB）。
	MaxStorageWriteBytes = 20 << 20
	// MaxDownloaderControlHashes 限制单次下载器批量控制或标签更新请求的种子数量上限。
	MaxDownloaderControlHashes = 200
	// MaxDownloaderTagInventory 限制单次 /host/v1/downloaders/tags/list 返回的标签定义条数上限。
	MaxDownloaderTagInventory = 2000
	// MaxDownloaderDeleteTags 限制单次 /host/v1/downloaders/tags/delete 允许删除的标签数量上限。
	MaxDownloaderDeleteTags = 500
	// MaxDownloaderTagLength 限制单个标签定义的最大字符数（Unicode rune 数）。
	MaxDownloaderTagLength = 128
	// DefaultDownloaderSyncChangesLimit 为 /host/v1/downloaders/changes 单次返回 hash 列表的默认条数上限。
	DefaultDownloaderSyncChangesLimit = 500
	// MaxDownloaderSyncChangesLimit 为 /host/v1/downloaders/changes 单次返回 hash 列表的最大条数上限。
	MaxDownloaderSyncChangesLimit = 2000
	// MaxPluginTorrentBytes 限制插件通过 /host/v1/downloaders/add 传入或宿主拉取的单份 .torrent 解码体积上限（10 MB）。
	MaxPluginTorrentBytes = 10 << 20
	// MaxPluginMagnetBytes 限制单条磁力链接的最大字节长度（64 KB）。
	MaxPluginMagnetBytes = 64 << 10
	// MaxCrossPluginCallDepth 限制跨插件 RPC 嵌套调用最大深度。
	MaxCrossPluginCallDepth = 4
	// CrossPluginCallTimeout 限制单次跨插件 RPC 调用超时上限。
	CrossPluginCallTimeout = 30 * time.Second
)

// allowedStorageWriteExts 严格限定 /host/v1/storage/write 允许写入的字幕/封面/NFO 扩展名白名单。
var allowedStorageWriteExts = map[string]struct{}{
	".srt":  {},
	".ass":  {},
	".ssa":  {},
	".vtt":  {},
	".sup":  {},
	".sub":  {},
	".idx":  {},
	".jpg":  {},
	".png":  {},
	".webp": {},
	".nfo":  {},
}

// memoryKVConfigStore 在未注入 DB 存储时提供线程安全的内存回退（便于单测与无状态演练）。
type memoryKVConfigStore struct {
	mu      sync.RWMutex
	kv      map[string]map[string]any
	configs map[string]map[string]any
	sysCfg  map[string]any
}

func newMemoryKVConfigStore() *memoryKVConfigStore {
	return &memoryKVConfigStore{
		kv:      make(map[string]map[string]any),
		configs: make(map[string]map[string]any),
		sysCfg:  make(map[string]any),
	}
}

func (m *memoryKVConfigStore) GetPluginData(pluginID, key string) (any, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ns, ok := m.kv[pluginID]
	if !ok {
		return nil, false
	}
	v, exists := ns[key]
	return v, exists
}

func (m *memoryKVConfigStore) SetPluginData(pluginID, key string, value any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.kv[pluginID] == nil {
		m.kv[pluginID] = make(map[string]any)
	}
	m.kv[pluginID][key] = value
}

func (m *memoryKVConfigStore) DeletePluginData(pluginID, key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ns, ok := m.kv[pluginID]; ok {
		delete(ns, key)
	}
}

func (m *memoryKVConfigStore) DeleteAllPluginData(pluginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.kv, pluginID)
}

func (m *memoryKVConfigStore) GetPluginConfig(pluginID string) map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	raw := m.configs[pluginID]
	if raw == nil {
		return map[string]any{}
	}
	cp := make(map[string]any, len(raw))
	for k, v := range raw {
		cp[k] = v
	}
	return cp
}

func (m *memoryKVConfigStore) SavePluginConfig(pluginID string, cfg map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make(map[string]any, len(cfg))
	for k, v := range cfg {
		cp[k] = v
	}
	m.configs[pluginID] = cp
}

func (m *memoryKVConfigStore) DeletePluginConfig(pluginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.configs, pluginID)
}

func (m *memoryKVConfigStore) GetSystemConfig(key string) (any, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.sysCfg[key]
	return v, ok
}

func (m *memoryKVConfigStore) SetSystemConfig(key string, val any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sysCfg[key] = val
}

func (m *memoryKVConfigStore) DeleteSystemConfig(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sysCfg, key)
}

// HostFeatures 返回当前宿主实例支持并已装配的运行时能力特性清单（按字典序稳定返回）。
// 插件可通过 InitRequest.HostFeatures 或 GET /host/v1/capabilities 探测并优雅降级，
// 避免为单个增量能力一刀切提高 min_core_version 导致老宿主无法安装普通修复版本。
func (m *Manager) HostFeatures() []string {
	if m == nil {
		return nil
	}
	features := []string{
		pluginsdk.HostFeatureActionMinRole,
		pluginsdk.HostFeatureActionTimeout,
		pluginsdk.HostFeatureCapabilitiesEndpoint,
		pluginsdk.HostFeatureCrossPluginRPC,
		pluginsdk.HostFeatureEpisodeRemapHook,
		pluginsdk.HostFeatureEventDownloadAddedContext,
		pluginsdk.HostFeatureEventDownloadAddedTitleFallback,
		pluginsdk.HostFeatureEventMediaScrapedDetails,
		pluginsdk.HostFeatureEventTransferCompleteContext,
		pluginsdk.HostFeatureMetadataIdentityConvertDynamic,
		pluginsdk.HostFeaturePluginCommands,
		pluginsdk.HostFeaturePluginDataResetHook,
		pluginsdk.HostFeaturePluginNoticeTypes,
		pluginsdk.HostFeaturePublicRoutes,
		pluginsdk.HostFeatureResourcePipelineHooks,
		pluginsdk.HostFeatureStructuredNotify,
		pluginsdk.HostFeatureSubscribeCompletionCheckHook,
		pluginsdk.HostFeatureSubscribeEpisodesRefreshHook,
		pluginsdk.HostFeatureTransferInterceptHook,
		pluginsdk.HostFeatureTransferRenameHook,
		pluginsdk.HostFeatureUIESMCSS,
		pluginsdk.HostFeatureUIDirectoryPicker,
		pluginsdk.HostFeatureDashboardWidgets,
	}
	if m.caps.Sites != nil {
		features = append(features, pluginsdk.HostFeatureSiteSummaryURL)
		if _, ok := m.caps.Sites.(SiteProfileProvider); ok {
			features = append(features, pluginsdk.HostFeatureSiteFetch, pluginsdk.HostFeatureSiteFetchAPI, pluginsdk.HostFeatureSiteFetchTorrent)
			if _, hasRL := m.caps.Sites.(SiteRateLimiter); hasRL {
				features = append(features, pluginsdk.HostFeatureSiteRateLimit)
			}
		}
		if _, ok := m.caps.Sites.(SiteUserDataProvider); ok {
			features = append(features, pluginsdk.HostFeatureSiteUserData, pluginsdk.HostFeatureSiteUserDataStatus)
		}
		if _, ok := m.caps.Sites.(SiteUserDataRefresher); ok {
			features = append(features, pluginsdk.HostFeatureSiteUserDataRefresh)
		}
		if _, ok := m.caps.Sites.(SiteBrowseProvider); ok {
			features = append(features, pluginsdk.HostFeatureSiteBrowse)
		}
		if _, ok := m.caps.Sites.(SiteBrowseDownloadTicketResolver); ok {
			features = append(features, pluginsdk.HostFeatureSiteBrowseTicket)
		}
	}
	if m.caps.Subscribes != nil {
		features = append(features, pluginsdk.HostFeatureSubscribeSkipNotify)
		if _, ok := m.caps.Subscribes.(SubscribeControlGateway); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeControl)
		}
		if _, ok := m.caps.Subscribes.(SubscribeMutationGateway); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeMutation)
		}
		if _, ok := m.caps.Subscribes.(SubscribeEpisodeRollbackGateway); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeRollbackEpisodes)
		}
		if _, ok := m.caps.Subscribes.(SubscribeMissingResolver); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeResolveMissing)
		}
		if _, ok := m.caps.Subscribes.(SubscribeCRUDGateway); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeCRUD)
		}
		if _, ok := m.caps.Subscribes.(SubscribeCandidateEvidenceGateway); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeCandidateEvidence)
		}
	}
	if m.caps.Library != nil {
		features = append(features, pluginsdk.HostFeatureLibraryLite)
	}
	if m.caps.TransferSafety != nil {
		features = append(features, pluginsdk.HostFeatureTransferSafetyPaging)
	}
	if m.caps.TransferHistory != nil {
		features = append(features, pluginsdk.HostFeatureTransferHistoryContext)
		if _, ok := m.caps.TransferHistory.(TransferHistoryFilterGateway); ok {
			features = append(features, pluginsdk.HostFeatureTransferHistoryFilterIdentity)
		}
		if _, ok := m.caps.TransferHistory.(TransferHistoryDeleter); ok {
			features = append(features, pluginsdk.HostFeatureTransferHistoryDelete)
			if m.transferHistoryGuardsDelete() {
				features = append(features, pluginsdk.HostFeatureTransferHistoryDeleteGuard)
			}
		}
	}
	if m.caps.DownloadHistory != nil || m.caps.TransferHistory != nil || m.caps.Subscribes != nil {
		features = append(features, pluginsdk.HostFeatureHistoryRead)
	}
	if m.caps.DownloadHistory != nil {
		features = append(features, pluginsdk.HostFeatureHistoryMediaIdentity)
	} else if _, ok := m.caps.DownloadContext.(DownloadHistoryGateway); ok {
		features = append(features, pluginsdk.HostFeatureHistoryMediaIdentity)
	}
	if m.caps.NetFetch != nil {
		features = append(features,
			pluginsdk.HostFeatureNetFetch,
			pluginsdk.HostFeatureNetFetchPut,
			pluginsdk.HostFeatureNetFetchNoRedirect,
			pluginsdk.HostFeatureNetFetchResponseHeaders,
			pluginsdk.HostFeatureNetFetchCookies,
			pluginsdk.HostFeatureNetFetchRedirectLocation,
		)
	}
	if m.caps.Storage != nil {
		features = append(features, pluginsdk.HostFeatureStorageBridge)
	}
	if m.caps.Directories != nil || m.caps.Storage != nil {
		features = append(features, pluginsdk.HostFeatureStorageDelete)
	}
	if m.hasStorageMoveRootSource() {
		features = append(features, pluginsdk.HostFeatureStorageMove)
	}
	if m.caps.MediaRecognize != nil {
		features = append(features,
			pluginsdk.HostFeatureMediaRecognize,
			pluginsdk.HostFeatureMediaRecognizeIdentity,
		)
	}
	if m.caps.MediaScrape != nil {
		features = append(features, pluginsdk.HostFeatureMediaScrapeLocal)
	}
	if m.caps.MediaSearch != nil {
		features = append(features,
			pluginsdk.HostFeatureMetadataSearchIMDB,
			pluginsdk.HostFeatureMetadataIdentityConvertSeason,
		)
	}
	if m.caps.MediaPresence != nil {
		features = append(features, pluginsdk.HostFeatureMediaExistsLibraries)
	}
	if m.caps.MediaServerRefresh != nil {
		features = append(features, pluginsdk.HostFeatureMediaServerRefresh)
	}
	if m.caps.MediaServerLibrary != nil {
		features = append(features, pluginsdk.HostFeatureMediaServerLibraryMedia)
		if _, ok := m.caps.MediaServerLibrary.(MediaServerLibraryArtworkWriter); ok {
			features = append(features, pluginsdk.HostFeatureMediaServerLibraryArtworkWrite)
		}
	}
	if m.caps.Metadata != nil {
		if _, ok := m.caps.Metadata.(TMDBEpisodesGateway); ok {
			features = append(features, pluginsdk.HostFeatureTMDBTVEpisodes)
		}
		if _, ok := m.caps.Metadata.(TMDBEpisodeGroupGateway); ok {
			features = append(features, pluginsdk.HostFeatureTMDBEpisodeGroup)
		}
	}
	if m.caps.Metadata != nil || m.caps.MediaRecognize != nil {
		features = append(features, pluginsdk.HostFeatureMetadataReleaseDate)
	}
	if m.caps.DownloadContext != nil {
		features = append(features, pluginsdk.HostFeatureDownloadContext)
	}
	if m.caps.Downloader != nil {
		features = append(features,
			pluginsdk.HostFeatureDownloaderTrackers,
			pluginsdk.HostFeatureDownloaderFileSelection,
			pluginsdk.HostFeatureDownloaderTransferWarningCode,
		)
		if _, ok := m.caps.Downloader.(DownloaderControlGateway); ok {
			features = append(features, pluginsdk.HostFeatureDownloaderControl)
		}
		if m.downloaderGuardsDelete() {
			features = append(features, pluginsdk.HostFeatureDownloaderDeleteGuard)
		}
		if _, ok := m.caps.Downloader.(DownloaderTagInventoryGateway); ok {
			features = append(features, pluginsdk.HostFeatureDownloaderTagInventory)
		}
		if _, ok := m.caps.Downloader.(DownloaderSyncChangesGateway); ok {
			features = append(features, pluginsdk.HostFeatureDownloaderSyncChanges)
		}
	}
	if m.caps.AnnualStats != nil {
		features = append(features, pluginsdk.HostFeatureAnnualStats)
	}
	sort.Strings(features)
	return features
}

// downloaderGuardsDelete 判断当前下载器网关是否支持按 added_on 执行删种代际校验。
func (m *Manager) downloaderGuardsDelete() bool {
	g, ok := m.caps.Downloader.(DownloaderDeleteGuard)
	return ok && g.GuardsDeleteByAddedOn()
}

// transferHistoryGuardsDelete 判断当前整理历史删除网关是否支持插件桥安全删除守卫（禁隐式删种 + 显式 delete_strm）。
func (m *Manager) transferHistoryGuardsDelete() bool {
	if _, ok := m.caps.TransferHistory.(TransferHistoryDeleter); !ok {
		return false
	}
	g, ok := m.caps.TransferHistory.(TransferHistoryDeleteGuard)
	return ok && g.GuardsTransferHistoryDelete()
}

// buildHostBridgeHandler 构建宿主侧 /host/v1/* 能力桥（A8 干净切换，不保留旧 /host/* 路径）。
func (m *Manager) buildHostBridgeHandler() http.Handler {
	mux := http.NewServeMux()

	// withAuth 严格执行 A4 权限交集校验：manifest.Permissions ∩ PluginGrants:<id>.Granted。
	withAuth := func(requiredPerm string, handler func(w http.ResponseWriter, r *http.Request, mp *managedPlugin)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get(pluginsdk.HeaderPluginToken)
			if token == "" {
				token = r.Header.Get(pluginsdk.HeaderMPPluginToken)
			}
			mp := m.authenticateToken(token)
			if mp == nil {
				w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
				writeBridgeJSON(w, http.StatusUnauthorized, pluginsdk.APIResponse{
					Success: false,
					Message: "无效的插件 Scoped Token",
				})
				return
			}
			manifest := mp.getManifest()
			if requiredPerm != "" {
				if !manifest.HasPermission(requiredPerm) {
					m.logHost("WARN", "plugin:"+manifest.ID, "拦截未声明权限的能力调用", map[string]any{
						"required_perm": requiredPerm,
						"path":          r.URL.Path,
					})
					w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
					writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
						Success: false,
						Message: "插件 " + manifest.ID + " 未在 manifest.yaml 中声明权限: " + requiredPerm,
					})
					return
				}
				if !m.isPermissionGranted(mp, requiredPerm) {
					m.logHost("WARN", "plugin:"+manifest.ID, "拦截未获用户授权的能力调用（待授权）", map[string]any{
						"required_perm": requiredPerm,
						"path":          r.URL.Path,
					})
					w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
					writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
						Success: false,
						Message: "插件 " + manifest.ID + " 的权限 " + requiredPerm + " 尚未获得用户授权（待授权）",
					})
					return
				}
			}
			handler(w, r, mp)
		}
	}

	// ==================== 0. 宿主运行时能力探测（无需额外权限，仅校验有效插件令牌） ====================
	mux.HandleFunc("/host/v1/capabilities", withAuth("", func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 GET"})
			return
		}
		mp.mu.RLock()
		_, granted, _ := computeGrantState(mp.manifest, mp.grants)
		mp.mu.RUnlock()
		sort.Strings(granted)
		writeBridgeJSON(w, http.StatusOK, pluginsdk.HostCapabilitiesResponse{
			CoreVersion:        m.cfg.CoreVersion,
			APIVersion:         pluginsdk.CurrentAPIVersion,
			Features:           m.HostFeatures(),
			GrantedPermissions: granted,
			PublicRoutePrefix:  pluginsdk.PublicRoutePathPrefix,
		})
	}))

	// ==================== 1. 插件自身命名空间 KV ====================
	mux.HandleFunc("/host/v1/kv/", func(w http.ResponseWriter, r *http.Request) {
		perm := pluginsdk.PermKVRead
		if r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodDelete {
			perm = pluginsdk.PermKVWrite
		}
		withAuth(perm, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
			// BUG-105：基于 EscapedPath 提取原始转义键名并严格只做单次 PathUnescape，彻底消除 %2F/% 双解码碰撞
			escapedPath := r.URL.EscapedPath()
			if !strings.HasPrefix(escapedPath, "/host/v1/kv/") {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 KV 键名"})
				return
			}
			rawKey := strings.TrimPrefix(escapedPath, "/host/v1/kv/")
			key, err := url.PathUnescape(rawKey)
			if err != nil || strings.TrimSpace(key) == "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 KV 键名"})
				return
			}
			manifest := mp.getManifest()
			ns := manifest.StorageNamespace
			if !m.isNamespaceOwnedBy(ns, manifest.ID) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "storage_namespace 归属校验失败，拒绝访问私有 KV"})
				return
			}
			switch r.Method {
			case http.MethodGet:
				val, found, err := m.getKV(r.Context(), ns, key)
				if err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, map[string]any{
					"key":   key,
					"found": found,
					"value": val,
				})
			case http.MethodPut:
				var body struct {
					Value any `json:"value"`
				}
				if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&body); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				if err := m.setKV(r.Context(), ns, key, body.Value); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			case http.MethodDelete:
				if err := m.deleteKV(r.Context(), ns, key); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			}
		})(w, r)
	})

	// ==================== 2. 插件自身配置读写 ====================
	mux.HandleFunc("/host/v1/config", func(w http.ResponseWriter, r *http.Request) {
		perm := pluginsdk.PermConfigRead
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			perm = pluginsdk.PermConfigWrite
		}
		withAuth(perm, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
			manifest := mp.getManifest()
			ns := manifest.StorageNamespace
			if !m.isNamespaceOwnedBy(ns, manifest.ID) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "storage_namespace 归属校验失败，拒绝访问私有配置"})
				return
			}
			switch r.Method {
			case http.MethodGet:
				cfg, rev, err := m.getConfigWithRev(r.Context(), ns)
				if err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				w.Header().Set("ETag", formatConfigETag(rev))
				w.Header().Set("X-Config-Revision", strconv.FormatUint(rev, 10))
				writeBridgeJSON(w, http.StatusOK, cfg)
			case http.MethodPut:
				var cfg map[string]any
				if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&cfg); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				cond := parseConfigWriteCondition(r.Header.Get("If-Match"), r.Header.Get("X-Config-Revision"))
				newRev, curRev, err := m.saveConfigBridge(r.Context(), mp, ns, cfg, cond)
				if err != nil {
					if errors.Is(err, ErrConfigRevisionConflict) {
						etag := FormatConfigETag(curRev)
						revStr := strconv.FormatUint(curRev, 10)
						w.Header().Set(pluginsdk.HeaderETag, etag)
						w.Header().Set(pluginsdk.HeaderConfigRevision, revStr)
						writeBridgeJSON(w, http.StatusPreconditionFailed, map[string]any{
							"success":          false,
							"message":          err.Error(),
							"current_revision": revStr,
							"etag":             etag,
						})
						return
					}
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				w.Header().Set("ETag", formatConfigETag(newRev))
				w.Header().Set("X-Config-Revision", strconv.FormatUint(newRev, 10))
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			}
		})(w, r)
	})

	// ==================== 3. 下载器快照与删种 ====================
	mux.HandleFunc("/host/v1/downloaders", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"downloaders": []pluginsdk.DownloaderSnapshot{}})
			return
		}
		list, err := m.caps.Downloader.ListDownloaders(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeDownloaderBridgeError(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"downloaders": sanitizePluginDownloaderSnapshots(list)})
	}))

	mux.HandleFunc("/host/v1/downloaders/delete", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "下载器网关未配置"})
			return
		}
		var req pluginsdk.DeleteTorrentRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		// 网关不支持代际校验时必须拒绝，绝不能忽略 added_on 退化为 hash-only 删除
		if req.AddedOn != nil && !m.downloaderGuardsDelete() {
			writeBridgeJSON(w, http.StatusNotImplemented, pluginsdk.APIResponse{Success: false, Message: "当前下载器网关不支持 added_on 代际校验，已拒绝删除"})
			return
		}
		ok, msg, err := m.caps.Downloader.DeleteTorrent(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.DeleteTorrentResponse{Deleted: ok, Message: msg})
	}))

	// 下载器种子控制（start / stop / recheck / reannounce），复用 downloader:write 权限
	mux.HandleFunc("/host/v1/downloaders/control", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Downloader.(DownloaderControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		var req pluginsdk.ControlTorrentsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		req.Downloader = strings.TrimSpace(req.Downloader)
		if req.Downloader == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "downloader 参数必填"})
			return
		}
		cleanHashes, herr := sanitizeDownloaderHashes(req.Hashes)
		if herr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: herr.Error()})
			return
		}
		req.Hashes = cleanHashes
		req.Action = strings.ToLower(strings.TrimSpace(req.Action))
		switch req.Action {
		case pluginsdk.DownloaderActionStart,
			pluginsdk.DownloaderActionStop,
			pluginsdk.DownloaderActionRecheck,
			pluginsdk.DownloaderActionReannounce:
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "action 仅支持 start、stop、recheck 或 reannounce",
			})
			return
		}
		resp, err := ctrl.ControlTorrents(r.Context(), req)
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.ControlTorrentsResponse{
				Success:    true,
				Downloader: req.Downloader,
				Action:     req.Action,
				Affected:   len(req.Hashes),
			}
		}
		writeBridgeJSON(w, http.StatusOK, resp)
	}))

	// 下载器种子标签/分类维护（mode: set / append / remove；category 指针区分不修改与修改/清空），复用 downloader:write 权限
	mux.HandleFunc("/host/v1/downloaders/tags", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Downloader.(DownloaderControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		var req pluginsdk.SetTorrentTagsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		req.Downloader = strings.TrimSpace(req.Downloader)
		if req.Downloader == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "downloader 参数必填"})
			return
		}
		cleanHashes, herr := sanitizeDownloaderHashes(req.Hashes)
		if herr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: herr.Error()})
			return
		}
		req.Hashes = cleanHashes
		rawTagsCount := len(req.Tags)
		req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
		req.Tags = sanitizeDownloaderTags(req.Tags)

		switch req.Mode {
		case "":
			if rawTagsCount > 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
					Success: false,
					Message: "提供 tags 时必须指定 mode（set、append 或 remove）",
				})
				return
			}
		case pluginsdk.TorrentTagModeSet:
			// set 允许空标签列表以清空现有标签
		case pluginsdk.TorrentTagModeAppend, pluginsdk.TorrentTagModeRemove:
			if len(req.Tags) == 0 {
				msg := fmt.Sprintf("mode=%s 时 tags 不能为空", req.Mode)
				if rawTagsCount > 0 {
					msg = fmt.Sprintf("mode=%s 时 tags 经清洗后不能为空（空白或包含非法控制字符的标签已被过滤）", req.Mode)
				}
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
					Success: false,
					Message: msg,
				})
				return
			}
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "mode 仅支持 set、append 或 remove",
			})
			return
		}
		if req.Category != nil {
			cat := strings.TrimSpace(*req.Category)
			if strings.ContainsAny(cat, "\x00\r\n") {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "category 包含非法控制字符"})
				return
			}
			req.Category = &cat
		}
		if req.Mode == "" && req.Category == nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "必须至少提供 tags（配合有效 mode）或 category 之一",
			})
			return
		}
		resp, err := ctrl.SetTorrentTags(r.Context(), req)
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.SetTorrentTagsResponse{
				Success:    true,
				Downloader: req.Downloader,
				Affected:   len(req.Hashes),
			}
		}
		writeBridgeJSON(w, http.StatusOK, resp)
	}))

	// 下载器全局标签定义清册查询（仅 qBittorrent 支持，复用 downloader:read 权限）
	mux.HandleFunc("/host/v1/downloaders/tags/list", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		inv, ok := m.caps.Downloader.(DownloaderTagInventoryGateway)
		if !ok || inv == nil {
			writeDownloaderBridgeError(w, ErrDownloaderUnsupported)
			return
		}
		dlName := strings.TrimSpace(r.URL.Query().Get("downloader"))
		if dlName == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "downloader 参数必填"})
			return
		}
		limit := MaxDownloaderTagInventory
		if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 || parsed > MaxDownloaderTagInventory {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("limit 必须为 1~%d 之间的整数", MaxDownloaderTagInventory),
				})
				return
			}
			limit = parsed
		}
		resp, err := inv.ListDownloaderTags(r.Context(), dlName, limit)
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.ListDownloaderTagsResponse{Downloader: dlName, Tags: []string{}}
		}
		cleanTags := sanitizeDownloaderTagInventoryList(resp.Tags)
		total := resp.Total
		if total < len(cleanTags) {
			total = len(cleanTags)
		}
		truncated := resp.Truncated
		if len(cleanTags) > limit {
			cleanTags = cleanTags[:limit]
			truncated = true
		}
		if cleanTags == nil {
			cleanTags = []string{}
		}
		dlOut := strings.TrimSpace(resp.Downloader)
		if dlOut == "" {
			dlOut = dlName
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.ListDownloaderTagsResponse{
			Downloader: dlOut,
			Type:       strings.TrimSpace(resp.Type),
			Tags:       cleanTags,
			Total:      total,
			Truncated:  truncated,
		})
	}))

	// 下载器全局标签定义删除（仅 qBittorrent 支持，复用 downloader:write 权限，支持 unused_only 保护）
	mux.HandleFunc("/host/v1/downloaders/tags/delete", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		inv, ok := m.caps.Downloader.(DownloaderTagInventoryGateway)
		if !ok || inv == nil {
			writeDownloaderBridgeError(w, ErrDownloaderUnsupported)
			return
		}
		var req pluginsdk.DeleteDownloaderTagsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		req.Downloader = strings.TrimSpace(req.Downloader)
		if req.Downloader == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "downloader 参数必填"})
			return
		}
		cleanTags, terr := validateDownloaderDeleteTags(req.Tags)
		if terr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: terr.Error()})
			return
		}
		req.Tags = cleanTags
		resp, err := inv.DeleteDownloaderTags(r.Context(), req)
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.DeleteDownloaderTagsResponse{
				Success:    true,
				Downloader: req.Downloader,
				Deleted:    cleanTags,
				Message:    "ok",
			}
		}
		deleted := resp.Deleted
		if deleted == nil {
			deleted = []string{}
		}
		dlOut := strings.TrimSpace(resp.Downloader)
		if dlOut == "" {
			dlOut = req.Downloader
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.DeleteDownloaderTagsResponse{
			Success:    resp.Success,
			Downloader: dlOut,
			Deleted:    deleted,
			Skipped:    resp.Skipped,
			Message:    sanitizeDownloaderBridgeError(resp.Message),
		})
	}))

	// 下载器删种与增量变更游标查询（仅 qBittorrent 支持，复用 downloader:read 权限，严格脱敏白名单投影）
	mux.HandleFunc("/host/v1/downloaders/changes", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		syncer, ok := m.caps.Downloader.(DownloaderSyncChangesGateway)
		if !ok || syncer == nil {
			writeDownloaderBridgeError(w, ErrDownloaderUnsupported)
			return
		}
		q := r.URL.Query()
		dlName := strings.TrimSpace(q.Get("downloader"))
		if dlName == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "downloader 参数必填"})
			return
		}
		var cursor int64
		if rawCursor := strings.TrimSpace(q.Get("cursor")); rawCursor != "" {
			parsed, err := strconv.ParseInt(rawCursor, 10, 64)
			if err != nil || parsed < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "cursor 必须为非负整数"})
				return
			}
			cursor = parsed
		}
		limit := DefaultDownloaderSyncChangesLimit
		if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 || parsed > MaxDownloaderSyncChangesLimit {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("limit 必须为 1~%d 之间的整数", MaxDownloaderSyncChangesLimit),
				})
				return
			}
			limit = parsed
		}
		resp, err := syncer.SyncDownloaderChanges(r.Context(), pluginsdk.SyncDownloaderChangesRequest{
			Downloader: dlName,
			Cursor:     cursor,
			Limit:      limit,
		})
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.SyncDownloaderChangesResponse{
				Downloader:    dlName,
				NextCursor:    cursor,
				RemovedHashes: []string{},
			}
		}
		removed, rmTrunc := sanitizeSyncChangeHashList(resp.RemovedHashes, limit)
		updated, updTrunc := sanitizeSyncChangeHashList(resp.UpdatedHashes, limit)
		if removed == nil {
			removed = []string{}
		}
		dlOut := strings.TrimSpace(resp.Downloader)
		if dlOut == "" {
			dlOut = dlName
		}
		nextCursor := resp.NextCursor
		if nextCursor < 0 {
			nextCursor = 0
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.SyncDownloaderChangesResponse{
			Downloader:    dlOut,
			Type:          strings.TrimSpace(resp.Type),
			NextCursor:    nextCursor,
			FullUpdate:    resp.FullUpdate,
			RemovedHashes: removed,
			UpdatedHashes: updated,
			Truncated:     resp.Truncated || rmTrunc || updTrunc,
		})
	}))

	// 下载器安全加种（torrent_base64 / magnet / url 三选一；url 经宿主 SSRF 护栏代拉限体 10MB，save_path 经路径安全校验），复用 downloader:write 权限
	mux.HandleFunc("/host/v1/downloaders/add", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Downloader.(DownloaderControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		// 15 MiB 封顶，足以覆盖 10 MiB .torrent 的 Base64 编码与元数据字段
		const maxAddBodyBytes = 15 << 20
		limitedBody := io.LimitReader(r.Body, maxAddBodyBytes+1)
		rawBody, rerr := io.ReadAll(limitedBody)
		if rerr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "读取请求体失败: " + rerr.Error()})
			return
		}
		if int64(len(rawBody)) > maxAddBodyBytes {
			writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
				Success: false,
				Message: "请求体体积超过上限",
			})
			return
		}
		var req pluginsdk.AddTorrentRequest
		if err := json.Unmarshal(rawBody, &req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		req.Downloader = strings.TrimSpace(req.Downloader)
		if req.Downloader == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "downloader 参数必填"})
			return
		}

		// 来源三选一互斥校验
		rawB64 := strings.TrimSpace(req.TorrentBase64)
		rawMagnet := strings.TrimSpace(req.Magnet)
		rawURL := strings.TrimSpace(req.URL)
		sourceCount := 0
		if rawB64 != "" {
			sourceCount++
		}
		if rawMagnet != "" {
			sourceCount++
		}
		if rawURL != "" {
			sourceCount++
		}
		if sourceCount != 1 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "torrent_base64、magnet 与 url 必须恰好提供其中一个",
			})
			return
		}

		// save_path 路径安全校验（支持下载器感知校验时仅做基础词法与硬底线预检，由适配器结合下载器白名单做最终裁决）
		cleanSavePath, spStatus, spMsg := m.validateDownloaderSavePathForGateway(ctrl, req.SavePath)
		if spStatus != http.StatusOK {
			if spStatus == http.StatusForbidden {
				writeBridgePolicyDenied(w, spMsg)
			} else {
				writeBridgeJSON(w, spStatus, pluginsdk.APIResponse{Success: false, Message: spMsg})
			}
			return
		}
		req.SavePath = cleanSavePath
		req.Tags = sanitizeDownloaderTags(req.Tags)
		req.Category = strings.TrimSpace(req.Category)
		if strings.ContainsAny(req.Category, "\x00\r\n") {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "category 包含非法控制字符"})
			return
		}
		req.FileName = sanitizeTorrentFileName(req.FileName)

		var decodedTorrent []byte
		switch {
		case rawB64 != "":
			raw, bStatus, bErr := decodePluginTorrentBase64(rawB64)
			if bErr != nil {
				writeBridgeJSON(w, bStatus, pluginsdk.APIResponse{Success: false, Message: bErr.Error()})
				return
			}
			decodedTorrent = raw
			req.TorrentBase64 = ""
		case rawMagnet != "":
			if len(rawMagnet) > MaxPluginMagnetBytes {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "magnet 链接长度超过 64 KB 上限"})
				return
			}
			if strings.ContainsAny(rawMagnet, "\x00\r\n") || !strings.HasPrefix(strings.ToLower(rawMagnet), "magnet:?") {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "magnet 必须以 magnet:? 开头且不含控制字符"})
				return
			}
			req.Magnet = rawMagnet
		case rawURL != "":
			// 宿主先做 SSRF 强校验并通过受控 HTTP Client 限体下载 .torrent，严禁将 URL 透传给下载器引发间接 SSRF
			if err := validateExternalFetchURL(r.Context(), rawURL); err != nil {
				writeBridgePolicyDenied(w, sanitizeDownloaderBridgeError(err.Error()))
				return
			}
			fetched, fStatus, fErr := m.fetchPluginTorrentURL(r.Context(), rawURL)
			if fErr != nil {
				if fStatus == http.StatusForbidden {
					writeBridgePolicyDenied(w, sanitizeDownloaderBridgeError(fErr.Error()))
				} else {
					writeBridgeJSON(w, fStatus, pluginsdk.APIResponse{Success: false, Message: sanitizeDownloaderBridgeError(fErr.Error())})
				}
				return
			}
			decodedTorrent = fetched
			req.URL = ""
		}

		resp, err := ctrl.AddTorrent(r.Context(), req, decodedTorrent)
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.AddTorrentResponse{Success: true, Downloader: req.Downloader}
		}
		resp.Message = sanitizeDownloaderBridgeError(resp.Message)
		writeBridgeJSON(w, http.StatusOK, resp)
	}))

	// 宿主内部跨下载器转种（.torrent 全程留在宿主内存中，严禁向插件暴露原始字节或 passkey/announce），复用 downloader:write 权限
	mux.HandleFunc("/host/v1/downloaders/transfer", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Downloader.(DownloaderControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloaderUnavailable.Error()})
			return
		}
		var req pluginsdk.TransferTorrentRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		req.SourceDownloader = strings.TrimSpace(req.SourceDownloader)
		req.TargetDownloader = strings.TrimSpace(req.TargetDownloader)
		if req.SourceDownloader == "" || req.TargetDownloader == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "source_downloader 与 target_downloader 均为必填"})
			return
		}
		if strings.EqualFold(req.SourceDownloader, req.TargetDownloader) {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "source_downloader 与 target_downloader 不能为同一下载器实例"})
			return
		}
		cleanHash, herr := sanitizeSingleTorrentHash(req.Hash)
		if herr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: herr.Error()})
			return
		}
		req.Hash = cleanHash

		cleanSavePath, spStatus, spMsg := m.validateDownloaderSavePathForGateway(ctrl, req.SavePath)
		if spStatus != http.StatusOK {
			if spStatus == http.StatusForbidden {
				writeBridgePolicyDenied(w, spMsg)
			} else {
				writeBridgeJSON(w, spStatus, pluginsdk.APIResponse{Success: false, Message: spMsg})
			}
			return
		}
		req.SavePath = cleanSavePath
		req.Tags = sanitizeDownloaderTags(req.Tags)
		req.Category = strings.TrimSpace(req.Category)
		if strings.ContainsAny(req.Category, "\x00\r\n") {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "category 包含非法控制字符"})
			return
		}

		resp, err := ctrl.TransferTorrent(r.Context(), req)
		if err != nil {
			writeDownloaderBridgeError(w, err)
			return
		}
		if resp == nil {
			resp = &pluginsdk.TransferTorrentResponse{
				Success:          true,
				SourceDownloader: req.SourceDownloader,
				TargetDownloader: req.TargetDownloader,
				SourceHash:       req.Hash,
			}
		}
		resp.Message = sanitizeDownloaderBridgeError(resp.Message)
		writeBridgeJSON(w, http.StatusOK, resp)
	}))

	// 严格脱敏下载上下文只读查询（按 hash 精确查询，禁止无 hash 全表导出，复用 downloader:read 权限）
	mux.HandleFunc("/host/v1/download/context", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		rawHash := strings.TrimSpace(r.URL.Query().Get("hash"))
		if rawHash == "" || !validDownloadContextHashRe.MatchString(rawHash) {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "hash 参数必填且仅允许 1~128 位字母、数字、下划线或连字符",
			})
			return
		}
		if m.caps.DownloadContext == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{
				Success: false,
				Message: ErrDownloadContextUnavailable.Error(),
			})
			return
		}
		ctxResp, err := m.caps.DownloadContext.GetDownloadContext(r.Context(), rawHash)
		if err != nil {
			switch {
			case errors.Is(err, ErrDownloadContextNotFound):
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrDownloadContextNotFound.Error()})
			case errors.Is(err, ErrDownloadContextUnavailable):
				writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloadContextUnavailable.Error()})
			default:
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			}
			return
		}
		if ctxResp == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrDownloadContextNotFound.Error()})
			return
		}
		// 强类型白名单投影 + 文本凭据二次掩码兜底，确保绝不暴露路径、下载器、站点 URL 或凭据明文。
		cleanDate := strings.TrimSpace(ctxResp.Date)
		cleanCreatedAt := strings.TrimSpace(ctxResp.CreatedAt)
		if cleanCreatedAt == "" {
			cleanCreatedAt = cleanDate
		}
		if cleanDate == "" {
			cleanDate = cleanCreatedAt
		}
		cleanHash := strings.TrimSpace(ctxResp.DownloadHash)
		if cleanHash == "" {
			cleanHash = rawHash
		}
		cleanMediaSource, cleanMediaID := ResolvePluginMediaIdentity(ctxResp.MediaSource, ctxResp.MediaID, ctxResp.TMDBID, "", 0, 0, "")
		writeBridgeJSON(w, http.StatusOK, pluginsdk.DownloadContextResponse{
			DownloadHash:       cleanHash,
			Title:              strings.TrimSpace(ctxResp.Title),
			Year:               strings.TrimSpace(ctxResp.Year),
			Type:               strings.TrimSpace(ctxResp.Type),
			TMDBID:             ctxResp.TMDBID,
			MediaSource:        cleanMediaSource,
			MediaID:            cleanMediaID,
			Seasons:            strings.TrimSpace(ctxResp.Seasons),
			Episodes:           strings.TrimSpace(ctxResp.Episodes),
			TorrentName:        SanitizeDownloadContextText(ctxResp.TorrentName),
			TorrentDescription: SanitizeDownloadContextText(ctxResp.TorrentDescription),
			Date:               cleanDate,
			CreatedAt:          cleanCreatedAt,
			MediaCategory:      strings.TrimSpace(ctxResp.MediaCategory),
			Trackers:           SanitizePluginTrackerURLs(ctxResp.Trackers),
		})
	}))

	// ==================== 4. 整理安全索引 & 游标历史补偿 ====================
	mux.HandleFunc("/host/v1/transfer/safety-index", withAuth(pluginsdk.PermTransferRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.TransferSafety == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferSafetyPage{
				Items:   []pluginsdk.TransferSafetyItem{},
				HasMore: false,
				Total:   0,
			})
			return
		}

		q := r.URL.Query()
		rawSnapshotID := strings.TrimSpace(q.Get("snapshot_id"))
		rawCursor := strings.TrimSpace(q.Get("cursor"))
		rawLimit := strings.TrimSpace(q.Get("limit"))
		rawMaxBytes := strings.TrimSpace(q.Get("max_bytes"))

		pagingRequested := rawSnapshotID != "" || rawCursor != "" || rawLimit != "" || rawMaxBytes != ""
		if !pagingRequested {
			safe, err := m.loadFilteredSafetyItems(r.Context())
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			payload := pluginsdk.TransferSafetyPage{
				Items:   safe,
				HasMore: false,
				Total:   len(safe),
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			if int64(len(raw)) > maxTransferSafetyMaxBytes {
				writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("安全索引体积 (%d 字节) 超过单次响应上限，请使用分页参数 (limit/cursor) 拉取", len(raw)),
				})
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}

		offset := 0
		if rawCursor != "" {
			v, err := strconv.Atoi(rawCursor)
			if err != nil || v < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "cursor 必须为非负整数"})
				return
			}
			offset = v
		}

		limit := defaultTransferSafetyPageLimit
		if rawLimit != "" {
			v, err := strconv.Atoi(rawLimit)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "limit 必须为正整数"})
				return
			}
			if v > maxTransferSafetyPageLimit {
				v = maxTransferSafetyPageLimit
			}
			limit = v
		}

		maxBytes := int64(defaultTransferSafetyMaxBytes)
		if rawMaxBytes != "" {
			v, err := strconv.ParseInt(rawMaxBytes, 10, 64)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "max_bytes 必须为正整数"})
				return
			}
			if v > maxTransferSafetyMaxBytes {
				v = maxTransferSafetyMaxBytes
			}
			maxBytes = v
		}

		pluginID := mp.getManifest().ID
		store := m.safetySnapshots
		if store == nil {
			store = newTransferSafetySnapshotStore()
			m.safetySnapshots = store
		}

		var snap *transferSafetySnapshot
		if rawSnapshotID == "" {
			if offset > 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "分页续拉必须提供 snapshot_id"})
				return
			}
			safe, err := m.loadFilteredSafetyItems(r.Context())
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			snap = store.create(pluginID, safe, time.Now())
		} else {
			var ok bool
			snap, ok = store.get(pluginID, rawSnapshotID, time.Now())
			if !ok {
				writeBridgeJSON(w, http.StatusConflict, pluginsdk.APIResponse{
					Success: false,
					Message: "安全索引快照已过期或不存在，请从头重新分页拉取",
				})
				return
			}
		}

		pageItems, nextOffset, hasMore, err := sliceSafetyPage(snap.items, offset, limit, maxBytes)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if !hasMore {
			store.delete(snap.id)
		}

		nextCursor := ""
		if hasMore {
			nextCursor = strconv.Itoa(nextOffset)
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferSafetyPage{
			Items:      pageItems,
			SnapshotID: snap.id,
			NextCursor: nextCursor,
			HasMore:    hasMore,
			Total:      len(snap.items),
		})
	}))

	mux.HandleFunc("/host/v1/transfer/history", withAuth(pluginsdk.PermTransferRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		m.handleHostTransferHistory(w, r)
	}))

	// ==================== 5. Emby 媒体服用户 CRUD & 局部/任务刷新 ====================
	mux.HandleFunc("/host/v1/mediaserver/emby/servers", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": []pluginsdk.EmbyServerInfo{}})
			return
		}
		servers, err := m.caps.EmbyUsers.ListEmbyServers(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": servers})
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		userID := strings.TrimSpace(r.URL.Query().Get("user_id"))
		server := strings.TrimSpace(r.URL.Query().Get("server"))
		resolved, user, folders, err := m.caps.EmbyUsers.GetEmbyUser(r.Context(), server, userID)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"server":  resolved,
			"user":    user,
			"folders": folders,
		})
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user/create", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		var req pluginsdk.CreateEmbyUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.EmbyUsers.CreateEmbyUser(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user/update", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		var req pluginsdk.UpdateEmbyUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := m.caps.EmbyUsers.UpdateEmbyUser(r.Context(), req); err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user/delete", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		var req pluginsdk.DeleteEmbyUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := m.caps.EmbyUsers.DeleteEmbyUser(r.Context(), req.Server, req.UserID); err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/mediaserver/refresh", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaServerRefresh == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服刷新网关未配置"})
			return
		}
		var req pluginsdk.MediaServerRefreshRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
		switch req.Mode {
		case pluginsdk.RefreshModeByPath, pluginsdk.RefreshModeItem, pluginsdk.RefreshModeLibrary, pluginsdk.RefreshModeScheduledTask:
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "mode 仅支持 by_path、item、library 或 scheduled_task"})
			return
		}
		res, err := m.caps.MediaServerRefresh.Refresh(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.MediaServerRefreshResponse{Success: true, Server: req.Server, Mode: req.Mode}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// 媒体服务器媒体库素材读取与库主封面上传桥接（Issue #591）
	m.registerMediaServerLibraryBridgeRoutes(mux, withAuth)

	// ==================== 6. 本地 MP 用户 ====================
	isProtectedSuperuser := func(ctx context.Context, username string) (bool, error) {
		clean := strings.TrimSpace(username)
		if clean == "" {
			return false, nil
		}
		if su := strings.TrimSpace(m.cfg.Superuser); su != "" && strings.EqualFold(clean, su) {
			return true, nil
		}
		if m.caps.LocalUsers == nil {
			return false, nil
		}
		users, err := m.caps.LocalUsers.ListMPUsers(ctx)
		if err != nil {
			return false, err
		}
		for _, u := range users {
			if u.IsSuperuser && strings.EqualFold(strings.TrimSpace(u.Name), clean) {
				return true, nil
			}
		}
		return false, nil
	}

	mux.HandleFunc("/host/v1/users", withAuth(pluginsdk.PermUserRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"users": []pluginsdk.MPUserSummary{}})
			return
		}
		users, err := m.caps.LocalUsers.ListMPUsers(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"users": users})
	}))

	mux.HandleFunc("/host/v1/users/status", withAuth(pluginsdk.PermUserWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "用户网关未配置"})
			return
		}
		var req pluginsdk.SetMPUserStatusRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		targetUser := strings.TrimSpace(req.Username)
		if targetUser == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "用户名不能为空"})
			return
		}
		protected, err := isProtectedSuperuser(r.Context(), targetUser)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if protected {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许修改超级管理员状态"})
			return
		}
		if err := m.caps.LocalUsers.SetMPUserStatus(r.Context(), targetUser, req.IsActive); err != nil {
			if errors.Is(err, ErrSuperuserProtected) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许修改超级管理员状态"})
				return
			}
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/users/rename", withAuth(pluginsdk.PermUserWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "用户网关未配置"})
			return
		}
		var req pluginsdk.RenameMPUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		oldUser := strings.TrimSpace(req.OldUsername)
		newUser := strings.TrimSpace(req.NewUsername)
		if oldUser == "" || newUser == "" || oldUser == newUser {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "用户名变更参数无效"})
			return
		}
		oldProtected, err := isProtectedSuperuser(r.Context(), oldUser)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		newProtected, err := isProtectedSuperuser(r.Context(), newUser)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if oldProtected || newProtected {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许对超级管理员执行改名迁移"})
			return
		}
		if err := m.caps.LocalUsers.RenameMPUserCascade(r.Context(), oldUser, newUser); err != nil {
			if errors.Is(err, ErrSuperuserProtected) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许对超级管理员执行改名迁移"})
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/users/delete", withAuth(pluginsdk.PermUserWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "用户网关未配置"})
			return
		}
		var req pluginsdk.DeleteMPUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		targetUser := strings.TrimSpace(req.Username)
		if targetUser == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "用户名不能为空"})
			return
		}
		protected, err := isProtectedSuperuser(r.Context(), targetUser)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if protected {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许删除超级管理员"})
			return
		}
		if err := m.caps.LocalUsers.DeleteMPUser(r.Context(), targetUser); err != nil {
			if errors.Is(err, ErrSuperuserProtected) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许删除超级管理员"})
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	// ==================== 7. 订阅管理 ====================
	mux.HandleFunc("/host/v1/subscribes", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
				m.handleHostCreateSubscribe(w, r, mp)
			})(w, r)
			return
		}
		withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
			if r.Method != http.MethodGet {
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
				return
			}
			q := r.URL.Query()
			includeInactive := false
			if rawIncludeInactive := strings.TrimSpace(q.Get("include_inactive")); rawIncludeInactive != "" {
				switch strings.ToLower(rawIncludeInactive) {
				case "true", "1":
					includeInactive = true
				case "false", "0":
					includeInactive = false
				default:
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "include_inactive 仅支持 true、false、1 或 0"})
					return
				}
			}
			if m.caps.Subscribes == nil {
				writeBridgeJSON(w, http.StatusOK, map[string]any{"items": []pluginsdk.SubscribeItem{}})
				return
			}
			username := strings.TrimSpace(q.Get("username"))
			var (
				items []pluginsdk.SubscribeItem
				err   error
			)
			if includeInactive {
				allLister, ok := m.caps.Subscribes.(SubscribeAllLister)
				if !ok || allLister == nil {
					writeBridgeJSON(w, http.StatusNotImplemented, pluginsdk.APIResponse{Success: false, Message: "当前宿主订阅网关不支持查询非活跃订阅"})
					return
				}
				items, err = allLister.ListAllSubscribes(r.Context(), username)
			} else {
				items, err = m.caps.Subscribes.ListSubscribes(r.Context(), username)
			}
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			cleanItems := make([]pluginsdk.SubscribeItem, len(items))
			for i, it := range items {
				cleanItems[i] = sanitizePluginSubscribeItem(it)
			}
			writeBridgeJSON(w, http.StatusOK, map[string]any{"items": cleanItems})
		})(w, r)
	})

	mux.HandleFunc("/host/v1/subscribes/exists", withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"exists": false})
			return
		}
		var req pluginsdk.SubscribeExistsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		exists, err := m.caps.Subscribes.UserHasSubscribe(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"exists": exists})
	}))

	mux.HandleFunc("/host/v1/subscribes/add", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
			return
		}
		var req pluginsdk.AddSubscribeRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Subscribes.AddSubscribe(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.AddSubscribeResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/subscribes/history", func(w http.ResponseWriter, r *http.Request) {
		perm := pluginsdk.PermSubscribeWrite
		if r.Method == http.MethodGet {
			perm = pluginsdk.PermSubscribeRead
		}
		withAuth(perm, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
			switch r.Method {
			case http.MethodGet:
				m.handleHostGetSubscribeHistory(w, r)
			case http.MethodPost:
				if m.caps.Subscribes == nil {
					writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
					return
				}
				var req pluginsdk.AddSubscribeRequest
				if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				if err := m.caps.Subscribes.AddSubscribeHistory(r.Context(), req); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			}
		})(w, r)
	})

	mux.HandleFunc("/host/v1/subscribes/delete", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
			return
		}
		var req pluginsdk.DeleteUserSubscribesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		username := strings.TrimSpace(req.Username)
		if username == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "username 不能为空"})
			return
		}
		res, err := m.caps.Subscribes.DeleteUserSubscribes(r.Context(), username)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/subscribes/state", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Subscribes.(SubscribeControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "宿主订阅控制网关未配置"})
			return
		}
		var req pluginsdk.SetSubscribeStateRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := ctrl.SetSubscribeState(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/subscribes/remove", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Subscribes.(SubscribeControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "宿主订阅控制网关未配置"})
			return
		}
		var req pluginsdk.RemoveSubscribesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := ctrl.RemoveSubscribes(r.Context(), req.IDs)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// 高层受控订阅进度重算（复用宿主媒体库/整理历史重算逻辑，需 subscribe:write + 审计日志）
	mux.HandleFunc("/host/v1/subscribes/refresh-progress", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		mutator, ok := m.caps.Subscribes.(SubscribeMutationGateway)
		if !ok || mutator == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
			return
		}
		var req pluginsdk.RefreshSubscribeProgressRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		if req.SubscribeID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "subscribe_id 必须为正整数"})
			return
		}
		pluginID := mp.getManifest().ID
		res, err := mutator.RefreshSubscribeProgress(r.Context(), pluginID, req)
		if err != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件触发订阅进度重算失败", map[string]any{
				"plugin_id":    pluginID,
				"action":       "refresh_progress",
				"subscribe_id": req.SubscribeID,
				"error":        sanitizeBridgeErrorText(err.Error()),
			})
			writeSubscribeMutationBridgeError(w, err)
			return
		}
		if res == nil {
			res = &pluginsdk.SubscribeMutationResponse{Success: true}
		} else if res.Subscribe != nil {
			clean := sanitizePluginSubscribeItem(*res.Subscribe)
			cp := *res
			cp.Subscribe = &clean
			res = &cp
		}
		auditFields := map[string]any{
			"plugin_id":    pluginID,
			"action":       "refresh_progress",
			"subscribe_id": req.SubscribeID,
			"archived":     res.Archived,
		}
		if res.Subscribe != nil {
			auditFields["state"] = res.Subscribe.State
			auditFields["best_version_satisfied"] = res.Subscribe.BestVersionSatisfied
			if res.Subscribe.LackEpisode != nil {
				auditFields["lack_episode"] = *res.Subscribe.LackEpisode
			}
			auditFields["completed_count"] = len(res.Subscribe.CompletedEpisodes)
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件触发订阅进度重算完成", auditFields)
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// 高层受控已入库集数回填（宿主校验集数合法性并重算完成态与缺集，需 subscribe:write + 审计日志）
	mux.HandleFunc("/host/v1/subscribes/backfill-episodes", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		mutator, ok := m.caps.Subscribes.(SubscribeMutationGateway)
		if !ok || mutator == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
			return
		}
		var req pluginsdk.BackfillSubscribeEpisodesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		if req.SubscribeID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "subscribe_id 必须为正整数"})
			return
		}
		req.VersionID = strings.TrimSpace(req.VersionID)
		pluginID := mp.getManifest().ID
		res, err := mutator.BackfillSubscribeEpisodes(r.Context(), pluginID, req)
		if err != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件受控回填订阅集数失败", map[string]any{
				"plugin_id":           pluginID,
				"action":              "backfill_episodes",
				"subscribe_id":        req.SubscribeID,
				"episodes":            req.Episodes,
				"version_id":          req.VersionID,
				"mark_best_satisfied": req.MarkBestSatisfied,
				"error":               sanitizeBridgeErrorText(err.Error()),
			})
			writeSubscribeMutationBridgeError(w, err)
			return
		}
		if res == nil {
			res = &pluginsdk.SubscribeMutationResponse{Success: true}
		} else if res.Subscribe != nil {
			clean := sanitizePluginSubscribeItem(*res.Subscribe)
			cp := *res
			cp.Subscribe = &clean
			res = &cp
		}
		auditFields := map[string]any{
			"plugin_id":           pluginID,
			"action":              "backfill_episodes",
			"subscribe_id":        req.SubscribeID,
			"episodes":            req.Episodes,
			"version_id":          req.VersionID,
			"mark_best_satisfied": req.MarkBestSatisfied,
		}
		if res.Subscribe != nil {
			auditFields["state"] = res.Subscribe.State
			auditFields["best_version_satisfied"] = res.Subscribe.BestVersionSatisfied
			if res.Subscribe.LackEpisode != nil {
				auditFields["lack_episode"] = *res.Subscribe.LackEpisode
			}
			auditFields["completed_count"] = len(res.Subscribe.CompletedEpisodes)
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件受控回填订阅集数完成", auditFields)
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// 高层受控已完成集数回退（持 SubLock 移除已完成集号、同步清理受影响集洗版态并重算缺集，需 subscribe:write + 审计日志）
	mux.HandleFunc("/host/v1/subscribes/rollback-episodes", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		roller, ok := m.caps.Subscribes.(SubscribeEpisodeRollbackGateway)
		if !ok || roller == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
			return
		}
		var req pluginsdk.RollbackSubscribeEpisodesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		if req.SubscribeID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "subscribe_id 必须为正整数"})
			return
		}
		req.VersionID = strings.TrimSpace(req.VersionID)
		pluginID := mp.getManifest().ID
		res, err := roller.RollbackSubscribeEpisodes(r.Context(), pluginID, req)
		if err != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件受控回退订阅已完成集数失败", map[string]any{
				"plugin_id":    pluginID,
				"action":       "rollback_episodes",
				"subscribe_id": req.SubscribeID,
				"episodes":     req.Episodes,
				"version_id":   req.VersionID,
				"error":        sanitizeBridgeErrorText(err.Error()),
			})
			writeSubscribeMutationBridgeError(w, err)
			return
		}
		if res == nil {
			res = &pluginsdk.RollbackSubscribeEpisodesResponse{Success: true}
		} else if res.Subscribe != nil {
			clean := sanitizePluginSubscribeItem(*res.Subscribe)
			cp := *res
			cp.Subscribe = &clean
			res = &cp
		}
		auditFields := map[string]any{
			"plugin_id":        pluginID,
			"action":           "rollback_episodes",
			"subscribe_id":     req.SubscribeID,
			"episodes":         req.Episodes,
			"version_id":       req.VersionID,
			"changed":          res.Changed,
			"removed_episodes": res.RemovedEpisodes,
		}
		if res.Subscribe != nil {
			auditFields["state"] = res.Subscribe.State
			auditFields["best_version_satisfied"] = res.Subscribe.BestVersionSatisfied
			if res.Subscribe.LackEpisode != nil {
				auditFields["lack_episode"] = *res.Subscribe.LackEpisode
			}
			auditFields["completed_count"] = len(res.Subscribe.CompletedEpisodes)
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件受控回退订阅已完成集数完成", auditFields)
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// 高层受控洗版达标与优先级回滚（由宿主内部维护 EncodePriority 与状态机，需 subscribe:write + 审计日志）
	mux.HandleFunc("/host/v1/subscribes/best-version", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		mutator, ok := m.caps.Subscribes.(SubscribeMutationGateway)
		if !ok || mutator == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrSubscribeUnavailable.Error()})
			return
		}
		var req pluginsdk.MutateSubscribeBestVersionRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + err.Error()})
			return
		}
		if req.SubscribeID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "subscribe_id 必须为正整数"})
			return
		}
		req.Action = strings.ToLower(strings.TrimSpace(req.Action))
		req.VersionID = strings.TrimSpace(req.VersionID)
		switch req.Action {
		case pluginsdk.SubscribeBestVersionActionMarkSatisfied, pluginsdk.SubscribeBestVersionActionRollback:
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "action 仅支持 mark_satisfied 或 rollback",
			})
			return
		}
		pluginID := mp.getManifest().ID
		res, err := mutator.MutateSubscribeBestVersion(r.Context(), pluginID, req)
		if err != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件执行受控洗版状态变更失败", map[string]any{
				"plugin_id":           pluginID,
				"action":              req.Action,
				"subscribe_id":        req.SubscribeID,
				"episodes":            req.Episodes,
				"version_id":          req.VersionID,
				"archive_if_complete": req.ArchiveIfComplete,
				"error":               sanitizeBridgeErrorText(err.Error()),
			})
			writeSubscribeMutationBridgeError(w, err)
			return
		}
		if res == nil {
			res = &pluginsdk.SubscribeMutationResponse{Success: true}
		} else if res.Subscribe != nil {
			clean := sanitizePluginSubscribeItem(*res.Subscribe)
			cp := *res
			cp.Subscribe = &clean
			res = &cp
		}
		auditFields := map[string]any{
			"plugin_id":           pluginID,
			"action":              req.Action,
			"subscribe_id":        req.SubscribeID,
			"episodes":            req.Episodes,
			"version_id":          req.VersionID,
			"archive_if_complete": req.ArchiveIfComplete,
			"archived":            res.Archived,
		}
		if res.Subscribe != nil {
			auditFields["state"] = res.Subscribe.State
			auditFields["best_version_satisfied"] = res.Subscribe.BestVersionSatisfied
			auditFields["best_version_satisfied_episodes"] = res.Subscribe.BestVersionSatisfiedEpisodes
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件执行受控洗版状态变更完成", auditFields)
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/exists", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.LibraryExists == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.MediaLibraryExistsResponse{})
			return
		}
		var req pluginsdk.MediaLibraryExistsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.LibraryExists.CheckMediaLibraryExists(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 8. 通知与事件发布 ====================
	mux.HandleFunc("/host/v1/notify/send", withAuth(pluginsdk.PermNotifySend, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if m.caps.Notify == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.NotifySendResponse{Success: false, Message: "通知网关未配置"})
			return
		}
		var req pluginsdk.NotifyMessageRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 12<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		sendCtx := r.Context()
		skipDispatch := false
		authorizedCommandReply := false
		// 若调用插件自身订阅了 notice.message，跳过 OnDispatch 防止 notice.message <-> notify/send 级联自激循环
		if mp != nil {
			mf := mp.getManifest()
			sendCtx = withNotifyCallerPluginID(sendCtx, mf.ID)
			if mf.SubscribesEvent(pluginsdk.EventNoticeMessage) {
				skipDispatch = true
				sendCtx = withSkipNotifyDispatch(sendCtx)
			}
			if isPluginCommandReplyMType(req.MType) && m.isAuthorizedCommandReply(mf.ID, req.Channel, req.ChatID, req.UserID) {
				authorizedCommandReply = true
				sendCtx = withAuthorizedCommandReply(sendCtx)
			}
		}
		if len(req.TemplateVars) > 0 {
			req.TemplateVars = SanitizeTemplateVars(req.TemplateVars)
		}
		if !skipDispatch && !authorizedCommandReply && len(m.runningEventPlugins(pluginsdk.EventNoticeMessage)) > 0 {
			sendCtx = withExternalNoticeForwarder(sendCtx)
		}
		res, err := m.caps.Notify.SendMessage(sendCtx, req)
		if err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.NotifySendResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/notify/edit", withAuth(pluginsdk.PermNotifySend, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Notify == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: "通知网关未配置"})
			return
		}
		var req pluginsdk.NotifyMessageRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 12<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := m.caps.Notify.EditMessage(r.Context(), req); err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/notify/tg-approvers", withAuth(pluginsdk.PermNotifySend, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Notify == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.CheckTGApproverResponse{Authorized: false})
			return
		}
		var req pluginsdk.CheckTGApproverRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		ok, err := m.caps.Notify.CheckTGApprover(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.CheckTGApproverResponse{Authorized: false})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.CheckTGApproverResponse{Authorized: ok})
	}))

	mux.HandleFunc("/host/v1/events/emit", withAuth(pluginsdk.PermEventEmit, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		var ev pluginsdk.PluginEvent
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&ev); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		rawType := strings.TrimSpace(ev.Type)
		if rawType == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "事件类型不能为空"})
			return
		}
		pid := mp.getManifest().ID
		allowedType, err := m.validatePluginEmitEvent(mp, rawType)
		if err != nil {
			m.logHost("WARN", "plugin:"+pid, "拦截插件越权或非法事件发布", map[string]any{
				"event_type": rawType,
				"reason":     err.Error(),
			})
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
				Success: false,
				Message: err.Error(),
			})
			return
		}
		cleanPayload := sanitizePluginEmitPayload(allowedType, pid, ev.Payload)
		if m.caps.Events != nil {
			m.caps.Events.Publish(r.Context(), domain.EventType(allowedType), cleanPayload)
		}
		m.logHost("DEBUG", "plugin:"+pid, "插件发布事件", map[string]any{"event_type": allowedType})
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	// ==================== 9. 阶段 B：目录与存储受控读写 ====================
	mux.HandleFunc("/host/v1/directories", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		dirs, err := m.listReadablePluginDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"directories": dirs})
	}))

	mux.HandleFunc("/host/v1/storage/list", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		storage := normalizeStorageSlug(r.URL.Query().Get("storage"))
		if storage == "strm" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "不支持 storage=strm，本地 STRM 目录已纳入 storage=local 范围",
			})
			return
		}
		reqPath := strings.TrimSpace(r.URL.Query().Get("path"))

		if storage == "local" {
			realPath, err := m.validateLocalStorageReadPath(r.Context(), reqPath, true)
			if err != nil {
				writeLocalStorageReadError(w, err)
				return
			}
			if m.caps.Storage != nil {
				entries, sErr := m.caps.Storage.ListFiles(r.Context(), storage, realPath)
				if sErr != nil {
					if os.IsNotExist(sErr) {
						writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "目标目录不存在"})
						return
					}
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sErr.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, map[string]any{"entries": m.filterSafeLocalStorageEntries(entries)})
				return
			}
			entries, lErr := m.listLocalDirectorySafe(realPath)
			if lErr != nil {
				if os.IsNotExist(lErr) {
					writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "目标目录不存在"})
					return
				}
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: lErr.Error()})
				return
			}
			writeBridgeJSON(w, http.StatusOK, map[string]any{"entries": entries})
			return
		}

		if err := validateRequestPathSyntax(reqPath); err != nil {
			writeLocalStorageReadError(w, err)
			return
		}
		if m.caps.Storage == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "存储网关未配置"})
			return
		}
		cloudRoots, err := m.collectAllowedCloudRoots(r.Context(), storage, "")
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		cleanCloudPath, err := validateCloudPathInAllowedRoots(reqPath, cloudRoots)
		if err != nil {
			writeBridgePolicyDenied(w, err.Error())
			return
		}
		entries, err := m.caps.Storage.ListFiles(r.Context(), storage, cleanCloudPath)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"entries": entries})
	}))

	mux.HandleFunc("/host/v1/storage/read", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		storage := normalizeStorageSlug(r.URL.Query().Get("storage"))
		if storage == "strm" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "不支持 storage=strm，本地 STRM 目录已纳入 storage=local 范围",
			})
			return
		}
		reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
		pickCode := strings.TrimSpace(r.URL.Query().Get("pick_code"))
		mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
		if mode == "" {
			mode = "stream"
		}

		if storage == "local" {
			realPath, err := m.validateLocalStorageReadPath(r.Context(), reqPath, false)
			if err != nil {
				writeLocalStorageReadError(w, err)
				return
			}
			if m.caps.Storage == nil {
				f, oErr := os.Open(realPath)
				if oErr != nil {
					if os.IsNotExist(oErr) {
						writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "目标文件不存在"})
						return
					}
					writeBridgePolicyDenied(w, oErr.Error())
					return
				}
				defer f.Close()
				st, sErr := f.Stat()
				if sErr != nil || !st.Mode().IsRegular() {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "目标不是普通文件"})
					return
				}
				http.ServeContent(w, r, st.Name(), st.ModTime(), f)
				return
			}
			reqPath = realPath
		} else {
			cloudRoots, err := m.collectAllowedCloudRoots(r.Context(), storage, "")
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			if reqPath == "" {
				writeBridgePolicyDenied(w, "安全拦截：读取云盘文件必须提供已授权媒体库根目录内的路径")
				return
			}
			if err := validateRequestPathSyntax(reqPath); err != nil {
				writeLocalStorageReadError(w, err)
				return
			}
			cleanCloudPath, err := validateCloudPathInAllowedRoots(reqPath, cloudRoots)
			if err != nil {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			reqPath = cleanCloudPath
		}

		if m.caps.Storage == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "存储网关未配置"})
			return
		}
		res, err := m.caps.Storage.OpenRead(r.Context(), StorageReadRequest{
			Storage:     storage,
			Path:        reqPath,
			PickCode:    pickCode,
			Mode:        mode,
			RangeHeader: r.Header.Get("Range"),
		})
		if err != nil {
			if os.IsNotExist(err) {
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "目标文件不存在"})
				return
			}
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未找到目标文件"})
			return
		}
		if res.ShortURL != nil {
			writeBridgeJSON(w, http.StatusOK, res.ShortURL)
			return
		}
		if res.Stream == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "文件流不可用"})
			return
		}
		defer res.Stream.Close()
		if rs, ok := res.Stream.(io.ReadSeeker); ok {
			mod := res.ModTime
			if mod.IsZero() {
				mod = time.Now()
			}
			name := res.Name
			if name == "" {
				name = filepath.Base(reqPath)
			}
			if res.ContentType != "" {
				w.Header().Set("Content-Type", res.ContentType)
			}
			http.ServeContent(w, r, name, mod, rs)
			return
		}
		if res.ContentType != "" {
			w.Header().Set("Content-Type", res.ContentType)
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		if res.ContentRange != "" {
			w.Header().Set("Content-Range", res.ContentRange)
		}
		if res.Size > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(res.Size, 10))
		}
		code := res.StatusCode
		if code == 0 {
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_, _ = io.Copy(w, res.Stream)
	}))

	mux.HandleFunc("/host/v1/storage/write", withAuth(pluginsdk.PermStorageWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		target, storage, destPath, overwrite, data, statusCode, err := parseStorageWritePayload(r)
		if err != nil {
			writeBridgeJSON(w, statusCode, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if int64(len(data)) > MaxStorageWriteBytes {
			writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("写入文件超过 20 MB 上限（实际 %d 字节）", len(data)),
			})
			return
		}

		// 安全约束 1：target 必须显式取值 library_local / strm_dir / cloud
		switch target {
		case pluginsdk.StorageWriteTargetLibraryLocal, pluginsdk.StorageWriteTargetStrmDir, pluginsdk.StorageWriteTargetCloud:
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "target 仅允许 library_local、strm_dir 或 cloud"})
			return
		}

		// 安全约束 2：拒绝路径穿越 ".."、NUL 字节与非绝对路径
		if err := rejectUnsafePath(destPath); err != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if !strings.HasPrefix(destPath, "/") {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "写入目标路径必须为绝对路径"})
			return
		}

		// 安全约束 3：严格扩展名白名单校验（仅字幕、封面、NFO）
		ext := strings.ToLower(filepath.Ext(destPath))
		if _, ok := allowedStorageWriteExts[ext]; !ok {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("安全拦截：不允许写入扩展名 %q（仅允许 .srt .ass .ssa .vtt .sup .sub .idx .jpg .png .webp .nfo）", ext),
			})
			return
		}

		// 安全约束 4：本地、STRM 与云盘目录均必须在已配置媒体库根目录之内（防符号链接逃逸与非授权云盘目录覆盖）
		cleanTargetPath := destPath
		if target == pluginsdk.StorageWriteTargetLibraryLocal || target == pluginsdk.StorageWriteTargetStrmDir {
			roots, rErr := m.collectAllowedRoots(r.Context(), target)
			if rErr != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: rErr.Error()})
				return
			}
			validated, vErr := validatePathInAllowedRoots(destPath, roots, false)
			if vErr != nil {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: vErr.Error()})
				return
			}
			cleanTargetPath = validated
		} else if target == pluginsdk.StorageWriteTargetCloud {
			if strings.TrimSpace(storage) == "" {
				storage = "u115"
			} else {
				storage = normalizeStorageSlug(storage)
			}
			if storage == "local" {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "安全拦截：target=cloud 不允许指定 storage=local"})
				return
			}
			cloudRoots, rErr := m.collectAllowedCloudRoots(r.Context(), storage, target)
			if rErr != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: rErr.Error()})
				return
			}
			validated, vErr := validateCloudPathInAllowedRoots(destPath, cloudRoots)
			if vErr != nil {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: vErr.Error()})
				return
			}
			cleanTargetPath = validated
		}

		writeReq := StorageWriteFileRequest{
			Target:    target,
			Storage:   storage,
			Path:      cleanTargetPath,
			Size:      int64(len(data)),
			Overwrite: overwrite,
		}

		if m.caps.Storage != nil {
			res, wErr := m.caps.Storage.WriteFile(r.Context(), writeReq, bytes.NewReader(data))
			if wErr != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: wErr.Error()})
				return
			}
			writeBridgeJSON(w, http.StatusOK, res)
			return
		}

		// 未注入自定义 StorageGateway 时：cloud 不可用，library_local/strm_dir 由宿主直接安全原子写入
		if target == pluginsdk.StorageWriteTargetCloud {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "云端存储写入网关未配置"})
			return
		}
		if !overwrite {
			if _, statErr := os.Stat(cleanTargetPath); statErr == nil {
				writeBridgeJSON(w, http.StatusConflict, pluginsdk.APIResponse{Success: false, Message: "目标文件已存在且未开启 overwrite"})
				return
			}
		}
		if err := os.MkdirAll(filepath.Dir(cleanTargetPath), 0o755); err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := os.WriteFile(cleanTargetPath, data, 0o644); err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.StorageWriteResponse{
			Success: true,
			Path:    cleanTargetPath,
			Target:  target,
			Size:    int64(len(data)),
		})
	}))

	// ==================== 10. 阶段 B：媒体识别 / TMDB 元数据 / 脱敏站点 ====================
	mux.HandleFunc("/host/v1/media/recognize", withAuth(pluginsdk.PermMediaRecognize, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaRecognize == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体识别网关未配置"})
			return
		}
		var req pluginsdk.MediaRecognizeRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.MediaRecognize.Recognize(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/media/scrape/local", withAuth(pluginsdk.PermStorageWrite, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaScrape == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMediaScrapeUnavailable.Error()})
			return
		}
		rawBody, rerr := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if rerr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "读取本地刮削请求体失败"})
			return
		}
		if len(rawBody) > 1<<20 {
			writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{Success: false, Message: "本地刮削请求体超过 1 MiB 上限"})
			return
		}
		if len(bytes.TrimSpace(rawBody)) == 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "本地刮削请求体不能为空"})
			return
		}
		type wireLocalScrapeReq struct {
			pluginsdk.LocalMediaScrapeRequest
			TMDBIDAlt    int    `json:"tmdb_id,omitempty"`
			DoubanIDAlt  string `json:"douban_id,omitempty"`
			BangumiIDAlt int    `json:"bangumi_id,omitempty"`
			MediaTypeAlt string `json:"media_type,omitempty"`
		}
		var wire wireLocalScrapeReq
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		if err := dec.Decode(&wire); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "本地刮削请求参数 JSON 格式或字段类型无效: " + sanitizeBridgeErrorText(err.Error())})
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "本地刮削请求体仅允许包含单个 JSON 对象"})
			return
		}
		req := wire.LocalMediaScrapeRequest
		if req.TMDBID <= 0 && wire.TMDBIDAlt > 0 {
			req.TMDBID = wire.TMDBIDAlt
		}
		if strings.TrimSpace(req.DoubanID) == "" && strings.TrimSpace(wire.DoubanIDAlt) != "" {
			req.DoubanID = strings.TrimSpace(wire.DoubanIDAlt)
		}
		if req.BangumiID <= 0 && wire.BangumiIDAlt > 0 {
			req.BangumiID = wire.BangumiIDAlt
		}
		if strings.TrimSpace(req.TypeName) == "" && strings.TrimSpace(wire.MediaTypeAlt) != "" {
			req.TypeName = strings.TrimSpace(wire.MediaTypeAlt)
		}

		// 规范化并校验请求级覆盖模式 mode（仅允许 "" / missing_only / force_all）
		normMode := strings.ToLower(strings.TrimSpace(req.Mode))
		switch normMode {
		case pluginsdk.LocalScrapeModeDefault, pluginsdk.LocalScrapeModeMissingOnly, pluginsdk.LocalScrapeModeForceAll:
			req.Mode = normMode
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("无效的刮削覆盖模式 mode=%q（仅支持空值、missing_only 或 force_all）", strings.TrimSpace(req.Mode)),
			})
			return
		}
		if req.Season != nil && *req.Season < 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "季号 season 不能为负数"})
			return
		}
		if req.Episode != nil && *req.Episode < 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "集号 episode 不能为负数"})
			return
		}

		realPath, allowedRoots, perr := m.validateLocalScrapePath(r.Context(), req.Path)
		if perr != nil {
			writeLocalStorageReadError(w, perr)
			return
		}
		req.Path = realPath

		pluginID := mp.getManifest().ID
		res, serr := m.caps.MediaScrape.ScrapeLocalMedia(r.Context(), LocalMediaScrapeExecRequest{
			PluginID:     pluginID,
			AllowedRoots: allowedRoots,
			Request:      req,
		})
		if serr != nil {
			m.logHost("WARN", "plugin:"+pluginID, "插件受控本地刮削失败", map[string]any{
				"plugin_id": pluginID,
				"mode":      req.Mode,
				"error":     sanitizeBridgeErrorText(serr.Error()),
			})
			writeLocalMediaScrapeBridgeError(w, serr)
			return
		}
		if res == nil {
			res = &pluginsdk.LocalMediaScrapeResponse{Success: false, Path: realPath, Mode: req.Mode, Message: "本地刮削未返回有效结果"}
		}
		sanitized := sanitizeLocalMediaScrapeResponse(*res)
		m.logHost("INFO", "plugin:"+pluginID, "插件执行受控本地刮削", map[string]any{
			"plugin_id":     pluginID,
			"mode":          req.Mode,
			"success":       sanitized.Success,
			"written_count": len(sanitized.WrittenFiles),
			"skipped_count": len(sanitized.SkippedFiles),
			"warning_count": len(sanitized.Warnings),
		})
		writeBridgeJSON(w, http.StatusOK, sanitized)
	}))

	mux.HandleFunc("/host/v1/media/exists", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaPresence == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.MediaExistsResponse{
				Exists:         false,
				SeasonEpisodes: map[int][]int{},
				LibraryIDs:     []string{},
				Locations:      []pluginsdk.MediaExistsLocation{},
			})
			return
		}
		var req pluginsdk.MediaExistsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.MediaPresence.CheckMediaExists(r.Context(), req)
		if err != nil {
			if errors.Is(err, ErrLibraryQueryFailed) {
				msg := sanitizeMediaExistsErrorText(err.Error())
				writeBridgeJSON(w, http.StatusBadGateway, map[string]any{
					"success":      false,
					"query_failed": true,
					"query_error":  msg,
					"message":      msg,
				})
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeMediaExistsErrorText(err.Error())})
			return
		}
		sanitized := sanitizeMediaExistsResponse(res)
		if req.RaiseOnQueryFailure && sanitized.QueryFailed {
			msg := sanitized.QueryError
			if msg == "" {
				msg = ErrLibraryQueryFailed.Error()
			}
			writeBridgeJSON(w, http.StatusBadGateway, map[string]any{
				"success":      false,
				"query_failed": true,
				"query_error":  msg,
				"message":      msg,
			})
			return
		}
		writeBridgeJSON(w, http.StatusOK, sanitized)
	}))

	mux.HandleFunc("/host/v1/metadata/tmdb/match", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		matcher, ok := m.caps.Metadata.(TMDBMatchGateway)
		if !ok || matcher == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "TMDB 匹配网关未配置"})
			return
		}
		var req pluginsdk.TMDBMatchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "匹配名称不能为空"})
			return
		}
		res, err := matcher.MatchTMDB(r.Context(), req)
		if err != nil {
			writeBridgeMetadataError(w, err)
			return
		}
		if res == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未匹配到 TMDB 条目"})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/tmdb/", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/host/v1/metadata/tmdb/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		// 逐集只读查询：GET /host/v1/metadata/tmdb/tv/{id}/episodes?season=<n>&language=<lang>&episode_group=<group>
		if len(parts) == 3 && strings.EqualFold(strings.TrimSpace(parts[0]), "tv") && strings.EqualFold(strings.TrimSpace(parts[2]), "episodes") {
			tmdbID, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil || tmdbID <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 TMDB ID，必须为正整数"})
				return
			}
			var seasonPtr *int
			if rawSeason := strings.TrimSpace(r.URL.Query().Get("season")); rawSeason != "" {
				s, serr := strconv.Atoi(rawSeason)
				if serr != nil || s < 0 || s > domain.MaxEpisodeRemapNumber {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "season 必须为非负整数"})
					return
				}
				seasonPtr = &s
			}
			episodeGroup, egErr := pluginsdk.ValidateTMDBEpisodeGroup(r.URL.Query().Get("episode_group"))
			if egErr != nil {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: egErr.Error()})
				return
			}
			lang := strings.TrimSpace(r.URL.Query().Get("language"))
			var res *pluginsdk.TMDBTVEpisodesResponse
			if episodeGroup != "" {
				egGW, ok := m.caps.Metadata.(TMDBEpisodeGroupGateway)
				if !ok || egGW == nil {
					writeBridgeJSON(w, http.StatusNotImplemented, pluginsdk.APIResponse{Success: false, Message: "当前宿主未装配 TMDB 剧集组查询网关"})
					return
				}
				res, err = egGW.GetTMDBTVEpisodesWithGroup(r.Context(), tmdbID, seasonPtr, lang, episodeGroup)
			} else {
				epGW, ok := m.caps.Metadata.(TMDBEpisodesGateway)
				if !ok || epGW == nil {
					writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMetadataUnavailable.Error()})
					return
				}
				res, err = epGW.GetTMDBTVEpisodes(r.Context(), tmdbID, seasonPtr, lang)
			}
			if err != nil {
				switch {
				case errors.Is(err, ErrMetadataNotFound):
					writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrMetadataNotFound.Error()})
				case errors.Is(err, ErrMetadataUnavailable):
					writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMetadataUnavailable.Error()})
				default:
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
				}
				return
			}
			if res == nil {
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrMetadataNotFound.Error()})
				return
			}
			out := *res
			if out.Seasons == nil {
				out.Seasons = []pluginsdk.TMDBSeasonEpisodes{}
			}
			if out.Episodes == nil {
				out.Episodes = []pluginsdk.TMDBEpisodeItem{}
			}
			if len(out.PartialErrors) > 0 {
				sanitizedPartial := make(map[string]string, len(out.PartialErrors))
				for k, v := range out.PartialErrors {
					sanitizedPartial[k] = sanitizeBridgeErrorText(v)
				}
				out.PartialErrors = sanitizedPartial
			}
			writeBridgeJSON(w, http.StatusOK, &out)
			return
		}

		if m.caps.Metadata == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "元数据网关未配置"})
			return
		}
		if len(parts) != 2 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/metadata/tmdb/{movie|tv}/{id} 或 /host/v1/metadata/tmdb/tv/{id}/episodes"})
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
		if mediaType != "movie" && mediaType != "tv" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "TMDB 类型仅支持 movie 或 tv"})
			return
		}
		tmdbID, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || tmdbID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 TMDB ID"})
			return
		}
		lang := strings.TrimSpace(r.URL.Query().Get("language"))
		res, err := m.caps.Metadata.GetTMDB(r.Context(), mediaType, tmdbID, lang)
		if err != nil {
			writeBridgeMetadataError(w, err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/options", withAuth(pluginsdk.PermConfigRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.MetadataOptions == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.MetadataOptionsResponse{
				TargetStorages: []string{"local", "u115", "u139", "guangya", "gdrive"},
			})
			return
		}
		res, err := m.caps.MetadataOptions.GetMetadataOptions(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/search", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		var req pluginsdk.MediaSearchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if req.Season != nil && *req.Season < 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: fmt.Sprintf("元数据查询参数无效: season 不能为负数 (%d)", *req.Season)})
			return
		}

		// 若显式指定了非宿主内置的 source，则按受控动态 MediaSource 路径派发 media.recognize_convert 同步钩子；
		// 宿主内置来源（tmdb/themoviedb/imdb/douban/tvdb/bangumi/anilist）始终由宿主 MediaSearch 处理，严禁被插件劫持。
		if req.Source != "" {
			trimmedSrc := strings.TrimSpace(req.Source)
			if trimmedSrc == "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "元数据查询参数无效: source 不能为空白"})
				return
			}
			if !pluginsdk.IsBuiltinMediaSource(trimmedSrc) {
				if err := pluginsdk.ValidateDynamicMediaSource(req.Source); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
					return
				}
				convCtx := r.Context()
				trace := pluginsdk.ParseMediaConvertTraceHeaders(
					r.Header.Get(pluginsdk.HeaderMediaConvertDepth),
					r.Header.Get(pluginsdk.HeaderMediaConvertTrail),
				)
				if trace.Depth > 0 || len(trace.VisitedSources) > 0 || len(trace.VisitedPlugins) > 0 {
					convCtx = pluginsdk.WithMediaConvertTrace(convCtx, trace)
				}
				if mp != nil {
					convCtx = withMediaConvertCallerPlugin(convCtx, mp.getManifest().ID)
				}
				cand, err := m.InvokeMediaRecognizeConvert(convCtx, pluginsdk.MediaRecognizeConvertRequest{
					Source:       req.Source,
					MediaID:      req.MediaID,
					TargetSource: "tmdb",
					Type:         req.Type,
					Year:         req.Year,
					Season:       req.Season,
				})
				if err != nil {
					writeBridgeMetadataError(w, err)
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.MediaSearchResponse{
					Items: []pluginsdk.MediaCandidate{*cand},
				})
				return
			}
		}

		if m.caps.MediaSearch == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "元数据搜索网关未配置"})
			return
		}
		res, err := m.caps.MediaSearch.SearchMedia(r.Context(), req)
		if err != nil {
			writeBridgeMetadataError(w, err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/net/fetch", withAuth(pluginsdk.PermNetFetch, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.NetFetch == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "外网代发网关未配置"})
			return
		}
		var req pluginsdk.NetFetchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := validateExternalFetchURLOpts(r.Context(), req.URL, req.UseProxy); err != nil {
			writeBridgePolicyDenied(w, err.Error())
			return
		}
		res, err := m.caps.NetFetch.NetFetch(r.Context(), req)
		if err != nil {
			if isSameSiteOrSSRFError(err) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			if errors.Is(err, pluginsdk.ErrResponseTooLarge) {
				writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{
					Success: false,
					Code:    pluginsdk.HostErrorCodeResponseTooLarge,
					Message: err.Error(),
				})
				return
			}
			writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, sanitizeNetFetchResponse(req, res))
	}))

	mux.HandleFunc("/host/v1/metadata/douban/", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		dg, ok := m.caps.Metadata.(DoubanMetadataGateway)
		if !ok || dg == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "豆瓣元数据网关未配置"})
			return
		}
		doubanID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/host/v1/metadata/douban/"), "/")
		if doubanID == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "缺少 douban_id"})
			return
		}
		res, err := dg.GetDouban(r.Context(), doubanID, strings.TrimSpace(r.URL.Query().Get("type")))
		if err != nil {
			writeBridgeMetadataError(w, err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/rss-fetch", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		fg, ok := m.caps.Metadata.(RSSFetchGateway)
		if !ok || fg == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "RSS 抓取网关未配置"})
			return
		}
		var req pluginsdk.RSSFetchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := fg.FetchRSS(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/sites", withAuth(pluginsdk.PermSiteRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Sites == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"sites": []pluginsdk.SiteSummary{}})
			return
		}
		rawSites, err := m.caps.Sites.ListSites(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		// 强类型白名单投影：仅保留脱敏元数据、布尔状态与非敏感流控参数，确保绝不泄露 Cookie/UA/APIKey/Token/Proxy/Passkey/RSS
		clean := make([]pluginsdk.SiteSummary, 0, len(rawSites))
		for _, s := range rawSites {
			clean = append(clean, pluginsdk.SiteSummary{
				ID:            s.ID,
				Name:          s.Name,
				Domain:        s.Domain,
				URL:           SanitizeSiteSummaryURL(s.URL),
				Enabled:       s.Enabled,
				Public:        s.Public,
				RSS:           s.RSS,
				Schema:        s.Schema,
				SupportsAPI:   SchemaSupportsAPI(s.Schema),
				APIURLHost:    SanitizeAPIURLHost(s.APIURLHost),
				HasAPIKey:     s.HasAPIKey,
				HasCookie:     s.HasCookie,
				LimitInterval: max(0, s.LimitInterval),
				LimitCount:    max(0, s.LimitCount),
				LimitSeconds:  max(0, s.LimitSeconds),
			})
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"sites": clean})
	}))

	mux.HandleFunc("/host/v1/sites/user-data", withAuth(pluginsdk.PermSiteUserDataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		provider, ok := m.caps.Sites.(SiteUserDataProvider)
		if !ok || provider == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "站点用户统计网关未配置"})
			return
		}
		rawItems, err := provider.ListSiteUserData(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		clean := sanitizeAndDedupeSiteUserData(rawItems)
		writeBridgeJSON(w, http.StatusOK, pluginsdk.SiteUserDataResponse{
			Ready: len(clean) > 0,
			Items: clean,
		})
	}))

	mux.HandleFunc("/host/v1/sites/user-data/refresh", withAuth(pluginsdk.PermSiteUserDataRefresh, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		refresher, ok := m.caps.Sites.(SiteUserDataRefresher)
		if !ok || refresher == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "站点用户统计刷新网关未配置"})
			return
		}
		var req pluginsdk.SiteUserDataRefreshRequest
		if r.Body != nil {
			rawBody, readErr := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			if readErr != nil {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "读取刷新请求体失败"})
				return
			}
			if trimmed := bytes.TrimSpace(rawBody); len(trimmed) > 0 {
				if err := json.Unmarshal(trimmed, &req); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 JSON 请求体"})
					return
				}
			}
		}
		normSiteIDs, valErr := normalizeRefreshSiteIDs(req.SiteIDs)
		if valErr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: valErr.Error()})
			return
		}
		guard := m.ensureSiteUserDataRefreshGuard()
		res, retryAfterSec, err := guard.Do(r.Context(), normSiteIDs, func(execCtx context.Context) (*pluginsdk.SiteUserDataRefreshResponse, error) {
			return refresher.RefreshSiteUserData(execCtx, normSiteIDs)
		})
		if retryAfterSec > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
			writeBridgeJSON(w, http.StatusTooManyRequests, map[string]any{
				"success":     false,
				"code":        pluginsdk.HostErrorCodeRateLimited,
				"message":     fmt.Sprintf("站点用户数据刷新过于频繁，请在 %d 秒后重试", retryAfterSec),
				"retry_after": retryAfterSec,
			})
			return
		}
		if err != nil {
			var vErr *SiteUserDataRefreshValidationError
			if errors.As(err, &vErr) {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(vErr.Error())})
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, sanitizeSiteUserDataRefreshResponse(res, normSiteIDs))
	}))

	mux.HandleFunc("/host/v1/sites/browse", withAuth(pluginsdk.PermSiteFetch, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		provider, ok := m.caps.Sites.(SiteBrowseProvider)
		if !ok || provider == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "站点浏览网关未配置"})
			return
		}
		var req pluginsdk.SiteBrowseRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if req.SiteID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "site_id 必须为正整数"})
			return
		}
		res, err := provider.BrowseSite(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/sites/fetch", withAuth(pluginsdk.PermSiteFetch, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		provider, ok := m.caps.Sites.(SiteProfileProvider)
		if !ok || provider == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "站点代发网关未配置"})
			return
		}
		var req pluginsdk.SiteFetchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := executeSiteFetch(r.Context(), provider, req)
		if err != nil {
			writeSiteFetchBridgeError(w, err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/sites/fetch-torrent", withAuth(pluginsdk.PermSiteFetch, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		provider, ok := m.caps.Sites.(SiteProfileProvider)
		if !ok || provider == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "站点代发网关未配置"})
			return
		}
		var req pluginsdk.SiteFetchTorrentRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if ticket := strings.TrimSpace(req.DownloadTicket); ticket != "" {
			if strings.TrimSpace(req.DownloadURL) != "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "download_ticket 与 download_url 不能同时提供"})
				return
			}
			resolver, ok := provider.(SiteBrowseDownloadTicketResolver)
			if !ok || resolver == nil {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "宿主不支持站点浏览下载票据"})
				return
			}
			resolved, ok := resolver.ResolveSiteBrowseDownloadTicket(ticket, req.SiteID)
			if !ok {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "下载票据无效或已过期，请重新浏览站点"})
				return
			}
			req.DownloadURL = resolved
			req.DownloadTicket = ""
		}
		res, err := executeSiteFetchTorrent(r.Context(), provider, req)
		if err != nil {
			writeSiteFetchBridgeError(w, err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 10.5. 轻量只读媒体库聚合、文件目标与沙箱安全封面 ====================
	mux.HandleFunc("/host/v1/library/media", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		q := r.URL.Query()
		mediaType := strings.ToLower(strings.TrimSpace(q.Get("type")))
		switch mediaType {
		case "", "movie", "tv", "电影", "电视剧":
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "type 仅支持 movie、tv 或留空"})
			return
		}
		page := 1
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			v, err := strconv.Atoi(rawPage)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			page = v
		}
		pageSize := 30
		if rawSize := strings.TrimSpace(q.Get("page_size")); rawSize != "" {
			v, err := strconv.Atoi(rawSize)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page_size 必须为正整数"})
				return
			}
			if v > 100 {
				v = 100
			}
			pageSize = v
		}
		if m.caps.Library == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.LibraryMediaPage{
				Items:    []pluginsdk.LibraryMediaItem{},
				Total:    0,
				Page:     page,
				PageSize: pageSize,
				HasMore:  false,
				Source:   "unavailable",
			})
			return
		}
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Library.ListLibraryMedia(r.Context(), LibraryRequestContext{
			PluginID:    mp.getManifest().ID,
			AllowedDirs: dirs,
		}, pluginsdk.LibraryMediaQuery{
			Type:     mediaType,
			Query:    strings.TrimSpace(q.Get("query")),
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			if errors.Is(err, ErrLibraryPolicyDenied) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.LibraryMediaPage{
				Items:    []pluginsdk.LibraryMediaItem{},
				Page:     page,
				PageSize: pageSize,
			}
		}
		if res.Items == nil {
			res.Items = []pluginsdk.LibraryMediaItem{}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/library/media/", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		escaped := r.URL.EscapedPath()
		const prefix = "/host/v1/library/media/"
		const suffix = "/targets"
		if !strings.HasPrefix(escaped, prefix) || !strings.HasSuffix(escaped, suffix) {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/library/media/{id}/targets"})
			return
		}
		rawID := strings.TrimSuffix(strings.TrimPrefix(escaped, prefix), suffix)
		mediaID, err := url.PathUnescape(rawID)
		mediaID = strings.TrimSpace(mediaID)
		if err != nil || mediaID == "" || strings.Contains(mediaID, "/") {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 media_id"})
			return
		}
		q := r.URL.Query()
		var seasonPtr *int
		if rawSeason := strings.TrimSpace(q.Get("season")); rawSeason != "" {
			v, perr := strconv.Atoi(rawSeason)
			if perr != nil || v < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "season 必须为非负整数"})
				return
			}
			seasonPtr = &v
		}
		page := 1
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			v, perr := strconv.Atoi(rawPage)
			if perr != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			page = v
		}
		pageSize := 100
		if rawSize := strings.TrimSpace(q.Get("page_size")); rawSize != "" {
			v, perr := strconv.Atoi(rawSize)
			if perr != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page_size 必须为正整数"})
				return
			}
			if v > 200 {
				v = 200
			}
			pageSize = v
		}
		if m.caps.Library == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.LibraryTargetPage{
				MediaID:  mediaID,
				Items:    []pluginsdk.LibraryTargetItem{},
				Total:    0,
				Page:     page,
				PageSize: pageSize,
				HasMore:  false,
			})
			return
		}
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Library.ListLibraryTargets(r.Context(), LibraryRequestContext{
			PluginID:    mp.getManifest().ID,
			AllowedDirs: dirs,
		}, pluginsdk.LibraryTargetQuery{
			MediaID:  mediaID,
			Season:   seasonPtr,
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			if errors.Is(err, ErrLibraryPolicyDenied) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.LibraryTargetPage{
				MediaID:  mediaID,
				Items:    []pluginsdk.LibraryTargetItem{},
				Page:     page,
				PageSize: pageSize,
			}
		}
		if res.Items == nil {
			res.Items = []pluginsdk.LibraryTargetItem{}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/library/artwork/resolve", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		var req pluginsdk.ResolveLibraryArtworkRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if m.caps.Library == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.ResolveLibraryArtworkResponse{URL: ""})
			return
		}
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Library.ResolveLibraryArtwork(r.Context(), LibraryRequestContext{
			PluginID:    mp.getManifest().ID,
			AllowedDirs: dirs,
		}, req)
		if err != nil {
			if errors.Is(err, ErrLibraryPolicyDenied) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 11. 阶段 B：跨插件 RPC（exports 白名单 + 深度上限 4 + 30s 超时） ====================
	mux.HandleFunc("/host/v1/plugins/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/host/v1/plugins/")
		idx := strings.Index(rest, "/call/")
		if idx <= 0 {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/plugins/{target}/call/{action}"})
			return
		}
		targetRaw := rest[:idx]
		actionRaw := rest[idx+len("/call/"):]
		targetID, err := url.PathUnescape(targetRaw)
		if err != nil || strings.TrimSpace(targetID) == "" || strings.TrimSpace(actionRaw) == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "缺少目标插件 ID 或动作名称"})
			return
		}

		reqPerm := pluginsdk.PluginCallPermission(targetID)
		withAuth(reqPerm, func(w http.ResponseWriter, r *http.Request, caller *managedPlugin) {
			callerID := caller.getManifest().ID

			// 调用深度上限 4 守卫（防循环递归炸毁进程池）
			curDepth := 0
			if rawDepth := strings.TrimSpace(r.Header.Get(pluginsdk.HeaderCallDepth)); rawDepth != "" {
				if d, convErr := strconv.Atoi(rawDepth); convErr == nil && d > 0 {
					curDepth = d
				}
			}
			nextDepth := curDepth + 1
			if nextDepth > MaxCrossPluginCallDepth {
				m.logHost("WARN", "plugin:"+callerID, "拦截超深度跨插件 RPC 调用", map[string]any{
					"target": targetID,
					"action": actionRaw,
					"depth":  nextDepth,
				})
				writeBridgeJSON(w, http.StatusTooManyRequests, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("跨插件调用深度超过上限 (%d)", MaxCrossPluginCallDepth),
				})
				return
			}

			targetMP := m.findPlugin(targetID)
			if targetMP == nil {
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "目标插件不存在: " + targetID})
				return
			}
			targetManifest := targetMP.getManifest()
			if !targetManifest.HasExport(actionRaw) {
				m.logHost("WARN", "plugin:"+callerID, "拦截未导出的跨插件动作调用", map[string]any{
					"target": targetManifest.ID,
					"action": actionRaw,
				})
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("目标插件 %s 未在 exports 中导出动作: %s", targetManifest.ID, actionRaw),
				})
				return
			}

			body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
			if err != nil {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}

			callCtx, cancel := context.WithTimeout(r.Context(), CrossPluginCallTimeout)
			defer cancel()
			callCtx = WithActionContext(callCtx, ActionContext{
				Actor:        "plugin:" + callerID,
				Role:         "plugin",
				CallerPlugin: callerID,
				CallDepth:    nextDepth,
				TraceID:      r.Header.Get(pluginsdk.HeaderTraceID),
			})

			status, respBody, ct, callErr := m.InvokeAction(callCtx, targetManifest.ID, "/"+strings.TrimPrefix(actionRaw, "/"), http.MethodPost, body, nil)
			if callErr != nil {
				writeBridgeJSON(w, status, pluginsdk.APIResponse{Success: false, Message: callErr.Error()})
				return
			}
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(status)
			_, _ = w.Write(respBody)
		})(w, r)
	})

	// ==================== 年度报告三源只读统计能力桥（MoviePilot / Emby / Plex） ====================
	mux.HandleFunc("/host/v1/stats/mediaservers", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 GET"})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": []pluginsdk.AnnualMediaServerOverview{}})
			return
		}
		servers, err := m.caps.AnnualStats.ListAnnualMediaServers(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": servers})
	}))

	mux.HandleFunc("/host/v1/stats/mp-annual", withAuth("", func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 POST"})
			return
		}
		manifest := mp.getManifest()
		hasPerm := func(perm string) bool {
			return manifest.HasPermission(perm) && m.isPermissionGranted(mp, perm)
		}
		scope := MPAnnualBridgeScope{
			AllowTransfer:    hasPerm(pluginsdk.PermTransferRead),
			AllowSubscribe:   hasPerm(pluginsdk.PermSubscribeRead),
			AllowSite:        hasPerm(pluginsdk.PermSiteRead),
			AllowMediaServer: hasPerm(pluginsdk.PermMediaServerRead),
		}
		if !scope.AllowTransfer && !scope.AllowSubscribe && !scope.AllowSite {
			w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
				Success: false,
				Message: "插件至少需声明并获授 transfer:read、subscribe:read 或 site:read 之一方可调用 /host/v1/stats/mp-annual",
			})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "年度统计网关未配置"})
			return
		}
		var q pluginsdk.MPAnnualStatsQuery
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&q); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.AnnualStats.GetMPAnnualStats(r.Context(), q, scope)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/annual", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 POST"})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "年度统计网关未配置"})
			return
		}
		var q pluginsdk.EmbyAnnualStatsQuery
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&q); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.AnnualStats.GetEmbyAnnualStats(r.Context(), q)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/plex/annual", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 POST"})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "年度统计网关未配置"})
			return
		}
		var q pluginsdk.PlexAnnualStatsQuery
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&q); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.AnnualStats.GetPlexAnnualStats(r.Context(), q)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// Phase 2 能力桥路由注册（#8 缺集查询 / #9 订阅 CRUD 与历史 / #10 受控删除 / #11 候选证据）
	m.registerPhase2HostRoutes(mux, withAuth)

	return mux
}

// ---------------- 存储路径安全防线辅助 ----------------

func (m *Manager) listConfiguredDirectories(ctx context.Context) ([]pluginsdk.DirectoryMapping, error) {
	if m.caps.Directories == nil {
		return []pluginsdk.DirectoryMapping{}, nil
	}
	dirs, err := m.caps.Directories.ListDirectories(ctx)
	if err != nil {
		return nil, err
	}
	if dirs == nil {
		return []pluginsdk.DirectoryMapping{}, nil
	}
	return dirs, nil
}

// collectAllowedRoots 按用途收集宿主已配置的本地根目录白名单（供 storage/write 的 library_local / strm_dir
// 使用，保持写目标专用根目录边界不变，同时拒绝根目录 "/" 与不安全路径）。
func (m *Manager) collectAllowedRoots(ctx context.Context, target string) ([]string, error) {
	dirs, err := m.listConfiguredDirectories(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if err := rejectUnsafePath(p); err != nil {
			return
		}
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) || clean == "/" {
			return
		}
		if _, dup := seen[clean]; !dup {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	for _, d := range dirs {
		switch target {
		case pluginsdk.StorageWriteTargetLibraryLocal:
			if d.LibraryStorage == "" || strings.EqualFold(d.LibraryStorage, "local") {
				addRoot(d.LibraryPath)
			}
		case pluginsdk.StorageWriteTargetStrmDir:
			addRoot(d.StrmPath)
		default:
			if d.Storage == "" || strings.EqualFold(d.Storage, "local") {
				addRoot(d.DownloadPath)
			}
			if d.LibraryStorage == "" || strings.EqualFold(d.LibraryStorage, "local") {
				addRoot(d.LibraryPath)
			}
			addRoot(d.StrmPath)
		}
	}
	return roots, nil
}

// normalizeStorageSlug 归一化存储类型标识，消除 u115/115/cloud115、u139/139/cloud139 与 guangya/guangyapan/gy 等别名差异。
func normalizeStorageSlug(storage string) string {
	s := strings.ToLower(strings.TrimSpace(storage))
	switch s {
	case "", "local":
		return "local"
	case "u115", "115", "cloud115":
		return "u115"
	case "u139", "139", "139yun", "cloud139", "mobile139":
		return "u139"
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return "guangya"
	case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
		return "gdrive"
	default:
		return s
	}
}

// collectAllowedCloudRoots 按存储类型与用途收集宿主已配置的云盘根目录白名单：
// - target=""（list/read）：收集对应云盘存储的 DownloadPath 与 LibraryPath；
// - target="cloud"（write）：仅收集对应云盘存储的 LibraryPath，防止写入或覆盖非授权云盘目录。
func (m *Manager) collectAllowedCloudRoots(ctx context.Context, storage, target string) ([]string, error) {
	wantStorage := normalizeStorageSlug(storage)
	if wantStorage == "" || wantStorage == "local" {
		return nil, nil
	}
	dirs, err := m.listConfiguredDirectories(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" || strings.ContainsRune(p, 0) || strings.Contains(p, "\\") || !strings.HasPrefix(p, "/") {
			return
		}
		if err := rejectUnsafePath(p); err != nil {
			return
		}
		clean := path.Clean(p)
		if !strings.HasPrefix(clean, "/") {
			return
		}
		if _, dup := seen[clean]; !dup {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	for _, d := range dirs {
		switch target {
		case pluginsdk.StorageWriteTargetCloud:
			if normalizeStorageSlug(d.LibraryStorage) == wantStorage {
				addRoot(d.LibraryPath)
			}
		default:
			if normalizeStorageSlug(d.Storage) == wantStorage {
				addRoot(d.DownloadPath)
			}
			if normalizeStorageSlug(d.LibraryStorage) == wantStorage {
				addRoot(d.LibraryPath)
			}
		}
	}
	return roots, nil
}

// validateCloudPathInAllowedRoots 校验云盘目标路径必须为规范 POSIX 绝对路径且落在已授权云盘根目录之内。
func validateCloudPathInAllowedRoots(targetPath string, allowedRoots []string) (string, error) {
	if err := rejectUnsafePath(targetPath); err != nil {
		return "", err
	}
	if len(allowedRoots) == 0 {
		return "", errors.New("安全拦截：宿主未配置允许访问的云盘媒体库根目录")
	}
	trimmed := strings.TrimSpace(targetPath)
	if strings.Contains(trimmed, "\\") || !strings.HasPrefix(trimmed, "/") {
		return "", errors.New("安全拦截：云盘路径必须为以 '/' 开头的规范绝对路径")
	}
	cleanTarget := path.Clean(trimmed)
	if !strings.HasPrefix(cleanTarget, "/") {
		return "", errors.New("安全拦截：云盘路径非法")
	}
	for _, root := range allowedRoots {
		if root == "/" {
			return cleanTarget, nil
		}
		if cleanTarget == root || strings.HasPrefix(cleanTarget, root+"/") {
			return cleanTarget, nil
		}
	}
	return "", fmt.Errorf("安全拦截：云盘路径 %q 不在已配置的媒体库根目录范围之内", targetPath)
}

func rejectUnsafePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return errors.New("路径不能为空")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("路径包含非法空字节")
	}
	slash := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return errors.New("安全拦截：路径禁止包含 '..'")
		}
	}
	return nil
}

// validatePathInAllowedRoots 校验 targetPath 必须落在 allowedRoots 中至少一个根目录内，并对符号链接做逃逸检查。
func validatePathInAllowedRoots(targetPath string, allowedRoots []string, mustExist bool) (string, error) {
	if err := rejectUnsafePath(targetPath); err != nil {
		return "", err
	}
	if len(allowedRoots) == 0 {
		return "", errors.New("安全拦截：宿主未配置允许访问的本地媒体库根目录")
	}
	cleanTarget := filepath.Clean(targetPath)
	if !filepath.IsAbs(cleanTarget) {
		return "", errors.New("安全拦截：必须提供绝对路径")
	}

	resolvedTarget, err := resolvePathForRootCheck(cleanTarget, mustExist)
	if err != nil {
		return "", err
	}

	for _, root := range allowedRoots {
		realRoot, rErr := resolvePathForRootCheck(root, false)
		if rErr != nil {
			continue
		}
		rel, relErr := filepath.Rel(realRoot, resolvedTarget)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
			return resolvedTarget, nil
		}
	}
	return "", fmt.Errorf("安全拦截：目标路径 %q 不在已配置的媒体库根目录范围之内", targetPath)
}

var errStorageReadBadRequest = errors.New("存储读取请求参数无效")

func validateRequestPathSyntax(rawPath string) error {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return fmt.Errorf("%w: 路径不能为空", errStorageReadBadRequest)
	}
	if strings.ContainsRune(trimmed, 0) || strings.ContainsAny(trimmed, "\r\n") {
		return fmt.Errorf("%w: 路径包含非法字符", errStorageReadBadRequest)
	}
	slash := strings.ReplaceAll(trimmed, "\\", "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: 路径禁止包含 '..'", ErrStoragePolicyDenied)
		}
	}
	return nil
}

func writeLocalStorageReadError(w http.ResponseWriter, err error) {
	cleanMsg := sanitizePluginReadText(sanitizeBridgeErrorText(err.Error()))
	switch {
	case errors.Is(err, errStorageReadBadRequest):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrStorageNotFound):
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrStoragePolicyDenied):
		writeBridgePolicyDenied(w, cleanMsg)
	default:
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	}
}

// validateLocalStorageReadPath 对 /host/v1/storage/list 与 /host/v1/storage/read 的本地路径执行统一安全校验：
// 1) 无效/空/含控制字符或非绝对路径返回 400 (errStorageReadBadRequest)；
// 2) 路径穿越、空 allowlist（fail-closed）、根目录 "/"、系统/配置/数据库/插件敏感路径、白名单外路径及符号链接逃逸均返回 403 (ErrStoragePolicyDenied)；
// 3) 严格先判白名单与敏感路径、后判磁盘存在性，确保白名单外不存在路径仍返回 403（防 404 存在性探测），白名单内不存在路径返回 404 (ErrStorageNotFound)；
// 4) 存在后复核 EvalSymlinks 真实路径及目录/普通文件类型。
func (m *Manager) validateLocalStorageReadPath(ctx context.Context, rawPath string, expectDir bool) (string, error) {
	if err := validateRequestPathSyntax(rawPath); err != nil {
		return "", err
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(rawPath))
	if !filepath.IsAbs(cleanTarget) {
		return "", fmt.Errorf("%w: 必须提供绝对路径", errStorageReadBadRequest)
	}
	if err := m.isForbiddenLocalStoragePath(cleanTarget); err != nil {
		return "", err
	}

	roots, err := m.collectReadableLocalAllowedRoots(ctx)
	if err != nil {
		return "", err
	}
	if len(roots) == 0 {
		return "", fmt.Errorf("%w: 宿主未配置允许访问的本地目录根目录（fail-closed）", ErrStoragePolicyDenied)
	}

	// 先按最近已存在祖先/符号链接展开并校验白名单与敏感路径，防止通过 404/403 差异探测白名单外路径是否存在
	preResolved, preErr := resolvePathForRootCheck(cleanTarget, false)
	if preErr != nil {
		return "", fmt.Errorf("%w: 解析路径真实位置失败: %v", ErrStoragePolicyDenied, preErr)
	}
	preResolved = filepath.Clean(preResolved)
	if err := m.isForbiddenLocalStoragePath(preResolved); err != nil {
		return "", err
	}
	if !isPathSameOrUnderAnyRoot(preResolved, roots) {
		return "", fmt.Errorf("%w: 目标路径 %q 不在宿主已授权本地根目录范围之内", ErrStoragePolicyDenied, rawPath)
	}

	info, statErr := os.Stat(cleanTarget)
	if statErr != nil {
		if os.IsNotExist(statErr) || errors.Is(statErr, syscall.ENOTDIR) {
			return "", fmt.Errorf("%w: 目标路径不存在", ErrStorageNotFound)
		}
		return "", fmt.Errorf("%w: 无法访问目标路径: %v", ErrStoragePolicyDenied, statErr)
	}

	realPath, evalErr := filepath.EvalSymlinks(cleanTarget)
	if evalErr != nil {
		if os.IsNotExist(evalErr) {
			return "", fmt.Errorf("%w: 目标路径不存在", ErrStorageNotFound)
		}
		return "", fmt.Errorf("%w: 解析真实路径失败: %v", ErrStoragePolicyDenied, evalErr)
	}
	realPath = filepath.Clean(realPath)
	if err := m.isForbiddenLocalStoragePath(realPath); err != nil {
		return "", err
	}
	if !isPathSameOrUnderAnyRoot(realPath, roots) {
		return "", fmt.Errorf("%w: 目标路径 %q 逃逸出已授权本地根目录范围", ErrStoragePolicyDenied, rawPath)
	}

	if expectDir && !info.IsDir() {
		return "", fmt.Errorf("%w: 目标路径不是目录", errStorageReadBadRequest)
	}
	if !expectDir && !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: 目标不是普通文件", errStorageReadBadRequest)
	}
	return realPath, nil
}

// collectLocalScrapeAllowedRoots 收集宿主已配置的本地媒体库与 STRM 根目录白名单（与 storage:write 语义严格一致，
// 自动剔除 "/"、系统敏感目录、宿主配置/数据库/插件目录及符号链接逃逸，且不把只读下载器 save_path 纳入刮削写范围）。
func (m *Manager) collectLocalScrapeAllowedRoots(ctx context.Context) ([]string, error) {
	dirs, err := m.listConfiguredDirectories(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		realRoot, _, ok := m.normalizeAllowedLocalRoot(raw)
		if !ok {
			return
		}
		if _, dup := seen[realRoot]; !dup {
			seen[realRoot] = struct{}{}
			roots = append(roots, realRoot)
		}
	}
	for _, d := range dirs {
		if d.LibraryStorage == "" || strings.EqualFold(strings.TrimSpace(d.LibraryStorage), "local") {
			addRoot(d.LibraryPath)
		}
		addRoot(d.StrmPath)
	}
	return roots, nil
}

// validateLocalScrapePath 对 /host/v1/media/scrape/local 的本地路径执行与 storage/list & storage/write 同源的安全校验：
// 1) 空/含控制字符/NUL 或非绝对路径返回 400；
// 2) ".." 路径穿越、空受控根（fail-closed）、根目录 "/"、系统/配置/数据库/插件敏感路径、受控根目录外路径及符号链接逃逸均返回 403 (policy)；
// 3) 严格先判敏感路径与受控根白名单、后判磁盘存在性，防止借助 404/403 差异探测白名单外路径；
// 4) 允许常规视频/STRM 文件或媒体目录，拒绝 FIFO/Socket/设备等非常规文件。
func (m *Manager) validateLocalScrapePath(ctx context.Context, rawPath string) (string, []string, error) {
	if err := validateRequestPathSyntax(rawPath); err != nil {
		return "", nil, err
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(rawPath))
	if !filepath.IsAbs(cleanTarget) {
		return "", nil, fmt.Errorf("%w: 必须提供绝对路径", errStorageReadBadRequest)
	}
	if err := m.isForbiddenLocalStoragePath(cleanTarget); err != nil {
		return "", nil, err
	}

	roots, err := m.collectLocalScrapeAllowedRoots(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(roots) == 0 {
		return "", nil, fmt.Errorf("%w: 宿主未配置允许刮削的本地媒体库或 STRM 根目录（fail-closed）", ErrStoragePolicyDenied)
	}

	preResolved, preErr := resolvePathForRootCheck(cleanTarget, false)
	if preErr != nil {
		return "", nil, fmt.Errorf("%w: 解析路径真实位置失败: %v", ErrStoragePolicyDenied, preErr)
	}
	preResolved = filepath.Clean(preResolved)
	if err := m.isForbiddenLocalStoragePath(preResolved); err != nil {
		return "", nil, err
	}
	if !isPathSameOrUnderAnyRoot(preResolved, roots) {
		return "", nil, fmt.Errorf("%w: 目标路径 %q 不在宿主已授权本地媒体库或 STRM 根目录范围之内", ErrStoragePolicyDenied, rawPath)
	}

	info, statErr := os.Stat(cleanTarget)
	if statErr != nil {
		if os.IsNotExist(statErr) || errors.Is(statErr, syscall.ENOTDIR) {
			return "", nil, fmt.Errorf("%w: 刮削路径不存在", ErrStorageNotFound)
		}
		return "", nil, fmt.Errorf("%w: 无法访问目标路径: %v", ErrStoragePolicyDenied, statErr)
	}

	realPath, evalErr := filepath.EvalSymlinks(cleanTarget)
	if evalErr != nil {
		if os.IsNotExist(evalErr) {
			return "", nil, fmt.Errorf("%w: 刮削路径不存在", ErrStorageNotFound)
		}
		return "", nil, fmt.Errorf("%w: 解析真实路径失败: %v", ErrStoragePolicyDenied, evalErr)
	}
	realPath = filepath.Clean(realPath)
	if err := m.isForbiddenLocalStoragePath(realPath); err != nil {
		return "", nil, err
	}
	if !isPathSameOrUnderAnyRoot(realPath, roots) {
		return "", nil, fmt.Errorf("%w: 目标路径 %q 逃逸出已授权本地媒体库或 STRM 根目录范围", ErrStoragePolicyDenied, rawPath)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%w: 刮削目标仅支持普通文件或目录", errStorageReadBadRequest)
	}
	return realPath, roots, nil
}

func sanitizeLocalMediaScrapeResponse(res pluginsdk.LocalMediaScrapeResponse) pluginsdk.LocalMediaScrapeResponse {
	res.Message = sanitizeBridgeErrorText(res.Message)
	res.PosterError = sanitizeBridgeErrorText(res.PosterError)
	if len(res.Warnings) > 0 {
		warns := make([]string, len(res.Warnings))
		for i, item := range res.Warnings {
			warns[i] = sanitizeBridgeErrorText(item)
		}
		res.Warnings = warns
	}
	if len(res.Errors) > 0 {
		errs := make([]string, len(res.Errors))
		for i, item := range res.Errors {
			errs[i] = sanitizeBridgeErrorText(item)
		}
		res.Errors = errs
	}
	return res
}

func writeLocalMediaScrapeBridgeError(w http.ResponseWriter, err error) {
	cleanMsg := sanitizeBridgeErrorText(err.Error())
	switch {
	case errors.Is(err, ErrStoragePolicyDenied):
		writeBridgePolicyDenied(w, cleanMsg)
	case errors.Is(err, ErrMediaScrapeBadRequest):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrStorageNotFound):
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrMediaScrapeUnavailable):
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	default:
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	}
}

func (m *Manager) filterSafeLocalStorageEntries(entries []pluginsdk.StorageEntry) []pluginsdk.StorageEntry {
	if len(entries) == 0 {
		return entries
	}
	out := make([]pluginsdk.StorageEntry, 0, len(entries))
	for _, e := range entries {
		if strings.TrimSpace(e.Path) != "" {
			if err := m.isForbiddenLocalStoragePath(e.Path); err != nil {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func resolvePathForRootCheck(p string, mustExist bool) (string, error) {
	clean := filepath.Clean(p)
	if realPath, err := filepath.EvalSymlinks(clean); err == nil {
		return realPath, nil
	} else if mustExist {
		return "", fmt.Errorf("目标路径不存在或不可访问: %w", err)
	}
	// 文件或其多级子目录尚不存在（含悬空符号链接）：沿最近已存在祖先及符号链接展开真实目标，遇循环或超跳 fail-closed 返回错误
	return domain.EvalNearestExistingSymlinks(clean)
}

func (m *Manager) listLocalDirectorySafe(dirPath string) ([]pluginsdk.StorageEntry, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.StorageEntry, 0, len(entries))
	for _, e := range entries {
		info, iErr := e.Info()
		if iErr != nil {
			continue
		}
		// 跳过指向目录外的符号链接条目
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		childPath := filepath.Join(dirPath, e.Name())
		if m != nil && m.isForbiddenLocalStoragePath(childPath) != nil {
			continue
		}
		out = append(out, pluginsdk.StorageEntry{
			Name:    e.Name(),
			Path:    childPath,
			IsDir:   e.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
			Storage: "local",
		})
	}
	return out, nil
}

func parseStorageWritePayload(r *http.Request) (target, storage, destPath string, overwrite bool, data []byte, statusCode int, err error) {
	ct := r.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)
	if strings.EqualFold(mediaType, "multipart/form-data") {
		if r.ContentLength > MaxStorageWriteBytes+(1<<20) {
			return "", "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("上传文件超过 20 MB 上限")
		}
		r.Body = http.MaxBytesReader(nil, r.Body, MaxStorageWriteBytes+(1<<20))
		mr, mErr := r.MultipartReader()
		if mErr != nil {
			return "", "", "", false, nil, http.StatusBadRequest, mErr
		}
		var fileData []byte
		hasFile := false
		for {
			part, pErr := mr.NextPart()
			if errors.Is(pErr, io.EOF) {
				break
			}
			if pErr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(pErr, &maxErr) {
					return "", "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("上传文件超过 20 MB 上限")
				}
				return "", "", "", false, nil, http.StatusBadRequest, pErr
			}
			switch part.FormName() {
			case "target":
				b, _ := io.ReadAll(io.LimitReader(part, 128))
				target = strings.ToLower(strings.TrimSpace(string(b)))
			case "storage":
				b, _ := io.ReadAll(io.LimitReader(part, 128))
				storage = strings.ToLower(strings.TrimSpace(string(b)))
			case "path":
				b, _ := io.ReadAll(io.LimitReader(part, 8192))
				destPath = strings.TrimSpace(string(b))
			case "overwrite":
				b, _ := io.ReadAll(io.LimitReader(part, 32))
				v := strings.TrimSpace(string(b))
				overwrite = strings.EqualFold(v, "true") || v == "1"
			case "file":
				hasFile = true
				raw, rErr := io.ReadAll(io.LimitReader(part, MaxStorageWriteBytes+1))
				if rErr != nil {
					var maxErr *http.MaxBytesError
					if errors.As(rErr, &maxErr) {
						return "", "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("写入文件超过 20 MB 上限")
					}
					return "", "", "", false, nil, http.StatusBadRequest, rErr
				}
				if int64(len(raw)) > MaxStorageWriteBytes {
					return "", "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("写入文件超过 20 MB 上限")
				}
				fileData = raw
			}
			_ = part.Close()
		}
		if !hasFile {
			return "", "", "", false, nil, http.StatusBadRequest, errors.New("缺少 multipart 文件字段 file")
		}
		return target, storage, destPath, overwrite, fileData, http.StatusOK, nil
	}

	// JSON 模式：base64 膨胀约 4/3，超过上限立即返回 413 避免慢解码
	const maxJSONBytes = (MaxStorageWriteBytes*4)/3 + (256 << 10)
	if r.ContentLength > maxJSONBytes {
		return "", "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("写入文件超过 20 MB 上限")
	}
	var req pluginsdk.StorageWriteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxJSONBytes+1)).Decode(&req); err != nil {
		return "", "", "", false, nil, http.StatusBadRequest, err
	}
	raw, dErr := base64.StdEncoding.DecodeString(req.ContentBase64)
	if dErr != nil {
		return "", "", "", false, nil, http.StatusBadRequest, fmt.Errorf("content_base64 解码失败: %w", dErr)
	}
	return strings.ToLower(strings.TrimSpace(req.Target)),
		strings.ToLower(strings.TrimSpace(req.Storage)),
		strings.TrimSpace(req.Path),
		req.Overwrite,
		raw,
		http.StatusOK,
		nil
}

func (m *Manager) authenticateToken(token string) *managedPlugin {
	if token == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for tok, mp := range m.tokenIndex {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(token)) == 1 {
			return mp
		}
	}
	return nil
}

func writeBridgeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeBridgeMetadataError(w http.ResponseWriter, err error) {
	msg := sanitizeBridgeErrorText(err.Error())
	switch {
	case errors.Is(err, ErrMetadataInvalidParam):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: msg})
	case errors.Is(err, ErrMediaConvertRecursion):
		writeBridgeJSON(w, http.StatusTooManyRequests, pluginsdk.APIResponse{Success: false, Message: msg})
	case errors.Is(err, ErrMetadataNotFound):
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: msg})
	case errors.Is(err, ErrMetadataUnavailable):
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: msg})
	default:
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: msg})
	}
}

func writeBridgePolicyDenied(w http.ResponseWriter, msg string) {
	w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonPolicy)
	writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: msg})
}

func writeSiteFetchBridgeError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	var sfe *siteFetchError
	if errors.As(err, &sfe) && sfe.status > 0 {
		status = sfe.status
	}
	if status == http.StatusForbidden {
		writeBridgePolicyDenied(w, err.Error())
		return
	}
	if status == http.StatusTooManyRequests {
		code := pluginsdk.HostErrorCodeRateLimited
		retryAfter := 0
		if sfe != nil {
			if strings.TrimSpace(sfe.code) != "" {
				code = strings.TrimSpace(sfe.code)
			}
			retryAfter = sfe.retryAfterSec
		}
		if retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		}
		writeBridgeJSON(w, http.StatusTooManyRequests, pluginsdk.HostRateLimitErrorResponse{
			Success:    false,
			Code:       code,
			Message:    err.Error(),
			RetryAfter: retryAfter,
		})
		return
	}
	writeBridgeJSON(w, status, pluginsdk.APIResponse{Success: false, Message: err.Error()})
}

var (
	validDownloadContextHashRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	// validTorrentHashRe 严格校验 BitTorrent v1 (40-hex) 与 v2 (64-hex) InfoHash，杜绝 qB "all" 或 "|" 注入。
	validTorrentHashRe = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)
	// reSensitiveKVInText 匹配文本或 URL Query 中夹带的常见敏感凭据参数，强制脱敏为 <key><sep>******。
	reSensitiveKVInText = regexp.MustCompile(`(?i)\b(passkey|authkey|rsskey|api_?key|access_?key|secret_?key|private_?key|access_?token|refresh_?token|auth_?token|csrf_?token|api_?token|token|sign|signature|secret|cookie|password|passwd|pwd|credential|authorization)\s*([=:])\s*([^\s&;,"'<>()\[\]{}]+)`)
	// reURLUserInfoInText 匹配任意 URL 中内嵌的 user:pass@ 凭据并掩码。
	reURLUserInfoInText = regexp.MustCompile(`(?i)(https?|socks5h?)://[^/\s@]+@`)
	// reInlineDownloadURLInText 匹配可能夹带站点私有下载链接（download.php / .torrent / 含敏感查询参数）的 URL。
	reInlineDownloadURLInText = regexp.MustCompile(`(?i)https?://[^\s"'<>()\[\]{}]+`)
	// reDownloaderBridgeURL 匹配下载器桥接错误与警告中的 URL（含 IPv6 字面量主机），避免外泄下载器端点、tracker 或凭据。
	reDownloaderBridgeURL = regexp.MustCompile(`(?i)(?:https?|udp|ftp|socks5h?)://(?:[^\s"'<>()\[\]{}@，。；：、]+@)?(?:\[[0-9a-f:.]+\]|[^\s"'<>()\[\]{}，。；：、]+)[^\s"'<>()\[\]{}，。；：、]*`)
)

// SanitizeDownloadContextText 对下载上下文中的种子标题/副标题文本执行安全脱敏：
// 1. 掩码内嵌的 URL userinfo（user:pass@）；
// 2. 掩码 URL 或纯文本中出现的 passkey/authkey/token/sign/apikey/rsskey/secret/cookie/pwd 等凭据；
// 3. 对疑似私有种子下载链接（download.php / .torrent 或含敏感参数）抹除主机名与路径查询凭据，防止泄露私有站点域名与下载链接。
func SanitizeDownloadContextText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reInlineDownloadURLInText.ReplaceAllStringFunc(s, func(match string) string {
		low := strings.ToLower(match)
		if strings.Contains(low, "download.php") ||
			strings.Contains(low, ".torrent") ||
			reSensitiveKVInText.MatchString(match) ||
			strings.Contains(match, "@") {
			return "[redacted-url]"
		}
		return match
	})
	s = reURLUserInfoInText.ReplaceAllString(s, "$1://******@")
	s = reSensitiveKVInText.ReplaceAllString(s, "$1$2******")
	return s
}

func sanitizeBridgeErrorText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reURLUserInfoInText.ReplaceAllString(s, "$1://******@")
	s = reSensitiveKVInText.ReplaceAllString(s, "$1$2******")
	return s
}

func sanitizeMediaExistsErrorText(raw string) string {
	s := sanitizeTransferFailedReason(raw)
	if s == "" {
		return ""
	}
	if containsLocalAbsPathInConfig(s) {
		s = reTransferReasonSensitivePath.ReplaceAllString(s, "[redacted-path]")
	}
	return s
}

func sanitizeMediaExistsIdentifier(raw string, forbidSpaces bool) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	if forbidSpaces && strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "://") || strings.Contains(s, "..") || strings.ContainsAny(s, `/\?#@`) {
		return ""
	}
	if isPrivateOrLocalSubscribeHost(s) || rePrivateIPForBridge.MatchString(s) || reSubscribeExtraLocalIP.MatchString(s) {
		return ""
	}
	for _, secretKey := range []string{"passkey=", "token=", "cookie=", "apikey=", "api_key=", "secret=", "password="} {
		if strings.Contains(low, secretKey) {
			return ""
		}
	}
	return truncateRunes(s, maxNoticeMetaRunes)
}

// sanitizeMediaExistsResponse 对 /host/v1/media/exists 响应执行二次脱敏与契约规整：
// 绝不泄露本地路径、媒体服务器 URL、内网 IP 或 API Key，且保证 library_ids/locations 未命中为空切片 []。
func sanitizeMediaExistsResponse(in *pluginsdk.MediaExistsResponse) *pluginsdk.MediaExistsResponse {
	out := &pluginsdk.MediaExistsResponse{
		SeasonEpisodes: make(map[int][]int),
		LibraryIDs:     []string{},
		Locations:      []pluginsdk.MediaExistsLocation{},
	}
	if in == nil {
		return out
	}
	out.MovieExists = in.MovieExists
	out.QueriedLive = in.QueriedLive
	out.QueryFailed = in.QueryFailed
	out.QueryError = sanitizeMediaExistsErrorText(in.QueryError)
	for season, eps := range in.SeasonEpisodes {
		if len(eps) > 0 {
			out.SeasonEpisodes[season] = append([]int(nil), eps...)
		}
	}

	libsByServer := make(map[string]map[string]struct{})
	addLoc := func(rawServerID string, rawLibIDs []string) {
		sid := sanitizeMediaExistsIdentifier(rawServerID, false)
		if sid == "" || len(rawLibIDs) == 0 {
			return
		}
		set := libsByServer[sid]
		for _, rawLib := range rawLibIDs {
			lid := sanitizeMediaExistsIdentifier(rawLib, true)
			if lid == "" {
				continue
			}
			if set == nil {
				set = make(map[string]struct{})
				libsByServer[sid] = set
			}
			set[lid] = struct{}{}
		}
	}
	for _, loc := range in.Locations {
		addLoc(loc.ServerID, loc.LibraryIDs)
	}
	if len(libsByServer) == 0 && in.ServerID != "" && len(in.LibraryIDs) > 0 {
		addLoc(in.ServerID, in.LibraryIDs)
	}

	if len(libsByServer) > 0 {
		serverIDs := make([]string, 0, len(libsByServer))
		for sid := range libsByServer {
			serverIDs = append(serverIDs, sid)
		}
		sort.Strings(serverIDs)
		out.Locations = make([]pluginsdk.MediaExistsLocation, 0, len(serverIDs))
		for _, sid := range serverIDs {
			libSet := libsByServer[sid]
			libs := make([]string, 0, len(libSet))
			for lid := range libSet {
				libs = append(libs, lid)
			}
			sort.Strings(libs)
			out.Locations = append(out.Locations, pluginsdk.MediaExistsLocation{
				ServerID:   sid,
				LibraryIDs: libs,
			})
		}
		out.ServerID = out.Locations[0].ServerID
		out.LibraryIDs = append([]string(nil), out.Locations[0].LibraryIDs...)
	}

	out.Exists = in.Exists || out.MovieExists || len(out.SeasonEpisodes) > 0 || len(out.Locations) > 0
	return out
}

// SanitizeDownloaderBridgeError 对下载器桥响应与错误文本做增强脱敏，
// 剥离原始堆栈并清除 URL（含下载器端点/tracker/announce/.torrent）、内网/本机 IP、敏感路径及 Cookie/Authorization/passkey/token/userinfo，防止凭据与内网拓扑外泄。
func SanitizeDownloaderBridgeError(raw string) string {
	s := stripTransferErrorStackTrace(raw)
	if s == "" {
		return ""
	}
	s = reTransferReasonCookie.ReplaceAllString(s, "${1}${2} ******")
	s = reAuthHeaderSchemeForBridge.ReplaceAllString(s, "${1}******")
	s = reBearerTokenForBridge.ReplaceAllString(s, "Bearer ******")
	s = reTransferReasonBasic.ReplaceAllString(s, "Basic ******")
	s = reDownloaderBridgeURL.ReplaceAllString(s, "[redacted-url]")
	s = sanitizeBridgeErrorText(s)
	s = rePrivateIPForBridge.ReplaceAllString(s, "[redacted-ip]")
	s = reSubscribeExtraLocalIP.ReplaceAllString(s, "[redacted-ip]")
	s = reTransferReasonSensitivePath.ReplaceAllString(s, "[redacted-path]")
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

func sanitizeDownloaderBridgeError(raw string) string {
	return SanitizeDownloaderBridgeError(raw)
}

func isValidTrackerScheme(scheme string) bool {
	if scheme == "" {
		return false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func formatValidatedTrackerHost(hostname, port string, hasScheme bool) string {
	h := strings.ToLower(strings.TrimSpace(hostname))
	if h == "" || strings.ContainsAny(h, " \t\r\n@?/#=*[]\\") {
		return ""
	}
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return ""
		}
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		if addr.Is6() {
			if port != "" {
				return net.JoinHostPort(h, port)
			}
			return "[" + h + "]"
		}
		if port != "" {
			return h + ":" + port
		}
		return h
	}
	if strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return ""
	}
	if !hasScheme && !strings.Contains(h, ".") && h != "localhost" {
		return ""
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
		if !ok {
			return ""
		}
	}
	if port != "" {
		return h + ":" + port
	}
	return h
}

// SanitizePluginTrackerURL 对暴露给低风险 downloader:read 插件的 tracker 地址做安全脱敏：
// 仅保留 scheme://host[:port]（无 scheme 的合法裸主机则仅保留 host[:port]），彻底剥离 userinfo、path（可能含内嵌 passkey）、query（passkey/authkey/token 等）与 fragment；
// 解析失败、无有效主机、端口非法或伪条目（如 ** [DHT]）时 Fail-Closed 返回空字符串，严禁外泄 PT announce 凭据。
func SanitizePluginTrackerURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "** [") {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' {
			return ""
		}
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if !isValidTrackerScheme(scheme) || strings.TrimSpace(u.Host) == "" {
			return ""
		}
		if strings.ContainsAny(u.Host, " \t\r\n@?/#") {
			return ""
		}
		normHost := formatValidatedTrackerHost(u.Hostname(), u.Port(), true)
		if normHost == "" {
			return ""
		}
		return scheme + "://" + normHost
	}
	// 无 scheme 时按 host[:port][/path][?query] 尝试剥离，仅返回合法 host[:port]
	if strings.HasPrefix(s, ":") {
		return ""
	}
	u, err := url.Parse("http://" + s)
	if err != nil || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	if strings.ContainsAny(u.Host, " \t\r\n@?/#") {
		return ""
	}
	return formatValidatedTrackerHost(u.Hostname(), u.Port(), false)
}

// SanitizePluginTrackerURLs 对 tracker URL 列表执行统一严格脱敏、去重并保持原始顺序；
// 非法或无法解析出有效主机的条目一律丢弃，结果为空时返回 nil（匹配 JSON omitempty）。
func SanitizePluginTrackerURLs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		clean := SanitizePluginTrackerURL(item)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractSnapshotRawTrackers(row map[string]any) []string {
	var raw []string
	if v, exists := row["trackers"]; exists && v != nil {
		switch x := v.(type) {
		case []string:
			raw = append(raw, x...)
		case []any:
			for _, elem := range x {
				if s, ok := elem.(string); ok {
					raw = append(raw, s)
				}
			}
		case string:
			raw = append(raw, x)
		}
	}
	if tr, ok := row["tracker"].(string); ok && strings.TrimSpace(tr) != "" {
		raw = append(raw, tr)
	}
	return raw
}

// sanitizePluginDownloaderSnapshots 对 /host/v1/downloaders 返回的下载器快照执行出站脱敏，
// 确保所有路径（含自定义/mock DownloaderGateway）均不会向低风险插件外泄 tracker passkey/authkey/token，
// 同时完整保留 infohash_v1 / infohash_v2 / raw_state / completed / queue_waiting / trackers 等非敏感运行态字段。
func sanitizePluginDownloaderSnapshots(list []pluginsdk.DownloaderSnapshot) []pluginsdk.DownloaderSnapshot {
	if len(list) == 0 {
		return list
	}
	out := make([]pluginsdk.DownloaderSnapshot, len(list))
	for i, snap := range list {
		cp := snap
		if cp.Error != "" {
			cp.Error = sanitizeDownloaderBridgeError(cp.Error)
		}
		if len(snap.Torrents) > 0 {
			torrents := make([]map[string]any, len(snap.Torrents))
			for j, row := range snap.Torrents {
				if row == nil {
					continue
				}
				m := make(map[string]any, len(row))
				for k, v := range row {
					m[k] = v
				}
				for _, hashKey := range []string{"infohash_v1", "infohash_v2"} {
					if hv, ok := m[hashKey].(string); ok {
						if norm := strings.ToLower(strings.TrimSpace(hv)); norm != "" {
							m[hashKey] = norm
						} else {
							delete(m, hashKey)
						}
					}
				}
				if rs, ok := m["raw_state"].(string); ok {
					m["raw_state"] = strings.TrimSpace(rs)
				}
				cleanTrackers := SanitizePluginTrackerURLs(extractSnapshotRawTrackers(m))
				cleanTracker := ""
				if tr, ok := m["tracker"].(string); ok {
					cleanTracker = SanitizePluginTrackerURL(tr)
				}
				if cleanTracker == "" && len(cleanTrackers) > 0 {
					cleanTracker = cleanTrackers[0]
				}
				if _, hadTracker := m["tracker"]; hadTracker || cleanTracker != "" {
					m["tracker"] = cleanTracker
				}
				if len(cleanTrackers) > 0 {
					m["trackers"] = cleanTrackers
				} else {
					delete(m, "trackers")
				}
				if msg, ok := m["tracker_msg"].(string); ok && msg != "" {
					m["tracker_msg"] = sanitizeDownloaderBridgeError(msg)
				}
				if errStr, ok := m["error_string"].(string); ok && errStr != "" {
					m["error_string"] = sanitizeDownloaderBridgeError(errStr)
				}
				torrents[j] = m
			}
			cp.Torrents = torrents
		}
		out[i] = cp
	}
	return out
}

func sanitizeSingleTorrentHash(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	if !validTorrentHashRe.MatchString(h) {
		return "", errors.New("hash 必须为合法的 40 位或 64 位十六进制种子哈希")
	}
	return strings.ToLower(h), nil
}

func sanitizeDownloaderHashes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("hashes 不能为空")
	}
	seen := make(map[string]struct{}, min(len(raw), MaxDownloaderControlHashes))
	out := make([]string, 0, min(len(raw), MaxDownloaderControlHashes))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if !validTorrentHashRe.MatchString(trimmed) {
			return nil, fmt.Errorf("包含非法的种子 hash（仅允许 40 位或 64 位十六进制）")
		}
		low := strings.ToLower(trimmed)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, low)
		if len(out) > MaxDownloaderControlHashes {
			return nil, fmt.Errorf("单次请求 hashes 数量超过上限 (%d)", MaxDownloaderControlHashes)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("hashes 不能为空")
	}
	return out, nil
}

// sanitizeDownloaderTags 对桥层接收的下载器标签执行通用安全过滤：
// 仅去首尾空白、丢弃空串与包含控制字符（\x00/\r/\n）的项，并按区分大小写的精确字符串去重；
// 不在桥层按逗号拆分，逗号协议编码与拆分下沉到 qBittorrent 驱动层处理。
func sanitizeDownloaderTags(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		tag := strings.TrimSpace(item)
		if tag == "" || strings.ContainsAny(tag, "\x00\r\n") {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func sanitizeDownloaderTagInventoryList(raw []string) []string {
	if len(raw) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		tag := strings.TrimSpace(item)
		if tag == "" || hasControlChar(tag) {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	sort.Strings(out)
	return out
}

func validateDownloaderDeleteTags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("tags 不能为空")
	}
	if len(raw) > MaxDownloaderDeleteTags {
		return nil, fmt.Errorf("单次删除标签数量超过上限 (%d)", MaxDownloaderDeleteTags)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if hasControlChar(item) {
			return nil, errors.New("标签包含非法控制字符")
		}
		tag := strings.TrimSpace(item)
		if tag == "" {
			return nil, errors.New("tags 不能包含空标签")
		}
		if strings.Contains(tag, ",") {
			return nil, errors.New("标签不能包含逗号")
		}
		if utf8.RuneCountInString(tag) > MaxDownloaderTagLength {
			return nil, fmt.Errorf("单个标签长度超过上限 (%d)", MaxDownloaderTagLength)
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil, errors.New("tags 不能为空")
	}
	return out, nil
}

func sanitizeSyncChangeHashList(raw []string, limit int) ([]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		h := strings.ToLower(strings.TrimSpace(item))
		if h == "" || hasControlChar(h) || !validTorrentHashRe.MatchString(h) {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	sort.Strings(out)
	truncated := false
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		truncated = true
	}
	return out, truncated
}

func sanitizeTorrentFileName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	name = strings.ReplaceAll(name, `\`, "/")
	name = filepath.Base(name)
	if name == "." || name == "/" || name == ".." || strings.ContainsAny(name, "\x00\r\n") {
		return ""
	}
	return name
}

func decodePluginTorrentBase64(raw string) ([]byte, int, error) {
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, raw)
	if compact == "" {
		return nil, http.StatusBadRequest, errors.New("torrent_base64 不能为空")
	}
	maxEncodedLen := base64.StdEncoding.EncodedLen(MaxPluginTorrentBytes) + 4
	if len(compact) > maxEncodedLen {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("torrent_base64 超过最大允许体积 (%d MB)", MaxPluginTorrentBytes>>20)
	}
	decoded, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(compact)
		if err != nil {
			return nil, http.StatusBadRequest, errors.New("torrent_base64 解码失败：无效的 Base64 编码")
		}
	}
	if len(decoded) == 0 {
		return nil, http.StatusBadRequest, errors.New("torrent_base64 解码结果为空")
	}
	if len(decoded) > MaxPluginTorrentBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("种子文件超过最大允许体积 (%d MB)", MaxPluginTorrentBytes>>20)
	}
	return decoded, http.StatusOK, nil
}

func (m *Manager) validateDownloaderSavePathForGateway(ctrl DownloaderControlGateway, raw string) (string, int, string) {
	if aware, ok := ctrl.(DownloaderAwareSavePathValidator); ok && aware != nil && aware.ValidatesDownloaderSavePath() {
		return m.validateDownloaderSavePathBaseline(raw)
	}
	return m.validateDownloaderSavePath(raw)
}

func (m *Manager) validateDownloaderSavePathBaseline(raw string) (string, int, string) {
	sp := strings.TrimSpace(raw)
	if sp == "" {
		return "", http.StatusOK, ""
	}
	var opts domain.DownloaderHardGuardOptions
	if cd := strings.TrimSpace(m.cfg.ConfigDir); cd != "" {
		opts.ExactBlockedDirs = append(opts.ExactBlockedDirs, cd)
		opts.BlockedSubtrees = append(opts.BlockedSubtrees, filepath.Join(cd, "plugins"))
		opts.BlockedFiles = append(opts.BlockedFiles,
			filepath.Join(cd, "app.env"),
			filepath.Join(cd, ".secret_key"),
		)
	}
	if pd := strings.TrimSpace(m.cfg.PluginsDir); pd != "" {
		opts.BlockedSubtrees = append(opts.BlockedSubtrees, pd)
	}
	clean, status, msg := domain.ValidateDownloaderSavePathHardBaseline(sp, opts)
	if status != domain.PathStatusOK {
		if status == domain.PathStatusForbidden {
			return "", http.StatusForbidden, "不安全的保存路径 save_path: " + msg
		}
		return "", http.StatusBadRequest, "无效的保存路径 save_path: " + msg
	}
	return clean, http.StatusOK, ""
}

func (m *Manager) validateDownloaderSavePath(raw string) (string, int, string) {
	sp := strings.TrimSpace(raw)
	if sp == "" {
		return "", http.StatusOK, ""
	}
	opts := domain.PathGuardOptions{}
	if cd := strings.TrimSpace(m.cfg.ConfigDir); cd != "" {
		opts.ProtectedDirs = append(opts.ProtectedDirs, cd)
	}
	if pd := strings.TrimSpace(m.cfg.PluginsDir); pd != "" {
		opts.ProtectedDirs = append(opts.ProtectedDirs, pd)
	}
	clean, status, msg := domain.ValidateSafeLocalPath(sp, opts)
	if status != domain.PathStatusOK {
		if status == domain.PathStatusForbidden {
			return "", http.StatusForbidden, "不安全的保存路径 save_path: " + msg
		}
		return "", http.StatusBadRequest, "无效的保存路径 save_path: " + msg
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", http.StatusForbidden, "禁止将敏感系统或配置目录设为 save_path"
	}
	return clean, http.StatusOK, ""
}

func (m *Manager) fetchPluginTorrentURL(ctx context.Context, rawURL string) ([]byte, int, error) {
	resolved := m.resolveHostProxy(ctx)
	cli, tr := newSSRFSafeHTTPClientWithProxy(20*time.Second, resolved.proxyFn, resolved.allowedProxyAddrs)
	if tr != nil {
		defer tr.CloseIdleConnections()
	}
	return fetchTorrentBytesWithClient(ctx, cli, rawURL, MaxPluginTorrentBytes)
}

func fetchTorrentBytesWithClient(ctx context.Context, cli *http.Client, rawURL string, maxBytes int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), nil)
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("构造种子下载请求失败")
	}
	req.Header.Set("User-Agent", "MoviePilot-Neo-Go/1.0")
	resp, err := cli.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), "SSRF") {
			return nil, http.StatusForbidden, err
		}
		return nil, http.StatusBadGateway, errors.New("拉取远程种子文件失败")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, http.StatusBadGateway, fmt.Errorf("拉取远程种子文件失败：上游返回 HTTP %d", resp.StatusCode)
	}
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if rerr != nil {
		return nil, http.StatusBadGateway, errors.New("读取远程种子响应失败")
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("远程种子文件体积超过上限 (%d MB)", maxBytes>>20)
	}
	if len(data) == 0 {
		return nil, http.StatusBadRequest, errors.New("远程种子文件内容为空")
	}
	return data, http.StatusOK, nil
}

func writeDownloaderBridgeError(w http.ResponseWriter, err error) {
	cleanMsg := sanitizeDownloaderBridgeError(err.Error())
	switch {
	case errors.Is(err, ErrDownloaderPolicyDenied):
		writeBridgePolicyDenied(w, cleanMsg)
	case errors.Is(err, ErrDownloaderBadRequest):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrDownloaderNotFound):
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrDownloaderUnsupported):
		writeBridgeJSON(w, http.StatusNotImplemented, pluginsdk.APIResponse{
			Success: false,
			Message: cleanMsg,
			Data:    map[string]any{"code": "unsupported_operation"},
		})
	case errors.Is(err, ErrDownloaderUnavailable):
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	default:
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	}
}

func writeSubscribeMutationBridgeError(w http.ResponseWriter, err error) {
	cleanMsg := sanitizeBridgeErrorText(err.Error())
	switch {
	case errors.Is(err, ErrSubscribeBadRequest):
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrSubscribeNotFound):
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	case errors.Is(err, ErrSubscribeUnavailable):
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	default:
		writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: cleanMsg})
	}
}

func validateExternalIP(ctx context.Context, ip net.IP) error {
	if ip == nil {
		return errors.New("SSRF 安全策略拦截：禁止访问无效 IP")
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return errors.New("SSRF 安全策略拦截：禁止访问无效 IP")
	}
	addr = addr.Unmap()
	if domain.IsBlockedExternalIP(ctx, ip) {
		return fmt.Errorf("SSRF 安全策略拦截：目标地址 %s 属于受限内网/保留网段（如需放行内网或 FakeIP 网段，请配置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）", addr.String())
	}
	return nil
}

// validateExternalFetchURL 对插件委托宿主代发或插件源拉取的外网 HTTP 请求执行 SSRF 护栏校验：
// 仅允许 http/https，禁止内嵌账密、localhost、非规范数字 IPv4 与未在 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 白名单内的回环/RFC1918 私网/CGNAT/链路本地（含 IMDS 169.254.169.254）地址。
func validateExternalFetchURL(ctx context.Context, rawURL string) error {
	return validateExternalFetchURLOpts(ctx, rawURL, false)
}

// validateExternalFetchURLOpts 在 deferDNSToProxy=true 时对域名目标跳过本地 DNS 解析（交给显式 HTTP/SOCKS 代理），
// 仍拦截字面私网/回环 IP、localhost 族域名与非规范数字 IP。
func validateExternalFetchURLOpts(ctx context.Context, rawURL string, deferDNSToProxy bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("无效请求地址: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("仅允许 http/https 协议，拒绝 %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("SSRF 安全策略拦截：禁止 URL 内嵌用户名/密码凭据")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if deferDNSToProxy {
		// 代理路径仅放行协议默认端口或显式 80/443，拒绝非标端口（含字面 IP）。
		if port := u.Port(); port != "" && port != "80" && port != "443" {
			return fmt.Errorf("SSRF 安全策略拦截：代理请求仅允许默认端口或 80/443，拒绝端口 %s", port)
		}
	}
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("SSRF 安全策略拦截：禁止访问本机或内网域名")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		unmapped := addr.Unmap()
		return validateExternalIP(ctx, net.IP(unmapped.AsSlice()))
	}
	if ip := net.ParseIP(host); ip != nil {
		return validateExternalIP(ctx, ip)
	}
	if domain.IsNonCanonicalNumericIPv4Host(host) {
		return fmt.Errorf("SSRF 安全策略拦截：禁止非规范数字 IP 主机名 %q", u.Hostname())
	}
	if deferDNSToProxy {
		return nil
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, rerr := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if rerr != nil || len(ips) == 0 {
		return fmt.Errorf("解析外网目标域名失败: %s", host)
	}
	for _, ipAddr := range ips {
		if err := validateExternalIP(ctx, ipAddr.IP); err != nil {
			return err
		}
	}
	return nil
}

// normalizeHostProxyURL 校验并规范化插件宿主网络代理地址。
// 支持 http://、https://、socks5://、socks5h:// 以及无协议前缀的 host:port（默认补全 http://）。
func normalizeHostProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	pu, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("解析网络代理地址失败: %w", err)
	}
	if strings.TrimSpace(pu.Host) == "" {
		return nil, errors.New("网络代理地址缺少主机名")
	}
	scheme := strings.ToLower(strings.TrimSpace(pu.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
		pu.Scheme = scheme
	default:
		return nil, fmt.Errorf("不支持的网络代理协议 %q（仅支持 http/https/socks5/socks5h）", pu.Scheme)
	}
	if hp := canonicalHostProxyAddr(pu); hp != "" {
		pu.Host = hp
	}
	return pu, nil
}

func canonicalHostProxyAddr(u *url.URL) string {
	if u == nil || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(u.Host); err == nil && host != "" && port != "" {
		return net.JoinHostPort(host, port)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return ""
	}
	port := "80"
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "https":
		port = "443"
	case "socks5", "socks5h":
		port = "1080"
	}
	return net.JoinHostPort(host, port)
}

// newSSRFSafeHTTPClient 构造带连接期二次 IP 校验（防 DNS Rebinding）与重定向目标校验的安全 HTTP 客户端（纯直连）。
func newSSRFSafeHTTPClient(timeout time.Duration) *http.Client {
	cli, _ := newSSRFSafeHTTPClientWithProxy(timeout, nil, nil)
	return cli
}

// newSSRFSafeHTTPClientWithProxy 构造带 SSRF 护栏且支持受控代理拨号的安全 HTTP 客户端：
// 1. CheckRedirect 每一跳均执行 validateExternalFetchURL，严格拦截跳转到回环/私网/云元数据目标；
// 2. 仅当拨号目标精确匹配用户显式配置（或环境变量配置）的代理服务器 host:port 时，放行标准 net.Dialer；
// 3. 其余一切直连目标（无代理或命中 NO_PROXY）一律走连接期二次 IP 校验 DialContext，严防 DNS Rebinding。
func newSSRFSafeHTTPClientWithProxy(
	timeout time.Duration,
	proxyFn func(*http.Request) (*url.URL, error),
	allowedProxyAddrs map[string]struct{},
) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 proxyFn,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if len(allowedProxyAddrs) > 0 {
				if _, ok := allowedProxyAddrs[strings.ToLower(strings.TrimSpace(addr))]; ok {
					return dialer.DialContext(ctx, network, addr)
				}
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("无效目标地址 %q: %w", addr, err)
			}
			cleanHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if cleanHost == "" || cleanHost == "localhost" || strings.HasSuffix(cleanHost, ".localhost") || strings.HasSuffix(cleanHost, ".local") || strings.HasSuffix(cleanHost, ".internal") {
				return nil, errors.New("SSRF 安全策略拦截：禁止连接本机或内网域名")
			}
			if parsedAddr, perr := netip.ParseAddr(cleanHost); perr == nil {
				unmapped := parsedAddr.Unmap()
				if err := validateExternalIP(ctx, net.IP(unmapped.AsSlice())); err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(unmapped.String(), port))
			}
			if ip := net.ParseIP(cleanHost); ip != nil {
				if err := validateExternalIP(ctx, ip); err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			if domain.IsNonCanonicalNumericIPv4Host(cleanHost) {
				return nil, fmt.Errorf("SSRF 安全策略拦截：禁止连接非规范数字 IP 主机名 %q", host)
			}
			resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			ips, rerr := net.DefaultResolver.LookupIPAddr(resolveCtx, cleanHost)
			cancel()
			if rerr != nil || len(ips) == 0 {
				return nil, fmt.Errorf("解析外网目标域名失败: %s", cleanHost)
			}
			for _, ipAddr := range ips {
				if err := validateExternalIP(ctx, ipAddr.IP); err != nil {
					return nil, err
				}
			}
			var lastErr error
			for _, ipAddr := range ips {
				conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("超过最大允许重定向次数 (5)")
			}
			return validateExternalFetchURL(req.Context(), req.URL.String())
		},
	}, transport
}

const (
	defaultTransferSafetyPageLimit = 2000
	maxTransferSafetyPageLimit     = 5000
	defaultTransferSafetyMaxBytes  = 4 << 20 // 4 MiB，远低于 SDK 24 MiB 上限
	maxTransferSafetyMaxBytes      = 8 << 20 // 8 MiB 单页硬上限
	transferSafetySnapshotTTL      = 5 * time.Minute
	maxTransferSafetySnapshots     = 16
)

type transferSafetySnapshot struct {
	id        string
	pluginID  string
	items     []pluginsdk.TransferSafetyItem
	createdAt time.Time
	expiresAt time.Time
}

type transferSafetySnapshotStore struct {
	mu        sync.Mutex
	seq       uint64
	snapshots map[string]*transferSafetySnapshot
}

func newTransferSafetySnapshotStore() *transferSafetySnapshotStore {
	return &transferSafetySnapshotStore{
		snapshots: make(map[string]*transferSafetySnapshot),
	}
}

func (s *transferSafetySnapshotStore) create(pluginID string, items []pluginsdk.TransferSafetyItem, now time.Time) *transferSafetySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	for len(s.snapshots) >= maxTransferSafetySnapshots {
		var oldestID string
		var oldestAt time.Time
		for id, sn := range s.snapshots {
			if oldestID == "" || sn.createdAt.Before(oldestAt) {
				oldestID = id
				oldestAt = sn.createdAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.snapshots, oldestID)
	}
	s.seq++
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	id := fmt.Sprintf("ss-%d-%s", s.seq, hex.EncodeToString(rnd[:]))
	sn := &transferSafetySnapshot{
		id:        id,
		pluginID:  pluginID,
		items:     items,
		createdAt: now,
		expiresAt: now.Add(transferSafetySnapshotTTL),
	}
	s.snapshots[id] = sn
	return sn
}

func (s *transferSafetySnapshotStore) get(pluginID, snapshotID string, now time.Time) (*transferSafetySnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	sn, ok := s.snapshots[snapshotID]
	if !ok || sn.pluginID != pluginID {
		return nil, false
	}
	sn.expiresAt = now.Add(transferSafetySnapshotTTL)
	return sn, true
}

func (s *transferSafetySnapshotStore) delete(snapshotID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.snapshots, snapshotID)
}

func (s *transferSafetySnapshotStore) pruneExpiredLocked(now time.Time) {
	for id, sn := range s.snapshots {
		if !sn.expiresAt.After(now) {
			delete(s.snapshots, id)
		}
	}
}

func (m *Manager) loadFilteredSafetyItems(ctx context.Context) ([]pluginsdk.TransferSafetyItem, error) {
	rawItems, err := m.caps.TransferSafety.ListSafeTransferredItems(ctx)
	if err != nil {
		return nil, err
	}
	safe := make([]pluginsdk.TransferSafetyItem, 0, len(rawItems))
	for _, it := range rawItems {
		if !it.Status {
			continue
		}
		ds := normalizeStorageSlug(it.DestStorage)
		if ds != "u115" && ds != "u139" && ds != "guangya" && ds != "gdrive" && !it.CloudUploaded {
			continue
		}
		safe = append(safe, it)
	}
	sort.SliceStable(safe, func(i, j int) bool {
		return safe[i].TransferID < safe[j].TransferID
	})
	return safe, nil
}

func sliceSafetyPage(items []pluginsdk.TransferSafetyItem, offset, limit int, maxBytes int64) ([]pluginsdk.TransferSafetyItem, int, bool, error) {
	if offset < 0 || offset > len(items) {
		return nil, offset, false, errors.New("cursor 游标越界")
	}
	if offset == len(items) {
		return []pluginsdk.TransferSafetyItem{}, offset, false, nil
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	const envelopeOverhead int64 = 256
	budget := maxBytes - envelopeOverhead
	if budget < 512 {
		budget = 512
	}
	var used int64
	page := make([]pluginsdk.TransferSafetyItem, 0, end-offset)
	for i := offset; i < end; i++ {
		raw, err := json.Marshal(items[i])
		if err != nil {
			return nil, offset, false, fmt.Errorf("序列化安全索引条目失败: %w", err)
		}
		itemCost := int64(len(raw))
		if len(page) > 0 {
			itemCost++
		}
		if len(page) > 0 && used+itemCost > budget {
			break
		}
		page = append(page, items[i])
		used += itemCost
	}
	nextOffset := offset + len(page)
	hasMore := nextOffset < len(items)
	return page, nextOffset, hasMore, nil
}

func sanitizeBridgeFiniteFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func sanitizeSiteUserDataDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = strings.Trim(s, ".")
		if s == "" {
			return ""
		}
		s = "https://" + s
	}
	if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
		host := strings.ToLower(strings.Trim(u.Hostname(), "."))
		host = strings.TrimPrefix(host, "www.")
		return strings.Trim(host, ".")
	}
	if idx := strings.IndexAny(s, "?#/"); idx >= 0 {
		s = s[:idx]
	}
	if at := strings.LastIndex(s, "@"); at >= 0 {
		s = s[at+1:]
	}
	s = strings.ToLower(strings.Trim(strings.TrimSpace(s), "."))
	s = strings.TrimPrefix(s, "www.")
	return strings.Trim(s, ".")
}

func normalizeBridgeSiteUserDataTimestamps(rawDay, rawTime, rawUpdatedAt string) (day, tm, updatedAt string) {
	day = strings.TrimSpace(rawDay)
	if len(day) > 10 && day[4] == '-' && day[7] == '-' && (day[10] == ' ' || day[10] == 'T') {
		day = day[:10]
	}
	tm = strings.TrimSpace(rawTime)
	updatedAt = strings.TrimSpace(rawUpdatedAt)
	if updatedAt == "" {
		switch {
		case day != "" && tm != "":
			if strings.HasPrefix(tm, day) {
				updatedAt = tm
			} else {
				updatedAt = day + " " + tm
			}
		case day != "":
			updatedAt = day
		case tm != "":
			updatedAt = tm
		}
	}
	return day, tm, updatedAt
}

// sanitizeAndDedupeSiteUserData 对站点用户统计执行强类型白名单投影、域名凭据剥离、数值边界清洗、
// 按 site_id 去重保留最新一条及按 site_id 升序稳定排序，确保空切片序列化为 [] 而非 null。
func sanitizeAndDedupeSiteUserData(rawItems []pluginsdk.SiteUserDataItem) []pluginsdk.SiteUserDataItem {
	if len(rawItems) == 0 {
		return []pluginsdk.SiteUserDataItem{}
	}
	copyBoolPtr := func(p *bool) *bool {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	sanitizeRefreshTime := func(raw string) string {
		s := strings.TrimSpace(raw)
		if s == "" {
			return ""
		}
		for _, r := range s {
			if r < 0x20 || r == 0x7f {
				return ""
			}
		}
		if len(s) > 40 {
			return s[:40]
		}
		return s
	}
	bySiteID := make(map[int64]pluginsdk.SiteUserDataItem, len(rawItems))
	for _, it := range rawItems {
		if it.SiteID <= 0 {
			continue
		}
		dom := sanitizeSiteUserDataDomain(it.Domain)
		if dom == "" {
			continue
		}
		day, tm, updatedAt := normalizeBridgeSiteUserDataTimestamps(it.UpdatedDay, it.UpdatedTime, it.UpdatedAt)
		lastOK := copyBoolPtr(it.LastRefreshOK)
		lastAt := sanitizeRefreshTime(it.LastRefreshAt)
		lastErrCode := ""
		if lastOK == nil || !*lastOK {
			if code := strings.ToLower(strings.TrimSpace(it.LastErrorCode)); code != "" {
				if pluginsdk.IsKnownSiteUserDataErrorCode(code) {
					lastErrCode = code
				} else {
					lastErrCode = pluginsdk.SiteUserDataErrorUnknown
				}
			}
		}
		seedingSizeKnown := copyBoolPtr(it.SeedingSizeKnown)
		seedingSize := max(int64(0), it.SeedingSize)
		if seedingSizeKnown != nil && !*seedingSizeKnown {
			seedingSize = 0
		}
		cleanItem := pluginsdk.SiteUserDataItem{
			SiteID:           it.SiteID,
			Name:             strings.TrimSpace(it.Name),
			Domain:           dom,
			SiteUserID:       strings.TrimSpace(it.SiteUserID),
			Username:         strings.TrimSpace(it.Username),
			UserLevel:        strings.TrimSpace(it.UserLevel),
			JoinAt:           strings.TrimSpace(it.JoinAt),
			Bonus:            sanitizeBridgeFiniteFloat(it.Bonus),
			Upload:           max(int64(0), it.Upload),
			Download:         max(int64(0), it.Download),
			Ratio:            sanitizeBridgeFiniteFloat(it.Ratio),
			Seeding:          max(0, it.Seeding),
			SeedingSize:      seedingSize,
			SeedingSizeKnown: seedingSizeKnown,
			Leeching:         max(0, it.Leeching),
			LeechingSize:     max(int64(0), it.LeechingSize),
			MessageUnread:    max(0, it.MessageUnread),
			UpdatedDay:       day,
			UpdatedTime:      tm,
			UpdatedAt:        updatedAt,
			LastRefreshOK:    lastOK,
			LastRefreshAt:    lastAt,
			LastErrorCode:    lastErrCode,
		}
		if prev, exists := bySiteID[cleanItem.SiteID]; exists {
			replace := false
			switch {
			case cleanItem.UpdatedDay != prev.UpdatedDay:
				replace = cleanItem.UpdatedDay > prev.UpdatedDay
			case cleanItem.UpdatedTime != prev.UpdatedTime:
				replace = cleanItem.UpdatedTime > prev.UpdatedTime
			case cleanItem.UpdatedAt != prev.UpdatedAt:
				replace = cleanItem.UpdatedAt > prev.UpdatedAt
			case cleanItem.LastRefreshAt != prev.LastRefreshAt:
				replace = cleanItem.LastRefreshAt > prev.LastRefreshAt
			}
			if !replace {
				continue
			}
		}
		bySiteID[cleanItem.SiteID] = cleanItem
	}
	out := make([]pluginsdk.SiteUserDataItem, 0, len(bySiteID))
	for _, it := range bySiteID {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SiteID < out[j].SiteID
	})
	return out
}

const (
	maxSiteUserDataRefreshBatchIDs        = 50
	defaultSiteUserDataRefreshAllCooldown = 5 * time.Minute
	defaultSiteUserDataRefreshCooldown    = 60 * time.Second
	defaultSiteUserDataRefreshTimeout     = 90 * time.Second
)

type siteUserDataRefreshFlight struct {
	done chan struct{}
	res  *pluginsdk.SiteUserDataRefreshResponse
	err  error
}

type siteUserDataRefreshGuard struct {
	mu           sync.Mutex
	allCooldown  time.Duration
	siteCooldown time.Duration
	timeout      time.Duration
	nowFunc      func() time.Time
	lastAllAt    time.Time
	lastSiteAt   map[int64]time.Time
	inFlight     map[string]*siteUserDataRefreshFlight
}

func newSiteUserDataRefreshGuard() *siteUserDataRefreshGuard {
	return &siteUserDataRefreshGuard{
		allCooldown:  defaultSiteUserDataRefreshAllCooldown,
		siteCooldown: defaultSiteUserDataRefreshCooldown,
		timeout:      defaultSiteUserDataRefreshTimeout,
		nowFunc:      time.Now,
		lastSiteAt:   make(map[int64]time.Time),
		inFlight:     make(map[string]*siteUserDataRefreshFlight),
	}
}

func (m *Manager) ensureSiteUserDataRefreshGuard() *siteUserDataRefreshGuard {
	m.siteUserDataRefreshGuardOnce.Do(func() {
		if m.siteUserDataRefreshGuard == nil {
			m.siteUserDataRefreshGuard = newSiteUserDataRefreshGuard()
		}
	})
	return m.siteUserDataRefreshGuard
}

func normalizeRefreshSiteIDs(raw []int64) ([]int64, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxSiteUserDataRefreshBatchIDs {
		return nil, fmt.Errorf("单次最多指定 %d 个站点 ID", maxSiteUserDataRefreshBatchIDs)
	}
	seen := make(map[int64]struct{}, len(raw))
	out := make([]int64, 0, len(raw))
	for _, id := range raw {
		if id <= 0 {
			return nil, fmt.Errorf("site_ids 必须全部为正整数")
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func refreshFlightKey(siteIDs []int64) string {
	if len(siteIDs) == 0 {
		return "all"
	}
	var b strings.Builder
	b.WriteString("sites:")
	for i, id := range siteIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	return b.String()
}

func cloneSiteUserDataRefreshResponse(src *pluginsdk.SiteUserDataRefreshResponse, coalesced bool) *pluginsdk.SiteUserDataRefreshResponse {
	if src == nil {
		return nil
	}
	cp := *src
	if coalesced {
		cp.Coalesced = true
	}
	cp.Results = append([]pluginsdk.SiteUserDataRefreshSiteResult(nil), src.Results...)
	return &cp
}

func (g *siteUserDataRefreshGuard) now() time.Time {
	if g != nil && g.nowFunc != nil {
		return g.nowFunc()
	}
	return time.Now()
}

func (g *siteUserDataRefreshGuard) Do(
	ctx context.Context,
	siteIDs []int64,
	fn func(execCtx context.Context) (*pluginsdk.SiteUserDataRefreshResponse, error),
) (*pluginsdk.SiteUserDataRefreshResponse, int, error) {
	key := refreshFlightKey(siteIDs)
	g.mu.Lock()
	if existing, ok := g.inFlight[key]; ok {
		g.mu.Unlock()
		select {
		case <-existing.done:
			return cloneSiteUserDataRefreshResponse(existing.res, true), 0, existing.err
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}

	now := g.now()
	var maxRemaining time.Duration
	if len(siteIDs) == 0 {
		if g.allCooldown > 0 && !g.lastAllAt.IsZero() {
			if rem := g.allCooldown - now.Sub(g.lastAllAt); rem > maxRemaining {
				maxRemaining = rem
			}
		}
	} else {
		if g.siteCooldown > 0 {
			for _, id := range siteIDs {
				if last, ok := g.lastSiteAt[id]; ok && !last.IsZero() {
					if rem := g.siteCooldown - now.Sub(last); rem > maxRemaining {
						maxRemaining = rem
					}
				}
			}
		}
	}
	if maxRemaining > 0 {
		g.mu.Unlock()
		return nil, retryAfterSeconds(maxRemaining), nil
	}

	flight := &siteUserDataRefreshFlight{done: make(chan struct{})}
	g.inFlight[key] = flight
	timeout := g.timeout
	if timeout <= 0 {
		timeout = defaultSiteUserDataRefreshTimeout
	}
	g.mu.Unlock()

	execCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	go func() {
		defer cancel()
		res, err := fn(execCtx)
		doneAt := g.now()

		g.mu.Lock()
		if g.inFlight[key] == flight {
			delete(g.inFlight, key)
		}
		var vErr *SiteUserDataRefreshValidationError
		if err == nil || !errors.As(err, &vErr) {
			// 仅在非 400 参数校验错误时计入冷却窗口，避免非法输入污染冷却时间
			if len(siteIDs) == 0 {
				g.lastAllAt = doneAt
				if res != nil {
					for _, item := range res.Results {
						if item.SiteID > 0 {
							g.lastSiteAt[item.SiteID] = doneAt
						}
					}
				}
			} else {
				for _, id := range siteIDs {
					if id > 0 {
						g.lastSiteAt[id] = doneAt
					}
				}
			}
		}
		flight.res = res
		flight.err = err
		g.mu.Unlock()
		close(flight.done)
	}()

	select {
	case <-flight.done:
		return cloneSiteUserDataRefreshResponse(flight.res, false), 0, flight.err
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
}

func sanitizeSiteUserDataRefreshResponse(res *pluginsdk.SiteUserDataRefreshResponse, reqSiteIDs []int64) pluginsdk.SiteUserDataRefreshResponse {
	defaultScope := "all"
	if len(reqSiteIDs) == 1 {
		defaultScope = "site"
	} else if len(reqSiteIDs) > 1 {
		defaultScope = "sites"
	}
	out := pluginsdk.SiteUserDataRefreshResponse{
		Scope:       defaultScope,
		RefreshedAt: time.Now().UTC().Format(time.RFC3339),
		Results:     []pluginsdk.SiteUserDataRefreshSiteResult{},
	}
	if res == nil {
		return out
	}
	switch strings.ToLower(strings.TrimSpace(res.Scope)) {
	case "all", "site", "sites":
		out.Scope = strings.ToLower(strings.TrimSpace(res.Scope))
	}
	out.RequestedCount = max(0, res.RequestedCount)
	out.SucceededCount = max(0, res.SucceededCount)
	out.FailedCount = max(0, res.FailedCount)
	out.SkippedCount = max(0, res.SkippedCount)
	out.Coalesced = res.Coalesced
	if ts := strings.TrimSpace(res.RefreshedAt); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			out.RefreshedAt = parsed.UTC().Format(time.RFC3339)
		}
	}
	if len(res.Results) > 0 {
		seen := make(map[int64]struct{}, len(res.Results))
		cleanResults := make([]pluginsdk.SiteUserDataRefreshSiteResult, 0, len(res.Results))
		for _, item := range res.Results {
			if item.SiteID <= 0 {
				continue
			}
			if _, ok := seen[item.SiteID]; ok {
				continue
			}
			seen[item.SiteID] = struct{}{}
			errCode := ""
			if !item.OK {
				code := strings.ToLower(strings.TrimSpace(item.ErrorCode))
				if pluginsdk.IsKnownSiteUserDataErrorCode(code) {
					errCode = code
				} else {
					errCode = pluginsdk.SiteUserDataErrorUnknown
				}
			}
			cleanResults = append(cleanResults, pluginsdk.SiteUserDataRefreshSiteResult{
				SiteID:    item.SiteID,
				OK:        item.OK,
				ErrorCode: errCode,
			})
		}
		sort.Slice(cleanResults, func(i, j int) bool {
			return cleanResults[i].SiteID < cleanResults[j].SiteID
		})
		out.Results = cleanResults
	}
	return out
}

// hasHTTPHeaderControlChar 检测字符串是否包含 CR/LF 或任意 ASCII 控制字符（0x00-0x1F、0x7F）。
func hasHTTPHeaderControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

// SanitizeNetFetchSetCookies 按安全护栏逐条清洗上游 Set-Cookie 响应头：
// 拒绝含 CR/LF 或控制字符及超过单条 4 KiB 上限的值，过滤空值，并限制最多返回 64 条。
func SanitizeNetFetchSetCookies(rawValues []string) []string {
	if len(rawValues) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(rawValues), pluginsdk.MaxNetFetchSetCookies))
	for _, raw := range rawValues {
		if len(out) >= pluginsdk.MaxNetFetchSetCookies {
			break
		}
		if hasHTTPHeaderControlChar(raw) {
			continue
		}
		v := strings.TrimSpace(raw)
		if v == "" || len(v) > pluginsdk.MaxNetFetchSetCookieBytes {
			continue
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SanitizeNetFetchLocation 清洗禁跟随 3xx 场景下返回的 Location 响应头：
// 过滤控制字符/CR/LF、限制 4 KiB 上限、仅放行相对路径或 http(s) URL，并剥离 URL 中的 userinfo 凭据。
func SanitizeNetFetchLocation(raw string) string {
	if raw == "" || hasHTTPHeaderControlChar(raw) {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > pluginsdk.MaxNetFetchLocationBytes {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if u.Scheme != "" {
		if (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Opaque != "" || u.Host == "" {
			return ""
		}
	}
	if u.User != nil {
		u.User = nil
		cleaned := u.String()
		if cleaned == "" || len(cleaned) > pluginsdk.MaxNetFetchLocationBytes || hasHTTPHeaderControlChar(cleaned) {
			return ""
		}
		return cleaned
	}
	return trimmed
}

// sanitizeNetFetchResponse 为 /host/v1/net/fetch 桥接出口提供防线纵深守卫：
// 强制保证敏感头绝不混入 Headers、未 opt-in 不返回 SetCookies、仅禁跟随 3xx 返回清洗后的 Location。
func sanitizeNetFetchResponse(req pluginsdk.NetFetchRequest, resp *pluginsdk.NetFetchResponse) *pluginsdk.NetFetchResponse {
	if resp == nil {
		return nil
	}
	cp := *resp
	if len(resp.Headers) > 0 {
		filtered := make(map[string]string, len(resp.Headers))
		for k, v := range resp.Headers {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "set-cookie", "cookie", "authorization", "proxy-authorization", "location":
				continue
			default:
				filtered[k] = v
			}
		}
		cp.Headers = filtered
	}
	if req.IncludeResponseCookies {
		cp.SetCookies = SanitizeNetFetchSetCookies(resp.SetCookies)
	} else {
		cp.SetCookies = nil
	}
	if !req.ShouldFollowRedirects() && resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		cp.Location = SanitizeNetFetchLocation(resp.Location)
	} else {
		cp.Location = ""
	}
	return &cp
}
