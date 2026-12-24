package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type subscribeAPITestHarness struct {
	srv      *api.Server
	ts       *httptest.Server
	token    string
	apiToken string
	subRepo  *chain.DBSubscribeRepository
	subChain *chain.SubscribeChain
	subLock  *keylock.SubscribeLock
}

func newSubscribeAPITestHarness(t *testing.T) *subscribeAPITestHarness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	const apiToken = "subscribe_regression_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "subscribe_api_regression.db"),
		DBWALEnable:                      true,
		SecretKey:                        "subscribe_regression_secret_001",
		ResourceSecretKey:                "subscribe_regression_res_001",
		APIToken:                         apiToken,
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
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logging manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })
	bus := eventbus.New(32)
	t.Cleanup(bus.Close)
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin: %v", err)
	}

	subLock := keylock.NewSubscribeLock()
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:    subRepo,
		SubLock: subLock,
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
	t.Cleanup(ts.Close)

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	loginResp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: resp=%v err=%v", loginResp, err)
	}
	var loginBody struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&loginBody); err != nil {
		loginResp.Body.Close()
		t.Fatalf("decode login response: %v", err)
	}
	loginResp.Body.Close()

	return &subscribeAPITestHarness{
		srv:      srv,
		ts:       ts,
		token:    loginBody.AccessToken,
		apiToken: apiToken,
		subRepo:  subRepo,
		subChain: subChain,
		subLock:  subLock,
	}
}

func (h *subscribeAPITestHarness) putSubscribe(t *testing.T, id int64, payload map[string]any) chain.SubscribeRecord {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPut, h.ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(id, 10), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT subscribe failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT subscribe status=%d", resp.StatusCode)
	}
	var envelope struct {
		Success bool                  `json:"success"`
		Data    chain.SubscribeRecord `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if !envelope.Success {
		t.Fatalf("PUT subscribe returned success=false")
	}
	return envelope.Data
}

// TestUpdateSubscribeStatusAcquiresSubLockAndSerializesWithBackgroundWrite 验证
// PUT /api/v1/subscribe/status/{id} 通过 SubscribeChain.AcquireSubscribeLock 与后台写回互斥且无死锁。
func TestUpdateSubscribeStatusAcquiresSubLockAndSerializesWithBackgroundWrite(t *testing.T) {
	ctx := context.Background()
	h := newSubscribeAPITestHarness(t)

	subID, err := h.subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "Status Lock Serialization Show",
		Type:            domain.MediaTypeTV,
		TMDBID:          760001,
		Season:          1,
		TotalEpisode:    12,
		LackEpisode:     12,
		MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		State:           chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe: %v", err)
	}

	// 1. 确定性验证持锁互斥（零 sleep）：主协程持有 SubLock 时，带已取消 ctx 的 status 请求必在 AcquireSubscribeLock 处立即失败，
	//    绝不会绕过 SubLock 直接写库。
	unlock, err := h.subChain.AcquireSubscribeLock(ctx, subID)
	if err != nil {
		t.Fatalf("AcquireSubscribeLock: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	reqBlocked := httptest.NewRequest(http.MethodPut, "/api/v1/subscribe/status/"+strconv.FormatInt(subID, 10)+"?state=H", nil).WithContext(canceledCtx)
	reqBlocked.Header.Set("X-API-KEY", h.apiToken)
	rrBlocked := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rrBlocked, reqBlocked)
	if rrBlocked.Code != http.StatusInternalServerError || !strings.Contains(rrBlocked.Body.String(), "获取订阅锁失败") {
		unlock()
		t.Fatalf("持锁期间已取消的 status 请求应在 AcquireSubscribeLock 处返回 500，实际 code=%d body=%s", rrBlocked.Code, rrBlocked.Body.String())
	}

	// 验证锁持有期间 DB 状态仍为 R，随后启动正常 status 请求等待锁释放。
	mid, err := h.subRepo.GetSubscribe(ctx, subID)
	if err != nil || mid == nil || mid.State != chain.SubscribeStateRunning {
		unlock()
		t.Fatalf("持锁期间状态不应被绕锁修改：got=%+v err=%v", mid, err)
	}

	doneCh := make(chan int, 1)
	go func() {
		reqWait := httptest.NewRequest(http.MethodPut, "/api/v1/subscribe/status/"+strconv.FormatInt(subID, 10)+"?state=H", nil)
		reqWait.Header.Set("X-API-KEY", h.apiToken)
		rrWait := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rrWait, reqWait)
		doneCh <- rrWait.Code
	}()

	// 释放锁后，排队等待的 status 请求应立即获取锁并返回 200。
	unlock()
	if code := <-doneCh; code != http.StatusOK {
		t.Fatalf("释放 SubLock 后 status 请求应返回 200，实际=%d", code)
	}

	afterHold, err := h.subRepo.GetSubscribe(ctx, subID)
	if err != nil || afterHold == nil || afterHold.State != chain.SubscribeStateHold {
		t.Fatalf("状态应已落盘为 H：got=%+v err=%v", afterHold, err)
	}

	// 2. 多协程并发交错调用 PUT /status/{id}、PUT /{id} 与 HandleIngestEvent，验证 -race 零竞态、零死锁与锁表清零。
	var wg sync.WaitGroup
	const workers = 6
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			targetState := chain.SubscribeStateRunning
			if i%2 == 0 {
				targetState = chain.SubscribeStateHold
			}
			req := httptest.NewRequest(http.MethodPut, "/api/v1/subscribe/status/"+strconv.FormatInt(subID, 10)+"?state="+targetState, nil)
			req.Header.Set("X-API-KEY", h.apiToken)
			rr := httptest.NewRecorder()
			h.srv.Handler().ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Errorf("concurrent status worker %d got code=%d body=%s", i, rr.Code, rr.Body.String())
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := h.subChain.HandleIngestEvent(ctx, chain.TransferCompleteEventPayload{
			SubscribeID: subID,
			MediaType:   domain.MediaTypeTV,
			Season:      1,
			Episodes:    []int{1},
		}); err != nil {
			t.Errorf("concurrent HandleIngestEvent: %v", err)
		}
	}()
	wg.Wait()

	if h.subLock.ActiveCount() != 0 {
		t.Fatalf("并发结束后 SubLock 应全部释放归零，实际 ActiveCount=%d", h.subLock.ActiveCount())
	}
}

// TestUpdateSubscribeBoundsExitsHoldAndRebuildsMultiVersionProgress 验证 PUT /api/v1/subscribe/{id}
// 扩容 total_episode 或下调 start_episode 触发 RebuildSubscribeProgress 后：
// 1. 原本处于 H 态的订阅在产生缺集后退回 R 态，且同步清理 DecisionSummary.HoldMode（保留历史轮次）；
// 2. 多版本订阅的各子版本 VersionProgress 同步重算 Completed / LackEpisode / State 并与全局进度一致；
// 3. 若同次 PUT 显式指定了 state=S 或 state=P，则尊重用户显式停控状态。
func TestUpdateSubscribeBoundsExitsHoldAndRebuildsMultiVersionProgress(t *testing.T) {
	ctx := context.Background()
	h := newSubscribeAPITestHarness(t)

	t.Run("expand_total_episode_exits_hold_and_clears_hold_mode", func(t *testing.T) {
		subID, err := h.subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:               "Hold Expand Total Show",
			Type:               domain.MediaTypeTV,
			TMDBID:             761001,
			Season:             1,
			TotalEpisode:       6,
			StartEpisode:       1,
			CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6},
			LackEpisode:        0,
			HoldForBestVersion: true,
			State:              chain.SubscribeStateHold,
			DecisionSummary: &chain.SubscribeDecisionHistory{
				HoldMode: true,
				Rounds:   []chain.DecisionRoundSummary{{RoundID: "hold-round-1", Trigger: "schedule"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		respRec := h.putSubscribe(t, subID, map[string]any{"total_episode": 12})
		wantMissing := []int{7, 8, 9, 10, 11, 12}
		if respRec.State != chain.SubscribeStateRunning || respRec.LackEpisode != 6 {
			t.Fatalf("PUT 响应应退出 H 态并重算缺集：want state=R lack=6, got state=%s lack=%d", respRec.State, respRec.LackEpisode)
		}
		if respRec.DecisionSummary == nil || respRec.DecisionSummary.HoldMode || len(respRec.DecisionSummary.Rounds) != 1 {
			t.Fatalf("PUT 响应应清理 HoldMode 且保留历史轮次：%#v", respRec.DecisionSummary)
		}

		got, err := h.subRepo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		if got.State != chain.SubscribeStateRunning || got.LackEpisode != 6 {
			t.Fatalf("DB 状态应为 R 且缺集 6：state=%s lack=%d", got.State, got.LackEpisode)
		}
		if !reflect.DeepEqual(got.MissingEpisodes["1"], wantMissing) {
			t.Fatalf("DB 缺集不符：want=%v got=%v", wantMissing, got.MissingEpisodes["1"])
		}
		if got.DecisionSummary == nil || got.DecisionSummary.HoldMode || len(got.DecisionSummary.Rounds) != 1 {
			t.Fatalf("DB DecisionSummary 应清理 HoldMode 且保留历史轮次：%#v", got.DecisionSummary)
		}
	})

	t.Run("lower_start_episode_exits_hold_and_recomputes_missing", func(t *testing.T) {
		subID, err := h.subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:               "Hold Lower Start Show",
			Type:               domain.MediaTypeTV,
			TMDBID:             761002,
			Season:             1,
			TotalEpisode:       6,
			StartEpisode:       5,
			CompletedEpisodes:  []int{5, 6},
			LackEpisode:        0,
			HoldForBestVersion: true,
			State:              chain.SubscribeStateHold,
			DecisionSummary: &chain.SubscribeDecisionHistory{
				HoldMode: true,
				Rounds:   []chain.DecisionRoundSummary{{RoundID: "hold-start-1", Trigger: "schedule"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		respRec := h.putSubscribe(t, subID, map[string]any{"start_episode": 1})
		if respRec.State != chain.SubscribeStateRunning || respRec.LackEpisode != 4 {
			t.Fatalf("下调 start_episode 后应退出 H 态并重算缺集：state=%s lack=%d", respRec.State, respRec.LackEpisode)
		}
		got, err := h.subRepo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		if got.State != chain.SubscribeStateRunning || got.LackEpisode != 4 || !reflect.DeepEqual(got.MissingEpisodes["1"], []int{1, 2, 3, 4}) {
			t.Fatalf("DB 进度不符：state=%s lack=%d missing=%v", got.State, got.LackEpisode, got.MissingEpisodes)
		}
		if got.DecisionSummary == nil || got.DecisionSummary.HoldMode {
			t.Fatalf("DB HoldMode 应清理为 false：%#v", got.DecisionSummary)
		}
	})

	t.Run("multi_version_progress_recalculated_on_total_and_start_changes", func(t *testing.T) {
		subID, err := h.subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:              "Multi Version Bounds Show",
			Type:              domain.MediaTypeTV,
			TMDBID:            761003,
			Season:            1,
			TotalEpisode:      6,
			StartEpisode:      3,
			CompletedEpisodes: []int{3, 4, 5, 6},
			LackEpisode:       0,
			VersionMode:       "all",
			VersionRules: []chain.VersionRule{
				{VersionID: "v1", Name: "4K"},
				{VersionID: "v2", Name: "1080P"},
			},
			VersionProgress: map[string]chain.VersionProgress{
				"v1": {
					CompletedEpisodes: []int{3, 4, 5, 6},
					LackEpisode:       0,
					Completed:         true,
					State:             "C",
				},
				"v2": {
					CompletedEpisodes: []int{3, 4, 5, 6},
					LackEpisode:       0,
					Completed:         true,
					State:             "C",
				},
			},
			State: chain.SubscribeStateHold,
			DecisionSummary: &chain.SubscribeDecisionHistory{
				HoldMode: true,
			},
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		// 同时扩大 total_episode (6 -> 10) 并下调 start_episode (3 -> 1)
		_ = h.putSubscribe(t, subID, map[string]any{
			"total_episode": 10,
			"start_episode": 1,
		})

		got, err := h.subRepo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		wantMissing := []int{1, 2, 7, 8, 9, 10}
		if got.State != chain.SubscribeStateRunning || got.LackEpisode != 6 {
			t.Fatalf("多版本扩容后应退出 H 态且全局缺集 6：state=%s lack=%d", got.State, got.LackEpisode)
		}
		if !reflect.DeepEqual(got.MissingEpisodes["1"], wantMissing) {
			t.Fatalf("全局缺集不符：want=%v got=%v", wantMissing, got.MissingEpisodes["1"])
		}
		for _, vid := range []string{"v1", "v2"} {
			vp, ok := got.VersionProgress[vid]
			if !ok {
				t.Fatalf("缺少子版本进度 %s", vid)
			}
			if vp.Completed || vp.LackEpisode != 6 || vp.State != chain.SubscribeStateRunning {
				t.Fatalf("子版本 %s 进度未重算：got=%+v", vid, vp)
			}
		}
		if got.DecisionSummary != nil && got.DecisionSummary.HoldMode {
			t.Fatalf("退出 H 态后 HoldMode 应为 false：%#v", got.DecisionSummary)
		}
	})

	t.Run("explicit_paused_or_pending_state_in_same_put_is_respected", func(t *testing.T) {
		for idx, explicitState := range []string{chain.SubscribeStatePaused, chain.SubscribeStatePending} {
			subID, err := h.subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
				Name:               "Explicit State Put Show " + explicitState,
				Type:               domain.MediaTypeTV,
				TMDBID:             761010 + idx,
				Season:             1,
				TotalEpisode:       6,
				StartEpisode:       1,
				CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6},
				LackEpisode:        0,
				HoldForBestVersion: true,
				State:              chain.SubscribeStateHold,
				DecisionSummary: &chain.SubscribeDecisionHistory{
					HoldMode: true,
				},
			})
			if err != nil {
				t.Fatalf("CreateSubscribe(%s): %v", explicitState, err)
			}

			_ = h.putSubscribe(t, subID, map[string]any{
				"total_episode": 12,
				"state":         explicitState,
			})

			got, err := h.subRepo.GetSubscribe(ctx, subID)
			if err != nil || got == nil {
				t.Fatalf("GetSubscribe(%s): %v", explicitState, err)
			}
			if got.State != explicitState {
				t.Fatalf("同次 PUT 显式设置的 %s 状态必须被保留，实际=%s", explicitState, got.State)
			}
			if got.LackEpisode != 6 {
				t.Fatalf("扩容后缺集应重算为 6，实际=%d", got.LackEpisode)
			}
			if got.DecisionSummary != nil && got.DecisionSummary.HoldMode {
				t.Fatalf("退出 H 态进入 %s 后 HoldMode 应清理为 false：%#v", explicitState, got.DecisionSummary)
			}
		}
	})
}
