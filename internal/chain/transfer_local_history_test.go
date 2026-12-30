package chain

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestLocalTransferReusesSuccessfulHistory(t *testing.T) {
	ctx := context.Background()
	database, _, closeDB := openFix2KChainDB(t)
	defer closeDB()
	root := t.TempDir()
	events := &captureEventBus{}
	tc := NewTransferChain(TransferChainDeps{
		LocalExec: &localCopyTestExec{}, Events: events,
		HistoryStore: NewDBTransferHistoryStore(database),
		Projector:    domain.PathProjector{LocalRoot: root},
	})
	defer tc.Close()
	rel, _ := domain.NewMediaRelPath("library/Show.S01E01.mkv")
	task := TransferTask{SrcPath: filepath.Join(root, "Show.S01E01.mkv"), MediaRelPath: rel,
		Mode: TransferModeLocalCopy, TransferSource: "organize", OverwriteMode: "always"}
	run := func() *TransferOutcome {
		t.Helper()
		out, err := tc.Execute(ctx, task)
		if err != nil || !out.Status || out.TransferID <= 0 {
			t.Fatalf("Execute = %+v, %v", out, err)
		}
		return out
	}
	if err := os.WriteFile(task.SrcPath, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	first := run()
	// 目录监控先完成，下载器随后按不同 hash 命中同一份文件。保留第一份有效关联。
	for _, policy := range []string{"size", "never", "always", "latest", ""} {
		task.OverwriteMode = policy
		task.DownloadHash = "hash-" + policy
		out := run()
		if !out.Skipped || !out.Deduplicated || out.TransferID != first.TransferID || out.DestPath != first.DestPath {
			t.Errorf("policy=%q: 重复整理未复用首次结果 %+v, got %+v", policy, first, out)
		}
	}
	if done, err := database.HasSuccessfulTransferByHash(ctx, "hash-size"); err != nil || !done {
		t.Errorf("未保留首次补齐的下载 hash: %v", err)
	}
	if got := events.snapshot(); len(got) != 1 || got[0].Type != domain.EventTransferComplete {
		t.Fatalf("完成事件应只发布一次: %d", len(got))
	}

	// 同大小文件也可能是洗版。显式调整 mtime，避免依赖文件系统的写入时钟精度。
	task.OverwriteMode = "always"
	for _, path := range []string{task.SrcPath, first.DestPath} {
		ts := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
		if out := run(); out.Skipped {
			t.Fatalf("文件变更后仍跳过 %s", path)
		}
	}
	if err := os.Remove(first.DestPath); err != nil {
		t.Fatal(err)
	}
	if out := run(); out.Skipped {
		t.Fatal("目标丢失后未补齐")
	}
	task.Manual = true
	if out := run(); out.Skipped {
		t.Fatal("不应跳过手动重新整理")
	}
}

func TestLocalTransferPolicySkipCanBeOverridden(t *testing.T) {
	ctx := context.Background()
	database, _, closeDB := openFix2KChainDB(t)
	defer closeDB()
	root := t.TempDir()
	tc := NewTransferChain(TransferChainDeps{
		LocalExec:    &localCopyTestExec{},
		HistoryStore: NewDBTransferHistoryStore(database),
		Projector:    domain.PathProjector{LocalRoot: root},
	})
	defer tc.Close()
	rel, _ := domain.NewMediaRelPath("dest.mkv")
	task := TransferTask{SrcPath: filepath.Join(root, "src.mkv"), MediaRelPath: rel, Mode: TransferModeLocalCopy, TransferSource: "organize", OverwriteMode: "never"}
	for name, data := range map[string]string{"src.mkv": "new", "dest.mkv": "old"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	first, err := tc.Execute(ctx, task)
	if err != nil || !first.Skipped || first.TransferID <= 0 {
		t.Fatalf("首次策略跳过未记录: %+v, %v", first, err)
	}
	repeat, err := tc.Execute(ctx, task)
	if err != nil || !repeat.Deduplicated || repeat.TransferID != first.TransferID {
		t.Fatalf("重复策略跳过更新了历史: %+v, %v", repeat, err)
	}
	task.OverwriteMode = "always"
	out, err := tc.Execute(ctx, task)
	if err != nil || out.Skipped {
		t.Fatalf("从 never 切到 always 应实际覆盖: %+v, %v", out, err)
	}
	if b, err := os.ReadFile(out.DestPath); err != nil || string(b) != "new" {
		t.Fatalf("未替换旧文件: %s, %v", b, err)
	}
}

func TestLocalTransferLinkFallbackAndCompanions(t *testing.T) {
	database, _, closeDB := openFix2KChainDB(t)
	defer closeDB()
	root := t.TempDir()
	tc := NewTransferChain(TransferChainDeps{
		LocalExec:    &bugfixExdevFallbackLocalExec{},
		HistoryStore: NewDBTransferHistoryStore(database),
		Projector:    domain.PathProjector{LocalRoot: root},
	})
	defer tc.Close()
	rel, _ := domain.NewMediaRelPath("library/movie.mkv")
	sub := filepath.Join(root, "movie.srt")
	task := TransferTask{
		SrcPath: filepath.Join(root, "movie.mkv"), MediaRelPath: rel,
		Mode: TransferModeLocalLink, TransferSource: "organize", OverwriteMode: "always",
		CompanionFiles: []CompanionFile{{SrcPath: sub, TargetName: "movie.srt"}},
	}
	for _, file := range []string{task.SrcPath, sub} {
		if err := os.WriteFile(file, []byte("test"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(wantReuse bool) {
		t.Helper()
		out, err := tc.Execute(context.Background(), task)
		if err != nil || !out.Status || out.Deduplicated != wantReuse {
			t.Fatalf("期望复用=%t, got %+v, %v", wantReuse, out, err)
		}
	}
	run(false)
	run(true)
	ts := time.Now().Add(-time.Hour)
	if err := os.Chtimes(sub, ts, ts); err != nil {
		t.Fatal(err)
	}
	run(false)
	if err := os.Remove(filepath.Join(root, "library", "movie.srt")); err != nil {
		t.Fatal(err)
	}
	run(false)
}
