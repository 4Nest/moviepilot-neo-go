package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue105DirectoryRuleMoveResolutionAndEnvFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	dlRoot := filepath.Join(tmp, "downloads")
	tvLib := filepath.Join(tmp, "media", "TV")
	movieLib := filepath.Join(tmp, "media", "Movie")

	// 1. 规则中 media_type 使用英文别名 "tv"，应能匹配 domain.MediaTypeTV ("电视剧") 并解析为 move
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "MovieRule",
			"download_path":   filepath.Join(dlRoot, "movies"),
			"library_storage": "local",
			"library_path":    movieLib,
			"transfer_type":   "link",
			"media_type":      "movie",
			"monitor_type":    "downloader",
			"priority":        0,
		},
		map[string]any{
			"name":            "TVMoveRule",
			"download_path":   filepath.Join(dlRoot, "tv"),
			"library_storage": "local",
			"library_path":    tvLib,
			"transfer_type":   "move",
			"media_type":      "tv",
			"monitor_type":    "downloader",
			"priority":        1,
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	tvSrc := filepath.Join(dlRoot, "tv", "Example.Show.S01E01.1080p-TestGroup.mkv")
	pol := resolveDirectoryRuleForMediaSource(ctx, database, tvSrc, domain.MediaTypeTV, "国漫", movieLib)
	if pol.Mode != chain.TransferModeLocalMove {
		t.Fatalf("tv rule mode = %q, want %q", pol.Mode, chain.TransferModeLocalMove)
	}
	if pol.DestRoot != tvLib {
		t.Fatalf("tv rule destRoot = %q, want %q", pol.DestRoot, tvLib)
	}

	// 2. 当目录规则未显式指定 transfer_type 时，应继承 TRANSFER_TYPE=move 环境变量
	t.Setenv("TRANSFER_TYPE", "move")
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "GenericRule",
			"download_path":   "",
			"library_storage": "local",
			"library_path":    tvLib,
			"transfer_type":   "",
			"monitor_type":    "downloader",
		},
	}); err != nil {
		t.Fatalf("set generic Directories: %v", err)
	}
	polEnv := resolveDirectoryRuleForMediaSource(ctx, database, tvSrc, domain.MediaTypeTV, "", tvLib)
	if polEnv.Mode != chain.TransferModeLocalMove {
		t.Fatalf("env fallback mode = %q, want %q", polEnv.Mode, chain.TransferModeLocalMove)
	}

	// 3. 当进程环境变量未设置时，DB 中的 Env:TRANSFER_TYPE="move" 也应生效
	t.Setenv("TRANSFER_TYPE", "")
	if err := database.SetConfig(ctx, "Env:TRANSFER_TYPE", "move"); err != nil {
		t.Fatalf("set Env:TRANSFER_TYPE: %v", err)
	}
	polDBEnv := resolveDirectoryRuleForMediaSource(ctx, database, tvSrc, domain.MediaTypeTV, "", tvLib)
	if polDBEnv.Mode != chain.TransferModeLocalMove {
		t.Fatalf("DB Env:TRANSFER_TYPE fallback mode = %q, want %q", polDBEnv.Mode, chain.TransferModeLocalMove)
	}
}

func TestIssue105LocalTransferMoveDeletesSourceAndCopyPreservesSource(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	exec := &localTransferExecutor{}

	// 1. 常规 move：目标文件生成且源文件被删除
	srcMove := filepath.Join(tmp, "downloads", "Example.Show.S01E01.mkv")
	dstMove := filepath.Join(tmp, "media", "TV", "Example Show (2025)", "Season 01", "Example Show - S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(srcMove), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcMove, []byte("video-payload-move"), 0o644); err != nil {
		t.Fatal(err)
	}
	actualMode, _, err := exec.TransferLocalWithOutcome(ctx, srcMove, dstMove, chain.TransferModeLocalMove)
	if err != nil {
		t.Fatalf("move transfer failed: %v", err)
	}
	if actualMode != chain.TransferModeLocalMove {
		t.Fatalf("actualMode = %q, want %q", actualMode, chain.TransferModeLocalMove)
	}
	if _, statErr := os.Stat(srcMove); !os.IsNotExist(statErr) {
		t.Fatalf("move 模式下源文件应已删除，实际 statErr=%v", statErr)
	}
	if _, statErr := os.Stat(dstMove); statErr != nil {
		t.Fatalf("move 模式下目标文件应存在: %v", statErr)
	}

	// 2. 硬链接对转 move：目标已硬链接存在时仍应解绑删除源文件
	srcLink := filepath.Join(tmp, "downloads", "Example.Show.S01E02.mkv")
	dstLink := filepath.Join(tmp, "media", "TV", "Example Show (2025)", "Season 01", "Example Show - S01E02.mkv")
	if err := os.WriteFile(srcLink, []byte("video-payload-hardlink"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dstLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(srcLink, dstLink); err != nil {
		t.Fatalf("create hardlink: %v", err)
	}
	actualMode, _, err = exec.TransferLocalWithOutcome(ctx, srcLink, dstLink, chain.TransferModeLocalMove)
	if err != nil {
		t.Fatalf("hardlink move failed: %v", err)
	}
	if actualMode != chain.TransferModeLocalMove {
		t.Fatalf("actualMode = %q, want %q", actualMode, chain.TransferModeLocalMove)
	}
	if _, statErr := os.Stat(srcLink); !os.IsNotExist(statErr) {
		t.Fatalf("硬链接同文件 move 后源文件应已删除，实际 statErr=%v", statErr)
	}
	if _, statErr := os.Stat(dstLink); statErr != nil {
		t.Fatalf("硬链接同文件 move 后目标文件应保留: %v", statErr)
	}

	// 3. copy 模式：目标生成且源文件保留
	srcCopy := filepath.Join(tmp, "downloads", "Example.Show.S01E03.mkv")
	dstCopy := filepath.Join(tmp, "media", "TV", "Example Show (2025)", "Season 01", "Example Show - S01E03.mkv")
	if err := os.WriteFile(srcCopy, []byte("video-payload-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	actualMode, _, err = exec.TransferLocalWithOutcome(ctx, srcCopy, dstCopy, chain.TransferModeLocalCopy)
	if err != nil {
		t.Fatalf("copy transfer failed: %v", err)
	}
	if actualMode != chain.TransferModeLocalCopy {
		t.Fatalf("actualMode = %q, want %q", actualMode, chain.TransferModeLocalCopy)
	}
	if _, statErr := os.Stat(srcCopy); statErr != nil {
		t.Fatalf("copy 模式下源文件应保留: %v", statErr)
	}
	if _, statErr := os.Stat(dstCopy); statErr != nil {
		t.Fatalf("copy 模式下目标文件应存在: %v", statErr)
	}

	// 4. 父目录 symlink 别名指向同一物理文件 (Nlink==1) 时，move 绝不能误删唯一物理文件
	realDir := filepath.Join(tmp, "real_storage")
	aliasDir := filepath.Join(tmp, "alias_storage")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatalf("create dir symlink: %v", err)
	}
	realFile := filepath.Join(realDir, "Example.Show.S01E04.mkv")
	aliasFile := filepath.Join(aliasDir, "Example.Show.S01E04.mkv")
	if err := os.WriteFile(realFile, []byte("unique-physical-file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isDistinctHardlinkPair(realFile, aliasFile) {
		t.Fatalf("Nlink==1 的 symlink 目录别名不应被判定为硬链接对")
	}
	if _, _, err := exec.TransferLocalWithOutcome(ctx, realFile, aliasFile, chain.TransferModeLocalMove); err != nil {
		t.Fatalf("symlink alias move failed: %v", err)
	}
	if _, statErr := os.Stat(realFile); statErr != nil {
		t.Fatalf("symlink 目录别名指向同一唯一物理文件 (Nlink==1) 时绝不能删毁源文件: %v", statErr)
	}

	// 5. 符号链接文件指向同文件：isDistinctHardlinkPair 返回 false，且 move 时安全替换软链而不删源物理文件
	symTarget := filepath.Join(tmp, "downloads", "Example.Show.S01E05.mkv")
	symDst := filepath.Join(tmp, "media", "TV", "Example Show (2025)", "Season 01", "Example Show - S01E05.mkv")
	if err := os.WriteFile(symTarget, []byte("symlink-source-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symTarget, symDst); err != nil {
		t.Fatalf("create file symlink: %v", err)
	}
	if isDistinctHardlinkPair(symTarget, symDst) {
		t.Fatalf("符号链接指向源文件不应被判定为硬链接对")
	}
}
