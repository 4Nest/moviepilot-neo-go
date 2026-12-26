package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

type batch4DTestFixture struct {
	srv      *Server
	db       *db.DB
	cfgMgr   *config.Manager
	sched    *scheduler.Scheduler
	adminJWT string
	cleanup  func()
}

func newBatch4DTestFixture(t *testing.T, withScheduler bool) *batch4DTestFixture {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "batch4d.db"),
		DBWALEnable:                      true,
		SecretKey:                        "batch4d_test_secret_key_001",
		ResourceSecretKey:                "batch4d_test_res_secret_001",
		APIToken:                         "batch4d_test_global_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		_ = database.Close()
		t.Fatalf("logging.NewManager failed: %v", err)
	}
	bus := eventbus.New(64)
	lru := cache.NewShardedLRU(256, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin failed: %v", err)
	}
	var sched *scheduler.Scheduler
	if withScheduler {
		sched = scheduler.New(scheduler.Options{})
	}
	srv := NewServer(Dependencies{
		Config:    cfgMgr,
		DB:        database,
		Logs:      logMgr,
		Cache:     lru,
		Bus:       bus,
		Auth:      authSvc,
		Scheduler: sched,
	})

	// 通过真实登录接口签发交互式管理员 JWT
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("登录签发 JWT 失败: code=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var loginBody struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginBody); err != nil || loginBody.AccessToken == "" {
		t.Fatalf("解析登录响应失败: err=%v body=%s", err, loginRec.Body.String())
	}
	jwtTok := loginBody.AccessToken
	cleanup := func() {
		if sched != nil {
			sched.Stop(context.Background())
		}
		bus.Close()
		_ = logMgr.Close(context.Background())
		_ = database.Close()
	}
	return &batch4DTestFixture{
		srv:      srv,
		db:       database,
		cfgMgr:   cfgMgr,
		sched:    sched,
		adminJWT: jwtTok,
		cleanup:  cleanup,
	}
}

func (f *batch4DTestFixture) doJSON(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.([]byte); ok {
			buf.Write(raw)
		} else {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("marshal body failed: %v", err)
			}
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+f.adminJWT)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

// TestBatch4D_R12_06_StrmManageMediaInfoStatusNoCrossCloudLeak 验证 H20-R12-06（API 层）：
// 仅 u139 存在 MediaInfo ready 缓存时，u115 同相对路径 STRM 不得回退串用 u139 状态。
func TestBatch4D_R12_06_StrmManageMediaInfoStatusNoCrossCloudLeak(t *testing.T) {
	fx := newBatch4DTestFixture(t, false)
	defer fx.cleanup()
	ctx := context.Background()

	const rel = "Movies/SharedTitle/SharedTitle.mkv"
	if err := fx.db.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/SharedTitle.strm",
		MediaRelPath: rel,
		StorageSlug:  "u115",
		RemoteFileID: "fid_115",
		PickCode:     "",
		CloudPath:    "/cloud/u115/SharedTitle.mkv",
	}); err != nil {
		t.Fatalf("UpsertStrmRecord u115 failed: %v", err)
	}
	if err := fx.db.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u139",
		MediaKey:     "file:139_shared",
		MediaRelPath: rel,
		PickCode:     "",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatalf("UpsertStrmMediaInfo u139 failed: %v", err)
	}

	u115Rec := &domain.StrmRecord{StorageSlug: "u115", MediaRelPath: rel}
	st, lastErr := fx.srv.lookupStrmMediaInfoStatus(ctx, u115Rec)
	if st != "" || lastErr != "" {
		t.Fatalf("u115 无缓存时不应串用 u139 状态: status=%q err=%q", st, lastErr)
	}

	u139Rec := &domain.StrmRecord{StorageSlug: "u139", MediaRelPath: rel}
	st139, _ := fx.srv.lookupStrmMediaInfoStatus(ctx, u139Rec)
	if st139 != "ready" {
		t.Fatalf("u139 自身应命中 ready，实际=%q", st139)
	}

	// 验证 STRM 列表接口对 u115 展示 pending 而非串用 u139 的 ready
	rr := fx.doJSON(t, http.MethodGet, "/api/v1/cloud/strm/records", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/cloud/strm/records status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []struct {
			StorageSlug     string `json:"storage_slug"`
			MediaInfoStatus string `json:"mediainfo_status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response failed: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].StorageSlug != "u115" || resp.Items[0].MediaInfoStatus != "pending" {
		t.Fatalf("u115 STRM 列表项 mediainfo_status 应为 pending（不串用 u139 ready），实际=%+v", resp.Items)
	}
}

// TestBatch4D_R17_02_SchedulerDisabledJobsReloadPreservesOverrideDisabled 验证 H20-R17-02：
// 保存 SchedulerDisabledJobs 时仅暂停列表内任务、仅恢复明确从旧禁用列表移出的任务，
// 绝不误启因 BuiltinOverride/间隔=0 处于禁用态的其他任务，并拒绝非法非数组载荷。
func TestBatch4D_R17_02_SchedulerDisabledJobsReloadPreservesOverrideDisabled(t *testing.T) {
	fx := newBatch4DTestFixture(t, true)
	defer fx.cleanup()
	ctx := context.Background()

	trig, err := scheduler.NewIntervalTrigger(30*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	noop := func(context.Context, scheduler.ProgressReporter) error { return nil }
	// 1. cookiecloud 因业务配置（如间隔=0）注册为禁用，不在 SchedulerDisabledJobs 中
	if err := fx.sched.Register(scheduler.JobConfig{
		ID:             scheduler.JobCookieCloud,
		Name:           "CookieCloud",
		Trigger:        nil,
		DefaultTrigger: trig,
		Fn:             noop,
	}); err != nil {
		t.Fatal(err)
	}
	// 2. job_a 当前启用；job_b 先前在 SchedulerDisabledJobs 中已暂停
	if err := fx.sched.Register(scheduler.JobConfig{
		ID:             "job_a",
		Name:           "Job A",
		Trigger:        trig,
		DefaultTrigger: trig,
		Fn:             noop,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.sched.Register(scheduler.JobConfig{
		ID:             "job_b",
		Name:           "Job B",
		Trigger:        nil,
		DefaultTrigger: trig,
		Fn:             noop,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.db.SetConfig(ctx, SchedulerDisabledJobsConfigKey, []string{"job_b"}); err != nil {
		t.Fatal(err)
	}

	// 非法载荷（非字符串数组 / null）应被 400 拒绝且不影响 cookiecloud 禁用态
	for _, badBody := range [][]byte{[]byte(`"not-an-array"`), []byte(`null`), []byte(`[123]`)} {
		rr := fx.doJSON(t, http.MethodPost, "/api/v1/system/setting/SchedulerDisabledJobs", badBody)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("非法载荷 %s 应返回 400，实际=%d body=%s", string(badBody), rr.Code, rr.Body.String())
		}
		if fx.sched.IsJobEnabled(scheduler.JobCookieCloud) {
			t.Fatalf("非法载荷不应误启 cookiecloud")
		}
	}

	// 提交 ["job_a"]（移出 job_b，新增 job_a）：job_a 暂停、job_b 恢复、cookiecloud 必须保持禁用
	rr := fx.doJSON(t, http.MethodPost, "/api/v1/system/setting/SchedulerDisabledJobs", []string{"job_a"})
	if rr.Code != http.StatusOK {
		t.Fatalf("保存合法 SchedulerDisabledJobs 失败: code=%d body=%s", rr.Code, rr.Body.String())
	}
	if fx.sched.IsJobEnabled(scheduler.JobCookieCloud) {
		t.Fatal("cookiecloud 因配置禁用且从未在 SchedulerDisabledJobs 中，绝不能被误启")
	}
	if fx.sched.IsJobEnabled("job_a") {
		t.Fatal("新加入禁用列表的 job_a 应已暂停")
	}
	if !fx.sched.IsJobEnabled("job_b") {
		t.Fatal("明确从禁用列表移出的 job_b 应恢复启用")
	}
}

// TestBatch4D_R17_03_SetSchedulerJobDisabledConcurrentNoLostUpdate 验证 H20-R17-03：
// 并发调用 SetSchedulerJobDisabled 与 HTTP 开关不同任务时受互斥锁串行化保护，DB 与内存零丢写。
func TestBatch4D_R17_03_SetSchedulerJobDisabledConcurrentNoLostUpdate(t *testing.T) {
	fx := newBatch4DTestFixture(t, true)
	defer fx.cleanup()
	ctx := context.Background()

	trig, err := scheduler.NewIntervalTrigger(15*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	const nJobs = 12
	jobIDs := make([]string, nJobs)
	for i := 0; i < nJobs; i++ {
		id := fmt.Sprintf("concurrent_job_%02d", i)
		jobIDs[i] = id
		if err := fx.sched.Register(scheduler.JobConfig{
			ID:             id,
			Name:           id,
			Trigger:        trig,
			DefaultTrigger: trig,
			Fn:             func(context.Context, scheduler.ProgressReporter) error { return nil },
		}); err != nil {
			t.Fatal(err)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, nJobs)
	for _, id := range jobIDs {
		jobID := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rr := fx.doJSON(t, http.MethodPost, "/api/v1/system/scheduler/"+jobID+"/enabled", map[string]any{"enabled": false})
			if rr.Code != http.StatusOK {
				errCh <- fmt.Errorf("job=%s HTTP %d: %s", jobID, rr.Code, rr.Body.String())
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	disabledSet := LoadDisabledSchedulerJobs(ctx, fx.db)
	for _, id := range jobIDs {
		if !disabledSet[id] {
			t.Fatalf("并发暂停丢失写入: job %q 未出现在持久化 SchedulerDisabledJobs=%v", id, disabledSet)
		}
		if fx.sched.IsJobEnabled(id) {
			t.Fatalf("job %q 内存调度器状态应为禁用", id)
		}
	}
}

// TestBatch4D_R17_04_EnvSettingNoDualKeyShadowStaleRead 验证 H20-R17-04：
// UpdateEnv 与 readSettingValueForPrincipal 对所有运行期环境键统一消除双键裸键阴影读。
func TestBatch4D_R17_04_EnvSettingNoDualKeyShadowStaleRead(t *testing.T) {
	fx := newBatch4DTestFixture(t, false)
	defer fx.cleanup()
	ctx := context.Background()

	// 1. 先经 /system/setting/PROXY_HOST 写裸键，再经 UpdateEnv 更新为新代理地址
	rrSet := fx.doJSON(t, http.MethodPost, "/api/v1/system/setting/PROXY_HOST", "http://127.0.0.1:7890")
	if rrSet.Code != http.StatusOK {
		t.Fatalf("POST setting PROXY_HOST failed: %d %s", rrSet.Code, rrSet.Body.String())
	}
	if _, blocked, _, err := fx.cfgMgr.UpdateEnv(ctx, map[string]any{"PROXY_HOST": "http://127.0.0.1:8888"}); err != nil || len(blocked) > 0 {
		t.Fatalf("UpdateEnv failed: blocked=%v err=%v", blocked, err)
	}

	// 2. 即使 DB 中人为残留陈旧裸键 TMDB_LOCALE 与新版 Env:TMDB_LOCALE，读取也须优先 Env:TMDB_LOCALE
	if err := fx.db.SetConfig(ctx, "TMDB_LOCALE", "en-US"); err != nil {
		t.Fatal(err)
	}
	if err := fx.db.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-TW"); err != nil {
		t.Fatal(err)
	}

	// 单键读取（带 reveal=1 检查实际代理地址值）
	rrProxy := fx.doJSON(t, http.MethodGet, "/api/v1/system/setting/PROXY_HOST?reveal=1", nil)
	if rrProxy.Code != http.StatusOK {
		t.Fatalf("GET PROXY_HOST failed: %d %s", rrProxy.Code, rrProxy.Body.String())
	}
	var singleResp struct {
		Data struct {
			Value any `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrProxy.Body.Bytes(), &singleResp); err != nil {
		t.Fatal(err)
	}
	if singleResp.Data.Value != "http://127.0.0.1:8888" {
		t.Fatalf("GET /system/setting/PROXY_HOST 读回陈旧裸键阴影: got=%v", singleResp.Data.Value)
	}

	// 批量读取
	rrBatch := fx.doJSON(t, http.MethodGet, "/api/v1/system/settings/batch?keys=PROXY_HOST,TMDB_LOCALE&reveal=1", nil)
	if rrBatch.Code != http.StatusOK {
		t.Fatalf("GET settings/batch failed: %d %s", rrBatch.Code, rrBatch.Body.String())
	}
	var batchResp struct {
		Data struct {
			Values map[string]any `json:"values"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrBatch.Body.Bytes(), &batchResp); err != nil {
		t.Fatal(err)
	}
	if batchResp.Data.Values["PROXY_HOST"] != "http://127.0.0.1:8888" {
		t.Fatalf("batch PROXY_HOST 期望最新值，实际=%v", batchResp.Data.Values["PROXY_HOST"])
	}
	if batchResp.Data.Values["TMDB_LOCALE"] != "zh-TW" {
		t.Fatalf("batch TMDB_LOCALE 应优先 Env:TMDB_LOCALE 消除陈旧裸键阴影，实际=%v", batchResp.Data.Values["TMDB_LOCALE"])
	}
}

// TestBatch4D_R17_05_SystemSettingCaseCanonicalization 验证 H20-R17-05：
// POST/GET /system/setting/{key} 对已知配置键大小写变体自动归一化为规范键名，不落盘影子键且保留掩码凭据。
func TestBatch4D_R17_05_SystemSettingCaseCanonicalization(t *testing.T) {
	fx := newBatch4DTestFixture(t, false)
	defer fx.cleanup()
	ctx := context.Background()

	// 预置规范键 Notifications（含敏感 token）
	initial := []map[string]any{
		{
			"id":      "n1",
			"name":    "orig_channel",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"token": "real_bot_secret_token_12345",
			},
		},
	}
	if err := fx.db.SetConfig(ctx, "Notifications", initial); err != nil {
		t.Fatal(err)
	}

	// 通过全小写路径更新并回传掩码占位符 ******
	updated := []map[string]any{
		{
			"id":      "n1",
			"name":    "updated_channel",
			"type":    "telegram",
			"enabled": false,
			"config": map[string]any{
				"token": "******",
			},
		},
	}
	rr := fx.doJSON(t, http.MethodPost, "/api/v1/system/setting/notifications", updated)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /system/setting/notifications 失败: code=%d body=%s", rr.Code, rr.Body.String())
	}

	// 不应产生小写影子键
	if _, shadowExists, _ := fx.db.GetConfig(ctx, "notifications"); shadowExists {
		t.Fatal("不应在 systemconfig 中创建小写影子键 notifications")
	}

	// 规范键 Notifications 应已更新且原 token 被无损保留
	rawCanon, ok, err := fx.db.GetConfig(ctx, "Notifications")
	if err != nil || !ok {
		t.Fatalf("规范键 Notifications 缺失: ok=%v err=%v", ok, err)
	}
	arr, ok := rawCanon.([]any)
	if !ok || len(arr) != 1 {
		t.Fatalf("Notifications 结构异常: %#v", rawCanon)
	}
	item, _ := arr[0].(map[string]any)
	cfgMap, _ := item["config"].(map[string]any)
	if item["name"] != "updated_channel" || cfgMap["token"] != "real_bot_secret_token_12345" {
		t.Fatalf("Notifications 未归一化更新或未保留掩码密钥: %#v", item)
	}

	// 全大写 GET 同样读到规范键最新值
	rrGet := fx.doJSON(t, http.MethodGet, "/api/v1/system/setting/NOTIFICATIONS", nil)
	if rrGet.Code != http.StatusOK {
		t.Fatalf("GET NOTIFICATIONS 失败: %d %s", rrGet.Code, rrGet.Body.String())
	}
	if !bytes.Contains(rrGet.Body.Bytes(), []byte("updated_channel")) {
		t.Fatalf("GET NOTIFICATIONS 未返回规范键更新后的内容: %s", rrGet.Body.String())
	}
}

// TestBatch4D_R17_06_MCPAuthenticatorFailClosedOnEmptyAndCorruptDBScopes 验证 H20-R17-06（端到端鉴权）：
// 即使令牌归属 canonical admin，DB 中显式空权限 []、空串或损坏 JSON 经 dbMCPKeyStore + mcp.Authenticator 鉴权后严格零权限 Fail-Closed。
func TestBatch4D_R17_06_MCPAuthenticatorFailClosedOnEmptyAndCorruptDBScopes(t *testing.T) {
	fx := newBatch4DTestFixture(t, false)
	defer fx.cleanup()
	ctx := context.Background()

	adminUser, err := fx.db.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("GetUserByName(admin) failed: %v", err)
	}
	ownerID := userOwnerIdentity(adminUser)

	keyStore := NewDBMCPKeyStore(fx.db, "admin")
	authenticator := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: fx.cfgMgr.Bootstrap.GetAPIToken,
		Superuser:        "admin",
		KeyStore:         keyStore,
	})

	// 场景 1：经 CreateMcpApiKey 显式传入 Scopes: []string{}
	kid1, prefix1, plain1, hash1, err := mcp.GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.db.CreateMcpApiKey(ctx, &db.McpApiKey{
		UserID:        adminUser.ID,
		OwnerIdentity: ownerID,
		KeyID:         kid1,
		KeyHash:       hash1,
		KeyPrefix:     prefix1,
		Name:          "EmptyScopesAdminKey",
		Scopes:        []string{},
	}); err != nil {
		t.Fatalf("CreateMcpApiKey failed: %v", err)
	}

	// 场景 2：DB 行中存在损坏 JSON scopes
	kid2, prefix2, plain2, hash2, err := mcp.GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.db.Exec(ctx, `
		INSERT INTO mcpapikey (user_id, owner_identity, key_id, key_hash, key_prefix, name, scopes, created_at)
		VALUES (?, ?, ?, ?, ?, 'CorruptAdminKey', '{broken-json', ?)
	`, adminUser.ID, ownerID, kid2, hash2, prefix2, time.Now().UTC()); err != nil {
		t.Fatalf("insert corrupt key failed: %v", err)
	}

	// 场景 3：DB 行中存在空串 scopes
	kid3, prefix3, plain3, hash3, err := mcp.GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.db.Exec(ctx, `
		INSERT INTO mcpapikey (user_id, owner_identity, key_id, key_hash, key_prefix, name, scopes, created_at)
		VALUES (?, ?, ?, ?, ?, 'BlankAdminKey', '', ?)
	`, adminUser.ID, ownerID, kid3, hash3, prefix3, time.Now().UTC()); err != nil {
		t.Fatalf("insert blank key failed: %v", err)
	}

	for name, token := range map[string]string{
		"explicit_empty": plain1,
		"corrupt_json":   plain2,
		"blank_string":   plain3,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		principal, err := authenticator.Authenticate(req)
		if err != nil {
			t.Fatalf("%s Authenticate unexpected err: %v", name, err)
		}
		if len(principal.Scopes) != 0 || principal.HasScope(mcp.ScopeRead) || principal.HasScope(mcp.ScopeAdmin) {
			t.Fatalf("%s 必须 Fail-Closed 保持零权限，实际 scopes=%v HasAdmin=%v",
				name, principal.Scopes, principal.HasScope(mcp.ScopeAdmin))
		}
	}
}
