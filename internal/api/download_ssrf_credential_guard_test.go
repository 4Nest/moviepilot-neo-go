package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type ssrfGuardTestEnv struct {
	ts           *httptest.Server
	db           *db.DB
	deps         api.Dependencies
	apiToken     string
	adminToken   string
	qbAddCalls   *atomic.Int32
	qbLastUpload *atomic.Value
}

func startSSRFGuardTestEnv(t *testing.T) *ssrfGuardTestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	const (
		apiToken = "placeholder_global_api_token_001"
		adminPwd = "AdminGuardPass#2026"
	)

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3896,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "ssrf_guard.db"),
		DBWALEnable:                      true,
		SecretKey:                        "placeholder_secret_key_0123456789abcdef",
		ResourceSecretKey:                "placeholder_res_key_0123456789abcdef01",
		APIToken:                         apiToken,
		Superuser:                        "admin",
		SuperuserPassword:                adminPwd,
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "ERROR"})
	if err != nil {
		_ = database.Close()
		t.Fatalf("init logs: %v", err)
	}
	bus := eventbus.New(32)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	var qbAddCalls atomic.Int32
	var qbLastUpload atomic.Value
	qbLastUpload.Store("")
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v4.6.7"))
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case "/api/v2/torrents/add":
			qbAddCalls.Add(1)
			_ = r.ParseMultipartForm(4 << 20)
			if f, _, ferr := r.FormFile("torrents"); ferr == nil {
				raw, _ := io.ReadAll(f)
				_ = f.Close()
				qbLastUpload.Store(string(raw))
			}
			_, _ = w.Write([]byte("Ok."))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(qbSrv.Close)

	dlMgr := downloader.NewMultiManager(qbSrv.Client())
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:     "qb-main",
		Type:     downloader.TypeQBittorrent,
		Host:     qbSrv.URL,
		Username: "admin",
		Password: "pwd",
		Default:  true,
		Enabled:  true,
	}); err != nil {
		t.Fatalf("register qb: %v", err)
	}

	deps := api.Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Cache:      cache.NewShardedLRU(64, 4),
		Bus:        bus,
		Logs:       logMgr,
		Auth:       authSvc,
		Downloader: dlMgr,
	}
	srv := api.NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		bus.Close()
		_ = logMgr.Close(context.Background())
		_ = database.Close()
	})

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", adminPwd)
	resp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil {
		t.Fatalf("login failed: %v", err)
	}
	defer resp.Body.Close()
	var tokOut struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokOut); err != nil || tokOut.AccessToken == "" {
		t.Fatalf("decode admin token failed status=%d", resp.StatusCode)
	}

	return &ssrfGuardTestEnv{
		ts:           ts,
		db:           database,
		deps:         deps,
		apiToken:     apiToken,
		adminToken:   tokOut.AccessToken,
		qbAddCalls:   &qbAddCalls,
		qbLastUpload: &qbLastUpload,
	}
}

func doGuardJSONReq(t *testing.T, method, targetURL, bearer, apiKey string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func TestDownload_CrossSiteCredentialExfilBlockedAndConfiguredSiteAllowed(t *testing.T) {
	env := startSSRFGuardTestEnv(t)
	ctx := context.Background()

	const (
		victimCookie = "uid=9527; session=placeholder_victim_cookie"
		victimAPIKey = "placeholder_victim_mt_apikey"
		simCookie    = "uid=7788; session=placeholder_sim_cookie"
	)

	torrentRaw, wantHash := buildAPITestTorrent(t, "Configured.Site.Sample.2026.1080p.mkv")

	// 攻击者接收端：若收到任何请求即说明凭据外泄防线失效
	var attackerHits atomic.Int32
	var capturedCookie, capturedKey atomic.Value
	capturedCookie.Store("")
	capturedKey.Store("")
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		capturedCookie.Store(r.Header.Get("Cookie"))
		capturedKey.Store(r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentRaw)
	}))
	defer attackerSrv.Close()

	// 管理员显式配置的本地局域网/回环仿真站点
	var simHits atomic.Int32
	var simGotCookie atomic.Value
	simGotCookie.Store("")
	simSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		simHits.Add(1)
		simGotCookie.Store(r.Header.Get("Cookie"))
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentRaw)
	}))
	defer simSrv.Close()

	if _, err := env.db.Exec(ctx, `
		INSERT INTO site (id, name, domain, url, cookie, apikey, public, is_active)
		VALUES (901, 'VictimCookiePT', 'victim-cookie.example.invalid', 'https://victim-cookie.example.invalid', ?, '', 0, 1),
		       (902, 'VictimMT', 'victim-mt.example.invalid', 'https://victim-mt.example.invalid', '', ?, 0, 1),
		       (903, 'ConfiguredSimHub', 'simhub.example.invalid', ?, ?, '', 0, 1)`,
		victimCookie, victimAPIKey, simSrv.URL, simCookie); err != nil {
		t.Fatalf("seed sites: %v", err)
	}

	// 1. POST /api/v1/download 跨站绑定受害 Cookie 站点 901 -> Fail-Closed，攻击者 0 命中、0 Cookie
	code, body := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/download", "", env.apiToken, map[string]any{
		"url": attackerSrv.URL + "/dl/item.torrent",
		"torrent_in": map[string]any{
			"site": 901,
		},
	})
	if code != http.StatusOK || !strings.Contains(string(body), `"success":false`) {
		t.Fatalf("跨站绑定 Cookie 站点应返回 success=false，实际 status=%d body=%s", code, string(body))
	}

	// 2. POST /api/v1/download 跨站绑定受害 MTorrent 站点 902 -> Fail-Closed，攻击者 0 命中、0 x-api-key
	code2, body2 := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/download", "", env.apiToken, map[string]any{
		"url": attackerSrv.URL + "/api/torrent/genDlToken?id=10086",
		"torrent_in": map[string]any{
			"site": 902,
		},
	})
	if code2 != http.StatusOK || !strings.Contains(string(body2), `"success":false`) {
		t.Fatalf("跨站绑定 MTorrent 站点应返回 success=false，实际 status=%d body=%s", code2, string(body2))
	}

	// 3. MCP download_add 同样执行同站凭据隔离
	mcpBackend := api.NewMCPBackend(env.deps)
	ok, _, _, mcpErr := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure": attackerSrv.URL + "/dl/item.torrent",
		"site":      901,
	})
	if ok || mcpErr == nil {
		t.Fatalf("MCP 跨站绑定受害站点必须拒绝，实际 ok=%v err=%v", ok, mcpErr)
	}

	if attackerHits.Load() != 0 || capturedCookie.Load().(string) != "" || capturedKey.Load().(string) != "" {
		t.Fatalf("跨站请求严禁触达攻击者或泄露凭据: hits=%d cookie=%q key=%q",
			attackerHits.Load(), capturedCookie.Load(), capturedKey.Load())
	}
	if env.qbAddCalls.Load() != 0 {
		t.Fatalf("跨站被拒请求严禁回退推给下载器，实际 qbAddCalls=%d", env.qbAddCalls.Load())
	}

	// 4. 管理员已配置的局域网/回环仿真站点 903 同源下载正常放行
	code3, body3 := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/download", env.adminToken, "", map[string]any{
		"torrent_in": map[string]any{
			"site":      903,
			"site_name": "ConfiguredSimHub",
			"title":     "Configured.Site.Sample.2026.1080p",
			"enclosure": simSrv.URL + "/download.php?id=77",
		},
	})
	if code3 != http.StatusOK || !strings.Contains(string(body3), `"success":true`) || !strings.Contains(string(body3), wantHash) {
		t.Fatalf("已配置同站仿真下载应成功，实际 status=%d body=%s", code3, string(body3))
	}
	if simHits.Load() != 1 || simGotCookie.Load().(string) != simCookie {
		t.Fatalf("已配置同站仿真下载应命中 1 次并携带站点 Cookie，实际 hits=%d cookie=%q", simHits.Load(), simGotCookie.Load())
	}
}

func TestDownload_BlocksIMDSHexIPAndUnconfiguredLoopbackViaDirectAndProxy(t *testing.T) {
	notify.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { notify.SetAllowedPrivateRangesResolver(nil) })

	env := startSSRFGuardTestEnv(t)
	ctx := context.Background()

	var proxyMu sync.Mutex
	var proxiedTargets []string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyMu.Lock()
		proxiedTargets = append(proxiedTargets, r.URL.String())
		proxyMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("blocked-should-not-reach"))
	}))
	defer proxySrv.Close()

	var internalHits atomic.Int32
	unconfiguredInternalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("internal-secret"))
	}))
	defer unconfiguredInternalSrv.Close()

	if err := env.db.SetConfig(ctx, config.EnvConfigKeyPrefix+"PROXY_HOST", proxySrv.URL); err != nil {
		t.Fatalf("set PROXY_HOST: %v", err)
	}

	cases := []struct {
		name     string
		url      string
		useProxy bool
	}{
		{"IMDS经代理", "http://169.254.169.254/latest/meta-data/iam/security-credentials/", true},
		{"十六进制IPv4经代理", "http://0x7f000001/secret.torrent", true},
		{"十进制IPv4经代理", "http://2130706433/secret.torrent", true},
		{"未配置回环直连", unconfiguredInternalSrv.URL + "/internal.torrent", false},
		{"未配置回环经代理", unconfiguredInternalSrv.URL + "/internal.torrent", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/download", "", env.apiToken, map[string]any{
				"enclosure": tc.url,
				"torrent_in": map[string]any{
					"site_name":   "unconfigured-site",
					"site_proxy":  tc.useProxy,
					"site_public": true,
				},
			})
			if code != http.StatusOK || !strings.Contains(string(body), `"success":false`) {
				t.Fatalf("%s: 应被 SSRF 策略拦截返回 success=false，实际 status=%d body=%s", tc.name, code, string(body))
			}
		})
	}

	proxyMu.Lock()
	gotProxy := append([]string(nil), proxiedTargets...)
	proxyMu.Unlock()
	if len(gotProxy) != 0 {
		t.Fatalf("受限目标不得转发至代理，实际 proxied=%v", gotProxy)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("未配置回环目标不得被命中，实际 hits=%d", internalHits.Load())
	}
	if env.qbAddCalls.Load() != 0 {
		t.Fatalf("SSRF 被拒目标严禁回退交给下载器，实际 qbAddCalls=%d", env.qbAddCalls.Load())
	}
}

func TestWordsSyncSources_APITokenForbiddenAndURLValidation(t *testing.T) {
	env := startSSRFGuardTestEnv(t)

	validPayload := []map[string]any{{
		"id":            "src-github-1",
		"name":          "public-words",
		"url":           "https://words.example.invalid/rules/words.txt",
		"enabled":       true,
		"interval_days": 7,
	}}

	// 1. 非交互 API_TOKEN 写 WordsSyncSources（含大小写变体）必须 403
	for _, keyVariant := range []string{"WordsSyncSources", "wordssyncsources", "WORDSSYNCSOURCES"} {
		code, body := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/"+keyVariant, "", env.apiToken, validPayload)
		if code != http.StatusForbidden {
			t.Fatalf("API_TOKEN 写 %s 应返回 403，实际 status=%d body=%s", keyVariant, code, string(body))
		}
		codeGet, bodyGet := doGuardJSONReq(t, http.MethodGet, env.ts.URL+"/api/v1/system/setting/"+keyVariant, "", env.apiToken, nil)
		if codeGet != http.StatusForbidden {
			t.Fatalf("API_TOKEN 读 %s 应返回 403，实际 status=%d body=%s", keyVariant, codeGet, string(bodyGet))
		}
	}

	// 批量读取接口也必须拒绝 API_TOKEN 访问 WordsSyncSources
	codeBatch, bodyBatch := doGuardJSONReq(t, http.MethodGet, env.ts.URL+"/api/v1/system/settings/batch?keys=CustomIdentifiers,WordsSyncSources", "", env.apiToken, nil)
	if codeBatch != http.StatusForbidden {
		t.Fatalf("API_TOKEN 批量读取含 WordsSyncSources 应返回 403，实际 status=%d body=%s", codeBatch, string(bodyBatch))
	}

	// 2. 交互式管理员提交非法/内网/IMDS/十六进制 IP/非 http(s) URL 时，入库校验必须返回 400 拒绝
	badURLs := []string{
		"http://127.0.0.1:8080/words.txt",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.2/words.txt",
		"http://192.168.1.10/words.txt",
		"http://0x7f000001/words.txt",
		"http://localhost/words.txt",
		"http://metadata.google.internal/computeMetadata/v1/",
		"file:///etc/passwd",
		"https://user:pass@words.example.invalid/words.txt",
	}
	for _, badURL := range badURLs {
		code, body := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/WordsSyncSources", env.adminToken, "", []map[string]any{{
			"id":      "bad-src",
			"name":    "bad",
			"url":     badURL,
			"enabled": true,
		}})
		if code != http.StatusBadRequest {
			t.Fatalf("交互式管理员提交受限 URL %q 应返回 400，实际 status=%d body=%s", badURL, code, string(body))
		}
	}

	// 3. 交互式管理员提交合法公网 HTTPS 源必须 200 正常保存并可读回
	codeOK, bodyOK := doGuardJSONReq(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/WordsSyncSources", env.adminToken, "", validPayload)
	if codeOK != http.StatusOK || !strings.Contains(string(bodyOK), `"success":true`) {
		t.Fatalf("交互式管理员保存合法公网 WordsSyncSources 应成功，实际 status=%d body=%s", codeOK, string(bodyOK))
	}
	codeRead, bodyRead := doGuardJSONReq(t, http.MethodGet, env.ts.URL+"/api/v1/system/setting/WordsSyncSources", env.adminToken, "", nil)
	if codeRead != http.StatusOK || !strings.Contains(string(bodyRead), "https://words.example.invalid/rules/words.txt") {
		t.Fatalf("交互式管理员读取 WordsSyncSources 失败: status=%d body=%s", codeRead, string(bodyRead))
	}
}
