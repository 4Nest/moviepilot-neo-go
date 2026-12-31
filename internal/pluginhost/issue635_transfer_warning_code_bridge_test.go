package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue635_HostFeaturesAndUDSBridgeTransferWarningCode(t *testing.T) {
	// 1. 未配置 Downloader 网关时不宣告 downloader.transfer.warning_code.v1
	bareDir := t.TempDir()
	bareMgr, err := NewManager(Config{
		PluginsDir: filepath.Join(bareDir, "plugins"),
		ConfigDir:  filepath.Join(bareDir, "config"),
		RunDir:     filepath.Join(bareDir, "run"),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager bare failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())

	if slices.Contains(bareMgr.HostFeatures(), pluginsdk.HostFeatureDownloaderTransferWarningCode) {
		t.Fatalf("bare HostFeatures must not advertise %q: %v", pluginsdk.HostFeatureDownloaderTransferWarningCode, bareMgr.HostFeatures())
	}

	// 2. 配置 Downloader 网关后宣告能力位并经真实 UDS 端到端透传 warning_code
	const (
		pluginToken = "tok-issue-635-uds"
		testHash    = "2222222222222222222222222222222222222201"
	)
	stub := &issue631BridgeDownloaderStub{}

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  filepath.Join(tmpDir, "config"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Downloader: stub,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloaderTransferWarningCode) {
		t.Fatalf("HostFeatures missing %q: %v", pluginsdk.HostFeatureDownloaderTransferWarningCode, mgr.HostFeatures())
	}

	registerBridgeTestPlugin(
		mgr,
		"TransferWarningPlug",
		pluginToken,
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
	)

	ctx := context.Background()
	cli := pluginsdk.NewHostClient(mgr.hostSocketPath, pluginToken)

	// 2a. GET /host/v1/capabilities 宣告 downloader.transfer.warning_code.v1
	caps, err := cli.GetHostCapabilities(ctx)
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureDownloaderTransferWarningCode) {
		t.Fatalf("capabilities missing %q: %v", pluginsdk.HostFeatureDownloaderTransferWarningCode, caps.Features)
	}

	// 构造原始 UDS HTTP 客户端，校验响应 JSON 中 warning_code 的省略与透出
	udsHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dctx, "unix", mgr.hostSocketPath)
			},
		},
		Timeout: 5 * time.Second,
	}
	postRawTransfer := func() []byte {
		t.Helper()
		payload, _ := json.Marshal(pluginsdk.TransferTorrentRequest{
			SourceDownloader: "qb",
			TargetDownloader: "tr",
			Hash:             testHash,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://host/host/v1/downloaders/transfer", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(pluginsdk.HeaderPluginToken, pluginToken)
		resp, err := udsHTTP.Do(req)
		if err != nil {
			t.Fatalf("raw UDS POST /host/v1/downloaders/transfer failed: %v", err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", resp.StatusCode, string(raw))
		}
		return raw
	}

	// 2b. 正常成功时省略 warning_code
	stub.xferResp = &pluginsdk.TransferTorrentResponse{
		Success:          true,
		SourceDownloader: "qb",
		TargetDownloader: "tr",
		SourceHash:       testHash,
		Hash:             testHash,
		Message:          "ok",
	}
	rawOK := postRawTransfer()
	if strings.Contains(string(rawOK), "warning_code") {
		t.Fatalf("normal transfer JSON must omit warning_code, got %s", string(rawOK))
	}
	txOK, err := cli.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb",
		TargetDownloader: "tr",
		Hash:             testHash,
	})
	if err != nil {
		t.Fatalf("HostClient.TransferTorrent ok failed: %v", err)
	}
	if txOK == nil || !txOK.Success || txOK.WarningCode != "" || txOK.Message != "ok" {
		t.Fatalf("unexpected normal response: %+v", txOK)
	}

	// 2c. 护栏失败时端到端透传 warning_code="selection_guard_failed" 且 Message 脱敏
	stub.xferResp = &pluginsdk.TransferTorrentResponse{
		Success:          true,
		SourceDownloader: "qb",
		TargetDownloader: "tr",
		SourceHash:       testHash,
		Hash:             testHash,
		Rechecked:        false,
		WarningCode:      pluginsdk.TransferWarningSelectionGuardFailed,
		Message:          "种子已添加至目标下载器 tr，但应用源端文件勾选失败（http://admin:SECRET_635@10.0.0.9:8080/api），目标种子已保持暂停、未自动启动",
	}
	rawGuard := postRawTransfer()
	if !strings.Contains(string(rawGuard), `"warning_code":"selection_guard_failed"`) {
		t.Fatalf("guard failed JSON must contain warning_code=selection_guard_failed, got %s", string(rawGuard))
	}
	txGuard, err := cli.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb",
		TargetDownloader: "tr",
		Hash:             testHash,
	})
	if err != nil {
		t.Fatalf("HostClient.TransferTorrent guard failed: %v", err)
	}
	if txGuard == nil || !txGuard.Success || txGuard.Rechecked || txGuard.WarningCode != pluginsdk.TransferWarningSelectionGuardFailed {
		t.Fatalf("unexpected guard response: %+v", txGuard)
	}
	if strings.Contains(txGuard.Message, "SECRET_635") || strings.Contains(txGuard.Message, "10.0.0.9") {
		t.Fatalf("transfer message leaked secret: %q", txGuard.Message)
	}
}
