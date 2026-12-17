package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestSubscribeAPI_Issue60IdentityAndByMediaValueIsolation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3802,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "sub_issue60_secret_001",
		ResourceSecretKey:                "sub_issue60_res_001",
		APIToken:                         "sub_issue60_token_001",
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

	metaGW := manualEpStubMetaGW{
		detail: &domain.MediaInfo{
			Type:   domain.MediaTypeTV,
			Title:  "FX战士久留美",
			Year:   "2026",
			TMDBID: 311842,
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaGW)
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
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
		MediaChain:     mediaChain,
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
	var loginPayload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&loginPayload); err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	token := loginPayload.AccessToken

	doReq := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(resp.Body)
		return resp.StatusCode, raw.Bytes()
	}

	// 1. 预先写入一条旧的豆瓣订阅（tmdbid=0, doubanid=37923549）
	_, err = database.Exec(ctx,
		`INSERT INTO subscribe (name, year, type, tmdbid, doubanid, media_source, media_id, season, state, username)
		 VALUES (?, ?, ?, 0, ?, NULL, NULL, 1, 'R', ?)`,
		"FX战士久留美", "2026", "电视剧", "37923549", boot.Superuser,
	)
	if err != nil {
		t.Fatal(err)
	}

	// 2. 查询 /api/v1/subscribe/media/themoviedb:311842 不应把豆瓣订阅误匹配成已订阅
	code, body := doReq(http.MethodGet, "/api/v1/subscribe/media/themoviedb:311842?season=1", nil)
	if code != http.StatusOK {
		t.Fatalf("get by media status=%d body=%s", code, string(body))
	}
	if string(bytes.TrimSpace(body)) != "null" {
		t.Fatalf("TMDB 查询不应匹配 tmdbid=0 的豆瓣订阅，实际返回: %s", string(body))
	}

	// 3. 通过 POST /api/v1/subscribe 创建 TMDB 订阅（含 tmdbid=311842, media_source=themoviedb, media_id=311842）
	code, body = doReq(http.MethodPost, "/api/v1/subscribe/", map[string]any{
		"name":         "FX战士久留美",
		"year":         "2026",
		"type":         "电视剧",
		"tmdbid":       311842,
		"media_source": "themoviedb",
		"media_id":     "311842",
		"season":       1,
	})
	if code != http.StatusOK {
		t.Fatalf("post subscribe status=%d body=%s", code, string(body))
	}
	var addResp struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &addResp); err != nil || !addResp.Success {
		t.Fatalf("post subscribe failed: %s", string(body))
	}
	createdID := int64(addResp.Data["id"].(float64))

	// 4. GET /api/v1/subscribe/{id} 应准确返回 media_source=themoviedb, media_id=311842, tmdbid=311842
	code, body = doReq(http.MethodGet, "/api/v1/subscribe/"+strconv.FormatInt(createdID, 10), nil)
	if code != http.StatusOK {
		t.Fatalf("get subscribe status=%d body=%s", code, string(body))
	}
	var gotSub chain.SubscribeRecord
	if err := json.Unmarshal(body, &gotSub); err != nil {
		t.Fatalf("unmarshal sub: %v", err)
	}
	if gotSub.TMDBID != 311842 || gotSub.MediaSource != "themoviedb" || gotSub.MediaID != "311842" {
		t.Fatalf("新建 TMDB 订阅身份字段不完整: %+v", gotSub)
	}
}
