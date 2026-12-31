package pluginsdk

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type capabilityEndpointKey struct {
	method string
	path   string
}

type capabilityEndpointMeta struct {
	feature       string
	alwaysWrap404 bool // 仅纯能力探测端点为 true（不包含业务资源 ID，任意 404 均代表老宿主未实现）
}

// capabilityExactEndpoints 登记全部静态路径形式的宿主能力型端点（对应 HostFeature* 与增量能力桥路由）。
// 当旧宿主未实现这些端点返回未注册路由 404 或 405/501 时，SDK 会包装 ErrUnsupportedCapability 并保留底层 *hostStatusError。
var capabilityExactEndpoints = map[capabilityEndpointKey]capabilityEndpointMeta{
	// 能力探测
	{http.MethodGet, "/host/v1/capabilities"}: {feature: HostFeatureCapabilitiesEndpoint, alwaysWrap404: true},

	// 站点代发、安全抓种、脱敏用户统计与受控刷新
	{http.MethodGet, "/host/v1/sites/user-data"}:         {feature: HostFeatureSiteUserData, alwaysWrap404: true},
	{http.MethodPost, "/host/v1/sites/user-data/refresh"}: {feature: HostFeatureSiteUserDataRefresh, alwaysWrap404: true},
	{http.MethodPost, "/host/v1/sites/fetch"}:            {feature: HostFeatureSiteFetch},
	{http.MethodPost, "/host/v1/sites/fetch-torrent"}:    {feature: HostFeatureSiteFetchTorrent},
	{http.MethodPost, "/host/v1/sites/browse"}:           {feature: HostFeatureSiteBrowse},

	// 订阅受控控制 / 进度重算 / 回填 / 回退 / 洗版 / 缺集 / CRUD / 最近搜索
	{http.MethodPost, "/host/v1/subscribes/state"}:             {feature: HostFeatureSubscribeControl},
	{http.MethodPost, "/host/v1/subscribes/remove"}:            {feature: HostFeatureSubscribeControl},
	{http.MethodPost, "/host/v1/subscribes/refresh-progress"}:  {feature: HostFeatureSubscribeMutation},
	{http.MethodPost, "/host/v1/subscribes/backfill-episodes"}: {feature: HostFeatureSubscribeMutation},
	{http.MethodPost, "/host/v1/subscribes/best-version"}:      {feature: HostFeatureSubscribeMutation},
	{http.MethodPost, "/host/v1/subscribes/rollback-episodes"}: {feature: HostFeatureSubscribeRollbackEpisodes},
	{http.MethodPost, "/host/v1/subscribes/resolve-missing"}:   {feature: HostFeatureSubscribeResolveMissing},
	{http.MethodPost, "/host/v1/subscribes"}:                   {feature: HostFeatureSubscribeCRUD},
	{http.MethodGet, "/host/v1/subscribes/default-tv-config"}:  {feature: HostFeatureSubscribeCRUD},
	{http.MethodGet, "/host/v1/search/last"}:                   {feature: HostFeatureSubscribeCRUD},

	// 轻量只读媒体库与安全封面
	{http.MethodGet, "/host/v1/library/media"}:            {feature: HostFeatureLibraryLite},
	{http.MethodPost, "/host/v1/library/artwork/resolve"}: {feature: HostFeatureLibraryLite},

	// 整理安全索引分页 / 历史查询 / 历史联动删除
	{http.MethodGet, "/host/v1/transfer/safety-index"}:    {feature: HostFeatureTransferSafetyPaging},
	{http.MethodPost, "/host/v1/transfer/history/delete"}: {feature: HostFeatureTransferHistoryDelete},
	{http.MethodGet, "/host/v1/subscribes/history"}:       {feature: HostFeatureHistoryRead},
	{http.MethodGet, "/host/v1/download/history"}:         {feature: HostFeatureHistoryRead},
	{http.MethodGet, "/host/v1/transfer/history"}:         {feature: HostFeatureHistoryRead},

	// 下载器高级控制、标签清册、增量变更与下载上下文
	{http.MethodPost, "/host/v1/downloaders/control"}:     {feature: HostFeatureDownloaderControl},
	{http.MethodPost, "/host/v1/downloaders/tags"}:        {feature: HostFeatureDownloaderControl},
	{http.MethodGet, "/host/v1/downloaders/tags/list"}:    {feature: HostFeatureDownloaderTagInventory},
	{http.MethodPost, "/host/v1/downloaders/tags/delete"}: {feature: HostFeatureDownloaderTagInventory},
	{http.MethodGet, "/host/v1/downloaders/changes"}:      {feature: HostFeatureDownloaderSyncChanges},
	{http.MethodPost, "/host/v1/downloaders/add"}:         {feature: HostFeatureDownloaderControl},
	{http.MethodPost, "/host/v1/downloaders/transfer"}:    {feature: HostFeatureDownloaderControl},
	{http.MethodPost, "/host/v1/downloaders/files"}:       {feature: HostFeatureDownloaderFiles},
	{http.MethodGet, "/host/v1/download/context"}:         {feature: HostFeatureDownloadContext},

	// 外网代发 / 存储桥 / 受控存储删除
	{http.MethodPost, "/host/v1/net/fetch"}:           {feature: HostFeatureNetFetch},
	{http.MethodGet, "/host/v1/directories"}:          {feature: HostFeatureStorageBridge},
	{http.MethodGet, "/host/v1/storage/list"}:         {feature: HostFeatureStorageBridge},
	{http.MethodGet, "/host/v1/storage/read"}:         {feature: HostFeatureStorageBridge},
	{http.MethodPost, "/host/v1/storage/write"}:       {feature: HostFeatureStorageBridge},
	{http.MethodPost, "/host/v1/storage/delete-file"}: {feature: HostFeatureStorageDelete},
	{http.MethodPost, "/host/v1/storage/delete-dir"}:  {feature: HostFeatureStorageDelete},
	{http.MethodPost, "/host/v1/storage/move"}:        {feature: HostFeatureStorageMove},

	// 媒体识别 / 本地刮削 / 刷新 / 存在性 / 元数据桥
	{http.MethodPost, "/host/v1/media/recognize"}:      {feature: HostFeatureMediaRecognize},
	{http.MethodPost, "/host/v1/media/scrape/local"}:   {feature: HostFeatureMediaScrapeLocal},
	{http.MethodPost, "/host/v1/mediaserver/refresh"}:  {feature: HostFeatureMediaServerRefresh},
	{http.MethodGet, "/host/v1/mediaserver/servers"}:   {feature: HostFeatureMediaServerLibraryMedia, alwaysWrap404: true},
	{http.MethodPost, "/host/v1/mediaserver/exists"}:   {feature: "mediaserver.exists.v1"},
	{http.MethodPost, "/host/v1/media/exists"}:         {feature: "media.exists.v1"},
	{http.MethodGet, "/host/v1/metadata/options"}:      {feature: "metadata.options.v1"},
	{http.MethodPost, "/host/v1/metadata/search"}:      {feature: "metadata.search.v1"},
	{http.MethodPost, "/host/v1/metadata/tmdb/match"}:  {feature: "metadata.tmdb.match.v1"},
	{http.MethodPost, "/host/v1/metadata/rss-fetch"}:   {feature: "metadata.rss_fetch.v1"},

	// 年度统计三源只读桥
	{http.MethodGet, "/host/v1/stats/mediaservers"}:       {feature: HostFeatureAnnualStats},
	{http.MethodPost, "/host/v1/stats/mp-annual"}:         {feature: HostFeatureAnnualStats},
	{http.MethodPost, "/host/v1/mediaserver/emby/annual"}: {feature: HostFeatureAnnualStats},
	{http.MethodPost, "/host/v1/mediaserver/plex/annual"}: {feature: HostFeatureAnnualStats},
}

func stripPathQuery(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if idx := strings.IndexAny(p, "?#"); idx >= 0 {
		p = p[:idx]
	}
	return p
}

func lookupCapabilityEndpoint(method, cleanPath string) (capabilityEndpointMeta, bool) {
	m := strings.ToUpper(strings.TrimSpace(method))
	if meta, ok := capabilityExactEndpoints[capabilityEndpointKey{method: m, path: cleanPath}]; ok {
		return meta, true
	}
	return matchDynamicCapabilityEndpoint(m, cleanPath)
}

func matchDynamicCapabilityEndpoint(method, cleanPath string) (capabilityEndpointMeta, bool) {
	// /host/v1/subscribes/{id} | /host/v1/subscribes/{id}/{action}
	if strings.HasPrefix(cleanPath, "/host/v1/subscribes/") {
		rest := strings.Trim(strings.TrimPrefix(cleanPath, "/host/v1/subscribes/"), "/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 1 && isPositiveIntSegment(parts[0]) {
			if len(parts) == 1 && (method == http.MethodGet || method == http.MethodPut) {
				return capabilityEndpointMeta{feature: HostFeatureSubscribeCRUD}, true
			}
			if len(parts) == 2 {
				switch strings.ToLower(parts[1]) {
				case "force-search":
					if method == http.MethodPost {
						return capabilityEndpointMeta{feature: HostFeatureSubscribeCRUD}, true
					}
				case "decisions":
					if method == http.MethodGet {
						return capabilityEndpointMeta{feature: HostFeatureSubscribeCRUD}, true
					}
				case "candidate-evidence":
					if method == http.MethodGet {
						return capabilityEndpointMeta{feature: HostFeatureSubscribeCandidateEvidence}, true
					}
				}
			}
		}
	}

	// /host/v1/library/media/{id}/targets
	if method == http.MethodGet &&
		strings.HasPrefix(cleanPath, "/host/v1/library/media/") &&
		strings.HasSuffix(cleanPath, "/targets") {
		mid := strings.TrimSuffix(strings.TrimPrefix(cleanPath, "/host/v1/library/media/"), "/targets")
		if mid != "" && !strings.Contains(mid, "/") {
			return capabilityEndpointMeta{feature: HostFeatureLibraryLite}, true
		}
	}

	// /host/v1/metadata/tmdb/tv/{id}/episodes 或 /host/v1/metadata/tmdb/{movie|tv}/{id}
	if method == http.MethodGet && strings.HasPrefix(cleanPath, "/host/v1/metadata/tmdb/") {
		rest := strings.Trim(strings.TrimPrefix(cleanPath, "/host/v1/metadata/tmdb/"), "/")
		parts := strings.Split(rest, "/")
		if len(parts) == 3 && strings.EqualFold(parts[0], "tv") && isPositiveIntSegment(parts[1]) && strings.EqualFold(parts[2], "episodes") {
			return capabilityEndpointMeta{feature: HostFeatureTMDBTVEpisodes}, true
		}
		if len(parts) == 2 && (strings.EqualFold(parts[0], "movie") || strings.EqualFold(parts[0], "tv")) && isPositiveIntSegment(parts[1]) {
			return capabilityEndpointMeta{feature: "metadata.tmdb.v1"}, true
		}
	}

	// /host/v1/metadata/douban/{id}
	if method == http.MethodGet && strings.HasPrefix(cleanPath, "/host/v1/metadata/douban/") {
		rest := strings.Trim(strings.TrimPrefix(cleanPath, "/host/v1/metadata/douban/"), "/")
		if rest != "" && !strings.Contains(rest, "/") {
			return capabilityEndpointMeta{feature: "metadata.douban.v1"}, true
		}
	}

	// /host/v1/mediaserver/servers/{server}/...
	if strings.HasPrefix(cleanPath, "/host/v1/mediaserver/servers/") {
		rest := strings.Trim(strings.TrimPrefix(cleanPath, "/host/v1/mediaserver/servers/"), "/")
		parts := strings.Split(rest, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] == "libraries" && method == http.MethodGet {
			return capabilityEndpointMeta{feature: HostFeatureMediaServerLibraryMedia}, true
		}
		if len(parts) == 4 && parts[0] != "" && parts[1] == "libraries" && parts[2] != "" && parts[3] == "items" && method == http.MethodGet {
			return capabilityEndpointMeta{feature: HostFeatureMediaServerLibraryMedia}, true
		}
		if len(parts) == 4 && parts[0] != "" && parts[1] == "items" && parts[2] != "" && parts[3] == "image" && method == http.MethodGet {
			return capabilityEndpointMeta{feature: HostFeatureMediaServerLibraryMedia}, true
		}
		if len(parts) == 4 && parts[0] != "" && parts[1] == "libraries" && parts[2] != "" && parts[3] == "primary-image" && method == http.MethodPost {
			return capabilityEndpointMeta{feature: HostFeatureMediaServerLibraryArtworkWrite}, true
		}
	}

	// /host/v1/plugins/{target}/call/{action}
	if method == http.MethodPost && strings.HasPrefix(cleanPath, "/host/v1/plugins/") {
		rest := strings.TrimPrefix(cleanPath, "/host/v1/plugins/")
		if idx := strings.Index(rest, "/call/"); idx > 0 && idx+len("/call/") < len(rest) {
			return capabilityEndpointMeta{feature: HostFeatureCrossPluginRPC}, true
		}
	}

	return capabilityEndpointMeta{}, false
}

func isPositiveIntSegment(seg string) bool {
	if seg == "" {
		return false
	}
	v, err := strconv.ParseInt(seg, 10, 64)
	return err == nil && v > 0
}

func isStaticSubscribeSubpath(cleanPath string) bool {
	rest := strings.Trim(strings.TrimPrefix(cleanPath, "/host/v1/subscribes/"), "/")
	if rest == "" {
		return false
	}
	firstSeg, _, _ := strings.Cut(rest, "/")
	if firstSeg == "" {
		return false
	}
	_, err := strconv.ParseInt(firstSeg, 10, 64)
	return err != nil
}

func parseHostAPIResponse(rawResp []byte) (APIResponse, bool) {
	trimmed := bytes.TrimSpace(rawResp)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return APIResponse{}, false
	}
	var apiErr APIResponse
	if err := json.Unmarshal(trimmed, &apiErr); err != nil {
		return APIResponse{}, false
	}
	return apiErr, true
}

// isUnregisteredRouteNotFound 严格区分「旧宿主路由/能力端点未注册 404」与「端点已存在但目标业务资源不存在 404」：
//   - 纯能力探测端点（如 GET /host/v1/capabilities）无业务资源，任意 404 均视为不支持；
//   - 非结构化 JSON 或无 message 字段的 404（如 Go http.ServeMux / Gin 默认 "404 page not found"、空体、HTML 404）视为路由未注册；
//   - 宿主前缀通配路由（/host/v1/subscribes/、/host/v1/library/media/、/host/v1/plugins/）接到旧版本未注册子端点时
//     返回的精确路由兜底 JSON 404 视为路由未注册；
//   - 其余带业务 message 的结构化 JSON 404（如 "订阅不存在"、"未找到对应下载上下文记录" 等）保留为业务 404，绝不误判。
func isUnregisteredRouteNotFound(cleanPath string, apiErr APIResponse, parsedJSON bool, meta capabilityEndpointMeta) bool {
	if meta.alwaysWrap404 {
		return true
	}
	msg := strings.TrimSpace(apiErr.Message)
	if !parsedJSON || msg == "" {
		return true
	}
	if strings.EqualFold(msg, "404 page not found") || strings.EqualFold(msg, "page not found") {
		return true
	}
	if strings.HasPrefix(cleanPath, "/host/v1/subscribes/") {
		if msg == "未找到对应订阅能力端点" || msg == "无效的订阅路径" {
			return true
		}
		if msg == "无效的订阅 ID" && isStaticSubscribeSubpath(cleanPath) {
			return true
		}
	}
	if strings.HasPrefix(cleanPath, "/host/v1/library/media/") &&
		strings.HasPrefix(msg, "路径格式应为 /host/v1/library/media/") {
		return true
	}
	if strings.HasPrefix(cleanPath, "/host/v1/mediaserver/servers/") &&
		strings.HasPrefix(msg, "路径格式应为 /host/v1/mediaserver/servers/") {
		return true
	}
	if strings.HasPrefix(cleanPath, "/host/v1/plugins/") &&
		strings.HasPrefix(msg, "路径格式应为 /host/v1/plugins/") {
		return true
	}
	return false
}

func parseRetryAfterHeaderValue(raw string, now time.Time) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if fsecs, err := strconv.ParseFloat(s, 64); err == nil {
		if fsecs <= 0 || math.IsNaN(fsecs) || math.IsInf(fsecs, 0) {
			return 0
		}
		return time.Duration(math.Ceil(fsecs)) * time.Second
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ts, err := http.ParseTime(s); err == nil {
		if d := ts.Sub(now); d > 0 {
			return d.Round(time.Second)
		}
	}
	return 0
}

func parseHostRateLimitPayload(rawResp []byte) (code string, message string, retryAfter time.Duration) {
	trimmed := bytes.TrimSpace(rawResp)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", 0
	}
	var payload struct {
		Code       string  `json:"code"`
		Message    string  `json:"message"`
		RetryAfter float64 `json:"retry_after"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return "", "", 0
	}
	code = strings.TrimSpace(payload.Code)
	message = strings.TrimSpace(payload.Message)
	if payload.RetryAfter > 0 && !math.IsNaN(payload.RetryAfter) && !math.IsInf(payload.RetryAfter, 0) {
		retryAfter = time.Duration(math.Ceil(payload.RetryAfter)) * time.Second
	}
	return code, message, retryAfter
}

func parseHostConfigConflictPayload(rawResp []byte) (currentRev string, etag string) {
	trimmed := bytes.TrimSpace(rawResp)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", ""
	}
	var payload struct {
		CurrentRevision any    `json:"current_revision"`
		ETag            string `json:"etag"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return "", ""
	}
	etag = strings.TrimSpace(payload.ETag)
	switch v := payload.CurrentRevision.(type) {
	case string:
		currentRev = strings.TrimSpace(v)
	case float64:
		if v >= 0 && math.Trunc(v) == v {
			currentRev = strconv.FormatUint(uint64(v), 10)
		}
	}
	return currentRev, etag
}

func formatHostStatusError(method, path string, resp *http.Response, rawResp []byte) error {
	statusCode := 0
	if resp != nil {
		statusCode = resp.StatusCode
	}
	apiErr, parsedJSON := parseHostAPIResponse(rawResp)
	msg := strings.TrimSpace(apiErr.Message)
	if !parsedJSON || msg == "" {
		msg = strings.TrimSpace(string(rawResp))
	}
	stErr := &hostStatusError{statusCode: statusCode, message: msg}

	if statusCode == http.StatusPreconditionFailed {
		var hdrRev, hdrETag string
		if resp != nil {
			hdrRev = strings.TrimSpace(resp.Header.Get(HeaderConfigRevision))
			hdrETag = strings.TrimSpace(resp.Header.Get(HeaderETag))
		}
		bodyRev, bodyETag := parseHostConfigConflictPayload(rawResp)
		curRev := hdrRev
		if curRev == "" {
			curRev = bodyRev
		}
		curETag := hdrETag
		if curETag == "" {
			curETag = bodyETag
		}
		if curRev == "" {
			curRev = curETag
		}
		if stripPathQuery(path) == "/host/v1/config" || curRev != "" || curETag != "" {
			return &ConfigConflictError{
				StatusCode:      statusCode,
				CurrentRevision: curRev,
				CurrentETag:     curETag,
				Message:         msg,
				status:          stErr,
			}
		}
	}

	if statusCode == http.StatusTooManyRequests {
		code, rlMsg, retryAfter := parseHostRateLimitPayload(rawResp)
		if rlMsg != "" {
			msg = rlMsg
			stErr.message = rlMsg
		}
		if retryAfter <= 0 && resp != nil {
			retryAfter = parseRetryAfterHeaderValue(resp.Header.Get("Retry-After"), time.Now())
		}
		if code == "" {
			code = HostErrorCodeRateLimited
		}
		return &HostRateLimitError{
			StatusCode: statusCode,
			Code:       code,
			Message:    msg,
			RetryAfter: retryAfter,
			status:     stErr,
		}
	}

	if strings.EqualFold(strings.TrimSpace(apiErr.Code), HostErrorCodeResponseTooLarge) {
		return fmt.Errorf("%w: %w", ErrResponseTooLarge, stErr)
	}

	cleanPath := stripPathQuery(path)
	if meta, ok := lookupCapabilityEndpoint(method, cleanPath); ok {
		switch statusCode {
		case http.StatusMethodNotAllowed, http.StatusNotImplemented:
			return fmt.Errorf("%w: %w", ErrUnsupportedCapability, stErr)
		case http.StatusNotFound:
			if isUnregisteredRouteNotFound(cleanPath, apiErr, parsedJSON, meta) {
				return fmt.Errorf("%w: %w", ErrUnsupportedCapability, stErr)
			}
		}
	}
	return stErr
}
