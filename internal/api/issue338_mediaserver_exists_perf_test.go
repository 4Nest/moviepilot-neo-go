package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

type mockIssue338Emby struct {
	srv         *httptest.Server
	idCalls     atomic.Int64
	searchCalls atomic.Int64
	failItems   atomic.Bool
	delay       time.Duration

	mu     sync.RWMutex
	movies map[int]map[string]any // tmdbID -> item payload
}

func newMockIssue338Emby(delay time.Duration) *mockIssue338Emby {
	m := &mockIssue338Emby{
		delay:  delay,
		movies: make(map[int]map[string]any),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if m.delay > 0 {
				time.Sleep(m.delay)
			}
			q := r.URL.Query()
			if q.Get("AnyProviderIdEquals") != "" {
				m.idCalls.Add(1)
			}
			if q.Get("SearchTerm") != "" {
				m.searchCalls.Add(1)
			}
			if m.failItems.Load() {
				http.Error(w, "emby unavailable", http.StatusServiceUnavailable)
				return
			}
			if prov := q.Get("AnyProviderIdEquals"); strings.HasPrefix(prov, "tmdb.") {
				if id, err := strconv.Atoi(strings.TrimPrefix(prov, "tmdb.")); err == nil {
					m.mu.RLock()
					item, ok := m.movies[id]
					m.mu.RUnlock()
					if ok && q.Get("IncludeItemTypes") == item["Type"] {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"Items":            []map[string]any{item},
							"TotalRecordCount": 1,
						})
						return
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{},
				"TotalRecordCount": 0,
			})
		case "/emby/Library/Refresh":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	return m
}

func (m *mockIssue338Emby) resetCounts() {
	m.idCalls.Store(0)
	m.searchCalls.Store(0)
}

func (m *mockIssue338Emby) setMovie(tmdbID int, itemID, title string, year int, itemPath string) {
	m.mu.Lock()
	m.movies[tmdbID] = map[string]any{
		"Id":             itemID,
		"ParentId":       "lib-movies",
		"Type":           "Movie",
		"Name":           title,
		"ProductionYear": year,
		"Path":           itemPath,
		"ProviderIds":    map[string]string{"Tmdb": strconv.Itoa(tmdbID)},
	}
	m.mu.Unlock()
}

func (m *mockIssue338Emby) close() {
	m.srv.Close()
}

func setupIssue338TestEnv(t *testing.T, msMgr *mediaserver.Manager) (*httptest.Server, *db.DB, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3808,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue338_secret_key",
		ResourceSecretKey:                "issue338_res_secret_key",
		APIToken:                         "issue338_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "ERROR"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	userHash, err := auth.HashPassword("Viewer@2026!")
	if err != nil {
		t.Fatalf("生成普通用户密码哈希失败: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "viewer",
		HashedPassword: userHash,
		Email:          "viewer@example.com",
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}

	bus := eventbus.New(16)
	t.Cleanup(bus.Close)

	srv := api.NewServer(api.Dependencies{
		Config:      cfgMgr,
		DB:          database,
		Logs:        logMgr,
		Cache:       cache.NewShardedLRU(64, 2),
		Auth:        authSvc,
		Bus:         bus,
		MediaServer: msMgr,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	login := func(username, password string) string {
		form := url.Values{}
		form.Set("username", username)
		form.Set("password", password)
		resp, err := http.Post(ts.URL+"/api/v1/login/access-token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatalf("登录请求失败: %v", err)
		}
		defer resp.Body.Close()
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
			t.Fatalf("解析登录 token 失败: status=%d err=%v", resp.StatusCode, err)
		}
		return tok.AccessToken
	}

	return ts, database, login("admin", "Admin@2026!"), login("viewer", "Viewer@2026!")
}

func doIssue338Req(t *testing.T, client *http.Client, method, rawURL, token string, body any) (int, []byte) {
	t.Helper()
	var rBody *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rBody = bytes.NewReader(raw)
	} else {
		rBody = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, rawURL, rBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s 失败: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func TestIssue338_MediaServerExistsPerfAndSemantics(t *testing.T) {
	ctx := context.Background()
	emby1 := newMockIssue338Emby(20 * time.Millisecond)
	defer emby1.close()
	emby2 := newMockIssue338Emby(20 * time.Millisecond)
	defer emby2.close()

	msMgr := mediaserver.NewManager(mediaserver.DefaultRefreshDebounce, nil)
	defer func() { _ = msMgr.Close(ctx) }()

	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:     "Emby-A",
		Type:     mediaserver.ServerTypeEmby,
		Host:     emby1.srv.URL,
		PlayHost: "https://play.example.com",
		APIKey:   "token-a",
		Enabled:  true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "Emby-B",
		Type:    mediaserver.ServerTypeEmby,
		Host:    emby2.srv.URL,
		APIKey:  "token-b",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 预热 userID（严格对齐 Issue #338 实验步骤 1）
	if _, err := msMgr.ListUsers(ctx, "Emby-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := msMgr.ListUsers(ctx, "Emby-B"); err != nil {
		t.Fatal(err)
	}

	ts, database, adminTok, userTok := setupIssue338TestEnv(t, msMgr)
	httpCli := &http.Client{Timeout: 10 * time.Second}

	const movieCount = 20
	runClientSingle := func(token string, concurrency int) {
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup
		for i := 0; i < movieCount; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				u := fmt.Sprintf("%s/api/v1/mediaserver/exists?tmdbid=%d&title=%s&mtype=movie&year=2026",
					ts.URL, 900000+idx, url.QueryEscape(fmt.Sprintf("Missing-%d", idx)))
				code, raw := doIssue338Req(t, httpCli, http.MethodGet, u, token, nil)
				if code != http.StatusOK {
					t.Errorf("exists(%d) status=%d body=%s", idx, code, string(raw))
				}
			}(i)
		}
		wg.Wait()
	}

	totalUpstream := func() (int64, int64) {
		return emby1.idCalls.Load() + emby2.idCalls.Load(),
			emby1.searchCalls.Load() + emby2.searchCalls.Load()
	}

	// 场景 1：1 客户端首次逐条查 20 部未入库电影 × 2 Emby（保留 BUG-015 标题回退）
	emby1.resetCounts()
	emby2.resetCounts()
	runClientSingle(adminTok, 2)
	c1ID, c1Search := totalUpstream()
	if c1ID != 40 || c1Search != 40 {
		t.Fatalf("1 客户端首次期望按 ID=40、按片名=40，实际 ID=%d 片名=%d", c1ID, c1Search)
	}

	// 场景 2：重复访问同批 20 部（命中明确未收录短时负缓存 -> 0 次上游媒体服请求）
	emby1.resetCounts()
	emby2.resetCounts()
	runClientSingle(adminTok, 2)
	repID, repSearch := totalUpstream()
	if repID != 0 || repSearch != 0 {
		t.Fatalf("重复访问命中负缓存应触发 0 次上游请求，实际 ID=%d 片名=%d", repID, repSearch)
	}

	// 场景 3：清空负缓存后，3 个独立客户端同时并发浏览同批 20 部未入库电影 × 2 Emby
	// 优化前：60 次 API -> 120 ID + 120 片名 = 240 次媒体服请求
	// 优化后：跨请求 Singleflight + 负缓存合并，每部影片仅查一次 -> <= 40 ID + 40 片名 = 80 次！
	msMgr.InvalidatePresenceCache()
	emby1.resetCounts()
	emby2.resetCounts()
	var clientsWG sync.WaitGroup
	for c := 0; c < 3; c++ {
		clientsWG.Add(1)
		tok := adminTok
		if c == 2 {
			tok = userTok
		}
		go func(token string) {
			defer clientsWG.Done()
			runClientSingle(token, 2)
		}(tok)
	}
	clientsWG.Wait()
	c3ID, c3Search := totalUpstream()
	if c3ID != 40 || c3Search != 40 {
		t.Fatalf("3 客户端并发期望合并为 ID=40、片名=40（共 80 次，而非 240 次），实际 ID=%d 片名=%d", c3ID, c3Search)
	}

	// 场景 4：探索页批量接口 POST /api/v1/mediaserver/exists_batch（1 客户端 1 次 API / 3 客户端 3 次 API）
	msMgr.InvalidatePresenceCache()
	emby1.resetCounts()
	emby2.resetCounts()
	batchItems := make([]map[string]any, movieCount)
	for i := 0; i < movieCount; i++ {
		batchItems[i] = map[string]any{
			"key":    fmt.Sprintf("tmdb:%d:电影", 900000+i),
			"tmdbid": 900000 + i,
			"title":  fmt.Sprintf("Missing-%d", i),
			"mtype":  "电影",
			"year":   "2026",
		}
	}
	var batchWG sync.WaitGroup
	for c := 0; c < 3; c++ {
		batchWG.Add(1)
		go func() {
			defer batchWG.Done()
			code, raw := doIssue338Req(t, httpCli, http.MethodPost, ts.URL+"/api/v1/mediaserver/exists_batch", adminTok, map[string]any{
				"items": batchItems,
			})
			if code != http.StatusOK {
				t.Errorf("exists_batch status=%d body=%s", code, string(raw))
				return
			}
			var resp struct {
				Items []struct {
					Key  string         `json:"key"`
					Item map[string]any `json:"item"`
				} `json:"items"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Items) != movieCount {
				t.Errorf("exists_batch 响应长度异常: err=%v len=%d", err, len(resp.Items))
			}
		}()
	}
	batchWG.Wait()
	b3ID, b3Search := totalUpstream()
	if b3ID != 40 || b3Search != 40 {
		t.Fatalf("3 客户端并发批量查重期望合并为 ID=40、片名=40，实际 ID=%d 片名=%d", b3ID, b3Search)
	}
	// 再次批量查重命中负缓存 -> 0 次上游请求
	emby1.resetCounts()
	emby2.resetCounts()
	code, _ := doIssue338Req(t, httpCli, http.MethodPost, ts.URL+"/api/v1/mediaserver/exists_batch", adminTok, map[string]any{
		"items": batchItems,
	})
	if code != http.StatusOK {
		t.Fatalf("重复批量查重失败: status=%d", code)
	}
	if id, sc := totalUpstream(); id != 0 || sc != 0 {
		t.Fatalf("重复批量查重应命中负缓存 0 次上游请求，实际 ID=%d 片名=%d", id, sc)
	}

	// 场景 5：新增入库后立即命中已入库
	// 5a. 写入本地 mediaserveritem 快照后，即使未失效负缓存，查本地快照也立即命中且 0 回源
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{
			Server:   "Emby-A",
			Library:  "Movies",
			ItemID:   "local-900000",
			ItemType: "Movie",
			Title:    "Missing-0",
			Year:     "2026",
			TMDBID:   900000,
			Path:     "/media/movies/Missing-0 (2026).mkv",
		},
	}); err != nil {
		t.Fatal(err)
	}
	emby1.resetCounts()
	emby2.resetCounts()
	code, raw := doIssue338Req(t, httpCli, http.MethodGet,
		ts.URL+"/api/v1/mediaserver/exists?tmdbid=900000&title=Missing-0&mtype=movie&year=2026", adminTok, nil)
	if code != http.StatusOK {
		t.Fatalf("本地新入库后 exists 失败: %d", code)
	}
	var hitLocal struct {
		Item map[string]any `json:"item"`
	}
	_ = json.Unmarshal(raw, &hitLocal)
	if hitLocal.Item == nil || hitLocal.Item["id"] != "local-900000" {
		t.Fatalf("写入本地快照后应立刻命中 local-900000，实际=%s", string(raw))
	}
	if id, sc := totalUpstream(); id != 0 || sc != 0 {
		t.Fatalf("命中本地快照不应回源 Emby，实际 ID=%d 片名=%d", id, sc)
	}

	// 5b. 远端 Emby-A 新增入库 + 刷新触发负缓存失效 -> 立即命中已入库
	emby1.setMovie(900001, "remote-900001", "Missing-1", 2026, "/media/movies/Missing-1 (2026).mkv")
	code, raw = doIssue338Req(t, httpCli, http.MethodPost, ts.URL+"/api/v1/mediaserver/refresh", adminTok, map[string]any{"name": "Emby-A"})
	if code != http.StatusOK {
		t.Fatalf("触发全库刷新失败: code=%d body=%s", code, string(raw))
	}
	code, raw = doIssue338Req(t, httpCli, http.MethodGet,
		ts.URL+"/api/v1/mediaserver/exists?tmdbid=900001&title=Missing-1&mtype=movie&year=2026", adminTok, nil)
	var hitRemote struct {
		Item map[string]any `json:"item"`
	}
	_ = json.Unmarshal(raw, &hitRemote)
	if hitRemote.Item == nil || hitRemote.Item["id"] != "remote-900001" {
		t.Fatalf("刷新失效负缓存后应立刻回源命中 remote-900001，实际=%s", string(raw))
	}

	// 场景 6：部分媒体服故障时不写入负缓存，故障恢复后立即命中
	emby2.failItems.Store(true)
	code, raw = doIssue338Req(t, httpCli, http.MethodGet,
		ts.URL+"/api/v1/mediaserver/exists?tmdbid=900099&title=FlakyMovie&mtype=movie&year=2026", adminTok, nil)
	if code != http.StatusOK {
		t.Fatalf("部分故障查询失败: %d %s", code, string(raw))
	}
	emby2.failItems.Store(false)
	emby2.setMovie(900099, "emby2-900099", "FlakyMovie", 2026, "/media/movies/FlakyMovie (2026).mkv")
	code, raw = doIssue338Req(t, httpCli, http.MethodGet,
		ts.URL+"/api/v1/mediaserver/exists?tmdbid=900099&title=FlakyMovie&mtype=movie&year=2026", adminTok, nil)
	var hitRecovered struct {
		Item map[string]any `json:"item"`
	}
	_ = json.Unmarshal(raw, &hitRecovered)
	if hitRecovered.Item == nil || hitRecovered.Item["id"] != "emby2-900099" {
		t.Fatalf("部分故障期间严禁写负缓存，恢复后应立刻命中 emby2-900099，实际=%s", string(raw))
	}

	// 场景 7：用户权限隔离（管理员可见 path 与完整 play_url；普通用户严禁返回 path，且内网实例 Emby-B 严禁返回 play_url）
	// 7a. 单条接口对 Emby-B（无公网 play_host，仅内网 127.0.0.1 host）
	_, adminRaw := doIssue338Req(t, httpCli, http.MethodGet,
		ts.URL+"/api/v1/mediaserver/exists?tmdbid=900099&title=FlakyMovie&mtype=movie&year=2026", adminTok, nil)
	_, userRaw := doIssue338Req(t, httpCli, http.MethodGet,
		ts.URL+"/api/v1/mediaserver/exists?tmdbid=900099&title=FlakyMovie&mtype=movie&year=2026", userTok, nil)
	var adminSingle, userSingle struct {
		Item map[string]any `json:"item"`
	}
	_ = json.Unmarshal(adminRaw, &adminSingle)
	_ = json.Unmarshal(userRaw, &userSingle)
	if adminSingle.Item["path"] == nil || adminSingle.Item["play_url"] == nil {
		t.Fatalf("管理员应保留 path 与 play_url，实际=%s", string(adminRaw))
	}
	if _, hasPath := userSingle.Item["path"]; hasPath {
		t.Fatalf("普通用户严禁泄露物理 path: %s", string(userRaw))
	}
	if _, hasPlay := userSingle.Item["play_url"]; hasPlay {
		t.Fatalf("无公网 play_host 的内网媒体服严禁向普通用户泄露 play_url: %s", string(userRaw))
	}

	// 7b. 批量接口同时校验 Emby-A（有公网 play_host）与 Emby-B（仅内网 host）的权限隔离
	batchAuthPayload := map[string]any{
		"items": []map[string]any{
			{"key": "k-a", "tmdbid": 900000, "title": "Missing-0", "mtype": "movie", "year": "2026"},
			{"key": "k-b", "tmdbid": 900099, "title": "FlakyMovie", "mtype": "movie", "year": "2026"},
		},
	}
	_, adminBatchRaw := doIssue338Req(t, httpCli, http.MethodPost, ts.URL+"/api/v1/mediaserver/exists_batch", adminTok, batchAuthPayload)
	_, userBatchRaw := doIssue338Req(t, httpCli, http.MethodPost, ts.URL+"/api/v1/mediaserver/exists_batch", userTok, batchAuthPayload)
	var adminBatch, userBatch struct {
		Items []struct {
			Key  string         `json:"key"`
			Item map[string]any `json:"item"`
		} `json:"items"`
	}
	_ = json.Unmarshal(adminBatchRaw, &adminBatch)
	_ = json.Unmarshal(userBatchRaw, &userBatch)
	if len(adminBatch.Items) != 2 || len(userBatch.Items) != 2 {
		t.Fatalf("批量权限隔离返回条数异常: admin=%s user=%s", string(adminBatchRaw), string(userBatchRaw))
	}
	if adminBatch.Items[0].Item["path"] == nil || adminBatch.Items[1].Item["path"] == nil {
		t.Fatalf("管理员批量响应应保留 path: %s", string(adminBatchRaw))
	}
	for _, entry := range userBatch.Items {
		if _, hasPath := entry.Item["path"]; hasPath {
			t.Fatalf("普通用户批量响应严禁泄露 path: %s", string(userBatchRaw))
		}
		if playURL, _ := entry.Item["play_url"].(string); strings.Contains(strings.ToLower(playURL), "serverid=") {
			t.Fatalf("普通用户批量响应 play_url 必须剥离 serverId: %s", playURL)
		}
	}
	if _, hasInternalPlay := userBatch.Items[1].Item["play_url"]; hasInternalPlay {
		t.Fatalf("普通用户批量响应对内网 Emby-B 严禁泄露 play_url: %s", string(userBatchRaw))
	}

	// 场景 8：同名异年区分与电影 vs 剧集（Movie vs TV）严格区分
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{
			Server:   "Emby-A",
			Library:  "Movies",
			ItemID:   "matrix-1999",
			ItemType: "Movie",
			Title:    "黑客帝国",
			Year:     "1999",
			TMDBID:   603,
			Path:     "/media/movies/The Matrix (1999).mkv",
		},
		{
			Server:   "Emby-A",
			Library:  "TV",
			ItemID:   "tv-55555",
			ItemType: "Series",
			Title:    "同名作品",
			Year:     "2024",
			TMDBID:   55555,
			Path:     "/media/tv/SameName",
		},
	}); err != nil {
		t.Fatal(err)
	}

	code, diffRaw := doIssue338Req(t, httpCli, http.MethodPost, ts.URL+"/api/v1/mediaserver/exists_batch", adminTok, map[string]any{
		"items": []map[string]any{
			{"key": "wrong-year", "title": "黑客帝国", "year": "1900", "mtype": "电影"},
			{"key": "right-year", "title": "黑客帝国", "year": "1999", "mtype": "电影"},
			{"key": "wrong-type", "tmdbid": 55555, "title": "同名作品", "year": "2024", "mtype": "电影"},
			{"key": "right-type", "tmdbid": 55555, "title": "同名作品", "year": "2024", "mtype": "电视剧"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("同名异年与类型区分批量查重失败: %d %s", code, string(diffRaw))
	}
	var diffResp struct {
		Items []struct {
			Key  string         `json:"key"`
			Item map[string]any `json:"item"`
		} `json:"items"`
	}
	_ = json.Unmarshal(diffRaw, &diffResp)
	if len(diffResp.Items) != 4 {
		t.Fatalf("响应数量异常: %s", string(diffRaw))
	}
	if diffResp.Items[0].Item != nil {
		t.Fatalf("同名异年(1900)不应命中 1999 电影: %s", string(diffRaw))
	}
	if diffResp.Items[1].Item == nil || diffResp.Items[1].Item["id"] != "matrix-1999" {
		t.Fatalf("同名同年(1999)应命中 matrix-1999: %s", string(diffRaw))
	}
	if diffResp.Items[2].Item != nil {
		t.Fatalf("显式查电影不应命中同 TMDBID 的电视剧: %s", string(diffRaw))
	}
	if diffResp.Items[3].Item == nil || diffResp.Items[3].Item["id"] != "tv-55555" {
		t.Fatalf("显式查电视剧应命中 tv-55555: %s", string(diffRaw))
	}

	t.Logf("Issue #338 实测指标: 1客户端首次(ID=%d,片名=%d) | 重复访问(ID=%d,片名=%d) | 3客户端单条并发(ID=%d,片名=%d) | 3客户端批量并发(ID=%d,片名=%d)",
		c1ID, c1Search, repID, repSearch, c3ID, c3Search, b3ID, b3Search)
}
