package cloudgdrive

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
)

var restrictedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmark
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("100::/64"),        // IPv6 Discard
}

// IsRestrictedIP 拦截私网、回环、Link-Local（169.254.169.254 云元数据）、多播与保留网段，防范 SSRF。
func IsRestrictedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, p := range restrictedIPPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// ValidateProxyURL 校验 HTTP/HTTPS/SOCKS5 代理地址格式（空串返回 nil,nil；非空非法严格报错 Fail-Closed）。
func ValidateProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.ContainsAny(trimmed, " \t\r\n#") {
		return nil, fmt.Errorf("%w: 包含空白、控制字符或未编码的 # 片段符号", ErrInvalidProxy)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Hostname()) == "" {
		return nil, fmt.Errorf("%w: 缺少有效主机地址", ErrInvalidProxy)
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("%w: 代理地址不允许包含 fragment", ErrInvalidProxy)
	}
	// 严格拒绝空端口（如 http://127.0.0.1:）或越界端口（仅允许 1~65535）
	if strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("%w: 代理端口号不能为空", ErrInvalidProxy)
	}
	if portStr := u.Port(); portStr != "" {
		portNum, perr := strconv.Atoi(portStr)
		if perr != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("%w: 代理端口号越界或非法 (%s)", ErrInvalidProxy, portStr)
		}
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	default:
		return nil, fmt.Errorf("%w: 不支持的代理协议 %q（仅支持 http/https/socks5/socks5h）", ErrInvalidProxy, u.Scheme)
	}
}

// MaskProxyURL 脱敏代理 URL 中的密码片段（统一 6 星 :******@ 与 config.MaskProxyURL 对齐；异常或含 # 时 Fail-Closed 返回 "******"）。
func MaskProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "#") {
		return "******"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return "******"
	}
	if u.User != nil {
		if _, hasPwd := u.User.Password(); hasPwd {
			u.User = url.UserPassword(u.User.Username(), "MP_MASK_TOKEN")
			return strings.Replace(u.String(), ":MP_MASK_TOKEN@", ":******@", 1)
		}
	}
	return u.String()
}

// IsAllowedGoogleHost 校验主机名是否属于受信任的 Google 官方域（同时允许根域、合法子域与尾随点 FQDN）。
func IsAllowedGoogleHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || strings.ContainsAny(h, " \t\r\n/\\@?#:") {
		return false
	}
	for _, root := range []string{
		"googleapis.com",
		"googleusercontent.com",
		"google.com",
	} {
		if h == root || strings.HasSuffix(h, "."+root) {
			return true
		}
	}
	return false
}

// ValidateTrustedGoogleURL 校验 Google API / OAuth / Resumable Upload 会话地址安全性。
func ValidateTrustedGoogleURL(rawURL string, allowAny bool) error {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.Host == "" || u.User != nil {
		return errors.New("Google Drive 请求地址无效")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if allowAny {
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("不支持的协议: %s", scheme)
		}
		return nil
	}
	if scheme != "https" {
		return fmt.Errorf("拒绝非 HTTPS 的 Google Drive 请求地址: %s", scheme)
	}
	if !IsAllowedGoogleHost(u.Hostname()) {
		return fmt.Errorf("Google Drive 请求域名不在官方白名单中: %s", u.Hostname())
	}
	return nil
}

// ValidateWorkerURLTemplate 校验外部 Cloudflare Worker / 302 网关模板（强制 HTTPS + 禁私网/回环目标 + 必须含 {file_id} 占位符）。
func ValidateWorkerURLTemplate(rawTpl string, allowAny bool) error {
	tpl := strings.TrimSpace(rawTpl)
	if tpl == "" {
		return errors.New("worker_302 模式下必须填写外部 Worker URL 模板")
	}
	if strings.ContainsAny(tpl, "\r\n\t ") {
		return errors.New("Worker URL 模板包含非法空白或控制字符")
	}
	if !strings.Contains(tpl, "{file_id}") {
		return errors.New("Worker URL 模板必须包含 {file_id} 占位符")
	}
	probeURL := strings.NewReplacer(
		"{file_id}", "sampleFileId123",
		"{name}", "sample.mkv",
		"{exp}", "1700000000",
		"{sig}", "0123456789abcdef",
	).Replace(tpl)
	u, err := url.Parse(probeURL)
	if err != nil || u == nil || u.Host == "" || u.User != nil {
		return errors.New("Worker URL 模板格式无效")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if !allowAny {
		if scheme != "https" {
			return errors.New("外部 Worker 302 网关必须使用 https:// 协议")
		}
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
		if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
			strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return fmt.Errorf("外部 Worker 网关禁止指向本地或内网域名: %s", host)
		}
		if ip := net.ParseIP(host); ip != nil && IsRestrictedIP(ip) {
			return fmt.Errorf("外部 Worker 网关禁止指向私网或受限 IP: %s", host)
		}
	} else if scheme != "http" && scheme != "https" {
		return fmt.Errorf("不支持的 Worker 协议: %s", scheme)
	}
	return nil
}

// ValidateWorkerResolvedIPs 对外部 Worker 域名执行全量 DNS IP 预检（防 CK-05 多 IP 含私网绕过）。
func ValidateWorkerResolvedIPs(ctx context.Context, rawTpl string, lookupFn func(context.Context, string) ([]net.IP, error)) error {
	probeURL := strings.NewReplacer(
		"{file_id}", "sampleFileId123",
		"{name}", "sample.mkv",
		"{exp}", "1700000000",
		"{sig}", "0123456789abcdef",
	).Replace(strings.TrimSpace(rawTpl))
	u, err := url.Parse(probeURL)
	if err != nil || u == nil || u.Hostname() == "" {
		return errors.New("Worker URL 模板格式无效")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if ip := net.ParseIP(host); ip != nil {
		if IsRestrictedIP(ip) {
			return fmt.Errorf("外部 Worker 网关禁止指向受限 IP: %s", host)
		}
		return nil
	}
	var ips []net.IP
	if lookupFn != nil {
		ips, err = lookupFn(ctx, host)
	} else {
		addrs, lerr := net.DefaultResolver.LookupIPAddr(ctx, host)
		err = lerr
		for _, a := range addrs {
			if a.IP != nil {
				ips = append(ips, a.IP)
			}
		}
	}
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("解析外部 Worker 域名 %s 失败: %w", host, err)
	}
	for _, ip := range ips {
		if IsRestrictedIP(ip) {
			return fmt.Errorf("外部 Worker 域名 %s 解析包含受限私网/元数据 IP(%s)，已整域名拒绝", host, ip.String())
		}
	}
	return nil
}

// BuildWorkerRedirectURL 根据模板与可选 HMAC 密钥构造外部 Worker 302 播放地址。
// GD-20：按占位符所处 URL 段落区分编码（path 段用 url.PathEscape，query 段用 url.QueryEscape），彻底防范 &/= 参数注入。
func BuildWorkerRedirectURL(tpl, signSecret, fileID, fileName string, expiresAt time.Time) (string, error) {
	expStr := strconv.FormatInt(expiresAt.Unix(), 10)
	sig := ""
	if secret := strings.TrimSpace(signSecret); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(fileID + "|" + expStr))
		sig = hex.EncodeToString(mac.Sum(nil))[:32]
	}
	raw := strings.TrimSpace(tpl)
	pathRepl := strings.NewReplacer(
		"{file_id}", url.PathEscape(fileID),
		"{name}", url.PathEscape(fileName),
		"{exp}", expStr,
		"{sig}", sig,
	)
	queryRepl := strings.NewReplacer(
		"{file_id}", url.QueryEscape(fileID),
		"{name}", url.QueryEscape(fileName),
		"{exp}", expStr,
		"{sig}", sig,
	)
	var out string
	if qIdx := strings.IndexByte(raw, '?'); qIdx >= 0 {
		basePart := raw[:qIdx]
		rest := raw[qIdx+1:]
		if fIdx := strings.IndexByte(rest, '#'); fIdx >= 0 {
			queryPart := rest[:fIdx]
			fragPart := rest[fIdx+1:]
			out = pathRepl.Replace(basePart) + "?" + queryRepl.Replace(queryPart) + "#" + pathRepl.Replace(fragPart)
		} else {
			out = pathRepl.Replace(basePart) + "?" + queryRepl.Replace(rest)
		}
	} else if fIdx := strings.IndexByte(raw, '#'); fIdx >= 0 {
		out = pathRepl.Replace(raw[:fIdx]) + "#" + pathRepl.Replace(raw[fIdx+1:])
	} else {
		out = pathRepl.Replace(raw)
	}
	if strings.Contains(out, "{") || strings.Contains(out, "}") {
		return "", errors.New("Worker URL 模板包含未知占位符")
	}
	return out, nil
}

func noRedirectCheck(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// makeSafeRedirectCheck 为流式代理与 MediaInfo 探测构造受控重定向检查器：
// - 限跳数 ≤ 5；
// - 生产模式（!allowAnyHost）严格要求 HTTPS、禁止 Userinfo、禁止私网/元数据/保留 IP 与本地主机名，且仅放行受信任 Google/CDN 域（解决 GD-12 SSRF 与 GD-13 302 分流 502）；
// - 跨源重定向自动剥离 Authorization / Cookie / Proxy-Authorization，绝不向第三方 CDN 泄漏 Bearer Token。
func (c *Client) makeSafeRedirectCheck() func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("Google Drive 重定向次数超过安全上限(5)")
		}
		if req == nil || req.URL == nil {
			return errors.New("Google Drive 重定向目标地址为空")
		}
		if req.URL.User != nil {
			return errors.New("Google Drive 拒绝含内嵌账密的重定向地址")
		}
		scheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(req.URL.Hostname()), "."))
		if !c.allowAnyHost {
			if scheme != "https" {
				return fmt.Errorf("Google Drive 拒绝降级或非 HTTPS 重定向: %s", scheme)
			}
			if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
				strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
				return fmt.Errorf("Google Drive 拒绝指向本地/内网主机的重定向: %s", host)
			}
			if ip := net.ParseIP(host); ip != nil {
				if IsRestrictedIP(ip) {
					return fmt.Errorf("Google Drive 拒绝指向受限/元数据 IP 的重定向: %s", host)
				}
				return fmt.Errorf("Google Drive 拒绝指向裸 IP 的重定向: %s", host)
			}
			if !IsAllowedGoogleHost(host) {
				return fmt.Errorf("Google Drive 重定向目标域名不在受信任官方白名单中: %s", host)
			}
		} else if scheme != "http" && scheme != "https" {
			return fmt.Errorf("不支持的重定向协议: %s", scheme)
		}

		// 跨源重定向剥离敏感认证头（Google alt=media 302 到 googleusercontent.com CDN 携带独立签名，不需也不能暴露 OAuth Bearer Token）
		if len(via) > 0 && via[0] != nil && via[0].URL != nil {
			orig := via[0].URL
			if !strings.EqualFold(orig.Host, req.URL.Host) || !strings.EqualFold(orig.Scheme, req.URL.Scheme) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Proxy-Authorization")
			}
		}
		return nil
	}
}

func buildTransportForProxy(proxyMode ProxyMode, resolvedProxy *url.URL, allowAnyHost bool) *http.Transport {
	opts := cloudkit.TransportOptions{
		DialTimeout:         15 * time.Second,
		KeepAlive:           30 * time.Second,
		DNSTTL:              3 * time.Minute,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	if !allowAnyHost && resolvedProxy == nil {
		// 直连模式下启用全量 IP SSRF 防护（走显式或环境变量代理时由代理节点完成出站连接，避免误拦本机回环/局域网代理 IP）
		opts.CheckIP = func(ip net.IP) error {
			if IsRestrictedIP(ip) {
				return fmt.Errorf("Google Drive 拦截受限目标 IP: %s", ip.String())
			}
			return nil
		}
	}
	switch {
	case proxyMode == ProxyModeDirect:
		opts.DisableProxy = true
	case resolvedProxy != nil:
		fixed := resolvedProxy
		opts.Proxy = func(_ *http.Request) (*url.URL, error) {
			return fixed, nil
		}
	default:
		// 未配置全局 PROXY_HOST 且探测无环境变量代理时，强制直连确保与 CheckIP 语义一致
		opts.DisableProxy = true
	}
	return cloudkit.NewHTTP2Transport(opts)
}

// resolveProxySpec 解析当前生效的代理策略；任何非空非法代理配置一律 Fail-Closed 报错，绝不静默直连。
func (c *Client) resolveProxySpec(ctx context.Context, cred Credential) (mode ProxyMode, proxyURL *url.URL, cacheKey string, err error) {
	mode = cred.NormalizedProxyMode()
	switch mode {
	case ProxyModeDirect:
		return ProxyModeDirect, nil, "direct", nil
	case ProxyModeCustom:
		raw := strings.TrimSpace(cred.ProxyURL)
		if raw == "" {
			return ProxyModeCustom, nil, "", fmt.Errorf("%w: 自定义代理模式下代理地址不能为空", ErrInvalidProxy)
		}
		pu, perr := ValidateProxyURL(raw)
		if perr != nil {
			return ProxyModeCustom, nil, "", perr
		}
		return ProxyModeCustom, pu, "custom:" + pu.String(), nil
	default: // ProxyModeInherit
		rawGlobal := ""
		if c.globalProxyProvider != nil {
			rawGlobal = strings.TrimSpace(c.globalProxyProvider(ctx))
		}
		if rawGlobal != "" {
			pu, perr := ValidateProxyURL(rawGlobal)
			if perr != nil {
				return ProxyModeInherit, nil, "", perr
			}
			return ProxyModeInherit, pu, "inherit:" + pu.String(), nil
		}
		// GD-14：无全局 PROXY_HOST 时实时探测环境变量 HTTP_PROXY/HTTPS_PROXY（绕过标准库 http.ProxyFromEnvironment 的 sync.Once 缓存）；
		// 若命中合法环境代理则作为 resolvedProxy 传入，避免直连 SSRF CheckIP 误拦截本机 127.0.0.1 / 局域网代理地址。
		probeTarget := c.apiBaseURL
		if strings.TrimSpace(probeTarget) == "" {
			probeTarget = DefaultAPIBaseURL
		}
		if probeURL, perr := url.Parse(probeTarget); perr == nil && probeURL != nil {
			envProxy, envErr := httpproxy.FromEnvironment().ProxyFunc()(probeURL)
			if envErr != nil {
				return ProxyModeInherit, nil, "", fmt.Errorf("%w: 环境变量代理配置无效: %v", ErrInvalidProxy, envErr)
			}
			if envProxy != nil {
				pu, verr := ValidateProxyURL(envProxy.String())
				if verr != nil {
					return ProxyModeInherit, nil, "", verr
				}
				return ProxyModeInherit, pu, "inherit:env:" + pu.String(), nil
			}
		}
		return ProxyModeInherit, nil, "inherit:direct", nil
	}
}

func (c *Client) getTransport(ctx context.Context, cred Credential) (*http.Transport, error) {
	startGen := c.trGen.Load()
	mode, pu, key, err := c.resolveProxySpec(ctx, cred)
	if err != nil {
		// GD-19：切换至非法代理失败时立即清理旧代理连接池，防止陈旧空闲连接残留
		c.InvalidateProxyTransport()
		return nil, err
	}
	c.trMu.Lock()
	if c.cachedTr != nil && c.cachedTrKey == key && c.trGen.Load() == startGen {
		tr := c.cachedTr
		c.trMu.Unlock()
		return tr, nil
	}
	c.trMu.Unlock()

	tr := buildTransportForProxy(mode, pu, c.allowAnyHost)

	c.trMu.Lock()
	if c.trGen.Load() != startGen {
		// GD-19：构造期间发生并发代际失效，拒绝用旧代理配置覆写缓存
		c.trMu.Unlock()
		return tr, nil
	}
	if c.cachedTr != nil && c.cachedTrKey == key {
		existing := c.cachedTr
		c.trMu.Unlock()
		go tr.CloseIdleConnections()
		return existing, nil
	}
	old := c.cachedTr
	c.cachedTr = tr
	c.cachedTrKey = key
	c.trMu.Unlock()
	if old != nil {
		go old.CloseIdleConnections()
	}
	return tr, nil
}

// InvalidateProxyTransport 在全局 PROXY_HOST 热更新或代理切换时递增代际并主动释放旧连接池。
func (c *Client) InvalidateProxyTransport() {
	if c == nil {
		return
	}
	c.trGen.Add(1)
	c.trMu.Lock()
	old := c.cachedTr
	c.cachedTr = nil
	c.cachedTrKey = ""
	c.trMu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

func (c *Client) httpClientWithRedirect(ctx context.Context, cred Credential, timeout time.Duration, checkRedirect func(*http.Request, []*http.Request) error) (*http.Client, error) {
	if c.injectedHTTP != nil {
		if _, _, _, err := c.resolveProxySpec(ctx, cred); err != nil {
			c.InvalidateProxyTransport()
			return nil, err
		}
		cp := *c.injectedHTTP
		if timeout > 0 {
			cp.Timeout = timeout
		}
		if checkRedirect != nil {
			cp.CheckRedirect = checkRedirect
		}
		return &cp, nil
	}
	tr, err := c.getTransport(ctx, cred)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: checkRedirect,
	}, nil
}

func (c *Client) httpClientFor(ctx context.Context, cred Credential, timeout time.Duration, disableRedirect bool) (*http.Client, error) {
	var checkRedirect func(*http.Request, []*http.Request) error
	if disableRedirect {
		checkRedirect = noRedirectCheck
	} else {
		checkRedirect = c.makeSafeRedirectCheck()
	}
	return c.httpClientWithRedirect(ctx, cred, timeout, checkRedirect)
}

// StreamHTTPClient 返回面向服务端零缓冲流式播放的代理 HTTP 客户端：
// 无整请求超时（由请求 ctx 控制生命周期），并安装受控安全重定向检查器以跟随 Google alt=media 302 CDN 分流（GD-13）。
func (c *Client) StreamHTTPClient(ctx context.Context) (*http.Client, error) {
	if c == nil {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	// 播放流严禁设置全局 Client.Timeout（否则长影片播到固定分钟会断流），取消由请求 ctx 控制
	return c.httpClientWithRedirect(ctx, cred, 0, c.makeSafeRedirectCheck())
}

// ProbeHTTPClient 返回面向 MediaInfo 开头字节探测的代理 HTTP 客户端（带合理超时及严格重定向 SSRF 校验，GD-12）。
func (c *Client) ProbeHTTPClient(ctx context.Context) (*http.Client, error) {
	if c == nil {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	return c.httpClientWithRedirect(ctx, cred, 30*time.Second, c.makeSafeRedirectCheck())
}
