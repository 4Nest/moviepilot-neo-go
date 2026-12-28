package pluginsdk

import (
	"strings"
	"testing"
)

func TestParseManifest_DashboardWidgetSingularHardDiskGuardCompat(t *testing.T) {
	raw := []byte(`
api_version: 1
id: HardDiskGuard
name: 硬盘守卫
version: 0.2.0
binary: bin/harddiskguard
ui:
  mode: json_schema
  dashboard_widget:
    title: 硬盘守卫
    data_action: /state
    enabled_config_key: dashboard_widget
    refresh_interval_sec: 3
    cards:
      - type: metric
        label: 等待保种
        data_path: counts.waiting
      - type: metric
        label: 已移动
        data_path: counts.moved
      - type: status
        label: 真实移动能力
        data_path: capabilities.storage_move.supported
`)
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("期望 HardDiskGuard 示例 YAML 校验通过，实际失败: %v", err)
	}
	widgets := m.EffectiveDashboardWidgets()
	if len(widgets) != 1 {
		t.Fatalf("期望归一化出 1 个 widget，实际 %d", len(widgets))
	}
	w := widgets[0]
	if w.ID != "default" {
		t.Fatalf("单数缺省 id 应归一化为 default，实际 %q", w.ID)
	}
	if w.Mode != DashboardWidgetModeDeclarative {
		t.Fatalf("默认模式应为 json_schema，实际 %q", w.Mode)
	}
	if w.DataAction != "/state" {
		t.Fatalf("data_action 应归一化为 /state，实际 %q", w.DataAction)
	}
	if w.RefreshIntervalSec != MinDashboardWidgetRefreshSec {
		t.Fatalf("过小刷新间隔 3s 应被钳制为宿主下限 %ds，实际 %d", MinDashboardWidgetRefreshSec, w.RefreshIntervalSec)
	}
	if w.Cols != 4 {
		t.Fatalf("默认列宽应为 4，实际 %d", w.Cols)
	}
	if w.EnabledConfigKey != "dashboard_widget" {
		t.Fatalf("enabled_config_key 丢失: %q", w.EnabledConfigKey)
	}
	if len(w.Cards) != 3 {
		t.Fatalf("期望 3 个 cards，实际 %d", len(w.Cards))
	}
	if m.DeclaresCustomUI() {
		t.Fatalf("纯声明式 dashboard_widget 不应被判定为需要 ui:esm 自定义前端")
	}
}

func TestParseManifest_DashboardWidgetsPluralAndCustomESM(t *testing.T) {
	raw := []byte(`
api_version: 1
id: MediaOps
name: 媒体运维
version: 1.0.0
binary: bin/mediaops
permissions:
  - ui:esm
ui:
  mode: hybrid
  esm_entry: ui/dist/index.mjs
  esm_css: ui/dist/style.css
  dashboard_widgets:
    - id: summary
      title: 摘要统计
      size: normal
      data_action: state/summary
      cards:
        - type: kv
          label: 概览
          items:
            - label: 模式
              data_path: mode
        - type: progress
          label: 磁盘水位
          data_path: disk.used_pct
        - type: badge
          label: 状态标签
          data_path: tags
        - type: list
          label: 最近事件
          data_path: recent_events
          max_items: 99
        - type: table
          label: 任务明细
          data_path: overview_rows
          columns:
            - key: name
              label: 名称
              type: text
    - id: custom-chart
      title: 实时拓扑
      mode: custom
      entry: ui/dist/widget.mjs
      component: mountDashboardWidget
      cols: 8
`)
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("复数与自定义 ESM 混合声明应解析成功，实际失败: %v", err)
	}
	widgets := m.EffectiveDashboardWidgets()
	if len(widgets) != 2 {
		t.Fatalf("期望 2 个 widgets，实际 %d", len(widgets))
	}
	if widgets[0].DataAction != "/state/summary" {
		t.Fatalf("无前导斜杠 data_action 应归一化为 /state/summary，实际 %q", widgets[0].DataAction)
	}
	if widgets[0].Cols != 6 {
		t.Fatalf("size=normal 应映射 cols=6，实际 %d", widgets[0].Cols)
	}
	if widgets[0].Cards[3].MaxItems != MaxDashboardWidgetMaxItems {
		t.Fatalf("list max_items 超出上限应钳制为 %d，实际 %d", MaxDashboardWidgetMaxItems, widgets[0].Cards[3].MaxItems)
	}
	if widgets[1].Mode != DashboardWidgetModeESM {
		t.Fatalf("mode=custom 应归一化为 esm，实际 %q", widgets[1].Mode)
	}
	if widgets[1].ESMEntry != "ui/dist/widget.mjs" {
		t.Fatalf("entry 应归一化并入 esm_entry，实际 %q", widgets[1].ESMEntry)
	}
	if widgets[1].ExportName != "mountDashboardWidget" {
		t.Fatalf("component 应归一化并入 export_name，实际 %q", widgets[1].ExportName)
	}
	if widgets[1].Cols != 8 {
		t.Fatalf("cols 应保留 8，实际 %d", widgets[1].Cols)
	}
	if !m.DeclaresCustomUI() || !m.HasCustomDashboardWidget() {
		t.Fatalf("包含 ESM dashboard widget 必须被 DeclaresCustomUI 识别以触发 ui:esm 审批")
	}
}

func TestParseManifest_DashboardWidgetSecurityRejections(t *testing.T) {
	cases := []struct {
		name    string
		snippet string
		wantErr string
	}{
		{
			name: "data_action 外部 URL",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: https://evil.example/state
    cards:
      - type: metric
        label: X
        data_path: a`,
			wantErr: "data_action",
		},
		{
			name: "data_action 路径穿越",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: /../_internal/health
    cards:
      - type: metric
        label: X
        data_path: a`,
			wantErr: "data_action",
		},
		{
			name: "data_action 编码穿越",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: /%2e%2e/secret
    cards:
      - type: metric
        label: X
        data_path: a`,
			wantErr: "data_action",
		},
		{
			name: "data_action 跨插件 api 路径",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: /api/v1/plugin/Other/action/state
    cards:
      - type: metric
        label: X
        data_path: a`,
			wantErr: "data_action",
		},
		{
			name: "data_action 内部端点 _internal",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: /_internal/init
    cards:
      - type: metric
        label: X
        data_path: a`,
			wantErr: "data_action",
		},
		{
			name: "data_path 原型链污染 __proto__",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: /state
    cards:
      - type: metric
        label: X
        data_path: counts.__proto__.polluted`,
			wantErr: "data_path",
		},
		{
			name: "data_path 原型链污染 constructor",
			snippet: `
  dashboard_widget:
    title: Bad
    data_action: /state
    cards:
      - type: metric
        label: X
        data_path: constructor.prototype`,
			wantErr: "data_path",
		},
		{
			name: "esm entry 路径穿越",
			snippet: `
  dashboard_widget:
    title: BadESM
    mode: esm
    esm_entry: ../manifest.yaml`,
			wantErr: "esm_entry",
		},
		{
			name: "esm entry 外部脚本 URL",
			snippet: `
  dashboard_widget:
    title: BadESM
    mode: esm
    entry: https://cdn.example/evil.mjs`,
			wantErr: "entry",
		},
		{
			name: "esm entry 指向受保护 bin 目录",
			snippet: `
  dashboard_widget:
    title: BadESM
    mode: esm
    esm_entry: bin/plugin`,
			wantErr: "esm_entry",
		},
		{
			name: "esm export_name 保留名",
			snippet: `
  dashboard_widget:
    title: BadExport
    mode: esm
    esm_entry: ui/dist/w.mjs
    export_name: constructor`,
			wantErr: "export_name",
		},
		{
			name: "重复 widget id",
			snippet: `
  dashboard_widgets:
    - id: dup
      title: A
      data_action: /state
      cards:
        - type: metric
          label: A
          data_path: a
    - id: dup
      title: B
      data_action: /state
      cards:
        - type: metric
          label: B
          data_path: b`,
			wantErr: "重复",
		},
		{
			name: "负数刷新间隔",
			snippet: `
  dashboard_widget:
    title: Neg
    data_action: /state
    refresh_interval_sec: -5
    cards:
      - type: metric
        label: X
        data_path: a`,
			wantErr: "refresh_interval_sec",
		},
		{
			name: "未声明 cards 的声明式组件",
			snippet: `
  dashboard_widget:
    title: Empty
    data_action: /state`,
			wantErr: "cards",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte("api_version: 1\nid: DemoPlug\nname: Demo\nversion: 1.0.0\nbinary: bin/demo\nui:\n  mode: json_schema\n" + tc.snippet)
			_, err := ParseManifest(raw)
			if err == nil {
				t.Fatalf("期望拦截非法配置 %q，但解析通过", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("期望错误包含 %q，实际: %v", tc.wantErr, err)
			}
		})
	}
}

func TestParseManifest_LegacyWithoutDashboardWidgetBackwardCompatible(t *testing.T) {
	raw := []byte(`
api_version: 1
id: LegacyPlug
name: Legacy
version: 1.0.0
binary: bin/legacy
ui:
  mode: json_schema
`)
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("旧清单必须 100%% 向后兼容，实际错误: %v", err)
	}
	if len(m.EffectiveDashboardWidgets()) != 0 {
		t.Fatalf("未声明仪表盘组件时应返回空列表")
	}
	if m.DeclaresCustomUI() {
		t.Fatalf("旧 json_schema 插件不应触发 custom UI")
	}
}
