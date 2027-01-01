package netguard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestResolveProxy_StrictFailClosedAndLiveEnv(t *testing.T) {
	// 1. 显式非法代理：严格 Fail-Closed，绝不降级直连
	bad := ResolveProxy("ftp://127.0.0.1:21", true)
	if bad.Err == nil || bad.ProxyFunc == nil {
		t.Fatalf("非法显式代理必须返回 Err 与 Fail-Closed ProxyFunc")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if pu, err := bad.ProxyFunc(req); err == nil || pu != nil {
		t.Fatalf("Fail-Closed ProxyFunc 必须返回错误，实际 pu=%v err=%v", pu, err)
	}

	// 2. 实时环境变量读取（不受 http.ProxyFromEnvironment sync.Once 限制）+ NO_PROXY
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("NO_PROXY", "internal.example")

	envRes := ResolveProxy("", true)
	if envRes.Err != nil || envRes.ProxyFunc == nil {
		t.Fatalf("环境代理应正常解析，err=%v", envRes.Err)
	}
	if _, ok := envRes.AllowedProxyAddrs["127.0.0.1:7890"]; !ok {
		t.Fatalf("环境代理地址应加入 AllowedProxyAddrs，实际=%v", envRes.AllowedProxyAddrs)
	}
	pu1, err := envRes.ProxyFunc(req)
	if err != nil || pu1 == nil || pu1.String() != "http://127.0.0.1:7890" {
		t.Fatalf("外网请求应命中环境代理，实际 pu=%v err=%v", pu1, err)
	}
	noProxyReq, _ := http.NewRequest(http.MethodGet, "http://internal.example/", nil)
	if pu2, err := envRes.ProxyFunc(noProxyReq); err != nil || pu2 != nil {
		t.Fatalf("命中 NO_PROXY 的请求应返回 nil 代理，实际 pu=%v err=%v", pu2, err)
	}

	// 3. allowEnvFallback=false 时即使设置了环境变量也强制直连
	direct := ResolveProxy("", false)
	if direct.ProxyFunc != nil {
		t.Fatalf("allowEnvFallback=false 应强制直连，实际 ProxyFunc 非 nil")
	}
}

func TestValidateURL_ProxyDefersDNSWhileBlockingLiteralSSRFAndPorts(t *testing.T) {
	ctx := context.Background()
	failingResolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("forced dns failure")
		},
	}

	// 直连遇到本地 DNS 失败必须拦截
	if err := ValidateURL(ctx, "https://release-assets.githubusercontent.com/asset.tar.gz", URLCheckOptions{
		Resolver: failingResolver,
	}); err == nil {
		t.Fatal("直连遇到本地 DNS 失败必须返回错误")
	}

	// 走代理跳过本地 DNS 解析
	if err := ValidateURL(ctx, "https://release-assets.githubusercontent.com/asset.tar.gz", URLCheckOptions{
		DeferDNSToProxy:           true,
		EnforceStandardProxyPorts: true,
		Resolver:                  failingResolver,
	}); err != nil {
		t.Fatalf("代理路径应跳过本地 DNS 解析，实际=%v", err)
	}

	// 走代理依然严拦字面回环/私网/元数据/非规范 IP 与非标端口
	blocked := []string{
		"http://127.0.0.1/a",
		"http://[::1]/a",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost/a",
		"http://0x7f000001/a",
		"https://release-assets.githubusercontent.com:8080/a",
	}
	for _, u := range blocked {
		err := ValidateURL(ctx, u, URLCheckOptions{
			DeferDNSToProxy:           true,
			EnforceStandardProxyPorts: true,
			Resolver:                  failingResolver,
		})
		if err == nil || !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("代理路径必须以 ErrSSRFBlocked 拦截 %q，实际=%v", u, err)
		}
	}
}

func TestNewHTTPClient_ProxyRedirectDefersDNSAndStripsCrossOriginAuth(t *testing.T) {
	failingResolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("forced dns failure")
		},
	}

	var sawAuthOnTarget atomic.Bool
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "github.example.test" && r.URL.Path == "/dl":
			w.Header().Set("Location", "http://release-assets.githubusercontent.com/file.tar.gz")
			w.WriteHeader(http.StatusFound)
		case r.Host == "release-assets.githubusercontent.com":
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				sawAuthOnTarget.Store(true)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK-TARBALL"))
		case r.Host == "github.example.test" && r.URL.Path == "/evil-meta":
			w.Header().Set("Location", "http://169.254.169.254/latest/meta-data/")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockProxy.Close()

	cli, tr := NewHTTPClient(
		5*time.Second,
		TransportOptions{
			Proxy:    ResolveProxy(mockProxy.URL, false),
			Resolver: failingResolver,
		},
		RedirectOptions{
			EnforceStandardProxyPorts: true,
			StripCrossOriginAuth:      true,
			ForbidHTTPSDowngrade:      true,
		},
	)
	defer tr.CloseIdleConnections()

	if tr.IdleConnTimeout != DefaultIdleConnTimeout {
		t.Fatalf("期望 IdleConnTimeout=%v，实际=%v", DefaultIdleConnTimeout, tr.IdleConnTimeout)
	}

	// 1. 代理 302 跳转外网域名成功且跨源自动剥离 Cookie / Authorization
	req, _ := http.NewRequest(http.MethodGet, "http://github.example.test/dl", nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("Cookie", "sid=secret")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("代理 302 跳转应成功，实际=%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "OK-TARBALL" {
		t.Fatalf("响应内容不符: %q", string(body))
	}
	if sawAuthOnTarget.Load() {
		t.Fatal("跨源重定向必须自动剥离 Authorization 与 Cookie")
	}

	// 2. 代理 302 跳转 IMDS 仍严格拦截
	if r, err := cli.Get("http://github.example.test/evil-meta"); err == nil {
		r.Body.Close()
		t.Fatal("重定向至 IMDS 必须被拦截")
	} else if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("期望 ErrSSRFBlocked，实际=%v", err)
	}
}

func TestNewTransport_LoopbackProxyAllowedWhileDirectLoopbackBlocked(t *testing.T) {
	// 直连模式不允许访问本地回环（即使没有代理）
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("LOCAL-SECRET"))
	}))
	defer srv.Close()

	directCli, directTr := NewHTTPClient(
		3*time.Second,
		TransportOptions{Proxy: ResolveProxy("", false)},
		RedirectOptions{},
	)
	defer directTr.CloseIdleConnections()

	if r, err := directCli.Get(srv.URL); err == nil {
		r.Body.Close()
		t.Fatal("直连模式下请求回环地址必须被拦截")
	} else if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("期望 ErrSSRFBlocked，实际=%v", err)
	}

	// 确认代理 URL 解析后，代理自身位于 127.0.0.1 会被 AllowedProxyAddrs 放行拨号
	pu, _ := url.Parse(srv.URL)
	res := ResolveProxy(srv.URL, false)
	if _, ok := res.AllowedProxyAddrs[CanonicalProxyAddr(pu)]; !ok {
		t.Fatalf("回环代理自身地址必须进入 AllowedProxyAddrs: %v", res.AllowedProxyAddrs)
	}
}

func TestRuntimeNoProxyMergesEnvAndDynamicResolver(t *testing.T) {
	t.Setenv("NO_PROXY", "env-direct.example")
	SetRuntimeNoProxyResolver(func(context.Context) string {
		return "ui-direct.example, env-direct.example, 192.168.0.0/16"
	})
	t.Cleanup(func() { SetRuntimeNoProxyResolver(nil) })

	merged := RuntimeNoProxy(context.Background())
	if merged != "env-direct.example,ui-direct.example,192.168.0.0/16" {
		t.Fatalf("NO_PROXY 合并去重结果异常: %q", merged)
	}

	res := ResolveProxyContext(context.Background(), "http://127.0.0.1:7890", false)
	if res.Err != nil || res.ProxyFunc == nil {
		t.Fatalf("期望显式代理正常解析，err=%v", res.Err)
	}
	bypassReq, _ := http.NewRequest(http.MethodGet, "http://ui-direct.example/api", nil)
	if pu, err := res.ProxyFunc(bypassReq); err != nil || pu != nil {
		t.Fatalf("命中运行期 NO_PROXY 的域名应跳过代理，实际 pu=%v err=%v", pu, err)
	}
	proxyReq, _ := http.NewRequest(http.MethodGet, "https://github.com/", nil)
	if pu, err := res.ProxyFunc(proxyReq); err != nil || pu == nil || pu.String() != "http://127.0.0.1:7890" {
		t.Fatalf("未命中 NO_PROXY 的外网域名应走显式代理，实际 pu=%v err=%v", pu, err)
	}
}

func startMockDNSResolver(t *testing.T, handler func(name string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP)) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock dns udp failed: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, rerr := pc.ReadFrom(buf)
			if rerr != nil {
				return
			}
			var req dnsmessage.Message
			if err := req.Unpack(buf[:n]); err != nil || len(req.Questions) == 0 {
				continue
			}
			q := req.Questions[0]
			host := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
			rcode, ips := handler(host, q.Type)
			resp := dnsmessage.Message{
				Header: dnsmessage.Header{
					ID:                 req.ID,
					Response:           true,
					RecursionDesired:   req.RecursionDesired,
					RecursionAvailable: true,
					RCode:              rcode,
				},
				Questions: req.Questions,
			}
			for _, ip := range ips {
				if q.Type == dnsmessage.TypeA {
					if v4 := ip.To4(); v4 != nil {
						var body [4]byte
						copy(body[:], v4)
						resp.Answers = append(resp.Answers, dnsmessage.Resource{
							Header: dnsmessage.ResourceHeader{
								Name:  q.Name,
								Type:  dnsmessage.TypeA,
								Class: dnsmessage.ClassINET,
								TTL:   1,
							},
							Body: &dnsmessage.AResource{A: body},
						})
					}
				} else if q.Type == dnsmessage.TypeAAAA && ip.To4() == nil {
					if v6 := ip.To16(); v6 != nil {
						var body [16]byte
						copy(body[:], v6)
						resp.Answers = append(resp.Answers, dnsmessage.Resource{
							Header: dnsmessage.ResourceHeader{
								Name:  q.Name,
								Type:  dnsmessage.TypeAAAA,
								Class: dnsmessage.ClassINET,
								TTL:   1,
							},
							Body: &dnsmessage.AAAAResource{AAAA: body},
						})
					}
				}
			}
			if raw, perr := resp.Pack(); perr == nil {
				_, _ = pc.WriteTo(raw, addr)
			}
		}
	}()

	dnsAddr := pc.LocalAddr().String()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "udp", dnsAddr)
		},
	}
}

func TestIssue649_DNSFailureDistinctFromSSRFPolicy(t *testing.T) {
	ctx := context.Background()

	var rebindCalls atomic.Int32
	var dialFailCalls atomic.Int32
	resolver := startMockDNSResolver(t, func(name string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP) {
		switch name {
		case "missing.example.invalid":
			return dnsmessage.RCodeNameError, nil
		case "nodata.example.invalid":
			return dnsmessage.RCodeSuccess, nil
		case "public.example.invalid":
			return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
		case "rebind.example.invalid":
			// 仅对 A 查询计数，防止并发 A/AAAA 查询引起状态抖动
			if qtype != dnsmessage.TypeA {
				return dnsmessage.RCodeSuccess, nil
			}
			if rebindCalls.Add(1) == 1 {
				return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
			}
			return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("127.0.0.1")}
		case "dial-nxdomain.example.invalid":
			if qtype != dnsmessage.TypeA {
				return dnsmessage.RCodeSuccess, nil
			}
			if dialFailCalls.Add(1) == 1 {
				return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
			}
			return dnsmessage.RCodeNameError, nil
		default:
			return dnsmessage.RCodeNameError, nil
		}
	})

	timeoutResolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return nil, context.DeadlineExceeded
		},
	}

	// 1. 预检 DNS 失败（NXDOMAIN / NODATA / 解析超时）必须命中 ErrDNSLookupFailed 且不得命中 ErrSSRFBlocked
	for _, tc := range []struct {
		name     string
		rawURL   string
		resolver *net.Resolver
	}{
		{"nxdomain", "https://missing.example.invalid/hook", resolver},
		{"nodata", "https://nodata.example.invalid/hook", resolver},
		{"timeout", "https://timeout.example.invalid/hook", timeoutResolver},
	} {
		err := ValidateURL(ctx, tc.rawURL, URLCheckOptions{Resolver: tc.resolver})
		if err == nil {
			t.Fatalf("%s: 期望返回 DNS 错误，实际 nil", tc.name)
		}
		if !errors.Is(err, ErrDNSLookupFailed) {
			t.Fatalf("%s: 期望命中 ErrDNSLookupFailed，实际=%v", tc.name, err)
		}
		if errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("%s: DNS 失败绝不应命中 ErrSSRFBlocked，实际=%v", tc.name, err)
		}
	}

	// 2. 真正的 SSRF 与策略违规必须统一命中 ErrSSRFBlocked 且不命中 ErrDNSLookupFailed
	for _, bad := range []string{
		"",
		"://bad-url",
		"file:///etc/passwd",
		"ftp://example.com/a",
		"http:///no-host",
		"http://203.0.113.10:0/",
		"http://203.0.113.10:99999/",
		"http://127.0.0.1/admin",
		"http://10.0.0.1/internal",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost/secret",
	} {
		err := ValidateURL(ctx, bad, URLCheckOptions{Resolver: resolver})
		if err == nil || !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("策略违规 URL %q 必须命中 ErrSSRFBlocked，实际=%v", bad, err)
		}
		if errors.Is(err, ErrDNSLookupFailed) {
			t.Fatalf("策略违规 URL %q 不应命中 ErrDNSLookupFailed，实际=%v", bad, err)
		}
	}

	// 3. DialContext 二次解析命中回环 IP（DNS Rebinding）-> ErrSSRFBlocked
	if err := ValidateURL(ctx, "https://rebind.example.invalid/hook", URLCheckOptions{Resolver: resolver}); err != nil {
		t.Fatalf("rebind 首检应放行公网 IP，实际=%v", err)
	}
	trRebind := NewTransport(TransportOptions{Resolver: resolver})
	defer trRebind.CloseIdleConnections()
	if _, err := trRebind.DialContext(ctx, "tcp", "rebind.example.invalid:443"); err == nil || !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("DialContext 二次解析命中 127.0.0.1 必须命中 ErrSSRFBlocked，实际=%v", err)
	}

	// 4. DialContext 二次解析遇 DNS NXDOMAIN -> ErrDNSLookupFailed 且非 ErrSSRFBlocked
	if err := ValidateURL(ctx, "https://dial-nxdomain.example.invalid/hook", URLCheckOptions{Resolver: resolver}); err != nil {
		t.Fatalf("dial-nxdomain 首检应放行公网 IP，实际=%v", err)
	}
	trFail := NewTransport(TransportOptions{Resolver: resolver})
	defer trFail.CloseIdleConnections()
	if _, err := trFail.DialContext(ctx, "tcp", "dial-nxdomain.example.invalid:443"); err == nil {
		t.Fatal("DialContext 二次解析遇 NXDOMAIN 必须报错")
	} else if !errors.Is(err, ErrDNSLookupFailed) || errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("DialContext 二次解析遇 NXDOMAIN 应命中 ErrDNSLookupFailed 而非 ErrSSRFBlocked，实际=%v", err)
	}

	// 5. MakeCheckRedirect：重定向目标 DNS 失败 -> ErrDNSLookupFailed；重定向到内网 -> ErrSSRFBlocked
	directTr := NewTransport(TransportOptions{Resolver: resolver})
	defer directTr.CloseIdleConnections()
	checkRedir := MakeCheckRedirect(directTr, RedirectOptions{Resolver: resolver})

	origReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://public.example.invalid/start", nil)
	dnsFailRedirReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://missing.example.invalid/next", nil)
	if err := checkRedir(dnsFailRedirReq, []*http.Request{origReq}); err == nil {
		t.Fatal("重定向目标 DNS 失败必须返回错误")
	} else if !errors.Is(err, ErrDNSLookupFailed) || errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("重定向目标 DNS 失败应命中 ErrDNSLookupFailed 而非 ErrSSRFBlocked，实际=%v", err)
	}

	ssrfRedirReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/internal", nil)
	if err := checkRedir(ssrfRedirReq, []*http.Request{origReq}); err == nil || !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("重定向目标命中内网 IP 必须命中 ErrSSRFBlocked，实际=%v", err)
	}
}
