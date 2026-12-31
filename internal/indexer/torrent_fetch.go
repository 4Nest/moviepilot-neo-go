package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	defaultTorrentFetchUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxTorrentBodyBytes   = 16 << 20
	maxMTorrentRespBytes  = 2 << 20
	maxDetailPageBytes    = 2 << 20
)

var (
	// ErrTorrentNotBencodeHTML 表示站点返回 HTML/XML 登录或风控拦截页而非 .torrent 文件。
	ErrTorrentNotBencodeHTML = errors.New("站点返回登录/拦截页而非种子文件，请检查站点 Cookie 或认证状态")
	// ErrTorrentInvalidContent 表示站点返回内容为空、JSON 错误或非合法 Bencode 种子文件。
	ErrTorrentInvalidContent = errors.New("站点返回内容不是有效的 .torrent 文件")
	// ErrMTorrentAuthFailed 表示 MTorrent 协议换票接口鉴权失败（HTTP 401/403 或业务鉴权码）。
	ErrMTorrentAuthFailed = errors.New("站点换取种子下载链接鉴权失败，请检查站点 API Key")
	// ErrTorrentRedirectBlocked 表示种子抓取或换票重定向命中 SSRF 防护或协议降级策略而被阻断。
	ErrTorrentRedirectBlocked = errors.New("种子重定向目标被安全策略拦截")
	// ErrTorrentSiteMismatch 表示种子链接与所属站点配置域名不匹配，拒绝发送站点凭据。
	ErrTorrentSiteMismatch = errors.New("种子下载链接与所属站点域名不匹配，已拒绝发送站点凭据")

	errTorrentMagnetRedirect = errors.New("magnet redirect")

	torrentFetchLookupMu     sync.RWMutex
	torrentFetchLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
)

// SetTorrentFetchLookupIPAddrForTest 仅供单元测试注入自定义 DNS 解析器（用于验证 DNS Rebinding 防护），返回恢复函数。
func SetTorrentFetchLookupIPAddrForTest(fn func(ctx context.Context, host string) ([]net.IPAddr, error)) func() {
	torrentFetchLookupMu.Lock()
	prev := torrentFetchLookupIPAddr
	if fn == nil {
		torrentFetchLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	} else {
		torrentFetchLookupIPAddr = fn
	}
	torrentFetchLookupMu.Unlock()
	return func() {
		torrentFetchLookupMu.Lock()
		torrentFetchLookupIPAddr = prev
		torrentFetchLookupMu.Unlock()
	}
}

func lookupTorrentIPAddrs(ctx context.Context, host string) ([]net.IPAddr, error) {
	torrentFetchLookupMu.RLock()
	fn := torrentFetchLookupIPAddr
	torrentFetchLookupMu.RUnlock()
	return fn(ctx, host)
}

// TorrentFetchOptions 定义预拉取 .torrent 文件（含 MTorrent genDlToken 换票）的参数。
type TorrentFetchOptions struct {
	URL               string
	Cookie            string
	APIKey            string
	UA                string
	Referer           string
	SiteName          string
	AllowedSiteDomain string
	AllowedSiteURL    string
	ValidateTorrent   func([]byte) error
}

// TorrentFetchResult 表示预拉取种子的结果（.torrent 字节或 magnet 链接）。
type TorrentFetchResult struct {
	TorrentBytes []byte
	Magnet       string
	Exchanged    bool
}

// FallbackBlockCheck 汇总预拉取失败后判断是否禁止按公开直链回退交由下载器直拉的上下文。
type FallbackBlockCheck struct {
	URL        string
	Cookie     string
	APIKey     string
	HasSite    bool
	SitePublic bool
	FetchErr   error
}

// IsMTorrentGenDlTokenURL 判断链接是否为 MTorrent 协议的 /torrent/genDlToken 换票接口地址。
func IsMTorrentGenDlTokenURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return false
	}
	cleanPath := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Path)), "/")
	return strings.HasSuffix(cleanPath, "/torrent/gendltoken")
}

// ShouldBlockDirectURLFallback 判断预拉取失败后是否严禁回退 opts.URL 交由下载器直拉。
// 只要满足以下任一条件均必须返回 true，直接向调用方暴露真实错误：
//   - 存在 Cookie 或 API Key 认证信息；
//   - 归属非公开私有站点；
//   - 链接为 MTorrent /torrent/genDlToken 换票接口；
//   - 失败原因为返回 HTML 登录页、非法 .torrent 内容或鉴权失效。
func ShouldBlockDirectURLFallback(c FallbackBlockCheck) bool {
	if strings.TrimSpace(c.Cookie) != "" {
		return true
	}
	if strings.TrimSpace(c.APIKey) != "" {
		return true
	}
	if c.HasSite && !c.SitePublic {
		return true
	}
	if IsMTorrentGenDlTokenURL(c.URL) {
		return true
	}
	if errors.Is(c.FetchErr, ErrTorrentNotBencodeHTML) ||
		errors.Is(c.FetchErr, ErrTorrentInvalidContent) ||
		errors.Is(c.FetchErr, ErrMTorrentAuthFailed) ||
		errors.Is(c.FetchErr, ErrTorrentRedirectBlocked) ||
		errors.Is(c.FetchErr, ErrTorrentSiteMismatch) {
		return true
	}
	return false
}

// FetchTorrent 统一预拉取种子文件：
//   - 若目标为 MTorrent /torrent/genDlToken 接口，先以 POST + x-api-key 换取一次性真实下载链接，
//     再通过 GET 拉取 .torrent 字节（不向下载节点透传 x-api-key）；
//   - 校验响应体为有效 .torrent（拒绝 HTML/XML/JSON/空内容，且可执行严格 Bencode 校验）；
//   - 自动捕获 302 magnet: 跳转或明文 magnet: 响应体。
func FetchTorrent(ctx context.Context, baseClient *http.Client, opts TorrentFetchOptions) (*TorrentFetchResult, error) {
	return fetchTorrentWithGuard(ctx, baseClient, opts, fetchTorrentUncached)
}

func fetchTorrentUncached(ctx context.Context, baseClient *http.Client, opts TorrentFetchOptions) (*TorrentFetchResult, error) {
	rawURI := strings.TrimSpace(opts.URL)
	if rawURI == "" {
		return nil, errors.New("种子下载链接为空")
	}
	if strings.HasPrefix(strings.ToLower(rawURI), "magnet:") {
		return &TorrentFetchResult{Magnet: rawURI}, nil
	}

	label := strings.TrimSpace(opts.SiteName)
	if label == "" {
		label = "站点"
	}
	rawUA := SanitizeHTTPHeaderValue(opts.UA)
	ua := BuildSearchUserAgent(rawUA)
	apiKey := strings.TrimSpace(opts.APIKey)
	cookie := strings.TrimSpace(opts.Cookie)
	referer := strings.TrimSpace(opts.Referer)
	allowedDom := strings.TrimSpace(opts.AllowedSiteDomain)
	allowedURL := strings.TrimSpace(opts.AllowedSiteURL)

	initU, perr := url.Parse(rawURI)
	if perr != nil || initU == nil || strings.TrimSpace(initU.Hostname()) == "" {
		return nil, fmt.Errorf("种子地址无效: %s", redactSensitiveText(fmt.Sprintf("%v", perr), apiKey, cookie))
	}
	initScheme := strings.ToLower(strings.TrimSpace(initU.Scheme))
	if initScheme != "http" && initScheme != "https" {
		if isDangerousNonHTTPScheme(initScheme) {
			return nil, fmt.Errorf("%w: 不支持的种子协议 %q", ErrTorrentRedirectBlocked, initScheme)
		}
		return nil, fmt.Errorf("不支持的种子协议: %s", initScheme)
	}
	if initU.User != nil {
		return nil, fmt.Errorf("%w: 禁止种子链接内嵌用户名或密码凭据", ErrTorrentRedirectBlocked)
	}

	// 同站凭据隔离：若绑定了站点域名/地址且存在凭据或换票请求，目标 URL 必须归属该站点后才允许发送凭据
	if (allowedDom != "" || allowedURL != "") && (cookie != "" || apiKey != "" || IsMTorrentGenDlTokenURL(rawURI)) {
		if !TorrentURLMatchesSite(ctx, rawURI, allowedDom, allowedURL) {
			return nil, fmt.Errorf("%w (%s)", ErrTorrentSiteMismatch, label)
		}
	}

	// 初始请求前置 SSRF 校验：永久拦截 IMDS/Link-Local/未指定/非规范数字 IPv4，
	// 仅对精确匹配管理员已保存站点配置 AllowedSiteURL（同 host:port）的局域网/回环站点放行。
	cfgHost, cfgHostPort, hasCfgSite := configuredAllowedSiteHostPort(allowedURL)
	initHostPort := normalizedURLHostPort(initU)
	allowInitialPrivate := hasCfgSite && strings.EqualFold(initHostPort, cfgHostPort)
	if serr := validateTorrentTargetHost(ctx, initU.Hostname(), baseClient, allowInitialPrivate); serr != nil {
		return nil, fmt.Errorf("%s 种子地址被安全策略拦截: %w", label, serr)
	}

	targetURL := rawURI
	exchanged := false
	allowedDialHostPort := ""
	if allowInitialPrivate {
		allowedDialHostPort = cfgHostPort
	}

	if IsMTorrentGenDlTokenURL(rawURI) {
		dlURL, err := exchangeMTorrentDlTokenWithGuard(ctx, baseClient, rawURI, apiKey, ua, referer, label, allowedDom, allowedURL)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(strings.ToLower(dlURL), "magnet:") {
			return &TorrentFetchResult{Magnet: dlURL, Exchanged: true}, nil
		}
		du, derr := url.Parse(dlURL)
		if derr != nil || du == nil || strings.TrimSpace(du.Hostname()) == "" {
			return nil, fmt.Errorf("%s 换取到的下载链接格式无效", label)
		}
		if du.User != nil {
			return nil, fmt.Errorf("%s 换票下载地址被拦截: %w", label, ErrTorrentRedirectBlocked)
		}
		// 仅当初始换票源属于已配置局域网/回环站点且换票目标主机名精确一致时，允许同主机下载节点（如本地仿真换票）
		allowDlPrivate := allowInitialPrivate && strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(du.Hostname()), "."), cfgHost) && !isAlwaysBlockedHost(du.Hostname())
		if serr := validateTorrentTargetHost(ctx, du.Hostname(), baseClient, allowDlPrivate); serr != nil {
			return nil, fmt.Errorf("%s 换票下载地址被拦截: %w", label, serr)
		}
		if allowDlPrivate {
			allowedDialHostPort = normalizedURLHostPort(du)
		} else {
			allowedDialHostPort = ""
		}
		targetURL = dlURL
		exchanged = true
	}

	var capturedMagnet string
	parsedTargetURL, _ := url.Parse(targetURL)
	var sameOriginJar *sameOriginTorrentCookieJar
	if !exchanged && parsedTargetURL != nil {
		sameOriginJar = newSameOriginTorrentCookieJar(parsedTargetURL, cookie)
	}
	httpCli, closeIdle := cloneHTTPClientWithSSRFGuard(baseClient, 25*time.Second, parsedTargetURL, allowedDialHostPort, func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(strings.ToLower(req.URL.Scheme), "magnet") || strings.HasPrefix(strings.ToLower(req.URL.String()), "magnet:") {
			capturedMagnet = req.URL.String()
			return errTorrentMagnetRedirect
		}
		if len(via) >= 6 {
			return errors.New("种子重定向次数过多")
		}
		if rerr := validateTorrentRedirectURLWithAllow(req.Context(), req.URL, via, baseClient, allowedDialHostPort); rerr != nil {
			return rerr
		}
		// 始终剥离 x-api-key、Authorization 与旧 Cookie；同源/同协议跳转由受限 sameOriginJar 自动合并并携带原始 Cookie 与重定向 Set-Cookie，跨站跳转自动零 Cookie
		req.Header.Del("x-api-key")
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		return nil
	})
	if sameOriginJar != nil {
		httpCli.Jar = sameOriginJar
	}
	defer closeIdle()

	doFetch := func(reqUA string) (*http.Response, error) {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if rerr != nil {
			return nil, fmt.Errorf("种子地址无效: %s", redactSensitiveText(rerr.Error(), apiKey, cookie))
		}
		req.Header.Set("User-Agent", reqUA)
		// 换票后的一次性下载链接自带签名参数，严禁向下载节点附带 x-api-key 或无关 Cookie；
		// 非换票请求 Cookie 由受限 sameOriginJar 统一注入（确保首跳与同源 302 Set-Cookie 无损合并、跨站严格隔离）。
		if !exchanged {
			if sameOriginJar == nil && cookie != "" {
				req.Header.Set("Cookie", cookie)
			}
			if referer != "" {
				req.Header.Set("Referer", referer)
			}
		}
		return httpCli.Do(req)
	}

	resp, err := doFetch(ua)
	if err != nil {
		if capturedMagnet != "" {
			return &TorrentFetchResult{Magnet: capturedMagnet, Exchanged: exchanged}, nil
		}
		return nil, fmt.Errorf("下载种子文件失败: %s", redactSensitiveText(err.Error(), apiKey, cookie))
	}
	if !exchanged && rawUA != "" && rawUA != ua && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable) {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		isCF := IsCloudflareChallenge(resp.StatusCode, resp.Header, string(snippet))
		_ = resp.Body.Close()
		if isCF {
			retryResp, rerr := doFetch(rawUA)
			if rerr != nil {
				if capturedMagnet != "" {
					return &TorrentFetchResult{Magnet: capturedMagnet, Exchanged: exchanged}, nil
				}
				return nil, fmt.Errorf("下载种子文件失败: %s", redactSensitiveText(rerr.Error(), apiKey, cookie))
			}
			resp = retryResp
		} else {
			return nil, fmt.Errorf("%s 返回 HTTP %d，无法获取种子文件", label, resp.StatusCode)
		}
	}
	defer resp.Body.Close()

	if loc := strings.TrimSpace(resp.Header.Get("Location")); strings.HasPrefix(strings.ToLower(loc), "magnet:") {
		return &TorrentFetchResult{Magnet: loc, Exchanged: exchanged}, nil
	}
	if capturedMagnet != "" {
		return &TorrentFetchResult{Magnet: capturedMagnet, Exchanged: exchanged}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: ParseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
			Message:    fmt.Sprintf("%s 返回 HTTP %d，无法获取种子文件", label, resp.StatusCode),
		}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTorrentBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取种子内容失败: %s", redactSensitiveText(err.Error(), apiKey, cookie))
	}
	if len(data) > maxTorrentBodyBytes {
		return nil, fmt.Errorf("%w (%s 种子文件体积超过 16MiB 上限)", ErrTorrentInvalidContent, label)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w (%s 返回空内容)", ErrTorrentInvalidContent, label)
	}
	lowerPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowerPrefix, "magnet:") {
		return &TorrentFetchResult{Magnet: string(trimmed), Exchanged: exchanged}, nil
	}
	if strings.HasPrefix(lowerPrefix, "<!doctype") || strings.HasPrefix(lowerPrefix, "<html") || strings.HasPrefix(lowerPrefix, "<?xml") {
		return nil, fmt.Errorf("%w (%s)", ErrTorrentNotBencodeHTML, label)
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return nil, fmt.Errorf("%w (%s 返回 JSON 响应而非种子文件)", ErrTorrentInvalidContent, label)
	}
	if trimmed[0] != 'd' {
		return nil, fmt.Errorf("%w (%s)", ErrTorrentInvalidContent, label)
	}
	if opts.ValidateTorrent != nil {
		if verr := opts.ValidateTorrent(trimmed); verr != nil {
			return nil, fmt.Errorf("%w (%s: %s)", ErrTorrentInvalidContent, label, redactSensitiveText(verr.Error(), apiKey, cookie))
		}
	}
	return &TorrentFetchResult{
		TorrentBytes: trimmed,
		Exchanged:    exchanged,
	}, nil
}

// ExchangeMTorrentDlToken 按 MTorrent 协议向 /torrent/genDlToken 发起 POST 换票请求，返回一次性真实下载链接。
func ExchangeMTorrentDlToken(ctx context.Context, baseClient *http.Client, genURL, apiKey, ua, referer, siteName string) (string, error) {
	return exchangeMTorrentDlTokenWithGuard(ctx, baseClient, genURL, apiKey, ua, referer, siteName, "", "")
}

func exchangeMTorrentDlTokenWithGuard(ctx context.Context, baseClient *http.Client, genURL, apiKey, ua, referer, siteName, allowedSiteDomain, allowedSiteURL string) (string, error) {
	label := strings.TrimSpace(siteName)
	if label == "" {
		label = "站点"
	}
	u, err := url.Parse(strings.TrimSpace(genURL))
	if err != nil || u == nil || u.Host == "" {
		return "", fmt.Errorf("%s 换票链接无效", label)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%s 换票链接协议不受支持", label)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: %s 换票链接禁止内嵌凭据", ErrTorrentRedirectBlocked, label)
	}
	if strings.TrimSpace(allowedSiteDomain) != "" || strings.TrimSpace(allowedSiteURL) != "" {
		if !TorrentURLMatchesSite(ctx, genURL, allowedSiteDomain, allowedSiteURL) {
			return "", fmt.Errorf("%w (%s)", ErrTorrentSiteMismatch, label)
		}
	}
	_, cfgHostPort, hasCfgSite := configuredAllowedSiteHostPort(allowedSiteURL)
	genHostPort := normalizedURLHostPort(u)
	allowPrivate := hasCfgSite && strings.EqualFold(genHostPort, cfgHostPort)
	if serr := validateTorrentTargetHost(ctx, u.Hostname(), baseClient, allowPrivate); serr != nil {
		return "", fmt.Errorf("%s 换票地址被安全策略拦截: %w", label, serr)
	}
	allowedDialHostPort := ""
	if allowPrivate {
		allowedDialHostPort = cfgHostPort
	}

	torrentID := strings.TrimSpace(u.Query().Get("id"))
	if torrentID == "" {
		for k, vals := range u.Query() {
			if strings.EqualFold(k, "id") && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
				torrentID = strings.TrimSpace(vals[0])
				break
			}
		}
	}
	if torrentID == "" {
		return "", fmt.Errorf("%s 换票链接缺少种子 ID", label)
	}

	key := strings.TrimSpace(apiKey)
	if key == "" {
		return "", fmt.Errorf("%w (%s 未配置 API Key)", ErrMTorrentAuthFailed, label)
	}
	if strings.TrimSpace(ua) == "" {
		ua = defaultTorrentFetchUA
	}

	endpointURL := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	endpoint := endpointURL.String()
	formBody := url.Values{"id": {torrentID}}.Encode()

	httpCli, closeIdle := cloneHTTPClientWithSSRFGuard(baseClient, 20*time.Second, endpointURL, allowedDialHostPort, func(req *http.Request, via []*http.Request) error {
		if len(via) >= 6 {
			return errors.New("换票请求重定向次数过多")
		}
		if rerr := validateTorrentRedirectURLWithAllow(req.Context(), req.URL, via, baseClient, allowedDialHostPort); rerr != nil {
			return rerr
		}
		if len(via) > 0 && (!strings.EqualFold(req.URL.Host, via[0].URL.Host) || !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme)) {
			req.Header.Del("x-api-key")
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
		}
		return nil
	})
	defer closeIdle()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formBody))
	if err != nil {
		return "", fmt.Errorf("%s 构造换票请求失败: %s", label, redactSensitiveText(err.Error(), key))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("x-api-key", key)
	req.Header.Set("User-Agent", ua)
	if strings.TrimSpace(referer) != "" {
		req.Header.Set("Referer", strings.TrimSpace(referer))
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s 换取种子下载链接失败: %s", label, redactSensitiveText(err.Error(), key))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMTorrentRespBytes+1))
	if err != nil {
		return "", fmt.Errorf("%s 读取换票响应失败: %s", label, redactSensitiveText(err.Error(), key))
	}
	if len(raw) > maxMTorrentRespBytes {
		return "", fmt.Errorf("%w (%s 换票响应体积超过 2MiB 上限)", ErrTorrentInvalidContent, label)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", fmt.Errorf("%w (%s, HTTP %d)", ErrMTorrentAuthFailed, label, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &HTTPStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: ParseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
			Message:    fmt.Sprintf("%s 换取种子下载链接失败（HTTP %d）", label, resp.StatusCode),
		}
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", fmt.Errorf("%w (%s 换票返回空响应)", ErrTorrentInvalidContent, label)
	}
	lowerPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowerPrefix, "<!doctype") || strings.HasPrefix(lowerPrefix, "<html") || strings.HasPrefix(lowerPrefix, "<?xml") {
		return "", fmt.Errorf("%w (%s 换票返回拦截页)", ErrTorrentNotBencodeHTML, label)
	}

	var parsed struct {
		Code    any             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return "", fmt.Errorf("%w (%s 换票响应不是合法 JSON)", ErrTorrentInvalidContent, label)
	}

	codeStr := normalizeMTorrentRespCode(parsed.Code)
	safeMsg := truncateSafeMessage(redactSensitiveText(parsed.Message, key), 120)
	if codeStr != "" && codeStr != "0" {
		if codeStr == "401" || codeStr == "403" {
			if safeMsg != "" {
				return "", fmt.Errorf("%w (%s, 业务码 %s: %s)", ErrMTorrentAuthFailed, label, codeStr, safeMsg)
			}
			return "", fmt.Errorf("%w (%s, 业务码 %s)", ErrMTorrentAuthFailed, label, codeStr)
		}
		if safeMsg != "" {
			return "", fmt.Errorf("%s 换取种子下载链接失败（业务码 %s: %s）", label, codeStr, safeMsg)
		}
		return "", fmt.Errorf("%s 换取种子下载链接失败（业务码 %s）", label, codeStr)
	}

	dlURL := extractMTorrentDlURL(parsed.Data)
	if dlURL == "" {
		if safeMsg != "" {
			return "", fmt.Errorf("%s 换取种子下载链接失败：未返回有效下载地址（%s）", label, safeMsg)
		}
		return "", fmt.Errorf("%s 换取种子下载链接失败：未返回有效下载地址", label)
	}
	if strings.HasPrefix(strings.ToLower(dlURL), "magnet:") {
		return dlURL, nil
	}
	du, err := url.Parse(dlURL)
	if err != nil || du == nil || du.Host == "" {
		return "", fmt.Errorf("%s 换取到的下载链接格式无效", label)
	}
	dlScheme := strings.ToLower(strings.TrimSpace(du.Scheme))
	if dlScheme != "http" && dlScheme != "https" {
		return "", fmt.Errorf("%s 换取到的下载链接协议不受支持", label)
	}
	if scheme == "https" && dlScheme == "http" {
		return "", fmt.Errorf("%w (%s 换票下载链接禁止从 HTTPS 降级为 HTTP)", ErrTorrentRedirectBlocked, label)
	}
	return dlURL, nil
}

func isDangerousNonHTTPScheme(scheme string) bool {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "file", "gopher", "dict", "ldap", "ldaps", "tftp", "jar", "data", "javascript":
		return true
	default:
		return false
	}
}

func isAlwaysBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast()
}

func isAlwaysBlockedHost(rawHost string) bool {
	lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if lowHost == "" {
		return true
	}
	switch lowHost {
	case "metadata.google.internal", "metadata.goog", "metadata", "instance-data":
		return true
	}
	if addr, err := netip.ParseAddr(lowHost); err == nil {
		return isAlwaysBlockedIP(net.IP(addr.Unmap().AsSlice()))
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		return isAlwaysBlockedIP(ip)
	}
	return domain.IsNonCanonicalNumericIPv4Host(lowHost)
}

func normalizedURLHostPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if h == "" {
		return ""
	}
	p := strings.TrimSpace(u.Port())
	if p == "" {
		if strings.EqualFold(u.Scheme, "https") {
			p = "443"
		} else {
			p = "80"
		}
	}
	return net.JoinHostPort(h, p)
}

func configuredAllowedSiteHostPort(allowedSiteURL string) (host, hostPort string, ok bool) {
	su, err := url.Parse(strings.TrimSpace(allowedSiteURL))
	if err != nil || su == nil {
		return "", "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(su.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", false
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(su.Hostname()), "."))
	if h == "" || isAlwaysBlockedHost(h) {
		return "", "", false
	}
	return h, normalizedURLHostPort(su), true
}

func isRegistrableSiteDomain(dom string) bool {
	if !strings.Contains(dom, ".") {
		return false
	}
	switch dom {
	case "co.uk", "org.uk", "ac.uk", "gov.uk",
		"com.cn", "net.cn", "org.cn", "gov.cn", "edu.cn",
		"com.hk", "com.tw", "com.au", "co.jp", "ne.jp", "or.jp":
		return false
	}
	return true
}

func torrentHostMatchesDomain(rawHost, siteDom string) bool {
	h := strings.ToLower(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(rawHost), "."), "www."))
	d := NormalizeDomain(siteDom)
	if h == "" || d == "" {
		return false
	}
	if net.ParseIP(h) != nil || domain.IsNonCanonicalNumericIPv4Host(h) {
		return false
	}
	if h == d {
		return true
	}
	if isRegistrableSiteDomain(d) && strings.HasSuffix(h, "."+d) {
		return true
	}
	if isRegistrableSiteDomain(h) && strings.HasSuffix(d, "."+h) {
		return true
	}
	if parent, ok := strings.CutPrefix(h, "api."); ok && isRegistrableSiteDomain(parent) {
		return d == parent || strings.HasSuffix(d, "."+parent)
	}
	return false
}

// TorrentURLMatchesSite 校验目标 HTTP(S) 链接是否归属指定站点的配置域名或地址（用于同站凭据隔离，防跨站外泄 Cookie/x-api-key）。
func TorrentURLMatchesSite(ctx context.Context, rawURL, allowedDomain, allowedURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || u.User != nil {
		return false
	}
	rawHost := strings.TrimSuffix(strings.TrimSpace(u.Hostname()), ".")
	if rawHost == "" || isAlwaysBlockedHost(rawHost) {
		return false
	}

	if su, serr := url.Parse(strings.TrimSpace(allowedURL)); serr == nil && su != nil && strings.TrimSpace(su.Hostname()) != "" {
		suHost := strings.TrimSuffix(strings.TrimSpace(su.Hostname()), ".")
		if !isAlwaysBlockedHost(suHost) {
			if isLoopbackOrRestrictedLiteralHost(ctx, suHost) {
				if strings.EqualFold(normalizedURLHostPort(u), normalizedURLHostPort(su)) {
					return true
				}
			} else {
				if strings.EqualFold(rawHost, suHost) || torrentHostMatchesDomain(rawHost, suHost) {
					return true
				}
			}
		}
	}

	if dom := strings.TrimSpace(allowedDomain); dom != "" {
		if !isLoopbackOrRestrictedLiteralHost(ctx, rawHost) && torrentHostMatchesDomain(rawHost, dom) {
			return true
		}
	}
	return false
}

func isLoopbackOrRestrictedLiteralHost(ctx context.Context, rawHost string) bool {
	lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if lowHost == "" || lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
		strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(lowHost); err == nil {
		return domain.IsBlockedExternalIP(ctx, net.IP(addr.Unmap().AsSlice()))
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		return domain.IsBlockedExternalIP(ctx, ip)
	}
	return domain.IsNonCanonicalNumericIPv4Host(lowHost)
}

func transportHasActiveProxy(tr *http.Transport, targetURL *url.URL) bool {
	if tr == nil || tr.Proxy == nil {
		return false
	}
	probeU := targetURL
	if probeU == nil {
		probeU, _ = url.Parse("https://proxy-probe.example.invalid/")
	}
	probeReq := &http.Request{Method: http.MethodGet, URL: probeU}
	proxyURL, err := tr.Proxy(probeReq)
	// 若配置了有效代理 URL，或代理函数返回 fail-closed 错误（如非法 PROXY_HOST），均保留原代理 Transport，绝不静默降级直连
	return proxyURL != nil || err != nil
}

func hasExplicitProxyOrCustomTransport(baseClient *http.Client, targetURL *url.URL) (usesProxy bool, customRT bool) {
	if baseClient == nil || baseClient.Transport == nil {
		return false, false
	}
	tr, ok := baseClient.Transport.(*http.Transport)
	if !ok {
		return false, true
	}
	return transportHasActiveProxy(tr, targetURL), false
}

func validateTorrentTargetHost(ctx context.Context, rawHost string, baseClient *http.Client, allowConfiguredPrivate bool) error {
	lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if lowHost == "" {
		return fmt.Errorf("%w: 目标缺少有效主机名", ErrTorrentRedirectBlocked)
	}
	if isAlwaysBlockedHost(lowHost) {
		return fmt.Errorf("%w: 拒绝访问云元数据、链路本地、未指定或非规范数字 IP 地址", ErrTorrentRedirectBlocked)
	}
	probeURL := &url.URL{Scheme: "https", Host: lowHost}
	if allowConfiguredPrivate {
		// 已显式匹配管理员保存的站点配置 host:port，仍对直连域名解析结果检查永远阻断地址（IMDS/Link-Local/未指定）
		if net.ParseIP(lowHost) == nil {
			usesProxy, customRT := hasExplicitProxyOrCustomTransport(baseClient, probeURL)
			if !customRT && !usesProxy {
				if ips, err := lookupTorrentIPAddrs(ctx, lowHost); err == nil {
					for _, item := range ips {
						if isAlwaysBlockedIP(item.IP) {
							return fmt.Errorf("%w: 目标域名解析包含链路本地或未指定地址", ErrTorrentRedirectBlocked)
						}
					}
				} else {
					return fmt.Errorf("目标域名解析失败: %v", err)
				}
			}
		}
		return nil
	}
	return validateTorrentHostSSRF(ctx, lowHost, baseClient, false)
}

func validateTorrentHostSSRF(ctx context.Context, rawHost string, baseClient *http.Client, strictDNSAsBlock bool) error {
	lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if lowHost == "" {
		return fmt.Errorf("%w: 目标缺少有效主机名", ErrTorrentRedirectBlocked)
	}
	if isAlwaysBlockedHost(lowHost) {
		return fmt.Errorf("%w: 拒绝访问云元数据、链路本地、未指定或非规范数字 IP 地址", ErrTorrentRedirectBlocked)
	}
	if lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
		strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
		return fmt.Errorf("%w: 拒绝访问本地或内网保留主机名", ErrTorrentRedirectBlocked)
	}
	if addr, err := netip.ParseAddr(lowHost); err == nil {
		if domain.IsBlockedExternalIP(ctx, net.IP(addr.Unmap().AsSlice())) {
			return fmt.Errorf("%w: 拒绝访问回环或内网受限地址", ErrTorrentRedirectBlocked)
		}
		return nil
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		if domain.IsBlockedExternalIP(ctx, ip) {
			return fmt.Errorf("%w: 拒绝访问回环或内网受限地址", ErrTorrentRedirectBlocked)
		}
		return nil
	}
	if domain.IsNonCanonicalNumericIPv4Host(lowHost) {
		return fmt.Errorf("%w: 拒绝访问非规范数字 IPv4 地址", ErrTorrentRedirectBlocked)
	}
	probeURL := &url.URL{Scheme: "https", Host: lowHost}
	usesProxy, customRT := hasExplicitProxyOrCustomTransport(baseClient, probeURL)
	// 走显式代理（或自定义测试 RoundTripper）时，字面回环/私网/云元数据 IP、localhost 与非规范数字 IP 已拦截；
	// 外网域名交由远端代理解析，跳过本地 DNS 预检以避免容器本地 DNS 污染 / ::1 / FakeIP 误拦合法站点与种子下载。
	if customRT || usesProxy {
		return nil
	}
	ips, err := lookupTorrentIPAddrs(ctx, lowHost)
	if err != nil {
		if strictDNSAsBlock {
			return fmt.Errorf("%w: 目标域名解析失败", ErrTorrentRedirectBlocked)
		}
		return fmt.Errorf("目标域名解析失败: %v", err)
	}
	if len(ips) == 0 {
		if strictDNSAsBlock {
			return fmt.Errorf("%w: 目标域名无可用解析记录", ErrTorrentRedirectBlocked)
		}
		return errors.New("目标域名无可用解析记录")
	}
	for _, item := range ips {
		if isAlwaysBlockedIP(item.IP) || domain.IsBlockedExternalIP(ctx, item.IP) {
			return fmt.Errorf("%w: 目标域名解析包含受限地址", ErrTorrentRedirectBlocked)
		}
	}
	return nil
}

// sameOriginTorrentCookieJar 是专为单次 .torrent 下载与确认页同源跳转设计的受限 CookieJar：
//   - 合并初始站点 Cookie 与同源重定向响应下发的 Set-Cookie（同名以最新下发为准，MaxAge<0 删除）；
//   - 严格限制仅在同主机（Host 一致）且未发生 HTTPS->HTTP 协议降级时收发 Cookie，严禁跨站泄露。
type sameOriginTorrentCookieJar struct {
	mu         sync.Mutex
	origScheme string
	origHost   string
	order      []string
	cookies    map[string]*http.Cookie
}

func newSameOriginTorrentCookieJar(origURL *url.URL, rawCookie string) *sameOriginTorrentCookieJar {
	jar := &sameOriginTorrentCookieJar{
		origScheme: strings.ToLower(strings.TrimSpace(origURL.Scheme)),
		origHost:   strings.ToLower(strings.TrimSpace(origURL.Host)),
		cookies:    make(map[string]*http.Cookie),
	}
	for _, pair := range strings.Split(rawCookie, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		eq := strings.IndexByte(pair, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(pair[:eq])
		val := strings.TrimSpace(pair[eq+1:])
		if name == "" {
			continue
		}
		if _, exists := jar.cookies[name]; !exists {
			jar.order = append(jar.order, name)
		}
		jar.cookies[name] = &http.Cookie{Name: name, Value: val}
	}
	return jar
}

func (j *sameOriginTorrentCookieJar) isSameOrigin(u *url.URL) bool {
	if j == nil || u == nil {
		return false
	}
	targetHost := strings.ToLower(strings.TrimSpace(u.Host))
	targetScheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if targetHost == "" || targetHost != j.origHost {
		return false
	}
	if j.origScheme == "https" && targetScheme != "https" {
		return false
	}
	return targetScheme == "http" || targetScheme == "https"
}

func (j *sameOriginTorrentCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if !j.isSameOrigin(u) || len(cookies) == 0 {
		return
	}
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, ck := range cookies {
		if ck == nil {
			continue
		}
		name := strings.TrimSpace(ck.Name)
		if name == "" {
			continue
		}
		expired := ck.MaxAge < 0 || (!ck.Expires.IsZero() && ck.Expires.Before(now))
		if expired {
			delete(j.cookies, name)
			continue
		}
		if _, exists := j.cookies[name]; !exists {
			j.order = append(j.order, name)
		}
		j.cookies[name] = &http.Cookie{Name: name, Value: ck.Value}
	}
}

func (j *sameOriginTorrentCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if !j.isSameOrigin(u) {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.cookies) == 0 {
		return nil
	}
	out := make([]*http.Cookie, 0, len(j.cookies))
	for _, name := range j.order {
		if ck, ok := j.cookies[name]; ok && ck != nil {
			out = append(out, &http.Cookie{Name: ck.Name, Value: ck.Value})
		}
	}
	return out
}

func validateTorrentRedirectURL(ctx context.Context, target *url.URL, via []*http.Request, baseClient *http.Client) error {
	return validateTorrentRedirectURLWithAllow(ctx, target, via, baseClient, "")
}

func validateTorrentRedirectURLWithAllow(ctx context.Context, target *url.URL, via []*http.Request, baseClient *http.Client, allowSameHostPort string) error {
	if target == nil {
		return fmt.Errorf("%w: 重定向目标为空", ErrTorrentRedirectBlocked)
	}
	scheme := strings.ToLower(strings.TrimSpace(target.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 不支持的重定向协议 %q", ErrTorrentRedirectBlocked, scheme)
	}
	if target.User != nil {
		return fmt.Errorf("%w: 禁止重定向目标内嵌凭据", ErrTorrentRedirectBlocked)
	}
	for _, prev := range via {
		if prev != nil && prev.URL != nil && strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
			return fmt.Errorf("%w: 禁止从 HTTPS 降级重定向至 HTTP", ErrTorrentRedirectBlocked)
		}
	}
	allowSame := allowSameHostPort != "" && strings.EqualFold(normalizedURLHostPort(target), allowSameHostPort)
	if allowSame {
		return validateTorrentTargetHost(ctx, target.Hostname(), baseClient, true)
	}
	return validateTorrentHostSSRF(ctx, target.Hostname(), baseClient, true)
}

// ValidateSiteRequestTargetURL 校验站点出站请求目标 URL（如站点 RSS 资源拉取）：
// 始终拦截危险协议、内嵌凭据、云元数据/链路本地/未指定 IP 与非规范数字 IPv4；
// 若目标精确匹配管理员已配置的 allowConfiguredHostPort（如本地仿真或自建内网站点），则放行该显式 host:port，否则阻断回环与私网地址。
func ValidateSiteRequestTargetURL(ctx context.Context, rawURL string, baseClient *http.Client, allowConfiguredHostPort string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: 目标地址不能为空", ErrTorrentRedirectBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil {
		return nil, fmt.Errorf("%w: 目标地址格式无效", ErrTorrentRedirectBlocked)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if isDangerousNonHTTPScheme(scheme) || (scheme != "http" && scheme != "https") {
		return nil, fmt.Errorf("%w: 不支持的目标协议 %q", ErrTorrentRedirectBlocked, scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: 禁止目标地址内嵌凭据", ErrTorrentRedirectBlocked)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: 目标地址缺少主机名", ErrTorrentRedirectBlocked)
	}
	allowSame := allowConfiguredHostPort != "" && strings.EqualFold(normalizedURLHostPort(u), allowConfiguredHostPort)
	if err := validateTorrentTargetHost(ctx, host, baseClient, allowSame); err != nil {
		return nil, err
	}
	return u, nil
}

// WrapSiteHTTPClientWithSSRFGuard 为站点出站 HTTP 客户端注入 Batch 0B 拨号级 SSRF 守卫（直连 IP 固定防 DNS Rebinding）
// 与每跳 CheckRedirect 防护（直连与代理均拦截 302 跳转至回环/内网/IMDS，跨域跳转自动剥离 Cookie 并禁止 HTTPS->HTTP 降级）。
func WrapSiteHTTPClientWithSSRFGuard(base *http.Client, fallbackTimeout time.Duration, targetURL *url.URL, allowSameHostPort string) (*http.Client, func()) {
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("%w: 重定向次数超过上限", ErrTorrentRedirectBlocked)
		}
		if err := validateTorrentRedirectURLWithAllow(req.Context(), req.URL, via, base, allowSameHostPort); err != nil {
			return err
		}
		if len(via) > 0 && via[0] != nil && via[0].URL != nil && !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
			req.Header.Del("x-api-key")
		}
		return nil
	}
	return cloneHTTPClientWithSSRFGuard(base, fallbackTimeout, targetURL, allowSameHostPort, checkRedirect)
}

// ConfiguredSiteHostPort 从已配置的站点 URL 提取归一化 host:port；若目标属于永远禁止主机（IMDS/非规范 IP 等）返回空字符串。
func ConfiguredSiteHostPort(rawURL string) string {
	_, hp, ok := configuredAllowedSiteHostPort(rawURL)
	if !ok {
		return ""
	}
	return hp
}

func cloneHTTPClientWithSSRFGuard(base *http.Client, fallbackTimeout time.Duration, targetURL *url.URL, allowDialHostPort string, checkRedirect func(req *http.Request, via []*http.Request) error) (*http.Client, func()) {
	cli := &http.Client{
		Timeout:       fallbackTimeout,
		CheckRedirect: checkRedirect,
	}
	if base != nil && base.Timeout > 0 {
		cli.Timeout = base.Timeout
	}

	// 自定义 RoundTripper（如测试 stub）保留原样，依赖前置校验与 CheckRedirect 守卫
	if base != nil && base.Transport != nil {
		if _, ok := base.Transport.(*http.Transport); !ok {
			cli.Transport = base.Transport
			return cli, func() {}
		}
	}

	var srcTr *http.Transport
	hasExplicitTransport := base != nil && base.Transport != nil
	if hasExplicitTransport {
		srcTr = base.Transport.(*http.Transport)
		// 仅当调用方显式传入 Transport 且针对目标确实激活代理（或代理返回 fail-closed 错误）时保留代理 Transport；
		// 当 base == nil / base.Transport == nil 或 ProxyFromEnvironment 无代理环境变量时，绝不因 DefaultTransport.Proxy 跳过拨号层守卫。
		if transportHasActiveProxy(srcTr, targetURL) {
			cli.Transport = srcTr
			return cli, func() {}
		}
	} else {
		srcTr = http.DefaultTransport.(*http.Transport)
	}

	// 直连模式：克隆 Transport、显式禁用环境代理并注入拨号层 IP 复检与固定（彻底抵御非规范 IP 与 DNS Rebinding TOCTOU）
	tr := srcTr.Clone()
	tr.Proxy = nil
	baseDial := tr.DialContext
	if baseDial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		baseDial = d.DialContext
	}
	tr.DialContext = func(dctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
		if isAlwaysBlockedHost(lowHost) {
			return nil, fmt.Errorf("%w: 拨号层拒绝访问云元数据、链路本地、未指定或非规范数字 IP 地址", ErrTorrentRedirectBlocked)
		}
		normHostPort := net.JoinHostPort(lowHost, port)
		hostAllowed := allowDialHostPort != "" && strings.EqualFold(normHostPort, allowDialHostPort)

		if parsedAddr, perr := netip.ParseAddr(lowHost); perr == nil {
			ip := net.IP(parsedAddr.Unmap().AsSlice())
			if isAlwaysBlockedIP(ip) {
				return nil, fmt.Errorf("%w: 拨号层拒绝访问链路本地或未指定地址 %s", ErrTorrentRedirectBlocked, ip.String())
			}
			if domain.IsBlockedExternalIP(dctx, ip) && !hostAllowed {
				return nil, fmt.Errorf("%w: 拨号层拒绝访问回环或内网受限地址 %s", ErrTorrentRedirectBlocked, ip.String())
			}
			return baseDial(dctx, network, net.JoinHostPort(ip.String(), port))
		}
		if ip := net.ParseIP(lowHost); ip != nil {
			if isAlwaysBlockedIP(ip) {
				return nil, fmt.Errorf("%w: 拨号层拒绝访问链路本地或未指定地址 %s", ErrTorrentRedirectBlocked, ip.String())
			}
			if domain.IsBlockedExternalIP(dctx, ip) && !hostAllowed {
				return nil, fmt.Errorf("%w: 拨号层拒绝访问回环或内网受限地址 %s", ErrTorrentRedirectBlocked, ip.String())
			}
			return baseDial(dctx, network, net.JoinHostPort(ip.String(), port))
		}

		if !hostAllowed && (lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
			strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal")) {
			return nil, fmt.Errorf("%w: 拨号层拒绝访问本地或内网保留主机名", ErrTorrentRedirectBlocked)
		}

		ips, lerr := lookupTorrentIPAddrs(dctx, lowHost)
		if lerr != nil {
			return nil, fmt.Errorf("%w: 拨号层域名解析失败", ErrTorrentRedirectBlocked)
		}
		var safeIP net.IP
		for _, item := range ips {
			if isAlwaysBlockedIP(item.IP) {
				return nil, fmt.Errorf("%w: 拨号层检测到域名解析包含链路本地或未指定地址", ErrTorrentRedirectBlocked)
			}
			if domain.IsBlockedExternalIP(dctx, item.IP) && !hostAllowed {
				return nil, fmt.Errorf("%w: 拨号层检测到域名解析包含受限内网或回环地址", ErrTorrentRedirectBlocked)
			}
			if safeIP == nil {
				safeIP = item.IP
			}
		}
		if safeIP == nil {
			return nil, fmt.Errorf("%w: 拨号层无可用安全 IP", ErrTorrentRedirectBlocked)
		}
		return baseDial(dctx, network, net.JoinHostPort(safeIP.String(), port))
	}
	cli.Transport = tr
	return cli, tr.CloseIdleConnections
}

func cloneHTTPClientWithRedirect(base *http.Client, fallbackTimeout time.Duration, checkRedirect func(req *http.Request, via []*http.Request) error) *http.Client {
	cli := &http.Client{
		Timeout:       fallbackTimeout,
		CheckRedirect: checkRedirect,
	}
	if base != nil {
		cli.Transport = base.Transport
		if base.Timeout > 0 {
			cli.Timeout = base.Timeout
		}
	}
	return cli
}

func normalizeMTorrentRespCode(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func extractMTorrentDlURL(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var direct string
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		return strings.TrimSpace(direct)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		return strings.TrimSpace(jsonStr(obj, "url", "dlUrl", "dl_url", "downloadUrl", "download_url"))
	}
	return ""
}

func redactSensitiveText(text string, secrets ...string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	for _, sec := range secrets {
		sec = strings.TrimSpace(sec)
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	s = reSensitiveQueryKV.ReplaceAllString(s, "$1***")
	s = reSensitiveHeaderLine.ReplaceAllString(s, "$1: ***")
	return s
}

func truncateSafeMessage(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

// DetailDownloadFetchOptions 定义安全重拉站点种子详情页以实时还原有效下载链接的参数。
type DetailDownloadFetchOptions struct {
	PageURL           string
	Cookie            string
	APIKey            string
	UA                string
	SiteName          string
	AllowedSiteDomain string
	AllowedSiteURL    string
	ExpectedInfoHash  string
}

var (
	reDetailMagnetURI  = regexp.MustCompile(`(?i)magnet:\?[^\s"'<>]+`)
	reDetailAttrLink   = regexp.MustCompile(`(?is)(?:href|value)\s*=\s*(?:"([^"]+)"|'([^']+)')`)
	reDetailSensitiveP = regexp.MustCompile(`(?i)(?:^|[?&])(?:passkey|sign|token|key|authkey|auth|secret|apikey|api_key|rsskey|torrent_pass|downhash|access_token|signature|sig)=[^&#\s]+`)
)

func detailHostMatchesSite(host, siteHostOrDomain string) bool {
	h := strings.ToLower(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(host), "."), "www."))
	d := NormalizeDomain(siteHostOrDomain)
	if h == "" || d == "" {
		return false
	}
	return h == d || strings.HasSuffix(h, "."+d) || strings.HasSuffix(d, "."+h)
}

func isConfiguredSiteLoopbackMatch(ctx context.Context, pageHost, allowedSiteURL string) bool {
	if !isLoopbackOrRestrictedLiteralHost(ctx, pageHost) {
		return false
	}
	su, err := url.Parse(strings.TrimSpace(allowedSiteURL))
	if err != nil || su == nil || su.Hostname() == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(pageHost), strings.TrimSpace(su.Hostname()))
}

// FetchDetailDownloadURL 按站点配置与 SSRF 防护安全重拉种子详情页，实时提取最新未脱敏下载链接。
// 该链接仅在内存中返回供当次下载推送使用，严禁持久化落库或打印到日志。
func FetchDetailDownloadURL(ctx context.Context, baseClient *http.Client, opts DetailDownloadFetchOptions) (string, error) {
	rawPage := strings.TrimSpace(opts.PageURL)
	if rawPage == "" {
		return "", errors.New("缺少详情页地址")
	}
	pu, err := url.Parse(rawPage)
	if err != nil || pu == nil || pu.Hostname() == "" {
		return "", errors.New("详情页地址格式无效")
	}
	scheme := strings.ToLower(strings.TrimSpace(pu.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("详情页协议不受支持: %s", scheme)
	}
	label := strings.TrimSpace(opts.SiteName)
	if label == "" {
		label = "站点"
	}

	// 若具备站点域名或站点 URL 配置，校验 PageURL 必须属于该站点，防止跨站发送站点 Cookie
	allowedDom := strings.TrimSpace(opts.AllowedSiteDomain)
	allowedURL := strings.TrimSpace(opts.AllowedSiteURL)
	if allowedDom != "" || allowedURL != "" {
		matched := false
		if allowedDom != "" && detailHostMatchesSite(pu.Hostname(), allowedDom) {
			matched = true
		}
		if !matched && allowedURL != "" {
			if su, serr := url.Parse(allowedURL); serr == nil && su != nil && su.Hostname() != "" {
				if strings.EqualFold(pu.Hostname(), su.Hostname()) || detailHostMatchesSite(pu.Hostname(), su.Hostname()) {
					matched = true
				}
			}
		}
		if !matched {
			return "", fmt.Errorf("%w: 详情页域名与所属站点不匹配", ErrTorrentRedirectBlocked)
		}
	}

	// SSRF 校验：除显式配置为同一回环/内网地址的站点外，一律拒绝访问内网与回环目标
	if !isConfiguredSiteLoopbackMatch(ctx, pu.Hostname(), allowedURL) {
		if serr := validateTorrentHostSSRF(ctx, pu.Hostname(), baseClient, true); serr != nil {
			return "", fmt.Errorf("%s 详情页访问被安全策略拦截: %w", label, serr)
		}
	}

	rawUA := SanitizeHTTPHeaderValue(opts.UA)
	ua := BuildSearchUserAgent(rawUA)
	cookie := strings.TrimSpace(opts.Cookie)
	apiKey := strings.TrimSpace(opts.APIKey)

	var capturedMagnet string
	httpCli := cloneHTTPClientWithRedirect(baseClient, 10*time.Second, func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(strings.ToLower(req.URL.Scheme), "magnet") || strings.HasPrefix(strings.ToLower(req.URL.String()), "magnet:") {
			capturedMagnet = req.URL.String()
			return errTorrentMagnetRedirect
		}
		if len(via) >= 5 {
			return errors.New("详情页重定向次数过多")
		}
		if rerr := validateTorrentRedirectURL(req.Context(), req.URL, via, baseClient); rerr != nil {
			return rerr
		}
		// 仅在同协议同主机跳转时保留 Cookie，跨主机跳转一律剥离认证头
		req.Header.Del("x-api-key")
		if cookie != "" && len(via) > 0 &&
			strings.EqualFold(req.URL.Host, via[0].URL.Host) &&
			strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) {
			req.Header.Set("Cookie", cookie)
		} else {
			req.Header.Del("Cookie")
		}
		return nil
	})

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	doDetailFetch := func(reqUA string) (*http.Response, error) {
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodGet, rawPage, nil)
		if rerr != nil {
			return nil, fmt.Errorf("构造详情页请求失败: %s", redactSensitiveText(rerr.Error(), apiKey, cookie))
		}
		req.Header.Set("User-Agent", reqUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		return httpCli.Do(req)
	}

	resp, err := doDetailFetch(ua)
	if err != nil {
		if capturedMagnet != "" {
			return capturedMagnet, nil
		}
		return "", fmt.Errorf("抓取%s详情页失败: %s", label, redactSensitiveText(err.Error(), apiKey, cookie))
	}
	if rawUA != "" && rawUA != ua && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable) {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		isCF := IsCloudflareChallenge(resp.StatusCode, resp.Header, string(snippet))
		_ = resp.Body.Close()
		if isCF {
			retryResp, rerr := doDetailFetch(rawUA)
			if rerr != nil {
				if capturedMagnet != "" {
					return capturedMagnet, nil
				}
				return "", fmt.Errorf("抓取%s详情页失败: %s", label, redactSensitiveText(rerr.Error(), apiKey, cookie))
			}
			resp = retryResp
		} else {
			return "", fmt.Errorf("%s 详情页返回 HTTP %d", label, resp.StatusCode)
		}
	}
	defer resp.Body.Close()

	if capturedMagnet != "" {
		return capturedMagnet, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("%s 详情页返回 HTTP %d", label, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDetailPageBytes+1))
	if err != nil {
		return "", fmt.Errorf("读取%s详情页失败: %s", label, redactSensitiveText(err.Error(), apiKey, cookie))
	}
	if len(raw) > maxDetailPageBytes {
		return "", fmt.Errorf("%s 详情页体积超过限制", label)
	}
	body := string(raw)
	if looksLikeLoginRedirect(body) {
		return "", fmt.Errorf("%s 详情页返回登录或拦截页，请检查站点 Cookie", label)
	}
	dlURL := ExtractDetailPageDownloadURL(rawPage, body, opts.ExpectedInfoHash)
	if dlURL == "" {
		return "", fmt.Errorf("未能从%s详情页解析出有效下载链接", label)
	}
	// 对提取出的 HTTP(S) 链接再次做基础协议与跨站 SSRF 校验
	if low := strings.ToLower(dlURL); strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		if du, derr := url.Parse(dlURL); derr != nil || du == nil || du.Hostname() == "" {
			return "", fmt.Errorf("%s 详情页解析出的下载链接无效", label)
		} else {
			if scheme == "https" && strings.EqualFold(du.Scheme, "http") {
				return "", fmt.Errorf("%w: 详情页下载链接禁止从 HTTPS 降级为 HTTP", ErrTorrentRedirectBlocked)
			}
			if !strings.EqualFold(du.Hostname(), pu.Hostname()) && !isConfiguredSiteLoopbackMatch(ctx, du.Hostname(), allowedURL) {
				if serr := validateTorrentHostSSRF(ctx, du.Hostname(), baseClient, true); serr != nil {
					return "", fmt.Errorf("%s 详情页下载目标被安全策略拦截: %w", label, serr)
				}
			}
		}
	}
	return dlURL, nil
}

func detailURLHasAuthParam(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u == nil {
		return reDetailSensitiveP.MatchString(s)
	}
	if u.RawQuery == "" {
		return false
	}
	q := u.Query()
	for k, vals := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		if isDetailSensitiveKey(lk) {
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
		if strings.EqualFold(u.Scheme, "magnet") && lk == "tr" {
			for _, v := range vals {
				if detailURLHasAuthParam(v) {
					return true
				}
			}
		}
	}
	return false
}

func isDetailSensitiveKey(lk string) bool {
	switch lk {
	case "passkey", "sign", "token", "key", "authkey", "auth",
		"secret", "apikey", "api_key", "rsskey", "torrent_pass", "downhash", "access_token", "signature", "sig":
		return true
	}
	for _, kw := range []string{"passkey", "authkey", "rsskey", "apikey", "secret", "token"} {
		if strings.Contains(lk, kw) {
			return true
		}
	}
	return false
}

// ExtractDetailPageDownloadURL 从站点种子详情页 HTML 中提取最匹配的下载链接（magnet 或 .torrent 下载地址）。
func ExtractDetailPageDownloadURL(pageURL, htmlBody, expectedInfoHash string) string {
	baseU, _ := url.Parse(strings.TrimSpace(pageURL))
	expHash := strings.ToLower(strings.TrimSpace(expectedInfoHash))

	type scoredCandidate struct {
		url   string
		score int
	}
	seen := make(map[string]struct{})
	var cands []scoredCandidate
	addCand := func(raw string, baseScore int) {
		uStr := strings.TrimSpace(html.UnescapeString(strings.TrimSpace(raw)))
		uStr = strings.TrimRight(uStr, `.,;'"`)
		if uStr == "" {
			return
		}
		low := strings.ToLower(uStr)
		if strings.HasPrefix(low, "magnet:") {
			if _, dup := seen[uStr]; dup {
				return
			}
			seen[uStr] = struct{}{}
			score := baseScore + 10
			if detailURLHasAuthParam(uStr) {
				score += 40
			}
			if expHash != "" && strings.Contains(low, expHash) {
				score += 60
			}
			cands = append(cands, scoredCandidate{url: uStr, score: score})
			return
		}
		if strings.HasPrefix(low, "javascript:") || strings.HasPrefix(low, "data:") || strings.HasPrefix(low, "mailto:") || strings.HasPrefix(low, "#") {
			return
		}
		parsed, err := url.Parse(uStr)
		if err != nil || parsed == nil {
			return
		}
		if baseU != nil {
			parsed = baseU.ResolveReference(parsed)
		}
		pScheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
		if pScheme != "http" && pScheme != "https" {
			return
		}
		resolved := parsed.String()
		lowResolved := strings.ToLower(resolved)
		lowPath := strings.ToLower(parsed.Path)
		looksLikeDownload := strings.Contains(lowPath, "download.php") ||
			strings.Contains(lowPath, "/download/") ||
			strings.HasSuffix(lowPath, "/download") ||
			strings.Contains(lowPath, "/torrent/download") ||
			strings.HasSuffix(lowPath, ".torrent") ||
			strings.Contains(lowPath, "/torrent/gendltoken")
		if !looksLikeDownload {
			return
		}
		if _, dup := seen[resolved]; dup {
			return
		}
		seen[resolved] = struct{}{}
		score := baseScore
		if detailURLHasAuthParam(resolved) {
			score += 40
		}
		if strings.Contains(lowPath, "download.php") {
			score += 15
		}
		if expHash != "" && strings.Contains(lowResolved, expHash) {
			score += 30
		}
		cands = append(cands, scoredCandidate{url: resolved, score: score})
	}

	for _, m := range reDetailAttrLink.FindAllStringSubmatch(htmlBody, 256) {
		val := m[1]
		if val == "" {
			val = m[2]
		}
		addCand(val, 20)
	}
	for _, m := range reDetailMagnetURI.FindAllString(htmlBody, 64) {
		addCand(m, 15)
	}
	if len(cands) == 0 {
		return ""
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if c.score > best.score {
			best = c
		}
	}
	return best.url
}
