package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue609_SanitizeDownloaderBridgeErrorRedactsSecretsAndInternalAddresses(t *testing.T) {
	raw := `Post "http://admin:fake-pass@10.0.0.9:8080/api/v2/torrents/recheck?passkey=fake-pk&token=fake-tok": ` +
		`dial tcp 10.0.0.9:8080: connect: connection refused; ` +
		`peer=[::1]:9091 host=172.16.0.4:8080 local=127.0.0.1:8080; ` +
		`Cookie: SID=fake-cookie; Authorization: Bearer fake-bearer; Basic dXNlcjpwYXNz; ` +
		`file=/etc/passwd` + "\n" +
		"goroutine 17 [running]:\ninternal/api/adapters.go:2220 +0x1a"

	cleaned := SanitizeDownloaderBridgeError(raw)
	if cleaned == "" {
		t.Fatal("SanitizeDownloaderBridgeError returned empty string")
	}
	for _, want := range []string{"[redacted-url]", "[redacted-ip]", "[redacted-path]", "connection refused"} {
		if !strings.Contains(cleaned, want) {
			t.Fatalf("expected cleaned message to contain %q, got %q", want, cleaned)
		}
	}
	for _, leaked := range []string{
		"fake-pass",
		"10.0.0.9",
		"fake-pk",
		"fake-tok",
		"::1",
		"172.16.0.4",
		"127.0.0.1",
		"fake-cookie",
		"fake-bearer",
		"dXNlcjpwYXNz",
		"/etc/passwd",
		"goroutine 17",
		"adapters.go:2220",
		"/api/v2/torrents/recheck",
	} {
		if strings.Contains(cleaned, leaked) {
			t.Fatalf("SanitizeDownloaderBridgeError leaked %q in %q", leaked, cleaned)
		}
	}
	// 验证二次脱敏幂等
	if second := SanitizeDownloaderBridgeError(cleaned); second != cleaned {
		t.Fatalf("SanitizeDownloaderBridgeError is not idempotent:\nfirst =%q\nsecond=%q", cleaned, second)
	}
}

func TestIssue609_HostBridgeTransferTorrentPartialSuccessHTTP200(t *testing.T) {
	tmpDir := t.TempDir()
	const (
		srcHash      = "1111111111222222222233333333334444444444"
		targetHash   = "abcdef0123456789abcdef0123456789abcdef01"
		torrentTitle = "Hybrid.Movie.2026"
		pluginToken  = "tok-issue-609-transfer"
	)

	gw := &stubDownloaderControlGateway{
		transferFn: func(_ context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
			// 模拟目标入种成功（BEP-52 Hybrid 索引哈希与源哈希不同）但触发 recheck 失败的部分成功响应，
			// 并故意在 Message 中带入内网 URL/IP 与凭据以验证桥接层二次脱敏兜底。
			return &pluginsdk.TransferTorrentResponse{
				Success:          true,
				SourceDownloader: req.SourceDownloader,
				TargetDownloader: req.TargetDownloader,
				SourceHash:       req.Hash,
				Hash:             targetHash,
				Name:             torrentTitle,
				AlreadyExists:    true,
				SourceStopped:    req.StopSource,
				Rechecked:        false,
				Message:          `种子已添加至目标下载器 dst-qb5，但触发 recheck 失败: Post "http://admin:fake-pass@10.0.0.7:8080/api/v2/torrents/recheck?token=fake-tok": dial tcp 10.0.0.7:8080: connection refused`,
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

	registerBridgeTestPlugin(
		mgr,
		"TorrentTransferPlug",
		pluginToken,
		[]string{pluginsdk.PermDownloaderWrite, pluginsdk.PermDownloaderRead},
		[]string{pluginsdk.PermDownloaderWrite, pluginsdk.PermDownloaderRead},
	)

	// 1. 直接验证 HTTP Handler 返回 HTTP 200 与结构化 JSON（非 HTTP 500 裸错误）
	handler := mgr.buildHostBridgeHandler()
	reqBody, _ := json.Marshal(pluginsdk.TransferTorrentRequest{
		SourceDownloader: "src-qb4",
		TargetDownloader: "dst-qb5",
		Hash:             srcHash,
		Recheck:          true,
		StopSource:       true,
	})
	httpReq := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/downloaders/transfer", bytes.NewReader(reqBody))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(pluginsdk.HeaderPluginToken, pluginToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 for partial-success recheck failure, got %d: %s", rec.Code, rec.Body.String())
	}

	rawJSON := rec.Body.String()
	for _, leaked := range []string{"fake-pass", "10.0.0.7", "fake-tok", "/api/v2/torrents/recheck"} {
		if strings.Contains(rawJSON, leaked) {
			t.Fatalf("HTTP response leaked sensitive fragment %q: %s", leaked, rawJSON)
		}
	}

	var parsed pluginsdk.TransferTorrentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal TransferTorrentResponse failed: %v (body=%s)", err, rawJSON)
	}
	if !parsed.Success || parsed.SourceHash != srcHash || parsed.Hash != targetHash || parsed.Name != torrentTitle || !parsed.AlreadyExists || !parsed.SourceStopped || parsed.Rechecked {
		t.Fatalf("unexpected parsed HTTP response: %+v", parsed)
	}
	if !strings.Contains(parsed.Message, "触发 recheck 失败") || !strings.Contains(parsed.Message, "connection refused") {
		t.Fatalf("expected sanitized recheck warning in HTTP Message, got %q", parsed.Message)
	}

	// 2. 通过真实 UDS HostClient 端到端解码验证插件侧拿到的结构体完整一致
	cli := pluginsdk.NewHostClient(mgr.hostSocketPath, pluginToken)
	txResp, err := cli.TransferTorrent(context.Background(), pluginsdk.TransferTorrentRequest{
		SourceDownloader: "src-qb4",
		TargetDownloader: "dst-qb5",
		Hash:             srcHash,
		Recheck:          true,
		StopSource:       true,
	})
	if err != nil {
		t.Fatalf("HostClient.TransferTorrent expected nil error on partial success, got %v", err)
	}
	if txResp == nil || !txResp.Success || txResp.Hash != targetHash || txResp.SourceHash != srcHash || txResp.Rechecked {
		t.Fatalf("unexpected HostClient TransferTorrent response: %+v", txResp)
	}
	if !strings.Contains(txResp.Message, "触发 recheck 失败") || strings.Contains(txResp.Message, "10.0.0.7") || strings.Contains(txResp.Message, "fake-pass") {
		t.Fatalf("unexpected HostClient TransferTorrent Message: %q", txResp.Message)
	}
}
