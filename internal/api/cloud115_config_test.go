package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestCloud115CredentialsPersistAndHotReload(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cloud115_test.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 1. 预置一个空的 u115 存储项
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{"type": "local", "name": "本地存储", "config": map[string]any{}},
		{"type": "u115", "name": "115 网盘", "config": map[string]any{}},
	}); err != nil {
		t.Fatalf("seed Storages: %v", err)
	}

	// 2. 扫码持久化 Cookie 与 OpenAPI Token
	PersistCloud115CookieToDB(database, cloud115.AppWeb, "UID=10001; CID=abcd; SEID=efgh")
	PersistCloud115OpenAPIToDB(database, cloud115.OpenAPICredential{
		AccessToken:  "access-token-sample",
		RefreshToken: "refresh-token-sample",
	})

	// 3. 新建客户端（模拟服务重启）并从 DB 恢复凭证
	cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cli.Close()
	if cli.HasCookieChannel() || cli.HasOpenAPIChannel() {
		t.Fatalf("fresh client should not have credentials before loading")
	}

	LoadCloud115CredentialsFromDB(ctx, database, cli)
	if !cli.HasCookieChannel() {
		t.Fatalf("expected cookie channel to be loaded from DB")
	}
	if !cli.HasOpenAPIChannel() {
		t.Fatalf("expected openapi channel to be loaded from DB")
	}
	if got := cli.ActiveChannelLabel(); got != "cookie" {
		t.Fatalf("active channel = %q, want cookie", got)
	}
}

func TestBackfillCloud115CredentialsToNewlyAddedStorage(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cloud115_backfill.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 1. 先通过 OAuth 完成授权（此时 Storages 尚未保存 u115 条目）
	PersistCloud115OpenAPIToDB(database, cloud115.OpenAPICredential{
		AppID:        "100197847",
		AccessToken:  "real-oauth-access-token",
		RefreshToken: "real-oauth-refresh-token",
	})

	// 2. 用户随后点击「保存存储」，新建 u115 存储，前端提交的是掩码占位符
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{"type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
		{"type": "u115", "name": "115 主盘", "config": map[string]any{"access_token": "******"}},
	}); err != nil {
		t.Fatalf("save storages: %v", err)
	}

	// 3. 执行回填后，Storages 里的 u115 应补齐真实凭据（供二次编辑时展示脱敏状态）
	BackfillCloud115CredentialsToStorages(ctx, database)

	raw, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok {
		t.Fatalf("get storages: ok=%v err=%v", ok, err)
	}
	items, ok := raw.([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("unexpected storages: %#v", raw)
	}
	u115Item, _ := items[1].(map[string]any)
	cfg, _ := u115Item["config"].(map[string]any)
	if cfg["access_token"] != "real-oauth-access-token" || cfg["refresh_token"] != "real-oauth-refresh-token" {
		t.Fatalf("expected backfilled oauth tokens, got %#v", cfg)
	}
}

func TestLoadCloud115RuntimePolicyAndGuardStatePersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cloud115_policy.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 1. 保存 U115StrmConfig 运行期 QPS 与冷却配置，验证热加载生效
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"channel_priority":        "openapi_first",
		"api_qps":                 2.0,
		"downurl_qps":             1.5,
		"cloudguard_cooldown_min": 45,
	}); err != nil {
		t.Fatalf("save U115StrmConfig: %v", err)
	}
	cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cli.Close()
	LoadCloud115CredentialsFromDB(ctx, database, cli)

	prio, apiQPS, downQPS, maxCd := cli.RuntimePolicy()
	if prio != cloud115.PriorityOpenAPIFirst || apiQPS != 2.0 || downQPS != 1.5 || maxCd != 45*time.Minute {
		t.Fatalf("运行期速率与风控策略未生效: prio=%s api=%.2f down=%.2f cd=%v", prio, apiQPS, downQPS, maxCd)
	}

	// 2. 触发单通道阶梯冷却 -> 持久化 -> 新客户端（重启）恢复冷却态
	cli.QoS().SetOnGuardChange(func(snap cloud115.PersistedGuardSnapshot) {
		PersistCloud115GuardStateToDB(database, snap)
	})
	tier, cd := cli.QoS().RecordChannelRateLimit(ctx, "openapi", "OpenAPI 触发访问上限风控", 45*time.Minute)
	if tier != 1 || cd != 30*time.Second {
		t.Fatalf("首次限流应进入 L1 30s，实际 tier=%d cd=%v", tier, cd)
	}
	// 模拟优雅停机刷盘后再重启恢复
	cli.Close()

	cliRestarted := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cliRestarted.Close()
	LoadCloud115GuardStateFromDB(ctx, database, cliRestarted)
	cooling, _, gotTier, _, gotReason := cliRestarted.QoS().ChannelGuardInfo("openapi")
	if !cooling || gotTier != 1 || gotReason != "OpenAPI 触发访问上限风控" {
		t.Fatalf("重启后未正确恢复 OpenAPI 冷却态: cooling=%v tier=%d reason=%q", cooling, gotTier, gotReason)
	}
}

func TestCloud115ManualCookieAPIAuthAndPersistAndReveal(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "cloud115_manual_api.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "cloud115_manual_secret_0123456789abcdef0123456789ab",
		ResourceSecretKey:                "cloud115_manual_res_0123456789abcdef0123456789abcd",
		APIToken:                         "cloud115_manual_api_tok",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{"type": "u115", "name": "115 主盘", "config": map[string]any{}},
	}); err != nil {
		t.Fatalf("seed Storages: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("init logMgr: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	// Mock 115 WebAPI /user/info
	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/info" {
			ck := r.Header.Get("Cookie")
			if strings.Contains(ck, "SEID=seid_tv_secret_xyz") {
				_, _ = w.Write([]byte(`{"state":true,"data":{"user_id":10099,"user_name":"TVTester","vip_name":"年费VIP"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":false,"errno":990001,"error":"登录超时，请重新登录。"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mock115.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   mock115.URL,
		PassportBaseURL: mock115.URL,
		OnCookieUpdate: func(app cloud115.CookieChannelApp, cookie string) {
			PersistCloud115CookieToDB(database, app, cookie)
		},
	})
	defer cli.Close()

	srv := NewServer(Dependencies{
		Config:   cfgMgr,
		DB:       database,
		Logs:     logMgr,
		Auth:     authSvc,
		Cloud115: cli,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, pathStr, bearer, apiKey, body string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+pathStr, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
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
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 1. 非交互式 API Token 应被 RequireInteractiveAdmin 拒绝（403）
	resp, _ := doReq(http.MethodPost, "/api/v1/cloud/auth/cookie/manual", "", boot.APIToken,
		`{"app":"tv","cookie":"UID=10099_I1_1790; CID=cid_tv; SEID=seid_tv_secret_xyz"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("API Token 访问 manual cookie 应返回 403，实际 %d", resp.StatusCode)
	}

	// 获取交互式管理员 JWT
	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	// 2. 缺字段报错
	resp, raw := doReq(http.MethodPost, "/api/v1/cloud/auth/cookie/manual", adminJWT, "",
		`{"app":"tv","cookie":"UID=10099_I1_1790"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status: %d", resp.StatusCode)
	}
	var errResp APIResponse
	if err := json.Unmarshal(raw, &errResp); err != nil || errResp.Success || !strings.Contains(errResp.Message, "缺少必需字段") {
		t.Fatalf("expected missing field error, got %s", string(raw))
	}

	// 3. 提交合法 TV Cookie（自动推断 + 在线验活）-> 落库 Cloud115Credentials + Storages + 热生效
	resp, raw = doReq(http.MethodPost, "/api/v1/cloud/auth/cookie/manual", adminJWT, "",
		`{"app":"auto","cookie":"Cookie: UID=10099_I1_1790; CID=cid_tv; SEID=seid_tv_secret_xyz; KID=kid_tv"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status: %d body=%s", resp.StatusCode, string(raw))
	}
	var okResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			App      string                `json:"app"`
			Verified bool                  `json:"verified"`
			Account  *cloud115.AccountInfo `json:"account"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &okResp); err != nil || !okResp.Success {
		t.Fatalf("manual cookie save failed: %s", string(raw))
	}
	if okResp.Data.App != "tv" || !okResp.Data.Verified || okResp.Data.Account == nil || okResp.Data.Account.UserName != "TVTester" {
		t.Fatalf("unexpected save response data: %+v", okResp.Data)
	}
	if !cli.HasHealthyCookieChannel() {
		t.Fatalf("expected cloud115 client cookie channel hot-reloaded")
	}

	// 4. 校验系统设置 Cloud115Credentials?reveal=all：非交互式 API Token 拒绝访问（403），交互式管理员可安全回显明文 Cookie
	apiTokResp, _ := doReq(http.MethodGet, "/api/v1/system/setting/Cloud115Credentials?reveal=all", "", boot.APIToken, "")
	if apiTokResp.StatusCode != http.StatusForbidden {
		t.Fatalf("API Token 读取 Cloud115Credentials 应返回 403，实际 %d", apiTokResp.StatusCode)
	}

	_, revealedRaw := doReq(http.MethodGet, "/api/v1/system/setting/Cloud115Credentials?reveal=all", adminJWT, "", "")
	if !bytes.Contains(revealedRaw, []byte("UID=10099_I1_1790; CID=cid_tv; SEID=seid_tv_secret_xyz; KID=kid_tv")) {
		t.Fatalf("交互式管理员 ?reveal=all 应返回明文 Cookie，实际: %s", string(revealedRaw))
	}

	// 5. 确认重启后可从 DB 热恢复该手动 Cookie
	cliRestart := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cliRestart.Close()
	LoadCloud115CredentialsFromDB(ctx, database, cliRestart)
	if !cliRestart.HasCookieChannel() {
		t.Fatalf("重启后应从 DB 恢复手动保存的 TV Cookie")
	}
}

func TestIssue186_Cloud115CookieClearAndAuthBoundaries(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "cloud115_clear_issue186.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "cloud115_clear_secret_0123456789abcdef0123456789ab",
		ResourceSecretKey:                "cloud115_clear_res_0123456789abcdef0123456789abcd",
		APIToken:                         "cloud115_clear_api_tok_placeholder",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{"id": "cfg_u115_primary", "type": "u115", "name": "115 主盘", "config": map[string]any{}},
	}); err != nil {
		t.Fatalf("seed Storages: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("init logMgr: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	pwHash, err := auth.HashPassword("UserPass123!")
	if err != nil {
		t.Fatalf("hash user password: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "normaluser",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("create normal user: %v", err)
	}

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug: "u115",
		OnCookieUpdate: func(app cloud115.CookieChannelApp, cookie string) {
			PersistCloud115CookieToDB(database, app, cookie)
		},
	})
	defer cli.Close()

	srv := NewServer(Dependencies{
		Config:   cfgMgr,
		DB:       database,
		Logs:     logMgr,
		Auth:     authSvc,
		Cloud115: cli,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, pathStr, bearer, apiKey, body string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+pathStr, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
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
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")
	userJWT, _ := loginUserTokens(t, ts.URL, "normaluser", "UserPass123!")

	webCookie := "UID=123456_A1_1700000000; CID=test_cid_web_placeholder; SEID=test_seid_web_placeholder"
	tvCookie := "UID=123456_I1_1700000000; CID=test_cid_tv_placeholder; SEID=test_seid_tv_placeholder"

	// 1. 导入 web + tv 两个 115 Cookie（跳过在线验活），验证已配置状态
	resp, raw := doReq(http.MethodPost, "/api/v1/cloud/auth/cookie/manual", adminJWT, "",
		fmt.Sprintf(`{"app":"web","cookie":%q,"verify":false}`, webCookie))
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"success":true`)) {
		t.Fatalf("save web cookie failed: status=%d body=%s", resp.StatusCode, string(raw))
	}
	resp, raw = doReq(http.MethodPost, "/api/v1/cloud/auth/cookie/manual", adminJWT, "",
		fmt.Sprintf(`{"app":"tv","cookie":%q,"verify":false}`, tvCookie))
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"success":true`)) {
		t.Fatalf("save tv cookie failed: status=%d body=%s", resp.StatusCode, string(raw))
	}

	_, guardRaw := doReq(http.MethodGet, "/api/v1/cloud/guard", adminJWT, "", "")
	if !bytes.Contains(guardRaw, []byte(`"has_cookie":true`)) {
		t.Fatalf("导入 Cookie 后 /cloud/guard 应返回 has_cookie=true，实际: %s", string(guardRaw))
	}

	// 2. 正常保存其他设置（U115StrmConfig）以及带掩码 ****** 的 Storages，已有 Cookie 绝对不可被误清
	resp, raw = doReq(http.MethodPost, "/api/v1/system/setting/U115StrmConfig", adminJWT, "",
		`{"channel_priority":"cookie_first","api_qps":2.0,"downurl_qps":1.5}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save U115StrmConfig failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doReq(http.MethodPost, "/api/v1/system/setting/Storages", adminJWT, "",
		`[{"id":"cfg_u115_primary","type":"u115","name":"115 主盘重命名","config":{"cookie":"******","cookie_app":"tv"}}]`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save Storages with masked cookie failed: %d %s", resp.StatusCode, string(raw))
	}
	if !cli.HasCookieChannel() {
		t.Fatalf("保存掩码 Storages 后 115 Cookie 不应被误清")
	}
	_, revealBefore := doReq(http.MethodGet, "/api/v1/system/setting/Cloud115Credentials?reveal=all", adminJWT, "", "")
	if !bytes.Contains(revealBefore, []byte(webCookie)) || !bytes.Contains(revealBefore, []byte(tvCookie)) {
		t.Fatalf("保存其他设置后 web/tv Cookie 均应完整保留，实际: %s", string(revealBefore))
	}

	// 3. 鉴权边界：匿名 401 / 普通用户 403 / API_TOKEN 403 / mpm_ MCP 密钥 403
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie", "", "", ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("匿名删除 115 Cookie 应返回 401，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie", userJWT, "", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户删除 115 Cookie 应返回 403，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie", "", boot.APIToken, ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("API_TOKEN 删除 115 Cookie 应返回 403，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie", "mpm_personal_secret_placeholder", "", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("Bearer mpm_ 密钥删除 115 Cookie 应返回 403，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie", "", "mpm_personal_secret_placeholder", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("X-API-KEY mpm_ 密钥删除 115 Cookie 应返回 403，实际 %d", r.StatusCode)
	}
	if !cli.HasCookieChannel() {
		t.Fatalf("鉴权拒绝后 Cookie 状态不应被破坏")
	}

	// 4. 按槽位删除 tv：仅移除 tv，web 槽位完好且 Storages 同步切至剩余 web
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie?app=invalid", adminJWT, "", ""); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 app 参数应返回 400，实际 %d", r.StatusCode)
	}
	resp, raw = doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie?app=tv", adminJWT, "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete tv cookie failed: %d %s", resp.StatusCode, string(raw))
	}
	var delSlotResp struct {
		Success bool `json:"success"`
		Data    struct {
			App           string   `json:"app"`
			RemovedApps   []string `json:"removed_apps"`
			RemainingApps []string `json:"remaining_apps"`
			HasCookie     bool     `json:"has_cookie"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &delSlotResp); err != nil || !delSlotResp.Success ||
		delSlotResp.Data.App != "tv" || !delSlotResp.Data.HasCookie ||
		len(delSlotResp.Data.RemainingApps) != 1 || delSlotResp.Data.RemainingApps[0] != "web" {
		t.Fatalf("按槽位删除 tv 返回异常: %s", string(raw))
	}
	_, revealAfterTV := doReq(http.MethodGet, "/api/v1/system/setting/Cloud115Credentials?reveal=all", adminJWT, "", "")
	if bytes.Contains(revealAfterTV, []byte(tvCookie)) || !bytes.Contains(revealAfterTV, []byte(webCookie)) {
		t.Fatalf("删除 tv 后应仅剩 web Cookie，实际: %s", string(revealAfterTV))
	}

	// 5. 标记 CookieAuthExpired 后执行全部清空，验证 DB 双源清理 + 内存热失效 + 状态接口立刻返回未配置
	cli.RecordCookieAuthExpired(ctx, "990001", "登录超时，请重新登录。")
	resp, raw = doReq(http.MethodDelete, "/api/v1/cloud/auth/cookie", adminJWT, "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete all cookies failed: %d %s", resp.StatusCode, string(raw))
	}
	if cli.HasCookieChannel() || cli.HasHealthyCookieChannel() || cli.IsCookieAuthExpired() {
		t.Fatalf("清空全部 Cookie 后内存态应完全清零")
	}

	_, guardAfter := doReq(http.MethodGet, "/api/v1/cloud/guard", adminJWT, "", "")
	if !bytes.Contains(guardAfter, []byte(`"has_cookie":false`)) || !bytes.Contains(guardAfter, []byte(`"state":"unconfigured"`)) {
		t.Fatalf("清空后 /cloud/guard 应立刻返回 unconfigured & has_cookie=false，实际: %s", string(guardAfter))
	}
	_, usageAfter := doReq(http.MethodGet, "/api/v1/storage/usage/u115", adminJWT, "", "")
	if !bytes.Contains(usageAfter, []byte(`"configured":false`)) {
		t.Fatalf("清空后 /storage/usage/u115 应返回 configured=false，实际: %s", string(usageAfter))
	}
	_, storagesReveal := doReq(http.MethodGet, "/api/v1/system/setting/Storages?reveal=all", adminJWT, "", "")
	if bytes.Contains(storagesReveal, []byte("test_seid_")) || bytes.Contains(storagesReveal, []byte(`"cookie"`)) {
		t.Fatalf("清空后 Storages 不应残留 cookie 字段，实际: %s", string(storagesReveal))
	}

	// 6. 模拟保存 Storages 触发 Backfill 与服务重启从 DB 重载，确认绝不复活
	BackfillCloud115CredentialsToStorages(ctx, database)
	cliRestart := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cliRestart.Close()
	LoadCloud115CredentialsFromDB(ctx, database, cliRestart)
	if cliRestart.HasCookieChannel() {
		t.Fatalf("清空 Cookie 后经 Backfill 与重启重载绝不应复活")
	}
}

func TestIssue186_Cloud139AuthClearAndAuthBoundaries(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "cloud139_clear_issue186.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "cloud139_clear_secret_0123456789abcdef0123456789ab",
		ResourceSecretKey:                "cloud139_clear_res_0123456789abcdef0123456789abcd",
		APIToken:                         "cloud139_clear_api_tok_placeholder",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	sampleRawAuth := base64.StdEncoding.EncodeToString([]byte("pc:13800000000:synthetic_u139_token_placeholder"))
	sampleAuth := "Basic " + sampleRawAuth
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"id":   "cfg_u139_primary",
			"type": "u139",
			"name": "移动云盘",
			"config": map[string]any{
				"mode":          "personal_new",
				"root_id":       "/",
				"authorization": sampleAuth,
			},
		},
	}); err != nil {
		t.Fatalf("seed Storages: %v", err)
	}
	PersistCloud139CredentialToDB(database, cloud139.Credential{
		Authorization: sampleAuth,
		Mode:          cloud139.ModePersonalNew,
		RootID:        "/",
	})

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("init logMgr: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	pwHash, err := auth.HashPassword("UserPass123!")
	if err != nil {
		t.Fatalf("hash user password: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "normaluser",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("create normal user: %v", err)
	}

	c139 := cloud139.NewClient(cloud139.Config{StorageSlug: "u139"})
	LoadCloud139CredentialsFromDB(ctx, database, c139)
	if !c139.HasAuth() {
		t.Fatalf("初始化后 u139 应已加载凭据")
	}

	srv := NewServer(Dependencies{
		Config:   cfgMgr,
		DB:       database,
		Logs:     logMgr,
		Auth:     authSvc,
		Cloud139: c139,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	doReq := func(method, pathStr, bearer, apiKey string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+pathStr, nil)
		if err != nil {
			t.Fatal(err)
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
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")
	userJWT, _ := loginUserTokens(t, ts.URL, "normaluser", "UserPass123!")

	// 1. 鉴权边界
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/139/auth", "", ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("匿名清除 u139 应返回 401，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/139/auth", userJWT, ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户清除 u139 应返回 403，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/139/auth", "", boot.APIToken); r.StatusCode != http.StatusForbidden {
		t.Fatalf("API_TOKEN 清除 u139 应返回 403，实际 %d", r.StatusCode)
	}
	if r, _ := doReq(http.MethodDelete, "/api/v1/cloud/139/auth", "mpm_personal_secret_placeholder", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("mpm_ 密钥清除 u139 应返回 403，实际 %d", r.StatusCode)
	}

	// 2. 交互式管理员清除 u139 凭据 -> DB 双源清零 + 内存热清空 + 状态接口返回 configured=false + 重启不复活
	resp, raw := doReq(http.MethodDelete, "/api/v1/cloud/139/auth", adminJWT, "")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(`"configured":false`)) {
		t.Fatalf("清除 u139 凭据失败: %d %s", resp.StatusCode, string(raw))
	}
	if c139.HasAuth() {
		t.Fatalf("清除后运行期 cloud139 客户端应立即失效")
	}
	_, statusRaw := doReq(http.MethodGet, "/api/v1/cloud/139/status", adminJWT, "")
	if !bytes.Contains(statusRaw, []byte(`"configured":false`)) {
		t.Fatalf("清除后 /cloud/139/status 应返回 configured=false，实际: %s", string(statusRaw))
	}

	BackfillCloud139CredentialsToStorages(ctx, database)
	c139Restart := cloud139.NewClient(cloud139.Config{StorageSlug: "u139"})
	LoadCloud139CredentialsFromDB(ctx, database, c139Restart)
	if c139Restart.HasAuth() {
		t.Fatalf("清除 u139 凭据后经 Backfill 与重启重载绝不应复活")
	}
}

func TestIssue228_StoragesSettingPreservesCookieAppAndMasksSecrets(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3897,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "cloud115_issue228.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "issue228_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "issue228_res_secret_0123456789abcdef0123456789ab",
		APIToken:                         "issue228_api_token_for_test_only",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cli.Close()

	alipayCookie := "UID=10001_R2_test; CID=testcid; SEID=testseid"
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"id":   "cfg_u115_issue228",
			"type": "u115",
			"name": "115 主盘",
			"config": map[string]any{
				"cookie":        alipayCookie,
				"cookie_app":    "alipaymini",
				"access_token":  "test_access_token_placeholder_01",
				"refresh_token": "test_refresh_token_placeholder_02",
				"app_secret":    "test_app_secret_placeholder_03",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	PersistCloud115CookieToDB(database, cloud115.AppAlipayMini, alipayCookie)

	srv := NewServer(Dependencies{
		Config:   cfgMgr,
		DB:       database,
		Logs:     logMgr,
		Auth:     authSvc,
		Cloud115: cli,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	doReq := func(method, path, body string) (*http.Response, []byte) {
		t.Helper()
		var bodyReader io.Reader
		if body != "" {
			bodyReader = bytes.NewBufferString(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, bodyReader)
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	// 1. 默认 GET /api/v1/system/setting/Storages（非 reveal）：cookie_app 原样保留，真实凭据严格脱敏
	resp, raw := doReq(http.MethodGet, "/api/v1/system/setting/Storages", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Storages 失败: %d %s", resp.StatusCode, string(raw))
	}
	var storagesResp struct {
		Success bool `json:"success"`
		Data    struct {
			Value []struct {
				ID     string         `json:"id"`
				Type   string         `json:"type"`
				Name   string         `json:"name"`
				Config map[string]any `json:"config"`
			} `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &storagesResp); err != nil || !storagesResp.Success || len(storagesResp.Data.Value) != 1 {
		t.Fatalf("解析 Storages 响应失败: %v body=%s", err, string(raw))
	}
	cfg := storagesResp.Data.Value[0].Config
	if got := cfg["cookie_app"]; got != "alipaymini" {
		t.Fatalf("GET /system/setting/Storages 不应脱敏 cookie_app，期望 alipaymini，实际=%v", got)
	}
	for _, secretKey := range []string{"cookie", "access_token", "refresh_token", "app_secret"} {
		valStr, _ := cfg[secretKey].(string)
		if !strings.Contains(valStr, "******") || strings.Contains(valStr, "testseid") || strings.Contains(valStr, "placeholder_") {
			t.Fatalf("GET /system/setting/Storages 敏感字段 %s 必须严格脱敏，实际=%q", secretKey, valStr)
		}
	}

	// 2. 前端带脱敏 cookie + 明文 cookie_app 回写保存 Storages，不破坏原 Cookie 且保留 cookie_app
	maskedCookie, _ := cfg["cookie"].(string)
	maskedAccess, _ := cfg["access_token"].(string)
	maskedRefresh, _ := cfg["refresh_token"].(string)
	maskedSecret, _ := cfg["app_secret"].(string)
	savePayload, _ := json.Marshal([]map[string]any{
		{
			"id":   "cfg_u115_issue228",
			"type": "u115",
			"name": "115 主盘重命名",
			"config": map[string]any{
				"cookie":        maskedCookie,
				"cookie_app":    "alipaymini",
				"access_token":  maskedAccess,
				"refresh_token": maskedRefresh,
				"app_secret":    maskedSecret,
			},
		},
	})
	respSave, rawSave := doReq(http.MethodPost, "/api/v1/system/setting/Storages", string(savePayload))
	if respSave.StatusCode != http.StatusOK {
		t.Fatalf("POST Storages 失败: %d %s", respSave.StatusCode, string(rawSave))
	}
	_, revealRaw := doReq(http.MethodGet, "/api/v1/system/setting/Storages?reveal=1", "")
	if !bytes.Contains(revealRaw, []byte(alipayCookie)) || !bytes.Contains(revealRaw, []byte(`"cookie_app":"alipaymini"`)) {
		t.Fatalf("回写 Storages 后应完整保留真实 Cookie 与 cookie_app，实际=%s", string(revealRaw))
	}

	// 3. 退化场景：若历史 Storages 中 cookie_app 被旧版污染为脱敏占位符，LoadCloud115CredentialsFromDB 严禁伪造 web 槽位
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{
			"id":   "cfg_u115_issue228",
			"type": "u115",
			"name": "115 主盘重命名",
			"config": map[string]any{
				"cookie":     alipayCookie,
				"cookie_app": "al******ni",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	cliReload := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cliReload.Close()
	LoadCloud115CredentialsFromDB(ctx, database, cliReload)
	loadedApps, err := cliReload.ClearCookie("")
	if err != nil {
		t.Fatal(err)
	}
	if len(loadedApps) != 1 || loadedApps[0] != cloud115.AppAlipayMini {
		t.Fatalf("仅配置 alipaymini 时运行期加载终端必须仅为 [alipaymini]，实际=%v", loadedApps)
	}
}

func TestIssue514_U115AuthModeAndChannelPriorityConsistency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cloud115_issue514.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 1. 仅进程环境变量 U115_AUTH_MODE=cookie_only（DB 未设 channel_priority）时生效
	t.Run("process_env_fallback", func(t *testing.T) {
		t.Setenv("U115_AUTH_MODE", "cookie_only")
		cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
		defer cli.Close()
		LoadCloud115RuntimePolicyFromDB(ctx, database, cli)
		prio, _, _, _ := cli.RuntimePolicy()
		if prio != cloud115.PriorityCookieOnly || !cli.IsOpenAPIDisabled() {
			t.Fatalf("期望进程 env U115_AUTH_MODE=cookie_only 生效，实际 prio=%s disabled=%v", prio, cli.IsOpenAPIDisabled())
		}
	})

	// 2. U115StrmConfig.channel_priority=cookie_first 已存在时，单独修改 Env:U115_AUTH_MODE=cookie_only 应同步生效
	if err := database.SetConfig(ctx, U115StrmConfigKey, map[string]any{
		"channel_priority": "cookie_first",
		"api_qps":          2.0,
	}); err != nil {
		t.Fatalf("seed U115StrmConfig: %v", err)
	}
	cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	defer cli.Close()
	LoadCloud115RuntimePolicyFromDB(ctx, database, cli)
	if cli.IsOpenAPIDisabled() {
		t.Fatal("初始 cookie_first 不应禁用 OpenAPI")
	}

	if err := database.SetConfig(ctx, "Env:U115_AUTH_MODE", "cookie_only"); err != nil {
		t.Fatalf("set Env:U115_AUTH_MODE: %v", err)
	}
	srv := &Server{deps: Dependencies{DB: database, Cloud115: cli}}
	srv.reloadPhase2OnConfigChange(ctx, "Env:U115_AUTH_MODE")

	prio, _, _, _ := cli.RuntimePolicy()
	if prio != cloud115.PriorityCookieOnly || !cli.IsOpenAPIDisabled() {
		t.Fatalf("修改 Env:U115_AUTH_MODE=cookie_only 后运行期应立即同步禁用 OpenAPI，实际 prio=%s disabled=%v", prio, cli.IsOpenAPIDisabled())
	}

	rawCfg, ok, err := database.GetConfig(ctx, U115StrmConfigKey)
	if err != nil || !ok {
		t.Fatalf("read U115StrmConfig: ok=%v err=%v", ok, err)
	}
	b, _ := json.Marshal(rawCfg)
	if !strings.Contains(string(b), `"channel_priority":"cookie_only"`) {
		t.Fatalf("U115StrmConfig.channel_priority 应同步更新为 cookie_only，实际=%s", string(b))
	}
}
