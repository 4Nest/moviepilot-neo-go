package cloudguangya

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	stdpath "path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// Config 定义光鸭云盘 L2 客户端初始化选项。
type Config struct {
	AccountBaseURL     string
	APIBaseURL         string
	HTTPClient         *http.Client
	UploadHTTPClient   *http.Client
	Logger             *slog.Logger
	AllowAnyHost       bool // 仅用于本地 httptest 单测放行非官方 OSS/API 域名
	RateInterval       time.Duration
	OnCredentialUpdate func(cred Credential)
}

type dirCacheEntry struct {
	parentID     string
	parentPath   string
	items        []FileItem
	expiresAt    time.Time
	lastUsedNano atomic.Int64
	seq          uint64
	credGen      uint64
}

type idIndexEntry struct {
	item      FileItem
	dirKey    string
	dirSeq    uint64
	credGen   uint64
	expiresAt time.Time
}

type linkCacheEntry struct {
	link      *domain.CloudDirectLink
	credGen   uint64
	expiresAt time.Time
}

type refreshFlight struct {
	done    chan struct{}
	gen     uint64
	startRT string
	cred    Credential
	err     error
}

type linkFlight struct {
	done chan struct{}
	link *domain.CloudDirectLink
	err  error
}

// Client 是光鸭云盘纯 Go 原生 L2 客户端，并发安全实现文件管理、双路秒传、OSS 上传、扫码授权、离线下载与 302 直链。
type Client struct {
	accountBaseURL         string
	apiBaseURL             string
	httpClient             *http.Client
	uploadHTTPClient       *http.Client
	logger                 *slog.Logger
	allowAnyHost           bool
	defaultRateInterval    time.Duration
	defaultDownURLInterval time.Duration
	rateInterval           time.Duration
	downURLInterval        time.Duration
	onCredentialUpdate     func(cred Credential)

	credMu  sync.RWMutex
	credGen atomic.Uint64
	cred    Credential

	refreshMu      sync.Mutex
	refreshFlights map[uint64]*refreshFlight

	rateMu  sync.Mutex
	limiter *cloudkit.AdaptiveLimiter

	cacheGen            atomic.Uint64
	cacheMu             sync.RWMutex
	cacheSeq            uint64
	lastPruneAt         time.Time
	dirCacheTTL         time.Duration
	idIndexTTL          time.Duration
	dirCacheMaxEntries  int
	idIndexMaxEntries   int
	linkCacheMaxEntries int
	nowFn               func() time.Time
	dirCache            map[string]*dirCacheEntry // cacheKey -> dir snapshot
	idIndex             map[string]idIndexEntry   // fileID -> FileItem (带目录归属与 TTL)
	linkCache           map[string]linkCacheEntry
	dirSF               singleflight.Group
	quotaCache          *cloudkit.QuotaCache[*QuotaInfo]
	digestCache         *cloudkit.FileDigestCache

	linkFlightMu sync.Mutex
	linkFlights  map[string]*linkFlight

	qrMu       sync.Mutex
	qrSessions map[string]*qrSessionState
}

var _ domain.CloudLinkResolver = (*Client)(nil)

// NewClient 创建光鸭云盘 L2 客户端实例。
func NewClient(cfg Config) *Client {
	accURL := strings.TrimRight(strings.TrimSpace(cfg.AccountBaseURL), "/")
	if accURL == "" {
		accURL = DefaultAccountBaseURL
	}
	apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if apiURL == "" {
		apiURL = DefaultAPIBaseURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 30 * time.Second,
			Transport: cloudkit.NewHTTP2Transport(cloudkit.TransportOptions{
				MaxIdleConns:        128,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			}),
		}
	}
	var uhc *http.Client
	if cfg.UploadHTTPClient == nil {
		uhc = &http.Client{
			Timeout: 10 * time.Minute,
			Transport: cloudkit.NewHTTP2Transport(cloudkit.TransportOptions{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 16,
				IdleConnTimeout:     90 * time.Second,
			}),
			CheckRedirect: noRedirectCheck,
		}
	} else {
		uhc = cloneNoRedirectHTTPClient(cfg.UploadHTTPClient, 10*time.Minute)
	}
	ri := cfg.RateInterval
	if ri < 0 {
		ri = 0
	} else if ri == 0 && !cfg.AllowAnyHost {
		ri = defaultAPIRateInterval
	}
	defQPS := 0.0
	if ri > 0 {
		defQPS = float64(time.Second) / float64(ri)
	}
	lim := cloudkit.NewAdaptiveLimiter(defQPS, 3)
	lim.SetBucketRate("api", defQPS, 3)
	lim.SetBucketRate("downurl", defQPS, 3)
	return &Client{
		accountBaseURL:         accURL,
		apiBaseURL:             apiURL,
		httpClient:             hc,
		uploadHTTPClient:       uhc,
		logger:                 cfg.Logger,
		allowAnyHost:           cfg.AllowAnyHost,
		defaultRateInterval:    ri,
		defaultDownURLInterval: ri,
		rateInterval:           ri,
		downURLInterval:        ri,
		onCredentialUpdate:     cfg.OnCredentialUpdate,
		refreshFlights:         make(map[uint64]*refreshFlight),
		limiter:                lim,
		dirCacheTTL:            defaultDirCacheTTL,
		idIndexTTL:             defaultIDIndexTTL,
		dirCacheMaxEntries:     defaultDirCacheMaxEntries,
		idIndexMaxEntries:      defaultIDIndexMaxEntries,
		linkCacheMaxEntries:    defaultLinkCacheMaxEntries,
		dirCache:               make(map[string]*dirCacheEntry),
		idIndex:                make(map[string]idIndexEntry),
		linkCache:              make(map[string]linkCacheEntry),
		quotaCache:             cloudkit.NewQuotaCache[*QuotaInfo](60 * time.Second),
		digestCache:            cloudkit.NewFileDigestCache(256),
		linkFlights:            make(map[string]*linkFlight),
		qrSessions:             make(map[string]*qrSessionState),
	}
}

// SyncCredential 线程安全同步最新凭据，凭据变化时递增凭据代际与缓存代际并清空旧目录/直链缓存。
func (c *Client) SyncCredential(cred Credential) {
	if c == nil {
		return
	}
	cred.AccessToken = strings.TrimSpace(cred.AccessToken)
	cred.RefreshToken = strings.TrimSpace(cred.RefreshToken)
	cred.ClientID = strings.TrimSpace(cred.ClientID)
	cred.DeviceID = normalizeDeviceID(cred.DeviceID)
	if cred.DeviceID == "" {
		cred.DeviceID = randomDeviceID()
	}
	cred.DeviceSign = strings.TrimSpace(cred.DeviceSign)
	cred.RootPath = strings.TrimSpace(cred.RootPath)
	cred.RootID = strings.TrimSpace(cred.RootID)
	cred.UserID = strings.TrimSpace(cred.UserID)
	cred.UserName = strings.TrimSpace(cred.UserName)

	c.credMu.Lock()
	changed := c.cred.AccessToken != cred.AccessToken ||
		c.cred.RefreshToken != cred.RefreshToken ||
		c.cred.RootPath != cred.RootPath ||
		c.cred.RootID != cred.RootID ||
		c.cred.UserID != cred.UserID ||
		c.cred.ClientID != cred.ClientID
	c.cred = cred
	if changed {
		// 仅在 credMu 内无锁递增原子代际，避免 credMu -> cacheMu 锁嵌套；
		// 读缓存端无锁比对 credGen，确保解锁到 InvalidateCache() 期间亦零串号窗口。
		c.credGen.Add(1)
		c.cacheGen.Add(1)
	}
	c.credMu.Unlock()

	if changed {
		c.InvalidateCache()
	}
}

func (c *Client) snapshotCredentialWithGen() (Credential, uint64) {
	if c == nil {
		return Credential{}, 0
	}
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.cred, c.credGen.Load()
}

// SnapshotCredential 返回当前凭据只读副本。
func (c *Client) SnapshotCredential() Credential {
	cred, _ := c.snapshotCredentialWithGen()
	return cred
}

// HasAuth 返回是否已配置光鸭云盘凭据。
func (c *Client) HasAuth() bool {
	return c.SnapshotCredential().HasAuth()
}

func (c *Client) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// InvalidateCache 递增代际并清空全部目录、节点索引、直链与配额缓存。
func (c *Client) InvalidateCache() {
	if c == nil {
		return
	}
	c.cacheGen.Add(1)
	c.cacheMu.Lock()
	c.dirCache = make(map[string]*dirCacheEntry)
	c.idIndex = make(map[string]idIndexEntry)
	c.linkCache = make(map[string]linkCacheEntry)
	c.lastPruneAt = time.Time{}
	c.cacheMu.Unlock()
	c.quotaCache.Invalidate()
}

// invalidateAffectedFiles 对 Move/Copy/Delete/Rename 执行精细化缓存失效：
// 仅失效受影响节点及其父目录/目标目录的目录快照与对应 fileID 的直链缓存，避免整理期间砸空无关目录和播放中的直链。
func (c *Client) invalidateAffectedFiles(fileIDs []string, extraParentIDs ...string) {
	if c == nil {
		return
	}
	c.quotaCache.Invalidate()
	c.cacheGen.Add(1)

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	for _, id := range fileIDs {
		delete(c.linkCache, id)
	}

	parentIDs := make(map[string]struct{}, len(fileIDs)+len(extraParentIDs))
	paths := make([]string, 0, len(fileIDs)+len(extraParentIDs))
	allKnown := true

	for _, id := range fileIDs {
		ent, ok := c.idIndex[id]
		if !ok {
			allKnown = false
			continue
		}
		if ent.item.ParentID != "" {
			parentIDs[ent.item.ParentID] = struct{}{}
		}
		if ent.item.Path != "" {
			paths = append(paths, normalizeCloudPath(ent.item.Path))
		}
		delete(c.idIndex, id)
	}
	for _, pid := range extraParentIDs {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			continue
		}
		if c.isRootFileID(pid) {
			paths = append(paths, "/")
			parentIDs[pid] = struct{}{}
			continue
		}
		parentIDs[pid] = struct{}{}
		if ent, ok := c.idIndex[pid]; ok && ent.item.Path != "" {
			paths = append(paths, normalizeCloudPath(ent.item.Path))
		} else if dent, ok := c.dirCache["id:"+pid]; ok && dent != nil && dent.parentPath != "" {
			paths = append(paths, normalizeCloudPath(dent.parentPath))
		} else {
			allKnown = false
		}
	}

	if !allKnown {
		// 存在未知路径节点时保守清理目录缓存，但仍保留无关文件的 linkCache
		c.dirCache = make(map[string]*dirCacheEntry)
		c.idIndex = make(map[string]idIndexEntry)
		c.lastPruneAt = time.Time{}
		return
	}

	for pid := range parentIDs {
		if dent, ok := c.dirCache["id:"+pid]; ok {
			c.removeDirEntryLocked("id:"+pid, dent, false)
		}
		for k, dent := range c.dirCache {
			if dent != nil && dent.parentID == pid {
				c.removeDirEntryLocked(k, dent, false)
			}
		}
	}
	for _, norm := range paths {
		if norm == "/" {
			if dent, ok := c.dirCache["root:/"]; ok {
				c.removeDirEntryLocked("root:/", dent, false)
			}
			continue
		}
		parent := normalizeCloudPath(stdpath.Dir(norm))
		prefix := norm + "/"
		for k, dent := range c.dirCache {
			if dent == nil {
				delete(c.dirCache, k)
				continue
			}
			ep := dent.parentPath
			if ep == "" {
				ep = k
			}
			if ep == norm || ep == parent || strings.HasPrefix(ep, prefix) {
				c.removeDirEntryLocked(k, dent, false)
			}
		}
		for id, ent := range c.idIndex {
			if ent.item.Path == norm || strings.HasPrefix(ent.item.Path, prefix) {
				delete(c.idIndex, id)
				delete(c.linkCache, id)
			}
		}
	}
	c.compactEmptyCacheMapsLocked()
}

func (c *Client) invalidatePathPrefix(cloudPath string) {
	if c == nil {
		return
	}
	norm := normalizeCloudPath(cloudPath)
	if norm == "/" {
		c.InvalidateCache()
		return
	}
	parent := normalizeCloudPath(stdpath.Dir(norm))
	prefix := norm + "/"
	c.cacheGen.Add(1)
	c.cacheMu.Lock()
	for k, ent := range c.dirCache {
		if ent == nil {
			delete(c.dirCache, k)
			continue
		}
		ep := ent.parentPath
		if ep == "" {
			ep = k
		}
		if ep == norm || ep == parent || strings.HasPrefix(ep, prefix) {
			c.removeDirEntryLocked(k, ent, false)
		}
	}
	for id, ent := range c.idIndex {
		if ent.item.Path == norm || strings.HasPrefix(ent.item.Path, prefix) {
			delete(c.idIndex, id)
			delete(c.linkCache, id)
		}
	}
	c.compactEmptyCacheMapsLocked()
	c.cacheMu.Unlock()
}

// invalidateParentCache 按父目录 ID 与路径双维清理缓存，避免根目录 "//" 拼接及无 Path 场景漏清缓存。
func (c *Client) invalidateParentCache(parentID, parentPath string) {
	if c == nil {
		return
	}
	pid := strings.TrimSpace(parentID)
	rawPath := strings.TrimSpace(parentPath)
	hasExplicitPath := rawPath != ""
	norm := ""
	if hasExplicitPath {
		norm = normalizeCloudPath(rawPath)
	}
	if (hasExplicitPath && norm == "/") || (!hasExplicitPath && c.isRootFileID(pid)) {
		c.InvalidateCache()
		return
	}

	c.cacheGen.Add(1)
	c.cacheMu.Lock()
	if norm == "" && pid != "" {
		if ent, ok := c.dirCache["id:"+pid]; ok && ent != nil && ent.parentPath != "" {
			norm = normalizeCloudPath(ent.parentPath)
		} else if idxEnt, ok := c.idIndex[pid]; ok && idxEnt.item.Path != "" {
			norm = normalizeCloudPath(idxEnt.item.Path)
		}
	}
	if pid != "" {
		if ent, ok := c.dirCache["id:"+pid]; ok {
			c.removeDirEntryLocked("id:"+pid, ent, true)
		}
		for k, ent := range c.dirCache {
			if ent == nil {
				delete(c.dirCache, k)
				continue
			}
			if ent.parentID == pid {
				c.removeDirEntryLocked(k, ent, true)
			}
		}
		for id, ent := range c.idIndex {
			if ent.item.ParentID == pid {
				delete(c.idIndex, id)
				delete(c.linkCache, id)
			}
		}
	}
	if norm != "" {
		if norm == "/" {
			c.dirCache = make(map[string]*dirCacheEntry)
			c.idIndex = make(map[string]idIndexEntry)
			c.linkCache = make(map[string]linkCacheEntry)
			c.lastPruneAt = time.Time{}
		} else {
			parent := normalizeCloudPath(stdpath.Dir(norm))
			prefix := norm + "/"
			for k, ent := range c.dirCache {
				if ent == nil {
					delete(c.dirCache, k)
					continue
				}
				ep := ent.parentPath
				if ep == "" {
					ep = k
				}
				if ep == norm || ep == parent || strings.HasPrefix(ep, prefix) {
					c.removeDirEntryLocked(k, ent, false)
				}
			}
			for id, ent := range c.idIndex {
				if ent.item.Path == norm || strings.HasPrefix(ent.item.Path, prefix) {
					delete(c.idIndex, id)
					delete(c.linkCache, id)
				}
			}
		}
	}
	c.compactEmptyCacheMapsLocked()
	c.cacheMu.Unlock()
}

// SetRateLimits 动态更新光鸭云盘目录浏览（apiQPS）与直链签发（downURLQPS）速率上限（线程安全，热生效）。
// 传入 <= 0 时恢复对应默认速率；正值保持限幅 [0.5, 10]。
func (c *Client) SetRateLimits(apiQPS, downURLQPS float64) {
	if c == nil {
		return
	}
	c.rateMu.Lock()
	if apiQPS > 0 {
		if apiQPS < 0.5 {
			apiQPS = 0.5
		}
		if apiQPS > 10 {
			apiQPS = 10
		}
		c.rateInterval = time.Duration(float64(time.Second) / apiQPS)
	} else {
		c.rateInterval = c.defaultRateInterval
	}
	if downURLQPS > 0 {
		if downURLQPS < 0.5 {
			downURLQPS = 0.5
		}
		if downURLQPS > 10 {
			downURLQPS = 10
		}
		c.downURLInterval = time.Duration(float64(time.Second) / downURLQPS)
	} else {
		c.downURLInterval = c.defaultDownURLInterval
	}
	var aQPS, dQPS float64
	if c.rateInterval > 0 {
		aQPS = float64(time.Second) / float64(c.rateInterval)
	}
	if c.downURLInterval > 0 {
		dQPS = float64(time.Second) / float64(c.downURLInterval)
	}
	lim := c.limiter
	c.rateMu.Unlock()
	if lim != nil {
		lim.SetBucketRate("api", aQPS, 3)
		lim.SetBucketRate("downurl", dQPS, 3)
	}
}

// RateLimits 返回当前生效的目录浏览与直链签发速率上限（QPS）。
func (c *Client) RateLimits() (apiQPS, downURLQPS float64) {
	if c == nil {
		return 0, 0
	}
	c.rateMu.Lock()
	apiInt := c.rateInterval
	dlInt := c.downURLInterval
	c.rateMu.Unlock()
	if apiInt > 0 {
		apiQPS = float64(time.Second) / float64(apiInt)
	}
	if dlInt > 0 {
		downURLQPS = float64(time.Second) / float64(dlInt)
	}
	return apiQPS, downURLQPS
}

func (c *Client) endpointBucket(endpoint string) string {
	if strings.Contains(endpoint, "get_res_download_url") || strings.Contains(endpoint, "get_vod_download_url") {
		return "downurl"
	}
	return "api"
}

func (c *Client) waitEndpointRate(ctx context.Context, endpoint string) error {
	if c == nil || c.limiter == nil {
		return ctx.Err()
	}
	return c.limiter.Wait(ctx, c.endpointBucket(endpoint))
}

func (c *Client) setAccountHeaders(req *http.Request, cred Credential) {
	did := normalizeDeviceID(cred.DeviceID)
	if did == "" {
		did = randomDeviceID()
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", DefaultUserAgent)
	req.Header.Set("X-Device-Model", "chrome%2F147.0.0.0")
	req.Header.Set("X-Device-Name", "PC-Chrome")
	req.Header.Set("X-Device-Sign", cred.EffectiveDeviceSign(did))
	req.Header.Set("X-Net-Work-Type", "NONE")
	req.Header.Set("X-OS-Version", "MacIntel")
	req.Header.Set("X-Platform-Version", "1")
	req.Header.Set("X-Protocol-Version", "301")
	req.Header.Set("X-Provider-Name", "NONE")
	req.Header.Set("X-SDK-Version", "9.0.2")
	req.Header.Set("X-Client-Id", cred.EffectiveClientID())
	req.Header.Set("X-Client-Version", "0.0.1")
	req.Header.Set("X-Device-Id", did)
}

func (c *Client) accountRequest(ctx context.Context, method, reqPath string, cred Credential, body any, out any) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.accountBaseURL+reqPath, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	c.setAccountHeaders(req, cred)
	if cred.AccessToken != "" && method == http.MethodGet {
		req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		_ = json.Unmarshal(rawResp, out)
	}
	return resp.StatusCode, rawResp, nil
}

func (c *Client) ensureAccessTokenWithGen(ctx context.Context) (Credential, uint64, error) {
	cred, gen := c.snapshotCredentialWithGen()
	if !cred.HasAuth() {
		return Credential{}, gen, ErrNotConfigured
	}
	if cred.AccessToken != "" {
		return cred, gen, nil
	}
	refreshed, err := c.refreshAccessTokenForGen(ctx, "", gen)
	if err != nil {
		return Credential{}, gen, err
	}
	return refreshed, gen, nil
}

func (c *Client) ensureAccessToken(ctx context.Context) (Credential, error) {
	cred, _, err := c.ensureAccessTokenWithGen(ctx)
	return cred, err
}

// refreshAccessToken 使用按 credGen 隔离的 singleflight 合并并发 401/403 令牌刷新请求，
// 写回内存与持久化回调前严格比对 credGen 与 RefreshToken，防止并发登出/切号后旧刷新复活旧账号。
func (c *Client) refreshAccessToken(ctx context.Context, failedToken string) (Credential, error) {
	_, startGen := c.snapshotCredentialWithGen()
	return c.refreshAccessTokenForGen(ctx, failedToken, startGen)
}

func (c *Client) refreshAccessTokenForGen(ctx context.Context, failedToken string, startGen uint64) (Credential, error) {
	if err := ctx.Err(); err != nil {
		return Credential{}, err
	}

	c.refreshMu.Lock()
	cur, curGen := c.snapshotCredentialWithGen()
	if curGen != startGen {
		c.refreshMu.Unlock()
		return Credential{}, ErrAuthExpired
	}
	if !cur.HasAuth() {
		c.refreshMu.Unlock()
		return Credential{}, ErrAuthExpired
	}
	if cur.AccessToken != "" && cur.AccessToken != failedToken {
		c.refreshMu.Unlock()
		return cur, nil
	}
	startRT := cur.RefreshToken
	if strings.TrimSpace(startRT) == "" {
		c.refreshMu.Unlock()
		return Credential{}, ErrAuthExpired
	}
	if fl, exists := c.refreshFlights[startGen]; exists && fl.startRT == startRT {
		c.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return Credential{}, ctx.Err()
		case <-fl.done:
			if _, afterGen := c.snapshotCredentialWithGen(); afterGen != startGen {
				return Credential{}, ErrAuthExpired
			}
			return fl.cred, fl.err
		}
	}
	fl := &refreshFlight{
		done:    make(chan struct{}),
		gen:     startGen,
		startRT: startRT,
	}
	c.refreshFlights[startGen] = fl
	c.refreshMu.Unlock()

	go func(reqCred Credential) {
		defer func() {
			c.refreshMu.Lock()
			if c.refreshFlights[startGen] == fl {
				delete(c.refreshFlights, startGen)
			}
			close(fl.done)
			c.refreshMu.Unlock()
		}()

		reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		var tokenOut struct {
			AccessToken      string `json:"access_token"`
			RefreshToken     string `json:"refresh_token"`
			Sub              string `json:"sub"`
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		status, rawResp, err := c.accountRequest(reqCtx, http.MethodPost, "/v1/auth/token", reqCred, map[string]any{
			"client_id":     reqCred.EffectiveClientID(),
			"grant_type":    "refresh_token",
			"refresh_token": startRT,
		}, &tokenOut)
		if err != nil {
			fl.err = fmt.Errorf("刷新光鸭云盘令牌失败: %w", err)
			return
		}
		if status < 200 || status >= 300 || tokenOut.Error != "" || strings.TrimSpace(tokenOut.AccessToken) == "" {
			msg := firstNonEmpty(tokenOut.ErrorDescription, tokenOut.Error, strings.TrimSpace(string(rawResp)))
			if status == http.StatusUnauthorized || status == http.StatusBadRequest || strings.Contains(strings.ToLower(msg), "invalid_grant") {
				fl.err = fmt.Errorf("%w: %s", ErrAuthExpired, msg)
			} else {
				fl.err = fmt.Errorf("刷新光鸭云盘令牌失败 (HTTP %d): %s", status, msg)
			}
			return
		}

		newAT := strings.TrimSpace(tokenOut.AccessToken)
		newRT := strings.TrimSpace(tokenOut.RefreshToken)
		newSub := strings.TrimSpace(tokenOut.Sub)

		var finalCred Credential
		c.credMu.Lock()
		stale := c.credGen.Load() != startGen || c.cred.RefreshToken != startRT
		if !stale {
			updated := c.cred
			updated.AccessToken = newAT
			if newRT != "" {
				updated.RefreshToken = newRT
			}
			if newSub != "" && updated.UserID == "" {
				updated.UserID = newSub
			}
			updated.UpdatedAt = time.Now().Unix()
			c.cred = updated
			finalCred = updated
		}
		c.credMu.Unlock()

		if stale {
			fl.err = ErrAuthExpired
			return
		}

		if c.onCredentialUpdate != nil {
			c.onCredentialUpdate(finalCred)
		}
		fl.cred = finalCred
	}(cur)

	select {
	case <-ctx.Done():
		return Credential{}, ctx.Err()
	case <-fl.done:
		if _, afterGen := c.snapshotCredentialWithGen(); afterGen != startGen {
			return Credential{}, ErrAuthExpired
		}
		return fl.cred, fl.err
	}
}

func (c *Client) postAPI(ctx context.Context, reqPath string, body any, out any) error {
	return c.postAPIWithCred(ctx, reqPath, body, out, nil)
}

func (c *Client) postAPIWithCred(ctx context.Context, reqPath string, body any, out any, override *Credential) error {
	var cred Credential
	var startGen uint64
	var err error
	if override != nil {
		cred = *override
		if cred.DeviceID == "" {
			cred.DeviceID = randomDeviceID()
		}
		if !cred.HasAuth() {
			return ErrNotConfigured
		}
		if cred.AccessToken == "" {
			// 临时凭据只有 refresh_token 时单独换取 access_token
			var tokenOut struct {
				AccessToken      string `json:"access_token"`
				Error            string `json:"error"`
				ErrorDescription string `json:"error_description"`
			}
			st, raw, rerr := c.accountRequest(ctx, http.MethodPost, "/v1/auth/token", cred, map[string]any{
				"client_id":     cred.EffectiveClientID(),
				"grant_type":    "refresh_token",
				"refresh_token": cred.RefreshToken,
			}, &tokenOut)
			if rerr != nil {
				return rerr
			}
			if st < 200 || st >= 300 || strings.TrimSpace(tokenOut.AccessToken) == "" {
				return fmt.Errorf("%w: %s", ErrAuthExpired, firstNonEmpty(tokenOut.ErrorDescription, tokenOut.Error, string(raw)))
			}
			cred.AccessToken = strings.TrimSpace(tokenOut.AccessToken)
		}
	} else {
		cred, startGen, err = c.ensureAccessTokenWithGen(ctx)
		if err != nil {
			return err
		}
	}

	if err := c.waitEndpointRate(ctx, reqPath); err != nil {
		return err
	}

	doOnce := func(activeCred Credential) (int, []byte, error) {
		var payload []byte
		if body != nil {
			payload, err = json.Marshal(body)
			if err != nil {
				return 0, nil, err
			}
		} else {
			payload = []byte("{}")
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+reqPath, bytes.NewReader(payload))
		if rerr != nil {
			return 0, nil, rerr
		}
		did := normalizeDeviceID(activeCred.DeviceID)
		if did == "" {
			did = randomDeviceID()
		}
		req.Header.Set("Accept", "application/json, text/plain, */*")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", DefaultUserAgent)
		req.Header.Set("Did", did)
		req.Header.Set("Dt", "4")
		req.Header.Set("Authorization", "Bearer "+activeCred.AccessToken)

		resp, derr := c.httpClient.Do(req)
		if derr != nil {
			return 0, nil, derr
		}
		defer resp.Body.Close()
		rawResp, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return resp.StatusCode, rawResp, rerr
	}

	status, rawResp, err := doOnce(cred)
	if err != nil {
		return err
	}
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) && override == nil && strings.TrimSpace(cred.RefreshToken) != "" {
		refreshed, rerr := c.refreshAccessTokenForGen(ctx, cred.AccessToken, startGen)
		if rerr != nil {
			return rerr
		}
		status, rawResp, err = doOnce(refreshed)
		if err != nil {
			return err
		}
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%w (HTTP %d)", ErrAuthExpired, status)
	}
	if status == http.StatusTooManyRequests && c.limiter != nil {
		c.limiter.RecordThrottle(c.endpointBucket(reqPath), 2*time.Second)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("光鸭 API %s 请求失败 (HTTP %d): %s", reqPath, status, truncateResp(rawResp))
	}
	if c.limiter != nil {
		c.limiter.RecordSuccess(c.endpointBucket(reqPath))
	}
	if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if uerr := json.Unmarshal(rawResp, out); uerr != nil {
			return fmt.Errorf("解析光鸭 API %s 响应失败: %w", reqPath, uerr)
		}
	}
	return nil
}

// ValidateUser 调用 /v1/user/me 校验 AccessToken 有效性并返回用户 sub。
func (c *Client) ValidateUser(ctx context.Context, cred Credential) (string, error) {
	if strings.TrimSpace(cred.AccessToken) == "" {
		return "", ErrNotConfigured
	}
	var out struct {
		Sub      string `json:"sub"`
		Name     string `json:"name"`
		Nickname string `json:"nickname"`
	}
	status, rawResp, err := c.accountRequest(ctx, http.MethodGet, "/v1/user/me", cred, nil, &out)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 || strings.TrimSpace(out.Sub) == "" {
		return "", fmt.Errorf("%w (HTTP %d): %s", ErrAuthExpired, status, truncateResp(rawResp))
	}
	return strings.TrimSpace(out.Sub), nil
}

// Quota 实时获取光鸭云盘空间配额信息，并同步刷新 60s 配额缓存。
func (c *Client) Quota(ctx context.Context) (*QuotaInfo, error) {
	return c.fetchQuota(ctx, nil)
}

// QuotaCached 获取光鸭云盘空间配额信息（内置 60s TTL + singleflight 缓存，供仪表盘与状态接口高频调用防穿透）。
func (c *Client) QuotaCached(ctx context.Context) (*QuotaInfo, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	_, gen := c.snapshotCredentialWithGen()
	info, err := c.quotaCache.GetOrFetch(ctx, gen, func(sfCtx context.Context) (*QuotaInfo, error) {
		return c.fetchQuota(sfCtx, nil)
	})
	if err != nil || info == nil {
		return info, err
	}
	cp := *info
	return &cp, nil
}

// TestConnection 校验当前或指定临时凭据连通性并返回空间配额。
func (c *Client) TestConnection(ctx context.Context, override *Credential) (*QuotaInfo, error) {
	return c.fetchQuota(ctx, override)
}

func (c *Client) fetchQuota(ctx context.Context, override *Credential) (*QuotaInfo, error) {
	var resp struct {
		Code int          `json:"code"`
		Msg  string       `json:"msg"`
		Data quotaDataDTO `json:"data"`
	}
	if err := c.postAPIWithCred(ctx, "/nd.bizassets.s/v1/get_assets", nil, &resp, override); err != nil {
		return nil, err
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return nil, fmt.Errorf("查询光鸭空间失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	totalBytes, usedBytes, ok := resp.Data.resolve()
	if !ok {
		return nil, errors.New("查询光鸭空间失败: 响应缺少有效容量字段")
	}
	cred := c.SnapshotCredential()
	if override != nil {
		cred = *override
	}
	free := totalBytes - usedBytes
	if free < 0 {
		free = 0
	}
	return &QuotaInfo{
		TotalBytes: totalBytes,
		UsedBytes:  usedBytes,
		FreeBytes:  free,
		UserID:     cred.UserID,
		UserName:   firstNonEmpty(cred.UserName, MaskUserID(cred.UserID)),
	}, nil
}

func dirCacheKey(parentID, normPath string) string {
	pid := strings.TrimSpace(parentID)
	if pid == "" {
		return "root:" + normPath
	}
	return "id:" + pid
}

// ListDir 列举指定目录 ID 下的全部子项（自动分页并在已知父路径时写入 TTL 缓存与 ID 索引）。
// 对齐 cloud139 parentPathKnown 语义：
//  1. ListDir("", "/") 严格使用配置的 RootID；
//  2. parentID 为空且 parentPath 非根时，先严格解析目标目录 FileID；
//  3. 非根 parentID 缺少有效非根路径且缓存索引亦无法还原时，不伪造根级路径 "/<name>"，也不污染 dirCache/idIndex；
//  4. 同目录并发冷查询按 (credGen, cacheGen) 隔离合并为单次上游请求，单个调用方 ctx 取消不中断其他等待者。
func (c *Client) ListDir(ctx context.Context, parentID, parentPath string) ([]FileItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rawTrimPath := strings.TrimSpace(parentPath)
	pid := strings.TrimSpace(parentID)
	cred, startCredGen := c.snapshotCredentialWithGen()
	rootID := strings.TrimSpace(cred.RootID)

	var normPath string
	var parentPathKnown bool

	if pid == "" {
		cand := normalizeCloudPath(rawTrimPath)
		if cand == "/" {
			pid = rootID
			normPath = "/"
			parentPathKnown = true
		} else {
			item, err := c.GetItemStrict(ctx, cand)
			if err != nil {
				return nil, err
			}
			if item == nil || !item.IsDir {
				return nil, fmt.Errorf("光鸭云盘目标不是有效目录: %s", cand)
			}
			pid = strings.TrimSpace(item.FileID)
			if pid == "" {
				return nil, fmt.Errorf("光鸭云盘目录缺少有效 file_id: %s", cand)
			}
			normPath = cand
			parentPathKnown = true
		}
	} else if c.isRootFileID(pid) {
		if pid == "/" || pid == "0" || strings.EqualFold(pid, "root") {
			pid = rootID
		}
		normPath = "/"
		parentPathKnown = true
	} else {
		if rawTrimPath != "" {
			cand := normalizeCloudPath(rawTrimPath)
			if cand != "/" && rawTrimPath != pid {
				normPath = cand
				parentPathKnown = true
			}
		}
		if !parentPathKnown {
			if cached, ok := c.LookupCachedItemByID(pid); ok && cached != nil {
				if cand := normalizeCloudPath(cached.Path); cand != "" && cand != "/" {
					normPath = cand
					parentPathKnown = true
				}
			}
		}
	}

	var cacheKey string
	if parentPathKnown {
		cacheKey = dirCacheKey(pid, normPath)
		if cached, ok := c.getCachedDir(cacheKey, normPath); ok {
			return cached, nil
		}
	} else {
		cacheKey = "unknown:" + pid
	}

	// 若 GetItemStrict 期间凭据已刷新，重新对齐当前 credGen 与 cacheGen
	startCredGen = c.credGen.Load()
	startCacheGen := c.cacheGen.Load()
	sfKey := fmt.Sprintf("%d:%d:%s:%s:%t", startCredGen, startCacheGen, cacheKey, normPath, parentPathKnown)
	sfTimeout := 60 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > sfTimeout && rem <= 5*time.Minute {
			sfTimeout = rem
		}
	}

	ch := c.dirSF.DoChan(sfKey, func() (any, error) {
		if parentPathKnown {
			if cached, ok := c.getCachedDir(cacheKey, normPath); ok {
				return cached, nil
			}
		}
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sfTimeout)
		defer cancel()
		items, err := c.listDirRemote(sfCtx, pid, normPath, parentPathKnown)
		if err != nil {
			return nil, err
		}
		if parentPathKnown && normPath != "" {
			c.putCachedDir(cacheKey, pid, normPath, items, startCredGen, startCacheGen)
		}
		return items, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		items, _ := res.Val.([]FileItem)
		return append([]FileItem(nil), items...), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// listDirRemote 绕过 dirCache 实时回源分页拉取目录条目，内置 seenIDs 去重与重复页/死循环/越界保护。
func (c *Client) listDirRemote(ctx context.Context, pid, normPath string, parentPathKnown bool) ([]FileItem, error) {
	const maxPages = 1000
	items := make([]FileItem, 0, defaultPageSize)
	seenIDs := make(map[string]struct{}, defaultPageSize)
	firstPageCount := 0
	shiftedToOneBased := false
	completed := false

	for page := 0; page < maxPages; page++ {
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Total int               `json:"total"`
				List  []fileListItemDTO `json:"list"`
			} `json:"data"`
		}
		err := c.postAPI(ctx, "/userres/v1/file/get_file_list", map[string]any{
			"parentId": pid,
			"page":     page,
			"pageSize": defaultPageSize,
			"orderBy":  3,
			"sortType": 1,
		}, &resp)
		if err != nil {
			return nil, err
		}
		if !isBizSuccess(resp.Code, resp.Msg) {
			return nil, fmt.Errorf("列举光鸭目录失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
		}

		rawList := resp.Data.List
		if len(rawList) == 0 {
			// 严格 1-based 服务端若在 page=0 返回空但声明 total>0，自动前进至 page=1
			if page == 0 && resp.Data.Total > 0 {
				shiftedToOneBased = true
				continue
			}
			completed = true
			break
		}

		added := 0
		pageSeen := make(map[string]struct{}, len(rawList))
		for _, raw := range rawList {
			fid := strings.TrimSpace(raw.FileID)
			name := raw.FileName
			if fid == "" || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("列举光鸭目录返回缺少 fileId 或 fileName 的异常条目 (page=%d)", page)
			}
			if _, inPageDup := pageSeen[fid]; inPageDup {
				return nil, fmt.Errorf("列举光鸭目录单页包含重复条目 fileId=%s (page=%d)", fid, page)
			}
			pageSeen[fid] = struct{}{}
			if _, exists := seenIDs[fid]; exists {
				continue
			}
			seenIDs[fid] = struct{}{}
			added++

			childPath := ""
			if parentPathKnown && normPath != "" {
				childPath = joinCloudPath(normPath, name)
			}
			items = append(items, FileItem{
				FileID:     fid,
				ParentID:   firstNonEmpty(strings.TrimSpace(raw.ParentID), pid),
				Name:       name,
				Path:       childPath,
				IsDir:      raw.isDir(),
				Size:       raw.FileSize,
				ModifiedAt: unixOrZero(raw.UTime),
				CreatedAt:  unixOrZero(raw.CTime),
			})
		}

		if page == 0 {
			firstPageCount = added
		}

		if added == 0 {
			// 兼容 1-based 服务端：page=0 与 page=1 返回完全相同的首页数据时跳过重复并继续拉 page=2
			if page == 1 && !shiftedToOneBased && firstPageCount > 0 && len(rawList) == firstPageCount {
				shiftedToOneBased = true
				if len(rawList) < defaultPageSize || (resp.Data.Total > 0 && len(items) >= resp.Data.Total) {
					completed = true
					break
				}
				continue
			}
			return nil, fmt.Errorf("列举光鸭目录分页出现重复页或无进展循环 (page=%d)", page)
		}

		if resp.Data.Total > 0 && len(items) > resp.Data.Total {
			return nil, fmt.Errorf("列举光鸭目录分页越界: 去重后条数 %d 超出声明总数 %d", len(items), resp.Data.Total)
		}
		if len(rawList) < defaultPageSize {
			completed = true
			break
		}
		if resp.Data.Total > 0 && len(items) >= resp.Data.Total {
			completed = true
			break
		}
	}

	if !completed {
		return nil, fmt.Errorf("列举光鸭目录超过最大分页上限 (%d)", maxPages)
	}
	return items, nil
}

func (c *Client) getCachedDir(cacheKey, expectedPath string) ([]FileItem, bool) {
	now := c.now()
	curCredGen := c.credGen.Load()
	c.cacheMu.RLock()
	ent, ok := c.dirCache[cacheKey]
	if !ok || ent == nil {
		c.cacheMu.RUnlock()
		return nil, false
	}
	if ent.credGen == curCredGen && !now.After(ent.expiresAt) {
		if expectedPath != "" && ent.parentPath != "" && ent.parentPath != expectedPath {
			c.cacheMu.RUnlock()
			return nil, false
		}
		ent.lastUsedNano.Store(now.UnixNano())
		out := append([]FileItem(nil), ent.items...)
		c.cacheMu.RUnlock()
		return out, true
	}
	staleSeq := ent.seq
	c.cacheMu.RUnlock()

	c.cacheMu.Lock()
	if cur, exists := c.dirCache[cacheKey]; exists && cur != nil && cur.seq == staleSeq && (cur.credGen != c.credGen.Load() || now.After(cur.expiresAt)) {
		c.removeDirEntryLocked(cacheKey, cur, false)
		c.compactEmptyCacheMapsLocked()
	}
	c.cacheMu.Unlock()
	return nil, false
}

func (c *Client) putCachedDir(cacheKey, parentID, normPath string, items []FileItem, expectedCredGen, expectedGen uint64) {
	if normPath == "" || c.credGen.Load() != expectedCredGen || c.cacheGen.Load() != expectedGen {
		return
	}
	cp := append([]FileItem(nil), items...)
	now := c.now()
	dirTTL := c.dirCacheTTL
	if dirTTL <= 0 {
		dirTTL = defaultDirCacheTTL
	}
	idxTTL := c.idIndexTTL
	if idxTTL <= 0 {
		idxTTL = defaultIDIndexTTL
	}
	dirExp := now.Add(dirTTL)
	idxExp := now.Add(idxTTL)

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.credGen.Load() != expectedCredGen || c.cacheGen.Load() != expectedGen {
		return
	}

	pruned := false
	needPrune := (!c.lastPruneAt.IsZero() && now.Sub(c.lastPruneAt) >= dirTTL/2) ||
		(c.dirCacheMaxEntries > 0 && len(c.dirCache) >= c.dirCacheMaxEntries) ||
		(c.idIndexMaxEntries > 0 && len(c.idIndex)+len(cp) > c.idIndexMaxEntries)
	if needPrune {
		c.pruneExpiredLocked(now)
		pruned = true
	} else if c.lastPruneAt.IsZero() {
		c.lastPruneAt = now
	}

	oldEnt := c.dirCache[cacheKey]
	c.cacheSeq++
	newEnt := &dirCacheEntry{
		parentID:   parentID,
		parentPath: normPath,
		items:      cp,
		expiresAt:  dirExp,
		seq:        c.cacheSeq,
		credGen:    expectedCredGen,
	}
	newEnt.lastUsedNano.Store(now.UnixNano())
	c.dirCache[cacheKey] = newEnt

	indexLimit := len(cp)
	if c.idIndexMaxEntries > 0 && indexLimit > c.idIndexMaxEntries {
		indexLimit = c.idIndexMaxEntries
	}
	for i := 0; i < indexLimit; i++ {
		it := cp[i]
		if it.FileID != "" {
			c.idIndex[it.FileID] = idIndexEntry{
				item:      it,
				dirKey:    cacheKey,
				dirSeq:    newEnt.seq,
				credGen:   expectedCredGen,
				expiresAt: idxExp,
			}
		}
	}

	// 精准清理旧快照中不再归属本目录的旧 ID 与关联 linkCache；
	// 仅清理仍归属 (cacheKey, oldEnt.seq) 的记录，严禁误删已移动到其他目录的新映射。
	var removedDirIDs []string
	var removedDirPrefixes []string
	if oldEnt != nil {
		for _, it := range oldEnt.items {
			if it.FileID == "" {
				continue
			}
			if cur, ok := c.idIndex[it.FileID]; ok && cur.dirKey == cacheKey && cur.dirSeq == oldEnt.seq {
				if cur.item.IsDir {
					removedDirIDs = append(removedDirIDs, it.FileID)
					if cur.item.Path != "" && cur.item.Path != "/" {
						removedDirPrefixes = append(removedDirPrefixes, normalizeCloudPath(cur.item.Path)+"/")
					}
				}
				delete(c.idIndex, it.FileID)
				delete(c.linkCache, it.FileID)
			}
		}
		oldEnt.items = nil
	}
	for _, dirID := range removedDirIDs {
		if subEnt, ok := c.dirCache["id:"+dirID]; ok {
			c.removeDirEntryLocked("id:"+dirID, subEnt, true)
		}
	}
	if len(removedDirPrefixes) > 0 {
		for k, ent := range c.dirCache {
			if k == cacheKey || ent == nil {
				continue
			}
			ep := ent.parentPath
			if ep == "" {
				ep = k
			}
			for _, pfx := range removedDirPrefixes {
				if strings.HasPrefix(ep, pfx) || ep+"/" == pfx {
					c.removeDirEntryLocked(k, ent, true)
					break
				}
			}
		}
	}

	c.evictCacheLocked(cacheKey, now, pruned)
}

func (c *Client) removeDirEntryLocked(cacheKey string, ent *dirCacheEntry, clearLinks bool) {
	delete(c.dirCache, cacheKey)
	if ent == nil {
		return
	}
	for _, it := range ent.items {
		if it.FileID == "" {
			continue
		}
		if cur, ok := c.idIndex[it.FileID]; ok && cur.dirKey == cacheKey && cur.dirSeq == ent.seq {
			delete(c.idIndex, it.FileID)
			if clearLinks {
				delete(c.linkCache, it.FileID)
			}
		}
	}
	ent.items = nil
}

func (c *Client) pruneExpiredLocked(now time.Time) {
	curCredGen := c.credGen.Load()
	for k, ent := range c.dirCache {
		if ent == nil || ent.credGen != curCredGen || now.After(ent.expiresAt) {
			c.removeDirEntryLocked(k, ent, false)
		}
	}
	for id, ent := range c.idIndex {
		dirEnt, dirOK := c.dirCache[ent.dirKey]
		if ent.credGen != curCredGen || now.After(ent.expiresAt) || !dirOK || dirEnt == nil || dirEnt.seq != ent.dirSeq || now.After(dirEnt.expiresAt) {
			delete(c.idIndex, id)
		}
	}
	c.lastPruneAt = now
	c.compactEmptyCacheMapsLocked()
}

func (c *Client) evictCacheLocked(keepKey string, now time.Time, alreadyPruned bool) {
	overDir := c.dirCacheMaxEntries > 0 && len(c.dirCache) > c.dirCacheMaxEntries
	overID := c.idIndexMaxEntries > 0 && len(c.idIndex) > c.idIndexMaxEntries
	if !overDir && !overID {
		return
	}
	if !alreadyPruned {
		c.pruneExpiredLocked(now)
		overDir = c.dirCacheMaxEntries > 0 && len(c.dirCache) > c.dirCacheMaxEntries
		overID = c.idIndexMaxEntries > 0 && len(c.idIndex) > c.idIndexMaxEntries
		if !overDir && !overID {
			return
		}
	}

	type candidate struct {
		key      string
		ent      *dirCacheEntry
		lastUsed int64
	}
	cands := make([]candidate, 0, len(c.dirCache))
	for k, ent := range c.dirCache {
		if k == keepKey {
			continue
		}
		var ts int64
		if ent != nil {
			ts = ent.lastUsedNano.Load()
		}
		cands = append(cands, candidate{key: k, ent: ent, lastUsed: ts})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].lastUsed != cands[j].lastUsed {
			return cands[i].lastUsed < cands[j].lastUsed
		}
		if cands[i].ent != nil && cands[j].ent != nil {
			return cands[i].ent.seq < cands[j].ent.seq
		}
		return cands[i].key < cands[j].key
	})
	for _, cand := range cands {
		overDir = c.dirCacheMaxEntries > 0 && len(c.dirCache) > c.dirCacheMaxEntries
		overID = c.idIndexMaxEntries > 0 && len(c.idIndex) > c.idIndexMaxEntries
		if !overDir && !overID {
			break
		}
		c.removeDirEntryLocked(cand.key, cand.ent, false)
	}
	c.compactEmptyCacheMapsLocked()
}

func (c *Client) compactEmptyCacheMapsLocked() {
	if len(c.dirCache) == 0 {
		c.dirCache = make(map[string]*dirCacheEntry)
	}
	if len(c.idIndex) == 0 {
		c.idIndex = make(map[string]idIndexEntry)
	}
}

// LookupCachedItemByID 从本地内存索引反查有效未过期的节点元数据（受 TTL、归属目录与 credGen 保护）。
func (c *Client) LookupCachedItemByID(fileID string) (*FileItem, bool) {
	if c == nil {
		return nil, false
	}
	fid := strings.TrimSpace(fileID)
	if fid == "" {
		return nil, false
	}
	now := c.now()
	curCredGen := c.credGen.Load()
	c.cacheMu.RLock()
	ent, ok := c.idIndex[fid]
	if !ok {
		c.cacheMu.RUnlock()
		return nil, false
	}
	dirEnt, dirOK := c.dirCache[ent.dirKey]
	if ent.credGen == curCredGen && !now.After(ent.expiresAt) && dirOK && dirEnt != nil && dirEnt.credGen == curCredGen && dirEnt.seq == ent.dirSeq && !now.After(dirEnt.expiresAt) {
		dirEnt.lastUsedNano.Store(now.UnixNano())
		cp := ent.item
		c.cacheMu.RUnlock()
		return &cp, true
	}
	c.cacheMu.RUnlock()

	c.cacheMu.Lock()
	latestCredGen := c.credGen.Load()
	if cur, exists := c.idIndex[fid]; exists {
		if curDir, curDirOK := c.dirCache[cur.dirKey]; curDirOK && curDir != nil && (curDir.credGen != latestCredGen || now.After(curDir.expiresAt)) {
			c.removeDirEntryLocked(cur.dirKey, curDir, false)
		}
		if cur2, still := c.idIndex[fid]; still {
			d2, d2OK := c.dirCache[cur2.dirKey]
			if cur2.credGen != latestCredGen || now.After(cur2.expiresAt) || !d2OK || d2 == nil || d2.credGen != latestCredGen || d2.seq != cur2.dirSeq || now.After(d2.expiresAt) {
				delete(c.idIndex, fid)
			}
		}
		c.compactEmptyCacheMapsLocked()
	}
	c.cacheMu.Unlock()
	return nil, false
}

// GetItemStrict 按绝对云端路径逐级实时回源严格查找文件或目录（旁路 60s dirCache），不存在返回 ErrNotFound。
func (c *Client) GetItemStrict(ctx context.Context, cloudPath string) (*FileItem, error) {
	norm := normalizeCloudPath(cloudPath)
	if norm == "/" {
		return &FileItem{
			FileID: c.SnapshotCredential().RootID,
			Name:   "/",
			Path:   "/",
			IsDir:  true,
		}, nil
	}

	curID := c.SnapshotCredential().RootID
	curPath := "/"
	parts := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	var matched *FileItem
	for i, seg := range parts {
		credGen := c.credGen.Load()
		gen := c.cacheGen.Load()
		entries, err := c.listDirRemote(ctx, curID, curPath, true)
		if err != nil {
			return nil, err
		}
		c.putCachedDir(dirCacheKey(curID, curPath), curID, curPath, entries, credGen, gen)
		found := false
		for _, it := range entries {
			if it.Name == seg {
				if i < len(parts)-1 && !it.IsDir {
					return nil, ErrNotFound
				}
				cp := it
				matched = &cp
				curID = it.FileID
				curPath = it.Path
				found = true
				break
			}
		}
		if !found {
			return nil, ErrNotFound
		}
	}
	if matched == nil {
		return nil, ErrNotFound
	}
	return matched, nil
}

// EnsureFolder 递归确保云端目录路径存在并返回末级目录 FileItem。
func (c *Client) EnsureFolder(ctx context.Context, cloudDir string) (*FileItem, error) {
	norm := normalizeCloudPath(cloudDir)
	if norm == "/" {
		return &FileItem{
			FileID: c.SnapshotCredential().RootID,
			Name:   "/",
			Path:   "/",
			IsDir:  true,
		}, nil
	}

	curID := c.SnapshotCredential().RootID
	curPath := "/"
	parts := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	var last FileItem
	for _, seg := range parts {
		entries, err := c.ListDir(ctx, curID, curPath)
		if err != nil {
			return nil, err
		}
		var found *FileItem
		for _, it := range entries {
			if it.Name != seg {
				continue
			}
			// CK-14: 父目录下已存在同名普通文件时直接返回冲突错误，严禁调用 create_dir 或将其复用为目录
			if !it.IsDir {
				return nil, fmt.Errorf("光鸭目录 %q 与已存在普通文件同名冲突 (fileId=%s)", joinCloudPath(curPath, seg), it.FileID)
			}
			cp := it
			found = &cp
			break
		}
		if found != nil {
			curID = found.FileID
			curPath = found.Path
			last = *found
			continue
		}
		created, err := c.createSingleFolder(ctx, curID, curPath, seg)
		if err != nil {
			// 并发建目录兜底：清缓存后复查一次
			c.invalidateParentCache(curID, curPath)
			if retryEntries, rerr := c.ListDir(ctx, curID, curPath); rerr == nil {
				for _, it := range retryEntries {
					if it.IsDir && it.Name == seg {
						curID = it.FileID
						curPath = it.Path
						last = it
						found = &last
						break
					}
				}
			}
			if found != nil {
				continue
			}
			return nil, err
		}
		curID = created.FileID
		curPath = created.Path
		last = *created
	}
	return &last, nil
}

func (c *Client) createSingleFolder(ctx context.Context, parentID, parentPath, dirName string) (*FileItem, error) {
	name := strings.TrimSpace(dirName)
	if name == "" {
		return nil, errors.New("目录名称不能为空")
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			FileID   string `json:"fileId"`
			FileName string `json:"fileName"`
			CTime    int64  `json:"ctime"`
			UTime    int64  `json:"utime"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/create_dir", map[string]any{
		"parentId":        parentID,
		"dirName":         name,
		"failIfNameExist": true,
	}, &resp); err != nil {
		return nil, err
	}
	// CK-14: 光鸭 code=159（名称重复）时响应可能返回同名普通文件的 fileId，
	// 必须经 GetFileDetail 或父目录复查确认为目录（IsDir=true）后才允许幂等复用。
	if resp.Code == 159 && strings.TrimSpace(resp.Data.FileID) != "" {
		fid := strings.TrimSpace(resp.Data.FileID)
		childPath := joinCloudPath(parentPath, name)
		if det, derr := c.GetFileDetail(ctx, fid); derr == nil && det != nil && strings.TrimSpace(det.FileID) != "" {
			if !det.IsDir {
				return nil, fmt.Errorf("光鸭目录 %q 与已存在普通文件同名冲突 (fileId=%s)", childPath, fid)
			}
			return &FileItem{
				FileID:     fid,
				ParentID:   parentID,
				Name:       firstNonEmpty(det.Name, resp.Data.FileName, name),
				Path:       childPath,
				IsDir:      true,
				CreatedAt:  det.CreatedAt,
				ModifiedAt: det.ModifiedAt,
			}, nil
		}
		// 若 GetFileDetail 不可用，清缓存回查父目录确认该同名项是否为目录
		c.invalidateParentCache(parentID, parentPath)
		if entries, lerr := c.ListDir(ctx, parentID, parentPath); lerr == nil {
			for _, it := range entries {
				if strings.TrimSpace(it.FileID) == fid || it.Name == name {
					if !it.IsDir {
						return nil, fmt.Errorf("光鸭目录 %q 与已存在普通文件同名冲突 (fileId=%s)", childPath, it.FileID)
					}
					cp := it
					return &cp, nil
				}
			}
		}
		return nil, fmt.Errorf("创建光鸭目录 %q 遇同名冲突且无法确认目标为目录: code=%d msg=%s", name, resp.Code, strings.TrimSpace(resp.Msg))
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return nil, fmt.Errorf("创建光鸭目录 %q 失败: code=%d msg=%s", name, resp.Code, strings.TrimSpace(resp.Msg))
	}
	c.invalidateParentCache(parentID, parentPath)
	fid := strings.TrimSpace(resp.Data.FileID)
	childPath := joinCloudPath(parentPath, name)
	if fid == "" {
		// 若接口未直接回传 fileId，回查一次父目录
		if entries, err := c.ListDir(ctx, parentID, parentPath); err == nil {
			for _, it := range entries {
				if it.IsDir && it.Name == name {
					cp := it
					return &cp, nil
				}
			}
		}
	}
	return &FileItem{
		FileID:     fid,
		ParentID:   parentID,
		Name:       firstNonEmpty(resp.Data.FileName, name),
		Path:       childPath,
		IsDir:      true,
		CreatedAt:  unixOrZero(resp.Data.CTime),
		ModifiedAt: unixOrZero(resp.Data.UTime),
	}, nil
}

// Rename 重命名云端文件或目录（严禁重命名根目录）。
func (c *Client) Rename(ctx context.Context, fileID, newName string) error {
	fid := strings.TrimSpace(fileID)
	name := strings.TrimSpace(newName)
	if fid == "" || name == "" {
		return errors.New("重命名参数 file_id 或 new_name 不能为空")
	}
	if c.isRootFileID(fid) {
		return ErrRootProtected
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("光鸭重命名目标名称非法: %q", newName)
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/rename", map[string]any{
		"fileId":  fid,
		"newName": name,
	}, &resp); err != nil {
		return err
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return fmt.Errorf("光鸭重命名失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	c.invalidateAffectedFiles([]string{fid})
	return nil
}

// Move 移动一个或多个文件/目录至目标目录 ID，自动轮询异步任务直至完成。
func (c *Client) Move(ctx context.Context, fileIDs []string, targetParentID string) error {
	cleanIDs := cleanNonEmptyIDs(fileIDs)
	if len(cleanIDs) == 0 {
		return errors.New("移动文件 ID 列表不能为空")
	}
	for _, id := range cleanIDs {
		if c.isRootFileID(id) {
			return ErrRootProtected
		}
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TaskID string `json:"taskId"`
		} `json:"data"`
	}
	destID := strings.TrimSpace(targetParentID)
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/move_file", map[string]any{
		"fileIds":  cleanIDs,
		"parentId": destID,
	}, &resp); err != nil {
		return err
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return fmt.Errorf("光鸭移动失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	defer c.invalidateAffectedFiles(cleanIDs, destID)
	if taskID := strings.TrimSpace(resp.Data.TaskID); taskID != "" {
		if err := c.waitTaskDone(ctx, taskID); err != nil {
			return err
		}
	}
	return nil
}

// Copy 复制一个或多个文件/目录至目标目录 ID。
func (c *Client) Copy(ctx context.Context, fileIDs []string, targetParentID string) error {
	cleanIDs := cleanNonEmptyIDs(fileIDs)
	if len(cleanIDs) == 0 {
		return errors.New("复制文件 ID 列表不能为空")
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TaskID string `json:"taskId"`
		} `json:"data"`
	}
	destID := strings.TrimSpace(targetParentID)
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/copy_file", map[string]any{
		"fileIds":  cleanIDs,
		"parentId": destID,
	}, &resp); err != nil {
		return err
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return fmt.Errorf("光鸭复制失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	defer c.invalidateAffectedFiles(nil, destID)
	if taskID := strings.TrimSpace(resp.Data.TaskID); taskID != "" {
		if err := c.waitTaskDone(ctx, taskID); err != nil {
			return err
		}
	}
	return nil
}

// Delete 删除一个或多个云端文件/目录（严禁删除根目录），自动轮询异步任务。
func (c *Client) Delete(ctx context.Context, fileIDs []string) error {
	cleanIDs := cleanNonEmptyIDs(fileIDs)
	if len(cleanIDs) == 0 {
		return errors.New("删除文件 ID 列表不能为空")
	}
	for _, id := range cleanIDs {
		if c.isRootFileID(id) {
			return ErrRootProtected
		}
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TaskID string `json:"taskId"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/delete_file", map[string]any{
		"fileIds": cleanIDs,
	}, &resp); err != nil {
		return err
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return fmt.Errorf("光鸭删除失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	defer c.invalidateAffectedFiles(cleanIDs)
	if taskID := strings.TrimSpace(resp.Data.TaskID); taskID != "" {
		if err := c.waitTaskDone(ctx, taskID); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) waitTaskDone(ctx context.Context, taskID string) error {
	_, err := cloudkit.PollBackoff(ctx, cloudkit.PollConfig{
		MaxAttempts: 40,
		InitialWait: 150 * time.Millisecond,
		MaxWait:     1200 * time.Millisecond,
		Factor:      1.5,
	}, func(pCtx context.Context, _ int) (bool, struct{}, error) {
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Status int `json:"status"`
			} `json:"data"`
		}
		if err := c.postAPI(pCtx, "/nd.bizuserres.s/v1/get_task_status", map[string]any{
			"taskId": taskID,
		}, &resp); err != nil {
			return false, struct{}{}, err
		}
		if !isBizSuccess(resp.Code, resp.Msg) {
			return false, struct{}{}, fmt.Errorf("查询光鸭任务 %s 状态失败: code=%d msg=%s", taskID, resp.Code, strings.TrimSpace(resp.Msg))
		}
		switch resp.Data.Status {
		case 2:
			return true, struct{}{}, nil
		case -1, 3:
			return false, struct{}{}, fmt.Errorf("光鸭异步任务 %s 执行失败 (status=%d)", taskID, resp.Data.Status)
		default:
			return false, struct{}{}, nil
		}
	})
	if errors.Is(err, cloudkit.ErrPollTimeout) {
		return fmt.Errorf("光鸭异步任务 %s 超时", taskID)
	}
	return err
}

// ResolveDirectLink 实现 domain.CloudLinkResolver，通过 /nd.bizuserres.s/v1/get_res_download_url 签发 302 播放直链。
// 内置按代际隔离的 singleflight 并发折叠、签名 URL 真实过期时间解析，以及写回 linkCache 的 cacheGen/credGen 代际校验。
func (c *Client) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fileID := strings.TrimSpace(req.RemoteFileID)
	var fileSize int64
	var fileName string
	if fileID == "" && strings.TrimSpace(req.CloudPath) != "" {
		it, err := c.GetItemStrict(ctx, req.CloudPath)
		if err != nil {
			return nil, err
		}
		if it.IsDir {
			return nil, errors.New("目标为目录，无法签发下载直链")
		}
		fileID = it.FileID
		fileSize = it.Size
		fileName = it.Name
	}
	if fileID == "" {
		return nil, errors.New("缺少光鸭云盘文件 ID，无法解析直链")
	}

	if !req.ForceRefresh {
		now := c.now()
		curCredGen := c.credGen.Load()
		c.cacheMu.RLock()
		ent, ok := c.linkCache[fileID]
		c.cacheMu.RUnlock()
		if ok && ent.link != nil && ent.credGen == curCredGen && now.Before(ent.expiresAt) {
			cp := *ent.link
			cp.FromCache = true
			return &cp, nil
		}
		if ok && (ent.credGen != curCredGen || !now.Before(ent.expiresAt)) {
			c.cacheMu.Lock()
			if cur, exists := c.linkCache[fileID]; exists && (cur.credGen != c.credGen.Load() || !now.Before(cur.expiresAt)) {
				delete(c.linkCache, fileID)
			}
			c.cacheMu.Unlock()
		}
	}

	_, startCredGen := c.snapshotCredentialWithGen()
	startCacheGen := c.cacheGen.Load()
	flightKey := fmt.Sprintf("%d:%d:%s", startCredGen, startCacheGen, fileID)
	if req.ForceRefresh {
		flightKey += ":force"
	}

	c.linkFlightMu.Lock()
	if !req.ForceRefresh {
		now := c.now()
		curCredGen := c.credGen.Load()
		c.cacheMu.RLock()
		ent, ok := c.linkCache[fileID]
		c.cacheMu.RUnlock()
		if ok && ent.link != nil && ent.credGen == curCredGen && now.Before(ent.expiresAt) {
			c.linkFlightMu.Unlock()
			cp := *ent.link
			cp.FromCache = true
			return &cp, nil
		}
	}
	if fl, exists := c.linkFlights[flightKey]; exists {
		c.linkFlightMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-fl.done:
			if fl.err != nil {
				return nil, fl.err
			}
			cp := *fl.link
			return &cp, nil
		}
	}
	fl := &linkFlight{done: make(chan struct{})}
	c.linkFlights[flightKey] = fl
	c.linkFlightMu.Unlock()

	go func(fs int64, fn string) {
		defer func() {
			c.linkFlightMu.Lock()
			if c.linkFlights[flightKey] == fl {
				delete(c.linkFlights, flightKey)
			}
			close(fl.done)
			c.linkFlightMu.Unlock()
		}()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()

		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				SignedURL   string `json:"signedURL"`
				DownloadURL string `json:"downloadUrl"`
			} `json:"data"`
		}
		if err := c.postAPI(fetchCtx, "/nd.bizuserres.s/v1/get_res_download_url", map[string]any{
			"fileId": fileID,
		}, &resp); err != nil {
			fl.err = err
			return
		}
		var dlURL string
		if resp.Code == 254 {
			// 非 VIP Web 大文件受限（code=254）时自动通过 get_file_detail 取 gcid 降级签发 VOD 播放直链
			if vodURL, vodErr := c.resolveVodFallbackURL(fetchCtx, fileID); vodErr == nil && vodURL != "" {
				dlURL = vodURL
			} else {
				fl.err = fmt.Errorf("签发光鸭直链失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
				return
			}
		} else {
			if !isBizSuccess(resp.Code, resp.Msg) {
				fl.err = fmt.Errorf("签发光鸭直链失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
				return
			}
			dlURL = firstNonEmpty(resp.Data.SignedURL, resp.Data.DownloadURL)
		}
		if dlURL == "" {
			fl.err = errors.New("光鸭直链接口返回空下载地址")
			return
		}
		if !c.allowAnyHost {
			if u, uerr := url.Parse(dlURL); uerr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				fl.err = errors.New("光鸭直链地址格式无效")
				return
			}
		}

		if fs == 0 || fn == "" {
			if cached, ok := c.LookupCachedItemByID(fileID); ok {
				if fs == 0 {
					fs = cached.Size
				}
				if fn == "" {
					fn = cached.Name
				}
			}
		}
		now := time.Now()
		expiresAt := inferDirectLinkExpiry(dlURL, now, defaultLinkCacheTTL)
		link := &domain.CloudDirectLink{
			URL:        dlURL,
			FileSize:   fs,
			FileName:   fn,
			ExpiresAt:  expiresAt,
			Channel:    "guangya_api",
			FromCache:  false,
			ResolvedAt: now,
		}

		if expiresAt.After(now) {
			c.cacheMu.Lock()
			if c.credGen.Load() == startCredGen && c.cacheGen.Load() == startCacheGen {
				if c.linkCacheMaxEntries > 0 && len(c.linkCache) >= c.linkCacheMaxEntries {
					for k, ent := range c.linkCache {
						if ent.credGen != startCredGen || !now.Before(ent.expiresAt) {
							delete(c.linkCache, k)
						}
					}
					for len(c.linkCache) >= c.linkCacheMaxEntries {
						var oldestKey string
						var oldestExp time.Time
						for k, ent := range c.linkCache {
							if oldestKey == "" || ent.expiresAt.Before(oldestExp) {
								oldestKey = k
								oldestExp = ent.expiresAt
							}
						}
						if oldestKey == "" {
							break
						}
						delete(c.linkCache, oldestKey)
					}
				}
				c.linkCache[fileID] = linkCacheEntry{link: link, credGen: startCredGen, expiresAt: expiresAt}
			}
			c.cacheMu.Unlock()
		}
		fl.link = link
	}(fileSize, fileName)

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-fl.done:
		if fl.err != nil {
			return nil, fl.err
		}
		cp := *fl.link
		return &cp, nil
	}
}

func inferDirectLinkExpiry(rawURL string, now time.Time, maxTTL time.Duration) time.Time {
	return cloudkit.InferSignedURLExpiry(rawURL, now, maxTTL, maxTTL)
}

// PrewarmDirectLink 预热直链缓存，忽略非致命错误。
func (c *Client) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	req.IsPrewarm = true
	_, err := c.ResolveDirectLink(ctx, req)
	return err
}

// GuardState 返回光鸭风控护盾状态（光鸭不套用 115 专属冷却门禁）。
func (c *Client) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (c *Client) isRootFileID(id string) bool {
	s := strings.TrimSpace(id)
	if s == "" || s == "/" || s == "0" || strings.EqualFold(s, "root") {
		return true
	}
	if rootID := strings.TrimSpace(c.SnapshotCredential().RootID); rootID != "" && s == rootID {
		return true
	}
	return false
}

func isBizSuccess(code int, msg string) bool {
	if code != 0 {
		return false
	}
	return isSuccessMsg(msg)
}

func isSuccessMsg(msg string) bool {
	m := strings.TrimSpace(msg)
	return m == "" || strings.EqualFold(m, "success") || strings.EqualFold(m, "ok") || m == "成功"
}

func normalizeCloudPath(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if s == "" || s == "." {
		return "/"
	}
	p := stdpath.Clean("/" + strings.TrimLeft(s, "/"))
	if p == "." || p == "" {
		return "/"
	}
	return p
}

func joinCloudPath(dir, name string) string {
	base := normalizeCloudPath(dir)
	cleanName := strings.Trim(strings.TrimSpace(name), "/")
	if cleanName == "" {
		return base
	}
	if base == "/" {
		return "/" + cleanName
	}
	return base + "/" + cleanName
}

func normalizeDeviceID(v string) string {
	v = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(v), "-", ""))
	if len(v) != 32 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return ""
		}
	}
	return v
}

func randomDeviceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0123456789abcdef0123456789abcdef"
	}
	return hex.EncodeToString(b[:])
}

func unixOrZero(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	if v > 1e12 {
		return time.UnixMilli(v)
	}
	return time.Unix(v, 0)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func cleanNonEmptyIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func truncateResp(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 240 {
		return s[:240] + "..."
	}
	return s
}
