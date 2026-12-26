package pluginhost

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
	"gopkg.in/yaml.v3"
)

func batch4CWriteManifestOnly(t *testing.T, dir string, m pluginsdk.Manifest) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if m.APIVersion == 0 {
		m.APIVersion = pluginsdk.CurrentAPIVersion
	}
	if m.Runtime == "" {
		m.Runtime = pluginsdk.RuntimeBinary
	}
	if m.Name == "" {
		m.Name = m.ID
	}
	if m.Binary == "" {
		m.Binary = "uniplugin"
	}
	raw, err := yaml.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func batch4CSetupTokenPlugin(t *testing.T, mgr *Manager, id, token string, perms []string) {
	t.Helper()
	ctx := context.Background()
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	mp := mgr.findPlugin(id)
	if mp == nil {
		t.Fatalf("plugin %s not discovered", id)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, id, perms, "admin"); err != nil {
		t.Fatalf("UpdatePluginGrants: %v", err)
	}
	mgr.registerPluginToken(mp, token)
}

func batch4CBridgeCall(mgr *Manager, token, method, path string, body []byte) (int, map[string]any) {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mgr.buildHostBridgeHandler().ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func batch4CBuildDummyPluginBinary(t *testing.T, pluginID, goSrc string) string {
	t.Helper()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	srcDir := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mainFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainFile, []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(binDir, pluginID)
	cmd := exec.Command("go", "build", "-o", binPath, mainFile)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build plugin binary failed: %v\n%s", err, string(out))
	}
	return binPath
}

func batch4CWritePluginDir(t *testing.T, pluginsDir, pluginID, binSrcPath, manifestYAML string) string {
	t.Helper()
	pDir := filepath.Join(pluginsDir, pluginID)
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rawBin, err := os.ReadFile(binSrcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, pluginID), rawBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return pDir
}

func batch4CCreateArchive(t *testing.T, pluginID, binPath, manifestYAML string) string {
	t.Helper()
	archPath := filepath.Join(t.TempDir(), pluginID+".tar.gz")
	f, err := os.Create(archPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "manifest.yaml",
		Mode: 0o644,
		Size: int64(len(manifestYAML)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(manifestYAML)); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: pluginID,
		Mode: 0o755,
		Size: int64(len(binBytes)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return archPath
}

type batch4CDBLocalUsers struct{ database *db.DB }

func (w batch4CDBLocalUsers) ListMPUsers(ctx context.Context) ([]pluginsdk.MPUserSummary, error) {
	users, err := w.database.ListAllUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.MPUserSummary, 0, len(users))
	for _, u := range users {
		out = append(out, pluginsdk.MPUserSummary{ID: u.ID, Name: u.Name, IsActive: u.IsActive, IsSuperuser: u.IsSuperuser})
	}
	return out, nil
}

func (w batch4CDBLocalUsers) SetMPUserStatus(ctx context.Context, username string, isActive bool) error {
	if err := w.database.SetNonSuperuserActive(ctx, username, isActive); err != nil {
		if errors.Is(err, db.ErrSuperuserProtected) {
			return ErrSuperuserProtected
		}
		return err
	}
	return nil
}

func (w batch4CDBLocalUsers) RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error {
	if err := w.database.UpdateUserNameCascade(ctx, oldUsername, newUsername); err != nil {
		if errors.Is(err, db.ErrSuperuserProtected) {
			return ErrSuperuserProtected
		}
		return err
	}
	return nil
}

func (w batch4CDBLocalUsers) DeleteMPUser(ctx context.Context, username string) error {
	return w.database.DeleteUserByName(ctx, username)
}

// H20-R10-01: user:write 插件禁止停用、改名或删除任何 is_superuser=true 的超级管理员账号（含非默认超管）。
func TestBatch4C_R10_01_UserWriteProtectsAllSuperusers(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "test.db")})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	if _, err := database.CreateUser(ctx, &db.User{Name: "admin", IsActive: true, IsSuperuser: true}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{Name: "secadmin", IsActive: true, IsSuperuser: true}); err != nil {
		t.Fatalf("create secadmin: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{Name: "alice", IsActive: true, IsSuperuser: false}); err != nil {
		t.Fatalf("create alice: %v", err)
	}

	pluginsDir := filepath.Join(tmp, "plugins")
	batch4CWriteManifestOnly(t, filepath.Join(pluginsDir, "UserMgrPlug"), pluginsdk.Manifest{
		ID:          "UserMgrPlug",
		Version:     "1.0.0",
		Permissions: []string{pluginsdk.PermUserWrite},
	})
	mgr, err := NewManager(Config{
		PluginsDir:  pluginsDir,
		ConfigDir:   tmp,
		Superuser:   "admin",
		CoreVersion: "1.0.0",
	}, Capabilities{LocalUsers: batch4CDBLocalUsers{database: database}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	batch4CSetupTokenPlugin(t, mgr, "UserMgrPlug", "b4c-user-token", []string{pluginsdk.PermUserWrite})

	// 1. 默认超管与非默认超管均被桥层 403 拦截（status / rename / delete）
	for _, target := range []string{"admin", "secadmin", " SecAdmin "} {
		code, _ := batch4CBridgeCall(mgr, "b4c-user-token", http.MethodPost, "/host/v1/users/status", []byte(`{"username":"`+target+`","is_active":false}`))
		if code != http.StatusForbidden {
			t.Fatalf("status on superuser %q expected 403, got %d", target, code)
		}
		codeDel, _ := batch4CBridgeCall(mgr, "b4c-user-token", http.MethodPost, "/host/v1/users/delete", []byte(`{"username":"`+target+`"}`))
		if codeDel != http.StatusForbidden {
			t.Fatalf("delete on superuser %q expected 403, got %d", target, codeDel)
		}
	}
	codeRenameOld, _ := batch4CBridgeCall(mgr, "b4c-user-token", http.MethodPost, "/host/v1/users/rename", []byte(`{"old_username":"secadmin","new_username":"secadmin_renamed"}`))
	if codeRenameOld != http.StatusForbidden {
		t.Fatalf("rename superuser expected 403, got %d", codeRenameOld)
	}
	codeRenameNew, _ := batch4CBridgeCall(mgr, "b4c-user-token", http.MethodPost, "/host/v1/users/rename", []byte(`{"old_username":"alice","new_username":"secadmin"}`))
	if codeRenameNew != http.StatusForbidden {
		t.Fatalf("rename into superuser expected 403, got %d", codeRenameNew)
	}

	// 验证 secadmin 在 DB 中完全未受影响
	secAdmin, err := database.GetUserByName(ctx, "secadmin")
	if err != nil || secAdmin == nil || !secAdmin.IsActive || !secAdmin.IsSuperuser {
		t.Fatalf("secadmin must remain active superuser, got user=%+v err=%v", secAdmin, err)
	}

	// 2. 非超管普通用户 alice 仍可正常停用与改名
	codeAliceStatus, _ := batch4CBridgeCall(mgr, "b4c-user-token", http.MethodPost, "/host/v1/users/status", []byte(`{"username":"alice","is_active":false}`))
	if codeAliceStatus != http.StatusOK {
		t.Fatalf("status on normal user alice expected 200, got %d", codeAliceStatus)
	}
	alice, err := database.GetUserByName(ctx, "alice")
	if err != nil || alice == nil || alice.IsActive {
		t.Fatalf("expected alice disabled, got user=%+v err=%v", alice, err)
	}
	codeAliceRename, _ := batch4CBridgeCall(mgr, "b4c-user-token", http.MethodPost, "/host/v1/users/rename", []byte(`{"old_username":"alice","new_username":"alice_v2"}`))
	if codeAliceRename != http.StatusOK {
		t.Fatalf("rename on normal user alice expected 200, got %d", codeAliceRename)
	}
	if renamed, err := database.GetUserByName(ctx, "alice_v2"); err != nil || renamed == nil {
		t.Fatalf("expected alice_v2 in db, got user=%+v err=%v", renamed, err)
	}
}

// H20-R10-02: /host/v1/events/emit 严格执行命名空间隔离与受控事件白名单，防止绕过 notify:send 伪造宿主事件或触发任意工作流。
func TestBatch4C_R10_02_EventEmitWhitelistAndNamespaceIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	pluginsDir := filepath.Join(tmp, "plugins")
	batch4CWriteManifestOnly(t, filepath.Join(pluginsDir, "EventPlug"), pluginsdk.Manifest{
		ID:          "EventPlug",
		Version:     "1.0.0",
		Permissions: []string{pluginsdk.PermEventEmit},
	})
	batch4CWriteManifestOnly(t, filepath.Join(pluginsDir, "SubEventPlug"), pluginsdk.Manifest{
		ID:          "SubEventPlug",
		Version:     "1.0.0",
		Permissions: []string{pluginsdk.PermEventEmit, pluginsdk.PermSubscribeWrite},
	})

	bus := eventbus.New(64)
	defer bus.Close()
	mgr, err := NewManager(Config{
		PluginsDir:  pluginsDir,
		ConfigDir:   tmp,
		Superuser:   "admin",
		CoreVersion: "1.0.0",
	}, Capabilities{Events: bus})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	batch4CSetupTokenPlugin(t, mgr, "EventPlug", "b4c-event-only", []string{pluginsdk.PermEventEmit})
	batch4CSetupTokenPlugin(t, mgr, "SubEventPlug", "b4c-event-sub", []string{pluginsdk.PermEventEmit, pluginsdk.PermSubscribeWrite})

	var forbiddenReceived atomic.Int32
	for _, evType := range []domain.EventType{
		domain.EventDownloadAdded,
		domain.EventSubscribeAdded,
		domain.EventSubscribeComplete,
		domain.EventTransferComplete,
		domain.EventWebhookReceived,
		domain.EventType("ops.admin_workflow_sync"),
		domain.EventType("plugin.otherplug.sync"),
	} {
		unsub := bus.Subscribe(evType, func(_ context.Context, _ domain.Event) {
			forbiddenReceived.Add(1)
		})
		defer unsub()
	}

	// 1. 仅有 event:emit 的插件禁止发布宿主核心事件、任意自定义事件、跨插件事件以及无 subscribe:write 的 subscribe.deleted
	blockedEvents := []string{
		"download.added",
		"subscribe.added",
		"subscribe.complete",
		"subscribe.deleted",
		"transfer.complete",
		"transfer.failed",
		"webhook.received",
		"mediaserver.refresh",
		"cloud.uploaded",
		"site.auth_changed",
		"ops.admin_workflow_sync",
		"plugin.otherplug.sync",
		"plugin.reloaded",
		"plugin.eventplug..bad",
	}
	for _, evName := range blockedEvents {
		code, _ := batch4CBridgeCall(mgr, "b4c-event-only", http.MethodPost, "/host/v1/events/emit", []byte(`{"type":"`+evName+`","payload":{"title":"forged"}}`))
		if code != http.StatusForbidden {
			t.Fatalf("event %q expected 403, got %d", evName, code)
		}
	}
	if forbiddenReceived.Load() != 0 {
		t.Fatalf("expected 0 forbidden events published, got %d", forbiddenReceived.Load())
	}

	// 2. 允许发布本插件命名空间事件 plugin.<id>.*，且载荷经脱敏并强制注入宿主来源标记
	customCh := make(chan map[string]any, 2)
	unsubCustom := bus.Subscribe(domain.EventType("plugin.eventplug.custom_sync"), func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			customCh <- m
		}
	})
	defer unsubCustom()

	codeOK, bodyOK := batch4CBridgeCall(mgr, "b4c-event-only", http.MethodPost, "/host/v1/events/emit", []byte(`{"type":"plugin.EventPlug.custom_sync","payload":{"action":"refresh","api_key":"leaked","_source":"host"}}`))
	if codeOK != http.StatusOK {
		t.Fatalf("own namespace event expected 200, got %d body=%v", codeOK, bodyOK)
	}
	select {
	case got := <-customCh:
		if got["action"] != "refresh" || got["_source"] != "plugin" || got["_plugin_id"] != "EventPlug" {
			t.Fatalf("unexpected sanitized plugin event payload: %v", got)
		}
		if _, hasSecret := got["api_key"]; hasSecret {
			t.Fatalf("sensitive key api_key should be stripped, got %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for plugin.eventplug.custom_sync")
	}

	// 3. 同时具备 event:emit + subscribe:write 的插件允许发布受控事件 subscribe.deleted，且载荷被白名单裁剪
	subDelCh := make(chan map[string]any, 2)
	unsubSubDel := bus.Subscribe(domain.EventSubscribeDeleted, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			subDelCh <- m
		}
	})
	defer unsubSubDel()

	codeSubDel, bodySubDel := batch4CBridgeCall(mgr, "b4c-event-sub", http.MethodPost, "/host/v1/events/emit", []byte(`{"type":"subscribe.deleted","payload":{"subscribe_id":42,"username":"bob","extra_evil":"dropme"}}`))
	if codeSubDel != http.StatusOK {
		t.Fatalf("subscribe.deleted with subscribe:write expected 200, got %d body=%v", codeSubDel, bodySubDel)
	}
	select {
	case got := <-subDelCh:
		if got["subscribe_id"] != int64(42) || got["username"] != "bob" || got["_plugin_id"] != "SubEventPlug" {
			t.Fatalf("unexpected subscribe.deleted payload: %v", got)
		}
		if _, hasExtra := got["extra_evil"]; hasExtra {
			t.Fatalf("unexpected non-whitelisted field in subscribe.deleted payload: %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscribe.deleted")
	}
}

// H20-R10-03: SavePluginConfig 在新配置导致 /_internal/init 崩溃退出时必须回滚旧配置并恢复健康态。
func TestBatch4C_R10_03_SavePluginConfigCrashRollbackAndRecover(t *testing.T) {
	t.Run("mock_runtime_crash_still_rolls_back_config", func(t *testing.T) {
		ctx := context.Background()
		tmpDir := t.TempDir()
		pluginsDir := filepath.Join(tmpDir, "plugins")
		_ = os.MkdirAll(pluginsDir, 0o755)

		mgr, err := NewManager(Config{
			PluginsDir: pluginsDir,
			ConfigDir:  tmpDir,
		}, Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		var mp *managedPlugin
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/_internal/init" {
				mgr.cleanupAfterExit(mp, errors.New("exit status 2"))
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		mp = &managedPlugin{
			manifest: pluginsdk.Manifest{
				APIVersion:       1,
				Runtime:          "binary",
				ID:               "B4CCrashMock",
				StorageNamespace: "B4CCrashMock",
				Name:             "B4CCrashMock",
				Version:          "1.0.0",
			},
			state:       StateRunning,
			enabled:     true,
			wantRunning: true,
			startedAt:   time.Now(),
			runtimeGen:  1,
			runtime: &mockPluginRuntime{
				client: &http.Client{Transport: rewriteHostTransport{target: srv.URL, base: srv.Client().Transport}},
				token:  "tok-b4c-crash",
			},
		}
		mgr.mu.Lock()
		mgr.plugins["B4CCrashMock"] = mp
		mgr.namespaceOwners["b4ccrashmock"] = "B4CCrashMock"
		mgr.mu.Unlock()

		if err := mgr.saveConfig(ctx, "B4CCrashMock", map[string]any{"mode": "safe"}); err != nil {
			t.Fatal(err)
		}
		if err := mgr.SavePluginConfig(ctx, "B4CCrashMock", map[string]any{"mode": "broken"}); err == nil {
			t.Fatal("expected SavePluginConfig to return error on crash")
		}
		stored, err := mgr.GetPluginConfig(ctx, "B4CCrashMock")
		if err != nil {
			t.Fatal(err)
		}
		if stored["mode"] != "safe" {
			t.Fatalf("expected persisted config rolled back to safe, got %v", stored)
		}
	})

	t.Run("real_process_crash_rolls_back_and_recovers_running", func(t *testing.T) {
		pluginSrc := `package main

import (
	"context"
	"os"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type crashOnBadCfgPlugin struct{}

func (p *crashOnBadCfgPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "B4CCrashReal",
		Name:       "B4CCrashReal",
		Version:    "1.0.0",
		Binary:     "B4CCrashReal",
	}
}
func (p *crashOnBadCfgPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	if req.Config != nil {
		if crash, _ := req.Config["crash_on_init"].(bool); crash {
			os.Exit(2)
		}
	}
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}
func (p *crashOnBadCfgPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(map[string]any{"alive": true})
}
func (p *crashOnBadCfgPlugin) Stop(_ context.Context) error { return nil }

func main() {
	if err := pluginsdk.Serve(&crashOnBadCfgPlugin{}); err != nil {
		os.Exit(1)
	}
}
`
		binPath := batch4CBuildDummyPluginBinary(t, "B4CCrashReal", pluginSrc)
		tmpDir := t.TempDir()
		pluginsDir := filepath.Join(tmpDir, "plugins")
		manifestYAML := "api_version: 1\nruntime: binary\nid: B4CCrashReal\nname: B4CCrashReal\nversion: 1.0.0\nbinary: B4CCrashReal\n"
		batch4CWritePluginDir(t, pluginsDir, "B4CCrashReal", binPath, manifestYAML)

		ctx := context.Background()
		mgr, err := NewManager(Config{
			PluginsDir:            pluginsDir,
			ConfigDir:             tmpDir,
			StartTimeout:          8 * time.Second,
			StopTimeout:           2 * time.Second,
			RestartBaseBackoff:    50 * time.Millisecond,
			RestartMaxBackoff:     100 * time.Millisecond,
			MaxConsecutiveCrashes: 2,
		}, Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown(ctx)

		if _, err := mgr.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		if err := mgr.saveConfig(ctx, "B4CCrashReal", map[string]any{"mode": "safe", "crash_on_init": false}); err != nil {
			t.Fatal(err)
		}
		if err := mgr.StartPlugin(ctx, "B4CCrashReal"); err != nil {
			t.Fatalf("StartPlugin failed: %v", err)
		}

		if err := mgr.SavePluginConfig(ctx, "B4CCrashReal", map[string]any{"mode": "broken", "crash_on_init": true}); err == nil {
			t.Fatal("expected SavePluginConfig to fail when plugin exits in Init")
		}

		stored, err := mgr.GetPluginConfig(ctx, "B4CCrashReal")
		if err != nil {
			t.Fatal(err)
		}
		if stored["mode"] != "safe" {
			t.Fatalf("expected persisted config rolled back to safe, got %v", stored)
		}
		det := mgr.GetPluginDetail("B4CCrashReal")
		if det == nil || det.State != StateRunning {
			t.Fatalf("expected plugin recovered to StateRunning after rollback, got %+v", det)
		}
		st, _, _, err := mgr.InvokeAction(ctx, "B4CCrashReal", "/ping", http.MethodGet, nil, nil)
		if err != nil || st != http.StatusOK {
			t.Fatalf("expected recovered plugin to handle actions, st=%d err=%v", st, err)
		}
	})
}

// H20-R10-04: InvokeAuthIntercept / InvokeSubscribeIntercept 前置插件超时不得短路放行后续拒绝插件。
func TestBatch4C_R10_04_InterceptTimeoutContinuesToSubsequentBlockers(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	mgr, err := NewManager(Config{
		PluginsDir:  pluginsDir,
		ConfigDir:   tmpDir,
		HookTimeout: 60 * time.Millisecond,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	var blockerAuthCalls atomic.Int32
	var blockerSubCalls atomic.Int32
	var denyMode atomic.Bool
	denyMode.Store(true)

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
		_, _ = w.Write([]byte(`{"allow":true}`))
	}))
	defer slowSrv.Close()

	blockerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_internal/hook/auth":
			blockerAuthCalls.Add(1)
			if denyMode.Load() {
				_, _ = w.Write([]byte(`{"allow":false,"reason":"denied by blocker"}`))
				return
			}
			_, _ = w.Write([]byte(`{"allow":true}`))
		case "/_internal/hook/subscribe":
			blockerSubCalls.Add(1)
			if denyMode.Load() {
				_, _ = w.Write([]byte(`{"allow":false,"reason":"quota exceeded by blocker"}`))
				return
			}
			_, _ = w.Write([]byte(`{"allow":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer blockerSrv.Close()

	mgr.mu.Lock()
	mgr.plugins["B4CSlowHook"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "B4CSlowHook",
			Name:    "B4CSlowHook",
			Version: "1.0.0",
			Order:   1,
			Hooks:   []string{pluginsdk.HookAuthIntercept, pluginsdk.HookSubscribeIntercept},
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{
			client: &http.Client{Transport: rewriteHostTransport{target: slowSrv.URL, base: slowSrv.Client().Transport}},
			token:  "tok-slow",
		},
	}
	mgr.plugins["B4CBlockerHook"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "B4CBlockerHook",
			Name:    "B4CBlockerHook",
			Version: "1.0.0",
			Order:   2,
			Hooks:   []string{pluginsdk.HookAuthIntercept, pluginsdk.HookSubscribeIntercept},
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{
			client: &http.Client{Transport: rewriteHostTransport{target: blockerSrv.URL, base: blockerSrv.Client().Transport}},
			token:  "tok-blocker",
		},
	}
	mgr.mu.Unlock()

	authDec := mgr.InvokeAuthIntercept(ctx, "bob", false, "198.51.100.2", map[string]any{"channel": "Emby"})
	if authDec.Allow || authDec.PluginID != "B4CBlockerHook" || blockerAuthCalls.Load() != 1 {
		t.Fatalf("expected subsequent auth blocker to deny request after prior timeout, got dec=%+v calls=%d", authDec, blockerAuthCalls.Load())
	}

	subDec := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{"title": "Test"})
	if subDec.Allow || subDec.PluginID != "B4CBlockerHook" || blockerSubCalls.Load() != 1 {
		t.Fatalf("expected subsequent subscribe blocker to deny request after prior timeout, got dec=%+v calls=%d", subDec, blockerSubCalls.Load())
	}

	// 当后续拦截器均放行时，应返回 Allow: true 并保留 TimedOut 标记与首个超时插件 ID
	denyMode.Store(false)
	authAllow := mgr.InvokeAuthIntercept(ctx, "bob", false, "198.51.100.2", nil)
	if !authAllow.Allow || !authAllow.TimedOut || authAllow.PluginID != "B4CSlowHook" {
		t.Fatalf("expected allow with timeout metadata when subsequent plugin allows, got %+v", authAllow)
	}
	subAllow := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{"title": "Test"})
	if !subAllow.Allow || !subAllow.TimedOut || subAllow.PluginID != "B4CSlowHook" {
		t.Fatalf("expected subscribe allow with timeout metadata, got %+v", subAllow)
	}
}

// H20-R10-05: StopPlugin 对已因连崩熔断退出 Watchdog 的插件必须正确复位为 StateStopped。
func TestBatch4C_R10_05_StopPluginResetsCircuitOpenState(t *testing.T) {
	pluginSrc := `package main

import (
	"context"
	"os"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type circuitPlugin struct{}

func (p *circuitPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "B4CCircuit",
		Name:       "B4CCircuit",
		Version:    "1.0.0",
		Binary:     "B4CCircuit",
	}
}
func (p *circuitPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	if _, err := os.Stat("crash.flag"); err == nil {
		os.Exit(3)
	}
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}
func (p *circuitPlugin) HandleAction(_ context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	if req.Action == "/crash" {
		_ = os.WriteFile("crash.flag", []byte("1"), 0o644)
		go func() { os.Exit(3) }()
	}
	return pluginsdk.OK(nil)
}
func (p *circuitPlugin) Stop(_ context.Context) error { return nil }

func main() {
	if err := pluginsdk.Serve(&circuitPlugin{}); err != nil {
		os.Exit(1)
	}
}
`
	binPath := batch4CBuildDummyPluginBinary(t, "B4CCircuit", pluginSrc)
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	manifestYAML := "api_version: 1\nruntime: binary\nid: B4CCircuit\nname: B4CCircuit\nversion: 1.0.0\nbinary: B4CCircuit\n"
	batch4CWritePluginDir(t, pluginsDir, "B4CCircuit", binPath, manifestYAML)

	ctx := context.Background()
	mgr, err := NewManager(Config{
		PluginsDir:            pluginsDir,
		ConfigDir:             tmpDir,
		HealthInterval:        5 * time.Second,
		ResourceCheckInterval: 5 * time.Second,
		RestartBaseBackoff:    30 * time.Millisecond,
		RestartMaxBackoff:     60 * time.Millisecond,
		MaxConsecutiveCrashes: 2,
		StartTimeout:          5 * time.Second,
		StopTimeout:           1 * time.Second,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartPlugin(ctx, "B4CCircuit"); err != nil {
		t.Fatalf("StartPlugin failed: %v", err)
	}
	_, _, _, _ = mgr.InvokeAction(ctx, "B4CCircuit", "/crash", http.MethodPost, nil, nil)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if d := mgr.GetPluginDetail("B4CCircuit"); d != nil && d.State == StateCircuitOpen {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if d := mgr.GetPluginDetail("B4CCircuit"); d == nil || d.State != StateCircuitOpen {
		t.Fatalf("expected StateCircuitOpen, got %+v", d)
	}
	time.Sleep(50 * time.Millisecond)

	if err := mgr.StopPlugin(ctx, "B4CCircuit"); err != nil {
		t.Fatalf("StopPlugin failed: %v", err)
	}
	afterStop := mgr.GetPluginDetail("B4CCircuit")
	if afterStop == nil || afterStop.State != StateStopped || afterStop.LastError != "" {
		t.Fatalf("expected StateStopped with cleared LastError after StopPlugin, got %+v", afterStop)
	}
}

type batch4CFailDeleteAllKV struct {
	failDeleteAll atomic.Bool
}

func (k *batch4CFailDeleteAllKV) GetPluginData(context.Context, string, string) (any, bool, error) {
	return nil, false, nil
}
func (k *batch4CFailDeleteAllKV) SetPluginData(context.Context, string, string, any) error {
	return nil
}
func (k *batch4CFailDeleteAllKV) DeletePluginData(context.Context, string, string) error {
	return nil
}
func (k *batch4CFailDeleteAllKV) DeleteAllPluginData(context.Context, string) error {
	if k.failDeleteAll.Load() {
		return errors.New("simulated kv delete error")
	}
	return nil
}

// H20-R10-06: Uninstall(purgeData=true) 磁盘目录已删但 KV 清理报错时，内存注册表须同步移除，后续重装不再因 ENOENT 永久失败。
func TestBatch4C_R10_06_UninstallPartialPurgeRemovesMemoryAndAllowsReinstall(t *testing.T) {
	pluginSrc := `package main

import (
	"context"
	"os"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type ghostOKPlugin struct{}

func (p *ghostOKPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "B4CGhost",
		Name:       "B4CGhost",
		Version:    "1.0.0",
		Binary:     "B4CGhost",
	}
}
func (p *ghostOKPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}
func (p *ghostOKPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}
func (p *ghostOKPlugin) Stop(_ context.Context) error { return nil }

func main() {
	if err := pluginsdk.Serve(&ghostOKPlugin{}); err != nil {
		os.Exit(1)
	}
}
`
	binPath := batch4CBuildDummyPluginBinary(t, "B4CGhost", pluginSrc)
	manifestYAML := "api_version: 1\nruntime: binary\nid: B4CGhost\nname: B4CGhost\nversion: 1.0.0\nbinary: B4CGhost\n"
	archPath := batch4CCreateArchive(t, "B4CGhost", binPath, manifestYAML)

	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	kv := &batch4CFailDeleteAllKV{}
	kv.failDeleteAll.Store(true)

	ctx := context.Background()
	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    tmpDir,
		StartTimeout: 8 * time.Second,
		StopTimeout:  1 * time.Second,
	}, Capabilities{KV: kv})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.InstallFromArchive(ctx, archPath, "B4CGhost.tar.gz", nil, "admin"); err != nil {
		t.Fatalf("initial install failed: %v", err)
	}

	if _, uninstErr := mgr.Uninstall(ctx, "B4CGhost", true); uninstErr == nil {
		t.Fatal("expected Uninstall to report partial purge error")
	}
	// 按正确顺序清理：KV 清理报错时磁盘目录与内存注册表必须保持一致（不提前删磁盘造出内存幽灵项）
	_, statErr := os.Stat(filepath.Join(pluginsDir, "B4CGhost"))
	inMem := mgr.GetPluginDetail("B4CGhost") != nil
	if (statErr == nil) != inMem {
		t.Fatalf("disk dir existence (%v) and memory registry (%v) diverged after partial purge failure", statErr == nil, inMem)
	}

	// 修复 KV 故障后，直接重新安装绝不报 ENOENT（因为磁盘与内存状态一致），且可正常重新启动
	kv.failDeleteAll.Store(false)
	reDet, reinstallErr := mgr.InstallFromArchive(ctx, archPath, "B4CGhost.tar.gz", nil, "admin")
	if reinstallErr != nil || reDet == nil {
		t.Fatalf("expected reinstall to succeed after partial purge failure, det=%+v err=%v", reDet, reinstallErr)
	}
	// 再测试完整卸载成功后磁盘与内存同时清除
	resClean, errClean := mgr.Uninstall(ctx, "B4CGhost", true)
	if errClean != nil || resClean == nil || !resClean.PurgedData {
		t.Fatalf("expected clean uninstall after recovery, res=%+v err=%v", resClean, errClean)
	}
	if _, statAfter := os.Stat(filepath.Join(pluginsDir, "B4CGhost")); !os.IsNotExist(statAfter) {
		t.Fatalf("expected plugin dir removed on clean uninstall, statErr=%v", statAfter)
	}
	if detail := mgr.GetPluginDetail("B4CGhost"); detail != nil {
		t.Fatalf("expected plugin removed from memory after clean uninstall, got %+v", detail)
	}
}

// H20-R10-09: 升级已被管理员手动停止的插件（oldWasRunning=false）必须保持 StateStopped，不意外拉起进程。
func TestBatch4C_R10_09_UpgradeRespectsStoppedState(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
		CoreVersion:  "1.0.0",
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	v1Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:      "B4CUpStop",
		Name:    "B4CUpStop",
		Version: "1.0.0",
	}, group1TestBehavior{})
	if det, err := mgr.InstallFromArchive(ctx, v1Archive, "v1.tar.gz", nil, "admin"); err != nil || det.State != StateRunning {
		t.Fatalf("install v1 failed: det=%+v err=%v", det, err)
	}
	if err := mgr.StopPlugin(ctx, "B4CUpStop"); err != nil {
		t.Fatalf("StopPlugin failed: %v", err)
	}

	v2Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:      "B4CUpStop",
		Name:    "B4CUpStop",
		Version: "2.0.0",
	}, group1TestBehavior{})
	detAfter, err := mgr.InstallFromArchive(ctx, v2Archive, "v2.tar.gz", nil, "admin")
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	if detAfter == nil || detAfter.Version != "2.0.0" || detAfter.State != StateStopped {
		t.Fatalf("expected stopped plugin to remain stopped at v2.0.0 after upgrade, got %+v", detAfter)
	}

	// 启动 v2.0.0 后再升级到 v3.0.0，运行中的插件升级后应继续保持运行
	if err := mgr.StartPlugin(ctx, "B4CUpStop"); err != nil {
		t.Fatalf("StartPlugin v2 failed: %v", err)
	}
	v3Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:      "B4CUpStop",
		Name:    "B4CUpStop",
		Version: "3.0.0",
	}, group1TestBehavior{})
	detV3, err := mgr.InstallFromArchive(ctx, v3Archive, "v3.tar.gz", nil, "admin")
	if err != nil || detV3 == nil || detV3.Version != "3.0.0" || detV3.State != StateRunning {
		t.Fatalf("expected running plugin to stay running after upgrade to v3.0.0, det=%+v err=%v", detV3, err)
	}
}

// H20-R10-10: Rollback 须尊重停止态不强行拉起，同时将回滚前的当前版本转存备份以支持正向回退。
func TestBatch4C_R10_10_RollbackRespectsStoppedStateAndPreservesCurrentBackup(t *testing.T) {
	ctx := context.Background()
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	mgr, err := NewManager(Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    configDir,
		StartTimeout: 10 * time.Second,
		CoreVersion:  "1.0.0",
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	v1Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:      "B4CRbStop",
		Name:    "B4CRbStop",
		Version: "1.0.0",
	}, group1TestBehavior{})
	v2Archive := buildGroup1PluginArchive(t, pluginsdk.Manifest{
		ID:      "B4CRbStop",
		Name:    "B4CRbStop",
		Version: "2.0.0",
	}, group1TestBehavior{})

	if det, err := mgr.InstallFromArchive(ctx, v1Archive, "v1.tar.gz", nil, "admin"); err != nil || det.State != StateRunning {
		t.Fatalf("install v1 failed: det=%+v err=%v", det, err)
	}
	if det, err := mgr.InstallFromArchive(ctx, v2Archive, "v2.tar.gz", nil, "admin"); err != nil || det.State != StateRunning {
		t.Fatalf("upgrade v2 failed: det=%+v err=%v", det, err)
	}

	if err := mgr.StopPlugin(ctx, "B4CRbStop"); err != nil {
		t.Fatalf("StopPlugin failed: %v", err)
	}
	detRb, err := mgr.Rollback(ctx, "B4CRbStop", "1.0.0")
	if err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}
	if detRb == nil || detRb.Version != "1.0.0" || detRb.State != StateStopped {
		t.Fatalf("expected stopped plugin to remain stopped at v1.0.0 after rollback, got %+v", detRb)
	}

	afterBackups, err := mgr.ListBackups("B4CRbStop")
	if err != nil {
		t.Fatal(err)
	}
	hasV2Backup := false
	for _, b := range afterBackups {
		if b.Version == "2.0.0" {
			hasV2Backup = true
		}
	}
	if !hasV2Backup {
		t.Fatalf("expected previous version 2.0.0 preserved in backups, got %+v", afterBackups)
	}
	v2Dir := filepath.Join(configDir, "plugin_backups", "B4CRbStop", "2.0.0")
	if _, statErr := os.Stat(filepath.Join(v2Dir, "manifest.yaml")); statErr != nil {
		t.Fatalf("expected 2.0.0 backup manifest on disk, statErr=%v", statErr)
	}

	// 可正向切回 2.0.0 且仍尊重停止态
	detFwd, err := mgr.Rollback(ctx, "B4CRbStop", "2.0.0")
	if err != nil || detFwd == nil || detFwd.Version != "2.0.0" || detFwd.State != StateStopped {
		t.Fatalf("expected forward rollback back to 2.0.0 while staying stopped, det=%+v err=%v", detFwd, err)
	}
}
