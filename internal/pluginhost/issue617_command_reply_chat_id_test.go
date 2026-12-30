package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue617_PluginCommandReplyChatIDAndFailClosedBoundaries(t *testing.T) {
	type capturedTG struct {
		ChatID string
		Text   string
	}
	var (
		mu          sync.Mutex
		tgSent      []capturedTG
		wecomSent   []string
		observed    []domain.NotificationMessage
		currentTime = time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		chatID := ""
		if v, ok := body["chat_id"]; ok && v != nil {
			chatID = strings.TrimSpace(anyToString(v))
		}
		text := ""
		if v, ok := body["text"]; ok && v != nil {
			text = strings.TrimSpace(anyToString(v))
		}
		mu.Lock()
		tgSent = append(tgSent, capturedTG{ChatID: chatID, Text: text})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":61701}}`))
	}))
	defer tgSrv.Close()

	wecomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/cgi-bin/gettoken") {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok617","expires_in":7200}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		wecomSent = append(wecomSent, strings.TrimSpace(anyToString(body["touser"])))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"wc-617"}`))
	}))
	defer wecomSrv.Close()

	resetCaptures := func() {
		mu.Lock()
		tgSent = nil
		wecomSent = nil
		observed = nil
		mu.Unlock()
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
	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:          "tg-main",
		BotToken:      "123456:TEST_TOKEN",
		DefaultChatID: "-100999888",
		AdminUserIDs:  []string{"10001"},
		APIBaseURL:    tgSrv.URL,
		HTTPClient:    tgSrv.Client(),
	})
	wecomCli := notify.NewWeComClient(notify.WeComConfig{
		Name:         "wechat",
		CorpID:       "corp-test",
		AppSecret:    "secret-test",
		AgentID:      100001,
		ProxyURL:     wecomSrv.URL,
		AdminUserIDs: []string{"wx_admin"},
		HTTPClient:   wecomSrv.Client(),
	})
	// 启用默认全局通知范围（「系统=admin」，「插件」默认继承 admin）
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{
			{Driver: tgCli, Type: "telegram"},
			{Driver: wecomCli, Type: "wechat"},
		},
		notify.DefaultGlobalNotificationScopes(),
	)

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir, CoreVersion: "v1.0.9"}, Capabilities{
		Notify: DomainNotifyAdapter{Sender: disp},
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	mgr.commandReplyStore().nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}

	// 注册目标插件（SiteDailyStatistic 类似场景）与无关插件 + 外部转发插件（用于验证不触发 notice.message 且不误报成功）
	chStats := make(chan pluginsdk.PluginEvent, 8)
	mpStats := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "SiteStatsPlug",
			Name:        "站点统计插件",
			Permissions: []string{pluginsdk.PermNotifySend},
			Commands: []pluginsdk.PluginCommandSpec{
				{Cmd: "/site_daily_statistic", Action: "site_daily_statistic", Desc: "刷新站点统计"},
			},
		},
		grants: &PluginGrantRecord{
			PluginID: "SiteStatsPlug",
			Granted:  []string{pluginsdk.PermNotifySend},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: chStats,
	}
	mpOther := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "OtherPlug",
			Name:        "其他插件",
			Permissions: []string{pluginsdk.PermNotifySend},
		},
		grants: &PluginGrantRecord{
			PluginID: "OtherPlug",
			Granted:  []string{pluginsdk.PermNotifySend},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: make(chan pluginsdk.PluginEvent, 8),
	}
	mpForwarder := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:     "ForwarderPlug",
			Name:   "外部通知转发插件",
			Events: []string{pluginsdk.EventNoticeMessage},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: make(chan pluginsdk.PluginEvent, 8),
	}

	mgr.mu.Lock()
	mgr.plugins[normalizePluginIDKey(mpStats.manifest.ID)] = mpStats
	mgr.plugins[normalizePluginIDKey(mpOther.manifest.ID)] = mpOther
	mgr.plugins[normalizePluginIDKey(mpForwarder.manifest.ID)] = mpForwarder
	mgr.mu.Unlock()
	mgr.registerPluginToken(mpStats, "tok-stats")
	mgr.registerPluginToken(mpOther, "tok-other")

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
			t.Fatalf("预期 HTTP 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		var resp pluginsdk.NotifySendResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析 NotifySendResponse 失败: %v body=%s", err, rec.Body.String())
		}
		return resp
	}

	// ==================== 场景 0：无命令记录（定时任务主动推送）严格 Fail-Closed ====================
	// 0a. 非超管 / 空 UserID 带任意群 chat_id -> Fail-Closed，绝不投递到群 -100200
	resp := postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "定时任务推送",
		Text:       "无命令上下文",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 0 {
		t.Fatalf("无命令记录且非超管时绝不应向 Telegram 投递，实际 tgSent=%+v", tgSent)
	}
	if len(observed) != 0 {
		t.Fatalf("默认 admin 范围下不应触发 notice.message 广播，实际 observed=%d", len(observed))
	}
	_ = resp
	resetCaptures()

	// 0b. 超管 UserID 但无命令记录，携带群 chat_id -> 仅按超管私聊 10001 路由，绝不泄露发往 -100200
	resp = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "定时任务超管推送",
		Text:       "应仅发私聊",
		UserID:     "10001",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if !resp.Success || resp.Delivered != 1 {
		t.Fatalf("超管主动推送应发往超管私聊，实际 resp=%+v", resp)
	}
	if len(tgSent) != 1 || tgSent[0].ChatID != "10001" {
		t.Fatalf("无命令记录时绝不可发送到群 -100200，必须仅发超管私聊 10001，实际 tgSent=%+v", tgSent)
	}
	if len(observed) != 0 {
		t.Fatalf("超管推送不应触发 notice.message，实际 observed=%d", len(observed))
	}
	resetCaptures()

	// ==================== 场景 1：群聊中超管触发 plugin.action 后连续回执 ====================
	reg, matched, derr := mgr.DispatchPluginCommand(context.Background(), PluginCommandDispatchInput{
		Command:  "/site_daily_statistic",
		Channel:  "telegram",
		UserID:   "10001",
		Username: "admin_user",
		ChatID:   "-100200",
	})
	if !matched || derr != nil || reg == nil || reg.PluginID != "SiteStatsPlug" {
		t.Fatalf("DispatchPluginCommand 失败: reg=%+v matched=%v err=%v", reg, matched, derr)
	}
	<-chStats

	// 第一条回执：带 userid="10001" 与 chat_id="-100200"、mtype=""
	resp1 := postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "开始刷新站点数据",
		Text:       "请稍候...",
		UserID:     "10001",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if !resp1.Success || resp1.Delivered != 1 || resp1.ChatID != "-100200" {
		t.Fatalf("超管群命令第一条回执失败: resp=%+v", resp1)
	}
	// 第二条回执：同一命令会话多条消息回执（不传 userid 仅传 chat_id 也应命中）
	resp2 := postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "站点数据刷新完成！",
		Text:       "总计 5 个站点",
		UserID:     "",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if !resp2.Success || resp2.Delivered != 1 || resp2.ChatID != "-100200" {
		t.Fatalf("超管群命令第二条回执失败: resp=%+v", resp2)
	}
	if len(tgSent) != 2 || tgSent[0].ChatID != "-100200" || tgSent[1].ChatID != "-100200" {
		t.Fatalf("两条命令回执均应精准投递至群 -100200（而非私聊 10001），实际 tgSent=%+v", tgSent)
	}
	if len(observed) != 0 {
		t.Fatalf("命令回执严禁触发 notice.message 广播，实际 observed=%d", len(observed))
	}
	resetCaptures()

	// ==================== 场景 2：群聊中非超管成员触发 plugin.action 后回执 ====================
	_, matched, derr = mgr.DispatchPluginCommand(context.Background(), PluginCommandDispatchInput{
		Command:  "/site_daily_statistic",
		Channel:  "telegram",
		UserID:   "20002",
		Username: "member_user",
		ChatID:   "-100200",
	})
	if !matched || derr != nil {
		t.Fatalf("非超管群命令派发失败: matched=%v err=%v", matched, derr)
	}
	<-chStats

	respMember := postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "站点数据刷新完成！",
		Text:       "非超管群成员回执",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if !respMember.Success || respMember.Delivered != 1 || respMember.ChatID != "-100200" {
		t.Fatalf("非超管群成员命令回执应成功送达群 -100200，实际 resp=%+v", respMember)
	}
	if len(tgSent) != 1 || tgSent[0].ChatID != "-100200" {
		t.Fatalf("非超管群成员回执应精准发往群 -100200，实际 tgSent=%+v", tgSent)
	}
	if len(observed) != 0 {
		t.Fatalf("非超管群成员回执严禁触发 notice.message 广播，实际 observed=%d", len(observed))
	}
	resetCaptures()

	// ==================== 场景 3：各类越权/未授权场景严格 Fail-Closed ====================
	// 3a. 跨插件 ID 冒用（OtherPlug 冒用 SiteStatsPlug 的会话）
	_ = postNotify("tok-other", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "跨插件冒用",
		Text:       "必须拦截",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 0 {
		t.Fatalf("跨插件冒用绝不可发往群 -100200，实际 tgSent=%+v", tgSent)
	}
	resetCaptures()

	// 3b. 跨 channel 冒用（telegram 入站，尝试往 wechat 或空 channel 发送）
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "wechat",
		MType:      "",
		Title:      "跨渠道冒用",
		Text:       "必须拦截",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "",
		MType:      "",
		Title:      "空渠道冒用",
		Text:       "必须拦截",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 0 || len(wecomSent) != 0 {
		t.Fatalf("跨渠道/空渠道调用绝不可绕过 Admin Fail-Closed，实际 tgSent=%+v wecomSent=%+v", tgSent, wecomSent)
	}
	resetCaptures()

	// 3c. 跨 chat_id 伪造（群 -100200 入站，尝试改发 -100999）
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "伪造其他群",
		Text:       "必须拦截",
		UserID:     "20002",
		ChatID:     "-100999",
		ForcePlain: true,
	})
	if len(tgSent) != 0 {
		t.Fatalf("未授权 chat_id=-100999 绝不可送达，实际 tgSent=%+v", tgSent)
	}
	resetCaptures()

	// 3d. 跨 userid 伪造（非超管 30003 从未在该群触发命令）
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "伪造其他用户",
		Text:       "必须拦截",
		UserID:     "30003",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 0 {
		t.Fatalf("未匹配 userid=30003 绝不可送达群 -100200，实际 tgSent=%+v", tgSent)
	}
	resetCaptures()

	// 3e. 敏感业务分类（如「站点」「115风控」）绝不借命令会话绕过 Admin 限制发到群里
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "站点",
		Title:      "敏感站点告警",
		Text:       "绝不能发到群聊",
		UserID:     "10001",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 1 || tgSent[0].ChatID != "10001" {
		t.Fatalf("非插件高敏分类「站点」必须仍走超管私聊 10001，绝不可发群 -100200，实际 tgSent=%+v", tgSent)
	}
	resetCaptures()

	// 3f. TTL 过期验证：虚拟时钟前进 14 分钟时仍在有效期内（且发信不续期），前进至满 15 分钟后严格过期 Fail-Closed
	mu.Lock()
	currentTime = currentTime.Add(14 * time.Minute)
	mu.Unlock()
	respBeforeExpire := postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "过期前临界回执",
		Text:       "应在 TTL 内生效且不续期",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if !respBeforeExpire.Success || respBeforeExpire.Delivered != 1 || len(tgSent) != 1 || tgSent[0].ChatID != "-100200" {
		t.Fatalf("14 分钟时仍在 TTL 内应成功送达群 -100200，实际 resp=%+v tgSent=%+v", respBeforeExpire, tgSent)
	}
	resetCaptures()

	mu.Lock()
	currentTime = currentTime.Add(1 * time.Minute) // 距命令派发已满 15 分钟
	mu.Unlock()
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "TTL 过期后回执",
		Text:       "必须 Fail-Closed 拦住",
		UserID:     "20002",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 0 {
		t.Fatalf("TTL 过期后非超管回执绝不可发送到群 -100200，实际 tgSent=%+v", tgSent)
	}
	// 超管在 TTL 过期后也必须退回私聊 10001，绝不发到群 -100200
	_ = postNotify("tok-stats", pluginsdk.NotifyMessageRequest{
		Channel:    "telegram",
		MType:      "",
		Title:      "TTL 过期后超管消息",
		Text:       "必须退回超管私聊",
		UserID:     "10001",
		ChatID:     "-100200",
		ForcePlain: true,
	})
	if len(tgSent) != 1 || tgSent[0].ChatID != "10001" {
		t.Fatalf("TTL 过期后超管消息必须仅发私聊 10001，绝不可发群 -100200，实际 tgSent=%+v", tgSent)
	}
	resetCaptures()
}

func TestIssue617_CommandReplySessionStoreCapacityAndRollback(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	store := &commandReplySessionStore{
		ttl:     15 * time.Minute,
		maxSize: 2,
		nowFn:   func() time.Time { return now },
		entries: make(map[commandReplySessionKey]commandReplySessionEntry),
	}

	// 1. 容量上限淘汰最旧条目
	store.record("PlugA", "telegram", "-1001", "u1")
	now = now.Add(time.Second)
	store.record("PlugA", "telegram", "-1002", "u2")
	now = now.Add(time.Second)
	store.record("PlugA", "telegram", "-1003", "u3")

	if store.isAuthorized("PlugA", "telegram", "-1001", "u1") {
		t.Fatal("超过容量上限后最旧会话 -1001 应被淘汰")
	}
	if !store.isAuthorized("PlugA", "telegram", "-1002", "u2") || !store.isAuthorized("PlugA", "telegram", "-1003", "u3") {
		t.Fatal("较新的会话 -1002 与 -1003 应保留有效")
	}

	// 2. DispatchPluginCommand 入队失败时必须回滚授权，不残留未送达命令的会话授权
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	fullCh := make(chan pluginsdk.PluginEvent, 1)
	fullCh <- pluginsdk.PluginEvent{Type: "dummy"} // 故意塞满触发入队失败
	mgr.mu.Lock()
	mgr.plugins["fullplug"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:   "FullPlug",
			Name: "队列满插件",
			Commands: []pluginsdk.PluginCommandSpec{
				{Cmd: "/full_cmd", Action: "full_cmd"},
			},
		},
		state:   StateRunning,
		enabled: true,
		eventCh: fullCh,
	}
	mgr.mu.Unlock()

	_, matched, derr := mgr.DispatchPluginCommand(context.Background(), PluginCommandDispatchInput{
		Command: "/full_cmd",
		Channel: "telegram",
		UserID:  "20002",
		ChatID:  "-100777",
	})
	if !matched || derr == nil {
		t.Fatalf("期望队列满时匹配命令但返回入队错误，实际 matched=%v err=%v", matched, derr)
	}
	if mgr.isAuthorizedCommandReply("FullPlug", "telegram", "-100777", "20002") {
		t.Fatal("入队失败的命令必须回滚会话授权，绝不可残留授权记录")
	}
}
