package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/netguard"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
	"golang.org/x/net/http/httpproxy"
)

const pluginStorageStreamTTL = 5 * time.Minute

// PluginCapabilitiesDeps 汇总阶段 A + 阶段 B 装配 pluginhost.Capabilities 所需的全部宿主组件。
type PluginCapabilitiesDeps struct {
	Config                 *config.Manager
	DB                     *db.DB
	Logs                   *logging.Manager
	Bus                    domain.EventBus
	Downloader             *downloader.MultiManager
	MediaServer            *mediaserver.Manager
	SubscribeChain         *chain.SubscribeChain
	SubscribeRepo          *chain.DBSubscribeRepository
	Notifier               domain.NotificationSender
	Cloud115               *cloud115.Client
	Cloud139               *cloud139.Client
	CloudGuangya           *cloudguangya.Client
	CloudGDrive            *cloudgdrive.Client
	StrmWriter             *strm.Writer
	Recognizer             domain.MediaRecognizer
	MediaChain             *chain.MediaChain
	TMDB                   *metadata.TMDBClient
	Douban                 *metadata.DoubanClient
	SiteRegistry           *indexer.BundleRegistry
	SiteSentinel           *indexer.SiteHealthSentinel
	SiteChain              *chain.SiteChain
	SearchChain            *chain.SearchChain
	DefaultMediaRoot       string
	DefaultStrmRoot        string
	DefaultRedirectBaseURL string
	PluginsDir             string
	StreamSignSecret       string
	HTTPClient             *http.Client
	ProxyURLProvider       func(ctx context.Context) string
}

// NewFullPluginCapabilities 构建涵盖阶段 A + 阶段 B 全部海拉鲁级能力桥的 pluginhost.Capabilities。
// 严格遵循架构铁律：插件零直连 DB，所有密钥/Cookie/Token/API Key 永不出宿主。
func NewFullPluginCapabilities(deps PluginCapabilitiesDeps) pluginhost.Capabilities {
	caps := NewPluginCapabilities(
		deps.DB,
		deps.Logs,
		deps.Bus,
		deps.Downloader,
		deps.MediaServer,
		deps.SubscribeChain,
		deps.SubscribeRepo,
		deps.Notifier,
	)
	var dlRootProvider pluginhost.DownloaderLocalRootProvider
	if dlAdapter, ok := caps.Downloader.(*pluginDownloaderAdapter); ok && dlAdapter != nil {
		dlAdapter.setConfig(deps.Config)
		dlAdapter.setDB(deps.DB)
		if strings.TrimSpace(deps.PluginsDir) != "" {
			dlAdapter.BindHostPaths("", deps.PluginsDir)
		}
		dlRootProvider = dlAdapter
	}
	caps.SystemConfig = deps.DB
	caps.EventBus = deps.Bus
	caps.Directories = &pluginDirectoryAdapter{
		db:                     deps.DB,
		cfg:                    deps.Config,
		pluginsDir:             deps.PluginsDir,
		dlRoots:                dlRootProvider,
		defaultMediaRoot:       deps.DefaultMediaRoot,
		defaultStrmRoot:        deps.DefaultStrmRoot,
		defaultRedirectBaseURL: deps.DefaultRedirectBaseURL,
	}
	caps.Storage = &pluginStorageAdapter{
		db:                     deps.DB,
		cloud115:               deps.Cloud115,
		cloud139:               deps.Cloud139,
		cloudGuangya:           deps.CloudGuangya,
		cloudGDrive:            deps.CloudGDrive,
		strmWriter:             deps.StrmWriter,
		defaultStrmRoot:        deps.DefaultStrmRoot,
		defaultRedirectBaseURL: deps.DefaultRedirectBaseURL,
		signSecret:             deps.StreamSignSecret,
		httpClient:             deps.HTTPClient,
	}
	caps.MediaRecognize = &pluginMediaRecognizeAdapter{
		recognizer: deps.Recognizer,
		mediaChain: deps.MediaChain,
		tmdb:       deps.TMDB,
		douban:     deps.Douban,
	}
	caps.MediaScrape = &pluginMediaScrapeAdapter{}
	caps.MediaPresence = &pluginMediaPresenceAdapter{
		db:         deps.DB,
		ms:         deps.MediaServer,
		mediaChain: deps.MediaChain,
	}
	caps.Metadata = &pluginMetadataAdapter{
		tmdb:       deps.TMDB,
		douban:     deps.Douban,
		db:         deps.DB,
		httpClient: deps.HTTPClient,
	}
	caps.MetadataOptions = &pluginMetadataOptionsAdapter{
		db:               deps.DB,
		downloader:       deps.Downloader,
		ms:               deps.MediaServer,
		proxyURLProvider: deps.ProxyURLProvider,
	}
	caps.MediaSearch = &pluginMediaSearchAdapter{
		mediaChain: deps.MediaChain,
		tmdb:       deps.TMDB,
	}
	caps.LibraryExists = &pluginLibraryExistsAdapter{
		db: deps.DB,
	}
	caps.Library = &pluginLibraryAdapter{
		db:         deps.DB,
		ms:         deps.MediaServer,
		cfg:        deps.Config,
		signSecret: deps.StreamSignSecret,
	}
	caps.NetFetch = &pluginNetFetchAdapter{
		proxyURLProvider: deps.ProxyURLProvider,
		directClient:     deps.HTTPClient,
	}
	dlCtxAdapter := &pluginDownloadContextAdapter{
		db: deps.DB,
		dl: deps.Downloader,
	}
	caps.TransferHistory = &pluginTransferHistoryAdapter{
		db: deps.DB,
	}
	caps.DownloadContext = dlCtxAdapter
	caps.DownloadHistory = dlCtxAdapter
	caps.LastSearch = &pluginLastSearchAdapter{}
	siteSentinel := deps.SiteSentinel
	if siteSentinel == nil {
		siteSentinel = indexer.NewSiteHealthSentinel(deps.Bus)
	}
	siteAdapter := &pluginSiteAdapter{
		db:               deps.DB,
		siteRegistry:     deps.SiteRegistry,
		sentinel:         siteSentinel,
		proxyURLProvider: deps.ProxyURLProvider,
		searchChain:      deps.SearchChain,
	}
	if deps.SiteChain != nil {
		caps.Sites = &pluginSiteAdapterWithRefresh{
			pluginSiteAdapter: siteAdapter,
			siteChain:         deps.SiteChain,
		}
	} else {
		caps.Sites = siteAdapter
	}
	caps.MediaServerRefresh = &pluginMediaServerRefreshAdapter{
		ms: deps.MediaServer,
		db: deps.DB,
	}
	caps.MediaServerLibrary = &pluginMediaServerLibraryAdapter{
		ms: deps.MediaServer,
		db: deps.DB,
	}
	caps.WorkflowRefs = &pluginWorkflowRefAdapter{
		db: deps.DB,
	}
	caps.AnnualStats = &pluginAnnualStatsAdapter{
		db:         deps.DB,
		ms:         deps.MediaServer,
		tmdb:       deps.TMDB,
		signSecret: deps.StreamSignSecret,
	}
	return caps
}

// ==================== 1. 目录映射目录适配器 ====================

type pluginDirectoryAdapter struct {
	db                     *db.DB
	cfg                    *config.Manager
	pluginsDir             string
	dlRoots                pluginhost.DownloaderLocalRootProvider
	defaultMediaRoot       string
	defaultStrmRoot        string
	defaultRedirectBaseURL string
}

var pluginDirectoryExtraBlockedSystemPrefixes = []string{
	"/usr",
	"/opt",
	"/system",
	"/library",
	"/applications",
	"/var/tmp",
	"/private/var/tmp",
}

func (a *pluginDirectoryAdapter) buildLocalRootGuardOptions() domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	if a.cfg != nil && a.cfg.Bootstrap != nil {
		boot := a.cfg.Bootstrap
		if cd := strings.TrimSpace(boot.ConfigDir); cd != "" {
			opts.ProtectedDirs = append(opts.ProtectedDirs, cd)
		}
		if dbf := strings.TrimSpace(boot.DBSQLitePath); dbf != "" {
			opts.ProtectedFiles = append(opts.ProtectedFiles, dbf, dbf+"-wal", dbf+"-shm")
		}
	}
	if pd := strings.TrimSpace(a.pluginsDir); pd != "" {
		opts.ProtectedDirs = append(opts.ProtectedDirs, pd)
	}
	return opts
}

func isExtraBlockedPluginDirectoryRoot(cleanAbs string) bool {
	low := strings.ToLower(filepath.ToSlash(filepath.Clean(cleanAbs)))
	if low == "/" || low == "." || low == "" || low == "/var" || low == "/private/var" {
		return true
	}
	for _, pref := range pluginDirectoryExtraBlockedSystemPrefixes {
		if low == pref || strings.HasPrefix(low, pref+"/") {
			return true
		}
	}
	return false
}

// sanitizePluginLocalRoot 过滤插件视角下的非法本地目录根（不影响用户原始 Directories 配置存储）：
// 拒绝空串、控制字符/NUL、".."、非绝对路径、根目录 "/"、系统/配置/数据库/插件敏感目录及符号链接逃逸。
func (a *pluginDirectoryAdapter) sanitizePluginLocalRoot(raw string, guardOpts domain.PathGuardOptions) (cleanPath, realPath string, ok bool) {
	p := extractLocalDownloadWhitelistPath(raw, "local")
	if p == "" || strings.ContainsRune(p, 0) || strings.ContainsAny(p, "\r\n") || domain.HasDotDotSegment(p) {
		return "", "", false
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) || clean == "/" {
		return "", "", false
	}
	if isExtraBlockedPluginDirectoryRoot(clean) || domain.IsBlockedSensitivePath(clean, guardOpts) {
		return "", "", false
	}
	resolved, err := domain.EvalNearestExistingSymlinks(clean)
	if err != nil {
		return "", "", false
	}
	resolved = filepath.Clean(resolved)
	if !filepath.IsAbs(resolved) || resolved == "/" {
		return "", "", false
	}
	if isExtraBlockedPluginDirectoryRoot(resolved) || domain.IsBlockedSensitivePath(resolved, guardOpts) {
		return "", "", false
	}
	return clean, resolved, true
}

func (a *pluginDirectoryAdapter) collectEnabledDownloaderLocalRoots(ctx context.Context) ([]string, error) {
	if a.dlRoots != nil {
		return a.dlRoots.ListDownloaderLocalRoots(ctx)
	}
	if a.db == nil {
		return nil, nil
	}
	rawDLs, ok, err := a.db.GetConfig(ctx, "Downloaders")
	if err != nil || !ok || rawDLs == nil {
		return nil, err
	}
	var arr []any
	switch typed := rawDLs.(type) {
	case []any:
		arr = typed
	default:
		if b, merr := json.Marshal(rawDLs); merr == nil {
			_ = json.Unmarshal(b, &arr)
		}
	}
	var roots []string
	addRoot := func(raw string) {
		if p := extractLocalDownloadWhitelistPath(raw, "local"); p != "" {
			roots = append(roots, p)
		}
	}
	addMappings := func(raw any) {
		var tmp []string
		appendDownloaderLocalMappingRoots(&tmp, raw)
		for _, p := range tmp {
			addRoot(p)
		}
	}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if enabled, exists := m["enabled"].(bool); exists && !enabled {
			continue
		}
		cfgMap, _ := m["config"].(map[string]any)
		addRoot(firstNonEmptyMapStr(m, "save_path"))
		addRoot(firstNonEmptyMapStr(m, "bt_save_path"))
		addRoot(firstNonEmptyMapStr(m, "download_root"))
		addMappings(m["path_mapping"])
		addMappings(m["path_mappings"])
		if cfgMap != nil {
			addRoot(firstNonEmptyMapStr(cfgMap, "save_path"))
			addRoot(firstNonEmptyMapStr(cfgMap, "bt_save_path"))
			addRoot(firstNonEmptyMapStr(cfgMap, "download_root"))
			addMappings(cfgMap["path_mapping"])
			addMappings(cfgMap["path_mappings"])
		}
	}
	return roots, nil
}

func (a *pluginDirectoryAdapter) ListDirectories(ctx context.Context) ([]pluginsdk.DirectoryMapping, error) {
	guardOpts := a.buildLocalRootGuardOptions()
	out := make([]pluginsdk.DirectoryMapping, 0)
	seenLocal := make(map[string]struct{})
	markLocalSeen := func(cleanPath, realPath string) {
		if cleanPath != "" {
			seenLocal[cleanPath] = struct{}{}
		}
		if realPath != "" {
			seenLocal[realPath] = struct{}{}
		}
	}

	var defaultStrmDir string
	if a.db != nil {
		strmCfg := LoadStrmRuntimeConfig(ctx, a.db, a.defaultStrmRoot, a.defaultRedirectBaseURL)
		defaultStrmDir = strings.TrimSpace(strmCfg.StrmOutputDir)
	} else {
		defaultStrmDir = strings.TrimSpace(a.defaultStrmRoot)
	}
	if defaultStrmDir != "" {
		if cleanStrm, _, ok := a.sanitizePluginLocalRoot(defaultStrmDir, guardOpts); ok {
			defaultStrmDir = cleanStrm
		} else {
			defaultStrmDir = ""
		}
	}

	if a.db != nil {
		raw, ok, err := a.db.GetConfig(ctx, "Directories")
		if err != nil {
			return nil, err
		}
		if ok && raw != nil {
			arr, _ := raw.([]any)
			if arr == nil {
				if b, mErr := json.Marshal(raw); mErr == nil {
					_ = json.Unmarshal(b, &arr)
				}
			}
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok || !isDirectoryEntryEnabled(m) {
					continue
				}
				dlStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "storage", "download_storage")))
				if dlStorage == "" {
					dlStorage = "local"
				}
				libStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "library_storage", "dir_dest_storage")))
				if libStorage == "" {
					libStorage = dlStorage
				}
				dlPath := strings.TrimSpace(firstNonEmptyMapStr(m, "download_path", "dir_src_path"))
				libPath := strings.TrimSpace(firstNonEmptyMapStr(m, "library_path", "dir_dest_path"))
				strmPath := strings.TrimSpace(firstNonEmptyMapStr(m, "strm_dir", "strm_path", "dir_strm_path"))
				if strmPath == "" && IsSupportedCloudStorage(libStorage) && defaultStrmDir != "" {
					strmPath = defaultStrmDir
				}

				if dlStorage == "local" && dlPath != "" {
					if cleanPath, realPath, valid := a.sanitizePluginLocalRoot(dlPath, guardOpts); valid {
						dlPath = cleanPath
						markLocalSeen(cleanPath, realPath)
					} else {
						dlPath = ""
					}
				}
				if libStorage == "local" && libPath != "" {
					if cleanPath, realPath, valid := a.sanitizePluginLocalRoot(libPath, guardOpts); valid {
						libPath = cleanPath
						markLocalSeen(cleanPath, realPath)
					} else {
						libPath = ""
					}
				}
				if strmPath != "" {
					if cleanPath, realPath, valid := a.sanitizePluginLocalRoot(strmPath, guardOpts); valid {
						strmPath = cleanPath
						markLocalSeen(cleanPath, realPath)
					} else {
						strmPath = ""
					}
				}
				if dlPath == "" && libPath == "" && strmPath == "" {
					continue
				}

				out = append(out, pluginsdk.DirectoryMapping{
					Name:           strings.TrimSpace(firstNonEmptyMapStr(m, "name")),
					Storage:        dlStorage,
					LibraryStorage: libStorage,
					DownloadPath:   dlPath,
					LibraryPath:    libPath,
					StrmPath:       strmPath,
					MediaType:      strings.TrimSpace(firstNonEmptyMapStr(m, "media_type")),
					MediaCategory:  strings.TrimSpace(firstNonEmptyMapStr(m, "media_category")),
					MonitorType:    strings.TrimSpace(firstNonEmptyMapStr(m, "monitor_type")),
					TransferType:   strings.TrimSpace(firstNonEmptyMapStr(m, "transfer_type")),
				})
			}
		}
	}

	safeDefaultMediaRoot := ""
	if strings.TrimSpace(a.defaultMediaRoot) != "" {
		if cleanPath, _, valid := a.sanitizePluginLocalRoot(a.defaultMediaRoot, guardOpts); valid {
			safeDefaultMediaRoot = cleanPath
		}
	}

	// 若用户尚未在 Directories 中显式配置，但存在默认本地媒体库 / STRM 目录，补充只读默认根以便开箱即用
	if len(out) == 0 && (safeDefaultMediaRoot != "" || defaultStrmDir != "") {
		if safeDefaultMediaRoot != "" {
			if cleanPath, realPath, valid := a.sanitizePluginLocalRoot(safeDefaultMediaRoot, guardOpts); valid {
				markLocalSeen(cleanPath, realPath)
			}
		}
		if defaultStrmDir != "" {
			if cleanPath, realPath, valid := a.sanitizePluginLocalRoot(defaultStrmDir, guardOpts); valid {
				markLocalSeen(cleanPath, realPath)
			}
		}
		out = append(out, pluginsdk.DirectoryMapping{
			Name:           "default",
			Storage:        "local",
			LibraryStorage: "local",
			LibraryPath:    safeDefaultMediaRoot,
			StrmPath:       defaultStrmDir,
		})
	} else if defaultStrmDir != "" {
		hasStrm := false
		for _, d := range out {
			if strings.TrimSpace(d.StrmPath) != "" {
				hasStrm = true
				break
			}
		}
		if !hasStrm {
			if cleanPath, realPath, valid := a.sanitizePluginLocalRoot(defaultStrmDir, guardOpts); valid {
				markLocalSeen(cleanPath, realPath)
			}
			out = append(out, pluginsdk.DirectoryMapping{
				Name:           "default-strm",
				Storage:        "u115",
				LibraryStorage: "u115",
				StrmPath:       defaultStrmDir,
			})
		}
	}

	// 补充暴露经过安全过滤且尚未覆盖的已启用下载器本地保存根（只读下载目录项，不伪造 library_path/strm_path/monitor_type）
	dlRoots, dlErr := a.collectEnabledDownloaderLocalRoots(ctx)
	if dlErr != nil {
		return nil, dlErr
	}
	for _, rawRoot := range dlRoots {
		cleanPath, realPath, valid := a.sanitizePluginLocalRoot(rawRoot, guardOpts)
		if !valid {
			continue
		}
		if _, dupClean := seenLocal[cleanPath]; dupClean {
			continue
		}
		if _, dupReal := seenLocal[realPath]; dupReal {
			continue
		}
		markLocalSeen(cleanPath, realPath)
		out = append(out, pluginsdk.DirectoryMapping{
			Name:         "downloader",
			Storage:      "local",
			DownloadPath: cleanPath,
		})
	}
	return out, nil
}

// ==================== 2. 受控存储读写 + 115 5 分钟短时 Range 流适配器 ====================

type pluginStorageStreamClaims struct {
	Storage  string `json:"s"`
	PickCode string `json:"pc,omitempty"`
	Path     string `json:"p,omitempty"`
	Name     string `json:"n,omitempty"`
	Exp      int64  `json:"exp"`
}

// SignPluginStorageStreamToken 签发有效期不超过 5 分钟的 115 Range 流代理令牌（零 Cookie 泄露）。
func SignPluginStorageStreamToken(secret, storage, pickCode, cloudPath, name string, ttl time.Duration) (token string, expiresAt int64, err error) {
	if strings.TrimSpace(secret) == "" {
		return "", 0, errors.New("未配置资源签名密钥")
	}
	if ttl <= 0 || ttl > pluginStorageStreamTTL {
		ttl = pluginStorageStreamTTL
	}
	exp := time.Now().Add(ttl).Unix()
	claims := pluginStorageStreamClaims{
		Storage:  strings.TrimSpace(storage),
		PickCode: strings.TrimSpace(pickCode),
		Path:     strings.TrimSpace(cloudPath),
		Name:     strings.TrimSpace(name),
		Exp:      exp,
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", 0, err
	}
	b64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := computeStorageStreamHMAC(secret, b64)
	return b64 + "." + mac, exp, nil
}

// VerifyPluginStorageStreamToken 校验短时存储流代理令牌是否合法且未过期。
func VerifyPluginStorageStreamToken(secret, token string) (*pluginStorageStreamClaims, bool) {
	if strings.TrimSpace(secret) == "" {
		return nil, false
	}
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 {
		return nil, false
	}
	expected := computeStorageStreamHMAC(secret, parts[0])
	if !hmac.Equal([]byte(expected), []byte(parts[1])) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var claims pluginStorageStreamClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, false
	}
	if time.Now().Unix() > claims.Exp {
		return nil, false
	}
	return &claims, true
}

func computeStorageStreamHMAC(secret, payload string) string {
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte("mp-plugin-storage-stream:"))
	_, _ = h.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

type pluginStorageAdapter struct {
	db                     *db.DB
	cloud115               *cloud115.Client
	cloud139               *cloud139.Client
	cloudGuangya           *cloudguangya.Client
	cloudGDrive            *cloudgdrive.Client
	strmWriter             *strm.Writer
	defaultStrmRoot        string
	defaultRedirectBaseURL string
	signSecret             string
	httpClient             *http.Client
}

func isCloud115Slug(storage string) bool {
	s := strings.ToLower(strings.TrimSpace(storage))
	return s == "u115" || s == "115" || s == "cloud115"
}

func normalizePluginStorageSlug(storage string) string {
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

func (a *pluginStorageAdapter) ListFiles(ctx context.Context, storage, dirPath string) ([]pluginsdk.StorageEntry, error) {
	normStorage := normalizePluginStorageSlug(storage)
	switch normStorage {
	case "local":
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
			// 跳过符号链接防止目录越权探测
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			out = append(out, pluginsdk.StorageEntry{
				Name:    e.Name(),
				Path:    filepath.Join(dirPath, e.Name()),
				IsDir:   e.IsDir(),
				Size:    info.Size(),
				ModTime: info.ModTime().Unix(),
				Storage: "local",
			})
		}
		return out, nil

	case "u115":
		if a.cloud115 == nil {
			return nil, errors.New("115 网盘客户端未配置")
		}
		cleanDir := path.Clean("/" + strings.TrimSpace(dirPath))
		cid := "0"
		if cleanDir != "/" {
			item, err := a.cloud115.GetItemStrict(ctx, cleanDir)
			if err != nil {
				return nil, fmt.Errorf("定位 115 目录 %s 失败: %w", cleanDir, err)
			}
			if item == nil {
				return nil, fmt.Errorf("115 目录不存在: %s", cleanDir)
			}
			if !item.IsDir {
				return nil, fmt.Errorf("115 路径不是目录: %s", cleanDir)
			}
			cid = item.FileID
		}
		items, err := a.cloud115.ListDir(ctx, domain.QoSP2Backfill, cid, cleanDir)
		if err != nil {
			return nil, err
		}
		out := make([]pluginsdk.StorageEntry, 0, len(items))
		for _, it := range items {
			out = append(out, pluginsdk.StorageEntry{
				Name:     it.Name,
				Path:     it.Path,
				IsDir:    it.IsDir,
				Size:     it.Size,
				ModTime:  it.ModifyTime,
				Storage:  "u115",
				FileID:   it.FileID,
				PickCode: it.PickCode,
			})
		}
		return out, nil

	case "guangya":
		if a.cloudGuangya == nil {
			return nil, errors.New("光鸭云盘客户端未配置")
		}
		cleanDir := path.Clean("/" + strings.TrimSpace(dirPath))
		parentID := a.cloudGuangya.SnapshotCredential().RootID
		if cleanDir != "/" {
			item, err := a.cloudGuangya.GetItemStrict(ctx, cleanDir)
			if err != nil {
				return nil, fmt.Errorf("定位光鸭目录 %s 失败: %w", cleanDir, err)
			}
			if item == nil {
				return nil, fmt.Errorf("光鸭目录不存在: %s", cleanDir)
			}
			if !item.IsDir {
				return nil, fmt.Errorf("光鸭路径不是目录: %s", cleanDir)
			}
			parentID = item.FileID
		}
		items, err := a.cloudGuangya.ListDir(ctx, parentID, cleanDir)
		if err != nil {
			return nil, err
		}
		out := make([]pluginsdk.StorageEntry, 0, len(items))
		for _, it := range items {
			var modTime int64
			if !it.ModifiedAt.IsZero() {
				modTime = it.ModifiedAt.Unix()
			}
			itemPath := strings.TrimSpace(it.Path)
			if itemPath == "" && strings.TrimSpace(it.Name) != "" {
				itemPath = path.Join(cleanDir, it.Name)
			}
			out = append(out, pluginsdk.StorageEntry{
				Name:    it.Name,
				Path:    itemPath,
				IsDir:   it.IsDir,
				Size:    it.Size,
				ModTime: modTime,
				Storage: "guangya",
				FileID:  it.FileID,
			})
		}
		return out, nil

	case "gdrive":
		if a.cloudGDrive == nil {
			return nil, errors.New("Google Drive 客户端未配置")
		}
		cleanDir := path.Clean("/" + strings.TrimSpace(dirPath))
		parentID := a.cloudGDrive.SnapshotCredential().EffectiveRootID()
		if cleanDir != "/" {
			item, err := a.cloudGDrive.GetItemStrict(ctx, cleanDir)
			if err != nil {
				return nil, fmt.Errorf("定位 Google Drive 目录 %s 失败: %w", cleanDir, err)
			}
			if item == nil {
				return nil, fmt.Errorf("Google Drive 目录不存在: %s", cleanDir)
			}
			if !item.IsDir {
				return nil, fmt.Errorf("Google Drive 路径不是目录: %s", cleanDir)
			}
			parentID = item.FileID
		}
		items, err := a.cloudGDrive.ListDir(ctx, parentID, cleanDir)
		if err != nil {
			return nil, err
		}
		out := make([]pluginsdk.StorageEntry, 0, len(items))
		for _, it := range items {
			var modTime int64
			if !it.ModifiedAt.IsZero() {
				modTime = it.ModifiedAt.Unix()
			}
			itemPath := strings.TrimSpace(it.Path)
			if itemPath == "" && strings.TrimSpace(it.Name) != "" {
				itemPath = path.Join(cleanDir, it.Name)
			}
			out = append(out, pluginsdk.StorageEntry{
				Name:    it.Name,
				Path:    itemPath,
				IsDir:   it.IsDir,
				Size:    it.Size,
				ModTime: modTime,
				Storage: "gdrive",
				FileID:  it.FileID,
			})
		}
		return out, nil

	case "u139":
		if a.cloud139 == nil {
			return nil, errors.New("移动云盘客户端未配置")
		}
		cleanDir := path.Clean("/" + strings.TrimSpace(dirPath))
		item, err := a.cloud139.GetItemStrict(ctx, cleanDir)
		if err != nil {
			return nil, fmt.Errorf("定位移动云盘目录 %s 失败: %w", cleanDir, err)
		}
		if item == nil {
			return nil, fmt.Errorf("移动云盘目录不存在: %s", cleanDir)
		}
		if !item.IsDir {
			return nil, fmt.Errorf("移动云盘路径不是目录: %s", cleanDir)
		}
		items, err := a.cloud139.ListDir(ctx, item.FileID, cleanDir)
		if err != nil {
			return nil, err
		}
		out := make([]pluginsdk.StorageEntry, 0, len(items))
		for _, it := range items {
			itemPath := strings.TrimSpace(it.Path)
			if itemPath == "" && strings.TrimSpace(it.Name) != "" {
				itemPath = path.Join(cleanDir, it.Name)
			}
			out = append(out, pluginsdk.StorageEntry{
				Name:    it.Name,
				Path:    itemPath,
				IsDir:   it.IsDir,
				Size:    it.Size,
				ModTime: it.ModifyTime,
				Storage: "u139",
				FileID:  it.FileID,
			})
		}
		return out, nil

	default:
		return nil, fmt.Errorf("不支持的存储类型: %s", storage)
	}
}

func (a *pluginStorageAdapter) OpenRead(ctx context.Context, req pluginhost.StorageReadRequest) (*pluginhost.StorageReadResult, error) {
	normStorage := normalizePluginStorageSlug(req.Storage)
	switch normStorage {
	case "local":
		f, err := os.Open(req.Path)
		if err != nil {
			return nil, err
		}
		st, sErr := f.Stat()
		if sErr != nil {
			_ = f.Close()
			return nil, sErr
		}
		if st.IsDir() {
			_ = f.Close()
			return nil, errors.New("目标路径为目录，不能按文件读取")
		}
		return &pluginhost.StorageReadResult{
			Stream:  f,
			Name:    st.Name(),
			Size:    st.Size(),
			ModTime: st.ModTime(),
		}, nil

	case "u115":
		if a.cloud115 == nil {
			return nil, errors.New("115 网盘客户端未配置")
		}

		pickCode := strings.TrimSpace(req.PickCode)
		cloudPath := strings.TrimSpace(req.Path)
		var fileName string
		var fileSize int64

		if pickCode == "" && cloudPath != "" {
			// 先查本地 strm_record 索引加速定位 pick_code，未命中再实时查 115 目录树
			if a.db != nil {
				if rec, _ := a.db.GetStrmByPath(ctx, cloudPath); rec != nil && rec.PickCode != "" && normalizePluginStorageSlug(rec.StorageSlug) == "u115" {
					pickCode = rec.PickCode
					fileSize = rec.FileSize
					if rec.CloudPath != "" {
						cloudPath = rec.CloudPath
					}
				} else if rec, _ := a.db.GetStrmByRelPath(ctx, strings.TrimPrefix(cloudPath, "/")); rec != nil && rec.PickCode != "" && normalizePluginStorageSlug(rec.StorageSlug) == "u115" {
					pickCode = rec.PickCode
					fileSize = rec.FileSize
					if rec.CloudPath != "" {
						cloudPath = rec.CloudPath
					}
				}
			}
			if pickCode == "" {
				item, err := a.cloud115.GetItemStrict(ctx, cloudPath)
				if err != nil {
					return nil, fmt.Errorf("定位 115 文件失败: %w", err)
				}
				if item == nil || item.IsDir {
					return nil, fmt.Errorf("115 文件不存在或为目录: %s", cloudPath)
				}
				pickCode = item.PickCode
				fileName = item.Name
				fileSize = item.Size
			}
		}
		if fileName == "" && cloudPath != "" {
			fileName = path.Base(cloudPath)
		}
		if pickCode == "" {
			return nil, errors.New("115 存储读取缺少有效的 pick_code 或可定位路径")
		}

		// mode=url：签发 5 分钟短时 Range 流 URL（经宿主/Neo-Warp 转发，不含 115 Cookie/Token）
		if strings.EqualFold(strings.TrimSpace(req.Mode), "url") {
			tok, exp, err := SignPluginStorageStreamToken(a.signSecret, "u115", pickCode, cloudPath, fileName, pluginStorageStreamTTL)
			if err != nil {
				return nil, err
			}
			origin := a.resolveStreamOrigin(ctx)
			streamURL := fmt.Sprintf("%s/api/v1/plugin/storage-stream?token=%s", origin, url.QueryEscape(tok))
			return &pluginhost.StorageReadResult{
				ShortURL: &pluginsdk.StorageReadURLResponse{
					URL:       streamURL,
					ExpiresAt: exp,
					Size:      fileSize,
					Storage:   "u115",
				},
			}, nil
		}

		// mode=stream：宿主内部代请求 115 直链并流式透传（透传 Range 请求头，115 Cookie 永不出宿主）
		link, err := a.cloud115.ResolveDirectLink(ctx, domain.CloudLinkRequest{
			StorageSlug: "u115",
			PickCode:    pickCode,
			CloudPath:   cloudPath,
			Priority:    domain.QoSP1Transfer,
		})
		if err != nil {
			return nil, fmt.Errorf("解析 115 读取直链失败: %w", err)
		}
		return proxyCloudDirectLinkStream(ctx, a.httpClient, link, req.RangeHeader, fileName)

	case "guangya":
		if a.cloudGuangya == nil {
			return nil, errors.New("光鸭云盘客户端未配置")
		}
		if strings.EqualFold(strings.TrimSpace(req.Mode), "url") {
			return nil, errors.New("光鸭云盘暂不支持 mode=url 短时流地址，请使用 mode=stream")
		}
		rawPath := strings.TrimSpace(req.Path)
		if rawPath == "" {
			return nil, errors.New("光鸭存储读取缺少有效路径")
		}
		cloudPath := path.Clean("/" + rawPath)
		item, err := a.cloudGuangya.GetItemStrict(ctx, cloudPath)
		if err != nil {
			return nil, fmt.Errorf("定位光鸭文件失败: %w", err)
		}
		if item == nil || item.IsDir {
			return nil, fmt.Errorf("光鸭文件不存在或为目录: %s", cloudPath)
		}
		fileName := strings.TrimSpace(item.Name)
		if fileName == "" {
			fileName = path.Base(cloudPath)
		}
		link, err := a.cloudGuangya.ResolveDirectLink(ctx, domain.CloudLinkRequest{
			StorageSlug:  "guangya",
			RemoteFileID: item.FileID,
			CloudPath:    cloudPath,
			Priority:     domain.QoSP1Transfer,
		})
		if err != nil {
			return nil, fmt.Errorf("解析光鸭读取直链失败: %w", err)
		}
		return proxyCloudDirectLinkStream(ctx, a.httpClient, link, req.RangeHeader, fileName)

	case "gdrive":
		if a.cloudGDrive == nil {
			return nil, errors.New("Google Drive 客户端未配置")
		}
		if strings.EqualFold(strings.TrimSpace(req.Mode), "url") {
			return nil, errors.New("Google Drive 不支持 mode=url 裸直链，请使用 mode=stream")
		}
		rawPath := strings.TrimSpace(req.Path)
		if rawPath == "" {
			return nil, errors.New("Google Drive 存储读取缺少有效路径")
		}
		cloudPath := path.Clean("/" + rawPath)
		item, err := a.cloudGDrive.GetItemStrict(ctx, cloudPath)
		if err != nil {
			return nil, fmt.Errorf("定位 Google Drive 文件失败: %w", err)
		}
		if item == nil || item.IsDir {
			return nil, fmt.Errorf("Google Drive 文件不存在或为目录: %s", cloudPath)
		}
		fileName := strings.TrimSpace(item.Name)
		if fileName == "" {
			fileName = path.Base(cloudPath)
		}
		link, err := a.cloudGDrive.ResolveDirectLink(ctx, domain.CloudLinkRequest{
			StorageSlug:  "gdrive",
			RemoteFileID: item.FileID,
			CloudPath:    cloudPath,
			Priority:     domain.QoSP1Transfer,
		})
		if err != nil {
			return nil, fmt.Errorf("解析 Google Drive 读取流失败: %w", err)
		}
		cli, cerr := a.cloudGDrive.StreamHTTPClient(ctx)
		if cerr != nil {
			return nil, cerr
		}
		return proxyCloudDirectLinkStream(ctx, cli, link, req.RangeHeader, fileName)

	case "u139":
		if a.cloud139 == nil {
			return nil, errors.New("移动云盘客户端未配置")
		}
		if strings.EqualFold(strings.TrimSpace(req.Mode), "url") {
			return nil, errors.New("移动云盘暂不支持 mode=url 短时流地址，请使用 mode=stream")
		}
		rawPath := strings.TrimSpace(req.Path)
		if rawPath == "" {
			return nil, errors.New("移动云盘存储读取缺少有效路径")
		}
		cloudPath := path.Clean("/" + rawPath)
		item, err := a.cloud139.GetItemStrict(ctx, cloudPath)
		if err != nil {
			return nil, fmt.Errorf("定位移动云盘文件失败: %w", err)
		}
		if item == nil || item.IsDir {
			return nil, fmt.Errorf("移动云盘文件不存在或为目录: %s", cloudPath)
		}
		fileName := strings.TrimSpace(item.Name)
		if fileName == "" {
			fileName = path.Base(cloudPath)
		}
		link, err := a.cloud139.ResolveDirectLink(ctx, domain.CloudLinkRequest{
			StorageSlug:  "u139",
			RemoteFileID: item.FileID,
			CloudPath:    cloudPath,
			Priority:     domain.QoSP1Transfer,
		})
		if err != nil {
			return nil, fmt.Errorf("解析移动云盘读取直链失败: %w", err)
		}
		return proxyCloudDirectLinkStream(ctx, a.httpClient, link, req.RangeHeader, fileName)

	default:
		return nil, fmt.Errorf("不支持的存储读取类型: %s", req.Storage)
	}
}

func (a *pluginStorageAdapter) resolveStreamOrigin(ctx context.Context) string {
	var raw string
	if a.strmWriter != nil {
		raw = strings.TrimSpace(a.strmWriter.RedirectBaseURL())
	}
	if raw == "" && a.db != nil {
		raw = LoadStrmRuntimeConfig(ctx, a.db, a.defaultStrmRoot, a.defaultRedirectBaseURL).EffectiveRedirectURL
	}
	if raw == "" {
		raw = strings.TrimSpace(a.defaultRedirectBaseURL)
	}
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

func proxyCloudDirectLinkStream(ctx context.Context, cli *http.Client, link *domain.CloudDirectLink, rangeHeader, fallbackName string) (*pluginhost.StorageReadResult, error) {
	if link == nil || strings.TrimSpace(link.URL) == "" {
		return nil, errors.New("云端直链为空")
	}
	upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range link.Headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			upstreamReq.Header.Set(k, v)
		}
	}
	if strings.TrimSpace(rangeHeader) != "" {
		upstreamReq.Header.Set("Range", strings.TrimSpace(rangeHeader))
	}
	httpCli := cli
	if httpCli == nil {
		httpCli = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := httpCli.Do(upstreamReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("上游存储流返回 HTTP %d", resp.StatusCode)
	}
	return &pluginhost.StorageReadResult{
		Stream:       resp.Body,
		Name:         fallbackName,
		Size:         resp.ContentLength,
		ContentType:  resp.Header.Get("Content-Type"),
		StatusCode:   resp.StatusCode,
		ContentRange: resp.Header.Get("Content-Range"),
	}, nil
}

func (a *pluginStorageAdapter) WriteFile(ctx context.Context, req pluginhost.StorageWriteFileRequest, content io.Reader) (*pluginsdk.StorageWriteResponse, error) {
	switch req.Target {
	case pluginsdk.StorageWriteTargetLibraryLocal, pluginsdk.StorageWriteTargetStrmDir:
		if !req.Overwrite {
			if _, err := os.Stat(req.Path); err == nil {
				return nil, fmt.Errorf("目标文件已存在且未开启 overwrite: %s", req.Path)
			}
		}
		dir := filepath.Dir(req.Path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		tmpF, err := os.CreateTemp(dir, ".mp-plugin-write-*")
		if err != nil {
			return nil, err
		}
		tmpPath := tmpF.Name()
		n, copyErr := io.Copy(tmpF, content)
		closeErr := tmpF.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(tmpPath)
			if copyErr != nil {
				return nil, copyErr
			}
			return nil, closeErr
		}
		if err := os.Chmod(tmpPath, 0o644); err != nil {
			_ = os.Remove(tmpPath)
			return nil, err
		}
		if err := os.Rename(tmpPath, req.Path); err != nil {
			_ = os.Remove(tmpPath)
			return nil, err
		}
		return &pluginsdk.StorageWriteResponse{
			Success: true,
			Path:    req.Path,
			Target:  req.Target,
			Size:    n,
		}, nil

	case pluginsdk.StorageWriteTargetCloud:
		cleanCloudPath := path.Clean("/" + strings.TrimSpace(req.Path))
		cloudDir := path.Dir(cleanCloudPath)
		fileName := path.Base(cleanCloudPath)
		if fileName == "" || fileName == "." || fileName == "/" {
			return nil, errors.New("无效的云端目标文件名")
		}
		// 严格按归一化 req.Storage 路由，显式空值兼容历史 115 默认；严禁非 u115 存储落入 a.cloud115。
		cloudStorage := "u115"
		if strings.TrimSpace(req.Storage) != "" {
			cloudStorage = normalizePluginStorageSlug(req.Storage)
		}

		switch cloudStorage {
		case "u115":
			if a.cloud115 == nil {
				return nil, errors.New("115 云端上传网关未配置")
			}
			if !req.Overwrite {
				if existing, err := a.cloud115.GetItemStrict(ctx, cleanCloudPath); err == nil && existing != nil {
					return nil, fmt.Errorf("115 云端文件已存在且未开启 overwrite: %s", cleanCloudPath)
				}
			}
			tmpF, err := os.CreateTemp("", "mp-plugin-cloud-up-*")
			if err != nil {
				return nil, err
			}
			tmpPath := tmpF.Name()
			defer os.Remove(tmpPath)
			n, copyErr := io.Copy(tmpF, content)
			closeErr := tmpF.Close()
			if copyErr != nil || closeErr != nil {
				if copyErr != nil {
					return nil, copyErr
				}
				return nil, closeErr
			}
			targetDir, err := a.cloud115.EnsureFolder(ctx, cloudDir)
			if err != nil {
				return nil, fmt.Errorf("准备 115 目标目录 %s 失败: %w", cloudDir, err)
			}
			// 若开启 overwrite 且目标已存在，先删除旧文件再走 115 限速队列上传
			if req.Overwrite {
				if existing, err := a.cloud115.GetItemStrict(ctx, cleanCloudPath); err == nil && existing != nil {
					if existing.IsDir {
						return nil, fmt.Errorf("115 目标路径为目录，禁止覆盖写入: %s", cleanCloudPath)
					}
					_ = a.cloud115.Delete(ctx, *existing)
				}
			}
			// 走 115 客户端内置 QoS 限速队列与秒传/分片上传
			outcome, err := a.cloud115.UploadWithOptions(ctx, *targetDir, tmpPath, fileName, cloud115.UploadOptions{})
			if err != nil {
				return nil, fmt.Errorf("上传文件至 115 失败: %w", err)
			}
			finalPath := cleanCloudPath
			if outcome != nil && outcome.Item != nil && outcome.Item.Path != "" {
				finalPath = outcome.Item.Path
			}
			return &pluginsdk.StorageWriteResponse{
				Success: true,
				Path:    finalPath,
				Target:  req.Target,
				Size:    n,
				Message: "已通过 115 限速队列写入云端",
			}, nil

		case "guangya":
			if a.cloudGuangya == nil {
				return nil, errors.New("光鸭云盘上传网关未配置")
			}
			if !req.Overwrite {
				if existing, err := a.cloudGuangya.GetItemStrict(ctx, cleanCloudPath); err == nil && existing != nil {
					return nil, fmt.Errorf("光鸭云端文件已存在且未开启 overwrite: %s", cleanCloudPath)
				}
			}
			tmpF, err := os.CreateTemp("", "mp-plugin-cloud-up-*")
			if err != nil {
				return nil, err
			}
			tmpPath := tmpF.Name()
			defer os.Remove(tmpPath)
			n, copyErr := io.Copy(tmpF, content)
			closeErr := tmpF.Close()
			if copyErr != nil || closeErr != nil {
				if copyErr != nil {
					return nil, copyErr
				}
				return nil, closeErr
			}
			targetDir, err := a.cloudGuangya.EnsureFolder(ctx, cloudDir)
			if err != nil {
				return nil, fmt.Errorf("准备光鸭目标目录 %s 失败: %w", cloudDir, err)
			}
			if req.Overwrite {
				if existing, err := a.cloudGuangya.GetItemStrict(ctx, cleanCloudPath); err == nil && existing != nil {
					if existing.IsDir {
						return nil, fmt.Errorf("光鸭目标路径为目录，禁止覆盖写入: %s", cleanCloudPath)
					}
					if strings.TrimSpace(existing.FileID) != "" {
						_ = a.cloudGuangya.Delete(ctx, []string{existing.FileID})
					}
				}
			}
			if _, err := a.cloudGuangya.UploadWithOptions(ctx, *targetDir, tmpPath, fileName, cloudguangya.UploadOptions{}); err != nil {
				return nil, fmt.Errorf("上传文件至光鸭云盘失败: %w", err)
			}
			return &pluginsdk.StorageWriteResponse{
				Success: true,
				Path:    cleanCloudPath,
				Target:  req.Target,
				Size:    n,
				Message: "已写入光鸭云盘",
			}, nil

		case "gdrive":
			if a.cloudGDrive == nil {
				return nil, errors.New("Google Drive 上传网关未配置")
			}
			tmpF, err := os.CreateTemp("", "mp-plugin-gdrive-up-*")
			if err != nil {
				return nil, err
			}
			tmpPath := tmpF.Name()
			defer os.Remove(tmpPath)
			n, copyErr := io.Copy(tmpF, content)
			closeErr := tmpF.Close()
			if copyErr != nil || closeErr != nil {
				if copyErr != nil {
					return nil, copyErr
				}
				return nil, closeErr
			}
			targetDir, err := a.cloudGDrive.EnsureFolder(ctx, cloudDir)
			if err != nil {
				return nil, fmt.Errorf("准备 Google Drive 目标目录 %s 失败: %w", cloudDir, err)
			}
			if _, err := a.cloudGDrive.UploadWithOptions(ctx, *targetDir, tmpPath, fileName, cloudgdrive.UploadOptions{Overwrite: req.Overwrite}); err != nil {
				return nil, fmt.Errorf("上传文件至 Google Drive 失败: %w", err)
			}
			return &pluginsdk.StorageWriteResponse{
				Success: true,
				Path:    cleanCloudPath,
				Target:  req.Target,
				Size:    n,
				Message: "已写入 Google Drive",
			}, nil

		case "u139":
			if a.cloud139 == nil {
				return nil, errors.New("移动云盘上传网关未配置")
			}
			if !req.Overwrite {
				if existing, err := a.cloud139.GetItemStrict(ctx, cleanCloudPath); err == nil && existing != nil {
					return nil, fmt.Errorf("移动云盘文件已存在且未开启 overwrite: %s", cleanCloudPath)
				}
			}
			tmpF, err := os.CreateTemp("", "mp-plugin-cloud-up-*")
			if err != nil {
				return nil, err
			}
			tmpPath := tmpF.Name()
			defer os.Remove(tmpPath)
			n, copyErr := io.Copy(tmpF, content)
			closeErr := tmpF.Close()
			if copyErr != nil || closeErr != nil {
				if copyErr != nil {
					return nil, copyErr
				}
				return nil, closeErr
			}
			targetDir, err := a.cloud139.EnsureFolder(ctx, cloudDir)
			if err != nil {
				return nil, fmt.Errorf("准备移动云盘目标目录 %s 失败: %w", cloudDir, err)
			}
			if req.Overwrite {
				if existing, err := a.cloud139.GetItemStrict(ctx, cleanCloudPath); err == nil && existing != nil {
					if existing.IsDir {
						return nil, fmt.Errorf("移动云盘目标路径为目录，禁止覆盖写入: %s", cleanCloudPath)
					}
					if strings.TrimSpace(existing.FileID) != "" {
						_ = a.cloud139.Trash(ctx, []string{existing.FileID}, false)
					}
				}
			}
			outcome, err := a.cloud139.UploadWithOptions(ctx, *targetDir, tmpPath, fileName, cloud139.UploadOptions{})
			if err != nil {
				return nil, fmt.Errorf("上传文件至移动云盘失败: %w", err)
			}
			finalPath := cleanCloudPath
			if outcome != nil && outcome.Item != nil && strings.TrimSpace(outcome.Item.Path) != "" {
				finalPath = outcome.Item.Path
			}
			return &pluginsdk.StorageWriteResponse{
				Success: true,
				Path:    finalPath,
				Target:  req.Target,
				Size:    n,
				Message: "已写入移动云盘",
			}, nil

		default:
			return nil, fmt.Errorf("不支持的云端写入存储类型: %s", req.Storage)
		}

	default:
		return nil, fmt.Errorf("不支持的写入目标: %s", req.Target)
	}
}

// ==================== 3. NeoLex v2 识别适配器 ====================

type pluginMediaRecognizeAdapter struct {
	recognizer domain.MediaRecognizer
	mediaChain *chain.MediaChain
	tmdb       *metadata.TMDBClient
	douban     *metadata.DoubanClient
}

// extractPluginSeasonAirDates 按严格白名单从 MediaInfo.Extra["seasons_air_dates"] 提取逐季规范化开播日期（YYYY-MM-DD）。
// 兼容内存强类型 map[int]string / map[string]string 以及缓存 JSON 反序列化后的 map[string]any，
// 自动丢弃非法季号、无效日期及非白名单敏感键，绝不回退整剧首播日期。
func extractPluginSeasonAirDates(extra map[string]any) map[int]string {
	if len(extra) == 0 {
		return nil
	}
	raw, ok := extra["seasons_air_dates"]
	if !ok || raw == nil {
		return nil
	}
	out := make(map[int]string)
	add := func(seasonNum int, rawDate string) {
		if seasonNum < 0 {
			return
		}
		if norm := normalizePluginReleaseDate(rawDate); norm != "" {
			out[seasonNum] = norm
		}
	}
	switch v := raw.(type) {
	case map[int]string:
		for sn, dt := range v {
			add(sn, dt)
		}
	case map[string]string:
		for k, dt := range v {
			if sn, err := strconv.Atoi(strings.TrimSpace(k)); err == nil {
				add(sn, dt)
			}
		}
	case map[int]any:
		for sn, val := range v {
			if dt, ok := val.(string); ok {
				add(sn, dt)
			}
		}
	case map[string]any:
		for k, val := range v {
			sn, err := strconv.Atoi(strings.TrimSpace(k))
			if err != nil {
				continue
			}
			if dt, ok := val.(string); ok {
				add(sn, dt)
			}
		}
	default:
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatPluginSeasons(sm map[int][]int) ([]map[string]any, int) {
	return formatPluginSeasonsWithAirDates(sm, nil)
}

func formatPluginSeasonsWithAirDates(sm map[int][]int, seasonAirDates map[int]string) ([]map[string]any, int) {
	keySet := make(map[int]struct{}, len(sm)+len(seasonAirDates))
	for k := range sm {
		if k >= 0 {
			keySet[k] = struct{}{}
		}
	}
	normDates := make(map[int]string, len(seasonAirDates))
	for k, raw := range seasonAirDates {
		if k < 0 {
			continue
		}
		if norm := normalizePluginReleaseDate(raw); norm != "" {
			normDates[k] = norm
			keySet[k] = struct{}{}
		}
	}
	if len(keySet) == 0 {
		return nil, 0
	}
	keys := make([]int, 0, len(keySet))
	posCount := 0
	for k := range keySet {
		keys = append(keys, k)
		if k > 0 {
			posCount++
		}
	}
	sort.Ints(keys)
	seasons := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		srcEps := sm[k]
		eps := make([]int, len(srcEps))
		copy(eps, srcEps)
		item := map[string]any{
			"season_number": k,
			"episodes":      eps,
			"episode_count": len(eps),
		}
		if airDate := normDates[k]; airDate != "" {
			item["air_date"] = airDate
		}
		seasons = append(seasons, item)
	}
	return seasons, posCount
}

func normalizeRecognizedMediaSource(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "themoviedb", metadata.SourceTMDB:
		return metadata.SourceTMDB
	case metadata.SourceDouban:
		return metadata.SourceDouban
	case metadata.SourceBangumi:
		return metadata.SourceBangumi
	case metadata.SourceIMDB, "imdb_id":
		return metadata.SourceIMDB
	case metadata.SourceTVDB:
		return metadata.SourceTVDB
	case metadata.SourceAniList:
		return metadata.SourceAniList
	default:
		return ""
	}
}

func extractMediaAniListID(m *domain.MediaInfo) int {
	if m == nil || len(m.Extra) == 0 {
		return 0
	}
	switch v := m.Extra["anilist_id"].(type) {
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return int(v)
		}
	case float64:
		if v > 0 {
			return int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// resolveRecognizedMediaIdentity 从真实命中的 domain.MediaInfo 中提取规范化的 (media_source, media_id)。
// 仅当存在至少一个有效权威外部身份时返回非空对，杜绝无身份空壳或请求参数回显被误判为已识别。
func resolveRecognizedMediaIdentity(m *domain.MediaInfo) (string, string) {
	if m == nil {
		return "", ""
	}
	tmdbID := ""
	if m.TMDBID > 0 {
		tmdbID = strconv.Itoa(m.TMDBID)
	}
	doubanID := metadata.ExtractDoubanID(m.DoubanID)
	bangumiID := ""
	if m.BangumiID > 0 {
		bangumiID = strconv.Itoa(m.BangumiID)
	}
	imdbID := ""
	if norm, err := metadata.NormalizeIMDBID(m.IMDBID); err == nil {
		imdbID = norm
	}
	tvdbID := strings.TrimSpace(m.TVDBID)
	anilistID := ""
	if aid := extractMediaAniListID(m); aid > 0 {
		anilistID = strconv.Itoa(aid)
	}

	switch normalizeRecognizedMediaSource(m.Source) {
	case metadata.SourceTMDB:
		if tmdbID != "" {
			return metadata.SourceTMDB, tmdbID
		}
	case metadata.SourceDouban:
		if doubanID != "" {
			return metadata.SourceDouban, doubanID
		}
	case metadata.SourceBangumi:
		if bangumiID != "" {
			return metadata.SourceBangumi, bangumiID
		}
	case metadata.SourceIMDB:
		if imdbID != "" {
			return metadata.SourceIMDB, imdbID
		}
	case metadata.SourceTVDB:
		if tvdbID != "" {
			return metadata.SourceTVDB, tvdbID
		}
	case metadata.SourceAniList:
		if anilistID != "" {
			return metadata.SourceAniList, anilistID
		}
	}

	switch {
	case tmdbID != "":
		return metadata.SourceTMDB, tmdbID
	case doubanID != "":
		return metadata.SourceDouban, doubanID
	case bangumiID != "":
		return metadata.SourceBangumi, bangumiID
	case imdbID != "":
		return metadata.SourceIMDB, imdbID
	case tvdbID != "":
		return metadata.SourceTVDB, tvdbID
	case anilistID != "":
		return metadata.SourceAniList, anilistID
	default:
		return "", ""
	}
}

// classifyRecognizeErrorCode 将元数据查询异常归类为短小脱敏枚举码，严禁透出原始 URL、IP、凭据或内部错误堆栈。
func classifyRecognizeErrorCode(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return pluginsdk.MediaRecognizeErrTimeout
	case errors.Is(err, context.Canceled):
		return pluginsdk.MediaRecognizeErrCanceled
	case errors.Is(err, metadata.ErrMetadataProviderUnavailable), errors.Is(err, pluginhost.ErrMetadataUnavailable):
		return pluginsdk.MediaRecognizeErrUnavailable
	case metadata.IsTMDBRateLimitError(err), errors.Is(err, metadata.ErrDoubanRateLimited):
		return pluginsdk.MediaRecognizeErrRateLimited
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return pluginsdk.MediaRecognizeErrTimeout
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "context canceled") || strings.Contains(low, "operation was canceled"):
		return pluginsdk.MediaRecognizeErrCanceled
	case strings.Contains(low, "deadline exceeded") || strings.Contains(low, "timeout") || strings.Contains(low, "timed out"):
		return pluginsdk.MediaRecognizeErrTimeout
	case strings.Contains(low, "429") || strings.Contains(low, "too many requests") || strings.Contains(low, "rate limit") || strings.Contains(low, "限流"):
		return pluginsdk.MediaRecognizeErrRateLimited
	case isTMDBUnavailableErr(err) || strings.Contains(low, "未配置") || strings.Contains(low, "未装配") || strings.Contains(low, "不可用"):
		return pluginsdk.MediaRecognizeErrUnavailable
	default:
		return pluginsdk.MediaRecognizeErrUpstreamError
	}
}

func (a *pluginMediaRecognizeAdapter) Recognize(ctx context.Context, req pluginsdk.MediaRecognizeRequest) (*pluginsdk.MediaRecognizeResponse, error) {
	if a.recognizer == nil && a.mediaChain == nil && a.tmdb == nil && a.douban == nil {
		return nil, errors.New("媒体识别引擎未初始化")
	}
	title := strings.TrimSpace(req.Title)
	yearHint := strings.TrimSpace(req.Year)
	doubanID := strings.TrimSpace(req.DoubanID)
	reqMediaType := domain.NormalizeMediaType(req.MediaType)
	dirChain := append([]string(nil), req.DirChain...)
	isFile := req.IsFile
	if req.Path != "" {
		clean := filepath.ToSlash(strings.TrimSpace(req.Path))
		if title == "" {
			title = path.Base(clean)
		}
		if len(dirChain) == 0 {
			dirPart := path.Dir(clean)
			for _, seg := range strings.Split(dirPart, "/") {
				if seg != "" && seg != "." {
					dirChain = append(dirChain, seg)
				}
			}
		}
		isFile = true
	}
	if title == "" && req.TMDBID <= 0 && doubanID == "" {
		return nil, errors.New("title 与 path 不能同时为空")
	}

	var parsed *domain.ParsedMedia
	var mediaInfo *domain.MediaInfo
	var doubanReleaseDate string
	var doubanInfo *domain.MediaInfo
	var err error
	var tmdbDetailErr error
	var metaErr error
	var metadataUnavailable bool

	// 若仅传入 DoubanID，先借助宿主豆瓣客户端回填标题/年份/类型，避免空输入静默返回空结果
	if title == "" && req.TMDBID <= 0 && doubanID != "" {
		if a.douban == nil {
			return nil, errors.New("未配置豆瓣客户端，无法仅通过 douban_id 识别")
		}
		dInfo, derr := a.douban.GetSubject(ctx, metadata.ExtractDoubanID(doubanID))
		if derr != nil {
			return nil, derr
		}
		if dInfo == nil || strings.TrimSpace(dInfo.Title) == "" {
			return nil, fmt.Errorf("未找到豆瓣条目: %s", doubanID)
		}
		doubanInfo = dInfo
		title = strings.TrimSpace(dInfo.Title)
		if yearHint == "" {
			yearHint = strings.TrimSpace(dInfo.Year)
		}
		doubanReleaseDate = normalizePluginReleaseDate(dInfo.ReleaseDate)
		if reqMediaType == domain.MediaTypeUnknown && dInfo.Type != domain.MediaTypeUnknown {
			reqMediaType = dInfo.Type
		}
	}

	// 若调用方显式指定了 TMDBID，直接查 TMDB 详情（未指定类型时优先电影、失败回退剧集），仅此时预先 Parse 保留季号
	tmdbQueried := false
	if req.TMDBID > 0 {
		if a.tmdb != nil {
			tmdbQueried = true
			if title != "" && a.recognizer != nil {
				parsed, _ = a.recognizer.Parse(ctx, title, req.Subtitle, dirChain, isFile)
			}
			mt := reqMediaType
			if mt == domain.MediaTypeUnknown && parsed != nil {
				mt = parsed.Type
			}
			var mi *domain.MediaInfo
			var derr error
			if mt == domain.MediaTypeUnknown {
				detail, err1 := a.tmdb.GetDetail(ctx, domain.MediaTypeMovie, req.TMDBID, 0, "")
				if err1 == nil && detail != nil {
					m := detail.Media
					mi = &m
				} else {
					tvDetail, err2 := a.tmdb.GetDetail(ctx, domain.MediaTypeTV, req.TMDBID, 0, "")
					if err2 == nil && tvDetail != nil {
						m := tvDetail.Media
						mi = &m
					} else if err1 != nil && !isTMDBNotFoundErr(err1) {
						derr = err1
					} else if err2 != nil && !isTMDBNotFoundErr(err2) {
						derr = err2
					} else if err1 != nil {
						derr = err1
					} else {
						derr = err2
					}
				}
			} else {
				detail, err1 := a.tmdb.GetDetail(ctx, mt, req.TMDBID, 0, "")
				if err1 == nil && detail != nil {
					m := detail.Media
					mi = &m
				} else {
					derr = err1
				}
			}
			if mi != nil {
				mediaInfo = mi
			} else {
				tmdbDetailErr = derr
				if title == "" && derr != nil {
					err = derr
				}
			}
		} else if title == "" {
			metadataUnavailable = true
		}
	}

	if mediaInfo == nil && title != "" {
		if a.mediaChain != nil {
			if !a.mediaChain.HasMetadata() {
				metadataUnavailable = true
			}
			recTitle := title
			if yearHint != "" && !strings.Contains(recTitle, yearHint) {
				recTitle = recTitle + " (" + yearHint + ")"
			}
			rCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			p2, mi2, rerr := a.mediaChain.Recognize(rCtx, recTitle, req.Subtitle, dirChain, isFile)
			cancel()
			if p2 != nil {
				parsed = p2
			}
			mediaInfo = mi2
			err = rerr
			if rerr != nil && !errors.Is(rerr, metadata.ErrNoMetadataResult) {
				metaErr = rerr
			}
		} else if !tmdbQueried {
			metadataUnavailable = true
		}
	}
	if mediaInfo == nil && doubanInfo != nil {
		mediaInfo = doubanInfo
	}
	if parsed == nil && a.recognizer != nil && title != "" {
		parsed, err = a.recognizer.Parse(ctx, title, req.Subtitle, dirChain, isFile)
	}
	if err != nil && parsed == nil && mediaInfo == nil {
		return nil, err
	}

	res := &pluginsdk.MediaRecognizeResponse{
		Title:       title,
		Year:        yearHint,
		ReleaseDate: doubanReleaseDate,
		Season:      req.Season,
		DoubanID:    doubanID,
	}
	if reqMediaType != domain.MediaTypeUnknown {
		res.Type = string(reqMediaType)
	}
	if parsed != nil {
		if parsed.Title != "" {
			res.Title = parsed.Title
		}
		res.EnTitle = parsed.ENName
		if parsed.Year != "" {
			res.Year = parsed.Year
		}
		if parsed.Type != "" && parsed.Type != domain.MediaTypeUnknown {
			res.Type = string(parsed.Type)
		}
		if parsed.BeginSeason != nil {
			res.Season = parsed.BeginSeason
		}
		res.Episode = parsed.BeginEpisode
		res.EpisodeEnd = parsed.EndEpisode
		res.Resolution = parsed.ResourcePix
		res.VideoCodec = parsed.VideoEncode
		res.AudioCodec = parsed.AudioEncode
		res.ReleaseGroup = parsed.ResourceTeam
	}
	if mediaInfo != nil {
		if mediaInfo.Title != "" {
			res.Title = mediaInfo.Title
		}
		if mediaInfo.OriginalTitle != "" {
			res.OriginalTitle = mediaInfo.OriginalTitle
		}
		if mediaInfo.EnTitle != "" && res.EnTitle == "" {
			res.EnTitle = mediaInfo.EnTitle
		}
		if mediaInfo.Year != "" {
			res.Year = mediaInfo.Year
		}
		if rd := normalizePluginReleaseDate(mediaInfo.ReleaseDate); rd != "" {
			res.ReleaseDate = rd
		}
		if mediaInfo.TMDBID > 0 {
			res.TMDBID = mediaInfo.TMDBID
		}
		if mediaInfo.IMDBID != "" {
			res.IMDBID = mediaInfo.IMDBID
		}
		if mediaInfo.DoubanID != "" {
			res.DoubanID = mediaInfo.DoubanID
		}
		if mediaInfo.Type != "" && mediaInfo.Type != domain.MediaTypeUnknown {
			res.Type = string(mediaInfo.Type)
		}
		res.Poster = mediaInfo.PosterPath
		res.Backdrop = mediaInfo.BackdropPath
		res.Overview = mediaInfo.Overview
		res.VoteAverage = mediaInfo.VoteAverage
		res.Category = mediaInfo.Category
		res.Genres = append([]string(nil), mediaInfo.Genres...)
		res.GenreIDs = append([]int(nil), mediaInfo.GenreIDs...)
		var seasonAirDates map[int]string
		if mediaInfo.Type != domain.MediaTypeMovie {
			seasonAirDates = extractPluginSeasonAirDates(mediaInfo.Extra)
		}
		seasons, posSeasons := formatPluginSeasonsWithAirDates(mediaInfo.Seasons, seasonAirDates)
		res.Seasons = seasons
		if mediaInfo.NumberOfSeasons > 0 {
			res.NumberOfSeasons = mediaInfo.NumberOfSeasons
		} else {
			res.NumberOfSeasons = posSeasons
		}
		if mediaSource, mediaID := resolveRecognizedMediaIdentity(mediaInfo); mediaSource != "" && mediaID != "" {
			res.Recognized = true
			res.MediaSource = mediaSource
			res.MediaID = mediaID
		}
	}
	if !res.Recognized {
		switch {
		case metaErr != nil:
			res.Degraded = true
			res.ErrorCode = classifyRecognizeErrorCode(metaErr)
		case tmdbDetailErr != nil && !isTMDBNotFoundErr(tmdbDetailErr):
			res.Degraded = true
			res.ErrorCode = classifyRecognizeErrorCode(tmdbDetailErr)
		case metadataUnavailable:
			res.Degraded = true
			res.ErrorCode = pluginsdk.MediaRecognizeErrUnavailable
		}
	}
	return res, nil
}

// ==================== 3b. 媒体库存在性查询适配器（Emby/Jellyfin 实时 + 本地快照 + 近期整理） ====================

const pluginPresenceIdentityConvertTimeout = 3 * time.Second

type pluginMediaPresenceAdapter struct {
	db         *db.DB
	ms         *mediaserver.Manager
	mediaChain *chain.MediaChain
}

// resolveExternalIdentityForPresence 在短超时护栏下复用宿主 MediaChain（底层带 24h 缓存与 singleflight）
// 将 douban/bangumi/anilist/tvdb 等外部身份换算为标准 TMDB/IMDb ID；失败或超时静默降级不阻断主查询。
func (a *pluginMediaPresenceAdapter) resolveExternalIdentityForPresence(
	ctx context.Context,
	extSource string,
	extID string,
	mtype domain.MediaType,
	season *int,
) (int, string) {
	if a == nil || a.mediaChain == nil || extSource == "" || extID == "" {
		return 0, ""
	}
	switch extSource {
	case "douban", "bangumi", "anilist", "tvdb":
	default:
		return 0, ""
	}
	seasonNum := 0
	if season != nil && *season > 0 {
		seasonNum = *season
	}
	convCtx, cancel := context.WithTimeout(ctx, pluginPresenceIdentityConvertTimeout)
	defer cancel()
	det, err := a.mediaChain.GetDetailWithSeason(convCtx, extSource, extID, mtype, seasonNum)
	if err != nil || det == nil {
		return 0, ""
	}
	return det.TMDBID, strings.TrimSpace(det.IMDBID)
}

func mergePluginSeasonEpisodes(dst, src map[int][]int) {
	if dst == nil || len(src) == 0 {
		return
	}
	for s, eps := range src {
		if len(eps) == 0 {
			continue
		}
		set := make(map[int]struct{}, len(dst[s])+len(eps))
		for _, e := range dst[s] {
			if e > 0 {
				set[e] = struct{}{}
			}
		}
		for _, e := range eps {
			if e > 0 {
				set[e] = struct{}{}
			}
		}
		merged := make([]int, 0, len(set))
		for e := range set {
			merged = append(merged, e)
		}
		sort.Ints(merged)
		dst[s] = merged
	}
}

func (a *pluginMediaPresenceAdapter) CheckMediaExists(ctx context.Context, req pluginsdk.MediaExistsRequest) (*pluginsdk.MediaExistsResponse, error) {
	out := &pluginsdk.MediaExistsResponse{
		SeasonEpisodes: make(map[int][]int),
		LibraryIDs:     []string{},
		Locations:      []pluginsdk.MediaExistsLocation{},
	}
	rawType := strings.TrimSpace(req.Type)
	if rawType == "" {
		rawType = strings.TrimSpace(req.MediaType)
	}
	mtype := domain.NormalizeMediaType(rawType)
	if mtype == domain.MediaTypeUnknown {
		mtype = domain.MediaTypeMovie
	}
	title := strings.TrimSpace(req.Title)
	year := strings.TrimSpace(req.Year)
	tmdbID := req.TMDBID
	imdbID := strings.TrimSpace(req.IMDBID)
	var extSource, extID string
	if strings.TrimSpace(req.MediaSource) != "" || strings.TrimSpace(req.MediaID) != "" {
		normSource, normID := pluginhost.ResolvePluginMediaIdentity(req.MediaSource, req.MediaID, tmdbID, "", 0, 0, imdbID)
		normSource = mediaserver.NormalizeExternalMediaSource(normSource)
		switch normSource {
		case "tmdb":
			if tmdbID <= 0 && normID != "" {
				if parsed, err := strconv.Atoi(normID); err == nil && parsed > 0 {
					tmdbID = parsed
				}
			}
		case "imdb":
			if imdbID == "" && normID != "" {
				imdbID = normID
			}
		default:
			if normSource != "" && normID != "" {
				extSource = normSource
				extID = normID
			}
		}
	}

	// 1. 本地快路：若仅携带非 TMDB/IMDb 外部身份，先从本地 transferhistory 零外网开销补齐已记录的标准 TMDB/IMDb ID
	if tmdbID <= 0 && imdbID == "" && extSource != "" && extID != "" && a.db != nil {
		if mappedTMDB, mappedIMDB, err := a.db.LookupTransferHistoryStandardIDs(ctx, mtype, extSource, extID); err == nil {
			if mappedTMDB > 0 {
				tmdbID = mappedTMDB
			}
			if mappedIMDB != "" {
				imdbID = mappedIMDB
			}
		}
	}

	liveQueried := false
	hasConfiguredLiveMS := false
	var failedServers []string
	var liveMatchedItems []mediaserver.MediaItem
	applyLivePresence := func(live mediaserver.MediaPresence) {
		failedServers = live.FailedServers
		liveMatchedItems = live.MatchedItems
		liveQueried = live.QueriedAny
		if live.QueriedAny {
			out.QueriedLive = true
			if live.MovieExists {
				out.MovieExists = true
			}
			mergePluginSeasonEpisodes(out.SeasonEpisodes, live.SeasonEpisodes)
		}
	}

	if a.ms != nil {
		hasConfiguredLiveMS = len(a.ms.ListClients()) > 0
		live := a.ms.FindMediaPresenceWithQuery(ctx, mediaserver.MediaPresenceQuery{
			Type:       mtype,
			TMDBID:     tmdbID,
			IMDBID:     imdbID,
			ExternalID: mediaserver.ExternalMediaID{Source: extSource, ID: extID},
			Title:      title,
			Year:       year,
		})
		applyLivePresence(live)
	}

	// 2. 按需受控换算：若携带非 TMDB/IMDb 外部身份且尚无标准 TMDB/IMDb ID 且实时未命中，
	// 复用宿主 MediaChain（24h 缓存 + 短超时护栏）换算标准 ID；成功补齐后复查实时媒体服或惠及离线快照。
	hasLiveHit := out.MovieExists || len(out.SeasonEpisodes) > 0 || len(liveMatchedItems) > 0
	if !hasLiveHit && tmdbID <= 0 && imdbID == "" && extSource != "" && extID != "" {
		convTMDB, convIMDB := a.resolveExternalIdentityForPresence(ctx, extSource, extID, mtype, req.Season)
		if convTMDB > 0 {
			tmdbID = convTMDB
		}
		if convIMDB != "" {
			imdbID = convIMDB
		}
		if a.ms != nil && hasConfiguredLiveMS && (tmdbID > 0 || imdbID != "") {
			live2 := a.ms.FindMediaPresenceWithQuery(ctx, mediaserver.MediaPresenceQuery{
				Type:       mtype,
				TMDBID:     tmdbID,
				IMDBID:     imdbID,
				ExternalID: mediaserver.ExternalMediaID{Source: extSource, ID: extID},
				Title:      title,
				Year:       year,
			})
			applyLivePresence(live2)
		}
	}

	if liveQueried {
		if len(failedServers) > 0 && !out.MovieExists && len(out.SeasonEpisodes) == 0 {
			out.QueryFailed = true
			out.QueryError = "部分媒体服务器查询失败: " + strings.Join(failedServers, ", ")
		}
	} else if hasConfiguredLiveMS {
		out.QueryFailed = true
		if len(failedServers) > 0 {
			out.QueryError = "实时媒体服务器查询失败: " + strings.Join(failedServers, ", ")
		} else {
			out.QueryError = "实时媒体服务器查询失败或不可达"
		}
	}

	if !liveQueried && a.db != nil {
		if dbPres, err := a.db.QueryMediaServerPresenceWithIdentity(ctx, db.MediaServerPresenceQuery{
			Type:           mtype,
			TMDBID:         tmdbID,
			IMDBID:         imdbID,
			ExternalSource: extSource,
			ExternalID:     extID,
			Title:          title,
			Year:           year,
		}); err == nil {
			if dbPres.MovieExists {
				out.MovieExists = true
			}
			mergePluginSeasonEpisodes(out.SeasonEpisodes, dbPres.SeasonEpisodes)
		} else {
			out.QueryFailed = true
			if out.QueryError == "" {
				out.QueryError = "本地媒体库快照查询失败"
			}
		}
	}

	if a.db != nil && (tmdbID > 0 || imdbID != "" || (extSource != "" && extID != "")) {
		window := 48 * time.Hour
		if liveQueried {
			window = 2 * time.Hour
		}
		if tfPres, err := a.db.QueryRecentTransferPresenceByIdentity(ctx, mtype, tmdbID, imdbID, extSource, extID, time.Now().Add(-window)); err == nil {
			if tfPres.MovieExists {
				out.MovieExists = true
			}
			mergePluginSeasonEpisodes(out.SeasonEpisodes, tfPres.SeasonEpisodes)
		}
	}

	if len(liveMatchedItems) > 0 && a.ms != nil {
		locations := a.locateEmbyJellyfinLibraries(ctx, liveMatchedItems)
		if len(locations) > 0 {
			out.Locations = locations
			out.ServerID = locations[0].ServerID
			out.LibraryIDs = append([]string(nil), locations[0].LibraryIDs...)
		}
	}
	out.Exists = out.MovieExists || len(out.SeasonEpisodes) > 0 || len(out.Locations) > 0

	if req.RaiseOnQueryFailure && out.QueryFailed {
		return nil, fmt.Errorf("%w: %s", pluginhost.ErrLibraryQueryFailed, out.QueryError)
	}
	return out, nil
}

// locateEmbyJellyfinLibraries 将实时命中的媒体条目按已启用 Emby/Jellyfin 服务器归组并解析脱敏 (server_id, library_ids)。
// 命名口径与 #591（GET /host/v1/mediaserver/servers）100% 一致；单服定位失败只跳过该服，绝不拖垮其他健康服务器。
func (a *pluginMediaPresenceAdapter) locateEmbyJellyfinLibraries(ctx context.Context, matchedItems []mediaserver.MediaItem) []pluginsdk.MediaExistsLocation {
	if a == nil || a.ms == nil || len(matchedItems) == 0 {
		return []pluginsdk.MediaExistsLocation{}
	}
	serverIDByName := make(map[string]string)
	for _, entry := range loadConfiguredMediaServerEntries(ctx, a.db) {
		if entry.Type != mediaserver.ServerTypeEmby && entry.Type != mediaserver.ServerTypeJellyfin {
			continue
		}
		if entry.Name != "" && entry.ID != "" {
			serverIDByName[entry.Name] = entry.ID
		}
	}

	grouped := make(map[string][]mediaserver.MediaItem)
	serverNames := make([]string, 0)
	for _, it := range matchedItems {
		srvName := strings.TrimSpace(it.Server)
		if srvName == "" {
			continue
		}
		if _, exists := grouped[srvName]; !exists {
			serverNames = append(serverNames, srvName)
		}
		grouped[srvName] = append(grouped[srvName], it)
	}
	sort.Strings(serverNames)

	libSetsByServerID := make(map[string]map[string]struct{})
	for _, srvName := range serverNames {
		cli, err := a.ms.GetClient(srvName)
		if err != nil || cli == nil {
			continue
		}
		cfg := cli.Config()
		st := strings.ToLower(strings.TrimSpace(cfg.Type))
		if !cfg.Enabled || (st != mediaserver.ServerTypeEmby && st != mediaserver.ServerTypeJellyfin) {
			continue
		}
		ejCli, ok := cli.(*mediaserver.EmbyJellyfinClient)
		if !ok || ejCli == nil {
			continue
		}
		libIDs, err := ejCli.LocateLibrariesForItems(ctx, grouped[srvName])
		if err != nil || len(libIDs) == 0 {
			continue
		}
		serverID := strings.TrimSpace(serverIDByName[srvName])
		if serverID == "" {
			serverID = strings.TrimSpace(cfg.Name)
		}
		if serverID == "" {
			continue
		}
		set := libSetsByServerID[serverID]
		if set == nil {
			set = make(map[string]struct{}, len(libIDs))
			libSetsByServerID[serverID] = set
		}
		for _, libID := range libIDs {
			clean := strings.TrimSpace(libID)
			if clean != "" {
				set[clean] = struct{}{}
			}
		}
	}
	if len(libSetsByServerID) == 0 {
		return []pluginsdk.MediaExistsLocation{}
	}

	serverIDs := make([]string, 0, len(libSetsByServerID))
	for sid := range libSetsByServerID {
		serverIDs = append(serverIDs, sid)
	}
	sort.Strings(serverIDs)

	locations := make([]pluginsdk.MediaExistsLocation, 0, len(serverIDs))
	for _, sid := range serverIDs {
		set := libSetsByServerID[sid]
		libs := make([]string, 0, len(set))
		for lid := range set {
			libs = append(libs, lid)
		}
		sort.Strings(libs)
		locations = append(locations, pluginsdk.MediaExistsLocation{
			ServerID:   sid,
			LibraryIDs: libs,
		})
	}
	return locations
}

// ==================== 4. TMDB / 豆瓣元数据与 RSS 代理抓取适配器（凭据永不出宿主） ====================

type pluginMetadataAdapter struct {
	tmdb        *metadata.TMDBClient
	douban      *metadata.DoubanClient
	db          *db.DB
	httpClient  *http.Client
	transportMu sync.Mutex
	transports  map[string]*http.Transport
}

// normalizePluginReleaseDate 将宿主元数据中的上映/首播日期归一化为严格 YYYY-MM-DD 格式。
// 支持纯 YYYY-MM-DD、ISO-8601 时间戳（如 2024-02-27T00:00:00Z）以及带地区括号后缀的日期（如 2024-02-27(中国大陆)）；
// 其余纯年份、非法日期或脏值一律返回空串，避免污染插件上映日判断。
func normalizePluginReleaseDate(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) < 10 {
		return ""
	}
	cand := s[:10]
	if len(s) > 10 {
		rest := s[10:]
		if !strings.HasPrefix(rest, "T") && !strings.HasPrefix(rest, " ") && !strings.HasPrefix(rest, "(") && !strings.HasPrefix(rest, "（") {
			return ""
		}
	}
	if _, err := time.Parse("2006-01-02", cand); err != nil {
		return ""
	}
	return cand
}

func convertEpisodeAirInfoToSDK(ep metadata.EpisodeAirInfo) pluginsdk.TMDBEpisodeItem {
	return pluginsdk.TMDBEpisodeItem{
		ID:            ep.TMDBID,
		SeasonNumber:  ep.Season,
		EpisodeNumber: ep.Episode,
		Name:          strings.TrimSpace(ep.Name),
		Overview:      strings.TrimSpace(ep.Overview),
		AirDate:       strings.TrimSpace(ep.AirDate),
		Runtime:       ep.Runtime,
		StillPath:     strings.TrimSpace(ep.StillPath),
		VoteAverage:   ep.VoteAverage,
		EpisodeType:   strings.TrimSpace(ep.EpisodeType),
	}
}

func isZeroTMDBEpisodeItem(item pluginsdk.TMDBEpisodeItem) bool {
	return item.ID == 0 &&
		item.SeasonNumber == 0 &&
		item.EpisodeNumber == 0 &&
		item.Name == "" &&
		item.AirDate == "" &&
		item.EpisodeType == ""
}

func extractIntFromAnyMap(m map[string]any, keys ...string) int {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case int:
			return v
		case int32:
			return int(v)
		case int64:
			return int(v)
		case float64:
			return int(v)
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n)
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				return n
			}
		}
	}
	return 0
}

func extractFloatFromAnyMap(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return v
		case float32:
			return float64(v)
		case int:
			return float64(v)
		case int64:
			return float64(v)
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				return f
			}
		}
	}
	return 0
}

// extractPluginTMDBEpisodeFromExtra 按严格白名单将 MediaInfo.Extra 中的单集摘要投影为脱敏 *pluginsdk.TMDBEpisodeItem。
func extractPluginTMDBEpisodeFromExtra(extra map[string]any, key string) *pluginsdk.TMDBEpisodeItem {
	if len(extra) == 0 {
		return nil
	}
	raw, ok := extra[key]
	if !ok || raw == nil {
		return nil
	}
	var item pluginsdk.TMDBEpisodeItem
	switch v := raw.(type) {
	case *metadata.EpisodeAirInfo:
		if v == nil {
			return nil
		}
		item = convertEpisodeAirInfoToSDK(*v)
	case metadata.EpisodeAirInfo:
		item = convertEpisodeAirInfoToSDK(v)
	case *pluginsdk.TMDBEpisodeItem:
		if v == nil {
			return nil
		}
		item = pluginsdk.TMDBEpisodeItem{
			ID:            v.ID,
			SeasonNumber:  v.SeasonNumber,
			EpisodeNumber: v.EpisodeNumber,
			Name:          strings.TrimSpace(v.Name),
			Overview:      strings.TrimSpace(v.Overview),
			AirDate:       strings.TrimSpace(v.AirDate),
			Runtime:       v.Runtime,
			StillPath:     strings.TrimSpace(v.StillPath),
			VoteAverage:   v.VoteAverage,
			EpisodeType:   strings.TrimSpace(v.EpisodeType),
		}
	case pluginsdk.TMDBEpisodeItem:
		item = pluginsdk.TMDBEpisodeItem{
			ID:            v.ID,
			SeasonNumber:  v.SeasonNumber,
			EpisodeNumber: v.EpisodeNumber,
			Name:          strings.TrimSpace(v.Name),
			Overview:      strings.TrimSpace(v.Overview),
			AirDate:       strings.TrimSpace(v.AirDate),
			Runtime:       v.Runtime,
			StillPath:     strings.TrimSpace(v.StillPath),
			VoteAverage:   v.VoteAverage,
			EpisodeType:   strings.TrimSpace(v.EpisodeType),
		}
	case map[string]any:
		item = pluginsdk.TMDBEpisodeItem{
			ID:            extractIntFromAnyMap(v, "id", "tmdb_id"),
			SeasonNumber:  extractIntFromAnyMap(v, "season_number", "season"),
			EpisodeNumber: extractIntFromAnyMap(v, "episode_number", "episode"),
			Name:          strings.TrimSpace(firstNonEmptyMapStr(v, "name")),
			Overview:      metadata.SanitizePlainTextOverview(firstNonEmptyMapStr(v, "overview")),
			AirDate:       strings.TrimSpace(firstNonEmptyMapStr(v, "air_date")),
			Runtime:       extractIntFromAnyMap(v, "runtime"),
			StillPath:     strings.TrimSpace(firstNonEmptyMapStr(v, "still_path")),
			VoteAverage:   extractFloatFromAnyMap(v, "vote_average"),
			EpisodeType:   strings.TrimSpace(firstNonEmptyMapStr(v, "episode_type")),
		}
	default:
		return nil
	}
	if isZeroTMDBEpisodeItem(item) {
		return nil
	}
	return &item
}

func buildTMDBMetadataResponse(mtype domain.MediaType, m domain.MediaInfo) *pluginsdk.TMDBMetadataResponse {
	normType := "movie"
	if mtype == domain.MediaTypeTV || m.Type == domain.MediaTypeTV {
		normType = "tv"
	}
	var seasonAirDates map[int]string
	if normType == "tv" {
		seasonAirDates = extractPluginSeasonAirDates(m.Extra)
	}
	seasons, posSeasons := formatPluginSeasonsWithAirDates(m.Seasons, seasonAirDates)
	numSeasons := m.NumberOfSeasons
	if numSeasons <= 0 {
		numSeasons = posSeasons
	}
	status := ""
	var nextEp, lastEp *pluginsdk.TMDBEpisodeItem
	if len(m.Extra) > 0 {
		if rawStatus, ok := m.Extra["status"].(string); ok {
			status = strings.TrimSpace(rawStatus)
		}
		if normType == "tv" {
			nextEp = extractPluginTMDBEpisodeFromExtra(m.Extra, "next_episode_to_air")
			lastEp = extractPluginTMDBEpisodeFromExtra(m.Extra, "last_episode_to_air")
		}
	}
	return &pluginsdk.TMDBMetadataResponse{
		MediaType:        normType,
		TMDBID:           m.TMDBID,
		Title:            m.Title,
		OriginalTitle:    m.OriginalTitle,
		Year:             m.Year,
		ReleaseDate:      normalizePluginReleaseDate(m.ReleaseDate),
		Status:           status,
		Overview:         m.Overview,
		PosterPath:       m.PosterPath,
		BackdropPath:     m.BackdropPath,
		VoteAverage:      m.VoteAverage,
		IMDBID:           m.IMDBID,
		Genres:           append([]string(nil), m.Genres...),
		GenreIDs:         append([]int(nil), m.GenreIDs...),
		NumberOfSeasons:  numSeasons,
		Seasons:          seasons,
		NextEpisodeToAir: nextEp,
		LastEpisodeToAir: lastEp,
	}
}

func (a *pluginMetadataAdapter) GetTMDB(ctx context.Context, mediaType string, tmdbID int, _ string) (*pluginsdk.TMDBMetadataResponse, error) {
	if a.tmdb == nil {
		return nil, fmt.Errorf("%w: TMDB 元数据客户端未初始化", pluginhost.ErrMetadataUnavailable)
	}
	mtype := domain.MediaTypeMovie
	if strings.EqualFold(mediaType, "tv") || mediaType == string(domain.MediaTypeTV) {
		mtype = domain.MediaTypeTV
	}
	detail, err := a.tmdb.GetDetail(ctx, mtype, tmdbID, 0, "")
	if err != nil {
		if isTMDBUnavailableErr(err) || errors.Is(err, metadata.ErrMetadataProviderUnavailable) {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
		}
		if isTMDBNotFoundErr(err) || errors.Is(err, metadata.ErrNoMetadataResult) {
			return nil, fmt.Errorf("%w: TMDB %s/%d 不存在", pluginhost.ErrMetadataNotFound, mediaType, tmdbID)
		}
		return nil, err
	}
	if detail == nil {
		return nil, fmt.Errorf("%w: 未找到 TMDB %s/%d", pluginhost.ErrMetadataNotFound, mediaType, tmdbID)
	}
	return buildTMDBMetadataResponse(mtype, detail.Media), nil
}

const (
	maxTMDBTVEpisodesSeasons     = 50
	tmdbTVEpisodesFetchConcLimit = 4
)

var (
	_ pluginhost.TMDBEpisodesGateway     = (*pluginMetadataAdapter)(nil)
	_ pluginhost.TMDBEpisodeGroupGateway = (*pluginMetadataAdapter)(nil)
)

func isTMDBNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "tmdb http 404") || strings.Contains(low, "not found")
}

func isTMDBUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "凭证未配置") || strings.Contains(low, "未初始化") || strings.Contains(low, "api key")
}

func convertSeasonCalendarToSDK(sc *metadata.SeasonAirCalendar) pluginsdk.TMDBSeasonEpisodes {
	eps := make([]pluginsdk.TMDBEpisodeItem, 0, len(sc.Episodes))
	for _, ep := range sc.Episodes {
		eps = append(eps, convertEpisodeAirInfoToSDK(ep))
	}
	sort.SliceStable(eps, func(i, j int) bool {
		if eps[i].SeasonNumber != eps[j].SeasonNumber {
			return eps[i].SeasonNumber < eps[j].SeasonNumber
		}
		return eps[i].EpisodeNumber < eps[j].EpisodeNumber
	})
	return pluginsdk.TMDBSeasonEpisodes{
		SeasonNumber: sc.Season,
		Name:         sc.Name,
		Overview:     sc.Overview,
		AirDate:      sc.AirDate,
		PosterPath:   sc.PosterPath,
		EpisodeCount: len(eps),
		Episodes:     eps,
	}
}

func (a *pluginMetadataAdapter) GetTMDBTVEpisodes(ctx context.Context, tmdbID int, season *int, language string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
	return a.GetTMDBTVEpisodesWithGroup(ctx, tmdbID, season, language, "")
}

func (a *pluginMetadataAdapter) GetTMDBTVEpisodesWithGroup(ctx context.Context, tmdbID int, season *int, language, episodeGroup string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
	if a.tmdb == nil {
		return nil, fmt.Errorf("%w: TMDB 元数据客户端未初始化", pluginhost.ErrMetadataUnavailable)
	}
	if tmdbID <= 0 {
		return nil, errors.New("TMDB ID 必须为正整数")
	}
	cleanGroup, egErr := pluginsdk.ValidateTMDBEpisodeGroup(episodeGroup)
	if egErr != nil {
		return nil, egErr
	}
	lang := strings.TrimSpace(language)

	// 0. 剧集组模式：通过 TMDB /tv/episode_group/{id} 拉取重排分季与分集（复用 3h LRU 缓存与 singleflight）
	if cleanGroup != "" {
		return a.getTMDBTVEpisodesByGroup(ctx, tmdbID, season, lang, cleanGroup)
	}

	// 1. 单季查询：直接复用宿主 TMDB 单季日历缓存与 singleflight（支持 season=0 特别篇）
	if season != nil {
		targetSeason := *season
		sc, err := a.tmdb.GetSeasonCalendarWithLanguage(ctx, tmdbID, targetSeason, lang)
		if err != nil {
			if isTMDBUnavailableErr(err) {
				return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
			}
			if isTMDBNotFoundErr(err) {
				return nil, fmt.Errorf("%w: TMDB tv/%d season %d 不存在", pluginhost.ErrMetadataNotFound, tmdbID, targetSeason)
			}
			return nil, err
		}
		if sc == nil {
			return nil, fmt.Errorf("%w: TMDB tv/%d season %d 无数据", pluginhost.ErrMetadataNotFound, tmdbID, targetSeason)
		}
		sdkSeason := convertSeasonCalendarToSDK(sc)
		sCopy := targetSeason
		return &pluginsdk.TMDBTVEpisodesResponse{
			TMDBID:       tmdbID,
			Season:       &sCopy,
			TotalSeasons: 1,
			Seasons:      []pluginsdk.TMDBSeasonEpisodes{sdkSeason},
			Episodes:     append([]pluginsdk.TMDBEpisodeItem(nil), sdkSeason.Episodes...),
		}, nil
	}

	// 2. 全剧查询：先经由宿主轻量详情缓存拿到剧名与季号列表，再做季数上限 + 有界并发 + 单季错误隔离拉取
	detail, err := a.tmdb.GetDetailLite(ctx, domain.MediaTypeTV, tmdbID, 0, "")
	if err != nil {
		if isTMDBUnavailableErr(err) {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
		}
		if isTMDBNotFoundErr(err) {
			return nil, fmt.Errorf("%w: TMDB tv/%d 不存在", pluginhost.ErrMetadataNotFound, tmdbID)
		}
		return nil, err
	}
	if detail == nil {
		return nil, fmt.Errorf("%w: 未找到 TMDB tv/%d", pluginhost.ErrMetadataNotFound, tmdbID)
	}

	seasonSet := make(map[int]struct{})
	for sn := range detail.Media.Seasons {
		if sn >= 0 {
			seasonSet[sn] = struct{}{}
		}
	}
	if len(seasonSet) == 0 && detail.Media.NumberOfSeasons > 0 {
		for sn := 1; sn <= detail.Media.NumberOfSeasons; sn++ {
			seasonSet[sn] = struct{}{}
		}
	}
	seasonNums := make([]int, 0, len(seasonSet))
	for sn := range seasonSet {
		seasonNums = append(seasonNums, sn)
	}
	sort.Ints(seasonNums)

	totalSeasons := len(seasonNums)
	truncated := false
	if len(seasonNums) > maxTMDBTVEpisodesSeasons {
		seasonNums = seasonNums[:maxTMDBTVEpisodesSeasons]
		truncated = true
	}

	resp := &pluginsdk.TMDBTVEpisodesResponse{
		TMDBID:       tmdbID,
		Name:         strings.TrimSpace(detail.Media.Title),
		OriginalName: strings.TrimSpace(detail.Media.OriginalTitle),
		TotalSeasons: totalSeasons,
		Truncated:    truncated,
		Seasons:      make([]pluginsdk.TMDBSeasonEpisodes, 0, len(seasonNums)),
		Episodes:     make([]pluginsdk.TMDBEpisodeItem, 0),
	}
	if len(seasonNums) == 0 {
		return resp, nil
	}

	type seasonFetchResult struct {
		seasonNum int
		season    *pluginsdk.TMDBSeasonEpisodes
		err       error
	}
	results := make([]seasonFetchResult, len(seasonNums))
	sem := make(chan struct{}, tmdbTVEpisodesFetchConcLimit)
	var wg sync.WaitGroup
	for idx, sn := range seasonNums {
		wg.Add(1)
		go func(i, sNum int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = seasonFetchResult{seasonNum: sNum, err: ctx.Err()}
				return
			}
			sc, serr := a.tmdb.GetSeasonCalendarWithLanguage(ctx, tmdbID, sNum, lang)
			if serr != nil {
				results[i] = seasonFetchResult{seasonNum: sNum, err: serr}
				return
			}
			if sc == nil {
				return
			}
			converted := convertSeasonCalendarToSDK(sc)
			results[i] = seasonFetchResult{seasonNum: sNum, season: &converted}
		}(idx, sn)
	}
	wg.Wait()

	partialErrs := make(map[string]string)
	notFoundCount := 0
	errCount := 0
	var firstErr error
	for _, r := range results {
		if r.err != nil {
			errCount++
			if firstErr == nil {
				firstErr = r.err
			}
			if isTMDBNotFoundErr(r.err) {
				notFoundCount++
			}
			partialErrs[strconv.Itoa(r.seasonNum)] = r.err.Error()
			continue
		}
		if r.season != nil {
			resp.Seasons = append(resp.Seasons, *r.season)
			resp.Episodes = append(resp.Episodes, r.season.Episodes...)
		}
	}
	if len(resp.Seasons) == 0 && errCount > 0 {
		if notFoundCount == errCount {
			return nil, fmt.Errorf("%w: TMDB tv/%d 无可用分季数据", pluginhost.ErrMetadataNotFound, tmdbID)
		}
		if isTMDBUnavailableErr(firstErr) {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, firstErr)
		}
		return nil, firstErr
	}
	if len(partialErrs) > 0 {
		resp.PartialErrors = partialErrs
	}
	sort.SliceStable(resp.Seasons, func(i, j int) bool {
		return resp.Seasons[i].SeasonNumber < resp.Seasons[j].SeasonNumber
	})
	sort.SliceStable(resp.Episodes, func(i, j int) bool {
		if resp.Episodes[i].SeasonNumber != resp.Episodes[j].SeasonNumber {
			return resp.Episodes[i].SeasonNumber < resp.Episodes[j].SeasonNumber
		}
		return resp.Episodes[i].EpisodeNumber < resp.Episodes[j].EpisodeNumber
	})
	return resp, nil
}

func (a *pluginMetadataAdapter) getTMDBTVEpisodesByGroup(ctx context.Context, tmdbID int, season *int, language, episodeGroup string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
	cal, err := a.tmdb.GetEpisodeGroupCalendarWithLanguage(ctx, episodeGroup, language)
	if err != nil {
		if isTMDBUnavailableErr(err) {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
		}
		if isTMDBNotFoundErr(err) {
			return nil, fmt.Errorf("%w: TMDB episode_group %s 不存在", pluginhost.ErrMetadataNotFound, episodeGroup)
		}
		return nil, err
	}
	if cal == nil {
		return nil, fmt.Errorf("%w: TMDB episode_group %s 无数据", pluginhost.ErrMetadataNotFound, episodeGroup)
	}
	if cal.ShowID > 0 && cal.ShowID != tmdbID {
		return nil, fmt.Errorf("%w: TMDB episode_group %s 不属于 tv/%d", pluginhost.ErrMetadataNotFound, episodeGroup, tmdbID)
	}

	sdkSeasons := make([]pluginsdk.TMDBSeasonEpisodes, 0, len(cal.Seasons))
	for i := range cal.Seasons {
		sc := cal.Seasons[i]
		sdkSeasons = append(sdkSeasons, convertSeasonCalendarToSDK(&sc))
	}
	sort.SliceStable(sdkSeasons, func(i, j int) bool {
		return sdkSeasons[i].SeasonNumber < sdkSeasons[j].SeasonNumber
	})

	if season != nil {
		targetSeason := *season
		matched := make([]pluginsdk.TMDBSeasonEpisodes, 0, 1)
		matchedEps := make([]pluginsdk.TMDBEpisodeItem, 0)
		for _, s := range sdkSeasons {
			if s.SeasonNumber == targetSeason {
				matched = append(matched, s)
				matchedEps = append(matchedEps, s.Episodes...)
			}
		}
		if len(matched) == 0 {
			return nil, fmt.Errorf("%w: TMDB tv/%d episode_group %s 不存在 season %d", pluginhost.ErrMetadataNotFound, tmdbID, episodeGroup, targetSeason)
		}
		sort.SliceStable(matchedEps, func(i, j int) bool {
			if matchedEps[i].SeasonNumber != matchedEps[j].SeasonNumber {
				return matchedEps[i].SeasonNumber < matchedEps[j].SeasonNumber
			}
			return matchedEps[i].EpisodeNumber < matchedEps[j].EpisodeNumber
		})
		sCopy := targetSeason
		return &pluginsdk.TMDBTVEpisodesResponse{
			TMDBID:       tmdbID,
			Season:       &sCopy,
			EpisodeGroup: episodeGroup,
			TotalSeasons: len(matched),
			Seasons:      matched,
			Episodes:     matchedEps,
		}, nil
	}

	totalSeasons := len(sdkSeasons)
	truncated := false
	if len(sdkSeasons) > maxTMDBTVEpisodesSeasons {
		sdkSeasons = sdkSeasons[:maxTMDBTVEpisodesSeasons]
		truncated = true
	}
	allEps := make([]pluginsdk.TMDBEpisodeItem, 0, len(cal.Episodes))
	for _, s := range sdkSeasons {
		allEps = append(allEps, s.Episodes...)
	}
	sort.SliceStable(allEps, func(i, j int) bool {
		if allEps[i].SeasonNumber != allEps[j].SeasonNumber {
			return allEps[i].SeasonNumber < allEps[j].SeasonNumber
		}
		return allEps[i].EpisodeNumber < allEps[j].EpisodeNumber
	})
	return &pluginsdk.TMDBTVEpisodesResponse{
		TMDBID:       tmdbID,
		EpisodeGroup: episodeGroup,
		TotalSeasons: totalSeasons,
		Truncated:    truncated,
		Seasons:      sdkSeasons,
		Episodes:     allEps,
	}, nil
}

func (a *pluginMetadataAdapter) MatchTMDB(ctx context.Context, req pluginsdk.TMDBMatchRequest) (*pluginsdk.TMDBMetadataResponse, error) {
	if a.tmdb == nil {
		return nil, fmt.Errorf("%w: TMDB 元数据客户端未初始化", pluginhost.ErrMetadataUnavailable)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: 匹配名称不能为空", pluginhost.ErrMetadataInvalidParam)
	}
	mtype := domain.NormalizeMediaType(req.MediaType)
	year := strings.TrimSpace(req.Year)
	isLaterTVSeason := mtype == domain.MediaTypeTV && req.Season != nil && *req.Season > 1

	searchYear := year
	if isLaterTVSeason {
		// 续季剧集的豆瓣年份是当前季播出年份，而 TMDB 仅记录首季 first_air_date_year
		searchYear = ""
	}
	items, err := a.tmdb.Search(ctx, name, mtype, searchYear, 1)
	if (err != nil || len(items) == 0) && searchYear != "" {
		// 豆瓣与 TMDB 上映年份偶有 ±1 年偏差，带年份无命中时降级不带年份再试
		items, err = a.tmdb.Search(ctx, name, mtype, "", 1)
	}
	if err != nil {
		if isTMDBUnavailableErr(err) || errors.Is(err, metadata.ErrMetadataProviderUnavailable) {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
		}
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			return nil, nil
		}
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	pickBest := func(cands []metadata.DiscoverItem) *metadata.DiscoverItem {
		wantName := strings.ToLower(strings.TrimSpace(name))
		wantYear, _ := strconv.Atoi(year)
		bestIdx := -1
		bestScore := math.MinInt
		for i := range cands {
			it := cands[i]
			if it.TMDBID <= 0 {
				continue
			}
			// 严格遵守调用方指定的 MediaType，绝不跨类型误配
			if mtype != domain.MediaTypeUnknown && it.Type != domain.MediaTypeUnknown && it.Type != mtype {
				continue
			}
			candType := it.Type
			if candType == domain.MediaTypeUnknown {
				candType = mtype
			}
			score := 1
			if strings.EqualFold(strings.TrimSpace(it.Title), wantName) ||
				strings.EqualFold(strings.TrimSpace(it.OriginalTitle), wantName) ||
				strings.EqualFold(strings.TrimSpace(it.EnTitle), wantName) {
				score += 10
			}
			if wantYear > 0 && it.Year != "" {
				if iy, yerr := strconv.Atoi(strings.TrimSpace(it.Year)); yerr == nil {
					if isLaterTVSeason {
						// 续季首播年份理应早于或等于当前季，仅惩罚明显晚于当前季的候选
						if iy > wantYear+1 {
							score -= 5
						} else if iy <= wantYear {
							score += 2
						}
					} else {
						diff := iy - wantYear
						if diff < 0 {
							diff = -diff
						}
						// 电影明确指定年份时限制最大误差 <= 3 年，避免新片误配同名老片
						if candType == domain.MediaTypeMovie && diff > 3 {
							continue
						}
						if diff == 0 {
							score += 8
						} else if diff == 1 {
							score += 4
						} else if diff > 2 {
							score -= 5
						}
					}
				}
			}
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			return nil
		}
		return &cands[bestIdx]
	}

	best := pickBest(items)
	if best == nil || best.TMDBID <= 0 {
		return nil, nil
	}
	resolvedType := best.Type
	if resolvedType == domain.MediaTypeUnknown {
		resolvedType = mtype
	}
	if resolvedType == domain.MediaTypeUnknown {
		resolvedType = domain.MediaTypeMovie
	}
	normType := "movie"
	if resolvedType == domain.MediaTypeTV {
		normType = "tv"
	}
	if detail, derr := a.GetTMDB(ctx, normType, best.TMDBID, ""); derr == nil && detail != nil {
		return detail, nil
	}
	return &pluginsdk.TMDBMetadataResponse{
		MediaType:     normType,
		TMDBID:        best.TMDBID,
		Title:         best.Title,
		OriginalTitle: best.OriginalTitle,
		Year:          best.Year,
		ReleaseDate:   normalizePluginReleaseDate(best.ReleaseDate),
		Overview:      best.Overview,
		PosterPath:    best.PosterPath,
		BackdropPath:  best.BackdropPath,
		VoteAverage:   best.VoteAverage,
		IMDBID:        best.IMDBID,
		Genres:        append([]string(nil), best.Genres...),
		GenreIDs:      append([]int(nil), best.GenreIDs...),
	}, nil
}

func isDoubanRateLimitErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, metadata.ErrDoubanRateLimited) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "subject_ip_rate_limit") ||
		strings.Contains(low, "rate_limit") ||
		strings.Contains(low, "http 403") ||
		strings.Contains(low, "http 429") ||
		strings.Contains(low, "1309")
}

func (a *pluginMetadataAdapter) GetDouban(ctx context.Context, doubanID string, mediaType string) (*pluginsdk.DoubanMetadataResponse, error) {
	if a.douban == nil {
		return nil, fmt.Errorf("%w: 豆瓣元数据客户端未初始化", pluginhost.ErrMetadataUnavailable)
	}
	id := metadata.ExtractDoubanID(doubanID)
	if id == "" {
		return nil, fmt.Errorf("%w: 无效的豆瓣条目 ID", pluginhost.ErrMetadataInvalidParam)
	}
	info, err := a.douban.GetSubject(ctx, id)
	if err != nil {
		if isDoubanRateLimitErr(err) {
			return &pluginsdk.DoubanMetadataResponse{
				DoubanID:    id,
				RateLimited: true,
				Error:       err.Error(),
			}, nil
		}
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			return nil, fmt.Errorf("%w: 未找到豆瓣条目 %s", pluginhost.ErrMetadataNotFound, id)
		}
		if errors.Is(err, metadata.ErrMetadataProviderUnavailable) {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
		}
		return &pluginsdk.DoubanMetadataResponse{
			DoubanID: id,
			Error:    err.Error(),
		}, nil
	}
	if info == nil {
		return nil, fmt.Errorf("%w: 未找到豆瓣条目 %s", pluginhost.ErrMetadataNotFound, id)
	}
	mt := ""
	switch info.Type {
	case domain.MediaTypeTV:
		mt = "tv"
	case domain.MediaTypeMovie:
		mt = "movie"
	default:
		switch domain.NormalizeMediaType(mediaType) {
		case domain.MediaTypeTV:
			mt = "tv"
		case domain.MediaTypeMovie:
			mt = "movie"
		}
	}
	return &pluginsdk.DoubanMetadataResponse{
		DoubanID:      id,
		Title:         info.Title,
		OriginalTitle: info.OriginalTitle,
		Year:          info.Year,
		ReleaseDate:   strings.TrimSpace(info.ReleaseDate),
		MediaType:     mt,
		PosterPath:    info.PosterPath,
		Overview:      info.Overview,
		VoteAverage:   info.VoteAverage,
		IMDBID:        info.IMDBID,
		Genres:        append([]string(nil), info.Genres...),
	}, nil
}

// resolveProxySettingsFromDB 读取代理与 NO_PROXY 配置；
//   - 当 Env:PROXY_HOST 存在且为空时显式停用代理（explicitEmpty=true），不再回落旧键；
//   - 当 PROXY_HOST 非空但格式非法时返回 proxyErr（fail-closed），严禁静默降级直连或环境代理。
func (a *pluginMetadataAdapter) resolveProxySettingsFromDB(ctx context.Context) (proxyURL *url.URL, noProxy string, explicitEmpty bool, proxyErr error) {
	if a.db == nil {
		return nil, strings.TrimSpace(firstNonEmptyStr(os.Getenv("NO_PROXY"), os.Getenv("no_proxy"))), false, nil
	}
	readKey := func(primary, fallback string) (val string, present bool) {
		if raw, ok, err := a.db.GetConfig(ctx, primary); err == nil && ok {
			if raw == nil {
				return "", true
			}
			s := strings.TrimSpace(fmt.Sprint(raw))
			if s == "<nil>" {
				s = ""
			}
			return s, true
		}
		if fallback != "" {
			if raw, ok, err := a.db.GetConfig(ctx, fallback); err == nil && ok {
				if raw == nil {
					return "", true
				}
				s := strings.TrimSpace(fmt.Sprint(raw))
				if s == "<nil>" {
					s = ""
				}
				return s, true
			}
		}
		return "", false
	}

	rawNoProxy, _ := readKey("Env:NO_PROXY", "NO_PROXY")
	envNoProxy := strings.TrimSpace(firstNonEmptyStr(os.Getenv("NO_PROXY"), os.Getenv("no_proxy")))
	switch {
	case rawNoProxy != "" && envNoProxy != "":
		noProxy = rawNoProxy + "," + envNoProxy
	case rawNoProxy != "":
		noProxy = rawNoProxy
	default:
		noProxy = envNoProxy
	}

	rawProxy, present := readKey("Env:PROXY_HOST", "PROXY_HOST")
	if present && rawProxy == "" {
		return nil, noProxy, true, nil
	}
	if rawProxy == "" {
		return nil, noProxy, false, nil
	}
	u, err := domain.ParseStrictProxyURL(rawProxy)
	if err != nil || u == nil {
		if err == nil {
			err = domain.ErrInvalidProxyURL
		}
		return nil, noProxy, false, err
	}
	return u, noProxy, false, nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func validateRSSURLBase(u *url.URL) error {
	if u == nil {
		return errors.New("仅支持有效的 http/https RSS 地址")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 仅支持 http/https 协议", notify.ErrSSRFBlocked)
	}
	if u.User != nil {
		return fmt.Errorf("%w: 禁止 URL 内嵌用户名/密码凭据", notify.ErrSSRFBlocked)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: 缺少主机名", notify.ErrSSRFBlocked)
	}
	lowHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.HasSuffix(lowHost, ".internal") || lowHost == "metadata.goog" || lowHost == "metadata.google.internal" {
		return fmt.Errorf("%w: 禁止访问内网或云元数据域名 %q", notify.ErrSSRFBlocked, host)
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
		return fmt.Errorf("%w: 禁止访问链路本地或未指定地址 %s", notify.ErrSSRFBlocked, ip.String())
	}
	return nil
}

func isBlockedRSSIP(ctx context.Context, ip net.IP) bool {
	if !notify.IsRestrictedIP(ip) {
		return false
	}
	// 复用 notify 的 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 白名单校验（零网络 IO）
	return notify.ValidateExternalURL(ctx, "http://"+net.JoinHostPort(ip.String(), "80"), false) != nil
}

func canonicalProxyHostPort(u *url.URL) string {
	if u == nil || u.Host == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(u.Host); err == nil {
		return u.Host
	}
	port := "80"
	switch strings.ToLower(u.Scheme) {
	case "https":
		port = "443"
	case "socks5", "socks5h", "socks4":
		port = "1080"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func (a *pluginMetadataAdapter) getOrCreateRSSTransport(useProxy bool, proxyURL *url.URL, noProxy string, explicitEmpty bool, proxyErr error) *http.Transport {
	var evicted []*http.Transport
	defer func() {
		for _, old := range evicted {
			if old != nil {
				old.CloseIdleConnections()
			}
		}
	}()

	if useProxy && proxyErr != nil {
		// 非法 PROXY_HOST 时同步回收历史代理连接池，并返回 fail-closed Transport 拒绝出站
		a.transportMu.Lock()
		for k, old := range a.transports {
			if strings.HasPrefix(k, "proxy:") {
				evicted = append(evicted, old)
				delete(a.transports, k)
			}
		}
		a.transportMu.Unlock()
		return &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				return nil, proxyErr
			},
		}
	}

	key := "direct"
	if useProxy {
		if proxyURL != nil {
			key = "proxy:" + proxyURL.String() + "|np:" + noProxy
		} else if !explicitEmpty {
			key = "env|np:" + noProxy
		}
	}

	a.transportMu.Lock()
	defer a.transportMu.Unlock()
	if a.transports == nil {
		a.transports = make(map[string]*http.Transport)
	}
	// 当启用代理的请求检测到 PROXY_HOST 已切换或清空时，主动淘汰旧 proxy:* 连接池防空闲连接泄漏
	if useProxy {
		for k, old := range a.transports {
			if strings.HasPrefix(k, "proxy:") && k != key {
				evicted = append(evicted, old)
				delete(a.transports, k)
			}
		}
	}
	if tr, ok := a.transports[key]; ok && tr != nil {
		return tr
	}
	if len(a.transports) >= 8 {
		for k, old := range a.transports {
			evicted = append(evicted, old)
			delete(a.transports, k)
		}
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	allowedProxyAddrs := make(map[string]struct{})
	var proxyFn func(*http.Request) (*url.URL, error)

	if useProxy {
		if proxyURL != nil {
			if hp := canonicalProxyHostPort(proxyURL); hp != "" {
				allowedProxyAddrs[strings.ToLower(hp)] = struct{}{}
			}
			cfg := &httpproxy.Config{
				HTTPProxy:  proxyURL.String(),
				HTTPSProxy: proxyURL.String(),
				NoProxy:    noProxy,
			}
			pf := cfg.ProxyFunc()
			proxyFn = func(r *http.Request) (*url.URL, error) {
				if r == nil || r.URL == nil {
					return nil, nil
				}
				h := strings.ToLower(strings.Trim(r.URL.Hostname(), "[]"))
				if h == "localhost" || h == "127.0.0.1" || h == "::1" {
					return nil, nil
				}
				return pf(r.URL)
			}
		} else if !explicitEmpty {
			envCfg := httpproxy.FromEnvironment()
			for _, raw := range []string{envCfg.HTTPProxy, envCfg.HTTPSProxy} {
				if strings.TrimSpace(raw) == "" {
					continue
				}
				if !strings.Contains(raw, "://") {
					raw = "http://" + raw
				}
				if pu, err := url.Parse(raw); err == nil {
					if hp := canonicalProxyHostPort(pu); hp != "" {
						allowedProxyAddrs[strings.ToLower(hp)] = struct{}{}
					}
				}
			}
			proxyFn = http.ProxyFromEnvironment
		}
	}

	tr := &http.Transport{
		Proxy:               proxyFn,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if _, ok := allowedProxyAddrs[strings.ToLower(addr)]; ok {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if isBlockedRSSIP(ctx, ip) {
					return nil, fmt.Errorf("%w: 拒绝连接受限 IP %s", notify.ErrSSRFBlocked, ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIP net.IP
			for _, item := range ips {
				if isBlockedRSSIP(ctx, item.IP) {
					return nil, fmt.Errorf("%w: 域名解析包含受限地址", notify.ErrSSRFBlocked)
				}
				if safeIP == nil {
					safeIP = item.IP
				}
			}
			if safeIP == nil {
				return nil, fmt.Errorf("%w: 无可用公网 IP", notify.ErrSSRFBlocked)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
		},
	}
	a.transports[key] = tr
	return tr
}

func sanitizeFetchRSSError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrInvalidProxyURL) {
		return err
	}
	if errors.Is(err, notify.ErrSSRFBlocked) {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("RSS 请求超时")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errors.New("RSS 请求超时")
	}
	raw := err.Error()
	low := strings.ToLower(raw)
	if strings.Contains(low, "proxyconnect") || strings.Contains(low, "proxy") {
		return errors.New("通过代理连接 RSS 源失败")
	}
	if strings.Contains(raw, "重定向次数过多") {
		return errors.New("RSS 重定向次数过多")
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		inner := ue.Err.Error()
		if strings.Contains(inner, "://") || strings.Contains(inner, "@") {
			return errors.New("RSS 网络请求失败")
		}
		return fmt.Errorf("RSS 请求失败: %s", inner)
	}
	if strings.Contains(raw, "://") || strings.Contains(raw, "@") {
		return errors.New("RSS 网络请求失败")
	}
	return fmt.Errorf("RSS 请求失败: %s", raw)
}

func (a *pluginMetadataAdapter) FetchRSS(ctx context.Context, req pluginsdk.RSSFetchRequest) (*pluginsdk.RSSFetchResponse, error) {
	rawURL := strings.TrimSpace(req.URL)
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("仅支持有效的 http/https RSS 地址")
	}
	if err := validateRSSURLBase(parsed); err != nil {
		return nil, err
	}

	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	if timeoutSec > 240 {
		timeoutSec = 240
	}

	var cli *http.Client
	if a.httpClient != nil {
		c := *a.httpClient
		c.Timeout = time.Duration(timeoutSec) * time.Second
		origCheck := a.httpClient.CheckRedirect
		c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			if err := validateRSSURLBase(r.URL); err != nil {
				return err
			}
			if origCheck != nil {
				return origCheck(r, via)
			}
			return nil
		}
		cli = &c
	} else {
		var proxyURL *url.URL
		var noProxy string
		var explicitEmpty bool
		var proxyErr error
		if req.UseProxy {
			proxyURL, noProxy, explicitEmpty, proxyErr = a.resolveProxySettingsFromDB(ctx)
		}
		tr := a.getOrCreateRSSTransport(req.UseProxy, proxyURL, noProxy, explicitEmpty, proxyErr)
		if err := netguard.ValidateURLForTransport(ctx, tr, rawURL, netguard.URLCheckOptions{
			EnforceStandardProxyPorts: true,
		}); err != nil {
			return nil, err
		}
		cli = &http.Client{
			Transport: tr,
			Timeout:   time.Duration(timeoutSec) * time.Second,
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("重定向次数过多")
				}
				if err := validateRSSURLBase(r.URL); err != nil {
					return err
				}
				return netguard.ValidateURLForTransport(r.Context(), tr, r.URL.String(), netguard.URLCheckOptions{
					EnforceStandardProxyPorts: true,
				})
			},
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, sanitizeFetchRSSError(err)
	}
	httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/126.0 Safari/537.36")
	httpReq.Header.Set("Accept", "application/rss+xml, application/xml, text/xml;q=0.9, */*;q=0.8")

	resp, err := cli.Do(httpReq)
	if err != nil {
		return nil, sanitizeFetchRSSError(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, sanitizeFetchRSSError(err)
	}
	return &pluginsdk.RSSFetchResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        string(body),
	}, nil
}

// ==================== 5. TransferHistory 游标分页查询适配器（零改表只读 SQL） ====================

type pluginDownloadContextAdapter struct {
	db *db.DB
	dl *downloader.MultiManager
}

var _ pluginhost.DownloadContextGateway = (*pluginDownloadContextAdapter)(nil)

// fetchSingleTorrentSanitizedTrackers 仅在单种按 hash 上下文查询时以有界超时按需获取该种子的完整脱敏 trackers：
// 优先调用支持单种 tracker 列表的驱动（单次调用，零全量 N+1）；失败或不支持时回退单 hash 快照查询，任何异常均优雅降级返回 nil。
func (a *pluginDownloadContextAdapter) fetchSingleTorrentSanitizedTrackers(ctx context.Context, downloaderName, hash string) []string {
	if a == nil || a.dl == nil {
		return nil
	}
	cleanHash := strings.TrimSpace(hash)
	if cleanHash == "" {
		return nil
	}
	var drv downloader.Downloader
	if dlName := strings.TrimSpace(downloaderName); dlName != "" {
		if d, err := a.dl.Get(dlName); err == nil && d != nil {
			drv = d
		}
	}
	if drv == nil {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if raw, supported, err := downloader.FetchSingleTorrentTrackers(qCtx, drv, cleanHash); supported && err == nil {
		if clean := pluginhost.SanitizePluginTrackerURLs(raw); len(clean) > 0 {
			return clean
		}
	}
	items, err := drv.ListTorrents(qCtx, downloader.ListFilter{Hashes: []string{cleanHash}, IncludeTrackers: true})
	if err != nil || len(items) == 0 {
		return nil
	}
	for _, it := range items {
		raw := make([]string, 0, len(it.Trackers)+1)
		raw = append(raw, it.Trackers...)
		if strings.TrimSpace(it.Tracker) != "" {
			raw = append(raw, it.Tracker)
		}
		if clean := pluginhost.SanitizePluginTrackerURLs(raw); len(clean) > 0 {
			return clean
		}
	}
	return nil
}

func (a *pluginDownloadContextAdapter) GetDownloadContext(ctx context.Context, hash string) (*pluginsdk.DownloadContextResponse, error) {
	if a.db == nil {
		return nil, pluginhost.ErrDownloadContextUnavailable
	}
	row, found, err := a.db.GetDownloadHistoryByHash(ctx, hash)
	if err != nil {
		return nil, err
	}
	if !found || row == nil {
		return nil, pluginhost.ErrDownloadContextNotFound
	}
	dateStr := strings.TrimSpace(row.Date)
	mediaSource, mediaID := pluginhost.ResolvePluginMediaIdentity(
		row.MediaSource, row.MediaID,
		row.TMDBID, row.DoubanID, row.BangumiID, row.AniListID, row.IMDBID,
	)
	dlHash := strings.TrimSpace(row.DownloadHash)
	if dlHash == "" {
		dlHash = strings.TrimSpace(hash)
	}
	trackers := a.fetchSingleTorrentSanitizedTrackers(ctx, row.Downloader, dlHash)
	// 严格白名单映射：绝不返回 path、downloader、torrent_site、username、channel、image、poster 或任何下载链接/凭据。
	return &pluginsdk.DownloadContextResponse{
		DownloadHash:       dlHash,
		Title:              strings.TrimSpace(row.Title),
		Year:               strings.TrimSpace(row.Year),
		Type:               strings.TrimSpace(row.Type),
		TMDBID:             row.TMDBID,
		MediaSource:        mediaSource,
		MediaID:            mediaID,
		Seasons:            strings.TrimSpace(row.Seasons),
		Episodes:           strings.TrimSpace(row.Episodes),
		TorrentName:        pluginhost.SanitizeDownloadContextText(row.TorrentName),
		TorrentDescription: pluginhost.SanitizeDownloadContextText(row.TorrentDescription),
		Date:               dateStr,
		CreatedAt:          dateStr,
		Trackers:           trackers,
	}, nil
}

type pluginTransferHistoryAdapter struct {
	mu  sync.RWMutex
	db  *db.DB
	srv *Server
}

func (a *pluginTransferHistoryAdapter) ListTransferHistorySince(ctx context.Context, sinceID int64, limit int) ([]pluginsdk.TransferHistoryEntry, bool, error) {
	if a.db == nil {
		return []pluginsdk.TransferHistoryEntry{}, false, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	querySQL := `SELECT
		t.id,
		COALESCE(t.src, ''),
		COALESCE(t.src_storage, ''),
		COALESCE(t.dest, ''),
		COALESCE(t.dest_storage, ''),
		t.dest_fileitem,
		COALESCE(t.mode, ''),
		COALESCE(t.type, ''),
		COALESCE(t.title, ''),
		COALESCE(t.year, ''),
		COALESCE(t.tmdbid, 0),
		COALESCE(t.imdbid, ''),
		COALESCE(t.doubanid, ''),
		COALESCE(t.bangumiid, 0),
		COALESCE(t.anilistid, 0),
		COALESCE(t.media_source, ''),
		COALESCE(t.media_id, ''),
		COALESCE(t.seasons, ''),
		COALESCE(t.episodes, ''),
		COALESCE(t.episode_group, ''),
		t.status,
		COALESCE(t.errmsg, ''),
		COALESCE(t.date, ''),
		COALESCE(t.download_hash, '')
	FROM transferhistory t
	WHERE t.id > ?
	ORDER BY t.id ASC
	LIMIT ?`

	rows, err := a.db.Query(ctx, querySQL, sinceID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	items := make([]pluginsdk.TransferHistoryEntry, 0, limit)
	keys := make([]db.TransferHistoryStrmKey, 0, limit)
	hasMore := false
	for rows.Next() {
		var it pluginsdk.TransferHistoryEntry
		var destItemRaw sql.NullString
		var statusBool sql.NullBool
		var rawDoubanID, rawMediaSource, rawMediaID, rawEpisodeGroup string
		var rawBangumiID, rawAniListID int
		if err := rows.Scan(
			&it.ID,
			&it.SrcPath,
			&it.SrcStorage,
			&it.DestPath,
			&it.DestStorage,
			&destItemRaw,
			&it.Mode,
			&it.Type,
			&it.Title,
			&it.Year,
			&it.TMDBID,
			&it.IMDBID,
			&rawDoubanID,
			&rawBangumiID,
			&rawAniListID,
			&rawMediaSource,
			&rawMediaID,
			&it.Season,
			&it.Episode,
			&rawEpisodeGroup,
			&statusBool,
			&it.ErrMsg,
			&it.Date,
			&it.DownloadHash,
		); err != nil {
			return nil, false, err
		}
		it.MediaSource, it.MediaID = pluginhost.ResolvePluginMediaIdentity(
			rawMediaSource, rawMediaID, it.TMDBID, rawDoubanID, rawBangumiID, rawAniListID, it.IMDBID,
		)
		it.EpisodeGroup = pluginhost.SanitizePluginEpisodeGroup(rawEpisodeGroup)
		it.Status = statusBool.Valid && statusBool.Bool
		if len(items) == limit {
			hasMore = true
			break
		}
		keys = append(keys, db.TransferHistoryStrmKey{
			ID:           it.ID,
			Status:       it.Status,
			Dest:         it.DestPath,
			DestStorage:  it.DestStorage,
			DestFileItem: destItemRaw.String,
			Src:          it.SrcPath,
		})
		items = append(items, it)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, false, rowsErr
	}
	if len(keys) > 0 {
		matchedStrms, merr := a.db.BatchFindMatchedStrmByTransferHistory(ctx, keys)
		if merr != nil {
			return nil, false, merr
		}
		for i := range items {
			if rec := matchedStrms[items[i].ID]; rec != nil {
				items[i].StrmPath = rec.StrmPath
				items[i].CloudPath = rec.CloudPath
				items[i].CloudUploaded = rec.CloudUploaded
			}
		}
	}
	return items, hasMore, nil
}

// ==================== 6. 站点脱敏列表适配器（结构级杜绝 Cookie/UA/Token/APIKey 泄露） ====================

var (
	fallbackSiteRegOnce sync.Once
	fallbackSiteReg     *indexer.BundleRegistry
)

func defaultBuiltinSiteRegistry() *indexer.BundleRegistry {
	fallbackSiteRegOnce.Do(func() {
		if reg, err := indexer.NewBundleRegistry(""); err == nil {
			fallbackSiteReg = reg
		}
	})
	return fallbackSiteReg
}

type pluginSiteAdapter struct {
	db               *db.DB
	siteRegistry     *indexer.BundleRegistry
	sentinel         *indexer.SiteHealthSentinel
	proxyURLProvider func(ctx context.Context) string
	searchChain      *chain.SearchChain

	ticketMu sync.Mutex
	tickets  map[string]siteBrowseDownloadTicket
}

type siteBrowseDownloadTicket struct {
	siteID    int64
	url       string
	expiresAt time.Time
}

func (a *pluginSiteAdapter) lookupSiteDef(domain, rawURL string) (indexer.SiteDefinition, bool) {
	reg := a.siteRegistry
	if reg == nil {
		reg = defaultBuiltinSiteRegistry()
	}
	if reg == nil {
		return indexer.SiteDefinition{}, false
	}
	if d := strings.TrimSpace(domain); d != "" {
		if def, ok := reg.MatchCatalogSite(d); ok {
			return def, true
		}
	}
	if u := strings.TrimSpace(rawURL); u != "" {
		if def, ok := reg.MatchCatalogSite(u); ok {
			return def, true
		}
	}
	return indexer.SiteDefinition{}, false
}

func (a *pluginSiteAdapter) ListSites(ctx context.Context) ([]pluginsdk.SiteSummary, error) {
	if a.db == nil {
		return []pluginsdk.SiteSummary{}, nil
	}
	rows, err := a.db.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.SiteSummary, 0, len(rows))
	for _, r := range rows {
		var schema, apiURL, defURL string
		if def, ok := a.lookupSiteDef(r.Domain, r.URL); ok {
			schema = strings.TrimSpace(def.Schema)
			apiURL = strings.TrimSpace(def.APIURL)
			defURL = strings.TrimSpace(def.URL)
		}
		hasAPIKey := strings.TrimSpace(r.APIKey) != ""
		if !hasAPIKey && pluginhost.SchemaAcceptsTokenAsAPIKey(schema) {
			hasAPIKey = strings.TrimSpace(r.Token) != ""
		}
		rawSiteURL := strings.TrimSpace(r.URL)
		if rawSiteURL == "" {
			rawSiteURL = defURL
		}
		out = append(out, pluginsdk.SiteSummary{
			ID:            r.ID,
			Name:          r.Name,
			Domain:        r.Domain,
			URL:           pluginhost.SanitizeSiteSummaryURL(rawSiteURL),
			Enabled:       r.IsActive,
			Public:        r.Public != 0,
			RSS:           strings.TrimSpace(r.RSS) != "",
			Schema:        schema,
			SupportsAPI:   pluginhost.SchemaSupportsAPI(schema),
			APIURLHost:    pluginhost.SanitizeAPIURLHost(apiURL),
			HasAPIKey:     hasAPIKey,
			HasCookie:     strings.TrimSpace(r.Cookie) != "",
			LimitInterval: max(0, r.LimitInterval),
			LimitCount:    max(0, r.LimitCount),
			LimitSeconds:  max(0, r.LimitSeconds),
		})
	}
	return out, nil
}

// BrowseSite 按站点 Schema 浏览最新候选（req.Keyword 为空）或站内搜索，复用宿主 Spider 与站点定义。
// 输出强类型脱敏投影，不暴露 Cookie/APIKey/passkey/UA/原始 enclosure。
func (a *pluginSiteAdapter) BrowseSite(ctx context.Context, req pluginsdk.SiteBrowseRequest) (*pluginsdk.SiteBrowseResponse, error) {
	if a == nil || a.searchChain == nil {
		return nil, fmt.Errorf("站点浏览能力未配置")
	}
	if req.SiteID <= 0 {
		return nil, fmt.Errorf("site_id 必须为正整数")
	}
	torrents, err := a.searchChain.BrowseSite(ctx, req.SiteID, req.Keyword, req.Category, req.Page)
	if err != nil {
		return nil, err
	}
	out := &pluginsdk.SiteBrowseResponse{
		SiteID: req.SiteID,
		Items:  make([]pluginsdk.SiteBrowseItem, 0, len(torrents)),
	}
	for _, t := range torrents {
		item := pluginsdk.SiteBrowseItem{
			SiteID:               req.SiteID,
			Title:                t.Title,
			Description:          t.Description,
			Size:                 t.Size,
			Seeders:              t.Seeders,
			Peers:                t.Peers,
			PubDate:              t.PubDate,
			FreeDate:             t.FreeDate,
			DownloadVolumeFactor: t.DownloadVolumeFactor,
			UploadVolumeFactor:   t.UploadVolumeFactor,
			HitAndRun:            t.HitAndRun,
			Category:             t.Category,
			Labels:               append([]string(nil), t.Labels...),
			PageURL:              sanitizeSiteBrowsePageURL(t.PageURL),
			TorrentID:            extractSiteBrowseTorrentID(t),
		}
		item.DownloadTicket = a.issueSiteBrowseDownloadTicket(req.SiteID, t.Enclosure)
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// issueSiteBrowseDownloadTicket 为 HTML 中解析出的真实下载地址（可能带一次性 sign / passkey）
// 签发宿主内短时票据。插件只拿到不透明票据，凭据不离开宿主；插件回传票据后由宿主解析并执行同源校验。
func (a *pluginSiteAdapter) issueSiteBrowseDownloadTicket(siteID int64, enclosure string) string {
	raw := strings.TrimSpace(enclosure)
	if raw == "" || siteID <= 0 {
		return ""
	}
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "magnet:") || strings.Contains(low, "/torrent/gendltoken") {
		return ""
	}
	if strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") && !strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "./") && !strings.HasPrefix(raw, "../") {
		// 仍允许 download.php?... 这类相对路径
		if !strings.Contains(low, "download.php") {
			return ""
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)
	now := time.Now()
	a.ticketMu.Lock()
	defer a.ticketMu.Unlock()
	if a.tickets == nil {
		a.tickets = make(map[string]siteBrowseDownloadTicket)
	}
	for k, v := range a.tickets {
		if now.After(v.expiresAt) {
			delete(a.tickets, k)
		}
	}
	const maxSiteBrowseTickets = 2048
	if len(a.tickets) >= maxSiteBrowseTickets {
		// 按过期时间从早到晚驱逐最旧票据，避免全量清空误杀仍在有效期内的活跃票据。
		type ticketRef struct {
			key       string
			expiresAt time.Time
		}
		refs := make([]ticketRef, 0, len(a.tickets))
		for k, v := range a.tickets {
			refs = append(refs, ticketRef{key: k, expiresAt: v.expiresAt})
		}
		sort.Slice(refs, func(i, j int) bool { return refs[i].expiresAt.Before(refs[j].expiresAt) })
		evict := len(a.tickets) - maxSiteBrowseTickets + 1
		for _, ref := range refs[:evict] {
			delete(a.tickets, ref.key)
		}
	}
	a.tickets[token] = siteBrowseDownloadTicket{siteID: siteID, url: raw, expiresAt: now.Add(15 * time.Minute)}
	return token
}

// ResolveSiteBrowseDownloadTicket 实现 pluginhost.SiteBrowseDownloadTicketResolver。
func (a *pluginSiteAdapter) ResolveSiteBrowseDownloadTicket(ticket string, siteID int64) (string, bool) {
	ticket = strings.TrimSpace(ticket)
	if ticket == "" || siteID <= 0 {
		return "", false
	}
	a.ticketMu.Lock()
	defer a.ticketMu.Unlock()
	entry, ok := a.tickets[ticket]
	if !ok {
		return "", false
	}
	if time.Now().After(entry.expiresAt) {
		delete(a.tickets, ticket)
		return "", false
	}
	if entry.siteID != siteID {
		return "", false
	}
	return entry.url, true
}

// sanitizeSiteBrowsePageURL 去掉 userinfo 与可能携带凭据的查询参数（passkey/rsskey/authkey/token/key/sign/signature/secret 等）。
func sanitizeSiteBrowsePageURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return ""
	}
	u.User = nil
	q := u.Query()
	for k := range q {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "passkey") || strings.Contains(lk, "rsskey") ||
			strings.Contains(lk, "authkey") || strings.Contains(lk, "token") || lk == "key" ||
			strings.Contains(lk, "sign") || strings.Contains(lk, "secret") {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// extractSiteBrowseTorrentID 从 seed 的 PageURL/Enclosure 提取站点种子 ID，供 FetchSiteTorrent 使用。
func extractSiteBrowseTorrentID(t domain.TorrentInfo) string {
	for _, raw := range []string{t.Enclosure, t.PageURL} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u == nil {
			continue
		}
		for _, k := range []string{"id", "tid"} {
			if v := strings.TrimSpace(u.Query().Get(k)); isSafeSiteBrowseTorrentID(v) {
				return v
			}
		}
		// 实验室 API 换票端点 .../torrents/{id}/download-link：路径中段为数字种子 ID，末段 download-link 不可当 ID。
		if id := extractTorrentsDownloadLinkID(strings.Trim(u.Path, "/")); id != "" {
			return id
		}
		p := strings.Trim(u.Path, "/")
		if i := strings.LastIndex(p, "/"); i >= 0 {
			p = p[i+1:]
		}
		if ext := path.Ext(p); ext != "" {
			p = strings.TrimSuffix(p, ext)
		}
		if !isGenericSiteBrowsePathSegment(p) && isSafeSiteBrowseTorrentID(p) {
			return p
		}
	}
	return ""
}

// isGenericSiteBrowsePathSegment 判断路径末段是否只是通用动作端点（如 download/dl/get），不可当作种子 ID。
func isGenericSiteBrowsePathSegment(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "download", "downloads", "dl", "get", "file", "play", "stream", "view", "torrent", "torrents",
		"download-link", "download_link", "dl-link", "dl_link",
		"attach", "attachment", "index", "detail", "details", "viewtopic", "topic", "post", "forum",
		"search", "rss", "api", "ajax", "login", "logout", "register", "signup", "home", "page",
		"profile", "user", "users":
		return true
	}
	return false
}

// extractTorrentsDownloadLinkID 识别 .../torrents/{id}/download-link 路径并提取数字种子 ID。
func extractTorrentsDownloadLinkID(trimmedPath string) string {
	p := strings.TrimRight(strings.TrimSpace(trimmedPath), "/")
	const suffix = "/download-link"
	if !strings.HasSuffix(strings.ToLower(p), suffix) {
		return ""
	}
	before := p[:len(p)-len(suffix)]
	idx := strings.LastIndex(before, "/")
	if idx < 0 {
		return ""
	}
	id := strings.TrimSpace(before[idx+1:])
	prefixLower := strings.ToLower(strings.TrimRight(before[:idx], "/"))
	segment := prefixLower
	if slash := strings.LastIndex(prefixLower, "/"); slash >= 0 {
		segment = prefixLower[slash+1:]
	}
	if id == "" || segment != "torrents" {
		return ""
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return id
}

func isSafeSiteBrowseTorrentID(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func (a *pluginSiteAdapter) GetSiteFetchProfile(ctx context.Context, siteID int64) (*pluginhost.SiteFetchProfile, error) {
	if a.db == nil || siteID <= 0 {
		return nil, nil
	}
	row, err := a.db.GetSiteByID(ctx, siteID)
	if err != nil || row == nil {
		return nil, err
	}
	var proxyURL string
	if row.Proxy != 0 && a.proxyURLProvider != nil {
		proxyURL = strings.TrimSpace(a.proxyURLProvider(ctx))
	}
	var schema, apiURL string
	if def, ok := a.lookupSiteDef(row.Domain, row.URL); ok {
		schema = strings.TrimSpace(def.Schema)
		apiURL = strings.TrimSpace(def.APIURL)
	}
	return &pluginhost.SiteFetchProfile{
		ID:            row.ID,
		Name:          row.Name,
		Domain:        row.Domain,
		URL:           row.URL,
		APIURL:        apiURL,
		RSS:           row.RSS,
		Schema:        schema,
		UA:            row.UA,
		Cookie:        row.Cookie,
		APIKey:        row.APIKey,
		Token:         row.Token,
		Proxy:         row.Proxy != 0,
		ProxyURL:      proxyURL,
		Timeout:       row.Timeout,
		LimitInterval: max(0, row.LimitInterval),
		LimitCount:    max(0, row.LimitCount),
		LimitSeconds:  max(0, row.LimitSeconds),
		Enabled:       row.IsActive,
	}, nil
}

func (a *pluginSiteAdapter) WaitSiteRateLimit(ctx context.Context, domain string, limitInterval, limitCount, limitSeconds int, maxWait time.Duration) (bool, string, time.Duration) {
	if a == nil || a.sentinel == nil {
		return false, "", 0
	}
	return a.sentinel.WaitRateLimitWithRetryAfter(ctx, domain, limitInterval, limitCount, limitSeconds, maxWait)
}

func (a *pluginSiteAdapter) RecordSiteRateLimit(ctx context.Context, domain string, retryAfter time.Duration, reason string) time.Duration {
	if a == nil || a.sentinel == nil {
		return 0
	}
	return a.sentinel.RecordRateLimit(ctx, domain, retryAfter, reason)
}

func sanitizeSiteUserDataFiniteFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func sanitizeSiteUserDataNonNegInt64(v float64) int64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(math.Round(v))
}

func sanitizeSiteUserDataNonNegInt(v float64) int {
	n := sanitizeSiteUserDataNonNegInt64(v)
	if n > int64(math.MaxInt) {
		return math.MaxInt
	}
	return int(n)
}

func normalizeSiteUserDataTimestamp(rawDay, rawTime string) (day, tm, updatedAt string) {
	day = strings.TrimSpace(rawDay)
	if len(day) > 10 && day[4] == '-' && day[7] == '-' && (day[10] == ' ' || day[10] == 'T') {
		day = day[:10]
	}
	tm = strings.TrimSpace(rawTime)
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
	return day, tm, updatedAt
}

// ListSiteUserData 复用宿主 ListLatestSiteUserData，仅投影当前受管站点按站点去重后的脱敏最新用户统计，
// 严禁暴露 Cookie、Passkey、Token、APIKey、UA、Proxy、站内信正文或原始错误，并按 site_id 升序稳定返回。
func (a *pluginSiteAdapter) ListSiteUserData(ctx context.Context) ([]pluginsdk.SiteUserDataItem, error) {
	if a == nil || a.db == nil {
		return []pluginsdk.SiteUserDataItem{}, nil
	}
	sites, err := a.db.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	if len(sites) == 0 {
		return []pluginsdk.SiteUserDataItem{}, nil
	}

	sortedSites := make([]db.SiteRow, len(sites))
	copy(sortedSites, sites)
	sort.Slice(sortedSites, func(i, j int) bool {
		return sortedSites[i].ID < sortedSites[j].ID
	})

	byExactDomain := make(map[string]db.SiteRow, len(sortedSites))
	byURLDomain := make(map[string]db.SiteRow, len(sortedSites))
	byCatalogDomain := make(map[string]db.SiteRow, len(sortedSites))
	for _, s := range sortedSites {
		if s.ID <= 0 {
			continue
		}
		if dom := indexer.NormalizeDomain(s.Domain); dom != "" {
			if _, exists := byExactDomain[dom]; !exists {
				byExactDomain[dom] = s
			}
		}
		if urlDom := indexer.NormalizeDomain(s.URL); urlDom != "" {
			if _, exists := byURLDomain[urlDom]; !exists {
				byURLDomain[urlDom] = s
			}
		}
		if def, ok := a.lookupSiteDef(s.Domain, s.URL); ok {
			if canonDom := indexer.NormalizeDomain(def.Domain); canonDom != "" {
				if _, exists := byCatalogDomain[canonDom]; !exists {
					byCatalogDomain[canonDom] = s
				}
			}
		}
	}

	matchManagedSite := func(rawDomain string) (db.SiteRow, bool) {
		key := indexer.NormalizeDomain(rawDomain)
		if key == "" {
			return db.SiteRow{}, false
		}
		if s, ok := byExactDomain[key]; ok {
			return s, true
		}
		if s, ok := byURLDomain[key]; ok {
			return s, true
		}
		if s, ok := byCatalogDomain[key]; ok {
			return s, true
		}
		return db.SiteRow{}, false
	}

	rows, err := a.db.ListLatestSiteUserData(ctx)
	if err != nil {
		return nil, err
	}
	attemptRows, err := a.db.ListLatestSiteUserDataAttempts(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 && len(attemptRows) == 0 {
		return []pluginsdk.SiteUserDataItem{}, nil
	}

	boolPtr := func(v bool) *bool { return &v }
	isNewerStamp := func(dayA, tmA, atA string, idA int64, dayB, tmB, atB string, idB int64) bool {
		switch {
		case dayA != dayB:
			return dayA > dayB
		case tmA != tmB:
			return tmA > tmB
		case atA != atB:
			return atA > atB
		default:
			return idA > idB
		}
	}

	type pickedEntry struct {
		item  pluginsdk.SiteUserDataItem
		rowID int64
	}
	bySiteID := make(map[int64]pickedEntry, len(rows))
	for _, r := range rows {
		// 双重防御：忽略带错误信息的失败行
		if strings.TrimSpace(r.ErrMsg) != "" {
			continue
		}
		site, ok := matchManagedSite(r.Domain)
		if !ok {
			continue
		}
		day, tm, updatedAt := normalizeSiteUserDataTimestamp(r.UpdatedDay, r.UpdatedTime)
		siteName := strings.TrimSpace(site.Name)
		if siteName == "" {
			siteName = strings.TrimSpace(r.Name)
		}
		siteDomain := indexer.NormalizeDomain(site.Domain)
		if siteDomain == "" {
			siteDomain = indexer.NormalizeDomain(site.URL)
		}
		if siteDomain == "" {
			siteDomain = indexer.NormalizeDomain(r.Domain)
		}
		seeding := sanitizeSiteUserDataNonNegInt(r.Seeding)
		seedingSize := sanitizeSiteUserDataNonNegInt64(r.SeedingSize)
		seedingSizeKnown := seeding == 0 || seedingSize > 0
		cand := pluginsdk.SiteUserDataItem{
			SiteID:           site.ID,
			Name:             siteName,
			Domain:           siteDomain,
			SiteUserID:       strings.TrimSpace(r.UserID),
			Username:         strings.TrimSpace(r.Username),
			UserLevel:        strings.TrimSpace(r.UserLevel),
			JoinAt:           strings.TrimSpace(r.JoinAt),
			Bonus:            sanitizeSiteUserDataFiniteFloat(r.Bonus),
			Upload:           sanitizeSiteUserDataNonNegInt64(r.Upload),
			Download:         sanitizeSiteUserDataNonNegInt64(r.Download),
			Ratio:            sanitizeSiteUserDataFiniteFloat(r.Ratio),
			Seeding:          seeding,
			SeedingSize:      seedingSize,
			SeedingSizeKnown: boolPtr(seedingSizeKnown),
			Leeching:         sanitizeSiteUserDataNonNegInt(r.Leeching),
			LeechingSize:     sanitizeSiteUserDataNonNegInt64(r.LeechingSize),
			MessageUnread:    max(0, r.MessageUnread),
			UpdatedDay:       day,
			UpdatedTime:      tm,
			UpdatedAt:        updatedAt,
			LastRefreshOK:    boolPtr(true),
			LastRefreshAt:    updatedAt,
		}
		if prev, exists := bySiteID[site.ID]; exists {
			if !isNewerStamp(cand.UpdatedDay, cand.UpdatedTime, cand.UpdatedAt, r.ID, prev.item.UpdatedDay, prev.item.UpdatedTime, prev.item.UpdatedAt, prev.rowID) {
				continue
			}
		}
		bySiteID[site.ID] = pickedEntry{item: cand, rowID: r.ID}
	}

	type attemptEntry struct {
		site      db.SiteRow
		row       db.SiteUserDataAttemptRow
		day       string
		tm        string
		updatedAt string
	}
	latestAttemptBySiteID := make(map[int64]attemptEntry, len(attemptRows))
	for _, ar := range attemptRows {
		site, ok := matchManagedSite(ar.Domain)
		if !ok {
			continue
		}
		day, tm, updatedAt := normalizeSiteUserDataTimestamp(ar.UpdatedDay, ar.UpdatedTime)
		if prev, exists := latestAttemptBySiteID[site.ID]; exists {
			if !isNewerStamp(day, tm, updatedAt, ar.ID, prev.day, prev.tm, prev.updatedAt, prev.row.ID) {
				continue
			}
		}
		latestAttemptBySiteID[site.ID] = attemptEntry{
			site:      site,
			row:       ar,
			day:       day,
			tm:        tm,
			updatedAt: updatedAt,
		}
	}

	for siteID, att := range latestAttemptBySiteID {
		failed := strings.TrimSpace(att.row.ErrMsg) != ""
		if entry, hasSuccess := bySiteID[siteID]; hasSuccess {
			if failed && isNewerStamp(att.day, att.tm, att.updatedAt, att.row.ID, entry.item.UpdatedDay, entry.item.UpdatedTime, entry.item.UpdatedAt, entry.rowID) {
				// 历史成功 + 最近刷新失败：保留历史成功快照数值与 UpdatedAt，叠加最近失败脱敏状态
				entry.item.LastRefreshOK = boolPtr(false)
				entry.item.LastRefreshAt = att.updatedAt
				entry.item.LastErrorCode = pluginsdk.ClassifySiteUserDataErrorCode(att.row.ErrMsg)
				bySiteID[siteID] = entry
			}
			continue
		}
		// 从未成功仅失败：输出最小脱敏投影行（仅站点身份 + 刷新失败状态，不伪造成功快照与做种体积）
		if !failed {
			continue
		}
		siteName := strings.TrimSpace(att.site.Name)
		if siteName == "" {
			siteName = strings.TrimSpace(att.row.Name)
		}
		siteDomain := indexer.NormalizeDomain(att.site.Domain)
		if siteDomain == "" {
			siteDomain = indexer.NormalizeDomain(att.site.URL)
		}
		if siteDomain == "" {
			siteDomain = indexer.NormalizeDomain(att.row.Domain)
		}
		bySiteID[siteID] = pickedEntry{
			item: pluginsdk.SiteUserDataItem{
				SiteID:           att.site.ID,
				Name:             siteName,
				Domain:           siteDomain,
				SeedingSizeKnown: boolPtr(false),
				LastRefreshOK:    boolPtr(false),
				LastRefreshAt:    att.updatedAt,
				LastErrorCode:    pluginsdk.ClassifySiteUserDataErrorCode(att.row.ErrMsg),
			},
			rowID: att.row.ID,
		}
	}

	out := make([]pluginsdk.SiteUserDataItem, 0, len(bySiteID))
	for _, entry := range bySiteID {
		out = append(out, entry.item)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SiteID < out[j].SiteID
	})
	return out, nil
}

// pluginSiteAdapterWithRefresh 在装配 SiteChain 时为 SiteGateway 叠加受控刷新能力（SiteUserDataRefresher）。
type pluginSiteAdapterWithRefresh struct {
	*pluginSiteAdapter
	siteChain *chain.SiteChain
}

var _ pluginhost.SiteUserDataRefresher = (*pluginSiteAdapterWithRefresh)(nil)

const pluginSiteUserDataRefreshMaxConcurrency = 3

func (a *pluginSiteAdapterWithRefresh) RefreshSiteUserData(ctx context.Context, siteIDs []int64) (*pluginsdk.SiteUserDataRefreshResponse, error) {
	if a == nil || a.siteChain == nil {
		return nil, fmt.Errorf("站点链未初始化")
	}
	if len(siteIDs) > 0 {
		if a.db == nil {
			return nil, fmt.Errorf("数据库未初始化")
		}
		rows, err := a.db.ListSites(ctx)
		if err != nil {
			return nil, err
		}
		byID := make(map[int64]db.SiteRow, len(rows))
		for _, r := range rows {
			if r.ID > 0 {
				byID[r.ID] = r
			}
		}
		for _, id := range siteIDs {
			row, exists := byID[id]
			if !exists {
				return nil, &pluginhost.SiteUserDataRefreshValidationError{
					Message: fmt.Sprintf("站点 ID %d 不存在", id),
				}
			}
			if !row.IsActive {
				return nil, &pluginhost.SiteUserDataRefreshValidationError{
					Message: fmt.Sprintf("站点 ID %d 未启用，无法触发刷新", id),
				}
			}
			isPublic := row.Public != 0
			if !isPublic {
				if def, ok := a.lookupSiteDef(row.Domain, row.URL); ok && def.Public {
					isPublic = true
				}
			}
			if isPublic {
				return nil, &pluginhost.SiteUserDataRefreshValidationError{
					Message: fmt.Sprintf("站点 ID %d 为公开站点，不支持用户统计刷新", id),
				}
			}
		}
	}

	refreshCtx := chain.WithSiteUserDataRefreshTrigger(ctx, chain.SiteUserDataRefreshTriggerPlugin)
	batch, err := a.siteChain.RefreshSitesUserData(refreshCtx, siteIDs, pluginSiteUserDataRefreshMaxConcurrency)
	if err != nil {
		return nil, err
	}
	results := make([]pluginsdk.SiteUserDataRefreshSiteResult, 0, len(batch.Results))
	for _, it := range batch.Results {
		results = append(results, pluginsdk.SiteUserDataRefreshSiteResult{
			SiteID:    it.SiteID,
			OK:        it.OK,
			ErrorCode: it.ErrorCode,
		})
	}
	return &pluginsdk.SiteUserDataRefreshResponse{
		Scope:          batch.Scope,
		RequestedCount: batch.RequestedCount,
		SucceededCount: batch.SucceededCount,
		FailedCount:    batch.FailedCount,
		SkippedCount:   batch.SkippedCount,
		Coalesced:      batch.Coalesced,
		RefreshedAt:    batch.RefreshedAt.UTC().Format(time.RFC3339),
		Results:        results,
	}, nil
}

// ==================== 7. MediaServer 刷新适配器（by_path / item / library / scheduled_task） ====================

type mediaServerRefreshStore interface {
	ListNames() []string
	GetClient(serverName string) (mediaserver.ServerClient, error)
	ScheduleRefresh(ctx context.Context, serverName string, targetPath string, mediaType domain.MediaType) error
}

type pluginMediaServerRefreshAdapter struct {
	ms    *mediaserver.Manager
	db    *db.DB
	store mediaServerRefreshStore
}

func (a *pluginMediaServerRefreshAdapter) refreshStore() mediaServerRefreshStore {
	if a == nil {
		return nil
	}
	if a.store != nil {
		return a.store
	}
	if a.ms != nil {
		return a.ms
	}
	return nil
}

func (a *pluginMediaServerRefreshAdapter) Refresh(ctx context.Context, req pluginsdk.MediaServerRefreshRequest) (*pluginsdk.MediaServerRefreshResponse, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		switch {
		case strings.TrimSpace(req.ItemID) != "":
			mode = pluginsdk.RefreshModeItem
		case strings.TrimSpace(req.TaskName) != "":
			mode = pluginsdk.RefreshModeScheduledTask
		case strings.TrimSpace(req.Path) != "":
			mode = pluginsdk.RefreshModeByPath
		default:
			mode = pluginsdk.RefreshModeLibrary
		}
	}

	targetServer := strings.TrimSpace(req.Server)
	embyHelper := &pluginEmbyUserAdapter{ms: a.ms, db: a.db}

	switch mode {
	case pluginsdk.RefreshModeByPath:
		p := strings.TrimSpace(req.Path)
		if p == "" {
			return nil, errors.New("by_path 模式必须提供 path")
		}
		store := a.refreshStore()
		if store == nil {
			return nil, errors.New("媒体服务器管理器未初始化")
		}
		names, err := a.resolveTargetServersOrError(targetServer)
		if err != nil {
			return nil, err
		}
		mtype := domain.NormalizeMediaType(req.MediaType)
		var (
			firstErr         error
			refreshedServers []string
		)
		for _, n := range names {
			if err := store.ScheduleRefresh(ctx, n, p, mtype); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			refreshedServers = append(refreshedServers, n)
		}
		if firstErr != nil {
			return nil, firstErr
		}
		if len(refreshedServers) == 0 {
			if targetServer != "" {
				return nil, fmt.Errorf("未找到指定媒体服务器 %q（未执行刷新）", targetServer)
			}
			return nil, errors.New("未能刷新任何已启用的媒体服务器")
		}
		return &pluginsdk.MediaServerRefreshResponse{
			Success: true,
			Server:  strings.Join(refreshedServers, ","),
			Mode:    mode,
			Message: fmt.Sprintf("已提交局部路径刷新: %s", p),
		}, nil

	case pluginsdk.RefreshModeLibrary:
		for _, r := range req.LibraryID {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("非法的 library_id: %w", mediaserver.ErrInvalidItemID)
			}
		}
		libraryID := strings.TrimSpace(req.LibraryID)
		if libraryID != "" {
			if _, err := mediaserver.SanitizeLibraryID(libraryID); err != nil {
				return nil, fmt.Errorf("非法的 library_id: %w", err)
			}
		}
		store := a.refreshStore()
		if store == nil {
			return nil, errors.New("媒体服务器管理器未初始化")
		}
		names, err := a.resolveTargetServersOrError(targetServer)
		if err != nil {
			return nil, err
		}
		var (
			firstErr         error
			refreshedServers []string
		)
		for _, n := range names {
			cli, err := store.GetClient(n)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("获取媒体服务器 %q 客户端失败: %w", n, err)
				}
				continue
			}
			if cli == nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("未找到指定媒体服务器 %q（客户端为空）", n)
				}
				continue
			}
			if libraryID != "" {
				refresher, ok := cli.(mediaserver.MediaLibraryRefresher)
				if !ok {
					if firstErr == nil {
						firstErr = fmt.Errorf("媒体服务器 %q (%s) 不支持按 library_id 刷新", n, cli.Config().Type)
					}
					continue
				}
				if err := refresher.RefreshLibrary(ctx, libraryID); err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("媒体服务器 %q 刷新媒体库 %q 失败: %w", n, libraryID, err)
					}
					continue
				}
			} else {
				if err := cli.RefreshRoot(ctx); err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("媒体服务器 %q 刷新根库失败: %w", n, err)
					}
					continue
				}
			}
			refreshedServers = append(refreshedServers, n)
		}
		if firstErr != nil {
			return nil, firstErr
		}
		if len(refreshedServers) == 0 {
			if targetServer != "" {
				return nil, fmt.Errorf("未找到指定媒体服务器 %q（未执行刷新）", targetServer)
			}
			return nil, errors.New("未能刷新任何已启用的媒体服务器")
		}
		msg := "已触发媒体库刷新"
		if libraryID != "" {
			msg = fmt.Sprintf("已触发媒体库 %s 刷新", libraryID)
		}
		return &pluginsdk.MediaServerRefreshResponse{
			Success: true,
			Server:  strings.Join(refreshedServers, ","),
			Mode:    mode,
			Message: msg,
		}, nil

	case pluginsdk.RefreshModeItem:
		itemID := strings.TrimSpace(req.ItemID)
		if itemID == "" {
			return nil, errors.New("item 模式必须提供 item_id")
		}
		svName, cfg, err := embyHelper.resolveEmbyServer(ctx, targetServer)
		if err != nil {
			return nil, err
		}
		apiPath := "/Items/" + url.PathEscape(itemID) + "/Refresh?Recursive=true&MetadataRefreshMode=Default&ImageRefreshMode=Default&ReplaceAllMetadata=false&ReplaceAllImages=false"
		if err := embyHelper.doEmbyAdminJSON(ctx, cfg, http.MethodPost, apiPath, nil, nil); err != nil {
			return nil, err
		}
		return &pluginsdk.MediaServerRefreshResponse{
			Success: true,
			Server:  svName,
			Mode:    mode,
			Message: fmt.Sprintf("已触发媒体条目 %s 刷新", itemID),
		}, nil

	case pluginsdk.RefreshModeScheduledTask:
		taskName := strings.TrimSpace(req.TaskName)
		if taskName == "" {
			return nil, errors.New("scheduled_task 模式必须提供 task_name")
		}
		svName, cfg, err := embyHelper.resolveEmbyServer(ctx, targetServer)
		if err != nil {
			return nil, err
		}
		var tasks []struct {
			ID   string `json:"Id"`
			Key  string `json:"Key"`
			Name string `json:"Name"`
		}
		if err := embyHelper.doEmbyAdminJSON(ctx, cfg, http.MethodGet, "/ScheduledTasks", nil, &tasks); err != nil {
			return nil, err
		}
		matchedID := ""
		matchedName := ""
		for _, t := range tasks {
			if strings.EqualFold(t.Key, taskName) || strings.EqualFold(t.Name, taskName) || strings.EqualFold(t.ID, taskName) {
				matchedID = t.ID
				matchedName = t.Name
				break
			}
		}
		if matchedID == "" {
			return nil, fmt.Errorf("媒体服 %s 中未找到计划任务 %q", svName, taskName)
		}
		if err := embyHelper.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/ScheduledTasks/Running/"+url.PathEscape(matchedID), nil, nil); err != nil {
			return nil, err
		}
		return &pluginsdk.MediaServerRefreshResponse{
			Success: true,
			Server:  svName,
			Mode:    mode,
			Message: fmt.Sprintf("已触发媒体服计划任务 %s (%s)", matchedName, matchedID),
		}, nil

	default:
		return nil, fmt.Errorf("不支持的媒体服刷新模式: %s", mode)
	}
}

func (a *pluginMediaServerRefreshAdapter) resolveTargetServersOrError(targetServer string) ([]string, error) {
	names := a.resolveTargetServers(targetServer)
	if len(names) == 0 {
		if targetServer != "" {
			return nil, fmt.Errorf("未找到指定媒体服务器 %q（未注册或未启用）", targetServer)
		}
		return nil, errors.New("当前没有已启用的媒体服务器")
	}
	return names, nil
}

func (a *pluginMediaServerRefreshAdapter) resolveTargetServers(server string) []string {
	store := a.refreshStore()
	if store == nil {
		return nil
	}
	if server != "" {
		if cli, err := store.GetClient(server); err == nil && cli != nil {
			return []string{server}
		}
		return nil
	}
	names := store.ListNames()
	sort.Strings(names)
	return names
}

// ==================== 8. 工作流引用检测适配器（卸载前预警） ====================

type pluginWorkflowRefAdapter struct {
	db *db.DB
}

func (a *pluginWorkflowRefAdapter) FindPluginWorkflowRefs(ctx context.Context, pluginID string) ([]pluginhost.WorkflowReference, error) {
	if a.db == nil || strings.TrimSpace(pluginID) == "" {
		return nil, nil
	}
	list, err := a.db.ListWorkflowActionRefs(ctx)
	if err != nil {
		return nil, err
	}
	prefix := "plugin." + strings.TrimSpace(pluginID) + "."
	var refs []pluginhost.WorkflowReference
	for _, wf := range list {
		for _, rawAct := range wf.Actions {
			m, ok := rawAct.(map[string]any)
			if !ok {
				continue
			}
			actType := strings.TrimSpace(firstNonEmptyMapStr(m, "type", "action"))
			nodeID := strings.TrimSpace(firstNonEmptyMapStr(m, "id"))
			if strings.HasPrefix(actType, prefix) {
				refs = append(refs, pluginhost.WorkflowReference{
					WorkflowID:   wf.ID,
					WorkflowName: wf.Name,
					NodeID:       nodeID,
					ActionType:   actType,
				})
				continue
			}
			if actType == "InvokePluginAction" {
				if dataMap, ok := m["data"].(map[string]any); ok {
					if strings.EqualFold(strings.TrimSpace(fmt.Sprint(dataMap["plugin_id"])), pluginID) {
						refs = append(refs, pluginhost.WorkflowReference{
							WorkflowID:   wf.ID,
							WorkflowName: wf.Name,
							NodeID:       nodeID,
							ActionType:   actType,
						})
					}
				}
			}
		}
	}
	return refs, nil
}

// ==================== 9. D2 工作流插件动作网关适配器（L4 -> L3 窄接口） ====================

type workflowPluginActionAdapter struct {
	pm *pluginhost.Manager
}

// NewWorkflowPluginActionAdapter 将 pluginhost.Manager 适配为 L3 workflow.PluginActionGateway（不破坏 L3 DAG）。
func NewWorkflowPluginActionAdapter(pm *pluginhost.Manager) workflow.PluginActionGateway {
	if pm == nil {
		return nil
	}
	return &workflowPluginActionAdapter{pm: pm}
}

func (a *workflowPluginActionAdapter) ListPluginActions() []workflow.PluginActionSpec {
	if a == nil || a.pm == nil {
		return nil
	}
	registered := a.pm.ListWorkflowActions()
	out := make([]workflow.PluginActionSpec, 0, len(registered))
	for _, r := range registered {
		out = append(out, workflow.PluginActionSpec{
			Type:        r.Type,
			PluginID:    r.PluginID,
			PluginName:  r.PluginName,
			ActionID:    r.Spec.ID,
			Name:        r.Spec.Name,
			Description: r.Spec.Description,
			InputSchema: r.Spec.InputSchema,
			Enabled:     r.Enabled,
			Running:     r.Running,
		})
	}
	return out
}

func (a *workflowPluginActionAdapter) InvokePluginAction(ctx context.Context, pluginID, actionID string, params map[string]any, wfCtx map[string]any) (map[string]any, error) {
	if a == nil || a.pm == nil {
		return nil, fmt.Errorf("插件 %s 未启用", pluginID)
	}
	return a.pm.InvokeWorkflowAction(ctx, pluginID, actionID, params, wfCtx)
}

// ==================== 10. D3 MCP 动态插件工具适配器（L4 -> MCP 窄接口） ====================

type mcpPluginToolAdapter struct {
	pm *pluginhost.Manager
}

// NewMCPPluginToolAdapter 将 pluginhost.Manager 适配为 mcp.PluginToolBackend。
func NewMCPPluginToolAdapter(pm *pluginhost.Manager) mcp.PluginToolBackend {
	if pm == nil {
		return nil
	}
	return &mcpPluginToolAdapter{pm: pm}
}

func (a *mcpPluginToolAdapter) ListTools() []mcp.PluginToolSpec {
	if a == nil || a.pm == nil {
		return nil
	}
	list := a.pm.ListMCPTools()
	out := make([]mcp.PluginToolSpec, 0, len(list))
	for _, it := range list {
		out = append(out, mcp.PluginToolSpec{
			FullName:       it.FullName,
			PluginID:       it.PluginID,
			ToolName:       it.Spec.Name,
			Description:    it.Spec.Description,
			ReadOnly:       it.ReadOnly,
			AllowedForUser: it.AllowedForUser,
			InputSchema:    it.Spec.InputSchema,
		})
	}
	return out
}

func (a *mcpPluginToolAdapter) InvokeTool(ctx context.Context, pluginID, toolName string, args map[string]any, principal *mcp.Principal) (any, error) {
	if a == nil || a.pm == nil {
		return nil, fmt.Errorf("插件 %s 未启用", pluginID)
	}
	actor := ""
	isSuper := false
	if principal != nil {
		actor = principal.Username
		isSuper = principal.IsAdmin
	}
	role := "user"
	if isSuper {
		role = "admin"
	}
	return a.pm.InvokeMCPTool(ctx, pluginID, toolName, args, pluginhost.ProxyActor{
		Username:    actor,
		Role:        role,
		IsSuperuser: isSuper,
		TraceID:     logging.TraceIDFromContext(ctx),
	})
}

// BindPluginLibraryChecker 在 SubscribeChain / LibraryChecker 装配完成后延迟绑定至插件宿主能力集合。
func BindPluginLibraryChecker(caps pluginhost.Capabilities, checker chain.LibraryChecker) {
	if adapter, ok := caps.LibraryExists.(*pluginLibraryExistsAdapter); ok && adapter != nil {
		adapter.mu.Lock()
		adapter.checker = checker
		adapter.mu.Unlock()
	}
	if subAdapter, ok := caps.Subscribes.(*pluginSubscribeAdapter); ok && subAdapter != nil {
		subAdapter.mu.Lock()
		subAdapter.libChecker = checker
		subAdapter.mu.Unlock()
	}
}

type pluginLibraryExistsAdapter struct {
	mu      sync.RWMutex
	db      *db.DB
	checker chain.LibraryChecker
}

func (a *pluginLibraryExistsAdapter) CheckMediaLibraryExists(ctx context.Context, req pluginsdk.MediaLibraryExistsRequest) (*pluginsdk.MediaLibraryExistsResponse, error) {
	mtype := domain.NormalizeMediaType(req.Type)
	sub := &chain.SubscribeRecord{
		Name:         strings.TrimSpace(req.Title),
		Year:         strings.TrimSpace(req.Year),
		Type:         mtype,
		TMDBID:       req.TMDBID,
		IMDBID:       strings.TrimSpace(req.IMDBID),
		DoubanID:     strings.TrimSpace(req.DoubanID),
		BangumiID:    req.BangumiID,
		TotalEpisode: req.TotalEpisode,
	}
	targetSeason := 1
	if req.Season != nil && *req.Season >= 0 {
		sub.Season = *req.Season
		targetSeason = *req.Season
	}
	a.mu.RLock()
	chk := a.checker
	a.mu.RUnlock()
	if chk == nil {
		return &pluginsdk.MediaLibraryExistsResponse{
			Verified:      false,
			LibrarySource: "unavailable",
			Reason:        "宿主媒体库核验器尚未就绪",
		}, nil
	}

	pres, err := chk.CheckLibraryPresence(ctx, sub)
	if err != nil {
		return &pluginsdk.MediaLibraryExistsResponse{
			Verified:      false,
			LibrarySource: "unavailable",
			Reason:        "媒体库查询异常: " + err.Error(),
		}, nil
	}

	// 判断本次核验是否具备可信媒体库数据源：
	// 1) 实时媒体服务器（Emby/Jellyfin/Plex）查询成功；
	// 2) 或本地 mediaserveritem 快照表非空；
	// 3) 若以上均不可用，再查历史成功 transferhistory 作为离线兜底；仍全空则返回 Verified=false 阻止盲目订阅。
	verified := pres.LiveQueried
	libSource := "mediaserver_live"
	var cachedItems int64
	if !verified {
		libSource = "unavailable"
		if a.db != nil {
			if mvCnt, tvCnt, cerr := a.db.CountMediaServerItems(ctx); cerr == nil && mvCnt+tvCnt > 0 {
				cachedItems = int64(mvCnt + tvCnt)
				verified = true
				libSource = "mediaserver_cache"
			}
		}
	}

	movieExists := pres.MovieExists
	eps := append([]int(nil), pres.SeasonEpisodes[targetSeason]...)

	// 若实时查询与本地快照均未命中且尚未确认存在，在非实时模式下回查历史成功整理记录防老片重订
	if !pres.LiveQueried && a.db != nil && req.TMDBID > 0 && !movieExists && len(eps) == 0 {
		if tfPres, terr := a.db.QueryAnySuccessfulTransferPresence(ctx, mtype, req.TMDBID); terr == nil && tfPres.HasRows {
			if mtype == domain.MediaTypeMovie && tfPres.MovieExists {
				movieExists = true
				verified = true
				libSource = "transfer_history"
			} else if len(tfPres.SeasonEpisodes[targetSeason]) > 0 {
				eps = append([]int(nil), tfPres.SeasonEpisodes[targetSeason]...)
				verified = true
				libSource = "transfer_history"
			}
		}
	}

	if !verified {
		reason := "未连接可用媒体服务器且本地媒体库快照为空，无法确认是否已入库"
		if cachedItems > 0 {
			reason = ""
		}
		return &pluginsdk.MediaLibraryExistsResponse{
			Exists:        false,
			Complete:      false,
			Verified:      false,
			LibrarySource: "unavailable",
			Reason:        reason,
		}, nil
	}

	if mtype == domain.MediaTypeMovie {
		reason := ""
		if movieExists {
			reason = "电影已在媒体库中"
		}
		return &pluginsdk.MediaLibraryExistsResponse{
			Exists:        movieExists,
			Complete:      movieExists,
			Verified:      true,
			LibrarySource: libSource,
			Reason:        reason,
		}, nil
	}

	sort.Ints(eps)
	complete := false
	if len(eps) > 0 && req.TotalEpisode > 0 {
		set := make(map[int]bool, len(eps))
		for _, ep := range eps {
			set[ep] = true
		}
		complete = true
		for ep := 1; ep <= req.TotalEpisode; ep++ {
			if !set[ep] {
				complete = false
				break
			}
		}
	}
	reason := ""
	if complete {
		reason = fmt.Sprintf("第 %d 季已完整入库（%d/%d 集）", targetSeason, len(eps), req.TotalEpisode)
	} else if len(eps) > 0 {
		if req.TotalEpisode > 0 {
			reason = fmt.Sprintf("第 %d 季已入库 %d/%d 集", targetSeason, len(eps), req.TotalEpisode)
		} else {
			reason = fmt.Sprintf("第 %d 季已入库 %d 集", targetSeason, len(eps))
		}
	}
	return &pluginsdk.MediaLibraryExistsResponse{
		Exists:           len(eps) > 0,
		Complete:         complete,
		ExistingEpisodes: eps,
		Verified:         true,
		LibrarySource:    libSource,
		Reason:           reason,
	}, nil
}

type pluginMetadataOptionsAdapter struct {
	db               *db.DB
	downloader       *downloader.MultiManager
	ms               *mediaserver.Manager
	proxyURLProvider func(ctx context.Context) string
}

func (a *pluginMetadataOptionsAdapter) GetMetadataOptions(ctx context.Context) (*pluginsdk.MetadataOptionsResponse, error) {
	out := &pluginsdk.MetadataOptionsResponse{
		TargetStorages: []string{"local", "u115", "u139", "guangya", "gdrive"},
	}
	if a.db != nil {
		seen := make(map[string]bool)
		for _, p := range LoadStructuredFilterProfiles(ctx, a.db) {
			name := strings.TrimSpace(p.Name)
			if name != "" && !seen[name] {
				seen[name] = true
				out.FilterGroups = append(out.FilterGroups, name)
			}
		}
		if len(out.FilterGroups) == 0 {
			if raw, ok, err := a.db.GetConfig(ctx, "UserFilterRuleGroups"); err == nil && ok {
				if list, ok := raw.([]any); ok {
					for _, it := range list {
						m, _ := it.(map[string]any)
						name := strings.TrimSpace(fmt.Sprint(m["name"]))
						if name != "" && name != "<nil>" && !seen[name] {
							seen[name] = true
							out.FilterGroups = append(out.FilterGroups, name)
						}
					}
				}
			}
		}
		if mvCnt, tvCnt, err := a.db.CountMediaServerItems(ctx); err == nil {
			out.LibraryItemCount = int64(mvCnt + tvCnt)
		}
	}
	if a.downloader != nil {
		out.Downloaders = a.downloader.ListNames()
	}
	if a.ms != nil {
		out.MediaServerCount = len(a.ms.ListNames())
	}
	out.LibraryReady = out.MediaServerCount > 0 || out.LibraryItemCount > 0
	if a.proxyURLProvider != nil && strings.TrimSpace(a.proxyURLProvider(ctx)) != "" {
		out.ProxyEnabled = true
	}
	return out, nil
}

// PluginMediaConvertInvoker 是宿主动态 MediaSource 转换派发函数签名（通常绑定至 pluginhost.Manager.InvokeMediaRecognizeConvert）。
type PluginMediaConvertInvoker func(ctx context.Context, req pluginsdk.MediaRecognizeConvertRequest) (*pluginsdk.MediaCandidate, error)

// BindPluginMediaConvertInvoker 将插件宿主动态媒体来源转换器绑定到 pluginMediaSearchAdapter，
// 使通过 caps.MediaSearch 直接发起的动态来源请求同样遵循受控转换与安全护栏。
func BindPluginMediaConvertInvoker(caps pluginhost.Capabilities, invoker PluginMediaConvertInvoker) {
	if adapter, ok := caps.MediaSearch.(*pluginMediaSearchAdapter); ok && adapter != nil {
		adapter.mu.Lock()
		adapter.dynamicConverter = invoker
		adapter.mu.Unlock()
	}
}

type pluginMediaSearchAdapter struct {
	mu               sync.RWMutex
	mediaChain       *chain.MediaChain
	tmdb             *metadata.TMDBClient
	dynamicConverter PluginMediaConvertInvoker
}

func mediaInfoToPluginCandidate(m *domain.MediaInfo) pluginsdk.MediaCandidate {
	if m == nil {
		return pluginsdk.MediaCandidate{}
	}
	seasons := make(map[int][]int, len(m.Seasons))
	for k, v := range m.Seasons {
		seasons[k] = append([]int(nil), v...)
	}
	return pluginsdk.MediaCandidate{
		Title:         m.Title,
		OriginalTitle: m.OriginalTitle,
		Year:          m.Year,
		Type:          string(m.Type),
		TMDBID:        m.TMDBID,
		IMDBID:        m.IMDBID,
		DoubanID:      m.DoubanID,
		BangumiID:     m.BangumiID,
		Poster:        m.PosterPath,
		Backdrop:      m.BackdropPath,
		Overview:      m.Overview,
		Vote:          m.VoteAverage,
		Genres:        append([]string(nil), m.Genres...),
		Seasons:       seasons,
	}
}

func normalizeMediaSearchSource(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "themoviedb", "tmdb_id":
		return metadata.SourceTMDB
	case "imdb", "imdb_id":
		return metadata.SourceIMDB
	default:
		return s
	}
}

func seasonMapInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

func mergeMatchedTMDBIntoDetail(det, matched *domain.MediaInfo) {
	if det == nil || matched == nil {
		return
	}
	det.TMDBID = matched.TMDBID
	if det.IMDBID == "" {
		det.IMDBID = matched.IMDBID
	}
	if det.PosterPath == "" {
		det.PosterPath = matched.PosterPath
	}
	if len(det.Seasons) == 0 && len(matched.Seasons) > 0 {
		det.Seasons = matched.Seasons
	}
}

// mapPluginMetadataSearchError 将 metadata 层哨兵错误统一映射为 pluginhost 桥接错误，
// 确保所有内置来源（IMDB 及 douban/bangumi/anilist/tvdb/tmdb 等）均返回语义化 HTTP 400/404/503，
// 仅真实上游异常透出 500。
func mapPluginMetadataSearchError(err error, src, mid string, imdbRequested bool) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, metadata.ErrInvalidIMDBID):
		return fmt.Errorf("%w: %v", pluginhost.ErrMetadataInvalidParam, err)
	case errors.Is(err, metadata.ErrMetadataProviderUnavailable):
		return fmt.Errorf("%w: %v", pluginhost.ErrMetadataUnavailable, err)
	case errors.Is(err, metadata.ErrNoMetadataResult):
		if imdbRequested {
			return fmt.Errorf("%w: 无法通过 IMDB ID %s 匹配到影视条目", pluginhost.ErrMetadataNotFound, mid)
		}
		if src != "" && mid != "" {
			return fmt.Errorf("%w: 无法通过 %s ID %s 匹配到影视条目", pluginhost.ErrMetadataNotFound, src, mid)
		}
		return fmt.Errorf("%w: %v", pluginhost.ErrMetadataNotFound, err)
	default:
		return err
	}
}

func (a *pluginMediaSearchAdapter) SearchMedia(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error) {
	if req.Season != nil && *req.Season < 0 {
		return nil, fmt.Errorf("%w: season 不能为负数 (%d)", pluginhost.ErrMetadataInvalidParam, *req.Season)
	}
	season := 0
	if req.Season != nil {
		season = *req.Season
	}

	// 动态 MediaSource 拦截与受控分发：
	// 仅对非宿主内置来源启用动态校验与插件钩子，严禁第三方插件覆盖或劫持任何内置来源。
	if req.Source != "" {
		trimmedSrc := strings.TrimSpace(req.Source)
		if trimmedSrc == "" {
			return nil, fmt.Errorf("%w: source 不能为空白", pluginhost.ErrMetadataInvalidParam)
		}
		if !pluginsdk.IsBuiltinMediaSource(trimmedSrc) {
			if err := pluginsdk.ValidateDynamicMediaSource(req.Source); err != nil {
				return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataInvalidParam, err)
			}
			mid := strings.TrimSpace(req.MediaID)
			if mid == "" {
				return nil, fmt.Errorf("%w: 动态来源 %s 必须提供有效的 media_id", pluginhost.ErrMetadataInvalidParam, req.Source)
			}
			a.mu.RLock()
			conv := a.dynamicConverter
			a.mu.RUnlock()
			if conv == nil {
				return nil, fmt.Errorf("%w: 未找到处理动态来源 %s 的已启用转换插件", pluginhost.ErrMetadataNotFound, req.Source)
			}
			cand, err := conv(ctx, pluginsdk.MediaRecognizeConvertRequest{
				Source:       req.Source,
				MediaID:      mid,
				TargetSource: "tmdb",
				Type:         req.Type,
				Year:         req.Year,
				Season:       req.Season,
			})
			if err != nil {
				return nil, err
			}
			if cand == nil {
				return nil, fmt.Errorf("%w: 无法通过动态来源 %s 解析媒体 ID %s", pluginhost.ErrMetadataNotFound, req.Source, mid)
			}
			return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{*cand}}, nil
		}
	}

	mtype := domain.NormalizeMediaType(req.Type)
	src := normalizeMediaSearchSource(req.Source)
	mid := strings.TrimSpace(req.MediaID)
	rawIMDB := strings.TrimSpace(req.IMDBID)

	imdbRequested := src == metadata.SourceIMDB
	if mid == "" {
		switch {
		case src == metadata.SourceIMDB:
			mid = rawIMDB
		case src == metadata.SourceTMDB && req.TMDBID > 0:
			mid = strconv.Itoa(req.TMDBID)
		case src == metadata.SourceDouban && strings.TrimSpace(req.DoubanID) != "":
			mid = strings.TrimSpace(req.DoubanID)
		case src == metadata.SourceBangumi && req.BangumiID > 0:
			mid = strconv.Itoa(req.BangumiID)
		case req.TMDBID > 0:
			src = metadata.SourceTMDB
			mid = strconv.Itoa(req.TMDBID)
		case rawIMDB != "":
			src = metadata.SourceIMDB
			mid = rawIMDB
			imdbRequested = true
		case strings.TrimSpace(req.DoubanID) != "":
			src = metadata.SourceDouban
			mid = strings.TrimSpace(req.DoubanID)
		case req.BangumiID > 0:
			src = metadata.SourceBangumi
			mid = strconv.Itoa(req.BangumiID)
		}
	}

	if imdbRequested {
		if mid == "" {
			return nil, fmt.Errorf("%w: source=imdb 必须提供有效的 media_id 或 imdb_id", pluginhost.ErrMetadataInvalidParam)
		}
		normMid, err := metadata.NormalizeIMDBID(mid)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataInvalidParam, err)
		}
		if rawIMDB != "" {
			normField, ferr := metadata.NormalizeIMDBID(rawIMDB)
			if ferr != nil {
				return nil, fmt.Errorf("%w: %v", pluginhost.ErrMetadataInvalidParam, ferr)
			}
			if normField != normMid {
				return nil, fmt.Errorf("%w: media_id(%s) 与 imdb_id(%s) 不一致", pluginhost.ErrMetadataInvalidParam, normMid, normField)
			}
		}
		mid = normMid
	}

	if a.mediaChain == nil {
		if imdbRequested {
			return nil, fmt.Errorf("%w: 元数据检索链未初始化", pluginhost.ErrMetadataUnavailable)
		}
		return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{}}, nil
	}

	if src != "" && mid != "" {
		det, err := a.mediaChain.GetDetailWithSeason(ctx, src, mid, mtype, season)
		if err != nil {
			return nil, mapPluginMetadataSearchError(err, src, mid, imdbRequested)
		}
		if det == nil {
			if imdbRequested {
				return nil, fmt.Errorf("%w: 无法通过 IMDB ID %s 匹配到影视条目", pluginhost.ErrMetadataNotFound, mid)
			}
			return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{}}, nil
		}
		if imdbRequested && det.TMDBID <= 0 {
			return nil, fmt.Errorf("%w: IMDB ID %s 未能转换为有效的 TMDB ID", pluginhost.ErrMetadataNotFound, mid)
		}
		// 若通过 douban/bangumi/anilist/tvdb 等非 TMDB 来源查得详情但尚缺 TMDBID，
		// 透传 Season 按结构化信息与按季匹配引擎对齐 TMDB，确保续季或同名多季条目精准匹配。
		if det.TMDBID == 0 && strings.TrimSpace(det.Title) != "" {
			matchType := det.Type
			if matchType == "" || matchType == domain.MediaTypeUnknown {
				matchType = mtype
			}
			matchYear := strings.TrimSpace(det.Year)
			if matchYear == "" {
				matchYear = strings.TrimSpace(req.Year)
			}
			parsed := &domain.ParsedMedia{
				Title:        strings.TrimSpace(det.Title),
				CNName:       strings.TrimSpace(det.Title),
				ENName:       strings.TrimSpace(det.EnTitle),
				OriginalName: strings.TrimSpace(det.OriginalTitle),
				Year:         matchYear,
				Type:         matchType,
			}
			if req.Season != nil {
				sv := *req.Season
				parsed.BeginSeason = &sv
			}
			if matched, rerr := a.mediaChain.RecognizeMedia(ctx, parsed); rerr == nil && matched != nil && matched.TMDBID > 0 {
				mergeMatchedTMDBIntoDetail(det, matched)
			}
			if det.TMDBID == 0 && a.tmdb != nil {
				metaAdapter := &pluginMetadataAdapter{tmdb: a.tmdb}
				if matched, merr := metaAdapter.MatchTMDB(ctx, pluginsdk.TMDBMatchRequest{
					Name:      strings.TrimSpace(det.Title),
					Year:      matchYear,
					MediaType: string(matchType),
					Season:    req.Season,
				}); merr == nil && matched != nil && matched.TMDBID > 0 {
					det.TMDBID = matched.TMDBID
					if det.IMDBID == "" {
						det.IMDBID = matched.IMDBID
					}
					if det.PosterPath == "" {
						det.PosterPath = matched.PosterPath
					}
					if len(det.Seasons) == 0 && len(matched.Seasons) > 0 {
						det.Seasons = make(map[int][]int, len(matched.Seasons))
						for _, s := range matched.Seasons {
							sn := seasonMapInt(s["season_number"])
							epCount := seasonMapInt(s["episode_count"])
							if sn < 0 || epCount <= 0 {
								continue
							}
							eps := make([]int, epCount)
							for i := 1; i <= epCount; i++ {
								eps[i-1] = i
							}
							det.Seasons[sn] = eps
						}
					}
				}
			}
			if det.TMDBID == 0 {
				query := strings.TrimSpace(det.Title)
				if matchYear != "" {
					query += " " + matchYear
				}
				if req.Season != nil && *req.Season > 0 {
					query += fmt.Sprintf(" S%02d", *req.Season)
				}
				if _, matched, rerr := a.mediaChain.Recognize(ctx, query, "", nil, false); rerr == nil && matched != nil && matched.TMDBID > 0 {
					mergeMatchedTMDBIntoDetail(det, matched)
				}
			}
		}
		cand := mediaInfoToPluginCandidate(det)
		if imdbRequested && strings.TrimSpace(cand.IMDBID) == "" {
			cand.IMDBID = mid
		}
		return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{cand}}, nil
	}

	kw := strings.TrimSpace(req.Keyword)
	if kw == "" {
		return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{}}, nil
	}
	limit := req.Limit
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	items, err := a.mediaChain.Search(ctx, kw, mtype, 1)
	if err != nil {
		return nil, mapPluginMetadataSearchError(err, "", "", false)
	}
	out := make([]pluginsdk.MediaCandidate, 0, min(limit, len(items)))
	for i := range items {
		if len(out) >= limit {
			break
		}
		it := items[i]
		out = append(out, mediaInfoToPluginCandidate(&it))
	}
	return &pluginsdk.MediaSearchResponse{Items: out}, nil
}

const maxNetFetchResponseBytes = pluginsdk.MaxNetFetchResponseBytes

type netFetchResponseTooLargeError struct {
	limitBytes int64
}

func (e netFetchResponseTooLargeError) Error() string {
	return fmt.Sprintf("外网响应体超过最大限制 (%d MiB)", e.limitBytes>>20)
}

func (e netFetchResponseTooLargeError) Unwrap() error {
	return pluginsdk.ErrResponseTooLarge
}

type pluginNetFetchAdapter struct {
	proxyURLProvider    func(ctx context.Context) string
	directClient        *http.Client
	allowPrivateForTest bool // 仅用于包内单测连接本地 httptest 服务，生产路径恒为 false
}

// netFetchResponseHeaderWhitelist 为 /host/v1/net/fetch 严格受控的响应头返回白名单。
// 仅保留基础元信息与安全诊断头，严禁放开 Set-Cookie、Authorization、Proxy-Authorization、Location 等非白名单头；
// Set-Cookie 仅在显式 opt-in（req.IncludeResponseCookies=true）时经独立字段 SetCookies 返回，
// Location 仅在禁跟随重定向（req.FollowRedirects=false）且返回 3xx 时经独立字段 Location 清洗返回。
var netFetchResponseHeaderWhitelist = []string{
	"Content-Type",
	"ETag",
	"Last-Modified",
	"Retry-After",
	"X-Request-Id",
	"X-Trace-Id",
	"CF-Ray",
}

func (a *pluginNetFetchAdapter) NetFetch(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost && method != http.MethodPut {
		return nil, fmt.Errorf("仅支持 GET/POST/PUT 方法，拒绝 %s", method)
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 18 * time.Second
	}
	if timeout > 30*time.Second {
		timeout = 30 * time.Second
	}

	followRedirects := req.ShouldFollowRedirects()

	var cli *http.Client
	var closeIdle func()
	deferDNSToProxy := false
	if req.UseProxy && a.proxyURLProvider != nil {
		if rawProxy := strings.TrimSpace(a.proxyURLProvider(ctx)); rawProxy != "" {
			pu, err := domain.ParseStrictProxyURL(rawProxy)
			if err != nil || pu == nil {
				if err == nil {
					err = domain.ErrInvalidProxyURL
				}
				return nil, err
			}
			deferDNSToProxy = true
			tr := &http.Transport{
				Proxy:                 http.ProxyURL(pu),
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          10,
				IdleConnTimeout:       30 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: timeout,
			}
			cli = &http.Client{
				Transport: tr,
				Timeout:   timeout,
			}
			closeIdle = tr.CloseIdleConnections
		}
	}

	validateURL := notify.ValidateExternalURL
	if deferDNSToProxy {
		validateURL = notify.ValidateExternalURLDeferDNS
	}
	if err := validateURL(ctx, req.URL, a.allowPrivateForTest); err != nil {
		return nil, err
	}
	checkRedirect := func(r *http.Request, via []*http.Request) error {
		if !followRedirects {
			return http.ErrUseLastResponse
		}
		if len(via) >= 5 {
			return errors.New("重定向次数过多")
		}
		return validateURL(r.Context(), r.URL.String(), a.allowPrivateForTest)
	}

	if cli == nil {
		cli = notify.NewSSRFSafeHTTPClient(timeout, a.allowPrivateForTest)
		if tr, ok := cli.Transport.(*http.Transport); ok && tr != nil {
			closeIdle = tr.CloseIdleConnections
		}
	}
	cli.CheckRedirect = checkRedirect
	if closeIdle != nil {
		defer closeIdle()
	}

	var bodyReader io.Reader
	if req.Body != "" {
		bodyReader = strings.NewReader(req.Body)
	}
	hreq, err := http.NewRequestWithContext(ctx, method, strings.TrimSpace(req.URL), bodyReader)
	if err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		kl := strings.ToLower(strings.TrimSpace(k))
		if kl == "" || kl == "host" || kl == "content-length" {
			continue
		}
		hreq.Header.Set(k, v)
	}
	if hreq.Header.Get("User-Agent") == "" {
		hreq.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	}

	resp, err := cli.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.ContentLength > maxNetFetchResponseBytes {
		return nil, netFetchResponseTooLargeError{limitBytes: maxNetFetchResponseBytes}
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxNetFetchResponseBytes+1))
	if rerr != nil {
		return nil, rerr
	}
	if int64(len(raw)) > maxNetFetchResponseBytes {
		return nil, netFetchResponseTooLargeError{limitBytes: maxNetFetchResponseBytes}
	}
	outHeaders := make(map[string]string)
	for _, k := range netFetchResponseHeaderWhitelist {
		if v := resp.Header.Get(k); v != "" {
			outHeaders[k] = v
		}
	}
	var setCookies []string
	if req.IncludeResponseCookies {
		setCookies = pluginhost.SanitizeNetFetchSetCookies(resp.Header.Values("Set-Cookie"))
	}
	var location string
	if !followRedirects && resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		location = pluginhost.SanitizeNetFetchLocation(resp.Header.Get("Location"))
	}
	return &pluginsdk.NetFetchResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     outHeaders,
		SetCookies:  setCookies,
		Location:    location,
		Body:        string(raw),
	}, nil
}

// parseBoolQuery 辅助解析布尔型 query / form 参数。
func parseBoolFlag(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return false
	}
	if b, err := strconv.ParseBool(s); err == nil {
		return b
	}
	return s == "yes" || s == "on"
}
