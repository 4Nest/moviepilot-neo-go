package pluginhost

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue422_SubscribeLifecycleMediaIDAndConfigFields(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("media_id_precedence_and_legacy_mediaid_compat", func(t *testing.T) {
		// 1. 同时存在 media_id 与旧键 mediaid 时，media_id 优先，且输出统一为 media_id
		evBoth, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-422-both",
			Type: domain.EventSubscribeAdded,
			Payload: map[string]any{
				"id":           int64(4221),
				"name":         "身份对齐测试剧",
				"media_source": "tvdb",
				"media_id":     "tvdb-9988",
				"mediaid":      "legacy-0001",
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent 应返回 true")
		}
		rawBoth, err := json.Marshal(evBoth.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawBoth), `"mediaid"`) {
			t.Fatalf("输出不应包含旧键 mediaid: %s", string(rawBoth))
		}
		var dtoBoth pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(rawBoth, &dtoBoth); err != nil {
			t.Fatal(err)
		}
		if dtoBoth.MediaSource != "tvdb" || dtoBoth.MediaID != "tvdb-9988" {
			t.Fatalf("media_id 应优先于旧键 mediaid: got=%+v", dtoBoth)
		}

		// 2. 仅存在旧键 mediaid 时，输入端兼容读取并统一输出为 media_id
		evLegacy, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-422-legacy",
			Type: domain.EventSubscribeComplete,
			Payload: map[string]any{
				"id":           int64(4222),
				"name":         "旧键兼容测试剧",
				"media_source": "custom",
				"mediaid":      "custom-7766",
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent 应返回 true")
		}
		rawLegacy, err := json.Marshal(evLegacy.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawLegacy), `"mediaid"`) {
			t.Fatalf("旧键输入也应统一序列化为 media_id: %s", string(rawLegacy))
		}
		var dtoLegacy pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(rawLegacy, &dtoLegacy); err != nil {
			t.Fatal(err)
		}
		if dtoLegacy.MediaSource != "custom" || dtoLegacy.MediaID != "custom-7766" {
			t.Fatalf("旧键 mediaid 兼容读取失败: got=%+v", dtoLegacy)
		}
	})

	t.Run("all_lifecycle_events_extract_config_and_strip_internals", func(t *testing.T) {
		buildFullRecord := func(id int64) map[string]any {
			return map[string]any{
				"id":                     id,
				"name":                   "全字段配置剧集",
				"year":                   "2026",
				"type":                   "电视剧",
				"keyword":                "全字段关键词",
				"tmdbid":                 422001,
				"imdbid":                 "tt4220001",
				"media_source":           "themoviedb",
				"media_id":               "422001",
				"season":                 2,
				"episode_group":          "grp-422",
				"poster":                 "https://image.tmdb.org/t/p/w500/demo422.jpg",
				"state":                  "R",
				"total_episode":          24,
				"start_episode":          1,
				"lack_episode":           0,
				"manual_total_episode":   true,
				"sites":                  []any{int64(2), 5, "8", 2, 0, -1, "example.invalid", "https://example.invalid/dl?passkey=fake"},
				"save_path":              "/downloads/tv/demo422",
				"downloader":             "qb",
				"target_storage":         "local",
				"filter":                 "主过滤规则",
				"filter_groups":          []any{"4K-HDR", "Remux", "4K-HDR"},
				"include":                "(?i)(2160p|HDR)",
				"exclude":                "CAM|TC",
				"quality":                "WEB-DL",
				"resolution":             "2160p",
				"effect":                 "Dolby Vision",
				"custom_words":           "旧字幕组 => 新字幕组\n屏蔽词A",
				"search_imdbid":          true,
				"best_version":           true,
				"best_version_full":      false,
				"hold_for_best_version":  true,
				"replace_old_on_upgrade": true,
				"media_category":         "动漫",
				"username":               "alice",
				"note": map[string]any{
					"release_group":      "DemoSub",
					"episode_offset":     "EP-12",
					"completed_episodes": []int{1, 2, 3},
					"internal_secret":    "must-not-leak",
				},
				"decision_summary": map[string]any{
					"rounds": []string{"internal-round"},
				},
				"existing_rel_paths": map[string]any{"1": "Season 02/Demo.S02E01.mkv"},
				"version_progress":   map[string]any{"v1": map[string]any{"completed": true}},
				"episode_priority":   map[string]any{"1": 2500},
				"cookie":             "sid=fake-cookie",
				"passkey":            "fake-passkey",
			}
		}

		cases := []struct {
			name    string
			evType  domain.EventType
			payload map[string]any
			wantID  int64
		}{
			{
				name:    "added_top_level",
				evType:  domain.EventSubscribeAdded,
				payload: buildFullRecord(42210),
				wantID:  42210,
			},
			{
				name:   "modified_nested_subscribe_info",
				evType: domain.EventSubscribeModified,
				payload: map[string]any{
					"subscribe_id":   int64(42211),
					"source":         "api",
					"subscribe_info": buildFullRecord(42211),
				},
				wantID: 42211,
			},
			{
				name:   "complete_nested_subscribe",
				evType: domain.EventSubscribeComplete,
				payload: map[string]any{
					"subscribe_id": int64(42212),
					"subscribe":    buildFullRecord(42212),
				},
				wantID: 42212,
			},
			{
				name:   "deleted_nested_subscribe_info",
				evType: domain.EventSubscribeDeleted,
				payload: map[string]any{
					"subscribe_id":   int64(42213),
					"source":         "plugin",
					"subscribe_info": buildFullRecord(42213),
				},
				wantID: 42213,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev, ok := mgr.convertDomainEvent(domain.Event{
					ID:      "ev-" + tc.name,
					Type:    tc.evType,
					Payload: tc.payload,
				})
				if !ok {
					t.Fatalf("convertDomainEvent(%s) 应返回 true", tc.evType)
				}
				raw, err := json.Marshal(ev.Payload)
				if err != nil {
					t.Fatal(err)
				}
				rawStr := string(raw)
				for _, forbidden := range []string{
					`"note"`, `"decision_summary"`, `"existing_rel_paths"`,
					`"version_progress"`, `"episode_priority"`, `"mediaid"`,
					"must-not-leak", "internal-round", "Demo.S02E01.mkv",
					"example.invalid", "fake-cookie", "fake-passkey",
				} {
					if strings.Contains(rawStr, forbidden) {
						t.Fatalf("%s 泄露内部/敏感内容 %q: %s", tc.name, forbidden, rawStr)
					}
				}
				var dto pluginsdk.SubscribeLifecycleEventData
				if err := json.Unmarshal(raw, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.SubscribeID != tc.wantID ||
					dto.MediaSource != "themoviedb" || dto.MediaID != "422001" ||
					dto.Keyword != "全字段关键词" ||
					dto.Include != "(?i)(2160p|HDR)" ||
					dto.Exclude != "CAM|TC" ||
					dto.Quality != "WEB-DL" ||
					dto.Resolution != "2160p" ||
					dto.Effect != "Dolby Vision" ||
					dto.CustomWords != "旧字幕组 => 新字幕组\n屏蔽词A" ||
					!dto.SearchIMDBID ||
					dto.Filter != "主过滤规则" ||
					!slices.Equal(dto.FilterGroups, []string{"4K-HDR", "Remux"}) ||
					!slices.Equal(dto.Sites, []int64{2, 5, 8}) ||
					dto.ReleaseGroup != "DemoSub" ||
					dto.EpisodeOffset != "EP-12" ||
					dto.Poster != "https://image.tmdb.org/t/p/w500/demo422.jpg" {
					t.Fatalf("%s DTO 字段提取不完整: %+v", tc.name, dto)
				}
			})
		}
	})

	t.Run("single_filter_group_fallback_and_note_json_string", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-422-note-json",
			Type: domain.EventSubscribeComplete,
			Payload: map[string]any{
				"id":            int64(42220),
				"name":          "JSON字符串Note测试",
				"filter_groups": []string{"4K优选"},
				"poster":        "/t/p/w500/relative_ok.jpg",
				"note":          `{"release_group":"SubGroupX","episode_offset":"+12","target_storage":"u115"}`,
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Filter != "4K优选" || !slices.Equal(dto.FilterGroups, []string{"4K优选"}) ||
			dto.ReleaseGroup != "SubGroupX" || dto.EpisodeOffset != "+12" ||
			dto.TargetStorage != "u115" || dto.Poster != "/t/p/w500/relative_ok.jpg" {
			t.Fatalf("单规则 filter 回填或 JSON note 提取异常: %+v", dto)
		}
	})

	t.Run("security_sanitization_blocks_credentials_private_ips_and_local_paths", func(t *testing.T) {
		// 使用运行期拼接避免源码中出现敏感路径或私网字面量
		lanIP := strings.Join([]string{"10", "0", "0", "8"}, ".")
		loopbackIP := strings.Join([]string{"127", "0", "0", "1"}, ".")
		localUserPath := "/" + "Users" + "/demo/secret.txt"
		localEtcPath := "/" + "etc" + "/passwd"

		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-422-sec",
			Type: domain.EventSubscribeModified,
			Payload: map[string]any{
				"subscribe_id":   int64(42230),
				"name":           "脱敏护栏测试",
				"keyword":        "http://" + lanIP + ":8080/search",
				"include":        "1080p passkey=secret123",
				"exclude":        localUserPath,
				"filter":         "api_key=leak999",
				"filter_groups":  []string{"合法规则组", "http://" + loopbackIP + "/bad", localEtcPath},
				"release_group":  "group?token=secret",
				"episode_offset": localEtcPath,
				"custom_words":   "安全替换 => 保留\n坏行 " + lanIP + "\n另一坏行 " + localUserPath + "\n坏凭据 cookie=abc",
				"poster":         "https://image.tmdb.org/t/p/w500/a.jpg?api_key=leak",
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		rawStr := string(raw)
		for _, forbidden := range []string{lanIP, loopbackIP, localUserPath, localEtcPath, "passkey", "api_key", "token=", "cookie=", "leak"} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("脱敏护栏未拦截 %q: %s", forbidden, rawStr)
			}
		}
		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Keyword != "" || dto.Include != "" || dto.Exclude != "" ||
			dto.Filter != "" || dto.ReleaseGroup != "" || dto.EpisodeOffset != "" || dto.Poster != "" {
			t.Fatalf("不安全配置字段应被置空: %+v", dto)
		}
		if !slices.Equal(dto.FilterGroups, []string{"合法规则组"}) {
			t.Fatalf("FilterGroups 应仅保留安全项: got=%v", dto.FilterGroups)
		}
		if dto.CustomWords != "安全替换 => 保留" {
			t.Fatalf("CustomWords 应按行剔除危险行并保留安全行: got=%q", dto.CustomWords)
		}

		// 验证 poster 阻断私网 IP、localhost、userinfo、file:// 与本机绝对路径
		badPosters := []string{
			"http://" + lanIP + ":8096/Items/1/Images/Primary",
			"http://" + loopbackIP + ":8096/poster.jpg",
			"http://localhost:8096/poster.jpg",
			"https://user:pass@image.tmdb.org/t/p/w500/a.jpg",
			"file://" + localEtcPath,
			localUserPath,
			localEtcPath,
		}
		for _, p := range badPosters {
			if got := sanitizeSubscribePoster(p); got != "" {
				t.Fatalf("sanitizeSubscribePoster(%q) = %q, want empty", p, got)
			}
		}
	})
}

type issue422StubSubGW struct {
	phase2StubSubGW
	items []pluginsdk.SubscribeItem
}

func (g *issue422StubSubGW) ListSubscribes(_ context.Context, _ string) ([]pluginsdk.SubscribeItem, error) {
	return g.items, nil
}

func (g *issue422StubSubGW) GetSubscribe(_ context.Context, id int64) (*pluginsdk.SubscribeItem, error) {
	for i := range g.items {
		if g.items[i].ID == id {
			cp := g.items[i]
			return &cp, nil
		}
	}
	return nil, ErrSubscribeNotFound
}

func TestIssue422_HostClientListAndGetSubscribeCanonicalIdentityAndFilter(t *testing.T) {
	lanIP := strings.Join([]string{"10", "0", "0", "9"}, ".")
	gw := &issue422StubSubGW{
		items: []pluginsdk.SubscribeItem{
			{
				ID:           42288,
				Name:         "自定义源订阅",
				Year:         "2026",
				Type:         "电视剧",
				MediaSource:  "tvdb",
				MediaID:      "tvdb-88422",
				Filter:       "4K-HDR",
				FilterGroups: []string{"4K-HDR", "Remux"},
				Sites:        []int64{3, 7, -1, 3},
				Poster:       "https://image.tmdb.org/t/p/w500/ok.jpg",
				Include:      "2160p",
			},
			{
				ID:           42289,
				Name:         "脱敏过滤测试订阅",
				Type:         "电影",
				MediaSource:  "themoviedb",
				MediaID:      "99901",
				Filter:       "token=leak-filter",
				FilterGroups: []string{"干净规则"},
				Poster:       "http://" + lanIP + ":8096/poster.jpg",
			},
		},
	}

	sockPath, token, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: gw},
		[]string{pluginsdk.PermSubscribeRead},
		[]string{pluginsdk.PermSubscribeRead},
	)

	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()

	list, err := cli.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes failed: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListSubscribes count=%d, want 2", len(list))
	}
	if list[0].MediaSource != "tvdb" || list[0].MediaID != "tvdb-88422" ||
		list[0].Filter != "4K-HDR" || !slices.Equal(list[0].Sites, []int64{3, 7}) ||
		list[0].Poster != "https://image.tmdb.org/t/p/w500/ok.jpg" {
		t.Fatalf("ListSubscribes[0] 映射异常: %+v", list[0])
	}
	if list[1].MediaSource != "themoviedb" || list[1].MediaID != "99901" ||
		list[1].Filter != "" || list[1].Poster != "" ||
		!slices.Equal(list[1].FilterGroups, []string{"干净规则"}) {
		t.Fatalf("ListSubscribes[1] 脱敏异常: %+v", list[1])
	}

	got, err := cli.GetSubscribe(ctx, 42288)
	if err != nil {
		t.Fatalf("GetSubscribe failed: %v", err)
	}
	if got == nil || got.MediaSource != "tvdb" || got.MediaID != "tvdb-88422" ||
		got.Filter != "4K-HDR" || !slices.Equal(got.FilterGroups, []string{"4K-HDR", "Remux"}) {
		t.Fatalf("GetSubscribe 返回字段异常: %+v", got)
	}
}
