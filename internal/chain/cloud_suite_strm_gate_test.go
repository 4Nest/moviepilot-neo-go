package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type cloudSuiteGateStrmStore struct {
	domain.StrmMetaStore
	mu         sync.Mutex
	records    []*domain.StrmRecord
	mediaInfos []*domain.StrmMediaInfo
}

func (s *cloudSuiteGateStrmStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	s.records = append(s.records, &cp)
	return nil
}

func (s *cloudSuiteGateStrmStore) GetStrmByPath(_ context.Context, _ string) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *cloudSuiteGateStrmStore) DeleteStrmByPath(_ context.Context, _ string) error {
	return nil
}

func (s *cloudSuiteGateStrmStore) ListStrmByPathPrefix(_ context.Context, _ string) ([]domain.StrmRecord, error) {
	return nil, nil
}

func (s *cloudSuiteGateStrmStore) UpsertStrmMediaInfo(_ context.Context, info *domain.StrmMediaInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *info
	s.mediaInfos = append(s.mediaInfos, &cp)
	return nil
}

type cloudSuiteGateProber struct {
	mu    sync.Mutex
	calls int
}

func (p *cloudSuiteGateProber) ProbeLocal(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return &domain.StrmMediaInfo{
		Container:  "mkv",
		VideoRange: "HDR10",
	}, nil
}

type cloudSuiteGateLocalExec struct{}

func (e *cloudSuiteGateLocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o600)
}

type cloudSuiteGateRealWriter struct {
	mu     sync.Mutex
	writes int
}

func (w *cloudSuiteGateRealWriter) WriteAtomicStrm(_ context.Context, strmPath string, _ *domain.StrmRecord) error {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("http://127.0.0.1:3801/redirect/test\n"), 0o600)
}

func TestTransferChain_CloudSuiteEnabledGatesAllStrmPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("global_disabled_local_transfer_skips_strm_dir_and_mediainfo", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "downloads", "Movie.2026.mkv")
		if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcFile, []byte("local-video"), 0o600); err != nil {
			t.Fatal(err)
		}

		strmRoot := filepath.Join(tmpDir, "config", "strm")
		proj := domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "media"),
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		}
		strmStore := &cloudSuiteGateStrmStore{}
		histStore := &gy1aHistoryStore{}
		prober := &cloudSuiteGateProber{}
		refresher := &skipStrmSpyRefresher{}

		tc := NewTransferChain(TransferChainDeps{
			LocalExec:         &cloudSuiteGateLocalExec{},
			StrmWriter:        &cloudSuiteGateRealWriter{},
			StrmStore:         strmStore,
			HistoryStore:      histStore,
			Prober:            prober,
			Refresher:         refresher,
			Projector:         proj,
			CloudSuiteEnabled: func() bool { return false },
		})

		rel, err := domain.NewMediaRelPath("Movies/Demo (2026)/Demo (2026).mkv")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      srcFile,
			DestStorage:  "local",
			MediaRelPath: rel,
			Mode:         TransferModeLocalCopy,
			SkipStrm:     false,
			FileSize:     11,
		})
		if err != nil {
			t.Fatalf("Execute local copy failed: %v", err)
		}
		if !out.Status {
			t.Fatalf("期望本地整理成功，实际: %+v", out)
		}
		if out.StrmPath != "" {
			t.Fatalf("全局关闭时 outcome.StrmPath 必须为空，实际=%q", out.StrmPath)
		}
		if len(strmStore.records) != 0 || len(strmStore.mediaInfos) != 0 {
			t.Fatalf("全局关闭时严禁写 strm_record 或 strm_media_info，实际 records=%d mediaInfos=%d",
				len(strmStore.records), len(strmStore.mediaInfos))
		}
		if _, statErr := os.Stat(strmRoot); !os.IsNotExist(statErr) {
			t.Fatalf("全局关闭时严禁创建 STRM 目录: %s", strmRoot)
		}
		if len(histStore.records) != 1 || !histStore.records[0].Status {
			t.Fatalf("本地整理仍应正常落库 transferhistory，实际=%+v", histStore.records)
		}
		if len(refresher.targets) != 1 || refresher.targets[0] != out.DestPath {
			t.Fatalf("本地整理仍应刷新本地目标路径，实际=%v", refresher.targets)
		}
	})

	t.Run("global_disabled_cloud_upload_skips_strm_dir_record_mediainfo_subtitles_and_refresh", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "downloads", "Show.S01E01.mkv")
		subFile := filepath.Join(tmpDir, "downloads", "Show.S01E01.ass")
		if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcFile, []byte("cloud-upload-video"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subFile, []byte("[Script Info]\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		strmRoot := filepath.Join(tmpDir, "config", "strm")
		proj := domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/Aniup",
			StrmRoot:  strmRoot,
		}
		strmWriter := &cloudSuiteGateRealWriter{}
		strmStore := &cloudSuiteGateStrmStore{}
		histStore := &gy1aHistoryStore{}
		prober := &cloudSuiteGateProber{}
		refresher := &skipStrmSpyRefresher{}

		tc := NewTransferChain(TransferChainDeps{
			LocalExec:         &cloudSuiteGateLocalExec{},
			CloudExec:         newGY1ACloudExec(),
			StrmWriter:        strmWriter,
			StrmStore:         strmStore,
			HistoryStore:      histStore,
			Prober:            prober,
			Refresher:         refresher,
			Projector:         proj,
			CloudSuiteEnabled: func() bool { return false },
		})

		rel, err := domain.NewMediaRelPath("Show (2026)/Season 1/Show S01E01.mkv")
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
			SkipStrm:     false,
			CompanionFiles: []CompanionFile{
				{SrcPath: subFile, TargetName: "Show S01E01.ass"},
			},
			FileSize: 18,
		})
		if err != nil {
			t.Fatalf("Execute cloud upload failed: %v", err)
		}
		if !out.Status || !out.CloudUploaded {
			t.Fatalf("期望云盘上传成功，实际: %+v", out)
		}
		if out.StrmPath != "" {
			t.Fatalf("全局关闭时 outcome.StrmPath 必须为空，实际=%q", out.StrmPath)
		}
		if strmWriter.writes != 0 {
			t.Fatalf("全局关闭时严禁写 .strm，实际 writes=%d", strmWriter.writes)
		}
		if len(strmStore.records) != 0 || len(strmStore.mediaInfos) != 0 {
			t.Fatalf("全局关闭时严禁写 strm_record 或 strm_media_info，实际 records=%d mediaInfos=%d",
				len(strmStore.records), len(strmStore.mediaInfos))
		}
		if len(refresher.targets) != 0 {
			t.Fatalf("全局关闭时不应刷新媒体服，实际=%v", refresher.targets)
		}
		if _, statErr := os.Stat(strmRoot); !os.IsNotExist(statErr) {
			t.Fatalf("全局关闭时严禁自动创建 STRM 目录: %s", strmRoot)
		}
		if len(histStore.records) != 1 || !histStore.records[0].Status {
			t.Fatalf("云盘上传仍应正常落库 transferhistory，实际=%+v", histStore.records)
		}
	})

	t.Run("global_disabled_cloud_move_skips_strm_dir_record_and_refresh", func(t *testing.T) {
		tmpDir := t.TempDir()
		strmRoot := filepath.Join(tmpDir, "config", "strm")
		proj := domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/Aniup",
			StrmRoot:  strmRoot,
		}
		cloudExec := newGY1ACloudExec(gy1aCloudFile{
			id:   "fid-move-1",
			path: "/Incoming/Show.S01E02.mkv",
			size: 2048,
		})
		strmWriter := &cloudSuiteGateRealWriter{}
		strmStore := &cloudSuiteGateStrmStore{}
		histStore := &gy1aHistoryStore{}
		refresher := &skipStrmSpyRefresher{}

		tc := NewTransferChain(TransferChainDeps{
			CloudExec:         cloudExec,
			StrmWriter:        strmWriter,
			StrmStore:         strmStore,
			HistoryStore:      histStore,
			Refresher:         refresher,
			Projector:         proj,
			CloudSuiteEnabled: func() bool { return false },
		})

		rel, err := domain.NewMediaRelPath("Show (2026)/Season 1/Show S01E02.mkv")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:      "gdrive",
			SrcPath:         "/Incoming/Show.S01E02.mkv",
			SrcRemoteFileID: "fid-move-1",
			DestStorage:     "gdrive",
			StorageSlug:     "gdrive",
			MediaRelPath:    rel,
			Mode:            TransferModeCloud115Move,
			SkipStrm:        false,
			FileSize:        2048,
		})
		if err != nil {
			t.Fatalf("Execute cloud move failed: %v", err)
		}
		if !out.Status || out.StrmPath != "" || strmWriter.writes != 0 || len(strmStore.records) != 0 || len(refresher.targets) != 0 {
			t.Fatalf("全局关闭时云端移动应跳过 STRM 写入与媒体服刷新，实际 out=%+v writes=%d records=%d refreshes=%v",
				out, strmWriter.writes, len(strmStore.records), refresher.targets)
		}
		if _, statErr := os.Stat(strmRoot); !os.IsNotExist(statErr) {
			t.Fatalf("全局关闭时严禁自动创建 STRM 目录: %s", strmRoot)
		}
		if len(histStore.records) != 1 || !histStore.records[0].Status {
			t.Fatalf("云端移动仍应正常落库 transferhistory，实际=%+v", histStore.records)
		}
	})

	t.Run("global_disabled_bdmv_upload_skips_strm_path_mediainfo_and_refresh", func(t *testing.T) {
		tmpDir := t.TempDir()
		bdmvDir := filepath.Join(tmpDir, "downloads", "Movie.2026.BDMV")
		streamFile := filepath.Join(bdmvDir, "BDMV", "STREAM", "00001.m2ts")
		if err := os.MkdirAll(filepath.Dir(streamFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bdmvDir, "BDMV", "index.bdmv"), []byte("INDX"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(streamFile, []byte("bdmv-main-stream"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 即使本地历史已存在对应映射目录，关闭总开关后也不应回填 outcome.StrmPath 或触发媒体服刷新
		strmRoot := filepath.Join(tmpDir, "config", "strm")
		existingMappedDir := filepath.Join(strmRoot, "Movies", "Movie (2026)")
		if err := os.MkdirAll(existingMappedDir, 0o755); err != nil {
			t.Fatal(err)
		}

		proj := domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  strmRoot,
		}
		strmStore := &cloudSuiteGateStrmStore{}
		histStore := &gy1aHistoryStore{}
		prober := &cloudSuiteGateProber{}
		refresher := &skipStrmSpyRefresher{}

		tc := NewTransferChain(TransferChainDeps{
			LocalExec:         &cloudSuiteGateLocalExec{},
			CloudExec:         newGY1ACloudExec(),
			StrmWriter:        &cloudSuiteGateRealWriter{},
			StrmStore:         strmStore,
			HistoryStore:      histStore,
			Prober:            prober,
			Refresher:         refresher,
			Projector:         proj,
			CloudSuiteEnabled: func() bool { return false },
		})

		rel, err := domain.NewMediaRelPath("Movies/Movie (2026)")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, TransferTask{
			SrcStorage:   "local",
			SrcPath:      bdmvDir,
			DestStorage:  "gdrive",
			StorageSlug:  "gdrive",
			MediaRelPath: rel,
			Mode:         TransferModeLocalUploadGDrive,
			SkipStrm:     false,
		})
		if err != nil {
			t.Fatalf("Execute BDMV upload failed: %v", err)
		}
		if !out.Status {
			t.Fatalf("期望 BDMV 上传成功，实际: %+v", out)
		}
		if out.StrmPath != "" {
			t.Fatalf("全局关闭时 BDMV outcome.StrmPath 必须为空，实际=%q", out.StrmPath)
		}
		if len(strmStore.records) != 0 || len(strmStore.mediaInfos) != 0 {
			t.Fatalf("全局关闭时 BDMV 不应写 strm_record 或 strm_media_info，实际 records=%d mediaInfos=%d",
				len(strmStore.records), len(strmStore.mediaInfos))
		}
		if len(refresher.targets) != 0 {
			t.Fatalf("全局关闭时 BDMV 不应触发媒体服刷新，实际=%v", refresher.targets)
		}
		if len(histStore.records) != 1 || !histStore.records[0].Status {
			t.Fatalf("BDMV 上传仍应正常落库 transferhistory，实际=%+v", histStore.records)
		}
	})

	t.Run("global_enabled_with_SkipStrm_false_preserves_strm_generation", func(t *testing.T) {
		tmpDir := t.TempDir()
		srcFile := filepath.Join(tmpDir, "downloads", "Show.S01E03.mkv")
		if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcFile, []byte("cloud-upload-enabled"), 0o600); err != nil {
			t.Fatal(err)
		}

		strmRoot := filepath.Join(tmpDir, "config", "strm")
		proj := domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/Aniup",
			StrmRoot:  strmRoot,
		}
		strmWriter := &cloudSuiteGateRealWriter{}
		strmStore := &cloudSuiteGateStrmStore{}
		histStore := &gy1aHistoryStore{}
		prober := &cloudSuiteGateProber{}

		tc := NewTransferChain(TransferChainDeps{
			LocalExec:         &cloudSuiteGateLocalExec{},
			CloudExec:         newGY1ACloudExec(),
			StrmWriter:        strmWriter,
			StrmStore:         strmStore,
			HistoryStore:      histStore,
			Prober:            prober,
			Projector:         proj,
			CloudSuiteEnabled: func() bool { return true },
		})

		rel, err := domain.NewMediaRelPath("Show (2026)/Season 1/Show S01E03.mkv")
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
			SkipStrm:     false,
			FileSize:     20,
		})
		if err != nil {
			t.Fatalf("Execute cloud upload failed: %v", err)
		}
		if out.StrmPath == "" || strmWriter.writes != 1 || len(strmStore.records) == 0 || len(strmStore.mediaInfos) != 1 {
			t.Fatalf("全局开启且 SkipStrm=false 应正常生成 .strm、strm_record 与 strm_media_info，实际 strm=%q writes=%d records=%d mediaInfos=%d",
				out.StrmPath, strmWriter.writes, len(strmStore.records), len(strmStore.mediaInfos))
		}
		if _, statErr := os.Stat(out.StrmPath); statErr != nil {
			t.Fatalf("期望 .strm 文件已落盘，stat err=%v", statErr)
		}
	})
}
