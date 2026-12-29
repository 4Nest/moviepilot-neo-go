package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue393_DownloadAddedSanitizeMediaFieldsAndStrictIsolation(t *testing.T) {
	t.Run("passes_all_sanitized_media_fields_and_blocks_private_site_and_user_fields", func(t *testing.T) {
		clean, pk := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash":     "  a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2\r\n ",
			"downloader":        " qb_main\t",
			"title":             " 星际示例\x00 ",
			"title_year":        " 星际示例 (2025)\n",
			"torrent_title":     " Sample.Space.Show.S02E01-E03.2025.2160p.WEB-DL\r\n",
			"original_name":     " Fallback.Original.Name",
			"season_episode":    " S02E01-E03 ",
			"download_episodes": " E01-E03 ",
			"tmdbid":            600393,
			"save_path":         "local:/downloads/tv/space",
			"size":              "8.00 GB",
			"size_bytes":        int64(8589934592),
			"subscribe_id":      int64(42),
			// 以下敏感/站点/用户字段必须全部被严格过滤，绝不可泄露给插件
			"site_name":    "SecretTrackerName",
			"torrent_site": "SecretTorrentSite",
			"page_url":     "https://tracker.example.invalid/details.php?id=9999&passkey=leakme",
			"description":  "内部站点专属副标题 SecretDescription",
			"username":     "alice_private_user",
			"image":        "https://img.example.invalid/private-backdrop.jpg",
			"cookie":       "uid=100; pass=topsecret",
			"passkey":      "pk_secret_393",
			"enclosure":    "https://tracker.example.invalid/download.php?id=9999&passkey=pk_secret_393",
		})

		if pk != "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2" {
			t.Fatalf("PrimaryKey 异常: got=%q", pk)
		}

		rawBytes, err := json.Marshal(clean)
		if err != nil {
			t.Fatal(err)
		}
		raw := string(rawBytes)

		// 1. 严禁泄露任何敏感键名或敏感值（site_name 展示名按 Issue #537 脱敏透传，其余站点/用户/凭据字段继续严格拦截）
		forbidden := []string{
			"torrent_site", "page_url", "description", "username", "image",
			"cookie", "passkey", "enclosure",
			"SecretTorrentSite", "tracker.example.invalid",
			"SecretDescription", "alice_private_user", "private-backdrop.jpg",
			"topsecret", "pk_secret_393",
		}
		for _, bad := range forbidden {
			if strings.Contains(raw, bad) {
				t.Fatalf("download.added 插件载荷泄露了禁止字段或内容 %q: %s", bad, raw)
			}
		}

		// 2. 精确解码为 pluginsdk.DownloadAddedEventData 核对全部脱敏字段
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(rawBytes, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.DownloadHash != "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2" ||
			dto.Downloader != "qb_main" ||
			dto.SiteName != "SecretTrackerName" ||
			dto.Title != "星际示例" ||
			dto.TitleYear != "星际示例 (2025)" ||
			dto.TorrentTitle != "Sample.Space.Show.S02E01-E03.2025.2160p.WEB-DL" ||
			dto.SeasonEpisode != "S02E01-E03" ||
			dto.DownloadEpisodes != "E01-E03" ||
			dto.TMDBID != 600393 ||
			dto.MediaSource != "tmdb" ||
			dto.MediaID != "600393" ||
			dto.SavePath != "/downloads/tv/space" ||
			dto.Size != 8589934592 ||
			dto.SubscribeID != 42 {
			t.Fatalf("DownloadAddedEventData 字段不匹配: %+v (raw=%s)", dto, raw)
		}
	})

	t.Run("supports_episode_slices_fallbacks_truncation_and_omitempty", func(t *testing.T) {
		// 1. download_episodes 支持 []int 与 []any，title 缺失或仅含控制字符时回退 original_name，tmdb_id 别名生效
		clean1, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash":     "1111222233334444555566667777888899990000",
			"title":             "\x00\t\n ",
			"original_name":     "Fallback.Series.S01E01.E03.1080p",
			"download_episodes": []int{3, 1, 2, 5, 3},
			"tmdb_id":           json.Number("778899"),
			"sub_id":            "99",
		})
		var dto1 pluginsdk.DownloadAddedEventData
		raw1, _ := json.Marshal(clean1)
		if err := json.Unmarshal(raw1, &dto1); err != nil {
			t.Fatal(err)
		}
		if dto1.Title != "Fallback.Series.S01E01.E03.1080p" ||
			dto1.TorrentTitle != "Fallback.Series.S01E01.E03.1080p" ||
			dto1.DownloadEpisodes != "E01-E03,E05" ||
			dto1.TMDBID != 778899 ||
			dto1.SubscribeID != 99 {
			t.Fatalf("回退与 []int 转换不匹配: %+v", dto1)
		}

		// 2. []any（JSON 数字数组）转换为规范集数范围
		clean2, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash":     "2222333344445555666677778888999900001111",
			"title_year":        "示例片名 (2024)",
			"download_episodes": []any{float64(7), float64(8), json.Number("10")},
		})
		var dto2 pluginsdk.DownloadAddedEventData
		raw2, _ := json.Marshal(clean2)
		if err := json.Unmarshal(raw2, &dto2); err != nil {
			t.Fatal(err)
		}
		if dto2.Title != "示例片名 (2024)" || dto2.TitleYear != "示例片名 (2024)" || dto2.DownloadEpisodes != "E07-E08,E10" {
			t.Fatalf("[]any 转换或 title_year 回退不匹配: %+v", dto2)
		}

		// 3. 空切片、负数 ID 触发 omitempty，超长字符串与内嵌凭据链接安全截断脱敏
		longTitle := strings.Repeat("片", 600) + " https://tracker.example.invalid/download.php?id=1&passkey=secret999"
		clean3, _ := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"download_hash":     "3333444455556666777788889999000011112222",
			"title":             longTitle,
			"download_episodes": []int{},
			"tmdbid":            -5,
			"subscribe_id":      -1,
		})
		raw3Bytes, _ := json.Marshal(clean3)
		raw3 := string(raw3Bytes)
		for _, omitted := range []string{`"download_episodes"`, `"tmdbid"`, `"subscribe_id"`, `"season_episode"`, `"title_year"`, `"torrent_title"`, "secret999"} {
			if strings.Contains(raw3, omitted) {
				t.Fatalf("空/非法字段应被 omitempty 或脱敏，实际 JSON: %s", raw3)
			}
		}
		var dto3 pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw3Bytes, &dto3); err != nil {
			t.Fatal(err)
		}
		if utf8.RuneCountInString(dto3.Title) > maxDownloadTitleRunes {
			t.Fatalf("超长标题未截断: runes=%d max=%d", utf8.RuneCountInString(dto3.Title), maxDownloadTitleRunes)
		}
	})
}

func TestIssue393_EndToEndDownloadAddedDeliveryWithSanitizedMediaFields(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)
	bus := &stubIssue366EventBus{}
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	type delivered struct {
		Event pluginsdk.PluginEvent
		Raw   string
	}
	ch := make(chan delivered, 4)
	const token = "scoped-token-issue393"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" || r.Header.Get(pluginsdk.HeaderPluginToken) != token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var pev pluginsdk.PluginEvent
		if err := json.Unmarshal(body, &pev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ch <- delivered{Event: pev, Raw: string(body)}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "DownloadWatcherPlugin",
			Name:    "Download Watcher Plugin",
			Version: "1.0.0",
			Events:  []string{pluginsdk.EventDownloadAdded},
		},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(srv, token),
	}
	evCh, evCancel, evDone := mgr.startPluginEventWorker(mp)
	mp.eventCh = evCh
	mp.eventCancel = evCancel
	mp.eventDone = evDone
	defer func() {
		evCancel()
		<-evDone
	}()
	mgr.mu.Lock()
	mgr.plugins[mp.manifest.ID] = mp
	mgr.mu.Unlock()

	bus.Publish(context.Background(), domain.EventDownloadAdded, map[string]any{
		"download_hash":     "abcdef0123456789abcdef0123456789abcdef01",
		"downloader":        "qb_edge",
		"save_path":         "local:/downloads/tv",
		"title":             "测试剧集",
		"title_year":        "测试剧集 (2026)",
		"torrent_title":     "Sample.Drama.S01E01-E06.2026.2160p.WEB-DL",
		"season_episode":    "S01E01-E06",
		"download_episodes": "E01-E06",
		"tmdbid":            393001,
		"size":              "6.00 GB",
		"size_bytes":        int64(6442450944),
		"subscribe_id":      int64(393),
		"site_name":         "PrivateSiteDoNotLeak",
		"page_url":          "https://private.example.invalid/details.php?id=393",
		"description":       "PrivateSubtitleDoNotLeak",
		"username":          "private_owner",
		"image":             "https://private.example.invalid/poster.jpg",
	})

	select {
	case got := <-ch:
		for _, forbidden := range []string{
			"private.example.invalid", "PrivateSubtitleDoNotLeak", "private_owner",
			"page_url", "description", "username", "image",
		} {
			if strings.Contains(got.Raw, forbidden) {
				t.Fatalf("端到端投递 download.added 泄露禁止内容 %q: %s", forbidden, got.Raw)
			}
		}
		payloadBytes, _ := json.Marshal(got.Event.Payload)
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(payloadBytes, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.DownloadHash != "abcdef0123456789abcdef0123456789abcdef01" ||
			dto.Downloader != "qb_edge" ||
			dto.SiteName != "PrivateSiteDoNotLeak" ||
			dto.Title != "测试剧集" ||
			dto.TitleYear != "测试剧集 (2026)" ||
			dto.TorrentTitle != "Sample.Drama.S01E01-E06.2026.2160p.WEB-DL" ||
			dto.SeasonEpisode != "S01E01-E06" ||
			dto.DownloadEpisodes != "E01-E06" ||
			dto.TMDBID != 393001 ||
			dto.MediaSource != "tmdb" ||
			dto.MediaID != "393001" ||
			dto.SavePath != "/downloads/tv" ||
			dto.Size != 6442450944 ||
			dto.SubscribeID != 393 {
			t.Fatalf("端到端收到的 DownloadAddedEventData 不匹配: %+v", dto)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("等待插件接收 download.added 事件超时")
	}
}
