package pluginhost_test

import (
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

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type fakeFeishuSubGateway struct {
	mu    sync.Mutex
	added []pluginsdk.AddSubscribeRequest
}

func (f *fakeFeishuSubGateway) ListSubscribes(_ context.Context, _ string) ([]pluginsdk.SubscribeItem, error) {
	return nil, nil
}
func (f *fakeFeishuSubGateway) UserHasSubscribe(_ context.Context, _ pluginsdk.SubscribeExistsRequest) (bool, error) {
	return false, nil
}
func (f *fakeFeishuSubGateway) AddSubscribe(_ context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added = append(f.added, req)
	return &pluginsdk.AddSubscribeResponse{Success: true, SubscribeID: int64(300 + len(f.added))}, nil
}
func (f *fakeFeishuSubGateway) AddSubscribeHistory(_ context.Context, _ pluginsdk.AddSubscribeRequest) error {
	return nil
}
func (f *fakeFeishuSubGateway) DeleteUserSubscribes(_ context.Context, _ string) (*pluginsdk.DeleteUserSubscribesResponse, error) {
	return &pluginsdk.DeleteUserSubscribesResponse{}, nil
}
func (f *fakeFeishuSubGateway) ListSubscribeHistory(_ context.Context, _ int) ([]pluginsdk.SubscribeHistoryItem, error) {
	return nil, nil
}

func TestFeishuWebhookRealSubprocessEventBusE2E(t *testing.T) {
	ctx := context.Background()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	pluginDir := filepath.Join(tmpDir, "plugins", "FeishuWebhook")
	if err := os.MkdirAll(filepath.Join(pluginDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}

	binOut := filepath.Join(pluginDir, "feishuwebhook")
	cmd := exec.Command("go", "build", "-tags", "feishuwebhook_e2e_loopback", "-o", binOut, "./plugins/feishuwebhook")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译 FeishuWebhook 二进制失败: %v\n%s", err, string(out))
	}
	for _, fname := range []string{"manifest.yaml", "icon.png"} {
		data, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "feishuwebhook", fname))
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", fname, err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, fname), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "ui", "dist", "index.mjs"), []byte("export default function(){return null}"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		feishuMu   sync.Mutex
		feishuSent []map[string]any
	)
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		feishuMu.Lock()
		feishuSent = append(feishuSent, body)
		feishuMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success"})
	}))
	defer feishuSrv.Close()

	store := newMemKVConfigStore()
	subGW := &fakeFeishuSubGateway{}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:   filepath.Join(tmpDir, "plugins"),
		ConfigDir:    tmpDir,
		StartTimeout: 10 * time.Second,
	}, pluginhost.Capabilities{
		KV:         store,
		Config:     store,
		Subscribes: subGW,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("StartAll 失败: %v", err)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, "FeishuWebhook", []string{
		pluginsdk.PermKVRead,
		pluginsdk.PermKVWrite,
		pluginsdk.PermConfigRead,
		pluginsdk.PermConfigWrite,
		pluginsdk.PermNotifyRead,
		pluginsdk.PermSubscribeWrite,
		pluginsdk.PermUIESM,
	}, "admin"); err != nil {
		t.Fatalf("UpdatePluginGrants 失败: %v", err)
	}

	bus := eventbus.New(64)
	defer bus.Close()
	unbind := mgr.BindEventBus(bus)
	defer unbind()

	notifier := notify.NewDispatcher(notify.QueueOptions{
		Capacity:       16,
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
		DrainTimeout:   time.Second,
	})
	notifier.SetOnDispatch(func(msg domain.NotificationMessage) {
		bus.Publish(context.Background(), domain.EventNoticeMessage, map[string]any{
			"channel":  msg.Channel,
			"mtype":    msg.MType,
			"title":    msg.Title,
			"text":     msg.Text,
			"image":    msg.Image,
			"link":     msg.Link,
			"userid":   msg.UserID,
			"username": msg.Username,
		})
	})

	// 1. 通过真实插件 Action 保存配置（带加签 + 场景开关）
	cfgBody, _ := json.Marshal(map[string]any{
		"enabled":                 true,
		"web_base_url":            "http://127.0.0.1:3000",
		"intercept_web_subscribe": true,
		"dedup_window_sec":        5,
		"timeout_sec":             5,
		"max_retries":             1,
		"bots": []map[string]any{
			{
				"id":            "feishu-e2e",
				"name":          "E2E 影视群",
				"enabled":       true,
				"webhook_url":   feishuSrv.URL,
				"secret":        "e2e-sign-secret",
				"msg_format":    "interactive",
				"card_template": "auto",
				"switches":      []string{"整理入库", "求片审批"},
				"show_link_btn": true,
			},
		},
	})
	status, raw, _, err := mgr.InvokeAction(ctx, "FeishuWebhook", "/config", http.MethodPost, cfgBody, nil)
	if err != nil || status != http.StatusOK || !strings.Contains(string(raw), `"success":true`) {
		t.Fatalf("保存配置失败: status=%d err=%v body=%s", status, err, string(raw))
	}

	// 2. 经 notify.Dispatcher 发出「整理入库」广播（无主渠道时照常送达插件），同时派发 transfer.complete 验证默认不双发
	bus.Publish(ctx, domain.EventTransferComplete, map[string]any{
		"transfer_id": 1,
		"title":       "沙丘2",
		"year":        "2024",
		"media_type":  "movie",
		"dest_path":   "/media/movies/Dune.mkv",
		"success":     true,
	})
	if err := notifier.Enqueue(domain.NotificationMessage{
		MType: "整理入库",
		Title: "沙丘2 (2024) 已入库",
		Text:  "4K HDR",
	}); err != nil {
		t.Fatalf("Enqueue 失败: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		feishuMu.Lock()
		n := len(feishuSent)
		feishuMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	feishuMu.Lock()
	if len(feishuSent) != 1 {
		feishuMu.Unlock()
		t.Fatalf("期望收到 1 条飞书交互卡片，实际 %d", len(feishuSent))
	}
	first := feishuSent[0]
	feishuMu.Unlock()

	if first["msg_type"] != "interactive" || first["sign"] == "" || first["timestamp"] == "" {
		t.Fatalf("飞书载荷缺少交互卡片或加签字段: %+v", first)
	}

	// 3. 验证同步 subscribe.intercept Hook（含 tv 类型归一化、季号保留与同媒体去重）+ 后台审批自动调用宿主 AddSubscribe
	dec := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{
		"name":   "三体",
		"year":   "2024",
		"type":   "tv",
		"tmdbid": float64(108545),
		"season": 2,
	})
	if dec.Allow {
		t.Fatalf("期望普通用户求片被 FeishuWebhook 拦截，实际 Allow=true")
	}
	dupDec := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{
		"name":   "三体",
		"year":   "2024",
		"type":   "电视剧",
		"tmdbid": float64(108545),
		"season": 2,
	})
	if dupDec.Allow || dupDec.ModifiedPayload["deduplicated"] != true {
		t.Fatalf("期望同剧同季重复求片去重，实际: %+v", dupDec)
	}

	_, reqRaw, _, err := mgr.InvokeAction(ctx, "FeishuWebhook", "/requests", http.MethodGet, nil, nil)
	if err != nil {
		t.Fatalf("查询求片列表失败: %v", err)
	}
	var reqResp struct {
		Data struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		} `json:"data"`
	}
	_ = json.Unmarshal(reqRaw, &reqResp)
	if len(reqResp.Data.Items) != 1 {
		t.Fatalf("期望去重后仍为 1 条待审批求片，实际: %s", string(reqRaw))
	}

	revBody, _ := json.Marshal(map[string]any{
		"request_id": reqResp.Data.Items[0].ID,
		"action":     "approve",
		"note":       "E2E approved",
	})
	_, revRaw, _, err := mgr.InvokeAction(ctx, "FeishuWebhook", "/requests/review", http.MethodPost, revBody, nil)
	if err != nil || !strings.Contains(string(revRaw), `"success":true`) {
		t.Fatalf("审批失败: err=%v body=%s", err, string(revRaw))
	}
	subGW.mu.Lock()
	added := append([]pluginsdk.AddSubscribeRequest(nil), subGW.added...)
	subGW.mu.Unlock()
	if len(added) != 1 || added[0].Type != "电视剧" || added[0].Season == nil || *added[0].Season != 2 {
		t.Fatalf("期望审批通过后自动调用宿主 AddSubscribe（Type=电视剧 Season=2），实际 %+v", added)
	}
}
