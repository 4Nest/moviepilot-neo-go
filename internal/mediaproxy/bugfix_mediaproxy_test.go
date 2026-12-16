package mediaproxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBug022_ValidateConfigAndAtomicHotReload(t *testing.T) {
	ctx := context.Background()

	// 1. 基础校验：拦截 Plex、非法监听地址、非 http/https 上游地址
	if err := ValidateConfig(Config{ServerType: "plex", ListenAddr: ":18091", UpstreamURL: "http://127.0.0.1:8096"}, true, false); err != ErrPlexProxyForbidden {
		t.Fatalf("Plex 应返回 ErrPlexProxyForbidden，实际: %v", err)
	}
	for _, badAddr := range []string{"not-an-addr", "127.0.0.1", "127.0.0.1:99999", "127.0.0.1:-1", "127.0.0.1:abc"} {
		if err := ValidateListenAddr(badAddr, true); err == nil {
			t.Fatalf("非法监听地址 %q 应被拒绝", badAddr)
		}
	}
	for _, badURL := range []string{"file:///etc/passwd", "ftp://127.0.0.1:21", "javascript:alert(1)", "http://", "not-a-url"} {
		if _, err := ValidateUpstreamURL(badURL); err == nil {
			t.Fatalf("非法上游地址 %q 应被拒绝", badURL)
		}
		if _, err := NewProxy(Config{ServerType: "emby", UpstreamURL: badURL}); err == nil {
			t.Fatalf("NewProxy 应拒绝非法上游地址 %q", badURL)
		}
	}

	// 2. 启动模拟上游 Emby 与 Neo-Warp Controller
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ServerName":"AtomicEmby"}`))
	}))
	defer upstream.Close()

	ctrl := NewController(ControllerDeps{SigningSecret: "unit-test-secret-01"})
	defer func() { _ = ctrl.Stop(ctx) }()

	if err := ctrl.Start(ctx, Config{
		ListenAddr:  "127.0.0.1:0",
		ServerType:  "emby",
		UpstreamURL: upstream.URL,
	}); err != nil {
		t.Fatalf("首次启动 Neo-Warp 失败: %v", err)
	}

	st1 := ctrl.Status()
	running1, _ := st1["running"].(bool)
	addr1, _ := st1["listen_addr"].(string)
	if !running1 || addr1 == "" {
		t.Fatalf("首次启动状态异常: %+v", st1)
	}

	assertAlive := func(addr string) {
		t.Helper()
		resp, err := http.Get("http://" + addr + "/System/Info/Public")
		if err != nil {
			t.Fatalf("请求反代 %s 失败: %v", addr, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "AtomicEmby") {
			t.Fatalf("反代响应异常: status=%d body=%s", resp.StatusCode, string(body))
		}
	}
	assertAlive(addr1)

	// 3. 提交非法 listen_addr / 非法 upstream_url：必须报错，且原监听实例 addr1 继续健康运行
	if err := ctrl.Start(ctx, Config{
		ListenAddr:  "not-an-addr",
		ServerType:  "emby",
		UpstreamURL: upstream.URL,
	}); err == nil {
		t.Fatal("非法 listen_addr 热重载应失败")
	}
	assertAlive(addr1)

	if err := ctrl.Start(ctx, Config{
		ListenAddr:  addr1,
		ServerType:  "emby",
		UpstreamURL: "file:///etc/passwd",
	}); err == nil {
		t.Fatal("file:// 上游热重载应失败")
	}
	assertAlive(addr1)

	// 4. bind-new-before-stop-old：占住一个外部冲突端口，热切换失败时绝不停止旧 listener
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()

	if err := ctrl.Start(ctx, Config{
		ListenAddr:  blocker.Addr().String(),
		ServerType:  "emby",
		UpstreamURL: upstream.URL,
	}); err == nil {
		t.Fatal("绑定已被占用端口应返回错误")
	}
	stAfterConflict := ctrl.Status()
	if run, _ := stAfterConflict["running"].(bool); !run || stAfterConflict["listen_addr"] != addr1 {
		t.Fatalf("端口冲突后旧实例状态不应丢失: %+v", stAfterConflict)
	}
	assertAlive(addr1)

	// 5. 切换到全新可用端口：新端口立即生效，旧端口平滑释放
	if err := ctrl.Start(ctx, Config{
		ListenAddr:  "127.0.0.1:0",
		ServerType:  "jellyfin",
		UpstreamURL: upstream.URL,
	}); err != nil {
		t.Fatalf("热切换新端口失败: %v", err)
	}
	addr2, _ := ctrl.Status()["listen_addr"].(string)
	if addr2 == "" || addr2 == addr1 {
		t.Fatalf("新监听端口异常: addr1=%s addr2=%s", addr1, addr2)
	}
	assertAlive(addr2)

	// 6. 同端口平滑热重载配置
	if err := ctrl.Start(ctx, Config{
		ListenAddr:        addr2,
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		BlockFFprobeOnHit: true,
	}); err != nil {
		t.Fatalf("同端口平滑热重载失败: %v", err)
	}
	assertAlive(addr2)
}

func TestBug047_048_ExternalPlayerXSSAndClientFilterFailClosed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><h1>Emby</h1></body></html>`))
	}))
	defer upstream.Close()

	// BUG-047: 恶意外部播放器 URL 被 NewProxy 与 ValidateConfig 双重拒绝
	if _, err := NewProxy(Config{
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		ExternalPlayerURL: `/static/x.js" onload="alert(1)`,
	}); err == nil {
		t.Fatal("BUG-047: 含双引号注入的 ExternalPlayerURL 应被拒绝")
	}

	// BUG-047: 合法带 & 查询参数的 HTTPS URL 必须经 HTML 属性转义为 &amp;
	p, err := NewProxy(Config{
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		ExternalPlayerURL: `https://cdn.example.com/player.js?a=1&b=2`,
	})
	if err != nil {
		t.Fatalf("合法 ExternalPlayerURL 不应失败: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/web/index.html", nil)
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `<script defer src="https://cdn.example.com/player.js?a=1&amp;b=2"></script>`) {
		t.Fatalf("BUG-047: script src 未正确 HTML 转义，实际: %s", rec.Body.String())
	}

	// BUG-048: 非法客户端过滤模式在构造与运行期均 fail-closed
	if _, err := NewProxy(Config{
		ServerType:       "emby",
		UpstreamURL:      upstream.URL,
		ClientFilterMode: ClientFilterMode("bogus"),
	}); err == nil {
		t.Fatal("BUG-048: 非法 client_filter_mode 应被 NewProxy 拒绝")
	}
	p.cfg.ClientFilterMode = ClientFilterMode("bogus")
	p.cfg.ClientFilterPatterns = []string{"AllowedOnly"}
	recBlocked := httptest.NewRecorder()
	reqBlocked := httptest.NewRequest(http.MethodGet, "/web/index.html", nil)
	reqBlocked.Header.Set("User-Agent", "Mozilla/5.0")
	p.ServeHTTP(recBlocked, reqBlocked)
	if recBlocked.Code != http.StatusForbidden {
		t.Fatalf("BUG-048: 未知 client_filter_mode 运行时必须 fail-closed 返回 403，实际 %d", recBlocked.Code)
	}
}
