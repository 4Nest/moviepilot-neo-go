package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue392StubLibChecker struct {
	byTMDB map[int]chain.LibraryPresence
}

func (c *issue392StubLibChecker) CheckLibraryPresence(_ context.Context, sub *chain.SubscribeRecord) (chain.LibraryPresence, error) {
	if sub == nil || c == nil {
		return chain.LibraryPresence{}, nil
	}
	if p, ok := c.byTMDB[sub.TMDBID]; ok {
		return p, nil
	}
	return chain.LibraryPresence{}, nil
}

type issue392TestEnv struct {
	ctx        context.Context
	db         *db.DB
	subRepo    *chain.DBSubscribeRepository
	subChain   *chain.SubscribeChain
	filterEng  *filter.Engine
	srv        *Server
	ts         *httptest.Server
	adminToken string
	bobToken   string
	libChecker *issue392StubLibChecker
	adapter    *pluginSubscribeAdapter
}

func newIssue392TestEnv(t *testing.T) *issue392TestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3920,
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue392_secret_key_for_unit_test_01",
		ResourceSecretKey:                "issue392_res_secret_for_unit_test_01",
		APIToken:                         "issue392_api_token_for_unit_test_01",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfg := config.NewManager(boot, database)
	bus := eventbus.New(64)
	logs, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("new logs: %v", err)
	}
	t.Cleanup(func() { _ = logs.Close(ctx) })

	authSvc := auth.NewService(boot, database, logs, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	bobHash, err := auth.HashPassword("Bob@2026!")
	if err != nil {
		t.Fatalf("hash bob: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "bob",
		HashedPassword: bobHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("create bob: %v", err)
	}

	// 装配真实多档三层过滤规则组（2 档 L2 + 2 项 L3 正向权重）
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:            "default",
			Enabled:         true,
			UpgradeMinDelta: 10,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K REMUX", Resolutions: []string{"2160p"}, Sources: []string{"Remux"}},
				{Name: "1080p WEB-DL", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL"}},
			},
			L3Weights: []domain.L3WeightRule{
				{Label: "杜比视界", Feature: "dvp8", Weight: 40},
				{Label: "中字", Feature: "chinese_sub", Weight: 30},
			},
		},
	})

	libChecker := &issue392StubLibChecker{byTMDB: map[int]chain.LibraryPresence{}}
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:           subRepo,
		Filter:         filterEng,
		LibraryChecker: libChecker,
		Events:         bus,
		Logger:         logs.Logger(domain.ScopeSubscribe),
	})

	srv := NewServer(Dependencies{
		Config:         cfg,
		DB:             database,
		Auth:           authSvc,
		Bus:            bus,
		Logs:           logs,
		FilterEngine:   filterEng,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	adminTok, _ := loginUserTokens(t, ts.URL, "admin", "Admin@2026!")
	bobTok, _ := loginUserTokens(t, ts.URL, "bob", "Bob@2026!")

	adapter := &pluginSubscribeAdapter{
		db:         database,
		chain:      subChain,
		repo:       subRepo,
		libChecker: libChecker,
		logs:       logs,
	}

	return &issue392TestEnv{
		ctx:        ctx,
		db:         database,
		subRepo:    subRepo,
		subChain:   subChain,
		filterEng:  filterEng,
		srv:        srv,
		ts:         ts,
		adminToken: adminTok,
		bobToken:   bobTok,
		libChecker: libChecker,
		adapter:    adapter,
	}
}

func (e *issue392TestEnv) doJSON(t *testing.T, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req, err := http.NewRequest(method, e.ts.URL+path, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.Bytes()
}

func TestIssue392StrictPUTSubscribeValidation(t *testing.T) {
	env := newIssue392TestEnv(t)

	subID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:         "三体",
		Year:         "2023",
		Type:         domain.MediaTypeTV,
		TMDBID:       108545,
		Season:       1,
		TotalEpisode: 3,
		BestVersion:  true,
		Username:     "admin",
		State:        chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}
	subPath := "/api/v1/subscribe/" + strconv.FormatInt(subID, 10)

	// 1. 合法可编辑字段更新 -> 200 且落库成功（含顶层字段与 note 合法非运行态兼容键）
	code, body := env.doJSON(t, http.MethodPut, subPath, env.adminToken, map[string]any{
		"name":      "三体（修订）",
		"user_note": "优先高码率",
	})
	if code != http.StatusOK {
		t.Fatalf("合法 PUT 应返回 200，实际=%d body=%s", code, string(body))
	}
	code, body = env.doJSON(t, http.MethodPut, subPath, env.adminToken, map[string]any{
		"note": map[string]any{
			"hold_for_best_version": true,
		},
	})
	if code != http.StatusOK {
		t.Fatalf("合法 PUT note 兼容字段应返回 200，实际=%d body=%s", code, string(body))
	}
	afterValid, _ := env.subRepo.GetSubscribe(env.ctx, subID)
	if afterValid == nil || afterValid.Name != "三体（修订）" || afterValid.UserNote != "优先高码率" || !afterValid.HoldForBestVersion {
		t.Fatalf("合法 PUT 未正确落库: %+v", afterValid)
	}

	// 2. 携带顶层运行态字段与 username -> 严格返回 422 + 排序后的 rejected_fields，DB 保持原值不变
	code, body = env.doJSON(t, http.MethodPut, subPath, env.adminToken, map[string]any{
		"name":                   "不应写入的标题",
		"episode_priority":       map[string]int{"1": 100, "2": 100},
		"current_priority":       100,
		"completed_episodes":     []int{1, 2},
		"missing_episodes":       map[string][]int{"1": {3}},
		"existing_rel_paths":     map[string]string{"1": "/media/ep1.mkv"},
		"version_progress":       map[string]any{},
		"decision_summary":       map[string]any{},
		"last_update":            "2026-01-01 00:00:00",
		"best_version_satisfied": true,
		"username":               "SubscriptionAssistant",
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("携带受保护运行态字段应返回 422，实际=%d body=%s", code, string(body))
	}
	var errResp struct {
		Success        bool     `json:"success"`
		Detail         string   `json:"detail"`
		Message        string   `json:"message"`
		RejectedFields []string `json:"rejected_fields"`
	}
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("解析 422 响应失败: %v body=%s", err, string(body))
	}
	wantTopRejected := []string{
		"best_version_satisfied",
		"completed_episodes",
		"current_priority",
		"decision_summary",
		"episode_priority",
		"existing_rel_paths",
		"last_update",
		"missing_episodes",
		"username",
		"version_progress",
	}
	if errResp.Success || !reflect.DeepEqual(errResp.RejectedFields, wantTopRejected) {
		t.Fatalf("rejected_fields 不匹配: got=%v want=%v body=%s", errResp.RejectedFields, wantTopRejected, string(body))
	}
	afterReject, _ := env.subRepo.GetSubscribe(env.ctx, subID)
	if afterReject.Name != "三体（修订）" || afterReject.Username != "admin" || len(afterReject.CompletedEpisodes) != 0 || afterReject.CurrentPriority != 0 {
		t.Fatalf("被 422 拒绝的请求不得污染数据库: %+v", afterReject)
	}

	// 3. 携带 note 对象内受保护运行态键 -> 返回 422 并准确列出 note.<key>
	code, body = env.doJSON(t, http.MethodPut, subPath, env.adminToken, map[string]any{
		"name": "不应写入2",
		"note": map[string]any{
			"user_note":                       "允许的用户备注",
			"completed_episodes":              []int{1},
			"missing_episodes":                map[string][]int{"1": {2, 3}},
			"existing_rel_paths":              map[string]string{"1": "/x.mkv"},
			"rss_unlocked_episodes":           []int{1},
			"early_release":                   true,
			"early_release_days":              2,
			"top_tier_reached":                           true,
			"best_version_satisfied_episodes":            []int{1},
			"best_version_satisfied_episodes_by_version": map[string][]int{"v1": {1}},
		},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("携带 note 运行态键应返回 422，实际=%d body=%s", code, string(body))
	}
	errResp = struct {
		Success        bool     `json:"success"`
		Detail         string   `json:"detail"`
		Message        string   `json:"message"`
		RejectedFields []string `json:"rejected_fields"`
	}{}
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("解析 note 422 响应失败: %v", err)
	}
	wantNoteRejected := []string{
		"note.best_version_satisfied_episodes",
		"note.best_version_satisfied_episodes_by_version",
		"note.completed_episodes",
		"note.early_release",
		"note.early_release_days",
		"note.existing_rel_paths",
		"note.missing_episodes",
		"note.rss_unlocked_episodes",
		"note.top_tier_reached",
	}
	if !reflect.DeepEqual(errResp.RejectedFields, wantNoteRejected) {
		t.Fatalf("note rejected_fields 不匹配: got=%v want=%v", errResp.RejectedFields, wantNoteRejected)
	}
	afterNoteReject, _ := env.subRepo.GetSubscribe(env.ctx, subID)
	if afterNoteReject.Name != "三体（修订）" || len(afterNoteReject.CompletedEpisodes) != 0 {
		t.Fatalf("被 note 422 拒绝的请求不得修改数据库: %+v", afterNoteReject)
	}

	// 4. 数组形式 note（存量 completed_episodes 写法）在 PUT 中同样返回 422
	code, body = env.doJSON(t, http.MethodPut, subPath, env.adminToken, map[string]any{
		"note": []int{1, 2},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("数组形式 note PUT 应返回 422，实际=%d body=%s", code, string(body))
	}
	errResp.RejectedFields = nil
	_ = json.Unmarshal(body, &errResp)
	if !reflect.DeepEqual(errResp.RejectedFields, []string{"note"}) {
		t.Fatalf("数组形式 note rejected_fields 应为 [note]，实际=%v", errResp.RejectedFields)
	}

	// 5. 安全边界：普通用户 bob 尝试修改 admin 订阅（即便携带 username）仍优先返回 403；不存在 ID 返回 404
	code, _ = env.doJSON(t, http.MethodPut, subPath, env.bobToken, map[string]any{
		"username": "bob",
	})
	if code != http.StatusForbidden {
		t.Fatalf("越权修改他人订阅应优先返回 403，实际=%d", code)
	}
	code, _ = env.doJSON(t, http.MethodPut, "/api/v1/subscribe/999999", env.adminToken, map[string]any{
		"episode_priority": map[string]int{"1": 100},
	})
	if code != http.StatusNotFound {
		t.Fatalf("不存在订阅应返回 404，实际=%d", code)
	}
}

func TestIssue392PluginSubscribeAdapterControlledMutations(t *testing.T) {
	env := newIssue392TestEnv(t)

	// 创建 3 集洗版电视剧订阅
	tvID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:         "漫长的季节",
		Year:         "2023",
		Type:         domain.MediaTypeTV,
		TMDBID:       224372,
		Season:       1,
		TotalEpisode: 3,
		BestVersion:  true,
		FilterGroups: []string{"default"},
		Username:     "admin",
		State:        chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe TV failed: %v", err)
	}

	// 1. 参数校验：非法集号 / 超总集数 / 未知 version_id / 不存在订阅
	if _, err := env.adapter.BackfillSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID: tvID,
		Episodes:    nil,
	}); err == nil || !errorIs(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("空集号回填应返回 ErrSubscribeBadRequest，实际=%v", err)
	}
	if _, err := env.adapter.BackfillSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID: tvID,
		Episodes:    []int{1, 99},
	}); err == nil || !errorIs(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("超出总集数回填应返回 ErrSubscribeBadRequest，实际=%v", err)
	}
	if _, err := env.adapter.BackfillSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID: 888888,
		Episodes:    []int{1},
	}); err == nil || !errorIs(err, pluginhost.ErrSubscribeNotFound) {
		t.Fatalf("不存在订阅回填应返回 ErrSubscribeNotFound，实际=%v", err)
	}

	// 2. 受控回填第 1、2 集（未标记洗版达标）
	bf1, err := env.adapter.BackfillSubscribeEpisodes(env.ctx, "SubAssist", pluginsdk.BackfillSubscribeEpisodesRequest{
		SubscribeID: tvID,
		Episodes:    []int{2, 1, 1},
	})
	if err != nil || bf1 == nil || !bf1.Success || bf1.Subscribe == nil {
		t.Fatalf("受控回填 [1,2] 失败: res=%+v err=%v", bf1, err)
	}
	if !reflect.DeepEqual(bf1.Subscribe.CompletedEpisodes, []int{1, 2}) || bf1.Subscribe.LackEpisode == nil || *bf1.Subscribe.LackEpisode != 1 {
		t.Fatalf("回填后进度不正确: completed=%v lack=%v", bf1.Subscribe.CompletedEpisodes, bf1.Subscribe.LackEpisode)
	}
	if bf1.Subscribe.BestVersionSatisfied || len(bf1.Subscribe.BestVersionSatisfiedEpisodes) != 0 {
		t.Fatalf("未标记洗版达标时 best_version_satisfied 应为 false: %+v", bf1.Subscribe)
	}

	// 3. 媒体库入库第 3 集后触发 RefreshSubscribeProgress
	env.libChecker.byTMDB[224372] = chain.LibraryPresence{
		LiveQueried:    true,
		SeasonEpisodes: map[int][]int{1: {1, 2, 3}},
	}
	refRes, err := env.adapter.RefreshSubscribeProgress(env.ctx, "SubAssist", pluginsdk.RefreshSubscribeProgressRequest{
		SubscribeID: tvID,
	})
	if err != nil || refRes == nil || refRes.Subscribe == nil {
		t.Fatalf("RefreshSubscribeProgress 失败: res=%+v err=%v", refRes, err)
	}
	if !reflect.DeepEqual(refRes.Subscribe.CompletedEpisodes, []int{1, 2, 3}) || *refRes.Subscribe.LackEpisode != 0 {
		t.Fatalf("刷新进度后应全部集齐: completed=%v lack=%v", refRes.Subscribe.CompletedEpisodes, *refRes.Subscribe.LackEpisode)
	}
	if refRes.Subscribe.BestVersionSatisfied {
		t.Fatalf("尚未洗版达标时 best_version_satisfied 必须为 false")
	}

	// 4. 分集标记洗版达标（第 1、2 集）-> 由宿主通过 EncodePriority(2, 0, 70) = 4570 写入顶档，整部仍未全达标
	mark12, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: tvID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		Episodes:    []int{1, 2},
	})
	if err != nil || mark12 == nil || mark12.Subscribe == nil {
		t.Fatalf("分集 mark_satisfied [1,2] 失败: res=%+v err=%v", mark12, err)
	}
	if mark12.Subscribe.BestVersionSatisfied {
		t.Fatalf("第 3 集未达标时整部 best_version_satisfied 应为 false")
	}
	if !reflect.DeepEqual(mark12.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 2}) {
		t.Fatalf("分集达标列表应为 [1,2]，实际=%v", mark12.Subscribe.BestVersionSatisfiedEpisodes)
	}
	rawTV, _ := env.subRepo.GetSubscribe(env.ctx, tvID)
	wantTop := domain.EncodePriority(2, 0, 70)
	if rawTV.EpisodePriority["1"] != wantTop || rawTV.EpisodePriority["2"] != wantTop {
		t.Fatalf("宿主应使用 EncodePriority(2,0,70)=%d 写入分集优先级，实际=%v", wantTop, rawTV.EpisodePriority)
	}
	if rawTV.Username != "admin" {
		t.Fatalf("受控 mutation 绝不得篡改 username: got=%q", rawTV.Username)
	}

	// 验证宿主 ShouldUpgrade 对已标记达标的第 1 集绝不再触发洗版
	candTop := domain.FilterDecision{Passed: true, TierCount: 2, TierIndex: 0, L3Score: 70, EncodedPriority: wantTop}
	if domain.ShouldUpgradeWithTierCount(candTop, rawTV.EpisodePriority["1"], 2, 10) {
		t.Fatalf("已达宿主顶档编码的集不应再触发 ShouldUpgrade")
	}

	// 5. 标记第 3 集达标 -> 整部 3/3 集均达标，best_version_satisfied == true（同步验证 REST GET 与 ListSubscribes 一致）
	mark3, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: tvID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		Episodes:    []int{3},
	})
	if err != nil || !mark3.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(mark3.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 2, 3}) {
		t.Fatalf("全部 3 集达标后 best_version_satisfied 应为 true: res=%+v err=%v", mark3, err)
	}
	getCode, getBody := env.doJSON(t, http.MethodGet, "/api/v1/subscribe/"+strconv.FormatInt(tvID, 10), env.adminToken, nil)
	if getCode != http.StatusOK {
		t.Fatalf("GET subscribe 失败: %d %s", getCode, string(getBody))
	}
	var gotSub chain.SubscribeRecord
	_ = json.Unmarshal(getBody, &gotSub)
	if !gotSub.BestVersionSatisfied || !reflect.DeepEqual(gotSub.BestVersionSatisfiedEpisodes, []int{1, 2, 3}) {
		t.Fatalf("REST GET 应暴露一致的只读 best_version_satisfied 契约: sat=%v eps=%v", gotSub.BestVersionSatisfied, gotSub.BestVersionSatisfiedEpisodes)
	}
	listItems, err := env.adapter.ListSubscribes(env.ctx, "")
	if err != nil || len(listItems) != 1 || !listItems[0].BestVersionSatisfied {
		t.Fatalf("plugin ListSubscribes 应暴露 best_version_satisfied=true: items=%+v err=%v", listItems, err)
	}

	// 6. 回滚第 2 集优先级 -> 第 2 集清零，整部 best_version_satisfied 恢复 false，仅 [1,3] 保持达标
	rb2, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: tvID,
		Action:      pluginsdk.SubscribeBestVersionActionRollback,
		Episodes:    []int{2},
	})
	if err != nil || rb2 == nil || rb2.Subscribe == nil {
		t.Fatalf("分集 rollback [2] 失败: res=%+v err=%v", rb2, err)
	}
	if rb2.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(rb2.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 3}) {
		t.Fatalf("回滚第 2 集后应仅 [1,3] 达标且整部为 false: sat=%v eps=%v", rb2.Subscribe.BestVersionSatisfied, rb2.Subscribe.BestVersionSatisfiedEpisodes)
	}
	rawTVAfterRB, _ := env.subRepo.GetSubscribe(env.ctx, tvID)
	if rawTVAfterRB.EpisodePriority["2"] != 0 || rawTVAfterRB.CurrentPriority != 0 {
		t.Fatalf("回滚后第 2 集优先级与 CurrentPriority 必须清零: epPri=%v cur=%d", rawTVAfterRB.EpisodePriority, rawTVAfterRB.CurrentPriority)
	}

	// 7. 整部标记达标并开启 ArchiveIfComplete -> 宿主自动归档至 subscribehistory
	archRes, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID:       tvID,
		Action:            pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		ArchiveIfComplete: true,
	})
	if err != nil || archRes == nil || !archRes.Archived || !archRes.Subscribe.BestVersionSatisfied {
		t.Fatalf("整部 mark_satisfied + ArchiveIfComplete 应归档成功: res=%+v err=%v", archRes, err)
	}
	if left, _ := env.subRepo.GetSubscribe(env.ctx, tvID); left != nil {
		t.Fatalf("归档后活跃订阅应已清理，实际仍存在: %+v", left)
	}
	hist, err := env.adapter.ListSubscribeHistory(env.ctx, 10)
	if err != nil || len(hist) != 1 || hist[0].TMDBID != 224372 {
		t.Fatalf("归档后应写入 subscribehistory: hist=%+v err=%v", hist, err)
	}

	// 8. 电影订阅：开启洗版 -> 标记达标 -> 回滚；未开启洗版 -> mark_satisfied 返回 400
	movieID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:         "奥本海默",
		Year:         "2023",
		Type:         domain.MediaTypeMovie,
		TMDBID:       872585,
		BestVersion:  true,
		FilterGroups: []string{"default"},
		Username:     "admin",
		State:        chain.SubscribeStateHold,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe Movie failed: %v", err)
	}
	mvMark, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: movieID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
	})
	if err != nil || !mvMark.Subscribe.BestVersionSatisfied || *mvMark.Subscribe.LackEpisode != 0 {
		t.Fatalf("电影 mark_satisfied 失败: res=%+v err=%v", mvMark, err)
	}
	mvRB, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: movieID,
		Action:      pluginsdk.SubscribeBestVersionActionRollback,
	})
	if err != nil || mvRB.Subscribe.BestVersionSatisfied || mvRB.Subscribe.State != chain.SubscribeStateRunning {
		t.Fatalf("电影 rollback 应清零达标并从 Hold 恢复 Running: res=%+v err=%v", mvRB, err)
	}

	nonBestID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:        "普通追更电影",
		Year:        "2024",
		Type:        domain.MediaTypeMovie,
		TMDBID:      991122,
		BestVersion: false,
		Username:    "admin",
		State:       chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe non-best movie failed: %v", err)
	}
	if _, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: nonBestID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
	}); err == nil || !errorIs(err, pluginhost.ErrSubscribeBadRequest) {
		t.Fatalf("未开启洗版的订阅调用 mark_satisfied 应返回 ErrSubscribeBadRequest，实际=%v", err)
	}
}

func TestIssue392MultiVersionBestVersionIsolationAndHoldModeRollback(t *testing.T) {
	env := newIssue392TestEnv(t)

	// 场景 A：双版本 v1/v2 显式达标与回滚严格按 version_id 隔离（无过滤规则组回退路径同样零串味）
	noFilterChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:   env.subRepo,
		Filter: nil,
	})
	noFilterAdapter := &pluginSubscribeAdapter{
		db:    env.db,
		chain: noFilterChain,
		repo:  env.subRepo,
	}

	mvSubID, err := noFilterChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:         "双版本隔离剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       392001,
		Season:       1,
		TotalEpisode: 2,
		BestVersion:  true,
		VersionMode:  "all",
		VersionRules: []chain.VersionRule{
			{VersionID: "v1", Name: "4K DoVi", BestVersion: true},
			{VersionID: "v2", Name: "1080p SDR", BestVersion: true},
		},
		Username: "admin",
		State:    chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe multi-version failed: %v", err)
	}

	// 1) 仅对 v1 标记第 1 集达标：绝不写订阅级全局键，且不得污染 v2 导致 all 模式误判第 1 集达标
	resV1E1, err := noFilterAdapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: mvSubID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		VersionID:   "v1",
		Episodes:    []int{1},
	})
	if err != nil || resV1E1 == nil || resV1E1.Subscribe == nil {
		t.Fatalf("mark_satisfied(v1, [1]) 失败: res=%+v err=%v", resV1E1, err)
	}
	if resV1E1.Subscribe.BestVersionSatisfied || len(resV1E1.Subscribe.BestVersionSatisfiedEpisodes) != 0 {
		t.Fatalf("仅 v1 标记第 1 集时，all 模式下 v2 未达标，不应误判达标: sat=%v eps=%v",
			resV1E1.Subscribe.BestVersionSatisfied, resV1E1.Subscribe.BestVersionSatisfiedEpisodes)
	}
	rawMV, _ := env.subRepo.GetSubscribe(env.ctx, mvSubID)
	if rawMV.Note["best_version_satisfied_episodes"] != nil {
		t.Fatalf("多版本按 version_id 标记不得写入订阅级全局 best_version_satisfied_episodes: note=%+v", rawMV.Note)
	}
	if rawMV.VersionProgress["v1"].EpisodePriority["1"] <= 0 {
		t.Fatalf("v1 第 1 集应写入顶档优先级: %+v", rawMV.VersionProgress["v1"])
	}
	if len(rawMV.VersionProgress["v2"].EpisodePriority) != 0 {
		t.Fatalf("v2 优先级不应被 v1 污染: %+v", rawMV.VersionProgress["v2"])
	}

	// 2) 对 v2 也标记第 1 集达标：all 模式下第 1 集才进入 best_version_satisfied_episodes=[1]
	resV2E1, err := noFilterAdapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: mvSubID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		VersionID:   "v2",
		Episodes:    []int{1},
	})
	if err != nil || !reflect.DeepEqual(resV2E1.Subscribe.BestVersionSatisfiedEpisodes, []int{1}) {
		t.Fatalf("v1 与 v2 第 1 集均达标后应返回 [1]: res=%+v err=%v", resV2E1, err)
	}

	// 3) 仅回滚 v1 第 1 集：v1 清零，v2 第 1 集的优先级与显式达标标记必须完好无损
	rbV1E1, err := noFilterAdapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: mvSubID,
		Action:      pluginsdk.SubscribeBestVersionActionRollback,
		VersionID:   "v1",
		Episodes:    []int{1},
	})
	if err != nil || len(rbV1E1.Subscribe.BestVersionSatisfiedEpisodes) != 0 {
		t.Fatalf("rollback(v1, [1]) 后 all 模式应无达标集: res=%+v err=%v", rbV1E1, err)
	}
	rawAfterV1RB, _ := env.subRepo.GetSubscribe(env.ctx, mvSubID)
	if rawAfterV1RB.VersionProgress["v1"].EpisodePriority["1"] != 0 {
		t.Fatalf("v1 第 1 集优先级应已清零: %+v", rawAfterV1RB.VersionProgress["v1"])
	}
	if rawAfterV1RB.VersionProgress["v2"].EpisodePriority["1"] <= 0 {
		t.Fatalf("rollback(v1, [1]) 不得误伤 v2 优先级: %+v", rawAfterV1RB.VersionProgress["v2"])
	}
	byVerAfterV1RB, _ := rawAfterV1RB.Note["best_version_satisfied_episodes_by_version"].(map[string]any)
	if _, hasV1 := byVerAfterV1RB["v1"]; hasV1 {
		t.Fatalf("rollback(v1, [1]) 后 v1 显式标记应已清空: %+v", byVerAfterV1RB)
	}
	if _, hasV2 := byVerAfterV1RB["v2"]; !hasV2 {
		t.Fatalf("rollback(v1, [1]) 不得误删 v2 显式标记: %+v", byVerAfterV1RB)
	}

	// 4) 双版本补齐 [1,2] 后，仅对 v1 执行整版本 rollback(v1, nil)：v1 彻底清理且 v2 完好无损
	_, err = noFilterAdapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: mvSubID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		VersionID:   "v1",
		Episodes:    []int{1, 2},
	})
	if err != nil {
		t.Fatalf("mark_satisfied(v1, [1,2]) failed: %v", err)
	}
	_, err = noFilterAdapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: mvSubID,
		Action:      pluginsdk.SubscribeBestVersionActionMarkSatisfied,
		VersionID:   "v2",
		Episodes:    []int{1, 2},
	})
	if err != nil {
		t.Fatalf("mark_satisfied(v2, [1,2]) failed: %v", err)
	}
	rbV1All, err := noFilterAdapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: mvSubID,
		Action:      pluginsdk.SubscribeBestVersionActionRollback,
		VersionID:   "v1",
	})
	if err != nil || rbV1All.Subscribe.BestVersionSatisfied || len(rbV1All.Subscribe.BestVersionSatisfiedEpisodes) != 0 {
		t.Fatalf("rollback(v1, nil) 后 all 模式应为未达标: res=%+v err=%v", rbV1All, err)
	}
	rawAfterV1All, _ := env.subRepo.GetSubscribe(env.ctx, mvSubID)
	if len(rawAfterV1All.VersionProgress["v1"].EpisodePriority) != 0 {
		t.Fatalf("rollback(v1, nil) 后 v1 优先级应清空: %+v", rawAfterV1All.VersionProgress["v1"])
	}
	if rawAfterV1All.VersionProgress["v2"].EpisodePriority["1"] <= 0 || rawAfterV1All.VersionProgress["v2"].EpisodePriority["2"] <= 0 {
		t.Fatalf("rollback(v1, nil) 不得误伤 v2 优先级: %+v", rawAfterV1All.VersionProgress["v2"])
	}
	byVerAfterV1All, _ := rawAfterV1All.Note["best_version_satisfied_episodes_by_version"].(map[string]any)
	if _, hasV1 := byVerAfterV1All["v1"]; hasV1 {
		t.Fatalf("rollback(v1, nil) 后 v1 显式标记应被清理: %+v", byVerAfterV1All)
	}
	if _, hasV2 := byVerAfterV1All["v2"]; !hasV2 {
		t.Fatalf("rollback(v1, nil) 不得误删 v2 显式标记: %+v", byVerAfterV1All)
	}

	// 场景 B：HoldMode=true 回滚通过 rebaseAndSaveStateOnlyLocked -> rebaseAndSaveWithSnapshotLocked 安全落盘，
	// 清除 HoldMode 的同时完整保留历史 DecisionSummary.Rounds 与全部用户/元数据字段
	holdSubID, err := env.subChain.AddSubscribe(env.ctx, &chain.SubscribeRecord{
		Name:         "星际穿越",
		Year:         "2014",
		Type:         domain.MediaTypeMovie,
		TMDBID:       157336,
		Poster:       "/interstellar-poster.jpg",
		Backdrop:     "/interstellar-bg.jpg",
		Quality:      "Blu-?Ray",
		SavePath:     "/media/movies",
		UserNote:     "保留用户自定义备注",
		BestVersion:  true,
		FilterGroups: []string{"default"},
		Username:     "admin",
		State:        chain.SubscribeStateHold,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe hold movie failed: %v", err)
	}
	fullHold, err := env.subRepo.GetSubscribe(env.ctx, holdSubID)
	if err != nil || fullHold == nil {
		t.Fatalf("GetSubscribe hold movie failed: %v", err)
	}
	fullHold.State = chain.SubscribeStateHold
	fullHold.CompletedEpisodes = []int{0}
	fullHold.LackEpisode = 0
	fullHold.CurrentPriority = domain.EncodePriority(2, 0, 70)
	fullHold.EpisodePriority = map[string]int{"0": domain.EncodePriority(2, 0, 70)}
	fullHold.DecisionSummary = &chain.SubscribeDecisionHistory{
		HoldMode: true,
		Rounds: []chain.DecisionRoundSummary{
			{
				RoundID:       "round-keep-1",
				Trigger:       "schedule",
				TotalFound:    5,
				SelectedCount: 1,
				Candidates: []chain.CandidateDecisionRecord{
					{CandidateID: "cand-1", Title: "Interstellar.2014.2160p.REMUX", Outcome: "selected"},
				},
			},
		},
	}
	if err := env.subRepo.SaveSubscribe(env.ctx, fullHold); err != nil {
		t.Fatalf("SaveSubscribe hold fixture failed: %v", err)
	}

	holdRB, err := env.adapter.MutateSubscribeBestVersion(env.ctx, "SubAssist", pluginsdk.MutateSubscribeBestVersionRequest{
		SubscribeID: holdSubID,
		Action:      pluginsdk.SubscribeBestVersionActionRollback,
	})
	if err != nil || holdRB == nil || holdRB.Subscribe == nil {
		t.Fatalf("HoldMode rollback 失败: res=%+v err=%v", holdRB, err)
	}
	if holdRB.Subscribe.State != chain.SubscribeStateRunning || holdRB.Subscribe.BestVersionSatisfied {
		t.Fatalf("HoldMode rollback 后应转为 R 且 best_version_satisfied=false: %+v", holdRB.Subscribe)
	}

	persistedHold, err := env.subRepo.GetSubscribe(env.ctx, holdSubID)
	if err != nil || persistedHold == nil {
		t.Fatalf("重新读取 HoldMode rollback 后订阅失败: %v", err)
	}
	if persistedHold.State != chain.SubscribeStateRunning {
		t.Fatalf("落库状态应为 R，实际=%s", persistedHold.State)
	}
	if persistedHold.DecisionSummary == nil || persistedHold.DecisionSummary.HoldMode {
		t.Fatalf("落库后 DecisionSummary.HoldMode 应清为 false 且保留对象: %+v", persistedHold.DecisionSummary)
	}
	if len(persistedHold.DecisionSummary.Rounds) != 1 || persistedHold.DecisionSummary.Rounds[0].RoundID != "round-keep-1" ||
		len(persistedHold.DecisionSummary.Rounds[0].Candidates) != 1 {
		t.Fatalf("HoldMode 回滚必须完整保留历史 DecisionSummary.Rounds 与候选明细: %+v", persistedHold.DecisionSummary)
	}
	if persistedHold.Name != "星际穿越" || persistedHold.UserNote != "保留用户自定义备注" ||
		persistedHold.Quality != "Blu-?Ray" || persistedHold.SavePath != "/media/movies" ||
		persistedHold.Poster != "/interstellar-poster.jpg" || persistedHold.Backdrop != "/interstellar-bg.jpg" ||
		persistedHold.Username != "admin" {
		t.Fatalf("HoldMode 回滚不得丢失任何用户或元数据字段: %+v", persistedHold)
	}
}

func errorIs(err, target error) bool {
	if err == nil {
		return false
	}
	type unwrapper interface{ Unwrap() error }
	for cur := err; cur != nil; {
		if cur == target {
			return true
		}
		u, ok := cur.(unwrapper)
		if !ok {
			return false
		}
		cur = u.Unwrap()
	}
	return false
}
