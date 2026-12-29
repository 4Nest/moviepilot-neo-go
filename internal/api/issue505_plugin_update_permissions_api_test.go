package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue505_PluginUpdatePermissionsAPI(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3802,
		ConfigDir:                tmpDir,
		LogDir:                   filepath.Join(tmpDir, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmpDir, "user.db"),
		DBWALEnable:              true,
		SecretKey:                "issue505_secret_key_001",
		ResourceSecretKey:        "issue505_res_secret_001",
		APIToken:                 "issue505_api_token",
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
	defer logMgr.Close(context.Background())

	bus := eventbus.New(16)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 2)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	// 预装 v1.0.0（仅声明并授权 kv:read 与 metadata:read）
	hyruleDir := filepath.Join(pluginsDir, "HyruleStarter")
	_ = os.MkdirAll(hyruleDir, 0o755)
	builtBin := filepath.Join(hyruleDir, "hyrule-starter")
	_ = buildHyruleStarterBinaryForTest(t, builtBin)

	v100Manifest := `api_version: 1
id: HyruleStarter
name: 海拉鲁字幕工坊
version: 1.0.0
runtime: binary
binary: ./hyrule-starter
storage_namespace: HyruleStarter
permissions:
  - kv:read
  - metadata:read
`
	if err := os.WriteFile(filepath.Join(hyruleDir, "manifest.yaml"), []byte(v100Manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = database.SetConfig(ctx, "PluginGrants:HyruleStarter", map[string]any{
		"plugin_id":  "HyruleStarter",
		"version":    "1.0.0",
		"granted":    []string{pluginsdk.PermKVRead, pluginsdk.PermMetadataRead},
		"granted_by": "admin",
	})

	// 构造 v1.1.0 升级包（新增 net:fetch）
	v110Manifest := strings.Replace(v100Manifest, "version: 1.0.0", "version: 1.1.0", 1) + "  - net:fetch\n"
	tar110Bytes := makePluginTarGzForTest(t, v110Manifest, builtBin, "hyrule-starter")
	tar110Path := filepath.Join(tmpDir, "hyrule-1.1.0.tar.gz")
	if err := os.WriteFile(tar110Path, tar110Bytes, 0o644); err != nil {
		t.Fatal(err)
	}
	sha110, err := pluginhost.ComputeFileSHA256(tar110Path)
	if err != nil {
		t.Fatal(err)
	}

	var catalogOmitNetFetch bool
	var regSrv *httptest.Server
	regSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			catPerms := []string{pluginsdk.PermKVRead, pluginsdk.PermMetadataRead, pluginsdk.PermNetFetch}
			if catalogOmitNetFetch {
				catPerms = []string{pluginsdk.PermKVRead, pluginsdk.PermMetadataRead}
			}
			idx := pluginsdk.RegistryIndex{
				SchemaVersion: 1,
				Name:          "Issue505 Test Registry",
				Plugins: []pluginsdk.RegistryPlugin{
					{
						ID:             "HyruleStarter",
						Name:           "海拉鲁字幕工坊",
						Version:        "1.1.0",
						APIVersion:     1,
						Runtime:        "binary",
						MinCoreVersion: "1.0.15",
						Permissions:    catPerms,
						Artifacts: map[string]pluginsdk.RegistryArtifact{
							runtime.GOOS + "/" + runtime.GOARCH: {
								URL:    regSrv.URL + "/hyrule-1.1.0.tar.gz",
								SHA256: sha110,
								Size:   int64(len(tar110Bytes)),
							},
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(idx)
		case "/hyrule-1.1.0.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tar110Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer regSrv.Close()

	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		DB:   database,
		Logs: logMgr,
		Bus:  bus,
	})
	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:          pluginsDir,
		ConfigDir:           tmpDir,
		CoreVersion:         "v1.0.16",
		Superuser:           boot.Superuser,
		ProxySignSecret:     []byte(boot.ResourceSecretKey),
		OfficialRegistryURL: regSrv.URL + "/missing-official.json",
		HTTPClient:          regSrv.Client(),
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer pluginMgr.Shutdown(context.Background())
	if err := pluginMgr.StartAll(ctx); err != nil {
		t.Fatalf("启动预装插件失败: %v", err)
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
	adminJWT, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, adminUser.IsSuperuser, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// 添加测试插件源
	addReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/registries", bytes.NewBufferString(`{"id":"issue505-src","name":"测试源","url":"`+regSrv.URL+`/registry.json"}`))
	addReq.Header.Set("Authorization", "Bearer "+adminJWT)
	addRec := httptest.NewRecorder()
	handler.ServeHTTP(addRec, addReq)
	if addRec.Code != http.StatusOK {
		t.Fatalf("添加插件源失败: %d %s", addRec.Code, addRec.Body.String())
	}

	// 1. Catalog 必须直接透传 added_permissions=["net:fetch"] 与 added_risks 中文描述
	catReq := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/registries/catalog?registry_id=issue505-src", nil)
	catReq.Header.Set("Authorization", "Bearer "+adminJWT)
	catRec := httptest.NewRecorder()
	handler.ServeHTTP(catRec, catReq)
	if catRec.Code != http.StatusOK {
		t.Fatalf("获取目录失败: %d %s", catRec.Code, catRec.Body.String())
	}
	var catBody struct {
		Success bool                       `json:"success"`
		Data    pluginhost.CatalogResponse `json:"data"`
	}
	if err := json.Unmarshal(catRec.Body.Bytes(), &catBody); err != nil {
		t.Fatalf("解析目录 JSON 失败: %v", err)
	}
	if len(catBody.Data.Plugins) != 1 {
		t.Fatalf("期望 1 条目录项，实际 %d", len(catBody.Data.Plugins))
	}
	item := catBody.Data.Plugins[0]
	if !item.Upgradable || len(item.AddedPermissions) != 1 || item.AddedPermissions[0] != pluginsdk.PermNetFetch {
		t.Fatalf("目录项未透传新增权限 net:fetch: %+v", item)
	}
	if len(item.AddedRisks) != 1 || item.AddedRisks[0].Label != "外发公网 HTTP 请求" {
		t.Fatalf("目录项 added_risks 中文标签不符: %+v", item.AddedRisks)
	}

	// 2. 提交未声明权限（storage:move）时必须返回 400 拒绝
	badInstallReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/install", bytes.NewBufferString(`{"registry_id":"issue505-src","plugin_id":"HyruleStarter","confirmed_permissions":["kv:read","metadata:read","storage:move"]}`))
	badInstallReq.Header.Set("Authorization", "Bearer "+adminJWT)
	badInstallRec := httptest.NewRecorder()
	handler.ServeHTTP(badInstallRec, badInstallReq)
	if badInstallRec.Code != http.StatusBadRequest {
		t.Fatalf("提交未声明权限应返回 400，实际 %d body=%s", badInstallRec.Code, badInstallRec.Body.String())
	}

	// 3. 仅更新暂不授权新增权限（allow_partial_grants=true）
	partialReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/install", bytes.NewBufferString(`{"registry_id":"issue505-src","plugin_id":"HyruleStarter","confirmed_permissions":["kv:read","metadata:read"],"allow_partial_grants":true}`))
	partialReq.Header.Set("Authorization", "Bearer "+adminJWT)
	partialRec := httptest.NewRecorder()
	handler.ServeHTTP(partialRec, partialReq)
	if partialRec.Code != http.StatusOK {
		t.Fatalf("仅更新暂不授权应返回 200，实际 %d body=%s", partialRec.Code, partialRec.Body.String())
	}
	if !strings.Contains(partialRec.Body.String(), `"grant_status":"pending_grant"`) || !strings.Contains(partialRec.Body.String(), `"pending_permissions":["net:fetch"]`) {
		t.Fatalf("仅更新暂不授权后应为 pending_grant 且待授权 net:fetch: %s", partialRec.Body.String())
	}

	// 4. 确认授予新增权限 net:fetch 并安装/更新 -> grant_status=granted
	fullReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/install", bytes.NewBufferString(`{"registry_id":"issue505-src","plugin_id":"HyruleStarter","confirmed_permissions":["kv:read","metadata:read","net:fetch"]}`))
	fullReq.Header.Set("Authorization", "Bearer "+adminJWT)
	fullRec := httptest.NewRecorder()
	handler.ServeHTTP(fullRec, fullReq)
	if fullRec.Code != http.StatusOK {
		t.Fatalf("确认新增权限更新应返回 200，实际 %d body=%s", fullRec.Code, fullRec.Body.String())
	}
	if !strings.Contains(fullRec.Body.String(), `"grant_status":"granted"`) {
		t.Fatalf("确认新增权限更新后应为 granted: %s", fullRec.Body.String())
	}

	// 5. 目录索引滞后（不含 net:fetch）但真实归档声明 net:fetch：
	//    提交 ["kv:read","metadata:read","net:fetch"] 应返回 200 并授权成功；提交未声明权限 downloader:write 仍返回 400
	catalogOmitNetFetch = true
	staleBadReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/install", bytes.NewBufferString(`{"registry_id":"issue505-src","plugin_id":"HyruleStarter","confirmed_permissions":["kv:read","metadata:read","net:fetch","downloader:write"]}`))
	staleBadReq.Header.Set("Authorization", "Bearer "+adminJWT)
	staleBadRec := httptest.NewRecorder()
	handler.ServeHTTP(staleBadRec, staleBadReq)
	if staleBadRec.Code != http.StatusBadRequest {
		t.Fatalf("滞后目录场景下提交真实包未声明的 downloader:write 应返回 400，实际 %d body=%s", staleBadRec.Code, staleBadRec.Body.String())
	}

	staleOKReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/install", bytes.NewBufferString(`{"registry_id":"issue505-src","plugin_id":"HyruleStarter","confirmed_permissions":["kv:read","metadata:read","net:fetch"]}`))
	staleOKReq.Header.Set("Authorization", "Bearer "+adminJWT)
	staleOKRec := httptest.NewRecorder()
	handler.ServeHTTP(staleOKRec, staleOKReq)
	if staleOKRec.Code != http.StatusOK || !strings.Contains(staleOKRec.Body.String(), `"grant_status":"granted"`) {
		t.Fatalf("滞后目录场景下提交真实包声明的 net:fetch 应返回 200 且 granted，实际 %d body=%s", staleOKRec.Code, staleOKRec.Body.String())
	}
}
