package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

// TestBatch2EMediaServerLinkSanitizesUserinfo 验证 H20-R16-08：
// 当 play_host 或 host 含 Basic Auth userinfo 时，BuildPlayURL、BuildLibraryURL 与 sanitizeMediaServerLinkForUser
// 必须彻底剥离明文账密，严禁向普通用户或管理员返回内嵌密码的链接。
func TestBatch2EMediaServerLinkSanitizesUserinfo(t *testing.T) {
	cli := mediaserver.NewEmbyClient(mediaserver.ServerConfig{
		Name:     "emby-userinfo",
		Type:     mediaserver.ServerTypeEmby,
		Host:     "http://emby.local:8096",
		PlayHost: "https://demo-user:DemoPass99@emby.example.com",
		APIKey:   "demo-api-key",
		Enabled:  true,
	})

	rawPlay := cli.BuildPlayURL("12345")
	if strings.Contains(rawPlay, "DemoPass99") || strings.Contains(rawPlay, "demo-user") {
		t.Fatalf("BuildPlayURL 不得残留 userinfo 凭据: %s", rawPlay)
	}

	nonAdminLink := sanitizeMediaServerLinkForUser(cli, "https://demo-user:DemoPass99@emby.example.com/web/index.html#!/item?id=12345&serverId=srv-1", false)
	if strings.Contains(nonAdminLink, "DemoPass99") || strings.Contains(nonAdminLink, "demo-user") || strings.Contains(nonAdminLink, "serverId") {
		t.Fatalf("普通用户链接必须剥离 userinfo 与 serverId，实际=%s", nonAdminLink)
	}
	if nonAdminLink != "https://emby.example.com/web/index.html#!/item?id=12345" {
		t.Fatalf("普通用户脱敏链接不符合预期: got=%s", nonAdminLink)
	}

	adminLink := sanitizeMediaServerLinkForUser(cli, "https://demo-user:DemoPass99@emby.example.com/web/index.html#!/item?id=12345", true)
	if strings.Contains(adminLink, "DemoPass99") || strings.Contains(adminLink, "demo-user") {
		t.Fatalf("管理员链接同样不得泄露 Basic Auth 明文账密: %s", adminLink)
	}

	rawLib := cli.BuildLibraryURL("lib-1", "movies", "Movie", "")
	if strings.Contains(rawLib, "DemoPass99") || strings.Contains(rawLib, "demo-user") {
		t.Fatalf("BuildLibraryURL 不得残留 userinfo 凭据: %s", rawLib)
	}
}

// TestBatch2ESetupWizardMediaServerReadsAPIKeyAlias 验证 H20-R16-09：
// MediaServers 配置使用 api_key 别名键保存凭据时，handleTestSetupWizardTarget 补齐已存凭据
// 必须读取 api_key 别名并成功测连（覆盖仅传 name 与携带掩码占位符两种入参）。
func TestBatch2ESetupWizardMediaServerReadsAPIKeyAlias(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "batch2e-api.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	const expectedKey = "alias-emby-demo-key"
	var sawWrongAuth atomic.Bool
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != expectedKey {
			sawWrongAuth.Store(true)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"Error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
			})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib1", "Name": "电影", "CollectionType": "movies"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		}
	}))
	defer embySrv.Close()

	if err := database.SetConfig(ctx, "MediaServers", []any{
		map[string]any{
			"name":    "emby-alias",
			"type":    "emby",
			"enabled": true,
			"config": map[string]any{
				"host":    embySrv.URL,
				"api_key": expectedKey,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	s := &Server{deps: Dependencies{DB: database}}

	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "name_only",
			payload: map[string]any{"kind": "mediaserver", "name": "emby-alias"},
		},
		{
			name:    "masked_placeholder",
			payload: map[string]any{"kind": "mediaserver", "name": "emby-alias", "apikey": "******"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(tc.payload)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/setup-wizard/test", bytes.NewReader(body))
			rec := httptest.NewRecorder()
			s.handleTestSetupWizardTarget(rec, req)

			var resp struct {
				Success bool   `json:"success"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response failed: %v body=%s", err, rec.Body.String())
			}
			if rec.Code != http.StatusOK || !resp.Success {
				t.Fatalf("测连应读取已存 api_key 别名并返回成功: status=%d success=%v message=%s", rec.Code, resp.Success, resp.Message)
			}
		})
	}
	if sawWrongAuth.Load() {
		t.Fatal("测连过程不应发出空/错误 X-Emby-Token")
	}
}
