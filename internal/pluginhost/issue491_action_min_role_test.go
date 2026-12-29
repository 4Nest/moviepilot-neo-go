package pluginhost

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue491_ResolveActionMinRole(t *testing.T) {
	tmp := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmp, "plugins"),
		ConfigDir:  tmp,
		RunDir:     filepath.Join(tmp, "run"),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// HostFeatures 必须宣告动作级 min_role 能力标识
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureActionMinRole) {
		t.Fatalf("expected HostFeatures() to include %q, got %v", pluginsdk.HostFeatureActionMinRole, mgr.HostFeatures())
	}

	addPlugin := func(id string, state string, enabled bool, routes []pluginsdk.ActionRouteSpec) *managedPlugin {
		mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, id), pluginsdk.Manifest{
			APIVersion:       pluginsdk.CurrentAPIVersion,
			Runtime:          pluginsdk.RuntimeBinary,
			ID:               id,
			Name:             id,
			Version:          "1.0.0",
			StorageNamespace: id,
			Binary:           "./demo",
			ActionRoutes:     routes,
		})
		mp.state = state
		mp.enabled = enabled
		mgr.mu.Lock()
		mgr.plugins[id] = mp
		mgr.mu.Unlock()
		return mp
	}

	addPlugin("ActionDemo", StateRunning, true, []pluginsdk.ActionRouteSpec{
		{Prefix: "/status", MinRole: "user"},
		{Prefix: "/trailing/", MinRole: "user"},
		{Prefix: "/items", MinRole: "user"},
		{Prefix: "/items/delete", MinRole: "admin"},
		{Prefix: "/items/delete/preview", MinRole: "user"},
		// 同长度冲突（先 user 后 admin）：必须取更严角色 admin
		{Prefix: "/tie-a", MinRole: "user"},
		{Prefix: "/tie-a/", MinRole: "admin"},
		// 同长度冲突（先 admin 后 user）：同样必须取更严角色 admin
		{Prefix: "/tie-b", MinRole: "admin"},
		{Prefix: "/tie-b", MinRole: "user"},
		// 防御性测试：即使绕过 ParseManifest 注入根路径 user 或保留前缀，也必须忽略
		{Prefix: "/", MinRole: "user"},
		{Prefix: "/_internal", MinRole: "user"},
	})
	addPlugin("DisabledPlug", StateRunning, false, []pluginsdk.ActionRouteSpec{
		{Prefix: "/status", MinRole: "user"},
	})
	addPlugin("StoppedPlug", StateStopped, true, []pluginsdk.ActionRouteSpec{
		{Prefix: "/status", MinRole: "user"},
	})
	addPlugin("NoRulesPlug", StateRunning, true, nil)

	cases := []struct {
		name     string
		pluginID string
		action   string
		want     string
	}{
		{name: "exact user match", pluginID: "ActionDemo", action: "/status", want: "user"},
		{name: "nested segment under user match", pluginID: "ActionDemo", action: "/status/detail", want: "user"},
		{name: "segment boundary rejects sibling prefix", pluginID: "ActionDemo", action: "/status-admin", want: "admin"},
		{name: "trailing slash normalized exact match", pluginID: "ActionDemo", action: "/trailing", want: "user"},
		{name: "trailing slash normalized child match", pluginID: "ActionDemo", action: "/trailing/sub", want: "user"},
		{name: "trailing slash rejects sibling prefix", pluginID: "ActionDemo", action: "/trailing-admin", want: "admin"},
		{name: "items base user", pluginID: "ActionDemo", action: "/items", want: "user"},
		{name: "items child user", pluginID: "ActionDemo", action: "/items/list", want: "user"},
		{name: "longest prefix override to admin exact", pluginID: "ActionDemo", action: "/items/delete", want: "admin"},
		{name: "longest prefix override to admin nested", pluginID: "ActionDemo", action: "/items/delete/42", want: "admin"},
		{name: "even longer prefix back to user", pluginID: "ActionDemo", action: "/items/delete/preview", want: "user"},
		{name: "equal length conflict user then admin picks admin", pluginID: "ActionDemo", action: "/tie-a", want: "admin"},
		{name: "equal length conflict admin then user picks admin", pluginID: "ActionDemo", action: "/tie-b/sub", want: "admin"},
		{name: "unmatched route fail-closed admin despite root user rule", pluginID: "ActionDemo", action: "/secret", want: "admin"},
		{name: "root action fail-closed admin", pluginID: "ActionDemo", action: "/", want: "admin"},
		{name: "reserved internal path fail-closed admin", pluginID: "ActionDemo", action: "/_internal/health", want: "admin"},
		{name: "traversal path fail-closed admin", pluginID: "ActionDemo", action: "/status/../secret", want: "admin"},
		{name: "disabled plugin fail-closed admin", pluginID: "DisabledPlug", action: "/status", want: "admin"},
		{name: "stopped plugin fail-closed admin", pluginID: "StoppedPlug", action: "/status", want: "admin"},
		{name: "no rules plugin fail-closed admin", pluginID: "NoRulesPlug", action: "/status", want: "admin"},
		{name: "unknown plugin fail-closed admin", pluginID: "NotFoundPlug", action: "/status", want: "admin"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mgr.ResolveActionMinRole(tc.pluginID, tc.action)
			if got != tc.want {
				t.Fatalf("ResolveActionMinRole(%q, %q) = %q, want %q", tc.pluginID, tc.action, got, tc.want)
			}
		})
	}

	var nilMgr *Manager
	if got := nilMgr.ResolveActionMinRole("ActionDemo", "/status"); got != "admin" {
		t.Fatalf("nil Manager must fail-closed to admin, got %q", got)
	}
}
