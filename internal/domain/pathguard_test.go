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
