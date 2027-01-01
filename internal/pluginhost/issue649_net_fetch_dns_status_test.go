package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/netguard"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func startMockPluginHostDNS(t *testing.T, handler func(name string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP)) *net.Resolver {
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

func setupIssue649NetFetchBridge(t *testing.T, gw NetFetchGateway) (http.Handler, *pluginsdk.HostClient) {
	t.Helper()
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		NetFetch: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	registerBridgeTestPlugin(mgr, "Issue649Plug", "tok-issue-649",
		[]string{pluginsdk.PermNetFetch},
		[]string{pluginsdk.PermNetFetch},
	)

	handler := mgr.buildHostBridgeHandler()
	sockDir, err := os.MkdirTemp("", "mp649-*")
	if err != nil {
		t.Fatalf("mkdirtemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix failed: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	return handler, pluginsdk.NewHostClient(sockPath, "tok-issue-649")
}

func postIssue649NetFetch(handler http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/host/v1/net/fetch", strings.NewReader(body))
	req.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue-649")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestIssue649_NetFetchDNSFailureReturns502NotPolicy403(t *testing.T) {
	mockResolver := startMockPluginHostDNS(t, func(name string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP) {
		switch name {
		case "missing.example.invalid":
			return dnsmessage.RCodeNameError, nil
		case "nodata.example.invalid":
			return dnsmessage.RCodeSuccess, nil
		case "public.example.invalid":
			return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
		default:
			return dnsmessage.RCodeNameError, nil
		}
	})

	oldResolver := net.DefaultResolver
	net.DefaultResolver = mockResolver
	t.Cleanup(func() { net.DefaultResolver = oldResolver })

	var gwCalled atomic.Int32
	gw := &stubNetFetchErrGateway{
		fn: func(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			gwCalled.Add(1)
			return &pluginsdk.NetFetchResponse{StatusCode: http.StatusOK, Body: "ok"}, nil
		},
	}
	handler, cli := setupIssue649NetFetchBridge(t, gw)
	ctx := context.Background()

	// 1. 预解析 DNS 失败（NXDOMAIN 与 NODATA）-> HTTP 502，不写 X-MP-Host-Reject-Reason: policy
	for _, tc := range []struct {
		name string
		url  string
	}{
		{"nxdomain", "https://missing.example.invalid/webhook"},
		{"nodata", "https://nodata.example.invalid/webhook"},
	} {
		t.Run("preflight_"+tc.name, func(t *testing.T) {
			gwCalled.Store(0)
			rec := postIssue649NetFetch(handler, fmt.Sprintf(`{"method":"POST","url":%q}`, tc.url))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("%s 期望 HTTP 502，实际=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if gotReason := rec.Header().Get(pluginsdk.HeaderHostRejectReason); gotReason != "" {
				t.Fatalf("%s 不得写入 %s 头，实际=%q", tc.name, pluginsdk.HeaderHostRejectReason, gotReason)
			}
			if gwCalled.Load() != 0 {
				t.Fatalf("%s 预检 DNS 失败后不应再调用底层网关", tc.name)
			}
			var apiResp pluginsdk.APIResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil {
				t.Fatalf("解析错误响应失败: %v", err)
			}
			if apiResp.Success || !strings.Contains(apiResp.Message, "解析外网目标域名失败") {
				t.Fatalf("期望可读的 DNS 失败信息，实际=%+v", apiResp)
			}

			// SDK 端不得误判为 ErrPolicyBlocked 或 ErrForbidden
			_, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{Method: http.MethodPost, URL: tc.url})
			if err == nil {
				t.Fatal("期望返回错误")
			}
			if errors.Is(err, pluginsdk.ErrPolicyBlocked) || errors.Is(err, pluginsdk.ErrForbidden) {
				t.Fatalf("%s DNS 失败绝不能映射为 ErrPolicyBlocked/ErrForbidden，实际=%v", tc.name, err)
			}
			if !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
				t.Fatalf("%s 期望 IsHostStatus(502)=true，实际=%v", tc.name, err)
			}
		})
	}

	// 2. 预解析 DNS 超时 -> HTTP 502，无 policy 头
	t.Run("preflight_timeout", func(t *testing.T) {
		net.DefaultResolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return nil, context.DeadlineExceeded
			},
		}
		defer func() { net.DefaultResolver = mockResolver }()

		rec := postIssue649NetFetch(handler, `{"method":"POST","url":"https://timeout.example.invalid/webhook"}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("DNS 超时期望 HTTP 502，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		if gotReason := rec.Header().Get(pluginsdk.HeaderHostRejectReason); gotReason != "" {
			t.Fatalf("DNS 超时不得写入 policy 头，实际=%q", gotReason)
		}
	})

	// 3. 重定向目标 DNS 失败（真实 CheckRedirect 经由 netguard.NewHTTPClient）-> HTTP 502，无 policy 头
	t.Run("redirect_target_dns_failure", func(t *testing.T) {
		gw.fn = func(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			cliSafe, trSafe := netguard.NewHTTPClient(
				5*time.Second,
				netguard.TransportOptions{Resolver: mockResolver},
				netguard.RedirectOptions{EnforceStandardProxyPorts: true, Resolver: mockResolver},
			)
			defer trSafe.CloseIdleConnections()

			origReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
			nextReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://missing.example.invalid/target", nil)
			if err := cliSafe.CheckRedirect(nextReq, []*http.Request{origReq}); err != nil {
				return nil, &url.Error{Op: "Get", URL: nextReq.URL.String(), Err: err}
			}
			return &pluginsdk.NetFetchResponse{StatusCode: http.StatusOK}, nil
		}

		rec := postIssue649NetFetch(handler, `{"method":"GET","url":"https://public.example.invalid/redirect"}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("重定向目标 DNS 失败期望 HTTP 502，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		if gotReason := rec.Header().Get(pluginsdk.HeaderHostRejectReason); gotReason != "" {
			t.Fatalf("重定向目标 DNS 失败不得写入 policy 头，实际=%q", gotReason)
		}
	})

	// 4. 传输层普通错误文案含“禁止” -> HTTP 502，绝不因宽泛子串匹配误判 403 policy
	t.Run("transport_error_containing_forbidden_word_returns_502", func(t *testing.T) {
		gw.fn = func(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			return nil, errors.New("dial tcp 203.0.113.10:443: 上游网络策略禁止该时段连接")
		}

		rec := postIssue649NetFetch(handler, `{"method":"POST","url":"https://public.example.invalid/hook"}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("含“禁止”字样的普通传输层错误应返回 HTTP 502，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		if gotReason := rec.Header().Get(pluginsdk.HeaderHostRejectReason); gotReason != "" {
			t.Fatalf("普通传输层错误不得写入 policy 头，实际=%q", gotReason)
		}
		_, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{Method: http.MethodPost, URL: "https://public.example.invalid/hook"})
		if errors.Is(err, pluginsdk.ErrPolicyBlocked) || errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("普通传输层错误不应映射为 ErrPolicyBlocked/ErrForbidden，实际=%v", err)
		}
		if !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("期望 IsHostStatus(502)=true，实际=%v", err)
		}
	})
}

func TestIssue649_NetFetchDialContextDNSFailureVsRebindingSSRF(t *testing.T) {
	var rebindCount atomic.Int32
	var dialNXCount atomic.Int32
	mockResolver := startMockPluginHostDNS(t, func(name string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP) {
		switch name {
		case "rebind.example.invalid":
			if qtype != dnsmessage.TypeA {
				return dnsmessage.RCodeSuccess, nil
			}
			// 第 1 次预检返回公网 IP，第 2 次 DialContext 拨号解析变更为 127.0.0.1（DNS Rebinding）
			if rebindCount.Add(1) == 1 {
				return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
			}
			return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("127.0.0.1")}
		case "dial-nxdomain.example.invalid":
			if qtype != dnsmessage.TypeA {
				return dnsmessage.RCodeSuccess, nil
			}
			// 第 1 次预检返回公网 IP，第 2 次 DialContext 拨号解析偶发 NXDOMAIN
			if dialNXCount.Add(1) == 1 {
				return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
			}
			return dnsmessage.RCodeNameError, nil
		default:
			return dnsmessage.RCodeNameError, nil
		}
	})

	oldResolver := net.DefaultResolver
	net.DefaultResolver = mockResolver
	t.Cleanup(func() { net.DefaultResolver = oldResolver })

	gw := &stubNetFetchErrGateway{
		fn: func(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			cliSafe, trSafe := netguard.NewHTTPClient(
				5*time.Second,
				netguard.TransportOptions{Resolver: mockResolver},
				netguard.RedirectOptions{EnforceStandardProxyPorts: true, Resolver: mockResolver},
			)
			defer trSafe.CloseIdleConnections()

			hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
			if err != nil {
				return nil, err
			}
			resp, err := cliSafe.Do(hreq)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			return &pluginsdk.NetFetchResponse{StatusCode: resp.StatusCode}, nil
		},
	}
	handler, _ := setupIssue649NetFetchBridge(t, gw)

	// 1. DialContext 二次解析命中 127.0.0.1 -> 严格 403 + X-MP-Host-Reject-Reason: policy
	recRebind := postIssue649NetFetch(handler, `{"method":"GET","url":"https://rebind.example.invalid/hook"}`)
	if recRebind.Code != http.StatusForbidden {
		t.Fatalf("DialContext DNS Rebinding 命中回环 IP 必须返回 HTTP 403，实际=%d body=%s", recRebind.Code, recRebind.Body.String())
	}
	if got := recRebind.Header().Get(pluginsdk.HeaderHostRejectReason); got != pluginsdk.HostRejectReasonPolicy {
		t.Fatalf("DialContext DNS Rebinding 必须写 %s=%q，实际=%q", pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonPolicy, got)
	}

	// 2. DialContext 二次解析遇 NXDOMAIN -> HTTP 502，无 policy 头
	recDialNX := postIssue649NetFetch(handler, `{"method":"GET","url":"https://dial-nxdomain.example.invalid/hook"}`)
	if recDialNX.Code != http.StatusBadGateway {
		t.Fatalf("DialContext 二次解析遇 NXDOMAIN 必须返回 HTTP 502，实际=%d body=%s", recDialNX.Code, recDialNX.Body.String())
	}
	if got := recDialNX.Header().Get(pluginsdk.HeaderHostRejectReason); got != "" {
		t.Fatalf("DialContext 二次解析遇 NXDOMAIN 不得写 policy 头，实际=%q", got)
	}
}

func TestIssue649_NetFetchRealSSRFPolicyStillReturns403Policy(t *testing.T) {
	mockResolver := startMockPluginHostDNS(t, func(name string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP) {
		switch name {
		case "public.example.invalid":
			return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("203.0.113.10")}
		case "private-dns.example.invalid":
			return dnsmessage.RCodeSuccess, []net.IP{net.ParseIP("10.0.0.8")}
		default:
			return dnsmessage.RCodeNameError, nil
		}
	})

	oldResolver := net.DefaultResolver
	net.DefaultResolver = mockResolver
	t.Cleanup(func() { net.DefaultResolver = oldResolver })

	gw := &stubNetFetchErrGateway{
		fn: func(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
			// 模拟重定向跳向内网 IP 时 CheckRedirect 返回的 SSRF 错误
			cliSafe, trSafe := netguard.NewHTTPClient(
				5*time.Second,
				netguard.TransportOptions{Resolver: mockResolver},
				netguard.RedirectOptions{EnforceStandardProxyPorts: true, Resolver: mockResolver},
			)
			defer trSafe.CloseIdleConnections()

			origReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
			evilReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
			if err := cliSafe.CheckRedirect(evilReq, []*http.Request{origReq}); err != nil {
				return nil, &url.Error{Op: "Get", URL: evilReq.URL.String(), Err: err}
			}
			return &pluginsdk.NetFetchResponse{StatusCode: http.StatusOK}, nil
		},
	}
	handler, cli := setupIssue649NetFetchBridge(t, gw)
	ctx := context.Background()

	cases := []struct {
		name     string
		url      string
		useProxy bool
	}{
		{"loopback_ipv4", "http://127.0.0.1/admin", false},
		{"loopback_ipv6", "http://[::1]/admin", false},
		{"private_ipv4", "http://10.0.0.1/internal", false},
		{"link_local_imds", "http://169.254.169.254/latest/meta-data/", false},
		{"localhost_domain", "http://localhost:8080/hook", false},
		{"dns_resolves_to_private_ip", "https://private-dns.example.invalid/hook", false},
		{"illegal_scheme_file", "file:///etc/passwd", false},
		{"illegal_scheme_ftp", "ftp://example.com/a", false},
		{"empty_url", "", false},
		{"empty_host", "http:///missing-host", false},
		{"illegal_port_zero", "http://203.0.113.10:0/hook", false},
		{"illegal_port_overflow", "http://203.0.113.10:99999/hook", false},
		{"proxy_non_standard_port", "https://example.com:8443/hook", true},
		{"redirect_to_imds", "https://public.example.invalid/redirect-evil", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"method":"GET","url":%q,"use_proxy":%v}`, tc.url, tc.useProxy)
			rec := postIssue649NetFetch(handler, payload)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s 期望 HTTP 403，实际=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get(pluginsdk.HeaderHostRejectReason); got != pluginsdk.HostRejectReasonPolicy {
				t.Fatalf("%s 期望 %s=%q，实际=%q", tc.name, pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonPolicy, got)
			}

			_, err := cli.NetFetch(ctx, pluginsdk.NetFetchRequest{
				Method:   http.MethodGet,
				URL:      tc.url,
				UseProxy: tc.useProxy,
			})
			if !errors.Is(err, pluginsdk.ErrPolicyBlocked) || !errors.Is(err, pluginsdk.ErrForbidden) {
				t.Fatalf("%s SDK 端期望同时命中 ErrPolicyBlocked 与 ErrForbidden，实际=%v", tc.name, err)
			}
		})
	}
}

func TestIssue649_IsSameSiteOrSSRFErrorUsesSentinelOnly(t *testing.T) {
	base, _ := url.Parse("https://site.example.invalid/api/v1")
	crossHost, _ := url.Parse("https://other.example.invalid/api/v1")
	downgrade, _ := url.Parse("http://site.example.invalid/api/v1")
	badPath, _ := url.Parse("https://site.example.invalid/api/v1/../secret")

	// 所有结构化策略哨兵错误必须被准确识别
	policyErrs := []error{
		fmt.Errorf("%w: 回环地址", errExternalFetchPolicy),
		validateSameSiteTarget(base, crossHost),
		validateSameSiteTarget(base, downgrade),
		rejectSuspiciousAPIPath("/api/v1/..%2fsecret", badPath),
		validateAPIPathPrefix("/api/v1", &url.URL{Scheme: "https", Host: "site.example.invalid", Path: "/other"}),
		buildTorrentRedirectChecker(torrentFetchAuthConfig{originURL: base})(
			&http.Request{URL: downgrade},
			[]*http.Request{{URL: base}},
		),
	}
	for i, err := range policyErrs {
		if err == nil || !isSameSiteOrSSRFError(err) {
			t.Fatalf("策略错误 #%d 必须被 isSameSiteOrSSRFError 识别，实际 err=%v", i, err)
		}
	}

	// 普通文案（即便含“禁止”“SSRF”“同域校验拦截”字样）及 DNS 错误均不得被误判
	nonPolicyErrs := []error{
		nil,
		fmt.Errorf("%w: missing.example.invalid", errExternalFetchDNS),
		errors.New("dial tcp: 上游防火墙禁止访问"),
		errors.New("upstream message mentions SSRF or 同域校验拦截"),
		errors.New("context deadline exceeded"),
	}
	for i, err := range nonPolicyErrs {
		if isSameSiteOrSSRFError(err) {
			t.Fatalf("非策略错误 #%d 不得被 isSameSiteOrSSRFError 误判，实际 err=%v", i, err)
		}
	}
}
