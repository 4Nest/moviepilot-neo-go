package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

const issue491EchoPluginSource = `package main

import (
	"encoding/json"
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

	nav := []map[string]any{
		{
			"nav_key":    "main",
			"title":      "Member Action Demo",
			"icon":       "Activity",
			"section":    "discover",
			"permission": "user",
			"order":      10,
		},
	}

	checkToken := func(w http.ResponseWriter, r *http.Request) bool {
		got := r.Header.Get("X-Plugin-Token")
		if got == "" {
			got = r.Header.Get("X-MP-Plugin-Token")
		}
		if got != token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("{\"ok\":false,\"message\":\"unauthorized\"}"))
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
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"enabled":     cur,
			"sidebar_nav": nav,
		})
	})
	mux.HandleFunc("/_internal/health", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		mu.RLock()
		cur := enabled
		mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"enabled":     cur,
			"sidebar_nav": nav,
		})
	})
	mux.HandleFunc("/_internal/stop", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"ok\":true}"))
		go func() {
			_ = ln.Close()
		}()
	})
	mux.HandleFunc("/action/", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":           true,
			"method":            r.Method,
			"path":              r.URL.Path,
			"actor":             r.Header.Get("X-MP-Actor"),
			"role":              r.Header.Get("X-MP-Role"),
			"is_superuser":      r.Header.Get("X-MP-Is-Superuser"),
			"has_authorization": r.Header.Get("Authorization") != "",
			"has_cookie":        r.Header.Get("Cookie") != "",
			"spoofed_header":    r.Header.Get("X-MP-Spoofed"),
		})
	})

	srv := &http.Server{Handler: mux}
	_ = srv.Serve(ln)
}
`

func buildIssue491EchoPluginBinary(t *testing.T, outPath string) {
	t.Helper()
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcFile, []byte(issue491EchoPluginSource), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", outPath, srcFile)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build issue491 echo plugin failed: %v\n%s", err, string(out))
	}
}

type issue491ActionEcho struct {
	Success          bool   `json:"success"`
	Method           string `json:"method"`
	Path             string `json:"path"`
	Actor            string `json:"actor"`
	Role             string `json:"role"`
	IsSuperuser      string `json:"is_superuser"`
	HasAuthorization bool   `json:"has_authorization"`
	HasCookie        bool   `json:"has_cookie"`
	SpoofedHeader    string `json:"spoofed_header"`
}

func TestIssue491_PluginActionMinRoleRBACAndHeaderInjection(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "MemberActionDemo")
	if err := os.MkdirAll(filepath.Join(plugDir, "ui"), 0o755); err != nil {
		t.Fatal(err)
	}

	binPath := filepath.Join(plugDir, "echo-plugin")
	buildIssue491EchoPluginBinary(t, binPath)

	manifestYAML := `api_version: 1
id: MemberActionDemo
name: MemberActionDemo
version: 1.0.0
runtime: binary
binary: ./echo-plugin
storage_namespace: MemberActionDemo
permissions:
  - ui:esm
sidebar_nav:
  - nav_key: main
    title: Member Action Demo
    icon: Activity
    section: discover
    permission: user
    order: 10
ui:
  mode: esm
  esm_entry: ui/index.mjs
action_routes:
  - prefix: /status
    min_role: user
  - prefix: /items
    min_role: user
  - prefix: /items/delete
    min_role: admin
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "index.mjs"), []byte("export function mount() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue491.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	const apiToken = "issue491-global-api-token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "issue491-secret-key-0123456789abcdef",
		ResourceSecretKey:                "issue491-res-secret-0123456789abcdef",
		APIToken:                         apiToken,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass!2026",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	bus := eventbus.New(16)
	defer bus.Close()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	adminUser, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("get admin user failed: %v", err)
	}
	adminJWT, err := authSvc.CreateToken(
		adminUser.ID, adminUser.Name, true, 2, auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword), time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	memberHash, err := auth.HashPassword("MemberPass!2026")
	if err != nil {
		t.Fatal(err)
	}
	member, err := database.CreateUser(ctx, &db.User{
		Name: "alice", HashedPassword: memberHash, IsActive: true, IsSuperuser: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	memberJWT, err := authSvc.CreateToken(
		member.ID, member.Name, false, 2, auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, member.HashedPassword), time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "PluginGrants:MemberActionDemo", map[string]any{
		"plugin_id":  "MemberActionDemo",
		"version":    "1.0.0",
		"granted":    []string{"ui:esm"},
		"granted_by": "admin",
	}); err != nil {
		t.Fatal(err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:                     database,
		Logs:                   logMgr,
		Bus:                    bus,
		DefaultMediaRoot:       tmpDir,
		DefaultStrmRoot:        tmpDir,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		StreamSignSecret:       boot.ResourceSecretKey,
	})
	proxySecret := make([]byte, 32)
	_, _ = rand.Read(proxySecret)
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:      pluginsDir,
		ConfigDir:       tmpDir,
		RunDir:          filepath.Join(tmpDir, "run"),
		ProxySignSecret: proxySecret,
		Superuser:       boot.Superuser,
		CoreVersion:     "test",
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()
	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("StartAll failed: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Auth:          authSvc,
		Cache:         cache.NewShardedLRU(64, 2),
		Bus:           bus,
		Logs:          logMgr,
		PluginManager: mgr,
		PluginHost:    mgr,
	})

	doAction := func(method, target string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. 普通成员可访问 member-view，验证场景前提一致
	mvRec := doAction(http.MethodGet, "/api/v1/plugin/member-view/MemberActionDemo", map[string]string{
		"Authorization": "Bearer " + memberJWT,
	})
	if mvRec.Code != http.StatusOK {
		t.Fatalf("expected member-view 200, got %d body=%s", mvRec.Code, mvRec.Body.String())
	}

	// 2. 普通成员调用未声明 user 的 action -> 403
	recSecret := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/secret", map[string]string{
		"Authorization": "Bearer " + memberJWT,
	})
	if recSecret.Code != http.StatusForbidden {
		t.Fatalf("member calling undeclared action must return 403, got %d body=%s", recSecret.Code, recSecret.Body.String())
	}

	// 3. 普通成员调用路径段边界相邻路径 /status-admin -> 403（绝不误命中 /status）
	recBoundary := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/status-admin", map[string]string{
		"Authorization": "Bearer " + memberJWT,
	})
	if recBoundary.Code != http.StatusForbidden {
		t.Fatalf("member calling /status-admin must return 403, got %d body=%s", recBoundary.Code, recBoundary.Body.String())
	}

	// 4. 普通成员调用声明 min_role: user 的 action -> 200，且后端收到宿主权威注入的 X-MP-Role: user 与真实 X-MP-Actor，
	//    所有客户端伪造头（X-MP-Role: admin / X-MP-Actor / X-MP-Is-Superuser / X-MP-Spoofed / Cookie / Authorization）均被剥离
	recMemberOK := doAction(http.MethodPost, "/api/v1/plugin/MemberActionDemo/action/status/detail", map[string]string{
		"Authorization":     "Bearer " + memberJWT,
		"Cookie":            "session=hijacked",
		"X-MP-Role":         "admin",
		"X-MP-Actor":        "spoofed-root",
		"X-MP-Is-Superuser": "true",
		"X-MP-Spoofed":      "evil",
	})
	if recMemberOK.Code != http.StatusOK {
		t.Fatalf("member calling user-declared action must return 200, got %d body=%s", recMemberOK.Code, recMemberOK.Body.String())
	}
	var echo issue491ActionEcho
	if err := json.Unmarshal(recMemberOK.Body.Bytes(), &echo); err != nil {
		t.Fatalf("unmarshal member echo failed: %v body=%s", err, recMemberOK.Body.String())
	}
	if echo.Actor != "alice" || echo.Role != "user" || echo.IsSuperuser != "false" {
		t.Fatalf("unexpected injected identity for member: %+v", echo)
	}
	if echo.HasAuthorization || echo.HasCookie || echo.SpoofedHeader != "" {
		t.Fatalf("expected Authorization/Cookie/X-MP-* spoofed headers to be stripped, got %+v", echo)
	}

	// 5. 普通成员调用被更长前缀覆盖为 admin 的子 action (/items/delete) -> 403；同父级 /items/list -> 200
	recItemsList := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/items/list", map[string]string{
		"Authorization": "Bearer " + memberJWT,
	})
	if recItemsList.Code != http.StatusOK {
		t.Fatalf("member calling /items/list must return 200, got %d body=%s", recItemsList.Code, recItemsList.Body.String())
	}
	recItemsDelete := doAction(http.MethodDelete, "/api/v1/plugin/MemberActionDemo/action/items/delete", map[string]string{
		"Authorization": "Bearer " + memberJWT,
	})
	if recItemsDelete.Code != http.StatusForbidden {
		t.Fatalf("member calling longest-prefix admin override /items/delete must return 403, got %d body=%s", recItemsDelete.Code, recItemsDelete.Body.String())
	}

	// 6. 管理员调用 admin action 与 user action 均返回 200，且后端收到 X-MP-Role: admin 与 X-MP-Is-Superuser: true
	for _, actPath := range []string{"/api/v1/plugin/MemberActionDemo/action/items/delete", "/api/v1/plugin/MemberActionDemo/action/status"} {
		recAdmin := doAction(http.MethodGet, actPath, map[string]string{
			"Authorization": "Bearer " + adminJWT,
			"X-MP-Role":     "user",
		})
		if recAdmin.Code != http.StatusOK {
			t.Fatalf("admin calling %s must return 200, got %d body=%s", actPath, recAdmin.Code, recAdmin.Body.String())
		}
		var admEcho issue491ActionEcho
		if err := json.Unmarshal(recAdmin.Body.Bytes(), &admEcho); err != nil {
			t.Fatalf("unmarshal admin echo failed: %v", err)
		}
		if admEcho.Actor != "admin" || admEcho.Role != "admin" || admEcho.IsSuperuser != "true" {
			t.Fatalf("unexpected injected identity for admin on %s: %+v", actPath, admEcho)
		}
	}

	// 7. 合法 API_TOKEN 调用 min_role: user 动作与透明代理一致放行 200，并注入 admin 身份
	recAPIToken := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/status", map[string]string{
		"X-API-KEY": apiToken,
	})
	if recAPIToken.Code != http.StatusOK {
		t.Fatalf("API_TOKEN calling user-declared action must return 200, got %d body=%s", recAPIToken.Code, recAPIToken.Body.String())
	}
	var tokenEcho issue491ActionEcho
	if err := json.Unmarshal(recAPIToken.Body.Bytes(), &tokenEcho); err != nil {
		t.Fatalf("unmarshal api token echo failed: %v", err)
	}
	if tokenEcho.Role != "admin" || tokenEcho.IsSuperuser != "true" {
		t.Fatalf("unexpected identity for API_TOKEN: %+v", tokenEcho)
	}

	// 8. 未登录调用 min_role: user 动作 -> 401
	recAnon := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/status", nil)
	if recAnon.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request to user action must return 401, got %d body=%s", recAnon.Code, recAnon.Body.String())
	}

	// 9. 编码路径穿越至 _internal -> 400 拦截（无论普通成员还是管理员）
	for _, hdr := range []map[string]string{
		{"Authorization": "Bearer " + memberJWT},
		{"Authorization": "Bearer " + adminJWT},
	} {
		recTrav := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/%2e%2e%2f_internal%2fhealth", hdr)
		if recTrav.Code != http.StatusBadRequest && recTrav.Code != http.StatusForbidden {
			t.Fatalf("encoded traversal to _internal must be blocked (400/403), got %d body=%s", recTrav.Code, recTrav.Body.String())
		}
		if recTrav.Code != http.StatusBadRequest {
			t.Fatalf("expected BUG-208 encoded traversal to return 400, got %d", recTrav.Code)
		}
	}

	// 10. 禁用插件后（enabled=false），普通成员调用原先的 min_role: user 动作立即 Fail-Closed 返回 403，
	//     管理员仍可调用以完成配置修改
	if err := mgr.SavePluginConfig(ctx, "MemberActionDemo", map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable plugin via SavePluginConfig failed: %v", err)
	}
	recMemberDisabled := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/status", map[string]string{
		"Authorization": "Bearer " + memberJWT,
	})
	if recMemberDisabled.Code != http.StatusForbidden {
		t.Fatalf("member calling user action on disabled plugin must return 403 Fail-Closed, got %d body=%s", recMemberDisabled.Code, recMemberDisabled.Body.String())
	}
	recAdminDisabled := doAction(http.MethodGet, "/api/v1/plugin/MemberActionDemo/action/status", map[string]string{
		"Authorization": "Bearer " + adminJWT,
	})
	if recAdminDisabled.Code != http.StatusOK || !strings.Contains(recAdminDisabled.Body.String(), `"role":"admin"`) {
		t.Fatalf("admin calling action on disabled-but-running plugin must still succeed 200, got %d body=%s", recAdminDisabled.Code, recAdminDisabled.Body.String())
	}
}
