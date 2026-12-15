package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestSubscribeAPI_ReplaceOldOnUpgrade_FlexBoolAndPreset(t *testing.T) {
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
		SecretKey:                        "sub_replace_test_secret_001",
		ResourceSecretKey:                "sub_replace_test_res_001",
		APIToken:                         "sub_replace_test_token_001",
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
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logMgr.Close(ctx) }()
	bus := eventbus.New(32)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo: subRepo,
		CategoryRules: []chain.SubscribeCategoryRule{
			{
				ID:                  "cat_anime",
				Type:                "电视剧",
				Categories:          []string{"日番"},
				BestVersion:         true,
				ReplaceOldOnUpgrade: true,
			},
		},
	})

	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	loginResp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("登录失败: resp=%v err=%v", loginResp, err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&tok)
	loginResp.Body.Close()

	doJSON := func(method, path string, body any) *http.Response {
		t.Helper()
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s 失败: %v", method, path, err)
		}
		return resp
	}

	// 1. 验证 GET /api/v1/subscribe/preset 透出 replace_old_on_upgrade
	respPreset := doJSON(http.MethodGet, "/api/v1/subscribe/preset?type=电视剧&category=日番&title=芙莉莲&season=1", nil)
	var presetOut struct {
		Success bool `json:"success"`
		Data    struct {
			BestVersion         bool `json:"best_version"`
			ReplaceOldOnUpgrade bool `json:"replace_old_on_upgrade"`
		} `json:"data"`
	}
	_ = json.NewDecoder(respPreset.Body).Decode(&presetOut)
	respPreset.Body.Close()
	if !presetOut.Success || !presetOut.Data.BestVersion || !presetOut.Data.ReplaceOldOnUpgrade {
		t.Fatalf("preset 未透出 replace_old_on_upgrade=true: %+v", presetOut)
	}

	// 2. 验证 POST /api/v1/subscribe 兼容 0/1 整型传入 replace_old_on_upgrade: 1
	respAdd := doJSON(http.MethodPost, "/api/v1/subscribe", map[string]any{
		"name":                   "葬送的芙莉莲",
		"year":                   "2023",
		"type":                   "电视剧",
		"tmdbid":                 209867,
		"season":                 1,
		"best_version":           1,
		"replace_old_on_upgrade": 1,
	})
	var addOut struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(respAdd.Body).Decode(&addOut)
	respAdd.Body.Close()
	if !addOut.Success || addOut.Data.ID <= 0 {
		t.Fatalf("POST /api/v1/subscribe 失败: %+v", addOut)
	}

	sub, err := subRepo.GetSubscribe(ctx, addOut.Data.ID)
	if err != nil || sub == nil || !sub.ReplaceOldOnUpgrade || !sub.BestVersion {
		t.Fatalf("新建订阅未正确持久化 replace_old_on_upgrade=true: %+v err=%v", sub, err)
	}

	// 3. 验证 PUT 增量更新未传 replace_old_on_upgrade 时保留原值 true
	respPutKeep := doJSON(http.MethodPut, "/api/v1/subscribe", map[string]any{
		"id":      addOut.Data.ID,
		"include": "SubGroup",
	})
	respPutKeep.Body.Close()
	subKeep, _ := subRepo.GetSubscribe(ctx, addOut.Data.ID)
	if subKeep == nil || !subKeep.ReplaceOldOnUpgrade || subKeep.Include != "SubGroup" {
		t.Fatalf("PUT 增量更新不应误清 replace_old_on_upgrade: %+v", subKeep)
	}

	// 4. 验证 PUT 传入整型 0 可正确关闭 replace_old_on_upgrade
	respPutOff := doJSON(http.MethodPut, "/api/v1/subscribe", map[string]any{
		"id":                     addOut.Data.ID,
		"replace_old_on_upgrade": 0,
	})
	respPutOff.Body.Close()
	subOff, _ := subRepo.GetSubscribe(ctx, addOut.Data.ID)
	if subOff == nil || subOff.ReplaceOldOnUpgrade {
		t.Fatalf("PUT replace_old_on_upgrade=0 后应关闭: %+v", subOff)
	}
}
