package mediaserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var _ MediaLibraryRefresher = (*EmbyJellyfinClient)(nil)

// EmbyJellyfinClient 统一实现 Emby 4.10 与 Jellyfin 媒体服务器客户端（自动适配 /emby 前缀与全鉴权头）。
type EmbyJellyfinClient struct {
	cfg        ServerConfig
	baseURL    string
	apiPrefix  string // Emby 使用 "/emby"，Jellyfin 使用 ""
	httpClient *http.Client

	mu          sync.RWMutex
	userID      string
	userPolicy  map[string]any
	libCache    []Library
	libCachedAt time.Time
}

// NewEmbyClient 创建 Emby 4.10 客户端。
func NewEmbyClient(cfg ServerConfig) *EmbyJellyfinClient {
	cfg.Type = ServerTypeEmby
	return newEmbyJellyfinClient(cfg, "/emby")
}

// NewJellyfinClient 创建 Jellyfin 客户端。
func NewJellyfinClient(cfg ServerConfig) *EmbyJellyfinClient {
	cfg.Type = ServerTypeJellyfin
	return newEmbyJellyfinClient(cfg, "")
}

func newEmbyJellyfinClient(cfg ServerConfig, prefix string) *EmbyJellyfinClient {
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	baseURL := standardizeBaseURL(cfg.Host)
	// 若用户在 Emby Host 末尾已填写 `/emby`（如 `http://192.168.1.10:8096/emby`），自动去重防止拼出 `/emby/emby/...` 返回 404
	if prefix != "" && len(baseURL) >= len(prefix) && strings.EqualFold(baseURL[len(baseURL)-len(prefix):], prefix) {
		baseURL = strings.TrimRight(baseURL[:len(baseURL)-len(prefix)], "/")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	return &EmbyJellyfinClient{
		cfg:       cfg,
		baseURL:   baseURL,
		apiPrefix: prefix,
		httpClient: &http.Client{
			Timeout:       timeout,
			Transport:     tr,
			CheckRedirect: mediaServerCheckRedirect,
		},
	}
}

func (c *EmbyJellyfinClient) Config() ServerConfig { return c.cfg }

func (c *EmbyJellyfinClient) endpoint(path string, query url.Values) string {
	u := c.baseURL + c.apiPrefix + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (c *EmbyJellyfinClient) applyAuthHeaders(req *http.Request) {
	if c.cfg.APIKey != "" {
		req.Header.Set("X-Emby-Token", c.cfg.APIKey)
	}
	if c.cfg.Type == ServerTypeJellyfin {
		authVal := `MediaBrowser Client="MoviePilot", Device="Server", DeviceId="mp-neo-go", Version="2.0"`
		if c.cfg.APIKey != "" {
			authVal += fmt.Sprintf(`, Token="%s"`, c.cfg.APIKey)
		}
		req.Header.Set("Authorization", authVal)
	}
}

func (c *EmbyJellyfinClient) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) (int, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path, query), bodyReader)
	if err != nil {
		return 0, err
	}
	c.applyAuthHeaders(req)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s HTTP %d", c.cfg.Type, path, resp.StatusCode)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// FetchImage 拉取 Emby / Jellyfin 条目图片（自动复用去重后的 apiPrefix 与认证头，
// 兼容 Jellyfin 无 /emby 前缀及 Emby Host 已含 /emby 后缀的场景）。
func (c *EmbyJellyfinClient) FetchImage(ctx context.Context, itemID, imgType string, maxWidth int) (body []byte, contentType string, statusCode int, err error) {
	return c.FetchImageWithTag(ctx, itemID, imgType, "", maxWidth)
}

// FetchImageWithTag 拉取 Emby / Jellyfin 条目图片并支持可选 tag 校验与 Backdrop/0 优先兼容回退。
func (c *EmbyJellyfinClient) FetchImageWithTag(ctx context.Context, itemID, imgType, tag string, maxWidth int) (body []byte, contentType string, statusCode int, err error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return nil, "", http.StatusBadRequest, err
	}
	safeTag, err := SanitizeImageTag(tag)
	if err != nil {
		return nil, "", http.StatusBadRequest, err
	}
	trimmedType := strings.TrimSpace(imgType)
	if trimmedType == "" {
		trimmedType = "Primary"
	}
	switch trimmedType {
	case "Primary", "Backdrop", "Thumb", "Banner", "Logo":
		imgType = trimmedType
	default:
		return nil, "", http.StatusBadRequest, fmt.Errorf("%s unsupported image type", c.cfg.Type)
	}
	if maxWidth <= 0 {
		maxWidth = 400
	}
	q := url.Values{}
	q.Set("maxWidth", strconv.Itoa(maxWidth))
	q.Set("quality", "88")
	if safeTag != "" {
		q.Set("tag", safeTag)
	}

	paths := []string{"/Items/" + safeID + "/Images/" + imgType}
	if imgType == "Backdrop" {
		// Emby/Jellyfin 标准多图索引端点优先走 Backdrop/0，若上游仅实现无索引路径则返回 404 时平滑回退
		paths = []string{
			"/Items/" + safeID + "/Images/Backdrop/0",
			"/Items/" + safeID + "/Images/Backdrop",
		}
	}

	var (
		lastBody []byte
		lastCT   string
		lastCode int
		lastErr  error
	)
	for idx, relPath := range paths {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(relPath, q), nil)
		if rerr != nil {
			return nil, "", 0, fmt.Errorf("%s image request build failed", c.cfg.Type)
		}
		c.applyAuthHeaders(req)

		resp, derr := c.httpClient.Do(req)
		if derr != nil {
			return nil, "", 0, fmt.Errorf("%s image request failed", c.cfg.Type)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, "", resp.StatusCode, fmt.Errorf("%s image read failed", c.cfg.Type)
		}
		rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if resp.StatusCode == http.StatusNotFound && idx+1 < len(paths) {
			lastBody, lastCT, lastCode, lastErr = data, rawCT, resp.StatusCode, fmt.Errorf("%s image HTTP %d", c.cfg.Type, resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return data, rawCT, resp.StatusCode, fmt.Errorf("%s image HTTP %d", c.cfg.Type, resp.StatusCode)
		}
		safeCT, ok := sanitizeSafeImageContentType(rawCT)
		if !ok {
			return nil, rawCT, http.StatusBadGateway, fmt.Errorf("%s upstream non-image content type", c.cfg.Type)
		}
		return data, safeCT, resp.StatusCode, nil
	}
	return lastBody, lastCT, lastCode, lastErr
}

// FetchRawImageWithOptions 拉取 Emby/Jellyfin 条目原始位图图片字节，严格执行：
//   - 条目 ID / tag 安全字符校验；
//   - type 白名单仅允许 Primary | Backdrop | Thumb（默认 Primary）；
//   - maxWidth==0 表示原图不缩放，正数须 <= 4096；
//   - 字节上限严格限流（默认 8 MiB，io.LimitReader(body, maxBytes+1) 超限即报错，绝不静默截断）；
//   - 实际魔数 + 上游 Content-Type 双重白名单一致性校验（仅放行 JPEG/PNG/WebP/GIF，拒绝 SVG/HTML/XML）。
func (c *EmbyJellyfinClient) FetchRawImageWithOptions(ctx context.Context, itemID, imgType, tag string, maxWidth int, maxBytes int64) (body []byte, contentType string, statusCode int, err error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return nil, "", http.StatusBadRequest, err
	}
	safeTag, err := SanitizeImageTag(tag)
	if err != nil {
		return nil, "", http.StatusBadRequest, err
	}
	normType := "Primary"
	if trimmedType := strings.TrimSpace(imgType); trimmedType != "" {
		switch strings.ToLower(trimmedType) {
		case "primary":
			normType = "Primary"
		case "backdrop":
			normType = "Backdrop"
		case "thumb":
			normType = "Thumb"
		default:
			return nil, "", http.StatusBadRequest, fmt.Errorf("%w: 不支持的图片类型", ErrInvalidQueryParam)
		}
	}
	if maxWidth < 0 || maxWidth > MaxImageWidth {
		return nil, "", http.StatusBadRequest, fmt.Errorf("%w: max_width 须在 0..%d 之间", ErrInvalidQueryParam, MaxImageWidth)
	}
	if maxBytes <= 0 {
		maxBytes = MaxItemImageBytes
	}

	q := url.Values{}
	if maxWidth > 0 {
		q.Set("maxWidth", strconv.Itoa(maxWidth))
		q.Set("quality", "90")
	}
	if safeTag != "" {
		q.Set("tag", safeTag)
	}

	paths := []string{"/Items/" + safeID + "/Images/" + normType}
	if normType == "Backdrop" {
		paths = []string{
			"/Items/" + safeID + "/Images/Backdrop/0",
			"/Items/" + safeID + "/Images/Backdrop",
		}
	}

	var (
		lastCode int
		lastErr  error
	)
	for idx, relPath := range paths {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(relPath, q), nil)
		if rerr != nil {
			return nil, "", 0, fmt.Errorf("%s image request build failed", c.cfg.Type)
		}
		c.applyAuthHeaders(req)

		resp, derr := c.httpClient.Do(req)
		if derr != nil {
			return nil, "", 0, fmt.Errorf("%s image request failed", c.cfg.Type)
		}
		if resp.StatusCode == http.StatusNotFound && idx+1 < len(paths) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			lastCode = resp.StatusCode
			lastErr = fmt.Errorf("%s image HTTP %d", c.cfg.Type, resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, "", resp.StatusCode, fmt.Errorf("%s image HTTP %d", c.cfg.Type, resp.StatusCode)
		}
		if resp.ContentLength > maxBytes {
			resp.Body.Close()
			return nil, "", http.StatusBadGateway, ErrImageTooLarge
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if readErr != nil {
			return nil, "", http.StatusBadGateway, fmt.Errorf("%s image read failed", c.cfg.Type)
		}
		if int64(len(data)) > maxBytes {
			return nil, "", http.StatusBadGateway, ErrImageTooLarge
		}
		safeCT, verr := ValidateRasterImage(data, resp.Header.Get("Content-Type"), true)
		if verr != nil {
			return nil, "", http.StatusBadGateway, verr
		}
		return data, safeCT, http.StatusOK, nil
	}
	return nil, "", lastCode, lastErr
}

// SetLibraryPrimaryImage 向 Emby/Jellyfin 上传指定媒体库的主封面图片（POST /Items/{libraryId}/Images/Primary）。
// 严格遵循 Emby/Jellyfin REST 契约：请求体为标准 Base64 编码字符串，Content-Type 为规范图片 MIME，复用管理员 API Key 鉴权头。
func (c *EmbyJellyfinClient) SetLibraryPrimaryImage(ctx context.Context, libraryID string, data []byte, contentType string) error {
	safeID, err := SanitizeItemID(libraryID)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: 图片内容为空", ErrUnsupportedImageType)
	}
	if int64(len(data)) > MaxLibraryPrimaryImageBytes {
		return ErrImageTooLarge
	}
	safeCT, err := ValidateRasterImage(data, contentType, true)
	if err != nil {
		return err
	}

	encoded := base64.StdEncoding.EncodeToString(data)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/Items/"+safeID+"/Images/Primary", nil), strings.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("%s set library primary image request build failed: %w", c.cfg.Type, err)
	}
	c.applyAuthHeaders(req)
	req.Header.Set("Content-Type", safeCT)

	cli := c.httpClient
	if c.cfg.RequestTimeout <= 0 && cli != nil && cli.Timeout < 30*time.Second {
		cli = &http.Client{
			Timeout:       30 * time.Second,
			Transport:     cli.Transport,
			CheckRedirect: cli.CheckRedirect,
		}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("%s set library primary image request failed: %w", c.cfg.Type, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := &UpstreamStatusError{
			ServerType: c.cfg.Type,
			Operation:  "set library primary image",
			StatusCode: resp.StatusCode,
		}
		if resp.StatusCode == http.StatusRequestEntityTooLarge {
			statusErr.Err = ErrImageTooLarge
		}
		return statusErr
	}
	return nil
}

func sanitizeSafeImageContentType(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "", false
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !strings.HasPrefix(mediaType, "image/") || mediaType == "image/svg+xml" {
		return "", false
	}
	return mediaType, true
}

func (c *EmbyJellyfinClient) ensureUserID(ctx context.Context) (string, error) {
	c.mu.RLock()
	uid := c.userID
	c.mu.RUnlock()
	if uid != "" {
		return uid, nil
	}
	users, err := c.ListUsers(ctx)
	if err != nil {
		return "", err
	}
	var (
		chosen       string
		chosenPolicy map[string]any
	)
	if c.cfg.Username != "" {
		for _, u := range users {
			if strings.EqualFold(u.Name, c.cfg.Username) {
				chosen = u.UserID
				chosenPolicy = u.Policy
				break
			}
		}
	}
	if chosen == "" {
		for _, u := range users {
			if u.IsAdmin {
				chosen = u.UserID
				chosenPolicy = u.Policy
				break
			}
		}
	}
	if chosen == "" && len(users) > 0 {
		chosen = users[0].UserID
		chosenPolicy = users[0].Policy
	}
	if chosen == "" {
		return "", fmt.Errorf("%s 未找到可用用户", c.cfg.Name)
	}
	c.mu.Lock()
	c.userID = chosen
	if chosenPolicy != nil {
		c.userPolicy = chosenPolicy
	}
	c.mu.Unlock()
	return chosen, nil
}

// getUserPolicy 优先通过 GET /Users/{uid} 读取目标用户最新 Policy，
// 在 API Key 权限受限或接口不支持（403/404）时优雅降级为 ListUsers 阶段缓存的 Policy。
func (c *EmbyJellyfinClient) getUserPolicy(ctx context.Context, uid string) map[string]any {
	if safeUID, err := SanitizeItemID(uid); err == nil {
		var raw struct {
			Policy map[string]any `json:"Policy"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+safeUID, nil, nil, &raw); err == nil && raw.Policy != nil {
			c.mu.Lock()
			c.userPolicy = raw.Policy
			c.mu.Unlock()
			return raw.Policy
		}
	}
	c.mu.RLock()
	policy := c.userPolicy
	c.mu.RUnlock()
	return policy
}

// extractEnabledFolderSet 从 Emby/Jellyfin 用户 Policy 提取受限可见媒体库白名单：
// 仅当 EnableAllFolders 显式为 false 且 EnabledFolders 非空时返回 (白名单集合, true)；
// 若未返回 Policy、EnableAllFolders 非 false 或 EnabledFolders 为空，则返回 (nil, false) 优雅降级不误杀真实媒体库。
func extractEnabledFolderSet(policy map[string]any) (map[string]struct{}, bool) {
	if len(policy) == 0 {
		return nil, false
	}
	var (
		hasEnableAll bool
		enableAll    bool
		rawFolders   any
	)
	for k, v := range policy {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "enableallfolders":
			if b, ok := v.(bool); ok {
				hasEnableAll = true
				enableAll = b
			}
		case "enabledfolders":
			rawFolders = v
		}
	}
	if !hasEnableAll || enableAll || rawFolders == nil {
		return nil, false
	}
	allowed := make(map[string]struct{})
	addID := func(raw string) {
		if norm := normalizeFolderID(raw); norm != "" {
			allowed[norm] = struct{}{}
		}
	}
	switch vals := rawFolders.(type) {
	case []string:
		for _, v := range vals {
			addID(v)
		}
	case []any:
		for _, v := range vals {
			if s, ok := v.(string); ok {
				addID(s)
			}
		}
	}
	if len(allowed) == 0 {
		return nil, false
	}
	return allowed, true
}

func (c *EmbyJellyfinClient) TestConnection(ctx context.Context) error {
	_, err := c.ensureUserID(ctx)
	return err
}

// GetStatistic 通过 Emby/Jellyfin 标准轻量接口 GET /Items/Counts 拉取电影、剧集与总集数统计。
func (c *EmbyJellyfinClient) GetStatistic(ctx context.Context) (Statistic, error) {
	var raw struct {
		MovieCount   int `json:"MovieCount"`
		SeriesCount  int `json:"SeriesCount"`
		EpisodeCount int `json:"EpisodeCount"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Items/Counts", nil, nil, &raw); err != nil {
		return Statistic{}, err
	}
	return Statistic{
		MovieCount:   raw.MovieCount,
		TVCount:      raw.SeriesCount,
		EpisodeCount: raw.EpisodeCount,
	}, nil
}

// ListUsers 获取媒体服全部用户列表（供 L0 MediaServerReader 与 EmbyUserManager 插件联动）。
func (c *EmbyJellyfinClient) ListUsers(ctx context.Context) ([]domain.MediaServerUser, error) {
	var rawUsers []struct {
		ID     string         `json:"Id"`
		Name   string         `json:"Name"`
		Policy map[string]any `json:"Policy"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users", nil, nil, &rawUsers); err != nil {
		return nil, err
	}
	out := make([]domain.MediaServerUser, 0, len(rawUsers))
	for _, u := range rawUsers {
		isAdmin, _ := u.Policy["IsAdministrator"].(bool)
		isDisabled, _ := u.Policy["IsDisabled"].(bool)
		out = append(out, domain.MediaServerUser{
			ServerName: c.cfg.Name,
			UserID:     u.ID,
			Name:       u.Name,
			IsAdmin:    isAdmin,
			IsDisabled: isDisabled,
			Policy:     u.Policy,
		})
	}
	return out, nil
}

// AuthenticateUser 使用 Emby/Jellyfin 账号密码做辅助认证。
func (c *EmbyJellyfinClient) AuthenticateUser(ctx context.Context, username, password string) (token, userID, canonicalName string, err error) {
	var res struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}
	reqBody := map[string]string{
		"Username": username,
		"Pw":       password,
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/Users/AuthenticateByName", nil), bytes.NewReader(raw))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	const mbAuth = `MediaBrowser Client="MoviePilot", Device="Server", DeviceId="mp-neo-go", Version="2.0"`
	req.Header.Set("X-Emby-Authorization", mbAuth)
	req.Header.Set("Authorization", mbAuth)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", "", fmt.Errorf("%s 用户认证失败 HTTP %d", c.cfg.Type, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&res); err != nil {
		return "", "", "", err
	}
	return res.AccessToken, res.User.ID, res.User.Name, nil
}

// GetLibraries 获取媒体库列表（合并 VirtualFolders 物理路径，支撑路径级精准局部刷新）。
func (c *EmbyJellyfinClient) GetLibraries(ctx context.Context) ([]Library, error) {
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, err
	}
	var views struct {
		Items []struct {
			ID             string `json:"Id"`
			GUID           string `json:"Guid"`
			ServerID       string `json:"ServerId"`
			Name           string `json:"Name"`
			Type           string `json:"Type"`
			CollectionType string `json:"CollectionType"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Views", nil, nil, &views); err != nil {
		return nil, err
	}

	// 读取虚拟目录物理路径映射：
	// - Jellyfin 直接查询 /Library/VirtualFolders（顶层 JSON 数组）；
	// - Emby 先查 /Library/VirtualFolders/Query，遇 404/405 或空/解码失败时自动降级查询 /Library/VirtualFolders。
	type virtualFolderEntry struct {
		ItemID         string   `json:"ItemId"`
		GUID           string   `json:"Guid"`
		Name           string   `json:"Name"`
		Locations      []string `json:"Locations"`
		LibraryOptions struct {
			PathInfos []struct {
				Path        string `json:"Path"`
				NetworkPath string `json:"NetworkPath"`
			} `json:"PathInfos"`
		} `json:"LibraryOptions"`
	}
	var vfEntries []virtualFolderEntry
	if c.cfg.Type == ServerTypeJellyfin {
		_, _ = c.doJSON(ctx, http.MethodGet, "/Library/VirtualFolders", nil, nil, &vfEntries)
	} else {
		var vfResp struct {
			Items []virtualFolderEntry `json:"Items"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, "/Library/VirtualFolders/Query", nil, nil, &vfResp); err == nil && len(vfResp.Items) > 0 {
			vfEntries = vfResp.Items
		} else {
			_, _ = c.doJSON(ctx, http.MethodGet, "/Library/VirtualFolders", nil, nil, &vfEntries)
		}
	}

	pathsByID := make(map[string][]string)
	pathsByName := make(map[string][]string)
	guidByID := make(map[string]string)
	guidByName := make(map[string]string)
	appendUniquePath := func(dst []string, cand string) []string {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return dst
		}
		for _, exist := range dst {
			if exist == cand {
				return dst
			}
		}
		return append(dst, cand)
	}
	for _, vf := range vfEntries {
		if g := strings.TrimSpace(vf.GUID); g != "" {
			if vf.ItemID != "" {
				guidByID[vf.ItemID] = g
			}
			if vf.Name != "" {
				guidByName[vf.Name] = g
			}
		}
		var paths []string
		for _, loc := range vf.Locations {
			paths = appendUniquePath(paths, loc)
		}
		for _, pi := range vf.LibraryOptions.PathInfos {
			paths = appendUniquePath(paths, pi.Path)
			paths = appendUniquePath(paths, pi.NetworkPath)
		}
		if len(paths) == 0 {
			continue
		}
		if vf.ItemID != "" {
			for _, p := range paths {
				pathsByID[vf.ItemID] = appendUniquePath(pathsByID[vf.ItemID], p)
			}
		}
		if vf.Name != "" {
			for _, p := range paths {
				pathsByName[vf.Name] = appendUniquePath(pathsByName[vf.Name], p)
			}
		}
	}

	enabledFolders, restrictByPolicy := extractEnabledFolderSet(c.getUserPolicy(ctx, uid))

	out := make([]Library, 0, len(views.Items))
	for _, it := range views.Items {
		// 过滤 Emby / Jellyfin 非物理媒体库虚拟视图（播放列表、直播电视、文件夹等）
		if isVirtualLibraryCollectionType(it.CollectionType) {
			continue
		}
		// 若普通用户关闭了 EnableAllFolders 且配置了 EnabledFolders，仅放行授权库（兼容 Emby Id / Guid）
		if restrictByPolicy {
			matched := false
			for _, cand := range []string{it.ID, it.GUID, guidByID[it.ID], guidByName[it.Name]} {
				if norm := normalizeFolderID(cand); norm != "" {
					if _, ok := enabledFolders[norm]; ok {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}
		mType := string(domain.MediaTypeUnknown)
		switch strings.ToLower(it.CollectionType) {
		case "movies":
			mType = string(domain.MediaTypeMovie)
		case "tvshows":
			mType = string(domain.MediaTypeTV)
		}
		libPaths := pathsByID[it.ID]
		if len(libPaths) == 0 {
			libPaths = pathsByName[it.Name]
		}
		out = append(out, Library{
			Server:         c.cfg.Name,
			ServerType:     c.cfg.Type,
			ServerID:       strings.TrimSpace(it.ServerID),
			ID:             it.ID,
			Name:           it.Name,
			Type:           mType,
			CollectionType: strings.TrimSpace(it.CollectionType),
			RawType:        strings.TrimSpace(it.Type),
			Paths:          libPaths,
			Link:           c.BuildLibraryURL(it.ID, it.CollectionType, it.Type, it.ServerID),
		})
	}
	return out, nil
}

// GetItemMeta 获取单条目精简只读元数据（实现 L0 MediaServerReader 供 Neo-Warp 定位 .strm 路径）。
func (c *EmbyJellyfinClient) GetItemMeta(ctx context.Context, itemID string) (*domain.MediaServerItemMeta, error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return nil, err
	}
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, err
	}
	var raw struct {
		ID                string `json:"Id"`
		Name              string `json:"Name"`
		Type              string `json:"Type"`
		Path              string `json:"Path"`
		SeriesID          string `json:"SeriesId"`
		SeasonID          string `json:"SeasonId"`
		ParentIndexNumber int    `json:"ParentIndexNumber"`
		IndexNumber       int    `json:"IndexNumber"`
		Container         string `json:"Container"`
		Size              int64  `json:"Size"`
		RunTimeTicks      int64  `json:"RunTimeTicks"`
		MediaSources      []struct {
			ID       string `json:"Id"`
			Path     string `json:"Path"`
			Size     int64  `json:"Size"`
			IsLiveTv bool   `json:"IsLiveTv"`
		} `json:"MediaSources"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items/"+safeID, nil, nil, &raw); err != nil {
		return nil, err
	}
	meta := &domain.MediaServerItemMeta{
		ServerName:    c.cfg.Name,
		ServerType:    c.cfg.Type,
		ItemID:        raw.ID,
		Name:          raw.Name,
		Path:          raw.Path,
		SeriesID:      raw.SeriesID,
		SeasonID:      raw.SeasonID,
		SeasonNumber:  raw.ParentIndexNumber,
		EpisodeNumber: raw.IndexNumber,
		Container:     raw.Container,
		Size:          raw.Size,
		RuntimeTicks:  raw.RunTimeTicks,
		IsLiveTV:      strings.EqualFold(raw.Type, "TvChannel") || strings.EqualFold(raw.Type, "LiveTv"),
	}
	if len(raw.MediaSources) > 0 {
		meta.MediaSourceID = raw.MediaSources[0].ID
		if meta.Path == "" {
			meta.Path = raw.MediaSources[0].Path
		}
		if meta.Size == 0 {
			meta.Size = raw.MediaSources[0].Size
		}
		if raw.MediaSources[0].IsLiveTv {
			meta.IsLiveTV = true
		}
	}
	return meta, nil
}

// ItemExists 实时核验指定媒体条目 ID 是否在 Emby/Jellyfin 中真实存在。
// 非法 ID（如空串、负数或含路径穿越字符）或 HTTP 404/400 返回 (false, nil)。
func (c *EmbyJellyfinClient) ItemExists(ctx context.Context, itemID string) (bool, error) {
	trimmed := strings.TrimSpace(itemID)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return false, nil
	}
	safeID, err := SanitizeItemID(trimmed)
	if err != nil {
		return false, nil
	}
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return false, err
	}
	var raw struct {
		ID string `json:"Id"`
	}
	status, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items/"+safeID, nil, nil, &raw)
	if err == nil {
		return strings.TrimSpace(raw.ID) != "", nil
	}
	if status == http.StatusNotFound || status == http.StatusBadRequest {
		return false, nil
	}
	return false, err
}

// GetLatestItems 实时拉取 Emby/Jellyfin 最新入库的电影与剧集顶层条目（按入库时间倒序）。
func (c *EmbyJellyfinClient) GetLatestItems(ctx context.Context, limit int) ([]MediaItem, error) {
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	q := url.Values{}
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Series")
	q.Set("SortBy", "DateCreated")
	q.Set("SortOrder", "Descending")
	q.Set("Limit", strconv.Itoa(limit))
	q.Set("Fields", "ProviderIds,OriginalTitle,ProductionYear,Path,ParentId")

	var resp struct {
		Items []struct {
			ID             string            `json:"Id"`
			ParentID       string            `json:"ParentId"`
			Type           string            `json:"Type"`
			Name           string            `json:"Name"`
			OriginalTitle  string            `json:"OriginalTitle"`
			ProductionYear int               `json:"ProductionYear"`
			Path           string            `json:"Path"`
			ProviderIds    map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items", q, nil, &resp); err != nil {
		return nil, err
	}
	items := make([]MediaItem, 0, len(resp.Items))
	for _, it := range resp.Items {
		tmdb, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
		if tmdb <= 0 {
			tmdb = extractTMDBIDFromMediaPath(it.Path)
		}
		yr := ""
		if it.ProductionYear > 0 {
			yr = strconv.Itoa(it.ProductionYear)
		}
		itemType := string(domain.MediaTypeMovie)
		if strings.EqualFold(it.Type, "Series") {
			itemType = string(domain.MediaTypeTV)
		}
		items = append(items, MediaItem{
			Server:        c.cfg.Name,
			LibraryID:     it.ParentID,
			ItemID:        it.ID,
			ItemType:      itemType,
			Title:         it.Name,
			OriginalTitle: it.OriginalTitle,
			Year:          yr,
			TMDBID:        tmdb,
			IMDBID:        lookupProviderID(it.ProviderIds, "Imdb"),
			TVDBID:        lookupProviderID(it.ProviderIds, "Tvdb"),
			Path:          it.Path,
		})
	}
	return items, nil
}

// GetNextEpisodes 查询当前剧集/单集的后续 count 集（支持同季向后顺延及季末跨下一季首集，供 Neo-Warp T-180s 预热）。
func (c *EmbyJellyfinClient) GetNextEpisodes(ctx context.Context, itemID string, count int) ([]domain.MediaServerItemMeta, error) {
	if count <= 0 {
		count = 1
	}
	cur, err := c.GetItemMeta(ctx, itemID)
	if err != nil || cur == nil {
		return nil, err
	}
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, err
	}

	seriesID := cur.SeriesID
	if seriesID == "" {
		// 若调用方传入的是 Series ID，本身即查该剧全部集取前 count 集
		seriesID = cur.ItemID
	}
	safeSeries, err := SanitizeItemID(seriesID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("UserId", uid)
	q.Set("Fields", "Path,MediaSources")
	var epResp struct {
		Items []struct {
			ID                string `json:"Id"`
			Name              string `json:"Name"`
			Path              string `json:"Path"`
			SeriesID          string `json:"SeriesId"`
			SeasonID          string `json:"SeasonId"`
			ParentIndexNumber int    `json:"ParentIndexNumber"`
			IndexNumber       int    `json:"IndexNumber"`
			Container         string `json:"Container"`
			Size              int64  `json:"Size"`
			RunTimeTicks      int64  `json:"RunTimeTicks"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Shows/"+safeSeries+"/Episodes", q, nil, &epResp); err != nil {
		return nil, err
	}

	var result []domain.MediaServerItemMeta
	startCollecting := cur.SeriesID == "" // 若传的是 Series 本身则从第 1 集开始收集
	for _, ep := range epResp.Items {
		if !startCollecting {
			if ep.ID == cur.ItemID || (ep.ParentIndexNumber == cur.SeasonNumber && ep.IndexNumber == cur.EpisodeNumber) {
				startCollecting = true
			}
			continue
		}
		result = append(result, domain.MediaServerItemMeta{
			ServerName:    c.cfg.Name,
			ServerType:    c.cfg.Type,
			ItemID:        ep.ID,
			Name:          ep.Name,
			Path:          ep.Path,
			SeriesID:      ep.SeriesID,
			SeasonID:      ep.SeasonID,
			SeasonNumber:  ep.ParentIndexNumber,
			EpisodeNumber: ep.IndexNumber,
			Container:     ep.Container,
			Size:          ep.Size,
			RuntimeTicks:  ep.RunTimeTicks,
		})
		if len(result) >= count {
			break
		}
	}
	return result, nil
}

// GetItemsPage 按固定分页读取指定媒体库条目（防止全量同步 OOM）。
func (c *EmbyJellyfinClient) GetItemsPage(ctx context.Context, parentID string, startIndex, limit int) ([]MediaItem, int, error) {
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		limit = 200
	}
	q := url.Values{}
	q.Set("ParentId", parentID)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Series")
	q.Set("StartIndex", strconv.Itoa(startIndex))
	q.Set("Limit", strconv.Itoa(limit))
	q.Set("Fields", "ProviderIds,OriginalTitle,ProductionYear,Path,ParentId,DateLastMediaAdded,ChildCount,RecursiveItemCount,Etag,Overview,CommunityRating")

	var resp struct {
		TotalRecordCount int `json:"TotalRecordCount"`
		Items            []struct {
			ID                 string            `json:"Id"`
			ParentID           string            `json:"ParentId"`
			Type               string            `json:"Type"`
			Name               string            `json:"Name"`
			OriginalTitle      string            `json:"OriginalTitle"`
			ProductionYear     int               `json:"ProductionYear"`
			Path               string            `json:"Path"`
			ProviderIds        map[string]string `json:"ProviderIds"`
			DateLastMediaAdded string            `json:"DateLastMediaAdded"`
			ChildCount         int               `json:"ChildCount"`
			RecursiveItemCount int               `json:"RecursiveItemCount"`
			Etag               string            `json:"Etag"`
			Overview           string            `json:"Overview"`
			CommunityRating    float64           `json:"CommunityRating"`
			ImageTags          map[string]string `json:"ImageTags"`
			BackdropImageTags  []string          `json:"BackdropImageTags"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items", q, nil, &resp); err != nil {
		return nil, 0, err
	}
	items := make([]MediaItem, 0, len(resp.Items))
	for _, it := range resp.Items {
		tmdb, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
		if tmdb <= 0 {
			tmdb = extractTMDBIDFromMediaPath(it.Path)
		}
		yr := ""
		if it.ProductionYear > 0 {
			yr = strconv.Itoa(it.ProductionYear)
		}
		primaryTag := ""
		if len(it.ImageTags) > 0 {
			if rawTag := lookupProviderID(it.ImageTags, "Primary"); rawTag != "" {
				if clean, serr := SanitizeImageTag(rawTag); serr == nil {
					primaryTag = clean
				}
			}
		}
		var backdropTags []string
		hasBackdropTags := it.BackdropImageTags != nil
		if len(it.BackdropImageTags) > 0 {
			backdropTags = make([]string, 0, min(len(it.BackdropImageTags), maxMediaItemNoteBackdropTags))
			for _, rawTag := range it.BackdropImageTags {
				if len(backdropTags) >= maxMediaItemNoteBackdropTags {
					break
				}
				if clean, serr := SanitizeImageTag(rawTag); serr == nil && clean != "" {
					backdropTags = append(backdropTags, clean)
				}
			}
		}
		items = append(items, MediaItem{
			Server:            c.cfg.Name,
			LibraryID:         it.ParentID,
			ItemID:            it.ID,
			ItemType:          it.Type,
			Title:             it.Name,
			OriginalTitle:     it.OriginalTitle,
			Year:              yr,
			TMDBID:            tmdb,
			IMDBID:            lookupProviderID(it.ProviderIds, "Imdb"),
			TVDBID:            lookupProviderID(it.ProviderIds, "Tvdb"),
			Path:              it.Path,
			Overview:          trimMediaItemOverview(it.Overview, maxMediaItemNoteOverviewRunes),
			VoteAverage:       it.CommunityRating,
			PrimaryImageTag:   primaryTag,
			BackdropImageTags: backdropTags,
			HasBackdropTags:   hasBackdropTags,
			SyncFingerprint:   buildEmbySyncFingerprint(it.DateLastMediaAdded, it.Etag, it.ChildCount, it.RecursiveItemCount),
			ProviderIDs:       cloneStringMap(it.ProviderIds),
		})
	}
	return items, resp.TotalRecordCount, nil
}

// QueryLibraryItems 按受控分页、白名单类型与排序条件查询指定媒体库的脱敏条目及图片标签摘要（严禁读取或返回物理路径）。
func (c *EmbyJellyfinClient) QueryLibraryItems(ctx context.Context, libraryID string, query LibraryItemsQuery) (*LibraryItemsResult, error) {
	safeLibID, err := SanitizeItemID(libraryID)
	if err != nil {
		return nil, err
	}
	if query.StartIndex < 0 {
		return nil, fmt.Errorf("%w: start 不能为负数", ErrInvalidQueryParam)
	}
	limit := query.Limit
	if limit == 0 {
		limit = DefaultLibraryItemsLimit
	}
	if limit < 0 || limit > MaxLibraryItemsPageLimit {
		return nil, fmt.Errorf("%w: limit 须在 1..%d 之间", ErrInvalidQueryParam, MaxLibraryItemsPageLimit)
	}
	includeTypes, err := NormalizeLibraryIncludeTypes(query.IncludeItemTypes)
	if err != nil {
		return nil, err
	}
	appliedSortBy := NormalizeLibrarySortBy(query.SortBy)

	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("ParentId", safeLibID)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", strings.Join(includeTypes, ","))
	q.Set("StartIndex", strconv.Itoa(query.StartIndex))
	q.Set("Limit", strconv.Itoa(limit))
	q.Set("Fields", "ImageTags,BackdropImageTags")
	if appliedSortBy != "" {
		q.Set("SortBy", appliedSortBy)
		if appliedSortBy != "Random" {
			q.Set("SortOrder", "Descending")
		}
	}

	var resp struct {
		TotalRecordCount int `json:"TotalRecordCount"`
		Items            []struct {
			ID                string            `json:"Id"`
			Name              string            `json:"Name"`
			ImageTags         map[string]string `json:"ImageTags"`
			BackdropImageTags []string          `json:"BackdropImageTags"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items", q, nil, &resp); err != nil {
		return nil, err
	}

	out := &LibraryItemsResult{
		LibraryID: strings.TrimSpace(libraryID),
		Total:     resp.TotalRecordCount,
		SortBy:    appliedSortBy,
		Items:     make([]LibraryItemSummary, 0, len(resp.Items)),
	}
	for _, it := range resp.Items {
		primaryTag := ""
		if len(it.ImageTags) > 0 {
			if rawTag := lookupProviderID(it.ImageTags, "Primary"); rawTag != "" {
				if clean, serr := SanitizeImageTag(rawTag); serr == nil {
					primaryTag = clean
				}
			}
		}
		backdropCount := 0
		firstBackdropTag := ""
		for _, rawTag := range it.BackdropImageTags {
			if clean, serr := SanitizeImageTag(rawTag); serr == nil && clean != "" {
				backdropCount++
				if firstBackdropTag == "" {
					firstBackdropTag = clean
				}
			}
		}
		out.Items = append(out.Items, LibraryItemSummary{
			ID:            strings.TrimSpace(it.ID),
			Name:          it.Name,
			HasPrimary:    primaryTag != "",
			PrimaryTag:    primaryTag,
			BackdropCount: backdropCount,
			BackdropTag:   firstBackdropTag,
		})
	}
	return out, nil
}

func buildEmbySyncFingerprint(dateLastMediaAdded, etag string, childCount, recursiveItemCount int) string {
	dla := strings.TrimSpace(dateLastMediaAdded)
	et := strings.TrimSpace(etag)
	if dla == "" && et == "" && childCount <= 0 && recursiveItemCount <= 0 {
		return ""
	}
	return fmt.Sprintf("dla=%s|cc=%d|rc=%d|etag=%s", dla, childCount, recursiveItemCount, et)
}

// cachedLibraries 获取带 5 分钟 TTL 缓存的媒体库列表（用于局部刷新路径归属校验，避免每次刷新重复拉取）。
func (c *EmbyJellyfinClient) cachedLibraries(ctx context.Context) ([]Library, error) {
	c.mu.RLock()
	if len(c.libCache) > 0 && time.Since(c.libCachedAt) < 5*time.Minute {
		out := append([]Library(nil), c.libCache...)
		c.mu.RUnlock()
		return out, nil
	}
	c.mu.RUnlock()

	libs, err := c.GetLibraries(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.libCache = append([]Library(nil), libs...)
	c.libCachedAt = time.Now()
	c.mu.Unlock()
	return libs, nil
}

// InspectRefreshPaths 核验待刷路径是否落入 Emby/Jellyfin 任意已配置媒体库根目录。
// 返回命中的媒体库名称、未落入任何媒体库的路径，以及当前已知的全部媒体库根路径。
func (c *EmbyJellyfinClient) InspectRefreshPaths(ctx context.Context, paths []string) (matchedLibs []string, unmatchedPaths []string, libraryRoots []string) {
	if len(paths) == 0 {
		return nil, nil, nil
	}
	libs, err := c.cachedLibraries(ctx)
	if err != nil || len(libs) == 0 {
		return nil, nil, nil
	}
	type rootEntry struct {
		libName string
		root    string
	}
	var roots []rootEntry
	seenRoot := make(map[string]struct{})
	for _, lib := range libs {
		for _, loc := range lib.Paths {
			norm := normalizeMediaPath(loc)
			if norm == "" {
				continue
			}
			roots = append(roots, rootEntry{libName: lib.Name, root: norm})
			if _, ok := seenRoot[norm]; !ok {
				seenRoot[norm] = struct{}{}
				libraryRoots = append(libraryRoots, norm)
			}
		}
	}
	if len(roots) == 0 {
		return nil, nil, nil
	}

	seenMatched := make(map[string]struct{})
	for _, rawPath := range paths {
		normPath := normalizeMediaPath(rawPath)
		if normPath == "" {
			continue
		}
		bestLen := -1
		bestLib := ""
		for _, r := range roots {
			if pathUnderRoot(normPath, r.root) && len(r.root) > bestLen {
				bestLen = len(r.root)
				bestLib = r.libName
			}
		}
		if bestLib != "" {
			if _, ok := seenMatched[bestLib]; !ok {
				seenMatched[bestLib] = struct{}{}
				matchedLibs = append(matchedLibs, bestLib)
			}
		} else {
			unmatchedPaths = append(unmatchedPaths, rawPath)
		}
	}
	return matchedLibs, unmatchedPaths, libraryRoots
}

func normalizeMediaPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	if p != "/" {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func pathUnderRoot(target, root string) bool {
	if root == "" {
		return false
	}
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	if strings.EqualFold(target, root) {
		return true
	}
	return len(target) > len(root) && strings.EqualFold(target[:len(root)], root) && target[len(root)] == '/'
}

// RefreshUpdate 描述一次媒体库局部刷新事件（对应 Emby / Jellyfin POST /Library/Media/Updated）。
type RefreshUpdate struct {
	Path       string `json:"Path"`
	UpdateType string `json:"UpdateType"` // Created | Modified | Deleted
}

// RefreshByPaths 向 Emby / Jellyfin 发送批量精准路径局部刷新（POST /Library/Media/Updated），
// 仅在接口不支持（404/405）时安全降级为按受影响库 ID 刷新。
func (c *EmbyJellyfinClient) RefreshByPaths(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	updates := make([]RefreshUpdate, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p != "" {
			updates = append(updates, RefreshUpdate{Path: p, UpdateType: "Created"})
		}
	}
	return c.RefreshByUpdates(ctx, updates)
}

// RefreshByUpdates 向 Emby / Jellyfin 发送带 UpdateType（Created/Modified/Deleted）的批量局部刷新。
func (c *EmbyJellyfinClient) RefreshByUpdates(ctx context.Context, updates []RefreshUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	cleaned := make([]RefreshUpdate, 0, len(updates))
	for _, u := range updates {
		p := strings.TrimSpace(u.Path)
		if p == "" {
			continue
		}
		ut := strings.TrimSpace(u.UpdateType)
		if ut == "" {
			ut = "Created"
		}
		cleaned = append(cleaned, RefreshUpdate{Path: p, UpdateType: ut})
	}
	if len(cleaned) == 0 {
		return nil
	}
	status, err := c.doJSON(ctx, http.MethodPost, "/Library/Media/Updated", nil, map[string]any{"Updates": cleaned}, nil)
	if err == nil {
		// Emby 4.10.x 对 POST /Library/Media/Updated 的 Created 事件虽返回 204，但不会主动扫描发现新生成的 .strm 文件；
		// 需进一步按路径匹配受影响的媒体库 ID 调用 RefreshItemByID（无匹配或获取库列表失败时回退 RefreshRoot）触发真实库扫描。
		if strings.EqualFold(c.cfg.Type, ServerTypeEmby) {
			if scanErr := c.triggerEmbyLibraryScanForUpdates(ctx, cleaned); scanErr != nil {
				return scanErr
			}
		}
		return nil
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return c.RefreshRoot(ctx)
	}
	return err
}

func (c *EmbyJellyfinClient) matchAffectedLibraryIDs(ctx context.Context, updates []RefreshUpdate) ([]string, error) {
	libs, err := c.cachedLibraries(ctx)
	if err != nil {
		return nil, err
	}
	if len(libs) == 0 {
		return nil, nil
	}
	type rootEntry struct {
		libID string
		root  string
	}
	var roots []rootEntry
	for _, lib := range libs {
		id := strings.TrimSpace(lib.ID)
		if id == "" {
			continue
		}
		for _, loc := range lib.Paths {
			norm := normalizeMediaPath(loc)
			if norm != "" {
				roots = append(roots, rootEntry{libID: id, root: norm})
			}
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	var matchedIDs []string
	seen := make(map[string]struct{})
	for _, u := range updates {
		normPath := normalizeMediaPath(u.Path)
		if normPath == "" {
			continue
		}
		bestLen := -1
		bestID := ""
		for _, r := range roots {
			if pathUnderRoot(normPath, r.root) && len(r.root) > bestLen {
				bestLen = len(r.root)
				bestID = r.libID
			}
		}
		if bestID != "" {
			if _, ok := seen[bestID]; !ok {
				seen[bestID] = struct{}{}
				matchedIDs = append(matchedIDs, bestID)
			}
		}
	}
	return matchedIDs, nil
}

// LocateLibrariesForItems 将当前 Emby/Jellyfin 服务器上命中的媒体条目解析为去重升序的顶层合法媒体库 ID 列表。
// 解析全程留在宿主内部，严禁向调用方暴露物理路径、服务器地址或凭据：
//  1. 优先校验条目的 LibraryID (ParentId) 是否直接属于合法顶层媒体库 ID 集合；
//  2. 其次按条目 Path 与媒体库虚拟目录根执行最长前缀匹配；
//  3. 最后通过 GET /Items/{id}/Ancestors?UserId={uid} 回溯祖先链定位顶层合法媒体库 ID。
func (c *EmbyJellyfinClient) LocateLibrariesForItems(ctx context.Context, items []MediaItem) ([]string, error) {
	if c == nil || len(items) == 0 {
		return nil, nil
	}
	libs, err := c.cachedLibraries(ctx)
	if err != nil {
		return nil, err
	}
	if len(libs) == 0 {
		return nil, nil
	}

	type rootEntry struct {
		libID string
		root  string
	}
	validIDs := make(map[string]struct{}, len(libs))
	idByName := make(map[string]string, len(libs))
	var roots []rootEntry
	for _, lib := range libs {
		id := strings.TrimSpace(lib.ID)
		if id == "" {
			continue
		}
		if _, serr := SanitizeItemID(id); serr != nil {
			continue
		}
		validIDs[id] = struct{}{}
		if nameKey := strings.ToLower(strings.TrimSpace(lib.Name)); nameKey != "" {
			if _, exists := idByName[nameKey]; !exists {
				idByName[nameKey] = id
			}
		}
		for _, loc := range lib.Paths {
			norm := normalizeMediaPath(loc)
			if norm != "" {
				roots = append(roots, rootEntry{libID: id, root: norm})
			}
		}
	}
	if len(validIDs) == 0 {
		return nil, nil
	}

	matchedSet := make(map[string]struct{})
	for _, it := range items {
		cand := strings.TrimSpace(it.LibraryID)
		if _, ok := validIDs[cand]; ok {
			matchedSet[cand] = struct{}{}
			continue
		}
		if normPath := normalizeMediaPath(it.Path); normPath != "" && len(roots) > 0 {
			bestLen := -1
			bestID := ""
			for _, r := range roots {
				if pathUnderRoot(normPath, r.root) && len(r.root) > bestLen {
					bestLen = len(r.root)
					bestID = r.libID
				}
			}
			if bestID != "" {
				matchedSet[bestID] = struct{}{}
				continue
			}
		}
		if itemID := strings.TrimSpace(it.ItemID); itemID != "" {
			if ancLibID, aerr := c.resolveItemAncestorLibraryID(ctx, itemID, validIDs); aerr == nil && ancLibID != "" {
				matchedSet[ancLibID] = struct{}{}
				continue
			}
		}
		if cand != "" {
			if byName, ok := idByName[strings.ToLower(cand)]; ok {
				matchedSet[byName] = struct{}{}
			}
		}
	}
	if len(matchedSet) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(matchedSet))
	for id := range matchedSet {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func (c *EmbyJellyfinClient) resolveItemAncestorLibraryID(ctx context.Context, itemID string, validIDs map[string]struct{}) (string, error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return "", err
	}
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("UserId", uid)
	var ancestors []struct {
		ID string `json:"Id"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Items/"+safeID+"/Ancestors", q, nil, &ancestors); err != nil {
		return "", err
	}
	for _, anc := range ancestors {
		id := strings.TrimSpace(anc.ID)
		if _, ok := validIDs[id]; ok {
			return id, nil
		}
	}
	return "", nil
}

func (c *EmbyJellyfinClient) triggerEmbyLibraryScanForUpdates(ctx context.Context, updates []RefreshUpdate) error {
	libIDs, err := c.matchAffectedLibraryIDs(ctx, updates)
	if err == nil && len(libIDs) > 0 {
		for _, libID := range libIDs {
			safeID, sErr := SanitizeItemID(libID)
			if sErr != nil {
				continue
			}
			q := url.Values{}
			q.Set("Recursive", "true")
			rStatus, rErr := c.doJSON(ctx, http.MethodPost, "/Items/"+safeID+"/Refresh", q, nil, nil)
			if rErr != nil {
				if rStatus == http.StatusNotFound || rStatus == http.StatusMethodNotAllowed {
					rootStatus, rootErr := c.doJSON(ctx, http.MethodPost, "/Library/Refresh", nil, nil, nil)
					if rootErr != nil && rootStatus != http.StatusNotFound && rootStatus != http.StatusMethodNotAllowed {
						return rootErr
					}
					return nil
				}
				return rErr
			}
		}
		return nil
	}
	rootStatus, rootErr := c.doJSON(ctx, http.MethodPost, "/Library/Refresh", nil, nil, nil)
	if rootErr != nil && rootStatus != http.StatusNotFound && rootStatus != http.StatusMethodNotAllowed {
		return rootErr
	}
	return nil
}

// RefreshItemByID 刷新指定媒体库或单条剧集/电影 ID。
func (c *EmbyJellyfinClient) RefreshItemByID(ctx context.Context, itemID string) error {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("Recursive", "true")
	_, err = c.doJSON(ctx, http.MethodPost, "/Items/"+safeID+"/Refresh", q, nil, nil)
	return err
}

// RefreshLibrary 按媒体库 ID 精准触发单个 Emby / Jellyfin 媒体库刷新，绝不降级为全库刷新。
func (c *EmbyJellyfinClient) RefreshLibrary(ctx context.Context, libraryID string) error {
	safeID, err := SanitizeLibraryID(libraryID)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("Recursive", "true")
	_, err = c.doJSON(ctx, http.MethodPost, "/Items/"+safeID+"/Refresh", q, nil, nil)
	return err
}

// RefreshRoot 触发全库刷新兜底。
func (c *EmbyJellyfinClient) RefreshRoot(ctx context.Context) error {
	_, err := c.doJSON(ctx, http.MethodPost, "/Library/Refresh", nil, nil, nil)
	return err
}

// PlayingItem 描述媒体服务器「正在播放 / 继续观看」条目。
type PlayingItem struct {
	Server     string  `json:"server"`
	ID         string  `json:"id"`
	ImageID    string  `json:"image_id"`
	Type       string  `json:"type"`
	Title      string  `json:"title"`
	Subtitle   string  `json:"subtitle,omitempty"`
	Year       string  `json:"year,omitempty"`
	TMDBID     int     `json:"tmdbid,omitempty"`
	Season     int     `json:"season,omitempty"`
	Episode    int     `json:"episode,omitempty"`
	UserName   string  `json:"user_name,omitempty"`
	Percent    float64 `json:"percent"`
	IsLivePlay bool    `json:"is_live_play,omitempty"`
	PlayURL    string  `json:"link,omitempty"`
}

// BuildLibraryURL 返回指向 Emby / Jellyfin 对应媒体库页面的安全 Web 链接（不暴露 API Key）。
func (c *EmbyJellyfinClient) BuildLibraryURL(libID, collectionType, itemType, serverID string) string {
	safeID, err := SanitizeItemID(libID)
	if err != nil {
		return ""
	}
	base := standardizeBaseURL(c.cfg.PlayHost)
	if base == "" {
		base = standardizeBaseURL(c.cfg.Host)
	}
	if base == "" {
		return ""
	}
	base = StripURLCredentials(base)
	if c.cfg.Type == ServerTypeJellyfin {
		switch strings.ToLower(strings.TrimSpace(collectionType)) {
		case "movies":
			return base + "/web/index.html#!/movies.html?topParentId=" + url.QueryEscape(safeID)
		case "tvshows":
			return base + "/web/index.html#!/tv.html?topParentId=" + url.QueryEscape(safeID)
		default:
			if strings.TrimSpace(collectionType) == "" && strings.EqualFold(strings.TrimSpace(itemType), "CollectionFolder") {
				return base + "/web/index.html#!/mixed?topParentId=" + url.QueryEscape(safeID) + "&collectionType=mixed"
			}
			return base + "/web/index.html#!/library.html?topParentId=" + url.QueryEscape(safeID)
		}
	}
	serverQuery := ""
	if sid := strings.TrimSpace(serverID); sid != "" {
		serverQuery = "serverId=" + url.QueryEscape(sid) + "&"
	}
	return base + "/web/index.html#!/videos?" + serverQuery + "parentId=" + url.QueryEscape(safeID)
}

// BuildPlayURL 返回不暴露 API Key 的安全 Web 播放链接。
func (c *EmbyJellyfinClient) BuildPlayURL(itemID string) string {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return ""
	}
	base := standardizeBaseURL(c.cfg.PlayHost)
	if base == "" {
		base = standardizeBaseURL(c.cfg.Host)
	}
	if base == "" {
		return ""
	}
	base = StripURLCredentials(base)
	if c.cfg.Type == ServerTypeJellyfin {
		return base + "/web/index.html#!/details?id=" + safeID
	}
	return base + "/web/index.html#!/item?id=" + safeID
}

// GetPlayingItems 聚合 Emby/Jellyfin 实时播放会话 (/Sessions) 与未看完继续观看 (/Users/{uid}/Items/Resume)。
func (c *EmbyJellyfinClient) GetPlayingItems(ctx context.Context, limit int) ([]PlayingItem, error) {
	if limit <= 0 {
		limit = 12
	}
	out := make([]PlayingItem, 0, limit)
	seen := make(map[string]bool)

	// 1. 优先拉取实时正在播放会话
	var sessions []struct {
		UserName       string `json:"UserName"`
		NowPlayingItem *struct {
			ID                string            `json:"Id"`
			Name              string            `json:"Name"`
			Type              string            `json:"Type"`
			SeriesName        string            `json:"SeriesName"`
			SeriesID          string            `json:"SeriesId"`
			ProductionYear    int               `json:"ProductionYear"`
			ParentIndexNumber int               `json:"ParentIndexNumber"`
			IndexNumber       int               `json:"IndexNumber"`
			RunTimeTicks      int64             `json:"RunTimeTicks"`
			Path              string            `json:"Path"`
			ProviderIds       map[string]string `json:"ProviderIds"`
		} `json:"NowPlayingItem"`
		PlayState *struct {
			PositionTicks int64 `json:"PositionTicks"`
		} `json:"PlayState"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Sessions", nil, nil, &sessions); err == nil {
		for _, s := range sessions {
			it := s.NowPlayingItem
			if it == nil || it.ID == "" || seen[it.ID] {
				continue
			}
			seen[it.ID] = true
			pct := 0.0
			if it.RunTimeTicks > 0 && s.PlayState != nil && s.PlayState.PositionTicks > 0 {
				pct = float64(s.PlayState.PositionTicks) * 100.0 / float64(it.RunTimeTicks)
				if pct > 100 {
					pct = 100
				}
			}
			title := it.Name
			subtitle := ""
			imgID := it.ID
			if it.SeriesName != "" {
				title = it.SeriesName
				subtitle = fmt.Sprintf("S%02dE%02d · %s", it.ParentIndexNumber, it.IndexNumber, it.Name)
				if it.SeriesID != "" {
					imgID = it.SeriesID
				}
			}
			yr := ""
			if it.ProductionYear > 0 {
				yr = strconv.Itoa(it.ProductionYear)
			}
			tmdb, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
		if tmdb <= 0 {
			tmdb = extractTMDBIDFromMediaPath(it.Path)
		}
			out = append(out, PlayingItem{
				Server:     c.cfg.Name,
				ID:         it.ID,
				ImageID:    imgID,
				Type:       it.Type,
				Title:      title,
				Subtitle:   subtitle,
				Year:       yr,
				TMDBID:     tmdb,
				Season:     it.ParentIndexNumber,
				Episode:    it.IndexNumber,
				UserName:   s.UserName,
				Percent:    pct,
				IsLivePlay: true,
				PlayURL:    c.BuildPlayURL(it.ID),
			})
			if len(out) >= limit {
				return out, nil
			}
		}
	}

	// 2. 补充用户最近继续观看（Resume）
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return out, nil
	}
	q := url.Values{}
	q.Set("Limit", strconv.Itoa(limit))
	q.Set("Recursive", "true")
	q.Set("Fields", "ProviderIds,ProductionYear,Overview")
	q.Set("MediaTypes", "Video")
	var resumeResp struct {
		Items []struct {
			ID                string            `json:"Id"`
			Name              string            `json:"Name"`
			Type              string            `json:"Type"`
			SeriesName        string            `json:"SeriesName"`
			SeriesID          string            `json:"SeriesId"`
			ProductionYear    int               `json:"ProductionYear"`
			ParentIndexNumber int               `json:"ParentIndexNumber"`
			IndexNumber       int               `json:"IndexNumber"`
			Path              string            `json:"Path"`
			ProviderIds       map[string]string `json:"ProviderIds"`
			UserData          struct {
				PlayedPercentage float64 `json:"PlayedPercentage"`
			} `json:"UserData"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items/Resume", q, nil, &resumeResp); err == nil {
		for _, it := range resumeResp.Items {
			if it.ID == "" || seen[it.ID] {
				continue
			}
			seen[it.ID] = true
			title := it.Name
			subtitle := ""
			imgID := it.ID
			if it.SeriesName != "" {
				title = it.SeriesName
				subtitle = fmt.Sprintf("S%02dE%02d · %s", it.ParentIndexNumber, it.IndexNumber, it.Name)
				if it.SeriesID != "" {
					imgID = it.SeriesID
				}
			}
			yr := ""
			if it.ProductionYear > 0 {
				yr = strconv.Itoa(it.ProductionYear)
			}
			tmdb, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
		if tmdb <= 0 {
			tmdb = extractTMDBIDFromMediaPath(it.Path)
		}
			out = append(out, PlayingItem{
				Server:   c.cfg.Name,
				ID:       it.ID,
				ImageID:  imgID,
				Type:     it.Type,
				Title:    title,
				Subtitle: subtitle,
				Year:     yr,
				TMDBID:   tmdb,
				Season:   it.ParentIndexNumber,
				Episode:  it.IndexNumber,
				Percent:  it.UserData.PlayedPercentage,
				PlayURL:  c.BuildPlayURL(it.ID),
			})
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// EmbyPluginInfo 描述 Emby 服务器已安装的插件元数据。
type EmbyPluginInfo struct {
	ID                    string `json:"Id"`
	Name                  string `json:"Name"`
	Version               string `json:"Version"`
	Description           string `json:"Description,omitempty"`
	ConfigurationFileName string `json:"ConfigurationFileName,omitempty"`
}

// ListPlugins 列出 Emby / Jellyfin 已安装的插件。
func (c *EmbyJellyfinClient) ListPlugins(ctx context.Context) ([]EmbyPluginInfo, error) {
	var out []EmbyPluginInfo
	if _, err := c.doJSON(ctx, http.MethodGet, "/Plugins", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetPluginConfiguration 读取指定插件的 JSON 配置对象。
func (c *EmbyJellyfinClient) GetPluginConfiguration(ctx context.Context, pluginID string) (map[string]any, error) {
	id := strings.TrimSpace(pluginID)
	if id == "" {
		return nil, fmt.Errorf("pluginID 不能为空")
	}
	var out map[string]any
	if _, err := c.doJSON(ctx, http.MethodGet, "/Plugins/"+url.PathEscape(id)+"/Configuration", nil, nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = make(map[string]any)
	}
	return out, nil
}

// UpdatePluginConfiguration 将更新后的 JSON 配置对象写回指定插件。
func (c *EmbyJellyfinClient) UpdatePluginConfiguration(ctx context.Context, pluginID string, cfg map[string]any) error {
	id := strings.TrimSpace(pluginID)
	if id == "" {
		return fmt.Errorf("pluginID 不能为空")
	}
	_, err := c.doJSON(ctx, http.MethodPost, "/Plugins/"+url.PathEscape(id)+"/Configuration", nil, cfg, nil)
	return err
}

// extractTMDBIDFromMediaPath 从文件路径中的 {tmdb-12345} / [tmdbid=12345] / [tmdb-12345] 标签兜底提取 TMDB ID，
// 使得未配置 TMDB 刮削器的 Emby/Jellyfin 媒体库对 MP-Neo 整理入库的影片依然可精确建立 TMDB 映射。
func extractTMDBIDFromMediaPath(rawPath string) int {
	low := strings.ToLower(rawPath)
	for _, marker := range []string{"{tmdb-", "{tmdbid-", "[tmdb-", "[tmdbid-", "[tmdb=", "[tmdbid="} {
		idx := strings.Index(low, marker)
		if idx < 0 {
			continue
		}
		rest := low[idx+len(marker):]
		end := 0
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		if end > 0 && end < len(rest) && (rest[end] == '}' || rest[end] == ']') {
			if n, err := strconv.Atoi(rest[:end]); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}
