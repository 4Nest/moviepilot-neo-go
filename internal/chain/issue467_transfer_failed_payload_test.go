package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue467_TransferFailedPayloadEnrichesStructuredFields(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "Demo.Series.S02E04.mkv")
	if err := os.WriteFile(srcFile, []byte("sample-media-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	evBus := &issue368RecordingEvents{}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "library")},
		LocalExec: &issue368FailingLocalExec{err: errors.New("disk full")},
		Events:    evBus,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("Demo Series (2026)/Season 02/Demo Series - S02E04.mkv")
	if err != nil {
		t.Fatal(err)
	}
	task := TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		Mode:         TransferModeLocalMove,
		SubscribeID:  467,
		DownloadHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
		Media: &domain.MediaInfo{
			Type:   domain.MediaTypeTV,
			Title:  "Demo Series",
			Year:   "2026",
			TMDBID: 46700,
		},
		Season:   2,
		Episodes: []int{4},
	}

	// 1. 常规整理失败路径
	out, execErr := tc.Execute(ctx, task)
	if execErr == nil || out == nil || out.Status {
		t.Fatalf("期望 Execute 失败，实际 out=%+v err=%v", out, execErr)
	}
	if len(evBus.failed) != 1 {
		t.Fatalf("期望发布 1 条 EventTransferFailed，实际=%d", len(evBus.failed))
	}
	got := evBus.failed[0]
	if got.SubscribeID != 467 ||
		got.DownloadHash != "abcdef0123456789abcdef0123456789abcdef01" ||
		got.Mode != "move" ||
		got.DestStorage != "local" ||
		got.MediaRelPath != rel ||
		got.SrcPath != srcFile ||
		got.Title != "Demo Series" ||
		got.Year != "2026" ||
		got.MediaType != domain.MediaTypeTV ||
		got.TMDBID != 46700 ||
		got.Season != 2 ||
		got.Episode == nil || *got.Episode != 4 ||
		!reflect.DeepEqual(got.Episodes, []int{4}) ||
		got.Reason != "disk full" {
		t.Fatalf("Execute 失败载荷结构化字段不完整: %+v", got)
	}

	// 2. 前置护栏拦截失败路径（RecordBlockedFailure）
	blockedTask := task
	blockedTask.DestStorage = ""
	blockedTask.Mode = TransferModeLocalCopy
	tc.RecordBlockedFailure(ctx, blockedTask, "前置识别失败")
	if len(evBus.failed) != 2 {
		t.Fatalf("期望累计发布 2 条 EventTransferFailed，实际=%d", len(evBus.failed))
	}
	blockedEv := evBus.failed[1]
	if blockedEv.DestStorage != "local" ||
		blockedEv.Mode != "copy" ||
		blockedEv.Year != "2026" ||
		blockedEv.Episode == nil || *blockedEv.Episode != 4 ||
		!blockedEv.SkipBlacklist ||
		blockedEv.Reason != "前置识别失败" {
		t.Fatalf("RecordBlockedFailure 失败载荷不完整: %+v", blockedEv)
	}
}
