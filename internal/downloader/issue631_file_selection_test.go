package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestIssue631_QBittorrentFileSelectionSnapshotAndMaindataDelta(t *testing.T) {
	ctx := context.Background()

	t.Run("torrents_info_all_cases", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01",
						"name":        "Full.Complete",
						"size":        2000,
						"total_size":  2000,
						"amount_left": 0,
						"completed":   2000,
						"progress":    1.0,
						"state":       "stalledUP",
					},
					{
						"hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa02",
						"name":        "Partial.Complete",
						"size":        1000,
						"total_size":  2000,
						"amount_left": 0,
						"completed":   1000,
						"progress":    1.0,
						"state":       "stalledUP",
					},
					{
						"hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa03",
						"name":        "All.Unwanted",
						"size":        0,
						"total_size":  2000,
						"amount_left": 0,
						"completed":   0,
						"progress":    1.0,
						"state":       "pausedUP",
					},
					{
						"hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa04",
						"name":        "Full.Downloading",
						"size":        2000,
						"total_size":  2000,
						"amount_left": 500,
						"completed":   1500,
						"progress":    0.75,
						"state":       "downloading",
					},
					{
						"hash":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa05",
						"name":        "MetaDL.Unknown",
						"size":        0,
						"total_size":  -1,
						"amount_left": 0,
						"completed":   0,
						"progress":    0.0,
						"state":       "metaDL",
					},
				})
			case "/api/v2/torrents/files":
				if r.URL.Query().Get("hash") != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa02" {
					t.Errorf("unexpected /torrents/files call for hash=%q", r.URL.Query().Get("hash"))
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Partial.Complete/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Partial.Complete/E02.mkv", "size": 1000, "progress": 0.0, "priority": 0},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli, err := NewQBittorrentClient(InstanceConfig{Name: "qb", Type: TypeQBittorrent, BaseURL: srv.URL, APIKey: "k"}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		items, err := cli.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil {
			t.Fatalf("ListTorrents failed: %v", err)
		}
		byHash := make(map[string]TorrentItem, len(items))
		for _, it := range items {
			byHash[it.Hash] = it
		}

		full := byHash["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01"]
		if full.Size != 2000 || full.TotalSize != 2000 || full.SelectedSize == nil || *full.SelectedSize != 2000 ||
			full.HasUnwantedFiles == nil || *full.HasUnwantedFiles || full.AllFilesComplete == nil || !*full.AllFilesComplete {
			t.Fatalf("unexpected full complete item: %+v", full)
		}

		partial := byHash["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa02"]
		if partial.Size != 1000 || !partial.IsCompleted || partial.Progress != 100 ||
			partial.TotalSize != 2000 || partial.SelectedSize == nil || *partial.SelectedSize != 1000 ||
			partial.HasUnwantedFiles == nil || !*partial.HasUnwantedFiles ||
			partial.AllFilesComplete == nil || *partial.AllFilesComplete {
			t.Fatalf("unexpected partial complete item: %+v", partial)
		}

		allUnwanted := byHash["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa03"]
		if allUnwanted.Size != 2000 || allUnwanted.TotalSize != 2000 ||
			allUnwanted.SelectedSize == nil || *allUnwanted.SelectedSize != 0 ||
			allUnwanted.HasUnwantedFiles == nil || !*allUnwanted.HasUnwantedFiles ||
			allUnwanted.AllFilesComplete == nil || *allUnwanted.AllFilesComplete {
			t.Fatalf("unexpected all unwanted item: %+v", allUnwanted)
		}

		downloading := byHash["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa04"]
		if downloading.TotalSize != 2000 || downloading.SelectedSize == nil || *downloading.SelectedSize != 2000 ||
			downloading.HasUnwantedFiles == nil || *downloading.HasUnwantedFiles ||
			downloading.AllFilesComplete == nil || *downloading.AllFilesComplete {
			t.Fatalf("unexpected downloading item: %+v", downloading)
		}

		meta := byHash["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa05"]
		if meta.TotalSize != 0 || meta.SelectedSize != nil || meta.HasUnwantedFiles != nil || meta.AllFilesComplete != nil {
			t.Fatalf("metadata not ready must leave file selection unknown (nil): %+v", meta)
		}
	})

	t.Run("sync_maindata_delta_merges_amount_left_zero_and_size", func(t *testing.T) {
		const h = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb01"
		var call int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v2/sync/maindata" {
				http.NotFound(w, r)
				return
			}
			call++
			if call == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         1,
					"full_update": true,
					"torrents": map[string]any{
						h: map[string]any{
							"hash":        h,
							"name":        "Delta.Movie",
							"size":        2000,
							"total_size":  2000,
							"amount_left": 500,
							"completed":   1500,
							"progress":    0.75,
							"state":       "downloading",
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rid":         2,
				"full_update": false,
				"torrents": map[string]any{
					h: map[string]any{
						"amount_left": 0,
						"completed":   2000,
						"progress":    1.0,
						"state":       "stalledUP",
					},
				},
			})
		}))
		defer srv.Close()

		cli, err := NewQBittorrentClient(InstanceConfig{Name: "qb", Type: TypeQBittorrent, BaseURL: srv.URL, APIKey: "k"}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		items1, err := cli.ListTorrents(ctx, ListFilter{})
		if err != nil || len(items1) != 1 {
			t.Fatalf("first ListTorrents failed: items=%+v err=%v", items1, err)
		}
		if items1[0].AllFilesComplete == nil || *items1[0].AllFilesComplete {
			t.Fatalf("expected AllFilesComplete=false before delta, got %+v", items1[0])
		}

		items2, err := cli.ListTorrents(ctx, ListFilter{})
		if err != nil || len(items2) != 1 {
			t.Fatalf("second ListTorrents failed: items=%+v err=%v", items2, err)
		}
		if items2[0].TotalSize != 2000 || items2[0].SelectedSize == nil || *items2[0].SelectedSize != 2000 ||
			items2[0].HasUnwantedFiles == nil || *items2[0].HasUnwantedFiles ||
			items2[0].AllFilesComplete == nil || !*items2[0].AllFilesComplete {
			t.Fatalf("expected delta amount_left=0 to transition AllFilesComplete=true, got %+v", items2[0])
		}
	})
}

func TestIssue631_TransmissionCompletedFixFileSelectionAndAddUnwanted(t *testing.T) {
	ctx := context.Background()
	var (
		mu             sync.Mutex
		requestedFlds  []string
		addArgsHistory []map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")

		mu.Lock()
		defer mu.Unlock()
		switch req.Method {
		case "torrent-get":
			if flds, ok := req.Arguments["fields"].([]any); ok {
				requestedFlds = nil
				for _, f := range flds {
					if s, ok := f.(string); ok {
						requestedFlds = append(requestedFlds, s)
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{
							"id":            1,
							"name":          "TR.Partial.Complete",
							"status":        6,
							"hashString":    "cccccccccccccccccccccccccccccccccccccc01",
							"totalSize":     2000,
							"sizeWhenDone":  1000,
							"leftUntilDone": 0,
							"percentDone":   1.0,
							"downloadDir":   "/downloads/tv",
						},
						{
							"id":            2,
							"name":          "TR.All.Unwanted",
							"status":        0,
							"hashString":    "cccccccccccccccccccccccccccccccccccccc02",
							"totalSize":     2000,
							"sizeWhenDone":  0,
							"leftUntilDone": 0,
							"percentDone":   1.0,
							"downloadDir":   "/downloads/tv",
						},
						{
							"id":            3,
							"name":          "TR.Full.Complete",
							"status":        6,
							"hashString":    "cccccccccccccccccccccccccccccccccccccc03",
							"totalSize":     2000,
							"sizeWhenDone":  2000,
							"leftUntilDone": 0,
							"percentDone":   1.0,
							"downloadDir":   "/downloads/tv",
						},
						{
							"id":            4,
							"name":          "TR.Meta.Unknown",
							"status":        4,
							"hashString":    "cccccccccccccccccccccccccccccccccccccc04",
							"totalSize":     0,
							"sizeWhenDone":  0,
							"leftUntilDone": 0,
							"percentDone":   0.0,
							"downloadDir":   "/downloads/tv",
						},
					},
				},
			})
		case "torrent-add":
			addArgsHistory = append(addArgsHistory, req.Arguments)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-added": map[string]any{
						"id":         10,
						"name":       "Added.Show",
						"hashString": "dddddddddddddddddddddddddddddddddddddd01",
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		}
	}))
	defer srv.Close()

	cli, err := NewTransmissionClient(InstanceConfig{Name: "tr", Type: TypeTransmission, BaseURL: srv.URL}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	items, err := cli.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("ListTorrents failed: %v", err)
	}
	mu.Lock()
	hasSizeWhenDone := slices.Contains(requestedFlds, "sizeWhenDone")
	mu.Unlock()
	if !hasSizeWhenDone {
		t.Fatalf("transmission torrent-get must request sizeWhenDone, got fields=%v", requestedFlds)
	}

	byHash := make(map[string]TorrentItem, len(items))
	for _, it := range items {
		byHash[it.Hash] = it
	}

	partial := byHash["cccccccccccccccccccccccccccccccccccccc01"]
	if partial.Size != 2000 || partial.Completed != 1000 || partial.TotalSize != 2000 ||
		partial.SelectedSize == nil || *partial.SelectedSize != 1000 ||
		partial.HasUnwantedFiles == nil || !*partial.HasUnwantedFiles ||
		partial.AllFilesComplete == nil || *partial.AllFilesComplete {
		t.Fatalf("unexpected TR partial item: %+v", partial)
	}

	allUnwanted := byHash["cccccccccccccccccccccccccccccccccccccc02"]
	if allUnwanted.Size != 2000 || allUnwanted.Completed != 0 || allUnwanted.TotalSize != 2000 ||
		allUnwanted.SelectedSize == nil || *allUnwanted.SelectedSize != 0 ||
		allUnwanted.HasUnwantedFiles == nil || !*allUnwanted.HasUnwantedFiles ||
		allUnwanted.AllFilesComplete == nil || *allUnwanted.AllFilesComplete {
		t.Fatalf("unexpected TR all-unwanted item: %+v", allUnwanted)
	}

	full := byHash["cccccccccccccccccccccccccccccccccccccc03"]
	if full.Completed != 2000 || full.TotalSize != 2000 ||
		full.SelectedSize == nil || *full.SelectedSize != 2000 ||
		full.HasUnwantedFiles == nil || *full.HasUnwantedFiles ||
		full.AllFilesComplete == nil || !*full.AllFilesComplete {
		t.Fatalf("unexpected TR full item: %+v", full)
	}

	meta := byHash["cccccccccccccccccccccccccccccccccccccc04"]
	if meta.TotalSize != 0 || meta.SelectedSize != nil || meta.HasUnwantedFiles != nil || meta.AllFilesComplete != nil {
		t.Fatalf("TR totalSize==0 must leave selection fields nil, got %+v", meta)
	}

	// 验证 AddTorrent files-unwanted 去重过滤负值且空切片绝不写入
	rawTor := []byte("d4:infod6:lengthi1024e4:name4:testee")
	if _, err := cli.AddTorrent(ctx, AddOptions{TorrentBytes: rawTor, UnwantedFiles: []int{2, -1, 0, 2}}); err != nil {
		t.Fatalf("AddTorrent with unwanted failed: %v", err)
	}
	if _, err := cli.AddTorrent(ctx, AddOptions{TorrentBytes: rawTor, UnwantedFiles: []int{-3, -1}}); err != nil {
		t.Fatalf("AddTorrent with only negative unwanted failed: %v", err)
	}
	if _, err := cli.AddTorrent(ctx, AddOptions{TorrentBytes: rawTor}); err != nil {
		t.Fatalf("AddTorrent without unwanted failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(addArgsHistory) != 3 {
		t.Fatalf("expected 3 torrent-add calls, got %d", len(addArgsHistory))
	}
	gotUnwanted, ok := addArgsHistory[0]["files-unwanted"].([]any)
	if !ok || len(gotUnwanted) != 2 || int(gotUnwanted[0].(float64)) != 2 || int(gotUnwanted[1].(float64)) != 0 {
		t.Fatalf("unexpected files-unwanted payload: %#v", addArgsHistory[0]["files-unwanted"])
	}
	if _, exists := addArgsHistory[1]["files-unwanted"]; exists {
		t.Fatalf("all-negative unwanted slice must not send files-unwanted: %#v", addArgsHistory[1])
	}
	if _, exists := addArgsHistory[2]["files-unwanted"]; exists {
		t.Fatalf("empty unwanted slice must not send files-unwanted: %#v", addArgsHistory[2])
	}
}

func TestIssue631_RTorrentFileSelectionZeroExtraRPC(t *testing.T) {
	ctx := context.Background()
	const (
		hComplete    = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee01"
		hPartialDone = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee02"
		hDownloading = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee03"
	)
	var (
		mu             sync.Mutex
		fMulticallKeys []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)
		w.Header().Set("Content-Type", "text/xml")

		if strings.Contains(text, "<methodName>d.multicall2</methodName>") {
			// 列序：hash, name, size_bytes, completed_bytes, down.rate, up.rate, state, complete, dir, custom1, is_active, is_open, ratio, base_path, load_date, trackers
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data>
<value><array><data>
  <value><string>` + strings.ToUpper(hComplete) + `</string></value>
  <value><string>RT.Full</string></value>
  <value><i8>3000</i8></value>
  <value><i8>3000</i8></value>
  <value><i8>0</i8></value>
  <value><i8>100</i8></value>
  <value><i8>1</i8></value>
  <value><i8>1</i8></value>
  <value><string>/dl</string></value>
  <value><string></string></value>
  <value><i8>1</i8></value>
  <value><i8>1</i8></value>
  <value><i8>1000</i8></value>
  <value><string>/dl/RT.Full</string></value>
  <value><i8>1700000000</i8></value>
  <value><array><data></data></array></value>
</data></array></value>
<value><array><data>
  <value><string>` + strings.ToUpper(hPartialDone) + `</string></value>
  <value><string>RT.Partial.Done</string></value>
  <value><i8>3000</i8></value>
  <value><i8>1000</i8></value>
  <value><i8>0</i8></value>
  <value><i8>0</i8></value>
  <value><i8>1</i8></value>
  <value><i8>0</i8></value>
  <value><string>/dl</string></value>
  <value><string></string></value>
  <value><i8>1</i8></value>
  <value><i8>1</i8></value>
  <value><i8>500</i8></value>
  <value><string>/dl/RT.Partial.Done</string></value>
  <value><i8>1700000000</i8></value>
  <value><array><data></data></array></value>
</data></array></value>
<value><array><data>
  <value><string>` + strings.ToUpper(hDownloading) + `</string></value>
  <value><string>RT.Downloading</string></value>
  <value><i8>3000</i8></value>
  <value><i8>500</i8></value>
  <value><i8>1024</i8></value>
  <value><i8>0</i8></value>
  <value><i8>1</i8></value>
  <value><i8>0</i8></value>
  <value><string>/dl</string></value>
  <value><string></string></value>
  <value><i8>1</i8></value>
  <value><i8>1</i8></value>
  <value><i8>0</i8></value>
  <value><string>/dl/RT.Downloading</string></value>
  <value><i8>1700000000</i8></value>
  <value><array><data></data></array></value>
</data></array></value>
</data></array></value></param></params></methodResponse>`))
			return
		}
		if strings.Contains(text, "<methodName>f.multicall</methodName>") {
			mu.Lock()
			fMulticallKeys = append(fMulticallKeys, text)
			mu.Unlock()
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data>
<value><array><data>
  <value><string>E05.mkv</string></value>
  <value><i8>2000</i8></value>
  <value><i8>0</i8></value>
  <value><i8>10</i8></value>
  <value><i8>0</i8></value>
</data></array></value>
<value><array><data>
  <value><string>E06.mkv</string></value>
  <value><i8>1000</i8></value>
  <value><i8>5</i8></value>
  <value><i8>5</i8></value>
  <value><i8>1</i8></value>
</data></array></value>
</data></array></value></param></params></methodResponse>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cli, err := NewRTorrentClient(InstanceConfig{Name: "rt", Type: TypeRTorrent, BaseURL: srv.URL}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	items, err := cli.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("rTorrent ListTorrents failed: %v", err)
	}
	mu.Lock()
	if len(fMulticallKeys) != 1 || !strings.Contains(fMulticallKeys[0], strings.ToUpper(hPartialDone)) {
		t.Fatalf("expected f.multicall called only for stalled partial candidate, got %d calls", len(fMulticallKeys))
	}
	mu.Unlock()

	byHash := make(map[string]TorrentItem, len(items))
	for _, it := range items {
		byHash[it.Hash] = it
	}

	full := byHash[hComplete]
	if full.TotalSize != 3000 || full.SelectedSize == nil || *full.SelectedSize != 3000 ||
		full.HasUnwantedFiles == nil || *full.HasUnwantedFiles ||
		full.AllFilesComplete == nil || !*full.AllFilesComplete {
		t.Fatalf("unexpected rT full item: %+v", full)
	}

	partial := byHash[hPartialDone]
	if !partial.IsCompleted || partial.Progress != 100 || partial.TotalSize != 3000 ||
		partial.SelectedSize == nil || *partial.SelectedSize != 1000 ||
		partial.HasUnwantedFiles == nil || !*partial.HasUnwantedFiles ||
		partial.AllFilesComplete == nil || *partial.AllFilesComplete {
		t.Fatalf("unexpected rT partial-done item: %+v", partial)
	}

	dl := byHash[hDownloading]
	if dl.TotalSize != 3000 || dl.SelectedSize != nil || dl.HasUnwantedFiles != nil ||
		dl.AllFilesComplete == nil || *dl.AllFilesComplete {
		t.Fatalf("unexpected rT downloading item: %+v", dl)
	}
}

func TestIssue631_TorrentHasPadFiles(t *testing.T) {
	v1Normal, err := BencodeEncode(map[string]any{
		"info": map[string]any{
			"name": "Show.S01",
			"files": []any{
				map[string]any{"length": int64(1000), "path": []any{"E05.mkv"}},
				map[string]any{"length": int64(1000), "path": []any{"E06.mkv"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if TorrentHasPadFiles(v1Normal) {
		t.Fatal("normal v1 multi-file torrent must not be flagged as having pad files")
	}

	hybridAttrPad, err := BencodeEncode(map[string]any{
		"info": map[string]any{
			"meta version": int64(2),
			"name":         "Hybrid.S01",
			"files": []any{
				map[string]any{"length": int64(1000), "path": []any{"E05.mkv"}},
				map[string]any{"length": int64(6384), "attr": "p", "path": []any{".pad", "6384"}},
				map[string]any{"length": int64(1000), "path": []any{"E06.mkv"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !TorrentHasPadFiles(hybridAttrPad) {
		t.Fatal("hybrid torrent with attr=p/.pad must be detected")
	}

	bitCometPad, err := BencodeEncode(map[string]any{
		"info": map[string]any{
			"name": "BC.S01",
			"files": []any{
				map[string]any{"length": int64(1000), "path": []any{"E05.mkv"}},
				map[string]any{"length": int64(512), "path": []any{"_____padding_file_0_if you see this file, please update to BitComet 0.85____"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !TorrentHasPadFiles(bitCometPad) {
		t.Fatal("padding file prefix must be detected")
	}
}
