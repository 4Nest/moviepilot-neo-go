package main

import "github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"

func fptr(v float64) *float64 { return &v }

func buildPluginUISchema() *pluginsdk.UISchema {
	formatOpts := []pluginsdk.UIOption{
		{Label: "飞书交互卡片（推荐，带配色顶栏与跳转按钮）", Value: "interactive"},
		{Label: "富文本消息（post）", Value: "post"},
		{Label: "纯文本消息（text）", Value: "text"},
	}
	templateOpts := []pluginsdk.UIOption{
		{Label: "按场景自动配色（入库绿/下载蓝/订阅紫/失败红）", Value: "auto"},
		{Label: "蓝色 (blue)", Value: "blue"},
		{Label: "绿色 (green)", Value: "green"},
		{Label: "紫色 (purple)", Value: "purple"},
		{Label: "靛青 (indigo)", Value: "indigo"},
		{Label: "浅蓝 (wathet)", Value: "wathet"},
		{Label: "橙色 (orange)", Value: "orange"},
		{Label: "红色 (red)", Value: "red"},
	}
	switchOpts := []pluginsdk.UIOption{
		{Label: "全部场景", Value: "全部"},
		{Label: "资源下载", Value: "资源下载"},
		{Label: "整理入库", Value: "整理入库"},
		{Label: "订阅", Value: "订阅"},
		{Label: "站点", Value: "站点"},
		{Label: "115风控", Value: "115风控"},
		{Label: "媒体服务器", Value: "媒体服务器"},
		{Label: "系统", Value: "系统"},
		{Label: "求片审批", Value: "求片审批"},
	}

	return &pluginsdk.UISchema{
		SchemaVersion: pluginsdk.UISchemaVersion,
		PluginID:      pluginID,
		Title:         pluginName,
		Subtitle:      "纯飞书群自定义 Webhook · 对齐内置通知场景开关与免打扰时段 · 多群分流 · 求片审批提醒",
		RenderMode:    pluginsdk.RenderModeHybrid,
		ESMEntry:      "ui/dist/index.mjs",
		KPIs: []pluginsdk.KPICard{
			{ID: "bots", Label: "已配置 Webhook", Value: "0", Unit: "个", Tone: "info", DataAction: "/status", DataPath: "bot_count"},
			{ID: "active", Label: "启用中", Value: "0", Unit: "个", Tone: "success", DataAction: "/status", DataPath: "active_bots"},
			{ID: "pending", Label: "待审批求片", Value: "0", Unit: "条", Tone: "warning", DataAction: "/status", DataPath: "pending_reqs"},
			{ID: "sent", Label: "累计发送成功", Value: "0", Unit: "次", Tone: "success", DataAction: "/status", DataPath: "sent_count"},
		},
		HeaderActions: []pluginsdk.UIActionButton{
			{
				ID:           "btn-test-primary",
				Label:        "发送测试卡片",
				Variant:      "primary",
				Icon:         "send",
				Action:       "/test",
				Method:       "POST",
				Payload:      map[string]any{},
				RefreshAfter: true,
			},
		},
		Tabs: []pluginsdk.UITab{
			{
				ID:    "primary",
				Label: "Webhook 配置",
				Icon:  "settings",
				Sections: []pluginsdk.UISection{
					{
						ID:           "sec-primary-form",
						Title:        "主飞书群 Webhook 与场景开关",
						Kind:         pluginsdk.SectionKindForm,
						DataAction:   "/config/primary",
						SubmitAction: "/config/primary",
						SubmitMethod: "POST",
						Fields: []pluginsdk.UIFormField{
							{Key: "enabled", Label: "启用插件", Type: "boolean", Default: true},
							{Key: "bot_enabled", Label: "启用主机器人", Type: "boolean", Default: true},
							{Key: "bot_name", Label: "机器人名称", Type: "text", Default: "飞书影视通知群"},
							{Key: "bot_id", Label: "机器人 ID", Type: "text", Default: "feishu-main"},
							{Key: "webhook_url", Label: "飞书 Webhook URL", Type: "text", Required: true, ColSpan: 2},
							{Key: "secret", Label: "签名校验密钥 Secret（可选，留空保留已存密钥）", Type: "password"},
							{Key: "clear_secret", Label: "清空已保存的加签密钥（切回无验签）", Type: "boolean", Default: false},
							{Key: "keyword_hint", Label: "自定义关键词兜底（可选）", Type: "text"},
							{Key: "switches", Label: "通知场景开关", Type: "multiselect", ColSpan: 2, Default: []string{"全部"}, Options: switchOpts},
							{Key: "msg_format", Label: "消息格式", Type: "select", Default: "interactive", Options: formatOpts},
							{Key: "card_template", Label: "卡片配色", Type: "select", Default: "auto", Options: templateOpts},
							{Key: "time_range", Label: "允许发送时段（如 08:00-23:00）", Type: "text"},
							{Key: "intercept_web_subscribe", Label: "开启 Web 端普通用户求片审批", Type: "boolean", Default: false},
							{Key: "web_base_url", Label: "MoviePilot 访问地址", Type: "text"},
							{Key: "dedup_window_sec", Label: "防重窗口（秒）", Type: "number", Default: 8, Min: fptr(0), Max: fptr(300)},
						},
					},
				},
			},
		},
	}
}
