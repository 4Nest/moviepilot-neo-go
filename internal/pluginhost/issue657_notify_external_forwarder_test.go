package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type failingNotifyDriver struct {
	name string
	err  error
}

func (d *failingNotifyDriver) Name() string { return d.name }
func (d *failingNotifyDriver) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	return "", d.err
}
func (d *failingNotifyDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }

type fallbackOnlyNotifySender struct {
	id  string
	err error
}

func (s *fallbackOnlyNotifySender) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	return s.id, s.err
}

func (s *fallbackOnlyNotifySender) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return nil
}

type statsOnlyNotifySender struct {
	id        string
	delivered int
	err       error
}

func (s *statsOnlyNotifySender) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	return s.id, s.err
}

func (s *statsOnlyNotifySender) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return nil
}

func (s *statsOnlyNotifySender) SendWithStats(_ context.Context, _ domain.NotificationMessage) (string, int, error) {
	return s.id, s.delivered, s.err
}

func TestIssue657_DomainNotifyAdapterExternalForwarderAndBoundaries(t *testing.T) {
	var (
		mu       sync.Mutex
		observed []domain.NotificationMessage
	)
	resetObserved := func() {
		mu.Lock()
		observed = nil
		mu.Unlock()
	}
	observedCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(observed)
	}

	disp := notify.NewDispatcher(notify.QueueOptions{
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
	// 无任何内置通知渠道，使用默认全局通知范围（「订阅=all」，「系统=admin」，「插件」继承 admin）
	disp.ReplaceAllWithScopes(nil, notify.DefaultGlobalNotificationScopes())

	adapter := DomainNotifyAdapter{Sender: disp}
	fwdCtx := withExternalNoticeForwarder(context.Background())

	// 1. 无内置渠道 + 有外部转发插件 + 未指定渠道 + all 分类（「订阅」）：广播已触发，应返回 Success=true, Delivered=0, err=nil
	res, err := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "剧集更新提醒",
		Text:  "第 3 集已发布",
	})
	if err != nil || res == nil || !res.Success || res.Delivered != 0 || res.MessageID != "" || res.Message != "" {
		t.Fatalf("无内置渠道且由外部转发插件接管时应返回 Success=true, Delivered=0, err=nil，实际 res=%+v err=%v", res, err)
	}
	if observedCount() != 1 {
		t.Fatalf("期望触发 1 次 OnDispatch 广播，实际=%d", observedCount())
	}
	resetObserved()

	// 2. 无内置渠道 + 有外部转发插件 + 显式指定 wechat / wecom（兼容外部企微转发）：广播已触发，应返回 Success=true, Delivered=0
	for _, ch := range []string{"wechat", " WECOM "} {
		resWechat, errWechat := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			Channel: ch,
			MType:   "订阅",
			Title:   "企微转发提醒",
			Text:    "正文",
		})
		if errWechat != nil || resWechat == nil || !resWechat.Success || resWechat.Delivered != 0 {
			t.Fatalf("显式指定 %q 且有外部转发插件时应返回 Success=true, Delivered=0，实际 res=%+v err=%v", ch, resWechat, errWechat)
		}
		if observedCount() != 1 {
			t.Fatalf("显式指定 %q 时期望触发 1 次 OnDispatch，实际=%d", ch, observedCount())
		}
		resetObserved()
	}

	// 3. 无内置渠道 + 有外部转发插件 + 显式指定不支持外部转发的未注册内置渠道：未触发广播，严禁误报成功
	for _, ch := range []string{"telegram", "unknown_channel"} {
		resExplicit, errExplicit := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			Channel: ch,
			MType:   "订阅",
			Title:   "定向未注册渠道",
			Text:    "不应误报成功",
		})
		if !errors.Is(errExplicit, notify.ErrChannelNotFound) {
			t.Fatalf("显式指定未注册渠道 %q 应返回 ErrChannelNotFound，实际 err=%v", ch, errExplicit)
		}
		if resExplicit == nil || resExplicit.Success {
			t.Fatalf("显式指定未注册渠道 %q 应返回 Success=false，实际 res=%+v", ch, resExplicit)
		}
		if observedCount() != 0 {
			t.Fatalf("显式指定未注册渠道 %q 不应触发 OnDispatch，实际=%d", ch, observedCount())
		}
	}

	// 4. 无内置渠道 + 有外部转发插件 + 全局范围为 admin（「插件」默认继承「系统=admin」）：不广播，严禁误报成功
	resAdmin, errAdmin := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "仅管理员分类",
		Text:  "绝不可经外部转发插件广播",
	})
	if !errors.Is(errAdmin, notify.ErrChannelNotFound) {
		t.Fatalf("无内置渠道且 admin 分类未广播时应返回 ErrChannelNotFound，实际 err=%v", errAdmin)
	}
	if resAdmin == nil || resAdmin.Success {
		t.Fatalf("admin 分类未广播时应返回 Success=false，实际 res=%+v", resAdmin)
	}
	if observedCount() != 0 {
		t.Fatalf("admin 分类绝不应触发 OnDispatch，实际=%d", observedCount())
	}

	// 5. 无内置渠道 + 有外部转发插件 + 全局范围为 off：不广播，返回 Success=false（err=nil）
	offScopes := notify.DefaultGlobalNotificationScopes()
	offScopes["订阅"] = notify.NotificationScopeOff
	disp.SetGlobalScopes(offScopes)
	resOff, errOff := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "全局关闭分类",
		Text:  "应被拦截",
	})
	if errOff != nil {
		t.Fatalf("全局关闭分类不应返回硬错误，实际 err=%v", errOff)
	}
	if resOff == nil || resOff.Success || !strings.Contains(resOff.Message, "已在「场景通知开关」中关闭") {
		t.Fatalf("全局关闭分类应返回 Success=false 并明确说明分类已关闭，实际 res=%+v", resOff)
	}
	if observedCount() != 0 {
		t.Fatalf("全局关闭分类不应触发 OnDispatch，实际=%d", observedCount())
	}
	disp.SetGlobalScopes(notify.DefaultGlobalNotificationScopes())

	// 6. 无内置渠道 + 无外部转发插件：仍返回 Success=false + ErrChannelNotFound
	resNoFwd, errNoFwd := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "无转发插件",
		Text:  "应报错未注册",
	})
	if !errors.Is(errNoFwd, notify.ErrChannelNotFound) {
		t.Fatalf("无外部转发插件时应返回 ErrChannelNotFound，实际 err=%v", errNoFwd)
	}
	if resNoFwd == nil || resNoFwd.Success {
		t.Fatalf("无外部转发插件时应返回 Success=false，实际 res=%+v", resNoFwd)
	}
	resetObserved()

	// 7. 无内置渠道 + withSkipNotifyDispatch（防环）或 withAuthorizedCommandReply：不广播且不误报成功
	resSkip, errSkip := adapter.SendMessage(withSkipNotifyDispatch(fwdCtx), pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "防环跳过",
		Text:  "不应广播",
	})
	if !errors.Is(errSkip, notify.ErrChannelNotFound) || resSkip == nil || resSkip.Success || observedCount() != 0 {
		t.Fatalf("withSkipNotifyDispatch 应返回 ErrChannelNotFound 且不广播，实际 res=%+v err=%v obs=%d", resSkip, errSkip, observedCount())
	}

	resCmd, errCmd := adapter.SendMessage(withAuthorizedCommandReply(fwdCtx), pluginsdk.NotifyMessageRequest{
		MType:  "插件",
		Title:  "命令回执",
		Text:   "不应走外部广播",
		ChatID: "-1001",
	})
	if !errors.Is(errCmd, notify.ErrChannelNotFound) || resCmd == nil || resCmd.Success || observedCount() != 0 {
		t.Fatalf("withAuthorizedCommandReply 应返回 ErrChannelNotFound 且不广播，实际 res=%+v err=%v obs=%d", resCmd, errCmd, observedCount())
	}

	// 8. 已有内置渠道正常发送 + 渠道开关过滤行为 + 通道真实故障错误严禁吞掉
	okDrv := &stubNotifyDriver{name: "tg-main"}
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{
			Driver:   okDrv,
			Type:     "telegram",
			Switches: []string{"订阅"},
		}},
		notify.DefaultGlobalNotificationScopes(),
	)
	resOK, errOK := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "正常内置发送",
		Text:  "应送达内置渠道",
	})
	if errOK != nil || resOK == nil || !resOK.Success || resOK.Delivered != 1 || resOK.MessageID != "m-1" {
		t.Fatalf("已有内置渠道正常发送失败，实际 res=%+v err=%v", resOK, errOK)
	}
	if len(okDrv.sent) != 1 || observedCount() != 1 {
		t.Fatalf("已有内置渠道正常发送期望内置=1 且 OnDispatch=1，实际 builtIn=%d obs=%d", len(okDrv.sent), observedCount())
	}
	resetObserved()

	// 渠道级 Switches 过滤「整理入库」（全局为 all）：有外部转发插件时放行 Success=true, Delivered=0；无外部转发插件时 Success=false
	resSwitchFwd, errSwitchFwd := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "整理入库",
		Title: "被内置渠道开关过滤",
		Text:  "由外部转发接管",
	})
	if errSwitchFwd != nil || resSwitchFwd == nil || !resSwitchFwd.Success || resSwitchFwd.Delivered != 0 || observedCount() != 1 {
		t.Fatalf("渠道开关过滤且有外部转发时应 Success=true, Delivered=0，实际 res=%+v err=%v obs=%d", resSwitchFwd, errSwitchFwd, observedCount())
	}
	resetObserved()

	resSwitchNoFwd, errSwitchNoFwd := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "整理入库",
		Title: "被内置渠道开关过滤且无转发",
		Text:  "应失败",
	})
	if errSwitchNoFwd != nil || resSwitchNoFwd == nil || resSwitchNoFwd.Success {
		t.Fatalf("渠道开关过滤且无外部转发时应返回 Success=false, err=nil，实际 res=%+v err=%v", resSwitchNoFwd, errSwitchNoFwd)
	}
	resetObserved()

	// 内置渠道返回非 ErrChannelNotFound 错误：即使存在外部转发插件，严禁吞掉错误
	upstreamErr := errors.New("upstream gateway timeout")
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{
			Driver:   &failingNotifyDriver{name: "tg-fail", err: upstreamErr},
			Type:     "telegram",
			Switches: []string{"订阅"},
		}},
		notify.DefaultGlobalNotificationScopes(),
	)
	resFail, errFail := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "上游失败",
		Text:  "严禁吞错",
	})
	if !errors.Is(errFail, upstreamErr) || resFail == nil || resFail.Success {
		t.Fatalf("非 ErrChannelNotFound 上游错误必须原样透传，实际 res=%+v err=%v", resFail, errFail)
	}

	// Dispatcher 已关闭：ErrDispatcherClosed 必须原样透传
	if err := disp.Close(context.Background()); err != nil {
		t.Fatalf("Close Dispatcher 失败: %v", err)
	}
	resClosed, errClosed := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "已关闭分发器",
	})
	if !errors.Is(errClosed, notify.ErrDispatcherClosed) || resClosed == nil || resClosed.Success {
		t.Fatalf("ErrDispatcherClosed 必须原样透传，实际 res=%+v err=%v", resClosed, errClosed)
	}
}

func TestIssue657_DomainNotifyAdapterFallbackAndStatsOnlySenders(t *testing.T) {
	fwdCtx := withExternalNoticeForwarder(context.Background())

	t.Run("fallback_notification_sender", func(t *testing.T) {
		// 1. ErrChannelNotFound + 有外部转发 + 未指定渠道或 wechat -> Success=true, Delivered=0, err=nil
		adapter := DomainNotifyAdapter{Sender: &fallbackOnlyNotifySender{err: notify.ErrChannelNotFound}}
		for _, ch := range []string{"", "wechat", "wecom"} {
			res, err := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
				Channel: ch,
				MType:   "订阅",
				Title:   "fallback 外部转发",
			})
			if err != nil || res == nil || !res.Success || res.Delivered != 0 {
				t.Fatalf("fallback Sender(%q) 有外部转发时应 Success=true, Delivered=0, err=nil，实际 res=%+v err=%v", ch, res, err)
			}
		}

		// 2. 显式指定不支持转发的渠道 -> 原样报错
		resTG, errTG := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			Channel: "telegram",
			MType:   "订阅",
			Title:   "定向 telegram",
		})
		if !errors.Is(errTG, notify.ErrChannelNotFound) || resTG == nil || resTG.Success {
			t.Fatalf("fallback Sender 定向 telegram 应返回 ErrChannelNotFound，实际 res=%+v err=%v", resTG, errTG)
		}

		// 3. 无外部转发插件 -> 原样报错
		resNoFwd, errNoFwd := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
			MType: "订阅",
			Title: "无转发插件",
		})
		if !errors.Is(errNoFwd, notify.ErrChannelNotFound) || resNoFwd == nil || resNoFwd.Success {
			t.Fatalf("fallback Sender 无外部转发应返回 ErrChannelNotFound，实际 res=%+v err=%v", resNoFwd, errNoFwd)
		}

		// 4. SkipDispatchHook -> 原样报错
		resSkip, errSkip := adapter.SendMessage(withSkipNotifyDispatch(fwdCtx), pluginsdk.NotifyMessageRequest{
			MType: "订阅",
			Title: "防环跳过",
		})
		if !errors.Is(errSkip, notify.ErrChannelNotFound) || resSkip == nil || resSkip.Success {
			t.Fatalf("fallback Sender skipDispatch 应返回 ErrChannelNotFound，实际 res=%+v err=%v", resSkip, errSkip)
		}

		// 5. 其他错误必须透传
		otherErr := errors.New("network unreachable")
		errAdapter := DomainNotifyAdapter{Sender: &fallbackOnlyNotifySender{err: otherErr}}
		resOther, errOther := errAdapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			MType: "订阅",
			Title: "网络故障",
		})
		if !errors.Is(errOther, otherErr) || resOther == nil || resOther.Success {
			t.Fatalf("fallback Sender 非 ErrChannelNotFound 错误必须透传，实际 res=%+v err=%v", resOther, errOther)
		}

		// 6. 正常发送 -> Delivered=1
		okAdapter := DomainNotifyAdapter{Sender: &fallbackOnlyNotifySender{id: "fb-1"}}
		resOK, errOK := okAdapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			MType: "订阅",
			Title: "正常发送",
		})
		if errOK != nil || resOK == nil || !resOK.Success || resOK.Delivered != 1 || resOK.MessageID != "fb-1" {
			t.Fatalf("fallback Sender 正常发送异常，实际 res=%+v err=%v", resOK, errOK)
		}
	})

	t.Run("stats_only_notification_sender", func(t *testing.T) {
		wrappedErr := fmt.Errorf("%w: wechat", domain.ErrNotifyChannelNotFound)
		adapter := DomainNotifyAdapter{Sender: &statsOnlyNotifySender{err: wrappedErr}}

		resWechat, errWechat := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			Channel: "wechat",
			MType:   "订阅",
			Title:   "stats-only wechat",
		})
		if errWechat != nil || resWechat == nil || !resWechat.Success || resWechat.Delivered != 0 {
			t.Fatalf("stats-only Sender(wechat) 有外部转发时应 Success=true, Delivered=0，实际 res=%+v err=%v", resWechat, errWechat)
		}

		resTG, errTG := adapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			Channel: "telegram",
			MType:   "订阅",
			Title:   "stats-only telegram",
		})
		if !errors.Is(errTG, domain.ErrNotifyChannelNotFound) || resTG == nil || resTG.Success {
			t.Fatalf("stats-only Sender(telegram) 应返回 ErrNotifyChannelNotFound，实际 res=%+v err=%v", resTG, errTG)
		}

		otherErr := errors.New("bad request")
		errAdapter := DomainNotifyAdapter{Sender: &statsOnlyNotifySender{err: otherErr}}
		resOther, errOther := errAdapter.SendMessage(fwdCtx, pluginsdk.NotifyMessageRequest{
			MType: "订阅",
			Title: "stats-only error",
		})
		if !errors.Is(errOther, otherErr) || resOther == nil || resOther.Success {
			t.Fatalf("stats-only Sender 非 ErrChannelNotFound 错误必须透传，实际 res=%+v err=%v", resOther, errOther)
		}
	})
}

func TestIssue657_HostBridgeNotifySendWithExternalForwarder(t *testing.T) {
	bus := eventbus.New(8)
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
	// 无任何内置通知渠道，默认全局范围（订阅=all，插件=admin）
	disp.ReplaceAllWithScopes(nil, notify.DefaultGlobalNotificationScopes())

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:  tmpDir,
		ConfigDir:   tmpDir,
		CoreVersion: "v1.0.19",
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
		if r.URL.Path != "/_internal/event" || r.Header.Get(pluginsdk.HeaderPluginToken) != "tok-forwarder-657" {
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
			ID:          "mock-forwarder",
			Name:        "Mock Forwarder",
			Version:     "1.0.0",
			Events:      []string{pluginsdk.EventNoticeMessage},
			Permissions: []string{pluginsdk.PermNotifyRead, pluginsdk.PermNotifySend},
		},
		grants: &PluginGrantRecord{
			PluginID: "mock-forwarder",
			Granted:  []string{pluginsdk.PermNotifyRead, pluginsdk.PermNotifySend},
		},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(forwarderSrv, "tok-forwarder-657"),
	}
	evCh, evCancel, evDone := mgr.startPluginEventWorker(mpForwarder)
	mpForwarder.eventCh, mpForwarder.eventCancel, mpForwarder.eventDone = evCh, evCancel, evDone
	defer func() {
		evCancel()
		<-evDone
	}()

	mpSender := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "mock-sender",
			Name:        "Mock Sender",
			Version:     "1.0.0",
			Permissions: []string{pluginsdk.PermNotifySend},
		},
		grants: &PluginGrantRecord{
			PluginID: "mock-sender",
			Granted:  []string{pluginsdk.PermNotifySend},
		},
		state:   StateRunning,
		enabled: true,
	}

	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(mpForwarder.manifest.ID)] = mpForwarder
	mgr.plugins[normalizePluginIDKey(mpSender.manifest.ID)] = mpSender
	mgr.mu.Unlock()
	mgr.registerPluginToken(mpSender, "tok-sender-657")
	mgr.registerPluginToken(mpForwarder, "tok-forwarder-657")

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
			t.Fatalf("%s 不应向 mock-forwarder 推送 notice.message，实际收到 %+v", label, ev)
		case <-time.After(60 * time.Millisecond):
		}
	}

	// 1. 无内置渠道 + 运行中的 mock-forwarder + 订阅通知：返回 Success=true, Delivered=0，且 mock-forwarder 真实收到 notice.message
	respOK := postNotify("tok-sender-657", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "电视剧更新",
		Text:  "第 5 集已更新",
	})
	if !respOK.Success || respOK.Delivered != 0 || respOK.Message != "" {
		t.Fatalf("无内置渠道但有 mock-forwarder 时应返回 Success=true, Delivered=0，实际 resp=%+v", respOK)
	}
	select {
	case ev := <-forwardedCh:
		if ev.Type != pluginsdk.EventNoticeMessage || ev.Payload["title"] != "电视剧更新" {
			t.Fatalf("mock-forwarder 收到的事件异常: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待 mock-forwarder 接收 notice.message 超时")
	}

	// 2. 无内置渠道 + 显式指定未注册内置渠道 telegram：不广播且返回 Success=false
	respExplicit := postNotify("tok-sender-657", pluginsdk.NotifyMessageRequest{
		Channel: "telegram",
		MType:   "订阅",
		Title:   "仅发未注册 TG",
		Text:    "应失败",
	})
	if respExplicit.Success || !strings.Contains(respExplicit.Message, notify.ErrChannelNotFound.Error()) {
		t.Fatalf("显式指定未注册 telegram 渠道应返回 Success=false 含未注册提示，实际 resp=%+v", respExplicit)
	}
	expectNoEvent("显式指定未注册 telegram")

	// 3. 无内置渠道 + 默认 admin 分类（「插件」）：不广播且返回 Success=false
	respAdmin := postNotify("tok-sender-657", pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "默认 admin 分类",
		Text:  "不广播",
	})
	if respAdmin.Success || !strings.Contains(respAdmin.Message, notify.ErrChannelNotFound.Error()) {
		t.Fatalf("默认 admin 分类在无内置渠道时应返回 Success=false，实际 resp=%+v", respAdmin)
	}
	expectNoEvent("默认 admin 分类")

	// 4. 转发插件自身调用 notify/send（防环 skipDispatch=true）：不广播且返回 Success=false
	respSelf := postNotify("tok-forwarder-657", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "防环测试",
		Text:  "不应自激",
	})
	if respSelf.Success || !strings.Contains(respSelf.Message, notify.ErrChannelNotFound.Error()) {
		t.Fatalf("转发插件自身调用 notify/send 应触发防环并返回 Success=false，实际 resp=%+v", respSelf)
	}
	expectNoEvent("转发插件自身调用防环")

	// 5. 停止 mock-forwarder（无运行中的外部转发插件）：返回 Success=false「通知渠道未注册」
	mpForwarder.mu.Lock()
	mpForwarder.state = StateStopped
	mpForwarder.mu.Unlock()
	respStopped := postNotify("tok-sender-657", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "无运行转发插件",
		Text:  "应报错",
	})
	if respStopped.Success || !strings.Contains(respStopped.Message, notify.ErrChannelNotFound.Error()) {
		t.Fatalf("无运行中外部转发插件时应返回 Success=false 含未注册提示，实际 resp=%+v", respStopped)
	}
	expectNoEvent("停止 mock-forwarder")

	// 6. 恢复运行并注册内置渠道：正常送达内置渠道（Delivered=1）同时广播给 mock-forwarder
	mpForwarder.mu.Lock()
	mpForwarder.state = StateRunning
	mpForwarder.mu.Unlock()
	builtInDrv := &stubNotifyDriver{name: "tg-main"}
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{
			Driver:   builtInDrv,
			Type:     "telegram",
			Switches: []string{"订阅"},
		}},
		notify.DefaultGlobalNotificationScopes(),
	)
	respBuiltIn := postNotify("tok-sender-657", pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: "内置与转发双达",
		Text:  "正文",
	})
	if !respBuiltIn.Success || respBuiltIn.Delivered != 1 || respBuiltIn.MessageID != "m-1" {
		t.Fatalf("已有内置渠道时应返回 Success=true, Delivered=1，实际 resp=%+v", respBuiltIn)
	}
	if len(builtInDrv.sent) != 1 {
		t.Fatalf("内置渠道应收到 1 条通知，实际=%d", len(builtInDrv.sent))
	}
	select {
	case ev := <-forwardedCh:
		if ev.Type != pluginsdk.EventNoticeMessage || ev.Payload["title"] != "内置与转发双达" {
			t.Fatalf("mock-forwarder 收到的事件异常: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待 mock-forwarder 接收内置并发广播事件超时")
	}
}
