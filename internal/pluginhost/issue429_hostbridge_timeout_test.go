package pluginhost

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue429_HostBridgeServerNoWriteTimeoutAndEndToEndLongOp(t *testing.T) {
	tmpDir := t.TempDir()
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	ctxCanceledCh := make(chan struct{}, 1)
	slowSleep := func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			select {
			case ctxCanceledCh <- struct{}{}:
			default:
			}
			return ctx.Err()
		}
	}

	gw := &stubDownloaderControlGateway{
		transferFn: func(ctx context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
			if err := slowSleep(ctx, 150*time.Millisecond); err != nil {
				return nil, err
			}
			return &pluginsdk.TransferTorrentResponse{
				Success:          true,
				SourceDownloader: req.SourceDownloader,
				TargetDownloader: req.TargetDownloader,
				SourceHash:       req.Hash,
				Hash:             req.Hash,
				Message:          "ok",
			}, nil
		},
		addFn: func(ctx context.Context, req pluginsdk.AddTorrentRequest, _ []byte) (*pluginsdk.AddTorrentResponse, error) {
			if err := slowSleep(ctx, 150*time.Millisecond); err != nil {
				return nil, err
			}
			return &pluginsdk.AddTorrentResponse{
				Success:    true,
				Downloader: req.Downloader,
				Hash:       sampleHash,
				Message:    "ok",
			}, nil
		},
		controlFn: func(ctx context.Context, req pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error) {
			if err := slowSleep(ctx, 150*time.Millisecond); err != nil {
				return nil, err
			}
			return &pluginsdk.ControlTorrentsResponse{
				Success:    true,
				Downloader: req.Downloader,
				Action:     req.Action,
				Affected:   len(req.Hashes),
				Message:    "ok",
			}, nil
		},
	}

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Downloader: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	// 确认宿主 UDS HTTP Server 未配置可能提前截断长耗时操作的 WriteTimeout/ReadTimeout
	if mgr.hostServer == nil {
		t.Fatal("hostServer must be initialized")
	}
	if mgr.hostServer.WriteTimeout != 0 {
		t.Fatalf("hostServer.WriteTimeout = %v, want 0 so long downloader bridge ops are not cut off", mgr.hostServer.WriteTimeout)
	}
	if mgr.hostServer.ReadTimeout != 0 {
		t.Fatalf("hostServer.ReadTimeout = %v, want 0", mgr.hostServer.ReadTimeout)
	}
	if mgr.hostServer.ReadHeaderTimeout <= 0 {
		t.Fatalf("hostServer.ReadHeaderTimeout = %v, want > 0", mgr.hostServer.ReadHeaderTimeout)
	}

	const token = "tok-issue-429-bridge"
	registerBridgeTestPlugin(
		mgr,
		"TransferBridgeTest",
		token,
		[]string{pluginsdk.PermDownloaderWrite, pluginsdk.PermDownloaderRead},
		[]string{pluginsdk.PermDownloaderWrite, pluginsdk.PermDownloaderRead},
	)

	cli := pluginsdk.NewHostClient(mgr.hostSocketPath, token)
	// 将常规默认超时调短至 50ms，验证长耗时下载器写接口走 DefaultLongOperationTimeout 而成功完成
	cli.SetTimeout(50 * time.Millisecond)

	txResp, err := cli.TransferTorrent(context.Background(), pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             sampleHash,
	})
	if err != nil || txResp == nil || !txResp.Success {
		t.Fatalf("TransferTorrent over UDS failed: resp=%+v err=%v", txResp, err)
	}

	addResp, err := cli.AddTorrent(context.Background(), pluginsdk.AddTorrentRequest{
		Downloader: "qb-dst",
		Magnet:     "magnet:?xt=urn:btih:" + sampleHash,
	})
	if err != nil || addResp == nil || !addResp.Success {
		t.Fatalf("AddTorrent over UDS failed: resp=%+v err=%v", addResp, err)
	}

	ctrlResp, err := cli.ControlTorrents(context.Background(), pluginsdk.ControlTorrentsRequest{
		Downloader: "qb-dst",
		Hashes:     []string{sampleHash},
		Action:     pluginsdk.DownloaderActionRecheck,
	})
	if err != nil || ctrlResp == nil || !ctrlResp.Success {
		t.Fatalf("ControlTorrents over UDS failed: resp=%+v err=%v", ctrlResp, err)
	}

	// 客户端传入更短 ctx deadline 时，客户端准确返回 DeadlineExceeded，且宿主请求上下文能收到取消信号
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = cli.TransferTorrent(shortCtx, pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             sampleHash,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on short ctx, got %v", err)
	}
	select {
	case <-ctxCanceledCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected host bridge handler r.Context() to be canceled after client timeout")
	}
}
