package pluginhost

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDownloaderBasicOnly struct{}

func (stubDownloaderBasicOnly) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return nil, nil
}
func (stubDownloaderBasicOnly) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return true, "ok", nil
}

type stubDownloaderControlGateway struct {
	controlFn  func(ctx context.Context, req pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error)
	tagsFn     func(ctx context.Context, req pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error)
	addFn      func(ctx context.Context, req pluginsdk.AddTorrentRequest, decoded []byte) (*pluginsdk.AddTorrentResponse, error)
	transferFn func(ctx context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error)
}

func (s *stubDownloaderControlGateway) ListDownloaders(context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	return []pluginsdk.DownloaderSnapshot{{Name: "qb-a", Type: "qbittorrent"}}, nil
}
func (s *stubDownloaderControlGateway) DeleteTorrent(context.Context, pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	return true, "ok", nil
}
func (s *stubDownloaderControlGateway) ControlTorrents(ctx context.Context, req pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error) {
	if s.controlFn != nil {
		return s.controlFn(ctx, req)
	}
	return &pluginsdk.ControlTorrentsResponse{Success: true, Downloader: req.Downloader, Action: req.Action, Affected: len(req.Hashes)}, nil
}
func (s *stubDownloaderControlGateway) SetTorrentTags(ctx context.Context, req pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error) {
	if s.tagsFn != nil {
		return s.tagsFn(ctx, req)
	}
	return &pluginsdk.SetTorrentTagsResponse{Success: true, Downloader: req.Downloader, Affected: len(req.Hashes)}, nil
}
func (s *stubDownloaderControlGateway) AddTorrent(ctx context.Context, req pluginsdk.AddTorrentRequest, decoded []byte) (*pluginsdk.AddTorrentResponse, error) {
	if s.addFn != nil {
		return s.addFn(ctx, req, decoded)
	}
	return &pluginsdk.AddTorrentResponse{Success: true, Downloader: req.Downloader, Hash: "0123456789abcdef0123456789abcdef01234567"}, nil
}
func (s *stubDownloaderControlGateway) TransferTorrent(ctx context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
	if s.transferFn != nil {
		return s.transferFn(ctx, req)
	}
	return &pluginsdk.TransferTorrentResponse{
		Success:          true,
		SourceDownloader: req.SourceDownloader,
		TargetDownloader: req.TargetDownloader,
		SourceHash:       req.Hash,
		Hash:             req.Hash,
	}, nil
}

func TestIssue309_CapabilitiesFeatureAndNoExportEndpoint(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 仅实现基础 DownloaderGateway 时不宣告 downloader.control.v1
	mgrBasic, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: stubDownloaderBasicOnly{},
	})
	if err != nil {
		t.Fatalf("NewManager basic failed: %v", err)
	}
	defer mgrBasic.Shutdown(context.Background())
	if slices.Contains(mgrBasic.HostFeatures(), pluginsdk.HostFeatureDownloaderControl) {
		t.Fatalf("basic DownloaderGateway must not advertise %q", pluginsdk.HostFeatureDownloaderControl)
	}

	// 2. 实现 DownloaderControlGateway 时宣告 downloader.control.v1，且绝不暴露 /host/v1/downloaders/export
	mgrCtrl, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: &stubDownloaderControlGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager ctrl failed: %v", err)
	}
	defer mgrCtrl.Shutdown(context.Background())
	if !slices.Contains(mgrCtrl.HostFeatures(), pluginsdk.HostFeatureDownloaderControl) {
		t.Fatalf("expected HostFeatures to advertise %q, got %v", pluginsdk.HostFeatureDownloaderControl, mgrCtrl.HostFeatures())
	}

	registerBridgeTestPlugin(mgrCtrl, "WriterPlug", "tok-write", []string{pluginsdk.PermDownloaderWrite, pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderWrite, pluginsdk.PermDownloaderRead})
	handler := mgrCtrl.buildHostBridgeHandler()

	// 验证 /host/v1/downloaders/export 绝不存在（防原始 .torrent 泄露）
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "http://plugin-host/host/v1/downloaders/export?hash=0123456789abcdef0123456789abcdef01234567", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-write")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("/host/v1/downloaders/export (%s) must return 404, got %d: %s", method, rec.Code, rec.Body.String())
		}
	}
}

func TestIssue309_AuthControlTagsAddTransferValidationAndSSRF(t *testing.T) {
	tmpDir := t.TempDir()
	const sampleHash1 = "0123456789abcdef0123456789abcdef01234567"
	const sampleHash2 = "abcdef0123456789abcdef0123456789abcdef01"

	var (
		gotControlReq  pluginsdk.ControlTorrentsRequest
		gotTagsReq     pluginsdk.SetTorrentTagsRequest
		gotAddReq      pluginsdk.AddTorrentRequest
		gotAddBytes    []byte
		gotTransferReq pluginsdk.TransferTorrentRequest
	)

	stub := &stubDownloaderControlGateway{
		controlFn: func(_ context.Context, req pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error) {
			gotControlReq = req
			if req.Downloader == "unsupported-dl" {
				return nil, fmt.Errorf("%w: not supported", ErrDownloaderUnsupported)
			}
			return &pluginsdk.ControlTorrentsResponse{Success: true, Downloader: req.Downloader, Action: req.Action, Affected: len(req.Hashes)}, nil
		},
		tagsFn: func(_ context.Context, req pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error) {
			gotTagsReq = req
			return &pluginsdk.SetTorrentTagsResponse{Success: true, Downloader: req.Downloader, Affected: len(req.Hashes)}, nil
		},
		addFn: func(_ context.Context, req pluginsdk.AddTorrentRequest, decoded []byte) (*pluginsdk.AddTorrentResponse, error) {
			gotAddReq = req
			gotAddBytes = append([]byte(nil), decoded...)
			return &pluginsdk.AddTorrentResponse{Success: true, Downloader: req.Downloader, Hash: sampleHash1}, nil
		},
		transferFn: func(_ context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
			gotTransferReq = req
			if req.SourceDownloader == "leak-err" {
				return nil, errors.New("upstream failed announce=https://tracker.example.invalid/announce?passkey=SECRET_PK_309 token=SECRET_TK_309")
			}
			return &pluginsdk.TransferTorrentResponse{
				Success:          true,
				SourceDownloader: req.SourceDownloader,
				TargetDownloader: req.TargetDownloader,
				SourceHash:       req.Hash,
				Hash:             req.Hash,
				SourceStopped:    req.StopSource,
				Rechecked:        req.Recheck,
			}, nil
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: stub,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	registerBridgeTestPlugin(mgr, "ReadOnlyPlug", "tok-read", []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})
	registerBridgeTestPlugin(mgr, "PendingWritePlug", "tok-pending", []string{pluginsdk.PermDownloaderWrite}, nil)
	registerBridgeTestPlugin(mgr, "GrantedWritePlug", "tok-write", []string{pluginsdk.PermDownloaderWrite}, []string{pluginsdk.PermDownloaderWrite})

	handler := mgr.buildHostBridgeHandler()
	postJSON := func(path, tok string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. 权限拒止：四个新端点均需 downloader:write
	for _, ep := range []string{
		"/host/v1/downloaders/control",
		"/host/v1/downloaders/tags",
		"/host/v1/downloaders/add",
		"/host/v1/downloaders/transfer",
	} {
		if rec := postJSON(ep, "", map[string]any{}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without token expected 401, got %d", ep, rec.Code)
		}
		if rec := postJSON(ep, "tok-read", map[string]any{}); rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonAuth {
			t.Fatalf("%s with downloader:read expected 403 auth, got %d (%s)", ep, rec.Code, rec.Header().Get(pluginsdk.HeaderHostRejectReason))
		}
		if rec := postJSON(ep, "tok-pending", map[string]any{}); rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonAuth {
			t.Fatalf("%s with pending downloader:write expected 403 auth, got %d", ep, rec.Code)
		}
	}

	// 2. /host/v1/downloaders/control 参数与边界校验
	if rec := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{}, "action": "start"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty hashes expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{"all"}, "action": "stop"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("hash='all' expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{sampleHash1 + "|" + sampleHash2}, "action": "stop"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("pipe hash expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{sampleHash1}, "action": "delete_all"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid action expected 400, got %d", rec.Code)
	}
	tooMany := make([]string, MaxDownloaderControlHashes+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("%040x", i+1)
	}
	if rec := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{"downloader": "qb", "hashes": tooMany, "action": "start"}); rec.Code != http.StatusBadRequest {
		t.Fatalf(">200 hashes expected 400, got %d", rec.Code)
	}
	// 正常控制请求：去重 + 去空白 + 转小写
	recCtrl := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{
		"downloader": "qb-a",
		"hashes":     []string{" " + strings.ToUpper(sampleHash1) + " ", sampleHash1, "", sampleHash2},
		"action":     "RECHECK",
	})
	if recCtrl.Code != http.StatusOK {
		t.Fatalf("valid control expected 200, got %d: %s", recCtrl.Code, recCtrl.Body.String())
	}
	if gotControlReq.Action != "recheck" || !slices.Equal(gotControlReq.Hashes, []string{sampleHash1, sampleHash2}) {
		t.Fatalf("unexpected normalized control req: %+v", gotControlReq)
	}
	// 驱动不支持返回 501
	if rec := postJSON("/host/v1/downloaders/control", "tok-write", map[string]any{"downloader": "unsupported-dl", "hashes": []string{sampleHash1}, "action": "recheck"}); rec.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported action expected 501, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. /host/v1/downloaders/tags 参数校验
	if rec := postJSON("/host/v1/downloaders/tags", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{sampleHash1}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("tags without tags/category expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/tags", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{sampleHash1}, "tags": []string{"t1"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("tags without mode expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/tags", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{sampleHash1}, "mode": "append", "tags": []string{}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("append with empty tags expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/tags", "tok-write", map[string]any{"downloader": "qb", "hashes": []string{sampleHash1}, "mode": "replace", "tags": []string{"a"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid mode expected 400, got %d", rec.Code)
	}
	// 仅清空分类（category=""）合法
	emptyCat := ""
	recCat := postJSON("/host/v1/downloaders/tags", "tok-write", pluginsdk.SetTorrentTagsRequest{
		Downloader: "qb-a",
		Hashes:     []string{sampleHash1},
		Category:   &emptyCat,
	})
	if recCat.Code != http.StatusOK || gotTagsReq.Category == nil || *gotTagsReq.Category != "" || gotTagsReq.Mode != "" {
		t.Fatalf("clear category failed: code=%d req=%+v", recCat.Code, gotTagsReq)
	}

	// 4. /host/v1/downloaders/add 来源互斥、体积上限、路径安全、SSRF 拦截
	if rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{"downloader": "qb-a"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("add with 0 sources expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{
		"downloader":     "qb-a",
		"torrent_base64": base64.StdEncoding.EncodeToString([]byte("abc")),
		"magnet":         "magnet:?xt=urn:btih:" + sampleHash1,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("add with 2 sources expected 400, got %d", rec.Code)
	}
	// 非法 magnet 前缀
	if rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{"downloader": "qb-a", "magnet": "http://example.invalid/a"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid magnet prefix expected 400, got %d", rec.Code)
	}
	// 超大 torrent_base64 (>10MB)
	oversize := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("A"), MaxPluginTorrentBytes+10))
	if rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{"downloader": "qb-a", "torrent_base64": oversize}); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize base64 expected 413, got %d: %s", rec.Code, rec.Body.String())
	}
	// save_path 路径安全：空字节 / 相对路径 / .. 穿越 / 敏感系统目录 / ConfigDir
	if rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{
		"downloader": "qb-a",
		"magnet":     "magnet:?xt=urn:btih:" + sampleHash1,
		"save_path":  "/downloads/\x00bad",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("NUL save_path expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{
		"downloader": "qb-a",
		"magnet":     "magnet:?xt=urn:btih:" + sampleHash1,
		"save_path":  "relative/path",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("relative save_path expected 400, got %d", rec.Code)
	}
	for _, badPath := range []string{
		"/downloads/../../etc/passwd",
		"/etc/shadow",
		filepath.Join(tmpDir, "sub"),
	} {
		rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{
			"downloader": "qb-a",
			"magnet":     "magnet:?xt=urn:btih:" + sampleHash1,
			"save_path":  badPath,
		})
		if rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("unsafe save_path %q expected 403 policy, got %d (%s): %s", badPath, rec.Code, rec.Header().Get(pluginsdk.HeaderHostRejectReason), rec.Body.String())
		}
	}
	// SSRF URL 拦截
	for _, badURL := range []string{
		"file:///etc/passwd",
		"http://127.0.0.1/secret.torrent",
		"http://10.0.0.1/internal.torrent",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:8080/a.torrent",
		"http://[::1]/a.torrent",
		"http://user:pass@example.invalid/a.torrent",
		"http://2130706433/a.torrent",
	} {
		rec := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{
			"downloader": "qb-a",
			"url":        badURL,
		})
		if rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("SSRF url %q expected 403 policy, got %d (%s): %s", badURL, rec.Code, rec.Header().Get(pluginsdk.HeaderHostRejectReason), rec.Body.String())
		}
	}
	// 正常 base64 加种
	samplePayload := []byte("d4:infod4:name4:testee")
	recAdd := postJSON("/host/v1/downloaders/add", "tok-write", map[string]any{
		"downloader":     "qb-a",
		"torrent_base64": base64.StdEncoding.EncodeToString(samplePayload),
		"save_path":      "/downloads/movies",
		"paused":         true,
		"skip_checking":  true,
		"tags":           []string{"seed", "SEED"},
		"category":       "movie",
	})
	if recAdd.Code != http.StatusOK {
		t.Fatalf("valid add expected 200, got %d: %s", recAdd.Code, recAdd.Body.String())
	}
	if !bytes.Equal(gotAddBytes, samplePayload) || gotAddReq.SavePath != "/downloads/movies" || gotAddReq.TorrentBase64 != "" {
		t.Fatalf("unexpected decoded add handoff: req=%+v bytes=%q", gotAddReq, string(gotAddBytes))
	}

	// 5. /host/v1/downloaders/transfer 参数校验与错误脱敏
	if rec := postJSON("/host/v1/downloaders/transfer", "tok-write", map[string]any{
		"source_downloader": "qb-a",
		"target_downloader": "qb-a",
		"hash":              sampleHash1,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("same source/target downloader expected 400, got %d", rec.Code)
	}
	if rec := postJSON("/host/v1/downloaders/transfer", "tok-write", map[string]any{
		"source_downloader": "qb-a",
		"target_downloader": "tr-b",
		"hash":              sampleHash1,
		"save_path":         "/downloads/../etc",
	}); rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
		t.Fatalf("transfer dotdot save_path expected 403 policy, got %d", rec.Code)
	}
	// 断言错误中的 passkey / announce URL 绝不泄给插件
	recLeak := postJSON("/host/v1/downloaders/transfer", "tok-write", map[string]any{
		"source_downloader": "leak-err",
		"target_downloader": "tr-b",
		"hash":              sampleHash1,
	})
	if recLeak.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for leak-err, got %d", recLeak.Code)
	}
	if strings.Contains(recLeak.Body.String(), "SECRET_PK_309") || strings.Contains(recLeak.Body.String(), "SECRET_TK_309") || strings.Contains(recLeak.Body.String(), "tracker.example.invalid") {
		t.Fatalf("transfer error leaked sensitive tracker/passkey: %s", recLeak.Body.String())
	}
	// 正常转种请求
	recTx := postJSON("/host/v1/downloaders/transfer", "tok-write", map[string]any{
		"source_downloader": "qb-a",
		"target_downloader": "tr-b",
		"hash":              strings.ToUpper(sampleHash1),
		"save_path":         "/downloads/seed",
		"paused":            true,
		"recheck":           true,
		"stop_source":       true,
	})
	if recTx.Code != http.StatusOK || gotTransferReq.Hash != sampleHash1 || !gotTransferReq.Recheck || !gotTransferReq.StopSource {
		t.Fatalf("valid transfer failed: code=%d req=%+v body=%s", recTx.Code, gotTransferReq, recTx.Body.String())
	}
}

func TestIssue309_FetchTorrentBytesWithClientLimitsAndRedaction(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.torrent":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("valid-payload"))
		case "/huge.torrent":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("X"), 2048))
		case "/fail.torrent":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("denied passkey=LEAK_BODY_KEY"))
		}
	}))
	defer srv.Close()

	// 1. 正常拉取
	data, status, err := fetchTorrentBytesWithClient(ctx, srv.Client(), srv.URL+"/ok.torrent", 1024)
	if err != nil || status != http.StatusOK || string(data) != "valid-payload" {
		t.Fatalf("expected ok fetch, got status=%d err=%v data=%q", status, err, string(data))
	}

	// 2. 体积超限返回 413
	if _, status, err := fetchTorrentBytesWithClient(ctx, srv.Client(), srv.URL+"/huge.torrent", 1024); err == nil || status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversize remote torrent, got status=%d err=%v", status, err)
	}

	// 3. 非 200 返回 502 且不泄露响应体或 URL passkey
	if _, status, err := fetchTorrentBytesWithClient(ctx, srv.Client(), srv.URL+"/fail.torrent?passkey=LEAK_URL_KEY", 1024); err == nil || status != http.StatusBadGateway {
		t.Fatalf("expected 502 for failed remote torrent, got status=%d err=%v", status, err)
	} else if strings.Contains(err.Error(), "LEAK_BODY_KEY") || strings.Contains(err.Error(), "LEAK_URL_KEY") {
		t.Fatalf("fetch error leaked passkey: %v", err)
	}
}
