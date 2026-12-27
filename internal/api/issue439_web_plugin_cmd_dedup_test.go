package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue439PluginCollector struct {
	mu     sync.Mutex
	events []pluginsdk.PluginEvent
}

func (c *issue439PluginCollector) add(ev pluginsdk.PluginEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *issue439PluginCollector) snapshot() []pluginsdk.PluginEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]pluginsdk.PluginEvent, len(c.events))
	copy(out, c.events)
	return out
}

func (c *issue439PluginCollector) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = nil
}

// setupIssue439DualEventPlugin 启动一个同时订阅 plugin.action 与 message.action 且声明 /sa_toggle 命令的真实插件，
// 用于端到端验证 Issue #439：Web 消息入口命中插件命令时只投递一次 plugin.action，绝不双投递 message.action。
func setupIssue439DualEventPlugin(t *testing.T, bus *eventbus.Bus) (*pluginhost.Manager, *issue439PluginCollector) {
	t.Helper()
	ctx := context.Background()
	collector := &issue439PluginCollector{}
	collectorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev pluginsdk.PluginEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err == nil {
			collector.add(ev)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collectorSrv.Close)

	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "ToggleProbe")
	srcDir := filepath.Join(tmpDir, "src")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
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

type toggleProbe struct{}

func (p *toggleProbe) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    pluginsdk.RuntimeBinary,
		ID:         "ToggleProbe",
		Name:       "ToggleProbe",
		Version:    "1.0.0",
		Binary:     "toggleprobe",
		Events:     []string{pluginsdk.EventPluginAction, pluginsdk.EventMessageAction},
	}
}

func (p *toggleProbe) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *toggleProbe) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}

func (p *toggleProbe) Stop(_ context.Context) error { return nil }

func (p *toggleProbe) OnEvent(_ context.Context, ev pluginsdk.PluginEvent) error {
	raw, _ := json.Marshal(ev)
	resp, err := http.Post(` + "`" + collectorSrv.URL + "`" + `, "application/json", bytes.NewReader(raw))
	if err == nil {
		_ = resp.Body.Close()
	}
	return nil
}

func main() {
	if err := pluginsdk.Serve(&toggleProbe{}); err != nil {
		log.Fatal(err)
	}
}
`
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(probeSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(plugDir, "toggleprobe")
	buildCmd := exec.Command("go", "build", "-o", binPath, mainPath)
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("编译测试插件失败: %v\n%s", bErr, string(out))
	}

	manifestYAML := `api_version: 1
runtime: binary
id: ToggleProbe
name: ToggleProbe
version: 1.0.0
binary: toggleprobe
events:
  - plugin.action
  - message.action
commands:
  - cmd: /sa_toggle
    action: toggle
    title: 切换订阅状态
    desc: 切换指定订阅启用状态
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    tmpDir,
		StartTimeout: 8 * time.Second,
		StopTimeout:  2 * time.Second,
	}, pluginhost.Capabilities{
		EventBus: bus,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Shutdown(context.Background())
	})

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	if err := mgr.StartPlugin(ctx, "ToggleProbe"); err != nil {
		t.Fatalf("StartPlugin 失败: %v", err)
	}
	return mgr, collector
}

func TestIssue439_WebMessagePluginCommandDoesNotDoubleDispatchMessageAction(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3802,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue439_secret_key_001",
		ResourceSecretKey:                "issue439_res_secret_001",
		APIToken:                         "issue439_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(64)
	t.Cleanup(bus.Close)

	mgr, collector := setupIssue439DualEventPlugin(t, bus)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Cache:           cache.NewShardedLRU(64, 4),
		Bus:             bus,
		Auth:            authSvc,
		Notifier:        notify.NewDispatcher(notify.QueueOptions{}),
		TemplateSandbox: notify.NewTemplateSandbox(),
		PluginManager:   mgr,
	})

	// 登录获取管理员 JWT
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader("username=admin&password=Admin%402026%21"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("登录失败: code=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("解析 token 失败: err=%v body=%s", err, loginRec.Body.String())
	}

	var (
		busMu     sync.Mutex
		busEvents []domain.Event
	)
	unsub := bus.Subscribe(domain.EventMessageAction, func(_ context.Context, ev domain.Event) {
		busMu.Lock()
		busEvents = append(busEvents, ev)
		busMu.Unlock()
	})
	t.Cleanup(unsub)

	snapshotBusEvents := func() []domain.Event {
		busMu.Lock()
		defer busMu.Unlock()
		out := make([]domain.Event, len(busEvents))
		copy(out, busEvents)
		return out
	}
	resetEvents := func() {
		busMu.Lock()
		busEvents = nil
		busMu.Unlock()
		collector.reset()
	}
	postWebMsg := func(payload map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/message/web", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/message/web 失败: code=%d body=%s", rec.Code, rec.Body.String())
		}
		var apiResp APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil || !apiResp.Success {
			t.Fatalf("POST /api/v1/message/web 响应异常: err=%v body=%s", err, rec.Body.String())
		}
	}

	// 1. 发送已注册插件命令：必须只发布 plugin.action，且严禁再发布 EventMessageAction
	t.Run("matched_plugin_command_skips_message_action", func(t *testing.T) {
		resetEvents()
		postWebMsg(map[string]any{"text": "/sa_toggle 701"})

		deadline := time.Now().Add(4 * time.Second)
		for len(collector.snapshot()) == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		// 留出短暂静默窗口确认没有后续重复投递的 message.action
		time.Sleep(200 * time.Millisecond)

		gotPluginEvs := collector.snapshot()
		if len(gotPluginEvs) != 1 {
			t.Fatalf("命中插件命令时插件应仅收到 1 条事件，实际收到 %d 条: %+v", len(gotPluginEvs), gotPluginEvs)
		}
		ev := gotPluginEvs[0]
		if ev.Type != pluginsdk.EventPluginAction {
			t.Fatalf("期望事件类型为 %s，实际=%s", pluginsdk.EventPluginAction, ev.Type)
		}
		if ev.Payload["plugin_id"] != "ToggleProbe" || ev.Payload["command"] != "/sa_toggle" ||
			ev.Payload["action"] != "toggle" || ev.Payload["args"] != "701" ||
			ev.Payload["channel"] != "web" || ev.Payload["userid"] != "admin" {
			t.Fatalf("plugin.action 载荷不符合预期: %#v", ev.Payload)
		}
		if gotBusEvs := snapshotBusEvents(); len(gotBusEvs) != 0 {
			t.Fatalf("命中插件命令时严禁再发布 EventMessageAction，实际发布 %d 次: %+v", len(gotBusEvs), gotBusEvs)
		}

		// 确认 Web 消息仍正常落库
		msgs, err := database.ListMessages(ctx, 1, 10)
		if err != nil || len(msgs) == 0 || msgs[0].Text != "/sa_toggle 701" {
			t.Fatalf("命中插件命令后消息仍应正常落库，实际 msgs=%+v err=%v", msgs, err)
		}
	})

	// 2. 发送未注册斜杠命令：必须正常发布 EventMessageAction（且不发布 plugin.action）
	t.Run("unmatched_slash_command_publishes_message_action", func(t *testing.T) {
		resetEvents()
		postWebMsg(map[string]any{"text": "/unknown_cmd 123"})

		deadline := time.Now().Add(4 * time.Second)
		for (len(snapshotBusEvents()) == 0 || len(collector.snapshot()) == 0) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		gotBusEvs := snapshotBusEvents()
		if len(gotBusEvs) != 1 {
			t.Fatalf("未命中插件命令时应发布 1 次 EventMessageAction，实际=%d", len(gotBusEvs))
		}
		payload, _ := gotBusEvs[0].Payload.(map[string]any)
		if payload["channel"] != "web" || payload["text"] != "/unknown_cmd 123" {
			t.Fatalf("EventMessageAction 载荷异常: %#v", payload)
		}
		gotPluginEvs := collector.snapshot()
		if len(gotPluginEvs) != 1 || gotPluginEvs[0].Type != pluginsdk.EventMessageAction {
			t.Fatalf("未命中插件命令时订阅者应仅收到 1 条 message.action，实际=%+v", gotPluginEvs)
		}
	})

	// 3. 发送宿主保留命令（如 /help，绝不会被注册为插件命令）：必须正常发布 EventMessageAction
	t.Run("reserved_host_command_publishes_message_action", func(t *testing.T) {
		resetEvents()
		postWebMsg(map[string]any{"text": "/help"})

		deadline := time.Now().Add(4 * time.Second)
		for (len(snapshotBusEvents()) == 0 || len(collector.snapshot()) == 0) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		gotBusEvs := snapshotBusEvents()
		if len(gotBusEvs) != 1 {
			t.Fatalf("宿主保留命令 /help 应正常发布 1 次 EventMessageAction，实际=%d", len(gotBusEvs))
		}
		gotPluginEvs := collector.snapshot()
		if len(gotPluginEvs) != 1 || gotPluginEvs[0].Type != pluginsdk.EventMessageAction {
			t.Fatalf("宿主保留命令不应被路由为 plugin.action，实际=%+v", gotPluginEvs)
		}
	})

	// 4. 发送普通文本消息：必须正常发布 EventMessageAction
	t.Run("plain_text_publishes_message_action", func(t *testing.T) {
		resetEvents()
		postWebMsg(map[string]any{"title": "Web 交互", "text": "普通消息内容"})

		deadline := time.Now().Add(4 * time.Second)
		for (len(snapshotBusEvents()) == 0 || len(collector.snapshot()) == 0) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		gotBusEvs := snapshotBusEvents()
		if len(gotBusEvs) != 1 {
			t.Fatalf("普通文本消息应发布 1 次 EventMessageAction，实际=%d", len(gotBusEvs))
		}
		payload, _ := gotBusEvs[0].Payload.(map[string]any)
		if payload["channel"] != "web" || payload["title"] != "Web 交互" || payload["text"] != "普通消息内容" {
			t.Fatalf("普通文本 EventMessageAction 载荷异常: %#v", payload)
		}
		gotPluginEvs := collector.snapshot()
		if len(gotPluginEvs) != 1 || gotPluginEvs[0].Type != pluginsdk.EventMessageAction {
			t.Fatalf("普通文本消息应仅触发 message.action，实际=%+v", gotPluginEvs)
		}
	})
}
