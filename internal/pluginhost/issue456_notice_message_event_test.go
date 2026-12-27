package pluginhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func decodeNoticeDTOFromPayload(t *testing.T, payload map[string]any) (pluginsdk.NoticeMessageEventData, string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal clean payload: %v", err)
	}
	var dto pluginsdk.NoticeMessageEventData
	if err := json.Unmarshal(raw, &dto); err != nil {
		t.Fatalf("unmarshal NoticeMessageEventData: %v", err)
	}
	return dto, string(raw)
}

func TestIssue456_SanitizeNoticeMessageStructuredAndButtons_BothStructAndMap(t *testing.T) {
	structPayload := map[string]any{
		"channel":     "telegram",
		"mtype":       "整理入库",
		"notice_type": "  plugin:DemoSync:library_done\r\n",
		"title":       "入库完成",
		"text":        "《示例电影》已完成整理",
		"image":       "https://image.tmdb.org/t/p/w500/poster.jpg",
		"link":        "https://example.com/media/101",
		"userid":      "10001",
		"username":    "alice",
		"content": &domain.NotificationContent{
			Title:    "入库完成",
			Subtitle: "4K Remux 整理成功",
			Summary:  "已同步至媒体库并刷新元数据",
			Fields: []domain.NotificationField{
				{Label: "片名", Value: "示例电影 (2025)", Short: true},
				{Label: "大小", Value: "18.4 GB", Inline: true},
			},
			Blocks: []domain.NotificationBlock{
				{
					Title:     "诊断明细",
					Text:      "路径校验通过\n刮削完成",
					Lines:     []string{"路径校验通过", "刮削完成"},
					Collapsed: true,
					MaxLines:  10,
					MaxChars:  500,
				},
			},
			Links: []domain.NotificationLink{
				{Label: "查看条目", URL: "https://example.com/media/101"},
				{Label: "仅链接无标签", URL: "http://example.com/history/101"},
			},
			Footer:      "MoviePilot 通知中心",
			ImagePolicy: "PREFER",
		},
		"buttons": [][]domain.ActionButton{
			{
				{Text: "查看详情", URL: "https://example.com/media/101", CallbackData: "secret_cb_1", Style: "PRIMARY"},
				{Text: "重新刮削", CallbackData: "rescrape:101:secret_token", Style: "danger"},
			},
		},
	}

	// 同等价的 map[string]any 输入（模拟经过 JSON 反序列化或手动构造）
	mapPayload := map[string]any{
		"channel":     "telegram",
		"mtype":       "整理入库",
		"notice_type": "  plugin:DemoSync:library_done\t",
		"title":       "入库完成",
		"text":        "《示例电影》已完成整理",
		"image":       "https://image.tmdb.org/t/p/w500/poster.jpg",
		"link":        "https://example.com/media/101",
		"userid":      "10001",
		"username":    "alice",
		"content": map[string]any{
			"title":        "入库完成",
			"subtitle":     "4K Remux 整理成功",
			"summary":      "已同步至媒体库并刷新元数据",
			"footer":       "MoviePilot 通知中心",
			"image_policy": "prefer",
			"secret_extra": "must-not-leak",
			"fields": []any{
				map[string]any{"label": "片名", "value": "示例电影 (2025)", "short": true, "token": "bad"},
				map[string]any{"label": "大小", "value": "18.4 GB", "inline": true},
			},
			"blocks": []any{
				map[string]any{
					"title":     "诊断明细",
					"text":      "路径校验通过\n刮削完成",
					"lines":     []any{"路径校验通过", "刮削完成"},
					"collapsed": true,
					"max_lines": 10,
					"max_chars": 500,
				},
			},
			"links": []any{
				map[string]any{"label": "查看条目", "url": "https://example.com/media/101"},
				map[string]any{"label": "", "url": "http://example.com/history/101"},
			},
		},
		"buttons": []any{
			[]any{
				map[string]any{"text": "查看详情", "url": "https://example.com/media/101", "callback_data": "secret_cb_1", "style": "primary", "token": "bad"},
				map[string]any{"text": "重新刮削", "callback_data": "rescrape:101:secret_token", "style": "DANGER"},
			},
		},
	}

	sdkStructPayload := map[string]any{
		"channel":     "telegram",
		"mtype":       "整理入库",
		"notice_type": "plugin:DemoSync:library_done",
		"title":       "入库完成",
		"text":        "《示例电影》已完成整理",
		"image":       "https://image.tmdb.org/t/p/w500/poster.jpg",
		"link":        "https://example.com/media/101",
		"userid":      "10001",
		"username":    "alice",
		"content": &pluginsdk.NotificationContent{
			Title:    "入库完成",
			Subtitle: "4K Remux 整理成功",
			Summary:  "已同步至媒体库并刷新元数据",
			Fields: []pluginsdk.NotificationField{
				{Label: "片名", Value: "示例电影 (2025)", Short: true},
				{Label: "大小", Value: "18.4 GB", Inline: true},
			},
			Blocks: []pluginsdk.NotificationBlock{
				{
					Title:     "诊断明细",
					Text:      "路径校验通过\n刮削完成",
					Lines:     []string{"路径校验通过", "刮削完成"},
					Collapsed: true,
					MaxLines:  10,
					MaxChars:  500,
				},
			},
			Links: []pluginsdk.NotificationLink{
				{Label: "查看条目", URL: "https://example.com/media/101"},
				{Label: "仅链接无标签", URL: "http://example.com/history/101"},
			},
			Footer:      "MoviePilot 通知中心",
			ImagePolicy: "prefer",
		},
		"buttons": [][]pluginsdk.NoticeMessageButton{
			{
				{Text: "查看详情", URL: "https://example.com/media/101", Style: "primary"},
				{Text: "重新刮削", Style: "danger"},
			},
		},
	}

	for name, tc := range map[string]map[string]any{
		"struct_input":     structPayload,
		"sdk_struct_input": sdkStructPayload,
		"map_input":        mapPayload,
	} {
		t.Run(name, func(t *testing.T) {
			clean, pk := sanitizeEventPayload(pluginsdk.EventNoticeMessage, tc)
			if pk != "入库完成" {
				t.Fatalf("pk=%q, want 入库完成", pk)
			}
			dto, rawJSON := decodeNoticeDTOFromPayload(t, clean)

			// 1. 原有 8 个平铺字段 100% 兼容保留
			if dto.Channel != "telegram" || dto.MType != "整理入库" || dto.Title != "入库完成" ||
				dto.Text != "《示例电影》已完成整理" || dto.Image != "https://image.tmdb.org/t/p/w500/poster.jpg" ||
				dto.Link != "https://example.com/media/101" || dto.UserID != "10001" || dto.Username != "alice" {
				t.Fatalf("8 个兼容字段异常: %+v", dto)
			}
			// 2. notice_type 正确清洗保留
			if dto.NoticeType != "plugin:DemoSync:library_done" {
				t.Fatalf("notice_type=%q, want plugin:DemoSync:library_done", dto.NoticeType)
			}
			// 3. 结构化 content 完整保留且 block 行不重复（幂等）
			if dto.Content == nil {
				t.Fatal("content 不应为 nil")
			}
			if dto.Content.Title != "入库完成" || dto.Content.Subtitle != "4K Remux 整理成功" ||
				dto.Content.Summary != "已同步至媒体库并刷新元数据" || dto.Content.Footer != "MoviePilot 通知中心" ||
				dto.Content.ImagePolicy != "prefer" {
				t.Fatalf("content 基础字段异常: %+v", dto.Content)
			}
			if len(dto.Content.Fields) != 2 || dto.Content.Fields[0].Label != "片名" || !dto.Content.Fields[0].Short || !dto.Content.Fields[1].Inline {
				t.Fatalf("content.fields 异常: %+v", dto.Content.Fields)
			}
			if len(dto.Content.Blocks) != 1 || !dto.Content.Blocks[0].Collapsed ||
				dto.Content.Blocks[0].Text != "路径校验通过\n刮削完成" || len(dto.Content.Blocks[0].Lines) != 2 {
				t.Fatalf("content.blocks 异常（或未保持幂等去重）: %+v", dto.Content.Blocks)
			}
			if len(dto.Content.Links) != 2 || dto.Content.Links[0].URL != "https://example.com/media/101" ||
				dto.Content.Links[1].URL != "http://example.com/history/101" {
				t.Fatalf("content.links 异常: %+v", dto.Content.Links)
			}
			// 4. 安全 buttons 摘要保留且 callback_data / 敏感键完全剥离
			if len(dto.Buttons) != 1 || len(dto.Buttons[0]) != 2 {
				t.Fatalf("buttons 数量异常: %+v", dto.Buttons)
			}
			if dto.Buttons[0][0].Text != "查看详情" || dto.Buttons[0][0].URL != "https://example.com/media/101" || dto.Buttons[0][0].Style != "primary" {
				t.Fatalf("button[0] 异常: %+v", dto.Buttons[0][0])
			}
			if dto.Buttons[0][1].Text != "重新刮削" || dto.Buttons[0][1].URL != "" || dto.Buttons[0][1].Style != "danger" {
				t.Fatalf("button[1] 异常: %+v", dto.Buttons[0][1])
			}
			for _, forbidden := range []string{"callback_data", "secret_cb_1", "secret_token", "secret_extra", "must-not-leak"} {
				if strings.Contains(rawJSON, forbidden) {
					t.Fatalf("清洗后的 notice.message JSON 泄露禁止字段 %q: %s", forbidden, rawJSON)
				}
			}

			// 5. 二次清洗保持完全幂等
			clean2, _ := sanitizeEventPayload(pluginsdk.EventNoticeMessage, clean)
			dto2, _ := decodeNoticeDTOFromPayload(t, clean2)
			if len(dto2.Content.Blocks) != 1 || dto2.Content.Blocks[0].Text != dto.Content.Blocks[0].Text ||
				len(dto2.Content.Blocks[0].Lines) != len(dto.Content.Blocks[0].Lines) {
				t.Fatalf("二次清洗不幂等: first=%+v second=%+v", dto.Content.Blocks, dto2.Content.Blocks)
			}
		})
	}
}

func TestIssue456_SanitizeNoticeMessageMaliciousAndOverflow(t *testing.T) {
	// 构造超量 fields (40 > 32)、blocks (20 > 12)、links (15 > 10 + 恶意 scheme)、buttons (12 行 * 8 个 > 8 行/6 列/24 总数)
	fields := make([]domain.NotificationField, 0, 40)
	for i := 0; i < 40; i++ {
		fields = append(fields, domain.NotificationField{
			Label: fmt.Sprintf("字段%02d-%s", i, strings.Repeat("甲", 80)),
			Value: fmt.Sprintf("值%02d token=supersecret123 %s", i, strings.Repeat("乙", 600)),
		})
	}

	blocks := make([]domain.NotificationBlock, 0, 20)
	manyLines := make([]string, 0, 45)
	for j := 0; j < 45; j++ {
		manyLines = append(manyLines, fmt.Sprintf("第%02d行 passkey=leaked999", j))
	}
	for i := 0; i < 20; i++ {
		blocks = append(blocks, domain.NotificationBlock{
			Title: fmt.Sprintf("块%02d-%s", i, strings.Repeat("丙", 300)),
			Lines: manyLines,
		})
	}

	links := []domain.NotificationLink{
		{Label: "JS攻击", URL: "javascript:alert(1)"},
		{Label: "文件协议", URL: "file:///etc/passwd"},
		{Label: "Data协议", URL: "data:text/html,<script>alert(1)</script>"},
		{Label: "含Userinfo", URL: "https://admin:hunter2@example.com/private"},
		{Label: "含Passkey参数", URL: "https://example.com/dl?passkey=mysecret123"},
		{Label: "含Token参数", URL: "https://example.com/view?token=abc987"},
	}
	for i := 0; i < 15; i++ {
		links = append(links, domain.NotificationLink{
			Label: fmt.Sprintf("合法链接%02d-%s", i, strings.Repeat("丁", 150)),
			URL:   fmt.Sprintf("https://example.com/item/%d", i),
		})
	}

	buttonRows := make([][]domain.ActionButton, 0, 12)
	for r := 0; r < 12; r++ {
		row := make([]domain.ActionButton, 0, 8)
		for c := 0; c < 8; c++ {
			u := fmt.Sprintf("https://example.com/btn/%d/%d", r, c)
			style := "primary"
			if r == 0 && c == 0 {
				u = "javascript:alert(1)"
				style = "evil_css_injection"
			} else if r == 0 && c == 1 {
				u = "file:///etc/hosts"
			} else if r == 0 && c == 2 {
				u = "https://example.com/x?api_key=leak123"
			}
			row = append(row, domain.ActionButton{
				Text:         fmt.Sprintf("按钮%d-%d-%s", r, c, strings.Repeat("戊", 80)),
				URL:          u,
				CallbackData: fmt.Sprintf("internal_cb_%d_%d_secret", r, c),
				Style:        style,
			})
		}
		buttonRows = append(buttonRows, row)
	}

	in := map[string]any{
		"channel":     "telegram",
		"mtype":       "系统",
		"notice_type": strings.Repeat("a", 200) + "\x00\r\n",
		"title":       "安全回归",
		"text":        "正文",
		"content": &domain.NotificationContent{
			Title:       strings.Repeat("标", 300),
			Subtitle:    strings.Repeat("副", 600),
			Summary:     strings.Repeat("摘", 600),
			Fields:      fields,
			Blocks:      blocks,
			Links:       links,
			Footer:      strings.Repeat("脚", 300),
			ImagePolicy: "invalid_policy",
		},
		"buttons":       buttonRows,
		"unknown_field": "should-be-dropped",
		"api_token":     "top-secret-token",
	}

	clean, _ := sanitizeEventPayload(pluginsdk.EventNoticeMessage, in)
	dto, rawJSON := decodeNoticeDTOFromPayload(t, clean)

	if utf8.RuneCountInString(dto.NoticeType) != maxNoticeTypeRunes {
		t.Fatalf("notice_type 应截断至 %d runes，实际=%d", maxNoticeTypeRunes, utf8.RuneCountInString(dto.NoticeType))
	}
	if dto.Content == nil {
		t.Fatal("content 不应为 nil")
	}
	if utf8.RuneCountInString(dto.Content.Title) > noticeContentMaxTitleRunes ||
		utf8.RuneCountInString(dto.Content.Subtitle) > noticeContentMaxSubtitleRunes ||
		utf8.RuneCountInString(dto.Content.Summary) > noticeContentMaxSubtitleRunes ||
		utf8.RuneCountInString(dto.Content.Footer) > noticeContentMaxFooterRunes {
		t.Fatalf("content 文本字段超限未截断")
	}
	if dto.Content.ImagePolicy != pluginsdk.NotificationImagePolicyAuto {
		t.Fatalf("非法 image_policy 应规范化为 auto，实际=%q", dto.Content.ImagePolicy)
	}
	if len(dto.Content.Fields) != noticeContentMaxFields {
		t.Fatalf("fields 应截断至 %d，实际=%d", noticeContentMaxFields, len(dto.Content.Fields))
	}
	if utf8.RuneCountInString(dto.Content.Fields[0].Label) > noticeContentMaxFieldLabelRunes ||
		utf8.RuneCountInString(dto.Content.Fields[0].Value) > noticeContentMaxFieldValueRunes {
		t.Fatalf("field label/value 超限未截断")
	}
	if len(dto.Content.Blocks) != noticeContentMaxBlocks {
		t.Fatalf("blocks 应截断至 %d，实际=%d", noticeContentMaxBlocks, len(dto.Content.Blocks))
	}
	if len(dto.Content.Blocks[0].Lines) > noticeContentMaxBlockLines+1 {
		t.Fatalf("block 行数超限: %d", len(dto.Content.Blocks[0].Lines))
	}
	if len(dto.Content.Links) != noticeContentMaxLinks {
		t.Fatalf("links 应仅保留 %d 条合法链接，实际=%d", noticeContentMaxLinks, len(dto.Content.Links))
	}
	for _, lk := range dto.Content.Links {
		if !strings.HasPrefix(lk.URL, "https://example.com/item/") {
			t.Fatalf("存在非法链接漏过白名单: %+v", lk)
		}
		if utf8.RuneCountInString(lk.Label) > noticeContentMaxLinkLabelRunes {
			t.Fatalf("link label 超限: %d", utf8.RuneCountInString(lk.Label))
		}
	}

	if len(dto.Buttons) > maxNoticeButtonRows {
		t.Fatalf("buttons 行数超限: %d", len(dto.Buttons))
	}
	totalBtns := 0
	for _, row := range dto.Buttons {
		if len(row) > maxNoticeButtonsPerRow {
			t.Fatalf("buttons 单行数量超限: %d", len(row))
		}
		for _, btn := range row {
			totalBtns++
			if utf8.RuneCountInString(btn.Text) > maxNoticeButtonTextRunes {
				t.Fatalf("button text 超限: %d", utf8.RuneCountInString(btn.Text))
			}
		}
	}
	if totalBtns != maxNoticeButtonsTotal {
		t.Fatalf("buttons 总数应限制为 %d，实际=%d", maxNoticeButtonsTotal, totalBtns)
	}
	// 验证恶意 button URL 与非法 style 均被剥离
	if dto.Buttons[0][0].URL != "" || dto.Buttons[0][0].Style != "" {
		t.Fatalf("恶意按钮 URL 与 style 必须被剥离: %+v", dto.Buttons[0][0])
	}
	if dto.Buttons[0][1].URL != "" || dto.Buttons[0][2].URL != "" {
		t.Fatalf("file:// 与含凭据 query 的按钮 URL 必须被剥离: %+v %+v", dto.Buttons[0][1], dto.Buttons[0][2])
	}

	for _, leaked := range []string{
		"javascript:", "file://", "data:text/html", "hunter2", "mysecret123",
		"abc987", "supersecret123", "leaked999", "leak123", "callback_data",
		"internal_cb_", "unknown_field", "top-secret-token", "evil_css_injection",
	} {
		if strings.Contains(rawJSON, leaked) {
			t.Fatalf("清洗结果包含未拦截的敏感/恶意片段 %q: %s", leaked, rawJSON)
		}
	}

	// 验证含敏感凭据的 notice_type 会被直接拦截为空
	cleanSecretType, _ := sanitizeEventPayload(pluginsdk.EventNoticeMessage, map[string]any{
		"title":       "测试",
		"notice_type": "plugin:foo:token=abc123",
	})
	if _, exists := cleanSecretType["notice_type"]; exists {
		t.Fatalf("含凭据模式的 notice_type 应被拦截省略，实际=%v", cleanSecretType["notice_type"])
	}
}

func TestIssue456_SanitizeNoticeMessageOmitEmptyAndContentOnlyConvert(t *testing.T) {
	// 1. 空结构化内容、全非法链接、空按钮、空白 notice_type 均应省略输出（兼容旧消费者）
	clean, _ := sanitizeEventPayload(pluginsdk.EventNoticeMessage, map[string]any{
		"channel":     "wechat",
		"mtype":       "订阅",
		"notice_type": " \r\n\t ",
		"title":       "新增订阅",
		"text":        "示例剧集已加入订阅",
		"content": &domain.NotificationContent{
			Title: "   ",
			Links: []domain.NotificationLink{
				{Label: "非法", URL: "javascript:void(0)"},
			},
		},
		"buttons": [][]domain.ActionButton{
			{{Text: "   ", URL: "https://example.com/ignored", CallbackData: "cb"}},
		},
	})
	for _, omitted := range []string{"notice_type", "content", "buttons"} {
		if _, exists := clean[omitted]; exists {
			t.Fatalf("清洗后为空的字段 %q 应省略，实际=%+v", omitted, clean)
		}
	}

	// 2. convertDomainEvent 对仅含结构化 content（无平铺 title/text）的 notice.message 事件应正常放行，且主键值回退到 content.title
	mgr := newBatchH08Manager(t, nil)
	ev, ok := mgr.convertDomainEvent(domain.Event{
		ID:   "ev-content-only",
		Type: domain.EventNoticeMessage,
		Payload: map[string]any{
			"channel":     "telegram",
			"notice_type": "plugin:Digest:daily",
			"content": &domain.NotificationContent{
				Title:   "每日摘要",
				Summary: "今日新增 5 部影片",
			},
		},
	})
	if !ok {
		t.Fatal("仅带有效结构化 content 的 notice.message 事件不应被 convertDomainEvent 丢弃")
	}
	if ev.PrimaryKey != "每日摘要" {
		t.Fatalf("PrimaryKey=%q, want 每日摘要", ev.PrimaryKey)
	}
	dto, _ := decodeNoticeDTOFromPayload(t, ev.Payload)
	if dto.Content == nil || dto.Content.Title != "每日摘要" || dto.NoticeType != "plugin:Digest:daily" {
		t.Fatalf("纯 content 事件转换结果异常: %+v", dto)
	}

	// 3. title/text/content 全空事件仍被拒绝
	if _, ok := mgr.convertDomainEvent(domain.Event{
		ID:      "ev-empty",
		Type:    domain.EventNoticeMessage,
		Payload: map[string]any{"channel": "telegram", "notice_type": "plugin:Digest:empty"},
	}); ok {
		t.Fatal("title/text/content 均为空的 notice.message 事件应被丢弃")
	}
}

func TestIssue456_NoticeMessageRetainsNotifyReadPermissionGate(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)
	bus := eventbus.New(4)
	defer bus.Close()
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	allowedCh := make(chan pluginsdk.PluginEvent, 2)
	deniedCh := make(chan pluginsdk.PluginEvent, 2)

	makeReceiver := func(token string, ch chan pluginsdk.PluginEvent) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			ch <- pev
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
	}

	srvAllowed := makeReceiver("tok-allowed", allowedCh)
	defer srvAllowed.Close()
	srvDenied := makeReceiver("tok-denied", deniedCh)
	defer srvDenied.Close()

	mpAllowed := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "NoticeForwarderAllowed",
			Name:        "Allowed Forwarder",
			Version:     "1.0.0",
			Events:      []string{pluginsdk.EventNoticeMessage},
			Permissions: []string{pluginsdk.PermNotifyRead},
		},
		grants:  &PluginGrantRecord{Granted: []string{pluginsdk.PermNotifyRead}},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(srvAllowed, "tok-allowed"),
	}
	chA, cancelA, doneA := mgr.startPluginEventWorker(mpAllowed)
	mpAllowed.eventCh, mpAllowed.eventCancel, mpAllowed.eventDone = chA, cancelA, doneA
	defer func() {
		cancelA()
		<-doneA
	}()

	mpDenied := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "NoticeForwarderDenied",
			Name:    "Denied Forwarder",
			Version: "1.0.0",
			Events:  []string{pluginsdk.EventNoticeMessage},
		},
		grants:  &PluginGrantRecord{Granted: []string{}},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(srvDenied, "tok-denied"),
	}
	chD, cancelD, doneD := mgr.startPluginEventWorker(mpDenied)
	mpDenied.eventCh, mpDenied.eventCancel, mpDenied.eventDone = chD, cancelD, doneD
	defer func() {
		cancelD()
		<-doneD
	}()

	mgr.mu.Lock()
	mgr.plugins[mpAllowed.manifest.ID] = mpAllowed
	mgr.plugins[mpDenied.manifest.ID] = mpDenied
	mgr.mu.Unlock()

	bus.Publish(context.Background(), domain.EventNoticeMessage, map[string]any{
		"channel":     "telegram",
		"mtype":       "插件",
		"notice_type": "plugin:Demo:custom_alert",
		"title":       "结构化告警",
		"text":        "基础文案",
		"content": &domain.NotificationContent{
			Title:  "结构化告警",
			Fields: []domain.NotificationField{{Label: "状态", Value: "正常", Short: true}},
		},
		"buttons": [][]domain.ActionButton{
			{{Text: "详情", URL: "https://example.com/alert/1", CallbackData: "cb_secret"}},
		},
	})

	select {
	case got := <-allowedCh:
		dto, rawJSON := decodeNoticeDTOFromPayload(t, got.Payload)
		if dto.NoticeType != "plugin:Demo:custom_alert" || dto.Content == nil || len(dto.Content.Fields) != 1 ||
			len(dto.Buttons) != 1 || dto.Buttons[0][0].URL != "https://example.com/alert/1" {
			t.Fatalf("获授 notify:read 的插件收到异常载荷: %+v", dto)
		}
		if strings.Contains(rawJSON, "cb_secret") {
			t.Fatalf("回调数据泄露: %s", rawJSON)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待获授 notify:read 权限插件接收 notice.message 超时")
	}

	select {
	case leaked := <-deniedCh:
		t.Fatalf("未获授 notify:read 权限的插件不应收到 notice.message: %+v", leaked)
	case <-time.After(150 * time.Millisecond):
	}
}
