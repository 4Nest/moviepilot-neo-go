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
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func newBatch6BAPITestServer(t *testing.T, filterEng *filter.Engine) (string, string, func()) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3897,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "batch6b_secret_key_001",
		ResourceSecretKey:                "batch6b_res_key_001",
		APIToken:                         "batch6b_api_token_001",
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
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(32)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(api.Dependencies{
		Config:       cfgMgr,
		DB:           database,
		Logs:         logMgr,
		Cache:        cache.NewShardedLRU(64, 4),
		Bus:          bus,
		Auth:         authSvc,
		Recognizer:   metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:       filterEng,
		FilterEngine: filterEng,
	})
	ts := httptest.NewServer(srv.Handler())

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	resp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		t.Fatalf("login failed: err=%v tok=%+v", err, tok)
	}

	cleanup := func() {
		ts.Close()
		bus.Close()
		_ = logMgr.Close(context.Background())
		_ = database.Close()
	}
	return ts.URL, tok.AccessToken, cleanup
}

func doBatch6BJSON(t *testing.T, method, fullURL, jwt string, payload any) (*http.Response, []byte) {
	t.Helper()
	var bodyReader *bytes.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, fullURL, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

// TestBatch6B_CustomRuleDeleteGuardsL3FeatureRulePrefix 回归验证 H10-R23-01：
// 删除仅通过 L3Weights[].Feature = "rule:<id>"（大小写无关）引用的自定义规则时，
// 必须返回 409 Conflict，防止热重载后规则组 Fail-Closed 瘫痪。
func TestBatch6B_CustomRuleDeleteGuardsL3FeatureRulePrefix(t *testing.T) {
	ctx := context.Background()
	filterEng := filter.NewEngine(nil)
	baseURL, jwt, cleanup := newBatch6BAPITestServer(t, filterEng)
	defer cleanup()

	resp, body := doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/setting/CustomFilterRules", jwt, []domain.CustomFilterRule{
		{ID: "PENALTY_MTL", Name: "机翻扣分", Include: `(?i)机翻|MTL`},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存 CustomFilterRules 失败: status=%d body=%s", resp.StatusCode, string(body))
	}

	resp, body = doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/setting/StructuredFilterProfiles", jwt, []domain.StructuredFilterProfile{
		{
			Name:    "TestRulePrefixProf",
			Enabled: true,
			L3Weights: []domain.L3WeightRule{
				{ID: "w1", Label: "机翻扣分", Feature: "RULE:PENALTY_MTL", Weight: -25},
			},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存 StructuredFilterProfiles 失败: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 删除仍在 L3 Feature("RULE:PENALTY_MTL") 引用的规则必须被 409 拦截
	resp, body = doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/setting/CustomFilterRules", jwt, []domain.CustomFilterRule{})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("期望 409 Conflict 拦截删除被 L3 rule:<id> 引用的规则，实际 status=%d body=%s", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), "PENALTY_MTL") {
		t.Fatalf("409 响应应指明冲突规则 ID，实际 body=%s", string(body))
	}

	// 引擎仍健康可用，未因删除请求瘫痪
	decOK, err := filterEng.Evaluate(ctx, "TestRulePrefixProf", nil, &domain.TorrentInfo{
		Title:   "Movie.2025.2160p.WEB-DL.H265-GRP",
		Seeders: 10,
	})
	if err != nil || !decOK.Passed {
		t.Fatalf("拦截删除后规则组应保持正常评估，实际 err=%v dec=%+v", err, decOK)
	}

	// 解除引用后应允许正常删除
	resp, body = doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/setting/StructuredFilterProfiles", jwt, []domain.StructuredFilterProfile{
		{Name: "TestRulePrefixProf", Enabled: true},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("解除引用失败: status=%d body=%s", resp.StatusCode, string(body))
	}
	resp, body = doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/setting/CustomFilterRules", jwt, []domain.CustomFilterRule{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("解除引用后应允许删除自定义规则，实际 status=%d body=%s", resp.StatusCode, string(body))
	}
}

// TestBatch6B_RuleTestPKRejectsDisabledSavedProfileAndRespectsScene 回归验证 H10-R23-05 与 H10-R23-10：
// 1. POST /api/v1/system/ruletest/pk 拒绝已禁用（Enabled:false）的已保存 profile_name，返回 HTTP 400；
// 2. inline_profile 草稿仍可预览（HTTP 200）；
// 3. 透传 scene 参数并对齐场景前置门禁配置（search 无前置放行，subscribe 有前置拦截）。
func TestBatch6B_RuleTestPKRejectsDisabledSavedProfileAndRespectsScene(t *testing.T) {
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:        "全局门禁",
			Enabled:     true,
			IsPreFilter: true,
			L1:          domain.L1HardGates{BlockedSources: []string{"CAM"}},
		},
		{
			Name:    "DisabledRuleGroup",
			Enabled: false,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K WEB", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
			},
		},
		{
			Name:      "ActiveSearchGroup",
			Enabled:   true,
			MediaType: "电影",
			L2Tiers:   []domain.L2QualityTier{{Name: "All"}},
		},
	})
	filterEng.SetSceneRuleGroups("search", []string{"ActiveSearchGroup"})
	filterEng.SetSceneRuleGroups("subscribe", []string{"全局门禁", "ActiveSearchGroup"})

	baseURL, jwt, cleanup := newBatch6BAPITestServer(t, filterEng)
	defer cleanup()

	// H10-R23-05: 已禁用的已保存规则组必须返回 400（与单条 ruletest 一致）
	pkResp, pkBody := doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/ruletest/pk", jwt, map[string]any{
		"profile_name": "DisabledRuleGroup",
		"candidates": []map[string]any{
			{"title": "Dune.2024.2160p.WEB-DL.H265", "seeders": 10},
		},
	})
	if pkResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ruletest/pk 对已禁用已保存规则组必须返回 400，实际 status=%d body=%s", pkResp.StatusCode, string(pkBody))
	}

	// 内联草稿（Enabled:false）仍允许预览
	draftResp, draftBody := doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/ruletest/pk", jwt, map[string]any{
		"inline_profile": domain.StructuredFilterProfile{
			Name:    "DraftPreview",
			Enabled: false,
			L2Tiers: []domain.L2QualityTier{{Name: "All"}},
		},
		"candidates": []map[string]any{
			{"title": "Dune.2024.2160p.WEB-DL.H265", "seeders": 10},
		},
	})
	if draftResp.StatusCode != http.StatusOK {
		t.Fatalf("inline_profile 草稿预览应返回 200，实际 status=%d body=%s", draftResp.StatusCode, string(draftBody))
	}

	// H10-R23-10: 按 scene 参数严格遵循场景前置配置
	type pkResultBody struct {
		Success bool `json:"success"`
		Data    struct {
			Results []filter.RankedCandidate `json:"results"`
		} `json:"data"`
	}

	searchResp, searchBody := doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/ruletest/pk", jwt, map[string]any{
		"profile_name": "ActiveSearchGroup",
		"scene":        "search",
		"candidates": []map[string]any{
			{"title": "Dune.2024.1080p.CAM.x264", "seeders": 10},
		},
	})
	if searchResp.StatusCode != http.StatusOK {
		t.Fatalf("search 场景 PK 失败: status=%d body=%s", searchResp.StatusCode, string(searchBody))
	}
	var searchParsed pkResultBody
	if err := json.Unmarshal(searchBody, &searchParsed); err != nil {
		t.Fatal(err)
	}
	if len(searchParsed.Data.Results) != 1 || !searchParsed.Data.Results[0].Decision.Passed {
		t.Fatalf("search 场景未配置全局门禁时应放行 CAM，实际 body=%s", string(searchBody))
	}

	subResp, subBody := doBatch6BJSON(t, http.MethodPost, baseURL+"/api/v1/system/ruletest/pk", jwt, map[string]any{
		"profile_name": "ActiveSearchGroup",
		"scene":        "subscribe",
		"candidates": []map[string]any{
			{"title": "Dune.2024.1080p.CAM.x264", "seeders": 10},
		},
	})
	if subResp.StatusCode != http.StatusOK {
		t.Fatalf("subscribe 场景 PK 失败: status=%d body=%s", subResp.StatusCode, string(subBody))
	}
	var subParsed pkResultBody
	if err := json.Unmarshal(subBody, &subParsed); err != nil {
		t.Fatal(err)
	}
	if len(subParsed.Data.Results) != 1 || subParsed.Data.Results[0].Decision.Passed {
		t.Fatalf("subscribe 场景配置了全局门禁时应拦截 CAM，实际 body=%s", string(subBody))
	}
}
