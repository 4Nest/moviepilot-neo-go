package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue610ErrDownloaderRootGW struct {
	err error
}

func (g *issue610ErrDownloaderRootGW) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return nil, nil
}

func (g *issue610ErrDownloaderRootGW) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return false, "", nil
}

func (g *issue610ErrDownloaderRootGW) ListDownloaderLocalRoots(context.Context) ([]string, error) {
	return nil, g.err
}

func assertIssue610PolicyBlocked(t *testing.T, sockPath, token, endpoint string, body any) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body failed: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://pluginhost"+endpoint, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("new request failed: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	httpCli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
	resp, err := httpCli.Do(req)
	if err != nil {
		t.Fatalf("UDS request %s failed: %v", endpoint, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("%s 期望 HTTP 403，实际 %d body=%s", endpoint, resp.StatusCode, string(raw))
	}
	if got := resp.Header.Get(pluginsdk.HeaderHostRejectReason); got != pluginsdk.HostRejectReasonPolicy {
		t.Fatalf("%s 期望响应头 %s=%q，实际=%q body=%s", endpoint, pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonPolicy, got, string(raw))
	}
}

func TestIssue610_StorageDeleteAlignsWithDownloaderLocalRoots(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	libRoot := filepath.Join(base, "library")
	dlRoot := filepath.Join(base, "downloads_qb")
	dlMappedRoot := filepath.Join(base, "downloads_mapped")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{cfgDir, libRoot, dlRoot, dlMappedRoot, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 已启用下载器本地根内构造子文件、空子目录、非空子目录、敏感文件及符号链接逃逸样本
	dlFile := filepath.Join(dlRoot, "ShowA", "ep01.mkv")
	dlEmptyDir := filepath.Join(dlRoot, "ShowA", "Season1")
	dlNonEmptyDir := filepath.Join(dlRoot, "ShowB", "Season2")
	dlNonEmptyChild := filepath.Join(dlNonEmptyDir, "ep02.mkv")
	dlSensitiveEnv := filepath.Join(dlRoot, "ShowA", ".env")
	dlInsideReal := filepath.Join(dlRoot, "ShowA", "real.mkv")
	libFile := filepath.Join(libRoot, "MovieA", "movie.mkv")
	outsideFile := filepath.Join(outsideDir, "secret.txt")

	mustWriteIssue510File(t, dlFile, []byte("dl-video"))
	if err := os.MkdirAll(dlEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteIssue510File(t, dlNonEmptyChild, []byte("dl-video-2"))
	mustWriteIssue510File(t, dlSensitiveEnv, []byte("TOKEN=redacted"))
	mustWriteIssue510File(t, dlInsideReal, []byte("keep-inside"))
	mustWriteIssue510File(t, libFile, []byte("lib-video"))
	mustWriteIssue510File(t, outsideFile, []byte("keep-outside"))

	// 符号链接样本：内部文件软链、指向外部文件逃逸、悬空软链逃逸、指向外部目录的父级软链
	dlLinkInside := filepath.Join(dlRoot, "ShowA", "link_inside.mkv")
	dlLinkEscapeFile := filepath.Join(dlRoot, "ShowA", "escape_file.mkv")
	dlLinkDanglingEscape := filepath.Join(dlRoot, "ShowA", "dangling_escape.mkv")
	dlLinkEscapeDir := filepath.Join(dlRoot, "escape_dir")
	if err := os.Symlink(dlInsideReal, dlLinkInside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, dlLinkEscapeFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "never_exists.mkv"), dlLinkDanglingEscape); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, dlLinkEscapeDir); err != nil {
		t.Fatal(err)
	}

	sockPath, token, _, _ := startPhase2BridgeTestServer(
		t,
		cfgDir,
		Capabilities{
			Directories: &phase2StubDirectoryGW{
				dirs: []pluginsdk.DirectoryMapping{
					{Name: "lib", Storage: "local", LibraryStorage: "local", LibraryPath: libRoot},
				},
			},
			Downloader: &stubDownloaderLocalRootGW{
				roots: []string{dlRoot, dlMappedRoot, "/", "/etc", cfgDir},
			},
		},
		[]string{pluginsdk.PermStorageDelete},
		[]string{pluginsdk.PermStorageDelete},
	)
	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()

	// 1. 已启用下载器本地根下子文件 delete-file 成功
	res, err := cli.DeleteStorageFile(ctx, pluginsdk.DeleteStorageFileRequest{
		Storage: "local",
		Path:    dlFile,
	})
	if err != nil || !res.Deleted {
		t.Fatalf("已启用下载器根下 delete-file 应成功，实际 res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(dlFile); !os.IsNotExist(statErr) {
		t.Fatalf("子文件应已被删除，statErr=%v", statErr)
	}

	// 2. 已启用下载器本地根下空子目录 delete-dir (recursive=false) 成功
	dirRes, err := cli.DeleteStorageDirectory(ctx, pluginsdk.DeleteStorageDirectoryRequest{
		Storage:   "local",
		Path:      dlEmptyDir,
		Recursive: false,
	})
	if err != nil || !dirRes.Deleted {
		t.Fatalf("已启用下载器根下空子目录 delete-dir 应成功，实际 res=%+v err=%v", dirRes, err)
	}
	if _, statErr := os.Stat(dlEmptyDir); !os.IsNotExist(statErr) {
		t.Fatalf("空子目录应已被删除，statErr=%v", statErr)
	}

	// 3. 既有 Directories 根下删除保持通过
	libRes, err := cli.DeleteStorageFile(ctx, pluginsdk.DeleteStorageFileRequest{
		Storage: "local",
		Path:    libFile,
	})
	if err != nil || !libRes.Deleted {
		t.Fatalf("既有 Directories 根下 delete-file 应保持成功，实际 res=%+v err=%v", libRes, err)
	}

	// 4. 尝试删除已启用下载器本地根本身（delete-dir 与 delete-file）仍返回 403 HostRejectReasonPolicy
	assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
		Storage:   "local",
		Path:      dlRoot,
		Recursive: false,
	})
	assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
		Storage:      "local",
		Path:         dlRoot,
		Recursive:    true,
		ConfirmToken: pluginsdk.BuildStorageDeleteConfirmToken("local", dlRoot),
	})
	assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
		Storage: "local",
		Path:    dlRoot,
	})
	if _, statErr := os.Stat(dlRoot); statErr != nil {
		t.Fatalf("已启用下载器本地根本身绝不能被删除: %v", statErr)
	}

	// 5. 非空目录 delete-dir (recursive=false) 返回 400；recursive=true 缺/错 confirm_token 返回 400；有效 token 成功
	if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
		Storage:   "local",
		Path:      dlNonEmptyDir,
		Recursive: false,
	}); code != http.StatusBadRequest {
		t.Fatalf("下载器根下非空目录 recursive=false 应返回 400，实际 %d", code)
	}
	for _, badTok := range []string{"", "invalid-token"} {
		if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
			Storage:      "local",
			Path:         dlNonEmptyDir,
			Recursive:    true,
			ConfirmToken: badTok,
		}); code != http.StatusBadRequest {
			t.Fatalf("下载器根下非空目录 recursive=true confirm_token=%q 应返回 400，实际 %d", badTok, code)
		}
	}
	if _, statErr := os.Stat(dlNonEmptyChild); statErr != nil {
		t.Fatalf("被拦截的非空目录内容应完好无损: %v", statErr)
	}
	recRes, err := cli.DeleteStorageDirectory(ctx, pluginsdk.DeleteStorageDirectoryRequest{
		Storage:      "local",
		Path:         dlNonEmptyDir,
		Recursive:    true,
		ConfirmToken: pluginsdk.BuildStorageDeleteConfirmToken("local", dlNonEmptyDir),
	})
	if err != nil || !recRes.Deleted {
		t.Fatalf("携带有效 confirm_token 递归删除下载器根下非空目录应成功，实际 res=%+v err=%v", recRes, err)
	}

	// 6. 下载器根下符号链接、父目录软链逃逸、敏感文件一律返回 403 HostRejectReasonPolicy
	for _, blockedFile := range []string{
		dlLinkInside,
		dlLinkEscapeFile,
		dlLinkDanglingEscape,
		filepath.Join(dlLinkEscapeDir, "secret.txt"),
		dlSensitiveEnv,
		outsideFile,
		filepath.Join(outsideDir, "not_exists.mkv"),
	} {
		assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
			Storage: "local",
			Path:    blockedFile,
		})
	}
	assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
		Storage:   "local",
		Path:      dlLinkEscapeDir,
		Recursive: false,
	})
	if _, statErr := os.Stat(outsideFile); statErr != nil {
		t.Fatalf("外部文件不应被删除: %v", statErr)
	}
	if _, statErr := os.Stat(dlInsideReal); statErr != nil {
		t.Fatalf("软链指向的内部真实文件不应被删除: %v", statErr)
	}
	if _, statErr := os.Lstat(dlLinkInside); statErr != nil {
		t.Fatalf("符号链接本身也不应被删除: %v", statErr)
	}

	// 7. 下载器允许根内不存在的目标仍返回 404（区分根外 403）
	if code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
		Storage: "local",
		Path:    filepath.Join(dlRoot, "ShowA", "missing.mkv"),
	}); code != http.StatusNotFound {
		t.Fatalf("允许根内不存在路径应返回 404，实际 %d", code)
	}
}

func TestIssue610_StorageDeleteDisabledSensitiveNestedAndPermissions(t *testing.T) {
	base := newIssue510TestBaseDir(t)
	cfgDir := filepath.Join(base, "config")
	pluginsDir := filepath.Join(base, "plugins_custom")
	parentRoot := filepath.Join(base, "pool")
	nestedDLRoot := filepath.Join(parentRoot, "downloads_nested")
	enabledDLRoot := filepath.Join(base, "enabled_dl")
	enabledMappedRoot := filepath.Join(base, "enabled_mapped")
	disabledDLRoot := filepath.Join(base, "disabled_dl")

	for _, d := range []string{cfgDir, pluginsDir, parentRoot, nestedDLRoot, enabledDLRoot, enabledMappedRoot, disabledDLRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	enabledFile := filepath.Join(enabledDLRoot, "ok.mkv")
	mappedEmptyDir := filepath.Join(enabledMappedRoot, "empty_sub")
	disabledFile := filepath.Join(disabledDLRoot, "keep.mkv")
	disabledEmptyDir := filepath.Join(disabledDLRoot, "empty_sub")
	cfgFile := filepath.Join(cfgDir, "user.db")
	pluginFile := filepath.Join(pluginsDir, "demo.bin")

	mustWriteIssue510File(t, enabledFile, []byte("ok"))
	if err := os.MkdirAll(mappedEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteIssue510File(t, disabledFile, []byte("keep-disabled"))
	if err := os.MkdirAll(disabledEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteIssue510File(t, cfgFile, []byte("db"))
	mustWriteIssue510File(t, pluginFile, []byte("bin"))

	// A. SystemConfig["Downloaders"] 回退：已启用下载器（含 path_mapping）可删，未启用与误配敏感根（/, /etc, ConfigDir, PluginsDir）均 403
	t.Run("system_config_downloaders_enabled_disabled_and_sensitive", func(t *testing.T) {
		sockPath, token, mgr, _ := startPhase2BridgeTestServer(
			t,
			cfgDir,
			Capabilities{
				Directories: &phase2StubDirectoryGW{
					dirs: []pluginsdk.DirectoryMapping{
						{Name: "pool", Storage: "local", DownloadPath: parentRoot},
					},
				},
				SystemConfig: &issue510StubSysConfig{
					vals: map[string]any{
						"Downloaders": []map[string]any{
							{
								"name":         "qb-enabled",
								"enabled":      true,
								"save_path":    enabledDLRoot,
								"path_mapping": "/remote/dl:" + enabledMappedRoot,
							},
							{
								"name":      "qb-nested",
								"enabled":   true,
								"save_path": nestedDLRoot,
							},
							{
								"name":      "qb-disabled",
								"enabled":   false,
								"save_path": disabledDLRoot,
							},
							{
								"name":      "qb-bad-roots",
								"enabled":   true,
								"save_path": "/",
								"config": map[string]any{
									"bt_save_path":  "/etc",
									"download_root": cfgDir,
									"path_mapping":  "/remote/p:" + pluginsDir,
								},
							},
						},
					},
				},
			},
			[]string{pluginsdk.PermStorageDelete},
			[]string{pluginsdk.PermStorageDelete},
		)
		mgr.cfg.PluginsDir = pluginsDir
		cli := pluginsdk.NewHostClient(sockPath, token)
		ctx := context.Background()

		// 已启用 save_path 子文件 & path_mapping 空子目录可删
		if res, err := cli.DeleteStorageFile(ctx, pluginsdk.DeleteStorageFileRequest{Storage: "local", Path: enabledFile}); err != nil || !res.Deleted {
			t.Fatalf("已启用下载器 save_path 子文件应可删: res=%+v err=%v", res, err)
		}
		if res, err := cli.DeleteStorageDirectory(ctx, pluginsdk.DeleteStorageDirectoryRequest{Storage: "local", Path: mappedEmptyDir, Recursive: false}); err != nil || !res.Deleted {
			t.Fatalf("已启用下载器 path_mapping 空子目录应可删: res=%+v err=%v", res, err)
		}

		// 未启用下载器根下文件与目录一律 403 HostRejectReasonPolicy
		assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
			Storage: "local",
			Path:    disabledFile,
		})
		assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
			Storage:   "local",
			Path:      disabledEmptyDir,
			Recursive: false,
		})
		if _, err := os.Stat(disabledFile); err != nil {
			t.Fatalf("未启用下载器文件不应被删除: %v", err)
		}

		// 嵌套根场景：即使 nestedDLRoot 位于 parentRoot 内，也不允许删除 nestedDLRoot 本身（也不允许删除 parentRoot 本身）
		assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
			Storage:   "local",
			Path:      nestedDLRoot,
			Recursive: false,
		})
		assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-dir", pluginsdk.DeleteStorageDirectoryRequest{
			Storage:   "local",
			Path:      parentRoot,
			Recursive: false,
		})

		// 误配为敏感目录（/、/etc、ConfigDir、PluginsDir）一律 403 HostRejectReasonPolicy
		for _, badPath := range []string{"/", "/etc/hosts", cfgFile, pluginFile} {
			assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
				Storage: "local",
				Path:    badPath,
			})
		}
		if _, err := os.Stat(cfgFile); err != nil {
			t.Fatalf("ConfigDir 文件不应被删除: %v", err)
		}
		if _, err := os.Stat(pluginFile); err != nil {
			t.Fatalf("PluginsDir 文件不应被删除: %v", err)
		}
	})

	// B. 仅配置敏感根时 allowlist 为空，fail-closed 返回 403 HostRejectReasonPolicy
	t.Run("only_sensitive_roots_fail_closed", func(t *testing.T) {
		linkToEtc := filepath.Join(base, "link_etc")
		_ = os.Symlink("/etc", linkToEtc)
		sockPath, token, _, _ := startPhase2BridgeTestServer(
			t,
			cfgDir,
			Capabilities{
				Directories: &phase2StubDirectoryGW{
					dirs: []pluginsdk.DirectoryMapping{
						{Name: "bad1", Storage: "local", DownloadPath: "/"},
						{Name: "bad2", Storage: "local", LibraryStorage: "local", LibraryPath: "/etc"},
						{Name: "bad3", Storage: "local", DownloadPath: cfgDir},
						{Name: "bad4", Storage: "local", DownloadPath: linkToEtc},
					},
				},
				Downloader: &stubDownloaderLocalRootGW{
					roots: []string{"/", "/etc", cfgDir, linkToEtc},
				},
			},
			[]string{pluginsdk.PermStorageDelete},
			[]string{pluginsdk.PermStorageDelete},
		)
		assertIssue610PolicyBlocked(t, sockPath, token, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
			Storage: "local",
			Path:    disabledFile,
		})
	})

	// C. 权限门槛不变：未授予 storage:delete 返回 ErrForbidden（非 ErrPolicyBlocked）
	t.Run("permission_gate_unchanged", func(t *testing.T) {
		permFile := filepath.Join(enabledDLRoot, "perm_check.mkv")
		mustWriteIssue510File(t, permFile, []byte("perm"))
		sockPath, token, _, _ := startPhase2BridgeTestServer(
			t,
			cfgDir,
			Capabilities{
				Downloader: &stubDownloaderLocalRootGW{roots: []string{enabledDLRoot}},
			},
			[]string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite, pluginsdk.PermStorageMove},
			[]string{pluginsdk.PermStorageRead, pluginsdk.PermStorageWrite, pluginsdk.PermStorageMove},
		)
		cli := pluginsdk.NewHostClient(sockPath, token)
		_, err := cli.DeleteStorageFile(context.Background(), pluginsdk.DeleteStorageFileRequest{
			Storage: "local",
			Path:    permFile,
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) || errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("未授予 storage:delete 应返回纯 403 ErrForbidden（非 ErrPolicyBlocked），实际: %v", err)
		}
		if _, statErr := os.Stat(permFile); statErr != nil {
			t.Fatalf("权限拦截后目标文件不应被删除: %v", statErr)
		}
	})

	// D. DownloaderLocalRootProvider 返回错误时按 collectReadableLocalAllowedRoots 语义 fail-closed 报错且不删文件
	t.Run("downloader_root_provider_error_fail_closed", func(t *testing.T) {
		errFile := filepath.Join(parentRoot, "keep_on_err.mkv")
		mustWriteIssue510File(t, errFile, []byte("keep"))
		sockPath, token, _, _ := startPhase2BridgeTestServer(
			t,
			cfgDir,
			Capabilities{
				Directories: &phase2StubDirectoryGW{
					dirs: []pluginsdk.DirectoryMapping{
						{Name: "pool", Storage: "local", DownloadPath: parentRoot},
					},
				},
				Downloader: &issue610ErrDownloaderRootGW{err: errors.New("downloader config store unavailable")},
			},
			[]string{pluginsdk.PermStorageDelete},
			[]string{pluginsdk.PermStorageDelete},
		)
		code, _ := doPhase2RawUDS(t, sockPath, token, http.MethodPost, "/host/v1/storage/delete-file", pluginsdk.DeleteStorageFileRequest{
			Storage: "local",
			Path:    errFile,
		})
		if code != http.StatusInternalServerError {
			t.Fatalf("下载器根采集出错时期望 HTTP 500 fail-closed，实际 %d", code)
		}
		if _, statErr := os.Stat(errFile); statErr != nil {
			t.Fatalf("错误时绝不能删除文件: %v", statErr)
		}
	})
}
