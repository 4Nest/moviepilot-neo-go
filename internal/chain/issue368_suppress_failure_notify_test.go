package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type issue368RecordingEvents struct {
	mu     sync.Mutex
	failed []TransferFailedEventPayload
}

func (e *issue368RecordingEvents) Publish(_ context.Context, ev domain.EventType, payload any) {
	if ev != domain.EventTransferFailed {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := payload.(TransferFailedEventPayload); ok {
		e.failed = append(e.failed, p)
	}
}

func (e *issue368RecordingEvents) DispatchChain(_ context.Context, _ domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Payload: payload}, nil
}

func (e *issue368RecordingEvents) Count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.failed)
}

type issue368FailingLocalExec struct {
	err error
}

func (f *issue368FailingLocalExec) TransferLocal(_ context.Context, _, _ string, _ TransferMode) error {
	return f.err
}

// TestIssue368_TransferTaskSuppressFailureNotify 验证 SuppressFailureNotify 仅在显式开启时拦截 EventTransferFailed，
// 不影响默认常规整理任务的失败通知与历史记录。
func TestIssue368_TransferTaskSuppressFailureNotify(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "Sample.Show.S01E01.mkv")
	if err := os.WriteFile(srcFile, []byte("sample-media-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	evBus := &issue368RecordingEvents{}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "library")},
		LocalExec: &issue368FailingLocalExec{err: errors.New("write target failed: input/output error")},
		Events:    evBus,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("Sample Show (2026)/Season 01/Sample Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	baseTask := TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		Mode:         TransferModeLocalCopy,
		Media: &domain.MediaInfo{
			Type:   domain.MediaTypeTV,
			Title:  "Sample Show",
			Year:   "2026",
			TMDBID: 36801,
		},
		Season:   1,
		Episodes: []int{1},
	}

	// 1. 默认 SuppressFailureNotify=false：常规整理失败必须正常发布 EventTransferFailed
	out1, err1 := tc.Execute(ctx, baseTask)
	if err1 == nil || out1 == nil || out1.Status {
		t.Fatalf("期望常规整理任务失败，实际 out=%+v err=%v", out1, err1)
	}
	if got := evBus.Count(); got != 1 {
		t.Fatalf("默认常规任务失败应发布 1 次 EventTransferFailed，实际=%d", got)
	}

	// 2. 开启 SuppressFailureNotify=true：仍返回失败错误，但不发布重复 EventTransferFailed
	suppressedTask := baseTask
	suppressedTask.SuppressFailureNotify = true
	out2, err2 := tc.Execute(ctx, suppressedTask)
	if err2 == nil || out2 == nil || out2.Status {
		t.Fatalf("期望抑制通知的重试任务仍返回失败，实际 out=%+v err=%v", out2, err2)
	}
	if got := evBus.Count(); got != 1 {
		t.Fatalf("SuppressFailureNotify=true 时不应再次发布 EventTransferFailed，实际总计=%d", got)
	}
}
