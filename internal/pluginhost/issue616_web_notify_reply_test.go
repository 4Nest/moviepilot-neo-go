package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue616_DomainNotifyAdapterWebChannel(t *testing.T) {
	disp := notify.NewDispatcher(notify.QueueOptions{Capacity: 16})
	tgDrv := &stubNotifyDriver{name: "tg-main"}
	disp.ReplaceAllWithMeta(
		[]notify.ChannelRegistration{{
			Driver:   tgDrv,
			Type:     "telegram",
			Switches: []string{"插件", "其它", "系统"},
		}},
		nil,
	)

	var (
		hookMu   sync.Mutex
		hookMsgs []domain.NotificationMessage
	)
	disp.SetOnDispatch(func(msg domain.NotificationMessage) {
		hookMu.Lock()
		hookMsgs = append(hookMsgs, msg)
		hookMu.Unlock()
	})

	var written []WebMessageInput
	var writeErr error
	adapter := DomainNotifyAdapter{
		Sender: disp,
		WebMessageWriter: func(_ context.Context, msg WebMessageInput) error {
			if writeErr != nil {
				return writeErr
			}
			written = append(written, msg)
			return nil
		},
	}

	// 1. channel="web"（仅传 Title、Text 为空，带调用插件上下文），应直接落库且不触达外部渠道与 OnDispatch hook
	ctxWithPlugin := withNotifyCallerPluginID(context.Background(), "SiteDailyStatistic")
	res1, err := adapter.SendMessage(ctxWithPlugin, pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "开始刷新站点数据...",
		Text:    "",
		UserID:  "alice",
		ChatID:  "alice_chat",
	})
	if err != nil {
		t.Fatalf("channel=web 不应返回错误: %v", err)
	}
	if res1 == nil || !res1.Success || res1.Delivered != 1 || res1.ChatID != "alice" || res1.Source != "SiteDailyStatistic" {
		t.Fatalf("channel=web 响应异常: %+v", res1)
	}
	if len(written) != 1 {
		t.Fatalf("期望写入 1 条 Web 消息，实际=%d", len(written))
	}
	got1 := written[0]
	if got1.Channel != "web" || got1.Action != 1 || got1.Source != "SiteDailyStatistic" ||
		got1.MType != "插件" || got1.Title != "开始刷新站点数据..." || got1.Text != "" || got1.UserID != "alice" {
		t.Fatalf("channel=web 写入字段异常: %+v", got1)
	}

	// 2. 大小写变体 " Web "、UserID 为空回退 ChatID、显式 Source/MType/Image/Link、且外部 Sender==nil 仍应成功
	webOnlyAdapter := DomainNotifyAdapter{
		Sender: nil,
		WebMessageWriter: func(_ context.Context, msg WebMessageInput) error {
			written = append(written, msg)
			return nil
		},
	}
	res2, err := webOnlyAdapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: " Web ",
		Source:  "CustomSource",
		MType:   "站点",
		Title:   "刷新完成",
		Text:    "共更新 3 个站点统计",
		Image:   "https://example.com/poster.jpg",
		Link:    "https://example.com/report",
		UserID:  "",
		ChatID:  "bob",
	})
	if err != nil || res2 == nil || !res2.Success || res2.Delivered != 1 || res2.ChatID != "bob" || res2.Source != "CustomSource" {
		t.Fatalf("channel=' Web ' 响应异常: res=%+v err=%v", res2, err)
	}
	got2 := written[1]
	if got2.Channel != "web" || got2.Action != 1 || got2.Source != "CustomSource" ||
		got2.MType != "站点" || got2.Title != "刷新完成" || got2.Text != "共更新 3 个站点统计" ||
		got2.Image != "https://example.com/poster.jpg" || got2.Link != "https://example.com/report" ||
		got2.UserID != "bob" {
		t.Fatalf("channel=' Web ' 写入字段异常: %+v", got2)
	}

	// 3. 结构化 Content 兜底与缺省 Source 回退 "plugin"
	res3, err := webOnlyAdapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "WEB",
		Content: &pluginsdk.NotificationContent{
			Title:   "结构化回执",
			Summary: "正文来自 Content",
			Links:   []pluginsdk.NotificationLink{{Label: "详情", URL: "https://example.com/detail"}},
		},
		ChatID: "charlie",
	})
	if err != nil || res3 == nil || !res3.Success || res3.Source != "plugin" {
		t.Fatalf("结构化 Content Web 回执异常: res=%+v err=%v", res3, err)
	}
	got3 := written[2]
	if got3.Source != "plugin" || got3.Title != "结构化回执" || !strings.Contains(got3.Text, "正文来自 Content") ||
		got3.Link != "https://example.com/detail" || got3.UserID != "charlie" || got3.Action != 1 {
		t.Fatalf("结构化 Content 落库字段异常: %+v", got3)
	}

	// 确认以上 Web 渠道发送完全没有触达外部通知驱动或 OnDispatch hook
	if len(tgDrv.sent) != 0 {
		t.Fatalf("channel=web 不应触达外部渠道，实际 sent=%+v", tgDrv.sent)
	}
	hookMu.Lock()
	hookLen := len(hookMsgs)
	hookMu.Unlock()
	if hookLen != 0 {
		t.Fatalf("channel=web 不应触发 OnDispatch hook，实际=%d", hookLen)
	}

	// 4. 异常路径：标题与正文均为空时拒绝写入
	resEmpty, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "   ",
		Text:    "\t\n",
		UserID:  "alice",
	})
	if err != nil || resEmpty == nil || resEmpty.Success || !strings.Contains(resEmpty.Message, "不能同时为空") {
		t.Fatalf("空标题与空正文应返回 Success=false，实际 res=%+v err=%v", resEmpty, err)
	}
	if len(written) != 3 {
		t.Fatalf("空消息不应触发 WebMessageWriter，实际写入=%d", len(written))
	}

	// 5. 异常路径：未配置 WebMessageWriter 时明确返回 Success=false（不静默成功）
	unconfiguredAdapter := DomainNotifyAdapter{Sender: disp}
	resUnconf, err := unconfiguredAdapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "未配置存储",
		UserID:  "alice",
	})
	if err != nil || resUnconf == nil || resUnconf.Success || !strings.Contains(resUnconf.Message, "Web 消息存储未配置") {
		t.Fatalf("未配置 WebMessageWriter 应返回 Success=false，实际 res=%+v err=%v", resUnconf, err)
	}

	// 6. 异常路径：持久化写入失败返回 Success=false 且透传错误
	writeErr = errors.New("disk full")
	resFail, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "写库失败测试",
		UserID:  "alice",
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("期望透传写入错误 %v，实际 err=%v", writeErr, err)
	}
	if resFail == nil || resFail.Success || !strings.Contains(resFail.Message, "disk full") {
		t.Fatalf("写库失败应返回 Success=false 并含错误信息，实际 res=%+v", resFail)
	}
	writeErr = nil

	// 7. 外部渠道行为不受影响：telegram 正常投递，未知外部渠道仍返回 ErrChannelNotFound，且不触发 WebMessageWriter
	resTG, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "telegram",
		MType:   "插件",
		Title:   "外部渠道测试",
		Text:    "发往 telegram",
	})
	if err != nil || resTG == nil || !resTG.Success || resTG.Delivered != 1 {
		t.Fatalf("telegram 外部渠道行为受损: res=%+v err=%v", resTG, err)
	}
	if len(tgDrv.sent) != 1 || len(written) != 3 {
		t.Fatalf("telegram 应仅走外部驱动不写 Web 存储，tg=%d web=%d", len(tgDrv.sent), len(written))
	}

	resUnknown, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		Channel: "unknown_channel",
		MType:   "插件",
		Title:   "未知渠道测试",
	})
	if !errors.Is(err, notify.ErrChannelNotFound) {
		t.Fatalf("未知外部渠道应返回 ErrChannelNotFound，实际 err=%v", err)
	}
	if resUnknown == nil || resUnknown.Success {
		t.Fatalf("未知外部渠道应返回 Success=false，实际 res=%+v", resUnknown)
	}
}

func TestIssue616_HostBridgeNotifySendWebChannel(t *testing.T) {
	var (
		mu       sync.Mutex
		written  []WebMessageInput
		writeErr error
	)
	disp := notify.NewDispatcher(notify.QueueOptions{Capacity: 16})
	mgr, err := NewManager(Config{
		PluginsDir: t.TempDir(),
		ConfigDir:  t.TempDir(),
		Superuser:  "admin",
	}, Capabilities{
		Notify: DomainNotifyAdapter{
			Sender: disp,
			WebMessageWriter: func(_ context.Context, msg WebMessageInput) error {
				mu.Lock()
				defer mu.Unlock()
				if writeErr != nil {
					return writeErr
				}
				written = append(written, msg)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	// 已授权 notify.send 的插件与未授权插件
	grantedMP := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "SiteDailyStatistic",
			Permissions: []string{pluginsdk.PermNotifySend},
		},
		grants: &PluginGrantRecord{
			PluginID: "SiteDailyStatistic",
			Granted:  []string{pluginsdk.PermNotifySend},
		},
	}
	deniedMP := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "NoNotifyPlug",
			Permissions: []string{},
		},
		grants: &PluginGrantRecord{
			PluginID: "NoNotifyPlug",
			Granted:  []string{},
		},
	}
	mgr.registerPluginToken(grantedMP, "tok-granted-616")
	mgr.registerPluginToken(deniedMP, "tok-denied-616")
	handler := mgr.buildHostBridgeHandler()

	postNotify := func(tok string, payload pluginsdk.NotifyMessageRequest) (*httptest.ResponseRecorder, pluginsdk.NotifySendResponse) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/notify/send", bytes.NewReader(raw))
		req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var resp pluginsdk.NotifySendResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec, resp
	}

	// 1. 未授 PermNotifySend 权限时，channel="web" 仍必须返回 403
	recDenied, _ := postNotify("tok-denied-616", pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "越权测试",
		UserID:  "admin",
	})
	if recDenied.Code != http.StatusForbidden {
		t.Fatalf("未授权插件调用 /host/v1/notify/send(web) 应返回 403，实际=%d body=%s", recDenied.Code, recDenied.Body.String())
	}

	// 2. 已授权插件发送 channel="web"（不显式传 Source），自动填充插件 ID 并落库成功
	recOK, respOK := postNotify("tok-granted-616", pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "开始刷新站点数据...",
		Text:    "",
		UserID:  "admin",
		ChatID:  "admin",
	})
	if recOK.Code != http.StatusOK || !respOK.Success || respOK.Delivered != 1 || respOK.Source != "SiteDailyStatistic" || respOK.ChatID != "admin" {
		t.Fatalf("已授权插件 /host/v1/notify/send(web) 异常: code=%d resp=%+v body=%s", recOK.Code, respOK, recOK.Body.String())
	}
	mu.Lock()
	if len(written) != 1 || written[0].Source != "SiteDailyStatistic" || written[0].Channel != "web" || written[0].Action != 1 || written[0].MType != "插件" {
		t.Fatalf("桥接落库字段异常: %+v", written)
	}
	writeErr = errors.New("db write timeout")
	mu.Unlock()

	// 3. 落库失败时桥接返回 Success=false 且透传错误，不静默成功
	recFail, respFail := postNotify("tok-granted-616", pluginsdk.NotifyMessageRequest{
		Channel: "web",
		Title:   "超时回执",
		UserID:  "admin",
	})
	if recFail.Code != http.StatusOK || respFail.Success || !strings.Contains(respFail.Message, "db write timeout") {
		t.Fatalf("写库失败应返回 success=false 并透传错误: code=%d resp=%+v body=%s", recFail.Code, respFail, recFail.Body.String())
	}
}
