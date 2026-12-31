package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDownloaderFilesGateway struct {
	stubDownloaderControlGateway
	filesFn func(ctx context.Context, req pluginsdk.DownloaderFilesRequest) (*pluginsdk.DownloaderFilesResponse, error)
}

func (s *stubDownloaderFilesGateway) ListDownloaderFiles(ctx context.Context, req pluginsdk.DownloaderFilesRequest) (*pluginsdk.DownloaderFilesResponse, error) {
	if s.filesFn != nil {
		return s.filesFn(ctx, req)
	}
	return &pluginsdk.DownloaderFilesResponse{
		Downloader: req.Downloader,
		Hash:       strings.ToLower(req.Hash),
		Files:      []pluginsdk.DownloaderFileItem{{Index: 0, Name: "demo.mkv", Size: 1024}},
	}, nil
}

func TestDownloaderFilesBridge_HostFeaturePermissionsAndValidation(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 仅实现 DownloaderControlGateway 时不宣告 downloader.files.v1，请求返回 501。
	mgrCtrlOnly, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: &stubDownloaderControlGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager ctrlOnly failed: %v", err)
	}
	defer mgrCtrlOnly.Shutdown(context.Background())
	if slices.Contains(mgrCtrlOnly.HostFeatures(), pluginsdk.HostFeatureDownloaderFiles) {
		t.Fatalf("ctrl-only gateway must not advertise %q", pluginsdk.HostFeatureDownloaderFiles)
	}
	registerBridgeTestPlugin(mgrCtrlOnly, "FilesUnsupported", "tok-unsupported", []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})
	hCtrlOnly := mgrCtrlOnly.buildHostBridgeHandler()
	req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/downloaders/files", strings.NewReader(`{"downloader":"qb","hash":"abc"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(pluginsdk.HeaderPluginToken, "tok-unsupported")
	rec := httptest.NewRecorder()
	hCtrlOnly.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("without gateway support expected 501, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. 实现 DownloaderFilesGateway 后宣告特性并校验权限与参数校验。
	var gotReq pluginsdk.DownloaderFilesRequest
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: &stubDownloaderFilesGateway{
			filesFn: func(_ context.Context, req pluginsdk.DownloaderFilesRequest) (*pluginsdk.DownloaderFilesResponse, error) {
				gotReq = req
				return &pluginsdk.DownloaderFilesResponse{
					Downloader: req.Downloader,
					Hash:       strings.ToLower(req.Hash),
					Files:      []pluginsdk.DownloaderFileItem{{Index: 1, Name: "dir/a.txt", Size: 64}},
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDownloaderFiles) {
		t.Fatalf("expected HostFeatures to contain %q", pluginsdk.HostFeatureDownloaderFiles)
	}

	registerBridgeTestPlugin(mgr, "FilesRead", "tok-read", []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})
	registerBridgeTestPlugin(mgr, "FilesWrite", "tok-write", []string{pluginsdk.PermDownloaderWrite}, []string{pluginsdk.PermDownloaderWrite})
	handler := mgr.buildHostBridgeHandler()
	doReq := func(method, url, tok string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://plugin-host"+url, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	payload := map[string]any{"downloader": "qb", "hash": "ABCDEF"}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/files", "", payload); rec.Code != http.StatusUnauthorized {
		t.Fatalf("without token expected 401, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/files", "tok-write", payload); rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonAuth {
		t.Fatalf("write-only token expected 403 auth, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/files", "tok-read", map[string]any{"downloader": "qb"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing hash expected 400, got %d", rec.Code)
	}
	rec = doReq(http.MethodPost, "/host/v1/downloaders/files", "tok-read", payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("read token expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out pluginsdk.DownloaderFilesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if gotReq.Downloader != "qb" || gotReq.Hash != "ABCDEF" {
		t.Fatalf("unexpected forwarded request: %+v", gotReq)
	}
	if out.Downloader != "qb" || out.Hash != "abcdef" || len(out.Files) != 1 || out.Files[0].Name != "dir/a.txt" || out.Files[0].Size != 64 {
		t.Fatalf("unexpected response: %+v", out)
	}
}
