// Package netguard 提供 MoviePilot-Neo-Go 全仓统一的出站 HTTP 代理、SSRF 防护、
// 建连期防 DNS Rebinding 拨号与代理感知重定向守卫。
//
// 设计目标：全仓仅维护一份代理与 SSRF 护栏语义，消除各业务模块各自手写导致的：
//  1. 走显式代理（PROXY_HOST / HTTP_PROXY）时仍强制本地 DNS 解析，被本地 DNS 污染 / ::1 / FakeIP 误拦；
//  2. 重定向（如 GitHub 302 -> release-assets.githubusercontent.com）遗漏逐跳代理判定与跨源凭据剥离；
//  3. 非法 PROXY_HOST 静默降级直连泄露出口 IP，或代理位于 127.0.0.1 时被直连 DialContext 自拦截；
//  4. 默认 90s IdleConnTimeout 长于代理/反代 30-60s 空闲回收窗口引发的 unexpected EOF。
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// DefaultIdleConnTimeout 短于常见代理（Clash/Mihomo/Sing-box）、NAT 网关与反代（Nginx/CF）
	// 30-60s 空闲断流窗口，显著降低复用半关闭连接触发 unexpected EOF 的概率。
	DefaultIdleConnTimeout = 25 * time.Second

	// DefaultMaxRedirects 默认允许的最大 HTTP 重定向跳数。
	DefaultMaxRedirects = 5

	// DefaultDNSLookupTimeout 单次本地 DNS 预检/建连解析超时。
	DefaultDNSLookupTimeout = 3 * time.Second
)

// ErrSSRFBlocked 表示目标 URL、重定向目标或连接 IP 被 SSRF 安全策略拦截。
var ErrSSRFBlocked = errors.New("目标地址被 SSRF 安全策略拦截")

// ErrDNSLookupFailed 表示外网目标域名 DNS 解析失败（NXDOMAIN、解析超时或无可用解析记录），
// 属于上游网络/解析故障而非 SSRF 安全策略拦截。
var ErrDNSLookupFailed = errors.New("解析外网目标域名失败")

var (
	runtimeNoProxyMu       sync.RWMutex
	runtimeNoProxyResolver func(context.Context) string
)

// SetRuntimeNoProxyResolver 注入运行期 NO_PROXY 读取器（例如读取 systemconfig / app.env 中的 NO_PROXY），
// 使其在 WebUI 修改后立即热生效并与进程环境变量 NO_PROXY 合并。
func SetRuntimeNoProxyResolver(fn func(context.Context) string) {
	runtimeNoProxyMu.Lock()
	runtimeNoProxyResolver = fn
	runtimeNoProxyMu.Unlock()
}

// RuntimeNoProxy 返回当前合并后的 NO_PROXY（进程环境变量 + 运行期配置，逗号分隔去重）。
func RuntimeNoProxy(ctx context.Context) string {
	envNoProxy := strings.TrimSpace(httpproxy.FromEnvironment().NoProxy)
	runtimeNoProxyMu.RLock()
	fn := runtimeNoProxyResolver
	runtimeNoProxyMu.RUnlock()
	var rtNoProxy string
	if fn != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		rtNoProxy = strings.TrimSpace(fn(ctx))
	}
	return mergeNoProxyTokens(envNoProxy, rtNoProxy)
}

func mergeNoProxyTokens(sources ...string) string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)
	for _, src := range sources {
		if strings.TrimSpace(src) == "" {
			continue
		}
		fields := strings.FieldsFunc(src, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
		})
		for _, f := range fields {
			tok := strings.TrimSpace(f)
			if tok == "" {
				continue
			}
			key := strings.ToLower(tok)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, tok)
		}
	}
	return strings.Join(out, ",")
}

// ResolvedProxy 描述按显式 PROXY_HOST / 环境变量解析出的统一代理路由策略。
type ResolvedProxy struct {
	// ProxyFunc 供 http.Transport.Proxy 使用（无代理时为 nil；非法显式代理时返回 Fail-Closed 错误函数）。
	ProxyFunc func(*http.Request) (*url.URL, error)
	// AllowedProxyAddrs 允许直连 DialContext 放行的代理服务器自身 host:port（小写规范化），
	// 避免本机/局域网代理（如 127.0.0.1:7890）被直连 SSRF 拨号器自拦截。
	AllowedProxyAddrs map[string]struct{}
	// CacheKey 稳定缓存键，用于连接池检测代理配置变更并释放旧连接池。
	CacheKey string
	// Err 非空表示显式代理配置非法（已生成 Fail-Closed ProxyFunc）。
	Err error
}

// CanonicalProxyAddr 将代理 URL 规范化为小写 host:port（补全默认端口 80/443/1080）。
func CanonicalProxyAddr(u *url.URL) string {
	if u == nil || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(u.Host); err == nil && host != "" && port != "" {
		return strings.ToLower(net.JoinHostPort(strings.TrimSpace(host), strings.TrimSpace(port)))
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return ""
	}
	port := "80"
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "https":
		port = "443"
	case "socks5", "socks5h":
		port = "1080"
	}
	return strings.ToLower(net.JoinHostPort(host, port))
}

// ResolveProxy 按统一策略解析代理配置（使用 context.Background() 合并运行期 NO_PROXY）。
func ResolveProxy(rawProxy string, allowEnvFallback bool) ResolvedProxy {
	return ResolveProxyContext(context.Background(), rawProxy, allowEnvFallback)
}

// ResolveProxyContext 按统一策略解析代理配置：
//   - rawProxy 非空：严格使用 domain.ParseStrictProxyURL 校验；非法时返回 Fail-Closed ProxyFunc（绝不静默降级直连）；
//   - rawProxy 为空且 allowEnvFallback=true：实时读取当前环境变量（绕开 http.ProxyFromEnvironment 的 sync.Once 静态缓存）；
//   - rawProxy 为空且 allowEnvFallback=false：纯直连（ProxyFunc=nil）；
//   - 自动合并进程环境变量与运行期 WebUI 配置的 NO_PROXY。
func ResolveProxyContext(ctx context.Context, rawProxy string, allowEnvFallback bool) ResolvedProxy {
	trimmed := strings.TrimSpace(rawProxy)
	envCfg := httpproxy.FromEnvironment()
	noProxy := RuntimeNoProxy(ctx)

	if trimmed != "" {
		pu, err := domain.ParseStrictProxyURL(trimmed)
		if err != nil || pu == nil {
			if err == nil {
				err = domain.ErrInvalidProxyURL
			}
			return ResolvedProxy{
				ProxyFunc: func(*http.Request) (*url.URL, error) {
					return nil, err
				},
				CacheKey: "invalid|" + trimmed,
				Err:      err,
			}
		}
		allowed := map[string]struct{}{}
		if hp := CanonicalProxyAddr(pu); hp != "" {
			allowed[hp] = struct{}{}
		}
		var proxyFn func(*http.Request) (*url.URL, error)
		if noProxy == "" {
			proxyFn = http.ProxyURL(pu)
		} else {
			cfg := &httpproxy.Config{
				HTTPProxy:  pu.String(),
				HTTPSProxy: pu.String(),
				NoProxy:    noProxy,
			}
			pf := cfg.ProxyFunc()
			proxyFn = func(req *http.Request) (*url.URL, error) {
				if req == nil || req.URL == nil {
					return nil, nil
				}
				return pf(req.URL)
			}
		}
		return ResolvedProxy{
			ProxyFunc:         proxyFn,
			AllowedProxyAddrs: allowed,
			CacheKey:          "explicit|" + pu.String() + "|np=" + noProxy,
		}
	}

	if !allowEnvFallback {
		return ResolvedProxy{CacheKey: "direct"}
	}

	var (
		normHTTP  string
		normHTTPS string
		allowed   map[string]struct{}
	)
	if s := strings.TrimSpace(envCfg.HTTPProxy); s != "" {
		if pu, err := domain.ParseStrictProxyURL(s); err == nil && pu != nil {
			normHTTP = pu.String()
			if allowed == nil {
				allowed = make(map[string]struct{}, 2)
			}
			if hp := CanonicalProxyAddr(pu); hp != "" {
				allowed[hp] = struct{}{}
			}
		}
	}
	if s := strings.TrimSpace(envCfg.HTTPSProxy); s != "" {
		if pu, err := domain.ParseStrictProxyURL(s); err == nil && pu != nil {
			normHTTPS = pu.String()
			if allowed == nil {
				allowed = make(map[string]struct{}, 2)
			}
			if hp := CanonicalProxyAddr(pu); hp != "" {
				allowed[hp] = struct{}{}
			}
		}
	}
	if normHTTP == "" && normHTTPS == "" {
		return ResolvedProxy{CacheKey: "env-direct"}
	}
	cleanCfg := &httpproxy.Config{
		HTTPProxy:  normHTTP,
		HTTPSProxy: normHTTPS,
		NoProxy:    noProxy,
	}
	pf := cleanCfg.ProxyFunc()
	return ResolvedProxy{
		ProxyFunc: func(req *http.Request) (*url.URL, error) {
			if req == nil || req.URL == nil {
				return nil, nil
			}
			return pf(req.URL)
		},
		AllowedProxyAddrs: allowed,
		CacheKey:          fmt.Sprintf("env|http=%s|https=%s|np=%s", normHTTP, normHTTPS, noProxy),
	}
}

// RequestUsesProxy 判断给定请求在指定 RoundTripper（或其底层 *http.Transport）下是否实际经由代理出站。
// 若代理函数返回错误（如非法 PROXY_HOST Fail-Closed），原样返回错误以便调用方 Fail-Closed 中止。
func RequestUsesProxy(rt http.RoundTripper, req *http.Request) (bool, error) {
	if rt == nil || req == nil || req.URL == nil {
		return false, nil
	}
	tr, ok := rt.(*http.Transport)
	if !ok || tr == nil || tr.Proxy == nil {
		return false, nil
	}
	pu, err := tr.Proxy(req)
	if err != nil {
		return false, err
	}
	return pu != nil, nil
}

// URLUsesProxy 判断给定 URL 在指定 RoundTripper 下是否实际经由代理出站。
func URLUsesProxy(rt http.RoundTripper, rawURL string) (bool, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return false, nil
	}
	return RequestUsesProxy(rt, &http.Request{URL: u})
}

// ClientUsesProxy 判断给定 URL 在指定 *http.Client 下是否实际经由代理出站。
func ClientUsesProxy(cli *http.Client, rawURL string) (bool, error) {
	if cli == nil {
		return false, nil
	}
	return URLUsesProxy(cli.Transport, rawURL)
}

// URLCheckOptions 控制外网 URL SSRF 护栏校验细粒度策略。
type URLCheckOptions struct {
	// AllowPrivate 为 true 时仅允许合法 http/https 且无内嵌凭据，跳过私网/回环限制（仅供测试或显式允许内网目标的场景）。
	AllowPrivate bool
	// DeferDNSToProxy 为 true 时跳过域名本地 DNS 解析（交给远端显式代理），仍严拦字面私网/回环/元数据 IP、localhost 与非规范数字 IP。
	DeferDNSToProxy bool
	// EnforceStandardProxyPorts 为 true 且 DeferDNSToProxy=true 时，仅放行默认端口或显式 80/443，防止借本机代理探测宿主机非标端口服务。
	EnforceStandardProxyPorts bool
	// AlwaysBlockCloudMeta 为 true 时即使命中 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 也始终阻断链路本地/IMDS（169.254.0.0/16、fe80::/10）、未指定与多播地址。
	AlwaysBlockCloudMeta bool
	// Resolver 可选自定义 DNS 解析器（nil 时使用 net.DefaultResolver）。
	Resolver *net.Resolver
}

// IsAlwaysBlockedIP 判断 IP 是否属于任何场景都必须禁止的云元数据/链路本地/未指定/多播地址。
func IsAlwaysBlockedIP(ip net.IP) bool {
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
		addr.IsUnspecified() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast()
}

// IsAlwaysBlockedHost 判断主机名是否属于云元数据或链路本地保留主机。
func IsAlwaysBlockedHost(rawHost string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	return h == "metadata.google.internal" ||
		h == "metadata.goog" ||
		h == "169.254.169.254"
}

// IsLocalReservedHost 判断主机名是否属于 localhost / *.localhost / *.local / *.internal 保留内网域名。
func IsLocalReservedHost(rawHost string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	return h == "" ||
		h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") ||
		strings.HasSuffix(h, ".internal")
}

// ValidateIP 校验单个目标 IP 是否被 SSRF 策略阻断。
func ValidateIP(ctx context.Context, ip net.IP, alwaysBlockMeta bool) error {
	if ip == nil {
		return fmt.Errorf("%w: 禁止访问无效 IP", ErrSSRFBlocked)
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("%w: 禁止访问无效 IP", ErrSSRFBlocked)
	}
	addr = addr.Unmap()
	unmappedIP := net.IP(addr.AsSlice())
	if alwaysBlockMeta && IsAlwaysBlockedIP(unmappedIP) {
		return fmt.Errorf("%w: 目标地址 %s 属于链路本地/云元数据/未指定保留网段", ErrSSRFBlocked, addr.String())
	}
	if domain.IsBlockedExternalIP(ctx, unmappedIP) {
		if addr.IsLoopback() {
			return fmt.Errorf("%w: 目标地址 %s 属于本机回环网段（若因本地 DNS 污染/IPv6 过滤返回回环地址，请配置 PROXY_HOST 走代理或修正上游 DNS，切勿将回环地址加入白名单）", ErrSSRFBlocked, addr.String())
		}
		return fmt.Errorf("%w: 目标地址 %s 属于受限内网/保留网段（如需放行内网或 FakeIP 网段，请配置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）", ErrSSRFBlocked, addr.String())
	}
	return nil
}

// CheckProxyStandardPort 校验代理远端解析路径目标端口：仅放行协议默认端口或显式 80/443。
func CheckProxyStandardPort(u *url.URL) error {
	if u == nil {
		return nil
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return fmt.Errorf("%w: 代理请求仅允许默认端口或 80/443，拒绝端口 %s", ErrSSRFBlocked, port)
	}
	return nil
}

// ValidateURL 对外网出站 URL 执行统一 SSRF 护栏校验。
func ValidateURL(ctx context.Context, rawURL string, opts URLCheckOptions) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: 目标 URL 不能为空", ErrSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: 无效 URL: %w", ErrSSRFBlocked, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 仅允许 http/https 协议", ErrSSRFBlocked)
	}
	if u.User != nil {
		return fmt.Errorf("%w: 禁止 URL 内嵌用户名/密码凭据", ErrSSRFBlocked)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: 缺少主机名", ErrSSRFBlocked)
	}
	if rawPort := u.Port(); rawPort != "" {
		portNum, perr := strconv.Atoi(rawPort)
		if perr != nil || portNum < 1 || portNum > 65535 {
			return fmt.Errorf("%w: 非法目标端口 %q", ErrSSRFBlocked, rawPort)
		}
	}
	if opts.AllowPrivate {
		return nil
	}

	if opts.DeferDNSToProxy && opts.EnforceStandardProxyPorts {
		if err := CheckProxyStandardPort(u); err != nil {
			return err
		}
	}

	lowHost := strings.ToLower(strings.TrimRight(host, "."))
	if IsAlwaysBlockedHost(lowHost) {
		return fmt.Errorf("%w: 禁止访问云元数据或保留主机 %q", ErrSSRFBlocked, host)
	}
	if IsLocalReservedHost(lowHost) {
		return fmt.Errorf("%w: 禁止访问本机或内网域名 %q", ErrSSRFBlocked, host)
	}

	if addr, aerr := netip.ParseAddr(lowHost); aerr == nil {
		unmapped := addr.Unmap()
		return ValidateIP(ctx, net.IP(unmapped.AsSlice()), opts.AlwaysBlockCloudMeta)
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		return ValidateIP(ctx, ip, opts.AlwaysBlockCloudMeta)
	}
	if domain.IsNonCanonicalNumericIPv4Host(lowHost) {
		return fmt.Errorf("%w: 禁止非规范数字 IP 主机名 %q", ErrSSRFBlocked, host)
	}

	if opts.DeferDNSToProxy {
		return nil
	}

	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	resolveCtx, cancel := context.WithTimeout(ctx, DefaultDNSLookupTimeout)
	defer cancel()
	addrs, rerr := resolver.LookupIPAddr(resolveCtx, lowHost)
	if rerr != nil {
		return fmt.Errorf("%w: %s", ErrDNSLookupFailed, host)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: 域名 %q 无可用解析记录", ErrDNSLookupFailed, host)
	}
	// 全量解析 IP 逐一检查（CK-05 铁律：含任一受限 IP 即整域名拒绝）
	for _, a := range addrs {
		if ierr := ValidateIP(ctx, a.IP, opts.AlwaysBlockCloudMeta); ierr != nil {
			return ierr
		}
	}
	return nil
}

// ValidateURLForTransport 根据 Transport 对目标 URL 的真实代理路由结果自动执行 SSRF 校验：
//   - 若代理函数返回 Fail-Closed 错误，立即返回该错误；
//   - 若请求将经代理出站，自动开启 DeferDNSToProxy；
//   - 若请求将直连（无代理或命中 NO_PROXY），自动执行完整本地 DNS + 全量 IP 校验。
func ValidateURLForTransport(ctx context.Context, rt http.RoundTripper, rawURL string, opts URLCheckOptions) error {
	useProxy, perr := URLUsesProxy(rt, rawURL)
	if perr != nil {
		return perr
	}
	opts.DeferDNSToProxy = useProxy
	return ValidateURL(ctx, rawURL, opts)
}

// TransportOptions 控制统一安全 HTTP Transport 的构建参数。
type TransportOptions struct {
	Proxy                ResolvedProxy
	AllowPrivate         bool
	AlwaysBlockCloudMeta bool
	DialTimeout          time.Duration
	KeepAlive            time.Duration
	IdleConnTimeout      time.Duration
	MaxIdleConns         int
	MaxIdleConnsPerHost  int
	Resolver             *net.Resolver
}

// NewTransport 构造带连接期二次 IP 校验（防 DNS Rebinding）与代理服务器白名单放行的安全 Transport：
//   - 拨号目标精确命中 opts.Proxy.AllowedProxyAddrs（显式或环境变量代理自身 host:port）时，放行标准拨号器；
//   - 其余一切直连目标一律执行连接期全量 IP 预检并绑定已检 IP 拨号；
//   - 统一默认 IdleConnTimeout=25s，避免复用代理/反代半关闭连接触发 unexpected EOF。
func NewTransport(opts TransportOptions) *http.Transport {
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	keepAlive := opts.KeepAlive
	if keepAlive <= 0 {
		keepAlive = 30 * time.Second
	}
	idleTimeout := opts.IdleConnTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleConnTimeout
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 100
	}
	maxIdlePerHost := opts.MaxIdleConnsPerHost
	if maxIdlePerHost <= 0 {
		maxIdlePerHost = 16
	}
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: keepAlive}
	allowedProxyAddrs := opts.Proxy.AllowedProxyAddrs

	return &http.Transport{
		Proxy:                 opts.Proxy.ProxyFunc,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   maxIdlePerHost,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if len(allowedProxyAddrs) > 0 {
				if _, ok := allowedProxyAddrs[strings.ToLower(strings.TrimSpace(addr))]; ok {
					return dialer.DialContext(ctx, network, addr)
				}
			}
			if opts.AllowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: 无效目标地址 %q: %w", ErrSSRFBlocked, addr, err)
			}
			if portNum, perr := strconv.Atoi(port); perr != nil || portNum < 1 || portNum > 65535 {
				return nil, fmt.Errorf("%w: 非法目标端口 %q", ErrSSRFBlocked, port)
			}
			cleanHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if IsAlwaysBlockedHost(cleanHost) {
				return nil, fmt.Errorf("%w: 禁止连接云元数据或保留主机 %q", ErrSSRFBlocked, host)
			}
			if IsLocalReservedHost(cleanHost) {
				return nil, fmt.Errorf("%w: 禁止连接本机或内网域名 %q", ErrSSRFBlocked, host)
			}
			if parsedAddr, perr := netip.ParseAddr(cleanHost); perr == nil {
				unmapped := parsedAddr.Unmap()
				if verr := ValidateIP(ctx, net.IP(unmapped.AsSlice()), opts.AlwaysBlockCloudMeta); verr != nil {
					return nil, verr
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(unmapped.String(), port))
			}
			if ip := net.ParseIP(cleanHost); ip != nil {
				if verr := ValidateIP(ctx, ip, opts.AlwaysBlockCloudMeta); verr != nil {
					return nil, verr
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			if domain.IsNonCanonicalNumericIPv4Host(cleanHost) {
				return nil, fmt.Errorf("%w: 禁止连接非规范数字 IP 主机名 %q", ErrSSRFBlocked, host)
			}

			resolveCtx, cancel := context.WithTimeout(ctx, DefaultDNSLookupTimeout)
			ips, rerr := resolver.LookupIPAddr(resolveCtx, cleanHost)
			cancel()
			if rerr != nil {
				return nil, fmt.Errorf("%w: %s", ErrDNSLookupFailed, cleanHost)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: 域名 %q 无可用解析记录", ErrDNSLookupFailed, cleanHost)
			}
			// CK-05 铁律：先全量检查全部解析 IP，全部通过后再逐一拨号
			for _, ipAddr := range ips {
				if verr := ValidateIP(ctx, ipAddr.IP, opts.AlwaysBlockCloudMeta); verr != nil {
					return nil, verr
				}
			}
			var lastErr error
			for _, ipAddr := range ips {
				conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		},
	}
}

// RedirectOptions 控制统一安全 CheckRedirect 行为。
type RedirectOptions struct {
	MaxRedirects              int
	AllowPrivate              bool
	AlwaysBlockCloudMeta      bool
	EnforceStandardProxyPorts bool
	ForbidHTTPSDowngrade      bool
	StripCrossOriginAuth      bool
	// Resolver 可选自定义 DNS 解析器（nil 时使用 net.DefaultResolver）。
	Resolver *net.Resolver
	// ExtraCheck 可选业务附加检查（例如图片白名单或同域检查），在核心 SSRF 校验通过后执行。
	ExtraCheck func(req *http.Request, via []*http.Request) error
}

// MakeCheckRedirect 构造代理感知的安全重定向守卫：
//   - 限制最大重定向次数（默认 5）；
//   - 可选拦截 HTTPS -> HTTP 明文降级；
//   - 每一跳实时查询 rt 是否走代理（含 NO_PROXY），自动切换 DeferDNSToProxy vs 全量本地 DNS 校验；
//   - 可选在跨源跳转时自动剥离 Cookie / Authorization / Proxy-Authorization / X-API-Key。
func MakeCheckRedirect(rt http.RoundTripper, opts RedirectOptions) func(req *http.Request, via []*http.Request) error {
	maxRedirects := opts.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("超过最大允许重定向次数 (%d)", maxRedirects)
		}
		if req == nil || req.URL == nil {
			return fmt.Errorf("%w: 重定向目标为空", ErrSSRFBlocked)
		}
		if opts.ForbidHTTPSDowngrade {
			scheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
			for _, prev := range via {
				if prev != nil && prev.URL != nil && strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
					return fmt.Errorf("%w: 禁止从 HTTPS 降级重定向为明文 HTTP", ErrSSRFBlocked)
				}
			}
		}
		if err := ValidateURLForTransport(req.Context(), rt, req.URL.String(), URLCheckOptions{
			AllowPrivate:              opts.AllowPrivate,
			EnforceStandardProxyPorts: opts.EnforceStandardProxyPorts,
			AlwaysBlockCloudMeta:      opts.AlwaysBlockCloudMeta,
			Resolver:                  opts.Resolver,
		}); err != nil {
			return err
		}
		if opts.StripCrossOriginAuth && len(via) > 0 && via[0] != nil && via[0].URL != nil {
			if !sameOrigin(via[0].URL, req.URL) {
				req.Header.Del("Cookie")
				req.Header.Del("Cookie2")
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("X-API-Key")
				req.Header.Del("X-Auth-Token")
			}
		}
		if opts.ExtraCheck != nil {
			return opts.ExtraCheck(req, via)
		}
		return nil
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(strings.TrimSuffix(a.Hostname(), "."), strings.TrimSuffix(b.Hostname(), ".")) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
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

// NewHTTPClient 一步构建同时具备安全 Transport 与代理感知 CheckRedirect 的 *http.Client。
func NewHTTPClient(timeout time.Duration, trOpts TransportOptions, redirOpts RedirectOptions) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if redirOpts.Resolver == nil && trOpts.Resolver != nil {
		redirOpts.Resolver = trOpts.Resolver
	}
	tr := NewTransport(trOpts)
	return &http.Client{
		Timeout:       timeout,
		Transport:     tr,
		CheckRedirect: MakeCheckRedirect(tr, redirOpts),
	}, tr
}
