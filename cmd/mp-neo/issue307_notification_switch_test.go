package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

func TestIssue307LoadGlobalNotificationScopesLegacyAndNewFormats(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	// 混合写入新面板 { mtype, action } 与旧版 { type, action / enabled } 格式
	if err := app.DB.SetConfig(ctx, "NotificationSwitchs", []map[string]any{
		{"mtype": "站点", "action": "admin"},
		{"mtype": "整理入库", "action": "off"},
		{"mtype": "资源下载", "action": "all"},
		{"mtype": "115风控", "action": "admin"},
		{"mtype": "系统", "action": "admin"},
		{"type": "订阅", "action": "off"},
		{"type": "媒体库通知", "enabled": false},
	}); err != nil {
		t.Fatalf("写入 NotificationSwitchs 失败: %v", err)
	}

	scopes := loadGlobalNotificationScopes(ctx, app.DB)
	want := map[string]notify.NotificationScope{
		"站点":    notify.NotificationScopeAdmin,
		"整理入库":  notify.NotificationScopeOff,
		"资源下载":  notify.NotificationScopeAll,
		"115风控": notify.NotificationScopeAdmin,
		"系统":    notify.NotificationScopeAdmin,
		"订阅":    notify.NotificationScopeOff,
		"媒体服务器": notify.NotificationScopeOff,
	}
	if !reflect.DeepEqual(scopes, want) {
		t.Fatalf("loadGlobalNotificationScopes 解析不符:\n got=%+v\nwant=%+v", scopes, want)
	}
}

func TestIssue307NotificationSwitchsHotReloadAdminOffAndDynamicSuperuser(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	var (
		mu          sync.Mutex
		sentChatIDs []string
		sentBodies  []string
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		mu.Lock()
		if cid, ok := payload["chat_id"]; ok {
			b, _ := json.Marshal(cid)
			sentChatIDs = append(sentChatIDs, strings.Trim(string(b), `"`))
		}
		sentBodies = append(sentBodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":901}}`))
	}))
	defer tgSrv.Close()

	// 1. 保存 Telegram 渠道：TELEGRAM_CHAT_ID 指向公开群组/频道负 ID，未配置 TELEGRAM_ADMINS
	saveNotif := authReq(http.MethodPost, "/api/v1/system/setting/Notifications", []map[string]any{
		{
			"name":    "TG公开频道",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":        "123456:ISSUE307_TOKEN",
				"TELEGRAM_CHAT_ID":      "-10099887766",
				"TELEGRAM_API_URL":      tgSrv.URL,
				"TELEGRAM_RICH_MESSAGE": false,
			},
		},
	})
	saveNotif.Body.Close()
	if saveNotif.StatusCode != http.StatusOK {
		t.Fatalf("保存 Notifications 失败: %d", saveNotif.StatusCode)
	}

	// 2. 通过前端实际写入的新面板格式保存 NotificationSwitchs（零等待应立即热刷新生效）
	saveSw := authReq(http.MethodPost, "/api/v1/system/setting/NotificationSwitchs", []map[string]any{
		{"mtype": "资源下载", "action": "all"},
		{"mtype": "整理入库", "action": "off"},
		{"mtype": "站点", "action": "admin"},
		{"mtype": "115风控", "action": "admin"},
		{"mtype": "媒体服务器", "action": "admin"},
		{"mtype": "系统", "action": "admin"},
	})
	saveSw.Body.Close()
	if saveSw.StatusCode != http.StatusOK {
		t.Fatalf("保存 NotificationSwitchs 失败: %d", saveSw.StatusCode)
	}

	// 3. 验证「关闭」(off) 立刻生效
	_, delOff, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
		MType: "整理入库",
		Title: "应被关闭拦截",
		Text:  "不应发出",
	})
	if err != nil || delOff != 0 {
		t.Fatalf("保存 off 后应立刻拦截整理入库，实际 delivered=%d err=%v", delOff, err)
	}

	// 4. 验证「仅管理员」(admin) 在无任何有效正整数管理员私聊 ID 时 Fail-Closed 跳过，绝不发往公开频道 -10099887766
	for _, mt := range []string{"站点", "115风控", "媒体库通知", "系统", "插件"} {
		_, delAdmin, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
			MType: mt,
			Title: "无管理员应跳过-" + mt,
			Text:  "绝不发公开频道",
		})
		if err != nil || delAdmin != 0 {
			t.Fatalf("分类 %q 在无有效管理员 ID 时应 Fail-Closed 跳过，实际 delivered=%d err=%v", mt, delAdmin, err)
		}
	}
	mu.Lock()
	if len(sentChatIDs) != 0 {
		t.Fatalf("off/无管理员 admin 不应向 TG 发出任何请求，实际 chat_ids=%v", sentChatIDs)
	}
	mu.Unlock()

	// 5. 运行期动态更新默认超管个人资料 telegram_userid，并新增活跃超管、禁用超管、普通用户 -> 无需重启立即生效
	adminUser, err := app.DB.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("查询默认超管失败: err=%v user=%+v", err, adminUser)
	}
	if err := app.DB.UpdateUserProfile(ctx, adminUser.ID, nil, nil, nil, map[string]any{
		"telegram_userid": "556677",
	}); err != nil {
		t.Fatalf("更新 admin telegram_userid 失败: %v", err)
	}
	if _, err := app.DB.CreateUser(ctx, &db.User{
		Name:           "admin2",
		HashedPassword: "x",
		IsActive:       true,
		IsSuperuser:    true,
		Settings:       map[string]any{"telegram_userid": "556688"},
	}); err != nil {
		t.Fatalf("创建第二个活跃超管失败: %v", err)
	}
	if _, err := app.DB.CreateUser(ctx, &db.User{
		Name:           "disabled_admin",
		HashedPassword: "x",
		IsActive:       false,
		IsSuperuser:    true,
		Settings:       map[string]any{"telegram_userid": "999999"},
	}); err != nil {
		t.Fatalf("创建已禁用超管失败: %v", err)
	}
	if _, err := app.DB.CreateUser(ctx, &db.User{
		Name:           "normal_user",
		HashedPassword: "x",
		IsActive:       true,
		IsSuperuser:    false,
		Settings:       map[string]any{"telegram_userid": "888888"},
	}); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}

	// 立即触发「站点」与「媒体库通知」与 115 CloudGuard 风控触发，验证只发活跃超管 556677 / 556688
	_, delSite, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
		MType: "站点",
		Title: "站点 Cookie 告警",
		Text:  "仅活跃超管私聊接收",
	})
	if err != nil || delSite != 2 {
		t.Fatalf("期望向 2 位活跃超管私聊投递，实际 delivered=%d err=%v", delSite, err)
	}
	mu.Lock()
	gotSiteChats := append([]string(nil), sentChatIDs...)
	sentChatIDs = nil
	mu.Unlock()
	if !reflect.DeepEqual(gotSiteChats, []string{"556677", "556688"}) {
		t.Fatalf("期望仅发给活跃超管私聊 [556677 556688]，绝不发群组/禁用超管/普通用户，实际=%v", gotSiteChats)
	}

	// 验证 cloud115.QoSScheduler 发出的风控通知使用「115风控」分类并命中 admin 路由
	qos := cloud115.NewQoSScheduler("u115-test", 2, 1, time.Minute, nil, app.Notifier)
	defer qos.Close()
	qos.TripGuard(ctx, "测试触发风控", time.Minute)

	waitUntil(t, 2*time.Second, "等待 115 CloudGuard 风控告警送达 2 位活跃超管", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sentChatIDs) >= 2
	})
	mu.Lock()
	got115Chats := append([]string(nil), sentChatIDs...)
	sentChatIDs = nil
	mu.Unlock()
	if !reflect.DeepEqual(got115Chats, []string{"556677", "556688"}) {
		t.Fatalf("115 风控通知应命中「115风控」admin 范围仅发活跃超管，实际=%v", got115Chats)
	}

	// 6. 运行期禁用 admin2，立刻生效不再投递给 556688
	if err := app.DB.SetUserActive(ctx, "admin2", false); err != nil {
		t.Fatalf("禁用 admin2 失败: %v", err)
	}
	_, delAfterDisable, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
		MType: "媒体库通知",
		Title: "Emby 删片确认",
		Text:  "禁用 admin2 后仅发 admin",
	})
	if err != nil || delAfterDisable != 1 {
		t.Fatalf("禁用 admin2 后应仅投递给剩余 1 位活跃超管，实际 delivered=%d err=%v", delAfterDisable, err)
	}
	mu.Lock()
	gotAfterDisable := append([]string(nil), sentChatIDs...)
	sentChatIDs = nil
	mu.Unlock()
	if !reflect.DeepEqual(gotAfterDisable, []string{"556677"}) {
		t.Fatalf("禁用 admin2 后应仅发 556677，实际=%v", gotAfterDisable)
	}

	// 7. 热切换「整理入库」回 all -> 零重启立刻恢复向默认群组 -10099887766 推送
	saveSwAll := authReq(http.MethodPost, "/api/v1/system/setting/NotificationSwitchs", []map[string]any{
		{"mtype": "整理入库", "action": "all"},
	})
	saveSwAll.Body.Close()
	if saveSwAll.StatusCode != http.StatusOK {
		t.Fatalf("切换回 all 失败: %d", saveSwAll.StatusCode)
	}
	_, delRestored, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
		MType: "整理入库",
		Title: "恢复公开推送",
		Text:  "切回 all 后应推送至默认频道",
	})
	if err != nil || delRestored != 1 {
		t.Fatalf("切回 all 后应正常投递，实际 delivered=%d err=%v", delRestored, err)
	}
	mu.Lock()
	gotRestored := append([]string(nil), sentChatIDs...)
	mu.Unlock()
	if !reflect.DeepEqual(gotRestored, []string{"-10099887766"}) {
		t.Fatalf("切回 all 后应发往默认频道 -10099887766，实际=%v", gotRestored)
	}
}

func TestDefaultNotificationScopesProtectChannelBeforeExplicitSave(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	var (
		mu          sync.Mutex
		sentChatIDs []string
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		mu.Lock()
		if cid, ok := payload["chat_id"]; ok {
			b, _ := json.Marshal(cid)
			sentChatIDs = append(sentChatIDs, strings.Trim(string(b), `"`))
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":911}}`))
	}))
	defer tgSrv.Close()

	// 仅保存 Telegram 公开频道，刻意不保存 NotificationSwitchs（模拟全新安装或只看过默认面板未点保存的现场）
	saveNotif := authReq(http.MethodPost, "/api/v1/system/setting/Notifications", []map[string]any{
		{
			"name":    "TG公开频道",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":        "123456:DEFAULT_SCOPE_TOKEN",
				"TELEGRAM_CHAT_ID":      "-10088776655",
				"TELEGRAM_API_URL":      tgSrv.URL,
				"TELEGRAM_RICH_MESSAGE": false,
			},
		},
	})
	saveNotif.Body.Close()
	if saveNotif.StatusCode != http.StatusOK {
		t.Fatalf("保存 Notifications 失败: %d", saveNotif.StatusCode)
	}

	// 1. 默认 admin 的 5 类通知在无管理员 ID 时必须 Fail-Closed（0 条发往频道）
	for _, mt := range []string{"站点", "115风控", "媒体服务器", "系统", "插件"} {
		_, del, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
			MType: mt,
			Title: "默认仅管理员保护-" + mt,
			Text:  "绝不可发到频道",
		})
		if err != nil || del != 0 {
			t.Fatalf("未保存 NotificationSwitchs 时分类 %q 默认应 Fail-Closed 不发频道，实际 delivered=%d err=%v", mt, del, err)
		}
	}
	// 默认 all 的「整理入库」应正常发往频道
	_, delOrg, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
		MType: "整理入库",
		Title: "默认全员分类",
		Text:  "应发往频道",
	})
	if err != nil || delOrg != 1 {
		t.Fatalf("默认 all 的整理入库应送达频道，实际 delivered=%d err=%v", delOrg, err)
	}
	mu.Lock()
	gotStep1 := append([]string(nil), sentChatIDs...)
	sentChatIDs = nil
	mu.Unlock()
	if !reflect.DeepEqual(gotStep1, []string{"-10088776655"}) {
		t.Fatalf("仅应有整理入库发往频道，实际=%v", gotStep1)
	}

	// 2. 绑定活跃超管私聊 ID 后，默认仅管理员分类应精准私聊管理员，频道仍 0 条
	adminUser, err := app.DB.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("查询默认超管失败: err=%v user=%+v", err, adminUser)
	}
	if err := app.DB.UpdateUserProfile(ctx, adminUser.ID, nil, nil, nil, map[string]any{"telegram_userid": "778899"}); err != nil {
		t.Fatalf("更新 admin telegram_userid 失败: %v", err)
	}
	_, delAdmin, err := app.Notifier.SendWithStats(ctx, domain.NotificationMessage{
		MType: "站点",
		Title: "站点熔断告警",
		Text:  "应仅私聊超管",
	})
	if err != nil || delAdmin != 1 {
		t.Fatalf("绑定超管后站点通知应仅发管理员，实际 delivered=%d err=%v", delAdmin, err)
	}
	mu.Lock()
	gotStep2 := append([]string(nil), sentChatIDs...)
	sentChatIDs = nil
	mu.Unlock()
	if !reflect.DeepEqual(gotStep2, []string{"778899"}) {
		t.Fatalf("默认仅管理员通知应仅私聊 778899，绝不发往频道，实际=%v", gotStep2)
	}
}
