package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue537_QBittorrentListTorrentsNoNPlus1AndSingleFetchTrackers(t *testing.T) {
	ctx := context.Background()
	var infoCalls atomic.Int32
	var trackerCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			infoCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"name":    "Movie.A.2025.mkv",
					"size":    1024,
					"state":   "uploading",
					"tracker": "https://pt1.example.test:8443/announce?passkey=SECRET_A",
				},
				{
					"hash":    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					"name":    "Movie.B.2025.mkv",
					"size":    2048,
					"state":   "downloading",
					"tracker": "",
				},
			})
		case "/api/v2/torrents/trackers":
			trackerCalls.Add(1)
			if r.URL.Query().Get("hash") != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"url": "** [DHT] **"},
				{"url": "** [PeX] **"},
				{"url": "** [LSD] **"},
				{"url": "https://pt1.example.test:8443/announce?passkey=SECRET_A"},
				{"url": "udp://pt2.example.test:6969/announce?authkey=SECRET_B"},
				{"url": "https://pt1.example.test:8443/announce?passkey=SECRET_A"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{
		Name:    "qb-537",
		Type:    TypeQBittorrent,
		BaseURL: srv.URL,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewQBittorrentClient failed: %v", err)
	}

	items, err := qb.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("ListTorrents failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	// 硬约束：全量快照严禁调用 /api/v2/torrents/trackers 触发 N+1 放大
	if trackerCalls.Load() != 0 {
		t.Fatalf("ListTorrents must not call /api/v2/torrents/trackers, got %d calls", trackerCalls.Load())
	}
	if infoCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 /torrents/info call, got %d", infoCalls.Load())
	}
	if !slices.Equal(items[0].Trackers, []string{"https://pt1.example.test:8443/announce?passkey=SECRET_A"}) {
		t.Fatalf("unexpected item[0].Trackers: %v", items[0].Trackers)
	}
	if len(items[1].Trackers) != 0 {
		t.Fatalf("expected empty Trackers for item[1], got %v", items[1].Trackers)
	}

	// 单种按需 FetchTorrentTrackers 仅发 1 次请求并跳过伪条目
	single, err := qb.FetchTorrentTrackers(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatalf("FetchTorrentTrackers failed: %v", err)
	}
	if trackerCalls.Load() != 1 {
		t.Fatalf("expected 1 single-torrent tracker call, got %d", trackerCalls.Load())
	}
	wantSingle := []string{
		"https://pt1.example.test:8443/announce?passkey=SECRET_A",
		"udp://pt2.example.test:6969/announce?authkey=SECRET_B",
	}
	if !slices.Equal(single, wantSingle) {
		t.Fatalf("FetchTorrentTrackers = %v, want %v", single, wantSingle)
	}
}

func TestIssue537_TransmissionListTorrentsMultiTrackersZeroExtraRPC(t *testing.T) {
	ctx := context.Background()
	var rpcCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rpcCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"result": "success",
			"arguments": {
				"torrents": [
					{
						"id": 1,
						"name": "Multi.Tracker.Show.S01.mkv",
						"hashString": "cccccccccccccccccccccccccccccccccccccccc",
						"totalSize": 1000,
						"leftUntilDone": 0,
						"percentDone": 1.0,
						"status": 6,
						"downloadDir": "/downloads/tv",
						"trackerStats": [
							{"announce": "https://t1.example.test/announce?passkey=PK1", "host": "https://t1.example.test:443", "lastAnnounceResult": "Success"},
							{"announce": "", "host": "https://t2.example.test:8443", "lastAnnounceResult": "Success"},
							{"announce": "udp://[2001:db8::1]:6969/announce?token=TK1", "lastAnnounceResult": "Success"},
							{"announce": "https://t1.example.test/announce?passkey=PK1", "lastAnnounceResult": "Success"}
						]
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	tr, err := NewTransmissionClient(InstanceConfig{
		Name:    "tr-537",
		Type:    TypeTransmission,
		BaseURL: srv.URL + "/transmission/rpc",
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewTransmissionClient failed: %v", err)
	}

	items, err := tr.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("ListTorrents failed: %v", err)
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("expected 1 RPC call, got %d", rpcCalls.Load())
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
	wantTrackers := []string{
		"https://t1.example.test/announce?passkey=PK1",
		"https://t2.example.test:8443",
		"udp://[2001:db8::1]:6969/announce?token=TK1",
	}
	if items[0].Tracker != wantTrackers[0] {
		t.Fatalf("Tracker = %q, want %q", items[0].Tracker, wantTrackers[0])
	}
	if !slices.Equal(items[0].Trackers, wantTrackers) {
		t.Fatalf("Trackers = %v, want %v", items[0].Trackers, wantTrackers)
	}
}

func TestIssue537_RTorrentListTorrentsInlineTrackersAndFallbackZeroNPlus1(t *testing.T) {
	ctx := context.Background()

	t.Run("single_multicall2_inline_trackers_zero_n_plus_1", func(t *testing.T) {
		var rpcCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rpcCalls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			text := string(raw)
			if !strings.Contains(text, "<methodName>d.multicall2</methodName>") {
				t.Fatalf("unexpected RPC method: %s", text)
			}
			if !strings.Contains(text, "<string>t.multicall=,t.url=</string>") {
				t.Fatalf("expected inline t.multicall=,t.url= in d.multicall2 request: %s", text)
			}
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data><value><array><data>` +
				`<value><string>DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD</string></value>` +
				`<value><string>RT.Anime.S01.mkv</string></value>` +
				`<value><i8>1000</i8></value>` +
				`<value><i8>1000</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>100</i8></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1</i4></value>` +
				`<value><string>/rt/downloads</string></value>` +
				`<value><string>anime</string></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1200</i4></value>` +
				`<value><string>/rt/downloads/RT.Anime.S01.mkv</string></value>` +
				`<value><i8>1700001234</i8></value>` +
				`<value><array><data>` +
				`<value><array><data><value><string>https://rt1.example.test:8443/announce?passkey=RT_PK1</string></value></data></array></value>` +
				`<value><array><data><value><string>http://rt2.example.test/announce?authkey=RT_AK2</string></value></data></array></value>` +
				`</data></array></value>` +
				`</data></array></value></data></array></value></param></params></methodResponse>`))
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name:    "rt-537",
			Type:    TypeRTorrent,
			BaseURL: srv.URL + "/RPC2",
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewRTorrentClient failed: %v", err)
		}

		items, err := rt.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("ListTorrents failed: %v", err)
		}
		if rpcCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 XML-RPC call (no N+1), got %d", rpcCalls.Load())
		}
		want := []string{
			"https://rt1.example.test:8443/announce?passkey=RT_PK1",
			"http://rt2.example.test/announce?authkey=RT_AK2",
		}
		if len(items) != 1 || items[0].Tracker != want[0] || !slices.Equal(items[0].Trackers, want) {
			t.Fatalf("unexpected rTorrent items: %+v", items)
		}
	})

	t.Run("legacy_rtorrent_falls_back_when_t_multicall_unsupported", func(t *testing.T) {
		var rpcCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rpcCalls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			text := string(raw)
			w.Header().Set("Content-Type", "text/xml")
			if strings.Contains(text, "t.multicall=,t.url=") {
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><fault><value><struct>` +
					`<member><name>faultCode</name><value><i4>-506</i4></value></member>` +
					`<member><name>faultString</name><value><string>Command "t.multicall" does not exist.</string></value></member>` +
					`</struct></value></fault></methodResponse>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data><value><array><data>` +
				`<value><string>EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE</string></value>` +
				`<value><string>Legacy.Movie.mkv</string></value>` +
				`<value><i8>1000</i8></value>` +
				`<value><i8>1000</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1</i4></value>` +
				`<value><string>/rt/downloads</string></value>` +
				`<value><string></string></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1000</i4></value>` +
				`<value><string>/rt/downloads/Legacy.Movie.mkv</string></value>` +
				`<value><i8>1700001234</i8></value>` +
				`</data></array></value></data></array></value></param></params></methodResponse>`))
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name:    "rt-legacy",
			Type:    TypeRTorrent,
			BaseURL: srv.URL + "/RPC2",
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewRTorrentClient failed: %v", err)
		}

		items, err := rt.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("ListTorrents fallback failed: %v", err)
		}
		if rpcCalls.Load() != 2 {
			t.Fatalf("expected 2 calls (1 failed inline + 1 fallback), got %d", rpcCalls.Load())
		}
		if len(items) != 1 || items[0].Name != "Legacy.Movie.mkv" || len(items[0].Trackers) != 0 {
			t.Fatalf("unexpected fallback items: %+v", items)
		}
	})
}
