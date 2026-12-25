package pluginhost

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubNotifyDriver struct {
	name string
	sent []domain.NotificationMessage
}

func (s *stubNotifyDriver) Name() string { return s.name }
func (s *stubNotifyDriver) Send(_ context.Context, msg domain.NotificationMessage) (string, error) {
	s.sent = append(s.sent, msg)
	return "m-1", nil
}
func (s *stubNotifyDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }

func TestDomainNotifyAdapter_ReportsZeroDeliveryAndNormalizesCategories(t *testing.T) {
	disp := notify.NewDispatcher(notify.QueueOptions{})
	drv := &stubNotifyDriver{name: "通知1"}
	disp.ReplaceAllWithMeta(
		[]notify.ChannelRegistration{{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"资源下载", "整理入库", "订阅", "站点", "媒体服务器", "手动处理", "插件", "其它"},
		}},
		nil,
	)

	adapter := DomainNotifyAdapter{Sender: disp}

	// 1. 标准 "插件" 分类正常送达
	res, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "光影年鉴",
		Text:  "年度战报正文",
	})
	if err != nil || res == nil || !res.Success || res.Delivered != 1 {
		t.Fatalf("expected plugin category delivered=1, got res=%+v err=%v", res, err)
	}

	// 2. 兼容历史 "系统通知" 归一化至 "其它" 正常送达
	resSys, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "系统通知",
		Title: "系统提醒",
		Text:  "兼容老分类",
	})
	if err != nil || resSys == nil || !resSys.Success || resSys.Delivered != 1 {
		t.Fatalf("expected 系统通知 normalized to 其它 and delivered=1, got res=%+v err=%v", resSys, err)
	}

	// 3. 当渠道关闭了 "插件" 开关且无外部通知转发插件时，绝不静默返回 Success=true
	disp.ReplaceAllWithMeta(
		[]notify.ChannelRegistration{{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"整理入库"},
		}},
		nil,
	)
	resBlocked, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "被过滤的战报",
		Text:  "不应静默成功",
	})
	if err != nil {
		t.Fatalf("unexpected hard error on filtered delivery: %v", err)
	}
	if resBlocked == nil || resBlocked.Success || !strings.Contains(resBlocked.Message, "没有匹配的可发送通知渠道") {
		t.Fatalf("expected explicit Success=false when delivered=0, got res=%+v", resBlocked)
	}

	// 4. 若存在外部 notice.message 转发插件（如 WeChatForward），则允许走外部转发不误报失败
	resForwarded, err := adapter.SendMessage(withExternalNoticeForwarder(context.Background()), pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "外部转发战报",
		Text:  "应放行给外部转发插件",
	})
	if err != nil || resForwarded == nil || !resForwarded.Success {
		t.Fatalf("expected Success=true with external forwarder, got res=%+v err=%v", resForwarded, err)
	}
}

type stubAdminNotifyDriver struct {
	stubNotifyDriver
	admins []string
}

func (s *stubAdminNotifyDriver) ResolveAdminTargets(_ notify.AdminRecipients) []string {
	return s.admins
}

func TestDomainNotifyAdapter_EmptyMTypeDefaultsToPluginAndRespectsAdminScope(t *testing.T) {
	disp := notify.NewDispatcher(notify.QueueOptions{})
	drv := &stubAdminNotifyDriver{
		stubNotifyDriver: stubNotifyDriver{name: "tg-channel"},
		admins:           []string{"88001"},
	}
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{Driver: drv, Type: "telegram"}},
		map[string]notify.NotificationScope{
			"系统": notify.NotificationScopeAdmin,
		},
	)

	adapter := DomainNotifyAdapter{Sender: disp}
	res, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "",
		Title: "未填分类的插件通知",
		Text:  "应自动归入插件并继承系统仅管理员策略",
	})
	if err != nil || res == nil || !res.Success || res.Delivered != 1 {
		t.Fatalf("expected admin-only delivery=1, got res=%+v err=%v", res, err)
	}
	if len(drv.sent) != 1 || drv.sent[0].MType != "插件" || drv.sent[0].UserID != "88001" {
		t.Fatalf("expected MType=插件 and UserID=88001 (never broadcast to channel), got %+v", drv.sent)
	}
}

func TestDomainNotifyAdapter_CustomMTypeInheritsAdminScopeAndRespectsExplicitConfig(t *testing.T) {
	disp := notify.NewDispatcher(notify.QueueOptions{Capacity: 16})
	var drvMu sync.Mutex
	drv := &stubAdminNotifyDriver{
		stubNotifyDriver: stubNotifyDriver{name: "tg-public"},
		admins:           []string{"88001"},
	}

	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{Driver: drv, Type: "telegram", Switches: nil}},
		notify.DefaultGlobalNotificationScopes(),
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

	adapter := DomainNotifyAdapter{Sender: disp}
	ctx := context.Background()

	// 1. 默认「系统=admin」基线下，插件传入任意非空自定义 MType 必须继承「插件 -> 系统 = admin」：
	//    仅私聊管理员 88001，绝不发往公开默认目标(UserID="")，且绝不触发 OnDispatch 外部转发 hook。
	resCustom, err := adapter.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		MType: "MyCustomPluginMType",
		Title: "自定义 MType 插件通知",
		Text:  "must inherit admin scope",
	})
	if err != nil || resCustom == nil || !resCustom.Success || resCustom.Delivered != 1 {
		t.Fatalf("自定义 MType 在有管理员目标时应定向管理员送达 1 次: res=%+v err=%v", resCustom, err)
	}
	drvMu.Lock()
	if len(drv.sent) != 1 || drv.sent[0].UserID != "88001" {
		t.Fatalf("自定义 MType 必须仅发管理员 88001，严禁发公开渠道，实际 sent=%+v", drv.sent)
	}
	drv.sent = nil
	drvMu.Unlock()
	hookMu.Lock()
	if len(hookMsgs) != 0 {
		t.Fatalf("默认 admin 基线下自定义 MType 严禁触发 OnDispatch 外部转发，实际 hook=%d", len(hookMsgs))
	}
	hookMu.Unlock()

	// 2. 无有效管理员目标时 Fail-Closed（delivered=0，0 公开投递，0 外部转发）
	drv.admins = nil
	resNoAdmin, err := adapter.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		MType: "MyCustomPluginMType",
		Title: "无管理员应 Fail-Closed",
		Text:  "never leak to public",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resNoAdmin == nil || resNoAdmin.Success || resNoAdmin.Delivered != 0 {
		t.Fatalf("无管理员目标时应 Fail-Closed 跳过，实际 res=%+v", resNoAdmin)
	}
	if len(drv.sent) != 0 {
		t.Fatalf("无管理员目标时不应向公开渠道投递，实际 sent=%+v", drv.sent)
	}
	hookMu.Lock()
	if len(hookMsgs) != 0 {
		t.Fatalf("无管理员目标时不应触发 OnDispatch hook，实际=%d", len(hookMsgs))
	}
	hookMu.Unlock()

	// 3. 管理员在 NotificationSwitchs 显式配置该自定义 MType 为 all 时，严格尊重显式配置
	drv.admins = []string{"88001"}
	explicitAll := notify.DefaultGlobalNotificationScopes()
	explicitAll["MyCustomPluginMType"] = notify.NotificationScopeAll
	disp.SetGlobalScopes(explicitAll)

	resExplicit, err := adapter.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		MType: "MyCustomPluginMType",
		Title: "显式公开自定义分类",
		Text:  "explicitly allowed",
	})
	if err != nil || resExplicit == nil || !resExplicit.Success || resExplicit.Delivered != 1 {
		t.Fatalf("显式配置为 all 的自定义 MType 应正常送达，实际 res=%+v err=%v", resExplicit, err)
	}
	if len(drv.sent) != 1 || drv.sent[0].UserID != "" {
		t.Fatalf("显式配置为 all 后应发往公开默认目标(UserID=\"\")，实际 sent=%+v", drv.sent)
	}
	hookMu.Lock()
	if len(hookMsgs) != 1 {
		t.Fatalf("显式配置为 all 后应触发 OnDispatch hook 1 次，实际=%d", len(hookMsgs))
	}
	hookMsgs = nil
	hookMu.Unlock()
	drv.sent = nil

	// 4. 管理员将「插件」显式设为 off 时，未单独配置的自定义 MType 继承 off 被完全拦截
	pluginOff := notify.DefaultGlobalNotificationScopes()
	pluginOff["插件"] = notify.NotificationScopeOff
	disp.SetGlobalScopes(pluginOff)
	resPluginOff, err := adapter.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		MType: "AnotherCustomMType",
		Title: "继承插件 off",
		Text:  "should be dropped",
	})
	if err != nil || resPluginOff == nil || resPluginOff.Success || resPluginOff.Delivered != 0 || len(drv.sent) != 0 {
		t.Fatalf("插件=off 时自定义 MType 应继承 off 拦截，实际 res=%+v err=%v sent=%+v", resPluginOff, err, drv.sent)
	}
}
