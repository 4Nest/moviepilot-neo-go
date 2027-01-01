package pluginhost

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	defaultSiteFetchUA               = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	defaultSiteFetchTimeout          = 18 * time.Second
	maxSiteFetchTimeout              = 30 * time.Second
	maxSiteFetchBodyBytes            = 8 << 20 // 8 MiB
	defaultSiteFetchRateLimitMaxWait = 5 * time.Second
	maxSiteFetchRetryAfter           = 30 * time.Minute
)

// siteFetchAllowLoopbackForTest 仅用于包内单元测试连接 httptest.NewServer，生产路径始终为 false。
var siteFetchAllowLoopbackForTest bool

// siteFetchRateLimitMaxWait 控制插件站点代发在触发站点访问频率流控时的平滑等待上限，避免单次 RPC 长时间挂起。
var siteFetchRateLimitMaxWait = defaultSiteFetchRateLimitMaxWait

type siteFetchError struct {
	status        int
	code          string
	retryAfterSec int
	msg           string
}

func (e *siteFetchError) Error() string {
	return e.msg
}

func siteRateLimitDomain(profile *SiteFetchProfile, targetURL *url.URL) string {
	if profile != nil {
		if d := strings.TrimSpace(profile.Domain); d != "" {
			return d
		}
		if u := strings.TrimSpace(profile.URL); u != "" {
			return u
		}
	}
	if targetURL != nil {
		return strings.TrimSpace(targetURL.Hostname())
	}
	return ""
}

func effectiveSiteRateLimitMaxWait(timeout time.Duration) time.Duration {
	maxWait := siteFetchRateLimitMaxWait
	if maxWait < 0 {
		maxWait = 0
	}
	if timeout > 0 {
		half := timeout / 2
		if half < maxWait {
			maxWait = half
		}
	}
	return maxWait
}

func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	sec := int(math.Ceil(d.Seconds()))
	if sec < 1 {
		sec = 1
	}
	return sec
}

func parseSiteRetryAfterHeader(raw string, now time.Time) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > maxSiteFetchRetryAfter {
			return maxSiteFetchRetryAfter
		}
		return d
	}
	if ts, err := http.ParseTime(s); err == nil {
		d := ts.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxSiteFetchRetryAfter {
			return maxSiteFetchRetryAfter
		}
		return d
	}
	return 0
}

func waitSiteRateLimitBeforeRequest(ctx context.Context, limiter SiteRateLimiter, profile *SiteFetchProfile, targetURL *url.URL, timeout time.Duration) error {
	if limiter == nil || profile == nil {
		return nil
	}
	rateDomain := siteRateLimitDomain(profile, targetURL)
	if rateDomain == "" {
		return nil
	}
	maxWait := effectiveSiteRateLimitMaxWait(timeout)
	limited, reason, retryAfter := limiter.WaitSiteRateLimit(
		ctx,
		rateDomain,
		profile.LimitInterval,
		profile.LimitCount,
		profile.LimitSeconds,
		maxWait,
	)
	if !limited {
		return nil
	}
	if reason == "context_cancelled" && ctx.Err() != nil {
		return &siteFetchError{
			status: http.StatusGatewayTimeout,
			msg:    "站点代发等待流控期间被取消或超时",
		}
	}
	sec := retryAfterSeconds(retryAfter)
	if sec <= 0 {
		sec = 1
	}
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "触发站点访问频率流控"
	}
	return &siteFetchError{
		status:        http.StatusTooManyRequests,
		code:          pluginsdk.HostErrorCodeRateLimited,
		retryAfterSec: sec,
		msg:           fmt.Sprintf("%s，请在 %d 秒后重试", msg, sec),
	}
}

func recordUpstreamSiteRateLimit(ctx context.Context, limiter SiteRateLimiter, profile *SiteFetchProfile, targetURL *url.URL, resp *http.Response, reason string) int {
	var parsedRA time.Duration
	if resp != nil {
		parsedRA = parseSiteRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now())
	}
	effective := parsedRA
	if limiter != nil && profile != nil {
		if rateDomain := siteRateLimitDomain(profile, targetURL); rateDomain != "" {
			if backoff := limiter.RecordSiteRateLimit(context.WithoutCancel(ctx), rateDomain, parsedRA, reason); backoff > effective {
				effective = backoff
			}
		}
	}
	return retryAfterSeconds(effective)
}

func executeSiteFetch(ctx context.Context, provider SiteProfileProvider, req pluginsdk.SiteFetchRequest) (*pluginsdk.SiteFetchResponse, error) {
	if provider == nil {
		return nil, &siteFetchError{status: http.StatusServiceUnavailable, msg: "站点代发网关未配置"}
	}
	if req.SiteID <= 0 {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "site_id 必须为正整数"}
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("仅支持 GET/POST 方法，拒绝 %s", method)}
	}

	targetMode := strings.ToLower(strings.TrimSpace(req.Target))
	if targetMode == "" {
		targetMode = pluginsdk.SiteFetchTargetWeb
	}
	if targetMode != pluginsdk.SiteFetchTargetWeb && targetMode != pluginsdk.SiteFetchTargetAPI {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("仅支持 web/api 目标通道，拒绝 %q", req.Target)}
	}

	profile, err := provider.GetSiteFetchProfile(ctx, req.SiteID)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusInternalServerError, msg: fmt.Sprintf("查询站点配置失败: %v", err)}
	}
	if profile == nil {
		return nil, &siteFetchError{status: http.StatusNotFound, msg: fmt.Sprintf("站点 %d 不存在", req.SiteID)}
	}

	var apiAuthHeader, apiAuthValue string
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		var authErr *siteFetchError
		apiAuthHeader, apiAuthValue, authErr = resolveSiteAPIAuth(profile)
		if authErr != nil {
			return nil, authErr
		}
	}

	baseParsed, targetParsed, apiPathPrefix, err := resolveAndValidateSiteURL(ctx, profile, targetMode, req.URL)
	if err != nil {
		return nil, err
	}

	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 && profile.Timeout > 0 {
		timeout = time.Duration(profile.Timeout) * time.Second
	}
	if timeout <= 0 {
		timeout = defaultSiteFetchTimeout
	}
	if timeout > maxSiteFetchTimeout {
		timeout = maxSiteFetchTimeout
	}

	ua := strings.TrimSpace(profile.UA)
	if ua == "" {
		ua = defaultSiteFetchUA
	}

	cookie := strings.TrimSpace(profile.Cookie)

	checkRedirect := func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("超过最大允许重定向次数 (5)")
		}
		if err := validateSameSiteTarget(baseParsed, r.URL); err != nil {
			return err
		}
		if targetMode == pluginsdk.SiteFetchTargetAPI {
			if err := rejectSuspiciousAPIPath(r.URL.EscapedPath(), r.URL); err != nil {
				return err
			}
			if apiPathPrefix != "" {
				if err := validateAPIPathPrefix(apiPathPrefix, r.URL); err != nil {
					return err
				}
			}
		}
		if !siteFetchAllowLoopbackForTest {
			if err := validateExternalFetchURLOpts(r.Context(), r.URL.String(), siteProfileUsesProxy(profile)); err != nil {
				return err
			}
		}
		r.Header.Set("User-Agent", ua)
		if targetMode == pluginsdk.SiteFetchTargetAPI {
			r.Header.Del("Cookie")
			r.Header.Del("Authorization")
			r.Header.Del("X-API-Key")
			r.Header.Set(apiAuthHeader, apiAuthValue)
		} else {
			r.Header.Del("X-API-Key")
			if cookie != "" {
				r.Header.Set("Cookie", cookie)
			} else {
				r.Header.Del("Cookie")
			}
		}
		return nil
	}

	cli, closeIdle := buildSiteFetchHTTPClient(timeout, profile, checkRedirect)
	if closeIdle != nil {
		defer closeIdle()
	}

	var bodyReader io.Reader
	if method == http.MethodPost && req.Body != "" {
		bodyReader = strings.NewReader(req.Body)
	}
	hreq, err := http.NewRequestWithContext(ctx, method, targetParsed.String(), bodyReader)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: sanitizeSiteFetchErrMsg(err.Error(), profile)}
	}

	// 严格过滤自定义请求头：API 通道仅允许白名单非敏感头，Web 通道屏蔽凭据、逐跳与路径/方法覆写头
	for k, v := range req.Headers {
		tk := strings.TrimSpace(k)
		kl := strings.ToLower(tk)
		if tk == "" {
			continue
		}
		if targetMode == pluginsdk.SiteFetchTargetAPI {
			if !isAllowedAPISiteFetchHeader(kl) {
				continue
			}
		} else if isBlockedWebSiteFetchHeader(kl) {
			continue
		}
		hreq.Header.Set(tk, v)
	}
	hreq.Header.Set("User-Agent", ua)
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		if hreq.Header.Get("Accept") == "" {
			hreq.Header.Set("Accept", "application/json")
		}
		hreq.Header.Del("Cookie")
		hreq.Header.Del("Authorization")
		hreq.Header.Del("X-API-Key")
		hreq.Header.Set(apiAuthHeader, apiAuthValue)
	} else if cookie != "" {
		hreq.Header.Set("Cookie", cookie)
	}

	limiter, _ := provider.(SiteRateLimiter)
	if rlErr := waitSiteRateLimitBeforeRequest(ctx, limiter, profile, targetParsed, timeout); rlErr != nil {
		return nil, rlErr
	}

	resp, err := cli.Do(hreq)
	if err != nil {
		status := http.StatusBadGateway
		if isSameSiteOrSSRFError(err) {
			status = http.StatusForbidden
		}
		return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(err.Error(), profile)}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		recordUpstreamSiteRateLimit(ctx, limiter, profile, targetParsed, resp, "插件 SiteFetch 上游返回 HTTP 429 限流")
	}

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxSiteFetchBodyBytes+1))
	if rerr != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("读取站点响应失败: %v", rerr), profile)}
	}
	if len(raw) > maxSiteFetchBodyBytes {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("站点响应体超过最大限制 (%d MiB)", maxSiteFetchBodyBytes>>20)}
	}

	// 严格响应头白名单投影：剥离 Set-Cookie / Set-Cookie2 等敏感响应头
	outHeaders := make(map[string]string)
	for _, k := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Retry-After", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			outHeaders[k] = v
		}
	}

	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		u := *resp.Request.URL
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		finalURL = u.String()
	}

	contentType := resp.Header.Get("Content-Type")
	siteResp := &pluginsdk.SiteFetchResponse{
		StatusCode:  resp.StatusCode,
		FinalURL:    finalURL,
		ContentType: contentType,
		Headers:     outHeaders,
	}
	if shouldBase64EncodeSiteFetchBody(contentType, raw) {
		siteResp.Body = ""
		siteResp.BodyBase64 = base64.StdEncoding.EncodeToString(raw)
		siteResp.BodyEncoding = pluginsdk.SiteFetchBodyEncodingBase64
	} else {
		siteResp.Body = string(raw)
		siteResp.BodyBase64 = ""
		siteResp.BodyEncoding = pluginsdk.SiteFetchBodyEncodingText
	}
	return siteResp, nil
}

func normalizeSiteFetchMediaType(contentType string) string {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(ct); err == nil {
		return strings.ToLower(strings.TrimSpace(mediaType))
	}
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = ct[:idx]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func isTextSiteFetchMediaType(mediaType string) bool {
	if mediaType == "" {
		return true
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	if strings.HasPrefix(mediaType, "image/") ||
		strings.HasPrefix(mediaType, "audio/") ||
		strings.HasPrefix(mediaType, "video/") ||
		strings.HasPrefix(mediaType, "font/") ||
		strings.HasPrefix(mediaType, "multipart/") {
		return false
	}
	switch mediaType {
	case "application/json",
		"application/xml",
		"application/xhtml+xml",
		"application/javascript",
		"application/x-javascript",
		"application/ecmascript",
		"application/x-www-form-urlencoded",
		"application/graphql":
		return true
	}
	if strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml") {
		return true
	}
	return false
}

func shouldBase64EncodeSiteFetchBody(contentType string, raw []byte) bool {
	if !utf8.Valid(raw) {
		return true
	}
	mediaType := normalizeSiteFetchMediaType(contentType)
	return !isTextSiteFetchMediaType(mediaType)
}

func isAllowedAPISiteFetchHeader(kl string) bool {
	switch kl {
	case "accept", "accept-language", "content-type", "if-none-match", "if-modified-since", "x-requested-with":
		return true
	default:
		return false
	}
}

func isBlockedWebSiteFetchHeader(kl string) bool {
	switch kl {
	case "host", "content-length", "cookie", "cookie2", "user-agent",
		"authorization", "proxy-authorization", "x-api-key",
		"connection", "proxy-connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade",
		"x-original-url", "x-rewrite-url", "x-forwarded-host", "x-forwarded-for", "x-forwarded-proto", "x-forwarded-prefix", "forwarded",
		"x-http-method-override", "x-method-override", "x-http-method":
		return true
	}
	return strings.HasPrefix(kl, "x-mp-")
}

type siteAPIAuthSpec struct {
	headerName     string
	valuePrefix    string
	preferToken    bool
	allowToken     bool
	allowAPIKey    bool
}

// siteAPIAuthSpecs 是站点 Schema API 能力的唯一权威数据源（Single Source of Truth）：
// 同时驱动 SiteSummary.SupportsAPI、SiteSummary.HasAPIKey 的 Token 回退以及 resolveSiteAPIAuth，
// 确保能力探测与 SiteFetch(TargetAPI) 行为 100% 一致。
var siteAPIAuthSpecs = map[string]siteAPIAuthSpec{
	// SunnyPT API 严格要求仅使用站点设置的 API Key 通过 X-API-Key 传输，不得混用 JWT/Token 或发送 Authorization。
	"sunnypt": {
		headerName:  "X-API-Key",
		allowAPIKey: true,
		allowToken:  false,
	},
	"mtorrent": {
		headerName:  "x-api-key",
		allowAPIKey: true,
		allowToken:  true,
	},
	"hddolby": {
		headerName:  "x-api-key",
		allowAPIKey: true,
		allowToken:  true,
	},
	"piggo": {
		headerName:  "Authorization",
		valuePrefix: "Bearer ",
		allowAPIKey: true,
		allowToken:  true,
	},
	"unit3d": {
		headerName:  "Authorization",
		valuePrefix: "Bearer ",
		allowAPIKey: true,
		allowToken:  true,
	},
	"rousipro": {
		headerName:  "Authorization",
		valuePrefix: "Bearer ",
		preferToken: true,
		allowAPIKey: true,
		allowToken:  true,
	},
	"hdarea": {
		headerName:  "Authorization",
		valuePrefix: "Bearer ",
		preferToken: true,
		allowAPIKey: true,
		allowToken:  true,
	},
	"fluxtorrent": {
		headerName:  "Authorization",
		valuePrefix: "Bearer ",
		preferToken: true,
		allowAPIKey: true,
		allowToken:  true,
	},
	"colapt": {
		headerName:  "Authorization",
		valuePrefix: "Bearer ",
		preferToken: true,
		allowAPIKey: true,
		allowToken:  true,
	},
	"gazelle": {
		headerName:  "Authorization",
		allowAPIKey: true,
		allowToken:  true,
	},
}

func lookupSiteAPIAuthSpec(schema string) (siteAPIAuthSpec, bool) {
	spec, ok := siteAPIAuthSpecs[strings.ToLower(strings.TrimSpace(schema))]
	return spec, ok
}

// SchemaSupportsAPI 返回指定站点 Schema 是否支持 SiteFetch(TargetAPI) 通道（与 resolveSiteAPIAuth 共用单一数据源）。
func SchemaSupportsAPI(schema string) bool {
	_, ok := lookupSiteAPIAuthSpec(schema)
	return ok
}

// SchemaAcceptsTokenAsAPIKey 返回指定站点 Schema 在 APIKey 留空时是否将站点 Token 视为有效 API 凭据。
func SchemaAcceptsTokenAsAPIKey(schema string) bool {
	spec, ok := lookupSiteAPIAuthSpec(schema)
	return ok && spec.allowToken
}

// SanitizeAPIURLHost 对站点 API 基址执行严格脱敏投影：仅返回小写规范化主机名（不含 scheme、userinfo、port、path、query、fragment）。
// 非法或包含空白/控制字符时 Fail-Closed 返回空字符串。
func SanitizeAPIURLHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	candidate := s
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u == nil {
		return ""
	}
	host := normalizeSiteHost(u.Hostname())
	if host == "" || strings.ContainsAny(host, " \t\r\n@?/#\\") {
		return ""
	}
	return host
}

// SanitizeSiteSummaryURL 对站点原始 URL 执行严格脱敏规范化：
//   - 仅允许 http / https 协议；
//   - 严格剥离 userinfo（账号密码）、query（可能含 passkey/token/authkey）与 fragment；
//   - 仅保留干净的 scheme://host[:port][path]；非法或空值 Fail-Closed 返回空字符串。
func SanitizeSiteSummaryURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	u, err := url.Parse(s)
	if err != nil || u == nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := normalizeSiteHost(u.Hostname())
	if host == "" || strings.ContainsAny(host, " \t\r\n@?/#\\") {
		return ""
	}
	hostPort := host
	if port := strings.TrimSpace(u.Port()); port != "" {
		pNum, pErr := strconv.Atoi(port)
		if pErr != nil || pNum < 1 || pNum > 65535 {
			return ""
		}
		hostPort = net.JoinHostPort(host, strconv.Itoa(pNum))
	} else if strings.Contains(host, ":") {
		// IPv6 字面量地址需保留方括号
		hostPort = "[" + host + "]"
	}
	cleanPath := u.EscapedPath()
	if strings.ContainsAny(cleanPath, "?#\\") {
		return ""
	}
	clean := &url.URL{
		Scheme: scheme,
		Host:   hostPort,
		Path:   u.Path,
	}
	return clean.String()
}

func resolveSiteAPIAuth(profile *SiteFetchProfile) (headerName string, headerValue string, err *siteFetchError) {
	missingAPIKeyErr := func() *siteFetchError {
		return &siteFetchError{status: http.StatusBadRequest, msg: "站点未配置 API Key，请在站点设置中填写"}
	}
	if profile == nil {
		return "", "", missingAPIKeyErr()
	}
	apiKey := strings.TrimSpace(profile.APIKey)
	token := strings.TrimSpace(profile.Token)
	rawSchema := strings.TrimSpace(profile.Schema)
	spec, ok := lookupSiteAPIAuthSpec(rawSchema)
	if !ok {
		// 仅允许显式声明的 API 协议架构，未知或纯网页站点 Fail-Closed 拒绝；
		// 当站点已配置 API Key/Token 时明确指出 Schema 不支持 API 通道，避免误报“未配置 API Key”。
		if apiKey == "" && token == "" {
			return "", "", missingAPIKeyErr()
		}
		schemaLabel := rawSchema
		if schemaLabel == "" {
			schemaLabel = "<empty>"
		}
		return "", "", &siteFetchError{
			status: http.StatusBadRequest,
			msg:    fmt.Sprintf("站点 Schema (%s) 不支持 API 通道", schemaLabel),
		}
	}

	var val string
	if spec.preferToken {
		if spec.allowToken && token != "" {
			val = token
		} else if spec.allowAPIKey {
			val = apiKey
		}
	} else {
		if spec.allowAPIKey && apiKey != "" {
			val = apiKey
		} else if spec.allowToken {
			val = token
		}
	}
	if val == "" {
		return "", "", missingAPIKeyErr()
	}
	return spec.headerName, spec.valuePrefix + val, nil
}

func resolveAndValidateSiteURL(ctx context.Context, profile *SiteFetchProfile, targetMode string, rawTarget string) (baseParsed *url.URL, targetParsed *url.URL, apiPathPrefix string, err error) {
	baseRaw := ""
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		baseRaw = strings.TrimSpace(profile.APIURL)
		if baseRaw == "" {
			return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "同域校验拦截：该站点未配置可信 API 基址，禁止使用 api 通道"}
		}
	} else {
		baseRaw = strings.TrimSpace(profile.URL)
		if baseRaw == "" && strings.TrimSpace(profile.Domain) != "" {
			dom := strings.TrimSpace(profile.Domain)
			if strings.Contains(dom, "://") {
				baseRaw = dom
			} else {
				baseRaw = "https://" + dom
			}
		}
	}
	if baseRaw == "" {
		return nil, nil, "", &siteFetchError{status: http.StatusBadRequest, msg: "站点未配置有效地址"}
	}

	baseParsed, err = url.Parse(baseRaw)
	if err != nil || baseParsed.Hostname() == "" {
		return nil, nil, "", &siteFetchError{status: http.StatusBadRequest, msg: "站点主地址配置无效"}
	}
	baseScheme := strings.ToLower(strings.TrimSpace(baseParsed.Scheme))
	if baseScheme != "http" && baseScheme != "https" {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("站点主地址协议不受支持: %q", baseParsed.Scheme)}
	}
	if targetMode == pluginsdk.SiteFetchTargetAPI && !siteFetchAllowLoopbackForTest && baseScheme != "https" && !isExplicitlyAllowedPrivateAPIHTTP(ctx, baseParsed) {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "同域校验拦截：API 通道仅允许使用 HTTPS 协议"}
	}
	if baseParsed.User != nil {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "禁止站点 URL 内嵌用户名/密码凭据"}
	}

	if targetMode == pluginsdk.SiteFetchTargetAPI {
		apiPathPrefix = normalizeAPIPathPrefix(baseParsed.Path)
	}

	trimmedTarget := strings.TrimSpace(rawTarget)
	if trimmedTarget == "" {
		cp := *baseParsed
		targetParsed = &cp
	} else {
		parsed, perr := url.Parse(trimmedTarget)
		if perr != nil {
			return nil, nil, "", &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("无效目标 URL: %v", perr)}
		}
		if parsed.Scheme == "" {
			if parsed.Host != "" || parsed.User != nil || strings.HasPrefix(trimmedTarget, "//") {
				return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "禁止使用协议相对 URL 跨站访问"}
			}
			if targetMode == pluginsdk.SiteFetchTargetAPI {
				if err := rejectSuspiciousAPIPath(trimmedTarget, parsed); err != nil {
					return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
				}
				if apiPathPrefix != "" {
					relPath := parsed.Path
					if relPath != "" && !strings.HasPrefix(relPath, "/") {
						relPath = "/" + relPath
					}
					joinedPath := apiPathPrefix
					if relPath != "" && relPath != "/" {
						if relPath == apiPathPrefix || strings.HasPrefix(relPath, apiPathPrefix+"/") {
							joinedPath = relPath
						} else {
							joinedPath = apiPathPrefix + "/" + strings.TrimLeft(relPath, "/")
						}
					}
					cp := *baseParsed
					cp.Path = joinedPath
					cp.RawPath = ""
					cp.RawQuery = parsed.RawQuery
					cp.Fragment = ""
					targetParsed = &cp
				} else {
					targetParsed = baseParsed.ResolveReference(parsed)
				}
			} else {
				targetParsed = baseParsed.ResolveReference(parsed)
			}
		} else {
			if targetMode == pluginsdk.SiteFetchTargetAPI {
				if err := rejectSuspiciousAPIPath(parsed.EscapedPath(), parsed); err != nil {
					return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
				}
			}
			targetParsed = parsed
		}
	}

	if err := validateSameSiteTarget(baseParsed, targetParsed); err != nil {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
	}
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		if err := rejectSuspiciousAPIPath(targetParsed.EscapedPath(), targetParsed); err != nil {
			return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
		}
		if apiPathPrefix != "" {
			if err := validateAPIPathPrefix(apiPathPrefix, targetParsed); err != nil {
				return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
			}
			targetParsed.Path = path.Clean("/" + targetParsed.Path)
			targetParsed.RawPath = ""
		}
	}
	if !siteFetchAllowLoopbackForTest {
		if err := validateExternalFetchURLOpts(ctx, targetParsed.String(), siteProfileUsesProxy(profile)); err != nil {
			status := http.StatusBadGateway
			if isSameSiteOrSSRFError(err) {
				status = http.StatusForbidden
			}
			return nil, nil, "", &siteFetchError{status: status, msg: err.Error()}
		}
	}
	return baseParsed, targetParsed, apiPathPrefix, nil
}

func normalizeAPIPathPrefix(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" || p == "/" {
		return ""
	}
	cleaned := path.Clean("/" + p)
	if cleaned == "/" || cleaned == "." {
		return ""
	}
	return strings.TrimRight(cleaned, "/")
}

func rejectSuspiciousAPIPath(rawTarget string, parsed *url.URL) error {
	rawPathPart := rawTarget
	if idx := strings.IndexAny(rawPathPart, "?#"); idx >= 0 {
		rawPathPart = rawPathPart[:idx]
	}
	rawLower := strings.ToLower(rawPathPart)
	if strings.Contains(rawLower, "\\") ||
		strings.Contains(rawLower, ";") ||
		strings.Contains(rawLower, "//") ||
		strings.Contains(rawLower, "%2f") ||
		strings.Contains(rawLower, "%5c") ||
		strings.Contains(rawLower, "%2e") ||
		strings.Contains(rawLower, "%3b") ||
		strings.Contains(rawLower, "%25") ||
		strings.Contains(rawLower, "%00") {
		return fmt.Errorf("%w：API 路径包含禁止的编码、矩阵参数或穿越字符", errSameSitePolicyBlocked)
	}
	if parsed != nil {
		if strings.Contains(parsed.Path, "//") || strings.Contains(parsed.Path, ";") || strings.Contains(parsed.Path, "\\") {
			return fmt.Errorf("%w：API 路径包含禁止的分隔或穿越字符", errSameSitePolicyBlocked)
		}
		for _, seg := range strings.Split(parsed.Path, "/") {
			if seg == "." || seg == ".." {
				return fmt.Errorf("%w：禁止 API 路径穿越", errSameSitePolicyBlocked)
			}
		}
	}
	return nil
}

func validateAPIPathPrefix(apiPathPrefix string, targetParsed *url.URL) error {
	if apiPathPrefix == "" {
		return nil
	}
	if targetParsed == nil {
		return fmt.Errorf("%w：API 目标路径不能为空", errSameSitePolicyBlocked)
	}
	if err := rejectSuspiciousAPIPath(targetParsed.EscapedPath(), targetParsed); err != nil {
		return err
	}
	cleaned := path.Clean("/" + targetParsed.Path)
	if cleaned != apiPathPrefix && !strings.HasPrefix(cleaned, apiPathPrefix+"/") {
		return fmt.Errorf("%w：目标路径 %q 超出站点 API 前缀 %q 边界", errSameSitePolicyBlocked, cleaned, apiPathPrefix)
	}
	return nil
}

func validateSameSiteTarget(baseParsed, targetParsed *url.URL) error {
	if targetParsed == nil {
		return fmt.Errorf("%w：目标 URL 不能为空", errSameSitePolicyBlocked)
	}
	scheme := strings.ToLower(strings.TrimSpace(targetParsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w：仅允许 http/https 协议，拒绝 %q", errSameSitePolicyBlocked, targetParsed.Scheme)
	}
	if targetParsed.User != nil {
		return fmt.Errorf("%w：禁止 URL 内嵌用户名/密码凭据", errSameSitePolicyBlocked)
	}
	baseScheme := strings.ToLower(strings.TrimSpace(baseParsed.Scheme))
	if baseScheme == "https" && scheme != "https" {
		return fmt.Errorf("%w：禁止从 HTTPS 站点降级为明文 HTTP", errSameSitePolicyBlocked)
	}
	baseHost := normalizeSiteHost(baseParsed.Hostname())
	targetHost := normalizeSiteHost(targetParsed.Hostname())
	if baseHost == "" || targetHost == "" || baseHost != targetHost {
		return fmt.Errorf("%w：目标域名 %q 与站点配置域名 %q 不一致", errSameSitePolicyBlocked, targetHost, baseHost)
	}
	if effectivePort(baseParsed) != effectivePort(targetParsed) {
		return fmt.Errorf("%w：目标端口与站点配置端口不一致", errSameSitePolicyBlocked)
	}
	return nil
}

func normalizeSiteHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func isAllowedPrivateAPIHTTPTargetIP(ctx context.Context, ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	// 始终拒绝云元数据/链路本地/组播/未指定地址，绝不放行其明文 HTTP API 访问
	if addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	return domain.IsRestrictedIP(ip) && domain.IsAllowedPrivateIP(ctx, ip)
}

// isExplicitlyAllowedPrivateAPIHTTP 判断目标 HTTP API 地址是否属于管理员通过
// IMAGE_PROXY_ALLOWED_PRIVATE_RANGES（含运行期配置与环境变量）显式放行的纯私网/回环目标。
// 保持 Fail-Closed：未配置白名单、解析失败、无记录或任意解析 IP 为公网/链路本地 IP 时一律返回 false，
// 绝不放宽公网 API 强制 HTTPS 要求。
func isExplicitlyAllowedPrivateAPIHTTP(ctx context.Context, u *url.URL) bool {
	if u == nil || !strings.EqualFold(strings.TrimSpace(u.Scheme), "http") {
		return false
	}
	// 未配置任何有效私网白名单时零 DNS IO 立即 Fail-Closed 返回 false
	if !domain.HasAllowedPrivateRanges(ctx) {
		return false
	}
	host := normalizeSiteHost(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return isAllowedPrivateAPIHTTPTargetIP(ctx, net.IP(addr.Unmap().AsSlice()))
	}
	if ip := net.ParseIP(host); ip != nil {
		return isAllowedPrivateAPIHTTPTargetIP(ctx, ip)
	}
	if domain.IsNonCanonicalNumericIPv4Host(host) {
		return false
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ipAddr := range ips {
		if !isAllowedPrivateAPIHTTPTargetIP(ctx, ipAddr.IP) {
			return false
		}
	}
	return true
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func siteProfileUsesProxy(profile *SiteFetchProfile) bool {
	if profile == nil || !profile.Proxy || strings.TrimSpace(profile.ProxyURL) == "" {
		return false
	}
	pu, err := domain.ParseStrictProxyURL(profile.ProxyURL)
	return err == nil && pu != nil
}

func buildSiteFetchHTTPClient(timeout time.Duration, profile *SiteFetchProfile, checkRedirect func(*http.Request, []*http.Request) error) (*http.Client, func()) {
	if profile != nil && profile.Proxy && strings.TrimSpace(profile.ProxyURL) != "" {
		pu, err := domain.ParseStrictProxyURL(profile.ProxyURL)
		if err != nil || pu == nil {
			if err == nil {
				err = domain.ErrInvalidProxyURL
			}
			// 非空但非法的代理地址必须 fail-closed 拒绝出站，严禁回退直连泄露真实出口 IP
			tr := &http.Transport{
				Proxy: func(*http.Request) (*url.URL, error) {
					return nil, err
				},
			}
			return &http.Client{
				Transport:     tr,
				Timeout:       timeout,
				CheckRedirect: checkRedirect,
			}, tr.CloseIdleConnections
		}
		tr := &http.Transport{
			Proxy:                 http.ProxyURL(pu),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
		}
		return &http.Client{
			Transport:     tr,
			Timeout:       timeout,
			CheckRedirect: checkRedirect,
		}, tr.CloseIdleConnections
	}

	if siteFetchAllowLoopbackForTest {
		tr := &http.Transport{
			Proxy:                 nil,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
		}
		return &http.Client{
			Transport:     tr,
			Timeout:       timeout,
			CheckRedirect: checkRedirect,
		}, tr.CloseIdleConnections
	}

	cli := newSSRFSafeHTTPClient(timeout)
	cli.CheckRedirect = checkRedirect
	var closeIdle func()
	if tr, ok := cli.Transport.(*http.Transport); ok && tr != nil {
		closeIdle = tr.CloseIdleConnections
	}
	return cli, closeIdle
}

func isSameSiteOrSSRFError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errExternalFetchPolicy) || errors.Is(err, errSameSitePolicyBlocked)
}

var (
	rePathRSSKeyInText      = regexp.MustCompile(`(?i)(/rss/\d+\.)([A-Za-z0-9_-]+)`)
	rePathTorrentKeyInText  = regexp.MustCompile(`(?i)(/torrents/download/\d+\.)([A-Za-z0-9_-]+)`)
	reTorrentPassKVInText   = regexp.MustCompile(`(?i)\b(torrent_pass|downhash)\s*([=:])\s*([^\s&;,"'<>()\[\]{}]+)`)
)

func sanitizeSiteFetchErrMsg(msg string, profile *SiteFetchProfile, extraSecrets ...string) string {
	out := msg
	replaceSecret := func(secret, placeholder string) {
		if secret != "" && strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, placeholder)
		}
		if trimmed := strings.TrimSpace(secret); trimmed != "" && trimmed != secret && strings.Contains(out, trimmed) {
			out = strings.ReplaceAll(out, trimmed, placeholder)
		}
	}
	if profile != nil {
		for _, secret := range []string{
			profile.Cookie,
			profile.APIKey,
			profile.Token,
			profile.Passkey,
			profile.RSS,
		} {
			replaceSecret(secret, "[REDACTED]")
		}
		if profile.ProxyURL != "" {
			replaceSecret(profile.ProxyURL, "[REDACTED_PROXY]")
		}
	}
	for _, secret := range extraSecrets {
		replaceSecret(secret, "[REDACTED]")
	}
	out = reURLUserInfoInText.ReplaceAllString(out, "$1://******@")
	out = reSensitiveKVInText.ReplaceAllString(out, "$1$2[REDACTED]")
	out = reTorrentPassKVInText.ReplaceAllString(out, "$1$2[REDACTED]")
	out = rePathRSSKeyInText.ReplaceAllString(out, "$1[REDACTED]")
	out = rePathTorrentKeyInText.ReplaceAllString(out, "$1[REDACTED]")
	return out
}
