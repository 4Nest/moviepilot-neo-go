package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue616_WebMessagePluginReplyPersistenceAndQuery(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")
	ctx := context.Background()

	// 创建两个普通用户 alice 与 bob，用于验证定向回执与跨用户隐私隔离
	createUser := func(name, pass string) string {
		t.Helper()
		h, err := auth.HashPassword(pass)
		if err != nil {
			t.Fatalf("hash password for %s: %v", name, err)
		}
		if _, err := env.db.CreateUser(ctx, &db.User{
			Name:           name,
			Email:          name + "@example.com",
			HashedPassword: h,
			IsActive:       true,
			IsSuperuser:    false,
		}); err != nil {
			t.Fatalf("创建测试用户 %s 失败: %v", name, err)
		}
		tok, _ := loginUserTokens(t, env.ts.URL, name, pass)
		return tok
	}
	aliceJWT := createUser("alice", "AlicePass123!")
	bobJWT := createUser("bob", "BobPass123!")

	// 装配带真实 DB、空白外部通知 Dispatcher（不含 web 渠道）和事件总线的插件能力桥
	bus := eventbus.New(64)
	var (
		evMu      sync.Mutex
		busEvents []domain.Event
	)
	unsubMsg := bus.Subscribe(domain.EventMessageAction, func(_ context.Context, ev domain.Event) {
		evMu.Lock()
		busEvents = append(busEvents, ev)
		evMu.Unlock()
	})
	defer unsubMsg()
	unsubNotice := bus.Subscribe(domain.EventNoticeMessage, func(_ context.Context, ev domain.Event) {
		evMu.Lock()
		busEvents = append(busEvents, ev)
		evMu.Unlock()
	})
	defer unsubNotice()

	disp := notify.NewDispatcher(notify.QueueOptions{Capacity: 16})
	disp.SetOnDispatch(func(msg domain.NotificationMessage) {
		bus.Publish(context.Background(), domain.EventNoticeMessage, map[string]any{"channel": msg.Channel, "title": msg.Title})
	})

	caps := NewPluginCapabilities(env.db, nil, bus, nil, nil, nil, nil, disp)

	// 1. alice 在 Web 消息中心发送插件命令（写入 action=0 用户来信）
	resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+aliceJWT, "", http.MethodPost,
		"/api/v1/message/web", `{"text":"/site_daily_statistic"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/message/web 失败: %d body=%s", resp.StatusCode, string(body))
	}

	// 2. 插件通过 Notify 能力回传 channel="web" 与 "Web"（后者仅填 chat_id 回退 UserID），再发一条全局广播回执
	res1, err := caps.Notify.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Source:  "SiteDailyStatistic",
		Title:   "开始刷新站点数据...",
		Text:    "",
		UserID:  "alice",
		ChatID:  "alice",
	})
	if err != nil || res1 == nil || !res1.Success || res1.Delivered != 1 {
		t.Fatalf("插件 channel=web 回执失败: res=%+v err=%v", res1, err)
	}
	res2, err := caps.Notify.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		Channel: "Web",
		Source:  "SiteDailyStatistic",
		Title:   "站点数据刷新完成",
		Text:    "今日上传 +12.5 GiB",
		ChatID:  "alice",
	})
	if err != nil || res2 == nil || !res2.Success || res2.Delivered != 1 || res2.ChatID != "alice" {
		t.Fatalf("插件 channel=Web (chat_id 回退) 回执失败: res=%+v err=%v", res2, err)
	}
	resBroadcast, err := caps.Notify.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Source:  "SiteDailyStatistic",
		Title:   "全员插件广播",
		Text:    "所有用户可见",
	})
	if err != nil || resBroadcast == nil || !resBroadcast.Success {
		t.Fatalf("插件 channel=web 广播失败: res=%+v err=%v", resBroadcast, err)
	}

	// 验证写入插件回执不会引发 EventMessageAction / EventNoticeMessage 事件回环
	evMu.Lock()
	gotEvCount := len(busEvents)
	evMu.Unlock()
	if gotEvCount != 0 {
		t.Fatalf("写入 Web 插件回执不应产生事件回环，实际收到 %d 条总线事件", gotEvCount)
	}

	type webMsgItem struct {
		ID      int64  `json:"id"`
		Channel string `json:"channel"`
		Source  string `json:"source"`
		MType   string `json:"mtype"`
		Title   string `json:"title"`
		Text    string `json:"text"`
		UserID  string `json:"userid"`
		Action  int    `json:"action"`
		Read    *bool  `json:"read,omitempty"`
	}
	fetchMessages := func(tok, path string) []webMsgItem {
		t.Helper()
		r, b := doG5RawReq(t, env.ts.URL, "Bearer "+tok, "", http.MethodGet, path, "")
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s 失败: %d body=%s", path, r.StatusCode, string(b))
		}
		var list []webMsgItem
		if err := json.Unmarshal(b, &list); err != nil {
			t.Fatalf("解析 %s 响应失败: %v body=%s", path, err, string(b))
		}
		return list
	}

	// 3. alice 通过 GET /api/v1/message/web 和 GET /api/v1/message/notification 均可读到自己的命令与全部插件回执
	for _, endpoint := range []string{"/api/v1/message/web?page=1&count=50", "/api/v1/message/notification?page=1&count=50"} {
		items := fetchMessages(aliceJWT, endpoint)
		var sawUserCmd, sawReplyStart, sawReplyDone, sawBroadcast bool
		for _, it := range items {
			switch {
			case it.Text == "/site_daily_statistic":
				sawUserCmd = true
				if it.Action != 0 || it.Channel != "web" {
					t.Fatalf("%s 用户命令消息字段异常: %+v", endpoint, it)
				}
			case it.Title == "开始刷新站点数据...":
				sawReplyStart = true
				if it.Action != 1 || it.Channel != "web" || it.Source != "SiteDailyStatistic" || it.MType != "插件" || it.UserID != "alice" {
					t.Fatalf("%s 首条插件回执字段异常: %+v", endpoint, it)
				}
			case it.Title == "站点数据刷新完成":
				sawReplyDone = true
				if it.Action != 1 || it.Channel != "web" || it.UserID != "alice" || it.Text != "今日上传 +12.5 GiB" {
					t.Fatalf("%s 完成插件回执字段异常: %+v", endpoint, it)
				}
				if strings.Contains(endpoint, "/notification") && (it.Read == nil || *it.Read) {
					t.Fatalf("%s 新插件回执应为未读: %+v", endpoint, it)
				}
			case it.Title == "全员插件广播":
				sawBroadcast = true
				if it.Action != 1 || it.Channel != "web" || it.UserID != "" {
					t.Fatalf("%s 广播回执字段异常: %+v", endpoint, it)
				}
			}
		}
		if !sawUserCmd || !sawReplyStart || !sawReplyDone || !sawBroadcast {
			t.Fatalf("%s alice 缺少预期消息: cmd=%v start=%v done=%v broadcast=%v items=%+v",
				endpoint, sawUserCmd, sawReplyStart, sawReplyDone, sawBroadcast, items)
		}
	}

	// 4. bob 只能看到广播回执，绝不能看到 alice 的私有命令与回执
	bobItems := fetchMessages(bobJWT, "/api/v1/message/web?page=1&count=50")
	sawBobBroadcast := false
	for _, it := range bobItems {
		if it.UserID == "alice" || it.Title == "开始刷新站点数据..." || it.Title == "站点数据刷新完成" {
			t.Fatalf("普通用户 bob 越权看到了 alice 的插件回执: %+v", it)
		}
		if it.Title == "全员插件广播" {
			sawBobBroadcast = true
		}
	}
	if !sawBobBroadcast {
		t.Fatalf("普通用户 bob 应能看到广播插件回执，实际=%+v", bobItems)
	}

	// 5. 管理员能看到全部消息
	adminItems := fetchMessages(env.adminJWT, "/api/v1/message/web?page=1&count=50")
	if len(adminItems) < 4 {
		t.Fatalf("管理员应能看到全部 4 条测试消息，实际=%d", len(adminItems))
	}

	// 6. 外部未注册渠道仍报 ErrChannelNotFound，不影响原有外部通知行为
	resExt, err := caps.Notify.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		Channel: "telegram",
		Title:   "未注册外部渠道",
	})
	if !errors.Is(err, notify.ErrChannelNotFound) || resExt == nil || resExt.Success {
		t.Fatalf("外部未注册渠道应保持 ErrChannelNotFound，实际 res=%+v err=%v", resExt, err)
	}

	// 7. DB 缺失（nil）装配时，channel="web" 返回 Success=false 且明确提示，不静默成功
	nilDBCaps := NewPluginCapabilities(nil, nil, nil, nil, nil, nil, nil, disp)
	resNilDB, err := nilDBCaps.Notify.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "无 DB 存储测试",
		UserID:  "alice",
	})
	if err != nil || resNilDB == nil || resNilDB.Success || !strings.Contains(resNilDB.Message, "Web 消息存储未配置") {
		t.Fatalf("DB 为 nil 时 channel=web 应返回明确失败，实际 res=%+v err=%v", resNilDB, err)
	}
}
