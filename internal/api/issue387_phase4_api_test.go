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
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// setupPhase4RealPluginManager 构建并真实启动一个极简 UDS 插件子进程，用于端到端验证：
// 1. manifest.commands 与 manifest.notice_types 加载注册；
// 2. Telegram 授权命令精准投递 plugin.action 到真实插件 OnEvent 回调。
func setupPhase4RealPluginManager(t *testing.T) (*pluginhost.Manager, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "SubAssist")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	eventsLogPath := filepath.Join(tmpDir, "received_events.jsonl")

	// 编写一个极简真实 Go 插件（在仓库根目录复用现有 go.mod 离线零联网极速编译）
	srcDir := filepath.Join(tmpDir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mainGo := `package main

import (
	"context"
	"encoding/json"
	"log"
	"os"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type demoPlugin struct {
	outPath string
}

func (p *demoPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    pluginsdk.RuntimeBinary,
		ID:         "SubAssist",
		Name:       "订阅助手",
		Version:    "1.0.0",
		Binary:     "subassist",
	}
}

func (p *demoPlugin) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *demoPlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}

func (p *demoPlugin) Stop(_ context.Context) error { return nil }

func (p *demoPlugin) OnEvent(_ context.Context, ev pluginsdk.PluginEvent) error {
	raw, _ := json.Marshal(ev)
	f, err := os.OpenFile(p.outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(raw, '\n'))
	return err
}

func main() {
	outPath := ` + "`" + eventsLogPath + "`" + `
	if err := pluginsdk.Serve(&demoPlugin{outPath: outPath}); err != nil {
		log.Fatal(err)
	}
}
`
	mainGoPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainGoPath, []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(plugDir, "subassist")
	buildCmd := exec.Command("go", "build", "-o", binPath, mainGoPath)
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("编译测试插件失败: %v\n%s", bErr, string(out))
	}

	manifestYAML := `api_version: 1
runtime: binary
id: SubAssist
name: 订阅助手
version: 1.0.0
binary: subassist
events:
  - plugin.action
commands:
  - cmd: /sa_status
    action: status
    title: 订阅助手状态
    desc: 查看订阅助手运行状态
notice_types:
  - type: subscribe_pending
    name: 待定观察
    description: 完成被否决进入待定状态时发送
    variables:
      - name: title_year
        description: 影片
        example: 示例剧集 (2025)
      - name: reason
        description: 原因
        example: 站点发现更高集数
    sample:
      content:
        title: 示例剧集 (2025) 进入待定观察
        fields:
          - label: 原因
            value: 站点发现更高集数
            short: true
        blocks:
          - title: 诊断明细
            lines:
              - M=12
              - S=16
            collapsed: true
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:   pluginsDir,
		ConfigDir:    tmpDir,
		StartTimeout: 8 * time.Second,
		StopTimeout:  2 * time.Second,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	if err := mgr.StartPlugin(ctx, "SubAssist"); err != nil {
		t.Fatalf("StartPlugin 失败: %v", err)
	}
	return mgr, eventsLogPath
}

func newPhase4AdminTestServer(t *testing.T, mgr *pluginhost.Manager) (*Server, *db.DB, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "phase4_test_secret_001",
		ResourceSecretKey:                "phase4_test_res_secret_001",
		APIToken:                         "phase4_test_api_token",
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
	bus := eventbus.New(64)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	disp := notify.NewDispatcher(notify.QueueOptions{})
	srv := NewServer(Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Cache:           cache.NewShardedLRU(64, 4),
		Bus:             bus,
		Auth:            authSvc,
		Notifier:        disp,
		TemplateSandbox: notify.NewTemplateSandbox(),
		PluginManager:   mgr,
	})

	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader("username=admin&password=Admin%402026%21"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("管理员登录失败: code=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("解析管理员 token 失败: err=%v body=%s", err, loginRec.Body.String())
	}
	return srv, database, tokResp.AccessToken
}

func TestIssue387Phase4_TelegramCommandsAuthAndRouting(t *testing.T) {
	mgr, eventsLogPath := setupPhase4RealPluginManager(t)

	// 1. BuildTelegramCommands 汇总内置 + 插件命令且不覆盖内置命令
	cmds := BuildTelegramCommands(mgr)
	foundBuiltin := false
	foundPlugin := false
	for _, c := range cmds {
		if c.Command == "help" {
			foundBuiltin = true
		}
		if c.Command == "sa_status" {
			foundPlugin = true
		}
	}
	if !foundBuiltin || !foundPlugin {
		t.Fatalf("BuildTelegramCommands 缺少内置或插件命令: %+v", cmds)
	}

	// 2. 搭建模拟 Telegram Bot 服务端验证鉴权与路由
	var tgReplies []string
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if txt, _ := body["text"].(string); txt != "" {
			tgReplies = append(tgReplies, txt)
		}
		if rich, ok := body["rich_message"].(map[string]any); ok {
			if h, _ := rich["html"].(string); h != "" {
				tgReplies = append(tgReplies, h)
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer tgSrv.Close()

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:          "telegram",
		BotToken:      "123456:TEST_TOKEN_DO_NOT_LEAK",
		DefaultChatID: "90001",
		AdminUserIDs:  []string{"90001"},
		APIBaseURL:    tgSrv.URL,
		HTTPClient:    tgSrv.Client(),
	})

	handler := NewTelegramBotHandler(TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		PluginMgr:      mgr,
	})

	// 2a. 未授权用户发送插件命令 -> 必须被 Telegram 鉴权拦截，绝不投递 plugin.action
	unauthUpd := notify.TelegramUpdate{
		UpdateID: 1,
		Message: &notify.TelegramMessage{
			MessageID: 10,
			Chat:      notify.TelegramChat{ID: 77777, Type: "private"},
			From:      &notify.TelegramUser{ID: 77777, Username: "intruder"},
			Text:      "/sa_status all",
		},
	}
	if err := tgCli.DispatchUpdate(context.Background(), unauthUpd, *handler); err == nil {
		t.Fatal("未授权用户发送插件命令应被拒绝")
	}
	if _, statErr := os.Stat(eventsLogPath); statErr == nil {
		t.Fatal("未授权用户不应触发真实插件收到任何 plugin.action 事件")
	}

	// 2b. 已授权用户发送插件命令 -> 精准投递 plugin.action 到真实 UDS 插件进程
	authUpd := notify.TelegramUpdate{
		UpdateID: 2,
		Message: &notify.TelegramMessage{
			MessageID: 11,
			Chat:      notify.TelegramChat{ID: 90001, Type: "private"},
			From:      &notify.TelegramUser{ID: 90001, Username: "owner"},
			Text:      "/sa_status detail",
		},
	}
	if err := tgCli.DispatchUpdate(context.Background(), authUpd, *handler); err != nil {
		t.Fatalf("已授权用户发送插件命令失败: %v", err)
	}

	// 等待真实子进程异步接收并落盘事件
	var gotEv pluginsdk.PluginEvent
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(eventsLogPath)
		if err == nil && len(bytes.TrimSpace(raw)) > 0 {
			line := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))[0]
			if err := json.Unmarshal(line, &gotEv); err == nil {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if gotEv.Type != pluginsdk.EventPluginAction {
		t.Fatalf("真实插件未收到 plugin.action 事件: %+v", gotEv)
	}
	if gotEv.Payload["command"] != "/sa_status" || gotEv.Payload["action"] != "status" || gotEv.Payload["args"] != "detail" {
		t.Fatalf("plugin.action 载荷不符合预期: %#v", gotEv.Payload)
	}
	rawBytes, _ := json.Marshal(gotEv.Payload)
	if strings.Contains(string(rawBytes), "TEST_TOKEN_DO_NOT_LEAK") {
		t.Fatal("plugin.action 载荷泄露了 Bot Token")
	}
	for _, rep := range tgReplies {
		if strings.Contains(rep, "未知命令") {
			t.Fatalf("匹配插件命令后不应回复未知命令: %s", rep)
		}
	}
}

func TestIssue387Phase4_NotificationTemplateCatalogPreviewAndRuntimeRender(t *testing.T) {
	mgr, _ := setupPhase4RealPluginManager(t)
	srv, database, token := newPhase4AdminTestServer(t, mgr)

	// 1. GET /api/v1/system/notification/templates 聚合内置与插件通知类型
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/notification/templates", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET templates 返回 %d: %s", rec.Code, rec.Body.String())
	}
	var catResp struct {
		Success bool `json:"success"`
		Data    struct {
			Builtins    []map[string]any `json:"builtins"`
			PluginTypes []struct {
				Type            string `json:"type"`
				PluginID        string `json:"plugin_id"`
				PluginName      string `json:"plugin_name"`
				Name            string `json:"name"`
				SamplePlainText string `json:"sample_plain_text"`
				SampleRichHTML  string `json:"sample_rich_html"`
			} `json:"plugin_types"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &catResp); err != nil || !catResp.Success {
		t.Fatalf("解析 catalog 失败: %v body=%s", err, rec.Body.String())
	}
	if len(catResp.Data.Builtins) != 4 || len(catResp.Data.PluginTypes) != 1 {
		t.Fatalf("模板目录数量异常: builtins=%d plugin_types=%d", len(catResp.Data.Builtins), len(catResp.Data.PluginTypes))
	}
	pt := catResp.Data.PluginTypes[0]
	if pt.Type != "plugin:SubAssist:subscribe_pending" || !strings.Contains(pt.SamplePlainText, "站点发现更高集数") || !strings.Contains(pt.SampleRichHTML, "<details>") {
		t.Fatalf("插件通知类型示例内容异常: %+v", pt)
	}

	// 2. GET 单个插件通知类型模板详情
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/system/notification/template/plugin:SubAssist:subscribe_pending", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"is_plugin":true`) {
		t.Fatalf("GET 插件模板详情失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. POST validate 实时预览插件通知模板
	valPayload := map[string]any{
		"template_type":  "plugin:SubAssist:subscribe_pending",
		"plain_template": "{'title': '[待定] {{ title_year }}', 'text': '原因：{{ reason }}'}",
		"rich_html":      "",
	}
	rawVal, _ := json.Marshal(valPayload)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/system/notification/template/validate", bytes.NewReader(rawVal))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[待定] 示例剧集 (2025)") {
		t.Fatalf("validate 插件模板预览失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. POST 保存插件自定义通知模板 -> 再通过运行期 TemplateRenderer 实际渲染生效
	savePayload := map[string]any{
		"plain_template": "{'title': '已定制：{{ title_year }}', 'text': '定制原因：{{ reason }}'}",
		"rich_html":      "",
	}
	rawSave, _ := json.Marshal(savePayload)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/system/notification/template/plugin:SubAssist:subscribe_pending", bytes.NewReader(rawSave))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存插件模板失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	renderer := makePluginNoticeTemplateRenderer(database)
	rendered, matched, err := renderer(context.Background(), "plugin:SubAssist:subscribe_pending", map[string]any{
		"title_year": "测试剧集 (2026)",
		"reason":     "后续集尚未播出",
		"__proto__":  "blocked",
	})
	if err != nil || !matched || rendered == nil {
		t.Fatalf("运行期自定义模板渲染失败: matched=%v err=%v", matched, err)
	}
	if rendered.Title != "已定制：测试剧集 (2026)" || rendered.Text != "定制原因：后续集尚未播出" {
		t.Fatalf("运行期渲染结果不符: %+v", rendered)
	}

	// 5. POST /api/v1/notification/preview 支持插件 notice_type 示例渲染
	prevBody, _ := json.Marshal(map[string]any{
		"notice_type": "plugin:SubAssist:subscribe_pending",
	})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/notification/preview", bytes.NewReader(prevBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "站点发现更高集数") {
		t.Fatalf("notification/preview 插件类型示例渲染失败: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
