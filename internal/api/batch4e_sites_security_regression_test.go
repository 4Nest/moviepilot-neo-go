package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type batch4EAPITestEnv struct {
	db       *db.DB
	ts       *httptest.Server
	adminJWT string
	apiToken string
	sentinel *indexer.SiteHealthSentinel
	cfgDir   string
}

func startBatch4EAPIEnv(t *testing.T, withAliasOverlay bool) *batch4EAPITestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(filepath.Join(cfgDir, "sites"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if withAliasOverlay {
		overlay := indexer.HotOverlayConfig{
			Version: "test-alias-1",
			Supplements: map[string]*indexer.SiteDefinition{
				"example.com": {
					ID:     "sim-alias",
					Name:   "SimSite",
					Domain: "example.com",
					URL:    "https://example.com/",
					Schema: "NexusPhp",
					Public: false,
				},
			},
		}
		rawOverlay, _ := json.Marshal(overlay)
		if err := os.WriteFile(filepath.Join(cfgDir, "sites", "neo.sites.json"), rawOverlay, 0o644); err != nil {
			t.Fatalf("WriteFile overlay: %v", err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3829,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "batch4e_jwt_secret_key_0123456789abcdef",
		ResourceSecretKey:                "batch4e_res_secret_key_0123456789abcdef",
		APIToken:                         "batch4e_api_token_secret_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Batch4EAdmin!2026",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	cfgMgr := config.NewManager(boot, database)
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		_ = database.Close()
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}

	sentinel := indexer.NewSiteHealthSentinel(nil)
	sentinel.Configure(true, 3, time.Hour)
	var siteChain *chain.SiteChain
	if withAliasOverlay {
		reg, rErr := indexer.NewBundleRegistry(cfgDir)
		if rErr != nil {
			_ = database.Close()
			t.Fatalf("NewBundleRegistry: %v", rErr)
		}
		siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
		siteChain = chain.NewSiteChain(reg, nil, sentinel, nil, siteRepo)
	}

	srv := NewServer(Dependencies{
		Config:       cfgMgr,
		DB:           database,
		Auth:         authSvc,
		SiteChain:    siteChain,
		SiteSentinel: sentinel,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = database.Close()
	})

	jwt := batch4ELogin(t, ts.URL, "admin", "Batch4EAdmin!2026")
	return &batch4EAPITestEnv{
		db:       database,
		ts:       ts,
		adminJWT: jwt,
		apiToken: boot.APIToken,
		sentinel: sentinel,
		cfgDir:   cfgDir,
	}
}

func batch4ELogin(t *testing.T, baseURL, username, password string) string {
	t.Helper()
	form := url.Values{"username": {username}, "password": {password}}
	resp, err := http.PostForm(baseURL+"/api/v1/login/access-token", form)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		t.Fatalf("login decode failed status=%d body=%s", resp.StatusCode, string(raw))
	}
	return out.AccessToken
}

func batch4EDoReq(t *testing.T, method, targetURL, bearer, apiKey string, payload any) (int, []byte) {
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
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// H20-R15-04: RSS URL 脱敏覆盖短 query 键（?k= / ?ak= / 未知高熵参数）与非 hex 路径 token。
func TestBatch4E_RSSURLCredentialMaskingShortKeysAndOpaquePaths(t *testing.T) {
	env := startBatch4EAPIEnv(t, false)
	ctx := context.Background()

	pathToken := "SimBase62PathToken9988776655AbCd"
	shortQueryToken := "SimShortKeySecret9988776655"
	unknownKeyToken := "SimOpaqueValSecret11223344AaBb"
	rawRSS := fmt.Sprintf("https://sim.example.com/rss/%s?k=%s&r=%s&isize=1&rows=50&cat=401", pathToken, shortQueryToken, unknownKeyToken)

	if _, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimMaskSite",
		Domain:   "sim.example.com",
		URL:      "https://sim.example.com/",
		RSS:      rawRSS,
		Cookie:   "c_secure_pass=cookieSecretValue12345",
		IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertSite: %v", err)
	}

	code, bodyBytes := batch4EDoReq(t, http.MethodGet, env.ts.URL+"/api/v1/site?reveal=1", "", env.apiToken, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/site status=%d body=%s", code, string(bodyBytes))
	}
	body := string(bodyBytes)
	for _, secret := range []string{pathToken, shortQueryToken, unknownKeyToken, "cookieSecretValue12345"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %q leaked to API_TOKEN response: %s", secret, body)
		}
	}
	// 无害查询参数应保留
	if !strings.Contains(body, "isize=1") || !strings.Contains(body, "rows=50") || !strings.Contains(body, "cat=401") {
		t.Fatalf("non-sensitive RSS query parameters should remain intact: %s", body)
	}
}

// H20-R15-05: 合法新凭据包含连续星号时不得被误判为掩码占位符而静默丢弃；回传规范掩码仍保留旧凭据。
func TestBatch4E_MaskCheckDoesNotDropValidStarSecrets(t *testing.T) {
	env := startBatch4EAPIEnv(t, false)
	ctx := context.Background()

	oldCookie := "session=oldcookievalue123"
	oldRSS := "https://sim.example.com/rss.php?rsskey=oldrsskey12345"
	oldAPIKey := "old-api-key-12345"
	oldToken := "old-token-12345"

	row, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimStarSecretSite",
		Domain:   "star.example.com",
		URL:      "https://star.example.com/",
		RSS:      oldRSS,
		Cookie:   oldCookie,
		APIKey:   oldAPIKey,
		Token:    oldToken,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite: %v", err)
	}

	// 1. 回传后端生成的规范脱敏值时，应保留旧值不覆盖
	maskedRSS := maskSensitiveURLCredentials(oldRSS)
	code, body := batch4EDoReq(t, http.MethodPut, env.ts.URL+"/api/v1/site", env.adminJWT, "", map[string]any{
		"id":     row.ID,
		"cookie": config.MaskSecretValue(oldCookie),
		"rss":    maskedRSS,
		"apikey": config.MaskSecretValue(oldAPIKey),
		"token":  config.MaskSecretValue(oldToken),
	})
	if code != http.StatusOK {
		t.Fatalf("PUT masked values status=%d body=%s", code, string(body))
	}
	kept, _ := env.db.GetSiteByID(ctx, row.ID)
	if kept.Cookie != oldCookie || kept.RSS != oldRSS || kept.APIKey != oldAPIKey || kept.Token != oldToken {
		t.Fatalf("canonical masked values should preserve existing secrets, got=%+v", kept)
	}

	// 2. 提交含连续星号的合法新凭据时，必须正常落库
	newCookie := "session=abc******def123"
	newRSS := "https://sim.example.com/rss.php?rsskey=newkey****9876"
	newAPIKey := "newapi******key9876"
	newToken := "newtok******oken9876"
	code, body = batch4EDoReq(t, http.MethodPut, env.ts.URL+"/api/v1/site", env.adminJWT, "", map[string]any{
		"id":     row.ID,
		"cookie": newCookie,
		"rss":    newRSS,
		"apikey": newAPIKey,
		"token":  newToken,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT new star secrets status=%d body=%s", code, string(body))
	}
	after, _ := env.db.GetSiteByID(ctx, row.ID)
	if after.Cookie != newCookie || after.RSS != newRSS || after.APIKey != newAPIKey || after.Token != newToken {
		t.Fatalf("valid new secrets with asterisks were dropped: got=%+v", after)
	}
}

// H20-R15-06: 别名域名（sub.example.com -> canonical example.com）在统计、测活与熔断重置中统一归一化覆盖 canonical 键。
func TestBatch4E_AliasDomainNormalizesCircuitAndStatistics(t *testing.T) {
	env := startBatch4EAPIEnv(t, true)
	ctx := context.Background()

	row, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimAliasSite",
		Domain:   "sub.example.com",
		URL:      "https://sub.example.com/",
		Cookie:   "uid=10086; pass=secretcookievalue",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite: %v", err)
	}

	// 运行时搜索/RSS 在 canonical 域 example.com 上打开熔断
	const canonDomain = "example.com"
	env.sentinel.RecordFailure(ctx, canonDomain, "auth failed", true)
	if open, _ := env.sentinel.IsCircuitOpen(canonDomain, false); !open {
		t.Fatalf("expected circuit open on canonical %s", canonDomain)
	}

	// 1. /site/statistic 默认视图不得将 canonical 熔断误当孤儿隐藏
	code, statBody := batch4EDoReq(t, http.MethodGet, env.ts.URL+"/api/v1/site/statistic", env.adminJWT, "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /site/statistic status=%d body=%s", code, string(statBody))
	}
	var stats []siteStatisticAPIItem
	if err := json.Unmarshal(statBody, &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	foundOpen := false
	for _, st := range stats {
		if st.Domain == "sub.example.com" && st.CircuitOpen {
			foundOpen = true
		}
	}
	if !foundOpen {
		t.Fatalf("expected canonical circuit open to surface on alias site statistics, got=%s", string(statBody))
	}

	// 2. 手动测活成功后应同时清除 canonical 域熔断
	code, testBody := batch4EDoReq(t, http.MethodGet, fmt.Sprintf("%s/api/v1/site/test/%d", env.ts.URL, row.ID), env.adminJWT, "", nil)
	if code != http.StatusOK || !bytes.Contains(testBody, []byte(`"success":true`)) {
		t.Fatalf("GET /site/test failed: status=%d body=%s", code, string(testBody))
	}
	if open, _ := env.sentinel.IsCircuitOpen(canonDomain, false); open {
		t.Fatalf("manual liveness succeeded but canonical circuit %s remained OPEN", canonDomain)
	}

	// 3. 再次在 canonical 域触发熔断，调用 POST /site/circuit/reset 按站点 ID 重置必须清除 canonical 熔断
	env.sentinel.RecordFailure(ctx, canonDomain, "auth failed again", true)
	if open, _ := env.sentinel.IsCircuitOpen(canonDomain, false); !open {
		t.Fatalf("expected circuit re-opened on canonical %s", canonDomain)
	}
	code, resetBody := batch4EDoReq(t, http.MethodPost, env.ts.URL+"/api/v1/site/circuit/reset", env.adminJWT, "", map[string]any{"id": row.ID})
	if code != http.StatusOK {
		t.Fatalf("POST /site/circuit/reset status=%d body=%s", code, string(resetBody))
	}
	if open, _ := env.sentinel.IsCircuitOpen(canonDomain, false); open {
		t.Fatalf("circuit reset by site id did not clear canonical circuit %s", canonDomain)
	}
}

// H20-R15-09: 删除全部站点后默认 /site/statistic 返回空集合，同时保留 include_orphans=true 历史查询能力。
func TestBatch4E_EmptyActiveSitesHidesOrphanStatisticsByDefault(t *testing.T) {
	env := startBatch4EAPIEnv(t, false)
	ctx := context.Background()

	const goneDomain = "gone-orphan.example.com"
	row, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimOrphanSite",
		Domain:   goneDomain,
		URL:      "https://" + goneDomain + "/",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite: %v", err)
	}
	if err := env.db.RecordSiteStatistic(ctx, goneDomain, false, 3, "connection timeout"); err != nil {
		t.Fatalf("RecordSiteStatistic: %v", err)
	}
	env.sentinel.RecordFailure(ctx, goneDomain, "connection timeout", false)

	// 删除最后一个站点
	code, delBody := batch4EDoReq(t, http.MethodDelete, fmt.Sprintf("%s/api/v1/site/%d", env.ts.URL, row.ID), env.adminJWT, "", nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE site status=%d body=%s", code, string(delBody))
	}
	if st := env.sentinel.GetStatus(goneDomain); st.ConsecutiveFails != 0 || st.CircuitOpen {
		t.Fatalf("expected deleted site sentinel state cleared, got=%+v", st)
	}

	// 额外插入一条遗留孤儿统计行（验证 0 活跃站点时默认过滤仍然生效，且 include_orphans=true 可显式查回）
	const legacyOrphan = "legacy-orphan.example.com"
	if err := env.db.RecordSiteStatistic(ctx, legacyOrphan, false, 2, "legacy failure"); err != nil {
		t.Fatalf("RecordSiteStatistic legacy: %v", err)
	}

	code, defaultBody := batch4EDoReq(t, http.MethodGet, env.ts.URL+"/api/v1/site/statistic", env.adminJWT, "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /site/statistic status=%d body=%s", code, string(defaultBody))
	}
	var defaultStats []siteStatisticAPIItem
	if err := json.Unmarshal(defaultBody, &defaultStats); err != nil {
		t.Fatalf("unmarshal default stats: %v", err)
	}
	if len(defaultStats) != 0 {
		t.Fatalf("expected empty default /site/statistic when 0 active sites, got %d items: %s", len(defaultStats), string(defaultBody))
	}

	// include_orphans=true 仍可查询遗留孤儿统计
	code, orphanBody := batch4EDoReq(t, http.MethodGet, env.ts.URL+"/api/v1/site/statistic?include_orphans=true", env.adminJWT, "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /site/statistic?include_orphans=true status=%d body=%s", code, string(orphanBody))
	}
	if !strings.Contains(string(orphanBody), legacyOrphan) {
		t.Fatalf("expected include_orphans=true to include legacy orphan %s, got=%s", legacyOrphan, string(orphanBody))
	}
}

// H20-R11-02: GET /api/v1/site/resource/{id} 拦截直连/代理 302 重定向内网/IMDS 与直连 IMDS/非规范 IP，同时兼容已配置本地仿真站点。
func TestBatch4E_SiteResourceRSSRedirectAndIMDSSSRFBlocked(t *testing.T) {
	notify.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { notify.SetAllowedPrivateRangesResolver(nil) })

	env := startBatch4EAPIEnv(t, false)
	ctx := context.Background()

	var internalHits atomic.Int64
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		internalHits.Add(1)
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("INTERNAL_SECRET"))
	}))
	defer internalSrv.Close()

	// 1. 直连 302 重定向到不同回环端口必须被拦截
	redirectRSSSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalSrv.URL+"/latest/meta-data/", http.StatusFound)
	}))
	defer redirectRSSSrv.Close()

	siteDirect, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimDirectRedirectRSS",
		Domain:   "direct-rss.example.com",
		URL:      "https://direct-rss.example.com",
		RSS:      redirectRSSSrv.URL + "/rss.xml",
		Public:   1,
		Proxy:    0,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite direct: %v", err)
	}

	code, body := batch4EDoReq(t, http.MethodGet, fmt.Sprintf("%s/api/v1/site/resource/%d", env.ts.URL, siteDirect.ID), env.adminJWT, "", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502 on blocked 302 redirect, got %d body=%s", code, string(body))
	}
	if internalHits.Load() != 0 {
		t.Fatalf("direct 302 SSRF hit internal service %d times", internalHits.Load())
	}

	// 2. 代理模式 302 重定向到回环地址同样必须被拦截
	var proxyInitialHits atomic.Int64
	var proxyRedirectedToInternal atomic.Int64
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.String()
		if strings.Contains(target, "proxy-rss.example.com") {
			proxyInitialHits.Add(1)
			http.Redirect(w, r, internalSrv.URL+"/internal-via-proxy", http.StatusFound)
			return
		}
		if strings.Contains(target, internalSrv.Listener.Addr().String()) {
			proxyRedirectedToInternal.Add(1)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer proxySrv.Close()

	if err := env.db.SetConfig(ctx, config.EnvConfigKeyPrefix+"PROXY_HOST", proxySrv.URL); err != nil {
		t.Fatalf("SetConfig PROXY_HOST: %v", err)
	}
	siteProxy, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimProxyRedirectRSS",
		Domain:   "proxy-rss.example.com",
		URL:      "https://proxy-rss.example.com",
		RSS:      "http://proxy-rss.example.com/rss.xml",
		Public:   1,
		Proxy:    1,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite proxy: %v", err)
	}

	code, body = batch4EDoReq(t, http.MethodGet, fmt.Sprintf("%s/api/v1/site/resource/%d", env.ts.URL, siteProxy.ID), env.adminJWT, "", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502 on blocked proxied 302 redirect, got %d body=%s", code, string(body))
	}
	if proxyInitialHits.Load() != 1 || proxyRedirectedToInternal.Load() != 0 {
		t.Fatalf("proxy mode 302 SSRF was not blocked: initial=%d internalRedirect=%d", proxyInitialHits.Load(), proxyRedirectedToInternal.Load())
	}

	// 3. 直连 IMDS (169.254.169.254) 与非规范 IPv4 (0x7f000001) 在请求前立即阻断
	for idx, badRSS := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://0x7f000001/rss.xml",
	} {
		imdsSite, err := env.db.UpsertSite(ctx, &db.SiteRow{
			Name:     fmt.Sprintf("SimIMDS%d", idx),
			Domain:   fmt.Sprintf("imds-%d.example.com", idx),
			URL:      fmt.Sprintf("https://imds-%d.example.com", idx),
			RSS:      badRSS,
			Public:   1,
			Proxy:    0,
			IsActive: true,
		})
		if err != nil {
			t.Fatalf("UpsertSite imds: %v", err)
		}
		code, body = batch4EDoReq(t, http.MethodGet, fmt.Sprintf("%s/api/v1/site/resource/%d", env.ts.URL, imdsSite.ID), env.adminJWT, "", nil)
		if code != http.StatusBadGateway || !strings.Contains(string(body), "拒绝") {
			t.Fatalf("expected SSRF block for %s, got status=%d body=%s", badRSS, code, string(body))
		}
	}

	// 4. DB 已配置的本地仿真站点正常拉取合法 RSS 保持兼容
	localSimRSS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>Sim.Local.Movie.2026.1080p</title><enclosure url="https://sim.example.com/1.torrent" length="2147483648"/></item></channel></rss>`))
	}))
	defer localSimRSS.Close()

	siteLocalSim, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "SimLocalRSS",
		Domain:   "local-sim.example.com",
		URL:      "https://local-sim.example.com",
		RSS:      localSimRSS.URL + "/rss.xml",
		Public:   1,
		Proxy:    0,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite local sim: %v", err)
	}
	code, body = batch4EDoReq(t, http.MethodGet, fmt.Sprintf("%s/api/v1/site/resource/%d", env.ts.URL, siteLocalSim.ID), env.adminJWT, "", nil)
	if code != http.StatusOK || !strings.Contains(string(body), "Sim.Local.Movie.2026.1080p") {
		t.Fatalf("expected configured local simulation RSS site to work, got status=%d body=%s", code, string(body))
	}
}

// H20-R11-03: 普通成员请求 GET /api/v1/subscribe/history/{type} 仅限查询本人历史，管理员可查全站历史。
func TestBatch4E_SubscribeHistoryIsolatedPerNonAdminUser(t *testing.T) {
	env := startBatch4EAPIEnv(t, false)
	ctx := context.Background()

	pwHash, err := auth.HashPassword("MemberPass!2026")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.CreateUser(ctx, &db.User{
		Name:           "alice_member",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := env.db.Exec(ctx, `
		INSERT INTO subscribehistory (name, year, type, tmdbid, season, date, username)
		VALUES ('Alice Own Show', '2025', '电视剧', 11111, 1, '2026-01-01 10:00:00', 'alice_member'),
		       ('Bob Private Show', '2026', '电视剧', 99999, 3, '2026-02-02 22:00:00', 'bob_admin_user')`); err != nil {
		t.Fatalf("insert subscribehistory: %v", err)
	}

	aliceJWT := batch4ELogin(t, env.ts.URL, "alice_member", "MemberPass!2026")

	for _, path := range []string{"/api/v1/subscribe/history/all", "/api/v1/subscribe/history/tv"} {
		code, bodyBytes := batch4EDoReq(t, http.MethodGet, env.ts.URL+path, aliceJWT, "", nil)
		body := string(bodyBytes)
		if code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, code, body)
		}
		if !strings.Contains(body, "Alice Own Show") {
			t.Fatalf("member should see own subscribe history on %s, body=%s", path, body)
		}
		if strings.Contains(body, "Bob Private Show") || strings.Contains(body, "bob_admin_user") {
			t.Fatalf("member leaked other user's subscribe history on %s: %s", path, body)
		}
	}

	// 管理员仍可查看全站所有用户历史
	code, adminBody := batch4EDoReq(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/history/all", env.adminJWT, "", nil)
	if code != http.StatusOK || !strings.Contains(string(adminBody), "Alice Own Show") || !strings.Contains(string(adminBody), "Bob Private Show") {
		t.Fatalf("admin should see all subscribe history, status=%d body=%s", code, string(adminBody))
	}
}

// H20-R11-04: API_TOKEN 访问本地存储 POST /api/v1/storage/mkdir 必须返回 403 拒绝且不创建宿主机目录；交互管理员仍可正常创建。
func TestBatch4E_APITokenForbiddenOnLocalStorageMkdir(t *testing.T) {
	env := startBatch4EAPIEnv(t, false)
	baseDir := t.TempDir()

	// 1. API_TOKEN -> 403 且宿主机未创建目录
	deniedDir := filepath.Join(baseDir, "api_token_denied_dir")
	code, body := batch4EDoReq(t, http.MethodPost, env.ts.URL+"/api/v1/storage/mkdir", "", env.apiToken, map[string]any{
		"storage": "local",
		"path":    baseDir,
		"name":    "api_token_denied_dir",
	})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for API_TOKEN local storage/mkdir, got %d body=%s", code, string(body))
	}
	if _, err := os.Stat(deniedDir); !os.IsNotExist(err) {
		t.Fatalf("local directory must not be created when API_TOKEN is denied, stat err=%v", err)
	}

	// 2. 交互式管理员 JWT -> 200 且正常创建目录
	allowedDir := filepath.Join(baseDir, "admin_allowed_dir")
	code, body = batch4EDoReq(t, http.MethodPost, env.ts.URL+"/api/v1/storage/mkdir", env.adminJWT, "", map[string]any{
		"storage": "local",
		"path":    baseDir,
		"name":    "admin_allowed_dir",
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 for interactive admin local storage/mkdir, got %d body=%s", code, string(body))
	}
	if fi, err := os.Stat(allowedDir); err != nil || !fi.IsDir() {
		t.Fatalf("expected interactive admin local mkdir to create directory, stat err=%v", err)
	}
}
