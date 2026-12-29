package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue537_SanitizePluginTrackerURLsComprehensive(t *testing.T) {
	in := []string{
		"HTTPS://user:secret@PT1.Example.Test:8443/deadbeef/announce?passkey=PK1&authkey=AK1#frag",
		"https://pt1.example.test:8443/other/announce?token=TK_DUP",
		"udp://tracker2.example.test:6969/announce?token=TK2",
		"http://[2001:DB8::1]:8080/announce?passkey=V6_SECRET",
		"http://[2001:db8::1]/announce?token=V6_NOPORT",
		"wss://ws.example.test/announce?secret=WS_SEC",
		"** [DHT] **",
		"** [PeX] **",
		"** [LSD] **",
		"http://:8080/announce?passkey=EMPTY_HOST",
		"https:///announce?passkey=NO_HOST",
		"https://badport.example.test:99999/announce?passkey=BAD_PORT",
		"passkey=RAW_SECRET",
		":::invalid",
		"not a valid tracker token=LEAK",
		"just-a-word-no-dot",
		"",
		"   ",
	}

	got := SanitizePluginTrackerURLs(in)
	want := []string{
		"https://pt1.example.test:8443",
		"udp://tracker2.example.test:6969",
		"http://[2001:db8::1]:8080",
		"http://[2001:db8::1]",
		"wss://ws.example.test",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SanitizePluginTrackerURLs = %v, want %v", got, want)
	}

	// 全非法时必须返回 nil（配合 JSON omitempty）
	if bad := SanitizePluginTrackerURLs([]string{"** [DHT] **", "http://:8080/announce", "passkey=LEAK"}); bad != nil {
		t.Fatalf("expected nil for all-invalid trackers, got %v", bad)
	}
}

func TestIssue537_DownloaderBridgeSanitizesTrackersAndAdvertisesCapabilities(t *testing.T) {
	tmpDir := t.TempDir()
	gw := &batch3dPasskeyDownloaderGateway{
		snaps: []pluginsdk.DownloaderSnapshot{
			{
				Name: "tr-main",
				Type: "transmission",
				Torrents: []map[string]any{
					{
						"hash":    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						"name":    "Multi.Tracker.mkv",
						"tracker": "https://user:pw@t1.example.test:8443/p/announce?passkey=PK_SECRET_1",
						"trackers": []string{
							"https://user:pw@t1.example.test:8443/p/announce?passkey=PK_SECRET_1",
							"udp://t2.example.test:6969/announce?authkey=AK_SECRET_2",
							"https://T1.EXAMPLE.TEST:8443/dup/announce?token=TK_DUP",
							"** [DHT] **",
							"http://:9000/announce?passkey=BAD_HOST",
						},
					},
					{
						"hash":    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
						"name":    "Single.Tracker.Fallback.mkv",
						"tracker": "https://solo.example.test/announce?token=SOLO_SECRET",
					},
					{
						"hash":     "cccccccccccccccccccccccccccccccccccccccc",
						"name":     "Invalid.Only.mkv",
						"tracker":  "http://:8080/announce?passkey=SHOULD_DROP",
						"trackers": []string{"** [PeX] **", "passkey=LEAK_ME"},
					},
				},
			},
		},
	}
	histGW := &issue441StubDownloadHistoryGW{
		items: []pluginsdk.DownloadHistoryItem{
			{
				ID:          101,
				Title:       "非 TMDB 番剧",
				TMDBID:      999001,
				MediaSource: "bangumi",
				MediaID:     "400602",
			},
			{
				ID:     102,
				Title:  "仅 TMDB 存量历史",
				TMDBID: 550,
			},
			{
				ID:          103,
				Title:       "前缀规范化历史",
				MediaID:     "douban:1292000",
			},
			{
				ID:          104,
				Title:       "脏 media_id 拦截",
				MediaSource: "https://evil.example.test/leak",
				MediaID:     "passkey=SHOULD_NOT_LEAK",
			},
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader:      gw,
		DownloadHistory: histGW,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	// 1. 能力位暴露校验（装配 Downloader + DownloadHistory 后三项全量暴露）
	features := mgr.HostFeatures()
	for _, wantFeat := range []string{
		pluginsdk.HostFeatureDownloaderTrackers,
		pluginsdk.HostFeatureEventDownloadAddedContext,
		pluginsdk.HostFeatureHistoryMediaIdentity,
	} {
		if !slices.Contains(features, wantFeat) {
			t.Fatalf("HostFeatures() missing %q: %v", wantFeat, features)
		}
	}

	// 未装配 Downloader/DownloadHistory 时，不误报依赖网关的能力位，但事件能力位始终可用
	bareMgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager(bare) failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())
	bareFeatures := bareMgr.HostFeatures()
	if !slices.Contains(bareFeatures, pluginsdk.HostFeatureEventDownloadAddedContext) {
		t.Fatalf("bare HostFeatures() should contain %q: %v", pluginsdk.HostFeatureEventDownloadAddedContext, bareFeatures)
	}
	if slices.Contains(bareFeatures, pluginsdk.HostFeatureDownloaderTrackers) {
		t.Fatalf("bare HostFeatures() must not advertise %q: %v", pluginsdk.HostFeatureDownloaderTrackers, bareFeatures)
	}
	if slices.Contains(bareFeatures, pluginsdk.HostFeatureHistoryMediaIdentity) {
		t.Fatalf("bare HostFeatures() must not advertise %q: %v", pluginsdk.HostFeatureHistoryMediaIdentity, bareFeatures)
	}

	const tok = "tok-issue537"
	registerBridgeTestPlugin(mgr, "dl-tagger", tok, []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})
	handler := mgr.buildHostBridgeHandler()

	// 2. 验证 GET /host/v1/capabilities 返回新能力位
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, tok)
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status=%d body=%s", capRec.Code, capRec.Body.String())
	}
	var capsResp pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &capsResp); err != nil {
		t.Fatalf("unmarshal capabilities failed: %v", err)
	}
	for _, wantFeat := range []string{
		pluginsdk.HostFeatureDownloaderTrackers,
		pluginsdk.HostFeatureEventDownloadAddedContext,
		pluginsdk.HostFeatureHistoryMediaIdentity,
	} {
		if !capsResp.HasFeature(wantFeat) {
			t.Fatalf("/host/v1/capabilities missing %q: %v", wantFeat, capsResp.Features)
		}
	}

	// 3. 验证 GET /host/v1/downloaders 快照脱敏与去重保序
	dlReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/downloaders", nil)
	dlReq.Header.Set(pluginsdk.HeaderPluginToken, tok)
	dlRec := httptest.NewRecorder()
	handler.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("downloaders status=%d body=%s", dlRec.Code, dlRec.Body.String())
	}
	dlBody := dlRec.Body.String()
	for _, leaked := range []string{"PK_SECRET_1", "AK_SECRET_2", "TK_DUP", "SOLO_SECRET", "SHOULD_DROP", "LEAK_ME", "announce", "user:pw"} {
		if strings.Contains(dlBody, leaked) {
			t.Fatalf("/host/v1/downloaders leaked %q: %s", leaked, dlBody)
		}
	}
	var dlParsed struct {
		Downloaders []struct {
			Torrents []pluginsdk.DownloaderTorrent `json:"torrents"`
		} `json:"downloaders"`
	}
	if err := json.Unmarshal(dlRec.Body.Bytes(), &dlParsed); err != nil {
		t.Fatalf("unmarshal downloaders failed: %v", err)
	}
	tors := dlParsed.Downloaders[0].Torrents
	if len(tors) != 3 {
		t.Fatalf("expected 3 torrents, got %d", len(tors))
	}
	if !slices.Equal(tors[0].Trackers, []string{"https://t1.example.test:8443", "udp://t2.example.test:6969"}) {
		t.Fatalf("tors[0].Trackers = %v", tors[0].Trackers)
	}
	if tors[1].Tracker != "https://solo.example.test" || !slices.Equal(tors[1].Trackers, []string{"https://solo.example.test"}) {
		t.Fatalf("tors[1] single-tracker fallback failed: tracker=%q trackers=%v", tors[1].Tracker, tors[1].Trackers)
	}
	if tors[2].Tracker != "" || len(tors[2].Trackers) != 0 {
		t.Fatalf("tors[2] invalid trackers should be empty: tracker=%q trackers=%v", tors[2].Tracker, tors[2].Trackers)
	}

	// 4. 验证 GET /host/v1/download/history 双重守卫媒体身份映射
	histReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/download/history", nil)
	histReq.Header.Set(pluginsdk.HeaderPluginToken, tok)
	histRec := httptest.NewRecorder()
	handler.ServeHTTP(histRec, histReq)
	if histRec.Code != http.StatusOK {
		t.Fatalf("download/history status=%d body=%s", histRec.Code, histRec.Body.String())
	}
	if strings.Contains(histRec.Body.String(), "SHOULD_NOT_LEAK") || strings.Contains(histRec.Body.String(), "evil.example.test") {
		t.Fatalf("download/history leaked dirty media_source/media_id: %s", histRec.Body.String())
	}
	var histPage pluginsdk.DownloadHistoryPage
	if err := json.Unmarshal(histRec.Body.Bytes(), &histPage); err != nil {
		t.Fatalf("unmarshal download history failed: %v", err)
	}
	if len(histPage.Items) != 4 {
		t.Fatalf("expected 4 history items, got %d", len(histPage.Items))
	}
	if histPage.Items[0].MediaSource != "bangumi" || histPage.Items[0].MediaID != "400602" {
		t.Fatalf("item[0] should preserve explicit bangumi identity: %+v", histPage.Items[0])
	}
	if histPage.Items[1].MediaSource != "tmdb" || histPage.Items[1].MediaID != "550" {
		t.Fatalf("item[1] should project tmdb identity: %+v", histPage.Items[1])
	}
	if histPage.Items[2].MediaSource != "douban" || histPage.Items[2].MediaID != "1292000" {
		t.Fatalf("item[2] should parse prefixed douban identity: %+v", histPage.Items[2])
	}
	if histPage.Items[3].MediaSource != "" || histPage.Items[3].MediaID != "" {
		t.Fatalf("item[3] dirty identity should be dropped: %+v", histPage.Items[3])
	}
}

func TestIssue537_DownloadAddedContextSanitizeAndIdentityProjection(t *testing.T) {
	t.Run("passes_context_fields_and_type_alias", func(t *testing.T) {
		clean, pk := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash": "1111111111111111111111111111111111111111",
			"downloader":    "qb-main",
			"site_name":     "  ExampleSite\n",
			"type":          "电视剧",
			"genre_ids":     []any{float64(16), json.Number("10765"), 16, -1, 0, "18"},
			"tmdbid":        94997,
			"media_source":  "bangumi",
			"media_id":      "425998",
			"title":         "示例番剧",
		})
		if pk != "1111111111111111111111111111111111111111" {
			t.Fatalf("unexpected pk: %q", pk)
		}
		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatal(err)
		}
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.SiteName != "ExampleSite" ||
			dto.MediaType != "电视剧" ||
			!slices.Equal(dto.GenreIDs, []int{16, 10765, 18}) ||
			dto.MediaSource != "bangumi" ||
			dto.MediaID != "425998" ||
			dto.TMDBID != 94997 {
			t.Fatalf("unexpected DownloadAddedEventData: %+v (raw=%s)", dto, string(raw))
		}
	})

	t.Run("media_type_precedence_url_site_name_blocked_and_missing_omitted", func(t *testing.T) {
		clean, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash": "2222222222222222222222222222222222222222",
			"site_name":     "https://pt.example.test/announce?passkey=LEAK_SITE",
			"media_type":    "电影",
			"type":          "电视剧",
		})
		raw, _ := json.Marshal(clean)
		rawStr := string(raw)
		if strings.Contains(rawStr, "LEAK_SITE") || strings.Contains(rawStr, `"site_name"`) {
			t.Fatalf("URL-like site_name must be dropped: %s", rawStr)
		}
		for _, omitted := range []string{`"genre_ids"`, `"media_source"`, `"media_id"`} {
			if strings.Contains(rawStr, omitted) {
				t.Fatalf("missing field %s should be omitted: %s", omitted, rawStr)
			}
		}
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.MediaType != "电影" {
			t.Fatalf("media_type should take precedence over type, got %q", dto.MediaType)
		}
		if dto.GenreIDs != nil {
			t.Fatalf("missing genre_ids should unmarshal to nil, got %#v", dto.GenreIDs)
		}
	})

	t.Run("genre_ids_tristate_explicit_empty_vs_missing_and_invalid_values", func(t *testing.T) {
		// 1. 合法显式空数组：必须输出 "genre_ids":[]，SDK Unmarshal 得非 nil 空切片
		for _, tc := range []struct {
			name string
			val  any
		}{
			{"empty_int_slice", []int{}},
			{"empty_int64_slice", []int64{}},
			{"empty_any_slice", []any{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clean, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
					"download_hash": "3333333333333333333333333333333333333333",
					"genre_ids":     tc.val,
				})
				raw, err := json.Marshal(clean)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(raw), `"genre_ids":[]`) {
					t.Fatalf("%s must serialize \"genre_ids\":[], got: %s", tc.name, string(raw))
				}
				var dto pluginsdk.DownloadAddedEventData
				if err := json.Unmarshal(raw, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.GenreIDs == nil || len(dto.GenreIDs) != 0 {
					t.Fatalf("%s must unmarshal to non-nil empty slice, got %#v", tc.name, dto.GenreIDs)
				}
			})
		}

		// 2. nil / typed-nil / 非数组脏值 / 全非法元素数组：必须 Fail-Closed 省略 "genre_ids"，绝不误当已知空列表
		var nilIntSlice []int
		var nilInt64Slice []int64
		var nilAnySlice []any
		for _, tc := range []struct {
			name string
			val  any
		}{
			{"untyped_nil", nil},
			{"typed_nil_int", nilIntSlice},
			{"typed_nil_int64", nilInt64Slice},
			{"typed_nil_any", nilAnySlice},
			{"dirty_string", "[]"},
			{"dirty_number", 16},
			{"dirty_map", map[string]any{"id": 16}},
			{"dirty_bool", true},
			{"all_invalid_int_elements", []int{0, -1, -99}},
			{"all_invalid_any_elements", []any{"not_an_id", -1, 0, "passkey=SECRET"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clean, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
					"download_hash": "4444444444444444444444444444444444444444",
					"genre_ids":     tc.val,
				})
				raw, err := json.Marshal(clean)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), `"genre_ids"`) {
					t.Fatalf("%s must omit genre_ids, got: %s", tc.name, string(raw))
				}
				var dto pluginsdk.DownloadAddedEventData
				if err := json.Unmarshal(raw, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.GenreIDs != nil {
					t.Fatalf("%s must unmarshal to nil, got %#v", tc.name, dto.GenreIDs)
				}
			})
		}
	})

	t.Run("resolve_media_identity_priority_matrix", func(t *testing.T) {
		cases := []struct {
			name                            string
			rawSource, rawID                string
			tmdbID                          int
			doubanID                        string
			bangumiID, anilistID            int
			imdbID                          string
			wantSource, wantID              string
		}{
			{"explicit_non_tmdb_wins_over_aux_tmdb", "bangumi", "389772", 200001, "35000000", 389772, 0, "tt1234567", "bangumi", "389772"},
			{"themoviedb_alias_normalized", "themoviedb", "550", 550, "", 0, 0, "", "tmdb", "550"},
			{"explicit_source_uses_matching_col", "douban", "", 550, "1292000", 0, 0, "", "douban", "1292000"},
			{"fallback_tmdb_first", "", "", 550, "1292000", 400, 500, "tt0137523", "tmdb", "550"},
			{"fallback_douban_second", "", "", 0, "1292000", 400, 500, "tt0137523", "douban", "1292000"},
			{"fallback_bangumi_third", "", "", 0, "", 400, 500, "tt0137523", "bangumi", "400"},
			{"fallback_anilist_fourth", "", "", 0, "", 0, 500, "tt0137523", "anilist", "500"},
			{"fallback_imdb_fifth", "", "", 0, "", 0, 0, "tt0137523", "imdb", "tt0137523"},
			{"all_empty", "", "", 0, "", 0, 0, "", "", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotS, gotID := ResolvePluginMediaIdentity(tc.rawSource, tc.rawID, tc.tmdbID, tc.doubanID, tc.bangumiID, tc.anilistID, tc.imdbID)
				if gotS != tc.wantSource || gotID != tc.wantID {
					t.Fatalf("got=(%q, %q), want=(%q, %q)", gotS, gotID, tc.wantSource, tc.wantID)
				}
			})
		}
	})
}
