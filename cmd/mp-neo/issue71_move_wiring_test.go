package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParseDirectoryEntryPolicyCloudMoveSetsDeleteSource(t *testing.T) {
	polMove := parseDirectoryEntryPolicy(map[string]any{
		"library_storage": "u115",
		"library_path":    "/CloudMedia/TV",
		"transfer_type":   "move",
	}, "/media")
	if polMove.Mode != chain.TransferModeLocalUpload115 || !polMove.DeleteSource {
		t.Fatalf("u115 + move should set Mode=upload_115 and DeleteSource=true, got mode=%s delete=%v", polMove.Mode, polMove.DeleteSource)
	}

	polCopy := parseDirectoryEntryPolicy(map[string]any{
		"library_storage": "u139",
		"library_path":    "/CloudMedia/TV",
		"transfer_type":   "copy",
	}, "/media")
	if polCopy.Mode != chain.TransferModeLocalUpload115 || polCopy.DeleteSource {
		t.Fatalf("u139 + copy should set DeleteSource=false, got mode=%s delete=%v", polCopy.Mode, polCopy.DeleteSource)
	}

	polLocal := parseDirectoryEntryPolicy(map[string]any{
		"library_storage": "local",
		"library_path":    "/media/TV",
		"transfer_type":   "move",
	}, "/media")
	if polLocal.Mode != chain.TransferModeLocalMove || polLocal.DeleteSource {
		t.Fatalf("local + move should use TransferModeLocalMove and DeleteSource=false, got mode=%s delete=%v", polLocal.Mode, polLocal.DeleteSource)
	}
}

func TestTransferLocalMoveHardlinkedSameInodeRemovesSource(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "downloads", "sample.mkv")
	dst := filepath.Join(root, "library", "sample.mkv")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("hardlink-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		t.Fatalf("os.Link failed: %v", err)
	}

	exec := &localTransferExecutor{
		configDir: filepath.Join(root, "config"),
	}
	actual, _, err := exec.TransferLocalWithOutcome(context.Background(), src, dst, chain.TransferModeLocalMove)
	if err != nil {
		t.Fatalf("TransferLocalWithOutcome failed: %v", err)
	}
	if actual != chain.TransferModeLocalMove {
		t.Fatalf("expected actual mode=move, got %s", actual)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("hardlinked source should be removed on move, stat err=%v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("destination should still exist, stat err=%v", err)
	}

	// 同路径移动绝不删除自身
	if _, _, err := exec.TransferLocalWithOutcome(context.Background(), dst, dst, chain.TransferModeLocalMove); err != nil {
		t.Fatalf("same-path move failed: %v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("same-path move must preserve file, stat err=%v", err)
	}

	_ = domain.MediaTypeTV
}
