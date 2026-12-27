package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func assertClientTimeoutError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("预期返回超时错误，实际为 nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时错误应保留 context.DeadlineExceeded 链，实际: %v", err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("超时错误应满足 net.Error Timeout()=true，实际: %v", err)
	}
}

func TestIssue429_HostClientTimeoutDefaultsAndSetTimeout(t *testing.T) {
	if DefaultHostClientTimeout != 35*time.Second {
		t.Fatalf("DefaultHostClientTimeout = %v, want 35s", DefaultHostClientTimeout)
	}
	if DefaultLongOperationTimeout != 3*time.Minute {
		t.Fatalf("DefaultLongOperationTimeout = %v, want 3m", DefaultLongOperationTimeout)
	}

	cli := NewHostClient("/tmp/unused-issue429.sock", "tok")
	if got := cli.effectiveTimeout(); got != DefaultHostClientTimeout {
		t.Fatalf("initial effectiveTimeout = %v, want %v", got, DefaultHostClientTimeout)
	}
	if got := cli.effectiveLongOpTimeout(); got != DefaultLongOperationTimeout {
		t.Fatalf("initial effectiveLongOpTimeout = %v, want %v", got, DefaultLongOperationTimeout)
	}

	// SetTimeout 调小时不影响长耗时操作默认超时
	cli.SetTimeout(10 * time.Second)
	if got := cli.effectiveTimeout(); got != 10*time.Second {
		t.Fatalf("effectiveTimeout after SetTimeout(10s) = %v, want 10s", got)
	}
	if got := cli.effectiveLongOpTimeout(); got != DefaultLongOperationTimeout {
		t.Fatalf("effectiveLongOpTimeout should remain %v when SetTimeout is smaller, got %v", DefaultLongOperationTimeout, got)
	}

	// SetTimeout 超过长耗时默认超时时，长耗时操作同步取较大值
	cli.SetTimeout(5 * time.Minute)
	if got := cli.effectiveLongOpTimeout(); got != 5*time.Minute {
		t.Fatalf("effectiveLongOpTimeout should expand to 5m, got %v", got)
	}

	// SetTimeout(<=0) 恢复默认 35s
	cli.SetTimeout(0)
	if got := cli.effectiveTimeout(); got != DefaultHostClientTimeout {
		t.Fatalf("effectiveTimeout after reset = %v, want %v", got, DefaultHostClientTimeout)
	}
}

func TestIssue429_HostClientRespectsContextDeadlineOverDefault(t *testing.T) {
	const token = "tok-issue-429"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/kv/slow", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 160*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "value": "ok"})
	})
	mux.HandleFunc("/host/v1/storage/write", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 160*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(StorageWriteResponse{Success: true, Target: "subtitle", Path: "/media/demo.srt"})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, token)
	// 用较短的默认超时模拟 35s 常规默认超时，保持单测快速且确定
	cli.SetTimeout(60 * time.Millisecond)

	// 1. 无 ctx deadline 时，常规 RPC 受默认超时保护并触发可识别的超时错误
	var got string
	_, err := cli.KVGet(context.Background(), "slow", &got)
	assertClientTimeoutError(t, err)

	// 2. 传入更长 ctx deadline 时，不再受默认超时硬顶截断，可完整等待成功返回
	longCtx, longCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer longCancel()
	found, err := cli.KVGet(longCtx, "slow", &got)
	if err != nil || !found || got != "ok" {
		t.Fatalf("带更长 ctx deadline 时应成功返回，got found=%v val=%q err=%v", found, got, err)
	}

	// 3. WriteStorageFile 同样尊重更长 ctx deadline
	writeCtx, writeCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer writeCancel()
	wResp, err := cli.WriteStorageFile(writeCtx, "subtitle", "local", "/media/demo.srt", []byte("1\n00:00:00,000 --> 00:00:01,000\nhi\n"), true)
	if err != nil || wResp == nil || !wResp.Success {
		t.Fatalf("WriteStorageFile 带更长 ctx deadline 时应成功返回，resp=%+v err=%v", wResp, err)
	}

	// 4. 传入更短 ctx deadline 时，按 ctx 提前超时
	cli.SetTimeout(2 * time.Second)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	_, err = cli.KVGet(shortCtx, "slow", &got)
	assertClientTimeoutError(t, err)
}

func TestIssue429_LongDownloaderOpsUseLongDefaultAndRespectContext(t *testing.T) {
	const token = "tok-issue-429-dl"
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/downloaders/transfer", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 150*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TransferTorrentResponse{
			Success:          true,
			SourceDownloader: "qb-src",
			TargetDownloader: "tr-dst",
			SourceHash:       sampleHash,
			Hash:             sampleHash,
			Message:          "ok",
		})
	})
	mux.HandleFunc("/host/v1/downloaders/add", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 150*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AddTorrentResponse{
			Success:    true,
			Downloader: "qb-dst",
			Hash:       sampleHash,
			Message:    "ok",
		})
	})
	mux.HandleFunc("/host/v1/downloaders/control", func(w http.ResponseWriter, r *http.Request) {
		if !sleepWithContext(r.Context(), 150*time.Millisecond) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ControlTorrentsResponse{
			Success:    true,
			Downloader: "qb-dst",
			Action:     DownloaderActionRecheck,
			Affected:   1,
			Message:    "ok",
		})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, token)
	// 常规默认超时设为 50ms，长耗时默认超时设为 500ms，验证三个长耗时接口不受常规默认超时误杀
	cli.SetTimeout(50 * time.Millisecond)
	cli.longOpTimeoutNs.Store(int64(500 * time.Millisecond))

	txResp, err := cli.TransferTorrent(context.Background(), TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             sampleHash,
	})
	if err != nil || txResp == nil || !txResp.Success {
		t.Fatalf("无 ctx deadline 时 TransferTorrent 应走长耗时默认超时并成功，resp=%+v err=%v", txResp, err)
	}

	addResp, err := cli.AddTorrent(context.Background(), AddTorrentRequest{
		Downloader: "qb-dst",
		Magnet:     "magnet:?xt=urn:btih:" + sampleHash,
	})
	if err != nil || addResp == nil || !addResp.Success {
		t.Fatalf("无 ctx deadline 时 AddTorrent 应走长耗时默认超时并成功，resp=%+v err=%v", addResp, err)
	}

	ctrlResp, err := cli.ControlTorrents(context.Background(), ControlTorrentsRequest{
		Downloader: "qb-dst",
		Hashes:     []string{sampleHash},
		Action:     DownloaderActionRecheck,
	})
	if err != nil || ctrlResp == nil || !ctrlResp.Success {
		t.Fatalf("无 ctx deadline 时 ControlTorrents 应走长耗时默认超时并成功，resp=%+v err=%v", ctrlResp, err)
	}

	// 长耗时接口在传入更短 ctx deadline 时仍严格按 ctx 提前超时
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shortCancel()
	_, err = cli.TransferTorrent(shortCtx, TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             sampleHash,
	})
	assertClientTimeoutError(t, err)

	// 无 ctx deadline 且超过长耗时默认超时时，仍受兜底保护并报可识别超时错误
	cli.longOpTimeoutNs.Store(int64(50 * time.Millisecond))
	_, err = cli.TransferTorrent(context.Background(), TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             sampleHash,
	})
	assertClientTimeoutError(t, err)

	// 传入比长耗时默认超时更长的 ctx deadline 时，同样尊重 ctx deadline
	overrideCtx, overrideCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer overrideCancel()
	txResp, err = cli.TransferTorrent(overrideCtx, TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             sampleHash,
	})
	if err != nil || txResp == nil || !txResp.Success {
		t.Fatalf("长耗时接口带更长 ctx deadline 时应成功返回，resp=%+v err=%v", txResp, err)
	}
}

func TestIssue429_TimeoutErrorSemanticsDistinctFromHostBusinessError(t *testing.T) {
	const token = "tok-issue-429-err"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/kv/slow-body", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			_, _ = w.Write([]byte(`{"found":true`))
			flusher.Flush()
		}
		if !sleepWithContext(r.Context(), 200*time.Millisecond) {
			return
		}
		_, _ = w.Write([]byte(`,"value":"late"}`))
	})
	mux.HandleFunc("/host/v1/downloaders/transfer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "目标下载器拒绝写入"})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, token)
	cli.SetTimeout(60 * time.Millisecond)

	// 1. 响应体流式读取阶段超时同样保留 context.DeadlineExceeded 与 net.Error Timeout()
	var out string
	_, err := cli.KVGet(context.Background(), "slow-body", &out)
	assertClientTimeoutError(t, err)

	// 2. 宿主返回的结构化业务错误不会误命中 context.DeadlineExceeded 或 net.Error Timeout()
	_, bizErr := cli.TransferTorrent(context.Background(), TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             "0123456789abcdef0123456789abcdef01234567",
	})
	if bizErr == nil {
		t.Fatal("预期返回宿主业务错误")
	}
	if errors.Is(bizErr, context.DeadlineExceeded) {
		t.Fatalf("宿主业务错误不应命中 context.DeadlineExceeded: %v", bizErr)
	}
	var netErr net.Error
	if errors.As(bizErr, &netErr) && netErr.Timeout() {
		t.Fatalf("宿主业务错误不应命中 net.Error Timeout(): %v", bizErr)
	}
}
