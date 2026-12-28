package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestPluginDiscoveryDiagnosticsHTTPAPIContract(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 准备合法 Neo-Go 插件与不兼容插件目录
	validDir := filepath.Join(pluginsDir, "HealthyDemo")
	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatal(err)
	}
	validManifest := "api_version: 1\nruntime: binary\nid: HealthyDemo\nname: Healthy Demo\nversion: 1.0.0\nbinary: ./demo-bin\n"
	if err := os.WriteFile(filepath.Join(validDir, "manifest.yaml"), []byte(validManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	incompatDir := filepath.Join(pluginsDir, "ExternalV2Plug")
	if err := os.MkdirAll(incompatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	incompatManifest := `{"id":"external_v2","api_version":2,"entrypoint":"app.py","frontend_module":"web/index.js"}`
	if err := os.WriteFile(filepath.Join(incompatDir, "manifest.json"), []byte(incompatManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	missingDir := filepath.Join(pluginsDir, "EmptyPlugDir")
	if err := os.MkdirAll(missingDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. 初始化最小化 Server + Auth + PluginManager
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3808,
		ConfigDir:                tmpDir,
		LogDir:                   filepath.Join(tmpDir, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmpDir, "user.db"),
		DBWALEnable:              true,
		SecretKey:                "diag_api_test_secret_key",
		ResourceSecretKey:        "diag_api_test_res_secret",
		APIToken:                 "diag_api_token_test",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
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
	lru := cache.NewShardedLRU(64, 2)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	pwHash, err := auth.HashPassword("Member@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "member",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}

	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
		Superuser:  boot.Superuser,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer pluginMgr.Shutdown(ctx)

	if _, err := pluginMgr.Discover(ctx); err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}

	srv := api.NewServer(api.Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         lru,
		Bus:           bus,
		Auth:          authSvc,
		PluginManager: pluginMgr,
		PluginHost:    pluginMgr,
	})
	handler := srv.Handler()

	adminUser, _ := database.GetUserByName(ctx, "admin")
	memberUser, _ := database.GetUserByName(ctx, "member")
	adminJWT, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, true, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	memberJWT, err := authSvc.CreateToken(memberUser.ID, memberUser.Name, false, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, memberUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	doGET := func(path, jwt string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if jwt != "" {
			req.Header.Set("Authorization", "Bearer "+jwt)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	assertNoAbsPath := func(body string) {
		t.Helper()
		for _, p := range []string{tmpDir, pluginsDir} {
			if strings.Contains(body, p) {
				t.Fatalf("HTTP 响应泄露宿主机路径 %q: %s", p, body)
			}
			if realP, e := filepath.EvalSymlinks(p); e == nil && strings.Contains(body, realP) {
				t.Fatalf("HTTP 响应泄露宿主机真实路径 %q: %s", realP, body)
			}
		}
	}

	// 3. 鉴权校验：匿名 401，普通用户 403
	if rr := doGET("/api/v1/plugin/diagnostics", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("匿名请求 /api/v1/plugin/diagnostics 期望 401，实际 %d", rr.Code)
	}
	if rr := doGET("/api/v1/plugin/diagnostics", memberJWT); rr.Code != http.StatusForbidden {
		t.Fatalf("普通用户请求 /api/v1/plugin/diagnostics 期望 403，实际 %d", rr.Code)
	}

	// 4. 默认 GET /api/v1/plugin/installed 必须保持纯 JSON 数组契约 + 告警计数头
	rrList := doGET("/api/v1/plugin/installed", adminJWT)
	if rrList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plugin/installed 失败: %d %s", rrList.Code, rrList.Body.String())
	}
	if gotHdr := rrList.Header().Get("X-Plugin-Discovery-Warnings"); gotHdr != "2" {
		t.Fatalf("期望 X-Plugin-Discovery-Warnings=2，实际 %q", gotHdr)
	}
	var installedArr []pluginhost.PluginDetail
	if err := json.Unmarshal(rrList.Body.Bytes(), &installedArr); err != nil {
		t.Fatalf("默认 /api/v1/plugin/installed 必须返回 JSON 数组: %v, body=%s", err, rrList.Body.String())
	}
	if len(installedArr) != 1 || installedArr[0].ID != "HealthyDemo" {
		t.Fatalf("期望仅返回 HealthyDemo，实际: %+v", installedArr)
	}
	assertNoAbsPath(rrList.Body.String())

	// 5. GET /api/v1/plugin?include_diagnostics=true 返回向后兼容可选诊断结构
	rrWithDiag := doGET("/api/v1/plugin?include_diagnostics=true", adminJWT)
	if rrWithDiag.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plugin?include_diagnostics=true 失败: %d", rrWithDiag.Code)
	}
	assertNoAbsPath(rrWithDiag.Body.String())
	var listEnvelope struct {
		Plugins     []pluginhost.PluginDetail        `json:"plugins"`
		Diagnostics []pluginhost.DiscoveryDiagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(rrWithDiag.Body.Bytes(), &listEnvelope); err != nil {
		t.Fatalf("解析 include_diagnostics 响应失败: %v", err)
	}
	if len(listEnvelope.Plugins) != 1 || len(listEnvelope.Diagnostics) != 2 {
		t.Fatalf("期望 1 个合法插件 + 2 条诊断，实际 plugins=%d diagnostics=%+v", len(listEnvelope.Plugins), listEnvelope.Diagnostics)
	}

	// 6. GET /api/v1/plugin/diagnostics 返回标准诊断响应且不含宿主机路径
	rrDiag := doGET("/api/v1/plugin/diagnostics", adminJWT)
	if rrDiag.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plugin/diagnostics 失败: %d %s", rrDiag.Code, rrDiag.Body.String())
	}
	assertNoAbsPath(rrDiag.Body.String())
	var diagResp struct {
		Success bool `json:"success"`
		Data    struct {
			Diagnostics []pluginhost.DiscoveryDiagnostic `json:"diagnostics"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrDiag.Body.Bytes(), &diagResp); err != nil {
		t.Fatalf("解析 /api/v1/plugin/diagnostics 响应失败: %v", err)
	}
	if !diagResp.Success || len(diagResp.Data.Diagnostics) != 2 {
		t.Fatalf("期望 success=true 且 2 条诊断，实际: %+v", diagResp)
	}

	// 7. GET /api/v1/system/moduletest/pluginhost 复用既有诊断机制暴露不兼容目录计数与诊断条目
	rrMod := doGET("/api/v1/system/moduletest/pluginhost", adminJWT)
	if rrMod.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system/moduletest/pluginhost 失败: %d %s", rrMod.Code, rrMod.Body.String())
	}
	assertNoAbsPath(rrMod.Body.String())
	var modResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			OK      bool `json:"ok"`
			Details struct {
				Total             int                              `json:"total"`
				IncompatibleCount int                              `json:"incompatible_count"`
				Diagnostics       []pluginhost.DiscoveryDiagnostic `json:"diagnostics"`
			} `json:"details"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrMod.Body.Bytes(), &modResp); err != nil {
		t.Fatalf("解析 moduletest 响应失败: %v", err)
	}
	if !modResp.Success || !modResp.Data.OK || modResp.Data.Details.IncompatibleCount != 2 || len(modResp.Data.Details.Diagnostics) != 2 {
		t.Fatalf("moduletest/pluginhost 诊断字段不匹配: %+v", modResp)
	}

	// 8. 移除不兼容与空目录后，经 ?refresh=true 刷新即清空旧诊断
	_ = os.RemoveAll(incompatDir)
	_ = os.RemoveAll(missingDir)
	rrRefresh := doGET("/api/v1/plugin/diagnostics?refresh=true", adminJWT)
	if rrRefresh.Code != http.StatusOK {
		t.Fatalf("refresh 诊断接口失败: %d", rrRefresh.Code)
	}
	var diagAfter struct {
		Success bool `json:"success"`
		Data    struct {
			Diagnostics []pluginhost.DiscoveryDiagnostic `json:"diagnostics"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrRefresh.Body.Bytes(), &diagAfter); err != nil {
		t.Fatal(err)
	}
	if len(diagAfter.Data.Diagnostics) != 0 {
		t.Fatalf("清理不兼容目录后诊断应清空，实际: %+v", diagAfter.Data.Diagnostics)
	}
	// 无诊断时，默认列表不再附带告警头，且 include_diagnostics=true 的 diagnostics 被 omitempty 省略
	rrListClean := doGET("/api/v1/plugin/installed", adminJWT)
	if gotHdr := rrListClean.Header().Get("X-Plugin-Discovery-Warnings"); gotHdr != "" {
		t.Fatalf("无诊断时不应返回 X-Plugin-Discovery-Warnings，实际 %q", gotHdr)
	}
	rrEnvClean := doGET("/api/v1/plugin?include_diagnostics=true", adminJWT)
	var rawClean map[string]any
	if err := json.Unmarshal(rrEnvClean.Body.Bytes(), &rawClean); err != nil {
		t.Fatal(err)
	}
	if _, exists := rawClean["diagnostics"]; exists {
		t.Fatalf("无诊断时 diagnostics 应通过 omitempty 省略，实际: %s", rrEnvClean.Body.String())
	}
}
