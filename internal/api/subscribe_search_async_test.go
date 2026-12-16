package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type apiBlockingLibChecker struct {
	started chan int64
	release chan struct{}
}

func (b *apiBlockingLibChecker) CheckLibraryPresence(ctx context.Context, sub *chain.SubscribeRecord) (chain.LibraryPresence, error) {
	select {
	case b.started <- sub.ID:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return chain.LibraryPresence{}, ctx.Err()
	}
	return chain.LibraryPresence{}, nil
}

func TestSubscribeSearchAsyncQueueBatchAndPerUserLastSearch(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "sub_api_async.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	boot := &config.BootstrapConfig{
		ConfigDir:                tmpDir,
		SecretKey:                "test-secret-key-for-subscribe-async",
		ResourceSecretKey:        "test-res-secret-key-for-subscribe-async",
		APIToken:                 "test-api-token-async",
		Superuser:                "admin",
		SuperuserPassword:        "AdminPass123!",
		AccessTokenExpireMinutes: 60,
	}
	cfgMgr := config.NewManager(boot, database)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	aliceHash, err := auth.HashPassword("AlicePass123!")
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.CreateUser(ctx, &db.User{Name: "alice", Email: "alice@example.com", HashedPassword: aliceHash, IsActive: true, IsSuperuser: false})
	if err != nil {
		t.Fatal(err)
	}

	subRepo := chain.NewDBSubscribeRepository(database)
	subAdminID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "AdminShow",
		Type:            domain.MediaTypeTV,
		TMDBID:          88001,
		Season:          1,
		TotalEpisode:    6,
		LackEpisode:     6,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           chain.SubscribeStateRunning,
		Username:        "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	subAliceID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "AliceShow",
		Type:            domain.MediaTypeTV,
		TMDBID:          88002,
		Season:          1,
		TotalEpisode:    6,
		LackEpisode:     6,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           chain.SubscribeStateRunning,
		Username:        "alice",
	})
	if err != nil {
		t.Fatal(err)
	}

	blocker := &apiBlockingLibChecker{
		started: make(chan int64, 4),
		release: make(chan struct{}),
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:           subRepo,
		LibraryChecker: blocker,
		Logger:         logMgr.Logger(domain.ScopeSubscribe),
	})
	subChain.StartManualSearchWorkers(ctx, 2)
	defer subChain.Close()

	srv := api.NewServer(api.Dependencies{
		DB:             database,
		Config:         cfgMgr,
		Auth:           authSvc,
		Logs:           logMgr,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	h := srv.Handler()
	ts := httptest.NewServer(h)
	defer ts.Close()
	adminTok := loginTestToken(t, ts.URL, "admin", "AdminPass123!")
	aliceTok := loginTestToken(t, ts.URL, "alice", "AlicePass123!")

	// 1. 默认 GET /subscribe/search/{id} 应秒级异步返回 queued，不阻塞等待后台检索完成
	req1 := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/subscribe/search/%d", subAdminID), nil)
	req1.Header.Set("Authorization", "Bearer "+adminTok)
	rec1 := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("异步触发订阅搜索期望 200，实际 %d body=%s", rec1.Code, rec1.Body.String())
	}
	if time.Since(start) > time.Second {
		t.Fatalf("异步入队不应阻塞 HTTP，耗时 %v", time.Since(start))
	}
	var resp1 struct {
		Success bool                               `json:"success"`
		Data    chain.SubscribeSearchEnqueueResult `json:"data"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if !resp1.Success || resp1.Data.Status != chain.SubscribeSearchStatusQueued || resp1.Data.Trigger != "manual" {
		t.Fatalf("异步响应不符: %s", rec1.Body.String())
	}

	// 等待 worker 接管 subAdminID 进入 running，再检查 GET /api/v1/subscribe/ 透出 search_status=running
	select {
	case <-blocker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("等待后台 worker 启动超时")
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/subscribe/", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminTok)
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	var subs []chain.SubscribeRecord
	if err := json.Unmarshal(listRec.Body.Bytes(), &subs); err != nil {
		t.Fatalf("解析订阅列表失败: %v body=%s", err, listRec.Body.String())
	}
	statusByID := make(map[int64]string)
	for _, s := range subs {
		statusByID[s.ID] = s.SearchStatus
	}
	if statusByID[subAdminID] != chain.SubscribeSearchStatusRunning {
		t.Fatalf("订阅 %d 应透出 search_status=running，实际=%q", subAdminID, statusByID[subAdminID])
	}
	if statusByID[subAliceID] != "" {
		t.Fatalf("未搜索订阅 %d search_status 应为空，实际=%q", subAliceID, statusByID[subAliceID])
	}

	// 2. 普通用户 alice 批量搜索仅包含 admin 订阅 -> 应被 403 拦截
	forbidBody := bytes.NewBufferString(fmt.Sprintf(`{"ids":[%d]}`, subAdminID))
	forbidReq := httptest.NewRequest(http.MethodPost, "/api/v1/subscribe/batch-search", forbidBody)
	forbidReq.Header.Set("Authorization", "Bearer "+aliceTok)
	forbidReq.Header.Set("Content-Type", "application/json")
	forbidRec := httptest.NewRecorder()
	h.ServeHTTP(forbidRec, forbidReq)
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("越权批量搜索期望 403，实际 %d body=%s", forbidRec.Code, forbidRec.Body.String())
	}

	// 2.5 校验批量搜索超限保护（> 100 条直接 400 拒绝）
	tooMany := make([]int64, 101)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	tooManyJSON, _ := json.Marshal(map[string]any{"ids": tooMany})
	tooManyReq := httptest.NewRequest(http.MethodPost, "/api/v1/subscribe/batch-search", bytes.NewReader(tooManyJSON))
	tooManyReq.Header.Set("Authorization", "Bearer "+adminTok)
	tooManyReq.Header.Set("Content-Type", "application/json")
	tooManyRec := httptest.NewRecorder()
	h.ServeHTTP(tooManyRec, tooManyReq)
	if tooManyRec.Code != http.StatusBadRequest {
		t.Fatalf("超出批量上限期望 400，实际 %d body=%s", tooManyRec.Code, tooManyRec.Body.String())
	}

	// 3. 管理员调用 POST /api/v1/subscribe/batch-search 同时传入运行中的 subAdminID、空闲的 subAliceID 以及不存在的 999999（部分跳过）
	batchBody := bytes.NewBufferString(fmt.Sprintf(`{"ids":[%d,%d,999999],"force":true}`, subAdminID, subAliceID))
	batchReq := httptest.NewRequest(http.MethodPost, "/api/v1/subscribe/batch-search", batchBody)
	batchReq.Header.Set("Authorization", "Bearer "+adminTok)
	batchReq.Header.Set("Content-Type", "application/json")
	batchRec := httptest.NewRecorder()
	h.ServeHTTP(batchRec, batchReq)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("批量搜索期望 200，实际 %d body=%s", batchRec.Code, batchRec.Body.String())
	}
	var batchResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Trigger        string  `json:"trigger"`
			Queued         []int64 `json:"queued"`
			AlreadyRunning []int64 `json:"already_running"`
			Skipped        []int64 `json:"skipped"`
		} `json:"data"`
	}
	_ = json.Unmarshal(batchRec.Body.Bytes(), &batchResp)
	if !batchResp.Success || batchResp.Data.Trigger != "force" ||
		len(batchResp.Data.Queued) != 1 || batchResp.Data.Queued[0] != subAliceID ||
		len(batchResp.Data.AlreadyRunning) != 1 || batchResp.Data.AlreadyRunning[0] != subAdminID ||
		len(batchResp.Data.Skipped) != 1 || batchResp.Data.Skipped[0] != 999999 {
		t.Fatalf("批量入队响应不符: %s", batchRec.Body.String())
	}
	if !bytes.Contains([]byte(batchResp.Message), []byte("已跳过 1 项")) {
		t.Fatalf("批量响应文案应包含部分跳过数量，实际=%q", batchResp.Message)
	}

	// 放行阻塞并验证 ?sync=1 同步模式与 force-search
	close(blocker.release)
	deadline := time.Now().Add(3 * time.Second)
	for len(subChain.ActiveSearchStatuses()) > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}

	syncReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/subscribe/%d/force-search?sync=1", subAliceID), nil)
	syncReq.Header.Set("Authorization", "Bearer "+aliceTok)
	syncRec := httptest.NewRecorder()
	h.ServeHTTP(syncRec, syncReq)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("同步 force-search 期望 200，实际 %d body=%s", syncRec.Code, syncRec.Body.String())
	}
	var syncResp struct {
		Success bool                       `json:"success"`
		Data    chain.DecisionRoundSummary `json:"data"`
	}
	_ = json.Unmarshal(syncRec.Body.Bytes(), &syncResp)
	if !syncResp.Success || syncResp.Data.Trigger != "force" {
		t.Fatalf("同步 force-search 应返回 trigger=force 的决策摘要，实际=%s", syncRec.Body.String())
	}

	// 4. 验证资源搜索 lastSearch 按用户隔离（不互相覆盖）
	checkLast := func(tok string) []indexer.SearchResultItem {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/search/last", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out []indexer.SearchResultItem
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	if got := checkLast(adminTok); len(got) != 0 {
		t.Fatalf("初始 admin lastSearch 应为空，实际=%d", len(got))
	}
	if got := checkLast(aliceTok); len(got) != 0 {
		t.Fatalf("初始 alice lastSearch 应为空，实际=%d", len(got))
	}
}
