package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func newBatch7ATestServer(t *testing.T) (*Server, *db.DB, *config.Manager) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3896,
		ConfigDir:                tmpDir,
		LogDir:                   filepath.Join(tmpDir, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmpDir, "batch7a_api.db"),
		DBWALEnable:              true,
		SecretKey:                "placeholder_secret_key_0123456789abcdef",
		ResourceSecretKey:        "placeholder_res_key_0123456789abcdef01",
		APIToken:                 "placeholder_api_token_001",
		Superuser:                "admin",
		SuperuserPassword:        "AdminGuardPass#2026",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "ERROR"})
	if err != nil {
		t.Fatalf("init logs: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
	})
	return srv, database, cfgMgr
}

func waitConnCountZero(mu *sync.Mutex, m map[net.Conn]http.ConnState, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(m)
		mu.Unlock()
		if n == 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	return len(m) == 0
}

func TestBatch7A_ImageProxyPoolClosesOldIdleConnsAndIsolatesInstances(t *testing.T) {
	ctx := context.Background()
	srv1, _, cfgMgr1 := newBatch7ATestServer(t)
	srv2, _, cfgMgr2 := newBatch7ATestServer(t)

	var mu1, mu2 sync.Mutex
	proxy1Conns := make(map[net.Conn]http.ConnState)
	proxy2Conns := make(map[net.Conn]http.ConnState)

	startTrackedProxy := func(mu *sync.Mutex, conns map[net.Conn]http.ConnState, payload string) *httptest.Server {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(payload))
		}))
		s.Config.ConnState = func(c net.Conn, st http.ConnState) {
			mu.Lock()
			defer mu.Unlock()
			if st == http.StateClosed || st == http.StateHijacked {
				delete(conns, c)
			} else {
				conns[c] = st
			}
		}
		s.Start()
		return s
	}

	proxy1Srv := startTrackedProxy(&mu1, proxy1Conns, "png-via-proxy1")
	defer proxy1Srv.Close()
	proxy2Srv := startTrackedProxy(&mu2, proxy2Conns, "png-via-proxy2")
	defer proxy2Srv.Close()

	// 1. srv1 使用 proxy1 建立空闲长连接
	if _, _, _, err := cfgMgr1.UpdateEnv(ctx, map[string]any{"PROXY_HOST": proxy1Srv.URL}); err != nil {
		t.Fatalf("set proxy1: %v", err)
	}
	c1 := srv1.getImageProxyClientWithPolicy(ctx, false)
	req1, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/poster1.png", nil)
	resp1, err := c1.Do(req1)
	if err != nil {
		t.Fatalf("do req1 via proxy1: %v", err)
	}
	resp1.Body.Close()

	// 验证 srv2 与 srv1 实例隔离（同一 proxy1 不共享同一 Transport 指针）
	if _, _, _, err := cfgMgr2.UpdateEnv(ctx, map[string]any{"PROXY_HOST": proxy1Srv.URL}); err != nil {
		t.Fatalf("set srv2 proxy1: %v", err)
	}
	cOther := srv2.getImageProxyClientWithPolicy(ctx, false)
	if cOther.Transport == c1.Transport {
		t.Fatal("expected distinct Server instances to isolate image proxy transports")
	}
	srv2.closeImageProxyPool()

	// 2. srv1 切换至 proxy2，旧 proxy1 连接池应立即关闭并淘汰
	if _, _, _, err := cfgMgr1.UpdateEnv(ctx, map[string]any{"PROXY_HOST": proxy2Srv.URL}); err != nil {
		t.Fatalf("set proxy2: %v", err)
	}
	c2 := srv1.getImageProxyClientWithPolicy(ctx, false)
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/poster2.png", nil)
	resp2, err := c2.Do(req2)
	if err != nil {
		t.Fatalf("do req2 via proxy2: %v", err)
	}
	resp2.Body.Close()

	if !waitConnCountZero(&mu1, proxy1Conns, 500*time.Millisecond) {
		t.Fatalf("expected old proxy1 idle connections to be closed after switching to proxy2")
	}

	// 3. 清空 PROXY_HOST，proxy2 空闲连接应立即关闭
	if _, _, _, err := cfgMgr1.UpdateEnv(ctx, map[string]any{"PROXY_HOST": ""}); err != nil {
		t.Fatalf("clear proxy: %v", err)
	}
	_ = srv1.getImageProxyClientWithPolicy(ctx, false)
	if !waitConnCountZero(&mu2, proxy2Conns, 500*time.Millisecond) {
		t.Fatalf("expected proxy2 idle connections to be closed after clearing PROXY_HOST")
	}
}

func TestBatch7A_ProxyFailClosedOnMalformedProxyAndAllowsValidSchemes(t *testing.T) {
	ctx := context.Background()
	srv, _, cfgMgr := newBatch7ATestServer(t)

	var directHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-direct"))
	}))
	defer targetSrv.Close()

	invalidProxies := []string{
		"http://user:p#ss@127.0.0.1:7890",
		"socks4://127.0.0.1:1080",
		"http://:7890",
		"ftp://127.0.0.1:2121",
	}

	for _, bad := range invalidProxies {
		if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": bad}); err != nil {
			t.Fatalf("set bad proxy %q: %v", bad, err)
		}

		// 1. sharedHTTPTransport 必须 fail-closed 拒绝直连
		sharedCli := &http.Client{
			Timeout:   3 * time.Second,
			Transport: srv.sharedHTTPTransport(ctx, true),
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetSrv.URL+"/probe", nil)
		resp, err := sharedCli.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil || !errors.Is(err, domain.ErrInvalidProxyURL) {
			t.Fatalf("sharedHTTPTransport(%q) expected ErrInvalidProxyURL, got err=%v", bad, err)
		}

		// 2. getImageProxyClientWithPolicy 必须 fail-closed 返回 ErrInvalidProxyURL
		imgCli := srv.getImageProxyClientWithPolicy(ctx, false)
		imgTr, ok := imgCli.Transport.(*http.Transport)
		if !ok || imgTr == nil || imgTr.Proxy == nil {
			t.Fatalf("getImageProxyClientWithPolicy(%q) expected fail-closed *http.Transport with Proxy func", bad)
		}
		extReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://image.tmdb.org/t/p/w500/test.jpg", nil)
		if pu, perr := imgTr.Proxy(extReq); perr == nil || !errors.Is(perr, domain.ErrInvalidProxyURL) || pu != nil {
			t.Fatalf("getImageProxyClientWithPolicy(%q) Proxy expected (nil, ErrInvalidProxyURL), got (%v, %v)", bad, pu, perr)
		}

		// 3. pluginNetFetchAdapter.NetFetch 必须 fail-closed 拒绝出站
		netAdapter := &pluginNetFetchAdapter{
			proxyURLProvider: func(context.Context) string { return bad },
		}
		_, nerr := netAdapter.NetFetch(ctx, pluginsdk.NetFetchRequest{
			URL:      "https://example.com/feed",
			Method:   http.MethodGet,
			UseProxy: true,
		})
		if nerr == nil || !errors.Is(nerr, domain.ErrInvalidProxyURL) {
			t.Fatalf("NetFetch(%q) expected ErrInvalidProxyURL, got err=%v", bad, nerr)
		}
	}

	if directHits.Load() != 0 {
		t.Fatalf("malformed proxy must never fail-open to direct target, got directHits=%d", directHits.Load())
	}

	// 合法代理协议（http/https/socks5/socks5h 与带 %23 凭据）应正常解析
	validProxies := []string{
		"http://user:p%23ss@proxy.example.test:7890",
		"https://proxy.example.test:8443",
		"socks5://user:pass@proxy.example.test:1080",
		"socks5h://proxy.example.test:1081",
	}
	for _, good := range validProxies {
		if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": good}); err != nil {
			t.Fatalf("set valid proxy %q: %v", good, err)
		}
		tr := srv.sharedHTTPTransport(ctx, true)
		probeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/ok", nil)
		pu, err := tr.Proxy(probeReq)
		if err != nil || pu == nil {
			t.Fatalf("valid proxy %q failed unexpectedly: pu=%v err=%v", good, pu, err)
		}
	}

	// 空 PROXY_HOST 保持合法直连
	if _, _, _, err := cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": ""}); err != nil {
		t.Fatalf("clear proxy: %v", err)
	}
	directCli := &http.Client{
		Timeout:   3 * time.Second,
		Transport: srv.sharedHTTPTransport(ctx, true),
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetSrv.URL+"/direct-ok", nil)
	resp, err := directCli.Do(req)
	if err != nil {
		t.Fatalf("empty PROXY_HOST should allow direct connection, got err=%v", err)
	}
	resp.Body.Close()
	if directHits.Load() != 1 {
		t.Fatalf("expected directHits=1 on empty PROXY_HOST, got %d", directHits.Load())
	}
}

func TestBatch7A_PluginRSSAdapterClosesOldPoolAndFailClosed(t *testing.T) {
	ctx := context.Background()
	_, database, _ := newBatch7ATestServer(t)

	adapter := &pluginMetadataAdapter{db: database}

	var mu1, mu2 sync.Mutex
	proxy1Conns := make(map[net.Conn]http.ConnState)
	proxy2Conns := make(map[net.Conn]http.ConnState)

	startProxy := func(mu *sync.Mutex, conns map[net.Conn]http.ConnState) *httptest.Server {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<rss><channel></channel></rss>"))
		}))
		s.Config.ConnState = func(c net.Conn, st http.ConnState) {
			mu.Lock()
			defer mu.Unlock()
			if st == http.StateClosed || st == http.StateHijacked {
				delete(conns, c)
			} else {
				conns[c] = st
			}
		}
		s.Start()
		return s
	}

	proxy1Srv := startProxy(&mu1, proxy1Conns)
	defer proxy1Srv.Close()
	proxy2Srv := startProxy(&mu2, proxy2Conns)
	defer proxy2Srv.Close()

	// 1. 绑定 proxy1 建立空闲连接
	if err := database.SetConfig(ctx, "Env:PROXY_HOST", proxy1Srv.URL); err != nil {
		t.Fatalf("set proxy1: %v", err)
	}
	pu1, np1, empty1, err1 := adapter.resolveProxySettingsFromDB(ctx)
	if err1 != nil || pu1 == nil {
		t.Fatalf("resolve proxy1: pu=%v err=%v", pu1, err1)
	}
	tr1 := adapter.getOrCreateRSSTransport(true, pu1, np1, empty1, err1)
	req1, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/rss1.xml", nil)
	resp1, err := (&http.Client{Transport: tr1, Timeout: 5 * time.Second}).Do(req1)
	if err != nil {
		t.Fatalf("rss req1 via proxy1: %v", err)
	}
	resp1.Body.Close()

	// 2. 切换 PROXY_HOST 到 proxy2，旧 proxy1 连接池应被关闭并淘汰
	if err := database.SetConfig(ctx, "Env:PROXY_HOST", proxy2Srv.URL); err != nil {
		t.Fatalf("set proxy2: %v", err)
	}
	pu2, np2, empty2, err2 := adapter.resolveProxySettingsFromDB(ctx)
	if err2 != nil || pu2 == nil {
		t.Fatalf("resolve proxy2: pu=%v err=%v", pu2, err2)
	}
	tr2 := adapter.getOrCreateRSSTransport(true, pu2, np2, empty2, err2)
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/rss2.xml", nil)
	resp2, err := (&http.Client{Transport: tr2, Timeout: 5 * time.Second}).Do(req2)
	if err != nil {
		t.Fatalf("rss req2 via proxy2: %v", err)
	}
	resp2.Body.Close()

	if !waitConnCountZero(&mu1, proxy1Conns, 500*time.Millisecond) {
		t.Fatalf("expected old proxy1 RSS idle connections to be closed after switching to proxy2")
	}
	adapter.transportMu.Lock()
	cachedCount := len(adapter.transports)
	adapter.transportMu.Unlock()
	if cachedCount != 1 {
		t.Fatalf("expected only active proxy2 transport cached, got %d", cachedCount)
	}

	// 3. 配置非法 PROXY_HOST（含 '#'），验证 fail-closed 且旧 proxy2 被清理且不回显凭据
	if err := database.SetConfig(ctx, "Env:PROXY_HOST", "http://secretuser:p#ssword@127.0.0.1:7890"); err != nil {
		t.Fatalf("set malformed proxy: %v", err)
	}
	puBad, npBad, emptyBad, errBad := adapter.resolveProxySettingsFromDB(ctx)
	if errBad == nil || !errors.Is(errBad, domain.ErrInvalidProxyURL) || puBad != nil {
		t.Fatalf("expected ErrInvalidProxyURL on malformed proxy, got pu=%v err=%v", puBad, errBad)
	}
	if strings.Contains(errBad.Error(), "secretuser") || strings.Contains(errBad.Error(), "p#ssword") {
		t.Fatalf("proxy error must not leak credentials: %v", errBad)
	}
	trBad := adapter.getOrCreateRSSTransport(true, puBad, npBad, emptyBad, errBad)
	probeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/rss.xml", nil)
	if pu, perr := trBad.Proxy(probeReq); perr == nil || !errors.Is(perr, domain.ErrInvalidProxyURL) || pu != nil {
		t.Fatalf("expected fail-closed RSS transport on malformed proxy, got pu=%v err=%v", pu, perr)
	}
	if !waitConnCountZero(&mu2, proxy2Conns, 500*time.Millisecond) {
		t.Fatalf("expected old proxy2 idle connections to be closed when switching to invalid proxy")
	}
}

func buildBatch7AMultipartBody(t *testing.T, fields map[string]string, fileField string, fileSize int) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField: %v", err)
		}
	}
	if fileField != "" {
		fw, err := mw.CreateFormFile(fileField, "upload.torrent")
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		chunk := bytes.Repeat([]byte("x"), 64*1024)
		written := 0
		for written < fileSize {
			n := fileSize - written
			if n > len(chunk) {
				n = len(chunk)
			}
			if _, err := fw.Write(chunk[:n]); err != nil {
				t.Fatalf("write part: %v", err)
			}
			written += n
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}
	return &buf, mw.FormDataContentType()
}

func TestBatch7A_LoginMultipartLimitAndIPRateLimitPrecheck(t *testing.T) {
	// 1. IP 未达上限时，超大 multipart（已知长度与未知长度 chunked）均必须返回 413 且绝不落盘
	for _, unknownLen := range []bool{false, true} {
		name := "known_length"
		if unknownLen {
			name = "chunked_unknown_length"
		}
		t.Run("oversized_multipart_"+name, func(t *testing.T) {
			const fileBytes = 256 << 10 // 256 KiB > 64 KiB 上限
			body, ct := buildBatch7AMultipartBody(t, map[string]string{"username": "lockeduser", "password": "bad"}, "file", fileBytes)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", body)
			req.Header.Set("Content-Type", ct)
			if unknownLen {
				req.ContentLength = -1
			}
			ip := clientIPFromRequest(req)
			rl := auth.NewRateLimiter(5*time.Minute, 2, 25)
			for range 5 {
				rl.RecordFailure("login", ip, "lockeduser")
			}

			srv := &Server{deps: Dependencies{Auth: &auth.Service{RateLimiter: rl}}}
			rec := httptest.NewRecorder()
			srv.handleLoginAccessToken(rec, req)

			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413 for oversized login multipart, got %d body=%s", rec.Code, rec.Body.String())
			}
			if req.MultipartForm != nil {
				t.Fatalf("oversized login multipart must not populate MultipartForm on disk")
			}
		})
	}

	// 2. IP 已触发限流时，必须在解析 body 前直接返回 429 且不消费 body
	t.Run("ip_rate_limit_before_body_read", func(t *testing.T) {
		var bodyRead atomic.Bool
		body := io.NopCloser(readTrackReader{
			r:      strings.NewReader("username=admin&password=bad"),
			onRead: func() { bodyRead.Store(true) },
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", body)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		ip := clientIPFromRequest(req)
		rl := auth.NewRateLimiter(5*time.Minute, 8, 2)
		rl.RecordFailure("login", ip, "u1")
		rl.RecordFailure("login", ip, "u2")

		srv := &Server{deps: Dependencies{Auth: &auth.Service{RateLimiter: rl}}}
		rec := httptest.NewRecorder()
		srv.handleLoginAccessToken(rec, req)

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 from IP precheck, got %d body=%s", rec.Code, rec.Body.String())
		}
		if bodyRead.Load() {
			t.Fatal("IP rate-limited login request must not read request body")
		}
	})

	// 3. 超大 JSON 请求体同样返回 413
	t.Run("oversized_json", func(t *testing.T) {
		payload := `{"username":"admin","password":"` + strings.Repeat("a", 80*1024) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = -1

		rl := auth.NewRateLimiter(5*time.Minute, 8, 25)
		srv := &Server{deps: Dependencies{Auth: &auth.Service{RateLimiter: rl}}}
		rec := httptest.NewRecorder()
		srv.handleLoginAccessToken(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413 for oversized login JSON, got %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

type readTrackReader struct {
	r      io.Reader
	onRead func()
}

func (rt readTrackReader) Read(p []byte) (int, error) {
	if rt.onRead != nil {
		rt.onRead()
	}
	return rt.r.Read(p)
}

func TestBatch7A_DownloadAddMultipartLimitAndCleanup(t *testing.T) {
	for _, unknownLen := range []bool{false, true} {
		name := "known_length"
		if unknownLen {
			name = "chunked_unknown_length"
		}
		t.Run("oversized_"+name, func(t *testing.T) {
			const fileBytes = 22 << 20 // 22 MiB > 20 MiB 上限
			body, ct := buildBatch7AMultipartBody(t, map[string]string{"downloader": "qb"}, "file", fileBytes)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/download/add", body)
			req.Header.Set("Content-Type", ct)
			if unknownLen {
				req.ContentLength = -1
			}
			srv := &Server{deps: Dependencies{Downloader: &downloader.MultiManager{}}}
			rec := httptest.NewRecorder()
			srv.handleAddDownload(rec, req)

			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413 for oversized download/add multipart, got %d body=%s", rec.Code, rec.Body.String())
			}
			if req.MultipartForm != nil {
				t.Fatalf("oversized download/add multipart must not materialize MultipartForm")
			}
		})
	}

	t.Run("normal_small_multipart_accepted_by_limit", func(t *testing.T) {
		body, ct := buildBatch7AMultipartBody(t, map[string]string{"downloader": "qb"}, "file", 1024)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/download/add", body)
		req.Header.Set("Content-Type", ct)
		srv := &Server{deps: Dependencies{Downloader: &downloader.MultiManager{}}}
		rec := httptest.NewRecorder()
		srv.handleAddDownload(rec, req)

		if rec.Code == http.StatusRequestEntityTooLarge {
			t.Fatalf("normal 1KB multipart should not trigger 413")
		}
	})
}

type failingSSEWriter struct {
	header http.Header
	code   int
	writes atomic.Int32
}

func (w *failingSSEWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingSSEWriter) WriteHeader(statusCode int) {
	w.code = statusCode
}

func (w *failingSSEWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	return 0, errors.New("broken pipe")
}

func (w *failingSSEWriter) Flush() {}

func TestBatch7A_SSESearchWriteErrorCancelsSearch(t *testing.T) {
	ctx := context.Background()
	srv, database, _ := newBatch7ATestServer(t)

	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "SSEFail",
		Domain:   "sse-fail.local",
		URL:      "http://127.0.0.1:1/",
		IsActive: true,
		Timeout:  1,
	}); err != nil {
		t.Fatalf("upsert test site: %v", err)
	}

	siteRepo := chain.NewDBSiteRepository(database)
	siteChain := chain.NewSiteChain(nil, nil, nil, nil, siteRepo)
	eng := indexer.NewSearchEngine(indexer.NewSpiderRegistry(nil, nil), nil)
	srv.deps.SearchChain = chain.NewSearchChain(siteChain, eng, nil, nil)

	w := &failingSSEWriter{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/search/title/stream?keyword="+url.QueryEscape("test"), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.executeSSESearch(w, req, "")
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("executeSSESearch hung after SSE write error")
	}
	if w.writes.Load() == 0 {
		t.Fatal("expected at least one SSE write attempt before failure")
	}
}
