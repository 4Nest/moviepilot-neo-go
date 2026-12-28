package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDownloaderAwareGateway struct {
	stubDownloaderControlGateway
	boundConfigDir  string
	boundPluginsDir string
}

func (s *stubDownloaderAwareGateway) ValidatesDownloaderSavePath() bool {
	return true
}

func (s *stubDownloaderAwareGateway) BindHostPaths(configDir, pluginsDir string) {
	s.boundConfigDir = configDir
	s.boundPluginsDir = pluginsDir
}

func TestIssue460_HostBridgeDelegatesToAwareValidatorAndKeepsHardBaseline(t *testing.T) {
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "appdata", "moviepilot")
	pluginsDir := filepath.Join(tmpRoot, "custom-plugins")
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	var (
		addCalledPaths      []string
		transferCalledPaths []string
	)
	awareGW := &stubDownloaderAwareGateway{
		stubDownloaderControlGateway: stubDownloaderControlGateway{
			addFn: func(_ context.Context, req pluginsdk.AddTorrentRequest, _ []byte) (*pluginsdk.AddTorrentResponse, error) {
				addCalledPaths = append(addCalledPaths, req.SavePath)
				return &pluginsdk.AddTorrentResponse{Success: true, Downloader: req.Downloader, Hash: sampleHash}, nil
			},
			transferFn: func(_ context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
				transferCalledPaths = append(transferCalledPaths, req.SavePath)
				return &pluginsdk.TransferTorrentResponse{
					Success:          true,
					SourceDownloader: req.SourceDownloader,
					TargetDownloader: req.TargetDownloader,
					SourceHash:       req.Hash,
					Hash:             req.Hash,
				}, nil
			},
		},
	}

	mgr, err := NewManager(Config{PluginsDir: pluginsDir, ConfigDir: cfgDir}, Capabilities{
		Downloader: awareGW,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if awareGW.boundConfigDir != cfgDir || awareGW.boundPluginsDir != pluginsDir {
		t.Fatalf("expected BindHostPaths(%q, %q), got (%q, %q)", cfgDir, pluginsDir, awareGW.boundConfigDir, awareGW.boundPluginsDir)
	}

	registerBridgeTestPlugin(mgr, "AwarePlug", "tok-aware", []string{pluginsdk.PermDownloaderWrite}, []string{pluginsdk.PermDownloaderWrite})
	handler := mgr.buildHostBridgeHandler()
	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-aware")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. 允许进入 aware gateway 裁决的候选路径（以往被 host_bridge 提前 403 误杀）
	delegatedPaths := []string{
		"/config/downloads",
		"/app/downloads",
		"/var/lib/transmission-daemon/downloads",
		"/run/media/user/disk1/downloads",
		tmpRoot,
		filepath.Join(cfgDir, "downloads"),
	}
	for _, sp := range delegatedPaths {
		recAdd := postJSON("/host/v1/downloaders/add", map[string]any{
			"downloader": "qb-a",
			"magnet":     "magnet:?xt=urn:btih:" + sampleHash,
			"save_path":  sp,
		})
		if recAdd.Code != http.StatusOK {
			t.Fatalf("add(%q) expected 200 delegated to aware gateway, got %d: %s", sp, recAdd.Code, recAdd.Body.String())
		}
		recTx := postJSON("/host/v1/downloaders/transfer", map[string]any{
			"source_downloader": "qb-a",
			"target_downloader": "tr-b",
			"hash":              sampleHash,
			"save_path":         sp,
		})
		if recTx.Code != http.StatusOK {
			t.Fatalf("transfer(%q) expected 200 delegated to aware gateway, got %d: %s", sp, recTx.Code, recTx.Body.String())
		}
	}
	if len(addCalledPaths) != len(delegatedPaths) || len(transferCalledPaths) != len(delegatedPaths) {
		t.Fatalf("expected all %d paths delegated, got add=%d transfer=%d", len(delegatedPaths), len(addCalledPaths), len(transferCalledPaths))
	}

	// 2. 入口硬底线拦截：绝不放行至 gateway
	beforeAdd := len(addCalledPaths)
	beforeTx := len(transferCalledPaths)
	for _, badReq := range []string{"/", "relative/path", "/downloads/\x00bad", "/downloads/\nbad"} {
		if rec := postJSON("/host/v1/downloaders/add", map[string]any{
			"downloader": "qb-a",
			"magnet":     "magnet:?xt=urn:btih:" + sampleHash,
			"save_path":  badReq,
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("add(%q) expected 400, got %d: %s", badReq, rec.Code, rec.Body.String())
		}
		if rec := postJSON("/host/v1/downloaders/transfer", map[string]any{
			"source_downloader": "qb-a",
			"target_downloader": "tr-b",
			"hash":              sampleHash,
			"save_path":         badReq,
		}); rec.Code != http.StatusBadRequest {
			t.Fatalf("transfer(%q) expected 400, got %d: %s", badReq, rec.Code, rec.Body.String())
		}
	}
	for _, forbidden := range []string{
		"/downloads/../etc",
		"/etc/shadow",
		"/root/downloads",
		"/proc/1",
		"/downloads/.ssh/id",
		"/downloads/user.db",
		"/downloads/.env",
		"/downloads/secret.key",
		cfgDir,
		filepath.Join(cfgDir, "plugins"),
		filepath.Join(cfgDir, "plugins", "foo"),
		pluginsDir,
		filepath.Join(pluginsDir, "bar"),
	} {
		for _, ep := range []string{"/host/v1/downloaders/add", "/host/v1/downloaders/transfer"} {
			body := map[string]any{
				"downloader": "qb-a",
				"magnet":     "magnet:?xt=urn:btih:" + sampleHash,
				"save_path":  forbidden,
			}
			if ep == "/host/v1/downloaders/transfer" {
				body = map[string]any{
					"source_downloader": "qb-a",
					"target_downloader": "tr-b",
					"hash":              sampleHash,
					"save_path":         forbidden,
				}
			}
			rec := postJSON(ep, body)
			if rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
				t.Fatalf("%s(%q) expected 403 policy, got %d (%s): %s", ep, forbidden, rec.Code, rec.Header().Get(pluginsdk.HeaderHostRejectReason), rec.Body.String())
			}
		}
	}
	if len(addCalledPaths) != beforeAdd || len(transferCalledPaths) != beforeTx {
		t.Fatalf("hard baseline violations must not reach gateway")
	}
}

func TestIssue460_HostBridgeFallbackForNonAwareGateway(t *testing.T) {
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "appdata", "moviepilot")
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	// 未实现 DownloaderAwareSavePathValidator 的历史 stub 必须维持原有全量 PathGuard 拦截
	mgr, err := NewManager(Config{PluginsDir: filepath.Join(cfgDir, "plugins"), ConfigDir: cfgDir}, Capabilities{
		Downloader: &stubDownloaderControlGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	registerBridgeTestPlugin(mgr, "LegacyPlug", "tok-legacy", []string{pluginsdk.PermDownloaderWrite}, []string{pluginsdk.PermDownloaderWrite})
	handler := mgr.buildHostBridgeHandler()

	for _, blocked := range []string{
		"/config/downloads",
		"/app/downloads",
		"/var/lib/transmission-daemon/downloads",
		"/run/media/user/disk1/downloads",
		tmpRoot,
	} {
		raw, _ := json.Marshal(map[string]any{
			"downloader": "qb-a",
			"magnet":     "magnet:?xt=urn:btih:" + sampleHash,
			"save_path":  blocked,
		})
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/downloaders/add", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-legacy")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("non-aware fallback for %q expected 403 policy, got %d (%s): %s", blocked, rec.Code, rec.Header().Get(pluginsdk.HeaderHostRejectReason), rec.Body.String())
		}
	}
}
