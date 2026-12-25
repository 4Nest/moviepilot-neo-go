package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func setupIssue316Server(t *testing.T) (*Server, *db.DB, string, string) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue316.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	apiToken := "issue316_api_token_abcdef"
	boot := &config.BootstrapConfig{
		ConfigDir:                        t.TempDir(),
		ProjectName:                      "MoviePilot",
		SecretKey:                        "issue316-secret-key-0123456789abcdef",
		ResourceSecretKey:                "issue316-resource-secret-0123456789ab",
		APIToken:                         apiToken,
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure default admin: %v", err)
	}
	adminUser, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("get admin user: %v", err)
	}
	jwtTok, err := authSvc.CreateToken(
		adminUser.ID,
		adminUser.Name,
		adminUser.IsSuperuser,
		2,
		auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword),
		time.Hour,
	)
	if err != nil {
		t.Fatalf("issue jwt: %v", err)
	}

	strmRoot := filepath.Join(t.TempDir(), "strm")
	bus := eventbus.New(16)
	t.Cleanup(bus.Close)
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		SigningSecret:   boot.ResourceSecretKey,
		Store:           database,
	})
	srv := NewServer(Dependencies{
		Config:                 cfgMgr,
		DB:                     database,
		Auth:                   authSvc,
		Bus:                    bus,
		StrmWriter:             writer,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
	})
	return srv, database, jwtTok, apiToken
}

func TestIssue316_APITokenWhitelistAndPublicEndpoints(t *testing.T) {
	srv, _, _, apiToken := setupIssue316Server(t)
	h := srv.Handler()

	// 1. 移除的 4 个死键对 API Token 严格返回 403
	for _, deadKey := range []string{"DEFAULTFILTERRULES", "SEARCHSITES", "SUBSCRIBEDEFAULTSITES", "TORRENTPRIORITY"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/setting/"+deadKey+"?token="+apiToken, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("API Token 访问已移除键 %s 应返回 403，实际=%d body=%s", deadKey, rec.Code, rec.Body.String())
		}
	}

	// 2. 活键（含 UserFilterRuleGroups 迁移白名单）仍对 API Token 放行
	for _, aliveKey := range []string{"CustomIdentifiers", "SearchFilterRuleGroups", "UserFilterRuleGroups", "RssSites", "IndexerSites"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/setting/"+aliveKey+"?token="+apiToken, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("API Token 访问活键 %s 应返回 200，实际=%d body=%s", aliveKey, rec.Code, rec.Body.String())
		}
	}

	// 3. /system/global 不再回显 GLOBAL_IMAGE_CACHE，保留 ADVANCED_MODE / TMDB_IMAGE_DOMAIN
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/global?token=moviepilot", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/system/global status=%d", rec.Code)
	}
	var globalResp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &globalResp); err != nil {
		t.Fatal(err)
	}
	if _, exists := globalResp.Data["GLOBAL_IMAGE_CACHE"]; exists {
		t.Fatalf("/system/global 不应再回显 GLOBAL_IMAGE_CACHE: %v", globalResp.Data)
	}
	if _, exists := globalResp.Data["ADVANCED_MODE"]; !exists {
		t.Fatalf("/system/global 应保留 ADVANCED_MODE")
	}

	// 4. /system/global/user 不再回显 SEARCH_SOURCE，保留 RECOGNIZE_SOURCE
	req = httptest.NewRequest(http.MethodGet, "/api/v1/system/global/user?token="+apiToken, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/system/global/user status=%d", rec.Code)
	}
	var userResp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &userResp); err != nil {
		t.Fatal(err)
	}
	if _, exists := userResp.Data["SEARCH_SOURCE"]; exists {
		t.Fatalf("/system/global/user 不应再回显 SEARCH_SOURCE: %v", userResp.Data)
	}
	if _, exists := userResp.Data["RECOGNIZE_SOURCE"]; !exists {
		t.Fatalf("/system/global/user 应保留 RECOGNIZE_SOURCE")
	}

	// 5. /system/setting/public/{key} 对已移除项返回 404，对活键返回 200
	for _, removed := range []string{"GLOBAL_IMAGE_CACHE", "SEARCH_SOURCE"} {
		req = httptest.NewRequest(http.MethodGet, "/api/v1/system/setting/public/"+removed+"?token="+apiToken, nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("public setting %s 应返回 404，实际=%d", removed, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/system/setting/public/RECOGNIZE_SOURCE?token="+apiToken, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("public setting RECOGNIZE_SOURCE 应返回 200，实际=%d", rec.Code)
	}
}

func TestIssue316_StructuredJSONDirtyKeyPruning(t *testing.T) {
	ctx := context.Background()
	srv, database, jwtTok, _ := setupIssue316Server(t)
	h := srv.Handler()

	doJSON := func(method, target string, payload any) *httptest.ResponseRecorder {
		var body bytes.Buffer
		if payload != nil {
			_ = json.NewEncoder(&body).Encode(payload)
		}
		req := httptest.NewRequest(method, target, &body)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. ScrapingSwitchs：写入时裁剪未知脏键，仅保留 12 活键
	rec := doJSON(http.MethodPost, "/api/v1/system/setting/ScrapingSwitchs", map[string]any{
		"movie_nfo":      "overwrite",
		"movie_poster":   "skip",
		"episode_thumb":  "missingOnly",
		"movie_banner":   "overwrite",
		"movie_disc":     "overwrite",
		"season_banner":  "skip",
		"season_nfo":     "missingOnly",
		"season_thumb":   "missingOnly",
		"tv_banner":      "skip",
		"tv_thumb":       "skip",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST ScrapingSwitchs status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawSw, ok, err := database.GetConfig(ctx, "ScrapingSwitchs")
	if err != nil || !ok {
		t.Fatalf("GetConfig ScrapingSwitchs failed: ok=%v err=%v", ok, err)
	}
	swMap := rawSw.(map[string]any)
	if swMap["movie_nfo"] != "overwrite" || swMap["movie_poster"] != "skip" || swMap["episode_thumb"] != "missingOnly" {
		t.Fatalf("合法 ScrapingSwitchs 子键丢失: %v", swMap)
	}
	for _, dirty := range []string{"movie_banner", "movie_disc", "season_banner", "season_nfo", "season_thumb", "tv_banner", "tv_thumb"} {
		if _, exists := swMap[dirty]; exists {
			t.Fatalf("ScrapingSwitchs 写回未裁剪脏键 %s: %v", dirty, swMap)
		}
	}

	// 2. U115StrmConfig：保留活键、兼容别名归一、public_url 同步到 MP_PUBLIC_URL、裁剪 bdmv_main_stream_strm
	rec = doJSON(http.MethodPost, "/api/v1/system/setting/U115StrmConfig", map[string]any{
		"dir_strm_output":        "/media/strm_custom",
		"dir_strm_template":      "{{redirect_base}}/{{rel_path}}",
		"u115_channel_priority":  "cookie_first",
		"api_qps":                2.5,
		"downurl_qps":            1.5,
		"public_url":             "https://demo.example.com/",
		"multi_playback":         true,
		"bdmv_main_stream_strm":  true,
		"unknown_legacy_garbage": "drop_me",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST U115StrmConfig status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawU115, ok, err := database.GetConfig(ctx, U115StrmConfigKey)
	if err != nil || !ok {
		t.Fatalf("GetConfig U115StrmConfig failed")
	}
	uMap := rawU115.(map[string]any)
	if uMap["strm_output_dir"] != "/media/strm_custom" || uMap["strm_url_template"] != "{{redirect_base}}/{{rel_path}}" || uMap["channel_priority"] != "cookie_first" {
		t.Fatalf("U115StrmConfig 兼容别名未正确归一: %v", uMap)
	}
	if uMap["multi_playback"] != true {
		t.Fatalf("U115StrmConfig 活键 multi_playback 丢失: %v", uMap)
	}
	for _, dropped := range []string{"public_url", "bdmv_main_stream_strm", "unknown_legacy_garbage", "dir_strm_output", "dir_strm_template", "u115_channel_priority"} {
		if _, exists := uMap[dropped]; exists {
			t.Fatalf("U115StrmConfig 写回不应保留 %s: %v", dropped, uMap)
		}
	}
	if pub := LoadConfiguredPublicURL(ctx, database); pub != "https://demo.example.com" {
		t.Fatalf("U115StrmConfig.public_url 应归一至 MP_PUBLIC_URL，实际=%q", pub)
	}

	// 验证 routes_strm_manage.go 的 handleCloudStrmSaveConfig 写回同样会裁剪老库残留脏键
	_ = database.SetConfig(ctx, U115StrmConfigKey, map[string]any{
		"strm_output_dir":       "/media/strm_custom",
		"bdmv_main_stream_strm": true,
	})
	rec = doJSON(http.MethodPut, "/api/v1/cloud/strm/config", map[string]any{
		"strm_follow_subtitles": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /cloud/strm/config status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawU115, _, _ = database.GetConfig(ctx, U115StrmConfigKey)
	if _, exists := rawU115.(map[string]any)["bdmv_main_stream_strm"]; exists {
		t.Fatalf("handleCloudStrmSaveConfig 未裁剪存量脏键 bdmv_main_stream_strm")
	}

	// 3. Directories / MediaServers / Downloaders 写回裁剪
	rec = doJSON(http.MethodPost, "/api/v1/system/setting/Directories", []map[string]any{
		{
			"name":                     "电影目录",
			"storage":                  "local",
			"download_path":            "/downloads",
			"library_storage":          "local",
			"library_path":             "/media",
			"monitor_type":             "downloader",
			"monitor_mode":             "fast",
			"notify":                   true,
			"download_type_folder":     true,
			"download_category_folder": false,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST Directories status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawDirs, _, _ := database.GetConfig(ctx, "Directories")
	dir0 := rawDirs.([]any)[0].(map[string]any)
	for _, dirty := range []string{"monitor_mode", "notify"} {
		if _, exists := dir0[dirty]; exists {
			t.Fatalf("Directories 写回未剔除废弃子键 %s: %v", dirty, dir0)
		}
	}
	// Issue #322：download_type_folder / download_category_folder 已正式接入并纳入白名单保留
	if dir0["download_type_folder"] != true || dir0["download_category_folder"] != false {
		t.Fatalf("Directories 应保留 download_type_folder/download_category_folder 活跃字段: %v", dir0)
	}

	rec = doJSON(http.MethodPost, "/api/v1/system/setting/MediaServers", []map[string]any{
		{
			"name":    "Plex 主库",
			"type":    "plex",
			"enabled": true,
			"config": map[string]any{
				"host":            "http://127.0.0.1:32400",
				"token":           "plex_token_123456",
				"partial_refresh": true,
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST MediaServers status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawMS, _, _ := database.GetConfig(ctx, "MediaServers")
	msCfg := rawMS.([]any)[0].(map[string]any)["config"].(map[string]any)
	if _, exists := msCfg["partial_refresh"]; exists {
		t.Fatalf("MediaServers 写回未剔除 config.partial_refresh: %v", msCfg)
	}

	rec = doJSON(http.MethodPost, "/api/v1/system/setting/Downloaders", []map[string]any{
		{
			"name":    "qB",
			"type":    "qbittorrent",
			"enabled": true,
			"config": map[string]any{
				"host":             "http://127.0.0.1:8080",
				"force_resume":     true,
				"first_last_piece": true,
				"sequential":       true,
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST Downloaders status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawDL, _, _ := database.GetConfig(ctx, "Downloaders")
	dlCfg := rawDL.([]any)[0].(map[string]any)["config"].(map[string]any)
	if _, exists := dlCfg["force_resume"]; exists {
		t.Fatalf("Downloaders 写回未剔除 config.force_resume")
	}
	if _, exists := dlCfg["first_last_piece"]; exists {
		t.Fatalf("Downloaders 写回未剔除 config.first_last_piece")
	}
	if dlCfg["sequential"] != true {
		t.Fatalf("Downloaders 活键 sequential 不应被误删")
	}
}

func TestIssue316_FilterGroupCompatibilityNarrowingAndTMDBLocale(t *testing.T) {
	ctx := context.Background()
	srv, database, _, _ := setupIssue316Server(t)

	// 1. 仅存在旧 UserFilterRuleGroups（StructuredFilterProfiles 为空）时允许兜底，且裸 FilterRuleGroups 永远拒绝
	_ = database.SetConfig(ctx, "UserFilterRuleGroups", []map[string]any{{"name": "旧规则组A"}})
	_ = database.SetConfig(ctx, "FilterRuleGroups", []map[string]any{{"name": "裸旧组"}})

	adapter := &pluginMetadataOptionsAdapter{db: database}
	opts, err := adapter.GetMetadataOptions(ctx)
	if err != nil {
		t.Fatalf("GetMetadataOptions failed: %v", err)
	}
	if len(opts.FilterGroups) != 1 || opts.FilterGroups[0] != "旧规则组A" {
		t.Fatalf("StructuredFilterProfiles 为空时应兜底 UserFilterRuleGroups，实际=%v", opts.FilterGroups)
	}
	if !srv.isKnownFilterProfileName(ctx, "旧规则组A") {
		t.Fatalf("StructuredFilterProfiles 为空时应允许旧规则组A")
	}
	if srv.isKnownFilterProfileName(ctx, "裸旧组") {
		t.Fatalf("裸 FilterRuleGroups 已下线，不应再通过校验")
	}

	// 2. 一旦 StructuredFilterProfiles 非空，严格优先 StructuredFilterProfiles，不再回退 UserFilterRuleGroups
	_ = database.SetConfig(ctx, "StructuredFilterProfiles", []domain.StructuredFilterProfile{
		{Name: "新4K主力", Enabled: true},
	})
	opts, err = adapter.GetMetadataOptions(ctx)
	if err != nil {
		t.Fatalf("GetMetadataOptions failed: %v", err)
	}
	if len(opts.FilterGroups) != 1 || opts.FilterGroups[0] != "新4K主力" {
		t.Fatalf("StructuredFilterProfiles 非空时必须优先返回其 Name 列表，实际=%v", opts.FilterGroups)
	}
	if !srv.isKnownFilterProfileName(ctx, "新4K主力") {
		t.Fatalf("应识别 StructuredFilterProfiles 中的新4K主力")
	}
	if srv.isKnownFilterProfileName(ctx, "旧规则组A") {
		t.Fatalf("StructuredFilterProfiles 非空时不应再回退接受已废弃的 UserFilterRuleGroups")
	}

	// 3. buildTMDBDirectClient 遵守 TMDB_LOCALE（默认 zh-CN，配置 en-US 后切换）
	_ = database.SetConfig(ctx, "Env:TMDB_API_KEY", "test_tmdb_v3_key_1234567890abcdef")
	cliDefault, _, _, _ := srv.buildTMDBDirectClient(ctx)
	if cliDefault == nil || cliDefault.Language() != "zh-CN" {
		t.Fatalf("未设置 TMDB_LOCALE 时应默认 zh-CN，实际=%v", cliDefault)
	}
	_ = database.SetConfig(ctx, "Env:TMDB_LOCALE", "en-US")
	cliEN, _, _, _ := srv.buildTMDBDirectClient(ctx)
	if cliEN == nil || cliEN.Language() != "en-US" {
		t.Fatalf("设置 TMDB_LOCALE=en-US 后应生效，实际=%q", cliEN.Language())
	}
}
