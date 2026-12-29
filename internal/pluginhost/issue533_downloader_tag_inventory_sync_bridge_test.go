package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDownloaderTagSyncGateway struct {
	stubDownloaderControlGateway
	listTagsFn    func(ctx context.Context, downloader string, limit int) (*pluginsdk.ListDownloaderTagsResponse, error)
	deleteTagsFn  func(ctx context.Context, req pluginsdk.DeleteDownloaderTagsRequest) (*pluginsdk.DeleteDownloaderTagsResponse, error)
	syncChangesFn func(ctx context.Context, req pluginsdk.SyncDownloaderChangesRequest) (*pluginsdk.SyncDownloaderChangesResponse, error)
}

func (s *stubDownloaderTagSyncGateway) ListDownloaderTags(ctx context.Context, downloader string, limit int) (*pluginsdk.ListDownloaderTagsResponse, error) {
	if s.listTagsFn != nil {
		return s.listTagsFn(ctx, downloader, limit)
	}
	return &pluginsdk.ListDownloaderTagsResponse{
		Downloader: downloader,
		Type:       "qbittorrent",
		Tags:       []string{"tag-b", "tag-a"},
		Total:      2,
	}, nil
}

func (s *stubDownloaderTagSyncGateway) DeleteDownloaderTags(ctx context.Context, req pluginsdk.DeleteDownloaderTagsRequest) (*pluginsdk.DeleteDownloaderTagsResponse, error) {
	if s.deleteTagsFn != nil {
		return s.deleteTagsFn(ctx, req)
	}
	return &pluginsdk.DeleteDownloaderTagsResponse{
		Success:    true,
		Downloader: req.Downloader,
		Deleted:    req.Tags,
		Message:    "ok",
	}, nil
}

func (s *stubDownloaderTagSyncGateway) SyncDownloaderChanges(ctx context.Context, req pluginsdk.SyncDownloaderChangesRequest) (*pluginsdk.SyncDownloaderChangesResponse, error) {
	if s.syncChangesFn != nil {
		return s.syncChangesFn(ctx, req)
	}
	return &pluginsdk.SyncDownloaderChangesResponse{
		Downloader:    req.Downloader,
		Type:          "qbittorrent",
		NextCursor:    req.Cursor + 1,
		FullUpdate:    req.Cursor == 0,
		RemovedHashes: []string{},
	}, nil
}

func TestIssue533_HostFeaturesAndPermissionBoundaries(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 仅实现 DownloaderControlGateway 时不宣告新能力特性，且请求返回 501
	mgrCtrlOnly, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: &stubDownloaderControlGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager ctrlOnly failed: %v", err)
	}
	defer mgrCtrlOnly.Shutdown(context.Background())
	if slices.Contains(mgrCtrlOnly.HostFeatures(), pluginsdk.HostFeatureDownloaderTagInventory) {
		t.Fatalf("ctrl-only gateway must not advertise %q", pluginsdk.HostFeatureDownloaderTagInventory)
	}
	if slices.Contains(mgrCtrlOnly.HostFeatures(), pluginsdk.HostFeatureDownloaderSyncChanges) {
		t.Fatalf("ctrl-only gateway must not advertise %q", pluginsdk.HostFeatureDownloaderSyncChanges)
	}
	registerBridgeTestPlugin(mgrCtrlOnly, "FullPlug", "tok-full",
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
	)
	hCtrlOnly := mgrCtrlOnly.buildHostBridgeHandler()
	for _, tc := range []struct {
		method string
		url    string
		body   string
	}{
		{http.MethodGet, "http://plugin-host/host/v1/downloaders/tags/list?downloader=qb", ""},
		{http.MethodPost, "http://plugin-host/host/v1/downloaders/tags/delete", `{"downloader":"qb","tags":["a"]}`},
		{http.MethodGet, "http://plugin-host/host/v1/downloaders/changes?downloader=qb&cursor=0", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-full")
		rec := httptest.NewRecorder()
		hCtrlOnly.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s %s without gateway support expected 501, got %d: %s", tc.method, tc.url, rec.Code, rec.Body.String())
		}
	}

	// 2. 实现新网关接口后宣告特性并校验读写权限隔离
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: &stubDownloaderTagSyncGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	features := mgr.HostFeatures()
	if !slices.Contains(features, pluginsdk.HostFeatureDownloaderTagInventory) {
		t.Fatalf("expected HostFeatures to contain %q, got %v", pluginsdk.HostFeatureDownloaderTagInventory, features)
	}
	if !slices.Contains(features, pluginsdk.HostFeatureDownloaderSyncChanges) {
		t.Fatalf("expected HostFeatures to contain %q, got %v", pluginsdk.HostFeatureDownloaderSyncChanges, features)
	}

	registerBridgeTestPlugin(mgr, "ReadOnly", "tok-read", []string{pluginsdk.PermDownloaderRead}, []string{pluginsdk.PermDownloaderRead})
	registerBridgeTestPlugin(mgr, "WriteOnly", "tok-write", []string{pluginsdk.PermDownloaderWrite}, []string{pluginsdk.PermDownloaderWrite})
	registerBridgeTestPlugin(mgr, "PendingRead", "tok-pending-r", []string{pluginsdk.PermDownloaderRead}, nil)
	registerBridgeTestPlugin(mgr, "PendingWrite", "tok-pending-w", []string{pluginsdk.PermDownloaderWrite}, nil)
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

	// tags/list 与 changes 严格需要 downloader:read
	for _, url := range []string{
		"/host/v1/downloaders/tags/list?downloader=qb",
		"/host/v1/downloaders/changes?downloader=qb&cursor=0",
	} {
		if rec := doReq(http.MethodGet, url, "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without token expected 401, got %d", url, rec.Code)
		}
		if rec := doReq(http.MethodGet, url, "tok-write", nil); rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonAuth {
			t.Fatalf("%s with write-only token expected 403 auth, got %d", url, rec.Code)
		}
		if rec := doReq(http.MethodGet, url, "tok-pending-r", nil); rec.Code != http.StatusForbidden {
			t.Fatalf("%s with pending downloader:read expected 403, got %d", url, rec.Code)
		}
		if rec := doReq(http.MethodGet, url, "tok-read", nil); rec.Code != http.StatusOK {
			t.Fatalf("%s with downloader:read expected 200, got %d: %s", url, rec.Code, rec.Body.String())
		}
	}

	// tags/delete 严格需要 downloader:write
	delPayload := map[string]any{"downloader": "qb", "tags": []string{"unused"}}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/tags/delete", "", delPayload); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tags/delete without token expected 401, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/tags/delete", "tok-read", delPayload); rec.Code != http.StatusForbidden || rec.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonAuth {
		t.Fatalf("tags/delete with read-only token expected 403 auth, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/tags/delete", "tok-pending-w", delPayload); rec.Code != http.StatusForbidden {
		t.Fatalf("tags/delete with pending downloader:write expected 403, got %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/host/v1/downloaders/tags/delete", "tok-write", delPayload); rec.Code != http.StatusOK {
		t.Fatalf("tags/delete with downloader:write expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestIssue533_BridgeValidationLimitsProjectionAnd501(t *testing.T) {
	tmpDir := t.TempDir()
	const (
		hash1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hash2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		hash3 = "cccccccccccccccccccccccccccccccccccccccc"
	)

	var gotDeleteReq pluginsdk.DeleteDownloaderTagsRequest
	var gotSyncReq pluginsdk.SyncDownloaderChangesRequest

	gw := &stubDownloaderTagSyncGateway{
		listTagsFn: func(_ context.Context, dl string, limit int) (*pluginsdk.ListDownloaderTagsResponse, error) {
			switch dl {
			case "tr-main":
				return nil, fmt.Errorf("%w: transmission 不支持标签清册查询", ErrDownloaderUnsupported)
			case "missing":
				return nil, fmt.Errorf("%w: 下载器 missing 不存在", ErrDownloaderNotFound)
			default:
				return &pluginsdk.ListDownloaderTagsResponse{
					Downloader: dl,
					Type:       "qbittorrent",
					Tags:       []string{"zeta", "alpha", "beta", "alpha", "bad\x00ctrl"},
					Total:      4,
				}, nil
			}
		},
		deleteTagsFn: func(_ context.Context, req pluginsdk.DeleteDownloaderTagsRequest) (*pluginsdk.DeleteDownloaderTagsResponse, error) {
			gotDeleteReq = req
			if req.Downloader == "tr-main" {
				return nil, fmt.Errorf("%w: transmission 不支持删除全局标签定义", ErrDownloaderUnsupported)
			}
			if req.Downloader == "err-leak" {
				return nil, fmt.Errorf("failed https://tracker.example.invalid/announce?passkey=LEAKED_PK_533")
			}
			return &pluginsdk.DeleteDownloaderTagsResponse{
				Success:    true,
				Downloader: req.Downloader,
				Deleted:    []string{"unused-1"},
				Skipped:    []string{"in-use-1"},
				Message:    "ok",
			}, nil
		},
		syncChangesFn: func(_ context.Context, req pluginsdk.SyncDownloaderChangesRequest) (*pluginsdk.SyncDownloaderChangesResponse, error) {
			gotSyncReq = req
			switch req.Downloader {
			case "tr-main":
				return nil, fmt.Errorf("%w: transmission 不支持增量变更同步", ErrDownloaderUnsupported)
			case "missing":
				return nil, fmt.Errorf("%w: 下载器 missing 不存在", ErrDownloaderNotFound)
			default:
				return &pluginsdk.SyncDownloaderChangesResponse{
					Downloader:    req.Downloader,
					Type:          "qbittorrent",
					NextCursor:    42,
					FullUpdate:    false,
					RemovedHashes: []string{strings.ToUpper(hash2), hash1, hash2, "not-a-valid-hash", "bad\x00hash"},
					UpdatedHashes: []string{strings.ToUpper(hash3), hash3},
				}, nil
			}
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{Downloader: gw})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	registerBridgeTestPlugin(mgr, "FullPlug", "tok-full",
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
		[]string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
	)
	handler := mgr.buildHostBridgeHandler()

	call := func(method, url string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://plugin-host"+url, rdr)
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-full")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. /host/v1/downloaders/tags/list 校验、截断、排序与 501/404
	if rec := call(http.MethodGet, "/host/v1/downloaders/tags/list", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing downloader expected 400, got %d", rec.Code)
	}
	for _, badLimit := range []string{"0", "-1", "abc", fmt.Sprintf("%d", MaxDownloaderTagInventory+1)} {
		if rec := call(http.MethodGet, "/host/v1/downloaders/tags/list?downloader=qb&limit="+badLimit, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("limit=%s expected 400, got %d", badLimit, rec.Code)
		}
	}
	recList := call(http.MethodGet, "/host/v1/downloaders/tags/list?downloader=qb&limit=2", nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("valid tags/list expected 200, got %d: %s", recList.Code, recList.Body.String())
	}
	var listResp pluginsdk.ListDownloaderTagsResponse
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tags/list failed: %v", err)
	}
	if !slices.Equal(listResp.Tags, []string{"alpha", "beta"}) || !listResp.Truncated || listResp.Total != 4 {
		t.Fatalf("unexpected tags/list resp: %+v", listResp)
	}
	if rec := call(http.MethodGet, "/host/v1/downloaders/tags/list?downloader=tr-main", nil); rec.Code != http.StatusNotImplemented {
		t.Fatalf("tr tags/list expected 501, got %d", rec.Code)
	}
	if rec := call(http.MethodGet, "/host/v1/downloaders/tags/list?downloader=missing", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing tags/list expected 404, got %d", rec.Code)
	}

	// 2. /host/v1/downloaders/tags/delete 严格校验、上限、unused_only、501 与错误脱敏
	tooManyTags := make([]string, MaxDownloaderDeleteTags+1)
	for i := range tooManyTags {
		tooManyTags[i] = fmt.Sprintf("tag-%d", i)
	}
	for _, badBody := range []map[string]any{
		{"tags": []string{"a"}},
		{"downloader": "qb", "tags": []string{}},
		{"downloader": "qb", "tags": []string{"   "}},
		{"downloader": "qb", "tags": []string{"a,b"}},
		{"downloader": "qb", "tags": []string{"bad\ntag"}},
		{"downloader": "qb", "tags": []string{"bad\x00tag"}},
		{"downloader": "qb", "tags": []string{strings.Repeat("x", MaxDownloaderTagLength+1)}},
		{"downloader": "qb", "tags": tooManyTags},
	} {
		if rec := call(http.MethodPost, "/host/v1/downloaders/tags/delete", badBody); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid tags/delete payload expected 400, got %d: %s", rec.Code, rec.Body.String())
		}
	}

	recDel := call(http.MethodPost, "/host/v1/downloaders/tags/delete", map[string]any{
		"downloader":  "qb",
		"tags":        []string{" unused-1 ", "in-use-1", "unused-1"},
		"unused_only": true,
	})
	if recDel.Code != http.StatusOK {
		t.Fatalf("valid tags/delete expected 200, got %d: %s", recDel.Code, recDel.Body.String())
	}
	if !gotDeleteReq.UnusedOnly || !slices.Equal(gotDeleteReq.Tags, []string{"unused-1", "in-use-1"}) {
		t.Fatalf("unexpected normalized delete req: %+v", gotDeleteReq)
	}
	var delResp pluginsdk.DeleteDownloaderTagsResponse
	if err := json.Unmarshal(recDel.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("unmarshal tags/delete failed: %v", err)
	}
	if !delResp.Success || !slices.Equal(delResp.Deleted, []string{"unused-1"}) || !slices.Equal(delResp.Skipped, []string{"in-use-1"}) {
		t.Fatalf("unexpected tags/delete resp: %+v", delResp)
	}
	if rec := call(http.MethodPost, "/host/v1/downloaders/tags/delete", map[string]any{"downloader": "tr-main", "tags": []string{"a"}}); rec.Code != http.StatusNotImplemented {
		t.Fatalf("tr tags/delete expected 501, got %d", rec.Code)
	}
	recLeak := call(http.MethodPost, "/host/v1/downloaders/tags/delete", map[string]any{"downloader": "err-leak", "tags": []string{"a"}})
	if strings.Contains(recLeak.Body.String(), "LEAKED_PK_533") {
		t.Fatalf("tags/delete error leaked passkey: %s", recLeak.Body.String())
	}

	// 3. /host/v1/downloaders/changes 参数校验、白名单投影、规范化截断与 501/404
	for _, badURL := range []string{
		"/host/v1/downloaders/changes",
		"/host/v1/downloaders/changes?downloader=qb&cursor=-1",
		"/host/v1/downloaders/changes?downloader=qb&cursor=abc",
		"/host/v1/downloaders/changes?downloader=qb&limit=0",
		"/host/v1/downloaders/changes?downloader=qb&limit=-5",
		fmt.Sprintf("/host/v1/downloaders/changes?downloader=qb&limit=%d", MaxDownloaderSyncChangesLimit+1),
	} {
		if rec := call(http.MethodGet, badURL, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s expected 400, got %d: %s", badURL, rec.Code, rec.Body.String())
		}
	}

	recSync := call(http.MethodGet, "/host/v1/downloaders/changes?downloader=qb&cursor=7&limit=1", nil)
	if recSync.Code != http.StatusOK {
		t.Fatalf("valid changes expected 200, got %d: %s", recSync.Code, recSync.Body.String())
	}
	if gotSyncReq.Downloader != "qb" || gotSyncReq.Cursor != 7 || gotSyncReq.Limit != 1 {
		t.Fatalf("unexpected sync req forwarded: %+v", gotSyncReq)
	}
	// 验证严格 JSON 白名单键集合
	var rawMap map[string]any
	if err := json.Unmarshal(recSync.Body.Bytes(), &rawMap); err != nil {
		t.Fatalf("unmarshal raw map failed: %v", err)
	}
	allowedKeys := map[string]struct{}{
		"downloader":     {},
		"type":           {},
		"next_cursor":    {},
		"full_update":    {},
		"removed_hashes": {},
		"updated_hashes": {},
		"truncated":      {},
	}
	for k := range rawMap {
		if _, ok := allowedKeys[k]; !ok {
			t.Fatalf("changes response contains unexpected non-whitelist key %q: %s", k, recSync.Body.String())
		}
	}
	var syncResp pluginsdk.SyncDownloaderChangesResponse
	if err := json.Unmarshal(recSync.Body.Bytes(), &syncResp); err != nil {
		t.Fatalf("unmarshal syncResp failed: %v", err)
	}
	if syncResp.NextCursor != 42 || syncResp.FullUpdate || !syncResp.Truncated {
		t.Fatalf("unexpected syncResp metadata: %+v", syncResp)
	}
	if !slices.Equal(syncResp.RemovedHashes, []string{hash1}) || !slices.Equal(syncResp.UpdatedHashes, []string{hash3}) {
		t.Fatalf("unexpected sanitized hashes: %+v", syncResp)
	}

	if rec := call(http.MethodGet, "/host/v1/downloaders/changes?downloader=tr-main&cursor=0", nil); rec.Code != http.StatusNotImplemented {
		t.Fatalf("tr changes expected 501, got %d", rec.Code)
	}
	if rec := call(http.MethodGet, "/host/v1/downloaders/changes?downloader=missing&cursor=0", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing changes expected 404, got %d", rec.Code)
	}
}
