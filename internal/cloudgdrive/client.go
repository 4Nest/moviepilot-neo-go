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
	saCooldownDur       time.Duration
	globalProxyProvider func(context.Context) string
	onTokenRefreshed    func(Credential)
	injectedHTTP        *http.Client
	clock               func() time.Time

	credMu   sync.RWMutex
	cred     Credential
	credGen  atomic.Uint64
	cacheGen atomic.Uint64

	saMu     sync.Mutex
	saStates []saTokenState
	saCursor int

	trMu        sync.Mutex
	cachedTr    *http.Transport
	cachedTrKey string

	limiter    *cloudkit.AdaptiveLimiter
	quotaCache *cloudkit.QuotaCache[*QuotaInfo]
	linkCache  *cloudkit.LinkCache
	folderLock *keylock.KeyedMutex

	tokenSF singleflight.Group
	dirSF   singleflight.Group
	linkSF  singleflight.Group

	cacheMu   sync.RWMutex
	dirCache  map[string]dirCacheEntry
	pathIndex map[string]FileItem
	pathMeta  map[string]indexMeta
	idIndex   map[string]FileItem
	idMeta    map[string]indexMeta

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

	return &Client{
		apiBaseURL:          apiBase,
		uploadBaseURL:       uploadBase,
		tokenURL:            tokenURL,
		allowAnyHost:        cfg.AllowAnyHost,
		sessionDir:          strings.TrimSpace(cfg.SessionDir),
		uploadChunkSize:     chunkSize,
		saCooldownDur:       defaultSACooldownDur,
		globalProxyProvider: cfg.GlobalProxyProvider,
		onTokenRefreshed:    cfg.OnTokenRefreshed,
		injectedHTTP:        cfg.HTTPClient,
		clock:               cfg.Clock,
		limiter:             lim,
		quotaCache:          cloudkit.NewQuotaCache[*QuotaInfo](defaultQuotaCacheTTL),
		linkCache:           cloudkit.NewLinkCache(defaultLinkCacheMax, 60*time.Second),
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
	prevFP := c.cred.IdentityFingerprint()
	prevProxyMode := c.cred.NormalizedProxyMode()
	prevProxyURL := strings.TrimSpace(c.cred.ProxyURL)
	prevDelivery := c.cred.NormalizedDeliveryMode()
	prevWorker := strings.TrimSpace(c.cred.WorkerURLTemplate)
	prevWorkerSec := strings.TrimSpace(c.cred.WorkerSignSecret)
	prevShortcut := c.cred.ShouldResolveShortcuts()
	nextFP := next.IdentityFingerprint()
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
		c.credGen.Add(1)
		c.cacheGen.Add(1)
		c.saMu.Lock()
		c.saStates = nil
		c.saCursor = 0
		c.saMu.Unlock()
		c.ClearCaches()
	}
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
	maxAttempts := 3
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
				select {
				case <-time.After(time.Duration(attempt+1) * 300 * time.Millisecond):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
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
			c.limiter.RecordThrottle(bucket, 2*time.Second)
			if cred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0 {
				if rotated := c.markSACooldownAndRotate(credGen, saIdx, apiErr.Reason); rotated {
					continue
				}
			}
			if resp.StatusCode == http.StatusTooManyRequests && attempt < maxAttempts-1 {
				select {
				case <-time.After(time.Duration(attempt+1) * time.Second):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return apiErr
		}
		if apiErr.IsRetryableServerError() && attempt < maxAttempts-1 {
			select {
			case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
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
	if mimeType == ShortcutMimeType && d.ShortcutDetails != nil && strings.TrimSpace(d.ShortcutDetails.TargetID) != "" {
		if !resolveShortcut {
			return FileItem{}, false
		}
		isShortcut = true
		shortcutID = fid
		fid = strings.TrimSpace(d.ShortcutDetails.TargetID)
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
		FileID:     fid,
		ParentID:   pid,
		Name:       d.Name,
		Path:       fullPath,
		MimeType:   mimeType,
		IsDir:      mimeType == FolderMimeType,
		Size:       sz,
		MD5:        strings.TrimSpace(d.MD5Checksum),
		SHA1:       strings.TrimSpace(d.SHA1Checksum),
		SHA256:     strings.TrimSpace(d.SHA256Checksum),
		ModifiedAt: modAt,
		CreatedAt:  creAt,
		Trashed:    d.Trashed,
		IsShortcut: isShortcut,
		ShortcutID: shortcutID,
		DriveID:    strings.TrimSpace(d.DriveID),
	}, true
}

// deduplicateSiblingItems 按 Google Drive 同目录重名确定性消歧规则去重：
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
	c.dirCache[parentID] = dirCacheEntry{
		items:     cp,
		credGen:   expectedCredGen,
		rootID:    rootID,
		driveID:   driveID,
		expiresAt: exp,
	}
	meta := indexMeta{
		credGen:   expectedCredGen,
		rootID:    rootID,
		driveID:   driveID,
		expiresAt: exp,
	}
	for _, it := range cp {
		c.idIndex[it.FileID] = it
		c.idMeta[it.FileID] = meta
		if it.Path != "" {
			c.pathIndex[it.Path] = it
			c.pathMeta[it.Path] = meta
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
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	affectedPaths := make([]string, 0, len(fileIDs))
	extraLinkDelete := make([]string, 0, len(fileIDs))
	for _, pid := range parentIDs {
		if pid = strings.TrimSpace(pid); pid != "" {
			delete(c.dirCache, pid)
		}
	}
	for _, fid := range fileIDs {
		fid = strings.TrimSpace(fid)
		if fid == "" {
			continue
		}
		extraLinkDelete = append(extraLinkDelete, fid)
		delete(c.dirCache, fid)
		if it, ok := c.idIndex[fid]; ok {
			if it.ParentID != "" {
				delete(c.dirCache, it.ParentID)
			}
			if it.Path != "" {
				affectedPaths = append(affectedPaths, it.Path)
			}
		}
		delete(c.idIndex, fid)
		delete(c.idMeta, fid)
	}
	// CK-11: 级联清理被移动/删除目录下所有后代子项的 pathIndex、idIndex 与 linkCache
	if len(affectedPaths) > 0 {
		for p, it := range c.pathIndex {
			for _, ap := range affectedPaths {
				if p == ap || strings.HasPrefix(p, ap+"/") {
					delete(c.pathIndex, p)
					delete(c.pathMeta, p)
					if it.FileID != "" {
						delete(c.idIndex, it.FileID)
						delete(c.idMeta, it.FileID)
						delete(c.dirCache, it.FileID)
						extraLinkDelete = append(extraLinkDelete, it.FileID)
					}
					break
				}
			}
		}
	}
	if len(extraLinkDelete) > 0 {
		c.linkCache.Delete(extraLinkDelete...)
	}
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
	} else if pid == "/" || pid == "0" {
		pid = rootID
		if normPath == "" {
			normPath = "/"
		}
	}

	now := c.now()
	c.cacheMu.RLock()
	if ent, ok := c.dirCache[pid]; ok && ent.credGen == startCredGen && ent.rootID == rootID && ent.driveID == driveID && now.Before(ent.expiresAt) {
		out := make([]FileItem, len(ent.items))
		copy(out, ent.items)
		c.cacheMu.RUnlock()
		return out, nil
	}
	c.cacheMu.RUnlock()

	sfKey := fmt.Sprintf("dir:%d:%d:%s:%s", startCredGen, startCacheGen, pid, normPath)
	val, err := cloudkit.DoSingleflightDetached(ctx, &c.dirSF, sfKey, 45*time.Second, func(sfCtx context.Context) (any, error) {
		items, lerr := c.listDirRemote(sfCtx, cred, pid, normPath)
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

func (c *Client) listDirRemote(ctx context.Context, cred Credential, pid, normPath string) ([]FileItem, error) {
	resolveSC := cred.ShouldResolveShortcuts()
	driveID := strings.TrimSpace(cred.DriveID)
	rawItems := make([]FileItem, 0, 64)
	pageToken := ""

	for page := 0; page < 200; page++ {
		q := url.Values{}
		q.Set("q", fmt.Sprintf("'%s' in parents and trashed = false", EscapeDriveQueryLiteral(pid)))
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
			it, ok := dtoToFileItem(d, normPath, resolveSC)
			if !ok {
				continue
			}
			// 快捷方式指向的文件本身 size/md5 不在 shortcut 元数据中，按需补齐目标文件 size/md5
			if it.IsShortcut && !it.IsDir && it.Size == 0 {
				if det, derr := c.getRawFileByID(ctx, it.FileID); derr == nil && det != nil && !det.Trashed {
					if sz, _ := strconv.ParseInt(strings.TrimSpace(det.Size), 10, 64); sz > 0 {
						it.Size = sz
					}
					if it.MD5 == "" {
						it.MD5 = strings.TrimSpace(det.MD5Checksum)
					}
				}
			}
			rawItems = append(rawItems, it)
		}
		if strings.TrimSpace(resp.NextPageToken) == "" {
			break
		}
		pageToken = strings.TrimSpace(resp.NextPageToken)
	}
	return deduplicateSiblingItems(rawItems), nil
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

// GetFileDetail 按 fileID O(1) 查询远端完整元数据并回溯至配置 RootID 计算安全相对路径（防 CK-09 越界污染）。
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
	if it.IsShortcut && !it.IsDir && it.Size == 0 {
		if target, terr := c.getRawFileByID(ctx, it.FileID); terr == nil && target != nil && !target.Trashed {
			if sz, _ := strconv.ParseInt(strings.TrimSpace(target.Size), 10, 64); sz > 0 {
				it.Size = sz
			}
			it.MD5 = strings.TrimSpace(target.MD5Checksum)
		}
	}
	// 沿 parents 向上追溯相对 RootID 路径（有环保护与最大深度 32 护栏）
	rootID := cred.EffectiveRootID()
	if relPath, inScope := c.resolveRelativePathToRoot(ctx, it.ParentID, it.Name, rootID); inScope {
		it.Path = relPath
	}
	return &it, nil
}

func (c *Client) resolveRelativePathToRoot(ctx context.Context, parentID, leafName, rootID string) (string, bool) {
	pid := strings.TrimSpace(parentID)
	if pid == "" {
		return "", false
	}
	// 若 rootID == "root"，获取真实个人盘根目录 ID 以便精确比对
	resolvedRootID := rootID
	if resolvedRootID == "root" {
		if rootDTO, err := c.getRawFileByID(ctx, "root"); err == nil && rootDTO != nil {
			resolvedRootID = strings.TrimSpace(rootDTO.ID)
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
			return "/" + strings.Join(segments, "/"), true
		}
		if cur == "" {
			return "", false
		}
		if _, loop := visited[cur]; loop {
			return "", false
		}
		visited[cur] = struct{}{}
		if cached, ok := c.LookupCachedItemByID(cur); ok && cached.Path != "" {
			for i, j := 0, len(segments)-1; i < j; i, j = i+1, j-1 {
				segments[i], segments[j] = segments[j], segments[i]
			}
			return joinCloudPath(cached.Path, strings.Join(segments, "/")), true
		}
		pDTO, err := c.getRawFileByID(ctx, cur)
		if err != nil || pDTO == nil {
			return "", false
		}
		segments = append(segments, pDTO.Name)
		if len(pDTO.Parents) == 0 {
			// 已到 Drive 顶层但仍未命中非默认 rootID：不在目标子树内
			return "", false
		}
		cur = strings.TrimSpace(pDTO.Parents[0])
	}
	return "", false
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

// Rename 重命名云端文件或目录（禁止重命名根目录）。
func (c *Client) Rename(ctx context.Context, fileID, newName string) error {
	if !c.HasAuth() {
		return ErrNotConfigured
	}
	fid := strings.TrimSpace(fileID)
	name := strings.TrimSpace(newName)
	if fid == "" || name == "" {
		return errors.New("重命名参数 file_id 或 new_name 不能为空")
	}
	if fid == "root" || fid == c.SnapshotCredential().EffectiveRootID() {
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
	if !c.HasAuth() {
		return ErrNotConfigured
	}
	targetID := strings.TrimSpace(targetDirID)
	if targetID == "" || targetID == "/" || targetID == "0" {
		targetID = c.SnapshotCredential().EffectiveRootID()
	}
	targetDTO, err := c.getRawFileByID(ctx, targetID)
	if err != nil {
		return fmt.Errorf("校验目标目录失败: %w", err)
	}
	if targetDTO.MimeType != FolderMimeType {
		return fmt.Errorf("目标节点 %s 不是目录，拒绝移动", targetID)
	}

	rootID := c.SnapshotCredential().EffectiveRootID()
	affectedParents := []string{targetID}
	movedIDs := make([]string, 0, len(fileIDs))

	for _, rawID := range fileIDs {
		fid := strings.TrimSpace(rawID)
		if fid == "" {
			continue
		}
		if fid == "root" || fid == rootID {
			return errors.New("严禁移动 Google Drive 根目录")
		}
		srcDTO, serr := c.getRawFileByID(ctx, fid)
		if serr != nil {
			return serr
		}
		if srcDTO.MimeType == FolderMimeType {
			cyclic, cerr := c.isDescendantOrSelf(ctx, fid, targetID)
			if cerr != nil {
				return cerr
			}
			if cyclic {
				return fmt.Errorf("严禁将目录 %q 移动到自身或其子目录下", srcDTO.Name)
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
			return err
		}
		movedIDs = append(movedIDs, fid)
	}
	c.invalidateDirAndSubtree(affectedParents, movedIDs)
	return nil
}

// Trash 将云端文件或目录移入回收站（trashed=true，绝不永久硬删，且严禁删除根目录）。
func (c *Client) Trash(ctx context.Context, fileIDs []string) error {
	if !c.HasAuth() {
		return ErrNotConfigured
	}
	rootID := c.SnapshotCredential().EffectiveRootID()
	affectedParents := make([]string, 0, len(fileIDs))
	trashedIDs := make([]string, 0, len(fileIDs))

	for _, rawID := range fileIDs {
		fid := strings.TrimSpace(rawID)
		if fid == "" {
			continue
		}
		if fid == "root" || fid == rootID {
			return errors.New("严禁删除 Google Drive 根目录")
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
			return err
		}
		affectedParents = append(affectedParents, resp.Parents...)
		trashedIDs = append(trashedIDs, fid)
	}
	c.invalidateDirAndSubtree(affectedParents, trashedIDs)
	c.quotaCache.Invalidate()
	return nil
}
