package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubIssue366EventBus struct {
	mu   sync.RWMutex
	subs []domain.EventHandler
}

func (b *stubIssue366EventBus) Publish(ctx context.Context, eventType domain.EventType, payload any) {
	b.mu.RLock()
	handlers := append([]domain.EventHandler(nil), b.subs...)
	b.mu.RUnlock()
	ev := domain.Event{
		ID:        "evt-" + string(eventType),
		Type:      eventType,
		Source:    "test",
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	}
	for _, h := range handlers {
		h(ctx, ev)
	}
}

func (b *stubIssue366EventBus) DispatchChain(_ context.Context, _ domain.EventType, _ any) (*domain.ChainEvent, error) {
	return nil, nil
}

func (b *stubIssue366EventBus) Subscribe(_ domain.EventType, _ domain.EventHandler) func() {
	return func() {}
}

func (b *stubIssue366EventBus) SubscribeAll(handler domain.EventHandler) func() {
	b.mu.Lock()
	b.subs = append(b.subs, handler)
	b.mu.Unlock()
	return func() {}
}

func (b *stubIssue366EventBus) RegisterChain(_ domain.EventType, _ int, _ domain.ChainEventHandler) func() {
	return func() {}
}

type stubHTTPPluginRuntime struct {
	server *httptest.Server
	token  string
	client *http.Client
}

type rewriteHostRoundTripper struct {
	target string
	base   http.RoundTripper
}

func (rt *rewriteHostRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = "http"
	cloned.URL.Host = strings.TrimPrefix(rt.target, "http://")
	return rt.base.RoundTrip(cloned)
}

func newStubHTTPPluginRuntime(srv *httptest.Server, token string) *stubHTTPPluginRuntime {
	return &stubHTTPPluginRuntime{
		server: srv,
		token:  token,
		client: &http.Client{
			Transport: &rewriteHostRoundTripper{
				target: srv.URL,
				base:   srv.Client().Transport,
			},
		},
	}
}

func (s *stubHTTPPluginRuntime) Kind() string               { return "binary" }
func (s *stubHTTPPluginRuntime) PID() int                   { return 4242 }
func (s *stubHTTPPluginRuntime) PGID() int                  { return 4242 }
func (s *stubHTTPPluginRuntime) Client() *http.Client       { return s.client }
func (s *stubHTTPPluginRuntime) Transport() http.RoundTripper { return s.client.Transport }
func (s *stubHTTPPluginRuntime) SocketPath() string         { return "" }
func (s *stubHTTPPluginRuntime) Token() string              { return s.token }
func (s *stubHTTPPluginRuntime) Stop(context.Context, time.Duration, chan error) {}
func (s *stubHTTPPluginRuntime) Kill()                      {}
func (s *stubHTTPPluginRuntime) CloseStdin()                {}

func TestIssue366_EventConversionAndSanitization(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	t.Run("subscribe_matched_sanitizes_and_preserves_fields", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-sub-matched-1",
			Type: domain.EventSubscribeMatched,
			Payload: map[string]any{
				"subscribe_id":  int64(18),
				"title":         "西虹市首富",
				"year":          "2018",
				"media_type":    "电影",
				"tmdb_id":       531593,
				"torrent_title": "Hello.Mr.Billionaire.2018.2160p.WEB-DL.H265",
				"site":          "DemoIndexer",
				// 以下敏感或非标准字段必须被 DTO 白名单严格剥离
				"cookie":   "session=fake-secret-cookie",
				"passkey":  "fake-passkey-12345",
				"token":    "fake-bearer-token",
				"page_url": "https://example.invalid/details.php?id=99&passkey=fake",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(subscribe.matched) 应返回 true")
		}
		if ev.Type != pluginsdk.EventSubscribeMatched || ev.PrimaryKey != "18" {
			t.Fatalf("事件类型或 PrimaryKey 异常: type=%q pk=%q", ev.Type, ev.PrimaryKey)
		}
		raw, err := json.Marshal(ev.Payload)
		if err != nil {
			t.Fatalf("marshal payload 失败: %v", err)
		}
		for _, forbidden := range []string{"cookie", "passkey", "token", "page_url", "fake-secret"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("subscribe.matched 载荷泄露敏感字段 %q: %s", forbidden, string(raw))
			}
		}
		var dto pluginsdk.SubscribeMatchedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatalf("unmarshal SubscribeMatchedEventData 失败: %v", err)
		}
		if dto.SubscribeID != 18 || dto.Title != "西虹市首富" || dto.Year != "2018" ||
			dto.MediaType != "电影" || dto.TMDBID != 531593 || dto.Season != nil ||
			dto.TorrentTitle != "Hello.Mr.Billionaire.2018.2160p.WEB-DL.H265" || dto.Site != "DemoIndexer" {
			t.Fatalf("SubscribeMatchedEventData 字段不匹配: %+v", dto)
		}
	})

	t.Run("subscribe_matched_preserves_tv_season_zero", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-sub-matched-s00",
			Type: domain.EventSubscribeMatched,
			Payload: map[string]any{
				"sub_id":        int64(21),
				"name":          "特别篇示例",
				"type":          "电视剧",
				"tmdbid":        10001,
				"season":        0,
				"original_name": "Special.S00E01.1080p",
				"site_name":     "DemoTVSite",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(subscribe.matched) 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		var dto pluginsdk.SubscribeMatchedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.SubscribeID != 21 || dto.Title != "特别篇示例" || dto.MediaType != "电视剧" ||
			dto.TMDBID != 10001 || dto.Season == nil || *dto.Season != 0 ||
			dto.TorrentTitle != "Special.S00E01.1080p" || dto.Site != "DemoTVSite" {
			t.Fatalf("剧集 S00 订阅命中 DTO 字段不匹配: %+v", dto)
		}
	})

	t.Run("download_added_maps_business_payload_and_never_uses_site_as_downloader", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-dl-added-1",
			Type: domain.EventDownloadAdded,
			Payload: map[string]any{
				"download_hash": "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
				"downloader":    "qb",
				"save_path":     "local:/downloads/movies",
				"title_year":    "西虹市首富 (2018)",
				"torrent_title": "Hello.Mr.Billionaire.2018.2160p.WEB-DL",
				"site_name":     "DemoIndexer",
				"size":          "4.20 GB",
				"size_bytes":    int64(4509715660),
				"subscribe_id":  int64(18),
				"cookie":        "uid=1; pass=fake",
				"passkey":       "fake-passkey",
				"enclosure":     "https://example.invalid/download.php?id=1&passkey=fake",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(download.added) 应返回 true")
		}
		if ev.PrimaryKey != "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2" {
			t.Fatalf("PrimaryKey 应为 download_hash，实际=%q", ev.PrimaryKey)
		}
		raw, _ := json.Marshal(ev.Payload)
		for _, forbidden := range []string{"cookie", "passkey", "enclosure"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("download.added 载荷泄露非白名单/敏感内容 %q: %s", forbidden, string(raw))
			}
		}
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.DownloadHash != "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2" ||
			dto.Downloader != "qb" ||
			dto.SiteName != "DemoIndexer" ||
			dto.Title != "西虹市首富 (2018)" ||
			dto.SavePath != "/downloads/movies" ||
			dto.Size != 4509715660 ||
			dto.SubscribeID != 18 {
			t.Fatalf("DownloadAddedEventData 字段不匹配: %+v", dto)
		}
	})

	t.Run("download_added_fallbacks_and_path_sanitization", func(t *testing.T) {
		// 1. 仅传 torrent_title + hash + 文本 size + site_name（无 downloader）：
		//    Title 应回退 torrent_title，Size 解析文本大小，Downloader 必须为空（严禁冒用 site_name）
		clean, pk := sanitizeEventPayload(pluginsdk.EventDownloadAdded, map[string]any{
			"hash":          "deadbeef00000000000000000000000000000001",
			"torrent_title": "Sample.Movie.2025.1080p.WEB-DL",
			"site_name":     "ShouldNeverBeDownloader",
			"size":          "2.50 GB",
			"save_path":     "/etc/passwd",
		})
		if pk != "deadbeef00000000000000000000000000000001" {
			t.Fatalf("pk=%q", pk)
		}
		raw, _ := json.Marshal(clean)
		var dto pluginsdk.DownloadAddedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Title != "Sample.Movie.2025.1080p.WEB-DL" {
			t.Fatalf("Title 应回退至 torrent_title，实际=%q", dto.Title)
		}
		if dto.Downloader != "" {
			t.Fatalf("缺失 downloader 时绝不能把 site_name 冒充为 Downloader，实际=%q", dto.Downloader)
		}
		if dto.SavePath != "" {
			t.Fatalf("敏感系统路径 /etc/passwd 必须被置空，实际=%q", dto.SavePath)
		}
		wantSize := int64(2.5 * 1024 * 1024 * 1024)
		if dto.Size != wantSize {
			t.Fatalf("文本大小 2.50 GB 解析错误: got=%d want=%d", dto.Size, wantSize)
		}

		// 2. 验证各类敏感/凭据 SavePath 均被拦截，合法路径正常保留
		blockedPaths := []string{
			"https://example.invalid/dl?passkey=abc",
			"/downloads/tv?token=xyz",
			`\\internal-nas\secret`,
			"/root/.ssh/id_ed25519",
			"/app/config/app.env",
		}
		for _, p := range blockedPaths {
			if got := sanitizePluginSavePath(p); got != "" {
				t.Errorf("sanitizePluginSavePath(%q) = %q, want empty", p, got)
			}
		}
		if got := sanitizePluginSavePath("local:/downloads/tv/show"); got != "/downloads/tv/show" {
			t.Errorf("sanitizePluginSavePath(local:/downloads/tv/show) = %q", got)
		}
	})

	t.Run("non_whitelist_events_stay_blocked", func(t *testing.T) {
		// 注：domain.EventTransferFailed 已于 Issue #467 正式纳入标准可订阅插件事件白名单。
		blocked := []domain.EventType{
			domain.EventDownloadFailed,
			domain.EventPluginReloaded,
			domain.EventSystemError,
			domain.EventConfigUpdated,
		}
		for _, evType := range blocked {
			if _, ok := mgr.convertDomainEvent(domain.Event{
				ID:      "ev-blocked-" + string(evType),
				Type:    evType,
				Payload: map[string]any{"title": "不应透传"},
			}); ok {
				t.Errorf("白名单外事件 %q 不应被 convertDomainEvent 放行", evType)
			}
		}
	})
}

func TestIssue366_EndToEndEventDeliveryToPlugin(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)
	bus := &stubIssue366EventBus{}
	unsub := mgr.BindEventBus(bus)
	defer unsub()

	type deliveredRecord struct {
		Event pluginsdk.PluginEvent
		Raw   string
	}
	receivedCh := make(chan deliveredRecord, 8)
	const pluginToken = "test-scoped-token-366"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_internal/event" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get(pluginsdk.HeaderPluginToken) != pluginToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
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
		receivedCh <- deliveredRecord{Event: pev, Raw: string(body)}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	rt := newStubHTTPPluginRuntime(srv, pluginToken)
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "NotifyEventPlugin",
			Name:    "Notify Event Plugin",
			Version: "1.0.0",
			Events:  []string{pluginsdk.EventSubscribeMatched, pluginsdk.EventDownloadAdded},
		},
		state:   StateRunning,
		enabled: true,
		runtime: rt,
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

	ctx := context.Background()

	// 1. 发布未在该插件 manifest.events 中声明的 subscribe.added，插件不应收到
	bus.Publish(ctx, domain.EventSubscribeAdded, map[string]any{
		"id":   int64(77),
		"name": "西虹市首富",
	})

	// 2. 发布订阅命中事件
	bus.Publish(ctx, domain.EventSubscribeMatched, map[string]any{
		"subscribe_id":  int64(77),
		"title":         "西虹市首富",
		"year":          "2018",
		"media_type":    "电影",
		"tmdb_id":       531593,
		"torrent_title": "Hello.Mr.Billionaire.2018.1080p.WEB-DL",
		"site":          "DemoIndexer",
		"cookie":        "must-not-leak",
	})

	// 3. 发布下载新增事件（与业务链路真实 payload 结构一致）
	bus.Publish(ctx, domain.EventDownloadAdded, map[string]any{
		"download_hash": "0123456789abcdef0123456789abcdef01234567",
		"downloader":    "qb",
		"save_path":     "local:/downloads/movies",
		"title_year":    "西虹市首富 (2018)",
		"torrent_title": "Hello.Mr.Billionaire.2018.1080p.WEB-DL",
		"site_name":     "DemoIndexer",
		"size":          "3.50 GB",
		"size_bytes":    int64(3758096384),
		"subscribe_id":  int64(77),
		"passkey":       "must-not-leak",
	})

	var got []deliveredRecord
	timeout := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case rec := <-receivedCh:
			got = append(got, rec)
		case <-timeout:
			t.Fatalf("等待插件接收 2 条事件超时，已收到 %d 条: %+v", len(got), got)
		}
	}

	// 额外确认没有多投递白名单外事件
	select {
	case extra := <-receivedCh:
		t.Fatalf("不应收到多余事件: %+v", extra.Event)
	case <-time.After(100 * time.Millisecond):
	}

	if got[0].Event.Type != pluginsdk.EventSubscribeMatched {
		t.Fatalf("第 1 条事件应为 subscribe.matched，实际=%q", got[0].Event.Type)
	}
	if strings.Contains(got[0].Raw, "must-not-leak") {
		t.Fatalf("subscribe.matched 投递 JSON 泄露敏感字段: %s", got[0].Raw)
	}
	subRaw, _ := json.Marshal(got[0].Event.Payload)
	var subDTO pluginsdk.SubscribeMatchedEventData
	if err := json.Unmarshal(subRaw, &subDTO); err != nil {
		t.Fatal(err)
	}
	if subDTO.SubscribeID != 77 || subDTO.Title != "西虹市首富" || subDTO.Year != "2018" ||
		subDTO.MediaType != "电影" || subDTO.TMDBID != 531593 ||
		subDTO.TorrentTitle != "Hello.Mr.Billionaire.2018.1080p.WEB-DL" || subDTO.Site != "DemoIndexer" {
		t.Fatalf("插件收到的 SubscribeMatchedEventData 不准确: %+v", subDTO)
	}

	if got[1].Event.Type != pluginsdk.EventDownloadAdded {
		t.Fatalf("第 2 条事件应为 download.added，实际=%q", got[1].Event.Type)
	}
	if strings.Contains(got[1].Raw, "must-not-leak") {
		t.Fatalf("download.added 投递 JSON 泄露敏感或非白名单字段: %s", got[1].Raw)
	}
	dlRaw, _ := json.Marshal(got[1].Event.Payload)
	var dlDTO pluginsdk.DownloadAddedEventData
	if err := json.Unmarshal(dlRaw, &dlDTO); err != nil {
		t.Fatal(err)
	}
	if dlDTO.DownloadHash != "0123456789abcdef0123456789abcdef01234567" ||
		dlDTO.Downloader != "qb" ||
		dlDTO.SiteName != "DemoIndexer" ||
		dlDTO.Title != "西虹市首富 (2018)" ||
		dlDTO.SavePath != "/downloads/movies" ||
		dlDTO.Size != 3758096384 ||
		dlDTO.SubscribeID != 77 {
		t.Fatalf("插件收到的 DownloadAddedEventData 不准确: %+v", dlDTO)
	}
}
