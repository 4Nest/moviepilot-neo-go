package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestIssue286MediaServerLibrarySyncFilterAndIncludeAll(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3816,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue286_secret_key",
		ResourceSecretKey:                "issue286_res_key",
		APIToken:                         "issue286_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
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
	bus := eventbus.New(16)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	viewerHash, err := auth.HashPassword("Viewer@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "viewer",
		HashedPassword: viewerHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u1", "Name": "member", "Policy": map[string]any{"IsAdministrator": false, "EnableAllFolders": true}},
			})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-movies", "Name": "电影", "CollectionType": "movies"},
					{"Id": "lib-tv", "Name": "剧集", "CollectionType": "tvshows"},
					{"Id": "lib-anime", "Name": "动漫", "CollectionType": "tvshows"},
					{"Id": "lib-pl", "Name": "播放列表", "CollectionType": "playlists"},
				},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	msMgr := mediaserver.NewManager(100*time.Millisecond, nil)
	defer msMgr.Close(ctx)
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:          "MainEmby",
		Type:          mediaserver.ServerTypeEmby,
		Host:          embySrv.URL,
		APIKey:        "emby-test-key",
		Username:      "member",
		SyncLibraries: []string{"电影", "lib-anime"},
		Enabled:       true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{
			"name":           "MainEmby",
			"type":           "emby",
			"enabled":        true,
			"sync_libraries": []string{"电影", "lib-anime"},
			"config": map[string]any{
				"host":     embySrv.URL,
				"apikey":   "emby-test-key",
				"username": "member",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv := api.NewServer(api.Dependencies{
		Config:      cfgMgr,
		DB:          database,
		Logs:        logMgr,
		Bus:         bus,
		Auth:        authSvc,
		MediaServer: msMgr,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")
	userTok := loginTestToken(t, ts.URL, "viewer", "Viewer@2026!")

	extractNames := func(body []byte) []string {
		var rows []map[string]any
		if err := json.Unmarshal(body, &rows); err != nil {
			t.Fatalf("解析 library 响应失败: %v body=%s", err, string(body))
		}
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			if name, ok := row["name"].(string); ok {
				out = append(out, name)
			}
		}
		return out
	}

	// 1. 默认展示接口严格按 sync_libraries 过滤（只返回 电影 与 动漫，且无 播放列表）
	resp, body := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/mediaserver/library", adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mediaserver/library 失败: %d %s", resp.StatusCode, string(body))
	}
	if got := extractNames(body); !reflect.DeepEqual(got, []string{"电影", "动漫"}) {
		t.Fatalf("配置 sync_libraries 后展示接口应仅返回勾选库，got=%v", got)
	}

	// 2. 管理员传 include_all=true 返回未经 sync_libraries 裁剪的完整可用媒体库（仍已过滤 playlists 虚拟视图）
	resp, body = doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/mediaserver/library?server=MainEmby&include_all=true", adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mediaserver/library?include_all=true 失败: %d %s", resp.StatusCode, string(body))
	}
	if got := extractNames(body); !reflect.DeepEqual(got, []string{"电影", "剧集", "动漫"}) {
		t.Fatalf("管理员 include_all=true 应返回全部真实媒体库，got=%v", got)
	}

	// 3. 普通用户传 include_all=true 不得绕过 sync_libraries 裁剪
	resp, body = doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/mediaserver/library?include_all=true", userTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("普通用户 mediaserver/library 失败: %d %s", resp.StatusCode, string(body))
	}
	if got := extractNames(body); !reflect.DeepEqual(got, []string{"电影", "动漫"}) {
		t.Fatalf("普通用户不得通过 include_all=true 绕过 sync_libraries 过滤，got=%v", got)
	}

	// 4. POST /api/v1/system/setup-wizard/test 返回完整可用 library_list（支持新建/编辑弹窗即时拉取）
	resp, body = doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/system/setup-wizard/test", adminTok, map[string]any{
		"kind":     "mediaserver",
		"name":     "MainEmby",
		"type":     "emby",
		"host":     embySrv.URL,
		"apikey":   "******",
		"username": "member",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup-wizard/test 失败: %d %s", resp.StatusCode, string(body))
	}
	var testRes struct {
		Success bool `json:"success"`
		Data    struct {
			Libraries   int `json:"libraries"`
			LibraryList []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"library_list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &testRes); err != nil || !testRes.Success {
		t.Fatalf("setup-wizard/test 响应异常: err=%v body=%s", err, string(body))
	}
	if testRes.Data.Libraries != 3 || len(testRes.Data.LibraryList) != 3 {
		t.Fatalf("setup-wizard/test library_list 应返回 3 个真实媒体库，实际=%+v", testRes.Data)
	}

	// 5. sync_libraries=["all"] 或空切片时返回全部可用真实媒体库（零回归）
	for _, tc := range [][]string{{"all"}, nil} {
		if _, err := msMgr.Register(mediaserver.ServerConfig{
			Name:          "MainEmby",
			Type:          mediaserver.ServerTypeEmby,
			Host:          embySrv.URL,
			APIKey:        "emby-test-key",
			Username:      "member",
			SyncLibraries: tc,
			Enabled:       true,
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
			{
				"name":           "MainEmby",
				"type":           "emby",
				"enabled":        true,
				"sync_libraries": tc,
				"config":         map[string]any{"host": embySrv.URL, "apikey": "emby-test-key"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		resp, body = doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/mediaserver/library", adminTok, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("sync_libraries=%v 请求失败: %d", tc, resp.StatusCode)
		}
		if got := extractNames(body); !reflect.DeepEqual(got, []string{"电影", "剧集", "动漫"}) {
			t.Fatalf("sync_libraries=%v 应返回全部 3 个真实媒体库，实际=%v", tc, got)
		}
	}
}
