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

func TestIssue440_SubscribeLifecyclePayloadV1015FieldsAndSanitization(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("all_lifecycle_events_preserve_five_v1015_fields_and_strip_internals", func(t *testing.T) {
		buildRecord := func(id int64) map[string]any {
			return map[string]any{
				"id":                    id,
				"name":                  "多版本事件测试剧",
				"year":                  "2026",
				"type":                  "电视剧",
				"tmdbid":                440201,
				"media_source":          "themoviedb",
				"media_id":              "440201",
				"state":                 "R",
				"upgrade_min_delta":     25,
				"skip_library_check":    true,
				"include_variants":      true,
				"include_variant_types": []any{"Plus", "special", "PLUS"},
				"version_mode":          "ALL",
				"note": map[string]any{
					"completed_episodes": []int{1, 2},
					"internal_secret":    "must-not-leak",
				},
				"decision_summary": map[string]any{
					"rounds": []string{"internal-round"},
				},
				"existing_rel_paths": map[string]any{"1": "Season 01/Demo.S01E01.mkv"},
				"version_progress":   map[string]any{"v1": map[string]any{"completed": true}},
				"episode_priority":   map[string]any{"1": 2800},
				"current_priority":   2800,
				"cookie":             "sid=fake-cookie-440",
				"passkey":            "fake-passkey-440",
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
				payload: buildRecord(44001),
				wantID:  44001,
			},
			{
				name:   "modified_nested_subscribe_info",
				evType: domain.EventSubscribeModified,
				payload: map[string]any{
					"subscribe_id":   int64(44002),
					"source":         "api",
					"subscribe_info": buildRecord(44002),
				},
				wantID: 44002,
			},
			{
				name:   "complete_nested_subscribe",
				evType: domain.EventSubscribeComplete,
				payload: map[string]any{
					"subscribe_id": int64(44003),
					"subscribe":    buildRecord(44003),
				},
				wantID: 44003,
			},
			{
				name:   "deleted_nested_subscribe_info",
				evType: domain.EventSubscribeDeleted,
				payload: map[string]any{
					"subscribe_id":   int64(44004),
					"source":         "plugin",
					"subscribe_info": buildRecord(44004),
				},
				wantID: 44004,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev, ok := mgr.convertDomainEvent(domain.Event{
					ID:      "ev-440-" + tc.name,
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
					`"version_progress"`, `"episode_priority"`, `"current_priority"`,
					"must-not-leak", "internal-round", "Demo.S01E01.mkv",
					"fake-cookie-440", "fake-passkey-440",
				} {
					if strings.Contains(rawStr, forbidden) {
						t.Fatalf("%s 泄露受保护/敏感内容 %q: %s", tc.name, forbidden, rawStr)
					}
				}
				var dto pluginsdk.SubscribeLifecycleEventData
				if err := json.Unmarshal(raw, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.SubscribeID != tc.wantID ||
					dto.UpgradeMinDelta != 25 ||
					!dto.SkipLibraryCheck ||
					!dto.IncludeVariants ||
					!slices.Equal(dto.IncludeVariantTypes, []string{"Plus", "Special"}) ||
					dto.VersionMode != "all" {
					t.Fatalf("%s v1.0.15 5 字段提取异常: %+v", tc.name, dto)
				}
			})
		}
	})

	t.Run("extracts_upgrade_min_delta_from_note_and_json_variant_types", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-440-note-fallback",
			Type: domain.EventSubscribeComplete,
			Payload: map[string]any{
				"id":                    int64(44010),
				"name":                  "Note兜底测试",
				"skip_library_check":    1,
				"include_variants":      1,
				"include_variant_types": `["OVA","Special","ova"]`,
				"version_mode":          "any",
				"note":                  `{"upgrade_min_delta":18,"completed_episodes":[1,2,3]}`,
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		if strings.Contains(string(raw), `"note"`) || strings.Contains(string(raw), `"completed_episodes"`) {
			t.Fatalf("不应泄露 note 或运行态子键: %s", string(raw))
		}
		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.UpgradeMinDelta != 18 ||
			!dto.SkipLibraryCheck ||
			!dto.IncludeVariants ||
			!slices.Equal(dto.IncludeVariantTypes, []string{"OVA", "Special"}) ||
			dto.VersionMode != "any" {
			t.Fatalf("note 兜底与 JSON 变体数组解析异常: %+v", dto)
		}
	})

	t.Run("sanitizes_unsafe_v1015_field_values", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-440-unsafe",
			Type: domain.EventSubscribeModified,
			Payload: map[string]any{
				"subscribe_id":      int64(44011),
				"upgrade_min_delta": -10,
				"version_mode":      "http://10.0.0.1:8080/evil?token=abc",
				"include_variant_types": []string{
					"plus",
					"passkey=secret123",
					"http://127.0.0.1:8080/x",
					"/var/tmp/secret",
					"special",
				},
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		rawStr := string(raw)
		for _, forbidden := range []string{"10.0.0.1", "127.0.0.1", "token=", "passkey=", "/var/tmp/secret"} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("脱敏护栏未拦截 %q: %s", forbidden, rawStr)
			}
		}
		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.UpgradeMinDelta != 0 || dto.VersionMode != "" ||
			!slices.Equal(dto.IncludeVariantTypes, []string{"Plus", "Special"}) {
			t.Fatalf("不安全 v1.0.15 字段值清洗异常: %+v", dto)
		}
	})
}

type issue440StubSubGW struct {
	phase2StubSubGW
	items     []pluginsdk.SubscribeItem
	created   *pluginsdk.SubscribeItem
	updated   *pluginsdk.SubscribeItem
	lastReq   pluginsdk.CreateSubscribeRequest
}

func (g *issue440StubSubGW) ListSubscribes(_ context.Context, _ string) ([]pluginsdk.SubscribeItem, error) {
	return g.items, nil
}

func (g *issue440StubSubGW) GetSubscribe(_ context.Context, id int64) (*pluginsdk.SubscribeItem, error) {
	for i := range g.items {
		if g.items[i].ID == id {
			cp := g.items[i]
			return &cp, nil
		}
	}
	return nil, ErrSubscribeNotFound
}

func (g *issue440StubSubGW) CreateSubscribe(_ context.Context, _ string, req pluginsdk.CreateSubscribeRequest) (*pluginsdk.CreateSubscribeResponse, error) {
	g.lastReq = req
	cp := *g.created
	return &pluginsdk.CreateSubscribeResponse{
		Success:     true,
		SubscribeID: cp.ID,
		Subscribe:   &cp,
	}, nil
}

func (g *issue440StubSubGW) UpdateSubscribe(_ context.Context, _ string, id int64, _ pluginsdk.UpdateSubscribeRequest) (*pluginsdk.UpdateSubscribeResponse, error) {
	cp := *g.updated
	cp.ID = id
	return &pluginsdk.UpdateSubscribeResponse{
		Success:   true,
		Subscribe: &cp,
	}, nil
}

func TestIssue440_HostBridgeSubscribeItemBackdropDescriptionAndSanitization(t *testing.T) {
	longSafeDesc := strings.Repeat("简", maxEmitStringRunes+100)
	gw := &issue440StubSubGW{
		items: []pluginsdk.SubscribeItem{
			{
				ID:                  44081,
				Name:                "正常背景与简介订阅",
				Type:                "电视剧",
				Poster:              "https://image.tmdb.org/t/p/w500/p440.jpg",
				Backdrop:            "https://image.tmdb.org/t/p/w780/b440.jpg",
				Description:         "第一行正常简介。\n第二行剧情说明。",
				UpgradeMinDelta:     20,
				SkipLibraryCheck:    true,
				MediaCategory:       "日番",
				IncludeVariants:     true,
				IncludeVariantTypes: []string{"Plus", "special", "plus"},
				VersionMode:         "ALL",
			},
			{
				ID:          44082,
				Name:        "相对路径背景与超长简介订阅",
				Type:        "电影",
				Backdrop:    "/t/p/w780/rel440.jpg",
				Description: longSafeDesc,
			},
			{
				ID:       44083,
				Name:     "危险背景与混合简介订阅",
				Type:     "电影",
				Backdrop: "https://user:pass@example.com/backdrop.jpg?api_key=leak",
				Description: strings.Join([]string{
					"保留的安全简介第一行",
					"含凭据行 passkey=secret123",
					"含私网地址 10.0.0.1:8096",
					"含本机路径 /var/tmp/secret",
					"中文紧贴路径/var/tmp/secret",
					"含链接 https://example.com/private",
					"保留的安全简介最后一行",
				}, "\n"),
				UpgradeMinDelta:     -9,
				VersionMode:         "invalid",
				IncludeVariantTypes: []string{"ova", "http://127.0.0.1/bad", "/var/tmp/secret"},
			},
		},
		created: &pluginsdk.SubscribeItem{
			ID:          44090,
			Name:        "创建回显脱敏测试",
			Type:        "电视剧",
			Backdrop:    "http://10.0.0.1:8096/Items/1/Images/Backdrop",
			Description: "安全简介\n坏行 token=secret-token",
		},
		updated: &pluginsdk.SubscribeItem{
			ID:          44090,
			Name:        "更新回显脱敏测试",
			Type:        "电视剧",
			Backdrop:    "https://image.tmdb.org/t/p/w780/clean_upd.jpg",
			Description: "合法更新简介\n坏路径 /var/tmp/secret",
		},
	}

	sockPath, token, _, _ := startPhase2BridgeTestServer(
		t,
		t.TempDir(),
		Capabilities{Subscribes: gw},
		[]string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite},
		[]string{pluginsdk.PermSubscribeRead, pluginsdk.PermSubscribeWrite},
	)

	cli := pluginsdk.NewHostClient(sockPath, token)
	ctx := context.Background()

	// 1. ListSubscribes 验证正常输出、超长截断与危险内容脱敏
	list, err := cli.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes failed: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListSubscribes count=%d, want 3", len(list))
	}
	if list[0].Backdrop != "https://image.tmdb.org/t/p/w780/b440.jpg" ||
		list[0].Description != "第一行正常简介。\n第二行剧情说明。" ||
		list[0].UpgradeMinDelta != 20 || !list[0].SkipLibraryCheck ||
		list[0].MediaCategory != "日番" || !list[0].IncludeVariants ||
		!slices.Equal(list[0].IncludeVariantTypes, []string{"Plus", "Special"}) ||
		list[0].VersionMode != "all" {
		t.Fatalf("ListSubscribes[0] 异常: %+v", list[0])
	}
	if list[1].Backdrop != "/t/p/w780/rel440.jpg" || len([]rune(list[1].Description)) != maxEmitStringRunes {
		t.Fatalf("ListSubscribes[1] 相对 backdrop 或简介长度截断异常: backdrop=%q descRunes=%d",
			list[1].Backdrop, len([]rune(list[1].Description)))
	}
	if list[2].Backdrop != "" ||
		list[2].Description != "保留的安全简介第一行\n保留的安全简介最后一行" ||
		list[2].UpgradeMinDelta != 0 || list[2].VersionMode != "" ||
		!slices.Equal(list[2].IncludeVariantTypes, []string{"OVA"}) {
		t.Fatalf("ListSubscribes[2] 脱敏护栏异常: %+v", list[2])
	}

	// 2. GetSubscribe 验证单条查询一致输出并脱敏
	got, err := cli.GetSubscribe(ctx, 44083)
	if err != nil {
		t.Fatalf("GetSubscribe failed: %v", err)
	}
	if got.Backdrop != "" || got.Description != "保留的安全简介第一行\n保留的安全简介最后一行" {
		t.Fatalf("GetSubscribe 脱敏异常: %+v", got)
	}

	// 3. CreateSubscribe 验证新字段透传到网关且返回 SubscribeItem 经过脱敏
	createRes, err := cli.CreateSubscribe(ctx, pluginsdk.CreateSubscribeRequest{
		Title:               "创建回显脱敏测试",
		Type:                "电视剧",
		UpgradeMinDelta:     22,
		SkipLibraryCheck:    true,
		MediaCategory:       "欧美剧",
		IncludeVariants:     true,
		IncludeVariantTypes: []string{"plus", "special"},
		VersionMode:         "any",
	})
	if err != nil || createRes == nil || createRes.Subscribe == nil {
		t.Fatalf("CreateSubscribe failed: res=%+v err=%v", createRes, err)
	}
	if gw.lastReq.UpgradeMinDelta != 22 || !gw.lastReq.SkipLibraryCheck ||
		gw.lastReq.MediaCategory != "欧美剧" || !gw.lastReq.IncludeVariants ||
		!slices.Equal(gw.lastReq.IncludeVariantTypes, []string{"plus", "special"}) ||
		gw.lastReq.VersionMode != "any" {
		t.Fatalf("CreateSubscribe 请求字段透传缺失: %+v", gw.lastReq)
	}
	if createRes.Subscribe.Backdrop != "" || createRes.Subscribe.Description != "安全简介" {
		t.Fatalf("CreateSubscribe 返回 SubscribeItem 未脱敏: %+v", createRes.Subscribe)
	}

	// 4. UpdateSubscribe 验证返回 SubscribeItem 经过脱敏
	updName := "更新回显脱敏测试"
	updRes, err := cli.UpdateSubscribe(ctx, pluginsdk.UpdateSubscribeRequest{
		ID:   44090,
		Name: &updName,
	})
	if err != nil || updRes == nil || updRes.Subscribe == nil {
		t.Fatalf("UpdateSubscribe failed: res=%+v err=%v", updRes, err)
	}
	if updRes.Subscribe.Backdrop != "https://image.tmdb.org/t/p/w780/clean_upd.jpg" ||
		updRes.Subscribe.Description != "合法更新简介" {
		t.Fatalf("UpdateSubscribe 返回 SubscribeItem 脱敏异常: %+v", updRes.Subscribe)
	}

	// 5. 覆盖所有危险 backdrop 样例：userinfo、敏感 query、私网/回环 IP、localhost、file://、绝对路径
	badBackdrops := []string{
		"https://user:pass@example.com/backdrop.jpg",
		"https://example.com/backdrop.jpg?token=abc",
		"https://example.com/backdrop.jpg?passkey=abc",
		"http://10.0.0.1:8096/backdrop.jpg",
		"http://127.0.0.1:8096/backdrop.jpg",
		"http://localhost:8096/backdrop.jpg",
		"file:///var/tmp/secret",
		"/var/tmp/secret",
		"//example.com/backdrop.jpg",
	}
	for _, b := range badBackdrops {
		if got := sanitizeSubscribePoster(b); got != "" {
			t.Fatalf("危险 backdrop %q 应被置空，实际=%q", b, got)
		}
	}
}
