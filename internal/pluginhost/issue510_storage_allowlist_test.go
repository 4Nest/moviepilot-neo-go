package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue510StubSysConfig struct {
	vals map[string]any
}

func (s *issue510StubSysConfig) GetConfig(_ context.Context, key string) (any, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	v, ok := s.vals[key]
	return v, ok, nil
}

func (s *issue510StubSysConfig) SetConfig(_ context.Context, key string, value any) error {
	if s.vals == nil {
		s.vals = make(map[string]any)
	}
	s.vals[key] = value
	return nil
}

func (s *issue510StubSysConfig) ListConfigs(_ context.Context) (map[string]any, error) {
	out := make(map[string]any, len(s.vals))
	for k, v := range s.vals {
		out[k] = v
	}
	return out, nil
}

func newIssue510TestBaseDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	clean := filepath.ToSlash(filepath.Clean(dir))
	realDir := clean
	if eval, err := filepath.EvalSymlinks(dir); err == nil {
		realDir = filepath.ToSlash(filepath.Clean(eval))
	}
	// 兼容普通 macOS 终端下 TMPDIR=/var/folders/... 命中生产 /var 保护前缀的情况
	if strings.HasPrefix(clean, "/var/") || strings.HasPrefix(realDir, "/private/var/") {
		alt, err := os.MkdirTemp("/tmp", "mp-issue510-*")
		if err != nil {
			t.Fatalf("create temp dir under /tmp failed: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(alt) })
		return alt
	}
	return dir
}

func mustWriteIssue510File(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestIssue510_AllowlistRejectsRootAndSensitiveRootsAtConstruction(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgDB := filepath.Join(cfgDir, "user.db")
	outsideFile := filepath.Join(outsideDir, "secret.mkv")
	mustWriteIssue510File(t, cfgDB, []byte("sqlite-secret"))
	mustWriteIssue510File(t, outsideFile, []byte("outside-secret"))

	// 构造指向敏感目录的符号链接候选根，验证构造阶段按 realpath 同样剔除
	linkToEtc := filepath.Join(base, "link_etc")
	linkToCfg := filepath.Join(base, "link_cfg")
	if err := os.Symlink("/etc", linkToEtc); err != nil {
		t.Fatalf("symlink etc: %v", err)
	}
	if err := os.Symlink(cfgDir, linkToCfg); err != nil {
		t.Fatalf("symlink cfg: %v", err)
	}

	sock, tok, mgr, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{
					{Name: "bad-root", Storage: "local", DownloadPath: "/"},
					{Name: "bad-etc", Storage: "local", DownloadPath: "/etc"},
					{Name: "bad-cfg", Storage: "local", LibraryStorage: "local", LibraryPath: cfgDir},
					{Name: "bad-strm-etc", Storage: "u115", LibraryStorage: "u115", StrmPath: "/etc"},
					{Name: "bad-link-etc", Storage: "local", DownloadPath: linkToEtc},
					{Name: "bad-link-cfg", Storage: "local", DownloadPath: linkToCfg},
				},
			},
		},
		[]string{pluginsdk.PermStorageRead},
		[]string{pluginsdk.PermStorageRead},
	)

	ctx := context.Background()

	// 1. 构造层断言：allowlist 必须为空（fail-closed），绝不保留 "/"、"/etc"、cfgDir 或指向敏感路径的软链根
	roots, err := mgr.collectReadableLocalAllowedRoots(ctx)
	if err != nil {
		t.Fatalf("collectReadableLocalAllowedRoots 失败: %v", err)
	}
	if len(roots) != 0 {
		t.Fatalf("危险候选根应在构造阶段全部剔除，实际保留: %v", roots)
	}

	cli := pluginsdk.NewHostClient(sock, tok)

	// 2. /host/v1/directories 也不得暴露任何非法本地根
	dirs, err := cli.ListDirectories(ctx)
	if err != nil {
		t.Fatalf("ListDirectories 失败: %v", err)
	}
	if len(dirs) != 0 {
		t.Fatalf("非法本地根应从 /host/v1/directories 中剔除，实际: %+v", dirs)
	}

	// 3. /host/v1/storage/list 与 /host/v1/storage/read 必须全部 403 (ErrPolicyBlocked) 且零泄露
	for _, listTarget := range []string{"/", "/etc", cfgDir, outsideDir, linkToEtc, linkToCfg} {
		entries, listErr := cli.ListStorageFiles(ctx, "local", listTarget)
		if !errors.Is(listErr, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("storage/list(%q) 期望 403 ErrPolicyBlocked，实际 entries=%+v err=%v", listTarget, entries, listErr)
		}
		if len(entries) != 0 {
			t.Fatalf("被拒 storage/list(%q) 绝不能返回任何条目: %+v", listTarget, entries)
		}
	}
	for _, readTarget := range []string{"/etc/hosts", cfgDB, outsideFile, filepath.Join(linkToCfg, "user.db")} {
		resp, readErr := cli.ReadStorageStream(ctx, "local", readTarget, "", "")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(readErr, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("storage/read(%q) 期望 403 ErrPolicyBlocked，实际 err=%v", readTarget, readErr)
		}
	}
}

func TestIssue510_DownloaderLocalRootsIncludedAndFiltered(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	libRoot := filepath.Join(base, "library")
	dlRoot := filepath.Join(base, "seeding")
	dlMappedRoot := filepath.Join(base, "seeding_mapped")
	disabledDlRoot := filepath.Join(base, "disabled_seeding")
	for _, d := range []string{cfgDir, libRoot, dlRoot, dlMappedRoot, disabledDlRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	seedFile := filepath.Join(dlRoot, "seed.mkv")
	mappedFile := filepath.Join(dlMappedRoot, "mapped.mkv")
	disabledFile := filepath.Join(disabledDlRoot, "disabled.mkv")
	sensitiveInSeed := filepath.Join(dlRoot, ".env")
	mustWriteIssue510File(t, seedFile, []byte("SEED-PAYLOAD-123456"))
	mustWriteIssue510File(t, mappedFile, []byte("MAPPED-PAYLOAD"))
	mustWriteIssue510File(t, disabledFile, []byte("DISABLED-PAYLOAD"))
	mustWriteIssue510File(t, sensitiveInSeed, []byte("SECRET_KEY=topsecret"))

	t.Run("via_DownloaderLocalRootProvider", func(t *testing.T) {
		sock, tok, mgr, _ := startPhase2BridgeTestServer(
			t,
			cfgDir,
			Capabilities{
				Directories: &phase2StubDirectoryGW{
					dirs: []pluginsdk.DirectoryMapping{
						{Name: "lib", Storage: "local", LibraryStorage: "local", LibraryPath: libRoot},
					},
				},
				// 同时注入合法下载根、与 libRoot 重复的根、以及非法下载根 ("/", "/etc", cfgDir)
				Downloader: &stubDownloaderLocalRootGW{
					roots: []string{dlRoot, libRoot, "/", "/etc", cfgDir},
				},
			},
			[]string{pluginsdk.PermStorageRead},
			[]string{pluginsdk.PermStorageRead},
		)
		cli := pluginsdk.NewHostClient(sock, tok)
		ctx := context.Background()

		// 1. 允许根集合包含 libRoot 与 dlRoot，不包含 "/", "/etc", cfgDir
		roots, err := mgr.collectReadableLocalAllowedRoots(ctx)
		if err != nil {
			t.Fatalf("collectReadableLocalAllowedRoots 失败: %v", err)
		}
		if len(roots) != 2 {
			t.Fatalf("期望 2 个有效本地根 (libRoot + dlRoot)，实际: %v", roots)
		}

		// 2. /host/v1/directories 补充暴露 dlRoot（去重 libRoot、剔除非法根、不伪造 library/strm/monitor 字段）
		dirs, err := cli.ListDirectories(ctx)
		if err != nil {
			t.Fatalf("ListDirectories 失败: %v", err)
		}
		if len(dirs) != 2 {
			t.Fatalf("期望 2 条目录项（lib + 去重后的 dlRoot），实际: %+v", dirs)
		}
		var foundDL *pluginsdk.DirectoryMapping
		for i := range dirs {
			if dirs[i].DownloadPath == dlRoot {
				foundDL = &dirs[i]
			}
		}
		if foundDL == nil {
			t.Fatalf("期望 /host/v1/directories 包含下载器根 %s，实际: %+v", dlRoot, dirs)
		}
		if foundDL.Storage != "local" || foundDL.LibraryStorage != "" || foundDL.LibraryPath != "" || foundDL.StrmPath != "" || foundDL.MonitorType != "" {
			t.Fatalf("下载器只读目录项不应伪造媒体库/STRM/监控字段: %+v", *foundDL)
		}

		// 3. storage/list 可列 dlRoot 且自动隐藏敏感文件 .env
		entries, err := cli.ListStorageFiles(ctx, "local", dlRoot)
		if err != nil {
			t.Fatalf("列下载器根失败: %v", err)
		}
		foundSeed := false
		for _, e := range entries {
			if e.Name == ".env" {
				t.Fatalf("storage/list 不应暴露敏感文件 .env: %+v", entries)
			}
			if e.Name == "seed.mkv" {
				foundSeed = true
			}
		}
		if !foundSeed {
			t.Fatalf("storage/list 未返回 seed.mkv: %+v", entries)
		}

		// 4. storage/read 可正常流式及 Range 读取下载器根内文件，但禁止读取其中敏感文件 .env
		resp, err := cli.ReadStorageStream(ctx, "local", seedFile, "", "bytes=0-3")
		if err != nil {
			t.Fatalf("读取下载器根内文件失败: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || string(body) != "SEED" {
			t.Fatalf("Range 读取下载器文件异常: status=%d body=%q", resp.StatusCode, string(body))
		}
		if badResp, err := cli.ReadStorageStream(ctx, "local", sensitiveInSeed, "", ""); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			if badResp != nil {
				_ = badResp.Body.Close()
			}
			t.Fatalf("读取白名单内 .env 必须返回 403 ErrPolicyBlocked，实际: %v", err)
		}
	})

	t.Run("via_SystemConfig_Downloaders_fallback", func(t *testing.T) {
		sock, tok, _, _ := startPhase2BridgeTestServer(
			t,
			cfgDir,
			Capabilities{
				SystemConfig: &issue510StubSysConfig{
					vals: map[string]any{
						"Downloaders": []map[string]any{
							{
								"name":         "qb-enabled",
								"enabled":      true,
								"save_path":    dlRoot,
								"path_mapping": "/remote/dl:" + dlMappedRoot,
							},
							{
								"name":      "qb-disabled",
								"enabled":   false,
								"save_path": disabledDlRoot,
							},
							{
								"name":      "qb-bad-root",
								"enabled":   true,
								"save_path": "/",
								"config": map[string]any{
									"bt_save_path":  "/etc",
									"download_root": cfgDir,
								},
							},
						},
					},
				},
			},
			[]string{pluginsdk.PermStorageRead},
			[]string{pluginsdk.PermStorageRead},
		)
		cli := pluginsdk.NewHostClient(sock, tok)
		ctx := context.Background()

		// 已启用下载器的 save_path 与 path_mapping 本地根均可发现、列目录与读取
		dirs, err := cli.ListDirectories(ctx)
		if err != nil {
			t.Fatalf("ListDirectories 失败: %v", err)
		}
		if len(dirs) != 2 {
			t.Fatalf("期望仅返回 2 个已启用合法下载器根，实际: %+v", dirs)
		}

		if entries, err := cli.ListStorageFiles(ctx, "local", dlRoot); err != nil || len(entries) == 0 {
			t.Fatalf("已启用下载器 save_path 应可列目录: entries=%+v err=%v", entries, err)
		}
		if entries, err := cli.ListStorageFiles(ctx, "local", dlMappedRoot); err != nil || len(entries) == 0 {
			t.Fatalf("已启用下载器 path_mapping 应可列目录: entries=%+v err=%v", entries, err)
		}
		resp, err := cli.ReadStorageStream(ctx, "local", mappedFile, "", "")
		if err != nil {
			t.Fatalf("已启用下载器 path_mapping 文件应可读取: %v", err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(data) != "MAPPED-PAYLOAD" {
			t.Fatalf("读取内容异常: %q", string(data))
		}

		// 禁用下载器与非法下载器根必须返回 403
		for _, blockedDir := range []string{disabledDlRoot, "/", "/etc", cfgDir} {
			if _, err := cli.ListStorageFiles(ctx, "local", blockedDir); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("禁用或非法下载器根 %q 应被 storage/list 返回 403 ErrPolicyBlocked，实际: %v", blockedDir, err)
			}
		}
		if badResp, err := cli.ReadStorageStream(ctx, "local", disabledFile, "", ""); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			if badResp != nil {
				_ = badResp.Body.Close()
			}
			t.Fatalf("禁用下载器内文件应被 storage/read 返回 403 ErrPolicyBlocked，实际: %v", err)
		}
	})
}

func TestIssue510_ErrorSemanticsNo404ProbingSymlinkAndPermissions(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	allowedRoot := filepath.Join(base, "media")
	outsideRoot := filepath.Join(base, "outside")
	for _, d := range []string{cfgDir, allowedRoot, outsideRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	existingFile := filepath.Join(allowedRoot, "movie.mkv")
	existingSubDir := filepath.Join(allowedRoot, "sub")
	outsideFile := filepath.Join(outsideRoot, "secret.txt")
	mustWriteIssue510File(t, existingFile, []byte("MOVIE-BYTES"))
	if err := os.MkdirAll(existingSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteIssue510File(t, outsideFile, []byte("OUTSIDE-BYTES"))
	mustWriteIssue510File(t, filepath.Join(allowedRoot, ".ssh", "id_rsa"), []byte("KEY"))

	// 符号链接逃逸：指向外部已有文件、外部已有目录、以及外部不存在文件（悬空软链防 404 探测）
	escapeFileLink := filepath.Join(allowedRoot, "escape_file.mkv")
	escapeDirLink := filepath.Join(allowedRoot, "escape_dir")
	danglingEscapeLink := filepath.Join(allowedRoot, "dangling_escape.mkv")
	if err := os.Symlink(outsideFile, escapeFileLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideRoot, escapeDirLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRoot, "never-existed.mkv"), danglingEscapeLink); err != nil {
		t.Fatal(err)
	}

	dirGW := &phase2StubDirectoryGW{
		dirs: []pluginsdk.DirectoryMapping{
			{Name: "media", Storage: "local", LibraryStorage: "local", LibraryPath: allowedRoot},
		},
	}

	// 1. 权限门禁不变：未授权 storage:read（含仅授 storage:write / storage:move）返回纯 403 ErrForbidden（非 ErrPolicyBlocked）
	for _, tc := range []struct {
		name    string
		declare []string
		grant   []string
	}{
		{"no_perm", nil, nil},
		{"declared_ungranted", []string{pluginsdk.PermStorageRead}, nil},
		{"write_and_move_only", []string{pluginsdk.PermStorageWrite, pluginsdk.PermStorageMove}, []string{pluginsdk.PermStorageWrite, pluginsdk.PermStorageMove}},
	} {
		t.Run("auth_"+tc.name, func(t *testing.T) {
			sock, tok, _, _ := startPhase2BridgeTestServer(t, cfgDir, Capabilities{Directories: dirGW}, tc.declare, tc.grant)
			cli := pluginsdk.NewHostClient(sock, tok)
			ctx := context.Background()

			if _, err := cli.ListDirectories(ctx); !errors.Is(err, pluginsdk.ErrForbidden) || errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("ListDirectories 期望纯 ErrForbidden，实际: %v", err)
			}
			if _, err := cli.ListStorageFiles(ctx, "local", allowedRoot); !errors.Is(err, pluginsdk.ErrForbidden) || errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("ListStorageFiles 期望纯 ErrForbidden，实际: %v", err)
			}
			if resp, err := cli.ReadStorageStream(ctx, "local", existingFile, "", ""); !errors.Is(err, pluginsdk.ErrForbidden) || errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				if resp != nil {
					_ = resp.Body.Close()
				}
				t.Fatalf("ReadStorageStream 期望纯 ErrForbidden，实际: %v", err)
			}
		})
	}

	// 2. 获授 storage:read 后的 400 / 403 / 404 精确语义校验
	sock, tok, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{Directories: dirGW},
		[]string{pluginsdk.PermStorageRead},
		[]string{pluginsdk.PermStorageRead},
	)
	cli := pluginsdk.NewHostClient(sock, tok)
	ctx := context.Background()

	// 2a. 无效/空/非绝对路径及类型不匹配 -> 400 BadRequest
	badReqPaths := []string{"", "   ", "relative/path", allowedRoot + "/a\x00b", allowedRoot + "/a\nb"}
	for _, p := range badReqPaths {
		if _, err := cli.ListStorageFiles(ctx, "local", p); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("storage/list(%q) 期望 400 BadRequest，实际: %v", p, err)
		}
		if resp, err := cli.ReadStorageStream(ctx, "local", p, "", ""); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatalf("storage/read(%q) 期望 400 BadRequest，实际: %v", p, err)
		}
	}
	// list 传普通文件 -> 400；read 传目录 -> 400
	if _, err := cli.ListStorageFiles(ctx, "local", existingFile); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
		t.Fatalf("storage/list 传普通文件期望 400，实际: %v", err)
	}
	if resp, err := cli.ReadStorageStream(ctx, "local", existingSubDir, "", ""); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("storage/read 传目录期望 400，实际: %v", err)
	}

	// 2b. 白名单内不存在的路径 -> 404 NotFound（且不是 ErrPolicyBlocked / ErrUnsupportedCapability）
	missingInsideDir := filepath.Join(allowedRoot, "no_such_dir")
	missingInsideFile := filepath.Join(allowedRoot, "no_such_dir", "missing.mkv")
	if _, err := cli.ListStorageFiles(ctx, "local", missingInsideDir); !pluginsdk.IsHostStatus(err, http.StatusNotFound) || errors.Is(err, pluginsdk.ErrPolicyBlocked) || errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
		t.Fatalf("白名单内不存在目录应返回业务 404，实际: %v", err)
	}
	if resp, err := cli.ReadStorageStream(ctx, "local", missingInsideFile, "", ""); !pluginsdk.IsHostStatus(err, http.StatusNotFound) || errors.Is(err, pluginsdk.ErrPolicyBlocked) || errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("白名单内不存在文件应返回业务 404，实际: %v", err)
	}

	// 2c. 白名单外路径（无论存在与否）、路径穿越、敏感路径、符号链接逃逸（含悬空逃逸）-> 全部 403 ErrPolicyBlocked
	forbiddenListPaths := []string{
		"/",
		"/etc",
		cfgDir,
		outsideRoot,
		filepath.Join(outsideRoot, "nonexistent_probe_dir"), // 防 404 探测
		allowedRoot + "/../outside",
		escapeDirLink,
		filepath.Join(escapeDirLink, "nonexistent_child"),
		danglingEscapeLink,
		filepath.Join(allowedRoot, ".ssh"),
	}
	for _, p := range forbiddenListPaths {
		if _, err := cli.ListStorageFiles(ctx, "local", p); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("storage/list(%q) 期望 403 ErrPolicyBlocked，实际: %v", p, err)
		}
	}

	forbiddenReadPaths := []string{
		"/",
		"/etc/hosts",
		filepath.Join(cfgDir, "user.db"),
		outsideFile,
		filepath.Join(outsideRoot, "nonexistent_probe.mkv"), // 防 404 探测
		allowedRoot + "/../outside/secret.txt",
		escapeFileLink,
		filepath.Join(escapeDirLink, "secret.txt"),
		filepath.Join(escapeDirLink, "nonexistent_probe.mkv"),
		danglingEscapeLink,
		filepath.Join(allowedRoot, ".ssh", "id_rsa"),
	}
	for _, p := range forbiddenReadPaths {
		if resp, err := cli.ReadStorageStream(ctx, "local", p, "", ""); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatalf("storage/read(%q) 期望 403 ErrPolicyBlocked，实际: %v", p, err)
		}
	}
}

func TestIssue510_StorageStrmContractAndWriteRootsBoundary(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	libRoot := filepath.Join(base, "library")
	strmRoot := filepath.Join(base, "strm")
	dlRoot := filepath.Join(base, "dl_only")
	for _, d := range []string{cfgDir, libRoot, strmRoot, dlRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	strmFile := filepath.Join(strmRoot, "Show", "S01E01.strm")
	mustWriteIssue510File(t, strmFile, []byte("http://example.invalid/strm/1"))

	sock, tok, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{
					{Name: "bad-lib", Storage: "local", LibraryStorage: "local", LibraryPath: "/"},
					{Name: "good-lib", Storage: "local", LibraryStorage: "local", LibraryPath: libRoot, StrmPath: strmRoot},
				},
			},
			Downloader: &stubDownloaderLocalRootGW{roots: []string{dlRoot}},
		},
		[]string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite},
		[]string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite},
	)
	cli := pluginsdk.NewHostClient(sock, tok)
	ctx := context.Background()

	// 1. STRM 目录统一经 storage=local 列出与读取
	entries, err := cli.ListStorageFiles(ctx, "local", filepath.Join(strmRoot, "Show"))
	if err != nil || len(entries) != 1 || entries[0].Name != "S01E01.strm" {
		t.Fatalf("storage=local 应能列出 STRM 目录: entries=%+v err=%v", entries, err)
	}
	resp, err := cli.ReadStorageStream(ctx, "local", strmFile, "", "")
	if err != nil {
		t.Fatalf("storage=local 应能读取 STRM 文件: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(got) != "http://example.invalid/strm/1" {
		t.Fatalf("读取 STRM 文件内容不符: %q", string(got))
	}

	// 2. storage=strm 不被支持，确定性返回 400 BadRequest 并提示使用 storage=local
	qList := "/host/v1/storage/list?storage=strm&path=" + url.QueryEscape(strmRoot)
	code, raw := doPhase2RawUDS(t, sock, tok, http.MethodGet, qList, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("storage/list?storage=strm 期望 400，实际 %d body=%s", code, string(raw))
	}
	var apiErr pluginsdk.APIResponse
	_ = json.Unmarshal(raw, &apiErr)
	if !strings.Contains(apiErr.Message, "storage=local") {
		t.Fatalf("storage=strm 错误提示应引导使用 storage=local，实际: %q", apiErr.Message)
	}

	qRead := "/host/v1/storage/read?storage=strm&path=" + url.QueryEscape(strmFile)
	code, raw = doPhase2RawUDS(t, sock, tok, http.MethodGet, qRead, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("storage/read?storage=strm 期望 400，实际 %d body=%s", code, string(raw))
	}

	// 3. 写目标专用白名单边界不变：library_local 不允许写入仅属于下载器的 dlRoot，且 bad-lib "/" 已被剔除
	if _, err := cli.WriteStorageFile(ctx, pluginsdk.StorageWriteTargetLibraryLocal, "local", filepath.Join(dlRoot, "sub.srt"), []byte("srt"), true); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("storage/write(library_local) 不应被下载器根拓宽，期望 403，实际: %v", err)
	}
	if _, err := cli.WriteStorageFile(ctx, pluginsdk.StorageWriteTargetLibraryLocal, "local", filepath.Join(base, "outside.srt"), []byte("srt"), true); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("Directories.library_path='/' 必须被过滤，写外部目录期望 403，实际: %v", err)
	}
	if res, err := cli.WriteStorageFile(ctx, pluginsdk.StorageWriteTargetLibraryLocal, "local", filepath.Join(libRoot, "ok.srt"), []byte("srt"), true); err != nil || !res.Success {
		t.Fatalf("合法 library_local 写入应保持正常: res=%+v err=%v", res, err)
	}
}
