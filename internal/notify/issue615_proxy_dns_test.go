package notify

import (
	"context"
	"errors"
	"net"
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
