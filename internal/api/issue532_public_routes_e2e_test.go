package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const issue532DemoWebhookPluginSource = `package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

func main() {
	sock := strings.TrimSpace(os.Getenv("MP_PLUGIN_SOCKET"))
	token := strings.TrimSpace(os.Getenv("MP_HOST_TOKEN"))
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.Exit(2)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	}()

	var mu sync.RWMutex
	enabled := true
	const expectedInstance = "inst-demo-01"
	const signingSecret = "demo-hmac-key"

	checkToken := func(w http.ResponseWriter, r *http.Request) bool {
		got := r.Header.Get("X-Plugin-Token")
		if got == "" {
			got = r.Header.Get("X-MP-Plugin-Token")
		}
		if got != token {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/_internal/init", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		var req struct {
			Config map[string]any ` + "`json:\"config\"`" + `
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		if v, ok := req.Config["enabled"].(bool); ok {
			enabled = v
		}
		cur := enabled
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": cur})
	})
	mux.HandleFunc("/_internal/health", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		mu.RLock()
		cur := enabled
		mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": cur})
	})
	mux.HandleFunc("/_internal/stop", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"ok\":true}"))
		go func() { _ = ln.Close() }()
	})

	// 公开回调路由入口（/_public/webhook）
	mux.HandleFunc("/_public/", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		// 故意设置 Set-Cookie 测试宿主响应剥离
		w.Header().Set("Set-Cookie", "plugin_session=should_be_stripped; Path=/")
		w.Header().Set("Content-Type", "application/json")

		body, _ := io.ReadAll(r.Body)
		instance := r.URL.Query().Get("instance")
		if instance != expectedInstance {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": "invalid instance"})
			return
		}
		mac := hmac.New(sha256.New, []byte(signingSecret))
		_, _ = mac.Write([]byte(instance + ":" + string(body)))
		expectedSig := hex.EncodeToString(mac.Sum(nil))
		gotSig := strings.TrimSpace(r.Header.Get("X-Webhook-Token"))
		if subtle.ConstantTimeCompare([]byte(gotSig), []byte(expectedSig)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": "invalid signature"})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":           true,
			"path":              r.URL.Path,
			"instance":          instance,
			"public_route":      r.Header.Get("X-MP-Public-Route"),
			"client_ip":         r.Header.Get("X-MP-Client-IP"),
			"plugin_id":         r.Header.Get("X-MP-Plugin-ID"),
			"has_authorization": r.Header.Get("Authorization") != "",
			"has_cookie":        r.Header.Get("Cookie") != "",
			"has_api_key":       r.Header.Get("X-Api-Key") != "",
			"has_spoof_mp":      r.Header.Get("X-MP-Actor") != "",
			"body":              string(body),
		})
	})

	srv := &http.Server{Handler: mux}
	_ = srv.Serve(ln)
}
`

func buildIssue532DemoPluginBinary(t *testing.T, outPath string) {
	t.Helper()
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcFile, []byte(issue532DemoWebhookPluginSource), 0o644); err != nil {
		t.Fatalf("写入测试插件源码失败: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", outPath, srcFile)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译测试插件二进制失败: %v\n%s", err, string(out))
	}
}

func computeDemoWebhookHMAC(instance, body string) string {
	mac := hmac.New(sha256.New, []byte("demo-hmac-key"))
	_, _ = mac.Write([]byte(instance + ":" + body))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestIssue532PublicWebhookRoutesEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "demo-webhook-plugin")
	binDir := filepath.Join(plugDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}

	binPath := filepath.Join(binDir, "demo-webhook")
	buildIssue532DemoPluginBinary(t, binPath)

	manifestYAML := `api_version: 1
runtime: binary
id: demo-webhook-plugin
name: Demo Webhook Plugin
version: 1.0.0
binary: bin/demo-webhook
permissions:
  - public:route
http_proxy:
  public_routes:
    - path: /webhook
      methods: [POST]
      max_body_bytes: 128
      rate_limit:
        requests_per_minute: 60
        burst: 4
      allowed_headers:
        - X-Webhook-Token
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             38532,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue532_test_secret_key",
		ResourceSecretKey:                "issue532_test_res_secret",
		APIToken:                         "issue532_api_token_demo",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	bus := eventbus.New(32)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:  pluginsDir,
		ConfigDir:   tmpDir,
		CoreVersion: "v1.0.16-test",
		Superuser:   "admin",
	}, pluginhost.Capabilities{
		SystemConfig: database,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	if err := mgr.StartPlugin(ctx, "demo-webhook-plugin"); err != nil {
		t.Fatalf("StartPlugin 失败: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(64, 4),
		Bus:           bus,
		Auth:          authSvc,
		PluginManager: mgr,
	})
	handler := srv.Handler()

	doReq := func(method, target, body, remoteIP string, headers map[string]string) *httptest.ResponseRecorder {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, r)
		req.RemoteAddr = remoteIP + ":54321"
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	const payload = `{"event":"integration.webhook.test"}`
	validSig := computeDemoWebhookHMAC("inst-demo-01", payload)

	// 1. 默认关闭（未授 public:route 权限）：必须 403 Fail-Closed
	recUnauth := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", payload, "203.0.113.10", map[string]string{
		"X-Webhook-Token": validSig,
	})
	if recUnauth.Code != http.StatusForbidden {
		t.Fatalf("未授予 public:route 时必须返回 403，实际: %d body=%s", recUnauth.Code, recUnauth.Body.String())
	}

	// 2. 管理员授予 public:route 权限后实时生效
	if _, err := mgr.UpdatePluginGrants(ctx, "demo-webhook-plugin", []string{pluginsdk.PermPublicRoute}, "admin"); err != nil {
		t.Fatalf("UpdatePluginGrants 失败: %v", err)
	}

	// 3. 端到端验签通过（200），同时验证敏感头剥离、防伪造 X-MP-* 覆写与响应 Set-Cookie 剥离
	recOK := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", payload, "203.0.113.10", map[string]string{
		"X-Webhook-Token":   validSig,
		"Authorization":     "Bearer secret-jwt",
		"Cookie":            "session=secret-cookie",
		"X-Api-Key":         "secret-api-key",
		"X-MP-Actor":        "admin",
		"X-MP-Client-IP":    "1.1.1.1",
		"X-MP-Public-Route": "false",
	})
	if recOK.Code != http.StatusOK {
		t.Fatalf("合法公开 Webhook 应返回 200，实际: %d body=%s", recOK.Code, recOK.Body.String())
	}
	if recOK.Header().Get("Set-Cookie") != "" {
		t.Fatalf("响应头 Set-Cookie 必须被宿主剥离")
	}
	var gotOK map[string]any
	if err := json.Unmarshal(recOK.Body.Bytes(), &gotOK); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if gotOK["path"] != "/_public/webhook" ||
		gotOK["instance"] != "inst-demo-01" ||
		gotOK["public_route"] != "true" ||
		gotOK["client_ip"] != "203.0.113.10" ||
		gotOK["plugin_id"] != "demo-webhook-plugin" ||
		gotOK["has_authorization"] != false ||
		gotOK["has_cookie"] != false ||
		gotOK["has_api_key"] != false ||
		gotOK["has_spoof_mp"] != false {
		t.Fatalf("端到端头隔离或来源元信息不符合预期: %+v", gotOK)
	}

	// 4. 插件侧验签失败：错误 Token -> 401；错误 query instance -> 403
	recBadSig := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", payload, "203.0.113.11", map[string]string{
		"X-Webhook-Token": "bad-signature",
	})
	if recBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("签名错误应透传插件 401，实际: %d", recBadSig.Code)
	}
	recBadInst := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=wrong-inst", payload, "203.0.113.11", map[string]string{
		"X-Webhook-Token": validSig,
	})
	if recBadInst.Code != http.StatusForbidden {
		t.Fatalf("instance 错误应透传插件 403，实际: %d", recBadInst.Code)
	}

	// 5. 路径穿越（含 %2e%2e 编码）、未声明路由、非法方法（含 PUT/GET 不得落入深层动作路由）
	recEncTrav := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/%2e%2e/action/run", payload, "203.0.113.12", nil)
	if recEncTrav.Code != http.StatusBadRequest {
		t.Fatalf("编码路径穿越应返回 400，实际: %d body=%s", recEncTrav.Code, recEncTrav.Body.String())
	}
	recNotFound := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/undeclared", payload, "203.0.113.12", nil)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("未声明公开路由应返回 404，实际: %d", recNotFound.Code)
	}
	recPut := doReq(http.MethodPut, "/api/v1/plugin/public/demo-webhook-plugin/webhook", payload, "203.0.113.12", nil)
	if recPut.Code != http.StatusMethodNotAllowed {
		t.Fatalf("非白名单方法 PUT 应返回 405，实际: %d", recPut.Code)
	}
	recGet := doReq(http.MethodGet, "/api/v1/plugin/public/demo-webhook-plugin/webhook", "", "203.0.113.12", nil)
	if recGet.Code != http.StatusMethodNotAllowed {
		t.Fatalf("非白名单方法 GET 应返回 405，实际: %d", recGet.Code)
	}

	// 6. 请求体超限（max_body_bytes=128）-> 413
	rec413 := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", string(bytes.Repeat([]byte("x"), 256)), "203.0.113.13", map[string]string{
		"X-Webhook-Token": validSig,
	})
	if rec413.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超长请求体应返回 413，实际: %d", rec413.Code)
	}

	// 7. 并发限流测试（burst=4，独立客户端 IP 并发 10 次请求 -> 恰有 4 次 200，6 次 429）
	var okCnt, rlCnt atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", payload, "203.0.113.50", map[string]string{
				"X-Webhook-Token": validSig,
			})
			switch rec.Code {
			case http.StatusOK:
				okCnt.Add(1)
			case http.StatusTooManyRequests:
				if rec.Header().Get("Retry-After") == "" {
					t.Errorf("429 响应缺少 Retry-After 头")
				}
				rlCnt.Add(1)
			default:
				t.Errorf("并发限流返回意外状态码: %d body=%s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	if okCnt.Load() != 4 || rlCnt.Load() != 6 {
		t.Fatalf("并发限流期望 4 次 200 / 6 次 429，实际: %d / %d", okCnt.Load(), rlCnt.Load())
	}

	// 8. 管理员实时撤销 public:route 权限后立即恢复 403（无需重启）
	if _, err := mgr.UpdatePluginGrants(ctx, "demo-webhook-plugin", []string{}, "admin"); err != nil {
		t.Fatalf("撤销 public:route 失败: %v", err)
	}
	recRevoked := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", payload, "203.0.113.60", map[string]string{
		"X-Webhook-Token": validSig,
	})
	if recRevoked.Code != http.StatusForbidden {
		t.Fatalf("撤销 public:route 后必须立即返回 403，实际: %d", recRevoked.Code)
	}

	// 9. 插件禁用时即使重新授权也必须返回 403 Fail-Closed
	if _, err := mgr.UpdatePluginGrants(ctx, "demo-webhook-plugin", []string{pluginsdk.PermPublicRoute}, "admin"); err != nil {
		t.Fatalf("重新授予 public:route 失败: %v", err)
	}
	if err := mgr.SavePluginConfig(ctx, "demo-webhook-plugin", map[string]any{"enabled": false}); err != nil {
		t.Fatalf("禁用插件失败: %v", err)
	}
	recDisabled := doReq(http.MethodPost, "/api/v1/plugin/public/demo-webhook-plugin/webhook?instance=inst-demo-01", payload, "203.0.113.61", map[string]string{
		"X-Webhook-Token": validSig,
	})
	if recDisabled.Code != http.StatusForbidden {
		t.Fatalf("插件禁用后必须返回 403，实际: %d", recDisabled.Code)
	}
}
