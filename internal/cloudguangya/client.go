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
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	parentID   string
	parentPath string
	items      []FileItem
	expiresAt  time.Time
}

type linkCacheEntry struct {
	link      *domain.CloudDirectLink
	expiresAt time.Time
}

type refreshFlight struct {
	done chan struct{}
	cred Credential
	err  error
}

// Client 是光鸭云盘纯 Go 原生 L2 客户端，并发安全实现文件管理、双路秒传、OSS 上传、扫码授权、离线下载与 302 直链。
type Client struct {
	accountBaseURL     string
	apiBaseURL         string
	httpClient         *http.Client
	uploadHTTPClient   *http.Client
	logger             *slog.Logger
	allowAnyHost       bool
	rateInterval       time.Duration
	downURLInterval    time.Duration
	onCredentialUpdate func(cred Credential)

	credMu sync.RWMutex
	cred   Credential

	refreshMu     sync.Mutex
	refreshFlight *refreshFlight

	rateMu      sync.Mutex
	endpointTs  map[string]time.Time

	cacheGen    atomic.Uint64
	cacheMu     sync.RWMutex
	dirCache    map[string]dirCacheEntry // normPath -> items
	idIndex     map[string]FileItem      // fileID -> FileItem
	linkCache   map[string]linkCacheEntry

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
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	uhc := cfg.UploadHTTPClient
	if uhc == nil {
		uhc = &http.Client{Timeout: 10 * time.Minute}
	}
	ri := cfg.RateInterval
	if ri < 0 {
		ri = 0
	} else if ri == 0 && !cfg.AllowAnyHost {
		ri = defaultAPIRateInterval
	}
	return &Client{
		accountBaseURL:     accURL,
		apiBaseURL:         apiURL,
		httpClient:         hc,
		uploadHTTPClient:   uhc,
		logger:             cfg.Logger,
		allowAnyHost:       cfg.AllowAnyHost,
		rateInterval:       ri,
		downURLInterval:    ri,
		onCredentialUpdate: cfg.OnCredentialUpdate,
		endpointTs:         make(map[string]time.Time),
		dirCache:           make(map[string]dirCacheEntry),
		idIndex:            make(map[string]FileItem),
		linkCache:          make(map[string]linkCacheEntry),
		qrSessions:         make(map[string]*qrSessionState),
	}
}

// SyncCredential 线程安全同步最新凭据，凭据变化时递增缓存代际并清空旧目录/直链缓存。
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
		c.cred.RootID != cred.RootID
	c.cred = cred
	c.credMu.Unlock()

	if changed {
		c.InvalidateCache()
	}
}

// SnapshotCredential 返回当前凭据只读副本。
func (c *Client) SnapshotCredential() Credential {
	if c == nil {
		return Credential{}
	}
	c.credMu.RLock()
	defer c.credMu.RUnlock()
	return c.cred
}

// HasAuth 返回是否已配置光鸭云盘凭据。
func (c *Client) HasAuth() bool {
	return c.SnapshotCredential().HasAuth()
}

// InvalidateCache 递增代际并清空全部目录、节点索引与直链缓存。
func (c *Client) InvalidateCache() {
	if c == nil {
		return
	}
	c.cacheGen.Add(1)
	c.cacheMu.Lock()
	c.dirCache = make(map[string]dirCacheEntry)
	c.idIndex = make(map[string]FileItem)
	c.linkCache = make(map[string]linkCacheEntry)
	c.cacheMu.Unlock()
}

func (c *Client) invalidatePathPrefix(cloudPath string) {
	if c == nil {
		return
	}
	norm := normalizeCloudPath(cloudPath)
	parent := normalizeCloudPath(stdpath.Dir(norm))
	c.cacheGen.Add(1)
	c.cacheMu.Lock()
	for k, ent := range c.dirCache {
		ep := ent.parentPath
		if ep == "" {
			ep = k
		}
		if ep == norm || ep == parent || strings.HasPrefix(ep, norm+"/") {
			delete(c.dirCache, k)
		}
	}
	for id, it := range c.idIndex {
		if it.Path == norm || strings.HasPrefix(it.Path, norm+"/") {
			delete(c.idIndex, id)
			delete(c.linkCache, id)
		}
	}
	c.cacheMu.Unlock()
}

// SetRateLimits 动态更新光鸭云盘目录浏览（apiQPS）与直链签发（downURLQPS）速率上限（线程安全，热生效）。
func (c *Client) SetRateLimits(apiQPS, downURLQPS float64) {
	if c == nil {
		return
	}
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	if apiQPS > 0 {
		if apiQPS < 0.5 {
			apiQPS = 0.5
		}
		if apiQPS > 10 {
			apiQPS = 10
		}
		c.rateInterval = time.Duration(float64(time.Second) / apiQPS)
	}
	if downURLQPS > 0 {
		if downURLQPS < 0.5 {
			downURLQPS = 0.5
		}
		if downURLQPS > 10 {
			downURLQPS = 10
		}
		c.downURLInterval = time.Duration(float64(time.Second) / downURLQPS)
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

func (c *Client) waitEndpointRate(ctx context.Context, endpoint string) error {
	for {
		c.rateMu.Lock()
		interval := c.rateInterval
		if strings.Contains(endpoint, "get_res_download_url") {
			interval = c.downURLInterval
		}
		if interval <= 0 {
			c.rateMu.Unlock()
			return nil
		}
		last := c.endpointTs[endpoint]
		now := time.Now()
		wait := time.Duration(0)
		if !last.IsZero() {
			if next := last.Add(interval); next.After(now) {
				wait = next.Sub(now)
			}
		}
		if wait <= 0 {
			c.endpointTs[endpoint] = now
			c.rateMu.Unlock()
			return nil
		}
		c.rateMu.Unlock()

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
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

func (c *Client) ensureAccessToken(ctx context.Context) (Credential, error) {
	cred := c.SnapshotCredential()
	if !cred.HasAuth() {
		return Credential{}, ErrNotConfigured
	}
	if cred.AccessToken != "" {
		return cred, nil
	}
	return c.refreshAccessToken(ctx, cred.RefreshToken)
}

// refreshAccessToken 使用 singleflight 合并并发 401/403 令牌刷新请求，成功即持久化回写。
func (c *Client) refreshAccessToken(ctx context.Context, failedToken string) (Credential, error) {
	c.refreshMu.Lock()
	if cur := c.SnapshotCredential(); cur.AccessToken != "" && cur.AccessToken != failedToken {
		c.refreshMu.Unlock()
		return cur, nil
	}
	if c.refreshFlight != nil {
		fl := c.refreshFlight
		c.refreshMu.Unlock()
		select {
		case <-ctx.Done():
			return Credential{}, ctx.Err()
		case <-fl.done:
			return fl.cred, fl.err
		}
	}
	fl := &refreshFlight{done: make(chan struct{})}
	c.refreshFlight = fl
	c.refreshMu.Unlock()

	defer func() {
		c.refreshMu.Lock()
		c.refreshFlight = nil
		close(fl.done)
		c.refreshMu.Unlock()
	}()

	cred := c.SnapshotCredential()
	if strings.TrimSpace(cred.RefreshToken) == "" {
		fl.err = ErrAuthExpired
		return Credential{}, fl.err
	}

	var tokenOut struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		Sub              string `json:"sub"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	status, rawResp, err := c.accountRequest(ctx, http.MethodPost, "/v1/auth/token", cred, map[string]any{
		"client_id":     cred.EffectiveClientID(),
		"grant_type":    "refresh_token",
		"refresh_token": cred.RefreshToken,
	}, &tokenOut)
	if err != nil {
		fl.err = fmt.Errorf("刷新光鸭云盘令牌失败: %w", err)
		return Credential{}, fl.err
	}
	if status < 200 || status >= 300 || tokenOut.Error != "" || strings.TrimSpace(tokenOut.AccessToken) == "" {
		msg := firstNonEmpty(tokenOut.ErrorDescription, tokenOut.Error, strings.TrimSpace(string(rawResp)))
		if status == http.StatusUnauthorized || status == http.StatusBadRequest || strings.Contains(strings.ToLower(msg), "invalid_grant") {
			fl.err = fmt.Errorf("%w: %s", ErrAuthExpired, msg)
		} else {
			fl.err = fmt.Errorf("刷新光鸭云盘令牌失败 (HTTP %d): %s", status, msg)
		}
		return Credential{}, fl.err
	}

	cred.AccessToken = strings.TrimSpace(tokenOut.AccessToken)
	if rt := strings.TrimSpace(tokenOut.RefreshToken); rt != "" {
		cred.RefreshToken = rt
	}
	if sub := strings.TrimSpace(tokenOut.Sub); sub != "" && cred.UserID == "" {
		cred.UserID = sub
	}
	cred.UpdatedAt = time.Now().Unix()

	c.credMu.Lock()
	c.cred = cred
	c.credMu.Unlock()

	if c.onCredentialUpdate != nil {
		c.onCredentialUpdate(cred)
	}
	fl.cred = cred
	return cred, nil
}

func (c *Client) postAPI(ctx context.Context, reqPath string, body any, out any) error {
	return c.postAPIWithCred(ctx, reqPath, body, out, nil)
}

func (c *Client) postAPIWithCred(ctx context.Context, reqPath string, body any, out any, override *Credential) error {
	var cred Credential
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
		cred, err = c.ensureAccessToken(ctx)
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
		refreshed, rerr := c.refreshAccessToken(ctx, cred.AccessToken)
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
	if status < 200 || status >= 300 {
		return fmt.Errorf("光鸭 API %s 请求失败 (HTTP %d): %s", reqPath, status, truncateResp(rawResp))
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

// Quota 获取光鸭云盘空间配额信息。
func (c *Client) Quota(ctx context.Context) (*QuotaInfo, error) {
	return c.fetchQuota(ctx, nil)
}

// TestConnection 校验当前或指定临时凭据连通性并返回空间配额。
func (c *Client) TestConnection(ctx context.Context, override *Credential) (*QuotaInfo, error) {
	return c.fetchQuota(ctx, override)
}

func (c *Client) fetchQuota(ctx context.Context, override *Credential) (*QuotaInfo, error) {
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TotalSpaceSize int64 `json:"totalSpaceSize"`
			UsedSpaceSize  int64 `json:"usedSpaceSize"`
		} `json:"data"`
	}
	if err := c.postAPIWithCred(ctx, "/nd.bizassets.s/v1/get_assets", nil, &resp, override); err != nil {
		return nil, err
	}
	if !isSuccessMsg(resp.Msg) {
		return nil, fmt.Errorf("查询光鸭空间失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	cred := c.SnapshotCredential()
	if override != nil {
		cred = *override
	}
	free := resp.Data.TotalSpaceSize - resp.Data.UsedSpaceSize
	if free < 0 {
		free = 0
	}
	return &QuotaInfo{
		TotalBytes: resp.Data.TotalSpaceSize,
		UsedBytes:  resp.Data.UsedSpaceSize,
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

// ListDir 列举指定目录 ID 下的全部子项（自动分页并写入 TTL 缓存与 ID 索引）。
// 当 parentID 为空且 parentPath 非根目录时，先严格解析目标目录 FileID，杜绝拿根目录结果污染非根路径缓存。
func (c *Client) ListDir(ctx context.Context, parentID, parentPath string) ([]FileItem, error) {
	normPath := normalizeCloudPath(parentPath)
	pid := strings.TrimSpace(parentID)
	if pid == "" && normPath != "/" {
		item, err := c.GetItemStrict(ctx, normPath)
		if err != nil {
			return nil, err
		}
		if item == nil || !item.IsDir {
			return nil, fmt.Errorf("光鸭云盘目标不是有效目录: %s", normPath)
		}
		pid = strings.TrimSpace(item.FileID)
		if pid == "" {
			return nil, fmt.Errorf("光鸭云盘目录缺少有效 file_id: %s", normPath)
		}
	}
	cacheKey := dirCacheKey(pid, normPath)
	if cached, ok := c.getCachedDir(cacheKey, normPath); ok {
		return cached, nil
	}

	gen := c.cacheGen.Load()
	const maxPages = 1000
	items := make([]FileItem, 0, defaultPageSize)
	for page := 0; page < maxPages; page++ {
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Total int `json:"total"`
				List  []struct {
					FileID   string `json:"fileId"`
					ParentID string `json:"parentId"`
					FileName string `json:"fileName"`
					FileSize int64  `json:"fileSize"`
					ResType  int    `json:"resType"`
					CTime    int64  `json:"ctime"`
					UTime    int64  `json:"utime"`
				} `json:"list"`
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
		if !isSuccessMsg(resp.Msg) {
			return nil, fmt.Errorf("列举光鸭目录失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
		}
		for _, raw := range resp.Data.List {
			childPath := joinCloudPath(normPath, raw.FileName)
			items = append(items, FileItem{
				FileID:     strings.TrimSpace(raw.FileID),
				ParentID:   firstNonEmpty(strings.TrimSpace(raw.ParentID), pid),
				Name:       raw.FileName,
				Path:       childPath,
				IsDir:      raw.ResType == 2,
				Size:       raw.FileSize,
				ModifiedAt: unixOrZero(raw.UTime),
				CreatedAt:  unixOrZero(raw.CTime),
			})
		}
		if len(resp.Data.List) < defaultPageSize {
			break
		}
		if resp.Data.Total > 0 && len(items) >= resp.Data.Total {
			break
		}
	}

	c.putCachedDir(cacheKey, pid, normPath, items, gen)
	return append([]FileItem(nil), items...), nil
}

func (c *Client) getCachedDir(cacheKey, expectedPath string) ([]FileItem, bool) {
	c.cacheMu.RLock()
	ent, ok := c.dirCache[cacheKey]
	c.cacheMu.RUnlock()
	if !ok || time.Now().After(ent.expiresAt) {
		return nil, false
	}
	if expectedPath != "" && ent.parentPath != "" && ent.parentPath != expectedPath {
		return nil, false
	}
	return append([]FileItem(nil), ent.items...), true
}

func (c *Client) putCachedDir(cacheKey, parentID, normPath string, items []FileItem, expectedGen uint64) {
	if c.cacheGen.Load() != expectedGen {
		return
	}
	cp := append([]FileItem(nil), items...)
	c.cacheMu.Lock()
	if c.cacheGen.Load() == expectedGen {
		c.dirCache[cacheKey] = dirCacheEntry{
			parentID:   parentID,
			parentPath: normPath,
			items:      cp,
			expiresAt:  time.Now().Add(defaultDirCacheTTL),
		}
		for _, it := range cp {
			if it.FileID != "" {
				c.idIndex[it.FileID] = it
			}
		}
	}
	c.cacheMu.Unlock()
}

// LookupCachedItemByID 从本地内存索引反查节点元数据。
func (c *Client) LookupCachedItemByID(fileID string) (*FileItem, bool) {
	if c == nil || strings.TrimSpace(fileID) == "" {
		return nil, false
	}
	c.cacheMu.RLock()
	it, ok := c.idIndex[strings.TrimSpace(fileID)]
	c.cacheMu.RUnlock()
	if !ok {
		return nil, false
	}
	cp := it
	return &cp, true
}

// GetItemStrict 按绝对云端路径逐级严格查找文件或目录，不存在返回 ErrNotFound。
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
		entries, err := c.ListDir(ctx, curID, curPath)
		if err != nil {
			return nil, err
		}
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
			if it.IsDir && it.Name == seg {
				cp := it
				found = &cp
				break
			}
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
			c.invalidatePathPrefix(curPath)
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
		"parentId": parentID,
		"dirName":  name,
	}, &resp); err != nil {
		return nil, err
	}
	if !isSuccessMsg(resp.Msg) {
		return nil, fmt.Errorf("创建光鸭目录 %q 失败: %s", name, strings.TrimSpace(resp.Msg))
	}
	c.invalidatePathPrefix(parentPath)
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

// Rename 重命名云端文件或目录。
func (c *Client) Rename(ctx context.Context, fileID, newName string) error {
	fid := strings.TrimSpace(fileID)
	name := strings.TrimSpace(newName)
	if fid == "" || name == "" {
		return errors.New("重命名参数 file_id 或 new_name 不能为空")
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
	if !isSuccessMsg(resp.Msg) {
		return fmt.Errorf("光鸭重命名失败: %s", strings.TrimSpace(resp.Msg))
	}
	c.InvalidateCache()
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
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/move_file", map[string]any{
		"fileIds":  cleanIDs,
		"parentId": strings.TrimSpace(targetParentID),
	}, &resp); err != nil {
		return err
	}
	if !isSuccessMsg(resp.Msg) {
		return fmt.Errorf("光鸭移动失败: %s", strings.TrimSpace(resp.Msg))
	}
	if taskID := strings.TrimSpace(resp.Data.TaskID); taskID != "" {
		if err := c.waitTaskDone(ctx, taskID); err != nil {
			return err
		}
	}
	c.InvalidateCache()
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
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/copy_file", map[string]any{
		"fileIds":  cleanIDs,
		"parentId": strings.TrimSpace(targetParentID),
	}, &resp); err != nil {
		return err
	}
	if !isSuccessMsg(resp.Msg) {
		return fmt.Errorf("光鸭复制失败: %s", strings.TrimSpace(resp.Msg))
	}
	if taskID := strings.TrimSpace(resp.Data.TaskID); taskID != "" {
		if err := c.waitTaskDone(ctx, taskID); err != nil {
			return err
		}
	}
	c.InvalidateCache()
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
	if !isSuccessMsg(resp.Msg) {
		return fmt.Errorf("光鸭删除失败: %s", strings.TrimSpace(resp.Msg))
	}
	if taskID := strings.TrimSpace(resp.Data.TaskID); taskID != "" {
		if err := c.waitTaskDone(ctx, taskID); err != nil {
			return err
		}
	}
	c.InvalidateCache()
	return nil
}

func (c *Client) waitTaskDone(ctx context.Context, taskID string) error {
	const (
		maxTry   = 40
		interval = 300 * time.Millisecond
	)
	for i := 0; i < maxTry; i++ {
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Status int `json:"status"`
			} `json:"data"`
		}
		if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/get_task_status", map[string]any{
			"taskId": taskID,
		}, &resp); err != nil {
			return err
		}
		if !isSuccessMsg(resp.Msg) {
			return fmt.Errorf("查询光鸭任务 %s 状态失败: %s", taskID, strings.TrimSpace(resp.Msg))
		}
		switch resp.Data.Status {
		case 2:
			return nil
		case -1, 3:
			return fmt.Errorf("光鸭异步任务 %s 执行失败 (status=%d)", taskID, resp.Data.Status)
		}
		if i == maxTry-1 {
			break
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("光鸭异步任务 %s 超时", taskID)
}

// ResolveDirectLink 实现 domain.CloudLinkResolver，通过 /nd.bizuserres.s/v1/get_res_download_url 签发 302 播放直链。
func (c *Client) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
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
		c.cacheMu.RLock()
		ent, ok := c.linkCache[fileID]
		c.cacheMu.RUnlock()
		if ok && ent.link != nil && time.Now().Before(ent.expiresAt) {
			cp := *ent.link
			cp.FromCache = true
			return &cp, nil
		}
	}

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			SignedURL   string `json:"signedURL"`
			DownloadURL string `json:"downloadUrl"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/get_res_download_url", map[string]any{
		"fileId": fileID,
	}, &resp); err != nil {
		return nil, err
	}
	if !isSuccessMsg(resp.Msg) {
		return nil, fmt.Errorf("签发光鸭直链失败: %s", strings.TrimSpace(resp.Msg))
	}
	dlURL := firstNonEmpty(resp.Data.SignedURL, resp.Data.DownloadURL)
	if dlURL == "" {
		return nil, errors.New("光鸭直链接口返回空下载地址")
	}
	if !c.allowAnyHost {
		if u, uerr := url.Parse(dlURL); uerr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, errors.New("光鸭直链地址格式无效")
		}
	}

	if fileSize == 0 || fileName == "" {
		if cached, ok := c.LookupCachedItemByID(fileID); ok {
			if fileSize == 0 {
				fileSize = cached.Size
			}
			if fileName == "" {
				fileName = cached.Name
			}
		}
	}
	now := time.Now()
	expiresAt := now.Add(defaultLinkCacheTTL)
	link := &domain.CloudDirectLink{
		URL:        dlURL,
		FileSize:   fileSize,
		FileName:   fileName,
		ExpiresAt:  expiresAt,
		Channel:    "guangya_api",
		FromCache:  false,
		ResolvedAt: now,
	}

	c.cacheMu.Lock()
	c.linkCache[fileID] = linkCacheEntry{link: link, expiresAt: expiresAt}
	c.cacheMu.Unlock()

	cp := *link
	return &cp, nil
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
	if s == "" || s == "/" || s == "0" {
		return true
	}
	if rootID := strings.TrimSpace(c.SnapshotCredential().RootID); rootID != "" && s == rootID {
		return true
	}
	return false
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
