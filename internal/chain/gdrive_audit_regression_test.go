package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type gdriveMockCloudExec struct {
	mu           sync.Mutex
	renameCalls  []string
	deleteCalls  []string
	uploadGate   chan struct{}
	uploadCalls  atomic.Int32
	existingStat *CloudFileStat
}

func (m *gdriveMockCloudExec) UploadToCloud(ctx context.Context, storage, localPath, cloudPath string) (*CloudUploadResult, error) {
	return m.UploadToCloudWithOptions(ctx, storage, localPath, cloudPath, CloudUploadOptions{})
}

func (m *gdriveMockCloudExec) UploadToCloudWithOptions(ctx context.Context, storage, localPath, cloudPath string, _ CloudUploadOptions) (*CloudUploadResult, error) {
	m.uploadCalls.Add(1)
	if m.uploadGate != nil {
		select {
		case <-m.uploadGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fid := "gd-orig-id"
	if m.existingStat != nil && m.existingStat.RemoteFileID != "" {
		fid = m.existingStat.RemoteFileID
	}
	return &CloudUploadResult{
		RemoteFileID: fid,
		CloudPath:    cloudPath,
		FileSize:     128,
		Rapid:        false,
	}, nil
}

func (m *gdriveMockCloudExec) RenameCloudFile(_ context.Context, _ string, fileID, newName string) error {
	m.mu.Lock()
	m.renameCalls = append(m.renameCalls, fileID+"->"+newName)
	m.mu.Unlock()
	return nil
}

func (m *gdriveMockCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

func (m *gdriveMockCloudExec) StatCloudPath(_ context.Context, _, _ string) (*CloudFileStat, error) {
	return m.existingStat, nil
}

func (m *gdriveMockCloudExec) DeleteCloudFile(_ context.Context, _ string, fileID, _ string, _ bool) error {
	m.mu.Lock()
	m.deleteCalls = append(m.deleteCalls, fileID)
	m.mu.Unlock()
	return nil
}

// TestAuditRegression_GD29_GD30_GDriveAsyncQueueAndInPlacePatch 回归覆盖 GD-29 与 GD-30：
// 1. GD-29：upload_gdrive 开启 AsyncUpload=true 时直接入队后台异步上传（Queued=true），不再退化同步阻塞；
// 2. GD-30：gdrive 覆盖上传跳过 .mp_bak_* 临时改名，保留同 FileID 原地 PATCH 且不被误删。
func TestAuditRegression_GD29_GD30_GDriveAsyncQueueAndInPlacePatch(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "Movie.2026.mkv")
	if err := os.WriteFile(srcFile, make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. GD-29：AsyncUpload=true 必须立即返回 Queued=true（即使后台上传被 gate 阻塞也不卡主调用）
	gate := make(chan struct{})
	execAsync := &gdriveMockCloudExec{uploadGate: gate}
	tcAsync := NewTransferChain(TransferChainDeps{CloudExec: execAsync})
	defer tcAsync.Close()

	doneCh := make(chan *TransferOutcome, 1)
	start := time.Now()
	out, err := tcAsync.Execute(ctx, TransferTask{
		SrcPath:       srcFile,
		DestRoot:      "/Movies",
		StorageSlug:   domain.CloudSlugGDrive,
		MediaRelPath:  domain.MediaRelPath("Movies/Movie (2026)/Movie (2026).mkv"),
		Mode:          TransferModeLocalUploadGDrive,
		AsyncUpload:   true,
		OverwriteMode: "always",
		Media:         &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Movie", Year: "2026"},
		OnAsyncComplete: func(_ context.Context, o *TransferOutcome, _ error) {
			doneCh <- o
		},
	})
	if err != nil {
		t.Fatalf("GD-29: async upload_gdrive Transfer failed: %v", err)
	}
	if !out.Queued {
		t.Fatalf("GD-29: upload_gdrive with AsyncUpload=true must queue asynchronously instead of blocking sync, out=%+v", out)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("GD-29: async enqueue took too long: %v", time.Since(start))
	}
	close(gate)
	select {
	case fin := <-doneCh:
		if fin == nil || !fin.CloudUploaded {
			t.Fatalf("GD-29: async completion failed: %+v", fin)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GD-29: async upload did not finish")
	}

	// 2. GD-30：gdrive 同步覆盖上传已有同名文件时，禁止调用 RenameCloudFile(.mp_bak_*) 且原地同 ID 覆盖后不得误删自身
	execPatch := &gdriveMockCloudExec{
		existingStat: &CloudFileStat{
			RemoteFileID: "gd-keep-id-42",
			Size:         64,
		},
	}
	tcPatch := NewTransferChain(TransferChainDeps{CloudExec: execPatch})
	defer tcPatch.Close()

	out2, err := tcPatch.Execute(ctx, TransferTask{
		SrcPath:       srcFile,
		DestRoot:      "/Movies",
		StorageSlug:   domain.CloudSlugGDrive,
		MediaRelPath:  domain.MediaRelPath("Movies/Movie (2026)/Movie (2026).mkv"),
		Mode:          TransferModeLocalUploadGDrive,
		AsyncUpload:   false,
		OverwriteMode: "always",
		Media:         &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Movie", Year: "2026"},
	})
	if err != nil || !out2.CloudUploaded || out2.RemoteFileID != "gd-keep-id-42" {
		t.Fatalf("GD-30: in-place overwrite failed: out=%+v err=%v", out2, err)
	}
	execPatch.mu.Lock()
	renames := append([]string(nil), execPatch.renameCalls...)
	deletes := append([]string(nil), execPatch.deleteCalls...)
	execPatch.mu.Unlock()
	if len(renames) != 0 {
		t.Fatalf("GD-30: gdrive overwrite must skip .mp_bak_* rename to preserve in-place PATCH, got renames=%v", renames)
	}
	if len(deletes) != 0 {
		t.Fatalf("GD-30: in-place PATCH keeping same FileID must not delete self, got deletes=%v", deletes)
	}
}
