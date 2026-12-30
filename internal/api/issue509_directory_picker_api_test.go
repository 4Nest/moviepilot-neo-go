package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

type issue509APILogRecord struct {
	scope  string
	level  string
	msg    string
	fields map[string]any
}

type issue509APICaptureLogSink struct {
	mu      sync.Mutex
	records []issue509APILogRecord
}

func (s *issue509APICaptureLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	s.records = append(s.records, issue509APILogRecord{
		scope:  scope,
		level:  level,
		msg:    msg,
		fields: cp,
	})
}

func (s *issue509APICaptureLogSink) snapshot() []issue509APILogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]issue509APILogRecord(nil), s.records...)
}

func TestIssue509_DirectoryPickerHTTPRoutesAuthPolicyAndAudit(t *testing.T) {
	ctx := context.Background()

	// 在 /tmp 下创建测试基目录（避开 macOS /var/folders 敏感前缀）
	fsBase, err := os.MkdirTemp("/tmp", "mp-issue509-api-*")
	if err != nil {
		t.Fatalf("create temp dir under /tmp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fsBase) })

	cfgDir := filepath.Join(fsBase, "config")
	pluginsDir := filepath.Join(cfgDir, "plugins")
	mediaRoot := filepath.Join(fsBase, "media")
	mediaSub := filepath.Join(mediaRoot, "anime")
	dlRoot := filepath.Join(fsBase, "downloads")
	dlSub := filepath.Join(dlRoot, "seed")
	disabledDLRoot := filepath.Join(fsBase, "disabled_downloads")
	outsideDir := filepath.Join(fsBase, "outside")
	for _, d := range []string{cfgDir, pluginsDir, mediaSub, dlSub, disabledDLRoot, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3812,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue509_secret_key",
		ResourceSecretKey:                "issue509_res_secret_key",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(32)
	t.Cleanup(func() { bus.Close() })
	lru := cache.NewShardedLRU(128, 4)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	pwHash, _ := auth.HashPassword("User@2026!")
	_, _ = database.CreateUser(ctx, &db.User{Name: "alice", HashedPassword: pwHash, IsActive: true, IsSuperuser: false})

	auditSink := &issue509APICaptureLogSink{}
	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		Config:           cfgMgr,
		DB:               database,
		Logs:             logMgr,
		Bus:              bus,
		PluginsDir:       pluginsDir,
		StreamSignSecret: boot.ResourceSecretKey,
	})
	caps.LogSink = auditSink

	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                pluginsDir,
		ConfigDir:                 cfgDir,
		AllowLocalRegistryForTest: true,
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pluginMgr.Shutdown(context.Background()) })

	srv := api.NewServer(api.Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         lru,
		Bus:           bus,
		Auth:          authSvc,
		PluginHost:    pluginMgr,
		PluginManager: pluginMgr,
	})
	handler := srv.Handler()

	adminU, _ := database.GetUserByName(ctx, "admin")
	aliceU, _ := database.GetUserByName(ctx, "alice")
	adminFP := auth.ComputePasswordFingerprint(boot.SecretKey, adminU.HashedPassword)
	aliceFP := auth.ComputePasswordFingerprint(boot.SecretKey, aliceU.HashedPassword)
	adminJWT, _ := authSvc.CreateToken(adminU.ID, adminU.Name, adminU.IsSuperuser, 2, auth.PurposeAuthentication, adminFP, 60*time.Minute)
	userJWT, _ := authSvc.CreateToken(aliceU.ID, aliceU.Name, aliceU.IsSuperuser, 2, auth.PurposeAuthentication, aliceFP, 60*time.Minute)

	// 配置宿主 Directories 与下载器（含已启用与已禁用下载器，验证仅放行已启用下载器根）
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "媒体库",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    mediaRoot,
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Downloaders", []map[string]any{
		{
			"name":    "qb-main",
			"type":    "qbittorrent",
			"enabled": true,
			"config": map[string]any{
				"save_path": dlRoot,
			},
		},
		{
			"name":    "qb-disabled",
			"type":    "qbittorrent",
			"enabled": false,
			"config": map[string]any{
				"save_path": disabledDLRoot,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 准备两个插件：HardDiskGuard（声明并授权 storage:read）与 NoStoragePlug（未声明 storage:read）
	writePlug := func(id, permsYAML string) {
		pdir := filepath.Join(pluginsDir, id)
		if err := os.MkdirAll(pdir, 0o755); err != nil {
			t.Fatal(err)
		}
		manifest := "api_version: 1\nruntime: binary\nid: " + id + "\nname: " + id + "\nversion: 0.4.0\nbinary: bin/p\npermissions:\n" + permsYAML
		if err := os.WriteFile(filepath.Join(pdir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePlug("HardDiskGuard", "  - ui:esm\n  - storage:read\n")
	writePlug("NoStoragePlug", "  - ui:esm\n")

	if _, err := pluginMgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginMgr.UpdatePluginGrants(ctx, "HardDiskGuard", []string{"ui:esm", "storage:read"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginMgr.UpdatePluginGrants(ctx, "NoStoragePlug", []string{"ui:esm"}, "admin"); err != nil {
		t.Fatal(err)
	}

	// 1. 匿名用户访问必须返回 401；普通成员必须返回 403
	rrAnon := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/list", "", "", `{"plugin_id":"HardDiskGuard","storage":"local","scope":"configured_roots","path":"/"}`)
	if rrAnon.Code != http.StatusUnauthorized {
		t.Fatalf("匿名请求 directory-picker/list 应返回 401，实际 %d", rrAnon.Code)
	}
	rrMember := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/list", userJWT, "", `{"plugin_id":"HardDiskGuard","storage":"local","scope":"configured_roots","path":"/"}`)
	if rrMember.Code != http.StatusForbidden {
		t.Fatalf("普通成员请求 directory-picker/list 应返回 403，实际 %d", rrMember.Code)
	}

	// 2. 插件缺 storage:read 权限 -> 返回 403 auth
	rrNoPerm := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/list", adminJWT, "", `{"plugin_id":"NoStoragePlug","storage":"local","scope":"configured_roots","path":"/"}`)
	if rrNoPerm.Code != http.StatusForbidden || rrNoPerm.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonAuth {
		t.Fatalf("缺 storage:read 应返回 403 auth，实际 code=%d reason=%q body=%s", rrNoPerm.Code, rrNoPerm.Header().Get(pluginsdk.HeaderHostRejectReason), rrNoPerm.Body.String())
	}

	// 3. 非法 scope=host_local -> 返回 403 policy
	rrBadScope := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/list", adminJWT, "", `{"plugin_id":"HardDiskGuard","storage":"local","scope":"host_local","path":"/"}`)
	if rrBadScope.Code != http.StatusForbidden || rrBadScope.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
		t.Fatalf("scope=host_local 应返回 403 policy，实际 code=%d reason=%q body=%s", rrBadScope.Code, rrBadScope.Header().Get(pluginsdk.HeaderHostRejectReason), rrBadScope.Body.String())
	}

	// 4. 白名单外路径、已禁用下载器根、敏感路径与 .. 穿越 -> 返回 403 policy
	for _, badPath := range []string{outsideDir, disabledDLRoot, "/etc", cfgDir, mediaRoot + "/../outside"} {
		body, _ := json.Marshal(map[string]any{
			"plugin_id": "HardDiskGuard",
			"storage":   "local",
			"scope":     "configured_roots",
			"path":      badPath,
		})
		rrList := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/list", adminJWT, "", string(body))
		if rrList.Code != http.StatusForbidden || rrList.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("list 越界路径 %q 应返回 403 policy，实际 code=%d body=%s", badPath, rrList.Code, rrList.Body.String())
		}
		rrConfirm := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/confirm", adminJWT, "", string(body))
		if rrConfirm.Code != http.StatusForbidden || rrConfirm.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("confirm 越界路径 %q 应返回 403 policy，实际 code=%d body=%s", badPath, rrConfirm.Code, rrConfirm.Body.String())
		}
	}

	// 5. 虚拟根视图（path="/"）同时包含配置目录根与已启用下载器根，不含禁用下载器根
	rrRoots := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/list", adminJWT, "", `{"plugin_id":"HardDiskGuard","storage":"local","scope":"configured_roots","path":"/"}`)
	if rrRoots.Code != http.StatusOK {
		t.Fatalf("list virtual root 期望 200，实际 %d body=%s", rrRoots.Code, rrRoots.Body.String())
	}
	var rootResp struct {
		Success bool `json:"success"`
		Data    struct {
			Roots []struct {
				Path string `json:"path"`
			} `json:"roots"`
			Entries []struct {
				Path string `json:"path"`
			} `json:"entries"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrRoots.Body.Bytes(), &rootResp); err != nil {
		t.Fatalf("decode rootResp: %v", err)
	}
	entryPaths := make([]string, 0, len(rootResp.Data.Entries))
	for _, e := range rootResp.Data.Entries {
		entryPaths = append(entryPaths, e.Path)
	}
	if !slices.Contains(entryPaths, mediaRoot) || !slices.Contains(entryPaths, dlRoot) {
		t.Fatalf("虚拟根列表应包含 mediaRoot(%s) 与 dlRoot(%s)，实际: %v", mediaRoot, dlRoot, entryPaths)
	}
	if slices.Contains(entryPaths, disabledDLRoot) {
		t.Fatalf("虚拟根列表不应包含已禁用下载器根(%s): %v", disabledDLRoot, entryPaths)
	}

	// 6. 确认下载器子目录 -> 返回 200 与规范化路径，且写入脱敏审计日志（不含 JWT）
	confirmBody, _ := json.Marshal(map[string]any{
		"plugin_id": "HardDiskGuard",
		"storage":   "local",
		"scope":     "configured_roots",
		"path":      dlSub,
	})
	rrConfirm := doReqG3(t, handler, http.MethodPost, "/api/v1/plugin/directory-picker/confirm", adminJWT, "", string(confirmBody))
	if rrConfirm.Code != http.StatusOK {
		t.Fatalf("confirm dlSub 期望 200，实际 %d body=%s", rrConfirm.Code, rrConfirm.Body.String())
	}
	var confirmResp struct {
		Success bool `json:"success"`
		Data    struct {
			Storage string `json:"storage"`
			Path    string `json:"path"`
			Scope   string `json:"scope"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrConfirm.Body.Bytes(), &confirmResp); err != nil {
		t.Fatalf("decode confirmResp: %v", err)
	}
	if !confirmResp.Success || confirmResp.Data.Storage != "local" || confirmResp.Data.Path != dlSub || confirmResp.Data.Scope != "configured_roots" {
		t.Fatalf("unexpected confirmResp: %+v", confirmResp)
	}
	if strings.Contains(rrConfirm.Body.String(), adminJWT) {
		t.Fatalf("directory-picker 响应绝不允许包含 JWT")
	}

	foundConfirmAudit := false
	for _, rec := range auditSink.snapshot() {
		raw, _ := json.Marshal(rec.fields)
		if strings.Contains(string(raw), adminJWT) {
			t.Fatalf("审计日志绝不允许包含 JWT: %s", string(raw))
		}
		if rec.fields["event"] == "plugin.bridge.pick_directory" &&
			rec.fields["outcome"] == "confirmed" &&
			rec.fields["plugin_id"] == "HardDiskGuard" &&
			rec.fields["storage"] == "local" &&
			rec.fields["path"] == dlSub &&
			rec.fields["scope"] == "configured_roots" &&
			rec.fields["actor"] == "admin" {
			foundConfirmAudit = true
		}
	}
	if !foundConfirmAudit {
		t.Fatalf("未找到期望的脱敏确认审计日志，records=%+v", auditSink.snapshot())
	}

	// 7. 确认宿主能力位清单包含 ui.directory_picker.v1
	if !slices.Contains(pluginMgr.HostFeatures(), pluginsdk.HostFeatureUIDirectoryPicker) {
		t.Fatalf("HostFeatures 缺少 %s", pluginsdk.HostFeatureUIDirectoryPicker)
	}
}
