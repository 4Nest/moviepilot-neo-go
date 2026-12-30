package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

var (
	bridgeSamplePNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00, 0x00, 0x0D}
	bridgeSampleJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	bridgeSampleWebP = []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
	bridgeSampleGIF  = []byte{'G', 'I', 'F', '8', '9', 'a', 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00}
)

type captureAuditLogEntry struct {
	level  string
	scope  string
	msg    string
	fields map[string]any
}

type captureAuditLogSink struct {
	mu      sync.Mutex
	entries []captureAuditLogEntry
}

func (s *captureAuditLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(fields))
	for k, v := range fields {
		cp[k] = v
	}
	s.entries = append(s.entries, captureAuditLogEntry{level: level, scope: scope, msg: msg, fields: cp})
}

func (s *captureAuditLogSink) snapshot() []captureAuditLogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]captureAuditLogEntry(nil), s.entries...)
}

type mockMediaServerLibraryReadOnlyGateway struct {
	servers    []pluginsdk.MediaServerSummary
	libraries  []pluginsdk.MediaServerLibrary
	itemsResp  *pluginsdk.MediaServerLibraryItemsResponse
	imgData    []byte
	imgCT      string
	imgErr     error
	listErr    error
	lastQuery  pluginsdk.MediaServerLibraryItemsQuery
	lastImgQ   pluginsdk.MediaServerItemImageQuery
	lastServer string
	lastLibID  string
	lastItemID string
}

func (m *mockMediaServerLibraryReadOnlyGateway) ListMediaServers(_ context.Context) ([]pluginsdk.MediaServerSummary, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.servers, nil
}

func (m *mockMediaServerLibraryReadOnlyGateway) ListMediaServerLibraries(_ context.Context, server string) ([]pluginsdk.MediaServerLibrary, error) {
	m.lastServer = server
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.libraries, nil
}

func (m *mockMediaServerLibraryReadOnlyGateway) ListMediaServerLibraryItems(_ context.Context, server, libraryID string, query pluginsdk.MediaServerLibraryItemsQuery) (*pluginsdk.MediaServerLibraryItemsResponse, error) {
	m.lastServer = server
	m.lastLibID = libraryID
	m.lastQuery = query
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.itemsResp, nil
}

func (m *mockMediaServerLibraryReadOnlyGateway) FetchMediaServerItemImage(_ context.Context, server, itemID string, query pluginsdk.MediaServerItemImageQuery) ([]byte, string, error) {
	m.lastServer = server
	m.lastItemID = itemID
	m.lastImgQ = query
	if m.imgErr != nil {
		return nil, "", m.imgErr
	}
	return m.imgData, m.imgCT, nil
}

type mockMediaServerLibraryFullGateway struct {
	mockMediaServerLibraryReadOnlyGateway
	uploadErr    error
	uploadedData []byte
	uploadedCT   string
	uploadedLib  string
	uploadedSrv  string
	uploadCalls  int
}

func (m *mockMediaServerLibraryFullGateway) SetMediaServerLibraryPrimaryImage(_ context.Context, server, libraryID string, data []byte, contentType string) error {
	m.uploadCalls++
	m.uploadedSrv = server
	m.uploadedLib = libraryID
	m.uploadedCT = contentType
	m.uploadedData = append([]byte(nil), data...)
	return m.uploadErr
}

type mockEmbyLegacyGateway struct {
	servers []pluginsdk.EmbyServerInfo
}

func (m *mockEmbyLegacyGateway) ListEmbyServers(_ context.Context) ([]pluginsdk.EmbyServerInfo, error) {
	return m.servers, nil
}
func (m *mockEmbyLegacyGateway) GetEmbyUser(_ context.Context, _, _ string) (string, *pluginsdk.EmbyUserSummary, []pluginsdk.EmbyFolder, error) {
	return "", nil, nil, nil
}
func (m *mockEmbyLegacyGateway) CreateEmbyUser(_ context.Context, _ pluginsdk.CreateEmbyUserRequest) (*pluginsdk.CreateEmbyUserResponse, error) {
	return nil, nil
}
func (m *mockEmbyLegacyGateway) UpdateEmbyUser(_ context.Context, _ pluginsdk.UpdateEmbyUserRequest) error {
	return nil
}
func (m *mockEmbyLegacyGateway) DeleteEmbyUser(_ context.Context, _, _ string) error {
	return nil
}

func newTestMediaServerLibraryManager(
	t *testing.T,
	gw MediaServerLibraryGateway,
	embyGW EmbyUserGateway,
	manifestPerms, grantedPerms []string,
) (*Manager, *pluginsdk.HostClient, *captureAuditLogSink, string) {
	t.Helper()
	tmpDir := t.TempDir()
	token := "issue591-scoped-token"
	sink := &captureAuditLogSink{}

	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		CoreVersion: "v1.0.16",
	}, Capabilities{
		MediaServerLibrary: gw,
		EmbyUsers:          embyGW,
		LogSink:            sink,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "CoverGenPlugin",
			Name:        "CoverGenPlugin",
			Version:     "1.0.0",
			Binary:      "covergen",
			Permissions: append([]string(nil), manifestPerms...),
		},
		grants: &PluginGrantRecord{
			PluginID: "CoverGenPlugin",
			Version:  "1.0.0",
			Granted:  append([]string(nil), grantedPerms...),
		},
	}
	mgr.registerPluginToken(mp, token)
	return mgr, pluginsdk.NewHostClient(mgr.hostSocketPath, token), sink, token
}

func TestIssue591_CapabilityFeatureAdvertising(t *testing.T) {
	// 1. 完整读写网关：同时宣告 2 个能力位
	fullGW := &mockMediaServerLibraryFullGateway{}
	mgrFull, cliFull, _, _ := newTestMediaServerLibraryManager(t, fullGW, nil,
		[]string{pluginsdk.PermMediaServerRead, pluginsdk.PermMediaServerWrite},
		[]string{pluginsdk.PermMediaServerRead, pluginsdk.PermMediaServerWrite},
	)
	features := mgrFull.HostFeatures()
	if !slices.Contains(features, pluginsdk.HostFeatureMediaServerLibraryMedia) ||
		!slices.Contains(features, pluginsdk.HostFeatureMediaServerLibraryArtworkWrite) {
		t.Fatalf("HostFeatures 缺少新能力位: %v", features)
	}
	caps, err := cliFull.GetHostCapabilities(context.Background())
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureMediaServerLibraryMedia) ||
		!caps.HasFeature(pluginsdk.HostFeatureMediaServerLibraryArtworkWrite) {
		t.Fatalf("/host/v1/capabilities 缺少新能力位: %v", caps.Features)
	}

	// 2. 仅只读网关：只宣告 mediaserver.library_media.v1，不宣告写能力位
	roGW := &mockMediaServerLibraryReadOnlyGateway{}
	mgrRO, _, _, _ := newTestMediaServerLibraryManager(t, roGW, nil,
		[]string{pluginsdk.PermMediaServerRead},
		[]string{pluginsdk.PermMediaServerRead},
	)
	roFeatures := mgrRO.HostFeatures()
	if !slices.Contains(roFeatures, pluginsdk.HostFeatureMediaServerLibraryMedia) {
		t.Fatalf("只读网关应宣告 %s", pluginsdk.HostFeatureMediaServerLibraryMedia)
	}
	if slices.Contains(roFeatures, pluginsdk.HostFeatureMediaServerLibraryArtworkWrite) {
		t.Fatalf("只读网关不应宣告 %s", pluginsdk.HostFeatureMediaServerLibraryArtworkWrite)
	}
}

func TestIssue591_BridgeReadWritePermissionsAndGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_permissions_fail_closed", func(t *testing.T) {
		gw := &mockMediaServerLibraryFullGateway{}
		// 仅授予 mediaserver:read，不授予 mediaserver:write
		_, cliReadOnly, _, _ := newTestMediaServerLibraryManager(t, gw, nil,
			[]string{pluginsdk.PermMediaServerRead},
			[]string{pluginsdk.PermMediaServerRead},
		)
		if _, err := cliReadOnly.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", bridgeSamplePNG, "image/png"); !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("缺少 mediaserver:write 应返回 ErrForbidden，实际=%v", err)
		}
		if gw.uploadCalls != 0 {
			t.Fatalf("未授权上传不应触达网关: calls=%d", gw.uploadCalls)
		}

		// 无 mediaserver:read 权限调用 4 个只读端点均应返回 403
		_, cliNoRead, _, _ := newTestMediaServerLibraryManager(t, gw, nil,
			[]string{pluginsdk.PermMediaServerWrite},
			[]string{pluginsdk.PermMediaServerWrite},
		)
		if _, err := cliNoRead.ListMediaServers(ctx); !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("ListMediaServers 缺权限应 403, got=%v", err)
		}
		if _, err := cliNoRead.ListMediaServerLibraries(ctx, "emby-1"); !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("ListMediaServerLibraries 缺权限应 403, got=%v", err)
		}
		if _, err := cliNoRead.ListMediaServerLibraryItems(ctx, "emby-1", "lib-1", pluginsdk.MediaServerLibraryItemsQuery{}); !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("ListMediaServerLibraryItems 缺权限应 403, got=%v", err)
		}
		if _, err := cliNoRead.GetMediaServerItemImage(ctx, "emby-1", "item-1", pluginsdk.MediaServerItemImageQuery{}); !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("GetMediaServerItemImage 缺权限应 403, got=%v", err)
		}
	})

	t.Run("path_injection_limits_mime_and_multipart_guards", func(t *testing.T) {
		gw := &mockMediaServerLibraryFullGateway{
			mockMediaServerLibraryReadOnlyGateway: mockMediaServerLibraryReadOnlyGateway{
				servers:   []pluginsdk.MediaServerSummary{{ID: "emby-1", Name: "EmbyMain", Type: "emby", Enabled: true}},
				libraries: []pluginsdk.MediaServerLibrary{{ID: "lib-1", Name: "电影", CollectionType: "movies", Type: "CollectionFolder"}},
				itemsResp: &pluginsdk.MediaServerLibraryItemsResponse{
					LibraryID: "lib-1",
					Total:     1,
					SortBy:    "",
					Items:     []pluginsdk.MediaServerLibraryItem{{ID: "item-1", Name: "Film", HasPrimary: true, PrimaryTag: "tag1"}},
				},
				imgData: bridgeSamplePNG,
				imgCT:   "image/png",
			},
		}
		embyLegacy := &mockEmbyLegacyGateway{
			servers: []pluginsdk.EmbyServerInfo{{Name: "EmbyMain"}},
		}
		mgr, cli, sink, token := newTestMediaServerLibraryManager(t, gw, embyLegacy,
			[]string{pluginsdk.PermMediaServerRead, pluginsdk.PermMediaServerWrite},
			[]string{pluginsdk.PermMediaServerRead, pluginsdk.PermMediaServerWrite},
		)
		handler := mgr.buildHostBridgeHandler()

		// 既有 /host/v1/mediaserver/emby/servers 零回归
		legacySrvs, err := cli.ListEmbyServers(ctx)
		if err != nil || len(legacySrvs) != 1 || legacySrvs[0].Name != "EmbyMain" {
			t.Fatalf("legacy ListEmbyServers regression: srvs=%+v err=%v", legacySrvs, err)
		}

		// 条目 ID 含 ../、/、%2F、%2e%2e、? 路径注入拦截
		gw.lastItemID = ""
		for _, badPath := range []string{
			"/host/v1/mediaserver/servers/emby-1/items/..%2Fsecret/image",
			"/host/v1/mediaserver/servers/emby-1/items/%2e%2e/image",
			"/host/v1/mediaserver/servers/emby-1/items/a/b/image",
			"/host/v1/mediaserver/servers/emby-1/items/item%3Fadmin=1/image",
		} {
			req := httptest.NewRequest(http.MethodGet, badPath, nil)
			req.Header.Set(pluginsdk.HeaderPluginToken, token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("path %q should be rejected with 400, got=%d body=%s", badPath, rec.Code, rec.Body.String())
			}
		}
		// 未编码的 ../ 被 ServeMux 规范化为 307，跟随目标路径同样 404 且绝不触达网关
		{
			req := httptest.NewRequest(http.MethodGet, "/host/v1/mediaserver/servers/emby-1/items/../image", nil)
			req.Header.Set(pluginsdk.HeaderPluginToken, token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK || gw.lastItemID != "" {
				t.Fatalf("unencoded ../ must never hit gateway, code=%d lastItemID=%q", rec.Code, gw.lastItemID)
			}
		}

		// 条目列表参数校验：limit > 200 / start < 0 / 非法 include_types 拒绝；不支持 sort_by 忽略
		if _, err := cli.ListMediaServerLibraryItems(ctx, "emby-1", "lib-1", pluginsdk.MediaServerLibraryItemsQuery{Limit: 201}); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("limit>200 should return 400, got=%v", err)
		}
		if _, err := cli.ListMediaServerLibraryItems(ctx, "emby-1", "lib-1", pluginsdk.MediaServerLibraryItemsQuery{Start: -1}); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("start<0 should return 400, got=%v", err)
		}
		if _, err := cli.ListMediaServerLibraryItems(ctx, "emby-1", "lib-1", pluginsdk.MediaServerLibraryItemsQuery{IncludeTypes: []string{"BadType"}}); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("invalid include_types should return 400, got=%v", err)
		}
		if resp, err := cli.ListMediaServerLibraryItems(ctx, "emby-1", "lib-1", pluginsdk.MediaServerLibraryItemsQuery{SortBy: "UnsupportedSort"}); err != nil || resp.SortBy != "" || gw.lastQuery.SortBy != "" {
			t.Fatalf("unsupported sort_by should be ignored cleanly: resp=%+v gwSort=%q err=%v", resp, gw.lastQuery.SortBy, err)
		}

		// 条目图片正常返回带 X-Content-Type-Options: nosniff
		imgReq := httptest.NewRequest(http.MethodGet, "/host/v1/mediaserver/servers/emby-1/items/item-1/image?type=Primary&max_width=500", nil)
		imgReq.Header.Set(pluginsdk.HeaderPluginToken, token)
		imgRec := httptest.NewRecorder()
		handler.ServeHTTP(imgRec, imgReq)
		if imgRec.Code != http.StatusOK || imgRec.Header().Get("Content-Type") != "image/png" || imgRec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("image response headers mismatch: code=%d ct=%q nosniff=%q", imgRec.Code, imgRec.Header().Get("Content-Type"), imgRec.Header().Get("X-Content-Type-Options"))
		}

		// 条目图片超过 8 MiB 拒绝并返回 ErrResponseTooLarge
		gw.imgData = nil
		gw.imgErr = ErrMediaServerImageTooLarge
		if _, err := cli.GetMediaServerItemImage(ctx, "emby-1", "item-1", pluginsdk.MediaServerItemImageQuery{}); !pluginsdk.IsResponseTooLarge(err) {
			t.Fatalf("expected ErrResponseTooLarge when image exceeds 8 MiB, got=%v", err)
		}

		// 上游返回 SVG 伪装或错误含敏感 URL/APIKey 时必须脱敏并拒绝
		gw.imgErr = fmt.Errorf("dial http://emby.example.test:8096?api_key=TOPSECRET_TOKEN_XYZ failed")
		_, err = cli.GetMediaServerItemImage(ctx, "emby-1", "item-1", pluginsdk.MediaServerItemImageQuery{})
		if err == nil || strings.Contains(err.Error(), "TOPSECRET_TOKEN_XYZ") || strings.Contains(err.Error(), "emby.example.test") {
			t.Fatalf("upstream error must be sanitized, got=%v", err)
		}
		gw.imgErr = nil
		gw.imgData = []byte("<svg xmlns='http://www.w3.org/2000/svg'></svg>")
		gw.imgCT = "image/svg+xml"
		if _, err := cli.GetMediaServerItemImage(ctx, "emby-1", "item-1", pluginsdk.MediaServerItemImageQuery{}); !pluginsdk.IsHostStatus(err, http.StatusBadGateway) {
			t.Fatalf("upstream SVG should be rejected with 502, got=%v", err)
		}

		// 主封面上传：Raw body（JPEG / GIF）成功
		resUpload, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", bridgeSampleGIF, "image/gif")
		if err != nil || !resUpload.Success || resUpload.ContentType != "image/gif" || resUpload.SizeBytes != int64(len(bridgeSampleGIF)) {
			t.Fatalf("GIF primary-image upload failed: res=%+v err=%v", resUpload, err)
		}

		// 主封面上传：multipart/form-data（字段 file 与 image）成功
		for _, field := range []string{"file", "image"} {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			hdr := make(textproto.MIMEHeader)
			hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="cover.webp"`, field))
			hdr.Set("Content-Type", "image/webp")
			pw, _ := mw.CreatePart(hdr)
			_, _ = pw.Write(bridgeSampleWebP)
			_ = mw.Close()

			upReq := httptest.NewRequest(http.MethodPost, "/host/v1/mediaserver/servers/emby-1/libraries/lib-1/primary-image", &buf)
			upReq.Header.Set(pluginsdk.HeaderPluginToken, token)
			upReq.Header.Set("Content-Type", mw.FormDataContentType())
			upRec := httptest.NewRecorder()
			handler.ServeHTTP(upRec, upReq)
			if upRec.Code != http.StatusOK {
				t.Fatalf("multipart field=%s upload failed: code=%d body=%s", field, upRec.Code, upRec.Body.String())
			}
			if gw.uploadedCT != "image/webp" || !bytes.Equal(gw.uploadedData, bridgeSampleWebP) {
				t.Fatalf("multipart field=%s gateway payload mismatch: ct=%q len=%d", field, gw.uploadedCT, len(gw.uploadedData))
			}
		}

		// 主封面上传：multipart 伪造扩展名（cover.png 但实际发 JPEG）拒绝 400
		{
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			fw, _ := mw.CreateFormFile("file", "cover.png")
			_, _ = fw.Write(bridgeSampleJPEG)
			_ = mw.Close()

			upReq := httptest.NewRequest(http.MethodPost, "/host/v1/mediaserver/servers/emby-1/libraries/lib-1/primary-image", &buf)
			upReq.Header.Set(pluginsdk.HeaderPluginToken, token)
			upReq.Header.Set("Content-Type", mw.FormDataContentType())
			upRec := httptest.NewRecorder()
			handler.ServeHTTP(upRec, upReq)
			if upRec.Code != http.StatusBadRequest {
				t.Fatalf("forged extension should be rejected with 400, got=%d body=%s", upRec.Code, upRec.Body.String())
			}
		}

		// 主封面上传：SVG / HTML / 伪造 Content-Type / 空体拒绝 400；超过 20 MiB 拒绝 413
		if _, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", []byte("<svg></svg>"), "image/svg+xml"); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("SVG upload should return 400, got=%v", err)
		}
		if _, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", bridgeSamplePNG, "image/jpeg"); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("mismatched Content-Type upload should return 400, got=%v", err)
		}
		if _, err := cli.SetMediaServerLibraryPrimaryImage(ctx, "emby-1", "lib-1", nil, "image/png"); !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("empty body upload should return 400, got=%v", err)
		}
		oversized := make([]byte, int(pluginsdk.MaxMediaServerLibraryPrimaryImageBytes)+1)
		copy(oversized, bridgeSamplePNG)
		bigReq := httptest.NewRequest(http.MethodPost, "/host/v1/mediaserver/servers/emby-1/libraries/lib-1/primary-image", bytes.NewReader(oversized))
		bigReq.Header.Set(pluginsdk.HeaderPluginToken, token)
		bigReq.Header.Set("Content-Type", "image/png")
		bigRec := httptest.NewRecorder()
		handler.ServeHTTP(bigRec, bigReq)
		if bigRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf(">20MiB upload should return 413, got=%d body=%s", bigRec.Code, bigRec.Body.String())
		}

		// 审计日志校验：记录结构化关键字段且绝不包含图片原始字节或凭据
		entries := sink.snapshot()
		foundOKAudit := false
		foundRejectAudit := false
		for _, e := range entries {
			if e.fields["library"] != "lib-1" {
				continue
			}
			rawJSON, _ := json.Marshal(e.fields)
			if strings.Contains(string(rawJSON), "GIF89a") || strings.Contains(string(rawJSON), "TOPSECRET") {
				t.Fatalf("audit log leaked raw image bytes or secret: %s", string(rawJSON))
			}
			if e.fields["plugin_id"] == "CoverGenPlugin" && e.fields["server"] == "emby-1" && e.fields["result"] == "ok" && e.fields["content_type"] == "image/gif" {
				foundOKAudit = true
			}
			if e.fields["plugin_id"] == "CoverGenPlugin" && e.fields["result"] == "rejected" {
				foundRejectAudit = true
			}
		}
		if !foundOKAudit || !foundRejectAudit {
			t.Fatalf("missing structured audit logs: ok=%v rejected=%v total=%d", foundOKAudit, foundRejectAudit, len(entries))
		}
		_ = io.Discard
	})
}
