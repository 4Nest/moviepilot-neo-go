package api_test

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

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestIssue362_APIPluginRegistryMultiSourceDedupAndConflict(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue362.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot-Test",
		Host:                     "127.0.0.1",
		Port:                     3001,
		ConfigDir:                tmpDir,
		LogDir:                   filepath.Join(tmpDir, "logs"),
		SecretKey:                "test-secret-key-issue-362",
		ResourceSecretKey:        "test-res-key-issue-362",
		Superuser:                "admin",
		SuperuserPassword:        "TestPass123!",
		AccessTokenExpireMinutes: 60,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())
	bus := eventbus.New(64)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	pm, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		Superuser:                 "admin",
		OfficialRegistryURL:       "https://example.com/official/registry.json",
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{
		SystemConfig: database,
		EventBus:     bus,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pm.Shutdown(ctx) }()

	srv := api.NewServer(api.Dependencies{
		DB:            database,
		Config:        cfgMgr,
		Auth:          authSvc,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(256, 4),
		Bus:           bus,
		PluginManager: pm,
	})
	handler := srv.Handler()

	// 登录管理员 JWT
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", bytes.NewBufferString("username=admin&password=TestPass123!"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRR := httptest.NewRecorder()
	handler.ServeHTTP(loginRR, loginReq)
	if loginRR.Code != http.StatusOK {
		t.Fatalf("管理员登录失败: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRR.Body.Bytes(), &loginResp); err != nil || loginResp.AccessToken == "" {
		t.Fatalf("解析管理员 token 失败: %v body=%s", err, loginRR.Body.String())
	}

	doJSON := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+loginResp.AccessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	type regListResp struct {
		Success bool `json:"success"`
		Data    struct {
			Registry   *pluginhost.RegistrySource  `json:"registry"`
			Registries []pluginhost.RegistrySource `json:"registries"`
		} `json:"data"`
	}

	url1 := "https://raw.githubusercontent.com/owner1/repo1/main/registry.json"
	url2 := "https://raw.githubusercontent.com/owner2/repo2/main/registry.json"

	// 1. 添加两个不同仓库、均以 registry.json 结尾且不传 ID 的自定义源 -> 均成功并同时保留
	rr1 := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"name":"源一","url":"`+url1+`","enabled":true}`)
	if rr1.Code != http.StatusOK {
		t.Fatalf("添加第一个源失败: %d %s", rr1.Code, rr1.Body.String())
	}
	var resp1 regListResp
	if err := json.Unmarshal(rr1.Body.Bytes(), &resp1); err != nil || resp1.Data.Registry == nil {
		t.Fatalf("解析第一个源响应失败: %v body=%s", err, rr1.Body.String())
	}
	id1 := resp1.Data.Registry.ID

	rr2 := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"name":"源二","url":"`+url2+`","enabled":true}`)
	if rr2.Code != http.StatusOK {
		t.Fatalf("添加第二个源失败: %d %s", rr2.Code, rr2.Body.String())
	}
	var resp2 regListResp
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil || resp2.Data.Registry == nil {
		t.Fatalf("解析第二个源响应失败: %v body=%s", err, rr2.Body.String())
	}
	id2 := resp2.Data.Registry.ID

	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("两个不同仓库的自定义源必须拥有不同的自动 ID: id1=%q id2=%q", id1, id2)
	}
	if len(resp2.Data.Registries) != 3 {
		t.Fatalf("添加第二个源后应保留全部 3 个源（official + 2 自定义），实际 %d: %+v", len(resp2.Data.Registries), resp2.Data.Registries)
	}

	// 2. 相同规范化 URL 重复提交（大写域名 + :443 + 尾斜杠）-> 200 幂等更新、不产生重复条目
	rrDup := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"url":"HTTPS://RAW.GITHUBUSERCONTENT.COM:443/owner1/repo1/main/registry.json/"}`)
	if rrDup.Code != http.StatusOK {
		t.Fatalf("同规范化 URL 幂等重提应返回 200，实际 %d %s", rrDup.Code, rrDup.Body.String())
	}
	var respDup regListResp
	if err := json.Unmarshal(rrDup.Body.Bytes(), &respDup); err != nil {
		t.Fatal(err)
	}
	if respDup.Data.Registry == nil || respDup.Data.Registry.ID != id1 || len(respDup.Data.Registries) != 3 {
		t.Fatalf("同规范化 URL 幂等重提后应保留原 ID=%q 且总数仍为 3，实际: %+v", id1, respDup.Data)
	}

	// 3. 显式传入已存在 ID 但指向不同 URL -> 返回 409 Conflict 且不覆盖原源
	rrConflict := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"id":"`+id1+`","name":"冲突源","url":"https://example.com/owner3/repo3/registry.json"}`)
	if rrConflict.Code != http.StatusConflict {
		t.Fatalf("显式同 ID 不同 URL 必须返回 409 Conflict，实际 %d %s", rrConflict.Code, rrConflict.Body.String())
	}

	// 4. 显式传入 official ID -> 返回 409 Conflict
	rrOffConflict := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"id":"official","url":"https://example.com/owner3/repo3/registry.json"}`)
	if rrOffConflict.Code != http.StatusConflict {
		t.Fatalf("尝试覆盖内置 official ID 必须返回 409 Conflict，实际 %d %s", rrOffConflict.Code, rrOffConflict.Body.String())
	}

	// 5. 显式传入新 ID 但 URL 已被占用 -> 返回 409 Conflict
	rrURLConflict := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"id":"alias-id","url":"`+url2+`"}`)
	if rrURLConflict.Code != http.StatusConflict {
		t.Fatalf("显式新 ID 指向已有 URL 必须返回 409 Conflict，实际 %d %s", rrURLConflict.Code, rrURLConflict.Body.String())
	}

	// 6. 显式传入非法路由字符 ID -> 返回 400 Bad Request
	rrBadID := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"id":"../escape","url":"https://example.com/owner3/repo3/registry.json"}`)
	if rrBadID.Code != http.StatusBadRequest {
		t.Fatalf("非法格式 ID 必须返回 400 Bad Request，实际 %d %s", rrBadID.Code, rrBadID.Body.String())
	}

	// 7. 复核列表：id1 仍指向 url1（未被冲突请求覆盖）
	rrList := doJSON(http.MethodGet, "/api/v1/plugin/registries", "")
	if rrList.Code != http.StatusOK || !strings.Contains(rrList.Body.String(), url1) || !strings.Contains(rrList.Body.String(), url2) {
		t.Fatalf("冲突后两个源均应完好保留: %d %s", rrList.Code, rrList.Body.String())
	}

	// 8. 按路径参数 {id} 删除第一个源，按规范化 ?url=（大小写+尾斜杠）删除第二个源
	rrDel1 := doJSON(http.MethodDelete, "/api/v1/plugin/registries/"+url.PathEscape(id1), "")
	if rrDel1.Code != http.StatusOK {
		t.Fatalf("按路径参数删除第一个源失败: %d %s", rrDel1.Code, rrDel1.Body.String())
	}
	delURL2Query := url.QueryEscape("HTTPS://RAW.GITHUBUSERCONTENT.COM:443/owner2/repo2/main/registry.json/")
	rrDel2 := doJSON(http.MethodDelete, "/api/v1/plugin/registries?url="+delURL2Query, "")
	if rrDel2.Code != http.StatusOK {
		t.Fatalf("按规范化 URL 删除第二个源失败: %d %s", rrDel2.Code, rrDel2.Body.String())
	}
	var respAfterDel regListResp
	if err := json.Unmarshal(rrDel2.Body.Bytes(), &respAfterDel); err != nil {
		t.Fatal(err)
	}
	if len(respAfterDel.Data.Registries) != 1 || respAfterDel.Data.Registries[0].ID != "official" {
		t.Fatalf("删除两个自定义源后应仅剩 official，实际: %+v", respAfterDel.Data.Registries)
	}
}
