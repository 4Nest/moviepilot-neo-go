package chain

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestGDrive_TransferChain_UploadSkipsRapidAndRejectsCrossCloudSource(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "Dune.Part.Two.2024.2160p.mkv")
	if err := os.WriteFile(srcFile, []byte("gdrive-video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	if m, ok := ParseTransferMode("upload_gdrive"); !ok || m != TransferModeLocalUploadGDrive {
		t.Fatalf("ParseTransferMode(upload_gdrive) failed: m=%q ok=%v", m, ok)
	}
	if !IsSupportedTransferStorage("gdrive") || !IsSupportedTransferStorage("GoogleDrive") {
		t.Fatal("expected gdrive and aliases supported")
	}
	if up, rapid, ok := cloudUploadModesForStorageStrict("gdrive"); !ok || up != TransferModeLocalUploadGDrive || rapid != TransferModeLocalUploadGDrive {
		t.Fatalf("unexpected cloudUploadModesForStorageStrict(gdrive): up=%s rapid=%s ok=%v", up, rapid, ok)
	}

	var rapidProbeSeen int
	var uploadCalls int
	var lastUploadStorage string
	cloudExec := &gdriveTestCloudExec{
		onUpload: func(storage, cloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
			if opts.RapidOnly {
				rapidProbeSeen++
			}
			uploadCalls++
			lastUploadStorage = storage
			return &CloudUploadResult{
				RemoteFileID: "gd-fid-1001",
				CloudPath:    cloudPath,
				FileSize:     20,
			}, nil
		},
	}
	hist := &gy1aHistoryStore{}
	strmWriter := &gy1aStrmWriter{}
	strmStore := &gy1aStrmStore{}
	// 故意将全局策略设为「仅秒传」，验证 gdrive 自动跳过秒传探测直接走 resumable 上传！
	pol := domain.DefaultCloud115UploadPolicy()
	pol.NonRapidStrategy = domain.NonRapidRapidOnly
	pol.CheckInstantUpload = true

	tc := NewTransferChain(TransferChainDeps{
		CloudExec:    cloudExec,
		LocalExec:    &gy1aLocalExec{},
		HistoryStore: hist,
		StrmWriter:   strmWriter,
		StrmStore:    strmStore,
		UploadPolicy: &pol,
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmp, "local_lib"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmp, "strm"),
		},
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("电影/Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "gdrive",
		StorageSlug:  "googledrive",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUploadGDrive,
	})
	if err != nil || out == nil || !out.Status || !out.CloudUploaded {
		t.Fatalf("gdrive upload failed: out=%+v err=%v", out, err)
	}
	if rapidProbeSeen != 0 {
		t.Fatalf("Google Drive does not support rapid upload, expected 0 RapidOnly probes, got %d", rapidProbeSeen)
	}
	if uploadCalls != 1 || lastUploadStorage != "gdrive" {
		t.Fatalf("expected 1 upload to gdrive, got calls=%d storage=%q", uploadCalls, lastUploadStorage)
	}
	if out.ActualMode != TransferModeLocalUploadGDrive || out.DestStorage != "gdrive" {
		t.Fatalf("unexpected outcome: %+v", out)
	}

	// 伪造非 local 源存储搭配 upload_gdrive 必须 Fail-Closed 拒绝
	if _, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "gdrive",
		SrcPath:      "/Movies/A.mkv",
		DestStorage:  "gdrive",
		StorageSlug:  "gdrive",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUploadGDrive,
	}); err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatalf("expected Fail-Closed rejection for non-local upload_gdrive, got %v", err)
	}
}

type gdriveTestCloudExec struct {
	onUpload func(storage, cloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error)
}

func (e *gdriveTestCloudExec) UploadToCloud(ctx context.Context, storage, localPath, cloudPath string) (*CloudUploadResult, error) {
	return e.UploadToCloudWithOptions(ctx, storage, localPath, cloudPath, CloudUploadOptions{})
}

func (e *gdriveTestCloudExec) UploadToCloudWithOptions(_ context.Context, storage, _, cloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	return e.onUpload(storage, cloudPath, opts)
}

func (e *gdriveTestCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return nil, nil
}

func (e *gdriveTestCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error { return nil }
func (e *gdriveTestCloudExec) StatCloudPath(_ context.Context, _, _ string) (*CloudFileStat, error) {
	return nil, nil
}
func (e *gdriveTestCloudExec) DeleteCloudFile(_ context.Context, _, _, _ string) error { return nil }
