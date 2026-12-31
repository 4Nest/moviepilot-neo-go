package notify

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
)

// Issue #615: UseProxy=true 时本地 DNS 失败/污染不得否决代理请求。
func TestIssue615_ValidateExternalURLDeferDNS(t *testing.T) {
	ctx := context.Background()

	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("forced dns failure for issue615")
		},
	}
	t.Cleanup(func() { net.DefaultResolver = old })

	unresolvable := "https://issue615-proxy-dns-missing.example/api/auth/me"

	if err := ValidateExternalURL(ctx, unresolvable, false); err == nil {
		t.Fatal("直连校验应对本地 DNS 失败的域名返回错误")
	} else {
		t.Logf("直连校验失败（符合预期）: %v", err)
	}

	if err := ValidateExternalURLDeferDNS(ctx, unresolvable, false); err != nil {
		t.Fatalf("代理场景应跳过本地 DNS，未解析域名须放行，实际=%v", err)
	}

	for _, blocked := range []string{
		"https://127.0.0.1/secret",
		"http://10.0.0.8/admin",
		"https://localhost/x",
		"https://meta.local/y",
		"http://169.254.169.254/latest/meta-data/",
	} {
		if err := ValidateExternalURLDeferDNS(ctx, blocked, false); err == nil {
			t.Fatalf("代理场景仍须拦截字面受限目标 %q", blocked)
		} else if !errors.Is(err, ErrSSRFBlocked) && !strings.Contains(err.Error(), "SSRF") && !strings.Contains(err.Error(), "禁止") {
			t.Fatalf("受限目标 %q 错误类型不符合预期: %v", blocked, err)
		}
	}
}

func TestIssue615_ValidateExternalURLDeferDNSPortPolicy(t *testing.T) {
	ctx := context.Background()
	for _, allowed := range []string{
		"http://example.com/",
		"https://example.com/",
		"http://example.com:80/",
		"https://example.com:443/",
		"http://example.com:443/",
		"https://1.1.1.1/",
	} {
		if err := ValidateExternalURLDeferDNS(ctx, allowed, false); err != nil {
			// 域名可能因本地 DNS 不可用而失败；代理 defer 路径不应因端口被拒。
			if errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("代理路径应放行默认/80/443 端口 %q，实际=%v", allowed, err)
			}
		}
	}
	for _, blocked := range []string{
		"http://example.com:8080/",
		"https://example.com:8443/",
		"http://1.1.1.1:6379/",
		"http://[2606:4700:4700::1111]:8080/",
	} {
		if err := ValidateExternalURLDeferDNS(ctx, blocked, false); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("代理路径应拦截非标端口 %q，实际=%v", blocked, err)
		}
	}
	// 直连路径不受该端口策略影响（仍由本地 DNS+IP 校验决定）。
	if err := checkProxyDeferredPort(mustParseURL(t, "http://example.com:8080/")); err == nil {
		t.Fatal("checkProxyDeferredPort 应拒绝 8080")
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
