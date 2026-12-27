package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue456_OnDispatchPublishesStructuredNoticeEvent(t *testing.T) {
	bus := eventbus.New(8)
	defer bus.Close()

	received := make(chan domain.Event, 4)
	unsub := bus.Subscribe(domain.EventNoticeMessage, func(_ context.Context, ev domain.Event) {
		received <- ev
	})
	defer unsub()

	disp := notify.NewDispatcher(notify.QueueOptions{Capacity: 16})
	defer func() { _ = disp.Close(context.Background()) }()
	disp.SetGlobalScopes(map[string]notify.NotificationScope{
		"整理入库": notify.NotificationScopeAll,
		"插件":   notify.NotificationScopeAll,
	})
	disp.SetOnDispatch(func(msg domain.NotificationMessage) {
		bus.Publish(context.Background(), domain.EventNoticeMessage, buildNoticeMessageEventPayload(msg))
	})

	t.Run("structured_content_notice_type_and_safe_buttons", func(t *testing.T) {
		disp.EmitDispatch(domain.NotificationMessage{
			Channel:    "wechat",
			MType:      "整理入库",
			NoticeType: "plugin:DemoForwarder:organize_done",
			Title:      "整理完成",
			Text:       "共入库 2 部影片",
			Image:      "https://image.tmdb.org/t/p/w500/poster.jpg",
			Link:       "https://example.com/media/42",
			UserID:     "u-42",
			Username:   "alice",
			Content: &domain.NotificationContent{
				Title:    "整理完成",
				Subtitle: "媒体库自动整理",
				Summary:  "全部成功",
				Fields: []domain.NotificationField{
					{Label: "介质", Value: "4K HDR", Short: true},
				},
				Blocks: []domain.NotificationBlock{
					{Title: "清单", Lines: []string{"影片A", "影片B"}, Collapsed: true},
				},
				Links: []domain.NotificationLink{
					{Label: "合法外链", URL: "https://example.com/media/42"},
					{Label: "恶意协议", URL: "javascript:alert(1)"},
				},
				Footer:      "Demo Footer",
				ImagePolicy: "prefer",
			},
			Buttons: [][]domain.ActionButton{
				{
					{Text: "打开详情", URL: "https://example.com/media/42", CallbackData: "internal_secret_cb", Style: "primary"},
					{Text: "重试", CallbackData: "retry:42:secret", Style: "danger"},
					{Text: "恶意按钮", URL: "file:///etc/passwd", Style: "invalid"},
				},
			},
		})

		select {
		case ev := <-received:
			payloadMap, ok := ev.Payload.(map[string]any)
			if !ok {
				t.Fatalf("事件载荷应为 map[string]any，实际=%T", ev.Payload)
			}
			raw, err := json.Marshal(payloadMap)
			if err != nil {
				t.Fatalf("marshal event payload: %v", err)
			}
			if strings.Contains(string(raw), "internal_secret_cb") || strings.Contains(string(raw), "javascript:") || strings.Contains(string(raw), "file:///") {
				t.Fatalf("SetOnDispatch 发布阶段泄露了敏感回调或危险协议: %s", string(raw))
			}

			var dto pluginsdk.NoticeMessageEventData
			if err := json.Unmarshal(raw, &dto); err != nil {
				t.Fatalf("unmarshal NoticeMessageEventData: %v", err)
			}
			if dto.Channel != "wechat" || dto.MType != "整理入库" || dto.NoticeType != "plugin:DemoForwarder:organize_done" ||
				dto.Title != "整理完成" || dto.Text != "共入库 2 部影片" || dto.Image != "https://image.tmdb.org/t/p/w500/poster.jpg" ||
				dto.Link != "https://example.com/media/42" || dto.UserID != "u-42" || dto.Username != "alice" {
				t.Fatalf("兼容字段或 notice_type 不匹配: %+v", dto)
			}
			if dto.Content == nil || dto.Content.Title != "整理完成" || dto.Content.Footer != "Demo Footer" ||
				dto.Content.ImagePolicy != "prefer" || len(dto.Content.Fields) != 1 || len(dto.Content.Blocks) != 1 ||
				len(dto.Content.Links) != 1 || dto.Content.Links[0].URL != "https://example.com/media/42" {
				t.Fatalf("结构化 content 不匹配: %+v", dto.Content)
			}
			if len(dto.Buttons) != 1 || len(dto.Buttons[0]) != 3 ||
				dto.Buttons[0][0].URL != "https://example.com/media/42" || dto.Buttons[0][0].Style != "primary" ||
				dto.Buttons[0][1].Text != "重试" || dto.Buttons[0][1].URL != "" || dto.Buttons[0][1].Style != "danger" ||
				dto.Buttons[0][2].URL != "" || dto.Buttons[0][2].Style != "" {
				t.Fatalf("安全 buttons 摘要异常: %+v", dto.Buttons)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("等待 SetOnDispatch 发布 notice.message 超时")
		}
	})

	t.Run("content_only_backfills_flat_fields_and_respects_omit_image", func(t *testing.T) {
		disp.EmitDispatch(domain.NotificationMessage{
			MType: "插件",
			Image: "https://image.tmdb.org/t/p/w500/should-omit.jpg",
			Content: &domain.NotificationContent{
				Title:       "仅结构化标题",
				Summary:     "仅结构化正文回退",
				Links:       []domain.NotificationLink{{Label: "首页", URL: "https://example.com/home"}},
				ImagePolicy: "omit",
			},
		})

		select {
		case ev := <-received:
			raw, err := json.Marshal(ev.Payload)
			if err != nil {
				t.Fatalf("marshal event payload: %v", err)
			}
			var dto pluginsdk.NoticeMessageEventData
			if err := json.Unmarshal(raw, &dto); err != nil {
				t.Fatalf("unmarshal NoticeMessageEventData: %v", err)
			}
			if dto.Title != "仅结构化标题" || !strings.Contains(dto.Text, "仅结构化正文回退") ||
				dto.Link != "https://example.com/home" || dto.Image != "" {
				t.Fatalf("结构化内容无损回退或 omit 图片策略未生效: %+v", dto)
			}
			if dto.Content == nil || dto.Content.ImagePolicy != "omit" {
				t.Fatalf("content.image_policy 应保留 omit: %+v", dto.Content)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("等待仅结构化 notice.message 超时")
		}
	})

	t.Run("legacy_plain_message_omits_optional_structured_keys", func(t *testing.T) {
		disp.EmitDispatch(domain.NotificationMessage{
			MType: "整理入库",
			Title: "纯文本通知",
			Text:  "无结构化内容",
		})

		select {
		case ev := <-received:
			payloadMap, ok := ev.Payload.(map[string]any)
			if !ok {
				t.Fatalf("事件载荷类型异常: %T", ev.Payload)
			}
			for _, omitted := range []string{"notice_type", "content", "buttons"} {
				if _, exists := payloadMap[omitted]; exists {
					t.Fatalf("纯文本通知不应写入空字段 %q: %+v", omitted, payloadMap)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatal("等待纯文本 notice.message 超时")
		}
	})
}
