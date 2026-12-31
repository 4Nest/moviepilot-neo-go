package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// Issue #615 维护者修订：代理远端解析路径仅放行默认端口或显式 80/443。
func TestIssue615_NetFetchProxyPortPolicy(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "via-proxy")
	}))
	defer proxySrv.Close()

	adapter := &pluginNetFetchAdapter{
		proxyURLProvider: func(context.Context) string { return proxySrv.URL },
	}

	for _, target := range []string{
		"http://example.com/default-http",
		"https://example.com/default-https",
		"http://example.com:80/explicit-80",
		"https://example.com:443/explicit-443",
		"http://1.1.1.1:80/literal-80",
	} {
		proxyHits.Store(0)
		resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{URL: target, UseProxy: true})
		if strings.HasPrefix(target, "https://") {
			// 测试代理不处理 CONNECT；只要不是端口/SSRF 策略拒绝，即说明校验已放行。
			if err != nil && (errors.Is(err, notify.ErrSSRFBlocked) || strings.Contains(err.Error(), "端口")) {
				t.Fatalf("代理路径应放行 %s，实际=%v", target, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("代理路径应放行 %s，实际=%v", target, err)
		}
		if resp.StatusCode != http.StatusOK || proxyHits.Load() != 1 {
			t.Fatalf("代理路径 %s 未按预期经代理返回: status=%d hits=%d", target, resp.StatusCode, proxyHits.Load())
		}
	}

	for _, target := range []string{
		"http://example.com:8080/admin",
		"https://example.com:8443/admin",
		"http://1.1.1.1:6379/",
		"http://example.com:22/",
	} {
		proxyHits.Store(0)
		_, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{URL: target, UseProxy: true})
		if !errors.Is(err, notify.ErrSSRFBlocked) {
			t.Fatalf("代理路径应拦截非标端口 %s，实际=%v", target, err)
		}
		if proxyHits.Load() != 0 {
			t.Fatalf("非标端口 %s 不应到达代理，hits=%d", target, proxyHits.Load())
		}
	}
}

func TestIssue615_NetFetchProxyRedirectHopPortPolicy(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if strings.Contains(r.RequestURI, "/to-nonstandard") {
			w.Header().Set("Location", "http://example.com:8080/admin")
			w.WriteHeader(http.StatusFound)
			return
		}
		if strings.Contains(r.RequestURI, "/to-443") {
			w.Header().Set("Location", "http://example.com:80/ok")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer proxySrv.Close()

	adapter := &pluginNetFetchAdapter{
		proxyURLProvider: func(context.Context) string { return proxySrv.URL },
	}

	proxyHits.Store(0)
	_, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{URL: "http://example.com/to-nonstandard", UseProxy: true})
	if !errors.Is(err, notify.ErrSSRFBlocked) {
		t.Fatalf("重定向到非标端口的下一跳应被拦截，实际=%v", err)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("应在第二跳发出前拦截，hits=%d", proxyHits.Load())
	}

	proxyHits.Store(0)
	resp, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{URL: "http://example.com/to-443", UseProxy: true})
	if err != nil {
		t.Fatalf("重定向到显式 80 端口应放行，实际=%v", err)
	}
	if resp.StatusCode != http.StatusOK || proxyHits.Load() != 2 {
		t.Fatalf("重定向到 80 端口未完成: status=%d hits=%d", resp.StatusCode, proxyHits.Load())
	}
}

func TestIssue615_NetFetchUseProxyWithoutProxyFallsBackToDirectChecks(t *testing.T) {
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("forced dns failure for issue615 fallback")
		},
	}
	t.Cleanup(func() { net.DefaultResolver = old })

	for name, provider := range map[string]func(context.Context) string{
		"nil provider": nil,
		"empty proxy":  func(context.Context) string { return "" },
		"blank proxy":  func(context.Context) string { return "   " },
	} {
		adapter := &pluginNetFetchAdapter{proxyURLProvider: provider}
		_, err := adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			URL:      "https://issue615-fallback.example/api",
			UseProxy: true,
		})
		if err == nil {
			t.Fatalf("%s: UseProxy=true 但未配置代理时应回退直连并因本地 DNS 失败被拒绝", name)
		}
		_, err = adapter.NetFetch(context.Background(), pluginsdk.NetFetchRequest{
			URL:      "http://127.0.0.1:8080/secret",
			UseProxy: true,
		})
		if !errors.Is(err, notify.ErrSSRFBlocked) {
			t.Fatalf("%s: 回退直连时仍须拦截回环地址，实际=%v", name, err)
		}
	}
}
