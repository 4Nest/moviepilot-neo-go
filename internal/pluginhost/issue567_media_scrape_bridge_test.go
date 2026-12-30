package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue567StubDirGateway struct {
	dirs []pluginsdk.DirectoryMapping
}

func (g issue567StubDirGateway) ListDirectories(_ context.Context) ([]pluginsdk.DirectoryMapping, error) {
	return g.dirs, nil
}

type issue567StubScrapeGateway struct {
	fn func(ctx context.Context, req LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error)
}

func (g issue567StubScrapeGateway) ScrapeLocalMedia(ctx context.Context, req LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error) {
	return g.fn(ctx, req)
}

func TestIssue567_MediaScrapeBridgeCapabilitiesAuthAndPassthrough(t *testing.T) {
	// 1. 未装配 MediaScrape 时不宣告 media.scrape.local.v1，且端点返回 503
	bareDir := t.TempDir()
	bareMgr, err := NewManager(Config{PluginsDir: bareDir, ConfigDir: bareDir, CoreVersion: "v1.0.17"}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager bare failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())

	if slices.Contains(bareMgr.HostFeatures(), pluginsdk.HostFeatureMediaScrapeLocal) {
		t.Fatalf("未装配 MediaScrape 时不应宣告 %q: %v", pluginsdk.HostFeatureMediaScrapeLocal, bareMgr.HostFeatures())
	}

	barePlugin := &managedPlugin{
		manifest: pluginsdk.Manifest{ID: "BareScraper", Permissions: []string{pluginsdk.PermStorageWrite}},
		grants:   &PluginGrantRecord{PluginID: "BareScraper", Granted: []string{pluginsdk.PermStorageWrite}},
	}
	bareMgr.registerPluginToken(barePlugin, "tok-bare-567")
	bareHandler := bareMgr.buildHostBridgeHandler()
	req503 := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/media/scrape/local", bytes.NewBufferString(`{"path":"/tmp/a.mkv"}`))
	req503.Header.Set(pluginsdk.HeaderPluginToken, "tok-bare-567")
	rec503 := httptest.NewRecorder()
	bareHandler.ServeHTTP(rec503, req503)
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配 MediaScrape 预期 503，实际=%d body=%s", rec503.Code, rec503.Body.String())
	}

	// 2. 装配 MediaScrape + 受控本地媒体库根
	cfgDir := t.TempDir()
	mediaRoot, err := os.MkdirTemp("", "mp-host567-lib-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaRoot)
	if realRoot, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = realRoot
	}
	targetFile := filepath.Join(mediaRoot, "Show", "S00E00.mkv")
	if err := os.MkdirAll(filepath.Dir(targetFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetFile, []byte("vid"), 0o644); err != nil {
		t.Fatal(err)
	}

	var captured LocalMediaScrapeExecRequest
	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(cfgDir, "plugins"),
		ConfigDir:   cfgDir,
		CoreVersion: "v1.0.17",
	}, Capabilities{
		Directories: issue567StubDirGateway{
			dirs: []pluginsdk.DirectoryMapping{
				{Name: "TV", Storage: "local", LibraryStorage: "local", LibraryPath: mediaRoot},
			},
		},
		MediaScrape: issue567StubScrapeGateway{
			fn: func(_ context.Context, req LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error) {
				captured = req
				return &pluginsdk.LocalMediaScrapeResponse{
					Success:      true,
					Message:      "刮削完成（警告：https://api.example.invalid/v3?api_key=leak-secret-567）",
					Path:         req.Request.Path,
					Mode:         req.Request.Mode,
					WrittenFiles: []string{filepath.Join(filepath.Dir(targetFile), "S00E00.nfo")},
					Warnings:     []string{"请求失败 api_key=leak-secret-567"},
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureMediaScrapeLocal) {
		t.Fatalf("HostFeatures 应包含 %q: %v", pluginsdk.HostFeatureMediaScrapeLocal, mgr.HostFeatures())
	}

	// 2a. 未声明 storage:write（仅持 media:recognize + storage:read）→ 403 auth
	noPermPlugin := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "ReadOnlyPlugin",
			Permissions: []string{pluginsdk.PermMediaRecognize, pluginsdk.PermStorageRead},
		},
		grants: &PluginGrantRecord{
			PluginID: "ReadOnlyPlugin",
			Granted:  []string{pluginsdk.PermMediaRecognize, pluginsdk.PermStorageRead},
		},
	}
	// 2b. 声明了 storage:write 但尚未获用户授权 → 403 auth
	pendingGrantPlugin := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "PendingGrantScraper",
			Permissions: []string{pluginsdk.PermStorageWrite},
		},
		grants: &PluginGrantRecord{
			PluginID: "PendingGrantScraper",
			Granted:  []string{},
		},
	}
	// 2c. 声明并获授权 storage:write → 放行
	allowedPlugin := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "LibraryScraper",
			Permissions: []string{pluginsdk.PermStorageWrite},
		},
		grants: &PluginGrantRecord{
			PluginID: "LibraryScraper",
			Granted:  []string{pluginsdk.PermStorageWrite},
		},
	}
	mgr.registerPluginToken(noPermPlugin, "tok-noperm-567")
	mgr.registerPluginToken(pendingGrantPlugin, "tok-pending-567")
	mgr.registerPluginToken(allowedPlugin, "tok-allowed-567")
	handler := mgr.buildHostBridgeHandler()

	// 验证 GET /host/v1/capabilities 包含 media.scrape.local.v1
	capReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	capReq.Header.Set(pluginsdk.HeaderPluginToken, "tok-allowed-567")
	capRec := httptest.NewRecorder()
	handler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities 预期 200，实际=%d", capRec.Code)
	}
	var capResp pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &capResp); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	if !capResp.HasFeature(pluginsdk.HostFeatureMediaScrapeLocal) {
		t.Fatalf("capabilities 缺少 %s: %+v", pluginsdk.HostFeatureMediaScrapeLocal, capResp.Features)
	}

	// 验证无权限与待授权均返回 403 auth
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"NoStorageWriteDecl", "tok-noperm-567"},
		{"PendingStorageWriteGrant", "tok-pending-567"},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/media/scrape/local", bytes.NewBufferString(`{"path":"`+targetFile+`"}`))
		req.Header.Set(pluginsdk.HeaderPluginToken, tc.token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: 预期 403，实际=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(pluginsdk.HeaderHostRejectReason); got != pluginsdk.HostRejectReasonAuth {
			t.Fatalf("%s: 预期 reject reason=%q，实际=%q", tc.name, pluginsdk.HostRejectReasonAuth, got)
		}
	}

	// 验证有 storage:write 放行、全字段与 mode 正确透传、以及响应凭据脱敏
	payload := `{
		"path": "` + targetFile + `",
		"type": "tv",
		"type_name": "电视剧",
		"media_source": "themoviedb",
		"media_id": "12345",
		"tmdb_id": 12345,
		"douban_id": "345678",
		"bangumi_id": 40001,
		"episode_group": "grp-abc",
		"title": "示例剧",
		"year": "2025",
		"season": 0,
		"episode": 0,
		"mode": "FORCE_ALL"
	}`
	reqOK := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/media/scrape/local", bytes.NewBufferString(payload))
	reqOK.Header.Set(pluginsdk.HeaderPluginToken, "tok-allowed-567")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("合法请求预期 200，实际=%d body=%s", recOK.Code, recOK.Body.String())
	}
	if captured.PluginID != "LibraryScraper" {
		t.Fatalf("PluginID 透传不符: %q", captured.PluginID)
	}
	if !slices.Contains(captured.AllowedRoots, mediaRoot) {
		t.Fatalf("AllowedRoots 应包含 %q，实际=%v", mediaRoot, captured.AllowedRoots)
	}
	if captured.Request.Path != targetFile ||
		captured.Request.Type != "tv" ||
		captured.Request.TypeName != "电视剧" ||
		captured.Request.MediaSource != "themoviedb" ||
		captured.Request.MediaID != "12345" ||
		captured.Request.TMDBID != 12345 ||
		captured.Request.DoubanID != "345678" ||
		captured.Request.BangumiID != 40001 ||
		captured.Request.EpisodeGroup != "grp-abc" ||
		captured.Request.Title != "示例剧" ||
		captured.Request.Year != "2025" ||
		captured.Request.Season == nil || *captured.Request.Season != 0 ||
		captured.Request.Episode == nil || *captured.Request.Episode != 0 ||
		captured.Request.Mode != pluginsdk.LocalScrapeModeForceAll {
		t.Fatalf("字段透传不符: %+v", captured.Request)
	}
	if strings.Contains(recOK.Body.String(), "leak-secret-567") {
		t.Fatalf("响应必须脱敏敏感凭据，实际=%s", recOK.Body.String())
	}
}

func TestIssue567_MediaScrapeBridgePathGuardsAndValidation(t *testing.T) {
	cfgDir := t.TempDir()
	mediaRoot, err := os.MkdirTemp("", "mp-host567-guard-lib-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaRoot)
	if realRoot, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = realRoot
	}
	dlOnlyRoot, err := os.MkdirTemp("", "mp-host567-guard-dl-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dlOnlyRoot)
	outsideRoot, err := os.MkdirTemp("", "mp-host567-guard-outside-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(outsideRoot)

	outsideFile := filepath.Join(outsideRoot, "secret.mkv")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	dlFile := filepath.Join(dlOnlyRoot, "download.mkv")
	if err := os.WriteFile(dlFile, []byte("dl"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(mediaRoot, "escape.mkv")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}
	cfgSecretFile := filepath.Join(cfgDir, "user.db")
	if err := os.WriteFile(cfgSecretFile, []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}

	called := false
	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(cfgDir, "plugins"),
		ConfigDir:   cfgDir,
		CoreVersion: "v1.0.17",
	}, Capabilities{
		Directories: issue567StubDirGateway{
			dirs: []pluginsdk.DirectoryMapping{
				{Name: "Lib", Storage: "local", LibraryStorage: "local", LibraryPath: mediaRoot},
				{Name: "ReadOnlyDL", Storage: "local", DownloadPath: dlOnlyRoot},
			},
		},
		MediaScrape: issue567StubScrapeGateway{
			fn: func(_ context.Context, _ LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error) {
				called = true
				return nil, errors.New("should not be reached")
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{ID: "LibraryScraper", Permissions: []string{pluginsdk.PermStorageWrite}},
		grants:   &PluginGrantRecord{PluginID: "LibraryScraper", Granted: []string{pluginsdk.PermStorageWrite}},
	}
	mgr.registerPluginToken(mp, "tok-guard-567")
	handler := mgr.buildHostBridgeHandler()

	sendRaw := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://plugin-host/host/v1/media/scrape/local", bytes.NewBufferString(body))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-guard-567")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name         string
		method       string
		body         string
		wantCode     int
		wantRejectBy string
	}{
		{
			name:     "MethodNotAllowed",
			method:   http.MethodGet,
			body:     "",
			wantCode: http.StatusMethodNotAllowed,
		},
		{
			name:     "EmptyPath",
			method:   http.MethodPost,
			body:     `{"path":""}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "RelativePath",
			method:   http.MethodPost,
			body:     `{"path":"movies/demo.mkv"}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "InvalidMode",
			method:   http.MethodPost,
			body:     `{"path":"` + mediaRoot + `","mode":"bad_mode"}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "NegativeSeason",
			method:   http.MethodPost,
			body:     `{"path":"` + mediaRoot + `","season":-1}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "NegativeEpisode",
			method:   http.MethodPost,
			body:     `{"path":"` + mediaRoot + `","episode":-2}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "TrailingJSONObject",
			method:   http.MethodPost,
			body:     `{"path":"` + mediaRoot + `"}{"extra":1}`,
			wantCode: http.StatusBadRequest,
		},
		{
			name:         "DotDotTraversal",
			method:       http.MethodPost,
			body:         `{"path":"` + mediaRoot + `/../outside.mkv"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "RootPath",
			method:       http.MethodPost,
			body:         `{"path":"/"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "SensitiveSystemPath",
			method:       http.MethodPost,
			body:         `{"path":"/etc/passwd"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "HostConfigDirPath",
			method:       http.MethodPost,
			body:         `{"path":"` + cfgSecretFile + `"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "OutsideExistingFile",
			method:       http.MethodPost,
			body:         `{"path":"` + outsideFile + `"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "OutsideMissingFileNo404Probe",
			method:       http.MethodPost,
			body:         `{"path":"` + filepath.Join(outsideRoot, "does-not-exist.mkv") + `"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "ReadOnlyDownloadPathNotWritableForScrape",
			method:       http.MethodPost,
			body:         `{"path":"` + dlFile + `"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:         "SymlinkEscapeOutsideRoot",
			method:       http.MethodPost,
			body:         `{"path":"` + escapeLink + `"}`,
			wantCode:     http.StatusForbidden,
			wantRejectBy: pluginsdk.HostRejectReasonPolicy,
		},
		{
			name:     "MissingPathInsideAllowedRoot",
			method:   http.MethodPost,
			body:     `{"path":"` + filepath.Join(mediaRoot, "missing.mkv") + `"}`,
			wantCode: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := sendRaw(tc.method, tc.body)
			if rec.Code != tc.wantCode {
				t.Fatalf("%s: 预期 HTTP %d，实际=%d body=%s", tc.name, tc.wantCode, rec.Code, rec.Body.String())
			}
			if tc.wantRejectBy != "" {
				if got := rec.Header().Get(pluginsdk.HeaderHostRejectReason); got != tc.wantRejectBy {
					t.Fatalf("%s: 预期 reject reason=%q，实际=%q", tc.name, tc.wantRejectBy, got)
				}
			}
		})
	}
	if called {
		t.Fatal("被安全守卫或参数校验拦截的请求绝不应触达 MediaScrapeGateway")
	}

	// 验证未配置任何有效媒体库/STRM 根时 fail-closed 返回 403 policy
	emptyMgr, err := NewManager(Config{PluginsDir: filepath.Join(cfgDir, "plugins2"), ConfigDir: cfgDir}, Capabilities{
		Directories: issue567StubDirGateway{dirs: nil},
		MediaScrape: issue567StubScrapeGateway{fn: func(_ context.Context, _ LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error) {
			return &pluginsdk.LocalMediaScrapeResponse{Success: true}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer emptyMgr.Shutdown(context.Background())
	emptyMgr.registerPluginToken(mp, "tok-empty-567")
	emptyHandler := emptyMgr.buildHostBridgeHandler()
	reqFailClosed := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/media/scrape/local", bytes.NewBufferString(`{"path":"`+outsideFile+`"}`))
	reqFailClosed.Header.Set(pluginsdk.HeaderPluginToken, "tok-empty-567")
	recFailClosed := httptest.NewRecorder()
	emptyHandler.ServeHTTP(recFailClosed, reqFailClosed)
	if recFailClosed.Code != http.StatusForbidden || recFailClosed.Header().Get(pluginsdk.HeaderHostRejectReason) != pluginsdk.HostRejectReasonPolicy {
		t.Fatalf("无受控根时必须 fail-closed 返回 403 policy，实际=%d hdr=%q body=%s",
			recFailClosed.Code, recFailClosed.Header().Get(pluginsdk.HeaderHostRejectReason), recFailClosed.Body.String())
	}
}

func TestIssue582_MediaScrapeBridgeTVDirectoryPassthrough(t *testing.T) {
	cfgDir := t.TempDir()
	mediaRoot, err := os.MkdirTemp("", "mp-host582-dir-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaRoot)
	if realRoot, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = realRoot
	}
	seasonDir := filepath.Join(mediaRoot, "DemoShow (2025)", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seasonDir, "DemoShow.S01E01-E02.mkv"), []byte("vid"), 0o644); err != nil {
		t.Fatal(err)
	}

	var captured LocalMediaScrapeExecRequest
	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(cfgDir, "plugins"),
		ConfigDir:   cfgDir,
		CoreVersion: "v1.0.17",
	}, Capabilities{
		Directories: issue567StubDirGateway{
			dirs: []pluginsdk.DirectoryMapping{
				{Name: "TV", Storage: "local", LibraryStorage: "local", LibraryPath: mediaRoot},
			},
		},
		MediaScrape: issue567StubScrapeGateway{
			fn: func(_ context.Context, req LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error) {
				captured = req
				return &pluginsdk.LocalMediaScrapeResponse{
					Success:      true,
					Path:         req.Request.Path,
					Mode:         req.Request.Mode,
					WrittenFiles: []string{filepath.Join(seasonDir, "DemoShow.S01E01-E02.nfo")},
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{ID: "LibraryScraper", Permissions: []string{pluginsdk.PermStorageWrite}},
		grants:   &PluginGrantRecord{PluginID: "LibraryScraper", Granted: []string{pluginsdk.PermStorageWrite}},
	}
	mgr.registerPluginToken(mp, "tok-dir-582")
	handler := mgr.buildHostBridgeHandler()

	body := `{
		"path": "` + seasonDir + `",
		"type": "tv",
		"tmdbid": 582001,
		"season": 1,
		"episode_group": "grp-582",
		"mode": "force_all"
	}`
	req := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/media/scrape/local", bytes.NewBufferString(body))
	req.Header.Set(pluginsdk.HeaderPluginToken, "tok-dir-582")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("季目录刮削桥接请求预期 200，实际=%d body=%s", rec.Code, rec.Body.String())
	}
	if captured.Request.Path != seasonDir || captured.Request.Season == nil || *captured.Request.Season != 1 ||
		captured.Request.Episode != nil || captured.Request.EpisodeGroup != "grp-582" ||
		captured.Request.Mode != pluginsdk.LocalScrapeModeForceAll {
		t.Fatalf("季目录请求透传不符: %+v", captured.Request)
	}
}
