package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue532PublicRouteRateLimiterConcurrencyAndEviction(t *testing.T) {
	nowVal := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	limiter := newPublicRouteRateLimiter()
	limiter.cleanupInterval = 30 * time.Second
	limiter.idleTTL = 2 * time.Minute
	limiter.maxEntries = 16
	limiter.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowVal
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		nowVal = nowVal.Add(d)
		clockMu.Unlock()
	}

	// 1. 并发消费突发桶（burst=5, rpm=60）：20 协程并发请求，恰有 5 次放行、15 次限流且返回 RetryAfter >= 1
	var allowedCount atomic.Int32
	var deniedCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, retry := limiter.Allow("demo-webhook-plugin", "/webhook", "203.0.113.10", 60, 5)
			if ok {
				allowedCount.Add(1)
			} else {
				if retry < 1 {
					t.Errorf("限流时 RetryAfter 必须 >= 1，实际: %d", retry)
				}
				deniedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowedCount.Load() != 5 || deniedCount.Load() != 15 {
		t.Fatalf("期望 5 放行 / 15 限流，实际: %d / %d", allowedCount.Load(), deniedCount.Load())
	}

	// 2. 推进时间 2 秒后令牌恢复（60/min = 1/s），再次放行
	advance(2 * time.Second)
	if ok, _ := limiter.Allow("demo-webhook-plugin", "/webhook", "203.0.113.10", 60, 5); !ok {
		t.Fatal("推进时间后应恢复令牌放行")
	}

	// 3. 大量不同 IP 触发 maxEntries 硬上限驱逐，确保桶数量严格受控无内存泄漏
	for i := 0; i < 40; i++ {
		advance(time.Second)
		ip := "198.51.100." + string(rune('1'+(i%9))) + "-" + time.Duration(i).String()
		_, _ = limiter.Allow("demo-webhook-plugin", "/webhook", ip, 60, 2)
	}
	if cnt := limiter.BucketCount(); cnt > limiter.maxEntries {
		t.Fatalf("触发硬上限驱逐后桶数 %d 不应超过 maxEntries=%d", cnt, limiter.maxEntries)
	}

	// 4. 推进超过 idleTTL 后再访问单个键，所有过期桶应被清理只剩 1 个新桶
	advance(5 * time.Minute)
	_, _ = limiter.Allow("demo-webhook-plugin", "/webhook", "203.0.113.99", 60, 2)
	if cnt := limiter.BucketCount(); cnt != 1 {
		t.Fatalf("过期桶清理后应仅剩 1 个活跃桶，实际: %d", cnt)
	}
}

type mockPublicUpstreamResult struct {
	mu      sync.Mutex
	calls   int
	path    string
	query   string
	method  string
	headers http.Header
	body    string
}

func startMockPublicPluginUDS(t *testing.T, expectedToken string, handler func(w http.ResponseWriter, r *http.Request)) (string, *http.Transport, func()) {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "mp532-")
	if err != nil {
		t.Fatalf("创建测试 UDS 短目录失败: %v", err)
	}
	sockPath := filepath.Join(sockDir, "p.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		t.Fatalf("监听测试 UDS 失败: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(pluginsdk.HeaderMPPluginToken) != expectedToken || r.Header.Get(pluginsdk.HeaderPluginToken) != expectedToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			handler(w, r)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
		},
	}
	cleanup := func() {
		tr.CloseIdleConnections()
		_ = srv.Close()
		_ = ln.Close()
		_ = os.RemoveAll(sockDir)
	}
	return sockPath, tr, cleanup
}

type capturedHostLog struct {
	Scope   string         `json:"scope"`
	Level   string         `json:"level"`
	Message string         `json:"message"`
	Fields  map[string]any `json:"fields"`
}

type captureLogSink struct {
	mu   sync.Mutex
	logs []capturedHostLog
}

func (c *captureLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	c.mu.Lock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	c.logs = append(c.logs, capturedHostLog{Scope: scope, Level: level, Message: msg, Fields: cp})
	c.mu.Unlock()
}

func TestIssue532ManagerServePublicRouteGuardsHeadersAndLimits(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	logSink := &captureLogSink{}

	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		CoreVersion: "v1.0.16-test",
		Superuser:   "admin",
	}, Capabilities{
		LogSink: logSink,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	// 1. 校验 HostFeatures 与 /host/v1/capabilities 宣告 plugin.public_routes.v1 与 public_route_prefix
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeaturePublicRoutes) {
		t.Fatalf("HostFeatures() 必须包含 %q，实际: %v", pluginsdk.HostFeaturePublicRoutes, mgr.HostFeatures())
	}

	const pluginToken = "scoped-tok-issue532"
	captured := &mockPublicUpstreamResult{}
	_, tr, cleanupUDS := startMockPublicPluginUDS(t, pluginToken, func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		captured.mu.Lock()
		captured.calls++
		captured.path = r.URL.Path
		captured.query = r.URL.RawQuery
		captured.method = r.Method
		captured.headers = r.Header.Clone()
		captured.body = string(rawBody)
		captured.mu.Unlock()

		// 故意尝试设置危险响应头，验证宿主剥离 Set-Cookie 与内部令牌头
		w.Header().Set("Set-Cookie", "evil=1; Path=/")
		w.Header().Set(pluginsdk.HeaderPluginToken, "leak-attempt")
		w.Header().Set("Content-Type", "application/json")

		if r.Header.Get("X-Webhook-Token") != "valid-hook-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"success":false,"message":"invalid webhook token"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"accepted":true}`))
	})
	defer cleanupUDS()

	manifest := pluginsdk.Manifest{
		APIVersion:  1,
		Runtime:     pluginsdk.RuntimeBinary,
		ID:          "demo-webhook-plugin",
		Name:        "Demo Webhook Plugin",
		Version:     "1.0.0",
		Binary:      "bin/plugin",
		Permissions: []string{pluginsdk.PermPublicRoute},
		HTTPProxy: pluginsdk.HTTPProxySpec{
			Enabled: false, // 验证公开路由不要求开启受保护透明代理
			PublicRoutes: []pluginsdk.PublicRouteSpec{
				{
					Path:         "/webhook",
					Methods:      []string{http.MethodPost},
					MaxBodyBytes: 64,
					RateLimit: &pluginsdk.PublicRouteRateLimitSpec{
						RequestsPerMinute: 60,
						Burst:             3,
					},
					AllowedHeaders: []string{"X-Webhook-Token", "X-Signature"},
				},
			},
		},
	}
	manifest.Normalize()
	if err := manifest.Validate(); err != nil {
		t.Fatalf("测试清单校验失败: %v", err)
	}

	mp := &managedPlugin{
		manifest: manifest,
		state:    StateRunning,
		enabled:  true,
		runtime: &binaryRuntime{
			token:     pluginToken,
			transport: tr,
		},
	}
	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(manifest.ID)] = mp
	mgr.tokenIndex[pluginToken] = mp
	mgr.mu.Unlock()

	// 验证 /host/v1/capabilities 返回 public_route_prefix 与未授权状态
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, pluginToken)
	capRec := httptest.NewRecorder()
	mgr.buildHostBridgeHandler().ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("/host/v1/capabilities status=%d body=%s", capRec.Code, capRec.Body.String())
	}
	var caps pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("解码 capabilities 失败: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeaturePublicRoutes) {
		t.Fatalf("capabilities.features 缺少 %s", pluginsdk.HostFeaturePublicRoutes)
	}
	if caps.PublicRoutePrefix != pluginsdk.PublicRoutePathPrefix {
		t.Fatalf("capabilities.public_route_prefix=%q，期望 %q", caps.PublicRoutePrefix, pluginsdk.PublicRoutePathPrefix)
	}
	if caps.HasGrantedPermission(pluginsdk.PermPublicRoute) {
		t.Fatalf("未授权前不应包含 %s", pluginsdk.PermPublicRoute)
	}

	// 2. Fail-Closed：未获管理员授予 public:route 权限 -> 403
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook", strings.NewReader(`{"a":1}`))
	mgr.ServePublicRoute(rec, req, "demo-webhook-plugin", "webhook", "203.0.113.10", "trace-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("未授权 public:route 应返回 403，实际: %d", rec.Code)
	}

	// 3. 授予 public:route 权限后验证 /host/v1/capabilities 立即反映
	if _, err := mgr.UpdatePluginGrants(ctx, "demo-webhook-plugin", []string{pluginsdk.PermPublicRoute}, "admin"); err != nil {
		t.Fatalf("授予 public:route 失败: %v", err)
	}
	if !mgr.HasPublicRouteAccess("demo-webhook-plugin") {
		t.Fatal("授予后 HasPublicRouteAccess 应返回 true")
	}

	// 4. 插件禁用时 -> 403 Fail-Closed
	mp.mu.Lock()
	mp.enabled = false
	mp.mu.Unlock()
	recDisabled := httptest.NewRecorder()
	mgr.ServePublicRoute(recDisabled, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)), "demo-webhook-plugin", "webhook", "203.0.113.10", "trace-2")
	if recDisabled.Code != http.StatusForbidden {
		t.Fatalf("插件已禁用应返回 403，实际: %d", recDisabled.Code)
	}
	mp.mu.Lock()
	mp.enabled = true
	mp.mu.Unlock()

	// 5. 未声明路径 /other -> 404；路径越界 /webhook/sub -> 404；非法方法 GET -> 405
	recNotFound := httptest.NewRecorder()
	mgr.ServePublicRoute(recNotFound, httptest.NewRequest(http.MethodPost, "/x", nil), "demo-webhook-plugin", "other", "203.0.113.10", "trace-3")
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("未声明路径应返回 404，实际: %d", recNotFound.Code)
	}
	recSub := httptest.NewRecorder()
	mgr.ServePublicRoute(recSub, httptest.NewRequest(http.MethodPost, "/x", nil), "demo-webhook-plugin", "webhook/sub", "203.0.113.10", "trace-4")
	if recSub.Code != http.StatusNotFound {
		t.Fatalf("精确匹配不应放行子路径 /webhook/sub，期望 404，实际: %d", recSub.Code)
	}
	recMethod := httptest.NewRecorder()
	mgr.ServePublicRoute(recMethod, httptest.NewRequest(http.MethodGet, "/x", nil), "demo-webhook-plugin", "webhook", "203.0.113.10", "trace-5")
	if recMethod.Code != http.StatusMethodNotAllowed || recMethod.Header().Get("Allow") != "POST" {
		t.Fatalf("方法不匹配应返回 405 + Allow: POST，实际: %d Allow=%q", recMethod.Code, recMethod.Header().Get("Allow"))
	}

	// 6. 合法转发：验证自定义鉴权头与 query 透传、敏感头剥离、防伪造 X-MP-* 覆写、响应 Set-Cookie 剥离
	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-42&secret_q=do_not_log_query", strings.NewReader(`{"event":"test"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("X-Webhook-Token", "valid-hook-secret")
	reqOK.Header.Set("X-Signature", "sha256=demo")
	reqOK.Header.Set("X-Unlisted-Header", "must-drop")
	reqOK.Header.Set("Authorization", "Bearer leak-token")
	reqOK.Header.Set("Cookie", "mp_session=leak-cookie")
	reqOK.Header.Set("X-Api-Key", "leak-apikey")
	reqOK.Header.Set("X-Auth-User", "spoof-admin")
	reqOK.Header.Set("X-User-Role", "admin")
	reqOK.Header.Set("X-Plugin-Secret", "spoof")
	reqOK.Header.Set("X-MP-Client-IP", "1.2.3.4")
	reqOK.Header.Set("X-MP-Public-Route", "false")
	reqOK.Header.Set("X-MP-Actor", "admin")
	reqOK.Header.Set("X-MP-Role", "admin")
	reqOK.Header.Set("X-Forwarded-For", "9.9.9.9")

	mgr.ServePublicRoute(recOK, reqOK, "demo-webhook-plugin", "webhook", "203.0.113.10", "trace-ok")
	if recOK.Code != http.StatusOK {
		t.Fatalf("合法公开回调应返回 200，实际: %d body=%s", recOK.Code, recOK.Body.String())
	}
	if recOK.Header().Get("Set-Cookie") != "" {
		t.Fatalf("响应头 Set-Cookie 必须被剥离，实际: %q", recOK.Header().Get("Set-Cookie"))
	}
	if recOK.Header().Get(pluginsdk.HeaderPluginToken) != "" {
		t.Fatalf("响应头内部令牌必须被剥离")
	}
	if recOK.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("缺少 X-Content-Type-Options: nosniff")
	}

	captured.mu.Lock()
	h := captured.headers
	gotPath := captured.path
	gotQuery := captured.query
	gotBody := captured.body
	captured.mu.Unlock()

	if gotPath != "/_public/webhook" {
		t.Fatalf("UDS 目标路径应为 /_public/webhook，实际: %q", gotPath)
	}
	if gotQuery != "instance=inst-42&secret_q=do_not_log_query" {
		t.Fatalf("查询参数未完整透传: %q", gotQuery)
	}
	if gotBody != `{"event":"test"}` {
		t.Fatalf("请求体未透传: %q", gotBody)
	}
	if h.Get("X-Webhook-Token") != "valid-hook-secret" || h.Get("X-Signature") != "sha256=demo" {
		t.Fatalf("白名单自定义头未透传: token=%q sig=%q", h.Get("X-Webhook-Token"), h.Get("X-Signature"))
	}
	for _, stripped := range []string{
		"X-Unlisted-Header", "Authorization", "Cookie", "X-Api-Key",
		"X-Auth-User", "X-User-Role", "X-Plugin-Secret", "X-MP-Actor", "X-MP-Role", "X-Forwarded-For",
	} {
		if v := h.Get(stripped); v != "" {
			t.Fatalf("敏感/非白名单头 %s 必须剥离，实际收到: %q", stripped, v)
		}
	}
	if h.Get(pluginsdk.HeaderPublicRoute) != "true" ||
		h.Get(pluginsdk.HeaderClientIP) != "203.0.113.10" ||
		h.Get(pluginsdk.HeaderPluginID) != "demo-webhook-plugin" ||
		h.Get(pluginsdk.HeaderTraceID) != "trace-ok" {
		t.Fatalf("宿主强制覆盖的来源元信息头不符合预期: %+v", h)
	}

	// 7. 请求体超限（已知 Content-Length 与 chunked 流式均返回 413，且不得注入超长负载到 UDS）
	callsBefore413 := captured.calls
	bigPayload := bytes.Repeat([]byte("a"), 128)
	rec413CL := httptest.NewRecorder()
	req413CL := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(bigPayload))
	mgr.ServePublicRoute(rec413CL, req413CL, "demo-webhook-plugin", "webhook", "203.0.113.20", "trace-413-cl")
	if rec413CL.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超长 Content-Length 应返回 413，实际: %d", rec413CL.Code)
	}
	if captured.calls != callsBefore413 {
		t.Fatalf("Content-Length 预检超限时绝不应转发到 UDS")
	}

	rec413Chunked := httptest.NewRecorder()
	req413Chunked := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(bigPayload))
	req413Chunked.ContentLength = -1 // 模拟 chunked 传输编码
	mgr.ServePublicRoute(rec413Chunked, req413Chunked, "demo-webhook-plugin", "webhook", "203.0.113.21", "trace-413-chunked")
	if rec413Chunked.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked 超限应返回 413，实际: %d", rec413Chunked.Code)
	}

	// 8. 触发边缘限流（burst=3，同一 IP 203.0.113.10 已消费 1 次，再发 2 次后第 3 次应返回 429 + Retry-After）
	for i := 0; i < 2; i++ {
		recPass := httptest.NewRecorder()
		reqPass := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`))
		reqPass.Header.Set("X-Webhook-Token", "wrong-secret")
		mgr.ServePublicRoute(recPass, reqPass, "demo-webhook-plugin", "webhook", "203.0.113.10", "trace-rl-pass")
		if recPass.Code != http.StatusUnauthorized {
			t.Fatalf("验签失败应如实透传插件 401，实际: %d", recPass.Code)
		}
	}
	rec429 := httptest.NewRecorder()
	mgr.ServePublicRoute(rec429, httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`)), "demo-webhook-plugin", "webhook", "203.0.113.10", "trace-429")
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("超过 burst 应返回 429，实际: %d", rec429.Code)
	}
	if rec429.Header().Get("Retry-After") == "" {
		t.Fatal("429 响应必须附带 Retry-After 头")
	}

	// 9. 审计日志脱敏校验：绝不包含任何鉴权 Header 值、query 值或请求体敏感内容
	logSink.mu.Lock()
	rawLogs, _ := json.Marshal(logSink.logs)
	logSink.mu.Unlock()
	logStr := string(rawLogs)
	for _, secret := range []string{"valid-hook-secret", "do_not_log_query", "leak-token", "leak-cookie", "leak-apikey", "wrong-secret"} {
		if strings.Contains(logStr, secret) {
			t.Fatalf("审计日志泄露敏感信息 %q: %s", secret, logStr)
		}
	}
	if !strings.Contains(logStr, `"plugin_id":"demo-webhook-plugin"`) || !strings.Contains(logStr, `"route":"/webhook"`) {
		t.Fatalf("审计日志应包含 plugin_id 与 route 摘要: %s", logStr)
	}
}
