package chain

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bugfixMemHistoryStore struct {
	mu      sync.Mutex
	records []*TransferHistoryRecord
}

func (s *bugfixMemHistoryStore) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	cp.ID = int64(len(s.records) + 1)
	s.records = append(s.records, &cp)
	return cp.ID, nil
}

func (s *bugfixMemHistoryStore) all() []*TransferHistoryRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*TransferHistoryRecord, len(s.records))
	copy(out, s.records)
	return out
}

type bugfixExdevFallbackLocalExec struct {
	mu    sync.Mutex
	calls []TransferMode
}

func (e *bugfixExdevFallbackLocalExec) TransferLocal(ctx context.Context, srcPath, destPath string, mode TransferMode) error {
	_, _, err := e.TransferLocalWithOutcome(ctx, srcPath, destPath, mode)
	return err
}

func (e *bugfixExdevFallbackLocalExec) TransferLocalWithOutcome(_ context.Context, srcPath, destPath string, mode TransferMode) (TransferMode, string, error) {
	e.mu.Lock()
	e.calls = append(e.calls, mode)
	e.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(destPath, data, 0o644); err != nil {
		return "", "", err
	}
	if mode == TransferModeLocalLink {
		return TransferModeLocalCopy, "跨挂载点或文件系统不支持硬链接，已自动降级为复制", nil
	}
	return mode, "", nil
}

func TestBug004_CrossMountHardlinkFallbackRecordsCopyModeAndLogsWarn(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "downloads", "Dune.2021.1080p.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("dune-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(tmpDir, "downloads", "Dune.2021.1080p.chs.ass")
	if err := os.WriteFile(subFile, []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	histStore := &bugfixMemHistoryStore{}
	localExec := &bugfixExdevFallbackLocalExec{}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "library"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:    localExec,
		HistoryStore: histStore,
		Logger:       logger,
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("电影/沙丘 (2021)/沙丘 (2021).mkv")
	if err != nil {
		t.Fatal(err)
	}

	out, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalLink,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		MediaRelPath: rel,
		CompanionFiles: []CompanionFile{
			{SrcPath: subFile, TargetName: "沙丘 (2021).chs.ass"},
		},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("整理应成功完成: out=%+v err=%v", out, err)
	}
	if out.ActualMode != TransferModeLocalCopy {
		t.Fatalf("跨挂载点硬链接降级后 outcome.ActualMode 应为 copy，实际=%q", out.ActualMode)
	}
	records := histStore.all()
	if len(records) != 1 || records[0].Mode != string(TransferModeLocalCopy) {
		t.Fatalf("整理历史记录 mode 应为真实生效的 copy，实际=%+v", records)
	}
	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "level=WARN") || !strings.Contains(logOutput, "跨挂载点") {
		t.Fatalf("应输出 WARN 日志明确提示硬链接降级为复制，实际日志=%s", logOutput)
	}
}

type bugfixCloud139ProgressExec struct {
	rapidHit bool
	gate     chan struct{}
}

func (e *bugfixCloud139ProgressExec) UploadToCloud(ctx context.Context, storageSlug, localPath, targetCloudPath string) (*CloudUploadResult, error) {
	return e.UploadToCloudWithOptions(ctx, storageSlug, localPath, targetCloudPath, CloudUploadOptions{})
}

func (e *bugfixCloud139ProgressExec) RenameCloudFile(context.Context, string, string, string) error {
	return nil
}

func (e *bugfixCloud139ProgressExec) MoveCloudFile(context.Context, string, string, string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

func (e *bugfixCloud139ProgressExec) UploadToCloudWithOptions(_ context.Context, _ string, _ string, targetCloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	if opts.RapidOnly {
		if e.rapidHit {
			if opts.OnProgress != nil {
				opts.OnProgress(UploadProgressSnapshot{Stage: "rapid_hit", Percent: 100})
			}
			return &CloudUploadResult{
				RemoteFileID: "fid_139_rapid",
				CloudPath:    targetCloudPath,
				FileSize:     128,
				Rapid:        true,
			}, nil
		}
		return &CloudUploadResult{NeedUpload: true}, nil
	}
	if e.gate != nil {
		<-e.gate
	}
	if opts.OnProgress != nil {
		opts.OnProgress(UploadProgressSnapshot{Stage: "uploading", UploadedBytes: 64, TotalBytes: 128, Percent: 50})
	}
	return &CloudUploadResult{
		RemoteFileID: "fid_139_upload",
		CloudPath:    targetCloudPath,
		FileSize:     128,
		Rapid:        false,
	}, nil
}

func TestBug039_Cloud139UploadAndRapidModesUse139Identifiers(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "Fight.Club.1999.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("139-video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("电影/搏击俱乐部 (1999)/搏击俱乐部 (1999).mkv")
	if err != nil {
		t.Fatal(err)
	}

	// 1. u139 秒传命中：ActualMode 与历史记录均为 rapid_139
	histRapid := &bugfixMemHistoryStore{}
	tcRapid := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		CloudExec:    &bugfixCloud139ProgressExec{rapidHit: true},
		HistoryStore: histRapid,
	})
	defer tcRapid.Close()

	outRapid, err := tcRapid.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload139,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u139",
		StorageSlug:  "u139",
		MediaRelPath: rel,
		AsyncUpload:  true,
	})
	if err != nil || !outRapid.Status || outRapid.ActualMode != TransferModeLocalRapid139 {
		t.Fatalf("u139 秒传命中应返回 rapid_139，实际 out=%+v err=%v", outRapid, err)
	}
	if recs := histRapid.all(); len(recs) != 1 || recs[0].Mode != string(TransferModeLocalRapid139) {
		t.Fatalf("u139 秒传历史应记录 rapid_139，实际=%+v", recs)
	}

	// 2. u139 未命中秒传转异步分片上传：入队返回 upload_139，队列快照与完成后历史记录均为 upload_139
	gate := make(chan struct{})
	doneCh := make(chan *TransferOutcome, 1)
	histUpload := &bugfixMemHistoryStore{}
	tcUpload := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local2"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm2"),
		},
		CloudExec:    &bugfixCloud139ProgressExec{rapidHit: false, gate: gate},
		HistoryStore: histUpload,
	})
	defer tcUpload.Close()

	outQueued, err := tcUpload.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115, // 即使调用方误传 upload_115，只要目标为 u139 也必须自动规范化为 upload_139
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u139",
		StorageSlug:  "u139",
		MediaRelPath: rel,
		AsyncUpload:  true,
		OnAsyncComplete: func(_ context.Context, fin *TransferOutcome, _ error) {
			doneCh <- fin
		},
	})
	if err != nil || !outQueued.Queued || outQueued.ActualMode != TransferModeLocalUpload139 {
		t.Fatalf("u139 异步上传入队应返回 ActualMode=upload_139，实际 out=%+v err=%v", outQueued, err)
	}
	active := tcUpload.ActiveTasks()
	if len(active) != 1 || active[0].Mode != string(TransferModeLocalUpload139) {
		t.Fatalf("活跃队列项 mode 应为 upload_139，实际=%+v", active)
	}
	close(gate)

	select {
	case fin := <-doneCh:
		if fin == nil || !fin.Status || fin.ActualMode != TransferModeLocalUpload139 {
			t.Fatalf("u139 异步分片上传完成后 ActualMode 应为 upload_139，实际=%+v", fin)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待 u139 异步上传完成超时")
	}
	if recs := histUpload.all(); len(recs) != 1 || recs[0].Mode != string(TransferModeLocalUpload139) {
		t.Fatalf("u139 上传完成历史应记录 upload_139，实际=%+v", recs)
	}
}
