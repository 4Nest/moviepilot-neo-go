package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDownloaderLocalRootGW struct {
	roots []string
}

func (g *stubDownloaderLocalRootGW) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return nil, nil
}

func (g *stubDownloaderLocalRootGW) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return false, "", nil
}

func (g *stubDownloaderLocalRootGW) ListDownloaderLocalRoots(context.Context) ([]string, error) {
	return append([]string(nil), g.roots...), nil
}

// newStorageMoveTestBaseDir 始终在 /tmp 下创建隔离测试根目录，
// 避免普通 macOS 终端中 TMPDIR=/var/folders/... 命中生产 /var 系统目录保护前缀。
func newStorageMoveTestBaseDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mp-move-469-*")
	if err != nil {
		t.Fatalf("create temp dir under /tmp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func mustWriteMoveFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func assertNoMoveTempArtifacts(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), storageMoveTempPrefix) {
			t.Fatalf("发现未清理的受控临时产物: %s", filepath.Join(dir, e.Name()))
		}
	}
}

func TestIssue469_StorageMovePermissionIsolationAndCapability(t *testing.T) {
	base := newStorageMoveTestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	dlRoot := filepath.Join(base, "downloads")
	monRoot := filepath.Join(base, "upload_monitor")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dlRoot, 0o755)
	_ = os.MkdirAll(monRoot, 0o755)

	srcFile := filepath.Join(dlRoot, "movie.mkv")
	mustWriteMoveFile(t, srcFile, []byte("movie-payload"))

	dirGW := &phase2StubDirectoryGW{
		dirs: []pluginsdk.DirectoryMapping{{
			Name:         "upload-monitor",
			Storage:      "local",
			DownloadPath: monRoot,
			MonitorType:  "monitor",
		}},
	}
	dlGW := &stubDownloaderLocalRootGW{roots: []string{dlRoot}}

	// 1. 未装配任何目录源时不宣告 storage.move.v1；装配目录或下载器本地根后宣告 storage.move.v1
	_, _, bareMgr, _ := startPhase2BridgeTestServer(t, cfgDir, Capabilities{}, nil, nil)
	if slices.Contains(bareMgr.HostFeatures(), pluginsdk.HostFeatureStorageMove) {
		t.Fatalf("未装配目录/下载器根目录来源时不应宣告 %s: %v", pluginsdk.HostFeatureStorageMove, bareMgr.HostFeatures())
	}

	_, _, dlOnlyMgr, _ := startPhase2BridgeTestServer(t, cfgDir, Capabilities{Downloader: dlGW}, nil, nil)
	if !slices.Contains(dlOnlyMgr.HostFeatures(), pluginsdk.HostFeatureStorageMove) {
		t.Fatalf("装配 DownloaderLocalRootProvider 时应宣告 %s: %v", pluginsdk.HostFeatureStorageMove, dlOnlyMgr.HostFeatures())
	}

	// 2. 权限隔离矩阵：无权限 / 仅 storage:write / 仅 storage:delete / write+delete 均 403，且源文件不动
	deniedMatrix := []struct {
		name    string
		declare []string
		grant   []string
	}{
		{"no_perm", nil, nil},
		{"declared_but_ungranted", []string{pluginsdk.PermStorageMove}, nil},
		{"storage_write_only", []string{pluginsdk.PermStorageWrite}, []string{pluginsdk.PermStorageWrite}},
		{"storage_delete_only", []string{pluginsdk.PermStorageDelete}, []string{pluginsdk.PermStorageDelete}},
		{"write_and_delete_without_move", []string{pluginsdk.PermStorageWrite, pluginsdk.PermStorageDelete}, []string{pluginsdk.PermStorageWrite, pluginsdk.PermStorageDelete}},
	}
	for _, tc := range deniedMatrix {
		t.Run(tc.name, func(t *testing.T) {
			sock, tok, _, _ := startPhase2BridgeTestServer(t, cfgDir, Capabilities{
				Directories: dirGW,
				Downloader:  dlGW,
			}, tc.declare, tc.grant)
			cli := pluginsdk.NewHostClient(sock, tok)
			_, err := cli.MoveStorage(context.Background(), pluginsdk.StorageMoveRequest{
				Storage:    "local",
				Items:      []pluginsdk.StorageMoveItem{{Path: srcFile}},
				TargetPath: monRoot,
			})
			if !errors.Is(err, pluginsdk.ErrForbidden) {
				t.Fatalf("用例 %s 期望 403 ErrForbidden，实际: %v", tc.name, err)
			}
			if errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("用例 %s 应返回 auth 403 而非 policy 403: %v", tc.name, err)
			}
		})
	}
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("未授权调用绝不能改动源文件: %v", err)
	}

	// 3. 显式声明并获授 storage:move 后通过能力探测并允许跨白名单根（下载根 -> 监控目录根）移动
	sock, tok, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{Directories: dirGW, Downloader: dlGW},
		[]string{pluginsdk.PermStorageMove},
		[]string{pluginsdk.PermStorageMove},
	)
	cli := pluginsdk.NewHostClient(sock, tok)
	caps, err := cli.GetHostCapabilities(context.Background())
	if err != nil {
		t.Fatalf("GetHostCapabilities 失败: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureStorageMove) {
		t.Fatalf("期望 /host/v1/capabilities 包含 %s，实际: %+v", pluginsdk.HostFeatureStorageMove, caps.Features)
	}
	if !slices.Contains(caps.GrantedPermissions, pluginsdk.PermStorageMove) {
		t.Fatalf("期望 granted_permissions 包含 %s，实际: %+v", pluginsdk.PermStorageMove, caps.GrantedPermissions)
	}

	res, err := cli.MoveStorage(context.Background(), pluginsdk.StorageMoveRequest{
		Storage:    "local",
		Items:      []pluginsdk.StorageMoveItem{{Path: srcFile}},
		TargetPath: monRoot,
	})
	if err != nil || !res.Success || res.MovedCount != 1 {
		t.Fatalf("合法 storage:move 应成功，实际 res=%+v err=%v", res, err)
	}
	dstFile := filepath.Join(monRoot, "movie.mkv")
	got, err := os.ReadFile(dstFile)
	if err != nil || string(got) != "movie-payload" {
		t.Fatalf("目标文件内容异常: data=%q err=%v", string(got), err)
	}
	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("源文件应已移走，stat err=%v", err)
	}
}

func TestIssue469_StorageMoveWhitelistAndSecurityGuards(t *testing.T) {
	base := newStorageMoveTestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	dlRoot := filepath.Join(base, "downloads")
	monRoot := filepath.Join(base, "monitor_upload")
	libRoot := filepath.Join(base, "library")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{cfgDir, dlRoot, monRoot, libRoot, outsideDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	// 1. 宿主未配置任何有效白名单根（空配置或仅配置危险路径）必须 fail-closed 拒绝
	sampleInDL := filepath.Join(dlRoot, "valid.mkv")
	mustWriteMoveFile(t, sampleInDL, []byte("ok"))

	emptySock, emptyTok, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{
					{Name: "bad-root", Storage: "local", DownloadPath: "/"},
					{Name: "bad-etc", Storage: "local", DownloadPath: "/etc"},
					{Name: "bad-cfg", Storage: "local", DownloadPath: cfgDir},
				},
			},
		},
		[]string{pluginsdk.PermStorageMove},
		[]string{pluginsdk.PermStorageMove},
	)
	emptyCli := pluginsdk.NewHostClient(emptySock, emptyTok)
	if _, err := emptyCli.MoveStorage(context.Background(), pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: sampleInDL}},
		TargetPath: monRoot,
	}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("无有效白名单根时必须 fail-closed 返回 ErrPolicyBlocked，实际: %v", err)
	}

	// 2. 配置合法的下载根 + 监控/整理目录根
	sock, tok, _, sink := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Downloader: &stubDownloaderLocalRootGW{roots: []string{dlRoot}},
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{
					{Name: "mon", Storage: "local", DownloadPath: monRoot, MonitorType: "monitor"},
					{Name: "lib", Storage: "local", LibraryStorage: "local", LibraryPath: libRoot},
				},
			},
		},
		[]string{pluginsdk.PermStorageMove},
		[]string{pluginsdk.PermStorageMove},
	)
	cli := pluginsdk.NewHostClient(sock, tok)
	ctx := context.Background()

	outsideFile := filepath.Join(outsideDir, "secret.mkv")
	mustWriteMoveFile(t, outsideFile, []byte("keep-outside"))
	cfgDB := filepath.Join(cfgDir, "user.db")
	mustWriteMoveFile(t, cfgDB, []byte("sqlite-db"))
	pluginDataFile := filepath.Join(cfgDir, "plugin_data", "Demo", "state.json")
	mustWriteMoveFile(t, pluginDataFile, []byte("{}"))

	// 构造各类符号链接逃逸场景
	srcSymlink := filepath.Join(dlRoot, "escape-link.mkv")
	if err := os.Symlink(outsideFile, srcSymlink); err != nil {
		t.Fatalf("symlink src: %v", err)
	}
	srcParentEscape := filepath.Join(dlRoot, "parent-link")
	if err := os.Symlink(outsideDir, srcParentEscape); err != nil {
		t.Fatalf("symlink parent: %v", err)
	}
	targetSymlink := filepath.Join(monRoot, "target-link")
	if err := os.Symlink(outsideDir, targetSymlink); err != nil {
		t.Fatalf("symlink target: %v", err)
	}
	dirWithEscapeLink := filepath.Join(dlRoot, "DirWithEscape")
	mustWriteMoveFile(t, filepath.Join(dirWithEscapeLink, "ok.mkv"), []byte("v"))
	if err := os.Symlink(outsideFile, filepath.Join(dirWithEscapeLink, "evil.mkv")); err != nil {
		t.Fatalf("symlink in dir: %v", err)
	}

	nestedDir := filepath.Join(dlRoot, "NestedShow")
	nestedSub := filepath.Join(nestedDir, "Sub")
	nestedFile := filepath.Join(nestedSub, "ep01.mkv")
	mustWriteMoveFile(t, nestedFile, []byte("ep01"))

	// 2a. 400 参数拒绝用例（非 local storage、非法 on_conflict、空 items、非法 item.Name、同批次目标碰撞）
	dupA := filepath.Join(dlRoot, "subA", "same.mkv")
	dupB := filepath.Join(dlRoot, "subB", "same.mkv")
	mustWriteMoveFile(t, dupA, []byte("a"))
	mustWriteMoveFile(t, dupB, []byte("b"))

	badRequestCases := []struct {
		name string
		req  pluginsdk.StorageMoveRequest
	}{
		{
			name: "non_local_u115",
			req:  pluginsdk.StorageMoveRequest{Storage: "u115", Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: monRoot},
		},
		{
			name: "invalid_on_conflict_overwrite",
			req:  pluginsdk.StorageMoveRequest{Storage: "local", OnConflict: "overwrite", Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: monRoot},
		},
		{
			name: "empty_items",
			req:  pluginsdk.StorageMoveRequest{Storage: "local", Items: nil, TargetPath: monRoot},
		},
		{
			name: "bad_item_name_slash",
			req:  pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: "a/b.mkv"}}, TargetPath: monRoot},
		},
		{
			name: "bad_item_name_backslash",
			req:  pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: `a\b.mkv`}}, TargetPath: monRoot},
		},
		{
			name: "bad_item_name_dotdot",
			req:  pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: ".."}}, TargetPath: monRoot},
		},
		{
			name: "bad_item_name_dot",
			req:  pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: "."}}, TargetPath: monRoot},
		},
		{
			name: "bad_item_name_nul",
			req:  pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: "a\x00b.mkv"}}, TargetPath: monRoot},
		},
		{
			name: "bad_item_name_tmp_prefix",
			req:  pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: ".neo-move-tmp-1"}}, TargetPath: monRoot},
		},
		{
			name: "batch_target_collision_same_basename",
			req: pluginsdk.StorageMoveRequest{
				Items:      []pluginsdk.StorageMoveItem{{Path: dupA}, {Path: dupB}},
				TargetPath: monRoot,
			},
		},
		{
			name: "batch_target_collision_explicit_name",
			req: pluginsdk.StorageMoveRequest{
				Items: []pluginsdk.StorageMoveItem{
					{Path: dupA, Name: "merged.mkv"},
					{Path: sampleInDL, Name: "merged.mkv"},
				},
				TargetPath: monRoot,
			},
		},
	}
	for _, tc := range badRequestCases {
		t.Run("badreq_"+tc.name, func(t *testing.T) {
			if _, err := cli.MoveStorage(ctx, tc.req); err == nil || !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
				t.Fatalf("用例 %s 期望 400 BadRequest，实际: %v", tc.name, err)
			}
		})
	}

	// 2b. 403 policy 安全拦截用例
	policyCases := []struct {
		name string
		req  pluginsdk.StorageMoveRequest
	}{
		{"empty_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: ""}}, TargetPath: monRoot}},
		{"empty_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: ""}},
		{"nul_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: dlRoot + "/a\x00b"}}, TargetPath: monRoot}},
		{"nul_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: monRoot + "/a\x00b"}},
		{"relative_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: "downloads/valid.mkv"}}, TargetPath: monRoot}},
		{"relative_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: "monitor_upload"}},
		{"dotdot_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: dlRoot + "/../outside/secret.mkv"}}, TargetPath: monRoot}},
		{"dotdot_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: monRoot + "/../outside"}},
		{"root_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: "/"}},
		{"system_etc_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: "/etc"}},
		{"system_var_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: "/var/tmp"}},
		{"config_dir_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: cfgDB}}, TargetPath: monRoot}},
		{"plugin_data_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: pluginDataFile}}, TargetPath: monRoot}},
		{"config_dir_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: cfgDir}},
		{"outside_source", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: outsideFile}}, TargetPath: monRoot}},
		{"outside_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: outsideDir}},
		{"source_equals_whitelist_root", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: dlRoot}}, TargetPath: monRoot}},
		{"source_is_symlink", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: srcSymlink}}, TargetPath: monRoot}},
		{"source_parent_symlink_escape", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: filepath.Join(srcParentEscape, "secret.mkv")}}, TargetPath: monRoot}},
		{"target_is_symlink_escape", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: targetSymlink}},
		{"target_ancestor_symlink_escape", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: filepath.Join(targetSymlink, "newsub")}},
		{"dir_contains_escape_symlink", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: dirWithEscapeLink}}, TargetPath: monRoot}},
		{"same_source_and_target", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, TargetPath: dlRoot}},
		{"target_inside_source_dir", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: nestedDir}}, TargetPath: nestedSub}},
		{"source_inside_target_dir", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: nestedSub, Name: "NestedShow"}}, TargetPath: dlRoot, SourceRoot: dlRoot}},
		{"source_root_outside_whitelist", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, SourceRoot: outsideDir, TargetPath: monRoot}},
		{"item_outside_source_root", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL}}, SourceRoot: libRoot, TargetPath: monRoot}},
		{"sensitive_item_name_user_db", pluginsdk.StorageMoveRequest{Items: []pluginsdk.StorageMoveItem{{Path: sampleInDL, Name: "user.db"}}, TargetPath: monRoot}},
	}
	for _, tc := range policyCases {
		t.Run("policy_"+tc.name, func(t *testing.T) {
			if _, err := cli.MoveStorage(ctx, tc.req); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("用例 %s 期望 403 ErrPolicyBlocked，实际: %v", tc.name, err)
			}
		})
	}

	// 验证目标路径被包含在源目录内（通过 item.Name 等于自身祖先）同样被拦截
	if _, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: nestedFile, Name: "NestedShow"}},
		TargetPath: dlRoot,
	}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("源位于目标路径之内时必须返回 ErrPolicyBlocked，实际: %v", err)
	}

	// 验证源不存在返回 404
	if _, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: filepath.Join(dlRoot, "not-exists.mkv")}},
		TargetPath: monRoot,
	}); !pluginsdk.IsHostStatus(err, http.StatusNotFound) {
		t.Fatalf("源不存在应返回 404，实际: %v", err)
	}

	// 验证审计日志已记录且对伪造凭据完全脱敏
	_, _ = cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: outsideDir + "/x?passkey=topsecret999&token=tok888&cookie=ck777"}},
		TargetPath: monRoot,
	})
	logs := sink.snapshot()
	foundAudit := false
	for _, l := range logs {
		for _, val := range l.Fields {
			s := strings.ToLower(strings.TrimSpace(toStringForTest(val)))
			if strings.Contains(s, "topsecret999") || strings.Contains(s, "tok888") || strings.Contains(s, "ck777") {
				t.Fatalf("审计日志泄露敏感凭据原文: %+v", l)
			}
		}
		if l.Fields["action"] == "move_storage" && l.Fields["plugin_id"] == "Phase2TestPlugin" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("期望写入 move_storage 审计日志，实际=%+v", logs)
	}
}

func toStringForTest(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []string:
		return strings.Join(x, " ")
	default:
		return ""
	}
}

func TestIssue469_StorageMoveDryRunConflictAndSameFS(t *testing.T) {
	base := newStorageMoveTestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	dlRoot := filepath.Join(base, "downloads")
	monRoot := filepath.Join(base, "monitor_upload")
	for _, d := range []string{cfgDir, dlRoot, monRoot} {
		_ = os.MkdirAll(d, 0o755)
	}

	fileA := filepath.Join(dlRoot, "a.mkv")
	fileB := filepath.Join(dlRoot, "b.mkv")
	dirC := filepath.Join(dlRoot, "ShowC")
	mustWriteMoveFile(t, fileA, []byte("new-A"))
	mustWriteMoveFile(t, fileB, []byte("new-B"))
	mustWriteMoveFile(t, filepath.Join(dirC, "S01", "ep01.mkv"), []byte("ep01-data"))
	mustWriteMoveFile(t, filepath.Join(dirC, "S01", "ep01.srt"), []byte("sub-data"))

	existingA := filepath.Join(monRoot, "a.mkv")
	mustWriteMoveFile(t, existingA, []byte("existing-A-must-stay"))

	sock, tok, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Downloader: &stubDownloaderLocalRootGW{roots: []string{dlRoot}},
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{{
					Name:         "mon",
					Storage:      "local",
					DownloadPath: monRoot,
					MonitorType:  "monitor",
				}},
			},
		},
		[]string{pluginsdk.PermStorageMove},
		[]string{pluginsdk.PermStorageMove},
	)
	cli := pluginsdk.NewHostClient(sock, tok)
	ctx := context.Background()

	// 1. DryRun + 未创建子目录：绝不落盘、绝不建目录
	nonExistTargetSub := filepath.Join(monRoot, "batch_2026")
	dryRes, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: fileB, Name: "renamed_b.mkv"}, {Path: dirC}},
		TargetPath: nonExistTargetSub,
		SourceRoot: dlRoot,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("DryRun 失败: %v", err)
	}
	if !dryRes.Success || !dryRes.DryRun || dryRes.PlannedCount != 2 || len(dryRes.Items) != 2 {
		t.Fatalf("DryRun 响应异常: %+v", dryRes)
	}
	if _, err := os.Stat(nonExistTargetSub); !os.IsNotExist(err) {
		t.Fatalf("DryRun 绝不能创建目标子目录: err=%v", err)
	}
	if _, err := os.Stat(fileB); err != nil {
		t.Fatalf("DryRun 绝不能移动源文件: %v", err)
	}

	// 2. DryRun + on_conflict=error：准确报告 conflict 与 planned，且绝不覆盖
	dryConflict, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: fileA}, {Path: fileB}},
		TargetPath: monRoot,
		DryRun:     true,
		OnConflict: pluginsdk.StorageMoveConflictError,
	})
	if err != nil {
		t.Fatalf("DryRun conflict 应返回 200 明细，实际: %v", err)
	}
	if dryConflict.Success || dryConflict.ConflictCount != 1 || dryConflict.PlannedCount != 1 {
		t.Fatalf("DryRun conflict 统计异常: %+v", dryConflict)
	}
	if dryConflict.Items[0].Status != pluginsdk.StorageMoveStatusConflict || dryConflict.Items[1].Status != pluginsdk.StorageMoveStatusPlanned {
		t.Fatalf("DryRun conflict 逐项状态异常: %+v", dryConflict.Items)
	}

	// 3. 实操 + on_conflict=error（默认）：整批 fail-closed 返回 409，绝不覆盖 existingA，fileB 也不被移走
	if _, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items:      []pluginsdk.StorageMoveItem{{Path: fileA}, {Path: fileB}},
		TargetPath: monRoot,
	}); err == nil || !pluginsdk.IsHostStatus(err, http.StatusConflict) {
		t.Fatalf("on_conflict=error 遇到同名冲突必须返回 409 Conflict，实际: %v", err)
	}
	if data, _ := os.ReadFile(existingA); string(data) != "existing-A-must-stay" {
		t.Fatalf("既有目标文件绝不能被覆盖，实际: %q", string(data))
	}
	if _, err := os.Stat(fileB); err != nil {
		t.Fatalf("fail-closed 冲突中止后，同批非冲突项 fileB 也不应被移动: %v", err)
	}

	// 4. 实操 + on_conflict=skip：冲突项跳过且不覆盖，非冲突文件与目录成功移动
	skipRes, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
		Items: []pluginsdk.StorageMoveItem{
			{Path: fileA},
			{Path: fileB, Name: "b_moved.mkv"},
			{Path: dirC},
		},
		TargetPath: monRoot,
		OnConflict: pluginsdk.StorageMoveConflictSkip,
	})
	if err != nil {
		t.Fatalf("on_conflict=skip 执行失败: %v", err)
	}
	if !skipRes.Success || skipRes.SkippedCount != 1 || skipRes.MovedCount != 2 {
		t.Fatalf("on_conflict=skip 汇总异常: %+v", skipRes)
	}
	if skipRes.Items[0].Status != pluginsdk.StorageMoveStatusSkipped ||
		skipRes.Items[1].Status != pluginsdk.StorageMoveStatusMoved ||
		skipRes.Items[2].Status != pluginsdk.StorageMoveStatusMoved {
		t.Fatalf("on_conflict=skip 逐项状态异常: %+v", skipRes.Items)
	}
	if data, _ := os.ReadFile(existingA); string(data) != "existing-A-must-stay" {
		t.Fatalf("skip 模式下既有目标被意外篡改: %q", string(data))
	}
	if _, err := os.Stat(fileA); err != nil {
		t.Fatalf("skip 模式下冲突源文件应保留: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(monRoot, "b_moved.mkv")); err != nil || string(data) != "new-B" {
		t.Fatalf("重命名移动目标文件异常: data=%q err=%v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(monRoot, "ShowC", "S01", "ep01.mkv")); err != nil || string(data) != "ep01-data" {
		t.Fatalf("移动目录目标文件异常: data=%q err=%v", string(data), err)
	}
	if _, err := os.Stat(dirC); !os.IsNotExist(err) {
		t.Fatalf("源目录应已移走: err=%v", err)
	}
}

func TestIssue469_StorageMoveCrossDeviceEXDEVVerifyCleanupAndSourceRemaining(t *testing.T) {
	base := newStorageMoveTestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	dlRoot := filepath.Join(base, "downloads")
	monRoot := filepath.Join(base, "monitor_upload")
	for _, d := range []string{cfgDir, dlRoot, monRoot} {
		_ = os.MkdirAll(d, 0o755)
	}

	sock, tok, mgr, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Downloader: &stubDownloaderLocalRootGW{roots: []string{dlRoot}},
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{{
					Name:         "mon",
					Storage:      "local",
					DownloadPath: monRoot,
					MonitorType:  "monitor",
				}},
			},
		},
		[]string{pluginsdk.PermStorageMove},
		[]string{pluginsdk.PermStorageMove},
	)
	cli := pluginsdk.NewHostClient(sock, tok)
	ctx := context.Background()

	forceEXDEV := func(_, _ string) error {
		return &os.LinkError{Op: "rename", Err: syscall.EXDEV}
	}

	// 1. 跨盘单文件移动：EXDEV -> 受控临时路径流式复制 + SHA-256 校验 + 原子落位 + 删源
	t.Run("exdev_file_success", func(t *testing.T) {
		mgr.storageMoveHooks = &storageMoveHooks{rename: forceEXDEV}
		defer func() { mgr.storageMoveHooks = nil }()

		payload := bytes.Repeat([]byte("cross-device-video-chunk-0123456789"), 2048)
		src := filepath.Join(dlRoot, "cross_file.mkv")
		mustWriteMoveFile(t, src, payload)

		res, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:      []pluginsdk.StorageMoveItem{{Path: src}},
			TargetPath: monRoot,
		})
		if err != nil {
			t.Fatalf("跨盘单文件移动失败: %v", err)
		}
		if !res.Success || res.MovedCount != 1 || len(res.Items) != 1 {
			t.Fatalf("跨盘单文件移动汇总异常: %+v", res)
		}
		if res.Items[0].Status != pluginsdk.StorageMoveStatusMoved || res.Items[0].Method != pluginsdk.StorageMoveMethodCopyDelete || res.Items[0].SourceRemaining {
			t.Fatalf("跨盘单文件移动条目状态异常: %+v", res.Items[0])
		}
		got, err := os.ReadFile(filepath.Join(monRoot, "cross_file.mkv"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("跨盘目标文件内容不完整: err=%v len=%d", err, len(got))
		}
		if _, err := os.Stat(src); !os.IsNotExist(err) {
			t.Fatalf("跨盘成功后源文件应已删除: err=%v", err)
		}
		assertNoMoveTempArtifacts(t, monRoot)
	})

	// 2. 跨盘目录递归移动：多层嵌套文件全部校验落位 + 删源 + 零临时残留
	t.Run("exdev_dir_success", func(t *testing.T) {
		mgr.storageMoveHooks = &storageMoveHooks{rename: forceEXDEV}
		defer func() { mgr.storageMoveHooks = nil }()

		srcDir := filepath.Join(dlRoot, "CrossShow")
		mustWriteMoveFile(t, filepath.Join(srcDir, "Season 01", "E01.mkv"), []byte("ep1-body"))
		mustWriteMoveFile(t, filepath.Join(srcDir, "Season 01", "E01.ass"), []byte("sub1-body"))
		mustWriteMoveFile(t, filepath.Join(srcDir, "poster.jpg"), []byte("jpg-body"))

		res, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:      []pluginsdk.StorageMoveItem{{Path: srcDir}},
			TargetPath: monRoot,
		})
		if err != nil {
			t.Fatalf("跨盘目录移动失败: %v", err)
		}
		if !res.Success || res.MovedCount != 1 || res.Items[0].Method != pluginsdk.StorageMoveMethodCopyDelete {
			t.Fatalf("跨盘目录移动状态异常: %+v", res)
		}
		for rel, want := range map[string]string{
			"Season 01/E01.mkv": "ep1-body",
			"Season 01/E01.ass": "sub1-body",
			"poster.jpg":        "jpg-body",
		} {
			got, err := os.ReadFile(filepath.Join(monRoot, "CrossShow", filepath.FromSlash(rel)))
			if err != nil || string(got) != want {
				t.Fatalf("跨盘目录文件 %s 不一致: got=%q err=%v", rel, string(got), err)
			}
		}
		if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
			t.Fatalf("跨盘目录成功后源目录应已删除: err=%v", err)
		}
		assertNoMoveTempArtifacts(t, monRoot)
	})

	// 3. 跨盘复制失败：清理临时产物并保持源文件完好
	t.Run("exdev_copy_failure_cleans_temp_and_keeps_source", func(t *testing.T) {
		mgr.storageMoveHooks = &storageMoveHooks{
			rename: forceEXDEV,
			copyFileHook: func(_, _ string) error {
				return errors.New("simulated io error with token=secret_copy_tok")
			},
		}
		defer func() { mgr.storageMoveHooks = nil }()

		src := filepath.Join(dlRoot, "copy_fail.mkv")
		mustWriteMoveFile(t, src, []byte("precious-source"))

		res, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:      []pluginsdk.StorageMoveItem{{Path: src}},
			TargetPath: monRoot,
		})
		if err != nil {
			t.Fatalf("单条复制失败应返回明细响应，实际 err=%v", err)
		}
		if res.Success || res.ErrorCount != 1 || res.Items[0].Status != pluginsdk.StorageMoveStatusError {
			t.Fatalf("期望复制失败状态为 error，实际: %+v", res)
		}
		if strings.Contains(res.Items[0].Error, "secret_copy_tok") {
			t.Fatalf("错误信息未脱敏: %q", res.Items[0].Error)
		}
		if got, err := os.ReadFile(src); err != nil || string(got) != "precious-source" {
			t.Fatalf("复制失败必须保持源文件完好: data=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(monRoot, "copy_fail.mkv")); !os.IsNotExist(err) {
			t.Fatalf("复制失败不得留下最终目标文件: err=%v", err)
		}
		assertNoMoveTempArtifacts(t, monRoot)
	})

	// 4. 跨盘 SHA-256 校验失败：清理临时产物并保持源文件完好
	t.Run("exdev_checksum_mismatch_cleans_temp_and_keeps_source", func(t *testing.T) {
		mgr.storageMoveHooks = &storageMoveHooks{
			rename: forceEXDEV,
			afterCopyHook: func(tmpPath string) error {
				// 等长篡改 1 字节，专门验证 SHA-256 校验和比对（不仅比对文件大小）
				raw, err := os.ReadFile(tmpPath)
				if err != nil {
					return err
				}
				raw[0] ^= 0xff
				return os.WriteFile(tmpPath, raw, 0o644)
			},
		}
		defer func() { mgr.storageMoveHooks = nil }()

		src := filepath.Join(dlRoot, "checksum_fail.mkv")
		mustWriteMoveFile(t, src, []byte("exact-same-length-content"))

		res, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:      []pluginsdk.StorageMoveItem{{Path: src}},
			TargetPath: monRoot,
		})
		if err != nil {
			t.Fatalf("校验失败应返回明细响应，实际 err=%v", err)
		}
		if res.Success || res.ErrorCount != 1 || res.Items[0].Status != pluginsdk.StorageMoveStatusError || !strings.Contains(res.Items[0].Error, "SHA-256") {
			t.Fatalf("期望 SHA-256 校验失败错误，实际: %+v", res)
		}
		if got, err := os.ReadFile(src); err != nil || string(got) != "exact-same-length-content" {
			t.Fatalf("校验失败必须保持源文件完好: data=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(monRoot, "checksum_fail.mkv")); !os.IsNotExist(err) {
			t.Fatalf("校验失败不得原子落位最终目标: err=%v", err)
		}
		assertNoMoveTempArtifacts(t, monRoot)
	})

	// 5. 跨盘原子落位前发生并发冲突：绝不覆盖既有目标，清理临时产物并保留源
	t.Run("exdev_concurrent_conflict_no_overwrite", func(t *testing.T) {
		destPath := filepath.Join(monRoot, "race_target.mkv")
		mgr.storageMoveHooks = &storageMoveHooks{
			rename: forceEXDEV,
			afterCopyHook: func(_ string) error {
				// 模拟复制完成后、落位前一瞬间其他进程先写入了同名目标
				return os.WriteFile(destPath, []byte("concurrent-winner"), 0o644)
			},
		}
		defer func() { mgr.storageMoveHooks = nil }()

		src := filepath.Join(dlRoot, "race_target.mkv")
		mustWriteMoveFile(t, src, []byte("loser-payload"))

		_, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:      []pluginsdk.StorageMoveItem{{Path: src}},
			TargetPath: monRoot,
			OnConflict: pluginsdk.StorageMoveConflictError,
		})
		if err == nil || !pluginsdk.IsHostStatus(err, http.StatusConflict) {
			t.Fatalf("并发落位冲突应返回 409 Conflict，实际: %v", err)
		}
		if got, _ := os.ReadFile(destPath); string(got) != "concurrent-winner" {
			t.Fatalf("并发冲突绝不能覆盖既有目标: %q", string(got))
		}
		if got, err := os.ReadFile(src); err != nil || string(got) != "loser-payload" {
			t.Fatalf("并发冲突时源文件必须完好保留: data=%q err=%v", string(got), err)
		}
		assertNoMoveTempArtifacts(t, monRoot)
	})

	// 6. 跨盘目标落位后删源失败：保留已落位目标，返回 source_remaining=true + status=source_remaining + 脱敏错误
	t.Run("exdev_remove_source_failure_returns_source_remaining", func(t *testing.T) {
		mgr.storageMoveHooks = &storageMoveHooks{
			rename: forceEXDEV,
			removeSource: func(_ string, _ bool) error {
				return errors.New("permission denied passkey=secret_rm_pk")
			},
		}
		defer func() { mgr.storageMoveHooks = nil }()

		src := filepath.Join(dlRoot, "keep_dest_on_rm_fail.mkv")
		mustWriteMoveFile(t, src, []byte("valuable-media"))

		res, err := cli.MoveStorage(ctx, pluginsdk.StorageMoveRequest{
			Items:      []pluginsdk.StorageMoveItem{{Path: src}},
			TargetPath: monRoot,
		})
		if err != nil {
			t.Fatalf("删源失败应返回 200 含 source_remaining 明细，实际 err=%v", err)
		}
		if res.Success || res.SourceRemainingCount != 1 || len(res.Items) != 1 {
			t.Fatalf("source_remaining 汇总异常: %+v", res)
		}
		it := res.Items[0]
		if it.Status != pluginsdk.StorageMoveStatusSourceRemaining || !it.SourceRemaining || it.Method != pluginsdk.StorageMoveMethodCopyDelete {
			t.Fatalf("source_remaining 逐项字段异常: %+v", it)
		}
		if strings.Contains(it.Error, "secret_rm_pk") {
			t.Fatalf("source_remaining 错误信息未脱敏: %q", it.Error)
		}
		// 目标已安全落位且完好，源因删除失败仍保留
		if got, err := os.ReadFile(filepath.Join(monRoot, "keep_dest_on_rm_fail.mkv")); err != nil || string(got) != "valuable-media" {
			t.Fatalf("删源失败时已落位目标必须保留完好: data=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(src); err != nil {
			t.Fatalf("模拟删源失败时源文件应仍存在: %v", err)
		}
		assertNoMoveTempArtifacts(t, monRoot)
	})
}
