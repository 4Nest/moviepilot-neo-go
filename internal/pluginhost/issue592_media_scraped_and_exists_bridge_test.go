package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue592MockMediaPresenceGW struct {
	lastReq pluginsdk.MediaExistsRequest
	resp    *pluginsdk.MediaExistsResponse
	err     error
}

func (g *issue592MockMediaPresenceGW) CheckMediaExists(_ context.Context, req pluginsdk.MediaExistsRequest) (*pluginsdk.MediaExistsResponse, error) {
	g.lastReq = req
	return g.resp, g.err
}

func newTestIssue592Manager(t *testing.T, caps Capabilities) *Manager {
	t.Helper()
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		CoreVersion: "v1.0.16",
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	return mgr
}

func TestIssue592_CapabilitiesAdvertisement(t *testing.T) {
	bareMgr := newTestIssue592Manager(t, Capabilities{})
	bareFeatures := bareMgr.HostFeatures()
	if !slices.Contains(bareFeatures, pluginsdk.HostFeatureEventMediaScrapedDetails) {
		t.Fatalf("基础 HostFeatures 应宣告 %q: %v", pluginsdk.HostFeatureEventMediaScrapedDetails, bareFeatures)
	}
	if slices.Contains(bareFeatures, pluginsdk.HostFeatureMediaExistsLibraries) {
		t.Fatalf("未装配 MediaPresence 时不应宣告 %q: %v", pluginsdk.HostFeatureMediaExistsLibraries, bareFeatures)
	}

	gw := &issue592MockMediaPresenceGW{}
	fullMgr := newTestIssue592Manager(t, Capabilities{
		MediaPresence: gw,
	})
	fullFeatures := fullMgr.HostFeatures()
	if !slices.Contains(fullFeatures, pluginsdk.HostFeatureEventMediaScrapedDetails) {
		t.Fatalf("装配后 HostFeatures 缺少 %q: %v", pluginsdk.HostFeatureEventMediaScrapedDetails, fullFeatures)
	}
	if !slices.Contains(fullFeatures, pluginsdk.HostFeatureMediaExistsLibraries) {
		t.Fatalf("装配 MediaPresence 后 HostFeatures 缺少 %q: %v", pluginsdk.HostFeatureMediaExistsLibraries, fullFeatures)
	}
}

func TestIssue592_MediaScrapedEventSanitizationAndBackwardsCompat(t *testing.T) {
	ctx := context.Background()
	bus := eventbus.New(16)
	defer bus.Close()

	mgr := newTestIssue592Manager(t, Capabilities{})
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	receivedCh := make(chan pluginsdk.PluginEvent, 4)
	const pluginToken = "issue592-event-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-MP-Plugin-Token") != pluginToken {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var pev pluginsdk.PluginEvent
		if err := json.Unmarshal(body, &pev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		receivedCh <- pev
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "Issue592EventObserver",
			Name:    "Issue592 Event Observer",
			Version: "1.0.0",
			Events:  []string{pluginsdk.EventMediaScraped},
		},
		state:   StateRunning,
		enabled: true,
		runtime: newStubHTTPPluginRuntime(srv, pluginToken),
	}
	evCh, evCancel, evDone := mgr.startPluginEventWorker(mp)
	mp.eventCh = evCh
	mp.eventCancel = evCancel
	mp.eventDone = evDone
	defer func() {
		evCancel()
		<-evDone
	}()
	mgr.mu.Lock()
	mgr.plugins[mp.manifest.ID] = mp
	mgr.mu.Unlock()

	// 1. 含绝对路径、Windows 路径、敏感文件、凭据与恶意 items 额外字段 -> 必须严格脱敏
	bus.Publish(ctx, domain.EventMediaScraped, map[string]any{
		"target_path": "/media/tv/Frieren/Season 01/Frieren - S01E00.mkv",
		"title":       "葬送的芙莉莲",
		"year":        "2023",
		"media_type":  string(domain.MediaTypeTV),
		"tmdb_id":     209867,
		"season":      0,
		"episode":     0,
		"generated_files": []string{
			"/media/tv/Frieren/tvshow.nfo",
			`C:\media\tv\Frieren\poster.jpg`,
			"/media/tv/Frieren/tvshow.nfo", // 重复去重
			"/etc/passwd",
			"/srv/mp/app.env",
			"/root/.ssh/id_rsa",
			"https://internal.emby:8096/poster.jpg?api_key=secret-key-592",
		},
		"items": []map[string]any{
			{
				"media_source": "tmdb",
				"media_id":     "209867",
				"tmdb_id":      209867,
				"title":        "葬送的芙莉莲",
				"year":         "2023",
				"media_type":   "电视剧",
				"path":         "/secret/host/path/Frieren",
				"api_key":      "super-secret-592",
				"url":          "http://192.168.1.99:8096",
			},
		},
	})

	// 2. 单条刮削未显式提供 items -> 自动按顶层身份生成单元素脱敏 items，且兼容旧字段
	bus.Publish(ctx, domain.EventMediaScraped, map[string]any{
		"target_path":  "/media/movies/Dune (2024)/Dune.mkv",
		"title":        "沙丘2",
		"year":         "2024",
		"media_type":   string(domain.MediaTypeMovie),
		"douban_id":    "35295960",
		"tmdb_id":      693134,
		"media_source": "douban",
		"media_id":     "35295960",
		"generated_files": []string{
			"/media/movies/Dune (2024)/movie.nfo",
			"/media/movies/Dune (2024)/fanart.jpg",
		},
	})
	bus.WaitIdle(ctx)

	recvEvent := func() pluginsdk.PluginEvent {
		t.Helper()
		select {
		case ev := <-receivedCh:
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("等待插件接收 media.scraped 事件超时")
			return pluginsdk.PluginEvent{}
		}
	}

	ev1 := recvEvent()
	raw1, _ := json.Marshal(ev1.Payload)
	raw1Str := string(raw1)
	var dto1 pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(raw1, &dto1); err != nil {
		t.Fatalf("反序列化 ev1 失败: %v", err)
	}
	if dto1.TargetPath != "/media/tv/Frieren/Season 01/Frieren - S01E00.mkv" ||
		dto1.TMDBID != 209867 ||
		dto1.MediaSource != "tmdb" ||
		dto1.MediaID != "209867" ||
		dto1.Season == nil || *dto1.Season != 0 ||
		dto1.Episode == nil || *dto1.Episode != 0 {
		t.Fatalf("ev1 旧字段/身份字段异常: %+v", dto1)
	}
	if !slices.Equal(dto1.GeneratedFiles, []string{"tvshow.nfo", "poster.jpg"}) {
		t.Fatalf("ev1 generated_files 应仅保留脱敏 basename，实际=%v", dto1.GeneratedFiles)
	}
	if len(dto1.Items) != 1 || dto1.Items[0].MediaSource != "tmdb" || dto1.Items[0].MediaID != "209867" || dto1.Items[0].Title != "葬送的芙莉莲" {
		t.Fatalf("ev1 items 异常: %+v", dto1.Items)
	}
	for _, leak := range []string{"/secret/host/path", "super-secret-592", "192.168.1.99", "secret-key-592", "passwd", "app.env", "id_rsa", `C:\`} {
		if strings.Contains(raw1Str, leak) {
			t.Fatalf("ev1 泄露敏感内容 %q: %s", leak, raw1Str)
		}
	}

	ev2 := recvEvent()
	raw2, _ := json.Marshal(ev2.Payload)
	var dto2 pluginsdk.MediaScrapedEventData
	if err := json.Unmarshal(raw2, &dto2); err != nil {
		t.Fatalf("反序列化 ev2 失败: %v", err)
	}
	if dto2.MediaSource != "douban" || dto2.MediaID != "35295960" || dto2.TMDBID != 693134 {
		t.Fatalf("ev2 非 TMDB 主身份投影异常: %+v", dto2)
	}
	if !slices.Equal(dto2.GeneratedFiles, []string{"movie.nfo", "fanart.jpg"}) {
		t.Fatalf("ev2 generated_files 异常: %v", dto2.GeneratedFiles)
	}
	if len(dto2.Items) != 1 || dto2.Items[0].MediaSource != "douban" || dto2.Items[0].MediaID != "35295960" || dto2.Items[0].TMDBID != 693134 {
		t.Fatalf("ev2 自动回填单元素 items 异常: %+v", dto2.Items)
	}
}

func TestIssue592_MediaExistsBridgeAuthAndSanitization(t *testing.T) {
	ctx := context.Background()
	gw := &issue592MockMediaPresenceGW{}

	mgr := newTestIssue592Manager(t, Capabilities{
		MediaPresence: gw,
	})

	const (
		tokenAllowed = "tok-592-allowed"
		tokenDenied  = "tok-592-denied"
	)
	mpAllowed := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "p_allowed",
			Name:        "Allowed",
			Version:     "1.0.0",
			Binary:      "allowed",
			Permissions: []string{pluginsdk.PermMediaServerRead},
		},
		grants: &PluginGrantRecord{
			PluginID: "p_allowed",
			Version:  "1.0.0",
			Granted:  []string{pluginsdk.PermMediaServerRead},
		},
	}
	mpDenied := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "p_denied",
			Name:        "Denied",
			Version:     "1.0.0",
			Binary:      "denied",
			Permissions: []string{pluginsdk.PermMetadataRead},
		},
		grants: &PluginGrantRecord{
			PluginID: "p_denied",
			Version:  "1.0.0",
			Granted:  []string{pluginsdk.PermMetadataRead},
		},
	}
	mgr.registerPluginToken(mpAllowed, tokenAllowed)
	mgr.registerPluginToken(mpDenied, tokenDenied)

	// 1. 无 mediaserver:read 权限必须返回 403
	code, _ := doPhase2RawUDS(t, mgr.hostSocketPath, tokenDenied, http.MethodPost, "/host/v1/media/exists", pluginsdk.MediaExistsRequest{
		Type:   "movie",
		TMDBID: 693134,
	})
	if code != http.StatusForbidden {
		t.Fatalf("无 mediaserver:read 权限应返回 403，实际=%d", code)
	}

	// 2. capabilities 端点宣告双能力位
	cli := pluginsdk.NewHostClient(mgr.hostSocketPath, tokenAllowed)
	capResp, err := cli.GetHostCapabilities(ctx)
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !capResp.HasFeature(pluginsdk.HostFeatureEventMediaScrapedDetails) || !capResp.HasFeature(pluginsdk.HostFeatureMediaExistsLibraries) {
		t.Fatalf("capabilities 缺少 #592 能力位: %+v", capResp.Features)
	}

	// 3. 命中响应二次脱敏：过滤非法含路径/URL/内网IP/API Key 的条目与错误文本，保留合法脱敏定位
	gw.resp = &pluginsdk.MediaExistsResponse{
		Exists:      true,
		MovieExists: true,
		QueriedLive: true,
		Locations: []pluginsdk.MediaExistsLocation{
			{ServerID: "jf-secondary", LibraryIDs: []string{"jf-lib-2", "../evil", "/mnt/secret", "jf-lib-1"}},
			{ServerID: "emby-primary", LibraryIDs: []string{"lib-b", "lib-a", "lib-a"}},
			{ServerID: "http://192.168.1.10:8096", LibraryIDs: []string{"leak-lib"}},
			{ServerID: "10.0.0.8", LibraryIDs: []string{"leak-lib-2"}},
		},
		QueryError: "upstream http://192.168.1.50:8096/emby?api_key=secret-emby-999 failed at /etc/passwd",
	}
	hitCode, hitRaw := doPhase2RawUDS(t, mgr.hostSocketPath, tokenAllowed, http.MethodPost, "/host/v1/media/exists", pluginsdk.MediaExistsRequest{
		MediaType:   "movie",
		MediaSource: "tmdb",
		MediaID:     "693134",
	})
	if hitCode != http.StatusOK {
		t.Fatalf("期望 200，实际=%d body=%s", hitCode, string(hitRaw))
	}
	hitBody := string(hitRaw)
	for _, leak := range []string{"192.168.1.10", "192.168.1.50", "10.0.0.8", "secret-emby-999", "/mnt/secret", "/etc/passwd", "../evil", "leak-lib"} {
		if strings.Contains(hitBody, leak) {
			t.Fatalf("/host/v1/media/exists 响应泄露敏感信息 %q: %s", leak, hitBody)
		}
	}
	var hitDTO pluginsdk.MediaExistsResponse
	if err := json.Unmarshal(hitRaw, &hitDTO); err != nil {
		t.Fatalf("unmarshal hitDTO failed: %v", err)
	}
	if !hitDTO.Exists || !hitDTO.MovieExists || hitDTO.ServerID != "emby-primary" ||
		!slices.Equal(hitDTO.LibraryIDs, []string{"lib-a", "lib-b"}) ||
		len(hitDTO.Locations) != 2 ||
		hitDTO.Locations[1].ServerID != "jf-secondary" ||
		!slices.Equal(hitDTO.Locations[1].LibraryIDs, []string{"jf-lib-1", "jf-lib-2"}) {
		t.Fatalf("脱敏规整后的定位结果不符预期: %+v", hitDTO)
	}

	// 4. 未命中返回 exists:false 与空数组 library_ids/locations，不报错
	gw.resp = &pluginsdk.MediaExistsResponse{}
	missCode, missRaw := doPhase2RawUDS(t, mgr.hostSocketPath, tokenAllowed, http.MethodPost, "/host/v1/media/exists", pluginsdk.MediaExistsRequest{
		Type:   "movie",
		TMDBID: 404404,
	})
	if missCode != http.StatusOK {
		t.Fatalf("未命中应返回 200，实际=%d body=%s", missCode, string(missRaw))
	}
	if !strings.Contains(string(missRaw), `"exists":false`) ||
		!strings.Contains(string(missRaw), `"library_ids":[]`) ||
		!strings.Contains(string(missRaw), `"locations":[]`) {
		t.Fatalf("未命中 JSON 契约不符合预期: %s", string(missRaw))
	}
}
