package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIssue532PublicRoutesManifestValidationAndDefaults(t *testing.T) {
	t.Run("valid manifest normalizes defaults and preserves custom values", func(t *testing.T) {
		raw := `
api_version: 1
runtime: binary
id: demo-webhook-plugin
name: Demo Webhook Plugin
version: 1.0.0
binary: bin/plugin
permissions:
  - public:route
http_proxy:
  public_routes:
    - path: /webhook
      allowed_headers:
        - x-webhook-token
        - X-Webhook-Token
        - X-Signature
    - path: /events/notify
      methods: [post, get, HEAD, POST]
      max_body_bytes: 131072
      rate_limit:
        requests_per_minute: 120
        burst: 20
`
		m, err := ParseManifest([]byte(raw))
		if err != nil {
			t.Fatalf("合法 public_routes 清单校验失败: %v", err)
		}
		if m.HTTPProxy.Enabled {
			t.Fatalf("未声明 http_proxy.enabled 时应保持 false，不强制开启受保护透明代理")
		}
		if len(m.HTTPProxy.PublicRoutes) != 2 {
			t.Fatalf("期望 2 条公开路由，实际: %d", len(m.HTTPProxy.PublicRoutes))
		}

		r0 := m.HTTPProxy.PublicRoutes[0]
		if r0.Path != "/webhook" {
			t.Fatalf("r0.Path=%q", r0.Path)
		}
		if len(r0.Methods) != 1 || r0.Methods[0] != http.MethodPost {
			t.Fatalf("默认 methods 应为 [POST]，实际: %v", r0.Methods)
		}
		if r0.MaxBodyBytes != DefaultPublicRouteMaxBodyBytes {
			t.Fatalf("默认 max_body_bytes 应为 %d，实际: %d", DefaultPublicRouteMaxBodyBytes, r0.MaxBodyBytes)
		}
		rpm, burst := r0.EffectiveRateLimit()
		if rpm != DefaultPublicRouteRatePerMinute || burst != DefaultPublicRouteRateBurst {
			t.Fatalf("默认 rate_limit 应为 (%d,%d)，实际: (%d,%d)", DefaultPublicRouteRatePerMinute, DefaultPublicRouteRateBurst, rpm, burst)
		}
		if len(r0.AllowedHeaders) != 2 || r0.AllowedHeaders[0] != "X-Webhook-Token" || r0.AllowedHeaders[1] != "X-Signature" {
			t.Fatalf("allowed_headers 应规范化并去重，实际: %v", r0.AllowedHeaders)
		}

		r1 := m.HTTPProxy.PublicRoutes[1]
		if len(r1.Methods) != 3 || !r1.AllowsMethod("POST") || !r1.AllowsMethod("GET") || !r1.AllowsMethod("HEAD") || r1.AllowsMethod("DELETE") {
			t.Fatalf("r1 methods 异常: %v", r1.Methods)
		}
		if r1.MaxBodyBytes != 131072 {
			t.Fatalf("r1.MaxBodyBytes=%d", r1.MaxBodyBytes)
		}
		if rpm1, burst1 := r1.EffectiveRateLimit(); rpm1 != 120 || burst1 != 20 {
			t.Fatalf("r1 rate_limit=(%d,%d)", rpm1, burst1)
		}

		if gotURL := m.PublicRouteURLPath("/webhook"); gotURL != "/api/v1/plugin/public/demo-webhook-plugin/webhook" {
			t.Fatalf("PublicRouteURLPath=%q", gotURL)
		}
		if _, ok := m.FindPublicRoute("/webhook"); !ok {
			t.Fatalf("FindPublicRoute 应精确命中 /webhook")
		}
		if _, ok := m.FindPublicRoute("/webhook/extra"); ok {
			t.Fatalf("FindPublicRoute 不得做前缀通配命中 /webhook/extra")
		}
	})

	t.Run("backward compatibility for legacy manifest without public_routes", func(t *testing.T) {
		raw := `
api_version: 1
runtime: binary
id: legacy-plugin
name: Legacy Plugin
version: 1.0.0
binary: bin/plugin
permissions:
  - kv:read
`
		m, err := ParseManifest([]byte(raw))
		if err != nil {
			t.Fatalf("无 public_routes 的旧清单必须 100%% 兼容: %v", err)
		}
		if len(m.HTTPProxy.PublicRoutes) != 0 {
			t.Fatalf("旧清单 PublicRoutes 应为空")
		}
	})

	t.Run("public:route permission is registered as high risk", func(t *testing.T) {
		if !IsValidPermission(PermPublicRoute) {
			t.Fatalf("IsValidPermission(%q) 应返回 true", PermPublicRoute)
		}
		info := DescribePermission(PermPublicRoute)
		if info.RiskLevel != RiskLevelHigh || !info.HighRisk {
			t.Fatalf("public:route 必须定级为高危，实际: %+v", info)
		}
	})

	t.Run("reject invalid paths, methods, body limits, rate limits and sensitive headers", func(t *testing.T) {
		cases := []struct {
			name    string
			snippet string
			wantErr string
		}{
			{
				name:    "empty path",
				snippet: "    - path: \"\"",
				wantErr: "path",
			},
			{
				name:    "root path forbidden",
				snippet: "    - path: /",
				wantErr: "根路径",
			},
			{
				name:    "missing leading slash",
				snippet: "    - path: webhook",
				wantErr: "必须以 '/' 开头",
			},
			{
				name:    "trailing slash forbidden",
				snippet: "    - path: /webhook/",
				wantErr: "尾斜杠",
			},
			{
				name:    "duplicate slash forbidden",
				snippet: "    - path: /a//b",
				wantErr: "重复斜杠",
			},
			{
				name:    "dotdot traversal forbidden",
				snippet: "    - path: /a/../b",
				wantErr: "路径穿越",
			},
			{
				name:    "percent encoded traversal forbidden",
				snippet: "    - path: /%2e%2e/admin",
				wantErr: "保留字符",
			},
			{
				name:    "wildcard forbidden",
				snippet: "    - path: /hooks/*",
				wantErr: "通配符",
			},
			{
				name:    "param placeholder forbidden",
				snippet: "    - path: /hooks/{id}",
				wantErr: "通配符",
			},
			{
				name:    "control character forbidden",
				snippet: "    - path: \"/hook\\nadmin\"",
				wantErr: "控制",
			},
			{
				name:    "reserved _internal prefix forbidden",
				snippet: "    - path: /_internal/init",
				wantErr: "保留",
			},
			{
				name:    "reserved _proxy prefix forbidden",
				snippet: "    - path: /_proxy/hook",
				wantErr: "保留",
			},
			{
				name:    "reserved action prefix forbidden",
				snippet: "    - path: /action/run",
				wantErr: "保留",
			},
			{
				name:    "reserved admin prefix forbidden",
				snippet: "    - path: /admin/hook",
				wantErr: "保留",
			},
			{
				name:    "duplicate path case-insensitive forbidden",
				snippet: "    - path: /Hook\n    - path: /hook",
				wantErr: "重复路径",
			},
			{
				name:    "CONNECT method forbidden",
				snippet: "    - path: /webhook\n      methods: [CONNECT]",
				wantErr: "不支持的 HTTP 方法",
			},
			{
				name:    "TRACE method forbidden",
				snippet: "    - path: /webhook\n      methods: [TRACE]",
				wantErr: "不支持的 HTTP 方法",
			},
			{
				name:    "DELETE method forbidden",
				snippet: "    - path: /webhook\n      methods: [DELETE]",
				wantErr: "不支持的 HTTP 方法",
			},
			{
				name:    "max_body_bytes exceeds hard cap",
				snippet: "    - path: /webhook\n      max_body_bytes: 2097152",
				wantErr: "max_body_bytes",
			},
			{
				name:    "max_body_bytes negative rejected",
				snippet: "    - path: /webhook\n      max_body_bytes: -1",
				wantErr: "max_body_bytes",
			},
			{
				name:    "rate_limit rpm exceeds hard cap",
				snippet: "    - path: /webhook\n      rate_limit:\n        requests_per_minute: 301",
				wantErr: "requests_per_minute",
			},
			{
				name:    "rate_limit rpm negative rejected",
				snippet: "    - path: /webhook\n      rate_limit:\n        requests_per_minute: -5",
				wantErr: "requests_per_minute",
			},
			{
				name:    "rate_limit burst exceeds hard cap",
				snippet: "    - path: /webhook\n      rate_limit:\n        burst: 61",
				wantErr: "burst",
			},
			{
				name:    "allowed_headers Authorization forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [Authorization]",
				wantErr: "禁止透传敏感",
			},
			{
				name:    "allowed_headers Cookie forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [Cookie]",
				wantErr: "禁止透传敏感",
			},
			{
				name:    "allowed_headers Set-Cookie forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [Set-Cookie]",
				wantErr: "禁止透传敏感",
			},
			{
				name:    "allowed_headers X-Api-Key forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [X-Api-Key]",
				wantErr: "禁止透传敏感",
			},
			{
				name:    "allowed_headers X-Auth-* forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [X-Auth-User]",
				wantErr: "保留前缀",
			},
			{
				name:    "allowed_headers X-User-* forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [X-User-Id]",
				wantErr: "保留前缀",
			},
			{
				name:    "allowed_headers X-Plugin-* forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [X-Plugin-Token]",
				wantErr: "保留前缀",
			},
			{
				name:    "allowed_headers X-MP-* forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [X-MP-Client-IP]",
				wantErr: "保留前缀",
			},
			{
				name:    "allowed_headers Host forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [Host]",
				wantErr: "禁止透传敏感",
			},
			{
				name:    "allowed_headers X-Forwarded-* forbidden",
				snippet: "    - path: /webhook\n      allowed_headers: [X-Forwarded-For]",
				wantErr: "保留前缀",
			},
		}

		base := "api_version: 1\nruntime: binary\nid: demo-webhook-plugin\nname: Demo\nversion: 1.0.0\nbinary: bin/plugin\npermissions:\n  - public:route\nhttp_proxy:\n  public_routes:\n"
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseManifest([]byte(base + tc.snippet + "\n"))
				if err == nil {
					t.Fatalf("期望拒绝非法配置 %s，但 ParseManifest 返回 nil", tc.name)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("期望错误包含 %q，实际: %v", tc.wantErr, err)
				}
			})
		}
	})
}

type sdkTestPublicPlugin struct{}

func (p *sdkTestPublicPlugin) Manifest() Manifest {
	return Manifest{
		APIVersion: CurrentAPIVersion,
		Runtime:    RuntimeBinary,
		ID:         "demo-webhook-plugin",
		Name:       "Demo Webhook Plugin",
		Version:    "1.0.0",
		Binary:     "bin/plugin",
	}
}

func (p *sdkTestPublicPlugin) Init(context.Context, *HostClient, InitRequest) (*InitResponse, error) {
	return &InitResponse{OK: true, Enabled: true}, nil
}

func (p *sdkTestPublicPlugin) HandleAction(context.Context, *ActionRequest) *ActionResponse {
	return OK(map[string]any{"source": "action"})
}

func (p *sdkTestPublicPlugin) Stop(context.Context) error { return nil }

func (p *sdkTestPublicPlugin) ServePublicHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"path":      r.URL.Path,
		"instance":  r.URL.Query().Get("instance"),
		"is_public": IsPublicRouteRequest(r),
		"client_ip": PublicRouteClientIP(r),
		"token":     r.Header.Get("X-Webhook-Token"),
		"body":      string(body),
	})
}

func TestIssue532SDKPublicRouteServerIsolation(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "mp532-sdk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	sock := filepath.Join(tmp, "p.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeWithOptions(ctx, ServeOptions{
			PluginID:     "demo-webhook-plugin",
			PluginSocket: sock,
			HostToken:    "scoped-secret-token",
		}, &sdkTestPublicPlugin{})
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(c, "unix", sock)
			},
		},
		Timeout: 3 * time.Second,
	}

	// 等待 UDS 就绪
	deadline := time.Now().Add(2 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		req.Header.Set(HeaderPluginToken, "scoped-secret-token")
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("等待插件 UDS 启动超时")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 1. 缺少 Scoped Token 访问 /_public/ 必须返回 401
	unauthReq, _ := http.NewRequest(http.MethodPost, "http://plugin/_public/webhook", bytes.NewBufferString(`{"ok":true}`))
	unauthResp, err := client.Do(unauthReq)
	if err != nil {
		t.Fatalf("请求 /_public/webhook 失败: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未带宿主令牌访问 /_public/ 应返回 401，实际: %d", unauthResp.StatusCode)
	}

	// 2. 带正确令牌访问 /_public/webhook 应剥离 /_public 前缀并路由至 ServePublicHTTP
	req, _ := http.NewRequest(http.MethodPost, "http://plugin/_public/webhook?instance=inst-01", bytes.NewBufferString(`{"event":"ping"}`))
	req.Header.Set(HeaderMPPluginToken, "scoped-secret-token")
	req.Header.Set(HeaderPublicRoute, "true")
	req.Header.Set(HeaderClientIP, "203.0.113.10")
	req.Header.Set("X-Webhook-Token", "sig-demo-123")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("调用 /_public/webhook 失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("期望 200，实际: %d", resp.StatusCode)
	}
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("解码响应失败: %v", err)
	}
	if got["path"] != "/webhook" || got["instance"] != "inst-01" || got["is_public"] != true || got["client_ip"] != "203.0.113.10" || got["token"] != "sig-demo-123" {
		t.Fatalf("ServePublicHTTP 收到字段不符合预期: %+v", got)
	}

	cancel()
	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			t.Fatalf("插件服务退出异常: %v", srvErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待插件优雅退出超时")
	}
}
