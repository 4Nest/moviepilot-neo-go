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

func TestNormalizeNotificationCategoryAndPanelAlignment(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"资源下载", "资源下载"},
		{"下载", "资源下载"},
		{"downloadAdded", "资源下载"},
		{"整理入库", "整理入库"},
		{"整理", "整理入库"},
		{"入库", "整理入库"},
		{"organizeSuccess", "整理入库"},
		{"订阅", "订阅"},
		{"subscribeAdded", "订阅"},
		{"站点", "站点"},
		{"site", "站点"},
		{"115风控", "115风控"},
		{"115 风控", "115风控"},
		{"CloudGuard", "115风控"},
		{"cloud115", "115风控"},
		{"媒体服务器", "媒体服务器"},
		{"媒体库通知", "媒体服务器"},
		{"媒体播放", "媒体服务器"},
		{"媒体入库", "媒体服务器"},
		{"MediaServer", "媒体服务器"},
		{"插件", "插件"},
		{"插件消息", "插件"},
		{"plugin", "插件"},
		{"系统", "系统"},
		{"系统通知", "系统"},
		{"system", "系统"},
		{"其它", "系统"},
		{"其他", "系统"},
		{"other", "系统"},
		{"工作流", "系统"},
		{"手动处理", "手动处理"},
	}
	for _, tc := range cases {
		if got := NormalizeNotificationCategory(tc.raw); got != tc.want {
			t.Errorf("NormalizeNotificationCategory(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestDispatcherAdminScopeTelegramMergeDedupeValidateAndFailClosed(t *testing.T) {
	var (
		mu       sync.Mutex
		chatIDs  []string
		logBuf   bytes.Buffer
		observed []domain.NotificationMessage
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		chatIDs = append(chatIDs, strings.TrimSpace(toStringAny(body["chat_id"])))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":301}}`))
	}))
	defer tgSrv.Close()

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

	// 渠道配置：DefaultChatID 为公开群组负 ID；AdminUserIDs 混入负 ID、0、@channel、非法字符和重复正整数
	tgCli := NewTelegramClient(TelegramConfig{
		Name:               "tg-public",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      "-100999888777",
		AdminUserIDs:       []string{"-100111222, 0, @mychannel, +10001, abc, 10001, 10002, 10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
		Logger:             logger,
	})
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: tgCli, Type: "telegram"},
	}, map[string]NotificationScope{
		"站点":   NotificationScopeAdmin,
		"整理入库": NotificationScopeOff,
		"资源下载": NotificationScopeAll,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) AdminRecipients {
		return AdminRecipients{
			// 活跃超管个人资料：与配置重复的 10002、新正整数 10003、以及应被过滤的群 ID/@channel/非法串
			TelegramUserIDs: []string{"10002", "10003", "-100777666", "@admin_group", "not_a_num"},
		}
	})
	disp.Start(context.Background())
	defer func() { _ = disp.Close(context.Background()) }()

	// 1. 同步 SendWithStats：命中 admin -> 合并去重仅发给 10001 / 10002 / 10003，绝不发给 -100999888777，也不广播 OnDispatch
	_, delivered, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "站点",
		Title: "站点告警",
		Text:  "仅管理员可见",
	})
	if err != nil {
		t.Fatalf("SendWithStats 失败: %v", err)
	}
	if delivered != 3 {
		t.Fatalf("期望向 3 个有效正整数管理员私聊投递，实际 delivered=%d", delivered)
	}
	mu.Lock()
	gotChats := append([]string(nil), chatIDs...)
	chatIDs = nil
	obsCount := len(observed)
	mu.Unlock()
	wantChats := []string{"10001", "10002", "10003"}
	if !reflect.DeepEqual(gotChats, wantChats) {
		t.Fatalf("同步 admin 投递目标不符: got=%v want=%v", gotChats, wantChats)
	}
	if obsCount != 0 {
		t.Fatalf("admin 分类严禁触发外部 OnDispatch 广播，实际 count=%d", obsCount)
	}

	// 2. 异步 Enqueue：同样只发给 10001 / 10002 / 10003
	if err := disp.Enqueue(domain.NotificationMessage{
		MType: "站点",
		Title: "异步站点告警",
		Text:  "异步同样仅管理员可见",
	}); err != nil {
		t.Fatalf("Enqueue 失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(chatIDs)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotAsync := append([]string(nil), chatIDs...)
	chatIDs = nil
	mu.Unlock()
	if !reflect.DeepEqual(gotAsync, wantChats) {
		t.Fatalf("异步 admin 投递目标不符: got=%v want=%v", gotAsync, wantChats)
	}

	// 3. EmitDispatch 对 admin 分类同样 Fail-Closed 拦截
	disp.EmitDispatch(domain.NotificationMessage{MType: "站点", Title: "EmitDispatch应拦截"})
	mu.Lock()
	if len(observed) != 0 {
		t.Fatalf("EmitDispatch 对 admin 分类应 Fail-Closed 跳过，实际=%+v", observed)
	}
	mu.Unlock()

	// 4. off 分类全拦截
	_, delOff, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "整理入库",
		Title: "已关闭分类",
	})
	if err != nil || delOff != 0 {
		t.Fatalf("off 分类应拦截且返回 delivered=0, err=nil，实际 delivered=%d err=%v", delOff, err)
	}

	// 5. all 分类正常发往 defaultChatID（公开群组）并触发 OnDispatch
	_, delAll, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "资源下载",
		Title: "普通下载通知",
	})
	if err != nil || delAll != 1 {
		t.Fatalf("all 分类应正常发往默认群组，实际 delivered=%d err=%v", delAll, err)
	}
	mu.Lock()
	gotAll := append([]string(nil), chatIDs...)
	chatIDs = nil
	obsAfterAll := len(observed)
	mu.Unlock()
	if !reflect.DeepEqual(gotAll, []string{"-100999888777"}) {
		t.Fatalf("all 分类期望发往 defaultChatID=-100999888777，实际=%v", gotAll)
	}
	if obsAfterAll != 1 {
		t.Fatalf("all 分类应触发 1 次 OnDispatch，实际=%d", obsAfterAll)
	}

	// 6. Fail-Closed：无任何有效正整数管理员私聊 ID 时（仅负数群 ID 与 @channel），绝不回退 defaultChatID
	tgNoAdmin := NewTelegramClient(TelegramConfig{
		Name:               "tg-noadmin",
		BotToken:           "123456:TEST_TOKEN",
		DefaultChatID:      "-100999888777",
		AdminUserIDs:       []string{"-100123456", "@public_ch", "0"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
		Logger:             logger,
	})
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: tgNoAdmin, Type: "telegram"},
	}, map[string]NotificationScope{
		"站点": NotificationScopeAdmin,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) AdminRecipients {
		return AdminRecipients{TelegramUserIDs: []string{"-100555", "@someone"}}
	})

	_, delEmpty, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "站点",
		Title: "无管理员应跳过",
	})
	if err != nil || delEmpty != 0 {
		t.Fatalf("无有效管理员 ID 时应 Fail-Closed 跳过，实际 delivered=%d err=%v", delEmpty, err)
	}
	if err := disp.Enqueue(domain.NotificationMessage{MType: "站点", Title: "异步无管理员应跳过"}); err != nil {
		t.Fatalf("无有效管理员 ID 时 Enqueue 应返回 nil，实际=%v", err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	leaked := append([]string(nil), chatIDs...)
	mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("无有效管理员私聊 ID 时严禁回退 defaultChatID 泄露，实际发出=%v", leaked)
	}
	if !strings.Contains(logBuf.String(), "admin_only_no_valid_recipients") {
		t.Fatalf("无有效管理员 ID 跳过时应记录清晰告警日志，实际日志=%s", logBuf.String())
	}
}

func TestDispatcherAdminScopeExplicitUserIDAndNonTargetedChannels(t *testing.T) {
	var (
		mu          sync.Mutex
		tgChats     []string
		wecomUsers  []string
		webhookHits int
		logBuf      bytes.Buffer
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		tgChats = append(tgChats, strings.TrimSpace(toStringAny(body["chat_id"])))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":401}}`))
	}))
	defer tgSrv.Close()

	wecomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/cgi-bin/gettoken") {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok123","expires_in":7200}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		wecomUsers = append(wecomUsers, strings.TrimSpace(toStringAny(body["touser"])))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"wc-1"}`))
	}))
	defer wecomSrv.Close()

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		webhookHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"wh-1"}`))
	}))
	defer webhookSrv.Close()

	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	disp := NewDispatcher(QueueOptions{
		Capacity:       32,
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
		DrainTimeout:   time.Second,
		Logger:         logger,
	})

	tgCli := NewTelegramClient(TelegramConfig{
		Name:               "tg-1",
		BotToken:           "123:TOK",
		DefaultChatID:      "-100888",
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})
	wecomCli := NewWeComClient(WeComConfig{
		Name:          "wecom-1",
		CorpID:        "corp-1",
		AppSecret:     "sec-1",
		AgentID:       1000001,
		ProxyURL:      wecomSrv.URL,
		DefaultToUser: "@all",
		AdminUserIDs:  []string{"@all", "wx_admin_cfg"},
		HTTPClient:    wecomSrv.Client(),
	})
	webhookCli := NewAppPushClient(AppPushConfig{
		Name:                "webhook-1",
		Provider:            AppPushProviderWebhook,
		ServerURL:           webhookSrv.URL,
		AllowPrivateNetwork: true,
		HTTPClient:          webhookSrv.Client(),
	})

	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: tgCli, Type: "telegram"},
		{Driver: wecomCli, Type: "wechat"},
		{Driver: webhookCli, Type: "webhook"},
	}, map[string]NotificationScope{
		"系统":   NotificationScopeAdmin,
		"资源下载": NotificationScopeAll,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) AdminRecipients {
		return AdminRecipients{
			TelegramUserIDs: []string{"10002"},
			WeComUserIDs:    []string{"wx_admin_profile", "@all"},
		}
	})

	// 1. admin 分类无显式 UserID：TG 发 10001/10002，企微发 wx_admin_cfg/wx_admin_profile（绝不发 @all），Webhook 跳过
	_, delivered, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "系统",
		Title: "系统维护告警",
		Text:  "仅管理员接收",
	})
	if err != nil {
		t.Fatalf("SendWithStats 失败: %v", err)
	}
	if delivered != 4 {
		t.Fatalf("期望 TG(2)+WeCom(2)=4 次管理员定向投递，实际 delivered=%d", delivered)
	}
	mu.Lock()
	gotTG := append([]string(nil), tgChats...)
	gotWC := append([]string(nil), wecomUsers...)
	gotWH := webhookHits
	tgChats, wecomUsers, webhookHits = nil, nil, 0
	mu.Unlock()
	if !reflect.DeepEqual(gotTG, []string{"10001", "10002"}) {
		t.Fatalf("TG 管理员定向不符: %v", gotTG)
	}
	if !reflect.DeepEqual(gotWC, []string{"wx_admin_cfg", "wx_admin_profile"}) {
		t.Fatalf("企微管理员定向不符（严禁 @all）: %v", gotWC)
	}
	if gotWH != 0 {
		t.Fatalf("无管理员定向能力的 Webhook 在 admin 分类下应 Fail-Closed 跳过，实际 hits=%d", gotWH)
	}
	if !strings.Contains(logBuf.String(), "admin_only_channel_unsupported") {
		t.Fatalf("期望记录公共渠道跳过日志 admin_only_channel_unsupported，实际=%s", logBuf.String())
	}

	// 2. 显式携带普通用户 UserID="99999" 命中 admin 分类 -> 严禁投递给普通用户
	_, delNonAdmin, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		Channel: "telegram",
		MType:   "系统",
		Title:   "禁止发给普通用户",
		UserID:  "99999",
	})
	if err != nil || delNonAdmin != 0 {
		t.Fatalf("admin 分类下显式普通用户 UserID 必须拦截，实际 delivered=%d err=%v", delNonAdmin, err)
	}
	if !strings.Contains(logBuf.String(), "admin_only_non_admin_target") {
		t.Fatalf("期望记录拦截日志 admin_only_non_admin_target，实际=%s", logBuf.String())
	}

	// 3. 显式携带已校验管理员 UserID="10002" 命中 admin 分类 -> 仅发给该管理员
	_, delExactAdmin, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		Channel: "telegram",
		MType:   "系统",
		Title:   "定向指定管理员",
		UserID:  "10002",
	})
	if err != nil || delExactAdmin != 1 {
		t.Fatalf("admin 分类下显式已校验管理员 UserID 应正常放行，实际 delivered=%d err=%v", delExactAdmin, err)
	}
	mu.Lock()
	gotExact := append([]string(nil), tgChats...)
	tgChats = nil
	mu.Unlock()
	if !reflect.DeepEqual(gotExact, []string{"10002"}) {
		t.Fatalf("期望仅发给指定管理员 10002，实际=%v", gotExact)
	}

	// 4. 企微无任何管理员（仅 @all）时在 admin 分类下 Fail-Closed 跳过，绝不回退 @all
	wecomAllOnly := NewWeComClient(WeComConfig{
		Name:          "wecom-allonly",
		CorpID:        "corp-1",
		AppSecret:     "sec-1",
		AgentID:       1000001,
		ProxyURL:      wecomSrv.URL,
		DefaultToUser: "@all",
		AdminUserIDs:  []string{"@all"},
		HTTPClient:    wecomSrv.Client(),
	})
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{Driver: wecomAllOnly, Type: "wechat"},
		{Driver: webhookCli, Type: "webhook"},
	}, map[string]NotificationScope{
		"系统":   NotificationScopeAdmin,
		"资源下载": NotificationScopeAll,
	})
	disp.SetAdminRecipientsResolver(func(context.Context) AdminRecipients { return AdminRecipients{} })

	_, delWCZero, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "系统",
		Title: "企微无管理员应跳过",
	})
	if err != nil || delWCZero != 0 {
		t.Fatalf("企微仅 @all 时 admin 分类应 Fail-Closed 跳过，实际 delivered=%d err=%v", delWCZero, err)
	}

	// 5. 普通 all 分类：企微(@all) 与 Webhook 均保持原有正常投递行为
	_, delNormal, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "资源下载",
		Title: "普通全员下载通知",
		Text:  "正常广播",
	})
	if err != nil || delNormal != 2 {
		t.Fatalf("all 分类期望企微+Webhook 共送达 2 次，实际 delivered=%d err=%v", delNormal, err)
	}
	mu.Lock()
	if !reflect.DeepEqual(wecomUsers, []string{"@all"}) || webhookHits != 1 {
		t.Fatalf("all 分类企微/Webhook 原有行为受损: wecom=%v webhookHits=%d", wecomUsers, webhookHits)
	}
	mu.Unlock()
}

func TestDispatcherSystemAndPluginGlobalScopeInheritanceAndChannelCompat(t *testing.T) {
	var (
		mu   sync.Mutex
		sent []domain.NotificationMessage
	)
	drv := &captureAdminDriver{
		name:    "tg-compat",
		admins:  []string{"10001"},
		onSend: func(msg domain.NotificationMessage) {
			mu.Lock()
			sent = append(sent, msg)
			mu.Unlock()
		},
	}

	disp := NewDispatcher(QueueOptions{Capacity: 16, MaxRetries: 0, BaseRetryDelay: time.Millisecond})
	// 模拟旧版 8 项 switchs（含「其它」，不含「115风控」）
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"资源下载", "整理入库", "订阅", "站点", "媒体服务器", "手动处理", "插件", "其它"},
		},
	}, map[string]NotificationScope{
		"系统":    NotificationScopeAdmin,
		"115风控": NotificationScopeAdmin,
		"媒体服务器": NotificationScopeAdmin,
	})

	// 1. 面板「系统与插件」(mtype="系统") 设为 admin -> 「插件」「系统通知」「工作流」均继承 admin 仅发给 10001
	for _, mt := range []string{"系统", "系统通知", "工作流", "插件", "115风控", "媒体库通知", "媒体播放"} {
		_, n, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
			MType: mt,
			Title: "测试-" + mt,
		})
		if err != nil || n != 1 {
			t.Fatalf("分类 %q 期望定向管理员送达 1 次，实际 delivered=%d err=%v", mt, n, err)
		}
	}
	mu.Lock()
	for _, m := range sent {
		if m.UserID != "10001" {
			t.Fatalf("分类 %q 应定向发给管理员 10001，实际 UserID=%q", m.MType, m.UserID)
		}
	}
	sent = nil
	mu.Unlock()

	// 2. 显式单独将「插件」设为 all 时，优先按「插件」自身配置放行（不带管理员覆盖）
	disp.SetGlobalScopes(map[string]NotificationScope{
		"系统": NotificationScopeOff,
		"插件": NotificationScopeAll,
	})
	_, nSys, _ := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: "系统通知", Title: "系统关闭"})
	_, nPlug, _ := disp.SendWithStats(context.Background(), domain.NotificationMessage{MType: "插件", Title: "插件独立放行"})
	if nSys != 0 || nPlug != 1 {
		t.Fatalf("期望系统关闭(0)且插件独立放行(1)，实际 nSys=%d nPlug=%d", nSys, nPlug)
	}
}

func TestDispatcherCustomCategoryFailClosedAndChannelPluginSwitch(t *testing.T) {
	var (
		mu       sync.Mutex
		sent     []domain.NotificationMessage
		hookMsgs []domain.NotificationMessage
	)
	drv := &captureAdminDriver{
		name:   "tg-custom-cat",
		admins: []string{"10001"},
		onSend: func(msg domain.NotificationMessage) {
			mu.Lock()
			sent = append(sent, msg)
			mu.Unlock()
		},
	}

	disp := NewDispatcher(QueueOptions{Capacity: 16, MaxRetries: 0, BaseRetryDelay: time.Millisecond})
	disp.SetOnDispatch(func(msg domain.NotificationMessage) {
		mu.Lock()
		hookMsgs = append(hookMsgs, msg)
		mu.Unlock()
	})

	// 默认基线下（系统=admin），渠道勾选了「插件」但未列举自定义 MType
	disp.ReplaceAllWithScopes([]ChannelRegistration{
		{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"整理入库", "插件", "其它"},
		},
	}, DefaultGlobalNotificationScopes())

	// 1. 未显式配置的自定义 MType 严格继承「插件 -> 系统 = admin」：仅私聊 10001，绝不触发 OnDispatch 外部转发
	_, n1, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "ThirdPartyDailySummary",
		Title: "自定义分类默认保护",
	})
	if err != nil || n1 != 1 {
		t.Fatalf("期望自定义 MType 在渠道勾选插件且有管理员时定向送达 1 次，实际 delivered=%d err=%v", n1, err)
	}
	// EmitDispatch 同样对自定义 MType 按 Fail-Closed 拦截
	disp.EmitDispatch(domain.NotificationMessage{
		MType: "ThirdPartyDailySummary",
		Title: "EmitDispatch 拦截检查",
	})
	mu.Lock()
	if len(sent) != 1 || sent[0].UserID != "10001" {
		t.Fatalf("自定义 MType 必须定向管理员 10001，实际 sent=%+v", sent)
	}
	if len(hookMsgs) != 0 {
		t.Fatalf("默认 admin 基线下自定义 MType 严禁触发 OnDispatch 外部转发，实际=%d", len(hookMsgs))
	}
	sent = nil
	hookMsgs = nil
	mu.Unlock()

	// 2. 管理员在全局开关显式将该自定义 MType 设为 all 时，尊重显式策略发往默认公开目标并触发 hook
	explicitScopes := DefaultGlobalNotificationScopes()
	explicitScopes["ThirdPartyDailySummary"] = NotificationScopeAll
	disp.SetGlobalScopes(explicitScopes)

	_, n2, err := disp.SendWithStats(context.Background(), domain.NotificationMessage{
		MType: "ThirdPartyDailySummary",
		Title: "显式公开的自定义分类",
	})
	if err != nil || n2 != 1 {
		t.Fatalf("显式设为 all 的自定义 MType 应正常送达，实际 delivered=%d err=%v", n2, err)
	}
	mu.Lock()
	if len(sent) != 1 || sent[0].UserID != "" || len(hookMsgs) != 1 {
		t.Fatalf("显式 all 后应发往默认公开目标且触发 hook=1，实际 sent=%+v hook=%d", sent, len(hookMsgs))
	}
	mu.Unlock()
}

type captureAdminDriver struct {
	name   string
	admins []string
	onSend func(domain.NotificationMessage)
}

func (c *captureAdminDriver) Name() string { return c.name }
func (c *captureAdminDriver) Send(_ context.Context, msg domain.NotificationMessage) (string, error) {
	if c.onSend != nil {
		c.onSend(msg)
	}
	return "ok", nil
}
func (c *captureAdminDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }
func (c *captureAdminDriver) ResolveAdminTargets(_ AdminRecipients) []string           { return c.admins }

func toStringAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strings.TrimSuffix(strings.TrimSuffix(json.Number(strings.TrimSpace(string(mustJSON(x)))).String(), ".0"), ".")
	default:
		b, _ := json.Marshal(v)
		return strings.Trim(string(b), `"`)
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
