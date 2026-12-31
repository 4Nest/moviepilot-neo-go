package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func buildAPITestTorrent(t *testing.T, announce, name string) ([]byte, string) {
	t.Helper()
	raw, err := downloader.BencodeEncode(map[string]any{
		"announce": announce,
		"info": map[string]any{
			"name":         name,
			"piece length": int64(16384),
			"pieces":       strings.Repeat("b", 20),
			"length":       int64(2048),
		},
	})
	if err != nil {
		t.Fatalf("BencodeEncode failed: %v", err)
	}
	h, err := downloader.ExtractInfoHash(raw, "")
	if err != nil {
		t.Fatalf("ExtractInfoHash failed: %v", err)
	}
	return raw, h
}

func TestIssue309_FullCapabilitiesTransferControlTagsAndAdd(t *testing.T) {
	ctx := context.Background()
	const secretPasskey = "TOPSECRET_PASSKEY_309_NEVER_LEAK"
	const secretAnnounce = "https://tracker.example.invalid/announce?passkey=" + secretPasskey
	torrentBytes, torrentHash := buildAPITestTorrent(t, secretAnnounce, "CrossSeed.Movie.2026")

	var (
		mu              sync.Mutex
		qbStopped       []string
		qbStarted       []string
		qbRechecked     []string
		qbReannounced   []string
		qbAddedTags     []string
		qbRemovedTags   []string
		qbCategorySet   string
		qbCategoryCalls int
		qbExportCalls   int

		trStopped       []string
		trVerified      []string
		trAddedMetainfo []byte
		trAddedPaused   bool
		trAddedDir      string
		trAddedLabels   []string
		trLabelsSet     []string
		trAddCalls      int
	)

	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"hash":      torrentHash,
				"name":      "CrossSeed.Movie.2026",
				"state":     "uploading",
				"progress":  1.0,
				"save_path": "/downloads/qb",
				"tags":      "oldtag,keep",
				"category":  "movies",
			}})
		case "/api/v2/torrents/export":
			qbExportCalls++
			if r.URL.Query().Get("hash") != torrentHash {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
		case "/api/v2/torrents/files":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"index":    0,
				"name":     "CrossSeed.Movie.2026",
				"size":     2048,
				"progress": 1.0,
				"priority": 1,
			}})
		case "/api/v2/torrents/stop":
			_ = r.ParseForm()
			qbStopped = append(qbStopped, r.FormValue("hashes"))
		case "/api/v2/torrents/start":
			_ = r.ParseForm()
			qbStarted = append(qbStarted, r.FormValue("hashes"))
		case "/api/v2/torrents/recheck":
			_ = r.ParseForm()
			qbRechecked = append(qbRechecked, r.FormValue("hashes"))
		case "/api/v2/torrents/reannounce":
			_ = r.ParseForm()
			qbReannounced = append(qbReannounced, r.FormValue("hashes"))
		case "/api/v2/torrents/addTags":
			_ = r.ParseForm()
			qbAddedTags = append(qbAddedTags, r.FormValue("tags"))
		case "/api/v2/torrents/removeTags":
			_ = r.ParseForm()
			qbRemovedTags = append(qbRemovedTags, r.FormValue("tags"))
		case "/api/v2/torrents/setCategory":
			_ = r.ParseForm()
			qbCategoryCalls++
			qbCategorySet = r.FormValue("category")
		case "/api/v2/torrents/add":
			_, _ = w.Write([]byte("Ok."))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer qbSrv.Close()

	trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(body, &req)

		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "session-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":    "success",
				"arguments": map[string]any{"rpc-version": 17, "version": "4.0.0"},
			})
		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{{
						"id":          1,
						"name":        "CrossSeed.Movie.2026",
						"status":      6,
						"labels":      []string{"tr-old"},
						"hashString":  torrentHash,
						"totalSize":   2048,
						"percentDone": 1.0,
						"downloadDir": "/downloads/tr",
					}},
				},
			})
		case "torrent-add":
			trAddCalls++
			if mi, ok := req.Arguments["metainfo"].(string); ok {
				trAddedMetainfo, _ = base64.StdEncoding.DecodeString(mi)
			}
			trAddedPaused, _ = req.Arguments["paused"].(bool)
			trAddedDir, _ = req.Arguments["download-dir"].(string)
			if rawLabels, ok := req.Arguments["labels"].([]any); ok {
				trAddedLabels = nil
				for _, l := range rawLabels {
					if s, ok := l.(string); ok {
						trAddedLabels = append(trAddedLabels, s)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-added": map[string]any{
						"id":         2,
						"name":       "CrossSeed.Movie.2026",
						"hashString": torrentHash,
					},
				},
			})
		case "torrent-verify":
			if ids, ok := req.Arguments["ids"].([]any); ok {
				for _, id := range ids {
					if s, ok := id.(string); ok {
						trVerified = append(trVerified, s)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		case "torrent-stop":
			if ids, ok := req.Arguments["ids"].([]any); ok {
				for _, id := range ids {
					if s, ok := id.(string); ok {
						trStopped = append(trStopped, s)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		case "torrent-set":
			if labels, ok := req.Arguments["labels"].([]any); ok {
				trLabelsSet = nil
				for _, l := range labels {
					if s, ok := l.(string); ok {
						trLabelsSet = append(trLabelsSet, s)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		}
	}))
	defer trSrv.Close()

	var logBuf bytes.Buffer
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetLogger(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent, BaseURL: qbSrv.URL}); err != nil {
		t.Fatalf("register qb-src failed: %v", err)
	}
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission, BaseURL: trSrv.URL}); err != nil {
		t.Fatalf("register tr-dst failed: %v", err)
	}

	protectedCfgDir := t.TempDir()
	cfgMgr := &config.Manager{
		Bootstrap: &config.BootstrapConfig{
			ConfigDir:    protectedCfgDir,
			DBSQLitePath: filepath.Join(protectedCfgDir, "user.db"),
		},
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		Config:     cfgMgr,
		Downloader: dlMgr,
	})
	ctrlGW, ok := caps.Downloader.(pluginhost.DownloaderControlGateway)
	if !ok || ctrlGW == nil {
		t.Fatal("NewFullPluginCapabilities must wire DownloaderControlGateway on caps.Downloader")
	}

	// 1. 宿主内跨下载器转种 qB -> TR（含 stop_source + paused + recheck），且严禁泄露 passkey/announce
	txResp, err := ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
		SourceDownloader: "qb-src",
		TargetDownloader: "tr-dst",
		Hash:             torrentHash,
		SavePath:         "/downloads/tr-seed",
		Paused:           true,
		Tags:             []string{"migrated"},
		Recheck:          true,
		StopSource:       true,
	})
	if err != nil {
		t.Fatalf("TransferTorrent qB->TR failed: %v", err)
	}
	if !txResp.Success || txResp.Hash != torrentHash || !txResp.SourceStopped || !txResp.Rechecked {
		t.Fatalf("unexpected transfer response: %+v", txResp)
	}
	respJSON, _ := json.Marshal(txResp)
	for _, secret := range []string{secretPasskey, "tracker.example.invalid", "d8:announce"} {
		if strings.Contains(string(respJSON), secret) {
			t.Fatalf("transfer response leaked %q: %s", secret, string(respJSON))
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("transfer logs leaked %q: %s", secret, logBuf.String())
		}
	}
	mu.Lock()
	if qbExportCalls != 1 || !slices.Equal(qbStopped, []string{torrentHash}) {
		t.Fatalf("expected qB export=1 and stopped source, got export=%d stopped=%v", qbExportCalls, qbStopped)
	}
	if trAddCalls != 1 || !bytes.Equal(trAddedMetainfo, torrentBytes) || !trAddedPaused || trAddedDir != "/downloads/tr-seed" || !slices.Equal(trAddedLabels, []string{"migrated"}) {
		t.Fatalf("unexpected TR add state: calls=%d paused=%v dir=%q labels=%v bytesMatch=%v", trAddCalls, trAddedPaused, trAddedDir, trAddedLabels, bytes.Equal(trAddedMetainfo, torrentBytes))
	}
	if !slices.Equal(trVerified, []string{torrentHash}) {
		t.Fatalf("expected TR torrent-verify for %s, got %v", torrentHash, trVerified)
	}
	mu.Unlock()

	// 2. TR -> qB 转种：TR 不支持远端导出，返回 ErrDownloaderUnsupported 且不会误暂停 TR 源种
	_, err = ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
		SourceDownloader: "tr-dst",
		TargetDownloader: "qb-src",
		Hash:             torrentHash,
		StopSource:       true,
	})
	if !errors.Is(err, pluginhost.ErrDownloaderUnsupported) {
		t.Fatalf("expected ErrDownloaderUnsupported for TR source transfer, got %v", err)
	}
	mu.Lock()
	if len(trStopped) != 0 {
		t.Fatalf("TR source must not be stopped when export is unsupported, got %v", trStopped)
	}
	mu.Unlock()

	// 3. ControlTorrents 全动作校验（start / recheck / reannounce）
	for _, act := range []string{pluginsdk.DownloaderActionStart, pluginsdk.DownloaderActionRecheck, pluginsdk.DownloaderActionReannounce} {
		if _, err := ctrlGW.ControlTorrents(ctx, pluginsdk.ControlTorrentsRequest{
			Downloader: "qb-src",
			Hashes:     []string{torrentHash},
			Action:     act,
		}); err != nil {
			t.Fatalf("ControlTorrents(%s) failed: %v", act, err)
		}
	}
	mu.Lock()
	if len(qbStarted) != 1 || len(qbRechecked) != 1 || len(qbReannounced) != 1 {
		t.Fatalf("expected qB start/recheck/reannounce calls=1, got %d/%d/%d", len(qbStarted), len(qbRechecked), len(qbReannounced))
	}
	mu.Unlock()

	// 4. SetTorrentTags（remove + clear category on qB; clear category on TR unsupported）
	emptyCat := ""
	if _, err := ctrlGW.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "qb-src",
		Hashes:     []string{torrentHash},
		Mode:       pluginsdk.TorrentTagModeRemove,
		Tags:       []string{"oldtag"},
		Category:   &emptyCat,
	}); err != nil {
		t.Fatalf("qB SetTorrentTags remove+clearCat failed: %v", err)
	}
	mu.Lock()
	if !slices.Equal(qbRemovedTags, []string{"oldtag"}) || qbCategoryCalls != 1 || qbCategorySet != "" {
		t.Fatalf("unexpected qB tags/category mutations: removed=%v catCalls=%d cat=%q", qbRemovedTags, qbCategoryCalls, qbCategorySet)
	}
	mu.Unlock()

	if _, err := ctrlGW.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "tr-dst",
		Hashes:     []string{torrentHash},
		Category:   &emptyCat,
	}); !errors.Is(err, pluginhost.ErrDownloaderUnsupported) {
		t.Fatalf("expected ErrDownloaderUnsupported when clearing category on TR, got %v", err)
	}

	if _, err := ctrlGW.SetTorrentTags(ctx, pluginsdk.SetTorrentTagsRequest{
		Downloader: "tr-dst",
		Hashes:     []string{torrentHash},
		Mode:       pluginsdk.TorrentTagModeSet,
		Tags:       []string{"fresh-label"},
	}); err != nil {
		t.Fatalf("TR SetTorrentTags set failed: %v", err)
	}
	mu.Lock()
	if !slices.Equal(trLabelsSet, []string{"fresh-label"}) {
		t.Fatalf("expected TR labels=['fresh-label'], got %v", trLabelsSet)
	}
	mu.Unlock()

	// 5. AddTorrent 校验：非法 bencode 拒收、保护目录 save_path 拒收、合法 torrent 与 magnet 放行
	if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{Downloader: "qb-src"}, []byte("not-a-torrent")); !errors.Is(err, pluginhost.ErrDownloaderBadRequest) {
		t.Fatalf("expected ErrDownloaderBadRequest for invalid bencode, got %v", err)
	}
	if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
		Downloader: "qb-src",
		SavePath:   filepath.Join(protectedCfgDir, "nested"),
		Magnet:     "magnet:?xt=urn:btih:" + torrentHash,
	}, nil); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
		t.Fatalf("expected ErrDownloaderPolicyDenied for protected ConfigDir save_path, got %v", err)
	}
	addResp, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
		Downloader: "qb-src",
		SavePath:   "/downloads/movies",
		Paused:     true,
		Tags:       []string{"plugin-added"},
	}, torrentBytes)
	if err != nil || !addResp.Success || addResp.Hash != torrentHash {
		t.Fatalf("valid AddTorrent failed: resp=%+v err=%v", addResp, err)
	}
}
