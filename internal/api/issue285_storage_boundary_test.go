package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestIssue285_StorageBoundaryValidationAndLegacyMigrationCompat(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3898,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "issue285_storage_boundary.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "issue285_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "issue285_res_secret_0123456789abcdef0123456789ab",
		APIToken:                         "issue285_api_token_for_test_only",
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

	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
		Auth:   authSvc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	postJSON := func(path string, payload any) (*http.Response, string) {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(b))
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
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}

	// 1. 放行受支持存储类型（local / u115 / u139 及官方别名）
	resp, body := postJSON("/api/v1/system/setting/Storages", []map[string]any{
		{"id": "st_local", "type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
		{"id": "st_115", "type": "u115", "name": "115 主盘", "config": map[string]any{}},
		{"id": "st_139", "type": "u139", "name": "移动云盘", "config": map[string]any{"mode": "personal_new"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存受支持存储应返回 200，实际=%d body=%s", resp.StatusCode, body)
	}

	// 2. 严格禁止新增未受支持的第三方存储类型（openlist / alist / alipan / rclone / smb）
	for _, badType := range []string{"openlist", "alist", "alipan", "rclone", "smb"} {
		resp, body = postJSON("/api/v1/system/setting/Storages", []map[string]any{
			{"id": "st_local", "type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
			{"type": badType, "name": "新增测试-" + badType, "config": map[string]any{}},
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("新增不支持存储类型 %s 应返回 400，实际=%d body=%s", badType, resp.StatusCode, body)
		}
		if !strings.Contains(body, "不支持新增存储类型") || !strings.Contains(body, badType) {
			t.Fatalf("新增不支持存储类型 %s 返回信息应包含类型与中文提示，实际=%s", badType, body)
		}
	}

	// 3. 模拟 V2 原地迁移落库了遗留 openlist 存储项（无 id）
	if err := database.SetConfig(ctx, "Storages", []map[string]any{
		{"id": "st_local", "type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
		{"type": "openlist", "name": "旧版 OpenList", "config": map[string]any{"host": "http://example.invalid:5244"}},
	}); err != nil {
		t.Fatal(err)
	}

	// 3a. 允许编辑/新增受支持存储的同时原样保留既有遗留 openlist 项
	resp, body = postJSON("/api/v1/system/setting/Storages", []map[string]any{
		{"id": "st_local", "type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
		{"type": "u139", "name": "移动云盘", "config": map[string]any{"mode": "personal_new"}},
		{"type": "openlist", "name": "旧版 OpenList", "config": map[string]any{"host": "http://example.invalid:5244"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("原样保留 V2 遗留 openlist 并新增 u139 应返回 200，实际=%d body=%s", resp.StatusCode, body)
	}

	// 3b. 严禁在已有 1 条遗留 openlist 基础上复制/新增第 2 条 openlist
	resp, body = postJSON("/api/v1/system/setting/Storages", []map[string]any{
		{"id": "st_local", "type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
		{"type": "openlist", "name": "旧版 OpenList", "config": map[string]any{}},
		{"type": "openlist", "name": "第二条 OpenList", "config": map[string]any{}},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("复制扩增第二条遗留 openlist 应返回 400，实际=%d body=%s", resp.StatusCode, body)
	}

	// 3c. 严禁将已有受支持存储（st_local）的 type 篡改为 openlist
	resp, body = postJSON("/api/v1/system/setting/Storages", []map[string]any{
		{"id": "st_local", "type": "openlist", "name": "本地存储", "config": map[string]any{}},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("将已有受支持存储改为 openlist 应返回 400，实际=%d body=%s", resp.StatusCode, body)
	}

	// 3d. POST /api/v1/storage/list 即使配置里存在遗留 openlist 仍应规范拒绝并返回 400
	resp, body = postJSON("/api/v1/storage/list", map[string]any{
		"storage": "openlist",
		"path":    "/",
	})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "不支持的存储类型: openlist") {
		t.Fatalf("storage/list 对 openlist 应返回 400 不支持的存储类型，实际=%d body=%s", resp.StatusCode, body)
	}

	// 3e. 允许用户将 V2 遗留 openlist 项从配置中删除清理
	resp, body = postJSON("/api/v1/system/setting/Storages", []map[string]any{
		{"id": "st_local", "type": "local", "name": "本地存储", "config": map[string]any{"path": "/media"}},
		{"type": "u139", "name": "移动云盘", "config": map[string]any{"mode": "personal_new"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("删除清理 V2 遗留 openlist 应返回 200，实际=%d body=%s", resp.StatusCode, body)
	}
}
