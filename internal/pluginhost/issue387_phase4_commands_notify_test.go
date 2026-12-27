package pluginhost

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue387Phase4_HostFeaturesDeclaresPhase4Capabilities(t *testing.T) {
	mgr, err := NewManager(Config{
		PluginsDir: t.TempDir(),
		ConfigDir:  t.TempDir(),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	features := mgr.HostFeatures()
	has := func(want string) bool {
		for _, f := range features {
			if f == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{
		pluginsdk.HostFeaturePluginCommands,
		pluginsdk.HostFeatureStructuredNotify,
		pluginsdk.HostFeaturePluginNoticeTypes,
	} {
		if !has(want) {
			t.Fatalf("HostFeatures 缺少 %s: %v", want, features)
		}
	}
}

func TestIssue387Phase4_CommandRegistryPriorityAndTargetedDispatch(t *testing.T) {
	mgr, err := NewManager(Config{
		PluginsDir: t.TempDir(),
		ConfigDir:  t.TempDir(),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	chA := make(chan pluginsdk.PluginEvent, 8)
	chB := make(chan pluginsdk.PluginEvent, 8)
	chOther := make(chan pluginsdk.PluginEvent, 8)

	mgr.mu.Lock()
	mgr.plugins["PlugHigh"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:    "PlugHigh",
			Name:  "高优插件",
			Order: 10,
			Commands: []pluginsdk.PluginCommandSpec{
				{Cmd: "/sa_check", Action: "high_check", Desc: "高优检查", Data: map[string]any{"scope": "fast", "secret": "drop_me"}},
				{Cmd: "/help", Action: "hijack_help", Desc: "非法保留命令"},
			},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: chA,
	}
	mgr.plugins["PlugLow"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:    "PlugLow",
			Name:  "低优插件",
			Order: 20,
			Commands: []pluginsdk.PluginCommandSpec{
				{Cmd: "/sa_check", Action: "low_check", Desc: "冲突低优检查"},
				{Cmd: "/sa_only_low", Action: "only_low", Desc: "仅低优插件命令"},
			},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: chB,
	}
	mgr.plugins["PlugOther"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:     "PlugOther",
			Name:   "无关插件",
			Order:  30,
			Events: []string{pluginsdk.EventPluginAction},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: chOther,
	}
	mgr.mu.Unlock()

	cmds := mgr.ListPluginCommands()
	if len(cmds) != 2 {
		t.Fatalf("期望 2 条去重有效命令（/help 必须被过滤，/sa_check 仅保留胜出者），实际 %d: %+v", len(cmds), cmds)
	}
	if cmds[0].Command != "/sa_check" || cmds[0].PluginID != "PlugHigh" || cmds[0].Action != "high_check" {
		t.Fatalf("命令冲突优先级裁决错误: %+v", cmds[0])
	}
	if cmds[1].Command != "/sa_only_low" || cmds[1].PluginID != "PlugLow" {
		t.Fatalf("第二条命令注册异常: %+v", cmds[1])
	}

	// 精准投递：只有 PlugHigh 收到 plugin.action，PlugLow 与 PlugOther 均不收到
	reg, matched, derr := mgr.DispatchPluginCommand(context.Background(), PluginCommandDispatchInput{
		Command:  "/sa_check",
		Args:     "sub=42",
		RawText:  "/sa_check sub=42",
		Channel:  "telegram",
		UserID:   "10001",
		Username: "tester",
		ChatID:   "10001",
	})
	if !matched || derr != nil || reg == nil || reg.PluginID != "PlugHigh" {
		t.Fatalf("DispatchPluginCommand 路由失败: reg=%+v matched=%v err=%v", reg, matched, derr)
	}

	select {
	case ev := <-chA:
		if ev.Type != pluginsdk.EventPluginAction {
			t.Fatalf("期望事件类型为 plugin.action，实际 %s", ev.Type)
		}
		if ev.Payload["plugin_id"] != "PlugHigh" || ev.Payload["command"] != "/sa_check" || ev.Payload["args"] != "sub=42" {
			t.Fatalf("plugin.action 载荷不符合预期: %#v", ev.Payload)
		}
		dataMap, _ := ev.Payload["data"].(map[string]any)
		if dataMap["scope"] != "fast" {
			t.Fatalf("默认 data 未透传: %#v", dataMap)
		}
		if _, leaked := dataMap["secret"]; leaked {
			t.Fatalf("敏感键 secret 未从 command.data 清洗: %#v", dataMap)
		}
	default:
		t.Fatal("目标插件 PlugHigh 未收到 plugin.action 事件")
	}

	select {
	case ev := <-chB:
		t.Fatalf("冲突落败插件 PlugLow 不应收到事件: %+v", ev)
	default:
	}
	select {
	case ev := <-chOther:
		t.Fatalf("无关插件 PlugOther 不应收到精准定向的 plugin.action 事件: %+v", ev)
	default:
	}

	// events/emit 严禁伪造宿主保留事件 plugin.action
	if !isHostReservedEvent(pluginsdk.EventPluginAction) {
		t.Fatal("plugin.action 必须属于宿主保留事件")
	}
	if _, err := mgr.validatePluginEmitEvent(mgr.plugins["PlugHigh"], pluginsdk.EventPluginAction); err == nil {
		t.Fatal("期望拦截插件通过 events/emit 伪造 plugin.action")
	}
}

type phase4CaptureNotifySender struct {
	lastMsg domain.NotificationMessage
	calls   int
}

func (c *phase4CaptureNotifySender) Send(_ context.Context, msg domain.NotificationMessage) (string, error) {
	c.lastMsg = msg
	c.calls++
	return "msg-1", nil
}

func (c *phase4CaptureNotifySender) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return nil
}

func TestIssue387Phase4_DomainNotifyAdapterStructuredTemplateAndFallback(t *testing.T) {
	sender := &phase4CaptureNotifySender{}
	var capturedNoticeType string
	var capturedVars map[string]any

	adapter := DomainNotifyAdapter{
		Sender: sender,
		TemplateRenderer: func(_ context.Context, noticeType string, vars map[string]any) (*RenderedPluginTemplate, bool, error) {
			capturedNoticeType = noticeType
			capturedVars = vars
			if noticeType == "plugin:SubAssist:pending" {
				return &RenderedPluginTemplate{
					Title:    "自定义模板标题：" + anyToString(vars["title_year"]),
					Text:     "自定义原因：" + anyToString(vars["reason"]),
					RichHTML: "<p><b>自定义富文本</b></p>",
				}, true, nil
			}
			return nil, false, nil
		},
	}

	// 1. 传入短名 notice_type + 含危险键与 NaN 的 template_vars -> 自动补全 plugin:SubAssist:pending 并命中自定义模板
	ctx := withNotifyCallerPluginID(context.Background(), "SubAssist")
	resp, err := adapter.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		NoticeType: "pending",
		TemplateVars: map[string]any{
			"title_year": "示例剧集 (2025)",
			"reason":     "总集数滞后",
			"__proto__":  "evil",
			"passkey":    "secret",
			"bad_float":  math.NaN(),
		},
		Content: &pluginsdk.NotificationContent{
			Title: "回退标题",
			Fields: []pluginsdk.NotificationField{
				{Label: "状态", Value: "待定"},
			},
		},
	})
	if err != nil || !resp.Success {
		t.Fatalf("SendMessage 失败: resp=%+v err=%v", resp, err)
	}
	if capturedNoticeType != "plugin:SubAssist:pending" {
		t.Fatalf("短名 notice_type 未正确补全归属: %q", capturedNoticeType)
	}
	if _, ok := capturedVars["__proto__"]; ok {
		t.Fatal("template_vars 未过滤 __proto__")
	}
	if _, ok := capturedVars["passkey"]; ok {
		t.Fatal("template_vars 未过滤 passkey")
	}
	if _, ok := capturedVars["bad_float"]; ok {
		t.Fatal("template_vars 未过滤 NaN")
	}
	if sender.lastMsg.Title != "自定义模板标题：示例剧集 (2025)" || sender.lastMsg.RichHTML != "<p><b>自定义富文本</b></p>" {
		t.Fatalf("自定义模板渲染结果未生效: %+v", sender.lastMsg)
	}

	// 2. 未配置自定义模板时优雅回退到结构化 NotificationContent（且过滤危险链接）
	resp, err = adapter.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		NoticeType: "unconfigured_type",
		Content: &pluginsdk.NotificationContent{
			Title: "结构化回退标题",
			Fields: []pluginsdk.NotificationField{
				{Label: "状态", Value: "正常", Short: true},
			},
			Links: []pluginsdk.NotificationLink{
				{Label: "恶意", URL: "javascript:alert(1)"},
				{Label: "正常", URL: "https://example.com/ok"},
			},
			ImagePolicy: pluginsdk.NotificationImagePolicyOmit,
		},
		Image: "https://example.com/should_omit.jpg",
	})
	if err != nil || !resp.Success {
		t.Fatalf("回退发送失败: resp=%+v err=%v", resp, err)
	}
	if sender.lastMsg.Title != "结构化回退标题" || !strings.Contains(sender.lastMsg.Text, "状态：正常") {
		t.Fatalf("结构化内容纯文本兜底异常: %+v", sender.lastMsg)
	}
	if sender.lastMsg.Content == nil || len(sender.lastMsg.Content.Links) != 1 || sender.lastMsg.Content.Links[0].URL != "https://example.com/ok" {
		t.Fatalf("结构化内容链接过滤异常: %+v", sender.lastMsg.Content)
	}
	if sender.lastMsg.Image != "" {
		t.Fatalf("image_policy=omit 未清空图片: %q", sender.lastMsg.Image)
	}

	// 3. 禁止跨插件冒充或覆盖内置系统通知类型
	if _, ok := NormalizePluginNoticeTypeForCaller("PlugA", "plugin:PlugB:pending"); ok {
		t.Fatal("应拒绝 PlugA 冒充 PlugB 的 notice_type")
	}
	if _, ok := NormalizePluginNoticeTypeForCaller("PlugA", "downloadAdded"); ok {
		t.Fatal("应拒绝插件覆盖内置 downloadAdded 通知类型")
	}
}
