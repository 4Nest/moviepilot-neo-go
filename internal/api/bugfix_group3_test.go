package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

func setupGroup3TestServer(t *testing.T) (http.Handler, *db.DB, string, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	safeMediaDir := filepath.Join(tmpDir, "safe_media_root")
	// 注意：safeMediaDir 需在 ConfigDir 外部才不会被 ProtectedDirs(ConfigDir) 拦截
	extSafeDir := t.TempDir()
	safeSaveDir := filepath.Join(extSafeDir, "downloads", "tv")
	_ = os.MkdirAll(safeMediaDir, 0o755)
	_ = os.MkdirAll(safeSaveDir, 0o755)

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "group3_test_secret_key_001",
		ResourceSecretKey:                "group3_test_res_secret_001",
		APIToken:                         "group3_global_api_token_xyz",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(64)
	t.Cleanup(func() { bus.Close() })
	lru := cache.NewShardedLRU(256, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	pwHash, err := auth.HashPassword("Alice@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "alice",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}

	lexEng := metainfo.NewEngine(metainfo.ParseOptions{})
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		Recognizer: lexEng,
		Events:     bus,
	})

	// 生产模式 PluginManager（不开 AllowLocalRegistryForTest、不传 HTTPClient，启用真实 SSRF 防护）
	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:      filepath.Join(tmpDir, "plugins"),
		ConfigDir:       tmpDir,
		CoreVersion:     "v2.0.0-go",
		Superuser:       boot.Superuser,
		ProxySignSecret: []byte(boot.ResourceSecretKey),
	}, pluginhost.Capabilities{
		SystemConfig: database,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pluginMgr.Shutdown(context.Background()) })

	wfReg := workflow.NewRegistry()
	wfDeps := &workflow.ActionDeps{
		ConfigStore: database,
		Recognizer:  lexEng,
	}
	wfEngine := workflow.NewEngine(wfReg, wfDeps)
	wfSim := workflow.NewSimulator(wfReg, wfDeps)

	deps := api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		Recognizer:     lexEng,
		LexEngine:      lexEng,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		WorkflowEngine: wfEngine,
		WorkflowSim:    wfSim,
		PluginManager:  pluginMgr,
		PluginHost:     pluginMgr,
	}
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return boot.APIToken },
		Superuser:        boot.Superuser,
		KeyStore:         api.NewDBMCPKeyStore(database, boot.Superuser),
	})
	deps.MCPServer = mcp.NewServer(mcpAuth, api.NewMCPBackend(deps))

	srv := api.NewServer(deps)

	adminUser, _ := database.GetUserByName(ctx, "admin")
	aliceUser, _ := database.GetUserByName(ctx, "alice")
	adminJWT, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, adminUser.IsSuperuser, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	aliceJWT, err := authSvc.CreateToken(aliceUser.ID, aliceUser.Name, aliceUser.IsSuperuser, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, aliceUser.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler(), database, adminJWT, aliceJWT, safeSaveDir
}

func doJSONReq(t *testing.T, h http.Handler, method, path, bearer, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Buffer
	if body != "" {
		rd = bytes.NewBufferString(body)
	} else {
		rd = bytes.NewBuffer(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestBugfixGroup3_MCPScopesAndSubscribeFullLifecycle(t *testing.T) {
	handler, database, adminJWT, aliceJWT, safeSaveDir := setupGroup3TestServer(t)

	// ==================== 1. BUG-002：MCP 个人密钥 scopes 签发校验与权限隔离 ====================
	// 1.1 非法 scopes（空切片、未知值、普通用户申请 admin）一律 400
	for _, bad := range []struct {
		jwt  string
		body string
	}{
		{adminJWT, `{"name":"empty-scopes","scopes":[]}`},
		{adminJWT, `{"name":"unknown-scope","scopes":["read","superroot"]}`},
		{aliceJWT, `{"name":"alice-escalate","scopes":["read","admin"]}`},
	} {
		rec := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp/keys", bad.jwt, "", bad.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法 scopes 请求 %s 必须返回 400，实际 code=%d body=%s", bad.body, rec.Code, rec.Body.String())
		}
	}

	// 1.2 普通用户未传 scopes 时默认授予 ["read","subscribe","download"]（自动剔除 admin）
	recAliceDefault := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp/keys", aliceJWT, "", `{"name":"alice-default"}`)
	if recAliceDefault.Code != http.StatusOK {
		t.Fatalf("普通用户默认签发密钥失败: code=%d body=%s", recAliceDefault.Code, recAliceDefault.Body.String())
	}
	var aliceKeyResp struct {
		Scopes []string `json:"scopes"`
		APIKey string   `json:"api_key"`
	}
	if err := json.Unmarshal(recAliceDefault.Body.Bytes(), &aliceKeyResp); err != nil {
		t.Fatal(err)
	}
	if strings.Join(aliceKeyResp.Scopes, ",") != "read,subscribe,download" {
		t.Fatalf("普通用户默认 scopes 应为 read,subscribe,download，实际 %v", aliceKeyResp.Scopes)
	}

	// 1.3 管理员签发只读密钥 scopes=["read"] 与全权限密钥（默认）
	recReadOnly := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp/keys", adminJWT, "", `{"name":"mcp-readonly","scopes":["read"]}`)
	if recReadOnly.Code != http.StatusOK {
		t.Fatalf("管理员签发只读密钥失败: code=%d body=%s", recReadOnly.Code, recReadOnly.Body.String())
	}
	var roKey struct {
		KeyID  string   `json:"key_id"`
		Scopes []string `json:"scopes"`
		APIKey string   `json:"api_key"`
	}
	_ = json.Unmarshal(recReadOnly.Body.Bytes(), &roKey)
	if len(roKey.Scopes) != 1 || roKey.Scopes[0] != "read" {
		t.Fatalf("创建响应未返回精确 scopes=[read]: %+v", roKey)
	}

	recFull := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp/keys", adminJWT, "", `{"name":"mcp-full"}`)
	var fullKey struct {
		Scopes []string `json:"scopes"`
		APIKey string   `json:"api_key"`
	}
	_ = json.Unmarshal(recFull.Body.Bytes(), &fullKey)
	if strings.Join(fullKey.Scopes, ",") != "read,subscribe,download,admin" {
		t.Fatalf("管理员默认 scopes 应为全部 4 项，实际 %v", fullKey.Scopes)
	}

	// GET /api/v1/mcp/keys 列表完整返回 scopes
	recListKeys := doJSONReq(t, handler, http.MethodGet, "/api/v1/mcp/keys", adminJWT, "", "")
	if recListKeys.Code != http.StatusOK || !strings.Contains(recListKeys.Body.String(), `"scopes":["read"]`) {
		t.Fatalf("GET /api/v1/mcp/keys 未完整返回持久化 scopes: %s", recListKeys.Body.String())
	}

	// ==================== 2. BUG-016：MCP subscribe.add 与 subscribe.update 完整字段映射与持久化 ====================
	// 2.1 非法入参拦截（未知媒体类型、负数 tmdbid/season）
	for _, badArgs := range []string{
		`{"title":"   ","type":"电影","tmdbid":603}`,
		`{"title":"未知类型","type":"漫画","tmdbid":603}`,
		`{"title":"负TMDB","type":"电影","tmdbid":-1}`,
		`{"title":"负季号","type":"电视剧","tmdbid":1399,"season":-2}`,
	} {
		rpcPayload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"subscribe.add","arguments":` + badArgs + `}}`
		rr := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp", "", fullKey.APIKey, rpcPayload)
		if rr.Code == http.StatusOK && !strings.Contains(rr.Body.String(), `"isError":true`) {
			t.Fatalf("非法 subscribe.add 参数 %s 必须报错拒绝，实际 code=%d body=%s", badArgs, rr.Code, rr.Body.String())
		}
	}

	// 2.2 完整字段创建剧集订阅
	addArgs := map[string]any{
		"title":                 "怪奇物语",
		"year":                  "2025",
		"type":                  "电视剧",
		"tmdbid":                66732,
		"imdbid":                "tt4574334",
		"season":                5,
		"total_episode":         8,
		"start_episode":         2,
		"quality":               "WEB-DL",
		"resolution":            "2160p",
		"effect":                "DV",
		"include":               "HDR",
		"exclude":               "CAM",
		"filter_groups":         []string{"4K优选"},
		"sites":                 []int{1, 3},
		"downloader":            "qB-Main",
		"save_path":             safeSaveDir,
		"best_version":          true,
		"include_variants":      true,
		"include_variant_types": []string{"Plus", "Special"},
		"search_imdbid":         true,
		"custom_words":          "Stranger.Things => 怪奇物语",
		"keyword":               "Stranger Things S05",
		"media_category":        "欧美剧",
		"episode_group":         "eg-005",
	}
	addRPC, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "subscribe.add",
			"arguments": addArgs,
		},
	})
	rrAdd := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp", "", fullKey.APIKey, string(addRPC))
	if rrAdd.Code != http.StatusOK {
		t.Fatalf("MCP subscribe.add 调用失败: code=%d body=%s", rrAdd.Code, rrAdd.Body.String())
	}
	var addOut struct {
		Result struct {
			StructuredContent struct {
				Success bool  `json:"success"`
				ID      int64 `json:"id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rrAdd.Body.Bytes(), &addOut); err != nil || !addOut.Result.StructuredContent.Success || addOut.Result.StructuredContent.ID <= 0 {
		t.Fatalf("MCP subscribe.add 未成功创建订阅: body=%s", rrAdd.Body.String())
	}
	subID := addOut.Result.StructuredContent.ID

	// 通过 GET /api/v1/subscribe/{id} 核验数据库全字段真实持久化
	rrGet1 := doJSONReq(t, handler, http.MethodGet, "/api/v1/subscribe/"+strconv.FormatInt(subID, 10), adminJWT, "", "")
	if rrGet1.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/subscribe/%d 失败: %d %s", subID, rrGet1.Code, rrGet1.Body.String())
	}
	var dbSub1 chain.SubscribeRecord
	if err := json.Unmarshal(rrGet1.Body.Bytes(), &dbSub1); err != nil {
		t.Fatal(err)
	}
	if dbSub1.Name != "怪奇物语" || dbSub1.TMDBID != 66732 || dbSub1.IMDBID != "tt4574334" || dbSub1.Season != 5 ||
		dbSub1.TotalEpisode != 8 || dbSub1.StartEpisode != 2 || dbSub1.Quality != "WEB-DL" || dbSub1.Resolution != "2160p" ||
		dbSub1.Effect != "DV" || dbSub1.Include != "HDR" || dbSub1.Exclude != "CAM" ||
		len(dbSub1.FilterGroups) != 1 || dbSub1.FilterGroups[0] != "4K优选" ||
		len(dbSub1.Sites) != 2 || dbSub1.Downloader != "qB-Main" || dbSub1.SavePath != safeSaveDir ||
		!dbSub1.BestVersion || !dbSub1.IncludeVariants || !dbSub1.SearchIMDBID ||
		dbSub1.MediaCategory != "欧美剧" || dbSub1.EpisodeGroup == nil || *dbSub1.EpisodeGroup != "eg-005" {
		t.Fatalf("subscribe.add 持久化字段缺失或失真: %+v", dbSub1)
	}

	// 2.3 验证 BUG-002 只读密钥调用 subscribe.delete 被 403/-32003 拦截，且订阅记录完好无损！
	delAttempt := `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"subscribe.delete","arguments":{"id":` + strconv.FormatInt(subID, 10) + `}}}`
	rrRoDel := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp", "", roKey.APIKey, delAttempt)
	if rrRoDel.Code != http.StatusForbidden || !strings.Contains(rrRoDel.Body.String(), "-32003") {
		t.Fatalf("scopes=[read] 越权调用 subscribe.delete 必须返回 403/-32003，实际 code=%d body=%s", rrRoDel.Code, rrRoDel.Body.String())
	}

	// 2.4 subscribe.update 拦截敏感目录 save_path（如 /etc 或 ConfigDir）
	badPathRPC := `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"subscribe.update","arguments":{"id":` + strconv.FormatInt(subID, 10) + `,"save_path":"/etc/evil"}}}`
	rrBadPath := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp", "", fullKey.APIKey, badPathRPC)
	if !strings.Contains(rrBadPath.Body.String(), `"isError":true`) && rrBadPath.Code == http.StatusOK {
		t.Fatalf("subscribe.update 传入敏感路径 /etc/evil 必须报错拦截，实际 body=%s", rrBadPath.Body.String())
	}

	// 2.5 subscribe.update 更新全套白名单字段，且返回值与 GET /api/v1/subscribe/{id} 100% 一致
	newSaveDir := filepath.Join(filepath.Dir(safeSaveDir), "anime_4k")
	_ = os.MkdirAll(newSaveDir, 0o755)
	updArgs := map[string]any{
		"id":             subID,
		"state":          "P",
		"quality":        "BluRay",
		"resolution":     "1080p",
		"effect":         "HDR10",
		"include":        "x265",
		"exclude":        "720p",
		"filter_groups":  []string{"洗版组A", "洗版组B"},
		"sites":          []int{2, 5},
		"downloader":     "TR-Backup",
		"save_path":      newSaveDir,
		"total_episode":  10,
		"start_episode":  3,
		"best_version":   false,
		"search_imdbid":  false,
		"keyword":        "Stranger Things Final",
		"custom_words":   "ST5 => 怪奇物语",
		"media_category": "科幻美剧",
		"episode_group":  "eg-updated",
	}
	updRPC, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      13,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "subscribe.update",
			"arguments": updArgs,
		},
	})
	rrUpd := doJSONReq(t, handler, http.MethodPost, "/api/v1/mcp", "", fullKey.APIKey, string(updRPC))
	if rrUpd.Code != http.StatusOK {
		t.Fatalf("subscribe.update 失败: code=%d body=%s", rrUpd.Code, rrUpd.Body.String())
	}
	var updOut struct {
		Result struct {
			StructuredContent struct {
				Success   bool                `json:"success"`
				Subscribe mcp.SubscribeRecord `json:"subscribe"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rrUpd.Body.Bytes(), &updOut); err != nil || !updOut.Result.StructuredContent.Success {
		t.Fatalf("解析 subscribe.update 响应失败: err=%v body=%s", err, rrUpd.Body.String())
	}

	rrGet2 := doJSONReq(t, handler, http.MethodGet, "/api/v1/subscribe/"+strconv.FormatInt(subID, 10), adminJWT, "", "")
	var dbSub2 chain.SubscribeRecord
	_ = json.Unmarshal(rrGet2.Body.Bytes(), &dbSub2)

	retSub := updOut.Result.StructuredContent.Subscribe
	if dbSub2.State != "P" || retSub.State != dbSub2.State ||
		dbSub2.Quality != "BluRay" || retSub.Quality != dbSub2.Quality ||
		dbSub2.Resolution != "1080p" || retSub.Resolution != dbSub2.Resolution ||
		dbSub2.Effect != "HDR10" || retSub.Effect != dbSub2.Effect ||
		dbSub2.Include != "x265" || retSub.Include != dbSub2.Include ||
		dbSub2.Exclude != "720p" || retSub.Exclude != dbSub2.Exclude ||
		dbSub2.Downloader != "TR-Backup" || retSub.Downloader != dbSub2.Downloader ||
		dbSub2.SavePath != newSaveDir || retSub.SavePath != dbSub2.SavePath ||
		dbSub2.TotalEpisode != 10 || retSub.TotalEpisode != dbSub2.TotalEpisode ||
		dbSub2.StartEpisode != 3 || retSub.StartEpisode != dbSub2.StartEpisode ||
		dbSub2.BestVersion != false || retSub.BestVersion != 0 ||
		dbSub2.SearchIMDBID != false || retSub.SearchIMDBID != 0 ||
		dbSub2.Keyword != "Stranger Things Final" || retSub.Keyword != dbSub2.Keyword ||
		dbSub2.MediaCategory != "科幻美剧" || retSub.MediaCategory != dbSub2.MediaCategory ||
		dbSub2.EpisodeGroup == nil || *dbSub2.EpisodeGroup != "eg-updated" || retSub.EpisodeGroup != "eg-updated" {
		t.Fatalf("subscribe.update 返回值或数据库持久化不一致:\nMCP=%+v\nREST=%+v", retSub, dbSub2)
	}
	_ = database
}

func TestBugfixGroup3_PluginSecurityAndWorkflowValidationAndSimulate(t *testing.T) {
	handler, database, adminJWT, _, _ := setupGroup3TestServer(t)
	ctx := context.Background()

	// ==================== 1. BUG-019：插件回滚路径穿越拦截 ====================
	rrTrav := doJSONReq(t, handler, http.MethodPost, "/api/v1/plugin/..%2f..%2fconfig/rollback", adminJWT, "", `{}`)
	if rrTrav.Code != http.StatusBadRequest {
		t.Fatalf("路径穿越回滚请求必须直接返回 400 Bad Request，实际 code=%d body=%s", rrTrav.Code, rrTrav.Body.String())
	}
	if strings.Contains(rrTrav.Body.String(), "logs") || strings.Contains(rrTrav.Body.String(), "user.db") {
		t.Fatalf("回滚错误响应严禁泄露配置目录信息: %s", rrTrav.Body.String())
	}

	// ==================== 2. BUG-020：插件源与下载代理 SSRF 拦截 ====================
	rrSSRFReg := doJSONReq(t, handler, http.MethodPost, "/api/v1/plugin/registries", adminJWT, "", `{"id":"local-probe","name":"Probe","url":"http://127.0.0.1:14500/healthz"}`)
	if rrSSRFReg.Code != http.StatusBadRequest {
		t.Fatalf("内网/本机插件源 SSRF 必须返回 400，实际 code=%d body=%s", rrSSRFReg.Code, rrSSRFReg.Body.String())
	}
	rrSSRFProxy := doJSONReq(t, handler, http.MethodPost, "/api/v1/plugin/registries", adminJWT, "", `{"download_proxy":"http://169.254.169.254/latest/"}`)
	if rrSSRFProxy.Code != http.StatusBadRequest {
		t.Fatalf("云元数据地址下载代理 SSRF 必须返回 400，实际 code=%d body=%s", rrSSRFProxy.Code, rrSSRFProxy.Body.String())
	}

	// ==================== 3. BUG-014：工作流 trigger_type 与 5 段 Cron 严格校验 ====================
	badWorkflows := []string{
		`{"name":"bad-trigger","trigger_type":"bogus"}`,
		`{"name":"timer-no-cron","trigger_type":"timer","timer":""}`,
		`{"name":"timer-bogus-cron","trigger_type":"timer","timer":"bogus"}`,
		`{"name":"timer-6field","trigger_type":"timer","timer":"0 0 8 * * *"}`,
		`{"name":"manual-bad-timer","trigger_type":"manual","timer":"99 99 * * *"}`,
	}
	for _, body := range badWorkflows {
		rr := doJSONReq(t, handler, http.MethodPost, "/api/v1/workflow", adminJWT, "", body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("非法工作流创建 %s 必须返回 400，实际 code=%d body=%s", body, rr.Code, rr.Body.String())
		}
	}
	wfs, err := database.ListWorkflows(ctx)
	if err != nil || len(wfs) != 0 {
		t.Fatalf("非法工作流被拒后绝不能写入数据库，实际条数=%d err=%v", len(wfs), err)
	}

	// 创建一条含真实节点的合法工作流（未传 trigger_type 时默认归一为 manual）
	validWFBody := `{
		"name": "每日自动推演流",
		"actions": [
			{"id": "n1", "type": "FetchTorrentsAction", "name": "搜索资源", "data": {"name": "Interstellar"}},
			{"id": "n2", "type": "FilterTorrentsAction", "name": "过滤资源", "data": {}}
		],
		"flows": [
			{"id": "e1", "source": "n1", "target": "n2"}
		]
	}`
	rrCreateWF := doJSONReq(t, handler, http.MethodPost, "/api/v1/workflow", adminJWT, "", validWFBody)
	if rrCreateWF.Code != http.StatusOK {
		t.Fatalf("创建合法工作流失败: code=%d body=%s", rrCreateWF.Code, rrCreateWF.Body.String())
	}
	var createdWF struct {
		Success bool           `json:"success"`
		Data    db.WorkflowRow `json:"data"`
	}
	_ = json.Unmarshal(rrCreateWF.Body.Bytes(), &createdWF)
	wfID := createdWF.Data.ID
	if wfID <= 0 || createdWF.Data.TriggerType != "manual" {
		t.Fatalf("合法工作流未正确保存或默认 trigger_type 非 manual: %+v", createdWF.Data)
	}

	// PUT 更新时传非法 trigger_type 或非法 timer 同样返回 400 且不污染原记录
	rrBadUpd := doJSONReq(t, handler, http.MethodPut, "/api/v1/workflow/"+strconv.FormatInt(wfID, 10), adminJWT, "", `{"trigger_type":"timer","timer":"bogus"}`)
	if rrBadUpd.Code != http.StatusBadRequest {
		t.Fatalf("PUT 非法工作流 Cron 必须返回 400，实际 %d %s", rrBadUpd.Code, rrBadUpd.Body.String())
	}

	// ==================== 4. BUG-030：POST /api/v1/workflow/simulate 按 workflow_id 真实加载节点 ====================
	rrSimOK := doJSONReq(t, handler, http.MethodPost, "/api/v1/workflow/simulate", adminJWT, "", `{"workflow_id":`+strconv.FormatInt(wfID, 10)+`,"scenario":"normal"}`)
	if rrSimOK.Code != http.StatusOK {
		t.Fatalf("按 workflow_id 模拟推演失败: code=%d body=%s", rrSimOK.Code, rrSimOK.Body.String())
	}
	var simResp struct {
		Success bool                              `json:"success"`
		Data    workflow.WorkflowSimulateResponse `json:"data"`
	}
	if err := json.Unmarshal(rrSimOK.Body.Bytes(), &simResp); err != nil {
		t.Fatal(err)
	}
	if len(simResp.Data.ExecutionOrder) != 2 || len(simResp.Data.Nodes) != 2 {
		t.Fatalf("workflow/simulate 按 workflow_id=%d 未从 DB 加载 2 个节点执行推演: %+v", wfID, simResp.Data)
	}

	// 不存在的 workflow_id 推演返回 404
	rrSim404 := doJSONReq(t, handler, http.MethodPost, "/api/v1/workflow/simulate", adminJWT, "", `{"workflow_id":999999,"scenario":"normal"}`)
	if rrSim404.Code != http.StatusNotFound {
		t.Fatalf("不存在的 workflow_id 推演必须返回 404，实际 %d %s", rrSim404.Code, rrSim404.Body.String())
	}

	// ==================== 5. BUG-012 & BUG-025：不存在的工作流 PUT/DELETE/start/pause/reset 统一返回 404 ====================
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPut, "/api/v1/workflow/999999", `{"name":"ghost"}`},
		{http.MethodDelete, "/api/v1/workflow/999999", ""},
		{http.MethodPost, "/api/v1/workflow/999999/start", ""},
		{http.MethodPost, "/api/v1/workflow/999999/pause", ""},
		{http.MethodPost, "/api/v1/workflow/999999/reset", ""},
	} {
		rr := doJSONReq(t, handler, tc.method, tc.path, adminJWT, "", tc.body)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%s %s 操作不存在的工作流必须返回 404，实际 code=%d body=%s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}
}
