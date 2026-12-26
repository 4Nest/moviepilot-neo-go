package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// H20-R08-01 回归：Telegram Bot 入库链接处理器 handleIngestLink 必须校验管理员权限，
// 拒绝普通白名单用户及群成员提交 115 离线下载，仅允许管理员提交。
func TestBatch4A_R08_01_TelegramBotIngestLinkRequiresAdmin(t *testing.T) {
	ctx := context.Background()

	var (
		mu          sync.Mutex
		offlineHits []string
		tgReplies   []string
		busEvents   atomic.Int32
	)

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		offlineHits = append(offlineHits, r.URL.Path+"|"+string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "quota"):
			_, _ = w.Write([]byte(`{"state":true,"data":{"total":100,"surplus":99}}`))
		case strings.Contains(r.URL.Path, "add_task_urls"):
			_, _ = w.Write([]byte(`{"state":true,"data":[{"state":true,"info_hash":"0123456789abcdef0123456789abcdef01234567","name":"Movie"}]}`))
		default:
			_, _ = w.Write([]byte(`{"state":true}`))
		}
	}))
	defer cloudSrv.Close()

	cloudCli := cloud115.NewClient(cloud115.Config{
		OpenAPIBaseURL: cloudSrv.URL,
		OfflineBaseURL: cloudSrv.URL,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "test-115-token",
			ExpiresIn:   3600,
			RefreshTime: time.Now().Unix(),
		},
	})

	bus := eventbus.New(16)
	defer bus.Close()
	unsub := bus.Subscribe(domain.EventMessageAction, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok && m["source"] == "telegram_ingest" {
			busEvents.Add(1)
		}
	})
	defer unsub()

	sched := scheduler.New(scheduler.Options{})
	_ = sched.Register(scheduler.JobConfig{
		ID:   scheduler.JobCloud115OfflineSync,
		Name: "OfflineSync",
		Fn: func(context.Context, scheduler.ProgressReporter) error {
			return nil
		},
	})
	sched.Start()
	defer func() { _ = sched.Stop(context.Background()) }()

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		tgReplies = append(tgReplies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":501}}`))
	}))
	defer tgSrv.Close()

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "100000:TEST_INGEST_TOKEN",
		DefaultChatID:      "-100555",
		AllowedChatIDs:     []string{"-100555", "10001"},
		AllowedUserIDs:     []string{"10001", "20002"},
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})

	handler := api.NewTelegramBotHandler(api.TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		Bus:            bus,
		Cloud115:       cloudCli,
		Scheduler:      sched,
	})

	// 1. 非管理员白名单用户发送磁力链接：必须拒绝并回复权限提示，不触发 115 离线下载与事件广播
	nonAdmin := &notify.TelegramUser{ID: 20002, Username: "guest"}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 1,
		Message: &notify.TelegramMessage{
			MessageID: 10,
			Chat:      notify.TelegramChat{ID: -100555, Type: "group"},
			From:      nonAdmin,
			Text:      "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		},
	}, *handler); err != nil {
		t.Fatalf("非管理员 DispatchUpdate 失败: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	nonAdminOfflineCount := len(offlineHits)
	nonAdminReply := strings.Join(tgReplies, "\n")
	tgReplies = nil
	mu.Unlock()

	if nonAdminOfflineCount != 0 {
		t.Fatalf("非管理员严禁提交 115 离线任务，实际调用次数=%d", nonAdminOfflineCount)
	}
	if busEvents.Load() != 0 {
		t.Fatalf("非管理员严禁广播 telegram_ingest 事件，实际=%d", busEvents.Load())
	}
	if !strings.Contains(nonAdminReply, "权限不足") {
		t.Fatalf("非管理员提交入库链接应回复明确中文权限不足提示，实际回复=%s", nonAdminReply)
	}

	// 2. 群聊未配置 TELEGRAM_ADMINS 场景下普通成员发送 ed2k 链接：同样拒绝
	groupOnlyCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram-group",
		BotToken:           "100000:TEST_GROUP_TOKEN",
		DefaultChatID:      "-100777",
		AllowedChatIDs:     []string{"-100777"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})
	groupHandler := api.NewTelegramBotHandler(api.TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return groupOnlyCli },
		Bus:            bus,
		Cloud115:       cloudCli,
		Scheduler:      sched,
	})
	if err := groupOnlyCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 2,
		Message: &notify.TelegramMessage{
			MessageID: 11,
			Chat:      notify.TelegramChat{ID: -100777, Type: "group"},
			From:      &notify.TelegramUser{ID: 30003, Username: "member"},
			Text:      "ed2k://|file|Sample.Movie.2024.mkv|1048576|0123456789ABCDEF0123456789ABCDEF|/",
		},
	}, *groupHandler); err != nil {
		t.Fatalf("群成员 DispatchUpdate 失败: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	groupOfflineCount := len(offlineHits)
	tgReplies = nil
	mu.Unlock()
	if groupOfflineCount != 0 || busEvents.Load() != 0 {
		t.Fatalf("默认群成员未配置管理员时严禁提交离线下载，offline=%d bus=%d", groupOfflineCount, busEvents.Load())
	}

	// 3. 管理员发送磁力链接：正常放行提交 115 离线下载并发布事件
	adminUser := &notify.TelegramUser{ID: 10001, Username: "owner"}
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 3,
		Message: &notify.TelegramMessage{
			MessageID: 12,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      adminUser,
			Text:      "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		},
	}, *handler); err != nil {
		t.Fatalf("管理员 DispatchUpdate 失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for busEvents.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	addTaskCount := 0
	for _, h := range offlineHits {
		if strings.Contains(h, "/open/offline/add_task_urls") {
			addTaskCount++
		}
	}
	mu.Unlock()
	if addTaskCount != 1 || busEvents.Load() != 1 {
		t.Fatalf("管理员提交磁力链接应成功入库并广播一次事件，实际 addTaskCount=%d busEvents=%d", addTaskCount, busEvents.Load())
	}
}

// H20-R08-02 回归：handleRequestApproval 在同时注入 Bus 与 PluginMgr 时仅通过 Bus 单次派发，
// 不再双重投递 message.action 给插件；当仅注入 PluginMgr 且 Bus 为 nil 时仍能回退直调派发 1 次。
func TestBatch4A_R08_02_RequestApprovalSingleDispatchesMessageAction(t *testing.T) {
	ctx := context.Background()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("定位仓库根目录失败: %v", err)
	}

	var (
		mu         sync.Mutex
		pluginHits []string
	)
	collectorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		pluginHits = append(pluginHits, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer collectorSrv.Close()

	pluginsDir := t.TempDir()
	plugDir := filepath.Join(pluginsDir, "ApprovalProbe")
	srcDir := filepath.Join(t.TempDir(), "approvalprobe_src")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	probeSrc := `package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type probe struct{}

func (p *probe) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "ApprovalProbe",
		Name:       "ApprovalProbe",
		Version:    "1.0.0",
		Binary:     "approvalprobe",
		Events:     []string{pluginsdk.EventMessageAction},
	}
}

func (p *probe) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *probe) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return &pluginsdk.ActionResponse{}
}

func (p *probe) OnEvent(_ context.Context, ev pluginsdk.PluginEvent) error {
	target := __COLLECTOR_URL__
	if target != "" {
		b, _ := json.Marshal(ev)
		resp, err := http.Post(target, "application/json", bytes.NewReader(b))
		if err == nil {
			_ = resp.Body.Close()
		}
	}
	return nil
}

func (p *probe) Stop(_ context.Context) error { return nil }

func main() {
	if err := pluginsdk.Serve(&probe{}); err != nil {
		log.Fatal(err)
	}
}
`
	probeSrc = strings.ReplaceAll(probeSrc, "__COLLECTOR_URL__", "`"+collectorSrv.URL+"`")
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(probeSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(plugDir, "approvalprobe")
	cmd := exec.Command("go", "build", "-o", binPath, mainPath)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译探测插件失败: %v\n%s", err, string(out))
	}

	manifestYAML := "api_version: 1\nruntime: binary\nid: ApprovalProbe\nname: ApprovalProbe\nversion: 1.0.0\nbinary: approvalprobe\nevents:\n  - message.action\n"
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.New(16)
	defer bus.Close()

	cfgDir := t.TempDir()
	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: pluginsDir,
		ConfigDir:  cfgDir,
	}, pluginhost.Capabilities{
		EventBus: bus,
	})
	if err != nil {
		t.Fatalf("创建 pluginhost.Manager 失败: %v", err)
	}
	defer func() { _ = pluginMgr.Shutdown(context.Background()) }()

	if _, err := pluginMgr.Discover(ctx); err != nil {
		t.Fatalf("扫描插件失败: %v", err)
	}
	if err := pluginMgr.StartPlugin(ctx, "ApprovalProbe"); err != nil {
		t.Fatalf("启动探测插件失败: %v", err)
	}

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":601}}`))
	}))
	defer tgSrv.Close()

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "100000:TEST_APPROVAL_TOKEN",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001"},
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})

	// 1. Bus + PluginMgr 同时注入：精确投递 1 次
	handler := api.NewTelegramBotHandler(api.TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		Bus:            bus,
		PluginMgr:      pluginMgr,
	})
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 2,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-req-approve",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 601, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "req:approve:req-2026",
		},
	}, *handler); err != nil {
		t.Fatalf("DispatchUpdate 失败: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(pluginHits)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 稍候确认不会有第二次重复投递
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	gotHits := len(pluginHits)
	pluginHits = nil
	mu.Unlock()

	if gotHits != 1 {
		t.Fatalf("期望审批事件精确投递 1 次（禁止 Bus+PluginMgr 双重投递），实际收到=%d", gotHits)
	}

	// 2. 仅注入 PluginMgr（Bus == nil）：回退直调 PluginMgr 精确投递 1 次
	fallbackHandler := api.NewTelegramBotHandler(api.TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		PluginMgr:      pluginMgr,
	})
	if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
		UpdateID: 3,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      "cb-req-reject",
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 602, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    "req:reject:req-2027",
		},
	}, *fallbackHandler); err != nil {
		t.Fatalf("回退分支 DispatchUpdate 失败: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(pluginHits)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	fallbackHits := len(pluginHits)
	mu.Unlock()
	if fallbackHits != 1 {
		t.Fatalf("无 Bus 时回退直调 PluginMgr 应精确投递 1 次，实际=%d", fallbackHits)
	}
}

// H20-R08-05 回归：makeTGApproverChecker 严禁将 plugin_chat_id 当作审批人用户 ID/用户名放行，
// 仅真实 Telegram 管理员（TELEGRAM_ADMINS 或未设管理员时的单聊主 chat_id）可通过审批校验。
func TestBatch4A_R08_05_TGApproverRejectsPluginChatIDBypass(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "batch4a_r08_05.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Notifications", []map[string]any{
		{
			"name":    "tg-admin",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "123456:TOKEN",
				"TELEGRAM_CHAT_ID": "-100999",
				"TELEGRAM_ADMINS":  "111",
			},
		},
	}); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	caps := api.NewPluginCapabilities(database, nil, nil, nil, nil, nil, nil, nil)

	// 1. 非管理员不传 PluginChatID -> false
	if ok, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:   "888",
		Username: "mallory",
	}); err != nil || ok {
		t.Fatalf("非管理员未传 PluginChatID 不应通过: ok=%v err=%v", ok, err)
	}

	// 2. 非管理员传入私聊同名 PluginChatID ("888") -> 必须 false
	if ok, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:       "888",
		Username:     "mallory",
		PluginChatID: "888",
	}); err != nil || ok {
		t.Fatalf("传入私聊同值 plugin_chat_id 严禁绕过管理员校验: ok=%v err=%v", ok, err)
	}

	// 3. 非管理员传入用户名同值 PluginChatID ("mallory") -> 必须 false
	if ok, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:       "888",
		Username:     "mallory",
		PluginChatID: "mallory",
	}); err != nil || ok {
		t.Fatalf("传入用户名同值 plugin_chat_id 严禁绕过管理员校验: ok=%v err=%v", ok, err)
	}

	// 4. 真实管理员 -> true
	if ok, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:       "111",
		Username:     "admin_user",
		PluginChatID: "-100999",
	}); err != nil || !ok {
		t.Fatalf("真实配置的 TELEGRAM_ADMINS 应通过校验: ok=%v err=%v", ok, err)
	}

	// 5. 未单独配置 TELEGRAM_ADMINS 时，仅单聊主 TELEGRAM_CHAT_ID 可通过，非管理员携带 plugin_chat_id 仍被拒
	if err := database.SetConfig(ctx, "Notifications", []map[string]any{
		{
			"name":    "tg-private-owner",
			"type":    "tg",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "123456:TOKEN2",
				"TELEGRAM_CHAT_ID": "222",
			},
		},
	}); err != nil {
		t.Fatalf("SetConfig private owner: %v", err)
	}
	if ok, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID: "222",
	}); err != nil || !ok {
		t.Fatalf("单聊主 TELEGRAM_CHAT_ID 应通过审批校验: ok=%v err=%v", ok, err)
	}
	if ok, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:       "888",
		PluginChatID: "888",
	}); err != nil || ok {
		t.Fatalf("单聊场景非管理员伪造 plugin_chat_id 严禁通过校验: ok=%v err=%v", ok, err)
	}
}

// H20-R08-06 回归：模板测试端点必须检查 SendWithStats 实际送达数，
// 在全局 scope=off 或 scope=admin 无有效管理员（零投递）时返回 success:false 并给出清晰原因。
func TestBatch4A_R08_06_TemplateTestZeroDeliveredReportsFailure(t *testing.T) {
	ctx := context.Background()
	ts, database, _, disp, token, cleanup := newNotificationTemplateTestEnv(t)
	defer cleanup()

	var tgCalls atomic.Int32
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tgCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":701}}`))
	}))
	defer tgSrv.Close()

	if err := database.SetConfig(ctx, "Notifications", []map[string]any{
		{
			"name":    "TG-TemplateTest",
			"type":    "telegram",
			"enabled": true,
			"switchs": []string{"整理"},
			"config": map[string]any{
				"TELEGRAM_TOKEN":        "100000:TEST_TPL_TOKEN",
				"TELEGRAM_CHAT_ID":      "-100888",
				"TELEGRAM_API_URL":      tgSrv.URL,
				"TELEGRAM_RICH_MESSAGE": true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "tg-templatetest",
		BotToken:           "100000:TEST_TPL_TOKEN",
		DefaultChatID:      "-100888",
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: true,
		HTTPClient:         tgSrv.Client(),
	})

	callTemplateTest := func() map[string]any {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{
			"template_type":  notify.TemplateTypeOrganizeSuccess,
			"plain_template": notify.DefaultNotificationTemplate(notify.TemplateTypeOrganizeSuccess),
			"media_kind":     "movie",
			"mode":           "rich",
		})
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/system/notification/template/test", bytes.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("期望 HTTP 200，实际=%d", resp.StatusCode)
		}
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	// 1. 全局 scope=off -> 0 投递，必须返回 success:false
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{Driver: tgCli, Type: "telegram", Switches: []string{"整理"}}},
		map[string]notify.NotificationScope{
			"整理入库": notify.NotificationScopeOff,
		},
	)
	offBody := callTemplateTest()
	if tgCalls.Load() != 0 {
		t.Fatalf("scope=off 不应调用 Telegram API，实际=%d", tgCalls.Load())
	}
	if offBody["success"] != false {
		t.Fatalf("scope=off 零投递时必须返回 success:false，实际=%+v", offBody)
	}
	if msg, _ := offBody["message"].(string); !strings.Contains(msg, "未实际投递") {
		t.Fatalf("scope=off 失败消息应明确说明未实际投递，实际=%q", msg)
	}

	// 2. 全局 scope=admin 且群聊渠道无有效管理员目标 -> Fail-Closed 0 投递，必须返回 success:false
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{Driver: tgCli, Type: "telegram", Switches: []string{"整理"}}},
		map[string]notify.NotificationScope{
			"整理入库": notify.NotificationScopeAdmin,
		},
	)
	adminBody := callTemplateTest()
	if tgCalls.Load() != 0 {
		t.Fatalf("scope=admin 无管理员目标时不应发送，实际=%d", tgCalls.Load())
	}
	if adminBody["success"] != false {
		t.Fatalf("scope=admin 零投递时必须返回 success:false，实际=%+v", adminBody)
	}

	// 3. 全局 scope=all 且渠道开关使用别名「整理」 -> 正常送达 1 次，返回 success:true
	disp.ReplaceAllWithScopes(
		[]notify.ChannelRegistration{{Driver: tgCli, Type: "telegram", Switches: []string{"整理"}}},
		map[string]notify.NotificationScope{
			"整理入库": notify.NotificationScopeAll,
		},
	)
	allBody := callTemplateTest()
	if tgCalls.Load() != 1 {
		t.Fatalf("scope=all 时应实际投递 1 次，实际=%d", tgCalls.Load())
	}
	if allBody["success"] != true {
		t.Fatalf("scope=all 正常送达应返回 success:true，实际=%+v", allBody)
	}
}

// H20-R08-07 回归（API 写入层）：POST /api/v1/system/setting/Notifications 拒绝不区分大小写的重名通知渠道。
func TestBatch4A_R08_07_NotificationsSettingRejectsDuplicateNames(t *testing.T) {
	ts, _, _, _, token, cleanup := newNotificationTemplateTestEnv(t)
	defer cleanup()

	dupPayload := []map[string]any{
		{"name": "NotifyBot", "type": "telegram", "enabled": true, "config": map[string]any{"TELEGRAM_TOKEN": "111:AAA"}},
		{"name": "notifybot", "type": "telegram", "enabled": true, "config": map[string]any{"TELEGRAM_TOKEN": "222:BBB"}},
	}
	code, resp := doAuthJSON(t, ts.URL, token, http.MethodPost, "/api/v1/system/setting/Notifications", dupPayload)
	if code != http.StatusBadRequest {
		t.Fatalf("重名通知渠道必须返回 400，实际 code=%d body=%+v", code, resp)
	}

	uniquePayload := []map[string]any{
		{"name": "NotifyBot-A", "type": "telegram", "enabled": true, "config": map[string]any{"TELEGRAM_TOKEN": "111:AAA"}},
		{"name": "NotifyBot-B", "type": "telegram", "enabled": true, "config": map[string]any{"TELEGRAM_TOKEN": "222:BBB"}},
	}
	code2, resp2 := doAuthJSON(t, ts.URL, token, http.MethodPost, "/api/v1/system/setting/Notifications", uniquePayload)
	if code2 != http.StatusOK || resp2["success"] != true {
		t.Fatalf("不重名通知渠道应保存成功，实际 code=%d body=%+v", code2, resp2)
	}
}
