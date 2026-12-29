package notify

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue535NormalizeV3MessageTypesAndKnownSet(t *testing.T) {
	// 上游 V3 MessageType 全部 9 项（中英文枚举与常见别名）均应有确定的归一化结果与内置分类归属
	cases := []struct {
		raw   string
		want  string
		known bool
	}{
		// 1. Download / 资源下载
		{"资源下载", "资源下载", true},
		{"Download", "资源下载", true},
		{"download", "资源下载", true},
		// 2. Organize / 整理入库
		{"整理入库", "整理入库", true},
		{"Organize", "整理入库", true},
		{"organize", "整理入库", true},
		// 3. Subscribe / 订阅
		{"订阅", "订阅", true},
		{"Subscribe", "订阅", true},
		{"subscribe", "订阅", true},
		// 4. SiteMessage / 站点
		{"站点", "站点", true},
		{"SiteMessage", "站点", true},
		{"sitemessage", "站点", true},
		// 5. MediaServer / 媒体服务器
		{"媒体服务器", "媒体服务器", true},
		{"MediaServer", "媒体服务器", true},
		{"mediaserver", "媒体服务器", true},
		// 6. Manual / 手动处理
		{"手动处理", "手动处理", true},
		{"Manual", "手动处理", true},
		{"manual", "手动处理", true},
		// 7. Plugin / 插件
		{"插件", "插件", true},
		{"Plugin", "插件", true},
		{"plugin", "插件", true},
		{"插件消息", "插件", true},
		// 8. Agent / 智能体
		{"智能体", "智能体", true},
		{"Agent", "智能体", true},
		{"agent", "智能体", true},
		{"AIAgent", "智能体", true},
		{"ai_agent", "智能体", true},
		// 9. Other / 其它 -> 系统
		{"其它", "系统", true},
		{"其他", "系统", true},
		{"Other", "系统", true},
		{"other", "系统", true},
		{"系统", "系统", true},
		// Neo 内置扩展分类
		{"115风控", "115风控", true},
		// 第三方自定义未知分类
		{"CustomThirdPartyNotice", "CustomThirdPartyNotice", false},
	}

	for _, tc := range cases {
		got := NormalizeNotificationCategory(tc.raw)
		if got != tc.want {
			t.Errorf("NormalizeNotificationCategory(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if gotKnown := IsKnownNotificationCategory(tc.raw); gotKnown != tc.known {
			t.Errorf("IsKnownNotificationCategory(%q) = %v, want %v", tc.raw, gotKnown, tc.known)
		}
	}
}

func TestIssue535ChannelAllowsCategoryMatrix(t *testing.T) {
	makeSet := func(raws ...string) map[string]bool {
		if len(raws) == 0 {
			return nil
		}
		m := make(map[string]bool, len(raws))
		for _, r := range raws {
			if norm := NormalizeNotificationCategory(r); norm != "" {
				m[norm] = true
			}
		}
		return m
	}

	cases := []struct {
		name     string
		switches []string
		rawCat   string
		want     bool
	}{
		// 空配置：全部放行
		{"empty_plugin", nil, "Plugin", true},
		{"empty_agent", nil, "Agent", true},
		{"empty_manual", nil, "Manual", true},
		{"empty_other", nil, "Other", true},

		// 含「系统」/「其它」但未显式列「插件/智能体/手动处理/115风控」：全部向后兼容回退「系统」放行
		{"legacy_sys_allows_plugin", []string{"资源下载", "整理入库", "订阅", "站点", "媒体服务器", "其它"}, "Plugin", true},
		{"legacy_sys_allows_plugin_zh", []string{"系统"}, "插件", true},
		{"legacy_sys_allows_agent", []string{"系统"}, "Agent", true},
		{"legacy_sys_allows_agent_zh", []string{"其它"}, "智能体", true},
		{"legacy_sys_allows_manual", []string{"系统"}, "Manual", true},
		{"legacy_sys_allows_manual_zh", []string{"其它"}, "手动处理", true},
		{"legacy_sys_allows_115", []string{"其它"}, "115风控", true},
		{"legacy_sys_allows_other", []string{"系统"}, "Other", true},
		{"legacy_sys_allows_custom", []string{"系统"}, "CustomPluginEvent", true},
		// 含「系统」但未含「资源下载」：普通业务类仍严格按白名单过滤
		{"legacy_sys_blocks_download", []string{"系统"}, "Download", false},

		// 仅配置精确业务白名单（不含「插件」与「系统」）：拒绝插件/智能体/手动处理/系统/自定义
		{"biz_only_allows_organize", []string{"整理入库"}, "Organize", true},
		{"biz_only_blocks_plugin", []string{"整理入库"}, "Plugin", false},
		{"biz_only_blocks_agent", []string{"整理入库"}, "Agent", false},
		{"biz_only_blocks_manual", []string{"整理入库"}, "Manual", false},
		{"biz_only_blocks_other", []string{"整理入库"}, "Other", false},
		{"biz_only_blocks_custom", []string{"整理入库"}, "CustomPluginEvent", false},

		// 仅配置「插件」（不含「系统」）：允许插件与自定义分类，拦截系统/智能体/手动处理
		{"plugin_only_allows_plugin", []string{"插件"}, "Plugin", true},
		{"plugin_only_allows_custom", []string{"插件"}, "CustomPluginEvent", true},
		{"plugin_only_blocks_system", []string{"插件"}, "Other", false},
		{"plugin_only_blocks_agent", []string{"插件"}, "Agent", false},
		{"plugin_only_blocks_manual", []string{"插件"}, "Manual", false},

		// 显式配置「智能体」/「手动处理」：精准放行自身
		{"explicit_agent_allows_agent", []string{"Agent"}, "智能体", true},
		{"explicit_agent_blocks_manual", []string{"Agent"}, "手动处理", false},
		{"explicit_manual_allows_manual", []string{"Manual"}, "手动处理", true},
		{"explicit_manual_blocks_agent", []string{"Manual"}, "智能体", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			swSet := makeSet(tc.switches...)
			normCat := NormalizeNotificationCategory(tc.rawCat)
			if got := channelAllowsCategory(swSet, normCat); got != tc.want {
				t.Fatalf("channelAllowsCategory(%v, %q -> %q) = %v, want %v", tc.switches, tc.rawCat, normCat, got, tc.want)
			}
		})
	}
}

func TestIssue535DispatcherGlobalAndChannelFallbackMatrix(t *testing.T) {
	var (
		mu   sync.Mutex
		sent []domain.NotificationMessage
	)
	drv := &captureAdminDriver{
		name:   "tg-v3-compat",
		admins: []string{"10001"},
		onSend: func(msg domain.NotificationMessage) {
			mu.Lock()
			sent = append(sent, msg)
			mu.Unlock()
		},
	}
	resetSent := func() []domain.NotificationMessage {
		mu.Lock()
		defer mu.Unlock()
		out := append([]domain.NotificationMessage(nil), sent...)
		sent = nil
		return out
	}

	disp := NewDispatcher(QueueOptions{Capacity: 32, MaxRetries: 0, BaseRetryDelay: time.Millisecond})

	// 1. 默认全局基线（系统=admin）+ 旧版 7 类渠道 switchs（含「其它」但不含「插件/智能体/手动处理」）：
	//    V3 全部 9 项均应有确定路由结果，其中 Plugin/Agent/Manual/Other 均回退「系统=admin」定向私聊管理员 10001，绝不静默丢弃。
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"资源下载", "整理入库", "订阅", "站点", "媒体服务器", "其它"},
		},
	}, DefaultGlobalNotificationScopes())

	allPublicTypes := []string{"Download", "Organize", "Subscribe"}
	for _, mt := range allPublicTypes {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: mt, Title: "public-" + mt})
		if err != nil || n != 1 {
			t.Fatalf("公开业务分类 %q 期望送达 1 次，实际 delivered=%d err=%v", mt, n, err)
		}
		msgs := resetSent()
		if len(msgs) != 1 || msgs[0].UserID != "" {
			t.Fatalf("公开业务分类 %q 应发往默认目标(UserID=\"\")，实际=%+v", mt, msgs)
		}
	}

	adminFallbackTypes := []string{"SiteMessage", "MediaServer", "Plugin", "插件", "Agent", "智能体", "Manual", "手动处理", "Other", "其它"}
	for _, mt := range adminFallbackTypes {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: mt, Title: "admin-" + mt})
		if err != nil || n != 1 {
			t.Fatalf("分类 %q 在含「其它」的渠道及默认基线下期望定向管理员送达 1 次，实际 delivered=%d err=%v", mt, n, err)
		}
		msgs := resetSent()
		if len(msgs) != 1 || msgs[0].UserID != "10001" {
			t.Fatalf("分类 %q 应定向管理员 10001（Fail-Closed），实际=%+v", mt, msgs)
		}
	}

	// 2. 全局基线下无管理员目标时，Plugin / Agent / Manual 必须 Fail-Closed 拦截（不发公开群组）
	drv.admins = nil
	for _, mt := range []string{"Plugin", "Agent", "Manual"} {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: mt, Title: "failclosed-" + mt})
		if err != nil || n != 0 {
			t.Fatalf("无管理员目标时分类 %q 应 Fail-Closed 跳过，实际 delivered=%d err=%v", mt, n, err)
		}
	}
	if msgs := resetSent(); len(msgs) != 0 {
		t.Fatalf("无管理员目标时严禁发往公开群组，实际=%+v", msgs)
	}
	drv.admins = []string{"10001"}

	// 3. 全局显式：插件=all、系统=off -> Plugin 公开送达；Agent/Manual/Other 继承系统=off 被拦截
	disp.SetGlobalScopes(map[string]NotificationScope{
		"系统": NotificationScopeOff,
		"插件": NotificationScopeAll,
	})
	_, nPlug, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: "Plugin", Title: "plugin-all"})
	if err != nil || nPlug != 1 {
		t.Fatalf("插件显式 all 且渠道含系统回退时应公开送达，实际 delivered=%d err=%v", nPlug, err)
	}
	if msgs := resetSent(); len(msgs) != 1 || msgs[0].UserID != "" {
		t.Fatalf("插件显式 all 应发往默认公开目标，实际=%+v", msgs)
	}
	for _, mt := range []string{"Agent", "Manual", "Other"} {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: mt, Title: "sys-off-" + mt})
		if err != nil || n != 0 {
			t.Fatalf("系统=off 时未单独配置的 %q 应继承 off 拦截，实际 delivered=%d err=%v", mt, n, err)
		}
	}

	// 4. 全局显式：插件=off、系统=all -> 即使渠道同时含「插件」与「系统」，Plugin 必须被全局 off 拦截；Agent/Manual 继承系统=all 放行
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"插件", "系统"},
		},
	}, map[string]NotificationScope{
		"系统": NotificationScopeAll,
		"插件": NotificationScopeOff,
	})
	_, nPlugOff, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: "Plugin", Title: "plugin-off"})
	if err != nil || nPlugOff != 0 {
		t.Fatalf("全局插件=off 时即使渠道含插件与系统也必须拦截，实际 delivered=%d err=%v", nPlugOff, err)
	}
	for _, mt := range []string{"Agent", "Manual"} {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: mt, Title: "sys-all-" + mt})
		if err != nil || n != 1 {
			t.Fatalf("全局系统=all 时未单独配置的 %q 应继承 all 公开送达，实际 delivered=%d err=%v", mt, n, err)
		}
		if msgs := resetSent(); len(msgs) != 1 || msgs[0].UserID != "" {
			t.Fatalf("分类 %q 继承系统=all 应发往默认公开目标，实际=%+v", mt, msgs)
		}
	}

	// 5. 全局显式单独覆盖 Agent=all / Manual=off（后端独立可控）
	disp.SetGlobalScopes(map[string]NotificationScope{
		"系统":   NotificationScopeAdmin,
		"智能体":  NotificationScopeAll,
		"手动处理": NotificationScopeOff,
	})
	_, nAgentAll, _ := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: "Agent", Title: "agent-explicit-all"})
	if nAgentAll != 1 {
		t.Fatalf("显式配置智能体=all 时应送达 1 次，实际=%d", nAgentAll)
	}
	if msgs := resetSent(); len(msgs) != 1 || msgs[0].UserID != "" {
		t.Fatalf("显式配置智能体=all 时应发往默认公开目标，实际=%+v", msgs)
	}
	_, nManualOff, _ := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: "Manual", Title: "manual-explicit-off"})
	if nManualOff != 0 {
		t.Fatalf("显式配置手动处理=off 时应拦截，实际=%d", nManualOff)
	}

	// 6. 渠道仅配置精确业务白名单（不含插件/系统）时，即使全局全为 all 仍严格拦截 Plugin/Agent/Manual
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"整理入库"},
		},
	}, map[string]NotificationScope{
		"系统": NotificationScopeAll,
		"插件": NotificationScopeAll,
	})
	for _, mt := range []string{"Plugin", "Agent", "Manual", "Other"} {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: mt, Title: "filtered-" + mt})
		if err != nil || n != 0 {
			t.Fatalf("仅含整理入库的渠道应拦截 %q，实际 delivered=%d err=%v", mt, n, err)
		}
	}
}
