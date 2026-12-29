package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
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

// issue502PluginSource 编译一个极简外部插件进程，用于验证真实 UDS pluginsdk.HostClient CAS
// 与管理员 L4 GET/PUT /api/v1/plugin/{id} 交替/冲突场景。
const issue502PluginSource = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func main() {
	sock := strings.TrimSpace(os.Getenv("MP_PLUGIN_SOCKET"))
	hostSock := strings.TrimSpace(os.Getenv("MP_HOST_SOCKET"))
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

	host := pluginsdk.NewHostClient(hostSock, token)
	var (
		mu        sync.Mutex
		initCount atomic.Int32
		savedRev  string
		savedCfg  map[string]any
	)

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
		initCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": true})
	})
	mux.HandleFunc("/_internal/health", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": true})
	})
	mux.HandleFunc("/_internal/stop", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"ok\":true}"))
		go func() { _ = ln.Close() }()
	})
	mux.HandleFunc("/action/init-count", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"init_count": initCount.Load()})
	})
	mux.HandleFunc("/action/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		cfg, rev, err := host.ConfigGetWithRevision(context.Background())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return
		}
		mu.Lock()
		savedCfg = cfg
		savedRev = rev
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": rev, "config": cfg})
	})
	mux.HandleFunc("/action/save-cas", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		var body struct {
			Field   string ` + "`json:\"field\"`" + `
			Value   string ` + "`json:\"value\"`" + `
			IfMatch string ` + "`json:\"if_match\"`" + `
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		targetRev := strings.TrimSpace(body.IfMatch)
		if targetRev == "" {
			targetRev = savedRev
		}
		nextCfg := make(map[string]any, len(savedCfg)+1)
		for k, v := range savedCfg {
			nextCfg[k] = v
		}
		mu.Unlock()
		if body.Field != "" {
			nextCfg[body.Field] = body.Value
		}
		newRev, err := host.ConfigSaveIfMatch(context.Background(), nextCfg, targetRev)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			var conflictErr *pluginsdk.ConfigConflictError
			if errors.Is(err, pluginsdk.ErrConfigConflict) && errors.As(err, &conflictErr) {
				w.WriteHeader(http.StatusPreconditionFailed)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"conflict":         true,
					"current_revision": conflictErr.CurrentRevision,
					"current_etag":     conflictErr.CurrentETag,
				})
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": newRev})
	})
	mux.HandleFunc("/action/config", func(w http.ResponseWriter, r *http.Request) {
		if !checkToken(w, r) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			cfg, rev, err := host.ConfigGetWithRevision(context.Background())
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
				return
			}
			w.Header().Set(pluginsdk.HeaderETag, "\"cfg-rev-"+rev+"\"")
			w.Header().Set(pluginsdk.HeaderConfigRevision, rev)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": cfg})
		case http.MethodPut:
			var nextCfg map[string]any
			if err := json.NewDecoder(r.Body).Decode(&nextCfg); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cond := strings.TrimSpace(r.Header.Get(pluginsdk.HeaderIfMatch))
			if cond == "" {
				cond = strings.TrimSpace(r.Header.Get(pluginsdk.HeaderConfigRevision))
			}
			newRev, err := host.ConfigSaveIfMatch(context.Background(), nextCfg, cond)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				var conflictErr *pluginsdk.ConfigConflictError
				if errors.Is(err, pluginsdk.ErrConfigConflict) && errors.As(err, &conflictErr) {
					w.Header().Set(pluginsdk.HeaderETag, conflictErr.CurrentETag)
					w.Header().Set(pluginsdk.HeaderConfigRevision, conflictErr.CurrentRevision)
					w.WriteHeader(http.StatusPreconditionFailed)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"success":          false,
						"message":          conflictErr.Message,
						"current_revision": conflictErr.CurrentRevision,
						"etag":             conflictErr.CurrentETag,
						"leaked_api_key":   r.Header.Get("X-API-KEY"),
						"leaked_xff":       r.Header.Get("X-Forwarded-For"),
					})
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
				return
			}
			w.Header().Set(pluginsdk.HeaderETag, "\"cfg-rev-"+newRev+"\"")
			w.Header().Set(pluginsdk.HeaderConfigRevision, newRev)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":        true,
				"leaked_api_key": r.Header.Get("X-API-KEY"),
				"leaked_xff":     r.Header.Get("X-Forwarded-For"),
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	_ = http.Serve(ln, mux)
}
`

func TestIssue502_L4PluginConfigCAS_CORS_OpenAPI_AndSDKInterplay(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "CasE2EDemo")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 编译极简测试插件（位于仓库内以直接复用模块依赖 pkg/pluginsdk）
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcFile, []byte(issue502PluginSource), 0o600); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(plugDir, "plugin")
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.Command("go", "build", "-o", binPath, srcFile)
	buildCmd.Dir = repoRoot
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("编译 issue502 测试插件失败: %v\n%s", bErr, string(out))
	}

	manifestYAML := `api_version: 1
id: CasE2EDemo
name: CAS E2E Demo
version: 1.0.0
runtime: binary
binary: ./plugin
storage_namespace: CasE2EDemo
permissions:
  - config:read
  - config:write
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue502.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "issue502-secret-key-0123456789abcdef",
		ResourceSecretKey:                "issue502-res-secret-key-0123456789abcdef",
		APIToken:                         "issue502-global-api-token",
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass!2026",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	t.Setenv("CORS_ALLOW_ORIGINS", "https://ui.example.test")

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

	if err := database.SetConfig(ctx, "PluginGrants:CasE2EDemo", map[string]any{
		"plugin_id":  "CasE2EDemo",
		"version":    "1.0.0",
		"granted":    []string{"config:read", "config:write"},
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
		Superuser:       "admin",
		CoreVersion:     "v1.0.16",
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartPlugin(ctx, "CasE2EDemo"); err != nil {
		t.Fatalf("StartPlugin failed: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Auth:          authSvc,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(64, 2),
		Bus:           bus,
		PluginHost:    mgr,
		PluginManager: mgr,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, path string, body any, headers map[string]string) (*http.Response, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		rawResp, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, rawResp
	}

	getInitCount := func() int {
		t.Helper()
		resp, raw := doReq(http.MethodGet, "/api/v1/plugin/CasE2EDemo/action/init-count", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("get init-count failed: status=%d body=%s", resp.StatusCode, string(raw))
		}
		var out struct {
			InitCount int `json:"init_count"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.InitCount
	}

	// 1. GET /api/v1/plugin/{id} 暴露 ETag、X-Config-Revision、config_revision 及 CORS Expose-Headers
	getResp, getBody := doReq(http.MethodGet, "/api/v1/plugin/CasE2EDemo", nil, map[string]string{
		"Origin": "https://ui.example.test",
	})
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/plugin/CasE2EDemo 失败: status=%d body=%s", getResp.StatusCode, string(getBody))
	}
	if gotETag, gotRev := getResp.Header.Get("ETag"), getResp.Header.Get("X-Config-Revision"); gotETag != `"cfg-rev-0"` || gotRev != "0" {
		t.Fatalf("GET 响应头异常: ETag=%q X-Config-Revision=%q", gotETag, gotRev)
	}
	var detail struct {
		ConfigRevision string `json:"config_revision"`
	}
	if err := json.Unmarshal(getBody, &detail); err != nil || detail.ConfigRevision != "0" {
		t.Fatalf("GET 响应体 config_revision 异常: %q body=%s", detail.ConfigRevision, string(getBody))
	}
	exposeHdr := getResp.Header.Get("Access-Control-Expose-Headers")
	for _, want := range []string{"ETag", "X-Config-Revision"} {
		if !strings.Contains(exposeHdr, want) {
			t.Fatalf("CORS Access-Control-Expose-Headers 缺少 %s: %q", want, exposeHdr)
		}
	}
	allowHdr := getResp.Header.Get("Access-Control-Allow-Headers")
	for _, want := range []string{"If-Match", "X-Config-Revision"} {
		if !strings.Contains(allowHdr, want) {
			t.Fatalf("CORS Access-Control-Allow-Headers 缺少 %s: %q", want, allowHdr)
		}
	}

	// 2. 插件先经 SDK 读取 rev=0 快照
	snapResp, snapBody := doReq(http.MethodGet, "/api/v1/plugin/CasE2EDemo/action/snapshot", nil, nil)
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("插件读取快照失败: status=%d body=%s", snapResp.StatusCode, string(snapBody))
	}

	// 3. 管理员 L4 PUT 携带匹配 If-Match="cfg-rev-0" 保存成功，推进到 rev=1
	put1Resp, put1Body := doReq(http.MethodPut, "/api/v1/plugin/CasE2EDemo", map[string]any{
		"enabled":     true,
		"admin_field": "from-l4-v1",
	}, map[string]string{
		"If-Match": `"cfg-rev-0"`,
	})
	if put1Resp.StatusCode != http.StatusOK {
		t.Fatalf("匹配 If-Match PUT 失败: status=%d body=%s", put1Resp.StatusCode, string(put1Body))
	}
	if put1Resp.Header.Get("ETag") != `"cfg-rev-1"` || put1Resp.Header.Get("X-Config-Revision") != "1" {
		t.Fatalf("PUT 成功响应头异常: ETag=%q X-Config-Revision=%q",
			put1Resp.Header.Get("ETag"), put1Resp.Header.Get("X-Config-Revision"))
	}

	// 4. 插件尝试用过期 rev=0 快照调 SDK ConfigSaveIfMatch -> 命中 412，不会覆盖 admin_field
	staleSDKResp, staleSDKBody := doReq(http.MethodPost, "/api/v1/plugin/CasE2EDemo/action/save-cas", map[string]any{
		"field": "plugin_field",
		"value": "stale-from-plugin",
	}, nil)
	if staleSDKResp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("插件过期 CAS 保存期望 412，实际 status=%d body=%s", staleSDKResp.StatusCode, string(staleSDKBody))
	}
	var sdkConflictBody struct {
		Conflict        bool   `json:"conflict"`
		CurrentRevision string `json:"current_revision"`
		CurrentETag     string `json:"current_etag"`
	}
	if err := json.Unmarshal(staleSDKBody, &sdkConflictBody); err != nil || !sdkConflictBody.Conflict || sdkConflictBody.CurrentRevision != "1" || sdkConflictBody.CurrentETag != `"cfg-rev-1"` {
		t.Fatalf("插件 SDK 冲突载荷异常: %+v raw=%s", sdkConflictBody, string(staleSDKBody))
	}

	// 5. 插件重新读取最新快照并通过 SDK CAS 合并写入 -> 推进到 rev=2
	_, _ = doReq(http.MethodGet, "/api/v1/plugin/CasE2EDemo/action/snapshot", nil, nil)
	okSDKResp, okSDKBody := doReq(http.MethodPost, "/api/v1/plugin/CasE2EDemo/action/save-cas", map[string]any{
		"field": "plugin_field",
		"value": "merged-by-plugin",
	}, nil)
	if okSDKResp.StatusCode != http.StatusOK {
		t.Fatalf("插件重新读取后 CAS 保存失败: status=%d body=%s", okSDKResp.StatusCode, string(okSDKBody))
	}

	// 6. 管理员使用旧的 If-Match="cfg-rev-1" 及非法 If-Match 调用 L4 PUT -> 返回 412，绝不落盘、绝不触发 Init
	initBefore := getInitCount()
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{name: "stale_if_match", headers: map[string]string{"If-Match": `"cfg-rev-1"`}},
		{name: "stale_rev_header", headers: map[string]string{"X-Config-Revision": "1"}},
		{name: "malformed_if_match", headers: map[string]string{"If-Match": `"bad-etag"`}},
	} {
		resp, body := doReq(http.MethodPut, "/api/v1/plugin/CasE2EDemo", map[string]any{
			"enabled":     false,
			"admin_field": "should-be-rejected",
		}, tc.headers)
		if resp.StatusCode != http.StatusPreconditionFailed {
			t.Fatalf("%s 期望 HTTP 412，实际 status=%d body=%s", tc.name, resp.StatusCode, string(body))
		}
		if resp.Header.Get("ETag") != `"cfg-rev-2"` || resp.Header.Get("X-Config-Revision") != "2" {
			t.Fatalf("%s 412 响应头未返回最新 revision=2: ETag=%q rev=%q",
				tc.name, resp.Header.Get("ETag"), resp.Header.Get("X-Config-Revision"))
		}
		var conflictResp struct {
			Success         bool   `json:"success"`
			Message         string `json:"message"`
			CurrentRevision string `json:"current_revision"`
			ETag            string `json:"etag"`
		}
		if err := json.Unmarshal(body, &conflictResp); err != nil || conflictResp.Success || conflictResp.CurrentRevision != "2" || conflictResp.ETag != `"cfg-rev-2"` {
			t.Fatalf("%s 412 响应体异常: %+v raw=%s", tc.name, conflictResp, string(body))
		}
	}
	if after := getInitCount(); after != initBefore {
		t.Fatalf("L4 412 拒绝期间绝不能触发插件 Init: before=%d after=%d", initBefore, after)
	}
	persisted, err := mgr.GetPluginConfig(ctx, "CasE2EDemo")
	if err != nil || persisted["admin_field"] != "from-l4-v1" || persisted["plugin_field"] != "merged-by-plugin" {
		t.Fatalf("412 拒绝后落盘配置不应被修改: persisted=%v err=%v", persisted, err)
	}

	// 7. 管理员不带条件头发起无条件 PUT -> 100% 向后兼容，成功更新并递增到 rev=3
	uncondResp, uncondBody := doReq(http.MethodPut, "/api/v1/plugin/CasE2EDemo", map[string]any{
		"enabled":      true,
		"admin_field":  "unconditional-v3",
		"plugin_field": "merged-by-plugin",
	}, nil)
	if uncondResp.StatusCode != http.StatusOK {
		t.Fatalf("无条件 PUT 兼容调用失败: status=%d body=%s", uncondResp.StatusCode, string(uncondBody))
	}
	if uncondResp.Header.Get("ETag") != `"cfg-rev-3"` || uncondResp.Header.Get("X-Config-Revision") != "3" {
		t.Fatalf("无条件 PUT 后响应头期望 rev=3: ETag=%q rev=%q",
			uncondResp.Header.Get("ETag"), uncondResp.Header.Get("X-Config-Revision"))
	}

	// 8. 验证 /api/v1/plugin/{id}/action/* 真实链路：透传入站 If-Match / X-Config-Revision、剥离敏感头，
	//    并将插件返回的 ETag / X-Config-Revision 与 412 状态码完整透传回浏览器（DeclarativeRenderer CAS 闭环）
	actGetResp, actGetBody := doReq(http.MethodGet, "/api/v1/plugin/CasE2EDemo/action/config", nil, nil)
	if actGetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /action/config 失败: status=%d body=%s", actGetResp.StatusCode, string(actGetBody))
	}
	if actGetResp.Header.Get("ETag") != `"cfg-rev-3"` || actGetResp.Header.Get("X-Config-Revision") != "3" {
		t.Fatalf("GET /action/config 响应头未透传 ETag/X-Config-Revision: ETag=%q rev=%q",
			actGetResp.Header.Get("ETag"), actGetResp.Header.Get("X-Config-Revision"))
	}

	actStaleResp, actStaleBody := doReq(http.MethodPut, "/api/v1/plugin/CasE2EDemo/action/config", map[string]any{
		"enabled":     true,
		"admin_field": "stale-via-action",
	}, map[string]string{
		"If-Match":        `"cfg-rev-1"`,
		"X-API-KEY":       "should-not-leak-to-plugin",
		"X-Forwarded-For": "10.0.0.9",
	})
	if actStaleResp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("过期 If-Match 调用 /action/config 期望 412，实际 status=%d body=%s", actStaleResp.StatusCode, string(actStaleBody))
	}
	if actStaleResp.Header.Get("ETag") != `"cfg-rev-3"` || actStaleResp.Header.Get("X-Config-Revision") != "3" {
		t.Fatalf("412 /action/config 响应头未透传最新 ETag/X-Config-Revision: ETag=%q rev=%q",
			actStaleResp.Header.Get("ETag"), actStaleResp.Header.Get("X-Config-Revision"))
	}
	var actStalePayload map[string]any
	if err := json.Unmarshal(actStaleBody, &actStalePayload); err != nil {
		t.Fatal(err)
	}
	if actStalePayload["leaked_api_key"] != "" || actStalePayload["leaked_xff"] != "" {
		t.Fatalf("/action/config 不得向插件透传 X-API-KEY 或 X-Forwarded-For: %+v", actStalePayload)
	}

	actOkResp, actOkBody := doReq(http.MethodPut, "/api/v1/plugin/CasE2EDemo/action/config", map[string]any{
		"enabled":      true,
		"admin_field":  "updated-via-action-v4",
		"plugin_field": "merged-by-plugin",
	}, map[string]string{
		"If-Match":        `"cfg-rev-3"`,
		"X-API-KEY":       "should-not-leak-to-plugin",
		"X-Forwarded-For": "10.0.0.9",
	})
	if actOkResp.StatusCode != http.StatusOK {
		t.Fatalf("匹配 If-Match 调用 /action/config 失败: status=%d body=%s", actOkResp.StatusCode, string(actOkBody))
	}
	if actOkResp.Header.Get("ETag") != `"cfg-rev-4"` || actOkResp.Header.Get("X-Config-Revision") != "4" {
		t.Fatalf("成功 /action/config 响应头期望 rev=4: ETag=%q rev=%q",
			actOkResp.Header.Get("ETag"), actOkResp.Header.Get("X-Config-Revision"))
	}
	var actOkPayload map[string]any
	if err := json.Unmarshal(actOkBody, &actOkPayload); err != nil {
		t.Fatal(err)
	}
	if actOkPayload["leaked_api_key"] != "" || actOkPayload["leaked_xff"] != "" {
		t.Fatalf("/action/config 成功路径不得透传敏感头: %+v", actOkPayload)
	}

	// 9. 校验 OpenAPI 文档已记录 GET/PUT /api/v1/plugin/{id} 的 CAS 头与 412 响应
	rawDoc, err := json.Marshal(srv.buildOpenAPISpec("test"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawDoc, &doc); err != nil {
		t.Fatal(err)
	}
	paths, _ := doc["paths"].(map[string]any)
	pluginPath, _ := paths["/api/v1/plugin/{id}"].(map[string]any)
	putOp, _ := pluginPath["put"].(map[string]any)
	putResponses, _ := putOp["responses"].(map[string]any)
	if _, has412 := putResponses["412"]; !has412 {
		t.Fatalf("OpenAPI PUT /api/v1/plugin/{id} 缺少 412 响应文档: %+v", putResponses)
	}
	putParamsRaw, _ := json.Marshal(putOp["parameters"])
	if !strings.Contains(string(putParamsRaw), "If-Match") || !strings.Contains(string(putParamsRaw), "X-Config-Revision") {
		t.Fatalf("OpenAPI PUT /api/v1/plugin/{id} 缺少 If-Match / X-Config-Revision 参数声明: %s", string(putParamsRaw))
	}
	getOp, _ := pluginPath["get"].(map[string]any)
	getDesc, _ := getOp["description"].(string)
	if !strings.Contains(getDesc, "X-Config-Revision") || !strings.Contains(getDesc, "ETag") {
		t.Fatalf("OpenAPI GET /api/v1/plugin/{id} 缺少 revision/ETag 说明: %q", getDesc)
	}
}
