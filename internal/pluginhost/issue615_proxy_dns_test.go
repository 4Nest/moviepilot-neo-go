package pluginhost

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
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

func TestProxyRedirectDefersLocalDNS_AllowsGitHubReleaseAssetsAndBlocksLiteralSSRF(t *testing.T) {
	// 强制本地 DNS 解析失败，模拟容器本地 DNS 污染/返回 ::1/无外网 DNS 但走显式代理的真实环境
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("forced local dns failure")
		},
	}
	t.Cleanup(func() { net.DefaultResolver = old })

	// 本地模拟 HTTP 代理：处理 GitHub -> release-assets 302 跳转以及恶意跳转到 ::1 / 127.0.0.1 / 非标端口
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "github.example.test" && strings.Contains(r.URL.Path, "/download/ok"):
			w.Header().Set("Location", "http://release-assets.githubusercontent.com/github-production-release-asset/SeedCleaner.tar.gz")
			w.WriteHeader(http.StatusFound)
		case r.Host == "release-assets.githubusercontent.com":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("PLUGIN-ARCHIVE-BYTES"))
		case r.Host == "github.example.test" && strings.Contains(r.URL.Path, "/download/evil-loopback"):
			w.Header().Set("Location", "http://[::1]/secret")
			w.WriteHeader(http.StatusFound)
		case r.Host == "github.example.test" && strings.Contains(r.URL.Path, "/download/evil-port"):
			w.Header().Set("Location", "http://release-assets.githubusercontent.com:8080/asset")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockProxy.Close()

	pu, err := url.Parse(mockProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]struct{}{
		strings.ToLower(canonicalHostProxyAddr(pu)): {},
	}
	cli, tr := newSSRFSafeHTTPClientWithProxy(5*time.Second, http.ProxyURL(pu), allowed)
	defer tr.CloseIdleConnections()

	// 1. 合法 302 重定向到 release-assets.githubusercontent.com：走代理时跳过本地 DNS，顺利下载
	resp, err := cli.Get("http://github.example.test/download/ok")
	if err != nil {
		t.Fatalf("代理模式下 302 重定向到外网域名不应被本地 DNS 误拦: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "PLUGIN-ARCHIVE-BYTES" {
		t.Fatalf("期望 200 PLUGIN-ARCHIVE-BYTES，实际 status=%d body=%q", resp.StatusCode, string(body))
	}

	// 2. 重定向到字面回环 IP [::1] 仍必须被 CheckRedirect 严密拦截
	if r, err := cli.Get("http://github.example.test/download/evil-loopback"); err == nil {
		r.Body.Close()
		t.Fatal("代理模式下重定向到 [::1] 必须被 SSRF 拦截")
	} else if !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("期望 SSRF 拦截错误，实际=%v", err)
	}

	// 3. 重定向到非 80/443 非标端口仍必须被拦截
	if r, err := cli.Get("http://github.example.test/download/evil-port"); err == nil {
		r.Body.Close()
		t.Fatal("代理模式下重定向到非标端口 8080 必须被拦截")
	} else if !strings.Contains(err.Error(), "端口") {
		t.Fatalf("期望端口策略拦截错误，实际=%v", err)
	}

	// 4. Manager.downloadArtifactToTemp 全链路经由 ProxyURLProvider 验证（入口预检 + 302 CheckRedirect 均跳过本地 DNS）
	mgr := &Manager{
		cfg: Config{
			CoreVersion: "test",
			ProxyURLProvider: func(context.Context) string {
				return mockProxy.URL
			},
		},
	}
	tmpPath, derr := mgr.downloadArtifactToTemp(context.Background(), "http://github.example.test/download/ok", "")
	if derr != nil {
		t.Fatalf("Manager.downloadArtifactToTemp 在配置 ProxyURLProvider 时应成功完成 302 下载: %v", derr)
	}
	defer os.Remove(tmpPath)
	saved, rerr := os.ReadFile(tmpPath)
	if rerr != nil || string(saved) != "PLUGIN-ARCHIVE-BYTES" {
		t.Fatalf("下载产物内容异常: err=%v got=%q", rerr, string(saved))
	}
}
