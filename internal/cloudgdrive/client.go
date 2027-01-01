package cloudgdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	stdpath "path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type dirCacheEntry struct {
	items     []FileItem
	dirPath   string
	credGen   uint64
	rootID    string
	driveID   string
	expiresAt time.Time
}

type indexMeta struct {
	credGen   uint64
	rootID    string
	driveID   string
	expiresAt time.Time
}

// Client 是纯 Go 实现的 Google Drive API v3 高性能客户端。
type Client struct {
	apiBaseURL          string
	uploadBaseURL       string
	tokenURL            string
	allowAnyHost        bool
	sessionDir          string
	uploadChunkSize     int64
	retryBaseDelay      time.Duration
	saCooldownDur       time.Duration
	globalProxyProvider func(context.Context) string
	onTokenRefreshed    func(Credential)
	injectedHTTP        *http.Client
	clock               func() time.Time

	credMu             sync.RWMutex
	cred               Credential
	lastChangesTokSeen string
	credGen            atomic.Uint64
	cacheGen           atomic.Uint64
	persistMu          sync.Mutex // 串行化后台 Token 刷新回调落库与前台切号/登出写库，彻底杜绝 GD-01 复活已登出凭据

	saMu     sync.Mutex
	saGen    uint64
	saStates []saTokenState
	saCursor int

	trMu        sync.Mutex
	trGen       atomic.Uint64
	cachedTr    *http.Transport
	cachedTrKey string

	limiter    *cloudkit.AdaptiveLimiter
	quotaCache *cloudkit.QuotaCache[*QuotaInfo]
	linkCache  *cloudkit.LinkCache
	folderLock *keylock.KeyedMutex

	tokenSF singleflight.Group
	dirSF   singleflight.Group
	linkSF  singleflight.Group

	cacheMu          sync.RWMutex
	dirCache         map[string]dirCacheEntry
	pathIndex        map[string]FileItem
	pathMeta         map[string]indexMeta
	idIndex          map[string]FileItem
	idMeta           map[string]indexMeta
	canonicalRootID  string // 个人盘 "root" 别名对应的真实 Drive 根文件夹 ID（防 GD-34 键分裂）
	canonicalRootGen uint64

	sessMu sync.Mutex
}

// NewClient 创建 Google Drive 客户端。
func NewClient(cfg Config) *Client {
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	uploadBase := strings.TrimRight(strings.TrimSpace(cfg.UploadBaseURL), "/")
	if uploadBase == "" {
		if cfg.APIBaseURL != "" {
			uploadBase = apiBase
		} else {
			uploadBase = DefaultUploadBaseURL
		}
	}
	tokenURL := strings.TrimSpace(cfg.TokenURL)
	if tokenURL == "" {
		tokenURL = DefaultTokenURL
	}
	chunkSize := cfg.UploadChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultUploadChunkSz
	}
	// 严格对齐 Google 256 KiB 块边界
	const align = 256 * 1024
	if chunkSize < align {
		chunkSize = align
	} else if rem := chunkSize % align; rem != 0 {
		chunkSize = (chunkSize/align + 1) * align
	}

	apiQPS := cfg.APIQPS
	if apiQPS == 0 {
		apiQPS = defaultAPIQPS
	} else if apiQPS < 0 {
		apiQPS = 0 // 单测禁用限流
	}
	uploadQPS := cfg.UploadQPS
	if uploadQPS == 0 {
		uploadQPS = defaultUploadQPS
	} else if uploadQPS < 0 {
		uploadQPS = 0
	}

	lim := cloudkit.NewAdaptiveLimiter(apiQPS, defaultAPIBurst)
	lim.SetBucketRate("api", apiQPS, defaultAPIBurst)
	lim.SetBucketRate("downurl", apiQPS, defaultAPIBurst)
	lim.SetBucketRate("upload", uploadQPS, defaultUploadBurst)

	lc := cloudkit.NewLinkCache(defaultLinkCacheMax, 60*time.Second)
	if cfg.Clock != nil {
		lc.SetNowFunc(cfg.Clock)
	}
	retryBase := cfg.RetryBaseDelay
	if retryBase <= 0 {
		retryBase = time.Second
	}

	return &Client{
		apiBaseURL:          apiBase,
		uploadBaseURL:       uploadBase,
		tokenURL:            tokenURL,
		allowAnyHost:        cfg.AllowAnyHost,
		sessionDir:          strings.TrimSpace(cfg.SessionDir),
		uploadChunkSize:     chunkSize,
		retryBaseDelay:      retryBase,
		saCooldownDur:       defaultSACooldownDur,
		globalProxyProvider: cfg.GlobalProxyProvider,
		onTokenRefreshed:    cfg.OnTokenRefreshed,
		injectedHTTP:        cfg.HTTPClient,
		clock:               cfg.Clock,
		limiter:             lim,
		quotaCache:          cloudkit.NewQuotaCache[*QuotaInfo](defaultQuotaCacheTTL),
		linkCache:           lc,
		folderLock:          keylock.NewKeyedMutex(),
		dirCache:            make(map[string]dirCacheEntry),
		pathIndex:           make(map[string]FileItem),
		pathMeta:            make(map[string]indexMeta),
		idIndex:             make(map[string]FileItem),
		idMeta:              make(map[string]indexMeta),
	}
}

func (c *Client) now() time.Time {
	if c != nil && c.clock != nil {
		return c.clock()
	}
	return time.Now()
}

func (c *Client) rateLimitBackoff(attempt int) time.Duration {
	base := time.Second
	if c != nil && c.retryBaseDelay > 0 {
		base = c.retryBaseDelay
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 4 {
		attempt = 4
	}
	wait := base * time.Duration(1<<attempt)
	maxWait := base * 16
	if wait > maxWait {
		wait = maxWait
	}
	return wait
}

func (c *Client) rateLimitThrottleCooldown() time.Duration {
	base := time.Second
	if c != nil && c.retryBaseDelay > 0 {
		base = c.retryBaseDelay
	}
	return base * 2
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetRateLimits 热更新 API 与下载直链 QPS 限速（对齐三云统一限速入口）。
func (c *Client) SetRateLimits(apiQPS, downURLQPS float64) {
	if c == nil || c.limiter == nil {
		return
	}
	if apiQPS <= 0 {
		apiQPS = defaultAPIQPS
	}
	if downURLQPS <= 0 {
		downURLQPS = defaultAPIQPS
	}
	c.limiter.SetBucketRate("api", apiQPS, defaultAPIBurst)
	c.limiter.SetBucketRate("downurl", downURLQPS, defaultAPIBurst)
}

// RateLimits 返回当前生效的 API 与下载直链 QPS。
func (c *Client) RateLimits() (apiQPS, downURLQPS float64) {
	if c == nil || c.limiter == nil {
		return 0, 0
	}
	return c.limiter.BucketQPS("api"), c.limiter.BucketQPS("downurl")
}

// SyncCredential 原子更新 Google Drive 凭据与路由配置；身份/作用域/代理变更时递增代际并全量失效旧缓存。
func (c *Client) SyncCredential(cred Credential) {
	if c == nil {
		return
	}
	next := cred.Clone()
	c.credMu.Lock()
	prevHasAuth := c.cred.HasAuth()
	prevFP := c.cred.IdentityFingerprint()
	prevChangesTok := strings.TrimSpace(c.cred.ChangesPageToken)
	if prevChangesTok != "" {
		c.lastChangesTokSeen = prevChangesTok
	}
	prevProxyMode := c.cred.NormalizedProxyMode()
	prevProxyURL := strings.TrimSpace(c.cred.ProxyURL)
	prevDelivery := c.cred.NormalizedDeliveryMode()
	prevWorker := strings.TrimSpace(c.cred.WorkerURLTemplate)
	prevWorkerSec := strings.TrimSpace(c.cred.WorkerSignSecret)
	prevShortcut := c.cred.ShouldResolveShortcuts()
	nextFP := next.IdentityFingerprint()
	// GD-38：已授权身份切换至不同账号/DriveID/RootID 时，强制清空残留的旧 ChangesPageToken，防止跨盘 400 invalidPageToken 粘滞
	if prevHasAuth && prevFP != nextFP {
		nt := strings.TrimSpace(next.ChangesPageToken)
		if nt != "" && (nt == prevChangesTok || nt == c.lastChangesTokSeen) {
			next.ChangesPageToken = ""
		}
	}
	if nt := strings.TrimSpace(next.ChangesPageToken); nt != "" {
		c.lastChangesTokSeen = nt
	}
	c.cred = next
	identityChanged := prevFP != nextFP ||
		prevDelivery != next.NormalizedDeliveryMode() ||
		prevWorker != strings.TrimSpace(next.WorkerURLTemplate) ||
		prevWorkerSec != strings.TrimSpace(next.WorkerSignSecret) ||
		prevShortcut != next.ShouldResolveShortcuts()
	proxyChanged := prevProxyMode != next.NormalizedProxyMode() || prevProxyURL != strings.TrimSpace(next.ProxyURL)
	c.credMu.Unlock()

	if proxyChanged {
		c.InvalidateProxyTransport()
	}
	if identityChanged {
		newGen := c.credGen.Add(1)
		c.cacheGen.Add(1)
		c.saMu.Lock()
		c.saGen = newGen
		c.saStates = nil
		c.saCursor = 0
		c.saMu.Unlock()
		c.cacheMu.Lock()
		c.canonicalRootID = ""
		c.canonicalRootGen = newGen
		c.cacheMu.Unlock()
		c.ClearCaches()
	}
}

// WithPersistLock 在与后台 Token 刷新落库回调互斥的锁内执行持久化/删除逻辑，
// 调用方应先调用 SyncCredential 递增 credGen 再进入本锁，杜绝在途刷新回调越序覆盖或复活已登出凭据（GD-01）。
func (c *Client) WithPersistLock(fn func()) {
	if fn == nil {
		return
	}
	if c == nil {
		fn()
		return
	}
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	fn()
}

// SnapshotCredential 返回当前凭据的线程安全深拷贝。
func (c *Client) SnapshotCredential() Credential {
	if c == nil {
		return Credential{}
	}
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.cred.Clone()
}

// HasAuth 返回当前是否已配置有效凭据。
func (c *Client) HasAuth() bool {
	if c == nil {
		return false
	}
	return c.SnapshotCredential().HasAuth()
}

// ClearCaches 清空目录、路径、ID、直链与配额内存缓存。
func (c *Client) ClearCaches() {
	if c == nil {
		return
	}
	c.cacheGen.Add(1)
	c.cacheMu.Lock()
	c.dirCache = make(map[string]dirCacheEntry)
	c.pathIndex = make(map[string]FileItem)
	c.pathMeta = make(map[string]indexMeta)
	c.idIndex = make(map[string]FileItem)
	c.idMeta = make(map[string]indexMeta)
	c.cacheMu.Unlock()
	c.linkCache.Clear()
	c.quotaCache.Invalidate()
}

// EscapeDriveQueryLiteral 严格转义 Google Drive q 参数中的反斜杠与单引号，防语法错误与查询注入。
func EscapeDriveQueryLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

func normalizeCloudPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	if s == "" || s == "/" {
		return "/"
	}
	cleaned := stdpath.Clean("/" + strings.TrimLeft(s, "/"))
	if cleaned == "." {
		return "/"
	}
	return cleaned
}

func joinCloudPath(parent, name string) string {
	np := normalizeCloudPath(parent)
	cleanName := strings.Trim(strings.TrimSpace(strings.ReplaceAll(name, `\`, "/")), "/")
	if cleanName == "" {
		return np
	}
	if np == "/" {
		return "/" + cleanName
	}
	return np + "/" + cleanName
}

// doAPIJSON 执行带自动 Token 刷新、多 SA 配额轮换与 AIMD 限流的 Google Drive JSON 请求。
func (c *Client) doAPIJSON(ctx context.Context, bucket, method, endpoint string, query url.Values, reqBody any, out any) error {
	fullURL := c.apiBaseURL + endpoint
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	if err := ValidateTrustedGoogleURL(fullURL, c.allowAnyHost); err != nil {
		return err
	}

	var payloadBytes []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		payloadBytes = b
	}

	credSnap := c.SnapshotCredential()
	maxAttempts := 4
	if credSnap.NormalizedAuthMode() == AuthModeServiceAccount && len(credSnap.ServiceAccounts) > 1 {
		maxAttempts = min(len(credSnap.ServiceAccounts)+2, 8)
	}

	forceRefresh := false
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := c.limiter.Wait(ctx, bucket); err != nil {
			return err
		}
		token, cred, credGen, saIdx, err := c.acquireAccessToken(ctx, forceRefresh)
		forceRefresh = false
		if err != nil {
			return err
		}
		hc, err := c.httpClientFor(ctx, cred, 30*time.Second, true)
		if err != nil {
			return err
		}
		var bodyReader io.Reader
		if payloadBytes != nil {
			bodyReader = bytes.NewReader(payloadBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if payloadBytes != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}

		resp, err := hc.Do(req)
		if err != nil {
			lastErr = err
			if attempt < maxAttempts-1 && ctx.Err() == nil {
				if serr := sleepWithContext(ctx, time.Duration(attempt+1)*300*time.Millisecond); serr != nil {
					return serr
				}
				continue
			}
			return err
		}
		rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			c.limiter.RecordSuccess(bucket)
			if out != nil && len(bytes.TrimSpace(rawBody)) > 0 {
				if uerr := json.Unmarshal(rawBody, out); uerr != nil {
					return fmt.Errorf("解析 Google Drive 响应 JSON 失败: %w", uerr)
				}
			}
			return nil
		}

		apiErr := parseGoogleAPIError(resp.StatusCode, rawBody)
		lastErr = apiErr

		if apiErr.IsAuthError() && attempt == 0 {
			forceRefresh = true
			continue
		}
		if apiErr.IsQuotaOrRateLimit() {
			c.limiter.RecordThrottle(bucket, c.rateLimitThrottleCooldown())
			if cred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0 {
				if rotated := c.markSACooldownAndRotate(credGen, saIdx, apiErr.Reason); rotated {
					continue
				}
				return apiErr
			}
			// OAuth2 模式下对 Google Drive 瞬时速率限流（HTTP 429 或 HTTP 403 userRateLimitExceeded / rateLimitExceeded）
			// 执行可取消截断指数退避重试，避免瞬时速率抖动直接打断业务流程。
			if apiErr.IsTransientRateLimit() && attempt < maxAttempts-1 {
				if serr := sleepWithContext(ctx, c.rateLimitBackoff(attempt)); serr != nil {
					return serr
				}
				continue
			}
			return apiErr
		}
		if apiErr.IsRetryableServerError() && attempt < maxAttempts-1 {
			if serr := sleepWithContext(ctx, time.Duration(attempt+1)*500*time.Millisecond); serr != nil {
				return serr
			}
			continue
		}
		if apiErr.IsNotFound() {
			return ErrNotFound
		}
		return apiErr
	}
	return lastErr
}

type driveFileDTO struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	MimeType        string   `json:"mimeType"`
	Parents         []string `json:"parents"`
	Size            string   `json:"size"`
	MD5Checksum     string   `json:"md5Checksum"`
	SHA1Checksum    string   `json:"sha1Checksum"`
	SHA256Checksum  string   `json:"sha256Checksum"`
	ModifiedTime    string   `json:"modifiedTime"`
	CreatedTime     string   `json:"createdTime"`
	Trashed         bool     `json:"trashed"`
	DriveID         string   `json:"driveId"`
	ShortcutDetails *struct {
		TargetID       string `json:"targetId"`
		TargetMimeType string `json:"targetMimeType"`
	} `json:"shortcutDetails"`
}

const driveFileFields = "id,name,mimeType,parents,size,md5Checksum,sha1Checksum,sha256Checksum,modifiedTime,createdTime,trashed,driveId,shortcutDetails(targetId,targetMimeType)"

func dtoToFileItem(d driveFileDTO, parentPath string, resolveShortcut bool) (FileItem, bool) {
	if d.Trashed || strings.TrimSpace(d.ID) == "" || strings.TrimSpace(d.Name) == "" {
		return FileItem{}, false
	}
	fid := strings.TrimSpace(d.ID)
	mimeType := strings.TrimSpace(d.MimeType)
	isShortcut := false
	shortcutID := ""
	targetFileID := ""
	if mimeType == ShortcutMimeType && d.ShortcutDetails != nil && strings.TrimSpace(d.ShortcutDetails.TargetID) != "" {
		if !resolveShortcut {
			return FileItem{}, false
		}
		// GD-21/22/23: FileID 严格保持快捷方式本体节点 ID，目标 ID 单独存放在 TargetFileID，
		// 确保删除/重命名/移动/覆写/STRM 收敛仅作用于快捷方式本身，仅在读取流或目录钻取时解引用目标。
		isShortcut = true
		shortcutID = fid
		targetFileID = strings.TrimSpace(d.ShortcutDetails.TargetID)
		mimeType = strings.TrimSpace(d.ShortcutDetails.TargetMimeType)
	}
	// 跳过 Google Docs/Sheets/Slides 等在线文档（非可下载媒体文件）
	if strings.HasPrefix(mimeType, "application/vnd.google-apps.") && mimeType != FolderMimeType {
		return FileItem{}, false
	}
	sz, _ := strconv.ParseInt(strings.TrimSpace(d.Size), 10, 64)
	modAt, _ := time.Parse(time.RFC3339, strings.TrimSpace(d.ModifiedTime))
	creAt, _ := time.Parse(time.RFC3339, strings.TrimSpace(d.CreatedTime))
	pid := ""
	if len(d.Parents) > 0 {
		pid = strings.TrimSpace(d.Parents[0])
	}
	fullPath := ""
	if parentPath != "" {
		fullPath = joinCloudPath(parentPath, d.Name)
	}
	return FileItem{
		FileID:       fid,
		ParentID:     pid,
		Name:         d.Name,
		Path:         fullPath,
		MimeType:     mimeType,
		IsDir:        mimeType == FolderMimeType,
		Size:         sz,
		MD5:          strings.TrimSpace(d.MD5Checksum),
		SHA1:         strings.TrimSpace(d.SHA1Checksum),
		SHA256:       strings.TrimSpace(d.SHA256Checksum),
		ModifiedAt:   modAt,
		CreatedAt:    creAt,
		Trashed:      d.Trashed,
		IsShortcut:   isShortcut,
		ShortcutID:   shortcutID,
		TargetFileID: targetFileID,
		DriveID:      strings.TrimSpace(d.DriveID),
	}, true
}

// deduplicateByFileID 仅按 FileID 去重（防止多页翻页重叠），完整保留 Google Drive 同目录同名不同 ID 的真实文件（GD-41）。
func deduplicateByFileID(items []FileItem) []FileItem {
	if len(items) <= 1 {
		return items
	}
	out := make([]FileItem, 0, len(items))
	seenID := make(map[string]struct{}, len(items))
	for _, it := range items {
		fid := strings.TrimSpace(it.FileID)
		if fid != "" {
			if _, dup := seenID[fid]; dup {
				continue
			}
			seenID[fid] = struct{}{}
		}
		out = append(out, it)
	}
	return out
}

// deduplicateSiblingItems 按 Google Drive 同目录重名确定性消歧规则去重（用于路径投影与 STRM 树导出）：
// 目录优先于同名普通文件，同类型按 modifiedTime DESC -> size DESC -> fileID ASC 选取主条目。
func deduplicateSiblingItems(items []FileItem) []FileItem {
	if len(items) <= 1 {
		return items
	}
	sorted := make([]FileItem, len(items))
	copy(sorted, items)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		if !a.ModifiedAt.Equal(b.ModifiedAt) {
			return a.ModifiedAt.After(b.ModifiedAt)
		}
		if a.Size != b.Size {
			return a.Size > b.Size
		}
		return a.FileID < b.FileID
	})
	out := make([]FileItem, 0, len(sorted))
	seenName := make(map[string]struct{}, len(sorted))
	for _, it := range sorted {
		key := it.Name
		if _, dup := seenName[key]; dup {
			continue
		}
		seenName[key] = struct{}{}
		out = append(out, it)
	}
	return out
}

// ListSharedDrives 拉取当前账号/SA 可访问的全部 Shared Drives（共享云端硬盘）。
func (c *Client) ListSharedDrives(ctx context.Context) ([]SharedDrive, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	var out []SharedDrive
	pageToken := ""
	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("pageSize", "100")
		q.Set("fields", "nextPageToken,drives(id,name)")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		var resp struct {
			NextPageToken string        `json:"nextPageToken"`
			Drives        []SharedDrive `json:"drives"`
		}
		if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/drives", q, nil, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Drives...)
		if strings.TrimSpace(resp.NextPageToken) == "" {
			break
		}
		pageToken = strings.TrimSpace(resp.NextPageToken)
	}
	return out, nil
}

// Quota 实时查询 Google Drive 账号信息与空间配额。
func (c *Client) Quota(ctx context.Context) (*QuotaInfo, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	q := url.Values{}
	q.Set("fields", "user(displayName,emailAddress),storageQuota(limit,usage,usageInDrive,usageInDriveTrash)")
	var resp struct {
		User struct {
			DisplayName  string `json:"displayName"`
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
		StorageQuota struct {
			Limit             string `json:"limit"`
			Usage             string `json:"usage"`
			UsageInDrive      string `json:"usageInDrive"`
			UsageInDriveTrash string `json:"usageInDriveTrash"`
		} `json:"storageQuota"`
	}
	if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/about", q, nil, &resp); err != nil {
		return nil, err
	}
	limit, _ := strconv.ParseInt(strings.TrimSpace(resp.StorageQuota.Limit), 10, 64)
	usage, _ := strconv.ParseInt(strings.TrimSpace(resp.StorageQuota.Usage), 10, 64)
	inDrive, _ := strconv.ParseInt(strings.TrimSpace(resp.StorageQuota.UsageInDrive), 10, 64)
	inTrash, _ := strconv.ParseInt(strings.TrimSpace(resp.StorageQuota.UsageInDriveTrash), 10, 64)

	cred := c.SnapshotCredential()
	unlimited := limit <= 0 || strings.TrimSpace(cred.DriveID) != ""
	var free int64
	if !unlimited && limit > usage {
		free = limit - usage
	}
	info := &QuotaInfo{
		UserEmail:       strings.TrimSpace(resp.User.EmailAddress),
		UserDisplayName: strings.TrimSpace(resp.User.DisplayName),
		TotalBytes:      limit,
		UsedBytes:       usage,
		UsedInDrive:     inDrive,
		UsedInTrash:     inTrash,
		FreeBytes:       free,
		Unlimited:       unlimited,
	}
	if unlimited && strings.TrimSpace(cred.DriveID) != "" {
		info.TotalBytes = 0
		info.FreeBytes = 0
	}
	return info, nil
}

// QuotaCached 带 60s TTL、credGen + invGen 双代际隔离与单飞折叠的配额查询。
func (c *Client) QuotaCached(ctx context.Context) (*QuotaInfo, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	startGen := c.credGen.Load()
	return c.quotaCache.GetOrFetch(ctx, startGen, func(sfCtx context.Context) (*QuotaInfo, error) {
		return c.Quota(sfCtx)
	})
}

func (c *Client) recordCanonicalRootID(expectedGen uint64, realRootID string) {
	rid := strings.TrimSpace(realRootID)
	if rid == "" || rid == "root" || rid == "/" || rid == "0" {
		return
	}
	if c.credGen.Load() != expectedGen {
		return
	}
	c.cacheMu.Lock()
	if c.credGen.Load() == expectedGen {
		c.canonicalRootID = rid
		c.canonicalRootGen = expectedGen
	}
	c.cacheMu.Unlock()
}

func (c *Client) getCanonicalRootIDLocked(expectedGen uint64) string {
	if c.canonicalRootGen == expectedGen {
		return c.canonicalRootID
	}
	return ""
}

// isProtectedRootID 统一拦截一切根目录别名与配置根/共享盘根本体，防 GD-37 绕过根目录保护。
func (c *Client) isProtectedRootID(cred Credential, rawID string) bool {
	fid := strings.TrimSpace(rawID)
	if fid == "" || fid == "/" || fid == "0" || strings.EqualFold(fid, "root") {
		return true
	}
	if fid == cred.EffectiveRootID() {
		return true
	}
	if rid := strings.TrimSpace(cred.RootID); rid != "" && fid == rid {
		return true
	}
	if did := strings.TrimSpace(cred.DriveID); did != "" && fid == did {
		return true
	}
	curGen := c.credGen.Load()
	c.cacheMu.RLock()
	canon := c.getCanonicalRootIDLocked(curGen)
	c.cacheMu.RUnlock()
	return canon != "" && fid == canon
}

// invalidateLinkKeysForIDs 枚举全部交付模式前缀删除 linkCache 条目，彻底解决 GD-32 裸 ID 与带前缀键不匹配问题。
func (c *Client) invalidateLinkKeysForIDs(ids []string) {
	if len(ids) == 0 || c.linkCache == nil {
		return
	}
	keys := make([]string, 0, len(ids)*3)
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		fid := strings.TrimSpace(raw)
		if fid == "" {
			continue
		}
		if _, dup := seen[fid]; dup {
			continue
		}
		seen[fid] = struct{}{}
		keys = append(keys,
			fid,
			string(DeliveryModeProxyStream)+":"+fid,
			string(DeliveryModeWorker302)+":"+fid,
		)
	}
	if len(keys) > 0 {
		c.linkCache.Delete(keys...)
	}
}

func (c *Client) cacheDirListingIfGen(parentID, normPath string, items []FileItem, expectedCredGen, expectedCacheGen uint64, rootID, driveID string) {
	if c.credGen.Load() != expectedCredGen || c.cacheGen.Load() != expectedCacheGen {
		return
	}
	now := c.now()
	exp := now.Add(defaultDirCacheTTL)
	cp := make([]FileItem, len(items))
	copy(cp, items)

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.credGen.Load() != expectedCredGen || c.cacheGen.Load() != expectedCacheGen {
		return
	}
	if len(c.dirCache) >= defaultDirCacheMax {
		for k, v := range c.dirCache {
			if v.credGen != expectedCredGen || !now.Before(v.expiresAt) {
				delete(c.dirCache, k)
			}
		}
		if len(c.dirCache) >= defaultDirCacheMax {
			c.dirCache = make(map[string]dirCacheEntry)
		}
	}
	entry := dirCacheEntry{
		items:     cp,
		dirPath:   normPath,
		credGen:   expectedCredGen,
		rootID:    rootID,
		driveID:   driveID,
		expiresAt: exp,
	}
	c.dirCache[parentID] = entry
	// GD-34：若 parentID 是 "root" 或其 canonicalRootID，双向同步缓存防键分裂
	if rootID == "root" {
		if canon := c.getCanonicalRootIDLocked(expectedCredGen); canon != "" {
			if parentID == "root" {
				c.dirCache[canon] = entry
			} else if parentID == canon {
				c.dirCache["root"] = entry
			}
		}
	}
	meta := indexMeta{
		credGen:   expectedCredGen,
		rootID:    rootID,
		driveID:   driveID,
		expiresAt: exp,
	}
	// GD-41：idIndex 完整保留所有同名不同 ID 文件；pathIndex 按确定性消歧规则写入唯一路径胜出者
	for _, it := range cp {
		c.idIndex[it.FileID] = it
		c.idMeta[it.FileID] = meta
	}
	if normPath != "" {
		winners := deduplicateSiblingItems(cp)
		for _, it := range winners {
			if it.Path != "" {
				c.pathIndex[it.Path] = it
				c.pathMeta[it.Path] = meta
			}
		}
	}
}

// LookupCachedItemByID 在严格校验 credGen、作用域与 45s TTL 未过期的前提下 O(1) 反查缓存条目（防 CK-10）。
func (c *Client) LookupCachedItemByID(fileID string) (FileItem, bool) {
	fid := strings.TrimSpace(fileID)
	if c == nil || fid == "" {
		return FileItem{}, false
	}
	curGen := c.credGen.Load()
	cred := c.SnapshotCredential()
	rootID := cred.EffectiveRootID()
	driveID := strings.TrimSpace(cred.DriveID)
	now := c.now()

	c.cacheMu.RLock()
	it, ok := c.idIndex[fid]
	meta, hasMeta := c.idMeta[fid]
	c.cacheMu.RUnlock()
	if !ok || !hasMeta || meta.credGen != curGen || meta.rootID != rootID || meta.driveID != driveID || !now.Before(meta.expiresAt) {
		return FileItem{}, false
	}
	return it, true
}

func (c *Client) lookupCachedItemByPath(cloudPath string) (FileItem, bool) {
	norm := normalizeCloudPath(cloudPath)
	curGen := c.credGen.Load()
	cred := c.SnapshotCredential()
	rootID := cred.EffectiveRootID()
	driveID := strings.TrimSpace(cred.DriveID)
	now := c.now()

	c.cacheMu.RLock()
	it, ok := c.pathIndex[norm]
	meta, hasMeta := c.pathMeta[norm]
	c.cacheMu.RUnlock()
	if !ok || !hasMeta || meta.credGen != curGen || meta.rootID != rootID || meta.driveID != driveID || !now.Before(meta.expiresAt) {
		return FileItem{}, false
	}
	return it, true
}

func (c *Client) invalidateDirAndSubtree(parentIDs []string, fileIDs []string) {
	c.cacheGen.Add(1)
	curGen := c.credGen.Load()
	cred := c.SnapshotCredential()
	effRoot := cred.EffectiveRootID()

	c.cacheMu.Lock()
	canonRoot := c.getCanonicalRootIDLocked(curGen)
	deleteDirWithRootAlias := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		delete(c.dirCache, id)
		// GD-34：个人盘 "root" 与真实 canonicalRootID 双向同步失效，防键分裂残留
		if effRoot == "root" && (id == "root" || (canonRoot != "" && id == canonRoot)) {
			delete(c.dirCache, "root")
			if canonRoot != "" {
				delete(c.dirCache, canonRoot)
			}
		}
	}

	for _, pid := range parentIDs {
		deleteDirWithRootAlias(pid)
	}

	// GD-33：即使目标目录自身不在 idIndex（如直接按 ID 调 ListDir），亦结合 dirCache.dirPath、dirCache.items 与 idIndex.ParentID
	// 递归 BFS 收集所有后代 ID 与路径前缀，彻底级联清理 dirCache / idIndex / pathIndex / linkCache（防 CK-11 绕过）。
	affectedPaths := make([]string, 0, len(fileIDs)*2)
	extraLinkDelete := make([]string, 0, len(fileIDs)*2)
	visited := make(map[string]struct{}, len(fileIDs)*2)
	queue := make([]string, 0, len(fileIDs)*2)
	enqueue := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, seen := visited[id]; seen {
			return
		}
		visited[id] = struct{}{}
		queue = append(queue, id)
	}
	for _, fid := range fileIDs {
		enqueue(fid)
	}

	for len(queue) > 0 {
		fid := queue[0]
		queue = queue[1:]
		extraLinkDelete = append(extraLinkDelete, fid)

		if ent, ok := c.dirCache[fid]; ok {
			if ent.dirPath != "" && ent.dirPath != "/" {
				affectedPaths = append(affectedPaths, ent.dirPath)
			}
			for _, child := range ent.items {
				if child.Path != "" && child.Path != "/" {
					affectedPaths = append(affectedPaths, child.Path)
				}
				if child.FileID != "" {
					enqueue(child.FileID)
				}
			}
		}
		deleteDirWithRootAlias(fid)

		if it, ok := c.idIndex[fid]; ok {
			if it.ParentID != "" {
				deleteDirWithRootAlias(it.ParentID)
			}
			if it.Path != "" && it.Path != "/" {
				affectedPaths = append(affectedPaths, it.Path)
			}
		}
		delete(c.idIndex, fid)
		delete(c.idMeta, fid)

		// 反查 idIndex 中直接以 fid 为 ParentID 的子项并继续级联
		for cid, cit := range c.idIndex {
			if cit.ParentID == fid {
				if cit.Path != "" && cit.Path != "/" {
					affectedPaths = append(affectedPaths, cit.Path)
				}
				enqueue(cid)
			}
		}
	}

	// 按受影响路径前缀全量清理 pathIndex 及关联 idIndex / dirCache / linkCache
	if len(affectedPaths) > 0 {
		for p, it := range c.pathIndex {
			for _, ap := range affectedPaths {
				if p == ap || strings.HasPrefix(p, ap+"/") {
					delete(c.pathIndex, p)
					delete(c.pathMeta, p)
					if it.FileID != "" {
						delete(c.idIndex, it.FileID)
						delete(c.idMeta, it.FileID)
						deleteDirWithRootAlias(it.FileID)
						extraLinkDelete = append(extraLinkDelete, it.FileID)
					}
					break
				}
			}
		}
		// 同步清理 dirCache 中 dirPath 落在受影响子树内的任意后代目录
		for did, ent := range c.dirCache {
			if ent.dirPath == "" || ent.dirPath == "/" {
				continue
			}
			for _, ap := range affectedPaths {
				if ent.dirPath == ap || strings.HasPrefix(ent.dirPath, ap+"/") {
					delete(c.dirCache, did)
					for _, child := range ent.items {
						if child.FileID != "" {
							delete(c.idIndex, child.FileID)
							delete(c.idMeta, child.FileID)
							extraLinkDelete = append(extraLinkDelete, child.FileID)
						}
					}
					break
				}
			}
		}
	}
	c.cacheMu.Unlock()

	// GD-32：同时清理带交付模式前缀与裸 ID 的直链缓存键
	c.invalidateLinkKeysForIDs(extraLinkDelete)
}

// ListDir 列举指定目录子项（带 45s TTL 缓存、credGen+cacheGen 双代际守卫与并发单飞折叠）。
func (c *Client) ListDir(ctx context.Context, parentID, parentPath string) ([]FileItem, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	// CK-03: 入口原子锁定起始 cred 与双代际，杜绝 I/O 阻塞期间切号串写缓存
	cred := c.SnapshotCredential()
	startCredGen := c.credGen.Load()
	startCacheGen := c.cacheGen.Load()
	rootID := cred.EffectiveRootID()
	driveID := strings.TrimSpace(cred.DriveID)

	normPath := ""
	if strings.TrimSpace(parentPath) != "" {
		normPath = normalizeCloudPath(parentPath)
	}
	pid := strings.TrimSpace(parentID)
	if pid == "" {
		if normPath == "" || normPath == "/" {
			pid = rootID
			normPath = "/"
		} else {
			it, err := c.GetItemStrict(ctx, normPath)
			if err != nil {
				return nil, err
			}
			if !it.IsDir {
				return nil, fmt.Errorf("路径 %s 不是目录", normPath)
			}
			pid = it.FileID
		}
	} else if pid == "/" || pid == "0" || strings.EqualFold(pid, "root") {
		// GD-36：将 "root" 别名严格归一到 EffectiveRootID()，严禁绕过 RootID/DriveID 越界列举
		pid = rootID
		if normPath == "" {
			normPath = "/"
		}
	}
	// GD-36：非根目录禁止传入 "/" 伪造根级 Path 投毒 pathIndex
	isRootListing := pid == rootID
	if !isRootListing && rootID == "root" {
		c.cacheMu.RLock()
		canon := c.getCanonicalRootIDLocked(startCredGen)
		c.cacheMu.RUnlock()
		if canon != "" && pid == canon {
			isRootListing = true
		}
	}
	if !isRootListing && normPath == "/" {
		normPath = ""
	}
	if isRootListing && normPath == "" {
		normPath = "/"
	}

	now := c.now()
	c.cacheMu.RLock()
	if ent, ok := c.dirCache[pid]; ok && ent.credGen == startCredGen && ent.rootID == rootID && ent.driveID == driveID && now.Before(ent.expiresAt) {
		// GD-36：仅当缓存条目的 dirPath 与本次请求兼容时复用；若缓存条目无路径而本次有明确 normPath，派生完整 Path 副本防串返回空路径
		if normPath == "" || ent.dirPath == normPath || ent.dirPath == "" {
			out := make([]FileItem, len(ent.items))
			copy(out, ent.items)
			needBackfillPath := normPath != "" && ent.dirPath == ""
			c.cacheMu.RUnlock()
			if needBackfillPath {
				for i := range out {
					if out[i].Name != "" {
						out[i].Path = joinCloudPath(normPath, out[i].Name)
					}
				}
				c.cacheDirListingIfGen(pid, normPath, out, startCredGen, startCacheGen, rootID, driveID)
			}
			return out, nil
		}
	}
	c.cacheMu.RUnlock()

	sfKey := fmt.Sprintf("dir:%d:%d:%s:%s", startCredGen, startCacheGen, pid, normPath)
	val, err := cloudkit.DoSingleflightDetached(ctx, &c.dirSF, sfKey, 45*time.Second, func(sfCtx context.Context) (any, error) {
		items, lerr := c.listDirRemote(sfCtx, cred, startCredGen, pid, normPath)
		if lerr != nil {
			return nil, lerr
		}
		c.cacheDirListingIfGen(pid, normPath, items, startCredGen, startCacheGen, rootID, driveID)
		return items, nil
	})
	if err != nil {
		return nil, err
	}
	res := val.([]FileItem)
	cp := make([]FileItem, len(res))
	copy(cp, res)
	return cp, nil
}

func (c *Client) listDirRemote(ctx context.Context, cred Credential, expectedGen uint64, pid, normPath string) ([]FileItem, error) {
	resolveSC := cred.ShouldResolveShortcuts()
	driveID := strings.TrimSpace(cred.DriveID)
	queryPID := pid
	if resolveSC {
		if cached, ok := c.LookupCachedItemByID(pid); ok && cached.IsShortcut && cached.IsDir && cached.TargetFileID != "" {
			queryPID = cached.TargetFileID
		}
	}
	rawItems := make([]FileItem, 0, 64)
	pageToken := ""
	const maxListPages = 200
	truncated := false

	for page := 0; page < maxListPages; page++ {
		q := url.Values{}
		q.Set("q", fmt.Sprintf("'%s' in parents and trashed = false", EscapeDriveQueryLiteral(queryPID)))
		q.Set("pageSize", "1000")
		q.Set("supportsAllDrives", "true")
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("fields", "nextPageToken,files("+driveFileFields+")")
		if driveID != "" {
			q.Set("corpora", "drive")
			q.Set("driveId", driveID)
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		var resp struct {
			NextPageToken string         `json:"nextPageToken"`
			Files         []driveFileDTO `json:"files"`
		}
		if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/files", q, nil, &resp); err != nil {
			return nil, err
		}
		for _, d := range resp.Files {
			// GD-34：列举个人盘 "root" 时直接从子项 parents[0] 零开销学习真实 canonicalRootID
			if queryPID == "root" && len(d.Parents) > 0 {
				c.recordCanonicalRootID(expectedGen, d.Parents[0])
			}
			it, ok := dtoToFileItem(d, normPath, resolveSC)
			if !ok {
				continue
			}
			// 快捷方式指向的文件本身 size/md5 不在 shortcut 元数据中，按 TargetFileID 补齐目标文件 size/md5
			if it.IsShortcut && !it.IsDir && it.TargetFileID != "" && it.Size == 0 {
				if det, derr := c.getRawFileByID(ctx, it.TargetFileID); derr == nil && det != nil && !det.Trashed {
					if sz, _ := strconv.ParseInt(strings.TrimSpace(det.Size), 10, 64); sz > 0 {
						it.Size = sz
					}
					if it.MD5 == "" {
						it.MD5 = strings.TrimSpace(det.MD5Checksum)
					}
				} else if errors.Is(derr, ErrNotFound) {
					it.TargetTrashed = true
				}
			}
			rawItems = append(rawItems, it)
		}
		nextTok := strings.TrimSpace(resp.NextPageToken)
		if nextTok == "" {
			break
		}
		pageToken = nextTok
		if page == maxListPages-1 {
			truncated = true
		}
	}
	// GD-42：达到分页上限且仍有 nextPageToken 时明确报错，严禁静默截断并把残缺目录写入 dirCache
	if truncated {
		return nil, fmt.Errorf("Google Drive 目录 %s 超过最大分页上限(%d 页)，拒绝返回不完整列表", pid, maxListPages)
	}
	// GD-41：按 FileID 去重，完整保留同目录同名不同 ID 的真实文件
	return deduplicateByFileID(rawItems), nil
}

func (c *Client) getRawFileByID(ctx context.Context, fileID string) (*driveFileDTO, error) {
	fid := strings.TrimSpace(fileID)
	if fid == "" {
		return nil, ErrNotFound
	}
	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	q.Set("fields", driveFileFields)
	var dto driveFileDTO
	if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/files/"+url.PathEscape(fid), q, nil, &dto); err != nil {
		return nil, err
	}
	if strings.TrimSpace(dto.ID) == "" || dto.Trashed {
		return nil, ErrNotFound
	}
	return &dto, nil
}

// GetFileDetail 按 fileID O(1) 查询远端完整元数据并回溯至配置 RootID 计算安全相对路径（防 CK-09/GD-39 越界污染）。
func (c *Client) GetFileDetail(ctx context.Context, fileID string) (*FileItem, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	dto, err := c.getRawFileByID(ctx, fileID)
	if err != nil {
		return nil, err
	}
	it, ok := dtoToFileItem(*dto, "", cred.ShouldResolveShortcuts())
	if !ok {
		return nil, ErrNotFound
	}
	if it.IsShortcut && it.TargetFileID != "" {
		target, terr := c.getRawFileByID(ctx, it.TargetFileID)
		if terr != nil {
			if errors.Is(terr, ErrNotFound) {
				it.TargetTrashed = true
			} else {
				return nil, terr
			}
		} else if target == nil || target.Trashed {
			it.TargetTrashed = true
		} else if !it.IsDir {
			if sz, _ := strconv.ParseInt(strings.TrimSpace(target.Size), 10, 64); sz > 0 {
				it.Size = sz
			}
			if it.MD5 == "" {
				it.MD5 = strings.TrimSpace(target.MD5Checksum)
			}
		}
	}
	// 沿 parents 向上追溯相对 RootID 路径（有环保护与最大深度 32 护栏；向上查询异常严格透传错误）
	rootID := cred.EffectiveRootID()
	relPath, inScope, perr := c.resolveRelativePathToRoot(ctx, it.ParentID, it.Name, rootID)
	if perr != nil {
		return nil, perr
	}
	if inScope {
		it.Path = relPath
	} else {
		it.OutOfRoot = true
	}
	return &it, nil
}

func (c *Client) resolveRelativePathToRoot(ctx context.Context, parentID, leafName, rootID string) (string, bool, error) {
	pid := strings.TrimSpace(parentID)
	if pid == "" {
		return "", false, nil
	}
	// 若 rootID == "root"，获取真实个人盘根目录 ID 以便精确比对并写入双向别名缓存（GD-34）
	resolvedRootID := rootID
	if resolvedRootID == "root" {
		curGen := c.credGen.Load()
		c.cacheMu.RLock()
		cachedCanon := c.getCanonicalRootIDLocked(curGen)
		c.cacheMu.RUnlock()
		if cachedCanon != "" {
			resolvedRootID = cachedCanon
		} else if rootDTO, err := c.getRawFileByID(ctx, "root"); err == nil && rootDTO != nil {
			resolvedRootID = strings.TrimSpace(rootDTO.ID)
			c.recordCanonicalRootID(curGen, resolvedRootID)
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return "", false, err
		}
	}
	segments := []string{leafName}
	visited := map[string]struct{}{}
	cur := pid
	for depth := 0; depth < 32; depth++ {
		if cur == rootID || (resolvedRootID != "" && cur == resolvedRootID) {
			// 逆序拼装相对路径
			for i, j := 0, len(segments)-1; i < j; i, j = i+1, j-1 {
				segments[i], segments[j] = segments[j], segments[i]
			}
			return "/" + strings.Join(segments, "/"), true, nil
		}
		if cur == "" {
			return "", false, nil
		}
		if _, loop := visited[cur]; loop {
			return "", false, nil
		}
		visited[cur] = struct{}{}
		if cached, ok := c.LookupCachedItemByID(cur); ok && cached.Path != "" {
			for i, j := 0, len(segments)-1; i < j; i, j = i+1, j-1 {
				segments[i], segments[j] = segments[j], segments[i]
			}
			return joinCloudPath(cached.Path, strings.Join(segments, "/")), true, nil
		}
		pDTO, err := c.getRawFileByID(ctx, cur)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return "", false, nil
			}
			return "", false, err
		}
		if pDTO == nil {
			return "", false, nil
		}
		segments = append(segments, pDTO.Name)
		if len(pDTO.Parents) == 0 {
			// 已到 Drive 顶层但仍未命中目标 rootID：不在目标子树内
			return "", false, nil
		}
		cur = strings.TrimSpace(pDTO.Parents[0])
	}
	return "", false, nil
}

// findDirectChildStrict 在指定父目录下强一致查询同名未删除子项（确定性消歧：同类型按 modifiedTime DESC）。
func (c *Client) findDirectChildStrict(ctx context.Context, cred Credential, parentID, parentPath, name string) ([]FileItem, error) {
	driveID := strings.TrimSpace(cred.DriveID)
	q := url.Values{}
	q.Set("q", fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false",
		EscapeDriveQueryLiteral(parentID), EscapeDriveQueryLiteral(name)))
	q.Set("pageSize", "100")
	q.Set("supportsAllDrives", "true")
	q.Set("includeItemsFromAllDrives", "true")
	q.Set("fields", "files("+driveFileFields+")")
	if driveID != "" {
		q.Set("corpora", "drive")
		q.Set("driveId", driveID)
	}
	var resp struct {
		Files []driveFileDTO `json:"files"`
	}
	if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/files", q, nil, &resp); err != nil {
		return nil, err
	}
	resolveSC := cred.ShouldResolveShortcuts()
	out := make([]FileItem, 0, len(resp.Files))
	for _, d := range resp.Files {
		if it, ok := dtoToFileItem(d, parentPath, resolveSC); ok && it.Name == name {
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		if !out[i].ModifiedAt.Equal(out[j].ModifiedAt) {
			return out[i].ModifiedAt.After(out[j].ModifiedAt)
		}
		if out[i].Size != out[j].Size {
			return out[i].Size > out[j].Size
		}
		return out[i].FileID < out[j].FileID
	})
	return out, nil
}

// GetItemStrict 绕过目录与路径缓存强一致按路径定位节点（逐段精准按名称查询，O(depth) 零全表翻页）。
func (c *Client) GetItemStrict(ctx context.Context, cloudPath string) (*FileItem, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	norm := normalizeCloudPath(cloudPath)
	rootID := cred.EffectiveRootID()
	if norm == "/" {
		return &FileItem{
			FileID:   rootID,
			Name:     "/",
			Path:     "/",
			MimeType: FolderMimeType,
			IsDir:    true,
			DriveID:  strings.TrimSpace(cred.DriveID),
		}, nil
	}

	parts := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	curID := rootID
	curPath := "/"
	var last *FileItem
	for idx, seg := range parts {
		matches, err := c.findDirectChildStrict(ctx, cred, curID, curPath, seg)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, ErrNotFound
		}
		isLeaf := idx == len(parts)-1
		var chosen *FileItem
		for i := range matches {
			if !isLeaf && !matches[i].IsDir {
				continue
			}
			cp := matches[i]
			chosen = &cp
			break
		}
		if chosen == nil {
			return nil, ErrNotFound
		}
		curID = chosen.FileID
		curPath = chosen.Path
		last = chosen
	}
	if last == nil {
		return nil, ErrNotFound
	}
	return last, nil
}

// GetItem 保持强一致回源（防 CK-02 击穿上传回查/删除/建目录强一致路径）。
func (c *Client) GetItem(ctx context.Context, cloudPath string) (*FileItem, error) {
	return c.GetItemStrict(ctx, cloudPath)
}

// EnsureFolder 递归确保目录路径存在（按路径加 keylock 互斥防并发建出重名双文件夹，且严禁将同名普通文件包装为目录）。
func (c *Client) EnsureFolder(ctx context.Context, cloudDir string) (*FileItem, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	norm := normalizeCloudPath(cloudDir)
	rootID := cred.EffectiveRootID()
	if norm == "/" {
		return &FileItem{
			FileID:   rootID,
			Name:     "/",
			Path:     "/",
			MimeType: FolderMimeType,
			IsDir:    true,
			DriveID:  strings.TrimSpace(cred.DriveID),
		}, nil
	}

	parts := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	curID := rootID
	curPath := "/"
	var last FileItem

	for _, seg := range parts {
		targetPath := joinCloudPath(curPath, seg)
		unlock, err := c.folderLock.Acquire(ctx, "mkdir:"+cred.IdentityFingerprint()+":"+targetPath)
		if err != nil {
			return nil, err
		}
		item, err := c.ensureSingleFolderLocked(ctx, cred, curID, curPath, seg)
		unlock()
		if err != nil {
			return nil, err
		}
		curID = item.FileID
		curPath = item.Path
		last = *item
	}
	return &last, nil
}

func (c *Client) ensureSingleFolderLocked(ctx context.Context, cred Credential, parentID, parentPath, seg string) (*FileItem, error) {
	matches, err := c.findDirectChildStrict(ctx, cred, parentID, parentPath, seg)
	if err != nil {
		return nil, err
	}
	for i := range matches {
		if matches[i].IsDir {
			cp := matches[i]
			return &cp, nil
		}
		// CK-14: 父目录已存在同名普通文件，严禁复用为目录或创建同名混淆节点
		return nil, fmt.Errorf("%w: %s (fileId=%s)", ErrNameConflictWithFile, joinCloudPath(parentPath, seg), matches[i].FileID)
	}

	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	q.Set("fields", driveFileFields)
	body := map[string]any{
		"name":     seg,
		"mimeType": FolderMimeType,
		"parents":  []string{parentID},
	}
	var created driveFileDTO
	if err := c.doAPIJSON(ctx, "api", http.MethodPost, "/drive/v3/files", q, body, &created); err != nil {
		return nil, err
	}
	c.invalidateDirAndSubtree([]string{parentID}, nil)
	it, ok := dtoToFileItem(created, parentPath, false)
	if !ok {
		return nil, fmt.Errorf("创建 Google Drive 目录 %q 返回无效元数据", seg)
	}
	return &it, nil
}

// Rename 重命名云端文件或目录（禁止重命名根目录及所有根目录别名，GD-37）。
func (c *Client) Rename(ctx context.Context, fileID, newName string) error {
	if !c.HasAuth() {
		return ErrNotConfigured
	}
	fid := strings.TrimSpace(fileID)
	name := strings.TrimSpace(newName)
	if fid == "" || name == "" {
		return errors.New("重命名参数 file_id 或 new_name 不能为空")
	}
	cred := c.SnapshotCredential()
	if c.isProtectedRootID(cred, fid) {
		return errors.New("严禁重命名 Google Drive 根目录")
	}
	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	q.Set("fields", "id,name,parents")
	var resp driveFileDTO
	if err := c.doAPIJSON(ctx, "api", http.MethodPatch, "/drive/v3/files/"+url.PathEscape(fid), q, map[string]any{
		"name": name,
	}, &resp); err != nil {
		return err
	}
	c.invalidateDirAndSubtree(resp.Parents, []string{fid})
	return nil
}

// isDescendantOrSelf 检查 targetDirID 是否等于 srcID 或是 srcID 的子孙目录（防 GY-35 自包含环移动）。
func (c *Client) isDescendantOrSelf(ctx context.Context, srcID, targetDirID string) (bool, error) {
	if srcID == targetDirID {
		return true, nil
	}
	visited := map[string]struct{}{}
	cur := targetDirID
	for depth := 0; depth < 32 && cur != ""; depth++ {
		if cur == srcID {
			return true, nil
		}
		if _, dup := visited[cur]; dup {
			break
		}
		visited[cur] = struct{}{}
		dto, err := c.getRawFileByID(ctx, cur)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		if len(dto.Parents) == 0 {
			break
		}
		cur = strings.TrimSpace(dto.Parents[0])
	}
	return false, nil
}

// Move 批量将文件/目录移动到目标目录（校验目标必须为目录且严禁将目录移入自身或子孙目录）。
func (c *Client) Move(ctx context.Context, fileIDs []string, targetDirID string) error {
	_, err := c.MoveWithResult(ctx, fileIDs, targetDirID)
	return err
}

// MoveWithResult 批量移动并返回已成功项 ID 列表；即使中途部分失败，defer 仍会先对已生效项执行缓存失效（GD-35）。
func (c *Client) MoveWithResult(ctx context.Context, fileIDs []string, targetDirID string) ([]string, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	targetID := strings.TrimSpace(targetDirID)
	// GD-36：将 "root" 别名归一到 EffectiveRootID()，严禁绕过 RootID/DriveID 移出隔离根
	if targetID == "" || targetID == "/" || targetID == "0" || strings.EqualFold(targetID, "root") {
		targetID = cred.EffectiveRootID()
	}
	targetDTO, err := c.getRawFileByID(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("校验目标目录失败: %w", err)
	}
	if targetDTO.MimeType != FolderMimeType {
		return nil, fmt.Errorf("目标节点 %s 不是目录，拒绝移动", targetID)
	}

	affectedParents := []string{targetID}
	movedIDs := make([]string, 0, len(fileIDs))
	defer func() {
		if len(movedIDs) > 0 {
			c.invalidateDirAndSubtree(affectedParents, movedIDs)
		}
	}()

	for _, rawID := range fileIDs {
		fid := strings.TrimSpace(rawID)
		if fid == "" {
			continue
		}
		if c.isProtectedRootID(cred, fid) {
			return movedIDs, errors.New("严禁移动 Google Drive 根目录")
		}
		srcDTO, serr := c.getRawFileByID(ctx, fid)
		if serr != nil {
			return movedIDs, serr
		}
		if srcDTO.MimeType == FolderMimeType {
			cyclic, cerr := c.isDescendantOrSelf(ctx, fid, targetID)
			if cerr != nil {
				return movedIDs, cerr
			}
			if cyclic {
				return movedIDs, fmt.Errorf("严禁将目录 %q 移动到自身或其子目录下", srcDTO.Name)
			}
		}
		q := url.Values{}
		q.Set("supportsAllDrives", "true")
		q.Set("addParents", targetID)
		if len(srcDTO.Parents) > 0 {
			q.Set("removeParents", strings.Join(srcDTO.Parents, ","))
			affectedParents = append(affectedParents, srcDTO.Parents...)
		}
		q.Set("fields", "id,parents")
		if err := c.doAPIJSON(ctx, "api", http.MethodPatch, "/drive/v3/files/"+url.PathEscape(fid), q, map[string]any{}, nil); err != nil {
			return movedIDs, err
		}
		movedIDs = append(movedIDs, fid)
	}
	return movedIDs, nil
}

// Trash 将云端文件或目录移入回收站（trashed=true，绝不永久硬删，且严禁删除根目录）。
func (c *Client) Trash(ctx context.Context, fileIDs []string) error {
	_, err := c.TrashWithResult(ctx, fileIDs)
	return err
}

// TrashWithResult 批量移入回收站并返回已成功项 ID 列表；即使中途部分失败，defer 仍对已成功项执行缓存与配额失效（GD-35）。
func (c *Client) TrashWithResult(ctx context.Context, fileIDs []string) ([]string, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	affectedParents := make([]string, 0, len(fileIDs))
	trashedIDs := make([]string, 0, len(fileIDs))
	defer func() {
		if len(trashedIDs) > 0 {
			c.invalidateDirAndSubtree(affectedParents, trashedIDs)
			c.quotaCache.Invalidate()
		}
	}()

	for _, rawID := range fileIDs {
		fid := strings.TrimSpace(rawID)
		if fid == "" {
			continue
		}
		if c.isProtectedRootID(cred, fid) {
			return trashedIDs, errors.New("严禁删除 Google Drive 根目录")
		}
		q := url.Values{}
		q.Set("supportsAllDrives", "true")
		q.Set("fields", "id,parents")
		var resp driveFileDTO
		err := c.doAPIJSON(ctx, "api", http.MethodPatch, "/drive/v3/files/"+url.PathEscape(fid), q, map[string]any{
			"trashed": true,
		}, &resp)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				trashedIDs = append(trashedIDs, fid)
				continue
			}
			return trashedIDs, err
		}
		affectedParents = append(affectedParents, resp.Parents...)
		trashedIDs = append(trashedIDs, fid)
	}
	return trashedIDs, nil
}
