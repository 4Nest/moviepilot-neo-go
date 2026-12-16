package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

func TestTelegramPollingController_LifecycleAndHotReload(t *testing.T) {
	var (
		deleteWebhookCount atomic.Int32
		setMyCommandsCount atomic.Int32
		getUpdatesCount    atomic.Int32
		receivedMsg        atomic.Int32
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "deleteWebhook":
			deleteWebhookCount.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "setMyCommands":
			setMyCommandsCount.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "getUpdates":
			n := getUpdatesCount.Add(1)
			if n == 1 {
				resp, _ := json.Marshal(map[string]any{
					"ok": true,
					"result": []map[string]any{
						{
							"update_id": 501,
							"message": map[string]any{
								"message_id": 1,
								"chat":       map[string]any{"id": 12345, "type": "private"},
								"from":       map[string]any{"id": 12345, "username": "admin"},
								"text":       "/version",
							},
						},
					},
				})
				_, _ = w.Write(resp)
				return
			}
			// 阻塞等待请求取消，验证优雅停止
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
				_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
			}
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tgSrv.Close()

	handler := &notify.TelegramInteractionHandler{
		OnTextMessage: func(_ context.Context, msg *notify.TelegramMessage) error {
			if msg != nil && msg.Text == "/version" {
				receivedMsg.Add(1)
			}
			return nil
		},
	}

	ctrl := newTelegramPollingController(handler, nil, false)
	defer ctrl.Stop()

	cli1 := notify.NewTelegramClient(notify.TelegramConfig{
		Name:           "tg1",
		BotToken:       "111:AAA",
		DefaultChatID:  "12345",
		APIBaseURL:     tgSrv.URL,
		PollTimeoutSec: 1,
		HTTPClient:     tgSrv.Client(),
	})
	ctrl.Sync(cli1)

	deadline := time.Now().Add(3 * time.Second)
	for receivedMsg.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if deleteWebhookCount.Load() == 0 {
		t.Fatal("启动长轮询前应自动清理残留 webhook")
	}
	if setMyCommandsCount.Load() == 0 {
		t.Fatal("启动长轮询时应自动调用 setMyCommands 注册命令菜单")
	}
	if receivedMsg.Load() != 1 {
		t.Fatalf("期望收到并处理 1 条 /version 消息，实际=%d", receivedMsg.Load())
	}

	// 热切换至配置了 WebhookSecret（禁用轮询）的客户端应优雅停止长轮询
	cli2 := notify.NewTelegramClient(notify.TelegramConfig{
		Name:           "tg2",
		BotToken:       "222:BBB",
		DefaultChatID:  "12345",
		WebhookSecret:  "secret-token",
		DisablePolling: true,
		APIBaseURL:     tgSrv.URL,
		HTTPClient:     tgSrv.Client(),
	})
	ctrl.Sync(cli2)
	ctrl.Stop()
}
