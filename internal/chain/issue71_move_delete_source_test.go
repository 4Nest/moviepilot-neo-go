package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type issue71MockCloudExec struct {
	failUpload bool
	rapid      bool
}

func (m *issue71MockCloudExec) UploadToCloud(_ context.Context, _ string, _ string, cloudPath string) (*CloudUploadResult, error) {
	if m.failUpload {
		return nil, errors.New("mock upload failed")
	}
	return &CloudUploadResult{
		CloudPath:    cloudPath,
		PickCode:     "pc_test_001",
		RemoteFileID: "fid_test_001",
		FileSize:     1024,
		Rapid:        m.rapid,
	}, nil
}

func (m *issue71MockCloudExec) UploadToCloudWithOptions(ctx context.Context, storageSlug, localPath, cloudPath string, _ CloudUploadOptions) (*CloudUploadResult, error) {
	if m.failUpload {
		return nil, errors.New("mock upload failed")
	}
	return &CloudUploadResult{
		CloudPath:    cloudPath,
		PickCode:     "pc_test_001",
		RemoteFileID: "fid_test_001",
		FileSize:     1024,
		Rapid:        m.rapid,
		NeedUpload:   false,
	}, nil
}

func (m *issue71MockCloudExec) MoveCloudFile(_ context.Context, _, _, targetCloudDir string) (*CloudUploadResult, error) {
	return &CloudUploadResult{CloudPath: targetCloudDir}, nil
}
func (m *issue71MockCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return nil
}

type issue71MockStrmWriter struct{}

func (issue71MockStrmWriter) WriteAtomicStrm(_ context.Context, strmPath string, rec *domain.StrmRecord) error {
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(strmPath, []byte("http://example.com/strm/"+rec.PickCode), 0o644)
}

type issue71MockLocalLinkExec struct{}

func (issue71MockLocalLinkExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func newIssue71TestChain(root string, cloudExec CloudTransferExecutor) *TransferChain {
	return NewTransferChain(TransferChainDeps{
		PathMutex:  keylock.NewPathMutex(),
		CloudExec:  cloudExec,
		LocalExec:  issue71MockLocalLinkExec{},
		StrmWriter: issue71MockStrmWriter{},
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(root, "media"),
			CloudRoot: "/CloudMedia",
			StrmRoot:  filepath.Join(root, "strm"),
		},
	})
}

func TestCloudMoveDeletesLocalSourceAndCompanionsAfterSuccess(t *testing.T) {
	root := t.TempDir()
	// 3 级子目录：root/downloads/Test.Show.S01/ep01.mkv，确保删除后清理空种子子目录但保留 root/downloads
	dlRoot := filepath.Join(root, "downloads")
	showSubDir := filepath.Join(dlRoot, "Test.Show.S01")
	if err := os.MkdirAll(showSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcVideo := filepath.Join(showSubDir, "Test.Show.S01E01.mkv")
	srcSub := filepath.Join(showSubDir, "Test.Show.S01E01.chs.ass")
	if err := os.WriteFile(srcVideo, []byte("video-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcSub, []byte("sub-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	tc := newIssue71TestChain(root, &issue71MockCloudExec{rapid: true})
	rel, err := domain.NewMediaRelPath("TV/Test Show (2026)/Season 1/Test Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}

	out, err := tc.Execute(context.Background(), TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcVideo,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		DeleteSource: true,
		SourceRoot:   dlRoot,
		CompanionFiles: []CompanionFile{
			{SrcPath: srcSub, TargetName: "Test Show - S01E01.chs.ass"},
		},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !out.Status {
		t.Fatalf("expected Status=true")
	}

	if _, err := os.Stat(srcVideo); !os.IsNotExist(err) {
		t.Fatalf("move mode should remove local source video, stat err=%v", err)
	}
	if _, err := os.Stat(srcSub); !os.IsNotExist(err) {
		t.Fatalf("move mode should remove local companion subtitle, stat err=%v", err)
	}
	if _, err := os.Stat(showSubDir); !os.IsNotExist(err) {
		t.Fatalf("empty torrent subdir should be cleaned up, stat err=%v", err)
	}
	if _, err := os.Stat(dlRoot); err != nil {
		t.Fatalf("download root must be preserved, stat err=%v", err)
	}
	syncedSub := filepath.Join(filepath.Dir(out.StrmPath), "Test Show - S01E01.chs.ass")
	if _, err := os.Stat(syncedSub); err != nil {
		t.Fatalf("STRM companion subtitle should still exist at %s: %v", syncedSub, err)
	}
}

func TestCloudCopyPreservesLocalSourceAndFailureNeverDeletesSource(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads", "ShowA")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcCopy := filepath.Join(dlDir, "ShowA.S01E01.mkv")
	if err := os.WriteFile(srcCopy, []byte("video-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcFail := filepath.Join(dlDir, "ShowA.S01E02.mkv")
	if err := os.WriteFile(srcFail, []byte("video-fail"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Copy 模式 (DeleteSource=false) 必须保留源文件
	tcCopy := newIssue71TestChain(root, &issue71MockCloudExec{rapid: false})
	relCopy, _ := domain.NewMediaRelPath("TV/ShowA (2026)/Season 1/ShowA - S01E01.mkv")
	if _, err := tcCopy.Execute(context.Background(), TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcCopy,
		DestStorage:  "u139",
		StorageSlug:  "u139",
		MediaRelPath: relCopy,
		Mode:         TransferModeLocalUpload139,
		DeleteSource: false,
	}); err != nil {
		t.Fatalf("copy upload failed: %v", err)
	}
	if _, err := os.Stat(srcCopy); err != nil {
		t.Fatalf("copy mode must preserve local source, err=%v", err)
	}

	// 2. 上传失败时即使 DeleteSource=true 也绝不能删除源文件
	tcFail := newIssue71TestChain(root, &issue71MockCloudExec{failUpload: true})
	relFail, _ := domain.NewMediaRelPath("TV/ShowA (2026)/Season 1/ShowA - S01E02.mkv")
	if _, err := tcFail.Execute(context.Background(), TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFail,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: relFail,
		Mode:         TransferModeLocalUpload115,
		DeleteSource: true,
	}); err == nil {
		t.Fatalf("expected upload failure")
	}
	if _, err := os.Stat(srcFail); err != nil {
		t.Fatalf("failed upload must never delete local source, err=%v", err)
	}
}

func TestCloudMoveBlurayDirDeletesLocalSourceDir(t *testing.T) {
	root := t.TempDir()
	bdmvDir := filepath.Join(root, "downloads", "TestMovie.BDMV")
	streamDir := filepath.Join(bdmvDir, "BDMV", "STREAM")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(streamDir, "00001.m2ts"), []byte("bdmv-stream"), 0o644); err != nil {
		t.Fatal(err)
	}

	tc := newIssue71TestChain(root, &issue71MockCloudExec{rapid: true})
	rel, _ := domain.NewMediaRelPath("Movies/TestMovie (2026)/TestMovie (2026)")
	out, err := tc.Execute(context.Background(), TransferTask{
		SrcStorage:   "local",
		SrcPath:      bdmvDir,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		DeleteSource: true,
	})
	if err != nil {
		t.Fatalf("bluray cloud move failed: %v", err)
	}
	if !out.Status {
		t.Fatalf("expected bluray status=true")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(bdmvDir); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(bdmvDir); !os.IsNotExist(err) {
		t.Fatalf("bluray cloud move should remove local BDMV dir, stat err=%v", err)
	}
}
