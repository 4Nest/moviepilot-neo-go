package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// stubRefreshStore 用于确定性测试客户端失配、竞态注销与不支持单库刷新的场景。
type stubRefreshStore struct {
	names         []string
	getClientFn   func(name string) (mediaserver.ServerClient, error)
	scheduleErrFn func(name string) error
}

func (s *stubRefreshStore) ListNames() []string {
	out := make([]string, len(s.names))
	copy(out, s.names)
	return out
}

func (s *stubRefreshStore) GetClient(name string) (mediaserver.ServerClient, error) {
	if s.getClientFn != nil {
		return s.getClientFn(name)
	}
	return nil, mediaserver.ErrServerNotFound
}

func (s *stubRefreshStore) ScheduleRefresh(_ context.Context, serverName string, _ string, _ domain.MediaType) error {
	if s.scheduleErrFn != nil {
		return s.scheduleErrFn(serverName)
	}
	return nil
}

// rootOnlyMediaClient 仅实现 mediaserver.ServerClient，不实现 mediaserver.MediaLibraryRefresher。
type rootOnlyMediaClient struct {
	cfg       mediaserver.ServerConfig
	rootCalls atomic.Int32
}

func (c *rootOnlyMediaClient) Config() mediaserver.ServerConfig                  { return c.cfg }
func (c *rootOnlyMediaClient) TestConnection(context.Context) error              { return nil }
func (c *rootOnlyMediaClient) GetLibraries(context.Context) ([]mediaserver.Library, error) { return nil, nil }
func (c *rootOnlyMediaClient) GetItemMeta(context.Context, string) (*domain.MediaServerItemMeta, error) {
	return nil, nil
}
func (c *rootOnlyMediaClient) GetNextEpisodes(context.Context, string, int) ([]domain.MediaServerItemMeta, error) {
	return nil, nil
}
func (c *rootOnlyMediaClient) ListUsers(context.Context) ([]domain.MediaServerUser, error) {
	return nil, nil
}
func (c *rootOnlyMediaClient) RefreshByPaths(context.Context, []string) error { return nil }
func (c *rootOnlyMediaClient) RefreshRoot(context.Context) error {
	c.rootCalls.Add(1)
	return nil
}

func TestIssue611_RefreshModeLibraryWithLibraryIDAndRootCompat(t *testing.T) {
	ctx := context.Background()

	var (
		embyLibHits        atomic.Int32
		embyEscapedLibHits atomic.Int32
		embyRootHits       atomic.Int32
		jfLibHits          atomic.Int32
		jfEscapedLibHits   atomic.Int32
		jfRootHits         atomic.Int32
		plexLibHits        atomic.Int32
		plexEscapedLibHits atomic.Int32
		plexRootHits       atomic.Int32
	)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/12345/Refresh":
			embyLibHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/emby/Items/lib%20123/Refresh" && r.URL.Path == "/emby/Items/lib 123/Refresh":
			embyEscapedLibHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/no-such-lib/Refresh":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Library/Refresh":
			embyRootHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Items/jf-lib-01/Refresh":
			jfLibHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/Items/lib%20123/Refresh" && r.URL.Path == "/Items/lib 123/Refresh":
			jfEscapedLibHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/Library/Refresh":
			jfRootHits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer jfSrv.Close()

	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/3/refresh":
			plexLibHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/library/sections/lib%20123/refresh" && r.URL.Path == "/library/sections/lib 123/refresh":
			plexEscapedLibHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/all/refresh":
			plexRootHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexSrv.Close()

	mgr := mediaserver.NewManager(time.Second, nil)
	if _, err := mgr.Register(mediaserver.ServerConfig{
		Name: "Emby-A", Type: mediaserver.ServerTypeEmby, Host: embySrv.URL, APIKey: "demo-k1", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(mediaserver.ServerConfig{
		Name: "Jellyfin-A", Type: mediaserver.ServerTypeJellyfin, Host: jfSrv.URL, APIKey: "demo-k2", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Register(mediaserver.ServerConfig{
		Name: "Plex-A", Type: mediaserver.ServerTypePlex, Host: plexSrv.URL, APIKey: "demo-k3", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	adapter := &pluginMediaServerRefreshAdapter{ms: mgr}

	// 1. mode=library + 合法 library_id：Emby / Jellyfin / Plex 分别命中各自单库端点，绝不触发 RefreshRoot
	res, err := adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server:    "Emby-A",
		Mode:      pluginsdk.RefreshModeLibrary,
		LibraryID: " 12345 ",
	})
	if err != nil || res == nil || !res.Success || res.Server != "Emby-A" {
		t.Fatalf("Emby 单库刷新失败: res=%+v err=%v", res, err)
	}
	if embyLibHits.Load() != 1 || embyRootHits.Load() != 0 {
		t.Fatalf("Emby 应仅调用单库刷新 1 次且不调用 RefreshRoot: lib=%d root=%d", embyLibHits.Load(), embyRootHits.Load())
	}

	res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server:    "Jellyfin-A",
		Mode:      pluginsdk.RefreshModeLibrary,
		LibraryID: "jf-lib-01",
	})
	if err != nil || res == nil || !res.Success || res.Server != "Jellyfin-A" {
		t.Fatalf("Jellyfin 单库刷新失败: res=%+v err=%v", res, err)
	}
	if jfLibHits.Load() != 1 || jfRootHits.Load() != 0 {
		t.Fatalf("Jellyfin 应仅调用单库刷新 1 次且不调用 RefreshRoot: lib=%d root=%d", jfLibHits.Load(), jfRootHits.Load())
	}

	res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server:    "Plex-A",
		Mode:      pluginsdk.RefreshModeLibrary,
		LibraryID: "3",
	})
	if err != nil || res == nil || !res.Success || res.Server != "Plex-A" {
		t.Fatalf("Plex 单库刷新失败: res=%+v err=%v", res, err)
	}
	if plexLibHits.Load() != 1 || plexRootHits.Load() != 0 {
		t.Fatalf("Plex 应仅调用 section 刷新 1 次且不调用 RefreshRoot: lib=%d root=%d", plexLibHits.Load(), plexRootHits.Load())
	}

	// 1b. 含需 URL 转义字符的 library_id（如 "lib 123"）：adapter -> 客户端仅单次正确编码，不被双重校验误拒
	for _, srvName := range []string{"Emby-A", "Jellyfin-A", "Plex-A"} {
		res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
			Server:    srvName,
			Mode:      pluginsdk.RefreshModeLibrary,
			LibraryID: " lib 123 ",
		})
		if err != nil || res == nil || !res.Success || !strings.Contains(res.Message, "lib 123") {
			t.Fatalf("%s 含空格 library_id 应单次编码成功且 Message 保留原值: res=%+v err=%v", srvName, res, err)
		}
	}
	if embyEscapedLibHits.Load() != 1 || jfEscapedLibHits.Load() != 1 || plexEscapedLibHits.Load() != 1 {
		t.Fatalf("含空格 library_id 应在各端单次编码命中: emby=%d jf=%d plex=%d",
			embyEscapedLibHits.Load(), jfEscapedLibHits.Load(), plexEscapedLibHits.Load())
	}
	if embyRootHits.Load() != 0 || jfRootHits.Load() != 0 || plexRootHits.Load() != 0 {
		t.Fatalf("含空格 library_id 绝不应触发 RefreshRoot: emby=%d jf=%d plex=%d",
			embyRootHits.Load(), jfRootHits.Load(), plexRootHits.Load())
	}

	// 2. 非法 library_id 必须拒绝，且不触发任何上游请求
	badIDs := []string{
		"../Library/Refresh",
		"123/456",
		`123\456`,
		"123?Recursive=false",
		"123#frag",
		"123\r\n",
		"123\x00",
		"\t",
		"\n",
	}
	for _, bad := range badIDs {
		res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
			Server:    "Emby-A",
			Mode:      pluginsdk.RefreshModeLibrary,
			LibraryID: bad,
		})
		if err == nil || res != nil {
			t.Fatalf("非法 library_id=%q 应返回错误，实际 res=%+v err=%v", bad, res, err)
		}
	}
	if embyRootHits.Load() != 0 {
		t.Fatalf("非法 library_id 绝不应触发 RefreshRoot，实际=%d", embyRootHits.Load())
	}

	// 3. 上游单库刷新报错（404）必须透传，绝不降级 RefreshRoot
	res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server:    "Emby-A",
		Mode:      pluginsdk.RefreshModeLibrary,
		LibraryID: "no-such-lib",
	})
	if err == nil || res != nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("上游单库 404 应透传明确错误，实际 res=%+v err=%v", res, err)
	}
	if embyRootHits.Load() != 0 {
		t.Fatalf("上游单库报错绝不应降级 RefreshRoot，实际=%d", embyRootHits.Load())
	}

	// 4. mode=library 不传 library_id（空串或纯空格）保持向后兼容走 RefreshRoot
	res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server: "Emby-A",
		Mode:   pluginsdk.RefreshModeLibrary,
	})
	if err != nil || res == nil || !res.Success {
		t.Fatalf("空 library_id 应兼容走 RefreshRoot，实际 res=%+v err=%v", res, err)
	}
	res, err = adapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server:    "Plex-A",
		Mode:      pluginsdk.RefreshModeLibrary,
		LibraryID: "   ",
	})
	if err != nil || res == nil || !res.Success {
		t.Fatalf("纯空格 library_id 应兼容走 RefreshRoot，实际 res=%+v err=%v", res, err)
	}
	if embyRootHits.Load() != 1 || plexRootHits.Load() != 1 {
		t.Fatalf("空 library_id 应触发 RefreshRoot 各 1 次: embyRoot=%d plexRoot=%d", embyRootHits.Load(), plexRootHits.Load())
	}
}

func TestIssue611_DistinguishMissingSpecifiedServerVsNoEnabledServers(t *testing.T) {
	ctx := context.Background()

	// 场景 A：宿主已有可用媒体服，但显式传不存在的 server
	mgrWithOne := mediaserver.NewManager(time.Second, nil)
	if _, err := mgrWithOne.Register(mediaserver.ServerConfig{
		Name: "Emby-A", Type: mediaserver.ServerTypeEmby, Host: "http://127.0.0.1:8096", APIKey: "demo-key", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	adapterWithOne := &pluginMediaServerRefreshAdapter{ms: mgrWithOne}

	for _, req := range []pluginsdk.MediaServerRefreshRequest{
		{Server: "Missing-Srv", Mode: pluginsdk.RefreshModeLibrary},
		{Server: "Missing-Srv", Mode: pluginsdk.RefreshModeByPath, Path: "/media/movies/demo.mkv"},
	} {
		res, err := adapterWithOne.Refresh(ctx, req)
		if err == nil || res != nil {
			t.Fatalf("mode=%s 指定不存在 server 应返回错误，实际 res=%+v err=%v", req.Mode, res, err)
		}
		if !strings.Contains(err.Error(), "未找到指定媒体服务器") || !strings.Contains(err.Error(), "Missing-Srv") {
			t.Fatalf("mode=%s 错误文案应明确指明未找到指定服务器 Missing-Srv，实际: %v", req.Mode, err)
		}
		if strings.Contains(err.Error(), "当前没有已启用的媒体服务器") {
			t.Fatalf("mode=%s 指定不存在 server 时不应误报无已启用媒体服务器: %v", req.Mode, err)
		}
	}

	// 场景 B：宿主没有任何已启用媒体服
	emptyMgr := mediaserver.NewManager(time.Second, nil)
	emptyAdapter := &pluginMediaServerRefreshAdapter{ms: emptyMgr}

	// B1. 未指定 server -> 返回“当前没有已启用的媒体服务器”
	for _, req := range []pluginsdk.MediaServerRefreshRequest{
		{Mode: pluginsdk.RefreshModeLibrary},
		{Mode: pluginsdk.RefreshModeByPath, Path: "/media/movies/demo.mkv"},
	} {
		res, err := emptyAdapter.Refresh(ctx, req)
		if err == nil || res != nil {
			t.Fatalf("mode=%s 无已启用服务器应返回错误，实际 res=%+v err=%v", req.Mode, res, err)
		}
		if err.Error() != "当前没有已启用的媒体服务器" {
			t.Fatalf("mode=%s 未指定 server 且无启用服务器应返回约定文案，实际: %v", req.Mode, err)
		}
	}

	// B2. 显式指定 server -> 仍区分返回“未找到指定媒体服务器”
	for _, req := range []pluginsdk.MediaServerRefreshRequest{
		{Server: "NonExistent", Mode: pluginsdk.RefreshModeLibrary},
		{Server: "NonExistent", Mode: pluginsdk.RefreshModeByPath, Path: "/media/movies/demo.mkv"},
	} {
		res, err := emptyAdapter.Refresh(ctx, req)
		if err == nil || res != nil {
			t.Fatalf("mode=%s 显式指定不存在 server 应返回错误，实际 res=%+v err=%v", req.Mode, res, err)
		}
		if !strings.Contains(err.Error(), "未找到指定媒体服务器") || !strings.Contains(err.Error(), "NonExistent") {
			t.Fatalf("mode=%s 显式指定不存在 server 应返回区分化错误，实际: %v", req.Mode, err)
		}
	}
}

func TestIssue611_NoSilentSuccessOnClientMismatchOrUnsupportedClient(t *testing.T) {
	ctx := context.Background()

	// 1. ListNames 返回名称但 GetClient 返回错误 -> 不得返回 Success: true
	errStore := &stubRefreshStore{
		names: []string{"Ghost-A"},
		getClientFn: func(string) (mediaserver.ServerClient, error) {
			return nil, mediaserver.ErrServerNotFound
		},
	}
	res, err := (&pluginMediaServerRefreshAdapter{store: errStore}).Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Mode: pluginsdk.RefreshModeLibrary,
	})
	if err == nil || res != nil {
		t.Fatalf("GetClient 返回错误时绝不应静默返回成功: res=%+v err=%v", res, err)
	}
	if !errors.Is(err, mediaserver.ErrServerNotFound) {
		t.Fatalf("应保留底层 ErrServerNotFound 错误，实际: %v", err)
	}

	// 2. ListNames 返回名称但 GetClient 返回 (nil, nil) -> 不得返回 Success: true
	nilCliStore := &stubRefreshStore{
		names: []string{"Nil-A"},
		getClientFn: func(string) (mediaserver.ServerClient, error) {
			return nil, nil
		},
	}
	res, err = (&pluginMediaServerRefreshAdapter{store: nilCliStore}).Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Mode: pluginsdk.RefreshModeLibrary,
	})
	if err == nil || res != nil {
		t.Fatalf("GetClient 返回 nil 客户端时绝不应静默返回成功: res=%+v err=%v", res, err)
	}

	// 3. 显式指定 server，resolveTargetServers 阶段命中但循环阶段 GetClient 失败（模拟并发移除）-> 不得返回 Success: true
	var raceCalls atomic.Int32
	rootOnly := &rootOnlyMediaClient{cfg: mediaserver.ServerConfig{Name: "Race-A", Type: "custom"}}
	raceStore := &stubRefreshStore{
		names: []string{"Race-A"},
		getClientFn: func(name string) (mediaserver.ServerClient, error) {
			if name == "Race-A" && raceCalls.Add(1) == 1 {
				return rootOnly, nil
			}
			return nil, mediaserver.ErrServerNotFound
		},
	}
	res, err = (&pluginMediaServerRefreshAdapter{store: raceStore}).Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server: "Race-A",
		Mode:   pluginsdk.RefreshModeLibrary,
	})
	if err == nil || res != nil {
		t.Fatalf("显式指定 server 竞态失配时绝不应返回成功: res=%+v err=%v", res, err)
	}
	if rootOnly.rootCalls.Load() != 0 {
		t.Fatalf("竞态失配时不应调用 RefreshRoot，实际=%d", rootOnly.rootCalls.Load())
	}

	// 4. 客户端不支持 MediaLibraryRefresher：传 library_id 返回明确错误且绝不降级 RefreshRoot；不传 library_id 仍兼容 RefreshRoot
	unsupportedClient := &rootOnlyMediaClient{cfg: mediaserver.ServerConfig{Name: "Custom-A", Type: "custom"}}
	unsupportedStore := &stubRefreshStore{
		names: []string{"Custom-A"},
		getClientFn: func(name string) (mediaserver.ServerClient, error) {
			if name == "Custom-A" {
				return unsupportedClient, nil
			}
			return nil, mediaserver.ErrServerNotFound
		},
	}
	unsupportedAdapter := &pluginMediaServerRefreshAdapter{store: unsupportedStore}

	res, err = unsupportedAdapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server:    "Custom-A",
		Mode:      pluginsdk.RefreshModeLibrary,
		LibraryID: "lib-42",
	})
	if err == nil || res != nil || !strings.Contains(err.Error(), "不支持") {
		t.Fatalf("不支持按库刷新的客户端传 library_id 应返回明确错误，实际 res=%+v err=%v", res, err)
	}
	if unsupportedClient.rootCalls.Load() != 0 {
		t.Fatalf("不支持按库刷新的客户端绝不应静默降级调用 RefreshRoot，实际=%d", unsupportedClient.rootCalls.Load())
	}

	res, err = unsupportedAdapter.Refresh(ctx, pluginsdk.MediaServerRefreshRequest{
		Server: "Custom-A",
		Mode:   pluginsdk.RefreshModeLibrary,
	})
	if err != nil || res == nil || !res.Success || unsupportedClient.rootCalls.Load() != 1 {
		t.Fatalf("不传 library_id 时应兼容调用 RefreshRoot: res=%+v err=%v rootCalls=%d", res, err, unsupportedClient.rootCalls.Load())
	}
}
