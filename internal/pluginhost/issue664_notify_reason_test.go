package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue664_HostBridgeNotifySendDetailedFailureReasons(t *testing.T) {
	bus := eventbus.New(16)
	defer bus.Close()

	disp := notify.NewDispatcher(notify.QueueOptions{
		Capacity:       16,
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
		DrainTimeout:   time.Second,
	})
	disp.SetOnDispatch(func(msg domain.NotificationMessage) {
		bus.Publish(context.Background(), domain.EventNoticeMessage, map[string]any{
			"channel": msg.Channel,
			"mtype":   msg.MType,
			"title":   msg.Title,
			"text":    msg.Text,
		})
	})
	disp.ReplaceAllWithScopes(nil, notify.DefaultGlobalNotificationScopes())

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:  tmpDir,
		ConfigDir:   tmpDir,
		CoreVersion: "v1.0.20",
	}, Capabilities{
		Notify:   DomainNotifyAdapter{Sender: disp},
		EventBus: bus,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	forwardedCh := make(chan pluginsdk.PluginEvent, 8)
	forwarderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" || r.Header.Get(pluginsdk.HeaderPluginToken) != "tok-forwarder-664" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var pev pluginsdk.PluginEvent
		if err := json.Unmarshal(raw, &pev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		forwardedCh <- pev
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer forwarderSrv.Close()

	mpForwarder := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "mock-forwarder-664",
			Name:        "Mock Forwarder",
			Version:     "1.0.0",
			Events:      []string{pluginsdk.EventNoticeMessage},
			Permissions: []string{pluginsdk.PermNotifyRead, pluginsdk.PermNotifySend},
		},
		grants: &PluginGrantRecord{
			PluginID: "mock-forwarder-664",
			Granted:  []string{pluginsdk.PermNotifyRead, pluginsdk.PermNotifySend},
		},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(forwarderSrv, "tok-forwarder-664"),
	}
	evCh, evCancel, evDone := mgr.startPluginEventWorker(mpForwarder)
	mpForwarder.eventCh, mpForwarder.eventCancel, mpForwarder.eventDone = evCh, evCancel, evDone
	defer func() {
		evCancel()
		<-evDone
	}()

	mpSender := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "mock-sender-664",
			Name:        "Mock Sender",
			Version:     "1.0.0",
			Permissions: []string{pluginsdk.PermNotifySend},
		},
		grants: &PluginGrantRecord{
			PluginID: "mock-sender-664",
			Granted:  []string{pluginsdk.PermNotifySend},
		},
		state:   StateRunning,
		enabled: true,
	}

	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(mpForwarder.manifest.ID)] = mpForwarder
	mgr.plugins[normalizePluginIDKey(mpSender.manifest.ID)] = mpSender
	mgr.mu.Unlock()
	mgr.registerPluginToken(mpSender, "tok-sender-664")
	mgr.registerPluginToken(mpForwarder, "tok-forwarder-664")

	handler := mgr.buildHostBridgeHandler()
	postNotify := func(token string, req pluginsdk.NotifyMessageRequest) pluginsdk.NotifySendResponse {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal notify req 失败: %v", err)
		}
		httpReq := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/notify/send", bytes.NewReader(raw))
		httpReq.Header.Set(pluginsdk.HeaderPluginToken, token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httpReq)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 HTTP 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		var resp pluginsdk.NotifySendResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("反序列化 NotifySendResponse 失败: %v body=%s", err, rec.Body.String())
		}
		return resp
	}

	expectNoEvent := func(label string) {
		t.Helper()
		select {
		case ev := <-forwardedCh:
			t.Fatalf("%s 不应推送 notice.message，实际收到 %+v", label, ev)
		case <-time.After(60 * time.Millisecond):
		}
	}

	// 1. PR #659 回归：无内置渠道 + 有运行中外部转发插件 + 订阅(all) -> Success=true, Delivered=0，且外部转发插件真实收到事件
	respFwdOK := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "订阅更新",
		Text:  "外部转发正常",
	})
	if !respFwdOK.Success || respFwdOK.Delivered != 0 || respFwdOK.Message != "" {
		t.Fatalf("PR #659 回归失败：应返回 Success=true, Delivered=0，实际 %+v", respFwdOK)
	}
	select {
	case ev := <-forwardedCh:
		if ev.Type != pluginsdk.EventNoticeMessage || ev.Payload["title"] != "订阅更新" {
			t.Fatalf("转发插件收到异常事件: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待外部转发插件接收 notice.message 超时")
	}

	// 2. 仅管理员分类（「站点」）无内置渠道（即使有运行中外部转发插件）：Fail-Closed，返回清晰中文诊断说明且不广播
	respAdminNoCh := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		MType: "站点",
		Title: "站点数据统计",
		Text:  "汇总",
	})
	if respAdminNoCh.Success {
		t.Fatalf("仅管理员分类无内置渠道应失败，实际 %+v", respAdminNoCh)
	}
	for _, kw := range []string{"通知分类「站点」", "仅管理员", "notice.message", "内置通知渠道", notify.ErrChannelNotFound.Error()} {
		if !strings.Contains(respAdminNoCh.Message, kw) {
			t.Fatalf("仅管理员分类无内置渠道文案应包含 %q，实际=%q", kw, respAdminNoCh.Message)
		}
	}
	expectNoEvent("站点(admin) 无内置渠道")

	// 3. 仅管理员分类有内置渠道但未配置管理员接收目标（即使有运行中外部转发插件）：Fail-Closed，明确提示缺少管理员接收目标
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{
			Driver: &stubAdminNotifyDriver{
				stubNotifyDriver: stubNotifyDriver{name: "tg-main"},
				admins:           nil,
			},
			Type: "telegram",
		}},
		notify.DefaultGlobalNotificationScopes(),
	)
	respAdminNoTarget := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		MType: "站点",
		Title: "站点告警",
		Text:  "无管理员 ID",
	})
	if respAdminNoTarget.Success {
		t.Fatalf("仅管理员分类无管理员接收目标应失败，实际 %+v", respAdminNoTarget)
	}
	for _, kw := range []string{"通知分类「站点」", "仅管理员", "notice.message", "管理员接收目标"} {
		if !strings.Contains(respAdminNoTarget.Message, kw) {
			t.Fatalf("仅管理员分类无管理员目标文案应包含 %q，实际=%q", kw, respAdminNoTarget.Message)
		}
	}
	expectNoEvent("站点(admin) 无管理员目标")

	// 4. 通知分类已关闭：明确返回该分类已关闭（不要笼统报渠道未注册/未匹配）
	offScopes := notify.DefaultGlobalNotificationScopes()
	offScopes["订阅"] = notify.NotificationScopeOff
	disp.SetGlobalScopes(offScopes)
	respOff := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "已关闭订阅通知",
		Text:  "应报已关闭",
	})
	if respOff.Success {
		t.Fatalf("关闭分类应失败，实际 %+v", respOff)
	}
	if !strings.Contains(respOff.Message, "通知分类「订阅」已在「场景通知开关」中关闭") {
		t.Fatalf("关闭分类应明确提示分类已关闭，实际=%q", respOff.Message)
	}
	if strings.Contains(respOff.Message, "未注册") {
		t.Fatalf("关闭分类不应笼统报渠道未注册，实际=%q", respOff.Message)
	}
	expectNoEvent("订阅(off)")

	// 5. 停止外部转发插件后：区分「未配置内置渠道且无外部转发插件」vs「显式指定渠道未注册」vs「内置渠道全部未匹配分类开关」
	mpForwarder.mu.Lock()
	mpForwarder.state = StateStopped
	mpForwarder.mu.Unlock()
	disp.ReplaceAllWithScopes(nil, notify.DefaultGlobalNotificationScopes())

	respNoChNoFwd := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "无内置且无转发插件",
		Text:  "测试",
	})
	if respNoChNoFwd.Success {
		t.Fatalf("无内置渠道且无外部转发插件应失败，实际 %+v", respNoChNoFwd)
	}
	for _, kw := range []string{"未配置可用内置通知渠道", "无运行中的 notice.message 外部转发插件", notify.ErrChannelNotFound.Error()} {
		if !strings.Contains(respNoChNoFwd.Message, kw) {
			t.Fatalf("无内置且无转发插件文案应包含 %q，实际=%q", kw, respNoChNoFwd.Message)
		}
	}

	respExplicit := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		Channel: "telegram",
		MType:   "订阅",
		Title:   "显式指定未注册渠道",
		Text:    "测试",
	})
	if respExplicit.Success {
		t.Fatalf("显式指定未注册渠道应失败，实际 %+v", respExplicit)
	}
	for _, kw := range []string{"指定通知渠道「telegram」未注册或未启用", notify.ErrChannelNotFound.Error()} {
		if !strings.Contains(respExplicit.Message, kw) {
			t.Fatalf("显式指定未注册渠道文案应包含 %q，实际=%q", kw, respExplicit.Message)
		}
	}

	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{
			Driver:   &stubNotifyDriver{name: "tg-main"},
			Type:     "telegram",
			Switches: []string{"整理入库"},
		}},
		notify.DefaultGlobalNotificationScopes(),
	)
	respFiltered := postNotify("tok-sender-664", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "内置渠道未勾选订阅开关",
		Text:  "测试",
	})
	if respFiltered.Success {
		t.Fatalf("内置渠道未勾选分类且无外部转发时应失败，实际 %+v", respFiltered)
	}
	for _, kw := range []string{"没有匹配的可发送通知渠道", "未勾选「订阅」分类开关", "无运行中的 notice.message 外部转发插件"} {
		if !strings.Contains(respFiltered.Message, kw) {
			t.Fatalf("内置渠道开关过滤且无转发插件文案应包含 %q，实际=%q", kw, respFiltered.Message)
		}
	}
}

func TestIssue664_DomainNotifyAdapterPreservesErrChannelNotFoundSentinel(t *testing.T) {
	disp := notify.NewDispatcher(notify.QueueOptions{})
	disp.ReplaceAllWithScopes(nil, notify.DefaultGlobalNotificationScopes())
	adapter := DomainNotifyAdapter{Sender: disp}

	// 1. 仅管理员分类无内置渠道：保留 errors.Is(..., ErrChannelNotFound)
	resAdmin, errAdmin := adapter.SendMessage(withExternalNoticeForwarder(context.Background()), pluginsdk.NotifyMessageRequest{
		MType: "站点",
		Title: "站点通知",
	})
	if !errors.Is(errAdmin, domain.ErrNotifyChannelNotFound) || !errors.Is(errAdmin, notify.ErrChannelNotFound) {
		t.Fatalf("仅管理员无内置渠道必须保留 ErrNotifyChannelNotFound 哨兵，实际 err=%v", errAdmin)
	}
	if resAdmin == nil || resAdmin.Success || !strings.Contains(resAdmin.Message, "仅管理员") {
		t.Fatalf("仅管理员无内置渠道响应异常: %+v", resAdmin)
	}

	// 2. all 分类无内置渠道且无外部转发插件：保留 errors.Is(..., ErrChannelNotFound)
	resNoFwd, errNoFwd := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "订阅通知",
	})
	if !errors.Is(errNoFwd, domain.ErrNotifyChannelNotFound) || !errors.Is(errNoFwd, notify.ErrChannelNotFound) {
		t.Fatalf("无内置且无转发插件必须保留 ErrNotifyChannelNotFound 哨兵，实际 err=%v", errNoFwd)
	}
	if resNoFwd == nil || resNoFwd.Success || !strings.Contains(resNoFwd.Message, "无运行中的 notice.message 外部转发插件") {
		t.Fatalf("无内置且无转发插件响应异常: %+v", resNoFwd)
	}

	// 3. 显式指定 wechat 且无外部转发插件：保留 errors.Is(..., ErrChannelNotFound) 且指明指定渠道与无外部转发插件
	resWechat, errWechat := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "wechat",
		MType:   "订阅",
		Title:   "企微通知",
	})
	if !errors.Is(errWechat, domain.ErrNotifyChannelNotFound) {
		t.Fatalf("显式指定 wechat 无转发插件必须保留 ErrNotifyChannelNotFound 哨兵，实际 err=%v", errWechat)
	}
	if resWechat == nil || resWechat.Success || !strings.Contains(resWechat.Message, "指定通知渠道「wechat」未注册或未启用") || !strings.Contains(resWechat.Message, "无运行中的 notice.message 外部转发插件") {
		t.Fatalf("显式指定 wechat 无转发插件响应异常: %+v", resWechat)
	}
}
