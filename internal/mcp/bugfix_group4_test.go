package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// BUG-220：MCP REST /api/v1/mcp/tools/call 必须拒绝拼接多 JSON 对象和超过 4MiB 的请求体，允许合法尾随空白。
func TestBUG220_RESTToolCallStrictSingleJSONAndBodyLimit(t *testing.T) {
	const apiToken = "mcp-bug220-token"
	pluginBackend := &stubPluginToolBackend{
		tools: []PluginToolSpec{
			{
				FullName:       "plugin_core50a_ping",
				PluginID:       "Core50A",
				ToolName:       "ping",
				ReadOnly:       true,
				AllowedForUser: true,
			},
		},
	}
	auth := NewAuthenticator(AuthConfig{
		APITokenProvider: func() string { return apiToken },
		Superuser:        "admin",
	})
	srv := NewServer(auth, &Backend{Version: "test", Plugins: pluginBackend})

	// 1. 拼接两个 JSON 对象必须返回 400 且不执行工具
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/tools/call",
		strings.NewReader(`{"tool_name":"plugin_core50a_ping"} {"tool_name":"plugin_core50a_ping"}`))
	req.Header.Set("Authorization", "Bearer "+apiToken)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-220: REST tools/call 拼接双 JSON 必须返回 400，实际 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pluginBackend.calledWith != "" {
		t.Fatalf("BUG-220: 被拒绝的请求不应执行工具，实际 calledWith=%q", pluginBackend.calledWith)
	}

	// 2. 超过 4MiB 的请求体（即使尾随对象在 4MiB 之外）必须返回 413
	first := `{"tool_name":"plugin_core50a_ping"}`
	pad := strings.Repeat(" ", maxMCPBodyBytes-len(first)+1)
	oversized := first + pad + first
	reqBig := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/tools/call", strings.NewReader(oversized))
	reqBig.Header.Set("Authorization", "Bearer "+apiToken)
	recBig := httptest.NewRecorder()
	srv.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("BUG-220: 超过 4MiB 请求体必须返回 413，实际 status=%d body=%s", recBig.Code, recBig.Body.String())
	}
	if pluginBackend.calledWith != "" {
		t.Fatalf("BUG-220: 超限请求不应执行工具，实际 calledWith=%q", pluginBackend.calledWith)
	}

	// 3. 合法尾随空白的单个 JSON 对象必须正常返回 200 并执行
	reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/mcp/tools/call",
		strings.NewReader("{\"tool_name\":\"plugin_core50a_ping\"} \n\t  "))
	reqOK.Header.Set("Authorization", "Bearer "+apiToken)
	recOK := httptest.NewRecorder()
	srv.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK || pluginBackend.calledWith != "Core50A:ping" {
		t.Fatalf("合法尾随空白请求应返回 200 并执行工具: status=%d calledWith=%q body=%s",
			recOK.Code, pluginBackend.calledWith, recOK.Body.String())
	}
}

// BUG-221：JSON-RPC 超过 4MiB 填充隐藏第二 JSON 对象必须立即返回 413，不再因截断放行。
func TestBUG221_JSONRPCOversizedBodyRejectsHiddenSecondObject(t *testing.T) {
	env := newTestEnv(t)

	first := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	pad := strings.Repeat(" ", maxMCPBodyBytes-len(first)+1)
	second := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	payload := first + pad + second

	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(payload))
	req.Header.Set("X-API-KEY", env.adminKey)
	rec := httptest.NewRecorder()
	env.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("BUG-221: 超 4MiB 填充隐藏第二 JSON 必须返回 413，实际 status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// BUG-222：动态插件超长工具名与同名碰撞必须稳定消歧且全部可发现、可精准调用，短名保持兼容。
func TestBUG222_DynamicPluginToolNamesNoTruncationCollision(t *testing.T) {
	// 1. 短名 100% 保持原格式向后兼容
	short := FormatPluginToolName("Hyrule", "ping")
	if short != "plugin_Hyrule_ping" {
		t.Fatalf("短工具名格式回归: got=%q want=%q", short, "plugin_Hyrule_ping")
	}

	// 2. 超长共享前缀的工具名保留前缀并带 8 位稳定短哈希，绝不碰撞
	tool1 := strings.Repeat("a", 60) + "1"
	tool2 := strings.Repeat("a", 60) + "2"
	name1 := FormatPluginToolName("CollisionPlugin", tool1)
	name2 := FormatPluginToolName("CollisionPlugin", tool2)
	if name1 == name2 {
		t.Fatalf("BUG-222: 超长工具名截断碰撞: name1=%q name2=%q", name1, name2)
	}
	if len(name1) > 64 || len(name2) > 64 || !IsValidMCPToolName(name1) || !IsValidMCPToolName(name2) {
		t.Fatalf("超长工具名超长或非法: name1=%q(len=%d) name2=%q(len=%d)", name1, len(name1), name2, len(name2))
	}
	if FormatPluginToolName("CollisionPlugin", tool1) != name1 {
		t.Fatalf("FormatPluginToolName 必须确定性稳定")
	}

	// 3. tools/list 与 tools/call 同时发现并精准路由两个工具（含显式 FullName 碰撞兜底）
	const apiToken = "mcp-bug222-token"
	pluginBackend := &stubPluginToolBackend{
		tools: []PluginToolSpec{
			{
				PluginID:       "CollisionPlugin",
				ToolName:       tool1,
				Description:    "工具 1",
				ReadOnly:       true,
				AllowedForUser: true,
			},
			{
				PluginID:       "CollisionPlugin",
				ToolName:       tool2,
				Description:    "工具 2",
				ReadOnly:       true,
				AllowedForUser: true,
			},
			{
				FullName:       "plugin_dup_explicit",
				PluginID:       "PlugA",
				ToolName:       "run",
				Description:    "显式撞名 A",
				ReadOnly:       true,
				AllowedForUser: true,
			},
			{
				FullName:       "plugin_dup_explicit",
				PluginID:       "PlugB",
				ToolName:       "run",
				Description:    "显式撞名 B",
				ReadOnly:       true,
				AllowedForUser: true,
			},
		},
	}
	auth := NewAuthenticator(AuthConfig{
		APITokenProvider: func() string { return apiToken },
		Superuser:        "admin",
	})
	srv := NewServer(auth, &Backend{Version: "test", Plugins: pluginBackend})

	callRPC := func(method string, params any) JSONRPCResponse {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+apiToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 返回非 200: status=%d body=%s", method, rec.Code, rec.Body.String())
		}
		var out JSONRPCResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		return out
	}

	listResp := callRPC("tools/list", nil)
	names := extractToolNames(listResp.Result)
	if !names[name1] || !names[name2] {
		t.Fatalf("BUG-222: tools/list 必须同时包含两个超长工具名: name1=%q(%v) name2=%q(%v)", name1, names[name1], name2, names[name2])
	}

	// 验证显式撞名的两个插件工具也都被保留（总数含 4 个动态插件工具）
	dynCount := 0
	var plugBName string
	for n := range names {
		if strings.HasPrefix(n, "plugin_") {
			dynCount++
			if strings.HasPrefix(n, "plugin_dup_explicit_") {
				plugBName = n
			}
		}
	}
	if dynCount != 4 || !names["plugin_dup_explicit"] || plugBName == "" {
		t.Fatalf("显式撞名工具不应被静默丢弃: dynCount=%d plugBName=%q names=%v", dynCount, plugBName, names)
	}

	// 分别调用两个超长工具，校验精确路由到各自的底层 ToolName
	callRPC("tools/call", map[string]any{"name": name1, "arguments": map[string]any{}})
	if pluginBackend.calledWith != "CollisionPlugin:"+tool1 {
		t.Fatalf("调用 name1 路由错误: got=%q want=%q", pluginBackend.calledWith, "CollisionPlugin:"+tool1)
	}
	callRPC("tools/call", map[string]any{"name": name2, "arguments": map[string]any{}})
	if pluginBackend.calledWith != "CollisionPlugin:"+tool2 {
		t.Fatalf("调用 name2 路由错误: got=%q want=%q", pluginBackend.calledWith, "CollisionPlugin:"+tool2)
	}
	callRPC("tools/call", map[string]any{"name": plugBName, "arguments": map[string]any{}})
	if pluginBackend.calledWith != "PlugB:run" {
		t.Fatalf("调用消歧名 %q 路由错误: got=%q", plugBName, pluginBackend.calledWith)
	}
}
