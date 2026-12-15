package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveRestartExecutable(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "mp-neo")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}

	// 1. 常规路径直接命中
	got, err := resolveRestartExecutable(func() (string, error) { return binPath, nil }, nil)
	if err != nil || got != binPath {
		t.Fatalf("常规路径解析失败: got=%q err=%v", got, err)
	}

	// 2. Linux 热替换后 /proc/self/exe 带 " (deleted)" 后缀时，应自动去掉后缀定位新二进制
	got, err = resolveRestartExecutable(func() (string, error) { return binPath + " (deleted)", nil }, nil)
	if err != nil || got != binPath {
		t.Fatalf("deleted 后缀解析失败: got=%q err=%v", got, err)
	}

	// 3. os.Executable 失败时回退 args[0]
	got, err = resolveRestartExecutable(func() (string, error) { return "", errors.New("procfs unavailable") }, []string{binPath})
	if err != nil || got != binPath {
		t.Fatalf("args[0] 回退失败: got=%q err=%v", got, err)
	}

	// 4. 全都不存在时返回明确错误
	if _, err := resolveRestartExecutable(func() (string, error) { return filepath.Join(dir, "missing"), nil }, nil); err == nil {
		t.Fatal("不存在的可执行文件应返回错误")
	}
}
