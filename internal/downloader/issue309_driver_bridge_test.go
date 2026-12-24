package downloader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func buildIssue309TestTorrent(t *testing.T, announceURL, name string) ([]byte, string) {
	t.Helper()
	raw, err := BencodeEncode(map[string]any{
		"announce": announceURL,
		"info": map[string]any{
			"name":         name,
			"piece length": int64(16384),
			"pieces":       strings.Repeat("a", 20),
			"length":       int64(1024),
		},
	})
	if err != nil {
		t.Fatalf("encode test torrent failed: %v", err)
	}
	h, err := ExtractInfoHash(raw, "")
	if err != nil {
		t.Fatalf("extract infohash failed: %v", err)
	}
	return raw, h
}

func TestIssue309_QBittorrentRecheckAndExport(t *testing.T) {
	ctx := context.Background()
	const secretPasskey = "ISSUE309_SECRET_PK_XYZ"
	const secretAnnounce = "https://tracker.example.invalid/announce?passkey=" + secretPasskey
	torrentBytes, torrentHash := buildIssue309TestTorrent(t, secretAnnounce, "Sample.Release.2026")

	var recheckHashes string
	var exportQueryHash string
	var exportMode string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/recheck":
			_ = r.ParseForm()
			recheckHashes = r.FormValue("hashes")
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/export":
			exportQueryHash = r.URL.Query().Get("hash")
			switch exportMode {
			case "not_found":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("Not Found " + secretAnnounce))
			case "conflict":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("Failed reading torrent " + secretPasskey))
			case "invalid_bencode":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<html>error " + secretPasskey + "</html>"))
			default:
				w.Header().Set("Content-Type", "application/x-bittorrent")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(torrentBytes)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mgr := NewMultiManager(srv.Client())
	mgr.SetLogger(logger)
	if _, err := mgr.Register(InstanceConfig{
		Name:    "qb-test",
		Type:    TypeQBittorrent,
		BaseURL: srv.URL,
	}); err != nil {
		t.Fatalf("register qb failed: %v", err)
	}
	drv, err := mgr.Get("qb-test")
	if err != nil {
		t.Fatalf("get qb failed: %v", err)
	}

	// 1. RecheckTorrents 经由 loggedDownloader 转发至 qB /api/v2/torrents/recheck
	if err := RecheckTorrents(ctx, drv, []string{strings.ToUpper(torrentHash)}); err != nil {
		t.Fatalf("RecheckTorrents failed: %v", err)
	}
	if recheckHashes != torrentHash {
		t.Fatalf("expected recheck hashes=%q, got %q", torrentHash, recheckHashes)
	}

	// 2. ExportTorrent 正常导出合法 .torrent 字节，且日志严禁输出 passkey / announce
	exported, err := ExportTorrent(ctx, drv, strings.ToUpper(torrentHash))
	if err != nil {
		t.Fatalf("ExportTorrent failed: %v", err)
	}
	if exportQueryHash != torrentHash {
		t.Fatalf("expected export hash=%q, got %q", torrentHash, exportQueryHash)
	}
	if !bytes.Equal(exported, torrentBytes) {
		t.Fatalf("exported torrent bytes mismatch")
	}
	if strings.Contains(logBuf.String(), secretPasskey) || strings.Contains(logBuf.String(), "tracker.example.invalid") {
		t.Fatalf("logger leaked sensitive torrent data: %s", logBuf.String())
	}

	// 3. 异常响应（404 / 409 / 非法 Bencode）报错清晰且严禁回显敏感正文
	for _, mode := range []string{"not_found", "conflict", "invalid_bencode"} {
		exportMode = mode
		_, err := ExportTorrent(ctx, drv, torrentHash)
		if err == nil {
			t.Fatalf("mode %s expected error, got nil", mode)
		}
		if strings.Contains(err.Error(), secretPasskey) || strings.Contains(err.Error(), "tracker.example.invalid") {
			t.Fatalf("mode %s error leaked sensitive content: %v", mode, err)
		}
	}
}

func TestIssue309_TransmissionRecheckAndExportUnsupported(t *testing.T) {
	ctx := context.Background()
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	var verifyIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &rpcReq)
		if rpcReq.Method == "torrent-verify" {
			if rawIDs, ok := rpcReq.Arguments["ids"].([]any); ok {
				for _, item := range rawIDs {
					if s, ok := item.(string); ok {
						verifyIDs = append(verifyIDs, s)
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"success","arguments":{}}`))
	}))
	defer srv.Close()

	tr, err := NewTransmissionClient(InstanceConfig{
		Name:    "tr-test",
		Type:    TypeTransmission,
		BaseURL: srv.URL,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewTransmissionClient failed: %v", err)
	}

	// 1. RecheckTorrents 调用 torrent-verify
	if err := RecheckTorrents(ctx, tr, []string{strings.ToUpper(sampleHash)}); err != nil {
		t.Fatalf("TR RecheckTorrents failed: %v", err)
	}
	if len(verifyIDs) != 1 || verifyIDs[0] != sampleHash {
		t.Fatalf("expected torrent-verify ids=[%s], got %v", sampleHash, verifyIDs)
	}

	// 2. ExportTorrent 显式返回 ErrTorrentExportUnsupported（严禁静默成功）
	if _, err := ExportTorrent(ctx, tr, sampleHash); !errors.Is(err, ErrTorrentExportUnsupported) {
		t.Fatalf("expected ErrTorrentExportUnsupported for Transmission, got %v", err)
	}
}

func TestIssue309_RTorrentRecheckAndExportUnsupported(t *testing.T) {
	ctx := context.Background()
	const sampleHash = "abcdef0123456789abcdef0123456789abcdef01"

	var calledBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calledBody = string(b)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
	}))
	defer srv.Close()

	rt, err := NewRTorrentClient(InstanceConfig{
		Name:    "rt-test",
		Type:    TypeRTorrent,
		BaseURL: srv.URL,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewRTorrentClient failed: %v", err)
	}

	if err := RecheckTorrents(ctx, rt, []string{sampleHash}); err != nil {
		t.Fatalf("rT RecheckTorrents failed: %v", err)
	}
	if !strings.Contains(calledBody, "d.check_hash") || !strings.Contains(calledBody, strings.ToUpper(sampleHash)) {
		t.Fatalf("expected d.check_hash with uppercase hash, got: %s", calledBody)
	}

	if _, err := ExportTorrent(ctx, rt, sampleHash); !errors.Is(err, ErrTorrentExportUnsupported) {
		t.Fatalf("expected ErrTorrentExportUnsupported for rTorrent, got %v", err)
	}
}
