package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestLocalCookieCloudServerAndSiteSync(t *testing.T) {
	_, database, cfgMgr, cleanup := newRichAuditAPIServer(t, nil, nil)
	defer cleanup()
	siteRepo := chain.NewDBSiteRepository(database)
	siteChain := chain.NewSiteChain(nil, nil, nil, nil, siteRepo)
	srv := api.NewServer(api.Dependencies{
		Config:    cfgMgr,
		DB:        database,
		Auth:      auth.NewService(cfgMgr.Bootstrap, database, nil, nil, nil),
		SiteChain: siteChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ctx := context.Background()

	// 1. 默认未启用 COOKIECLOUD_ENABLE_LOCAL 时应返回 400
	resp0, err := http.Get(ts.URL + "/cookiecloud")
	if err != nil {
		t.Fatalf("GET /cookiecloud failed: %v", err)
	}
	resp0.Body.Close()
	if resp0.StatusCode != http.StatusBadRequest {
		t.Fatalf("未启用本地 CookieCloud 时应返回 400，实际 %d", resp0.StatusCode)
	}

	// 2. 浏览器扩展跨域 OPTIONS 预检应放行 204 + Access-Control-Allow-Origin: *
	optReq, _ := http.NewRequest(http.MethodOptions, ts.URL+"/cookiecloud/update", nil)
	optReq.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	optReq.Header.Set("Access-Control-Request-Method", "POST")
	optResp, err := http.DefaultClient.Do(optReq)
	if err != nil {
		t.Fatalf("OPTIONS /cookiecloud/update failed: %v", err)
	}
	optResp.Body.Close()
	if optResp.StatusCode != http.StatusNoContent || optResp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("浏览器扩展 CORS 预检异常: code=%d allowOrigin=%q", optResp.StatusCode, optResp.Header.Get("Access-Control-Allow-Origin"))
	}

	// 3. 启用 COOKIECLOUD_ENABLE_LOCAL 后根路径探活返回欢迎文本
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_ENABLE_LOCAL", true)
	respRoot, err := http.Get(ts.URL + "/cookiecloud/")
	if err != nil {
		t.Fatalf("GET /cookiecloud/ failed: %v", err)
	}
	defer respRoot.Body.Close()
	if respRoot.StatusCode != http.StatusOK {
		t.Fatalf("启用后 GET /cookiecloud/ 应返回 200，实际 %d", respRoot.StatusCode)
	}

	// 4. 构造真实 CryptoJS AES-CBC 密文并通过 gzip 压缩上传到 /cookiecloud/update
	uuid := "localCCUser01"
	pass := "e2eSecretPass2026"
	plainPayload := `{"cookie_data":{"audiences.me":[{"domain":".audiences.me","name":"c_secure_uid","value":"9527"},{"domain":".audiences.me","name":"c_secure_pass","value":"okpass"}]},"user_agent":"LocalCC-UA/1.0"}`
	encrypted, err := indexer.EncryptCryptoJSAESCBC([]byte(plainPayload), indexer.DeriveCookieCloudKey(uuid, pass), []byte("87654321"))
	if err != nil {
		t.Fatalf("EncryptCryptoJSAESCBC failed: %v", err)
	}

	updateBody, _ := json.Marshal(map[string]string{
		"uuid":      uuid,
		"encrypted": encrypted,
	})
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(updateBody)
	_ = gzw.Close()

	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/cookiecloud/update", &gzBuf)
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Content-Encoding", "gzip")
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatalf("POST /cookiecloud/update failed: %v", err)
	}
	var upResult map[string]any
	_ = json.NewDecoder(upResp.Body).Decode(&upResult)
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK || upResult["action"] != "done" {
		t.Fatalf("上传应返回 action=done，实际 code=%d body=%+v", upResp.StatusCode, upResult)
	}

	// 5. 拦截非法 UUID 路径穿越
	badBody, _ := json.Marshal(map[string]string{"uuid": "../evil", "encrypted": encrypted})
	badResp, _ := http.Post(ts.URL+"/cookiecloud/update", "application/json", bytes.NewReader(badBody))
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 UUID 应返回 400，实际 %d", badResp.StatusCode)
	}

	// 6. GET /cookiecloud/get/{uuid} 返回密文，POST 带 password 返回解密后的 cookie_data
	getResp, err := http.Get(ts.URL + "/cookiecloud/get/" + uuid)
	if err != nil {
		t.Fatalf("GET /cookiecloud/get failed: %v", err)
	}
	var getEnv map[string]string
	_ = json.NewDecoder(getResp.Body).Decode(&getEnv)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || getEnv["encrypted"] != encrypted {
		t.Fatalf("GET /cookiecloud/get 密文不一致: code=%d", getResp.StatusCode)
	}

	decReqBody, _ := json.Marshal(map[string]string{"password": pass})
	decResp, err := http.Post(ts.URL+"/api/v1/cookiecloud/get/"+uuid, "application/json", bytes.NewReader(decReqBody))
	if err != nil {
		t.Fatalf("POST /api/v1/cookiecloud/get failed: %v", err)
	}
	var decData map[string]any
	_ = json.NewDecoder(decResp.Body).Decode(&decData)
	decResp.Body.Close()
	if decResp.StatusCode != http.StatusOK || decData["cookie_data"] == nil {
		t.Fatalf("POST 带密码解密返回异常: code=%d data=%+v", decResp.StatusCode, decData)
	}

	// 7. 清空外部 COOKIECLOUD_HOST，验证 POST /api/v1/site/cookiecloud 直接从内置本地目录同步站点 Cookie
	siteRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "观众本地测试",
		Domain:   "audiences.me",
		URL:      "https://audiences.me",
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("UpsertSite failed: %v", err)
	}
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_HOST", "")
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_KEY", uuid)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_PASSWORD", pass)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_ONLY_ON_INVALID", false)

	adminJWT := loginAdminJWT(t, ts.URL)
	syncReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/site/cookiecloud", nil)
	syncReq.Header.Set("Authorization", "Bearer "+adminJWT)
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil {
		t.Fatalf("POST /api/v1/site/cookiecloud failed: %v", err)
	}
	var syncBody httptest.ResponseRecorder
	_ = syncBody
	var syncRes struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.NewDecoder(syncResp.Body).Decode(&syncRes)
	syncResp.Body.Close()
	if syncResp.StatusCode != http.StatusOK || !syncRes.Success {
		t.Fatalf("内置本地 CookieCloud 同步站点失败: code=%d res=%+v", syncResp.StatusCode, syncRes)
	}

	updatedSite, err := database.GetSiteByID(ctx, siteRow.ID)
	if err != nil || updatedSite == nil || !strings.Contains(updatedSite.Cookie, "c_secure_uid=9527") || updatedSite.UA != "LocalCC-UA/1.0" {
		t.Fatalf("站点未从内置本地 CookieCloud 同步成功: %+v err=%v", updatedSite, err)
	}
}

type apiRoundTripFunc func(*http.Request) (*http.Response, error)

func (f apiRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLocalCookieCloudAutoCreateSitesFromEmptyDB(t *testing.T) {
	_, database, cfgMgr, cleanup := newRichAuditAPIServer(t, nil, nil)
	defer cleanup()
	ctx := context.Background()
	reg, err := indexer.NewBundleRegistry(cfgMgr.Bootstrap.ConfigDir)
	if err != nil {
		t.Fatalf("NewBundleRegistry failed: %v", err)
	}
	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "test-api-cc-autocreate",
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			return indexer.DiagOK, "ok"
		},
	})
	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
	siteChain := chain.NewSiteChain(reg, authMgr, nil, nil, siteRepo)
	siteChain.SetHTTPClient(&http.Client{
		Transport: apiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.EqualFold(req.URL.Hostname(), "audiences.me") && strings.Contains(req.Header.Get("Cookie"), "c_secure_uid=8801") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/html"}},
					Body:       io.NopCloser(strings.NewReader(`<html><body><a href="logout.php">退出</a></body></html>`)),
					Request:    req,
				}, nil
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}),
	})
	srv := api.NewServer(api.Dependencies{
		Config:    cfgMgr,
		DB:        database,
		Auth:      auth.NewService(cfgMgr.Bootstrap, database, nil, nil, authMgr),
		SiteChain: siteChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	uuid := "cc-auto-create-001"
	pass := "AutoCreatePass!"
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_ENABLE_LOCAL", true)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_HOST", "")
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_KEY", uuid)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_PASSWORD", pass)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_ONLY_ON_INVALID", false)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_BLACKLIST", "hddolby.com")

	// 浏览器上传包含：内置 PT 站 audiences.me、黑名单内置站 hddolby.com、无关站 github.com
	plain := `{
		"user_agent": "AutoCreate-UA/2.0",
		"cookie_data": {
			"audiences.me": [
				{"domain": ".audiences.me", "name": "c_secure_uid", "value": "8801"},
				{"domain": ".audiences.me", "name": "c_secure_pass", "value": "xyz"}
			],
			"hddolby.com": [
				{"domain": ".hddolby.com", "name": "c_secure_uid", "value": "9901"}
			],
			"github.com": [
				{"domain": ".github.com", "name": "logged_in", "value": "yes"}
			]
		}
	}`
	enc, err := indexer.EncryptCryptoJSAESCBC([]byte(plain), indexer.DeriveCookieCloudKey(uuid, pass), []byte("12345678"))
	if err != nil {
		t.Fatalf("EncryptCryptoJSAESCBC failed: %v", err)
	}
	updatePayload, _ := json.Marshal(map[string]string{"uuid": uuid, "encrypted": enc})
	upResp, err := http.Post(ts.URL+"/cookiecloud/update", "application/json", bytes.NewReader(updatePayload))
	if err != nil || upResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /cookiecloud/update failed: err=%v resp=%v", err, upResp)
	}
	upResp.Body.Close()

	adminJWT := loginAdminJWT(t, ts.URL)

	// 0. 未完成站点认证前触发同步：私有站跳过并给出明确站点认证提示
	syncReq0, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/site/cookiecloud", nil)
	syncReq0.Header.Set("Authorization", "Bearer "+adminJWT)
	syncResp0, err := http.DefaultClient.Do(syncReq0)
	if err != nil {
		t.Fatalf("sync0 failed: %v", err)
	}
	var res0 struct {
		Success bool                          `json:"success"`
		Message string                        `json:"message"`
		Data    indexer.CookieCloudSyncReport `json:"data"`
	}
	_ = json.NewDecoder(syncResp0.Body).Decode(&res0)
	syncResp0.Body.Close()
	if !res0.Success || len(res0.Data.CreatedDomains) != 0 || len(res0.Data.SkippedUnauthDomains) != 1 || res0.Data.SkippedUnauthDomains[0] != "audiences.me" || !strings.Contains(res0.Message, "站点认证") {
		t.Fatalf("未完成站点认证时应跳过私有站并提示站点认证，实际 res0=%+v", res0)
	}

	// 完成站点认证后解锁 auth_level=2
	if authRes := authMgr.Authenticate(ctx, indexer.UserSiteAuthParams{
		Site:   "mteam",
		Params: indexer.FlexStringMap{"apikey": "valid-api-key"},
	}); !authRes.Success {
		t.Fatalf("站点认证失败: %+v", authRes)
	}

	// 1. 首次同步（空站点列表）：应自动创建 audiences.me，跳过黑名单 hddolby.com 与无关站 github.com
	syncReq1, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/site/cookiecloud", nil)
	syncReq1.Header.Set("Authorization", "Bearer "+adminJWT)
	syncResp1, err := http.DefaultClient.Do(syncReq1)
	if err != nil {
		t.Fatalf("sync1 failed: %v", err)
	}
	var res1 struct {
		Success bool                          `json:"success"`
		Message string                        `json:"message"`
		Data    indexer.CookieCloudSyncReport `json:"data"`
	}
	_ = json.NewDecoder(syncResp1.Body).Decode(&res1)
	syncResp1.Body.Close()
	if syncResp1.StatusCode != http.StatusOK || !res1.Success {
		t.Fatalf("首次同步失败: code=%d res=%+v", syncResp1.StatusCode, res1)
	}
	if len(res1.Data.CreatedDomains) != 1 || res1.Data.CreatedDomains[0] != "audiences.me" {
		t.Fatalf("期望自动创建 audiences.me，实际 created=%v", res1.Data.CreatedDomains)
	}
	if !strings.Contains(res1.Message, "新增 1 站") {
		t.Fatalf("响应文案应体现新增站点数，实际: %q", res1.Message)
	}

	sites, err := database.ListSites(ctx)
	if err != nil || len(sites) != 1 {
		t.Fatalf("期望数据库仅有 1 个自动创建的站点，实际 len=%d err=%v", len(sites), err)
	}
	if sites[0].Domain != "audiences.me" || !strings.Contains(sites[0].Cookie, "c_secure_uid=8801") || sites[0].UA != "AutoCreate-UA/2.0" || !sites[0].IsActive {
		t.Fatalf("自动创建站点字段不符合预期: %+v", sites[0])
	}

	// 2. 再次同步幂等：不重复建站，走更新路径
	syncReq2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/site/cookiecloud", nil)
	syncReq2.Header.Set("Authorization", "Bearer "+adminJWT)
	syncResp2, err := http.DefaultClient.Do(syncReq2)
	if err != nil {
		t.Fatalf("sync2 failed: %v", err)
	}
	var res2 struct {
		Success bool                          `json:"success"`
		Data    indexer.CookieCloudSyncReport `json:"data"`
	}
	_ = json.NewDecoder(syncResp2.Body).Decode(&res2)
	syncResp2.Body.Close()
	if len(res2.Data.CreatedDomains) != 0 || len(res2.Data.UpdatedDomains) != 1 {
		t.Fatalf("二次同步应走更新而非重复建站，实际 created=%v updated=%v", res2.Data.CreatedDomains, res2.Data.UpdatedDomains)
	}

	// 3. 停用已建站点后再次同步：不得重复创建第二条站点
	sites[0].IsActive = false
	if _, err := database.UpsertSite(ctx, &sites[0]); err != nil {
		t.Fatalf("停用站点失败: %v", err)
	}
	syncReq3, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/site/cookiecloud", nil)
	syncReq3.Header.Set("Authorization", "Bearer "+adminJWT)
	syncResp3, err := http.DefaultClient.Do(syncReq3)
	if err != nil {
		t.Fatalf("sync3 failed: %v", err)
	}
	var res3 struct {
		Success bool                          `json:"success"`
		Data    indexer.CookieCloudSyncReport `json:"data"`
	}
	_ = json.NewDecoder(syncResp3.Body).Decode(&res3)
	syncResp3.Body.Close()
	if len(res3.Data.CreatedDomains) != 0 {
		t.Fatalf("已停用站点不应被重复自动建站，实际 created=%v", res3.Data.CreatedDomains)
	}
	finalSites, _ := database.ListSites(ctx)
	if len(finalSites) != 1 {
		t.Fatalf("停用站点后再同步不应增加站点数量，实际=%d", len(finalSites))
	}
}
