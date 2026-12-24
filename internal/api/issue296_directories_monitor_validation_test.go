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

func TestIssue296_DirectoriesSettingMonitorStorageValidation(t *testing.T) {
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
		DBSQLitePath:                     filepath.Join(cfgDir, "issue296_directories_validation.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "issue296_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "issue296_res_secret_0123456789abcdef0123456789ab",
		APIToken:                         "issue296_api_token_for_test_only",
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

	postDirs := func(payload any) (*http.Response, string) {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/system/setting/Directories", bytes.NewReader(b))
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

	// 1. 放行 local / 空默认本地 / u115 / 115 + monitor/all，以及 u139 + manual/downloader/"" 与禁用态历史规则
	resp, body := postDirs([]map[string]any{
		{
			"name":            "本地默认监控",
			"download_path":   "/downloads/local",
			"monitor_type":    "monitor",
			"library_storage": "local",
			"library_path":    "/media/local",
		},
		{
			"name":            "115云盘监控",
			"storage":         "u115",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/媒体库",
		},
		{
			"name":            "115别名全部监控",
			"storage":         "115",
			"download_path":   "/待整理/动漫",
			"monitor_type":    "all",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/动漫库",
		},
		{
			"name":            "139手动整理",
			"storage":         "u139",
			"download_path":   "/139待整理",
			"monitor_type":    "manual",
			"library_storage": "u139",
			"library_path":    "/139媒体库",
		},
		{
			"name":            "139历史已禁用监控",
			"enabled":         false,
			"storage":         "u139",
			"download_path":   "/139禁用",
			"monitor_type":    "monitor",
			"library_storage": "u139",
			"library_path":    "/139媒体库",
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存合法目录规则应返回 200，实际=%d body=%s", resp.StatusCode, body)
	}

	// 2. 拒绝启用态的非 local/u115（u139 / 139yun / openlist）+ monitor / all，返回 400 与清晰中文提示
	cases := []struct {
		name        string
		storage     string
		monitorType string
	}{
		{name: "139_monitor", storage: "u139", monitorType: "monitor"},
		{name: "139_all", storage: "u139", monitorType: "all"},
		{name: "139_alias_monitor", storage: "139yun", monitorType: "monitor"},
		{name: "legacy_openlist_monitor", storage: "openlist", monitorType: "monitor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := postDirs([]map[string]any{
				{
					"name":            tc.name,
					"storage":         tc.storage,
					"download_path":   "/待整理",
					"monitor_type":    tc.monitorType,
					"library_storage": tc.storage,
					"library_path":    "/媒体库",
				},
			})
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("保存 %s(%s+%s) 应返回 400，实际=%d body=%s", tc.name, tc.storage, tc.monitorType, resp.StatusCode, body)
			}
			if !strings.Contains(body, "不支持目录监控") || !strings.Contains(body, "115") {
				t.Fatalf("返回错误应包含清晰中文提示，实际=%s", body)
			}
		})
	}
}
