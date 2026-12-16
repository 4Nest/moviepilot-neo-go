package mcp

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGroup3_BUG076_PromptsRequireReadScope(t *testing.T) {
	env := newTestEnv(t)
	// 创建仅具备 download scope 的普通用户密钥
	dlKeyID, dlPrefix, dlPlain, dlHash, err := GeneratePersonalKey()
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	env.keyStore.Put(&PersonalKeyAuthRecord{
		KeyID:             dlKeyID,
		KeyHash:           dlHash,
		KeyPrefix:         dlPrefix,
		Name:              "download-only",
		Scopes:            []string{ScopeDownload},
		OwnerIdentity:     "uid:3:bob",
		UserID:            3,
		Username:          "bob",
		UserActive:        true,
		UserSuperuser:     false,
		UserOwnerIdentity: "uid:3:bob",
	})

	rrList := doRPC(t, env.server, "X-API-KEY", dlPlain, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "prompts/list",
	}, "")
	if rrList.Code != http.StatusForbidden {
		t.Fatalf("BUG-076: 仅 download 权限密钥调用 prompts/list 必须返回 403，实际 %d body=%s", rrList.Code, rrList.Body.String())
	}

	rrGet := doRPC(t, env.server, "X-API-KEY", dlPlain, "", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "prompts/get",
		"params": map[string]any{"name": "diagnose_subscribe", "arguments": map[string]any{"subscribe_id": "1"}},
	}, "")
	if rrGet.Code != http.StatusForbidden {
		t.Fatalf("BUG-076: 仅 download 权限密钥调用 prompts/get 必须返回 403，实际 %d body=%s", rrGet.Code, rrGet.Body.String())
	}

	reqREST := httptest.NewRequest(http.MethodGet, "/api/v1/mcp/prompts", nil)
	reqREST.Header.Set("X-API-KEY", dlPlain)
	rrREST := httptest.NewRecorder()
	env.server.ServeHTTP(rrREST, reqREST)
	if rrREST.Code != http.StatusForbidden {
		t.Fatalf("BUG-076: GET /prompts 缺少 read scope 必须返回 403，实际 %d", rrREST.Code)
	}
}

func TestGroup3_BUG090_FilteredEmptyScopesFailClosed(t *testing.T) {
	env := newTestEnv(t)
	// 普通用户密钥残留仅 admin scope（降权后被过滤为空）
	kID, kPref, kPlain, kHash, err := GeneratePersonalKey()
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	env.keyStore.Put(&PersonalKeyAuthRecord{
		KeyID:             kID,
		KeyHash:           kHash,
		KeyPrefix:         kPref,
		Name:              "demoted-admin-scope",
		Scopes:            []string{ScopeAdmin},
		OwnerIdentity:     "uid:4:demoted",
		UserID:            4,
		Username:          "demoted",
		UserActive:        true,
		UserSuperuser:     false,
		UserOwnerIdentity: "uid:4:demoted",
	})

	// 直接验证 Principal.EffectiveScopes fail-closed
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
	req.Header.Set("X-API-KEY", kPlain)
	p, aerr := env.server.auth.Authenticate(req)
	if aerr != nil {
		t.Fatalf("Authenticate 异常: %v", aerr)
	}
	if len(p.EffectiveScopes()) != 0 || p.HasScope(ScopeRead) || p.HasScope(ScopeAdmin) {
		t.Fatalf("BUG-090: 非法 scopes 过滤为空后必须为 0 权限，实际=%v", p.EffectiveScopes())
	}

	// 验证 tools/list 与 media.search 均 403 fail-closed
	rrList := doRPC(t, env.server, "X-API-KEY", kPlain, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	}, "")
	if rrList.Code != http.StatusForbidden {
		t.Fatalf("BUG-090: 0 权限密钥调用 tools/list 必须 403，实际 %d body=%s", rrList.Code, rrList.Body.String())
	}

	rrSearch := doRPC(t, env.server, "X-API-KEY", kPlain, "", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "media.search", "arguments": map[string]any{"title": "庆余年"}},
	}, "")
	if rrSearch.Code != http.StatusForbidden {
		t.Fatalf("BUG-090: 0 权限密钥调用 media.search 必须 403，实际 %d body=%s", rrSearch.Code, rrSearch.Body.String())
	}
}

func TestGroup3_BUG170_BUG171_InitializeAndStrictJSONRPC(t *testing.T) {
	env := newTestEnv(t)

	// BUG-170: initialize 缺少 protocolVersion 必须返回 JSON-RPC 错误
	rrNoVer := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"clientInfo": map[string]any{"name": "test"}},
	}, "")
	if rrNoVer.Code != http.StatusBadRequest || !strings.Contains(rrNoVer.Body.String(), "-32602") {
		t.Fatalf("BUG-170: 缺少 protocolVersion 应返回 400/-32602，实际 code=%d body=%s", rrNoVer.Code, rrNoVer.Body.String())
	}

	// BUG-171: 缺少 id 的 tools/list 必须按通知处理（204 无响应体）
	rrNoID := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0",
		"method":  "tools/list",
	}, "")
	if rrNoID.Code != http.StatusNoContent || rrNoID.Body.Len() != 0 {
		t.Fatalf("BUG-171: 无 id 通知不得回复结果体，实际 code=%d body=%q", rrNoID.Code, rrNoID.Body.String())
	}

	// BUG-171: 尾随多值 JSON 必须被拒绝
	reqTrail := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"ping"}{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	reqTrail.Header.Set("X-API-KEY", env.adminKey)
	rrTrail := httptest.NewRecorder()
	env.server.ServeHTTP(rrTrail, reqTrail)
	if rrTrail.Code != http.StatusBadRequest || !strings.Contains(rrTrail.Body.String(), "-32700") {
		t.Fatalf("BUG-171: 尾随 JSON token 必须返回 400/-32700，实际 code=%d body=%s", rrTrail.Code, rrTrail.Body.String())
	}

	// BUG-171: 布尔类型 id 必须被拒绝
	rrBoolID := doRPC(t, env.server, "X-API-KEY", env.adminKey, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      true,
		"method":  "ping",
	}, "")
	if rrBoolID.Code != http.StatusBadRequest || !strings.Contains(rrBoolID.Body.String(), "-32600") {
		t.Fatalf("BUG-171: 布尔类型 id 必须返回 400/-32600，实际 code=%d body=%s", rrBoolID.Code, rrBoolID.Body.String())
	}
}
