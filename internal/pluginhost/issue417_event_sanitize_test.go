package pluginhost

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue417_DefaultBranchRecursiveSensitiveSanitization(t *testing.T) {
	t.Run("message_action_strips_top_and_nested_secrets_keeps_business_fields_and_pk", func(t *testing.T) {
		type nestedStruct struct {
			Action     string `json:"action"`
			PrivateKey string `json:"private_key"`
			SafeNote   string `json:"safe_note"`
		}

		clean, pk := sanitizeEventPayload(pluginsdk.EventMessageAction, map[string]any{
			// 合法 message.action 业务字段（均应完整保留）
			"channel":             "telegram",
			"source":              "telegram_bot",
			"action":              "approve",
			"request_id":          "req-417",
			"callback_id":         "cb-9001",
			"callback_data":       "[PLUGIN]SubscribeAssistant|approve:417",
			"text":                "审批通过，详情见 https://www.themoviedb.org/movie/550",
			"chat_id":             "10001",
			"original_chat_id":    "10001",
			"message_id":          "msg-888",
			"original_message_id": "msg-888",
			"userid":              "u-42",
			"username":            "alice",
			"plugin_id":           "SubscribeAssistant",
			"primary_key":         "biz-primary-key",
			"count":               2,

			// 顶层敏感凭据键（均须剥离）
			"passkey":       "secret-passkey-top",
			"token":         "secret-token-top",
			"access_token":  "secret-access-token",
			"refresh_token": "secret-refresh-token",
			"auth_token":    "secret-auth-token",
			"csrf_token":    "secret-csrf-token",
			"api_token":     "secret-api-token",
			"credential":    "secret-credential-top",
			"authorization": "Bearer secret-auth-header",
			"private_key":   "-----BEGIN PRIVATE KEY-----fake",
			"access_key":    "secret-access-key",
			"secret_key":    "secret-signing-key",
			"cookie":        "session=secret-cookie",
			"password":      "secret-password",
			"passwd":        "secret-passwd",
			"api_key":       "secret-api-key",
			"apikey":        "secret-apikey-flat",
			"secret":        "secret-generic",

			// 嵌套 map 敏感键与合法字段混合
			"meta": map[string]any{
				"safe_flag":     true,
				"primary_key":   "nested-pk-ok",
				"passkey":       "nested-passkey-leak",
				"accessToken":   "nested-camel-token-leak",
				"Authorization": "Bearer nested-auth-leak",
				"privateKey":    "nested-private-key-leak",
				"credentials": map[string]any{
					"user": "should-be-dropped-with-parent",
				},
				"headers": map[string]string{
					"x-request-id":  "trace-417",
					"authorization": "Bearer header-leak",
					"x-api-key":     "header-apikey-leak",
					"cookie":        "header-cookie-leak",
				},
			},

			// 嵌套 slice 敏感键、字符串凭据参数与嵌套结构体
			"items": []any{
				map[string]any{
					"label":      "item-1",
					"passkey":    "slice-passkey-leak",
					"secret_key": "slice-secret-key-leak",
					"url":        "https://example.invalid/api?passkey=url-passkey-leak&foo=bar",
					"safe_url":   "https://www.themoviedb.org/tv/1399",
				},
				"inline refresh_token=inline-refresh-leak private_key=inline-priv-leak",
				"https://user:pass@example.invalid/download.php?id=1",
				nestedStruct{
					Action:     "confirm",
					PrivateKey: "struct-private-key-leak",
					SafeNote:   "normal-note",
				},
			},
			"string_list": []string{
				"normal-entry",
				"https://example.invalid/rss?api_token=list-token-leak",
			},
		})

		if pk != "msg-888" {
			t.Fatalf("primary_key=%q, want msg-888", pk)
		}

		// 验证所有合法业务字段与 primary_key 均原样保留
		wantStrings := map[string]string{
			"channel":             "telegram",
			"source":              "telegram_bot",
			"action":              "approve",
			"request_id":          "req-417",
			"callback_id":         "cb-9001",
			"callback_data":       "[PLUGIN]SubscribeAssistant|approve:417",
			"text":                "审批通过，详情见 https://www.themoviedb.org/movie/550",
			"chat_id":             "10001",
			"original_chat_id":    "10001",
			"message_id":          "msg-888",
			"original_message_id": "msg-888",
			"userid":              "u-42",
			"username":            "alice",
			"plugin_id":           "SubscribeAssistant",
			"primary_key":         "biz-primary-key",
		}
		for k, want := range wantStrings {
			if got, ok := clean[k].(string); !ok || got != want {
				t.Fatalf("合法字段 %q 异常: got=%#v, want=%q", k, clean[k], want)
			}
		}
		if got, ok := clean["count"].(int); !ok || got != 2 {
			t.Fatalf("count=%#v, want 2", clean["count"])
		}

		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatalf("marshal clean payload: %v", err)
		}
		rawStr := string(raw)

		// 任何敏感值或敏感键均不得出现在脱敏结果中
		for _, forbidden := range []string{
			"secret-passkey-top",
			"secret-token-top",
			"secret-access-token",
			"secret-refresh-token",
			"secret-auth-token",
			"secret-csrf-token",
			"secret-api-token",
			"secret-credential-top",
			"secret-auth-header",
			"BEGIN PRIVATE KEY",
			"secret-access-key",
			"secret-signing-key",
			"secret-cookie",
			"secret-password",
			"secret-passwd",
			"secret-api-key",
			"secret-apikey-flat",
			"secret-generic",
			"nested-passkey-leak",
			"nested-camel-token-leak",
			"nested-auth-leak",
			"nested-private-key-leak",
			"should-be-dropped-with-parent",
			"header-leak",
			"header-apikey-leak",
			"header-cookie-leak",
			"slice-passkey-leak",
			"slice-secret-key-leak",
			"url-passkey-leak",
			"inline-refresh-leak",
			"inline-priv-leak",
			"user:pass@",
			"struct-private-key-leak",
			"list-token-leak",
			"example.invalid",
		} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("default 分支脱敏结果泄露敏感片段 %q: %s", forbidden, rawStr)
			}
		}

		// 验证嵌套合法字段保留且 URL 凭据已被脱敏为 [redacted-url]
		meta, ok := clean["meta"].(map[string]any)
		if !ok {
			t.Fatalf("meta 应为 map[string]any，实际=%T", clean["meta"])
		}
		if meta["safe_flag"] != true || meta["primary_key"] != "nested-pk-ok" {
			t.Fatalf("meta 合法字段丢失: %+v", meta)
		}
		headers, ok := meta["headers"].(map[string]any)
		if !ok || headers["x-request-id"] != "trace-417" || len(headers) != 1 {
			t.Fatalf("meta.headers 脱敏异常: %+v", meta["headers"])
		}

		items, ok := clean["items"].([]any)
		if !ok || len(items) != 4 {
			t.Fatalf("items 长度异常: %#v", clean["items"])
		}
		firstItem, ok := items[0].(map[string]any)
		if !ok || firstItem["label"] != "item-1" || firstItem["url"] != "[redacted-url]" || firstItem["safe_url"] != "https://www.themoviedb.org/tv/1399" {
			t.Fatalf("items[0] 脱敏异常: %+v", items[0])
		}
		if got, ok := items[2].(string); !ok || got != "[redacted-url]" {
			t.Fatalf("items[2] userinfo URL 应脱敏为 [redacted-url]，实际=%#v", items[2])
		}
		fourthItem, ok := items[3].(map[string]any)
		if !ok || fourthItem["action"] != "confirm" || fourthItem["safe_note"] != "normal-note" {
			t.Fatalf("items[3] 嵌套结构体合法字段异常: %+v", items[3])
		}
		if _, leaked := fourthItem["private_key"]; leaked {
			t.Fatalf("items[3] 嵌套结构体 private_key 未剥离: %+v", fourthItem)
		}

		strList, ok := clean["string_list"].([]string)
		if !ok || len(strList) != 2 || strList[0] != "normal-entry" || strList[1] != "[redacted-url]" {
			t.Fatalf("string_list 脱敏异常: %#v", clean["string_list"])
		}
	})

	t.Run("bounded_depth_truncation_prevents_unbounded_nesting", func(t *testing.T) {
		// 构造 12 层嵌套，验证不会栈溢出，且超出 maxDefaultEventPayloadDepth 的深层结构被丢弃
		deep := map[string]any{
			"leaf":    "too-deep-leaf",
			"passkey": "too-deep-passkey",
		}
		for i := 12; i >= 1; i-- {
			deep = map[string]any{
				"level": i,
				"next":  deep,
			}
		}
		deep["id"] = "depth-evt-1"

		clean, pk := sanitizeEventPayload("custom.unknown.event", deep)
		if pk != "depth-evt-1" {
			t.Fatalf("pk=%q, want depth-evt-1", pk)
		}
		raw, err := json.Marshal(clean)
		if err != nil {
			t.Fatalf("marshal deep payload: %v", err)
		}
		if strings.Contains(string(raw), "too-deep-leaf") || strings.Contains(string(raw), "too-deep-passkey") {
			t.Fatalf("超过最大深度限制的深层数据应被截断丢弃: %s", string(raw))
		}

		// 验证第 1 层至第 8 层仍可正常保留
		cur := clean
		depthReached := 0
		for cur != nil {
			depthReached++
			next, ok := cur["next"].(map[string]any)
			if !ok {
				break
			}
			cur = next
		}
		if depthReached != maxDefaultEventPayloadDepth {
			t.Fatalf("保留嵌套深度=%d，期望=%d", depthReached, maxDefaultEventPayloadDepth)
		}
	})

	t.Run("convertDomainEvent_message_action_end_to_end", func(t *testing.T) {
		mgr := newBatchH08Manager(t, nil)
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-msg-417",
			Type: domain.EventMessageAction,
			Payload: map[string]any{
				"original_message_id": "m-417",
				"channel":             "telegram",
				"action":              "reject",
				"userid":              "10001",
				"username":            "admin",
				"callback_data":       "req_approve:77:reject",
				"passkey":             "must-drop-passkey",
				"nested": map[string]any{
					"token": "must-drop-token",
					"note":  "ok",
				},
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(message.action) 应返回 true")
		}
		if ev.Type != pluginsdk.EventMessageAction || ev.PrimaryKey != "m-417" {
			t.Fatalf("事件信封异常: type=%q pk=%q", ev.Type, ev.PrimaryKey)
		}
		raw, _ := json.Marshal(ev.Payload)
		if strings.Contains(string(raw), "must-drop-passkey") || strings.Contains(string(raw), "must-drop-token") {
			t.Fatalf("convertDomainEvent(message.action) 泄露敏感字段: %s", string(raw))
		}
		if ev.Payload["callback_data"] != "req_approve:77:reject" || ev.Payload["action"] != "reject" {
			t.Fatalf("convertDomainEvent(message.action) 业务字段异常: %+v", ev.Payload)
		}
	})
}

func TestIssue417_SubscribeLifecycleWhitelistStripsInternalFields(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	internalFields := map[string]any{
		"note": map[string]any{
			"completed_episodes": []int{1, 2, 3},
			"release_group":      "DemoSub",
			"episode_offset":     0,
		},
		"decision_summary": map[string]any{
			"rejected": []string{"low-quality"},
		},
		"existing_rel_paths": []string{"Season 01/Demo.S01E01.mkv"},
		"filter_groups":      []string{"4K-HDR", "Remux"},
		"sites":              []int{1, 2, 3},
		"passkey":            "sub-secret-passkey",
		"token":              "sub-secret-token",
		"cookie":             "sub-secret-cookie",
	}

	makeRecord := func(id int64, state string) map[string]any {
		rec := map[string]any{
			"id":                     id,
			"name":                   "测试剧集",
			"year":                   "2026",
			"type":                   "电视剧",
			"tmdbid":                 50417,
			"season":                 1,
			"state":                  state,
			"total_episode":          12,
			"start_episode":          1,
			"lack_episode":           4,
			"save_path":              "/downloads/tv/demo",
			"target_storage":         "local",
			"best_version":           true,
			"best_version_full":      false,
			"hold_for_best_version":  true,
			"replace_old_on_upgrade": true,
			"username":               "alice",
		}
		for k, v := range internalFields {
			rec[k] = v
		}
		return rec
	}

	assertStrippedAndWhitelisted := func(t *testing.T, evType domain.EventType, payload map[string]any, wantSubID int64, wantName string) {
		t.Helper()
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:      "ev-417-" + string(evType),
			Type:    evType,
			Payload: payload,
		})
		if !ok {
			t.Fatalf("convertDomainEvent(%s) 应返回 true", evType)
		}
		if ev.Type != string(evType) {
			t.Fatalf("ev.Type=%q, want %q", ev.Type, evType)
		}

		raw, err := json.Marshal(ev.Payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		rawStr := string(raw)

		// 确认仅包含白名单 DTO 字段且彻底剥离内部运行态与敏感凭据字段
		// （注：filter_groups / sites / release_group 等非敏感订阅配置已由 Issue #422 纳入白名单 DTO）
		for _, forbidden := range []string{
			`"note"`,
			`"decision_summary"`,
			`"existing_rel_paths"`,
			`"version_progress"`,
			`"episode_priority"`,
			`"passkey"`,
			`"token"`,
			`"cookie"`,
			`"subscribe_info"`,
			`"mediaid"`,
			"sub-secret-passkey",
			"sub-secret-token",
			"sub-secret-cookie",
			"Demo.S01E01.mkv",
			"low-quality",
		} {
			if strings.Contains(rawStr, forbidden) {
				t.Fatalf("%s 载荷未彻底剥离内部/敏感字段 %s: %s", evType, forbidden, rawStr)
			}
		}

		if _, hasRawID := ev.Payload["id"]; hasRawID {
			t.Fatalf("%s 载荷应统一使用 subscribe_id 而非裸 id: %s", evType, rawStr)
		}

		var dto pluginsdk.SubscribeLifecycleEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatalf("%s 反序列化 SubscribeLifecycleEventData 失败: %v", evType, err)
		}
		if dto.SubscribeID != wantSubID {
			t.Fatalf("%s SubscribeID=%d, want %d", evType, dto.SubscribeID, wantSubID)
		}
		if wantName != "" && dto.Name != wantName {
			t.Fatalf("%s Name=%q, want %q", evType, dto.Name, wantName)
		}
	}

	t.Run("subscribe_added_top_level_record", func(t *testing.T) {
		assertStrippedAndWhitelisted(t, domain.EventSubscribeAdded, makeRecord(401, "N"), 401, "测试剧集")
	})

	t.Run("subscribe_modified_nested_subscribe_info", func(t *testing.T) {
		payload := map[string]any{
			"subscribe_id":   int64(402),
			"source":         "api",
			"subscribe_info": makeRecord(402, "S"),
			"passkey":        "outer-passkey-leak",
		}
		assertStrippedAndWhitelisted(t, domain.EventSubscribeModified, payload, 402, "测试剧集")
	})

	t.Run("subscribe_complete_top_level_record", func(t *testing.T) {
		assertStrippedAndWhitelisted(t, domain.EventSubscribeComplete, makeRecord(403, "R"), 403, "测试剧集")
	})

	t.Run("subscribe_deleted_minimal_and_nested", func(t *testing.T) {
		assertStrippedAndWhitelisted(t, domain.EventSubscribeDeleted, map[string]any{
			"subscribe_id":       int64(404),
			"note":               map[string]any{"k": "v"},
			"decision_summary":   map[string]any{"rejected": []string{"x"}},
			"existing_rel_paths": []string{"Season 01/Demo.S01E01.mkv"},
			"filter_groups":      []string{"4K-HDR"},
			"sites":              []int{9},
			"passkey":            "sub-secret-passkey",
		}, 404, "")

		assertStrippedAndWhitelisted(t, domain.EventSubscribeDeleted, map[string]any{
			"subscribe_id":   int64(405),
			"subscribe_info": makeRecord(405, "R"),
		}, 405, "测试剧集")
	})
}
