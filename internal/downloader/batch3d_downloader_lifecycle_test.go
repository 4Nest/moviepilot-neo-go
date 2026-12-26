package downloader

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBatch3D_H20R0701_LoggedDownloaderForwardsFetchTrackerMessages(t *testing.T) {
	ctx := context.Background()
	const redHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const wantMsg = "Torrent not registered with this tracker"

	var trackerCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":         redHash,
					"name":         "Red.Torrent.Unregistered.mkv",
					"size":         536870912,
					"progress":     1.0,
					"state":        "stalledUP",
					"save_path":    "/downloads/movies",
					"content_path": "/downloads/movies/Red.Torrent.Unregistered.mkv",
					"tags":         "MOVIEPILOT",
					"tracker":      "https://tracker.example/announce",
				},
			})
		case "/api/v2/torrents/trackers":
			trackerCalls.Add(1)
			if r.URL.Query().Get("hash") == redHash {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"url": "** [DHT] **", "status": 0, "msg": "Disabled"},
					{"url": "https://tracker.example/announce", "status": 4, "msg": wantMsg},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := InstanceConfig{
		Name:    "BT",
		Type:    TypeQBittorrent,
		Host:    srv.URL,
		APIKey:  "test-qb-key",
		Default: true,
		Enabled: true,
	}

	type trackerFetcher interface {
		FetchTrackerMessages(context.Context, []string) map[string]string
	}

	loggedMgr := NewMultiManager(srv.Client())
	loggedMgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := loggedMgr.Register(cfg); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	wrappedDrv, err := loggedMgr.Get("BT")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	fetcher, ok := wrappedDrv.(trackerFetcher)
	if !ok {
		t.Fatalf("expected *loggedDownloader to implement FetchTrackerMessages, got %T", wrappedDrv)
	}
	msgs := fetcher.FetchTrackerMessages(ctx, []string{redHash})
	if msgs[redHash] != wantMsg {
		t.Fatalf("expected forwarded tracker_msg=%q, got=%+v", wantMsg, msgs)
	}
	if trackerCalls.Load() != 1 {
		t.Fatalf("expected 1 tracker call via *loggedDownloader, got %d", trackerCalls.Load())
	}

	// 包装不支持 FetchTrackerMessages 的驱动（如 Transmission）时应安全返回 nil
	trDrv := &loggedDownloader{inner: &TransmissionClient{cfg: InstanceConfig{Name: "TR"}}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if got := trDrv.FetchTrackerMessages(ctx, []string{redHash}); got != nil {
		t.Fatalf("expected nil from unsupported inner driver, got=%+v", got)
	}
}

func TestBatch3D_H20R0705_RTorrentUsesLoadDateNotCreationDate(t *testing.T) {
	ctx := context.Background()
	const torHash = "cccccccccccccccccccccccccccccccccccccccc"
	const loadTS int64 = 1766600000
	const startedTS int64 = 1766600123

	t.Run("默认查询 d.load_date= 且不使用 d.creation_date=", func(t *testing.T) {
		var mu sync.Mutex
		var seenBodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			text := string(raw)
			mu.Lock()
			seenBodies = append(seenBodies, text)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/xml")
			if strings.Contains(text, "<methodName>d.multicall2</methodName>") {
				if strings.Contains(text, "<string>d.size_bytes=</string>") {
					_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data><value><array><data>` +
						`<value><string>` + strings.ToUpper(torHash) + `</string></value>` +
						`<value><string>Catalog.Movie.2024.1080p.mkv</string></value>` +
						`<value><i8>2000000000</i8></value>` +
						`<value><i8>0</i8></value>` +
						`<value><i8>0</i8></value>` +
						`<value><i8>0</i8></value>` +
						`<value><i4>1</i4></value>` +
						`<value><i4>0</i4></value>` +
						`<value><string>/downloads</string></value>` +
						`<value><string>MOVIEPILOT</string></value>` +
						`<value><i4>1</i4></value>` +
						`<value><i4>1</i4></value>` +
						`<value><i4>0</i4></value>` +
						`<value><string>/downloads/Catalog.Movie.2024.1080p.mkv</string></value>` +
						`<value><i8>` + strconv.FormatInt(loadTS, 10) + `</i8></value>` +
						`</data></array></value></data></array></value></param></params></methodResponse>`))
					return
				}
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data><value><array><data>` +
					`<value><string>` + strings.ToUpper(torHash) + `</string></value>` +
					`<value><string>Catalog.Movie.2024.1080p.mkv</string></value>` +
					`<value><string>/downloads</string></value>` +
					`<value><string>MOVIEPILOT</string></value>` +
					`<value><i8>` + strconv.FormatInt(loadTS, 10) + `</i8></value>` +
					`</data></array></value></data></array></value></param></params></methodResponse>`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{Name: "rt-load-date", Type: TypeRTorrent, Host: srv.URL}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		items, err := rt.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("ListTorrents failed: %v", err)
		}
		if len(items) != 1 || items[0].AddedOn != loadTS {
			t.Fatalf("expected AddedOn=%d, got items=%+v", loadTS, items)
		}
		cands, ok := rt.fetchConfirmCandidates(ctx)
		if !ok || len(cands) != 1 || cands[0].addedOn != loadTS {
			t.Fatalf("expected confirm candidate addedOn=%d, got ok=%v cands=%+v", loadTS, ok, cands)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(seenBodies) != 2 {
			t.Fatalf("expected 2 multicall2 requests, got %d", len(seenBodies))
		}
		for i, body := range seenBodies {
			if strings.Contains(body, "d.creation_date=") {
				t.Fatalf("request #%d must not query d.creation_date=: %s", i, body)
			}
			if !strings.Contains(body, "<string>d.load_date=</string>") {
				t.Fatalf("request #%d must query d.load_date=: %s", i, body)
			}
		}
	})

	t.Run("旧版 rTorrent 不支持 d.load_date= 时降级 d.timestamp.started= 且不回退 creation_date", func(t *testing.T) {
		var mu sync.Mutex
		var seenBodies []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			text := string(raw)
			mu.Lock()
			seenBodies = append(seenBodies, text)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/xml")
			if strings.Contains(text, "<string>d.load_date=</string>") {
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><fault><value><struct>` +
					`<member><name>faultCode</name><value><i4>-506</i4></value></member>` +
					`<member><name>faultString</name><value><string>Method 'd.load_date' not defined</string></value></member>` +
					`</struct></value></fault></methodResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data><value><array><data>` +
				`<value><string>` + strings.ToUpper(torHash) + `</string></value>` +
				`<value><string>Legacy.RT.Movie.mkv</string></value>` +
				`<value><i8>1000</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>0</i4></value>` +
				`<value><string>/downloads</string></value>` +
				`<value><string>MOVIEPILOT</string></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>0</i4></value>` +
				`<value><string>/downloads/Legacy.RT.Movie.mkv</string></value>` +
				`<value><i8>` + strconv.FormatInt(startedTS, 10) + `</i8></value>` +
				`</data></array></value></data></array></value></param></params></methodResponse>`))
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{Name: "rt-legacy", Type: TypeRTorrent, Host: srv.URL}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		items, err := rt.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("ListTorrents fallback failed: %v", err)
		}
		if len(items) != 1 || items[0].AddedOn != startedTS {
			t.Fatalf("expected fallback AddedOn=%d, got=%+v", startedTS, items)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenBodies) != 2 || !strings.Contains(seenBodies[1], "<string>d.timestamp.started=</string>") || strings.Contains(seenBodies[1], "d.creation_date=") {
			t.Fatalf("expected fallback to d.timestamp.started= without d.creation_date=, got=%v", seenBodies)
		}
	})
}

func TestBatch3D_H20R0706_RTorrentAndResolveBaseURLDefaultPath(t *testing.T) {
	var mu sync.Mutex
	seenPaths := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPaths[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path != "/RPC2" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>0.9.8</string></value></param></params></methodResponse>`))
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name string
		cfg  InstanceConfig
	}{
		{"host_url_only", InstanceConfig{Name: "rt-host", Type: TypeRTorrent, Host: srv.URL, Enabled: true}},
		{"baseurl_only", InstanceConfig{Name: "rt-base", Type: TypeRTorrent, BaseURL: srv.URL, Enabled: true}},
		{"baseurl_trailing_slash", InstanceConfig{Name: "rt-slash", Type: TypeRTorrent, BaseURL: srv.URL + "/", Enabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, err := NewRTorrentClient(tc.cfg, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			ver, err := cli.Ping(context.Background())
			if err != nil || ver != "0.9.8" {
				t.Fatalf("Ping failed for %s: ver=%q err=%v endpoint=%q", tc.name, ver, err, cli.endpoint)
			}
		})
	}

	mu.Lock()
	if seenPaths["/"] != 0 || seenPaths["/RPC2"] != 3 {
		t.Fatalf("expected 3 hits on /RPC2 and 0 on /, got=%+v", seenPaths)
	}
	mu.Unlock()

	cases := []struct {
		name        string
		cfg         InstanceConfig
		defaultPath string
		want        string
	}{
		{"baseurl_with_custom_path_field", InstanceConfig{BaseURL: "http://127.0.0.1:8080", Path: "/custom-rpc"}, "/RPC2", "http://127.0.0.1:8080/custom-rpc"},
		{"host_with_explicit_path_preserved", InstanceConfig{Host: "http://127.0.0.1:8080/rutorrent/plugins/httprpc/action.php"}, "/RPC2", "http://127.0.0.1:8080/rutorrent/plugins/httprpc/action.php"},
		{"host_with_path_and_port", InstanceConfig{Host: "http://127.0.0.1/RPC2", Port: 8080}, "/RPC2", "http://127.0.0.1:8080/RPC2"},
		{"ipv6_bare_host_with_port", InstanceConfig{Host: "::1", Port: 8080}, "/RPC2", "http://[::1]:8080/RPC2"},
		{"ipv6_url_with_port", InstanceConfig{Host: "http://[::1]", Port: 8080}, "/RPC2", "http://[::1]:8080/RPC2"},
		{"tr_host_url_gets_default_rpc", InstanceConfig{Host: "http://127.0.0.1:9091"}, "/transmission/rpc", "http://127.0.0.1:9091/transmission/rpc"},
		{"tr_custom_path_no_dup", InstanceConfig{Host: "http://127.0.0.1:9091/transmission/rpc", Path: "/transmission/rpc"}, "/transmission/rpc", "http://127.0.0.1:9091/transmission/rpc"},
		{"qb_empty_default_path", InstanceConfig{Host: "http://127.0.0.1:8080"}, "", "http://127.0.0.1:8080"},
	}
	for _, tc := range cases {
		got, err := resolveBaseURL(tc.cfg, tc.defaultPath)
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestBatch3D_H20R0708_TRAndRTorrentAddTorrentPreservesCategory(t *testing.T) {
	ctx := context.Background()

	t.Run("Transmission RPC>=17 与 RPC<17 均保留 Category", func(t *testing.T) {
		for _, rpcVer := range []int{19, 15} {
			var mu sync.Mutex
			seenLabels := map[string]bool{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Method    string         `json:"method"`
					Arguments map[string]any `json:"arguments"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				if req.Method == "torrent-add" && rpcVer >= 17 {
					if lbls, ok := req.Arguments["labels"].([]any); ok {
						for _, v := range lbls {
							if s, ok := v.(string); ok {
								seenLabels[s] = true
							}
						}
					}
				}
				if req.Method == "torrent-set" {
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
				case "session-get":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"result":    "success",
						"arguments": map[string]any{"version": "4.0.6", "rpc-version": rpcVer},
					})
				case "torrent-add":
					_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrent-added":{"id":1,"name":"cat-tr","hashString":"dddddddddddddddddddddddddddddddddddddd08"}}}`))
				case "torrent-get":
					_, _ = w.Write([]byte(`{"result":"success","arguments":{"torrents":[{"id":1,"hashString":"dddddddddddddddddddddddddddddddddddddd08","name":"cat-tr","labels":[]}]}}`))
				default:
					_, _ = w.Write([]byte(`{"result":"success","arguments":{}}`))
				}
			}))
			defer srv.Close()

			cli, err := NewTransmissionClient(InstanceConfig{
				Name: "tr-cat", Type: TypeTransmission, Host: srv.URL, Enabled: true,
			}, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = cli.AddTorrent(ctx, AddOptions{
				Magnet:   "magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddd08",
				Tags:     []string{DefaultTorrentTag},
				Category: "Movies",
			})
			if err != nil {
				t.Fatalf("rpcVer=%d AddTorrent failed: %v", rpcVer, err)
			}
			mu.Lock()
			hasCat := seenLabels["Movies"]
			hasDef := seenLabels[DefaultTorrentTag]
			mu.Unlock()
			if !hasCat || !hasDef {
				t.Fatalf("rpcVer=%d expected both Movies and %s labels, got=%+v", rpcVer, DefaultTorrentTag, seenLabels)
			}
		}
	})

	t.Run("rTorrent AddTorrent 将 Category 并入 d.custom1.set", func(t *testing.T) {
		var mu sync.Mutex
		var addBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			addBody = string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name: "rt-cat", Type: TypeRTorrent, Host: srv.URL, Enabled: true,
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		_, err = rt.AddTorrent(ctx, AddOptions{
			Magnet:   "magnet:?xt=urn:btih:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee08",
			Tags:     []string{DefaultTorrentTag},
			Category: "Anime",
		})
		if err != nil {
			t.Fatalf("rTorrent AddTorrent failed: %v", err)
		}
		mu.Lock()
		body := addBody
		mu.Unlock()
		if !strings.Contains(body, `d.custom1.set=&#34;MOVIEPILOT,Anime&#34;`) && !strings.Contains(body, `d.custom1.set="MOVIEPILOT,Anime"`) {
			t.Fatalf("expected rTorrent load.start to carry d.custom1.set with category Anime, got=%s", body)
		}
	})
}
