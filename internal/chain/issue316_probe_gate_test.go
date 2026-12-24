package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type countingLocalProber struct {
	calls atomic.Int32
}

func (p *countingLocalProber) ProbeLocal(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	p.calls.Add(1)
	return &domain.StrmMediaInfo{
		Container: "mkv",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "hevc", Width: 1920, Height: 1080},
		},
	}, nil
}

type localCopyExec struct{}

func (localCopyExec) TransferLocal(_ context.Context, src, dest string, _ TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0o644)
}

func TestIssue316_TransferMediaInfoProbeGate(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "src", "Dune.2024.1080p.mkv")
	if err := os.MkdirAll(filepath.Dir(srcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, []byte("fake-video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	var probeEnabled atomic.Bool
	probeEnabled.Store(false)
	prober := &countingLocalProber{}
	hist := &mockHistoryStore{}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "lib"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:    localCopyExec{},
		Prober:       prober,
		StrmStore:    newMockStrmStore(),
		HistoryStore: hist,
		ShouldProbeLocal: func(context.Context) bool {
			return probeEnabled.Load()
		},
	})

	relFile, err := domain.NewMediaRelPath("电影/Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	relBDMV, err := domain.NewMediaRelPath("电影/Dune (2024)/Dune.2024.BDMV")
	if err != nil {
		t.Fatal(err)
	}

	// 1. TransferMediaInfoProbe=false 时，本地整理必须严格跳过 ProbeLocal
	out1, err := tc.Execute(ctx, TransferTask{
		SrcPath:       srcFile,
		SrcStorage:    "local",
		DestStorage:   "local",
		MediaRelPath:  relFile,
		Mode:          "copy",
		OverwriteMode: "always",
		Media:         &domain.MediaInfo{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie, TMDBID: 693134},
		Parsed:        &domain.ParsedMedia{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie},
	})
	if err != nil || !out1.Status {
		t.Fatalf("本地整理失败: out=%+v err=%v", out1, err)
	}
	if prober.calls.Load() != 0 || out1.MediaProbed {
		t.Fatalf("关闭 TransferMediaInfoProbe 时不应调用 ProbeLocal: calls=%d mediaProbed=%v", prober.calls.Load(), out1.MediaProbed)
	}

	// 2. 热开启 TransferMediaInfoProbe=true 后，下一次整理立即正常调用 ProbeLocal
	probeEnabled.Store(true)
	out2, err := tc.Execute(ctx, TransferTask{
		SrcPath:       srcFile,
		SrcStorage:    "local",
		DestStorage:   "local",
		MediaRelPath:  relFile,
		Mode:          "copy",
		OverwriteMode: "always",
		Media:         &domain.MediaInfo{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie, TMDBID: 693134},
		Parsed:        &domain.ParsedMedia{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie},
	})
	if err != nil || !out2.Status {
		t.Fatalf("本地整理失败: out=%+v err=%v", out2, err)
	}
	if prober.calls.Load() != 1 || !out2.MediaProbed {
		t.Fatalf("开启 TransferMediaInfoProbe 后应调用 ProbeLocal 1 次: calls=%d mediaProbed=%v", prober.calls.Load(), out2.MediaProbed)
	}

	// 3. 验证单文件上云路径与 BDMV 原盘上云路径同样受 ShouldProbeLocal 门控
	probeEnabled.Store(false)
	tcCloud := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "lib2"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm2"),
		},
		CloudExec:    &mockCloudTransfer{},
		StrmWriter:   &mockStrmWriter{},
		Prober:       prober,
		StrmStore:    newMockStrmStore(),
		HistoryStore: hist,
		ShouldProbeLocal: func(context.Context) bool {
			return probeEnabled.Load()
		},
	})
	outCloud, err := tcCloud.Execute(ctx, TransferTask{
		SrcPath:       srcFile,
		SrcStorage:    "local",
		DestStorage:   "u115",
		StorageSlug:   "u115",
		MediaRelPath:  relFile,
		Mode:          TransferModeLocalUpload115,
		OverwriteMode: "always",
		Media:         &domain.MediaInfo{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie, TMDBID: 693134},
		Parsed:        &domain.ParsedMedia{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie},
	})
	if err != nil || !outCloud.Status {
		t.Fatalf("上云整理失败: out=%+v err=%v", outCloud, err)
	}
	if prober.calls.Load() != 1 {
		t.Fatalf("关闭 TransferMediaInfoProbe 时单文件上云不应调用 ProbeLocal: calls=%d", prober.calls.Load())
	}

	// BDMV 原盘目录上云
	bdmvDir := filepath.Join(tmpDir, "bdmv_src", "Dune.2024.BDMV")
	streamDir := filepath.Join(bdmvDir, "BDMV", "STREAM")
	if err := os.MkdirAll(streamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(streamDir, "00001.m2ts"), []byte("fake-m2ts-stream-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	outBDMV, err := tcCloud.Execute(ctx, TransferTask{
		SrcPath:       bdmvDir,
		SrcStorage:    "local",
		DestStorage:   "u115",
		StorageSlug:   "u115",
		MediaRelPath:  relBDMV,
		Mode:          TransferModeLocalUpload115,
		OverwriteMode: "always",
		Media:         &domain.MediaInfo{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie, TMDBID: 693134},
		Parsed:        &domain.ParsedMedia{Title: "Dune", Year: "2024", Type: domain.MediaTypeMovie},
	})
	if err != nil || !outBDMV.Status {
		t.Fatalf("BDMV 上云整理失败: out=%+v err=%v", outBDMV, err)
	}
	if prober.calls.Load() != 1 {
		t.Fatalf("关闭 TransferMediaInfoProbe 时 BDMV 上云不应调用 ProbeLocal: calls=%d", prober.calls.Load())
	}
}
