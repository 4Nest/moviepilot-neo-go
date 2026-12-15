package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

type siteSecTestEnv struct {
	ts        *httptest.Server
	db        *db.DB
	adminJWT  string
	normalJWT string
	apiToken  string
	cleanup   func()
}

func newSiteSecurityTestEnv(t *testing.T) *siteSecTestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	apiTok := "site_sec_api_token_20261215"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "site_sec_jwt_secret_key_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "site_sec_res_secret_key_0123456789abcdef0123456789abcdef",
		APIToken:                         apiTok,
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := config.NewManager(boot, database)
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	userHash, err := auth.HashPassword("NormalUser123!")
	if err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "bt_user",
		HashedPassword: userHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Auth:   authSvc,
	})
	ts := httptest.NewServer(srv.Handler())

	login := func(username, password string) string {
		form := url.Values{"username": {username}, "password": {password}}
		resp, lErr := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
		if lErr != nil {
			t.Fatalf("login %s failed: %v", username, lErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("login %s status=%d body=%s", username, resp.StatusCode, string(raw))
		}
		var out struct {
			AccessToken string `json:"access_token"`
		}
		if dErr := json.NewDecoder(resp.Body).Decode(&out); dErr != nil {
			t.Fatalf("decode login %s failed: %v", username, dErr)
		}
		return out.AccessToken
	}

	return &siteSecTestEnv{
		ts:        ts,
		db:        database,
		adminJWT:  login("admin", "AdminPass123!"),
		normalJWT: login("bt_user", "NormalUser123!"),
		apiToken:  apiTok,
		cleanup: func() {
			ts.Close()
			_ = database.Close()
		},
	}
}

func (e *siteSecTestEnv) doJSON(t *testing.T, method, path string, headers map[string]string, payload any) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		switch v := payload.(type) {
		case string:
			bodyReader = strings.NewReader(v)
		case []byte:
			bodyReader = bytes.NewReader(v)
		default:
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal payload failed: %v", err)
			}
			bodyReader = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequest(method, e.ts.URL+path, bodyReader)
	if err != nil {
		t.Fatalf("new request failed: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do %s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	return resp, rawResp
}

// TestSitesSecurity_BUG007_URLSchemeWhitelistAndDomainValidation 验证站点创建/更新仅允许合法 http/https URL 与安全 domain。
func TestSitesSecurity_BUG007_URLSchemeWhitelistAndDomainValidation(t *testing.T) {
	env := newSiteSecurityTestEnv(t)
	defer env.cleanup()
	adminHdr := map[string]string{"Authorization": "Bearer " + env.adminJWT}

	badPayloads := []struct {
		desc    string
		payload map[string]any
	}{
		{"空 URL", map[string]any{"name": "Bad1", "url": ""}},
		{"javascript 伪协议", map[string]any{"name": "Bad2", "url": "javascript:alert(1)"}},
		{"大写混合 JAVASCRIPT 伪协议", map[string]any{"name": "Bad3", "url": "  JaVaScRiPt:alert(document.cookie) "}},
		{"data 伪协议", map[string]any{"name": "Bad4", "url": "data:text/html,<script>alert(1)</script>"}},
		{"file 协议", map[string]any{"name": "Bad5", "url": "file:///etc/passwd"}},
		{"ftp 协议", map[string]any{"name": "Bad6", "url": "ftp://ftp.example.com/pub"}},
		{"opaque http 伪协议", map[string]any{"name": "Bad7", "url": "http:javascript:alert(1)"}},
		{"内嵌空格控制字符 URL", map[string]any{"name": "Bad8", "url": "https://evil.example.com/a b"}},
		{"非法 RSS javascript URL", map[string]any{"name": "Bad9", "url": "https://good.example.com", "rss": "javascript:alert(1)"}},
		{"非法 RSS ftp URL", map[string]any{"name": "Bad10", "url": "https://good.example.com", "rss": "ftp://good.example.com/rss.xml"}},
		{"domain 注入 javascript:", map[string]any{"name": "Bad11", "url": "https://good.example.com", "domain": "javascript:alert(1)"}},
		{"domain 注入数字伪端口冒号", map[string]any{"name": "Bad12", "url": "https://good.example.com", "domain": "javascript:12345"}},
		{"domain 路径穿越", map[string]any{"name": "Bad13", "url": "https://good.example.com", "domain": "../../etc/passwd"}},
	}

	for _, tc := range badPayloads {
		resp, raw := env.doJSON(t, http.MethodPost, "/api/v1/site", adminHdr, tc.payload)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("[%s] POST /api/v1/site 应返回 400，实际 status=%d body=%s", tc.desc, resp.StatusCode, string(raw))
		}
	}

	// 合法站点创建 + domain 自动规范化（转小写并剥离 www.）
	resp, raw := env.doJSON(t, http.MethodPost, "/api/v1/site?reveal=1", adminHdr, map[string]any{
		"name":      "ValidPT",
		"url":       "https://WWW.Valid-PT.Example.COM/index.php",
		"rss":       "https://valid-pt.example.com/torrentrss.php?rows=50&passkey=0123456789abcdef0123456789abcdef",
		"is_active": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合法站点创建失败: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var created struct {
		Success bool       `json:"success"`
		Data    db.SiteRow `json:"data"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || !created.Success {
		t.Fatalf("解析创建响应失败: err=%v body=%s", err, string(raw))
	}
	if created.Data.Domain != "valid-pt.example.com" {
		t.Fatalf("期望自动派生小写规范化 domain=valid-pt.example.com，实际=%q", created.Data.Domain)
	}

	// PUT 更新已有站点为恶意 URL / RSS / domain 同样必须返回 400 且不污染原记录
	for _, badPatch := range []map[string]any{
		{"id": created.Data.ID, "url": "javascript:alert(1)"},
		{"id": created.Data.ID, "rss": "data:text/xml,<rss/>"},
		{"id": created.Data.ID, "domain": "javascript:alert(1)"},
	} {
		uResp, uRaw := env.doJSON(t, http.MethodPut, "/api/v1/site", adminHdr, badPatch)
		if uResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT 非法站点参数 %v 应返回 400，实际 status=%d body=%s", badPatch, uResp.StatusCode, string(uRaw))
		}
	}
	stored, err := env.db.GetSiteByID(context.Background(), created.Data.ID)
	if err != nil || stored == nil || stored.URL != "https://WWW.Valid-PT.Example.COM/index.php" || stored.Domain != "valid-pt.example.com" {
		t.Fatalf("被拒绝的 PUT 请求不应污染数据库原记录: stored=%+v err=%v", stored, err)
	}
}

// TestSitesSecurity_BUG032_PutIncrementalMergeAndNotFound 验证 PUT /api/v1/site 增量合并更新、脱敏掩码保护与不存在 ID 返回 404。
func TestSitesSecurity_BUG032_PutIncrementalMergeAndNotFound(t *testing.T) {
	env := newSiteSecurityTestEnv(t)
	defer env.cleanup()
	adminHdr := map[string]string{"Authorization": "Bearer " + env.adminJWT}

	// 1. 更新不存在的站点 ID -> 404 Not Found
	nfResp, nfRaw := env.doJSON(t, http.MethodPut, "/api/v1/site", adminHdr, map[string]any{
		"id":   999999,
		"name": "GhostSite",
	})
	if nfResp.StatusCode != http.StatusNotFound {
		t.Fatalf("PUT 不存在的站点应返回 404，实际 status=%d body=%s", nfResp.StatusCode, string(nfRaw))
	}

	// 2. 创建拥有全字段的完整站点
	realRSS := "https://full.example.org/torrentrss.php?rows=50&rsskey=abcdef0123456789abcdef0123456789"
	realCookie := "c_secure_uid=8888; c_secure_pass=super_secret_cookie_value"
	realAPIKey := "apikey_real_0123456789abcdef"
	realToken := "token_real_fedcba9876543210"

	cResp, cRaw := env.doJSON(t, http.MethodPost, "/api/v1/site", adminHdr, map[string]any{
		"name":           "FullPT",
		"domain":         "full.example.org",
		"url":            "https://full.example.org",
		"pri":            3,
		"rss":            realRSS,
		"cookie":         realCookie,
		"ua":             "CustomUA/2.0",
		"apikey":         realAPIKey,
		"token":          realToken,
		"proxy":          true,
		"render":         true,
		"public":         false,
		"filter":         "1080p|2160p",
		"note":           map[string]any{"sentinel_alert": true, "cookiecloud_blacklist": true},
		"limit_interval": 60,
		"limit_count":    10,
		"limit_seconds":  5,
		"timeout":        25,
		"is_active":      true,
		"downloader":     "qb-main",
	})
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("创建完整测试站点失败: status=%d body=%s", cResp.StatusCode, string(cRaw))
	}
	var cOut struct {
		Data db.SiteRow `json:"data"`
	}
	_ = json.Unmarshal(cRaw, &cOut)
	siteID := cOut.Data.ID

	// 3. PUT 仅提交 {"id": siteID, "name": "BT Renamed"} -> 其余全部配置与凭据严禁清零
	uResp, uRaw := env.doJSON(t, http.MethodPut, "/api/v1/site?reveal=1", adminHdr, map[string]any{
		"id":   siteID,
		"name": "BT Renamed",
	})
	if uResp.StatusCode != http.StatusOK {
		t.Fatalf("增量 PUT 更新站名失败: status=%d body=%s", uResp.StatusCode, string(uRaw))
	}
	after, err := env.db.GetSiteByID(context.Background(), siteID)
	if err != nil || after == nil {
		t.Fatalf("读取更新后站点失败: %v", err)
	}
	if after.Name != "BT Renamed" ||
		after.URL != "https://full.example.org" ||
		after.Domain != "full.example.org" ||
		after.RSS != realRSS ||
		after.Cookie != realCookie ||
		after.UA != "CustomUA/2.0" ||
		after.APIKey != realAPIKey ||
		after.Token != realToken ||
		after.Pri != 3 ||
		after.Proxy != 1 ||
		after.Render != 1 ||
		after.Public != 0 ||
		after.Filter != "1080p|2160p" ||
		after.LimitInterval != 60 ||
		after.LimitCount != 10 ||
		after.LimitSeconds != 5 ||
		after.Timeout != 25 ||
		!after.IsActive ||
		after.Downloader != "qb-main" ||
		after.Note["cookiecloud_blacklist"] != true {
		t.Fatalf("增量 PUT 破坏了未提交字段: %+v", after)
	}

	// 4. PUT 回写脱敏掩码（包括脱敏后的 RSS URL 与 Cookie/APIKey/Token 掩码）-> 自动保留数据库原值
	maskedGetResp, maskedGetRaw := env.doJSON(t, http.MethodGet, "/api/v1/site", adminHdr, nil)
	if maskedGetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/site 失败: status=%d", maskedGetResp.StatusCode)
	}
	var maskedList []db.SiteRow
	if err := json.Unmarshal(maskedGetRaw, &maskedList); err != nil || len(maskedList) != 1 {
		t.Fatalf("解析脱敏列表失败: err=%v list=%+v", err, maskedList)
	}
	maskedRow := maskedList[0]
	if !strings.Contains(maskedRow.RSS, "******") || strings.Contains(maskedRow.RSS, "abcdef0123456789abcdef0123456789") {
		t.Fatalf("默认列表返回的 RSS 未脱敏: %q", maskedRow.RSS)
	}

	maskedRow.Pri = 7
	mResp, mRaw := env.doJSON(t, http.MethodPut, "/api/v1/site", adminHdr, maskedRow)
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("提交含掩码字段的 PUT 请求失败: status=%d body=%s", mResp.StatusCode, string(mRaw))
	}
	afterMaskPut, _ := env.db.GetSiteByID(context.Background(), siteID)
	if afterMaskPut.Pri != 7 ||
		afterMaskPut.RSS != realRSS ||
		afterMaskPut.Cookie != realCookie ||
		afterMaskPut.APIKey != realAPIKey ||
		afterMaskPut.Token != realToken {
		t.Fatalf("回写脱敏掩码不应破坏真实凭据与 rsskey: %+v", afterMaskPut)
	}
}

// TestSitesSecurity_BUG034_NormalizedDomainUniqueness 验证规范化 domain 唯一性冲突返回 409。
func TestSitesSecurity_BUG034_NormalizedDomainUniqueness(t *testing.T) {
	env := newSiteSecurityTestEnv(t)
	defer env.cleanup()
	adminHdr := map[string]string{"Authorization": "Bearer " + env.adminJWT}

	r1, raw1 := env.doJSON(t, http.MethodPost, "/api/v1/site", adminHdr, map[string]any{
		"name":   "SiteOne",
		"domain": "bt-example.local",
		"url":    "https://bt-example.local",
	})
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("首次创建 bt-example.local 失败: status=%d body=%s", r1.StatusCode, string(raw1))
	}
	var s1 struct {
		Data db.SiteRow `json:"data"`
	}
	_ = json.Unmarshal(raw1, &s1)

	// 大小写、www 前缀或 URL 自动派生指向同一规范化 domain -> 409 Conflict
	dupCases := []map[string]any{
		{"name": "DupExact", "domain": "bt-example.local", "url": "https://bt-example.local/index.php"},
		{"name": "DupCaseWWW", "domain": "WWW.BT-EXAMPLE.LOCAL/", "url": "https://mirror.other.local"},
		{"name": "DupDerivedFromURL", "url": "https://www.BT-Example.Local:8443/torrents.php"},
	}
	for _, payload := range dupCases {
		resp, raw := env.doJSON(t, http.MethodPost, "/api/v1/site", adminHdr, payload)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("重复 domain %v 应返回 409 Conflict，实际 status=%d body=%s", payload, resp.StatusCode, string(raw))
		}
	}

	// 创建第二个不同域名的站点，然后尝试 PUT 将其改为第一个站点的 domain -> 409 Conflict
	r2, raw2 := env.doJSON(t, http.MethodPost, "/api/v1/site", adminHdr, map[string]any{
		"name": "SiteTwo",
		"url":  "https://second-example.local",
	})
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("创建第二个不同域名站点失败: status=%d body=%s", r2.StatusCode, string(raw2))
	}
	var s2 struct {
		Data db.SiteRow `json:"data"`
	}
	_ = json.Unmarshal(raw2, &s2)

	conflictPut, conflictRaw := env.doJSON(t, http.MethodPut, "/api/v1/site", adminHdr, map[string]any{
		"id":     s2.Data.ID,
		"domain": "BT-EXAMPLE.LOCAL",
	})
	if conflictPut.StatusCode != http.StatusConflict {
		t.Fatalf("PUT 改为已存在 domain 应返回 409，实际 status=%d body=%s", conflictPut.StatusCode, string(conflictRaw))
	}

	// 更新站点自身不应误报冲突
	selfPut, selfRaw := env.doJSON(t, http.MethodPut, "/api/v1/site", adminHdr, map[string]any{
		"id":   s1.Data.ID,
		"name": "SiteOneUpdated",
	})
	if selfPut.StatusCode != http.StatusOK {
		t.Fatalf("更新站点自身不应报 409: status=%d body=%s", selfPut.StatusCode, string(selfRaw))
	}
}

// TestSitesSecurity_BUG036_SiteRssRBACAndCredentialMasking 验证 /site/rss 仅管理员可访问且 RSS URL 凭据脱敏。
func TestSitesSecurity_BUG036_SiteRssRBACAndCredentialMasking(t *testing.T) {
	env := newSiteSecurityTestEnv(t)
	defer env.cleanup()

	adminHdr := map[string]string{"Authorization": "Bearer " + env.adminJWT}
	normalHdr := map[string]string{"Authorization": "Bearer " + env.normalJWT}
	apiTokHdr := map[string]string{"X-API-KEY": env.apiToken}

	rawRSSKey := "9f8e7d6c5b4a3210fedcba9876543210"
	rawCookie := "c_secure_uid=1024; c_secure_pass=ultra_secret_cookie"
	cResp, cRaw := env.doJSON(t, http.MethodPost, "/api/v1/site", adminHdr, map[string]any{
		"name":      "AudiencesTest",
		"domain":    "audiences.test",
		"url":       "https://audiences.test",
		"rss":       "https://user:my_rss_pwd@audiences.test/torrentrss.php?rows=50&icat=1&rsskey=" + rawRSSKey,
		"cookie":    rawCookie,
		"is_active": true,
	})
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("创建测试站点失败: status=%d body=%s", cResp.StatusCode, string(cRaw))
	}

	// 1. 普通登录用户访问 /api/v1/site 与 /api/v1/site/rss 必须统一返回 403
	for _, ep := range []string{"/api/v1/site", "/api/v1/site/rss", "/api/v1/site/rss?reveal=1"} {
		resp, raw := env.doJSON(t, http.MethodGet, ep, normalHdr, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("普通用户访问 %s 应返回 403，实际 status=%d body=%s", ep, resp.StatusCode, string(raw))
		}
		if strings.Contains(string(raw), rawRSSKey) || strings.Contains(string(raw), "my_rss_pwd") {
			t.Fatalf("403 响应严禁包含凭据: %s", string(raw))
		}
	}

	// 2. 非交互式 API_TOKEN 访问 /api/v1/site, /api/v1/site/rss, /api/v1/site/domain/*（即使带 reveal=1）一律脱敏 rsskey、userinfo 与 cookie
	for _, ep := range []string{
		"/api/v1/site",
		"/api/v1/site?reveal=1",
		"/api/v1/site/rss",
		"/api/v1/site/rss?reveal=1",
		"/api/v1/site/domain/audiences.test?reveal=1",
	} {
		resp, raw := env.doJSON(t, http.MethodGet, ep, apiTokHdr, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("API_TOKEN 访问 %s 应返回 200，实际 status=%d body=%s", ep, resp.StatusCode, string(raw))
		}
		bodyStr := string(raw)
		if strings.Contains(bodyStr, rawRSSKey) || strings.Contains(bodyStr, "my_rss_pwd") || strings.Contains(bodyStr, "ultra_secret_cookie") {
			t.Fatalf("API_TOKEN 访问 %s 泄露了敏感明文凭据: %s", ep, bodyStr)
		}
		if !strings.Contains(bodyStr, "rsskey=9f******10") || !strings.Contains(bodyStr, "user:******@") {
			t.Fatalf("API_TOKEN 访问 %s 的 RSS URL 掩码格式不符合预期: %s", ep, bodyStr)
		}
	}

	// 3. 交互式超级管理员不带 reveal=1 默认脱敏；带 reveal=1（前端编辑站点场景）可正常读取完整 RSS URL 与 Cookie
	defaultAdminResp, defaultAdminRaw := env.doJSON(t, http.MethodGet, "/api/v1/site/rss", adminHdr, nil)
	if defaultAdminResp.StatusCode != http.StatusOK || strings.Contains(string(defaultAdminRaw), rawRSSKey) {
		t.Fatalf("管理员不带 reveal 访问 /api/v1/site/rss 应默认脱敏: status=%d body=%s", defaultAdminResp.StatusCode, string(defaultAdminRaw))
	}

	revealSiteResp, revealSiteRaw := env.doJSON(t, http.MethodGet, "/api/v1/site/?reveal=1", adminHdr, nil)
	if revealSiteResp.StatusCode != http.StatusOK || !strings.Contains(string(revealSiteRaw), rawRSSKey) || !strings.Contains(string(revealSiteRaw), rawCookie) {
		t.Fatalf("交互式超级管理员带 reveal=1 访问 /api/v1/site/?reveal=1 应返回真实 RSS 与 Cookie 供前端编辑: status=%d body=%s", revealSiteResp.StatusCode, string(revealSiteRaw))
	}
}
