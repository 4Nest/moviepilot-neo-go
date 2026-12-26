package domain_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestPathGuardBlocksTraversalAndSensitiveDirs(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	defaultStrm := filepath.Join(cfgDir, "strm")
	mediaDir := filepath.Join(tmp, "media")
	if err := os.MkdirAll(defaultStrm, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := domain.PathGuardOptions{
		ProtectedDirs: []string{cfgDir},
	}

	// 1. 相对路径与 .. 路径穿越拦截
	if _, code, _ := domain.ValidateSafeLocalPath("../../etc/passwd", opts); code != domain.PathStatusForbidden {
		t.Fatalf("expected 403 for .. traversal, got %d", code)
	}
	if _, code, _ := domain.ValidateSafeLocalPath("relative/path", opts); code != domain.PathStatusBadRequest {
		t.Fatalf("expected 400 for relative path, got %d", code)
	}

	// 2. /config 与动态 ConfigDir 拦截
	if _, code, _ := domain.ValidateSafeLocalPath("/config/evil", opts); code != domain.PathStatusForbidden {
		t.Fatalf("expected 403 for /config/evil, got %d", code)
	}
	if _, code, _ := domain.ValidateSafeLocalPath(filepath.Join(cfgDir, "bt-probe"), opts); code != domain.PathStatusForbidden {
		t.Fatalf("expected 403 for cfgDir child, got %d", code)
	}

	// 3. 符号链接逃逸拦截
	sym := filepath.Join(mediaDir, "link-to-cfg")
	if err := os.Symlink(cfgDir, sym); err == nil {
		if _, code, _ := domain.ValidateSafeLocalPath(filepath.Join(sym, "user.db"), opts); code != domain.PathStatusForbidden {
			t.Fatalf("expected 403 for symlink escape, got %d", code)
		}
	}

	// 4. STRM 专属 AllowedSubtrees 仅豁免 defaultStrm，仍封禁 cfgDir 其他子目录
	strmOpts := domain.PathGuardOptions{
		ProtectedDirs:   []string{cfgDir},
		AllowedSubtrees: []string{defaultStrm},
	}
	if _, code, msg := domain.ValidateSafeLocalPath(filepath.Join(defaultStrm, "Movies"), strmOpts); code != domain.PathStatusOK {
		t.Fatalf("expected defaultStrm child allowed, got %d %s", code, msg)
	}
	if _, code, _ := domain.ValidateSafeLocalPath(filepath.Join(cfgDir, "bt-strm-probe"), strmOpts); code != domain.PathStatusForbidden {
		t.Fatalf("expected 403 for non-strm cfgDir child, got %d", code)
	}

	// 5. ValidatePathStrictlyUnderRoots 根目录 containment 校验
	if _, err := domain.ValidatePathStrictlyUnderRoots(filepath.Join(defaultStrm, "A/B.strm"), defaultStrm); err != nil {
		t.Fatalf("expected child under defaultStrm valid, got %v", err)
	}
	if _, err := domain.ValidatePathStrictlyUnderRoots(filepath.Join(cfgDir, "strm-delete-probe/evil.strm"), defaultStrm); err == nil {
		t.Fatalf("expected path outside defaultStrm rejected")
	}
}

func TestHasDotDotSegmentPrecision(t *testing.T) {
	mustBlock := []string{"..", "../etc/passwd", "/a/../b", `a\..\b`, `..\secret`, "/a/.."}
	for _, p := range mustBlock {
		if !domain.HasDotDotSegment(p) {
			t.Fatalf("expected HasDotDotSegment(%q) = true", p)
		}
	}
	mustAllow := []string{"/media/Movie..2024.mkv", "/media/.../file.mkv", "/media/a.b/c", ""}
	for _, p := range mustAllow {
		if domain.HasDotDotSegment(p) {
			t.Fatalf("expected HasDotDotSegment(%q) = false", p)
		}
	}
}

func TestCompiledAndLocalDirPathGuardEquivalenceAndBoundaries(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	strmDir := filepath.Join(cfgDir, "strm")
	mediaDir := filepath.Join(tmp, "media")
	subDir := filepath.Join(mediaDir, "Season01")
	listDir := filepath.Join(mediaDir, "list")
	if err := os.MkdirAll(strmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(listDir, 0o755); err != nil {
		t.Fatal(err)
	}

	dbFile := filepath.Join(cfgDir, "user.db")
	if err := os.WriteFile(dbFile, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgSecret := filepath.Join(cfgDir, "secret.conf")
	if err := os.WriteFile(cfgSecret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	strmTarget := filepath.Join(strmDir, "ok.strm")
	if err := os.WriteFile(strmTarget, []byte("http://example.invalid/stream"), 0o644); err != nil {
		t.Fatal(err)
	}
	mediaFile := filepath.Join(subDir, "Episode.01.mkv")
	if err := os.WriteFile(mediaFile, []byte("video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. AllowedSubtrees 场景：允许子树内合法软链放行，跳出允许子树到 ProtectedDirs 其他位置必须拦截
	strmOkLink := filepath.Join(strmDir, "link_in_strm.strm")
	if err := os.Symlink(strmTarget, strmOkLink); err != nil {
		t.Fatal(err)
	}
	strmEscapeLink := filepath.Join(strmDir, "link_escape_cfg.strm")
	if err := os.Symlink(cfgSecret, strmEscapeLink); err != nil {
		t.Fatal(err)
	}
	strmOpts := domain.PathGuardOptions{
		ProtectedDirs:   []string{cfgDir},
		ProtectedFiles:  []string{dbFile},
		AllowedSubtrees: []string{strmDir},
	}
	strmGuard := domain.CompilePathGuard(strmOpts)
	strmDirGuard := strmGuard.NewLocalDirPathGuard(strmDir)
	if info, ok := strmDirGuard.InspectSymlinkEntry(strmOkLink); !ok || info == nil || info.Size() != int64(len("http://example.invalid/stream")) {
		t.Fatalf("AllowedSubtrees 内合法软链应放行并读取真实大小，实际 ok=%v info=%v", ok, info)
	}
	if info, ok := strmDirGuard.InspectSymlinkEntry(strmEscapeLink); ok || info != nil {
		t.Fatalf("从 AllowedSubtrees 跳出至 ProtectedDirs 的软链必须被拦截，实际 ok=%v", ok)
	}

	// 2. firstHopCache 命中场景：即使两个软链指向同一个合法目标，若其中一条软链自身位于受保护目录（且不在 AllowedSubtrees 内），也必须被拦截
	cfgOtherDir := filepath.Join(cfgDir, "other")
	if err := os.MkdirAll(cfgOtherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	normalLink := filepath.Join(listDir, "normal_same_target.mkv")
	if err := os.Symlink(mediaFile, normalLink); err != nil {
		t.Fatal(err)
	}
	selfInProtectedDirLink := filepath.Join(cfgOtherDir, "link_inside_protected_dir.mkv")
	if err := os.Symlink(mediaFile, selfInProtectedDirLink); err != nil {
		t.Fatal(err)
	}
	baseOpts := domain.PathGuardOptions{
		ProtectedDirs:  []string{cfgDir},
		ProtectedFiles: []string{dbFile},
	}
	baseGuard := domain.CompilePathGuard(baseOpts)
	listDirGuard := baseGuard.NewLocalDirPathGuard(listDir)
	// 先让 normalLink 写入 firstHopCache，再检查位于受保护目录内的同目标软链
	if info, ok := listDirGuard.InspectSymlinkEntry(normalLink); !ok || info == nil || info.Size() != int64(len("video-bytes")) {
		t.Fatalf("普通合法软链应放行，实际 ok=%v", ok)
	}
	if info, ok := listDirGuard.InspectSymlinkEntry(selfInProtectedDirLink); ok || info != nil {
		t.Fatalf("位于 ProtectedDirs 内的软链即使命中同目标缓存也必须被拦截")
	}

	// 3. 尾部带斜杠的软链：指向目录放行，指向普通文件拒绝
	dirSlashLink := filepath.Join(listDir, "dir_with_slash")
	if err := os.Symlink(subDir+string(os.PathSeparator), dirSlashLink); err != nil {
		t.Fatal(err)
	}
	fileSlashLink := filepath.Join(listDir, "file_with_slash")
	if err := os.Symlink(mediaFile+string(os.PathSeparator), fileSlashLink); err != nil {
		t.Fatal(err)
	}
	if info, ok := listDirGuard.InspectSymlinkEntry(dirSlashLink); !ok || info == nil || !info.IsDir() {
		t.Fatalf("指向目录且带尾部斜杠的软链应放行并识别为目录，实际 ok=%v info=%v", ok, info)
	}
	if info, ok := listDirGuard.InspectSymlinkEntry(fileSlashLink); ok || info != nil {
		t.Fatalf("指向普通文件但带尾部斜杠的软链应判为失效(ok=false)")
	}

	// 4. CompiledPathGuard.ValidateSafeLocalPath 与 ValidateSafeLocalPath 行为等价校验
	checkCases := []struct {
		path string
		opts domain.PathGuardOptions
	}{
		{"", domain.PathGuardOptions{AllowRootList: true}},
		{"", domain.PathGuardOptions{AllowRootList: false}},
		{"/", domain.PathGuardOptions{AllowRootList: true}},
		{"/", domain.PathGuardOptions{AllowRootList: false}},
		{filepath.Join(mediaDir, "missing.mkv"), domain.PathGuardOptions{MustExist: true, ProtectedDirs: []string{cfgDir}}},
		{mediaFile, domain.PathGuardOptions{MustExist: true, ProtectedDirs: []string{cfgDir}}},
		{strmOkLink, strmOpts},
		{strmEscapeLink, strmOpts},
		{selfInProtectedDirLink, baseOpts},
		{"/etc/hosts", baseOpts},
	}
	for _, tc := range checkCases {
		gotPath, gotCode, _ := domain.CompilePathGuard(tc.opts).ValidateSafeLocalPath(tc.path)
		wantPath, wantCode, _ := domain.ValidateSafeLocalPath(tc.path, tc.opts)
		if gotPath != wantPath || gotCode != wantCode {
			t.Fatalf("CompiledPathGuard 与 ValidateSafeLocalPath 行为不一致(%q): got=(%q,%d) want=(%q,%d)",
				tc.path, gotPath, gotCode, wantPath, wantCode)
		}
	}
}

func TestPathGuardBlocksSymlinkToRoot(t *testing.T) {
	tmp := t.TempDir()
	symToRoot := filepath.Join(tmp, "sym_to_root")
	if err := os.Symlink("/", symToRoot); err != nil {
		t.Fatalf("create symlink to / failed: %v", err)
	}

	// AllowRootList=false 时必须拦截指向 "/" 的符号链接
	if _, code, _ := domain.ValidateSafeLocalPath(symToRoot, domain.PathGuardOptions{AllowRootList: false}); code != domain.PathStatusForbidden {
		t.Fatalf("expected 403 for symlink to / when AllowRootList=false, got %d", code)
	}
	if _, code, _ := domain.CompilePathGuard(domain.PathGuardOptions{AllowRootList: false}).ValidateSafeLocalPath(symToRoot); code != domain.PathStatusForbidden {
		t.Fatalf("expected compiled guard 403 for symlink to / when AllowRootList=false, got %d", code)
	}

	// AllowRootList=true 时允许列出
	if _, code, msg := domain.ValidateSafeLocalPath(symToRoot, domain.PathGuardOptions{AllowRootList: true}); code != domain.PathStatusOK {
		t.Fatalf("expected OK for symlink to / when AllowRootList=true, got %d (%s)", code, msg)
	}

	// LocalDirPathGuard.InspectSymlinkEntry 默认 AllowRootList=false，必须拦截指向 "/" 的符号链接
	dirGuard := domain.CompilePathGuard(domain.PathGuardOptions{}).NewLocalDirPathGuard(tmp)
	if info, ok := dirGuard.InspectSymlinkEntry(symToRoot); ok || info != nil {
		t.Fatalf("expected InspectSymlinkEntry to block symlink to /, got ok=%v info=%v", ok, info)
	}
}
