package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

func openBatch4ATestDB(t *testing.T, name string) *db.DB {
	t.Helper()
	d, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), name),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// H20-R08-03 回归：AppPush 前端配置的 PUSH_RELAY_URL 与 PUSH_RELAY_KEY 被 loadNotifiersFromDB 正确消费并透传。
func TestBatch4A_R08_03_AppPushRelayURLConsumed(t *testing.T) {
	ctx := context.Background()
	database := openBatch4ATestDB(t, "batch4a_r08_03.db")

	var (
		relayHits atomic.Int32
		gotAuth   atomic.Value
		gotPath   atomic.Value
	)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		relayHits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		gotPath.Store(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"id":"relay-ok"}`))
	}))
	defer relaySrv.Close()

	notifs := []map[string]any{
		{
			"name":    "App 推送",
			"type":    "apppush",
			"enabled": true,
			"config": map[string]any{
				"PUSH_RELAY_URL":        relaySrv.URL + "/relay",
				"PUSH_RELAY_KEY":        "relay-secret-key-001",
				"allow_private_network": true,
			},
		},
	}
	if err := database.SetConfig(ctx, "Notifications", notifs); err != nil {
		t.Fatalf("SetConfig Notifications: %v", err)
	}

	disp := notify.NewDispatcher(notify.QueueOptions{MaxRetries: -1, BaseRetryDelay: time.Millisecond})
	defer disp.Close(context.Background())

	loadNotifiersFromDB(ctx, database, disp, nil, slog.Default())

	chans := disp.Channels()
	if len(chans) != 1 {
		t.Fatalf("期望 1 个已注册 AppPush 渠道，实际=%v", chans)
	}

	msgID, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "App 推送",
		MType:   "资源下载",
		Title:   "中继推送测试",
		Text:    "验证 PUSH_RELAY_URL 透传",
	})
	if err != nil || delivered != 1 || relayHits.Load() != 1 {
		t.Fatalf("AppPush 中继推送应成功送达 1 次: id=%q delivered=%d hits=%d err=%v", msgID, delivered, relayHits.Load(), err)
	}
	if path, _ := gotPath.Load().(string); path != "/relay" {
		t.Fatalf("中继请求路径不符: got=%q want=/relay", path)
	}
	if auth, _ := gotAuth.Load().(string); auth != "Bearer relay-secret-key-001" {
		t.Fatalf("中继推送应携带 PUSH_RELAY_KEY Bearer 头: got=%q", auth)
	}
}

// H20-R08-04 回归（DB 装配端到端）：Webhook 渠道保存的 WEBHOOK_METHOD 与 WEBHOOK_HEADERS 经 loadNotifiersFromDB 正确生效。
func TestBatch4A_R08_04_WebhookMethodAndHeadersFromDB(t *testing.T) {
	ctx := context.Background()
	database := openBatch4ATestDB(t, "batch4a_r08_04.db")

	type reqSnap struct {
		method       string
		auth         string
		customHeader string
		contentType  string
		queryTitle   string
		host         string
	}
	ch := make(chan reqSnap, 4)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		ch <- reqSnap{
			method:       r.Method,
			auth:         r.Header.Get("Authorization"),
			customHeader: r.Header.Get("X-Custom-Auth"),
			contentType:  r.Header.Get("Content-Type"),
			queryTitle:   r.URL.Query().Get("title"),
			host:         r.Host,
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer whSrv.Close()

	notifs := []map[string]any{
		{
			"name":    "自定义Webhook",
			"type":    "webhook",
			"enabled": true,
			"config": map[string]any{
				"WEBHOOK_URL":           whSrv.URL + "/hook",
				"WEBHOOK_METHOD":        "GET",
				"WEBHOOK_HEADERS":       "Authorization: Bearer webhook-custom-token\nX-Custom-Auth: custom-token-99\nHost: evil.example.com",
				"allow_private_network": true,
			},
		},
	}
	if err := database.SetConfig(ctx, "Notifications", notifs); err != nil {
		t.Fatalf("SetConfig Notifications: %v", err)
	}

	disp := notify.NewDispatcher(notify.QueueOptions{MaxRetries: -1, BaseRetryDelay: time.Millisecond})
	defer disp.Close(context.Background())

	loadNotifiersFromDB(ctx, database, disp, nil, slog.Default())

	_, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "自定义Webhook",
		MType:   "资源下载",
		Title:   "Webhook 方法/Header 测试",
		Text:    "body",
	})
	if err != nil || delivered != 1 {
		t.Fatalf("Webhook 发送失败: err=%v delivered=%d", err, delivered)
	}

	var got reqSnap
	select {
	case got = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("Webhook 服务端未收到请求")
	}

	if got.method != http.MethodGet {
		t.Fatalf("期望 Webhook 方法为 GET，实际=%s", got.method)
	}
	if got.auth != "Bearer webhook-custom-token" || got.customHeader != "custom-token-99" {
		t.Fatalf("Webhook 自定义 Header 未生效: auth=%q x_custom_auth=%q", got.auth, got.customHeader)
	}
	if got.queryTitle != "Webhook 方法/Header 测试" {
		t.Fatalf("GET Webhook 未在 query 中携带通知标题: got=%q", got.queryTitle)
	}
	if strings.Contains(got.host, "evil.example.com") {
		t.Fatalf("Host 危险头必须被安全过滤，实际 Host=%q", got.host)
	}
}

// H20-R08-07 回归（loadNotifiersFromDB 端到端）：历史库存在重名 Telegram 渠道时，
// 稳定去重保留全部渠道，且按原渠道名路由与交互 Bot（firstTG）始终指向同一 Bot，杜绝 split-brain。
func TestBatch4A_R08_07_LoadNotifiersDuplicateNameNoSplitBrain(t *testing.T) {
	ctx := context.Background()
	database := openBatch4ATestDB(t, "batch4a_r08_07.db")

	var (
		mu    sync.Mutex
		paths []string
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer tgSrv.Close()

	notifs := []map[string]any{
		{
			"id": "cfg_bot_1", "name": "NotifyBot", "type": "telegram", "enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "111111:TOKEN-FIRST",
				"TELEGRAM_CHAT_ID": "10001",
				"TELEGRAM_API_URL": tgSrv.URL,
			},
		},
		{
			"id": "cfg_bot_2", "name": "notifybot", "type": "telegram", "enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "222222:TOKEN-SECOND",
				"TELEGRAM_CHAT_ID": "20002",
				"TELEGRAM_API_URL": tgSrv.URL,
			},
		},
	}
	if err := database.SetConfig(ctx, "Notifications", notifs); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	disp := notify.NewDispatcher(notify.QueueOptions{MaxRetries: -1, BaseRetryDelay: time.Millisecond})
	defer disp.Close(context.Background())

	firstTG := loadNotifiersFromDB(ctx, database, disp, nil, slog.Default())
	if firstTG == nil {
		t.Fatal("firstTG 不应为 nil")
	}

	// 1. 两个渠道均被保留（第二个使用稳定 ID 隔离键），绝不静默吞掉先注册渠道
	chans := disp.Channels()
	if len(chans) != 2 {
		t.Fatalf("期望两个重名渠道隔离后均被保留，实际=%v", chans)
	}

	// 2. 按原渠道名 "NotifyBot" 投递必须命中 TOKEN-FIRST
	if _, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "NotifyBot",
		MType:   "资源下载",
		Title:   "首渠道路由",
		Text:    "hello first",
	}); err != nil || delivered != 1 {
		t.Fatalf("按 NotifyBot 发送失败: delivered=%d err=%v", delivered, err)
	}

	// 3. 交互 Bot（firstTG）发消息同样走 TOKEN-FIRST，与投递 Bot 一致无 split-brain
	if _, err := firstTG.Send(ctx, domain.NotificationMessage{Title: "交互侧", Text: "from interactive client"}); err != nil {
		t.Fatalf("firstTG.Send 失败: %v", err)
	}

	// 4. 第二个渠道经隔离名称 "notifybot#cfg_bot_2" 依然独立可用并命中 TOKEN-SECOND
	if _, delivered, err := disp.SendWithStats(ctx, domain.NotificationMessage{
		Channel: "notifybot#cfg_bot_2",
		MType:   "资源下载",
		Title:   "次渠道路由",
		Text:    "hello second",
	}); err != nil || delivered != 1 {
		t.Fatalf("按隔离名 notifybot#cfg_bot_2 发送失败: delivered=%d err=%v", delivered, err)
	}

	mu.Lock()
	recorded := append([]string(nil), paths...)
	mu.Unlock()
	if len(recorded) != 3 {
		t.Fatalf("期望 3 次 Telegram API 调用，实际=%v", recorded)
	}
	if !strings.HasPrefix(recorded[0], "/bot111111:TOKEN-FIRST/") {
		t.Fatalf("按 NotifyBot 投递应命中 TOKEN-FIRST，实际=%s", recorded[0])
	}
	if !strings.HasPrefix(recorded[1], "/bot111111:TOKEN-FIRST/") {
		t.Fatalf("交互 Bot firstTG 应命中 TOKEN-FIRST 与投递 Bot 一致，实际=%s", recorded[1])
	}
	if !strings.HasPrefix(recorded[2], "/bot222222:TOKEN-SECOND/") {
		t.Fatalf("隔离渠道 notifybot#cfg_bot_2 应命中 TOKEN-SECOND，实际=%s", recorded[2])
	}
}
