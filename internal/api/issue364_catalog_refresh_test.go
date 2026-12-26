package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue364_PluginRegistriesCatalogRefreshQueryParam(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3809,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue364_secret_key_001",
		ResourceSecretKey:                "issue364_res_secret_001",
		APIToken:                         "issue364_api_token_001",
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
	defer logMgr.Close(context.Background())

	bus := eventbus.New(32)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 2)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	platKey := runtime.GOOS + "/" + runtime.GOARCH
	shaV1 := strings.Repeat("a", 64)
	shaV2 := strings.Repeat("b", 64)
	shaV3 := strings.Repeat("c", 64)

	type catalogVersionState struct {
		ver string
		sha string
	}

	var (
		mu             sync.Mutex
		upstreamStage  atomic.Int32 // 1 -> v1.0.2, 2 -> v1.0.3, 3 -> v1.0.4
		alphaEdgeStage = int32(1)
		betaEdgeStage  = int32(1)
		lastHeaders    = map[string]http.Header{}
	)
	upstreamStage.Store(1)

	stateFor := func(stage int32) catalogVersionState {
		switch stage {
		case 3:
			return catalogVersionState{ver: "1.0.4", sha: shaV3}
		case 2:
			return catalogVersionState{ver: "1.0.3", sha: shaV2}
		default:
			return catalogVersionState{ver: "1.0.2", sha: shaV1}
		}
	}

	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noCache := strings.EqualFold(r.Header.Get("Cache-Control"), "no-cache") &&
			strings.EqualFold(r.Header.Get("Pragma"), "no-cache")

		mu.Lock()
		lastHeaders[r.URL.Path] = r.Header.Clone()
		curUp := upstreamStage.Load()
		switch r.URL.Path {
		case "/alpha/registry.json":
			if noCache {
				alphaEdgeStage = curUp
			}
			st := stateFor(alphaEdgeStage)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.RegistryIndex{
				SchemaVersion: 1,
				Name:          "Alpha Custom Source",
				Plugins: []pluginsdk.RegistryPlugin{
					{
						ID:         "AlphaPlugin",
						Name:       "Alpha 插件",
						Version:    st.ver,
						APIVersion: pluginsdk.CurrentAPIVersion,
						Runtime:    pluginsdk.RuntimeBinary,
						Artifacts: map[string]pluginsdk.RegistryArtifact{
							platKey: {URL: "https://example.invalid/alpha-" + st.ver + ".tar.gz", SHA256: st.sha},
						},
					},
				},
			})
			return
		case "/beta/registry.json":
			if noCache {
				betaEdgeStage = curUp
			}
			st := stateFor(betaEdgeStage)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.RegistryIndex{
				SchemaVersion: 1,
				Name:          "Beta Custom Source",
				Plugins: []pluginsdk.RegistryPlugin{
					{
						ID:         "BetaPlugin",
						Name:       "Beta 插件",
						Version:    st.ver,
						APIVersion: pluginsdk.CurrentAPIVersion,
						Runtime:    pluginsdk.RuntimeBinary,
						Artifacts: map[string]pluginsdk.RegistryArtifact{
							platKey: {URL: "https://example.invalid/beta-" + st.ver + ".tar.gz", SHA256: st.sha},
						},
					},
				},
			})
			return
		default:
			mu.Unlock()
			http.NotFound(w, r)
		}
	}))
	defer regSrv.Close()

	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                pluginsDir,
		ConfigDir:                 tmpDir,
		CoreVersion:               "v2.0.0-go",
		Superuser:                 boot.Superuser,
		ProxySignSecret:           []byte(boot.ResourceSecretKey),
		OfficialRegistryURL:       regSrv.URL + "/missing-official.json",
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer pluginMgr.Shutdown(context.Background())

	if _, err := pluginMgr.AddRegistry(ctx, pluginhost.RegistrySource{
		ID:      "custom-alpha",
		Name:    "Alpha 源",
		URL:     regSrv.URL + "/alpha/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginMgr.AddRegistry(ctx, pluginhost.RegistrySource{
		ID:      "custom-beta",
		Name:    "Beta 源",
		URL:     regSrv.URL + "/beta/registry.json",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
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
	adminJWT, err := authSvc.CreateToken(
		adminUser.ID,
		adminUser.Name,
		adminUser.IsSuperuser,
		2,
		auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword),
		time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	type catalogEnvelope struct {
		Success bool                       `json:"success"`
		Data    pluginhost.CatalogResponse `json:"data"`
	}

	callCatalog := func(rawQuery string) (*httptest.ResponseRecorder, catalogEnvelope) {
		t.Helper()
		target := "/api/v1/plugin/registries/catalog"
		if rawQuery != "" {
			target += "?" + rawQuery
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		var env catalogEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode catalog response failed: %v body=%s", err, rec.Body.String())
		}
		if !env.Success {
			t.Fatalf("expected success=true for %s", target)
		}
		return rec, env
	}

	findItem := func(items []pluginhost.CatalogPluginItem, id string) (pluginhost.CatalogPluginItem, bool) {
		for _, it := range items {
			if it.ID == id {
				return it, true
			}
		}
		return pluginhost.CatalogPluginItem{}, false
	}

	// 1. 初始拉取返回 v1.0.2，且响应附带 Cache-Control: no-store
	recInit, envInit := callCatalog("")
	if cc := recInit.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected response Cache-Control=no-store, got %q", cc)
	}
	if p, ok := findItem(envInit.Data.Plugins, "AlphaPlugin"); !ok || p.Version != "1.0.2" || p.Artifacts[platKey].SHA256 != shaV1 {
		t.Fatalf("unexpected initial AlphaPlugin: %+v", p)
	}

	// 2. 上游升级到 v1.0.3；不带 refresh / refresh=false / refresh=0 均保持原有缓存行为且不发防缓存请求头
	upstreamStage.Store(2)
	for _, q := range []string{"", "refresh=false", "refresh=0", "refresh=FALSE"} {
		_, env := callCatalog(q)
		if p, ok := findItem(env.Data.Plugins, "AlphaPlugin"); !ok || p.Version != "1.0.2" || p.Artifacts[platKey].SHA256 != shaV1 {
			t.Fatalf("query=%q 不应触发强制刷新，期望 v1.0.2，实际 %+v", q, p)
		}
		mu.Lock()
		hdr := lastHeaders["/alpha/registry.json"]
		mu.Unlock()
		if hdr.Get("Cache-Control") != "" || hdr.Get("Pragma") != "" {
			t.Fatalf("query=%q 不应发送防缓存请求头，实际 Cache-Control=%q Pragma=%q", q, hdr.Get("Cache-Control"), hdr.Get("Pragma"))
		}
	}

	// 3. refresh=true（兼容大小写与首尾空白）触发强制刷新，返回最新 v1.0.3 / shaV2，并写回缓存使后续普通请求也看到 v1.0.3
	_, envRefreshTrue := callCatalog("refresh=%20True%20")
	if p, ok := findItem(envRefreshTrue.Data.Plugins, "AlphaPlugin"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaV2 {
		t.Fatalf("refresh=True 应返回最新 AlphaPlugin v1.0.3/%s，实际 %+v", shaV2, p)
	}
	if p, ok := findItem(envRefreshTrue.Data.Plugins, "BetaPlugin"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaV2 {
		t.Fatalf("refresh=True 应返回最新 BetaPlugin v1.0.3/%s，实际 %+v", shaV2, p)
	}
	mu.Lock()
	alphaHdr := lastHeaders["/alpha/registry.json"]
	betaHdr := lastHeaders["/beta/registry.json"]
	mu.Unlock()
	if alphaHdr.Get("Cache-Control") != "no-cache" || alphaHdr.Get("Pragma") != "no-cache" {
		t.Fatalf("refresh=True 未向 alpha 源发送防缓存头: %+v", alphaHdr)
	}
	if betaHdr.Get("Cache-Control") != "no-cache" || betaHdr.Get("Pragma") != "no-cache" {
		t.Fatalf("refresh=True 未向 beta 源发送防缓存头: %+v", betaHdr)
	}

	// 刷新后普通请求也看到新版本
	_, envNormalAfter := callCatalog("")
	if p, ok := findItem(envNormalAfter.Data.Plugins, "AlphaPlugin"); !ok || p.Version != "1.0.3" || p.Artifacts[platKey].SHA256 != shaV2 {
		t.Fatalf("刷新后普通请求应返回最新 v1.0.3/%s，实际 %+v", shaV2, p)
	}

	// 4. 上游再升级到 v1.0.4；验证 refresh=1 与 registry_id 组合调用（含大小写与空白兼容）
	upstreamStage.Store(3)
	_, envCombo := callCatalog("refresh=%201%20&registry_id=CUSTOM-ALPHA")
	if len(envCombo.Data.Plugins) != 1 {
		t.Fatalf("registry_id=CUSTOM-ALPHA 应仅返回 1 个插件，实际 %d: %+v", len(envCombo.Data.Plugins), envCombo.Data.Plugins)
	}
	got := envCombo.Data.Plugins[0]
	if got.ID != "AlphaPlugin" || got.RegistryID != "custom-alpha" || got.Version != "1.0.4" || got.Artifacts[platKey].SHA256 != shaV3 {
		t.Fatalf("refresh=1&registry_id=CUSTOM-ALPHA 期望 AlphaPlugin v1.0.4/%s，实际 %+v", shaV3, got)
	}
	if _, hasBeta := findItem(envCombo.Data.Plugins, "BetaPlugin"); hasBeta {
		t.Fatalf("registry_id=CUSTOM-ALPHA 不应混入 BetaPlugin")
	}

	// 验证 refresh=true&registry_id=custom-beta 组合过滤准确
	_, envComboBeta := callCatalog("refresh=true&registry_id=custom-beta")
	if len(envComboBeta.Data.Plugins) != 1 || envComboBeta.Data.Plugins[0].ID != "BetaPlugin" || envComboBeta.Data.Plugins[0].Version != "1.0.4" {
		t.Fatalf("refresh=true&registry_id=custom-beta 过滤结果异常: %+v", envComboBeta.Data.Plugins)
	}
}
