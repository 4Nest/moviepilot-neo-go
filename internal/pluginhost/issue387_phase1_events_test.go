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

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue387Phase1_SubscribeLifecycleEventConversion(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("top_level_subscribe_record_and_sanitization", func(t *testing.T) {
		for _, evType := range []domain.EventType{
			domain.EventSubscribeAdded,
			domain.EventSubscribeComplete,
		} {
			ev, ok := mgr.convertDomainEvent(domain.Event{
				ID:   "ev-" + string(evType),
				Type: evType,
				Payload: map[string]any{
					"id":                     int64(101),
					"name":                   "示例动画",
					"year":                   "2025",
					"type":                   "电视剧",
					"tmdbid":                 900123,
					"doubanid":               "35123456",
					"bangumiid":              412345,
					"imdbid":                 "tt9001234",
					"media_source":           "themoviedb",
					"media_id":               "900123",
					"season":                 2,
					"episode_group":          "grp-01",
					"state":                  "R",
					"total_episode":          24,
					"start_episode":          1,
					"lack_episode":           0,
					"manual_total_episode":   true,
					"save_path":              "local:/downloads/anime/demo",
					"downloader":             "qb",
					"target_storage":         "local",
					"best_version":           true,
					"best_version_full":      true,
					"hold_for_best_version":  true,
					"replace_old_on_upgrade": true,
					"media_category":         "动漫",
					"username":               "alice",
					"date":                   "2026-12-27 08:00:00",
					"last_update":            "2026-12-27 09:00:00",
					// 敏感与内部非白名单字段必须严格剥离
					"cookie":   "session=fake-secret-cookie",
					"passkey":  "fake-passkey-999",
					"token":    "fake-bearer-token",
					"api_key":  "fake-api-key",
					"secret":   "fake-secret",
					"password": "fake-password",
					"note":     map[string]any{"internal_token": "leak-me"},
					"decision_summary": map[string]any{
						"enclosure": "https://example.invalid/download.php?passkey=leak",
					},
					"_plugin_id": "InternalOnly",
				},
			})
			if !ok {
				t.Fatalf("convertDomainEvent(%s) 应返回 true", evType)
			}
			if ev.Type != string(evType) || ev.PrimaryKey != "101" {
				t.Fatalf("%s type/pk 异常: type=%q pk=%q", evType, ev.Type, ev.PrimaryKey)
			}
			raw, err := json.Marshal(ev.Payload)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{
				"cookie", "passkey", "token", "api_key", "secret", "password",
				"decision_summary", "leak-me", "_plugin_id", "example.invalid",
			} {
				if strings.Contains(string(raw), forbidden) {
					t.Fatalf("%s 载荷泄露敏感或非白名单内容 %q: %s", evType, forbidden, string(raw))
				}
			}
			var dto pluginsdk.SubscribeLifecycleEventData
			if err := json.Unmarshal(raw, &dto); err != nil {
				t.Fatal(err)
			}
			if dto.SubscribeID != 101 || dto.Name != "示例动画" || dto.Year != "2025" ||
				dto.Type != "电视剧" || dto.TMDBID != 900123 || dto.DoubanID != "35123456" ||
				dto.BangumiID != 412345 || dto.IMDBID != "tt9001234" ||
				dto.MediaSource != "themoviedb" || dto.MediaID != "900123" ||
				dto.Season == nil || *dto.Season != 2 || dto.EpisodeGroup != "grp-01" ||
				dto.State != "R" || dto.TotalEpisode == nil || *dto.TotalEpisode != 24 ||
				dto.StartEpisode == nil || *dto.StartEpisode != 1 ||
				dto.LackEpisode == nil || *dto.LackEpisode != 0 ||
				!dto.ManualTotalEpisode || dto.SavePath != "/downloads/anime/demo" ||
				dto.Downloader != "qb" || dto.TargetStorage != "local" ||
				!dto.BestVersion || !dto.BestVersionFull || !dto.HoldForBestVersion || !dto.ReplaceOldOnUpgrade ||
				dto.MediaCategory != "动漫" || dto.Username != "alice" {
				t.Fatalf("%s SubscribeLifecycleEventData 映射不完整: %+v", evType, dto)
			}
		}
	})

	t.Run("nested_subscribe_info_mcp_int_bools_and_explicit_s00", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-sub-mod-nested",
			Type: domain.EventSubscribeModified,
			Payload: map[string]any{
				"subscribe_id": int64(55),
				"source":       "mcp",
				"subscribe_info": map[string]any{
					"id":            int64(55),
					"name":          "特别篇剧集",
					"year":          "2024",
					"type":          "电视剧",
					"tmdbid":        77889,
					"media_id":      "77889",
					"state":         "P",
					"total_episode": 6,
					"lack_episode":  2,
					"best_version":  1, // MCP SubscribeRecord 使用 int(0/1)
					"save_path":     "/downloads/specials",
					"username":      "bob",
					"note": map[string]any{
						"explicit_season_zero": true,
					},
				},
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(subscribe.modified) 应返回 true")
		}
		if ev.PrimaryKey != "55" {
			t.Fatalf("PrimaryKey=%q, want 55", ev.PrimaryKey)
		}
		raw, _ := json.Marshal(ev.Payload)
		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.SubscribeID != 55 || dto.Name != "特别篇剧集" || dto.State != "P" ||
			dto.Season == nil || *dto.Season != 0 ||
			dto.TotalEpisode == nil || *dto.TotalEpisode != 6 ||
			dto.LackEpisode == nil || *dto.LackEpisode != 2 ||
			!dto.BestVersion || dto.Username != "bob" || dto.Source != "mcp" {
			t.Fatalf("嵌套 subscribe_info 映射异常: %+v", dto)
		}
	})

	t.Run("subscribe_deleted_minimal_nil_and_sensitive_path_guard", func(t *testing.T) {
		// 1. 敏感 save_path 和含凭据 source 必须被置空
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-sub-del-guard",
			Type: domain.EventSubscribeDeleted,
			Payload: map[string]any{
				"subscribe_id": int64(66),
				"save_path":    "https://example.invalid/dl?passkey=secret123",
				"source":       "plugin?token=leak",
				"username":     "carol",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(subscribe.deleted) 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		for _, forbidden := range []string{"passkey", "secret123", "token=leak", "example.invalid"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("subscribe.deleted 泄露敏感串 %q: %s", forbidden, string(raw))
			}
		}
		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.SubscribeID != 66 || dto.SavePath != "" || dto.Source != "" || dto.Username != "carol" {
			t.Fatalf("subscribe.deleted 边界脱敏异常: %+v", dto)
		}

		// 2. nil / 空载荷不能 panic，且可稳定转换
		emptyEv, ok := mgr.convertDomainEvent(domain.Event{
			ID:      "ev-sub-del-nil",
			Type:    domain.EventSubscribeDeleted,
			Payload: nil,
		})
		if !ok || emptyEv.Type != pluginsdk.EventSubscribeDeleted || emptyEv.PrimaryKey != "" {
			t.Fatalf("nil payload 处理异常: ok=%v ev=%+v", ok, emptyEv)
		}
	})
}

func TestIssue387Phase1_DownloadFileDeletedEventConversion(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("transfer_history_delete_payload_and_sanitization", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-dl-del-1",
			Type: domain.EventDownloadFileDeleted,
			Payload: map[string]any{
				"src":              "local:/downloads/movies/Demo.2025.mkv",
				"dest":             "/media/movies/Demo (2025)/Demo.mkv",
				"storage":          "local",
				"hash":             "abcdef0123456789abcdef0123456789abcdef01",
				"download_hash":    "abcdef0123456789abcdef0123456789abcdef01",
				"downloader":       "qb",
				"media_type":       "电影",
				"reason":           "transfer_history_delete",
				"transfer_id":      int64(321),
				"torrents_deleted": 1,
				"removed_files":    int64(2),
				// 非白名单/敏感字段必须剥离
				"cookie":    "uid=1; secret=fake",
				"passkey":   "fake-passkey",
				"token":     "fake-token",
				"enclosure": "https://example.invalid/download.php?passkey=fake",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(download.file_deleted) 应返回 true")
		}
		if ev.Type != pluginsdk.EventDownloadFileDeleted || ev.PrimaryKey != "abcdef0123456789abcdef0123456789abcdef01" {
			t.Fatalf("事件类型或 PrimaryKey 异常: type=%q pk=%q", ev.Type, ev.PrimaryKey)
		}
		raw, _ := json.Marshal(ev.Payload)
		for _, forbidden := range []string{"cookie", "passkey", "token", "enclosure", "example.invalid"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("download.file_deleted 泄露敏感字段 %q: %s", forbidden, string(raw))
			}
		}
		var dto pluginsdk.DownloadFileDeletedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.DownloadHash != "abcdef0123456789abcdef0123456789abcdef01" ||
			dto.Hash != dto.DownloadHash ||
			dto.Downloader != "qb" ||
			dto.Storage != "local" ||
			dto.Src != "/downloads/movies/Demo.2025.mkv" ||
			dto.Dest != "/media/movies/Demo (2025)/Demo.mkv" ||
			dto.FilePath != "/downloads/movies/Demo.2025.mkv" ||
			dto.MediaType != "电影" ||
			dto.Reason != "transfer_history_delete" ||
			dto.TransferID != 321 ||
			dto.TorrentsDeleted != 1 ||
			dto.RemovedFiles != 2 {
			t.Fatalf("DownloadFileDeletedEventData 映射不准确: %+v", dto)
		}
	})

	t.Run("download_history_delete_fallbacks_and_sensitive_path_blocking", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-dl-del-2",
			Type: domain.EventDownloadFileDeleted,
			Payload: map[string]any{
				"download_history_id": int64(45),
				"path":                "/etc/passwd",
				"src":                 `\\internal-nas\share\movie.mkv`,
				"dest":                "/root/.ssh/id_ed25519",
				"reason":              "cleanup?token=secret",
				"removed_files":       int64(1),
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(download.file_deleted) 应返回 true")
		}
		if ev.PrimaryKey != "45" {
			t.Fatalf("无 hash/transfer_id 时 PrimaryKey 应回退 download_history_id=45，实际=%q", ev.PrimaryKey)
		}
		raw, _ := json.Marshal(ev.Payload)
		var dto pluginsdk.DownloadFileDeletedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Src != "" || dto.Dest != "" || dto.FilePath != "" || dto.Reason != "" || dto.DownloadHistoryID != 45 {
			t.Fatalf("敏感路径或凭据 reason 未被拦截: %+v", dto)
		}

		// nil payload 边界
		nilEv, ok := mgr.convertDomainEvent(domain.Event{
			ID:      "ev-dl-del-nil",
			Type:    domain.EventDownloadFileDeleted,
			Payload: nil,
		})
		if !ok || nilEv.Type != pluginsdk.EventDownloadFileDeleted || nilEv.PrimaryKey != "" {
			t.Fatalf("download.file_deleted nil payload 异常: ok=%v ev=%+v", ok, nilEv)
		}
	})
}

func TestIssue387Phase1_EndToEndFiveNewEventsDelivery(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)
	bus := &stubIssue366EventBus{}
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	type delivered struct {
		Event pluginsdk.PluginEvent
		Raw   string
	}
	receivedCh := make(chan delivered, 16)
	const pluginToken = "test-scoped-token-387-p1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get(pluginsdk.HeaderPluginToken) != pluginToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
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
		receivedCh <- delivered{Event: pev, Raw: string(body)}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	rt := newStubHTTPPluginRuntime(srv, pluginToken)
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "SubscribeAssistantTest",
			Name:    "Subscribe Assistant Test",
			Version: "1.0.0",
			Events: []string{
				pluginsdk.EventSubscribeAdded,
				pluginsdk.EventSubscribeModified,
				pluginsdk.EventSubscribeComplete,
				pluginsdk.EventSubscribeDeleted,
				pluginsdk.EventDownloadFileDeleted,
			},
		},
		state:   StateRunning,
		enabled: true,
		runtime: rt,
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

	ctx := context.Background()
	bus.Publish(ctx, domain.EventSubscribeAdded, map[string]any{
		"id": int64(11), "name": "剧集甲", "type": "电视剧", "tmdbid": 1001, "season": 1,
		"state": "N", "total_episode": 12, "lack_episode": 12, "username": "alice", "cookie": "must-not-leak",
	})
	bus.Publish(ctx, domain.EventSubscribeModified, map[string]any{
		"subscribe_id": int64(11),
		"subscribe_info": map[string]any{
			"id": int64(11), "name": "剧集甲", "type": "电视剧", "tmdbid": 1001, "season": 1,
			"state": "S", "total_episode": 12, "lack_episode": 8, "best_version": true, "username": "alice",
		},
	})
	bus.Publish(ctx, domain.EventSubscribeComplete, map[string]any{
		"id": int64(11), "name": "剧集甲", "type": "电视剧", "tmdbid": 1001, "season": 1,
		"state": "R", "total_episode": 12, "lack_episode": 0, "username": "alice",
	})
	bus.Publish(ctx, domain.EventSubscribeDeleted, map[string]any{
		"subscribe_id": int64(11),
		"subscribe_info": map[string]any{
			"id": int64(11), "name": "剧集甲", "type": "电视剧", "tmdbid": 1001, "season": 1, "username": "alice",
		},
	})
	bus.Publish(ctx, domain.EventDownloadFileDeleted, map[string]any{
		"hash": "fedcba9876543210fedcba9876543210fedcba98", "downloader": "qb",
		"src": "/downloads/tv/ep01.mkv", "transfer_id": int64(200), "removed_files": int64(1),
		"passkey": "must-not-leak",
	})

	// 发布该插件未订阅的 subscribe.matched，确认不会误投递
	bus.Publish(ctx, domain.EventSubscribeMatched, map[string]any{"subscribe_id": int64(11), "title": "不应收到"})

	var got []delivered
	timeout := time.After(3 * time.Second)
	for len(got) < 5 {
		select {
		case rec := <-receivedCh:
			got = append(got, rec)
		case <-timeout:
			t.Fatalf("等待插件接收 5 条事件超时，已收到 %d 条", len(got))
		}
	}
	select {
	case extra := <-receivedCh:
		t.Fatalf("收到未订阅或多余事件: %+v", extra.Event)
	case <-time.After(100 * time.Millisecond):
	}

	wantOrder := []string{
		pluginsdk.EventSubscribeAdded,
		pluginsdk.EventSubscribeModified,
		pluginsdk.EventSubscribeComplete,
		pluginsdk.EventSubscribeDeleted,
		pluginsdk.EventDownloadFileDeleted,
	}
	for i, wantType := range wantOrder {
		if got[i].Event.Type != wantType {
			t.Fatalf("第 %d 条事件类型=%q，期望=%q", i+1, got[i].Event.Type, wantType)
		}
		if strings.Contains(got[i].Raw, "must-not-leak") {
			t.Fatalf("第 %d 条事件 %s 泄露敏感字段: %s", i+1, wantType, got[i].Raw)
		}
	}
}
