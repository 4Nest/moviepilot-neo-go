package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue509StubDownloaderRoots struct {
	roots []string
}

func (s *issue509StubDownloaderRoots) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return nil, nil
}

func (s *issue509StubDownloaderRoots) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return false, "", nil
}

func (s *issue509StubDownloaderRoots) ListDownloaderLocalRoots(context.Context) ([]string, error) {
	return append([]string(nil), s.roots...), nil
}

type issue509StubCloudStorage struct {
	dirs map[string][]pluginsdk.StorageEntry
}

func (s *issue509StubCloudStorage) ListFiles(_ context.Context, storage, dirPath string) ([]pluginsdk.StorageEntry, error) {
	if storage != "u115" {
		return nil, errors.New("unsupported stub storage")
	}
	entries, ok := s.dirs[dirPath]
	if !ok {
		return nil, ErrStorageNotFound
	}
	return entries, nil
}

func (s *issue509StubCloudStorage) OpenRead(context.Context, StorageReadRequest) (*StorageReadResult, error) {
	return nil, errors.New("not implemented")
}

func (s *issue509StubCloudStorage) WriteFile(context.Context, StorageWriteFileRequest, io.Reader) (*pluginsdk.StorageWriteResponse, error) {
	return nil, errors.New("not implemented")
}

func newIssue509ManagerWithPlugin(
	t *testing.T,
	cfgDir string,
	caps Capabilities,
	pluginID string,
	declaredPerms []string,
	grantedPerms []string,
) (*Manager, string) {
	t.Helper()
	mgr, err := NewManager(Config{
		ConfigDir:  cfgDir,
		PluginsDir: filepath.Join(cfgDir, "plugins"),
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          pluginID,
			Name:        pluginID,
			Version:     "0.4.0",
			Permissions: declaredPerms,
		},
		grants: &PluginGrantRecord{
			PluginID: pluginID,
			Granted:  grantedPerms,
		},
		state:   StateRunning,
		enabled: true,
	}
	token := "tok-issue509-" + pluginID
	mgr.mu.Lock()
	mgr.plugins[strings.ToLower(pluginID)] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()
	return mgr, token
}

func TestIssue509_CapabilityAdvertisedInHostFeaturesAndEndpoint(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mgr, token := newIssue509ManagerWithPlugin(
		t,
		cfgDir,
		Capabilities{},
		"HardDiskGuard",
		[]string{pluginsdk.PermStorageRead},
		[]string{pluginsdk.PermStorageRead},
	)

	if pluginsdk.HostFeatureUIDirectoryPicker != "ui.directory_picker.v1" {
		t.Fatalf("HostFeatureUIDirectoryPicker = %q, want ui.directory_picker.v1", pluginsdk.HostFeatureUIDirectoryPicker)
	}
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureUIDirectoryPicker) {
		t.Fatalf("HostFeatures 缺少 %s: %v", pluginsdk.HostFeatureUIDirectoryPicker, mgr.HostFeatures())
	}

	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	mgr.buildHostBridgeHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/host/v1/capabilities status=%d body=%s", rec.Code, rec.Body.String())
	}
	var capsResp pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &capsResp); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	if !capsResp.HasFeature(pluginsdk.HostFeatureUIDirectoryPicker) {
		t.Fatalf("/host/v1/capabilities 缺少 %s: %v", pluginsdk.HostFeatureUIDirectoryPicker, capsResp.Features)
	}
}

func TestIssue509_DirectoryPickerPermissionScopeAllowlistAndAudit(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	mediaRoot := filepath.Join(base, "media", "movies")
	mediaSub := filepath.Join(mediaRoot, "4K")
	dlRoot := filepath.Join(base, "downloads", "qb")
	dlSub := filepath.Join(dlRoot, "pt-seed")
	outsideDir := filepath.Join(base, "outside")
	sshDir := filepath.Join(mediaRoot, ".ssh")

	for _, d := range []string{cfgDir, mediaSub, dlSub, outsideDir, sshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// 普通文件（禁止作为目录选中）
	sampleFile := filepath.Join(mediaRoot, "movie.mkv")
	mustWriteIssue510File(t, sampleFile, []byte("video"))
	// 逃逸到白名单外的符号链接
	escapeLink := filepath.Join(mediaRoot, "escape-outside")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink outside: %v", err)
	}

	auditSink := &captureAuditLogSink{}
	caps := Capabilities{
		LogSink: auditSink,
		Directories: &phase2StubDirectoryGW{
			dirs: []pluginsdk.DirectoryMapping{
				{Name: "电影库", Storage: "local", LibraryStorage: "local", LibraryPath: mediaRoot},
				{Name: "非法根", Storage: "local", DownloadPath: "/"},
				{Name: "非法系统目录", Storage: "local", DownloadPath: "/etc"},
			},
		},
		Downloader: &issue509StubDownloaderRoots{
			roots: []string{dlRoot},
		},
	}

	ctx := context.Background()

	// 1. 权限拒绝：未声明 storage:read
	mgrUndeclared, _ := newIssue509ManagerWithPlugin(t, cfgDir, caps, "NoPermPlug", []string{pluginsdk.PermUIESM}, []string{pluginsdk.PermUIESM})
	if _, err := mgrUndeclared.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
		PluginID: "NoPermPlug",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/",
	}, "admin"); !errors.Is(err, ErrDirectoryPickerPermissionDenied) {
		t.Fatalf("未声明 storage:read 应返回 ErrDirectoryPickerPermissionDenied，实际: %v", err)
	}

	// 2. 权限拒绝：已声明但未获用户授权 storage:read
	mgrUngranted, _ := newIssue509ManagerWithPlugin(t, cfgDir, caps, "PendingPermPlug", []string{pluginsdk.PermUIESM, pluginsdk.PermStorageRead}, []string{pluginsdk.PermUIESM})
	if _, err := mgrUngranted.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
		PluginID: "PendingPermPlug",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/",
	}, "admin"); !errors.Is(err, ErrDirectoryPickerPermissionDenied) {
		t.Fatalf("未获授 storage:read 应返回 ErrDirectoryPickerPermissionDenied，实际: %v", err)
	}
	if _, err := mgrUngranted.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
		PluginID: "PendingPermPlug",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     mediaSub,
	}, "admin"); !errors.Is(err, ErrDirectoryPickerPermissionDenied) {
		t.Fatalf("未获授 storage:read confirm 应返回 ErrDirectoryPickerPermissionDenied，实际: %v", err)
	}

	// 3. 已获授 storage:read 的插件主流程与全边界验证
	mgr, _ := newIssue509ManagerWithPlugin(
		t,
		cfgDir,
		caps,
		"HardDiskGuard",
		[]string{pluginsdk.PermUIESM, pluginsdk.PermStorageRead},
		[]string{pluginsdk.PermUIESM, pluginsdk.PermStorageRead},
	)

	// 3a. 严禁开放 host_local 与任意未支持 scope
	for _, badScope := range []string{"host_local", "all", "admin_full"} {
		if _, err := mgr.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
			PluginID: "HardDiskGuard",
			Storage:  "local",
			Scope:    badScope,
			Path:     "/",
		}, "admin"); !errors.Is(err, ErrDirectoryPickerPolicyDenied) {
			t.Fatalf("list scope=%q 应返回 ErrDirectoryPickerPolicyDenied，实际: %v", badScope, err)
		}
		if _, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
			PluginID: "HardDiskGuard",
			Storage:  "local",
			Scope:    badScope,
			Path:     mediaSub,
		}, "admin"); !errors.Is(err, ErrDirectoryPickerPolicyDenied) {
			t.Fatalf("confirm scope=%q 应返回 ErrDirectoryPickerPolicyDenied，实际: %v", badScope, err)
		}
	}

	// 3b. 虚拟根视图（path="/"）仅返回已授权配置根 + 已启用下载器根，不包含 "/" 或 "/etc"
	rootRes, err := mgr.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
		PluginID: "HardDiskGuard",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/",
	}, "admin")
	if err != nil {
		t.Fatalf("list virtual root failed: %v", err)
	}
	gotRootPaths := make([]string, 0, len(rootRes.Entries))
	for _, e := range rootRes.Entries {
		gotRootPaths = append(gotRootPaths, e.Path)
	}
	if !slices.Contains(gotRootPaths, mediaRoot) || !slices.Contains(gotRootPaths, dlRoot) {
		t.Fatalf("虚拟根列表应同时包含配置目录根(%s)与已启用下载器根(%s)，实际: %v", mediaRoot, dlRoot, gotRootPaths)
	}
	if slices.Contains(gotRootPaths, "/") || slices.Contains(gotRootPaths, "/etc") || slices.Contains(gotRootPaths, outsideDir) {
		t.Fatalf("虚拟根列表泄露了非法路径: %v", gotRootPaths)
	}

	// 3c. 列举配置目录根：仅返回普通安全子目录（过滤普通文件、.ssh 与指向白名单外的符号链接）
	mediaList, err := mgr.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
		PluginID: "HardDiskGuard",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     mediaRoot,
	}, "admin")
	if err != nil {
		t.Fatalf("list mediaRoot failed: %v", err)
	}
	if len(mediaList.Entries) != 1 || mediaList.Entries[0].Path != mediaSub {
		t.Fatalf("mediaRoot 应仅返回安全子目录 %s，实际: %+v", mediaSub, mediaList.Entries)
	}

	// 3d. 拦截白名单外路径、敏感目录、.. 穿越、符号链接逃逸、根目录 "/" 与普通文件
	forbiddenPaths := []string{
		outsideDir,
		filepath.Join(outsideDir, "nonexistent"),
		"/etc",
		cfgDir,
		sshDir,
		mediaRoot + "/../outside",
		escapeLink,
	}
	for _, fp := range forbiddenPaths {
		if _, err := mgr.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
			PluginID: "HardDiskGuard",
			Storage:  "local",
			Scope:    DirectoryPickerScopeConfiguredRoots,
			Path:     fp,
		}, "admin"); !errors.Is(err, ErrDirectoryPickerPolicyDenied) {
			t.Fatalf("list 越界/敏感路径 %q 应返回 ErrDirectoryPickerPolicyDenied，实际: %v", fp, err)
		}
		if _, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
			PluginID: "HardDiskGuard",
			Storage:  "local",
			Scope:    DirectoryPickerScopeConfiguredRoots,
			Path:     fp,
		}, "admin"); !errors.Is(err, ErrDirectoryPickerPolicyDenied) {
			t.Fatalf("confirm 越界/敏感路径 %q 应返回 ErrDirectoryPickerPolicyDenied，实际: %v", fp, err)
		}
	}
	if _, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
		PluginID: "HardDiskGuard",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/",
	}, "admin"); !errors.Is(err, ErrDirectoryPickerPolicyDenied) {
		t.Fatalf("confirm 根目录 '/' 必须被策略拒绝，实际: %v", err)
	}
	if _, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
		PluginID: "HardDiskGuard",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     sampleFile,
	}, "admin"); !errors.Is(err, ErrDirectoryPickerBadRequest) {
		t.Fatalf("confirm 普通文件应返回 ErrDirectoryPickerBadRequest，实际: %v", err)
	}

	// 3e. 正常确认配置目录子目录与下载器本地保存根子目录，并校验脱敏结构化审计日志
	confirmedMedia, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
		PluginID: "HardDiskGuard",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     mediaSub,
	}, "admin")
	if err != nil {
		t.Fatalf("confirm mediaSub failed: %v", err)
	}
	if confirmedMedia.Storage != "local" || confirmedMedia.Path != mediaSub || confirmedMedia.Scope != DirectoryPickerScopeConfiguredRoots {
		t.Fatalf("unexpected confirmedMedia: %+v", confirmedMedia)
	}

	confirmedDL, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
		PluginID: "HardDiskGuard",
		Storage:  "local",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     dlSub,
	}, "admin")
	if err != nil {
		t.Fatalf("confirm dlSub failed: %v", err)
	}
	if confirmedDL.Storage != "local" || confirmedDL.Path != dlSub {
		t.Fatalf("unexpected confirmedDL: %+v", confirmedDL)
	}

	// 验证结构化脱敏审计日志包含 plugin_id/storage/path/scope/outcome 且不含任何 JWT/token 凭据
	entries := auditSink.snapshot()
	foundMediaConfirm := false
	foundDLConfirm := false
	foundScopeDenied := false
	for _, entry := range entries {
		if entry.fields["event"] != "plugin.bridge.pick_directory" {
			continue
		}
		rawBytes, _ := json.Marshal(entry.fields)
		if strings.Contains(strings.ToLower(string(rawBytes)), "bearer ") || strings.Contains(string(rawBytes), "tok-issue509") {
			t.Fatalf("审计日志泄露凭据: %s", string(rawBytes))
		}
		if entry.fields["outcome"] == "confirmed" &&
			entry.fields["plugin_id"] == "HardDiskGuard" &&
			entry.fields["storage"] == "local" &&
			entry.fields["scope"] == DirectoryPickerScopeConfiguredRoots {
			if entry.fields["path"] == mediaSub {
				foundMediaConfirm = true
			}
			if entry.fields["path"] == dlSub {
				foundDLConfirm = true
			}
		}
		if entry.fields["outcome"] == "denied" && entry.fields["reason"] == "unsupported_scope" {
			foundScopeDenied = true
		}
	}
	if !foundMediaConfirm || !foundDLConfirm || !foundScopeDenied {
		t.Fatalf("结构化审计日志缺失: media=%v dl=%v scopeDenied=%v total=%d", foundMediaConfirm, foundDLConfirm, foundScopeDenied, len(entries))
	}
}

func TestIssue509_DirectoryPickerCloudConfiguredRootsBoundary(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	caps := Capabilities{
		Directories: &phase2StubDirectoryGW{
			dirs: []pluginsdk.DirectoryMapping{
				{Name: "115电影", Storage: "u115", LibraryStorage: "u115", LibraryPath: "/Media/Movies"},
			},
		},
		Storage: &issue509StubCloudStorage{
			dirs: map[string][]pluginsdk.StorageEntry{
				"/Media/Movies": {
					{Name: "4K", Path: "/Media/Movies/4K", IsDir: true, Storage: "u115", FileID: "cid-4k"},
					{Name: "video.mkv", Path: "/Media/Movies/video.mkv", IsDir: false, Storage: "u115"},
				},
				"/Media/Movies/4K": {},
			},
		},
	}
	mgr, _ := newIssue509ManagerWithPlugin(
		t,
		cfgDir,
		caps,
		"CloudPlug",
		[]string{pluginsdk.PermStorageRead},
		[]string{pluginsdk.PermStorageRead},
	)
	ctx := context.Background()

	// 允许访问配置云盘根及子目录
	res, err := mgr.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
		PluginID: "CloudPlug",
		Storage:  "u115",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/Media/Movies",
	}, "admin")
	if err != nil {
		t.Fatalf("list u115 root failed: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Path != "/Media/Movies/4K" {
		t.Fatalf("expected only dir /Media/Movies/4K, got %+v", res.Entries)
	}

	// 拒绝白名单外云盘路径
	if _, err := mgr.ListPluginPickerDirectories(ctx, PluginDirectoryPickerListRequest{
		PluginID: "CloudPlug",
		Storage:  "u115",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/Private/Vault",
	}, "admin"); !errors.Is(err, ErrDirectoryPickerPolicyDenied) {
		t.Fatalf("白名单外云盘路径应返回 ErrDirectoryPickerPolicyDenied，实际: %v", err)
	}

	// 确认合法云盘子目录
	confirmed, err := mgr.ConfirmPluginPickedDirectory(ctx, PluginDirectoryPickerConfirmRequest{
		PluginID: "CloudPlug",
		Storage:  "u115",
		Scope:    DirectoryPickerScopeConfiguredRoots,
		Path:     "/Media/Movies/4K",
	}, "admin")
	if err != nil {
		t.Fatalf("confirm u115 subdir failed: %v", err)
	}
	if confirmed.Storage != "u115" || confirmed.Path != "/Media/Movies/4K" {
		t.Fatalf("unexpected cloud confirm: %+v", confirmed)
	}
}
