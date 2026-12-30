package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func callMCPRuleTool(t *testing.T, srv http.Handler, token, toolName string, args map[string]any) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-KEY", token)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	var resp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	return rr.Code, resp
}

func extractStructured(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result in MCP response: %+v", resp)
	}
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("unexpected MCP tool isError=true: %+v", res)
	}
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("missing structuredContent in MCP response: %+v", res)
	}
	return sc
}

func TestMCP_RuleAndPolicyTools_E2E_HotReloadAndGuards(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "mcp-rules.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	defer database.Close()

	filterEng := filter.NewEngine(nil)
	lexEng := metainfo.NewEngine(metainfo.ParseOptions{})
	catMatcher, err := metainfo.NewCategoryMatcherFromConfig(metainfo.DefaultCategoryConfig(), metainfo.CategorySourceBuiltin)
	if err != nil {
		t.Fatalf("init category matcher: %v", err)
	}

	const apiToken = "mcp_rules_admin_secret_tok"
	deps := Dependencies{
		DB:              database,
		FilterEngine:    filterEng,
		Filter:          filterEng,
		LexEngine:       lexEng,
		Recognizer:      lexEng,
		CategoryMatcher: catMatcher,
	}
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return apiToken },
		Superuser:        "admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, NewMCPBackend(deps))

	// 1. CustomFilterRules upsert + StructuredFilterProfiles dry_run / upsert + SceneBindings + filter_rules_test
	code, resp := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_update", map[string]any{
		"target": "custom_rules",
		"action": "upsert",
		"custom_rule": map[string]any{
			"id":      "rule_zh_only",
			"name":    "仅中字",
			"include": "(?i)(中字|CHS|CHT|简体|繁體)",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("upsert custom_rule failed: code=%d resp=%+v", code, resp)
	}
	sc := extractStructured(t, resp)
	if sc["success"] != true {
		t.Fatalf("expected success=true, got %+v", sc)
	}

	profileObj := map[string]any{
		"name":        "MCP-4K-HDR",
		"description": "MCP 创建的 4K 规则组",
		"enabled":     true,
		"l1": map[string]any{
			"min_seeders":      2,
			"include_rule_ids": []string{"rule_zh_only"},
		},
		"l2_tiers": []map[string]any{
			{"name": "4K-REMUX", "resolutions": []string{"2160p"}, "sources": []string{"BluRay"}},
			{"name": "1080P-WEB", "resolutions": []string{"1080p"}},
		},
		"l3_weights": []map[string]any{
			{"label": "杜比视界", "feature": "dvp8", "weight": 30},
		},
		"upgrade_min_delta": 10,
	}

	// 1a. dry_run=true 不落盘
	code, resp = callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_update", map[string]any{
		"target":  "profiles",
		"action":  "upsert",
		"dry_run": true,
		"profile": profileObj,
	})
	if code != http.StatusOK {
		t.Fatalf("dry_run upsert profile failed: code=%d resp=%+v", code, resp)
	}
	if _, exists := filterEng.GetProfile("MCP-4K-HDR"); exists {
		t.Fatal("dry_run=true must not mutate FilterEngine")
	}

	// 1b. 正式写入并热重载 FilterEngine
	code, resp = callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_update", map[string]any{
		"target":  "profiles",
		"action":  "upsert",
		"profile": profileObj,
	})
	if code != http.StatusOK {
		t.Fatalf("upsert profile failed: code=%d resp=%+v", code, resp)
	}
	_ = extractStructured(t, resp)
	if _, exists := filterEng.GetProfile("MCP-4K-HDR"); !exists {
		t.Fatal("FilterEngine should be hot-reloaded with MCP-4K-HDR")
	}

	// 1c. 绑定场景规则组
	code, resp = callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_update", map[string]any{
		"target": "scene_bindings",
		"scene_bindings": map[string]any{
			"subscribe": []string{"MCP-4K-HDR"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("update scene_bindings failed: code=%d resp=%+v", code, resp)
	}
	_ = extractStructured(t, resp)

	// 1d. 反向引用保护：删除被规则组引用的 custom_rule 必须失败；删除被场景绑定的 profile 必须失败
	_, respRefRule := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_update", map[string]any{
		"target": "custom_rules",
		"action": "delete",
		"id":     "rule_zh_only",
	})
	if resMap, _ := respRefRule["result"].(map[string]any); resMap == nil || resMap["isError"] != true {
		t.Fatalf("expected custom_rule delete blocked by reference check, got %+v", respRefRule)
	}
	_, respRefProf := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_update", map[string]any{
		"target": "profiles",
		"action": "delete",
		"name":   "MCP-4K-HDR",
	})
	if resMap, _ := respRefProf["result"].(map[string]any); resMap == nil || resMap["isError"] != true {
		t.Fatalf("expected profile delete blocked by scene_bindings reference, got %+v", respRefProf)
	}

	// 1e. filter_rules_test: single / pk / diagnose 全验证
	code, respSingle := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_test", map[string]any{
		"mode":         "single",
		"profile_name": "MCP-4K-HDR",
		"title":        "Dune.2024.2160p.BluRay.x265.DV.CHS-FRDS",
		"seeders":      12,
	})
	if code != http.StatusOK {
		t.Fatalf("filter_rules_test single failed: code=%d resp=%+v", code, respSingle)
	}
	scSingle := extractStructured(t, respSingle)
	if scSingle["matched"] != true {
		t.Fatalf("expected 4K BluRay CHS seeders=12 matched, got %+v", scSingle)
	}
	code, respPK := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_test", map[string]any{
		"mode":         "pk",
		"profile_name": "MCP-4K-HDR",
		"candidates": []map[string]any{
			{"title": "Dune.2024.1080p.WEB-DL.CHS-GroupA", "seeders": 10},
			{"title": "Dune.2024.2160p.BluRay.x265.CHS-GroupB", "seeders": 8},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("filter_rules_test pk failed: code=%d resp=%+v", code, respPK)
	}
	scPK := extractStructured(t, respPK)
	if scPK["profile"] != "MCP-4K-HDR" {
		t.Fatalf("unexpected pk result: %+v", scPK)
	}
	code, respDiag := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_test", map[string]any{
		"mode": "diagnose",
	})
	if code != http.StatusOK {
		t.Fatalf("filter_rules_test diagnose failed: code=%d resp=%+v", code, respDiag)
	}
	_ = extractStructured(t, respDiag)

	// 1f. filter_rules_get 读回校验
	code, respGet := callMCPRuleTool(t, mcpSrv, apiToken, "filter_rules_get", map[string]any{"section": "all"})
	if code != http.StatusOK {
		t.Fatalf("filter_rules_get failed: code=%d resp=%+v", code, respGet)
	}
	scGet := extractStructured(t, respGet)
	if profs, _ := scGet["profiles"].([]any); len(profs) != 1 {
		t.Fatalf("expected 1 persisted profile, got %+v", scGet["profiles"])
	}

	// 2. recognition_words_update & get: 识别词 append/remove + 非法重命名模板拦截 + 合法重命名模板保存
	code, respWords := callMCPRuleTool(t, mcpSrv, apiToken, "recognition_words_update", map[string]any{
		"target": "custom_identifiers",
		"mode":   "append",
		"items":  []string{"【测试屏蔽】", "FOO => BAR"},
	})
	if code != http.StatusOK {
		t.Fatalf("append custom_identifiers failed: code=%d resp=%+v", code, respWords)
	}
	_ = extractStructured(t, respWords)
	code, respWordsGet := callMCPRuleTool(t, mcpSrv, apiToken, "recognition_words_get", map[string]any{"section": "custom_identifiers"})
	if code != http.StatusOK {
		t.Fatalf("get custom_identifiers failed: code=%d resp=%+v", code, respWordsGet)
	}
	scW := extractStructured(t, respWordsGet)
	if ids, _ := scW["custom_identifiers"].([]any); len(ids) != 2 {
		t.Fatalf("expected 2 custom_identifiers, got %+v", scW)
	}
	// 非法重命名模板必须校验失败
	codeBadTpl, _ := callMCPRuleTool(t, mcpSrv, apiToken, "recognition_words_update", map[string]any{
		"target":              "rename_formats",
		"movie_rename_format": "{{ title }/broken",
	})
	if codeBadTpl != http.StatusBadRequest {
		t.Fatalf("invalid movie_rename_format must return 400, got %d", codeBadTpl)
	}
	// 合法重命名模板保存成功
	codeOKTpl, respOKTpl := callMCPRuleTool(t, mcpSrv, apiToken, "recognition_words_update", map[string]any{
		"target":              "rename_formats",
		"movie_rename_format": "{{title}} ({{year}})/{{title}} ({{year}}){{fileExt}}",
	})
	if codeOKTpl != http.StatusOK {
		t.Fatalf("valid movie_rename_format failed: code=%d resp=%+v", codeOKTpl, respOKTpl)
	}
	_ = extractStructured(t, respOKTpl)

	// 3. category_rules_update & get: 二级分类编辑热重载 + Directories upsert 与监控存储校验
	code, respCat := callMCPRuleTool(t, mcpSrv, apiToken, "category_rules_update", map[string]any{
		"target": "category",
		"movie": []map[string]any{
			{"name": "华语电影", "conditions": map[string]string{"original_language": "zh,cn"}},
			{"name": "外语电影"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("update category failed: code=%d resp=%+v", code, respCat)
	}
	_ = extractStructured(t, respCat)
	// 验证 CategoryMatcher 已实时热重载
	if gotCat := catMatcher.Match(domain.MediaTypeMovie, map[string]any{"original_language": "zh"}); gotCat != "华语电影" {
		t.Fatalf("expected hot-reloaded category 华语电影, got %q", gotCat)
	}

	// Directories: 非法监控存储（u139 开目录监控）必须被 validateDirectoriesSetting 拦截
	codeBadDir, respBadDir := callMCPRuleTool(t, mcpSrv, apiToken, "category_rules_update", map[string]any{
		"target": "directories",
		"action": "upsert",
		"directory": map[string]any{
			"name":         "Bad139Monitor",
			"storage":      "u139",
			"monitor_type": "monitor",
			"enabled":      true,
		},
	})
	if codeBadDir != http.StatusBadRequest || !strings.Contains(mustJSONForTest(respBadDir), "不支持目录监控") {
		t.Fatalf("expected u139 monitor rejected with 400, code=%d resp=%+v", codeBadDir, respBadDir)
	}
	// 合法目录规则 upsert 成功，category_rules_get(include_directories=true) 可读回
	codeOKDir, respOKDir := callMCPRuleTool(t, mcpSrv, apiToken, "category_rules_update", map[string]any{
		"target": "directories",
		"action": "upsert",
		"directory": map[string]any{
			"name":          "LocalMovies",
			"storage":       "local",
			"download_path": "/downloads/movies",
			"library_path":  "/media/movies",
			"monitor_type":  "monitor",
			"enabled":       true,
		},
	})
	if codeOKDir != http.StatusOK {
		t.Fatalf("valid directory upsert failed: code=%d resp=%+v", codeOKDir, respOKDir)
	}
	_ = extractStructured(t, respOKDir)
	codeCatGet, respCatGet := callMCPRuleTool(t, mcpSrv, apiToken, "category_rules_get", map[string]any{
		"include_directories": true,
	})
	if codeCatGet != http.StatusOK {
		t.Fatalf("category_rules_get failed: code=%d resp=%+v", codeCatGet, respCatGet)
	}
	scCat := extractStructured(t, respCatGet)
	if dirs, _ := scCat["directories"].([]any); len(dirs) != 1 {
		t.Fatalf("expected 1 persisted directory rule, got %+v", scCat["directories"])
	}
}

func mustJSONForTest(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
