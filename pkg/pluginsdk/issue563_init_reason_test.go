package pluginsdk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue563_InitRequestReasonJSONAndBackwardCompatibility(t *testing.T) {
	if pluginsdk.InitReasonStartup != "startup" ||
		pluginsdk.InitReasonUserSave != "user_save" ||
		pluginsdk.InitReasonConfigConvergence != "config_convergence" ||
		pluginsdk.InitReasonReload != "reload" {
		t.Fatalf("InitReason 常量枚举不符合协议契约: startup=%q user_save=%q config_convergence=%q reload=%q",
			pluginsdk.InitReasonStartup,
			pluginsdk.InitReasonUserSave,
			pluginsdk.InitReasonConfigConvergence,
			pluginsdk.InitReasonReload,
		)
	}

	// 1. 携带 reason 时正常序列化与反序列化
	reqWithReason := pluginsdk.InitRequest{
		PluginID:         "ReasonDemo",
		StorageNamespace: "ReasonDemo",
		Superuser:        "admin",
		Config:           map[string]any{"enabled": true},
		Reason:           pluginsdk.InitReasonConfigConvergence,
	}
	raw, err := json.Marshal(reqWithReason)
	if err != nil {
		t.Fatalf("序列化 InitRequest 失败: %v", err)
	}
	if !strings.Contains(string(raw), `"reason":"config_convergence"`) {
		t.Fatalf("序列化 JSON 缺少 reason 字段: %s", string(raw))
	}
	var decoded pluginsdk.InitRequest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("反序列化 InitRequest 失败: %v", err)
	}
	if decoded.Reason != pluginsdk.InitReasonConfigConvergence {
		t.Fatalf("期望反序列化 reason=%q，实际=%q", pluginsdk.InitReasonConfigConvergence, decoded.Reason)
	}

	// 2. reason 为空时受 omitempty 约束不输出该键
	reqEmptyReason := pluginsdk.InitRequest{
		PluginID:         "ReasonDemo",
		StorageNamespace: "ReasonDemo",
		Superuser:        "admin",
	}
	rawEmpty, err := json.Marshal(reqEmptyReason)
	if err != nil {
		t.Fatalf("序列化空 reason InitRequest 失败: %v", err)
	}
	if strings.Contains(string(rawEmpty), `"reason"`) {
		t.Fatalf("空 reason 不应序列化出 reason 字段: %s", string(rawEmpty))
	}

	// 3. 兼容旧版宿主（无 reason 字段）的 JSON 载荷
	legacyJSON := `{"plugin_id":"ReasonDemo","storage_namespace":"ReasonDemo","superuser":"admin","config":{"enabled":true}}`
	var legacyDecoded pluginsdk.InitRequest
	if err := json.Unmarshal([]byte(legacyJSON), &legacyDecoded); err != nil {
		t.Fatalf("解析旧版宿主 InitRequest 失败: %v", err)
	}
	if legacyDecoded.Reason != "" || legacyDecoded.PluginID != "ReasonDemo" {
		t.Fatalf("旧版宿主载荷解析异常: %+v", legacyDecoded)
	}
}

type initReasonCapturePlugin struct {
	mu      sync.Mutex
	reasons []string
}

func (p *initReasonCapturePlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: pluginsdk.CurrentAPIVersion,
		Runtime:    pluginsdk.RuntimeBinary,
		ID:         "ReasonCapture",
		Name:       "ReasonCapture",
		Version:    "1.0.0",
		Binary:     "reason-capture",
	}
}

func (p *initReasonCapturePlugin) Init(_ context.Context, _ *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.mu.Lock()
	p.reasons = append(p.reasons, req.Reason)
	p.mu.Unlock()
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *initReasonCapturePlugin) HandleAction(_ context.Context, _ *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	return pluginsdk.OK(nil)
}

func (p *initReasonCapturePlugin) Stop(_ context.Context) error { return nil }

func (p *initReasonCapturePlugin) snapshotReasons() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.reasons...)
}

func TestIssue563_ServePassesInitReasonToPlugin(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "reason.sock")
	const tok = "tok-issue563-sdk"
	plug := &initReasonCapturePlugin{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- pluginsdk.ServeWithOptions(ctx, pluginsdk.ServeOptions{
			PluginSocket: sockPath,
			HostToken:    tok,
		}, plug)
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 3 * time.Second,
	}

	// 等待 socket 就绪
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(sockPath); err == nil {
			req, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("等待测试插件 socket 就绪超时")
		}
		time.Sleep(15 * time.Millisecond)
	}

	cases := []string{
		pluginsdk.InitReasonStartup,
		pluginsdk.InitReasonUserSave,
		pluginsdk.InitReasonConfigConvergence,
		pluginsdk.InitReasonReload,
		"", // 旧版宿主省略 reason
	}
	for _, reason := range cases {
		raw, err := json.Marshal(pluginsdk.InitRequest{
			PluginID:         "ReasonCapture",
			StorageNamespace: "ReasonCapture",
			Superuser:        "admin",
			Reason:           reason,
		})
		if err != nil {
			t.Fatalf("序列化失败: %v", err)
		}
		req, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/init", bytes.NewReader(raw))
		req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("调用 /_internal/init(reason=%q) 失败: %v", reason, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("期望 200，实际 %d", resp.StatusCode)
		}
	}

	cancel()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 ServeWithOptions 退出超时")
	}

	if got := plug.snapshotReasons(); !reflect.DeepEqual(got, cases) {
		t.Fatalf("Plugin.Init 收到的 reason 序列不符: got=%v want=%v", got, cases)
	}
}
