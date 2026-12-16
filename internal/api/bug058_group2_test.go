package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBug058Group2_SubscribeValidationProgressAndRBAC(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	// BUG-062: 多版本重复 version_id 返回 400
	resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
		"name": "重复版本测试",
		"type": "电视剧",
		"version_rules": []map[string]any{
			{"version_id": "dup", "name": "a"},
			{"version_id": "dup", "name": "b"},
		},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-062: 重复 version_id 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-063: 非法 version_mode 返回 400
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
		"name":         "非法模式测试",
		"type":         "电视剧",
		"version_mode": "bogus",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-063: 非法 version_mode 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-064: 非法 include_variant_types 返回 400
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
		"name":                  "非法变体测试",
		"type":                  "电视剧",
		"include_variants":      true,
		"include_variant_types": []string{"bogus"},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-064: 非法 include_variant_types 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-121: 非法 include / exclude 及版本规则正则返回 400
	badRegexPayloads := []map[string]any{
		{"name": "坏正则1", "type": "电影", "include": "["},
		{"name": "坏正则2", "type": "电影", "exclude": "("},
		{
			"name": "坏正则3",
			"type": "电影",
			"version_rules": []map[string]any{
				{"version_id": "v1", "include": "["},
			},
		},
	}
	for i, pl := range badRegexPayloads {
		resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, pl)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-121[%d]: 非法正则应返回 400，实际=%d body=%s", i, resp.StatusCode, string(body))
		}
	}

	// BUG-122: 非法 episode_offset 返回 400
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
		"name":           "坏偏移公式",
		"type":           "电视剧",
		"episode_offset": "EP**NOPE",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-122: 非法 episode_offset 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-123: 顶层及版本规则负 upgrade_min_delta 返回 400
	for _, pl := range []map[string]any{
		{"name": "负阈值1", "type": "电影", "upgrade_min_delta": -7},
		{"name": "负阈值2", "type": "电影", "version_rules": []map[string]any{{"version_id": "v1", "upgrade_min_delta": -9}}},
	} {
		resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, pl)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-123: 负 upgrade_min_delta 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
		}
	}

	// BUG-124: 超大数字年份 1e100 返回 400
	resp, body = doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, "application/json",
		[]byte(`{"name":"超大年份","type":"电影","year":1e100}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-124: year=1e100 应返回 400，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// 创建一条合法剧集订阅，验证 BUG-082 / BUG-083 / BUG-120 / BUG-155
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
		"name":                  "正常订阅测试",
		"type":                  "电视剧",
		"year":                  2025,
		"season":                1,
		"version_mode":          "any",
		"include_variants":      true,
		"include_variant_types": []string{"Plus", "Special"},
		"episode_offset":        "EP-12",
		"version_rules": []map[string]any{
			{"version_id": "v-2", "name": "显式v2"},
			{"name": "自动避让"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("创建合法订阅失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	var addOut struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &addOut); err != nil || !addOut.Success || addOut.Data.ID <= 0 {
		t.Fatalf("解析新增订阅响应失败: err=%v body=%s", err, string(body))
	}
	subID := addOut.Data.ID
	subIDStr := strconv.FormatInt(subID, 10)

	// BUG-082: PUT note 更新 hold_for_best_version / backfill_on_first_download / upgrade_min_delta 必须落库生效
	resp, body = doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/subscribe/"+subIDStr, env.token, map[string]any{
		"note": map[string]any{
			"hold_for_best_version":      true,
			"backfill_on_first_download": true,
			"upgrade_min_delta":          25,
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-082: PUT note 兼容字段失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/"+subIDStr, env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-082: GET 订阅失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	var gotSub chain.SubscribeRecord
	if err := json.Unmarshal(body, &gotSub); err != nil {
		t.Fatalf("BUG-082: 解析订阅失败: %v", err)
	}
	if !gotSub.HoldForBestVersion || !gotSub.BackfillOnFirstDL || gotSub.UpgradeMinDelta != 25 {
		t.Fatalf("BUG-082: PUT note 兼容字段未生效: hold=%v backfill=%v delta=%d",
			gotSub.HoldForBestVersion, gotSub.BackfillOnFirstDL, gotSub.UpgradeMinDelta)
	}

	// BUG-083 & BUG-120: 预置 total_episode=0, lack_episode=5, state=S 后调用 clear-progress，lack_episode 必须归零且保留 state=S
	gotSub.TotalEpisode = 0
	gotSub.LackEpisode = 5
	gotSub.State = chain.SubscribeStatePaused
	if err := env.subRepo.SaveSubscribe(ctx, &gotSub); err != nil {
		t.Fatalf("预置订阅状态失败: %v", err)
	}
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe/"+subIDStr+"/clear-progress", env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear-progress 失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/"+subIDStr, env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET 订阅失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	var afterClear chain.SubscribeRecord
	if err := json.Unmarshal(body, &afterClear); err != nil {
		t.Fatalf("解析 clear-progress 后订阅失败: %v", err)
	}
	if afterClear.LackEpisode != 0 {
		t.Fatalf("BUG-083: total_episode=0 时 clear-progress 后 lack_episode 应为 0，实际=%d", afterClear.LackEpisode)
	}
	if afterClear.State != chain.SubscribeStatePaused {
		t.Fatalf("BUG-120: clear-progress 应保留暂停态 S，实际=%q", afterClear.State)
	}

	// BUG-155: 普通用户不能读取他人订阅列表或详情
	pwHash, err := auth.HashPassword("User@2026!")
	if err != nil {
		t.Fatalf("hash password failed: %v", err)
	}
	if _, err := env.db.CreateUser(ctx, &db.User{
		Name:           "normaluser",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}
	userTok := loginTestToken(t, env.ts.URL, "normaluser", "User@2026!")

	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe", userTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-155: 普通用户 GET /subscribe 失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	var userList []chain.SubscribeRecord
	if err := json.Unmarshal(body, &userList); err != nil {
		t.Fatalf("BUG-155: 解析列表失败: %v", err)
	}
	if len(userList) != 0 {
		t.Fatalf("BUG-155: 普通用户不应看到管理员订阅，实际返回 %d 条", len(userList))
	}

	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/"+subIDStr, userTok, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("BUG-155: 普通用户 GET 他人订阅详情应返回 403，实际=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/"+subIDStr+"/decisions", userTok, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("BUG-155: 普通用户 GET 他人订阅决策应返回 403，实际=%d body=%s", resp.StatusCode, string(body))
	}

	// BUG-207: subscribe/preset 保留特别季 0，并拒绝超界季号（101 / 999 / -1 / abc）
	resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/preset?title=BT4H&tmdbid=1&season=0", env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("BUG-207: preset season=0 失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	var presetOut struct {
		Success bool `json:"success"`
		Data    struct {
			Season int `json:"season"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &presetOut); err != nil || !presetOut.Success || presetOut.Data.Season != 0 {
		t.Fatalf("BUG-207: preset season=0 应保留 season=0，实际 body=%s", string(body))
	}
	for _, badSeason := range []string{"101", "999", "-1", "bogus"} {
		resp, body = doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/subscribe/preset?title=BT4H&tmdbid=1&season="+badSeason, env.token, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-207: preset season=%s 应返回 400，实际=%d body=%s", badSeason, resp.StatusCode, string(body))
		}
	}
}

func TestBug058Group2_FilterSettingsAndPKAPI(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()

	// BUG-085 / BUG-125 / BUG-130: CustomFilterRules 保存校验
	badCustomPayloads := []struct {
		name string
		body string
	}{
		{"empty_id", `[{"name":"x","include":"foo"}]`},
		{"dup_id", `[{"id":"r1","name":"a","include":"foo"},{"id":"r1","name":"b","include":"bar"}]`},
		{"bad_size_range", `[{"id":"r2","name":"badsize","size_range":"10-5"}]`},
		{"bad_seeders", `[{"id":"r3","name":"badseed","seeders":"bogus"}]`},
	}
	for _, tc := range badCustomPayloads {
		resp, body := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/CustomFilterRules", env.token, "application/json", []byte(tc.body))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("CustomFilterRules %s 应返回 400，实际=%d body=%s", tc.name, resp.StatusCode, string(body))
		}
	}

	// BUG-084 / BUG-165 / BUG-166: StructuredFilterProfiles 保存校验
	badProfilePayloads := []struct {
		name string
		body string
	}{
		{"missing_l3_rule_id", `[{"name":"p1","enabled":true,"l3_weights":[{"id":"w1","rule_id":"does-not-exist","weight":30}]}]`},
		{"unknown_l3_feature", `[{"name":"p2","enabled":true,"l3_weights":[{"id":"w1","feature":"bt4e_nonexistent_feature","weight":100}]}]`},
		{"neg_max_dl_factor", `[{"name":"p3","enabled":true,"l1":{"max_download_factor":-1}}]`},
	}
	for _, tc := range badProfilePayloads {
		resp, body := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/StructuredFilterProfiles", env.token, "application/json", []byte(tc.body))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("StructuredFilterProfiles %s 应返回 400，实际=%d body=%s", tc.name, resp.StatusCode, string(body))
		}
	}

	// BUG-132: POST /system/ruletest/pk 拒绝空标题、负体积、负做种（经由 EvaluatePK）
	badPKPayloads := []map[string]any{
		{"profile_name": "default", "candidates": []map[string]any{{"title": "", "seeders": 5}}},
		{"profile_name": "default", "candidates": []map[string]any{{"title": "Movie.2024.1080p", "size_bytes": -10, "seeders": 5}}},
		{"profile_name": "default", "candidates": []map[string]any{{"title": "Movie.2024.1080p", "size_bytes": 1024, "seeders": -1}}},
	}
	for i, pl := range badPKPayloads {
		resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/system/ruletest/pk", env.token, pl)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("BUG-132 PK[%d]: 非法候选应返回 400，实际=%d body=%s", i, resp.StatusCode, string(body))
		}
	}

	// 确认正常保存自定义规则与引用该规则的 L3 规则组均成功
	resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/CustomFilterRules", env.token, []domain.CustomFilterRule{
		{ID: "RULE_OK", Name: "有效规则", Include: `(?i)BluRay`, SizeRange: "1-50", Seeders: ">=2"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合法 CustomFilterRules 保存失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/StructuredFilterProfiles", env.token, []domain.StructuredFilterProfile{
		{
			Name:    "VALID_PROF",
			Enabled: true,
			L1:      domain.L1HardGates{MaxDownloadFactor: 0.5, IncludeRuleIDs: []string{"RULE_OK"}},
			L3Weights: []domain.L3WeightRule{
				{ID: "w_ok", RuleID: "RULE_OK", Weight: 20},
				{ID: "w_feat", Feature: "hdr", Weight: 10},
			},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合法 StructuredFilterProfiles 保存失败: status=%d body=%s", resp.StatusCode, string(body))
	}
}
