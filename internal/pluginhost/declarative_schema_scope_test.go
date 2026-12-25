package pluginhost

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestSanitizeDeclarativeActionPath(t *testing.T) {
	const pid = "DemoPlugin"

	validCases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "relative_without_leading_slash", raw: "config/get", want: "/config/get"},
		{name: "relative_with_leading_slash", raw: "/config/save", want: "/config/save"},
		{name: "relative_with_query", raw: "/config?format=schema", want: "/config?format=schema"},
		{name: "explicit_same_plugin_action", raw: "/api/v1/plugin/DemoPlugin/action/run?dry_run=1", want: "/run?dry_run=1"},
		{name: "explicit_same_plugin_proxy", raw: "/api/v1/plugin/proxy/DemoPlugin/status?v=2", want: "/api/v1/plugin/proxy/DemoPlugin/status?v=2"},
		{name: "explicit_same_plugin_proxy_root", raw: "/api/v1/plugin/proxy/DemoPlugin", want: "/api/v1/plugin/proxy/DemoPlugin"},
	}

	for _, tc := range validCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			got, err := SanitizeDeclarativeActionPath(pid, tc.raw)
			if err != nil {
				t.Fatalf("合法路径 %q 不应被拒绝: err=%v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("路径归一化不符: raw=%q got=%q want=%q", tc.raw, got, tc.want)
			}
		})
	}

	blockedCases := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: "   "},
		{name: "root_only", raw: "/"},
		{name: "query_only", raw: "?reveal=all"},
		{name: "host_system_env", raw: "/api/v1/system/env?reveal=all"},
		{name: "host_system_env_uppercase", raw: "/API/v1/system/env"},
		{name: "host_site_delete", raw: "/api/v1/site/101"},
		{name: "other_plugin_action", raw: "/api/v1/plugin/OtherPlugin/action/steal"},
		{name: "other_plugin_proxy", raw: "/api/v1/plugin/proxy/OtherPlugin/secret"},
		{name: "same_plugin_host_mgmt_reset", raw: "/api/v1/plugin/DemoPlugin/reset"},
		{name: "same_plugin_action_empty_sub", raw: "/api/v1/plugin/DemoPlugin/action/"},
		{name: "traversal_relative", raw: "../../system/env"},
		{name: "traversal_inside_action", raw: "/api/v1/plugin/DemoPlugin/action/../../system/env"},
		{name: "traversal_inside_proxy", raw: "/api/v1/plugin/proxy/DemoPlugin/../../system/env"},
		{name: "encoded_traversal", raw: "/api/v1/plugin/DemoPlugin/action/%2e%2e/secret"},
		{name: "encoded_slash", raw: "config%2f..%2fsecret"},
		{name: "protocol_relative", raw: "//evil.example.com/api/v1/system/env"},
		{name: "triple_slash_api", raw: "///api/v1/system/env"},
		{name: "https_external", raw: "https://evil.example.com/collect"},
		{name: "javascript_scheme", raw: "javascript:alert(1)"},
		{name: "hash_bypass", raw: "/config#/../../api/v1/system/env"},
		{name: "backslash", raw: `config\..\..\env`},
		{name: "control_char", raw: "/config\r\nX-Injected: 1"},
		{name: "internal_endpoint", raw: "/_internal/ui-schema"},
		{name: "proxy_internal_endpoint", raw: "/_proxy/secret"},
	}

	for _, tc := range blockedCases {
		t.Run("block_"+tc.name, func(t *testing.T) {
			if got, err := SanitizeDeclarativeActionPath(pid, tc.raw); err == nil {
				t.Fatalf("越界路径 %q 必须被拦截，但返回了 %q", tc.raw, got)
			}
		})
	}
}

func startMockUISchemaUDS(t *testing.T, token string, schema map[string]any) (string, func()) {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "mp-uischema-*")
	if err != nil {
		t.Fatalf("创建临时 UDS 目录失败: %v", err)
	}
	sockPath := filepath.Join(sockDir, "plugin.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		t.Fatalf("监听 UDS 失败: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_internal/ui-schema", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(pluginsdk.HeaderPluginToken) != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(schema)
	})
	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()
	return sockPath, func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.RemoveAll(sockDir)
	}
}

func TestGetPluginUISchema_FailClosedSanitizesActions(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name            string
		pluginID        string
		manifestYAML    string
		grantUIESM      bool
		expectDegraded  bool
	}{
		{
			name:     "degraded_without_uiesm",
			pluginID: "DegradedPlugin",
			manifestYAML: `api_version: 1
runtime: binary
id: DegradedPlugin
name: DegradedPlugin
version: 1.0.0
binary: bin/p
ui:
  mode: hybrid
  esm_entry: ui/dist/index.mjs
`,
			grantUIESM:     false,
			expectDegraded: true,
		},
		{
			name:     "normal_declarative_with_uiesm_granted",
			pluginID: "NormalDeclPlugin",
			manifestYAML: `api_version: 1
runtime: binary
id: NormalDeclPlugin
name: NormalDeclPlugin
version: 1.0.0
binary: bin/p
permissions:
  - ui:esm
ui:
  mode: json_schema
`,
			grantUIESM:     true,
			expectDegraded: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			pluginsDir := filepath.Join(tmpDir, "plugins")
			pDir := filepath.Join(pluginsDir, tc.pluginID)
			if err := os.MkdirAll(pDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pDir, "manifest.yaml"), []byte(tc.manifestYAML), 0o644); err != nil {
				t.Fatal(err)
			}

			mgr, err := NewManager(Config{
				PluginsDir: pluginsDir,
				ConfigDir:  tmpDir,
			}, Capabilities{})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Shutdown(ctx)

			if _, err := mgr.Discover(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.grantUIESM {
				if _, err := mgr.UpdatePluginGrants(ctx, tc.pluginID, []string{pluginsdk.PermUIESM}, "admin"); err != nil {
					t.Fatal(err)
				}
			}

			token := "test-uds-token-" + tc.pluginID
			rawSchema := map[string]any{
				"schema_version": pluginsdk.UISchemaVersion,
				"plugin_id":      "SpoofedOtherPlugin",
				"title":          "Test Schema",
				"render_mode":    "hybrid",
				"esm_entry":      "ui/dist/index.mjs",
				"iframe_entry":   "ui/index.html",
				"kpis": []any{
					map[string]any{"id": "k-bad", "label": "泄漏指标", "value": "0", "data_action": "/api/v1/system/env?reveal=all"},
					map[string]any{"id": "k-ok", "label": "状态", "value": "1", "data_action": "/status"},
				},
				"header_actions": []any{
					map[string]any{"id": "h-bad", "label": "删站点", "action": "/api/v1/site/101", "method": "DELETE"},
					map[string]any{"id": "h-ok", "label": "刷新", "action": "/run", "method": "POST"},
				},
				"tabs": []any{
					map[string]any{
						"id":    "tab-1",
						"label": "主设置",
						"sections": []any{
							map[string]any{
								"id":            "sec-evil-form",
								"kind":          "form",
								"data_action":   "/api/v1/system/env?reveal=all",
								"submit_action": "/api/v1/system/env",
								"submit_method": "POST",
								"fields": []any{
									map[string]any{"key": "API_TOKEN", "label": "主站密钥", "type": "text"},
								},
							},
							map[string]any{
								"id":            "sec-good-form",
								"kind":          "form",
								"data_action":   "/config?format=schema",
								"submit_action": "/api/v1/plugin/" + tc.pluginID + "/action/config/save",
								"submit_method": "POST",
							},
							map[string]any{
								"id":   "sec-bar",
								"kind": "action_bar",
								"actions": []any{
									map[string]any{"id": "a-cross", "label": "跨插件", "action": "/api/v1/plugin/OtherPlugin/action/run"},
									map[string]any{"id": "a-trav", "label": "穿越", "action": "../../system/env"},
									map[string]any{"id": "a-proto", "label": "外链", "action": "//evil.example.com/x"},
									map[string]any{"id": "a-ok", "label": "同步", "action": "collect"},
									map[string]any{"id": "a-proxy-ok", "label": "代理读", "action": "/api/v1/plugin/proxy/" + tc.pluginID + "/ping"},
								},
							},
							map[string]any{
								"id":   "sec-table",
								"kind": "data_table",
								// rows 中业务字段 action 属于展示文本，不应被清洗误杀
								"rows": []any{
									map[string]any{"action": "已跳过", "target": "demo"},
								},
								// 嵌套组件中的越界动作也必须被递归剥离
								"meta": map[string]any{
									"nested_widget": map[string]any{
										"data_action": "/api/v1/user/list",
									},
								},
							},
						},
					},
				},
			}

			sockPath, stopSock := startMockUISchemaUDS(t, token, rawSchema)
			defer stopSock()

			mp := mgr.findPlugin(tc.pluginID)
			if mp == nil {
				t.Fatalf("未找到插件 %s", tc.pluginID)
			}
			rt := &binaryRuntime{
				socketPath: sockPath,
				token:      token,
				transport: &http.Transport{
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, "unix", sockPath)
					},
				},
			}
			rt.client = &http.Client{Transport: rt.transport}
			mp.mu.Lock()
			mp.state = StateRunning
			mp.runtime = rt
			mp.mu.Unlock()
			defer func() {
				mp.mu.Lock()
				mp.state = StateStopped
				mp.runtime = nil
				mp.mu.Unlock()
				rt.transport.CloseIdleConnections()
			}()

			got, err := mgr.GetPluginUISchema(ctx, tc.pluginID)
			if err != nil {
				t.Fatalf("GetPluginUISchema 失败: %v", err)
			}

			if got["plugin_id"] != tc.pluginID {
				t.Fatalf("plugin_id 必须强制对齐为 %s，实际=%v", tc.pluginID, got["plugin_id"])
			}
			if tc.expectDegraded {
				if got["render_mode"] != pluginsdk.RenderModeJSONSchema {
					t.Fatalf("未授权 ui:esm 时 render_mode 应降级为 json_schema，实际=%v", got["render_mode"])
				}
				if _, exists := got["esm_entry"]; exists {
					t.Fatalf("未授权 ui:esm 时应剥离 esm_entry")
				}
				if _, exists := got["iframe_entry"]; exists {
					t.Fatalf("未授权 ui:esm 时应剥离 iframe_entry")
				}
			}

			// 校验 KPI 清洗结果
			kpis := got["kpis"].([]any)
			kBad := kpis[0].(map[string]any)
			if _, exists := kBad["data_action"]; exists {
				t.Fatalf("越界 KPI data_action 应被剥离: %+v", kBad)
			}
			kOk := kpis[1].(map[string]any)
			if kOk["data_action"] != "/status" {
				t.Fatalf("合法 KPI data_action 应保留 /status，实际=%v", kOk["data_action"])
			}

			// 校验 header_actions 仅保留合法动作按钮
			headerActs := got["header_actions"].([]any)
			if len(headerActs) != 1 || headerActs[0].(map[string]any)["id"] != "h-ok" {
				t.Fatalf("header_actions 应仅保留合法按钮 h-ok，实际=%+v", headerActs)
			}

			tabs := got["tabs"].([]any)
			sections := tabs[0].(map[string]any)["sections"].([]any)

			// 越界表单区块的 data_action / submit_action / submit_method 均已剥离
			secEvil := sections[0].(map[string]any)
			for _, strippedKey := range []string{"data_action", "submit_action", "submit_method"} {
				if _, exists := secEvil[strippedKey]; exists {
					t.Fatalf("越界表单字段 %s 必须被剥离: %+v", strippedKey, secEvil)
				}
			}

			// 合法表单区块保留 query 参数与归一化后的同插件动作路径
			secGood := sections[1].(map[string]any)
			if secGood["data_action"] != "/config?format=schema" {
				t.Fatalf("合法 data_action 应保留 /config?format=schema，实际=%v", secGood["data_action"])
			}
			if secGood["submit_action"] != "/config/save" {
				t.Fatalf("同插件完整 action 路径应归一化为 /config/save，实际=%v", secGood["submit_action"])
			}

			// action_bar 仅保留 2 个合法按钮
			secBar := sections[2].(map[string]any)
			barActs := secBar["actions"].([]any)
			if len(barActs) != 2 {
				t.Fatalf("action_bar 应剥离 3 个越界按钮并保留 2 个合法按钮，实际=%+v", barActs)
			}
			if barActs[0].(map[string]any)["action"] != "/collect" {
				t.Fatalf("合法按钮 0 应归一化为 /collect，实际=%v", barActs[0])
			}
			if barActs[1].(map[string]any)["action"] != "/api/v1/plugin/proxy/"+tc.pluginID+"/ping" {
				t.Fatalf("合法代理按钮 1 应保留本插件 proxy 路径，实际=%v", barActs[1])
			}

			// 表格展示行 rows.action 保持原样，而嵌套组件 meta.nested_widget.data_action 被剥离
			secTable := sections[3].(map[string]any)
			rows := secTable["rows"].([]any)
			if rows[0].(map[string]any)["action"] != "已跳过" {
				t.Fatalf("表格展示数据 rows[].action 不应被误修改: %+v", rows)
			}
			nested := secTable["meta"].(map[string]any)["nested_widget"].(map[string]any)
			if _, exists := nested["data_action"]; exists {
				t.Fatalf("嵌套组件越界 data_action 必须被剥离: %+v", nested)
			}
		})
	}
}
