package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

type stubRuleBackend struct {
	lastSection string
	lastUpdate  FilterRulesUpdateRequest
	lastTest    FilterRuleTestRequest
	lastWords   RecognitionWordsUpdateRequest
	lastCat     CategoryRulesUpdateRequest
}

func (s *stubRuleBackend) GetFilterRules(_ context.Context, section string) (*FilterRulesSnapshot, error) {
	s.lastSection = section
	return &FilterRulesSnapshot{Section: section}, nil
}
func (s *stubRuleBackend) UpdateFilterRules(_ context.Context, _ string, req FilterRulesUpdateRequest) (*FilterRulesUpdateResult, error) {
	s.lastUpdate = req
	return &FilterRulesUpdateResult{Success: true, DryRun: req.DryRun, Target: req.Target, Action: req.Action, Message: "ok"}, nil
}
func (s *stubRuleBackend) TestFilterRules(_ context.Context, req FilterRuleTestRequest) (map[string]any, error) {
	s.lastTest = req
	return map[string]any{"mode": req.Mode, "matched": true}, nil
}
func (s *stubRuleBackend) GetRecognitionWords(_ context.Context, section string) (*RecognitionWordsSnapshot, error) {
	s.lastSection = section
	return &RecognitionWordsSnapshot{Section: section}, nil
}
func (s *stubRuleBackend) UpdateRecognitionWords(_ context.Context, _ string, req RecognitionWordsUpdateRequest) (*RecognitionWordsUpdateResult, error) {
	s.lastWords = req
	return &RecognitionWordsUpdateResult{Success: true, DryRun: req.DryRun, Target: req.Target, Mode: req.Mode, Message: "ok"}, nil
}
func (s *stubRuleBackend) GetCategoryRules(_ context.Context, includeDirs bool) (*CategoryRulesSnapshot, error) {
	snap := &CategoryRulesSnapshot{Source: "db", YAML: "movie: {}\ntv: {}\n", Config: map[string]any{}}
	if includeDirs {
		snap.Directories = []map[string]any{{"name": "Movies"}}
	}
	return snap, nil
}
func (s *stubRuleBackend) UpdateCategoryRules(_ context.Context, _ string, req CategoryRulesUpdateRequest) (*CategoryRulesUpdateResult, error) {
	s.lastCat = req
	return &CategoryRulesUpdateResult{Success: true, DryRun: req.DryRun, Target: req.Target, Action: req.Action, Message: "ok"}, nil
}

func TestMCPRuleTools_PermissionsAndValidation(t *testing.T) {
	env := newTestEnv(t)
	stub := &stubRuleBackend{}
	env.server.backend.Rules = stub

	// 1. 普通非管理员禁止调用任何规则读/写/测工具（返回 403/-32003）
	for _, toolName := range []string{
		"filter_rules_get", "filter_rules_update", "filter_rules_test",
		"recognition_words_get", "recognition_words_update",
		"category_rules_get", "category_rules_update",
	} {
		rr := doRPC(t, env.server, "X-API-KEY", env.userKey, "", map[string]any{
			"jsonrpc": "2.0", "id": 100, "method": "tools/call",
			"params": map[string]any{"name": toolName, "arguments": map[string]any{}},
		}, "")
		if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "-32003") {
			t.Fatalf("非管理员调用 %s 应被拦截 403/-32003，实际 code=%d body=%s", toolName, rr.Code, rr.Body.String())
		}
	}

	// 2. 仅持 read scope 的管理员密钥：允许 *_get / filter_rules_test，禁止 *_update
	roID, roPrefix, roPlain, roHash, err := GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	env.keyStore.Put(&PersonalKeyAuthRecord{
		KeyID:         roID,
		KeyHash:       roHash,
		KeyPrefix:     roPrefix,
		Name:          "admin-readonly",
		Scopes:        []string{ScopeRead},
		UserID:        1,
		Username:      "admin",
		UserActive:    true,
		UserSuperuser: true,
	})
	rrReadOK := doRPC(t, env.server, "X-API-KEY", roPlain, "", map[string]any{
		"jsonrpc": "2.0", "id": 101, "method": "tools/call",
		"params": map[string]any{"name": "filter_rules_get", "arguments": map[string]any{"section": "profiles"}},
	}, "")
	if rrReadOK.Code != http.StatusOK || stub.lastSection != "profiles" {
		t.Fatalf("只读管理员调用 filter_rules_get 应成功，code=%d body=%s", rrReadOK.Code, rrReadOK.Body.String())
	}
	for _, writeTool := range []string{"filter_rules_update", "recognition_words_update", "category_rules_update"} {
		rrDeny := doRPC(t, env.server, "X-API-KEY", roPlain, "", map[string]any{
			"jsonrpc": "2.0", "id": 102, "method": "tools/call",
			"params": map[string]any{"name": writeTool, "arguments": map[string]any{}},
		}, "")
		if rrDeny.Code != http.StatusForbidden {
			t.Fatalf("仅 read scope 管理员调用 %s 应被拒 403，实际 code=%d body=%s", writeTool, rrDeny.Code, rrDeny.Body.String())
		}
	}

	// 3. 入参校验：非法枚举、缺失必填项、非法数值范围均返回 400/-32602
	badCases := []struct {
		name string
		args map[string]any
	}{
		{"filter_rules_get", map[string]any{"section": "unknown"}},
		{"filter_rules_update", map[string]any{"target": "invalid"}},
		{"filter_rules_update", map[string]any{"target": "profiles", "action": "delete"}},
		{"filter_rules_update", map[string]any{"target": "scene_bindings", "scene_bindings": map[string]any{"bad_scene": []string{"x"}}}},
		{"filter_rules_test", map[string]any{"mode": "single"}},
		{"filter_rules_test", map[string]any{"mode": "single", "title": "A", "free_percent": 150}},
		{"filter_rules_test", map[string]any{"mode": "pk", "candidates": []any{}}},
		{"recognition_words_update", map[string]any{"target": "rename_formats"}},
		{"recognition_words_update", map[string]any{"target": "custom_identifiers", "mode": "bad_mode", "items": []string{"a"}}},
		{"category_rules_update", map[string]any{"target": "category"}},
		{"category_rules_update", map[string]any{"target": "directories", "action": "delete"}},
	}
	for idx, tc := range badCases {
		rr := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
			"jsonrpc": "2.0", "id": 200 + idx, "method": "tools/call",
			"params": map[string]any{"name": tc.name, "arguments": tc.args},
		}, "")
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "-32602") {
			t.Fatalf("用例 %d (%s) 应返回 400/-32602，实际 code=%d body=%s", idx, tc.name, rr.Code, rr.Body.String())
		}
	}
}
