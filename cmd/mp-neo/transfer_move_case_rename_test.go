package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
)

func readExactDirEntryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) failed: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func hasExactName(names []string, target string) bool {
	for _, n := range names {
		if n == target {
			return true
		}
	}
	return false
}

func TestLocalTransferMoveCaseOnlyRenamePreservesHardlinkedEntry(t *testing.T) {
	ctx := context.Background()
	exec := &localTransferExecutor{}

	t.Run("case_only_rename_with_seed_hardlink", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "Movie.Case.2024.mkv")
		dst := filepath.Join(dir, "movie.case.2024.mkv")
		seedLink := filepath.Join(t.TempDir(), "seed-hardlink.mkv")

		payload := []byte("case-only-move-hardlink-payload-12345")
		if err := os.WriteFile(src, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(src, seedLink); err != nil {
			t.Fatal(err)
		}

		srcInfo, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		dstInfo, dstErr := os.Stat(dst)
		caseInsensitiveFS := dstErr == nil && os.SameFile(srcInfo, dstInfo)

		if caseInsensitiveFS {
			// 大小写不敏感 FS（如 macOS APFS）：src 与 dst 是同一唯一目录项，绝不可判为硬链接对
			if isDistinctHardlinkPair(src, dst) {
				t.Fatalf("case-only alias of the same entry must NOT be classified as distinct hardlink pair")
			}
			distinct, needsRename := inspectSameFileEntryRelation(src, dst)
			if distinct || !needsRename {
				t.Fatalf("expected (distinct=false, needsRename=true), got (%v, %v)", distinct, needsRename)
			}
		}

		if err := exec.TransferLocal(ctx, src, dst, chain.TransferModeLocalMove); err != nil {
			t.Fatalf("TransferLocal move failed: %v", err)
		}

		// 无论大小写不敏感还是大小写敏感 FS：目标文件均必须以精确小写名存在、内容完好且保持与做种硬链接同一 inode
		names := readExactDirEntryNames(t, dir)
		if !hasExactName(names, "movie.case.2024.mkv") || hasExactName(names, "Movie.Case.2024.mkv") {
			t.Fatalf("expected exact entry movie.case.2024.mkv only, got entries=%v", names)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != string(payload) {
			t.Fatalf("destination file missing or corrupted: err=%v got=%q", err, string(got))
		}
		afterDstInfo, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		seedInfo, err := os.Stat(seedLink)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(afterDstInfo, seedInfo) {
			t.Fatalf("expected two-step case rename to preserve inode and seed hardlink")
		}
	})

	t.Run("case_only_rename_single_link_and_noop_already_matching_case", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "Single.Case.2024.mkv")
		dst := filepath.Join(dir, "single.case.2024.mkv")
		payload := []byte("single-link-case-rename-payload")
		if err := os.WriteFile(src, payload, 0o644); err != nil {
			t.Fatal(err)
		}

		if err := exec.TransferLocal(ctx, src, dst, chain.TransferModeLocalMove); err != nil {
			t.Fatalf("single-link case move failed: %v", err)
		}
		names := readExactDirEntryNames(t, dir)
		if !hasExactName(names, "single.case.2024.mkv") || hasExactName(names, "Single.Case.2024.mkv") {
			t.Fatalf("expected exact entry single.case.2024.mkv, got entries=%v", names)
		}

		// 若在大小写不敏感 FS 上以旧大小写作为 src、已存在的精确小写作为 dst，不应删文件且应保持原文件完好
		if infoAlias, err := os.Stat(src); err == nil {
			infoExact, err2 := os.Stat(dst)
			if err2 == nil && os.SameFile(infoAlias, infoExact) {
				if isDistinctHardlinkPair(src, dst) {
					t.Fatalf("alias src -> exact dst must NOT be classified as distinct hardlink pair")
				}
				if err := exec.TransferLocal(ctx, src, dst, chain.TransferModeLocalMove); err != nil {
					t.Fatalf("noop case alias move failed: %v", err)
				}
				got, rerr := os.ReadFile(dst)
				if rerr != nil || string(got) != string(payload) {
					t.Fatalf("file lost after noop alias move: err=%v", rerr)
				}
			}
		}
	})

	t.Run("real_distinct_hardlink_pairs_preserve_unlink_semantics", func(t *testing.T) {
		// 1. 同目录不同文件名的真实双硬链对（在大小写敏感与不敏感 FS 上均成立）
		sameDir := t.TempDir()
		a := filepath.Join(sameDir, "Alpha.2024.mkv")
		b := filepath.Join(sameDir, "Beta.2024.mkv")
		payload := []byte("same-dir-distinct-hardlink-pair")
		if err := os.WriteFile(a, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(a, b); err != nil {
			t.Fatal(err)
		}
		if !isDistinctHardlinkPair(a, b) {
			t.Fatalf("expected same-dir distinct names hardlink pair to return true")
		}
		if err := exec.TransferLocal(ctx, a, b, chain.TransferModeLocalMove); err != nil {
			t.Fatalf("same-dir hardlink pair move failed: %v", err)
		}
		if _, err := os.Stat(a); !os.IsNotExist(err) {
			t.Fatalf("expected src hardlink unlinked, statErr=%v", err)
		}
		if got, err := os.ReadFile(b); err != nil || string(got) != string(payload) {
			t.Fatalf("expected dst hardlink preserved, err=%v", err)
		}

		// 2. 大小写敏感 FS（如 Linux ext4）同目录大小写不同的真实双硬链对，保留原有解绑语义
		csDir := t.TempDir()
		upper := filepath.Join(csDir, "CasePair.mkv")
		lower := filepath.Join(csDir, "casepair.mkv")
		if err := os.WriteFile(upper, []byte("cs-pair"), 0o644); err != nil {
			t.Fatal(err)
		}
		if linkErr := os.Link(upper, lower); linkErr == nil {
			if !isDistinctHardlinkPair(upper, lower) {
				t.Fatalf("expected case-sensitive FS distinct case hardlink pair to return true")
			}
			if err := exec.TransferLocal(ctx, upper, lower, chain.TransferModeLocalMove); err != nil {
				t.Fatalf("case-sensitive hardlink pair move failed: %v", err)
			}
			names := readExactDirEntryNames(t, csDir)
			if hasExactName(names, "CasePair.mkv") || !hasExactName(names, "casepair.mkv") {
				t.Fatalf("expected only casepair.mkv remaining on case-sensitive FS, got=%v", names)
			}
		}
	})

	t.Run("two_step_rename_helper_leaves_no_temp_file", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "TwoStep.Source.mkv")
		dst := filepath.Join(dir, "twostep.source.mkv")
		if err := os.WriteFile(src, []byte("two-step-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := renameSameDirEntryTwoStep(src, dst); err != nil {
			t.Fatalf("renameSameDirEntryTwoStep failed: %v", err)
		}
		newInfo, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(origInfo, newInfo) {
			t.Fatalf("expected inode preserved across two-step rename")
		}
		for _, n := range readExactDirEntryNames(t, dir) {
			if strings.HasPrefix(n, ".mp-tmp-") {
				t.Fatalf("unexpected leftover temp file: %s", n)
			}
		}
	})
}
