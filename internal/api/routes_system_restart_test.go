package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestSystemRestartEndpoint(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "restart_test_secret_key_001",
		ResourceSecretKey:                "restart_test_res_secret_001",
		APIToken:                         "restart_global_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 300,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("初始化日志管理器失败: %v", err)
	}
	defer logMgr.Close(ctx)

	bus := eventbus.New(64)
	defer bus.Close()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化超管失败: %v", err)
	}

	hashedNormal, err := auth.HashPassword("Normal@2026!")
	if err != nil {
		t.Fatalf("哈希普通用户密码失败: %v", err)
	}
	if _, err := database.Exec(ctx,
		`INSERT INTO user (name, email, hashed_password, is_active, is_superuser, is_otp) VALUES (?, ?, ?, ?, ?, ?)`,
		"normal_restart_u", "normal@example.com", hashedNormal, true, false, false,
	); err != nil {
		t.Fatalf("写入普通用户失败: %v", err)
	}

	srv := api.NewServer(api.Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
		Cache:  cache.NewShardedLRU(64, 2),
		Bus:    bus,
		Auth:   authSvc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")
	normalTok := loginTestToken(t, ts.URL, "normal_restart_u", "Normal@2026!")

	// 1. 未登录应返回 401
	resp, err := http.Post(ts.URL+"/api/v1/system/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("未登录请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登录应返回 401，实际=%d", resp.StatusCode)
	}

	// 2. API Token（非交互式超管）应返回 403
	reqToken, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/system/restart", nil)
	reqToken.Header.Set("X-API-Key", boot.APIToken)
	respToken, err := http.DefaultClient.Do(reqToken)
	if err != nil {
		t.Fatalf("API Token 请求失败: %v", err)
	}
	respToken.Body.Close()
	if respToken.StatusCode != http.StatusForbidden {
		t.Fatalf("API Token 应返回 403，实际=%d", respToken.StatusCode)
	}

	// 3. 普通用户应返回 403
	respNormal, _ := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/system/restart", normalTok, nil)
	if respNormal.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户应返回 403，实际=%d", respNormal.StatusCode)
	}

	// 4. 未注入 OnRestart 回调时返回 501
	respNoHook, bodyNoHook := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/system/restart", adminTok, nil)
	if respNoHook.StatusCode != http.StatusNotImplemented {
		t.Fatalf("未启用在线重启应返回 501，实际=%d body=%s", respNoHook.StatusCode, string(bodyNoHook))
	}

	// 5. 注入 OnRestart 回调后，交互式超管调用返回 200 并仅触发一次回调（防连点重入）
	var called atomic.Int32
	doneCh := make(chan struct{}, 2)
	srv.SetOnRestart(func() error {
		called.Add(1)
		doneCh <- struct{}{}
		return nil
	})

	resp1, body1 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/system/restart", adminTok, nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("首次重启应返回 200，实际=%d body=%s", resp1.StatusCode, string(body1))
	}
	var parsed1 api.APIResponse
	if err := json.Unmarshal(body1, &parsed1); err != nil || !parsed1.Success {
		t.Fatalf("响应应为 success=true，实际=%s", string(body1))
	}

	// 立即发起第二次并发点击：仍返回 200 且不得重复触发 onRestart
	resp2, body2 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/system/restart", adminTok, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("重复重启点击应返回 200，实际=%d body=%s", resp2.StatusCode, string(body2))
	}

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("超时未触发 OnRestart 回调")
	}
	time.Sleep(100 * time.Millisecond)
	if got := called.Load(); got != 1 {
		t.Fatalf("OnRestart 应仅触发 1 次，实际=%d", got)
	}
}
