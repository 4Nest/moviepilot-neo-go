package downloader

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

func TestIssue560_QBittorrentSnapshotIncludeTrackers(t *testing.T) {
	ctx := context.Background()

	t.Run("qb_5_1_multi_trackers_dedup_filter_pseudo_and_bypass_maindata", func(t *testing.T) {
		var maindataCalls atomic.Int32
		var infoCalls atomic.Int32
		var infoWithIncludeTrackers atomic.Int32
		var trackerCalls atomic.Int32

		const (
			hashMulti     = "1111111111111111111111111111111111111111"
			hashPaused    = "2222222222222222222222222222222222222222"
			hashExtraMain = "3333333333333333333333333333333333333333"
			hashPseudo    = "4444444444444444444444444444444444444444"
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/sync/maindata":
				maindataCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				// 真实 qB 的 /api/v2/sync/maindata 仅包含单条 tracker，不包含 trackers 数组
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         1,
					"full_update": true,
					"torrents": map[string]any{
						hashMulti: map[string]any{
							"name":    "CrossSeed.Multi.2026.mkv",
							"size":    1024,
							"state":   "uploading",
							"tracker": "https://tracker1.example.com/announce?passkey=PK_1",
						},
					},
					"server_state": map[string]any{
						"free_space_on_disk": int64(123456789),
					},
				})
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				includeTrackers := r.URL.Query().Get("includeTrackers") == "true"
				if includeTrackers {
					infoWithIncludeTrackers.Add(1)
				}
				rows := []map[string]any{
					{
						"hash":    hashMulti,
						"name":    "CrossSeed.Multi.2026.mkv",
						"size":    1024,
						"state":   "uploading",
						"tracker": "https://tracker1.example.com/announce?passkey=PK_1",
					},
					{
						"hash":    hashPaused,
						"name":    "CrossSeed.Paused.2026.mkv",
						"size":    2048,
						"state":   "stoppedUP",
						"tracker": "",
					},
					{
						"hash":    hashExtraMain,
						"name":    "CrossSeed.ExtraMain.2026.mkv",
						"size":    4096,
						"state":   "uploading",
						"tracker": "https://tracker3.example.net/announce?token=TK_3",
					},
					{
						"hash":    hashPseudo,
						"name":    "CrossSeed.PseudoOnly.2026.mkv",
						"size":    512,
						"state":   "stalledUP",
						"tracker": "https://tracker4.example.com/announce?passkey=PK_4",
					},
				}
				if includeTrackers {
					rows[0]["trackers"] = []map[string]any{
						{"url": "** [DHT] **", "msg": "working"},
						{"url": "** [PeX] **", "msg": "working"},
						{"url": "** [LSD] **", "msg": "working"},
						{"url": "https://tracker1.example.com/announce?passkey=PK_1", "msg": ""},
						{"url": "https://tracker2.example.org:8443/announce?authkey=AK_2", "msg": "Unregistered torrent"},
						{"url": "https://tracker1.example.com/announce?passkey=PK_1", "msg": "Unregistered torrent"},
						{"url": "udp://tracker3.example.net:6969/announce?token=TK_3", "msg": ""},
					}
					rows[1]["trackers"] = []map[string]any{
						{"url": "** [DHT] **", "msg": ""},
						{"url": "https://tracker2.example.org:8443/announce?passkey=PK_2", "msg": ""},
						{"url": "https://tracker1.example.com/announce?passkey=PK_1", "msg": ""},
					}
					rows[2]["trackers"] = []map[string]any{
						{"url": "https://tracker1.example.com/announce?passkey=PK_1", "msg": ""},
					}
					rows[3]["trackers"] = []map[string]any{
						{"url": "** [DHT] **", "msg": ""},
						{"url": "** [PeX] **", "msg": ""},
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(rows)
			case "/api/v2/torrents/trackers":
				trackerCalls.Add(1)
				http.Error(w, "must not call /torrents/trackers during snapshot", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:    "qb-560-v51",
			Type:    TypeQBittorrent,
			BaseURL: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}

		// 1. 先执行常规 ListTorrents（不要求 IncludeTrackers）：继续走 /api/v2/sync/maindata 保留 #520 增量同步
		plainItems, err := qb.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("ListTorrents(plain) failed: %v", err)
		}
		if len(plainItems) != 1 || maindataCalls.Load() != 1 || infoCalls.Load() != 0 {
			t.Fatalf("expected plain ListTorrents to use sync/maindata (items=%d maindata=%d info=%d)",
				len(plainItems), maindataCalls.Load(), infoCalls.Load())
		}

		// 2. 即使 maindata 缓存已预热，显式 IncludeTrackers=true 仍应绕过 maindata，通过 /torrents/info?includeTrackers=true 一次拉回全量 trackers
		items, err := qb.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil {
			t.Fatalf("ListTorrents(IncludeTrackers) failed: %v", err)
		}
		if trackerCalls.Load() != 0 {
			t.Fatalf("must not call /api/v2/torrents/trackers, got %d calls", trackerCalls.Load())
		}
		if infoCalls.Load() != 1 || infoWithIncludeTrackers.Load() != 1 {
			t.Fatalf("expected 1 /torrents/info?includeTrackers=true call, got info=%d withFlag=%d",
				infoCalls.Load(), infoWithIncludeTrackers.Load())
		}

		byHash := make(map[string]TorrentItem, len(items))
		for _, it := range items {
			byHash[it.Hash] = it
		}

		wantMulti := []string{
			"https://tracker1.example.com/announce?passkey=PK_1",
			"https://tracker2.example.org:8443/announce?authkey=AK_2",
			"udp://tracker3.example.net:6969/announce?token=TK_3",
		}
		if got := byHash[hashMulti]; !slices.Equal(got.Trackers, wantMulti) || got.TrackerMsg != "Unregistered torrent" || !got.TrackerDetailsLoaded {
			t.Fatalf("hashMulti mismatch: trackers=%v msg=%q loaded=%v", got.Trackers, got.TrackerMsg, got.TrackerDetailsLoaded)
		}

		wantPaused := []string{
			"https://tracker2.example.org:8443/announce?passkey=PK_2",
			"https://tracker1.example.com/announce?passkey=PK_1",
		}
		if got := byHash[hashPaused]; got.Tracker != "" || !slices.Equal(got.Trackers, wantPaused) || !got.TrackerDetailsLoaded {
			t.Fatalf("hashPaused mismatch: tracker=%q trackers=%v loaded=%v", got.Tracker, got.Trackers, got.TrackerDetailsLoaded)
		}

		wantExtra := []string{
			"https://tracker1.example.com/announce?passkey=PK_1",
			"https://tracker3.example.net/announce?token=TK_3",
		}
		if got := byHash[hashExtraMain]; !slices.Equal(got.Trackers, wantExtra) {
			t.Fatalf("hashExtraMain must not drop raw.Tracker: got=%v want=%v", got.Trackers, wantExtra)
		}

		wantPseudo := []string{
			"https://tracker4.example.com/announce?passkey=PK_4",
		}
		if got := byHash[hashPseudo]; !slices.Equal(got.Trackers, wantPseudo) || !got.TrackerDetailsLoaded {
			t.Fatalf("hashPseudo should keep raw.Tracker when trackers only has pseudo entries: got=%v loaded=%v", got.Trackers, got.TrackerDetailsLoaded)
		}
	})

	t.Run("legacy_qb_ignores_include_trackers_and_falls_back_to_single_tracker", func(t *testing.T) {
		var infoCalls atomic.Int32
		var trackerCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				// 旧版 qB < 5.1 忽略未知参数，返回不含 trackers 字段的标准数组
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						"name":    "Legacy.QB.Movie.2025.mkv",
						"size":    1024,
						"state":   "uploading",
						"tracker": "https://tracker1.example.com/announce?passkey=LEGACY_PK",
					},
				})
			case "/api/v2/torrents/trackers":
				trackerCalls.Add(1)
				http.Error(w, "unexpected /torrents/trackers call", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:    "qb-560-legacy",
			Type:    TypeQBittorrent,
			BaseURL: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}

		items, err := qb.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil {
			t.Fatalf("ListTorrents failed: %v", err)
		}
		if infoCalls.Load() != 1 || trackerCalls.Load() != 0 {
			t.Fatalf("expected infoCalls=1 trackerCalls=0, got info=%d tracker=%d", infoCalls.Load(), trackerCalls.Load())
		}
		if len(items) != 1 {
			t.Fatalf("expected 1 item, got %d", len(items))
		}
		want := []string{"https://tracker1.example.com/announce?passkey=LEGACY_PK"}
		if !slices.Equal(items[0].Trackers, want) || items[0].TrackerDetailsLoaded {
			t.Fatalf("legacy fallback mismatch: trackers=%v loaded=%v", items[0].Trackers, items[0].TrackerDetailsLoaded)
		}
	})

	t.Run("proxy_or_legacy_qb_400_fallback_and_instance_cache", func(t *testing.T) {
		var infoCalls atomic.Int32
		var sawIncludeTrackers atomic.Int32
		var trackerCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				if r.URL.Query().Has("includeTrackers") {
					sawIncludeTrackers.Add(1)
					http.Error(w, "unknown query parameter: includeTrackers", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
						"name":    "StrictProxy.Movie.2025.mkv",
						"size":    2048,
						"state":   "uploading",
						"tracker": "https://tracker2.example.org/announce?passkey=PROXY_PK",
					},
				})
			case "/api/v2/torrents/trackers":
				trackerCalls.Add(1)
				http.Error(w, "unexpected /torrents/trackers call", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:    "qb-560-400",
			Type:    TypeQBittorrent,
			BaseURL: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}

		// 第 1 次：带 includeTrackers 返回 400 -> 自动去掉参数重试成功，并实例级缓存不支持
		items1, err := qb.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil {
			t.Fatalf("first ListTorrents failed: %v", err)
		}
		if len(items1) != 1 || !slices.Equal(items1[0].Trackers, []string{"https://tracker2.example.org/announce?passkey=PROXY_PK"}) {
			t.Fatalf("unexpected first call items: %+v", items1)
		}
		if infoCalls.Load() != 2 || sawIncludeTrackers.Load() != 1 || trackerCalls.Load() != 0 {
			t.Fatalf("expected 1 failed + 1 fallback call, got info=%d withFlag=%d tracker=%d",
				infoCalls.Load(), sawIncludeTrackers.Load(), trackerCalls.Load())
		}

		// 第 2 次：实例级已记住不支持，不再携带 includeTrackers，零额外重试请求
		items2, err := qb.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil {
			t.Fatalf("second ListTorrents failed: %v", err)
		}
		if len(items2) != 1 {
			t.Fatalf("expected 1 item on second call, got %d", len(items2))
		}
		if infoCalls.Load() != 3 || sawIncludeTrackers.Load() != 1 || trackerCalls.Load() != 0 {
			t.Fatalf("expected cached fallback without retrying includeTrackers, got info=%d withFlag=%d tracker=%d",
				infoCalls.Load(), sawIncludeTrackers.Load(), trackerCalls.Load())
		}
	})

	t.Run("filter_400_does_not_falsely_disable_include_trackers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v2/torrents/info" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Has("filter") {
				http.Error(w, "unsupported filter", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			row := map[string]any{
				"hash":    "cccccccccccccccccccccccccccccccccccccccc",
				"name":    "FilterFallback.2026.mkv",
				"size":    1024,
				"state":   "uploading",
				"tracker": "https://tracker1.example.com/announce?passkey=PK_1",
			}
			if r.URL.Query().Get("includeTrackers") == "true" {
				row["trackers"] = []map[string]any{
					{"url": "https://tracker1.example.com/announce?passkey=PK_1"},
					{"url": "https://tracker2.example.org/announce?passkey=PK_2"},
				}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{row})
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:    "qb-560-filter-400",
			Type:    TypeQBittorrent,
			BaseURL: srv.URL,
		}, srv.Client())
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}

		items, err := qb.ListTorrents(ctx, ListFilter{Status: "seeding", IncludeTrackers: true})
		if err != nil {
			t.Fatalf("ListTorrents failed: %v", err)
		}
		want := []string{
			"https://tracker1.example.com/announce?passkey=PK_1",
			"https://tracker2.example.org/announce?passkey=PK_2",
		}
		if len(items) != 1 || !slices.Equal(items[0].Trackers, want) {
			t.Fatalf("expected includeTrackers preserved after filter fallback, got %+v", items)
		}
		if qb.isIncludeTrackersUnsupported() {
			t.Fatalf("filter 400 must not mark includeTrackers unsupported")
		}
	})
}
