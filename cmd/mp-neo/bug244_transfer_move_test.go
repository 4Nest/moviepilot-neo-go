package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
)

// TestBug244_LocalDirMoveSymlinkDeleteFailureRollsBackTargetAndErrors 验证 BUG-244：
// 本地目录 move 模式进入 WalkDir 迁移分支时，若源符号链接因只读目录无法删除，
// 必须返回错误并回滚清理刚新建的目标符号链接，严禁静默返回 nil 造成源/目标并存。
func TestBug244_LocalDirMoveSymlinkDeleteFailureRollsBackTargetAndErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 权限可绕过 0555 目录只读限制，跳过只读权限故障注入")
	}

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstDir := filepath.Join(root, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 预先创建目标目录，强制进入 WalkDir 回退分支（避免顶层 os.Rename 直接成功）
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srcLink := filepath.Join(srcDir, "link.mkv")
	linkTarget := filepath.Join(root, "nonexistent-media.mkv")
	if err := os.Symlink(linkTarget, srcLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(srcDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(srcDir, 0o755) }()

	exec := &localTransferExecutor{}
	_, _, err := exec.TransferLocalWithOutcome(context.Background(), srcDir, dstDir, chain.TransferModeLocalMove)
	if err == nil {
		t.Fatalf("BUG-244 回归：move 模式下源符号链接删除失败必须返回错误，实际 err=nil")
	}
	if _, serr := os.Lstat(srcLink); serr != nil {
		t.Fatalf("只读目录中的源符号链接应仍存在: %v", serr)
	}
	dstLink := filepath.Join(dstDir, "link.mkv")
	if _, derr := os.Lstat(dstLink); !os.IsNotExist(derr) {
		t.Fatalf("BUG-244 回归：源链接删除失败时应回滚清理新建的目标链接 %s，实际 lstat err=%v", dstLink, derr)
	}
}
