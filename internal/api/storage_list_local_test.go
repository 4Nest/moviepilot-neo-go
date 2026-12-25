package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

func newLocalStorageListTestServer(t testing.TB) (*Server, string, string) {
	t.Helper()
	root := t.TempDir()
	cfgDir := filepath.Join(root, "mp-config")
	mediaDir := filepath.Join(root, "media")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbFile := filepath.Join(cfgDir, "user.db")
	if err := os.WriteFile(dbFile, []byte("sqlite-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(Dependencies{
		Config: &config.Manager{
			Bootstrap: &config.BootstrapConfig{
				ConfigDir:    cfgDir,
				DBSQLitePath: dbFile,
			},
		},
	})
	return srv, mediaDir, cfgDir
}

func postLocalStorageList(t testing.TB, srv *Server, path string) (*httptest.ResponseRecorder, []map[string]any) {
	t.Helper()
	bodyBytes, err := json.Marshal(map[string]any{
		"storage": "local",
		"type":    "dir",
		"name":    filepath.Base(path),
		"path":    path,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewReader(bodyBytes))
	rec := httptest.NewRecorder()
	srv.handleStorageList(rec, req)
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("解析响应失败: %v body=%s", err, rec.Body.String())
	}
	return rec, items
}

func TestHandleStorageListLocalSymlinksAndSecurity(t *testing.T) {
	srv, mediaDir, cfgDir := newLocalStorageListTestServer(t)

	// 准备目标资源
	targetsDir := filepath.Join(mediaDir, "targets")
	subDir := filepath.Join(targetsDir, "Season01")
	sshDir := filepath.Join(mediaDir, ".ssh")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(subDir, "Demo.S01E01.1080p.mkv")
	realPayload := []byte("0123456789abcdef0123456789abcdef") // 32 bytes
	if err := os.WriteFile(realFile, realPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	realFile2 := filepath.Join(subDir, "Demo.S01E02.1080p.mkv")
	if err := os.WriteFile(realFile2, []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretCfgFile := filepath.Join(cfgDir, "secret.txt")
	if err := os.WriteFile(secretCfgFile, []byte("top-secret-config-data-1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	pemFile := filepath.Join(targetsDir, "tls.pem")
	if err := os.WriteFile(pemFile, []byte("private-key-material"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshKeyFile := filepath.Join(sshDir, "note.txt")
	if err := os.WriteFile(sshKeyFile, []byte("ssh-dir-file"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 准备中继目录用于嵌套相对路径软链
	relayDir := filepath.Join(mediaDir, "relay")
	if err := os.MkdirAll(relayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	relayHop := filepath.Join(relayDir, "hop.mkv")
	if err := os.Symlink(filepath.Join("..", "targets", "Season01", "Demo.S01E01.1080p.mkv"), relayHop); err != nil {
		t.Fatal(err)
	}

	// 构造待列举目录
	listDir := filepath.Join(mediaDir, "list")
	if err := os.MkdirAll(filepath.Join(listDir, "normal_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(listDir, "plain.mkv"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 有效文件软链（绝对路径 + 重复指向同一目标）
	if err := os.Symlink(realFile, filepath.Join(listDir, "sym_file_abs_1.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, filepath.Join(listDir, "sym_file_abs_2.mkv")); err != nil {
		t.Fatal(err)
	}
	// 有效文件软链（相对路径）
	if err := os.Symlink(filepath.Join("..", "targets", "Season01", "Demo.S01E02.1080p.mkv"), filepath.Join(listDir, "sym_file_rel.mkv")); err != nil {
		t.Fatal(err)
	}
	// 嵌套相对路径多级软链
	if err := os.Symlink(filepath.Join("..", "relay", "hop.mkv"), filepath.Join(listDir, "sym_nested_rel.mkv")); err != nil {
		t.Fatal(err)
	}
	// 有效目录软链
	if err := os.Symlink(subDir, filepath.Join(listDir, "sym_dir")); err != nil {
		t.Fatal(err)
	}
	// 断链（悬空软链）
	if err := os.Symlink(filepath.Join(subDir, "missing.mkv"), filepath.Join(listDir, "sym_broken.mkv")); err != nil {
		t.Fatal(err)
	}
	// 循环软链
	loopA := filepath.Join(listDir, "sym_loop_a")
	loopB := filepath.Join(listDir, "sym_loop_b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	// 越界指向 ConfigDir 受保护目录与敏感文件
	if err := os.Symlink(secretCfgFile, filepath.Join(listDir, "sym_escape_cfg_file.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cfgDir, filepath.Join(listDir, "sym_escape_cfg_dir")); err != nil {
		t.Fatal(err)
	}
	// 指向系统敏感路径 (/etc)
	if err := os.Symlink("/etc", filepath.Join(listDir, "sym_escape_etc")); err != nil {
		t.Fatal(err)
	}
	// 指向敏感扩展名文件 (*.pem) 和敏感路径段 (.ssh)
	if err := os.Symlink(pemFile, filepath.Join(listDir, "sym_escape_pem.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sshKeyFile, filepath.Join(listDir, "sym_escape_ssh.mkv")); err != nil {
		t.Fatal(err)
	}
	// 软链自身名称就是敏感文件名 (.env)
	if err := os.Symlink(realFile, filepath.Join(listDir, ".env")); err != nil {
		t.Fatal(err)
	}
	// 指向普通文件但带尾部斜杠的无效软链（POSIX 下 os.Stat 返回 ENOTDIR）
	if err := os.Symlink(realFile+"/", filepath.Join(listDir, "sym_trailing_slash_file")); err != nil {
		t.Fatal(err)
	}

	rec, items := postLocalStorageList(t, srv, listDir)
	if rec.Code != http.StatusOK {
		t.Fatalf("storage/list 返回异常: %d body=%s", rec.Code, rec.Body.String())
	}

	byName := make(map[string]map[string]any, len(items))
	for _, it := range items {
		name, _ := it["name"].(string)
		byName[name] = it
	}

	// 1. 普通文件校验
	plain := byName["plain.mkv"]
	if plain == nil || plain["storage"] != "local" || plain["type"] != "file" ||
		plain["basename"] != "plain.mkv" || plain["extension"] != "mkv" ||
		int64(plain["size"].(float64)) != 5 || plain["path"] != filepath.Join(listDir, "plain.mkv") {
		t.Fatalf("普通文件字段不符合预期: %+v", plain)
	}
	if _, has := plain["is_symlink"]; has {
		t.Fatalf("普通文件不应包含 is_symlink 字段: %+v", plain)
	}
	if _, has := plain["broken_symlink"]; has {
		t.Fatalf("普通文件不应包含 broken_symlink 字段: %+v", plain)
	}

	// 2. 普通目录校验
	nd := byName["normal_dir"]
	if nd == nil || nd["type"] != "dir" || nd["extension"] != "" {
		t.Fatalf("普通目录字段不符合预期: %+v", nd)
	}

	// 3. 有效文件软链（含重复指向同目标、相对路径、嵌套多级相对路径）
	for _, tc := range []struct {
		name string
		size int64
	}{
		{"sym_file_abs_1.mkv", int64(len(realPayload))},
		{"sym_file_abs_2.mkv", int64(len(realPayload))},
		{"sym_file_rel.mkv", 10},
		{"sym_nested_rel.mkv", int64(len(realPayload))},
	} {
		it := byName[tc.name]
		if it == nil {
			t.Fatalf("缺少软链接条目: %s", tc.name)
		}
		if it["type"] != "file" || it["is_symlink"] != true {
			t.Fatalf("有效文件软链 %s 类型/标记异常: %+v", tc.name, it)
		}
		if _, hasBroken := it["broken_symlink"]; hasBroken {
			t.Fatalf("有效文件软链 %s 不应标记 broken_symlink: %+v", tc.name, it)
		}
		if int64(it["size"].(float64)) != tc.size {
			t.Fatalf("有效文件软链 %s 应返回目标真实大小 %d，实际=%v", tc.name, tc.size, it["size"])
		}
	}

	// 4. 有效目录软链
	sdir := byName["sym_dir"]
	if sdir == nil || sdir["type"] != "dir" || sdir["is_symlink"] != true {
		t.Fatalf("有效目录软链异常: %+v", sdir)
	}
	if _, hasBroken := sdir["broken_symlink"]; hasBroken {
		t.Fatalf("有效目录软链不应标记 broken_symlink: %+v", sdir)
	}

	// 5. 断链、循环软链、受保护目录/敏感文件逃逸软链均必须标记 broken_symlink=true 且不得泄露目标目录类型/真实内容大小
	for _, blockedName := range []string{
		"sym_broken.mkv",
		"sym_loop_a",
		"sym_loop_b",
		"sym_escape_cfg_file.mkv",
		"sym_escape_cfg_dir",
		"sym_escape_etc",
		"sym_escape_pem.mkv",
		"sym_escape_ssh.mkv",
		".env",
		"sym_trailing_slash_file",
	} {
		it := byName[blockedName]
		if it == nil {
			t.Fatalf("缺少条目: %s", blockedName)
		}
		if it["is_symlink"] != true || it["broken_symlink"] != true {
			t.Fatalf("非法/断链/越界软链 %s 必须标记 is_symlink=true & broken_symlink=true: %+v", blockedName, it)
		}
		if it["type"] != "file" {
			t.Fatalf("被拦截或断链的软链 %s 不得暴露目标目录类型(type 应回退 file): %+v", blockedName, it)
		}
	}

	// 6. 请求目录本身通过软链访问时，内部相对软链依然按真实父目录正确解析
	aliasDir := filepath.Join(mediaDir, "alias_list")
	if err := os.Symlink(listDir, aliasDir); err != nil {
		t.Fatal(err)
	}
	recAlias, aliasItems := postLocalStorageList(t, srv, aliasDir)
	if recAlias.Code != http.StatusOK {
		t.Fatalf("通过软链父目录列目录失败: %d %s", recAlias.Code, recAlias.Body.String())
	}
	aliasMap := make(map[string]map[string]any, len(aliasItems))
	for _, it := range aliasItems {
		aliasMap[it["name"].(string)] = it
	}
	if it := aliasMap["sym_file_rel.mkv"]; it == nil || it["is_symlink"] != true || it["broken_symlink"] != nil || int64(it["size"].(float64)) != 10 {
		t.Fatalf("通过软链父目录解析相对软链异常: %+v", it)
	}
	if it := aliasMap["sym_file_rel.mkv"]; it["path"] != filepath.Join(aliasDir, "sym_file_rel.mkv") {
		t.Fatalf("通过软链父目录返回的条目 path 应保留请求路径前缀: %+v", it)
	}

	// 7. 直接列出受保护目录本身必须返回 403
	recCfg, _ := postLocalStorageList(t, srv, cfgDir)
	if recCfg.Code != http.StatusForbidden {
		t.Fatalf("直接列出 ConfigDir 必须返回 403，实际=%d body=%s", recCfg.Code, recCfg.Body.String())
	}
}

func BenchmarkHandleStorageListLocal(b *testing.B) {
	cases := []struct {
		name  string
		setup func(b *testing.B, mediaDir string) string
		want  int
	}{
		{
			name: "1000_regular_files",
			want: 1000,
			setup: func(b *testing.B, mediaDir string) string {
				dir := filepath.Join(mediaDir, "reg_1000")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				for i := 1; i <= 1000; i++ {
					p := filepath.Join(dir, fmt.Sprintf("Demo.S01E%05d.1080p.mkv", i))
					if err := os.WriteFile(p, nil, 0o644); err != nil {
						b.Fatal(err)
					}
				}
				return dir
			},
		},
		{
			name: "10000_regular_files",
			want: 10000,
			setup: func(b *testing.B, mediaDir string) string {
				dir := filepath.Join(mediaDir, "reg_10000")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				for i := 1; i <= 10000; i++ {
					p := filepath.Join(dir, fmt.Sprintf("Demo.S01E%05d.1080p.mkv", i))
					if err := os.WriteFile(p, nil, 0o644); err != nil {
						b.Fatal(err)
					}
				}
				return dir
			},
		},
		{
			name: "100_symlinks_same_target",
			want: 100,
			setup: func(b *testing.B, mediaDir string) string {
				dir := filepath.Join(mediaDir, "sym_same_100")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				target := filepath.Join(mediaDir, "shared_target_100.mkv")
				if err := os.WriteFile(target, []byte("demo-content"), 0o644); err != nil {
					b.Fatal(err)
				}
				for i := 1; i <= 100; i++ {
					p := filepath.Join(dir, fmt.Sprintf("Demo.S01E%05d.1080p.mkv", i))
					if err := os.Symlink(target, p); err != nil {
						b.Fatal(err)
					}
				}
				return dir
			},
		},
		{
			name: "1000_symlinks_same_target",
			want: 1000,
			setup: func(b *testing.B, mediaDir string) string {
				dir := filepath.Join(mediaDir, "sym_same_1000")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				target := filepath.Join(mediaDir, "shared_target_1000.mkv")
				if err := os.WriteFile(target, []byte("demo-content"), 0o644); err != nil {
					b.Fatal(err)
				}
				for i := 1; i <= 1000; i++ {
					p := filepath.Join(dir, fmt.Sprintf("Demo.S01E%05d.1080p.mkv", i))
					if err := os.Symlink(target, p); err != nil {
						b.Fatal(err)
					}
				}
				return dir
			},
		},
		{
			name: "1000_symlinks_distinct_targets",
			want: 1000,
			setup: func(b *testing.B, mediaDir string) string {
				srcDir := filepath.Join(mediaDir, "sym_src_1000")
				dir := filepath.Join(mediaDir, "sym_dist_1000")
				if err := os.MkdirAll(srcDir, 0o755); err != nil {
					b.Fatal(err)
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				for i := 1; i <= 1000; i++ {
					target := filepath.Join(srcDir, fmt.Sprintf("Source.S01E%05d.mkv", i))
					if err := os.WriteFile(target, []byte("demo-content"), 0o644); err != nil {
						b.Fatal(err)
					}
					link := filepath.Join(dir, fmt.Sprintf("Demo.S01E%05d.1080p.mkv", i))
					if err := os.Symlink(target, link); err != nil {
						b.Fatal(err)
					}
				}
				return dir
			},
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			srv, mediaDir, _ := newLocalStorageListTestServer(b)
			dir := tc.setup(b, mediaDir)
			payload, err := json.Marshal(map[string]any{
				"storage": "local",
				"type":    "dir",
				"name":    filepath.Base(dir),
				"path":    dir,
			})
			if err != nil {
				b.Fatal(err)
			}

			// 预热并校验一次结果数量与标记
			warmReq := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewReader(payload))
			warmRec := httptest.NewRecorder()
			srv.handleStorageList(warmRec, warmReq)
			if warmRec.Code != http.StatusOK {
				b.Fatalf("warmup failed: %d %s", warmRec.Code, warmRec.Body.String())
			}
			var items []map[string]any
			if err := json.Unmarshal(warmRec.Body.Bytes(), &items); err != nil {
				b.Fatal(err)
			}
			if len(items) != tc.want {
				b.Fatalf("want %d items, got %d", tc.want, len(items))
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/storage/list", bytes.NewReader(payload))
				rec := httptest.NewRecorder()
				srv.handleStorageList(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("unexpected status: %d", rec.Code)
				}
			}
		})
	}
}
