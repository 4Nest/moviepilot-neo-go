package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue617_TelegramClientSendAndEditPrioritizesExplicitChatID(t *testing.T) {
	type capturedCall struct {
		Method string
		ChatID string
	}
	var (
		mu    sync.Mutex
		calls []capturedCall
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		method := strings.TrimPrefix(r.URL.Path, "/bot123456:TEST_TOKEN/")
		mu.Lock()
		calls = append(calls, capturedCall{
			Method: method,
			ChatID: strings.TrimSpace(toStringAny(body["chat_id"])),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":617}}`))
	}))
	defer tgSrv.Close()

	reset := func() {
		mu.Lock()
		calls = nil
		mu.Unlock()
	}

	tgCli := NewTelegramClient(TelegramConfig{
		Name:          "tg-main",
		BotToken:      "123456:TEST_TOKEN",
		DefaultChatID: "-100888000",
		AdminUserIDs:  []string{"10001"},
		APIBaseURL:    tgSrv.URL,
		HTTPClient:    tgSrv.Client(),
	})

	ctx := context.Background()

	// 1. ChatID 与 UserID 同时非空时，Send 优先使用 ChatID
	if _, err := tgCli.Send(ctx, domain.NotificationMessage{
		Title:      "群聊回执",
		Text:       "回到原群",
		UserID:     "10001",
		ChatID:     "-100200",
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("Send 失败: %v", err)
	}
	if len(calls) != 1 || calls[0].ChatID != "-100200" {
		t.Fatalf("ChatID 非空时应优先发送到群 -100200，实际 calls=%+v", calls)
	}
	reset()

	// 2. ChatID 与 UserID 同时非空时，Edit 同样优先使用 ChatID
	if err := tgCli.Edit(ctx, domain.NotificationMessage{
		Title:      "原地编辑",
		Text:       "已更新",
		UserID:     "10001",
		ChatID:     "-100200",
		MessageID:  "617",
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("Edit 失败: %v", err)
	}
	if len(calls) != 1 || calls[0].ChatID != "-100200" {
		t.Fatalf("Edit 在 ChatID 非空时应优先定位群 -100200，实际 calls=%+v", calls)
	}
	reset()

	// 3. 无 ChatID 时，保持原有 UserID 优先、其次回退 DefaultChatID 行为
	if _, err := tgCli.Send(ctx, domain.NotificationMessage{
		Title:      "仅 UserID",
		Text:       "发往私聊",
		UserID:     "10001",
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("Send (UserID) 失败: %v", err)
	}
	if len(calls) != 1 || calls[0].ChatID != "10001" {
		t.Fatalf("无 ChatID 时应使用 UserID=10001，实际 calls=%+v", calls)
	}
	reset()

	if _, err := tgCli.Send(ctx, domain.NotificationMessage{
		Title:      "默认会话",
		Text:       "回退默认频道",
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("Send (default) 失败: %v", err)
	}
	if len(calls) != 1 || calls[0].ChatID != "-100888000" {
		t.Fatalf("ChatID 与 UserID 均空时应回退 DefaultChatID=-100888000，实际 calls=%+v", calls)
	}
	reset()

	// 4. AdminOnly=true 时必须忽略 ChatID，严格仅允许正整数私聊 UserID
	if _, err := tgCli.Send(ctx, domain.NotificationMessage{
		Title:      "仅管理员私聊",
		Text:       "忽略群 ChatID",
		UserID:     "10001",
		ChatID:     "-100200",
		AdminOnly:  true,
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("AdminOnly Send 失败: %v", err)
	}
	if len(calls) != 1 || calls[0].ChatID != "10001" {
		t.Fatalf("AdminOnly=true 时必须忽略 ChatID 仅发私聊 10001，实际 calls=%+v", calls)
	}
	reset()

	if _, err := tgCli.Send(ctx, domain.NotificationMessage{
		Title:      "非法 AdminOnly",
		Text:       "无有效私聊 ID",
		UserID:     "-100200",
		ChatID:     "-100200",
		AdminOnly:  true,
		ForcePlain: true,
	}); err == nil {
		t.Fatal("AdminOnly=true 且 UserID 非正整数时必须 Fail-Closed 报错")
	}
	if len(calls) != 0 {
		t.Fatalf("AdminOnly Fail-Closed 不应发出任何请求，实际 calls=%+v", calls)
	}
}

func TestIssue617_DispatcherAdminScopeClearsUnauthorizedChatIDAndAllowsAuthorizedCommandReply(t *testing.T) {
	// 验证 CommandReply 不可由外部 JSON 反序列化伪造
	var decoded domain.NotificationMessage
	if err := json.Unmarshal([]byte(`{"channel":"telegram","chat_id":"-100200","command_reply":true,"CommandReply":true}`), &decoded); err != nil {
		t.Fatalf("Unmarshal 失败: %v", err)
	}
	if decoded.CommandReply {
		t.Fatal("NotificationMessage.CommandReply 必须标注 json:\"-\" 防止外部 JSON 伪造")
	}

	var (
		mu          sync.Mutex
		tgChats     []string
		webhookHits int
		observed    []domain.NotificationMessage
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		tgChats = append(tgChats, strings.TrimSpace(toStringAny(body["chat_id"])))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":700}}`))
	}))
	defer tgSrv.Close()

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		webhookHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	reset := func() {
		mu.Lock()
		tgChats = nil
		webhookHits = 0
		observed = nil
		mu.Unlock()
	}

	disp := NewDispatcher(QueueOptions{
		Capacity:       16,
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
		DrainTimeout:   time.Second,
		OnDispatch: func(msg domain.NotificationMessage) {
			mu.Lock()
			observed = append(observed, msg)
			mu.Unlock()
		},
	})
	tgCli := NewTelegramClient(TelegramConfig{
		Name:          "tg-main",
		BotToken:      "123456:TEST_TOKEN",
		DefaultChatID: "-100999",
		AdminUserIDs:  []string{"10001"},
		APIBaseURL:    tgSrv.URL,
		HTTPClient:    tgSrv.Client(),
	})
	whCli := NewAppPushClient(AppPushConfig{
		Name:                "wh-main",
		Provider:            AppPushProviderWebhook,
		ServerURL:           webhookSrv.URL,
		AllowPrivateNetwork: true,
		HTTPClient:          webhookSrv.Client(),
	})
	disp.ReplaceAllWithScopes(
		[]ChannelRegistration{
			{Driver: tgCli, Type: "telegram"},
			{Driver: whCli, Type: "webhook"},
		},
		DefaultGlobalNotificationScopes(),
	)

	ctx := context.Background()

	// 1. 未授权消息（CommandReply=false）携带超管 UserID + 群 ChatID：
	//    必须清空 ChatID 并仅发往超管私聊 10001，绝不泄露给群 -100200，且不触发 OnDispatch。
	_, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel:    "telegram",
		MType:      "插件",
		Title:      "未授权主动推送",
		Text:       "不应进入群聊",
		UserID:     "10001",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if err != nil || delivered != 1 {
		t.Fatalf("超管未授权推送应定向私聊送达 1 次，实际 delivered=%d err=%v", delivered, err)
	}
	if len(tgChats) != 1 || tgChats[0] != "10001" {
		t.Fatalf("未授权消息绝不能使用 ChatID=-100200，必须仅发私聊 10001，实际 tgChats=%v", tgChats)
	}
	if len(observed) != 0 {
		t.Fatalf("admin 范围消息不应触发 OnDispatch，实际 observed=%d", len(observed))
	}
	reset()

	// 2. 已授权命令回复（CommandReply=true）携带非超管 UserID + 群 ChatID：
	//    在默认 admin 范围下应精准发往群 -100200，跳过不支持定向的 webhook，且不触发 OnDispatch。
	_, delivered, err = disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel:      "",
		MType:        "插件",
		Title:        "群聊命令回执",
		Text:         "回到原群",
		UserID:       "20002",
		ChatID:       "-100200",
		CommandReply: true,
		ForcePlain:   true,
	})
	if err != nil || delivered != 1 {
		t.Fatalf("已授权命令回执应送达 1 个支持会话定向的渠道，实际 delivered=%d err=%v", delivered, err)
	}
	if len(tgChats) != 1 || tgChats[0] != "-100200" {
		t.Fatalf("已授权命令回执应投递至群 -100200，实际 tgChats=%v", tgChats)
	}
	if webhookHits != 0 {
		t.Fatalf("不支持会话定向的 webhook 公共推送必须 Fail-Closed 跳过，实际 hits=%d", webhookHits)
	}
	if len(observed) != 0 {
		t.Fatalf("命令回执严禁触发 OnDispatch 外部转发广播，实际 observed=%d", len(observed))
	}
	reset()

	// 3. 即便将「插件」全局设为 all，CommandReply=true 也严禁触发 OnDispatch 广播循环
	scopesAll := DefaultGlobalNotificationScopes()
	scopesAll["插件"] = NotificationScopeAll
	disp.SetGlobalScopes(scopesAll)
	_, delivered, err = disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel:      "telegram",
		MType:        "插件",
		Title:        "all 模式命令回执",
		Text:         "不触发外部转发",
		UserID:       "20002",
		ChatID:       "-100200",
		CommandReply: true,
		ForcePlain:   true,
	})
	if err != nil || delivered != 1 || len(tgChats) != 1 || tgChats[0] != "-100200" {
		t.Fatalf("all 模式下命令回执应直投 -100200，实际 delivered=%d err=%v tgChats=%v", delivered, err, tgChats)
	}
	if len(observed) != 0 {
		t.Fatalf("all 模式下 CommandReply 仍严禁触发 OnDispatch，实际 observed=%d", len(observed))
	}
	reset()

	// 4. 异步 Enqueue 路径同样支持 CommandReply 且不触发 OnDispatch
	disp.SetGlobalScopes(DefaultGlobalNotificationScopes())
	disp.Start(ctx)
	if err := disp.Enqueue(domain.NotificationMessage{
		Channel:      "telegram",
		MType:        "插件",
		Title:        "异步命令回执",
		Text:         "异步回到原群",
		UserID:       "20002",
		ChatID:       "-100200",
		CommandReply: true,
		ForcePlain:   true,
	}); err != nil {
		t.Fatalf("Enqueue 失败: %v", err)
	}
	if err := disp.Close(ctx); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if len(tgChats) != 1 || tgChats[0] != "-100200" {
		t.Fatalf("Enqueue 路径命令回执应投递至群 -100200，实际 tgChats=%v", tgChats)
	}
	if len(observed) != 0 {
		t.Fatalf("Enqueue 路径命令回执严禁触发 OnDispatch，实际 observed=%d", len(observed))
	}
}
