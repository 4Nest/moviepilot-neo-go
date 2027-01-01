package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type skipStrmSpyRefresher struct {
	mu      sync.Mutex
	targets []string
}

func (r *skipStrmSpyRefresher) ScheduleRefresh(_ context.Context, _ string, targetPath string, _ domain.MediaType) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append(r.targets, targetPath)
	return nil
}

func TestTransferChain_SkipStrmForCloudUploadAndCloudMove(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "downloads", "Spirit.Circle.S01E01.mp4")
	subFile := filepath.Join(tmpDir, "downloads", "Spirit.Circle.S01E01.ass")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("video-data-for-gdrive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subFile, []byte("[Script Info]\nTitle: sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/Aniup",
		StrmRoot:  filepath.Join(tmpDir, "strm"),
	}

	t.Run("gdrive_upload_with_SkipStrm_true_skips_strm_record_subtitles_and_refresh", func(t *testing.T) {
		cloudExec := newGY1ACloudExec()
		strmWriter := &gy1aStrmWriter{}
		strmStore := &gy1aStrmStore{}
		histStore := &gy1aHistoryStore{}
		refresher := &skipStrmSpyRefresher{}

		tc := NewTransferChain(TransferChainDeps{
			LocalExec:    &gy1aLocalExec{},
			CloudExec:    cloudExec,
			StrmWriter:   strmWriter,
			StrmStore:    strmStore,
			HistoryStore: histStore,
			Refresher:    refresher,
			Projector:    proj,
		})

		rel, err := domain.NewMediaRelPath("魂环 (2026)/Season 1/魂环 S01E01.mp4")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      srcFile,
			DestStorage:  "gdrive",
			StorageSlug:  "gdrive",
			MediaRelPath: rel,
			Mode:         TransferModeLocalUploadGDrive,
			SkipStrm:     true,
			CompanionFiles: []CompanionFile{
				{SrcPath: subFile, TargetName: "魂环 S01E01.ass"},
			},
			FileSize: 21,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if !out.Status || !out.CloudUploaded {
			t.Fatalf("期望上传成功，实际: %+v", out)
		}
		if out.StrmPath != "" {
			t.Fatalf("SkipStrm=true 时 outcome.StrmPath 必须为空，实际=%q", out.StrmPath)
		}
		if strmWriter.writes != 0 {
			t.Fatalf("SkipStrm=true 严禁写入 .strm 文件，实际 writes=%d", strmWriter.writes)
		}
		if len(strmStore.records) != 0 {
			t.Fatalf("SkipStrm=true 严禁写入 strm_record，实际 records=%+v", strmStore.records)
		}
		if len(refresher.targets) != 0 {
			t.Fatalf("SkipStrm=true 不应向媒体服提交云端虚拟路径刷新，实际=%v", refresher.targets)
		}
		if len(histStore.records) != 1 || !histStore.records[0].Status {
			t.Fatalf("期望正常落库 1 条成功整理历史，实际=%+v", histStore.records)
		}
		// 确认外挂字幕未被复制到 STRM 目录
		copiedSub := filepath.Join(proj.StrmRoot, "魂环 (2026)", "Season 1", "魂环 S01E01.ass")
		if _, err := os.Stat(copiedSub); !os.IsNotExist(err) {
			t.Fatalf("SkipStrm=true 时不应复制伴生字幕到 STRM 目录: %s", copiedSub)
		}
	})

	t.Run("gdrive_upload_default_SkipStrm_false_still_writes_strm", func(t *testing.T) {
		cloudExec := newGY1ACloudExec()
		strmWriter := &gy1aStrmWriter{}
		strmStore := &gy1aStrmStore{}
		histStore := &gy1aHistoryStore{}

		tc := NewTransferChain(TransferChainDeps{
			LocalExec:    &gy1aLocalExec{},
			CloudExec:    cloudExec,
			StrmWriter:   strmWriter,
			StrmStore:    strmStore,
			HistoryStore: histStore,
			Projector:    proj,
		})

		rel, err := domain.NewMediaRelPath("魂环 (2026)/Season 1/魂环 S01E02.mp4")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      srcFile,
			DestStorage:  "gdrive",
			StorageSlug:  "gdrive",
			MediaRelPath: rel,
			Mode:         TransferModeLocalUploadGDrive,
			FileSize:     21,
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if out.StrmPath == "" || strmWriter.writes != 1 || len(strmStore.records) != 1 {
			t.Fatalf("默认 SkipStrm=false 应正常生成 .strm 与 strm_record，实际 strm=%q writes=%d records=%d",
				out.StrmPath, strmWriter.writes, len(strmStore.records))
		}
	})

	t.Run("cloud_move_with_SkipStrm_true_skips_strm_and_refresh", func(t *testing.T) {
		cloudExec := newGY1ACloudExec(gy1aCloudFile{
			id:   "fid-src-1",
			path: "/Incoming/Spirit.Circle.S01E03.mp4",
			size: 1024,
		})
		strmWriter := &gy1aStrmWriter{}
		strmStore := &gy1aStrmStore{}
		histStore := &gy1aHistoryStore{}
		refresher := &skipStrmSpyRefresher{}

		tc := NewTransferChain(TransferChainDeps{
			CloudExec:    cloudExec,
			StrmWriter:   strmWriter,
			StrmStore:    strmStore,
			HistoryStore: histStore,
			Refresher:    refresher,
			Projector:    proj,
		})

		rel, err := domain.NewMediaRelPath("魂环 (2026)/Season 1/魂环 S01E03.mp4")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:      "gdrive",
			SrcPath:         "/Incoming/Spirit.Circle.S01E03.mp4",
			SrcRemoteFileID: "fid-src-1",
			DestStorage:     "gdrive",
			StorageSlug:     "gdrive",
			MediaRelPath:    rel,
			Mode:            TransferModeCloud115Move,
			SkipStrm:        true,
			FileSize:        1024,
		})
		if err != nil {
			t.Fatalf("Execute cloud move failed: %v", err)
		}
		if !out.Status || out.StrmPath != "" || strmWriter.writes != 0 || len(strmStore.records) != 0 || len(refresher.targets) != 0 {
			t.Fatalf("云端移动 SkipStrm=true 应完全跳过 STRM 写入与媒体服刷新，实际 out=%+v writes=%d records=%d refreshes=%v",
				out, strmWriter.writes, len(strmStore.records), refresher.targets)
		}
	})
}
