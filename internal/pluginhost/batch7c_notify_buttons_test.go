package pluginhost

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type captureNotifySender struct {
	sentMsg   domain.NotificationMessage
	editedMsg domain.NotificationMessage
}

func (c *captureNotifySender) Send(_ context.Context, msg domain.NotificationMessage) (string, error) {
	c.sentMsg = msg
	return "msg-7c", nil
}

func (c *captureNotifySender) Edit(_ context.Context, msg domain.NotificationMessage) error {
	c.editedMsg = msg
	return nil
}

// H10-R28-05: DomainNotifyAdapter 在 SendMessage / EditMessage 中应拦截超 64 字节 callback_data 按钮并提示，保障正文必达。
func TestBatch7C_R28_05_DomainNotifyAdapterFiltersOversizedCallbackData(t *testing.T) {
	sender := &captureNotifySender{}
	adapter := DomainNotifyAdapter{Sender: sender}

	longCB := "[PLUGIN]ApproveBot|approve_request:" + strings.Repeat("x", 60)
	resp, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Title: "插件审批",
		Text:  "正文内容",
		Buttons: [][]pluginsdk.NotifyButton{{
			{Text: "非法超长按钮", CallbackData: longCB},
			{Text: "超长但带URL", CallbackData: longCB, URL: "https://example.com/ok"},
			{Text: "合法按钮", CallbackData: "req:ok:1"},
		}},
	})
	if err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}
	if !resp.Success || resp.MessageID != "msg-7c" {
		t.Fatalf("expected successful send response, got %+v", resp)
	}
	if !strings.Contains(resp.Message, "64") {
		t.Fatalf("expected response message to mention 64-byte callback_data interception, got %q", resp.Message)
	}
	if len(sender.sentMsg.Buttons) != 1 || len(sender.sentMsg.Buttons[0]) != 2 {
		t.Fatalf("expected 2 surviving buttons (URL fallback + valid callback), got %+v", sender.sentMsg.Buttons)
	}
	if sender.sentMsg.Buttons[0][0].CallbackData != "" || sender.sentMsg.Buttons[0][0].URL != "https://example.com/ok" {
		t.Fatalf("expected oversized callback cleared while keeping URL, got %+v", sender.sentMsg.Buttons[0][0])
	}
	if sender.sentMsg.Buttons[0][1].CallbackData != "req:ok:1" {
		t.Fatalf("expected valid callback preserved, got %+v", sender.sentMsg.Buttons[0][1])
	}

	if err := adapter.EditMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MessageID: "msg-7c",
		Title:     "更新",
		Text:      "已处理",
		Buttons: [][]pluginsdk.NotifyButton{{
			{Text: "非法超长按钮", CallbackData: longCB},
		}},
	}); err != nil {
		t.Fatalf("EditMessage failed: %v", err)
	}
	if len(sender.editedMsg.Buttons) != 0 {
		t.Fatalf("expected oversized callback button stripped on EditMessage, got %+v", sender.editedMsg.Buttons)
	}
}
