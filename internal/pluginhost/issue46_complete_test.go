package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue46_ComputeAssetsVersion_IncludesIframeEntry(t *testing.T) {
	dir := t.TempDir()
	uiDir := filepath.Join(dir, "ui")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	panelPath := filepath.Join(uiDir, "panel.html")
	if err := os.WriteFile(panelPath, []byte("<html>v1</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	v1 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "ui/panel.html")
	if err := os.WriteFile(panelPath, []byte("<html>v2</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "ui/panel.html")
	if v1 == v2 {
		t.Fatalf("修改 manifest.UI.IframeEntry (ui/panel.html) 后资产指纹必须变化，实际均为 %q", v1)
	}

	// 未显式配置 iframe_entry 时，默认 ui/index.html 变更同样触发指纹变化
	indexPath := filepath.Join(uiDir, "index.html")
	_ = os.WriteFile(indexPath, []byte("<html>idx1</html>"), 0o644)
	idx1 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "")
	_ = os.WriteFile(indexPath, []byte("<html>idx2</html>"), 0o644)
	idx2 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "")
	if idx1 == idx2 {
		t.Fatalf("修改默认 ui/index.html 后资产指纹必须变化，实际均为 %q", idx1)
	}
}

func TestIssue46_BuiltinFeishuWebhookAndEnvTrustedLocalPlugins(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")

	// 1. FeishuWebhook 应自动识别为 official 内置插件
	feishuDir := filepath.Join(pluginsDir, "FeishuWebhook")
	_ = os.MkdirAll(feishuDir, 0o755)
	_ = os.WriteFile(filepath.Join(feishuDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: FeishuWebhook\nname: FeishuWebhook\nversion: 1.0.0\nbinary: bin/feishu\n"), 0o644)

	// 2. 本地社区插件默认 community；配置 MP_TRUSTED_LOCAL_PLUGINS 后提升为 verified（仍保持 pending_grant，不绕过授权）
	localDir := filepath.Join(pluginsDir, "LocalCustomUI")
	_ = os.MkdirAll(localDir, 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: LocalCustomUI\nname: LocalCustomUI\nversion: 1.0.0\nbinary: bin/local\npermissions:\n  - ui:esm\n"), 0o644)

	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	feishuDet := mgr.GetPluginDetail("FeishuWebhook")
	if feishuDet == nil || feishuDet.TrustLevel != pluginsdk.TrustLevelOfficial {
		t.Fatalf("FeishuWebhook 应自动识别为 official，实际=%+v", feishuDet)
	}

	localDetDefault := mgr.GetPluginDetail("LocalCustomUI")
	if localDetDefault == nil || localDetDefault.TrustLevel != pluginsdk.TrustLevelCommunity {
		t.Fatalf("未配置环境变量时本地插件必须保持 community，实际=%+v", localDetDefault)
	}

	t.Setenv("MP_TRUSTED_LOCAL_PLUGINS", "OtherPlugin, LocalCustomUI")
	localDetTrusted := mgr.GetPluginDetail("LocalCustomUI")
	if localDetTrusted == nil || localDetTrusted.TrustLevel != pluginsdk.TrustLevelVerified {
		t.Fatalf("配置 MP_TRUSTED_LOCAL_PLUGINS 后本地插件应提升为 verified，实际=%+v", localDetTrusted)
	}
	if localDetTrusted.GrantStatus != GrantStatusPendingGrant {
		t.Fatalf("提升信任等级绝不能绕过 PluginGrants 显式授权，期望 pending_grant，实际=%q", localDetTrusted.GrantStatus)
	}
}

func TestIssue46_InvokeTransferRename_Logs404EndpointMissing(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	sink := &issue46LogSink{}
	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{
		LogSink: sink,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv404.Close()

	mgr.mu.Lock()
	mgr.plugins["OldHookPlug"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "OldHookPlug",
			Name:    "OldHookPlug",
			Version: "1.0.0",
			Hooks:   []string{pluginsdk.HookTransferRename},
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{
			client: srv404.Client(),
			token:  "tok",
		},
	}
	mgr.mu.Unlock()

	// 将 mock runtime 指向 srv404
	mgr.plugins["OldHookPlug"].runtime.(*mockPluginRuntime).client = &http.Client{
		Transport: rewriteHostTransport{target: srv404.URL, base: srv404.Client().Transport},
	}

	res := mgr.InvokeTransferRename(ctx, domain.TransferRenameHookInput{RenderStr: "Movie.mkv"})
	if res.Updated {
		t.Fatalf("404 插件不应改写重命名结果")
	}

	sink.mu.Lock()
	joined := strings.Join(sink.logs, "\n")
	sink.mu.Unlock()
	if !strings.Contains(joined, "插件未实现 /_internal/hook/transfer-rename 端点") {
		t.Fatalf("404 应记录明确端点缺失诊断日志，实际日志:\n%s", joined)
	}
}

type issue46LogSink struct {
	mu   sync.Mutex
	logs []string
}

func (s *issue46LogSink) WritePluginLog(scope, level, msg string, _ map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, level+"|"+scope+"|"+msg)
}

type mockPluginRuntime struct {
	client *http.Client
	token  string
}

func (m *mockPluginRuntime) Kind() string                  { return "mock" }
func (m *mockPluginRuntime) PID() int                      { return 0 }
func (m *mockPluginRuntime) PGID() int                     { return 0 }
func (m *mockPluginRuntime) Client() *http.Client          { return m.client }
func (m *mockPluginRuntime) Transport() http.RoundTripper  { return m.client.Transport }
func (m *mockPluginRuntime) SocketPath() string            { return "" }
func (m *mockPluginRuntime) Token() string                 { return m.token }
func (m *mockPluginRuntime) Stop(context.Context, time.Duration, chan error) {}
func (m *mockPluginRuntime) Kill()                         {}
func (m *mockPluginRuntime) CloseStdin()                   {}

type rewriteHostTransport struct {
	target string
	base   http.RoundTripper
}

func (t rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(t.target, "http://")
	if t.base != nil {
		return t.base.RoundTrip(clone)
	}
	return http.DefaultTransport.RoundTrip(clone)
}
