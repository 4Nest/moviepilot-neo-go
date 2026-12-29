package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestIssue571_MessageAdminOnlyOverridesAllScopeAndFailClosed(t *testing.T) {
	type tgReq struct {
		ChatID string
		Text   string
	}
	var (
		mu          sync.Mutex
		tgReqs      []tgReq
		wecomUsers  []string
		webhookHits int
		observed    []domain.NotificationMessage
		logBuf      syncLogBuffer
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		tgReqs = append(tgReqs, tgReq{
			ChatID: strings.TrimSpace(toStringAny(body["chat_id"])),
			Text:   strings.TrimSpace(toStringAny(body["text"])),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":571}}`))
	}))
	defer tgSrv.Close()

	wecomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/cgi-bin/gettoken") {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok571","expires_in":7200}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		wecomUsers = append(wecomUsers, strings.TrimSpace(toStringAny(body["touser"])))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"wc-571"}`))
	}))
	defer wecomSrv.Close()

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		webhookHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"wh-571"}`))
	}))
	defer webhookSrv.Close()

	resetCaptures := func() {
		mu.Lock()
		tgReqs = nil
		wecomUsers = nil
		webhookHits = 0
		observed = nil
		mu.Unlock()
	}

	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	disp := NewDispatcher(QueueOptions{
		Capacity:       32,
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
		DrainTimeout:   time.Second,
		Logger:         logger,
		OnDispatch: func(msg domain.NotificationMessage) {
			mu.Lock()
			observed = append(observed, msg)
			mu.Unlock()
		},
	})

	const publicChannelID = "-100999888777"
	tgCli := NewTelegramClient(TelegramConfig{
		Name:               "tg-main",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      publicChannelID,
		AdminUserIDs:       []string{"10001", "-100222333", "@public_group"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
		Logger:             logger,
	})
	wecomCli := NewWeComClient(WeComConfig{
		Name:          "wecom-main",
		CorpID:        "corp-571",
		AppSecret:     "sec-571",
		AgentID:       1000001,
		ProxyURL:      wecomSrv.URL,
		DefaultToUser: "@all",
		AdminUserIDs:  []string{"@all", "wx_admin_1"},
		HTTPClient:    wecomSrv.Client(),
	})
	webhookCli := NewAppPushClient(AppPushConfig{
		Name:                "webhook-public",
		Provider:            AppPushProviderWebhook,
		ServerURL:           webhookSrv.URL,
		AllowPrivateNetwork: true,
		HTTPClient:          webhookSrv.Client(),
	})

	// 默认全局配置：整理入库=all；三个渠道均勾选了整理入库
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: tgCli, Type: "telegram", Switches: []string{"整理入库", "资源下载"}},
		{Driver: wecomCli, Type: "wechat", Switches: []string{"整理入库"}},
		{Driver: webhookCli, Type: "webhook", Switches: []string{"整理入库"}},
	}, DefaultGlobalNotificationScopes())
	disp.SetAdminRecipientsResolver(func(context.Context) AdminRecipients {
		return AdminRecipients{
			TelegramUserIDs: []string{"10001", "10002", "-100555"},
			WeComUserIDs:    []string{"wx_admin_2", "@all"},
		}
	})
	disp.Start(context.Background())
	defer func() { _ = disp.Close(context.Background()) }()

	// 1. 整理成功（MType="整理入库", AdminOnly=false）：整理入库=all 时照常发往公开频道、企微 @all、Webhook 及 OnDispatch
	_, delSuccess, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "整理入库",
		Title: "🎬 入库完成：测试电影 (2026)",
		Text:  "已入库",
	})
	if err != nil || delSuccess != 3 {
		t.Fatalf("整理成功通知期望投递 3 渠道，实际 delivered=%d err=%v", delSuccess, err)
	}
	mu.Lock()
	if len(tgReqs) != 1 || tgReqs[0].ChatID != publicChannelID {
		t.Fatalf("整理成功通知应发往公开频道 %s，实际=%+v", publicChannelID, tgReqs)
	}
	if !reflect.DeepEqual(wecomUsers, []string{"@all"}) || webhookHits != 1 || len(observed) != 1 {
		t.Fatalf("整理成功通知全员通道异常: wecom=%v webhook=%d observed=%d", wecomUsers, webhookHits, len(observed))
	}
	mu.Unlock()
	resetCaptures()

	// 2. 整理失败（MType="整理入库", AdminOnly=true）同步 SendWithStats：
	//    即使 整理入库=all，也必须仅投递 TELEGRAM_ADMINS(10001,10002) 与企微管理员(wx_admin_1,wx_admin_2)，
	//    绝不落入公开频道 -100999888777、绝不走 @all、Webhook 必须跳过、严禁触发 OnDispatch
	failMsg := domain.NotificationMessage{
		MType:     "整理入库",
		Title:     "⚠️ 整理失败：测试剧集 S01E01",
		Text:      "原因：115 接口触发限流或风控冷却中",
		AdminOnly: true,
		Buttons: [][]domain.ActionButton{
			{{Text: "🔄 重试整理", CallbackData: "tg_retry:571"}},
		},
	}
	_, delFailSync, err := disp.SendWithStats(context.Background(), failMsg)
	if err != nil || delFailSync != 4 {
		t.Fatalf("同步 AdminOnly 失败通知期望 TG(2)+WeCom(2)=4 次管理员定向投递，实际 delivered=%d err=%v", delFailSync, err)
	}
	mu.Lock()
	gotTGChats := make([]string, 0, len(tgReqs))
	for _, r := range tgReqs {
		gotTGChats = append(gotTGChats, r.ChatID)
	}
	gotWC := append([]string(nil), wecomUsers...)
	gotWH := webhookHits
	gotObs := len(observed)
	mu.Unlock()
	if !reflect.DeepEqual(gotTGChats, []string{"10001", "10002"}) {
		t.Fatalf("同步 AdminOnly 仅应投递管理员私聊 [10001 10002]，绝不能泄露公开频道，实际=%v", gotTGChats)
	}
	if !reflect.DeepEqual(gotWC, []string{"wx_admin_1", "wx_admin_2"}) {
		t.Fatalf("同步 AdminOnly 企微仅应投递管理员，实际=%v", gotWC)
	}
	if gotWH != 0 {
		t.Fatalf("同步 AdminOnly 对不支持管理员定向的 Webhook 应 Fail-Closed 跳过，实际 hits=%d", gotWH)
	}
	if gotObs != 0 {
		t.Fatalf("同步 AdminOnly 严禁触发 OnDispatch 外部转发，实际 count=%d", gotObs)
	}
	if !strings.Contains(logBuf.String(), "admin_only_channel_unsupported") {
		t.Fatalf("期望日志记录公共渠道跳过原因 admin_only_channel_unsupported，实际=%s", logBuf.String())
	}
	resetCaptures()

	// 3. 整理失败（AdminOnly=true）异步 Enqueue：同样仅投递管理员，绝不落入公开频道/Webhook/OnDispatch
	if err := disp.Enqueue(failMsg); err != nil {
		t.Fatalf("异步 Enqueue AdminOnly 失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(tgReqs) >= 2 && len(wecomUsers) >= 2
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	gotAsyncTG := make([]string, 0, len(tgReqs))
	for _, r := range tgReqs {
		gotAsyncTG = append(gotAsyncTG, r.ChatID)
	}
	gotAsyncWC := append([]string(nil), wecomUsers...)
	gotAsyncWH := webhookHits
	gotAsyncObs := len(observed)
	mu.Unlock()
	if !reflect.DeepEqual(gotAsyncTG, []string{"10001", "10002"}) {
		t.Fatalf("异步 AdminOnly 仅应投递管理员私聊 [10001 10002]，实际=%v", gotAsyncTG)
	}
	if !reflect.DeepEqual(gotAsyncWC, []string{"wx_admin_1", "wx_admin_2"}) {
		t.Fatalf("异步 AdminOnly 企微仅应投递管理员，实际=%v", gotAsyncWC)
	}
	if gotAsyncWH != 0 || gotAsyncObs != 0 {
		t.Fatalf("异步 AdminOnly 严禁落入 Webhook 或 OnDispatch: webhook=%d obs=%d", gotAsyncWH, gotAsyncObs)
	}

	// 4. EmitDispatch 对 AdminOnly=true 同样 Fail-Closed 拦截（即使 整理入库=all）
	disp.EmitDispatch(failMsg)
	mu.Lock()
	if len(observed) != 0 {
		t.Fatalf("EmitDispatch 对 AdminOnly=true 应 Fail-Closed 拦截，实际=%+v", observed)
	}
	mu.Unlock()
	if !strings.Contains(logBuf.String(), "admin_only_dispatch_hook_blocked") {
		t.Fatalf("期望 EmitDispatch 记录 admin_only_dispatch_hook_blocked，实际=%s", logBuf.String())
	}
	resetCaptures()

	// 5. 整理入库=off 时，AdminOnly=true 同样严格遵守开关，不发送且不广播
	disp.SetGlobalScopes(map[string]NotificationScope{
		"整理入库": NotificationScopeOff,
	})
	_, delOff, err := disp.SendWithStats(context.Background(), failMsg)
	if err != nil || delOff != 0 {
		t.Fatalf("整理入库=off 时同步 AdminOnly 应返回 delivered=0, err=nil，实际 delivered=%d err=%v", delOff, err)
	}
	if err := disp.Enqueue(failMsg); err != nil {
		t.Fatalf("整理入库=off 时异步 Enqueue 应返回 nil，实际=%v", err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(tgReqs) != 0 || len(wecomUsers) != 0 || webhookHits != 0 || len(observed) != 0 {
		t.Fatalf("整理入库=off 时严禁发送任何通知: tg=%+v wc=%v wh=%d obs=%d", tgReqs, wecomUsers, webhookHits, len(observed))
	}
	mu.Unlock()

	// 6. 整理入库=all 但渠道 switchs 未勾选「整理入库」时，AdminOnly=true 同样遵守渠道开关不发送
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: tgCli, Type: "telegram", Switches: []string{"资源下载", "订阅"}},
	}, map[string]NotificationScope{
		"整理入库": NotificationScopeAll,
	})
	_, delSwitchFiltered, err := disp.SendWithStats(context.Background(), failMsg)
	if err != nil || delSwitchFiltered != 0 {
		t.Fatalf("渠道未勾选整理入库时 AdminOnly 应被过滤，实际 delivered=%d err=%v", delSwitchFiltered, err)
	}
	if err := disp.Enqueue(failMsg); err != nil {
		t.Fatalf("渠道未勾选整理入库时 Enqueue 应返回 nil，实际=%v", err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(tgReqs) != 0 {
		t.Fatalf("渠道未勾选整理入库时严禁发送，实际=%+v", tgReqs)
	}
	mu.Unlock()

	// 7. 严格 Fail-Closed：整理入库=all 且 AdminOnly=true，但渠道无有效管理员目标（或不支持管理员定向）时，
	//    绝不回退到 TELEGRAM_CHAT_ID 或企微 @all，并记录清晰跳过日志
	tgNoAdmin := NewTelegramClient(TelegramConfig{
		Name:               "tg-noadmin",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      publicChannelID,
		AdminUserIDs:       []string{"-100111222", "@public_channel", "0"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
		Logger:             logger,
	})
	wecomNoAdmin := NewWeComClient(WeComConfig{
		Name:          "wecom-noadmin",
		CorpID:        "corp-571",
		AppSecret:     "sec-571",
		AgentID:       1000001,
		ProxyURL:      wecomSrv.URL,
		DefaultToUser: "@all",
		AdminUserIDs:  []string{"@all"},
		HTTPClient:    wecomSrv.Client(),
	})
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: tgNoAdmin, Type: "telegram", Switches: []string{"整理入库"}},
		{Driver: wecomNoAdmin, Type: "wechat", Switches: []string{"整理入库"}},
		{Driver: webhookCli, Type: "webhook", Switches: []string{"整理入库"}},
	}, map[string]NotificationScope{
		"整理入库": NotificationScopeAll,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) AdminRecipients {
		return AdminRecipients{
			TelegramUserIDs: []string{"-100777", "@group_only"},
			WeComUserIDs:    []string{"@all"},
		}
	})

	_, delNoAdmin, err := disp.SendWithStats(context.Background(), failMsg)
	if err != nil || delNoAdmin != 0 {
		t.Fatalf("无有效管理员目标时同步 AdminOnly 应 Fail-Closed 跳过，实际 delivered=%d err=%v", delNoAdmin, err)
	}
	if err := disp.Enqueue(failMsg); err != nil {
		t.Fatalf("无有效管理员目标时异步 Enqueue 应返回 nil，实际=%v", err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(tgReqs) != 0 || len(wecomUsers) != 0 || webhookHits != 0 || len(observed) != 0 {
		t.Fatalf("无有效管理员目标时严禁回退默认频道/@all/Webhook，实际 tg=%+v wc=%v wh=%d obs=%d", tgReqs, wecomUsers, webhookHits, len(observed))
	}
	mu.Unlock()
	if !strings.Contains(logBuf.String(), "admin_only_no_valid_recipients") {
		t.Fatalf("无有效管理员目标跳过时应记录 admin_only_no_valid_recipients，实际=%s", logBuf.String())
	}

	// 8. 驱动层纵深防御：绕过 Dispatcher 直接拿 AdminOnly=true 且无有效管理员 UserID 调用驱动 Send，同样 Fail-Closed 拦截零发包
	if _, err := tgNoAdmin.Send(context.Background(), failMsg); err == nil {
		t.Fatal("TelegramClient.Send 对 AdminOnly=true 且无有效私聊 UserID 必须拒绝")
	}
	if _, err := tgNoAdmin.Send(context.Background(), domain.NotificationMessage{
		MType:     "整理入库",
		Title:     "群ID非法测试",
		Text:      "不应发出",
		UserID:    publicChannelID,
		AdminOnly: true,
	}); err == nil {
		t.Fatal("TelegramClient.Send 对 AdminOnly=true 且负数群 ID 必须拒绝")
	}
	if _, err := wecomNoAdmin.Send(context.Background(), failMsg); err == nil {
		t.Fatal("WeComClient.Send 对 AdminOnly=true 且无有效管理员 UserID 必须拒绝")
	}
	if _, err := webhookCli.Send(context.Background(), failMsg); err == nil {
		t.Fatal("AppPushClient.Send 对 AdminOnly=true 必须拒绝")
	}
	mu.Lock()
	if len(tgReqs) != 0 || len(wecomUsers) != 0 || webhookHits != 0 {
		t.Fatalf("驱动层 Fail-Closed 拒绝后严禁发出任何 HTTP 请求: tg=%+v wc=%v wh=%d", tgReqs, wecomUsers, webhookHits)
	}
	mu.Unlock()
}
