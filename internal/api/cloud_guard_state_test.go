package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func TestCloudGuardStateMatrix(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "guard_matrix.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "guard_matrix.db"),
		DBWALEnable:                      true,
		SecretKey:                        "guard_matrix_secret_key_0001_0123456789abcdef",
		ResourceSecretKey:                "guard_matrix_res_key_0001_0123456789abcdef01",
		APIToken:                         "guard_matrix_api_token_0001",
		Superuser:                        "admin",
		SuperuserPassword:                "GuardAdmin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("init logs: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	mockOpenAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/user/info":
			_, _ = w.Write([]byte(`{"code":0,"data":{"user_id":10001,"user_name":"SyntheticUser","rt_space_info":{"all_total":{"size":1000,"size_format":"1 KB"},"all_remain":{"size":500,"size_format":"500 B"},"all_use":{"size":500,"size_format":"500 B"}}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockOpenAPI.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mockOpenAPI.URL,
		WebAPIBaseURL:  mockOpenAPI.URL,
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

	fetchGuard := func() map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/cloud/guard", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-KEY", boot.APIToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/cloud/guard status=%d", resp.StatusCode)
		}
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode guard json: %v body=%s", err, string(raw))
		}
		return out
	}

	// 1. 未配置态 -> state="unconfigured"
	g1 := fetchGuard()
	if g1["state"] != "unconfigured" {
		t.Fatalf("未配置态应返回 state=unconfigured，实际=%+v", g1)
	}
	if g1["cookie_expired"] != false || g1["cookie_ready"] != false || g1["has_cookie"] != false || g1["has_openapi"] != false {
		t.Fatalf("未配置态通道标志不符: %+v", g1)
	}

	// 2. 仅配有效 Cookie -> state="healthy", cookie_expired=false, cookie_ready=true
	cli.UpdateCookies([]cloud115.CookieCredential{
		{ID: "ck-tv", App: cloud115.AppTV, Cookie: "UID=10001_I1_1700000001; CID=synth_c; SEID=synth_s"},
	})
	g2 := fetchGuard()
	if g2["state"] != "healthy" || g2["cookie_expired"] != false || g2["cookie_ready"] != true || g2["active_channel"] != "cookie" {
		t.Fatalf("有效 Cookie 态返回不符: %+v", g2)
	}

	// 3. 仅配过期 Cookie -> state="degraded", cookie_expired=true, cookie_ready=false
	cli.RecordCookieAuthExpired(ctx, "990001", "登录超时，请重新登录。")
	g3 := fetchGuard()
	if g3["state"] != "degraded" || g3["cookie_expired"] != true || g3["cookie_ready"] != false || g3["cookie_healthy"] != false {
		t.Fatalf("仅过期 Cookie 态返回不符: %+v", g3)
	}
	if g3["active_channel"] != "none" {
		t.Fatalf("仅过期 Cookie 态 active_channel 应为 none，实际=%v", g3["active_channel"])
	}
	if errMsg, _ := g3["cookie_auth_error"].(string); !strings.Contains(errMsg, "990001") {
		t.Fatalf("cookie_auth_error 应包含 990001，实际=%q", errMsg)
	}

	// 4. 过期 Cookie + 可用 OpenAPI 兜底 -> state="healthy", cookie_expired=true, active_channel="openapi"
	cli.UpdateOpenAPI(cloud115.OpenAPICredential{
		AccessToken: "synth_openapi_tok",
		ExpiresIn:   7200,
		RefreshTime: time.Now().Unix(),
	})
	g4 := fetchGuard()
	if g4["state"] != "healthy" || g4["cookie_expired"] != true || g4["has_openapi"] != true || g4["active_channel"] != "openapi" {
		t.Fatalf("过期 Cookie + OpenAPI 兜底态返回不符: %+v", g4)
	}

	// 5. OpenAPI 单边冷却 -> state="openapi_cooldown"
	cli.QoS().RecordChannelRateLimit(ctx, "openapi", "OpenAPI 测试限流", 10*time.Minute)
	g5 := fetchGuard()
	if g5["state"] != "openapi_cooldown" {
		t.Fatalf("OpenAPI 单边冷却应返回 openapi_cooldown，实际=%+v", g5)
	}

	// 6. 全局风控熔断 -> state="cooldown"
	cli.QoS().TripGuard(ctx, "全局测试熔断", 10*time.Minute)
	g6 := fetchGuard()
	if g6["state"] != "cooldown" {
		t.Fatalf("全局熔断应返回 cooldown，实际=%+v", g6)
	}
}

func TestSchedulerJobToggleAndPersistence(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "sched_toggle.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "sched_toggle.db"),
		DBWALEnable:                      true,
		SecretKey:                        "sched_toggle_secret_key_0001_0123456789abcdef",
		ResourceSecretKey:                "sched_toggle_res_key_0001_0123456789abcdef01",
		APIToken:                         "sched_toggle_api_token_0001",
		Superuser:                        "admin",
		SuperuserPassword:                "SchedAdmin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("init logs: %v", err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	sched := scheduler.New(scheduler.Options{})
	if err := sched.RegisterBuiltins(map[string]scheduler.JobFunc{
		scheduler.JobStrmAuditAndLifeSync: func(context.Context, scheduler.ProgressReporter) error { return nil },
	}, nil); err != nil {
		t.Fatalf("RegisterBuiltins: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:            cfgMgr,
		DB:                database,
		Logs:              logMgr,
		Auth:              authSvc,
		Scheduler:         sched,
		DashboardProvider: NewDashboardProvider(nil, sched),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminJWT, _ := loginUserTokens(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	doToggle := func(enabled bool) {
		t.Helper()
		body := `{"enabled":false}`
		if enabled {
			body = `{"enabled":true}`
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/system/scheduler/"+scheduler.JobStrmAuditAndLifeSync+"/enabled", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("toggle status=%d", resp.StatusCode)
		}
		var out APIResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || !out.Success {
			t.Fatalf("toggle response failed: %+v err=%v", out, err)
		}
	}

	// 1. 禁用 strm_audit_and_life_event 并验证持久化
	doToggle(false)
	if sched.IsJobEnabled(scheduler.JobStrmAuditAndLifeSync) {
		t.Fatalf("禁用后调度器任务应为 disabled")
	}
	disabledSet := LoadDisabledSchedulerJobs(ctx, database)
	if !disabledSet[scheduler.JobStrmAuditAndLifeSync] {
		t.Fatalf("持久化禁用集合应包含 %s，实际=%+v", scheduler.JobStrmAuditAndLifeSync, disabledSet)
	}

	// 2. 重新启用并验证持久化同步清除
	doToggle(true)
	if !sched.IsJobEnabled(scheduler.JobStrmAuditAndLifeSync) {
		t.Fatalf("重新启用后调度器任务应恢复 enabled")
	}
	disabledSet = LoadDisabledSchedulerJobs(ctx, database)
	if disabledSet[scheduler.JobStrmAuditAndLifeSync] {
		t.Fatalf("重新启用后持久化禁用集合不应再包含 %s", scheduler.JobStrmAuditAndLifeSync)
	}
}
