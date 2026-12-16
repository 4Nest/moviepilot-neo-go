package chain

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type ccRoundTripFunc func(req *http.Request) (*http.Response, error)

func (f ccRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeEncryptedCCEnvelope(t *testing.T, uuid, pass, ua string, cookieData map[string][]map[string]string) []byte {
	t.Helper()
	plainBytes, err := json.Marshal(map[string]any{
		"cookie_data": cookieData,
		"user_agent":  ua,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum([]byte(uuid + "-" + pass))
	key := []byte(hex.EncodeToString(sum[:])[:16])
	enc, err := indexer.EncryptCryptoJSAESCBC(plainBytes, key, []byte("12345678"))
	if err != nil {
		t.Fatal(err)
	}
	envBytes, err := json.Marshal(map[string]string{"encrypted": enc, "user_agent": ua})
	if err != nil {
		t.Fatal(err)
	}
	return envBytes
}

func newTestAuthenticatedManager(t *testing.T, reg *indexer.BundleRegistry) *indexer.SiteAuthManager {
	t.Helper()
	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "test-cc-autocreate-secret",
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			return indexer.DiagOK, "ok"
		},
	})
	if res := authMgr.Authenticate(context.Background(), indexer.UserSiteAuthParams{
		Site:   "mteam",
		Params: indexer.FlexStringMap{"apikey": "valid-test-key"},
	}); !res.Success || res.AuthLevel < 2 {
		t.Fatalf("测试预认证应解锁 auth_level=2: %+v", res)
	}
	return authMgr
}

func TestSiteChain_CookieCloudAutoCreateDedupAndIdempotency(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "mp.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	authMgr := newTestAuthenticatedManager(t, reg)
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	uuid, pass := "auto-cc-uuid", "auto-cc-pass"
	envBytes := makeEncryptedCCEnvelope(t, uuid, pass, "Browser-CC-UA/2.0", map[string][]map[string]string{
		"audiences.me": {
			{"domain": ".audiences.me", "name": "c_secure_uid", "value": "SECRET_AUD_UID"},
		},
		"0ff.cc": {
			{"domain": ".0ff.cc", "name": "cf_clearance", "value": "SECRET_OFF_CF"},
		},
		"pt.0ff.cc": {
			{"domain": "pt.0ff.cc", "name": "c_secure_uid", "value": "SECRET_OFF_UID"},
		},
		// 同站新旧双域名同时存在时必须去重，仅建一个规范站点
		"hdsky.me": {
			{"domain": ".hdsky.me", "name": "c_secure_uid", "value": "OLD_HDSKY"},
		},
		"hdsky.my": {
			{"domain": ".hdsky.my", "name": "c_secure_uid", "value": "NEW_HDSKY"},
		},
		// 三级私有站不能被父域公开站 dmhy.org 吃掉
		"u2.dmhy.org": {
			{"domain": "u2.dmhy.org", "name": "nexusphp_u2", "value": "SECRET_U2"},
		},
		// 公开站
		"mikanani.me": {
			{"domain": ".mikanani.me", "name": "mikan_pref", "value": "1"},
		},
		// 失效 Cookie（返回登录表单）-> 不建站，计入 FailedDomains
		"chdbits.co": {
			{"domain": ".chdbits.co", "name": "c_secure_uid", "value": "EXPIRED_CHD"},
		},
		// Cloudflare 质询拦截 -> 不建站，计入 FailedDomains
		"ourbits.club": {
			{"domain": ".ourbits.club", "name": "c_secure_uid", "value": "CF_BLOCKED"},
		},
		// 命中黑名单 -> 跳过不建站
		"springsunday.net": {
			{"domain": ".springsunday.net", "name": "c_secure_uid", "value": "SSD_BL"},
		},
		// 非 PT 目录网站 -> 静默忽略
		"github.com": {
			{"domain": ".github.com", "name": "user_session", "value": "GH_IGNORE"},
		},
	})

	mockHTTP := &http.Client{
		Transport: ccRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mkResp := func(code int, body string, hdr map[string]string) *http.Response {
				h := make(http.Header)
				h.Set("Content-Type", "text/html; charset=utf-8")
				for k, v := range hdr {
					h.Set(k, v)
				}
				return &http.Response{
					StatusCode: code,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}
			}
			host := strings.ToLower(req.URL.Hostname())
			if host == "cc.local" && req.URL.Path == "/get/"+uuid {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(envBytes)),
					Request:    req,
				}, nil
			}
			ck := req.Header.Get("Cookie")
			switch host {
			case "audiences.me":
				if strings.Contains(ck, "SECRET_AUD_UID") {
					return mkResp(200, `<html><body><div id="info_block"><a href="userdetails.php?id=101">aud_user</a><a href="logout.php">退出</a> 上传量: 10 GB 下载量: 1 GB</div></body></html>`, nil), nil
				}
			case "pt.0ff.cc":
				if strings.Contains(ck, "SECRET_OFF_UID") && strings.Contains(ck, "cf_clearance=SECRET_OFF_CF") {
					return mkResp(200, `<html><body><a href="userdetails.php?id=202">off_user</a><a href="logout.php">退出</a></body></html>`, nil), nil
				}
			case "hdsky.my":
				if strings.Contains(ck, "NEW_HDSKY") {
					return mkResp(200, `<html><body><a href="userdetails.php?id=303">sky_user</a><a href="logout.php">退出</a></body></html>`, nil), nil
				}
			case "u2.dmhy.org":
				if strings.Contains(ck, "SECRET_U2") {
					return mkResp(200, `<html><body><a href="userdetails.php?id=404">u2_user</a><a href="logout.php">退出</a></body></html>`, nil), nil
				}
			case "mikanani.me":
				return mkResp(200, `<html><body><title>Mikan Project</title></body></html>`, nil), nil
			case "ptchdbits.co", "chdbits.co":
				return mkResp(200, `<html><body><form action="takelogin.php"><input type="password" name="password"/></form></body></html>`, nil), nil
			case "ourbits.club":
				return mkResp(403, `<html><head><title>Just a moment...</title></head><body>cloudflare</body></html>`, map[string]string{"CF-Ray": "abc"}), nil
			}
			return mkResp(404, "not found", nil), nil
		}),
	}

	siteRepo := NewDBSiteRepository(database).WithBundleRegistry(reg)
	udEng := indexer.NewUserDataEngine(mockHTTP)
	sc := NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(nil), udEng, siteRepo)
	sc.SetHTTPClient(mockHTTP)
	sc.SetLogger(logMgr.Logger(domain.ScopeSearch))

	ccCfg := indexer.CookieCloudConfig{
		ServerURL: "http://cc.local",
		UUID:      uuid,
		Password:  pass,
	}
	rep, err := sc.SyncCookieCloudWithOptions(ctx, ccCfg, CookieCloudSyncOptions{
		Blacklist:     []string{"springsunday.net"},
		OnlyOnInvalid: true,
	})
	if err != nil {
		t.Fatalf("首次自动建站同步失败: %v", err)
	}

	wantAdded := map[string]bool{
		"audiences.me": true,
		"0ff.cc":       true,
		"hdsky.my":     true,
		"u2.dmhy.org":  true,
		"mikanani.me":  true,
	}
	if len(rep.CreatedDomains) != len(wantAdded) {
		t.Fatalf("期望自动新增 %d 个站点，实际 CreatedDomains=%v FailedDomains=%v", len(wantAdded), rep.CreatedDomains, rep.FailedDomains)
	}
	for _, dom := range rep.CreatedDomains {
		if !wantAdded[dom] {
			t.Fatalf("出现非预期自动新增站点: %q (all=%v)", dom, rep.CreatedDomains)
		}
	}
	if len(rep.FailedDomains) != 2 {
		t.Fatalf("期望 chdbits.co 与 ourbits.club 校验失败，实际 FailedDomains=%v", rep.FailedDomains)
	}
	if len(rep.SkippedBlacklisted) != 1 || rep.SkippedBlacklisted[0] != "springsunday.net" {
		t.Fatalf("期望 springsunday.net 计入黑名单跳过，实际=%v", rep.SkippedBlacklisted)
	}

	// 验证落库数据完整性
	rows, err := database.ListSites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(wantAdded) {
		t.Fatalf("数据库应落库 %d 个站点，实际 %d", len(wantAdded), len(rows))
	}
	byDomain := make(map[string]db.SiteRow, len(rows))
	for _, r := range rows {
		byDomain[r.Domain] = r
	}
	offSite, ok := byDomain["0ff.cc"]
	if !ok {
		t.Fatalf("缺少 0ff.cc 落库记录: %+v", byDomain)
	}
	if offSite.URL != "https://pt.0ff.cc/" || !strings.Contains(offSite.Cookie, "SECRET_OFF_UID") || !strings.Contains(offSite.Cookie, "cf_clearance=SECRET_OFF_CF") || offSite.UA != "Browser-CC-UA/2.0" || !offSite.IsActive {
		t.Fatalf("0ff.cc 落库字段异常: %+v", offSite)
	}
	if mikan := byDomain["mikanani.me"]; mikan.Public != 1 || mikan.RSS == "" {
		t.Fatalf("公开站 mikanani.me 应设置 public=1 并自动回填默认 RSS，实际=%+v", mikan)
	}

	// 验证日志严禁泄露 Cookie 明文
	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range qRes.Items {
		if strings.Contains(rec.Message, "SECRET_AUD_UID") || strings.Contains(rec.Message, "SECRET_OFF_CF") || strings.Contains(rec.Message, "SECRET_U2") {
			t.Fatalf("日志严禁泄露 Cookie 明文: %+v", rec)
		}
	}

	// 幂等性校验：紧接着执行第二次同步，不应重复建站，健康站应跳过覆盖
	rep2, err := sc.SyncCookieCloudWithOptions(ctx, ccCfg, CookieCloudSyncOptions{
		Blacklist:     []string{"springsunday.net"},
		OnlyOnInvalid: true,
	})
	if err != nil {
		t.Fatalf("二次同步失败: %v", err)
	}
	if len(rep2.CreatedDomains) != 0 || len(rep2.UpdatedDomains) != 0 {
		t.Fatalf("二次同步不应重复新增或误覆盖健康站点: added=%v updated=%v", rep2.CreatedDomains, rep2.UpdatedDomains)
	}
	rows2, _ := database.ListSites(ctx)
	if len(rows2) != len(wantAdded) {
		t.Fatalf("二次同步后数据库站点数应保持 %d，实际 %d", len(wantAdded), len(rows2))
	}
}

func TestSiteChain_CookieCloudUpdatesInactiveAndRespectsAuthAndProxyFallback(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "mp2.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	siteRepo := NewDBSiteRepository(database).WithBundleRegistry(reg)

	// 1. 预置一个停用站点 audiences.me 与一个手动按子域添加的启用站点 pt.0ff.cc
	inactiveRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "我的观众",
		Domain:   "audiences.me",
		URL:      "https://audiences.me/",
		Cookie:   "old_cookie",
		UA:       "Saved-UA",
		IsActive: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	manualSubRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "手动自由农场",
		Domain:   "pt.0ff.cc",
		URL:      "https://pt.0ff.cc/",
		Cookie:   "",
		IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	uuid, pass := "edge-cc-uuid", "edge-cc-pass"
	envBytes := makeEncryptedCCEnvelope(t, uuid, pass, "", map[string][]map[string]string{
		"audiences.me": {{"domain": ".audiences.me", "name": "c_secure_uid", "value": "FRESH_INACTIVE"}},
		"pt.0ff.cc":    {{"domain": "pt.0ff.cc", "name": "c_secure_uid", "value": "FRESH_MANUAL_SUB"}},
		"mikanani.me":  {{"domain": ".mikanani.me", "name": "mikan", "value": "ok"}},
		"hdsky.my":     {{"domain": ".hdsky.my", "name": "c_secure_uid", "value": "PROXY_ONLY_SKY"}},
	})

	// 2. 先测未认证（authLevel=1）：仅公开站 mikanani.me 自动建站，私有站跳过并记录 SkippedUnauthDomains
	unauthMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "test-unauth-secret",
	})
	var receivedUA string
	directTransport := ccRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		host := strings.ToLower(req.URL.Hostname())
		if host == "cc.local" && req.URL.Path == "/get/"+uuid {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(envBytes)),
				Request:    req,
			}, nil
		}
		if host == "mikanani.me" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader(`<html><body>mikan</body></html>`)),
				Request:    req,
			}, nil
		}
		if host == "audiences.me" {
			receivedUA = req.Header.Get("User-Agent")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader(`<html><body><a href="logout.php">退出</a></body></html>`)),
				Request:    req,
			}, nil
		}
		// hdsky.my 直连模拟网络不可达，触发代理回退
		if host == "hdsky.my" {
			return nil, errors.New("dial tcp: i/o timeout")
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	directCli := &http.Client{Transport: directTransport}

	scUnauth := NewSiteChain(reg, unauthMgr, nil, nil, siteRepo)
	scUnauth.SetHTTPClient(directCli)
	repUnauth, err := scUnauth.SyncCookieCloudWithOptions(ctx, indexer.CookieCloudConfig{
		ServerURL: "http://cc.local",
		UUID:      uuid,
		Password:  pass,
	}, CookieCloudSyncOptions{OnlyOnInvalid: true})
	if err != nil {
		t.Fatalf("未认证同步不应报错: %v", err)
	}
	if len(repUnauth.CreatedDomains) != 1 || repUnauth.CreatedDomains[0] != "mikanani.me" {
		t.Fatalf("未认证时仅应自动新增公开站 mikanani.me，实际=%v", repUnauth.CreatedDomains)
	}
	if len(repUnauth.SkippedUnauthDomains) < 1 {
		t.Fatalf("未认证时私有站应计入 SkippedUnauthDomains，实际=%+v", repUnauth)
	}
	// 手动子域站点 pt.0ff.cc 属于已有启用站点，应正常更新且不重复建 0ff.cc
	updatedManual, _ := database.GetSiteByID(ctx, manualSubRow.ID)
	if !strings.Contains(updatedManual.Cookie, "FRESH_MANUAL_SUB") {
		t.Fatalf("已有子域启用站 pt.0ff.cc 应更新 Cookie，实际=%+v", updatedManual)
	}

	// 3. 完成站点认证并开启本地 HTTP 代理：
	//    - 停用站 audiences.me 沿用 Saved-UA 验证并更新原记录（保持 is_active=false，不重复新增）；
	//    - hdsky.my 直连超时后自动走代理成功并写入 proxy=1；
	//    - pt.0ff.cc 不会重复生成 0ff.cc。
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Host, "hdsky.my") && strings.Contains(r.Header.Get("Cookie"), "PROXY_ONLY_SKY") {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><a href="logout.php">退出</a></body></html>`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	// 使用 http:// 目标覆盖测试代理回退（httptest proxy 处理明文 HTTP 转发无需 CONNECT 隧道）
	hotDir := t.TempDir()
	hotSitesDir := filepath.Join(hotDir, "sites")
	_ = writeHotOverlayForTest(t, hotSitesDir, map[string]*indexer.SiteDefinition{
		"hdsky.my": {
			ID:     "hdsky",
			Name:   "天空",
			Domain: "hdsky.my",
			URL:    "http://hdsky.my/",
			Public: false,
			Schema: "NexusPhp",
		},
	})
	regHot, err := indexer.NewBundleRegistry(hotDir)
	if err != nil {
		t.Fatal(err)
	}
	authMgr := newTestAuthenticatedManager(t, regHot)
	scAuth := NewSiteChain(regHot, authMgr, nil, nil, siteRepo)
	scAuth.SetHTTPClient(directCli)

	repAuth, err := scAuth.SyncCookieCloudWithOptions(ctx, indexer.CookieCloudConfig{
		ServerURL: "http://cc.local",
		UUID:      uuid,
		Password:  pass,
	}, CookieCloudSyncOptions{
		OnlyOnInvalid: true,
		ProxyURL:      proxySrv.URL,
	})
	if err != nil {
		t.Fatalf("认证后同步失败: %v", err)
	}
	if receivedUA != "Saved-UA" {
		t.Fatalf("停用站点 CookieCloud 无 UA 时应沿用已保存 UA=Saved-UA，实际=%q", receivedUA)
	}
	gotInactive, _ := database.GetSiteByID(ctx, inactiveRow.ID)
	if gotInactive == nil || gotInactive.IsActive || !strings.Contains(gotInactive.Cookie, "FRESH_INACTIVE") || gotInactive.UA != "Saved-UA" {
		t.Fatalf("停用站点应原位更新 Cookie 且保持停用状态，实际=%+v", gotInactive)
	}
	if len(repAuth.CreatedDomains) != 1 || repAuth.CreatedDomains[0] != "hdsky.my" {
		t.Fatalf("期望仅新增走代理回退的 hdsky.my，实际 added=%v failed=%v", repAuth.CreatedDomains, repAuth.FailedDomains)
	}
	allRows, _ := database.ListSites(ctx)
	var skyRow *db.SiteRow
	audCount, offCount := 0, 0
	for i := range allRows {
		switch allRows[i].Domain {
		case "hdsky.my":
			skyRow = &allRows[i]
		case "audiences.me":
			audCount++
		case "0ff.cc", "pt.0ff.cc":
			offCount++
		}
	}
	if skyRow == nil || skyRow.Proxy != 1 || !skyRow.IsActive {
		t.Fatalf("代理回退新增的 hdsky.my 应写入 proxy=1 且 is_active=true，实际=%+v", skyRow)
	}
	if audCount != 1 {
		t.Fatalf("停用站点 audiences.me 不得重复新增，实际数量=%d", audCount)
	}
	if offCount != 1 {
		t.Fatalf("已有子域启用站 pt.0ff.cc 不得再重复生成 0ff.cc，实际数量=%d", offCount)
	}
}

func writeHotOverlayForTest(t *testing.T, dir string, overrides map[string]*indexer.SiteDefinition) error {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ov := indexer.HotOverlayConfig{
		Version:   "test-overlay",
		Overrides: overrides,
	}
	raw, err := json.Marshal(ov)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "neo.sites.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return nil
}

// TestSiteChain_CookieCloudRealTimeoutProxyFallbackAndProxyLiveness 回归 P0-1 & P1-5：
// 直连真实超时后，代理重试仍享有独立超时预算成功建站（proxy=1），且二次 OnlyOnInvalid 同步通过代理测活保持健康。
func TestSiteChain_CookieCloudRealTimeoutProxyFallbackAndProxyLiveness(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "timeout.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Host, "hdsky.my") && strings.Contains(r.Header.Get("Cookie"), "SKY_TIMEOUT_CK") {
			proxyHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><div id="info_block"><a href="userdetails.php?id=777">sky_proxy</a><a href="logout.php">退出</a> 上传量: 50 GB 下载量: 5 GB</div></body></html>`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	hotDir := t.TempDir()
	_ = writeHotOverlayForTest(t, filepath.Join(hotDir, "sites"), map[string]*indexer.SiteDefinition{
		"hdsky.my": {ID: "hdsky", Name: "天空", Domain: "hdsky.my", URL: "http://hdsky.my/", Public: false, Schema: "NexusPhp"},
	})
	reg, err := indexer.NewBundleRegistry(hotDir)
	if err != nil {
		t.Fatal(err)
	}
	authMgr := newTestAuthenticatedManager(t, reg)

	uuid, pass := "timeout-uuid", "timeout-pass"
	envBytes := makeEncryptedCCEnvelope(t, uuid, pass, "Timeout-UA/1.0", map[string][]map[string]string{
		"hdsky.my": {{"domain": ".hdsky.my", "name": "c_secure_uid", "value": "SKY_TIMEOUT_CK"}},
	})

	// 直连模拟真实网络阻塞直至 attemptCtx 超时（80ms），验证代理重试拥有全新独立超时预算而非继承已过期 ctx
	slowDirectCli := &http.Client{
		Timeout: 80 * time.Millisecond,
		Transport: ccRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.EqualFold(req.URL.Hostname(), "cc.local") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(envBytes)),
					Request:    req,
				}, nil
			}
			// 阻塞等待请求自身的超时上下文到期（真实模拟 TCP 黑洞超时）
			<-req.Context().Done()
			return nil, req.Context().Err()
		}),
	}

	siteRepo := NewDBSiteRepository(database).WithBundleRegistry(reg)
	sc := NewSiteChain(reg, authMgr, nil, indexer.NewUserDataEngine(slowDirectCli), siteRepo)
	sc.SetHTTPClient(slowDirectCli)

	ccCfg := indexer.CookieCloudConfig{ServerURL: "http://cc.local", UUID: uuid, Password: pass}
	opts := CookieCloudSyncOptions{OnlyOnInvalid: true, ProxyURL: proxySrv.URL}

	rep1, err := sc.SyncCookieCloudWithOptions(ctx, ccCfg, opts)
	if err != nil {
		t.Fatalf("直连超时回退代理建站失败: %v", err)
	}
	if len(rep1.CreatedDomains) != 1 || rep1.CreatedDomains[0] != "hdsky.my" {
		t.Fatalf("直连真实超时后应通过代理回退成功建站，实际 added=%v failed=%v", rep1.CreatedDomains, rep1.FailedDomains)
	}
	rows, _ := database.ListSites(ctx)
	if len(rows) != 1 || rows[0].Proxy != 1 {
		t.Fatalf("代理回退建站后应写入 proxy=1，实际=%+v", rows)
	}

	// 二次同步（OnlyOnInvalid=true）：应通过代理测活判定为健康（SkippedHealthy），而非直连超时误判覆写
	rep2, err := sc.SyncCookieCloudWithOptions(ctx, ccCfg, opts)
	if err != nil {
		t.Fatalf("二次代理测活同步失败: %v", err)
	}
	if len(rep2.SkippedHealthy) != 1 || rep2.SkippedHealthy[0] != "hdsky.my" || len(rep2.UpdatedDomains) != 0 {
		t.Fatalf("proxy=1 站点二次同步应经代理测活计入 SkippedHealthy，实际=%+v", rep2)
	}
	if proxyHits.Load() < 2 {
		t.Fatalf("期望建站与二次测活均命中代理（>=2次），实际=%d", proxyHits.Load())
	}
}

// TestSiteChain_CookieCloudSSRFAndRedirectGuard 回归 P0-2：
// 拦截热更/停用站内网 SSRF 地址、302 跳转云元数据 IMDS 及 302 跨域跳转外部停放页，且不经代理重试被拦截目标。
func TestSiteChain_CookieCloudSSRFAndRedirectGuard(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "ssrf.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 构造热更覆盖：一个直接指向 IMDS，另两个由 mock 返回 302 到内网/第三方域
	hotDir := t.TempDir()
	_ = writeHotOverlayForTest(t, filepath.Join(hotDir, "sites"), map[string]*indexer.SiteDefinition{
		"audiences.me": {ID: "audiences", Name: "观众IMDS", Domain: "audiences.me", URL: "http://169.254.169.254/latest/meta-data/", Public: false, Schema: "NexusPhp"},
		"hdsky.my":     {ID: "hdsky", Name: "天空302内网", Domain: "hdsky.my", URL: "https://hdsky.my/", Public: false, Schema: "NexusPhp"},
		"mikanani.me":  {ID: "mikanani", Name: "蜜柑302跨域", Domain: "mikanani.me", URL: "https://mikanani.me/", Public: true, Schema: "PublicRSS"},
	})
	reg, err := indexer.NewBundleRegistry(hotDir)
	if err != nil {
		t.Fatal(err)
	}
	authMgr := newTestAuthenticatedManager(t, reg)

	uuid, pass := "ssrf-uuid", "ssrf-pass"
	envBytes := makeEncryptedCCEnvelope(t, uuid, pass, "SSRF-UA/1.0", map[string][]map[string]string{
		"audiences.me": {{"domain": ".audiences.me", "name": "uid", "value": "1"}},
		"hdsky.my":     {{"domain": ".hdsky.my", "name": "uid", "value": "2"}},
		"mikanani.me":  {{"domain": ".mikanani.me", "name": "pref", "value": "3"}},
	})

	var hitRestrictedOrForeign atomic.Int32
	var proxyCalled atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalled.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<html><body><a href="logout.php">ok</a></body></html>`))
	}))
	defer proxySrv.Close()

	mockCli := &http.Client{
		Transport: ccRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			host := strings.ToLower(req.URL.Hostname())
			if host == "cc.local" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(envBytes)),
					Request:    req,
				}, nil
			}
			switch host {
			case "hdsky.my":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://127.0.0.1:8080/admin"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case "mikanani.me":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://evil-parked.example/landing"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			default:
				hitRestrictedOrForeign.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`<html><body><a href="logout.php">fake</a></body></html>`)),
					Request:    req,
				}, nil
			}
		}),
	}

	siteRepo := NewDBSiteRepository(database).WithBundleRegistry(reg)
	sc := NewSiteChain(reg, authMgr, nil, nil, siteRepo)
	sc.SetHTTPClient(mockCli)

	rep, err := sc.SyncCookieCloudWithOptions(ctx, indexer.CookieCloudConfig{
		ServerURL: "http://cc.local", UUID: uuid, Password: pass,
	}, CookieCloudSyncOptions{ProxyURL: proxySrv.URL})
	if err != nil {
		t.Fatalf("同步不应整体失败: %v", err)
	}
	if len(rep.CreatedDomains) != 0 || len(rep.FailedDomains) != 3 {
		t.Fatalf("3 个 SSRF/非法重定向候选均应被拦截，实际 added=%v failed=%v", rep.CreatedDomains, rep.FailedDomains)
	}
	if hitRestrictedOrForeign.Load() != 0 {
		t.Fatalf("受限 IP 或跨域重定向目标绝不能被发起请求，实际命中=%d", hitRestrictedOrForeign.Load())
	}
	if proxyCalled.Load() != 0 {
		t.Fatalf("被 SSRF/重定向安全策略拦截的站点绝不能走代理重试，实际代理命中=%d", proxyCalled.Load())
	}
}

// TestSiteChain_CookieCloudAliasDedupBlacklistInactiveIdempotencyAndConcurrency 回归 P0-3, P0-4, P1-1, P1-2, P1-4：
// 1. m-team.cc + m-team.io 新域胜出且新域 Cookie 覆盖旧域；hddolby.com + uhddolby.com 同 ID 仅建 1 站；
// 2. 停用站 hdsky.me 在黑名单中，CookieCloud 含别名 hdsky.my 时严禁绕过覆写；
// 3. 停用公开站跳过不写 Cookie；停用私有站二次同步幂等不重探不刷库；
// 4. 含密码输入框且含“上传量/做种数”公告数字的登录页绝不被 UserDataEngine 误判已登录；
// 5. 并发两次同步串行互斥，严禁写入重复站点。
func TestSiteChain_CookieCloudAliasDedupBlacklistInactiveIdempotencyAndConcurrency(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "reg.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	authMgr := newTestAuthenticatedManager(t, reg)
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	// 预置：停用且黑名单的旧别名站 hdsky.me、停用私有站 audiences.me、停用公开站 mikanani.me
	blInactive, _ := database.UpsertSite(ctx, &db.SiteRow{
		Name: "拉黑天空", Domain: "hdsky.me", URL: "https://hdsky.me/", Cookie: "KEEP_OLD_BL", IsActive: false,
	})
	audInactive, _ := database.UpsertSite(ctx, &db.SiteRow{
		Name: "停用观众", Domain: "audiences.me", URL: "https://audiences.me/", Cookie: "OLD_AUD", UA: "Saved-UA", IsActive: false,
	})
	pubInactive, _ := database.UpsertSite(ctx, &db.SiteRow{
		Name: "停用蜜柑", Domain: "mikanani.me", URL: "https://mikanani.me/", Cookie: "", Public: 1, IsActive: false,
	})

	uuid, pass := "reg-uuid", "reg-pass"
	envBytes := makeEncryptedCCEnvelope(t, uuid, pass, "Reg-UA/1.0", map[string][]map[string]string{
		"hdsky.my":     {{"domain": ".hdsky.my", "name": "c_secure_uid", "value": "SHOULD_NOT_OVERWRITE_BL"}},
		"audiences.me": {{"domain": ".audiences.me", "name": "c_secure_uid", "value": "NEW_AUD_IDEM"}},
		"mikanani.me":  {{"domain": ".mikanani.me", "name": "pref", "value": "SHOULD_SKIP_PUB"}},
		// m-team.cc (旧) + m-team.io (新) -> 应选 m-team.io 且 Cookie 取 NEW_MT
		"m-team.cc": {{"domain": ".m-team.cc", "name": "tp", "value": "OLD_MT"}},
		"m-team.io": {{"domain": ".m-team.io", "name": "tp", "value": "NEW_MT"}},
		// hddolby.com + uhddolby.com -> 同组 ID="hddolby"，仅建 1 站 hddolby.com
		"hddolby.com":  {{"domain": ".hddolby.com", "name": "c_secure_uid", "value": "DOLBY_MAIN"}},
		"uhddolby.com": {{"domain": ".uhddolby.com", "name": "c_secure_uid", "value": "DOLBY_ALIAS"}},
		// chdbits.co 返回带密码框 + 公告数字的登录页，测试 P1-2 不误判且不刷 WARN 日志
		"chdbits.co": {{"domain": ".chdbits.co", "name": "c_secure_uid", "value": "DEAD_CHD"}},
	})

	var audProbeHits, udExtraHits atomic.Int32
	mockCli := &http.Client{
		Transport: ccRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mk := func(body string) *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}
			}
			host := strings.ToLower(req.URL.Hostname())
			if host == "cc.local" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(envBytes)),
					Request:    req,
				}, nil
			}
			switch host {
			case "audiences.me":
				audProbeHits.Add(1)
				return mk(`<html><body><a href="logout.php">退出</a></body></html>`), nil
			case "xp.m-team.io":
				if strings.Contains(req.Header.Get("Cookie"), "tp=NEW_MT") {
					return mk(`<html><body><a href="logout.php">退出</a></body></html>`), nil
				}
				return mk(`<html><body>expired</body></html>`), nil
			case "www.hddolby.com", "hddolby.com":
				return mk(`<html><body><a href="logout.php">退出</a></body></html>`), nil
			case "ptchdbits.co", "chdbits.co":
				if strings.Contains(req.URL.Path, "index.php") {
					udExtraHits.Add(1)
				}
				// 包含 password 框且含“上传量/做种数”公告文字
				return mk(`<html><body><form action="/auth"><input type="password" name="secret_pwd"/></form><div>本站公告：上传量: 999 GB 下载量: 10 GB 做种数: 5</div></body></html>`), nil
			}
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}),
	}

	siteRepo := NewDBSiteRepository(database).WithBundleRegistry(reg)
	udEng := indexer.NewUserDataEngine(mockCli)
	sc := NewSiteChain(reg, authMgr, nil, udEng, siteRepo)
	sc.SetHTTPClient(mockCli)
	sc.SetLogger(logMgr.Logger(domain.ScopeSearch))

	ccCfg := indexer.CookieCloudConfig{ServerURL: "http://cc.local", UUID: uuid, Password: pass}
	opts := CookieCloudSyncOptions{
		Blacklist:     []string{"hdsky.me"},
		OnlyOnInvalid: true,
	}

	// 并发触发两次同步，验证互斥防重与全部业务规则
	var wg sync.WaitGroup
	errs := make([]error, 2)
	reps := make([]indexer.CookieCloudSyncReport, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			reps[idx], errs[idx] = sc.SyncCookieCloudWithOptions(ctx, ccCfg, opts)
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("并发同步 #%d 失败: %v", i, e)
		}
	}

	// 验证拉黑停用站 hdsky.me 未被 hdsky.my 绕过覆写
	gotBL, _ := database.GetSiteByID(ctx, blInactive.ID)
	if gotBL.Cookie != "KEEP_OLD_BL" {
		t.Fatalf("拉黑停用站 hdsky.me 被别名 hdsky.my 绕过覆写: %+v", gotBL)
	}
	// 验证停用公开站 mikanani.me 未被写入 Cookie
	gotPub, _ := database.GetSiteByID(ctx, pubInactive.ID)
	if gotPub.Cookie != "" {
		t.Fatalf("停用公开站 mikanani.me 不应写入 Cookie: %+v", gotPub)
	}
	// 验证停用私有站 audiences.me 已更新且二次并发幂等（只探测了 1 次！）
	gotAud, _ := database.GetSiteByID(ctx, audInactive.ID)
	if !strings.Contains(gotAud.Cookie, "NEW_AUD_IDEM") || gotAud.IsActive {
		t.Fatalf("停用私有站 audiences.me 应更新 Cookie 且保持停用: %+v", gotAud)
	}
	if audProbeHits.Load() != 1 {
		t.Fatalf("停用私有站二次同步应幂等跳过，不应重复探测，实际探测次数=%d", audProbeHits.Load())
	}

	// 验证 m-team.io 与 hddolby.com 均只建了 1 条记录，无重复，且 m-team 选了新域与新 Cookie
	allRows, _ := database.ListSites(ctx)
	mtRows, dolbyRows, chdRows := 0, 0, 0
	for _, r := range allRows {
		switch r.Domain {
		case "m-team.io", "m-team.cc":
			mtRows++
			if r.Domain != "m-team.io" || !strings.Contains(r.Cookie, "tp=NEW_MT") {
				t.Fatalf("m-team 应选择新域 m-team.io 及新域 Cookie，实际=%+v", r)
			}
		case "hddolby.com", "uhddolby.com":
			dolbyRows++
			if r.Domain != "hddolby.com" {
				t.Fatalf("hddolby 别名组应选择主域 hddolby.com，实际=%+v", r)
			}
		case "chdbits.co", "ptchdbits.co":
			chdRows++
		}
	}
	if mtRows != 1 || dolbyRows != 1 {
		t.Fatalf("并发与多别名去重失败: mtRows=%d dolbyRows=%d all=%+v", mtRows, dolbyRows, allRows)
	}
	if chdRows != 0 || udExtraHits.Load() != 0 {
		t.Fatalf("含密码框的登录页严禁建站或回退 UserDataEngine: chdRows=%d udExtraHits=%d", chdRows, udExtraHits.Load())
	}

	// 验证未刷出“用户数据刷新失败”误导日志
	qRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 100})
	for _, rec := range qRes.Items {
		if strings.Contains(rec.Message, "用户数据刷新失败") {
			t.Fatalf("CookieCloud 候选探测不应刷出业务级用户数据刷新失败日志: %+v", rec)
		}
	}
}
