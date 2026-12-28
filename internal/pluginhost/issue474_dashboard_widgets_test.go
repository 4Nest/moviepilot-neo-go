package pluginhost

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func newIssue474TestManager(t *testing.T) *Manager {
	t.Helper()
	tmp := t.TempDir()
	mgr, err := NewManager(Config{
		ConfigDir:   tmp,
		PluginsDir:  filepath.Join(tmp, "plugins"),
		Superuser:   "admin",
		CoreVersion: "2.0.0",
	}, Capabilities{})
	if err != nil {
		t.Fatalf("初始化 Manager 失败: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	return mgr
}

func registerTestManagedPlugin(t *testing.T, mgr *Manager, dir string, m pluginsdk.Manifest, state string, enabled bool, trust string, grants []string) *managedPlugin {
	t.Helper()
	m.Normalize()
	mp := &managedPlugin{
		dir:      dir,
		manifest: m,
		state:    state,
		enabled:  enabled,
		meta:     InstalledPluginMeta{TrustLevel: trust},
	}
	if grants != nil {
		mp.grants = &PluginGrantRecord{
			PluginID: m.ID,
			Granted:  append([]string(nil), grants...),
		}
	}
	mgr.mu.Lock()
	mgr.plugins[m.ID] = mp
	mgr.mu.Unlock()
	return mp
}

func TestIssue474_HostFeaturesDeclaresDashboardWidgets(t *testing.T) {
	mgr := newIssue474TestManager(t)
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureDashboardWidgets) {
		t.Fatalf("HostFeatures() 必须宣告 %s，实际=%v", pluginsdk.HostFeatureDashboardWidgets, mgr.HostFeatures())
	}
}

func TestIssue474_GetDashboardWidgets_EnabledConfigKeyAndLifecycleFilter(t *testing.T) {
	mgr := newIssue474TestManager(t)
	ctx := context.Background()

	// 1. 模拟 HardDiskGuard：声明单数 dashboard_widget + enabled_config_key: dashboard_widget
	hdgManifest, err := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: HardDiskGuard
name: 硬盘守卫
version: 0.2.0
binary: bin/hdg
ui:
  mode: json_schema
  dashboard_widget:
    title: 硬盘守卫
    data_action: /state
    enabled_config_key: dashboard_widget
    refresh_interval_sec: 5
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
`))
	if err != nil {
		t.Fatalf("解析 HardDiskGuard manifest 失败: %v", err)
	}
	hdgMP := registerTestManagedPlugin(t, mgr, t.TempDir(), *hdgManifest, StateRunning, true, pluginsdk.TrustLevelCommunity, nil)

	// 2. 禁用/停止态插件与未声明组件的旧插件
	stoppedManifest, _ := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: StoppedPlug
name: 停止插件
version: 1.0.0
binary: bin/s
ui:
  mode: json_schema
  dashboard_widget:
    title: 不应展示
    data_action: /state
    cards:
      - type: metric
        label: Count
        data_path: count
`))
	registerTestManagedPlugin(t, mgr, t.TempDir(), *stoppedManifest, StateStopped, true, pluginsdk.TrustLevelOfficial, nil)

	disabledManifest, _ := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: DisabledPlug
name: 禁用插件
version: 1.0.0
binary: bin/d
ui:
  mode: json_schema
  dashboard_widget:
    title: 禁用不应展示
    data_action: /state
    cards:
      - type: metric
        label: Count
        data_path: count
`))
	registerTestManagedPlugin(t, mgr, t.TempDir(), *disabledManifest, StateRunning, false, pluginsdk.TrustLevelOfficial, nil)

	legacyManifest, _ := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: LegacyNoWidget
name: 旧插件
version: 1.0.0
binary: bin/l
ui:
  mode: json_schema
`))
	registerTestManagedPlugin(t, mgr, t.TempDir(), *legacyManifest, StateRunning, true, pluginsdk.TrustLevelOfficial, nil)

	// 未配置 dashboard_widget 开关时：默认不暴露（克制原则）
	if got := mgr.GetDashboardWidgets(ctx, true); len(got) != 0 {
		t.Fatalf("未开启 dashboard_widget 配置键时应返回空，实际=%+v", got)
	}

	// 配置设为 false：不暴露
	_ = mgr.saveConfig(ctx, "HardDiskGuard", map[string]any{"dashboard_widget": false})
	if got := mgr.GetDashboardWidgets(ctx, true); len(got) != 0 {
		t.Fatalf("dashboard_widget=false 时应返回空，实际=%+v", got)
	}

	// 配置设为 true：准确暴露且刷新间隔钳制到 >= 10s
	_ = mgr.saveConfig(ctx, "HardDiskGuard", map[string]any{"dashboard_widget": true})
	got := mgr.GetDashboardWidgets(ctx, true)
	if len(got) != 1 {
		t.Fatalf("dashboard_widget=true 时应返回 1 个组件，实际=%d (%+v)", len(got), got)
	}
	w := got[0]
	if w.Key != "plugin:HardDiskGuard:default" || w.DataAction != "/state" || w.RefreshIntervalSec != pluginsdk.MinDashboardWidgetRefreshSec {
		t.Fatalf("返回组件字段不符合预期: %+v", w)
	}
	if !w.DefaultEnabled || len(w.Cards) != 3 {
		t.Fatalf("期望 DefaultEnabled=true 且 3 个卡片，实际=%+v", w)
	}

	// 非超管调用必须返回空
	if nonAdmin := mgr.GetDashboardWidgets(ctx, false); len(nonAdmin) != 0 {
		t.Fatalf("非超管应返回空切片，实际=%+v", nonAdmin)
	}

	// 卸载标记后必须立即不再暴露
	hdgMP.mu.Lock()
	hdgMP.uninstalled = true
	hdgMP.mu.Unlock()
	if afterUninstall := mgr.GetDashboardWidgets(ctx, true); len(afterUninstall) != 0 {
		t.Fatalf("卸载后插件绝不应再暴露仪表盘组件，实际=%+v", afterUninstall)
	}
}

func TestIssue474_GetDashboardWidgets_RuntimeSecurityAndCustomESM(t *testing.T) {
	mgr := newIssue474TestManager(t)
	ctx := context.Background()

	// 构造真实插件目录与 ESM / CSS / symlink 逃逸文件
	plugDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "escape.mjs")
	if err := os.WriteFile(outsideFile, []byte("export function mount() {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(plugDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "dist", "widget.mjs"), []byte("export function mountWidget() {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "dist", "widget.css"), []byte(".w{color:red}"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outsideFile, filepath.Join(plugDir, "ui", "dist", "escape.mjs"))

	esmManifest, err := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: CustomViz
name: 自定义图表
version: 1.2.0
binary: bin/viz
permissions:
  - ui:esm
ui:
  mode: hybrid
  dashboard_widgets:
    - id: good-esm
      title: 拓扑图
      mode: esm
      esm_entry: ui/dist/widget.mjs
      esm_css: ui/dist/widget.css
      export_name: mountWidget
      cols: 6
    - id: symlink-escape
      title: 越界脚本
      mode: esm
      esm_entry: ui/dist/escape.mjs
`))
	if err != nil {
		t.Fatalf("解析 CustomViz manifest 失败: %v", err)
	}
	// A. 未授权 ui:esm：Fail-Closed 全部拦截
	mp := registerTestManagedPlugin(t, mgr, plugDir, *esmManifest, StateRunning, true, pluginsdk.TrustLevelVerified, []string{})
	if got := mgr.GetDashboardWidgets(ctx, true); len(got) != 0 {
		t.Fatalf("未授权 ui:esm 的插件绝不能暴露 ESM 仪表盘组件，实际=%+v", got)
	}
	detailBlocked := mgr.GetPluginDetail("CustomViz")
	if detailBlocked == nil || len(detailBlocked.DashboardWidgets) != 2 || detailBlocked.DashboardWidgets[0].ESMEntry != "" {
		t.Fatalf("未授权 ui:esm 时 PluginDetail 不应泄露 ESM 入口路径: %+v", detailBlocked)
	}

	// B. 授予 ui:esm：合法文件暴露，symlink 逃逸文件仍被拦截
	mp.mu.Lock()
	mp.grants = &PluginGrantRecord{PluginID: "CustomViz", Granted: []string{pluginsdk.PermUIESM}}
	mp.mu.Unlock()

	got := mgr.GetDashboardWidgets(ctx, true)
	if len(got) != 1 {
		t.Fatalf("授权后应仅暴露 1 个合法 ESM 组件（拦截 symlink 逃逸），实际=%d (%+v)", len(got), got)
	}
	if got[0].WidgetID != "good-esm" || got[0].ESMEntry != "/api/v1/plugin/assets/CustomViz/ui/dist/widget.mjs" ||
		got[0].ESMCSS != "/api/v1/plugin/assets/CustomViz/ui/dist/widget.css" ||
		got[0].ExportName != "mountWidget" || got[0].MountProtocol != pluginsdk.MountProtocolMount || !got[0].UIESMAuthorized {
		t.Fatalf("ESM 仪表盘组件解析结果异常: %+v", got[0])
	}

	// C. Community 插件若只给 .mjs 而没有 HTML 入口，必须拒绝降级同源执行；提供 HTML 入口时强制 iframe 协议
	commDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(commDir, "ui"), 0o755)
	_ = os.WriteFile(filepath.Join(commDir, "ui", "widget.mjs"), []byte("export function mount(){}"), 0o644)
	_ = os.WriteFile(filepath.Join(commDir, "ui", "widget.html"), []byte("<!doctype html><html></html>"), 0o644)
	commManifest, err := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: CommPlug
name: 社区插件
version: 1.0.0
binary: bin/c
permissions:
  - ui:esm
ui:
  mode: esm
  dashboard_widgets:
    - id: no-html
      title: 无HTML
      mode: esm
      esm_entry: ui/widget.mjs
      mount_protocol: mount
    - id: with-html
      title: 有HTML
      mode: esm
      iframe_entry: ui/widget.html
      mount_protocol: mount
`))
	if err != nil {
		t.Fatalf("解析社区插件失败: %v", err)
	}
	registerTestManagedPlugin(t, mgr, commDir, *commManifest, StateRunning, true, pluginsdk.TrustLevelCommunity, []string{pluginsdk.PermUIESM})

	all := mgr.GetDashboardWidgets(ctx, true)
	var commEntries []DashboardWidgetEntry
	for _, e := range all {
		if e.PluginID == "CommPlug" {
			commEntries = append(commEntries, e)
		}
	}
	if len(commEntries) != 1 || commEntries[0].WidgetID != "with-html" || commEntries[0].MountProtocol != pluginsdk.MountProtocolIframe ||
		commEntries[0].IframeEntry != "/api/v1/plugin/assets/CommPlug/ui/widget.html" || commEntries[0].ESMEntry != "" {
		t.Fatalf("community 插件必须强制走 iframe 且拒绝无 HTML 的同源降级，实际=%+v", commEntries)
	}

	// D. 绕过 ParseManifest 直接注入恶意 data_action 与原型链污染 data_path 时，运行期二次校验拦截
	evilManifest := pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    pluginsdk.RuntimeBinary,
		ID:         "EvilBypass",
		Name:       "Evil",
		Version:    "1.0.0",
		Binary:     "bin/evil",
		UI: pluginsdk.UISpec{
			Mode: pluginsdk.RenderModeJSONSchema,
			DashboardWidgets: []pluginsdk.DashboardWidgetSpec{
				{
					ID:         "bad-action",
					Title:      "BadAction",
					Mode:       pluginsdk.DashboardWidgetModeDeclarative,
					DataAction: "/../_internal/health",
					Cards:      []pluginsdk.DashboardWidgetCardSpec{{Type: "metric", Label: "X", DataPath: "a"}},
				},
				{
					ID:         "bad-proto",
					Title:      "BadProto",
					Mode:       pluginsdk.DashboardWidgetModeDeclarative,
					DataAction: "/state",
					Cards:      []pluginsdk.DashboardWidgetCardSpec{{Type: "metric", Label: "X", DataPath: "__proto__.x"}},
				},
			},
		},
	}
	registerTestManagedPlugin(t, mgr, t.TempDir(), evilManifest, StateRunning, true, pluginsdk.TrustLevelCommunity, nil)
	for _, e := range mgr.GetDashboardWidgets(ctx, true) {
		if e.PluginID == "EvilBypass" {
			t.Fatalf("恶意绕过的组件不应被暴露: %+v", e)
		}
	}

	// E. 无 enabled_config_key 但显式 default_enabled=false：仍暴露元数据，但 DefaultEnabled=false
	optManifest, err := pluginsdk.ParseManifest([]byte(`
api_version: 1
id: OptPlug
name: 可选组件
version: 1.0.0
binary: bin/opt
ui:
  mode: json_schema
  dashboard_widget:
    title: 按需卡片
    data_action: /state
    default_enabled: false
    cards:
      - type: metric
        label: 指标
        data_path: total
`))
	if err != nil {
		t.Fatal(err)
	}
	registerTestManagedPlugin(t, mgr, t.TempDir(), *optManifest, StateRunning, true, pluginsdk.TrustLevelOfficial, nil)
	foundOpt := false
	for _, e := range mgr.GetDashboardWidgets(ctx, true) {
		if e.PluginID == "OptPlug" {
			foundOpt = true
			if e.DefaultEnabled {
				t.Fatalf("显式 default_enabled=false 时应透传 DefaultEnabled=false")
			}
		}
	}
	if !foundOpt {
		t.Fatalf("未找到 OptPlug 仪表盘组件")
	}
}
