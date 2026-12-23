package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func openIssue275TestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue275.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// TestResolveEffectiveRedirectBaseURL_PriorityAndValidation 验证 Issue #275：
// 1. 完整优先级链：纯 URL 模板 > MP_PUBLIC_URL > PUBLIC_URL > APP_DOMAIN（含 Env: 与 os.Getenv 兜底）> fallback；
// 2. 拒绝非法 scheme、控制字符、userinfo 凭据、query/fragment，并安全降级至下一级；
// 3. DB 显式清空 MP_PUBLIC_URL="" 时不复活进程环境变量。
func TestResolveEffectiveRedirectBaseURL_PriorityAndValidation(t *testing.T) {
	ctx := context.Background()
	database := openIssue275TestDB(t)
	fallback := "http://172.17.0.2:3000/redirect"

	// 1. 均未配置时落回 fallback
	t.Setenv("MP_PUBLIC_URL", "")
	t.Setenv("PUBLIC_URL", "")
	t.Setenv("APP_DOMAIN", "")

	res := ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "", fallback)
	if res.BaseURL != fallback || res.Source != RedirectBaseSourceFallback || !res.IsFallback {
		t.Fatalf("未配置时应落回 fallback，实际=%+v", res)
	}
	if got := ResolveEffectiveRedirectBaseURL(ctx, database, "", fallback); got != res.BaseURL {
		t.Fatalf("ResolveEffectiveRedirectBaseURL 返回值应与 WithSource 一致: got=%q want=%q", got, res.BaseURL)
	}

	// 2. 仅进程环境变量 APP_DOMAIN 存在时采纳并去尾随 /
	t.Setenv("APP_DOMAIN", "https://app.example.com/")
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "", fallback)
	if res.BaseURL != "https://app.example.com/redirect" || res.Source != RedirectBaseSourceAppDomain || res.IsFallback {
		t.Fatalf("应采纳 os.Getenv(APP_DOMAIN)，实际=%+v", res)
	}

	// 3. DB Env:APP_DOMAIN 优先于进程环境变量
	if err := database.SetConfig(ctx, "Env:APP_DOMAIN", "https://db-app.example.com///"); err != nil {
		t.Fatal(err)
	}
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "", fallback)
	if res.BaseURL != "https://db-app.example.com/redirect" || res.Source != RedirectBaseSourceAppDomain {
		t.Fatalf("应采纳 DB Env:APP_DOMAIN，实际=%+v", res)
	}

	// 4. PUBLIC_URL 优先于 APP_DOMAIN
	if err := database.SetConfig(ctx, "PUBLIC_URL", "https://pub.example.com/"); err != nil {
		t.Fatal(err)
	}
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "", fallback)
	if res.BaseURL != "https://pub.example.com/redirect" || res.Source != RedirectBaseSourcePublicURL {
		t.Fatalf("PUBLIC_URL 应优先于 APP_DOMAIN，实际=%+v", res)
	}

	// 5. MP_PUBLIC_URL 优先于 PUBLIC_URL（已含 /redirect 不重复拼接）
	if err := database.SetConfig(ctx, "MP_PUBLIC_URL", "https://mp.example.com/redirect/"); err != nil {
		t.Fatal(err)
	}
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "", fallback)
	if res.BaseURL != "https://mp.example.com/redirect" || res.Source != RedirectBaseSourceMPPublicURL {
		t.Fatalf("MP_PUBLIC_URL 应优先于 PUBLIC_URL 且不重复拼接 /redirect，实际=%+v", res)
	}

	// 6. 显式纯 HTTP(S) strm_url_template 优先级最高（不自动追加 /redirect）
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "https://tpl.example.com/custom/", fallback)
	if res.BaseURL != "https://tpl.example.com/custom" || res.Source != RedirectBaseSourceTemplate || res.IsFallback {
		t.Fatalf("显式纯 URL 模板应拥有最高优先级，实际=%+v", res)
	}

	// 含占位符模板不是纯前缀，继续按 MP_PUBLIC_URL 推导 {{redirect_base}}
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}", fallback)
	if res.BaseURL != "https://mp.example.com/redirect" || res.Source != RedirectBaseSourceMPPublicURL {
		t.Fatalf("占位符模板应使用 MP_PUBLIC_URL 作为 redirect_base，实际=%+v", res)
	}

	// 7. 非法 URL（非法 scheme / userinfo 凭据 / 控制字符 / query / fragment）必须拒绝，不能污染生效基址
	badCases := []string{
		"ftp://bad.example.com",
		"javascript:alert(1)",
		"https://user:secret@bad.example.com",
		"https://mp.example.com\nX-Injected: 1",
		"https://mp.example.com\r\n",
		"https://mp.example.com?foo=bar",
		"https://mp.example.com#frag",
		"https://mp.example.com/has space",
		"https://",
	}
	for _, bad := range badCases {
		if _, err := ValidatePublicBaseURL(bad); err == nil {
			t.Fatalf("ValidatePublicBaseURL 应拒绝非法 URL %q", bad)
		}
		if err := database.SetConfig(ctx, "MP_PUBLIC_URL", bad); err != nil {
			t.Fatal(err)
		}
		res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, bad, fallback)
		if res.Source != RedirectBaseSourcePublicURL || res.BaseURL != "https://pub.example.com/redirect" {
			t.Fatalf("非法模板与 MP_PUBLIC_URL=%q 应被拒绝并安全回退至 PUBLIC_URL，实际=%+v", bad, res)
		}
	}

	// 8. DB 显式清空 MP_PUBLIC_URL="" 时不复活进程环境变量 MP_PUBLIC_URL
	t.Setenv("MP_PUBLIC_URL", "https://stale-env.example.com")
	if _, err := SaveConfiguredPublicURL(ctx, database, ""); err != nil {
		t.Fatal(err)
	}
	res = ResolveEffectiveRedirectBaseURLWithSource(ctx, database, "", fallback)
	if res.Source != RedirectBaseSourcePublicURL || res.BaseURL != "https://pub.example.com/redirect" {
		t.Fatalf("DB 显式清空 MP_PUBLIC_URL 后不应复活 os.Getenv，实际=%+v", res)
	}
}

// TestCloudStrmConfigAPI_PublicURLReadWriteAndHotReload 验证：
// 1. GET /api/v1/cloud/strm/config 与 overview 返回 public_url / effective_redirect_base / redirect_base_source；
// 2. PUT /api/v1/cloud/strm/config 保存合法 public_url 同步写入 MP_PUBLIC_URL、立即更新 StrmWriter 并发布 EventConfigUpdated；
// 3. PUT 不传 public_url（nil）保持原 MP_PUBLIC_URL 不被误清空；传空串 "" 清空回退；传非法 URL 返回 400；
// 4. POST /api/v1/system/setting/U115StrmConfig 兼容保存与保护 public_url。
func TestCloudStrmConfigAPI_PublicURLReadWriteAndHotReload(t *testing.T) {
	ctx := context.Background()
	t.Setenv("MP_PUBLIC_URL", "")
	t.Setenv("PUBLIC_URL", "")
	t.Setenv("APP_DOMAIN", "")

	cfgDir := t.TempDir()
	strmRoot := filepath.Join(t.TempDir(), "strm")
	database := openIssue275TestDB(t)
	boot := &config.BootstrapConfig{
		ConfigDir:                        cfgDir,
		SecretKey:                        "issue275-secret-key-0123456789abcdef",
		ResourceSecretKey:                "issue275-res-secret-key-0123456789abcdef",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	bus := eventbus.New(64)
	defer bus.Close()

	updatedKeysCh := make(chan string, 16)
	bus.Subscribe(domain.EventConfigUpdated, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			if k, ok := m["key"].(string); ok && k != "" {
				updatedKeysCh <- k
			}
			if ks, ok := m["keys"].([]string); ok {
				for _, k := range ks {
					updatedKeysCh <- k
				}
			}
		}
	})

	defaultFallback := "http://172.17.0.2:3000/redirect"
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: defaultFallback,
		SigningSecret:   boot.ResourceSecretKey,
		Store:           database,
	})
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	adminUser, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("get admin user: %v", err)
	}
	srv := NewServer(Dependencies{
		Config:                 cfgMgr,
		DB:                     database,
		Bus:                    bus,
		Auth:                   authSvc,
		StrmWriter:             writer,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: defaultFallback,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminTok, err := authSvc.CreateToken(
		adminUser.ID,
		adminUser.Name,
		adminUser.IsSuperuser,
		2,
		auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword),
		time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	doReq := func(method, target string, payload any) (int, []byte) {
		t.Helper()
		var body *bytes.Reader
		if payload != nil {
			b, merr := json.Marshal(payload)
			if merr != nil {
				t.Fatal(merr)
			}
			body = bytes.NewReader(b)
		} else {
			body = bytes.NewReader(nil)
		}
		req, rerr := http.NewRequest(method, ts.URL+target, body)
		if rerr != nil {
			t.Fatal(rerr)
		}
		req.Header.Set("Authorization", "Bearer "+adminTok)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, derr := http.DefaultClient.Do(req)
		if derr != nil {
			t.Fatal(derr)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.Bytes()
	}

	// 1. 初始 GET /api/v1/cloud/strm/config：未配置对外地址，来源为 fallback
	code, raw := doReq(http.MethodGet, "/api/v1/cloud/strm/config", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /cloud/strm/config status=%d body=%s", code, string(raw))
	}
	var cfgResp struct {
		Success bool              `json:"success"`
		Data    StrmRuntimeConfig `json:"data"`
	}
	if err := json.Unmarshal(raw, &cfgResp); err != nil {
		t.Fatal(err)
	}
	if cfgResp.Data.PublicURL != "" || cfgResp.Data.EffectiveRedirectBase != defaultFallback || cfgResp.Data.RedirectBaseSource != RedirectBaseSourceFallback {
		t.Fatalf("初始 STRM 配置状态不符: %+v", cfgResp.Data)
	}

	// 2. PUT /api/v1/cloud/strm/config 拒绝非法 public_url（userinfo / ftp / 控制字符）
	for _, bad := range []string{"https://user:pass@mp.example.com", "ftp://mp.example.com", "https://mp.example.com\n"} {
		code, raw = doReq(http.MethodPut, "/api/v1/cloud/strm/config", map[string]any{
			"public_url": bad,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("PUT 非法 public_url=%q 应返回 400，实际=%d body=%s", bad, code, string(raw))
		}
	}

	// 3. PUT /api/v1/cloud/strm/config 保存合法 public_url（带尾随 /）
	code, raw = doReq(http.MethodPut, "/api/v1/cloud/strm/config", map[string]any{
		"public_url": "https://mp.example.com/",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT 合法 public_url 失败: status=%d body=%s", code, string(raw))
	}
	if err := json.Unmarshal(raw, &cfgResp); err != nil {
		t.Fatal(err)
	}
	if cfgResp.Data.PublicURL != "https://mp.example.com" ||
		cfgResp.Data.EffectiveRedirectBase != "https://mp.example.com/redirect" ||
		cfgResp.Data.RedirectBaseSource != RedirectBaseSourceMPPublicURL {
		t.Fatalf("PUT 返回生效基址不符: %+v", cfgResp.Data)
	}

	// 验证落库 MP_PUBLIC_URL 且无尾随 /
	storedPub, ok, err := database.GetConfig(ctx, MPPublicURLConfigKey)
	if err != nil || !ok || storedPub != "https://mp.example.com" {
		t.Fatalf("systemconfig(MP_PUBLIC_URL) 未按预期保存: ok=%v val=%v err=%v", ok, storedPub, err)
	}

	// 验证 StrmWriter 已立即热更新，写入 .strm 使用新基址
	rel, _ := domain.NewMediaRelPath("Movies/Sample (2025)/Sample (2025).mkv")
	wRes, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:  rel,
		StorageSlug:   "u115",
		PickCode:      "pc_issue275_a",
		CloudPath:     "/media/Movies/Sample (2025)/Sample (2025).mkv",
		Source:        "organize",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatalf("WriteAtomic 失败: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(wRes.Content), "https://mp.example.com/redirect/") {
		t.Fatalf("StrmWriter 未即时热更新基址，实际写入=%q", wRes.Content)
	}

	// 验证发布 EventConfigUpdated(MP_PUBLIC_URL)
	gotEvent := false
	deadline := time.After(2 * time.Second)
	for !gotEvent {
		select {
		case k := <-updatedKeysCh:
			if k == MPPublicURLConfigKey {
				gotEvent = true
			}
		case <-deadline:
			t.Fatal("未收到 EventConfigUpdated(MP_PUBLIC_URL) 事件")
		}
	}

	// 4. 旧客户端 PUT 不传 public_url 字段（仅改 lifeevent_interval_sec），严禁误清空原 MP_PUBLIC_URL
	code, raw = doReq(http.MethodPut, "/api/v1/cloud/strm/config", map[string]any{
		"lifeevent_interval_sec": 180,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT 局部更新失败: status=%d body=%s", code, string(raw))
	}
	if err := json.Unmarshal(raw, &cfgResp); err != nil {
		t.Fatal(err)
	}
	if cfgResp.Data.PublicURL != "https://mp.example.com" || cfgResp.Data.LifeEventIntervalSec != 180 {
		t.Fatalf("不传 public_url 时不应误清 MP_PUBLIC_URL: %+v", cfgResp.Data)
	}

	// 5. GET /api/v1/cloud/strm/overview 支持 ?public_url= 草稿预览且不污染 DB
	code, raw = doReq(http.MethodGet, "/api/v1/cloud/strm/overview?public_url="+url.QueryEscape("https://preview.example.com/"), nil)
	if code != http.StatusOK {
		t.Fatalf("GET overview 草稿预览失败: status=%d body=%s", code, string(raw))
	}
	var ovResp struct {
		Success bool `json:"success"`
		Data    struct {
			PublicURL             string `json:"public_url"`
			EffectiveRedirectBase string `json:"effective_redirect_base"`
			RedirectBaseSource    string `json:"redirect_base_source"`
			SampleStrmURL         string `json:"sample_strm_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ovResp); err != nil {
		t.Fatal(err)
	}
	if ovResp.Data.EffectiveRedirectBase != "https://preview.example.com/redirect" ||
		ovResp.Data.RedirectBaseSource != RedirectBaseSourceMPPublicURL ||
		!strings.HasPrefix(ovResp.Data.SampleStrmURL, "https://preview.example.com/redirect/") {
		t.Fatalf("overview 草稿预览返回值异常: %+v", ovResp.Data)
	}
	if ovResp.Data.PublicURL != "https://mp.example.com" {
		t.Fatalf("草稿预览不应篡改已落盘 public_url，实际=%q", ovResp.Data.PublicURL)
	}

	// 6. PUT 显式传空串 public_url="" 允许清空回退（先设置 APP_DOMAIN 验证回退至 app_domain）
	if err := database.SetConfig(ctx, "Env:APP_DOMAIN", "https://domain.example.com"); err != nil {
		t.Fatal(err)
	}
	code, raw = doReq(http.MethodPut, "/api/v1/cloud/strm/config", map[string]any{
		"public_url": "",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT 清空 public_url 失败: status=%d body=%s", code, string(raw))
	}
	if err := json.Unmarshal(raw, &cfgResp); err != nil {
		t.Fatal(err)
	}
	if cfgResp.Data.PublicURL != "" ||
		cfgResp.Data.EffectiveRedirectBase != "https://domain.example.com/redirect" ||
		cfgResp.Data.RedirectBaseSource != RedirectBaseSourceAppDomain {
		t.Fatalf("清空 public_url 后应回退至 APP_DOMAIN: %+v", cfgResp.Data)
	}

	// 7. POST /api/v1/system/setting/U115StrmConfig 携带 public_url 同步写入 MP_PUBLIC_URL 并即时热更新 StrmWriter
	code, raw = doReq(http.MethodPost, "/api/v1/system/setting/U115StrmConfig", map[string]any{
		"strm_output_dir":        strmRoot,
		"public_url":             "https://settings-sync.example.com/",
		"lifeevent_interval_sec": 150,
	})
	if code != http.StatusOK {
		t.Fatalf("POST system/setting/U115StrmConfig 失败: status=%d body=%s", code, string(raw))
	}
	if got := LoadConfiguredPublicURL(ctx, database); got != "https://settings-sync.example.com" {
		t.Fatalf("POST U115StrmConfig 应同步保存 MP_PUBLIC_URL，实际=%q", got)
	}
	// 确认 U115StrmConfig 自身不冗余存一份 public_url
	if rawU115, ok, _ := database.GetConfig(ctx, U115StrmConfigKey); ok {
		if m, isM := rawU115.(map[string]any); isM {
			if _, leaked := m["public_url"]; leaked {
				t.Fatalf("U115StrmConfig 落盘 JSON 不应冗余留存 public_url 字段: %+v", m)
			}
		}
	}
	// 再次 POST U115StrmConfig 不传 public_url 时不误清 MP_PUBLIC_URL
	code, raw = doReq(http.MethodPost, "/api/v1/system/setting/U115StrmConfig", map[string]any{
		"strm_output_dir":        strmRoot,
		"lifeevent_interval_sec": 200,
	})
	if code != http.StatusOK {
		t.Fatalf("POST U115StrmConfig(无 public_url) 失败: status=%d body=%s", code, string(raw))
	}
	if got := LoadConfiguredPublicURL(ctx, database); got != "https://settings-sync.example.com" {
		t.Fatalf("POST U115StrmConfig 不传 public_url 不应清空 MP_PUBLIC_URL，实际=%q", got)
	}
}
