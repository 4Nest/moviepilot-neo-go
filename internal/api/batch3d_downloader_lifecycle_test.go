package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type batch3dTrackerMsgDriver struct {
	downloader.Downloader
	name          string
	calls         atomic.Int32
	items         []downloader.TorrentItem
	msgsMap       map[string]string
	returnNilMsgs bool
}

func (d *batch3dTrackerMsgDriver) Name() string { return d.name }
func (d *batch3dTrackerMsgDriver) Type() string { return downloader.TypeQBittorrent }
func (d *batch3dTrackerMsgDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *batch3dTrackerMsgDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return d.items, nil
}
func (d *batch3dTrackerMsgDriver) FetchTrackerMessages(_ context.Context, hashes []string) map[string]string {
	d.calls.Add(1)
	if d.returnNilMsgs {
		return nil
	}
	out := make(map[string]string, len(hashes))
	for _, h := range hashes {
		if m, ok := d.msgsMap[strings.ToLower(h)]; ok {
			out[strings.ToLower(h)] = m
		}
	}
	return out
}

func TestBatch3D_H20R0702_And_0703_PluginListDownloadersFetchesTrackerMsgAndSanitizesTracker(t *testing.T) {
	const passkey = "TESTPASSKEY_DO_NOT_LEAK_77"
	const hashRed = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01"
	const hashTail = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa99"
	const wantMsg = "Torrent not registered with this tracker"

	// 构造 65 个带 tracker URL 的种子，验证超过 60 个分批也能覆盖尾部的红种，且全部 tracker URL 被脱敏
	items := make([]downloader.TorrentItem, 0, 65)
	for i := 0; i < 63; i++ {
		items = append(items, downloader.TorrentItem{
			Hash:    fmt.Sprintf("%040x", i+10),
			Name:    fmt.Sprintf("Normal.%02d.mkv", i),
			Tracker: "https://pt.example.com/announce?passkey=" + passkey,
		})
	}
	items = append(items,
		downloader.TorrentItem{
			Hash:    hashRed,
			Name:    "Unregistered.WithTracker.mkv",
			Tracker: "https://pt.example.com:8443/tokenpath/announce?passkey=" + passkey,
		},
		downloader.TorrentItem{
			Hash:    hashTail,
			Name:    "Tail.Unregistered.mkv",
			Tracker: "https://tracker2.example.org/announce?authkey=" + passkey,
		},
	)

	drv := &batch3dTrackerMsgDriver{
		name:  "qb-batch3d",
		items: items,
		msgsMap: map[string]string{
			hashRed:  wantMsg,
			hashTail: "Unregistered torrent",
		},
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-batch3d", Type: downloader.TypeQBittorrent, Enabled: true, Default: true,
	}, drv)

	adapter := &pluginDownloaderAdapter{dl: mgr}
	snaps, err := adapter.ListDownloaders(context.Background())
	if err != nil {
		t.Fatalf("ListDownloaders failed: %v", err)
	}
	if len(snaps) != 1 || len(snaps[0].Torrents) != 65 {
		t.Fatalf("unexpected snapshot shape: %+v", snaps)
	}
	if drv.calls.Load() != 2 {
		t.Fatalf("expected 2 batched FetchTrackerMessages calls for 65 items, got %d", drv.calls.Load())
	}

	rawJSON, err := json.Marshal(snaps)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), passkey) || strings.Contains(string(rawJSON), "tokenpath") || strings.Contains(string(rawJSON), "announce") {
		t.Fatalf("ListDownloaders leaked tracker secret/path in JSON: %s", string(rawJSON))
	}

	gotByHash := map[string]map[string]any{}
	for _, row := range snaps[0].Torrents {
		h, _ := row["hash"].(string)
		gotByHash[h] = row
	}
	if gotByHash[hashRed]["tracker_msg"] != wantMsg {
		t.Fatalf("expected hashRed tracker_msg=%q, got=%v", wantMsg, gotByHash[hashRed]["tracker_msg"])
	}
	if gotByHash[hashRed]["tracker"] != "https://pt.example.com:8443" {
		t.Fatalf("expected sanitized tracker=https://pt.example.com:8443, got=%v", gotByHash[hashRed]["tracker"])
	}
	if gotByHash[hashTail]["tracker_msg"] != "Unregistered torrent" {
		t.Fatalf("expected hashTail tracker_msg='Unregistered torrent', got=%v", gotByHash[hashTail]["tracker_msg"])
	}

	// 不支持 FetchTrackerMessages 返回 nil 时应首批即短路，不再空转后续批次
	unsupportedDrv := &batch3dTrackerMsgDriver{
		name:          "tr-like",
		items:         items,
		returnNilMsgs: true,
	}
	mgr2 := downloader.NewMultiManager(nil)
	mgr2.RegisterDriver(downloader.InstanceConfig{
		Name: "tr-like", Type: downloader.TypeTransmission, Enabled: true, Default: true,
	}, unsupportedDrv)
	if _, err := (&pluginDownloaderAdapter{dl: mgr2}).ListDownloaders(context.Background()); err != nil {
		t.Fatalf("ListDownloaders(unsupported) failed: %v", err)
	}
	if unsupportedDrv.calls.Load() != 1 {
		t.Fatalf("expected short-circuit after 1 nil batch, got %d calls", unsupportedDrv.calls.Load())
	}
}

func TestBatch3D_H20R0707_WebAddDownloadSavePathGuard(t *testing.T) {
	var mu sync.Mutex
	var capturedDirs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "torrent-add":
			mu.Lock()
			if s, ok := req.Arguments["download-dir"].(string); ok {
				capturedDirs = append(capturedDirs, s)
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrent-added":{"id":1,"name":"guard-demo","hashString":"cccccccccccccccccccccccccccccccccccccc07"}}}`))
		case "session-get":
			_, _ = w.Write([]byte(`{"result":"success","arguments":{"version":"4.0.6","rpc-version":19}}`))
		default:
			_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrents":[]}}`))
		}
	}))
	defer srv.Close()

	cli, err := downloader.NewTransmissionClient(downloader.InstanceConfig{
		Name: "tr-guard", Type: downloader.TypeTransmission, Host: srv.URL, Enabled: true,
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	mgr := downloader.NewMultiManager(srv.Client())
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "tr-guard", Type: downloader.TypeTransmission, Host: srv.URL, Enabled: true, Default: true,
	}, cli)

	s := &Server{deps: Dependencies{Downloader: mgr}}

	badPaths := []string{
		"/config",
		"local:/config",
		"/",
		"/etc/passwd",
		"/downloads/../config",
		"relative/dir",
	}
	for _, bp := range badPaths {
		payload, _ := json.Marshal(map[string]any{
			"enclosure": "magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccc07",
			"save_path": bp,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/download", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.handleAddDownload(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad save_path %q: expected 400, got %d body=%s", bp, rec.Code, rec.Body.String())
		}
		var resp APIResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Success {
			t.Fatalf("bad save_path %q: expected success=false, body=%s", bp, rec.Body.String())
		}
	}

	mu.Lock()
	if len(capturedDirs) != 0 {
		t.Fatalf("rejected save_paths must never reach downloader, got=%v", capturedDirs)
	}
	mu.Unlock()

	// 合法保存路径应放行
	okPayload := []byte(`{"enclosure":"magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccc07","save_path":"/downloads/movies"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/download", bytes.NewReader(okPayload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleAddDownload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid save_path expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(capturedDirs) != 1 || capturedDirs[0] != "/downloads/movies" {
		t.Fatalf("expected valid save_path '/downloads/movies' delivered to TR, got=%v", capturedDirs)
	}
}

type batch3dAlreadyExistsCatDriver struct {
	downloader.Downloader
	name          string
	existingItems []downloader.TorrentItem
	mu            sync.Mutex
	setCategories []string
}

func (d *batch3dAlreadyExistsCatDriver) Name() string { return d.name }
func (d *batch3dAlreadyExistsCatDriver) Type() string { return downloader.TypeQBittorrent }
func (d *batch3dAlreadyExistsCatDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return d.existingItems, nil
}
func (d *batch3dAlreadyExistsCatDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	h, _ := downloader.ExtractInfoHash(opts.TorrentBytes, opts.Magnet)
	return &downloader.AddResult{Hash: h, Name: "Existing.Movie", AlreadyExists: true}, nil
}
func (d *batch3dAlreadyExistsCatDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *batch3dAlreadyExistsCatDriver) RemoveTorrentTags(context.Context, []string, []string) error {
	return nil
}
func (d *batch3dAlreadyExistsCatDriver) SetTorrentCategory(_ context.Context, _ []string, category string) error {
	d.mu.Lock()
	d.setCategories = append(d.setCategories, category)
	d.mu.Unlock()
	return nil
}

func TestBatch3D_H20R0708_CategoryPreservedAcrossTRAndAlreadyExists(t *testing.T) {
	t.Run("MCP download.add 推送 Transmission 携带 category 标签", func(t *testing.T) {
		var mu sync.Mutex
		seenLabels := map[string]bool{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method    string         `json:"method"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if req.Method == "torrent-add" || req.Method == "torrent-set" {
				if lbls, ok := req.Arguments["labels"].([]any); ok {
					for _, v := range lbls {
						if s, ok := v.(string); ok {
							seenLabels[s] = true
						}
					}
				}
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "torrent-add":
				_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrent-added":{"id":7,"name":"cat-demo","hashString":"dddddddddddddddddddddddddddddddddddddd04"}}}`))
			case "session-get":
				_, _ = w.Write([]byte(`{"result":"success","arguments":{"version":"4.0.6","rpc-version":19}}`))
			default:
				_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrents":[]}}`))
			}
		}))
		defer srv.Close()

		cli, err := downloader.NewTransmissionClient(downloader.InstanceConfig{
			Name: "tr-cat", Type: downloader.TypeTransmission, Host: srv.URL, Enabled: true,
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		mgr := downloader.NewMultiManager(srv.Client())
		mgr.RegisterDriver(downloader.InstanceConfig{
			Name: "tr-cat", Type: downloader.TypeTransmission, Host: srv.URL, Enabled: true, Default: true,
		}, cli)
		mgr.SetRequiredTags([]string{downloader.DefaultTorrentTag})

		adapter := &mcpDownloadAdapter{deps: Dependencies{Downloader: mgr}}
		ok, msg, _, err := adapter.Add(context.Background(), "admin", map[string]any{
			"enclosure": "magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddd04",
			"save_path": "/downloads/movies",
			"category":  "Movies",
			"title":     "Cat Demo",
		})
		if !ok || err != nil {
			t.Fatalf("MCP Add failed: ok=%v msg=%q err=%v", ok, msg, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !seenLabels["Movies"] || !seenLabels[downloader.DefaultTorrentTag] {
			t.Fatalf("expected Movies and %s in TR labels, got=%+v", downloader.DefaultTorrentTag, seenLabels)
		}
	})

	t.Run("Web / MCP / Plugin 在 AlreadyExists 分支均补调 SetTorrentCategory", func(t *testing.T) {
		const existHash = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee11"
		drv := &batch3dAlreadyExistsCatDriver{
			name: "qb-exist",
			existingItems: []downloader.TorrentItem{
				{
					Hash:     existHash,
					Name:     "Existing.Movie",
					SavePath: "/downloads/movies",
					Tags:     []string{downloader.DefaultTorrentTag},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-exist", Type: downloader.TypeQBittorrent, Enabled: true, Default: true,
		}, drv)
		mgr.SetRequiredTags([]string{downloader.DefaultTorrentTag})

		// 1. Web handleAddDownload
		s := &Server{deps: Dependencies{Downloader: mgr}}
		body := []byte(`{"enclosure":"magnet:?xt=urn:btih:` + existHash + `","save_path":"/downloads/movies","category":"WebCat"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/download", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.handleAddDownload(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Web AlreadyExists expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}

		// 2. MCP download.add
		mcpAdapter := &mcpDownloadAdapter{deps: Dependencies{Downloader: mgr}}
		ok, msg, _, err := mcpAdapter.Add(context.Background(), "admin", map[string]any{
			"enclosure": "magnet:?xt=urn:btih:" + existHash,
			"save_path": "/downloads/movies",
			"category":  "MCPCat",
		})
		if !ok || err != nil {
			t.Fatalf("MCP AlreadyExists failed: ok=%v msg=%q err=%v", ok, msg, err)
		}

		// 3. Plugin AddTorrent
		pluginAdapter := &pluginDownloaderAdapter{dl: mgr}
		if _, err := pluginAdapter.AddTorrent(context.Background(), pluginsdk.AddTorrentRequest{
			Downloader: "qb-exist",
			Magnet:     "magnet:?xt=urn:btih:" + existHash,
			SavePath:   "/downloads/movies",
			Category:   "PluginCat",
		}, nil); err != nil {
			t.Fatalf("Plugin AlreadyExists failed: %v", err)
		}

		drv.mu.Lock()
		got := append([]string(nil), drv.setCategories...)
		drv.mu.Unlock()
		want := []string{"WebCat", "MCPCat", "PluginCat"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("expected SetTorrentCategory calls=%v, got=%v", want, got)
		}
	})
}
