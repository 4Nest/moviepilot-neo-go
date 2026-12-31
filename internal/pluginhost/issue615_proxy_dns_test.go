package pluginhost

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestIssue615_ValidateExternalFetchURLOptsDeferDNS(t *testing.T) {
	ctx := context.Background()

	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("forced dns failure for issue615")
		},
	}
	t.Cleanup(func() { net.DefaultResolver = old })

	unresolvable := "https://issue615-bridge-proxy-dns.example/path"

	if err := validateExternalFetchURL(ctx, unresolvable); err == nil {
		t.Fatal("默认校验应对本地 DNS 失败的域名返回错误")
	}

	if err := validateExternalFetchURLOpts(ctx, unresolvable, true); err != nil {
		t.Fatalf("UseProxy 场景应跳过本地 DNS，实际=%v", err)
	}

	if err := validateExternalFetchURLOpts(ctx, "https://127.0.0.1/x", true); err == nil {
		t.Fatal("UseProxy 仍须拦截字面回环 IP")
	} else if !strings.Contains(err.Error(), "SSRF") && !strings.Contains(err.Error(), "受限") && !strings.Contains(err.Error(), "禁止") {
		t.Fatalf("回环拦截文案异常: %v", err)
	}
}

func TestIssue615_ValidateExternalFetchURLOptsPortPolicy(t *testing.T) {
	ctx := context.Background()
	for _, allowed := range []string{"http://1.1.1.1/", "https://1.1.1.1:443/", "http://1.1.1.1:80/"} {
		if err := validateExternalFetchURLOpts(ctx, allowed, true); err != nil {
			t.Fatalf("代理路径应放行 %q，实际=%v", allowed, err)
		}
	}
	for _, blocked := range []string{"http://1.1.1.1:8080/", "https://1.1.1.1:8443/", "http://example.com:9000/"} {
		if err := validateExternalFetchURLOpts(ctx, blocked, true); err == nil {
			t.Fatalf("代理路径应拦截非标端口 %q", blocked)
		} else if !strings.Contains(err.Error(), "端口") {
			t.Fatalf("非标端口 %q 错误文案异常: %v", blocked, err)
		}
	}
}
