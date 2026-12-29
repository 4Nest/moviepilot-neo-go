package pluginsdk

import (
	"strings"
	"testing"
)

func TestIssue491_ActionRoutesManifestParseAndValidate(t *testing.T) {
	t.Run("omitted action_routes stays backward compatible", func(t *testing.T) {
		raw := []byte(`
api_version: 1
id: LegacyPlugin
name: LegacyPlugin
version: 1.0.0
binary: ./legacy
`)
		m, err := ParseManifest(raw)
		if err != nil {
			t.Fatalf("legacy manifest without action_routes must parse cleanly: %v", err)
		}
		if len(m.ActionRoutes) != 0 {
			t.Fatalf("expected empty ActionRoutes, got %+v", m.ActionRoutes)
		}
	})

	t.Run("valid action_routes normalize default role to admin and accept user/admin", func(t *testing.T) {
		raw := []byte(`
api_version: 1
id: MemberViewPlugin
name: MemberViewPlugin
version: 1.0.0
binary: ./demo
action_routes:
  - prefix: " /status "
    min_role: " USER "
  - prefix: /items
    min_role: user
  - prefix: /items/delete
    min_role: admin
  - prefix: /audit
  - prefix: /
    min_role: admin
`)
		m, err := ParseManifest(raw)
		if err != nil {
			t.Fatalf("valid action_routes must pass validation: %v", err)
		}
		if len(m.ActionRoutes) != 5 {
			t.Fatalf("expected 5 routes, got %d", len(m.ActionRoutes))
		}
		if m.ActionRoutes[0].Prefix != "/status" || m.ActionRoutes[0].MinRole != "user" {
			t.Fatalf("unexpected route[0]: %+v", m.ActionRoutes[0])
		}
		if m.ActionRoutes[3].Prefix != "/audit" || m.ActionRoutes[3].MinRole != "admin" {
			t.Fatalf("expected omitted min_role to default to admin, got %+v", m.ActionRoutes[3])
		}
	})

	invalidCases := []struct {
		name     string
		route    ActionRouteSpec
		wantPart string
	}{
		{
			name:     "invalid min_role",
			route:    ActionRouteSpec{Prefix: "/status", MinRole: "guest"},
			wantPart: "min_role",
		},
		{
			name:     "root slash with user denied",
			route:    ActionRouteSpec{Prefix: "/", MinRole: "user"},
			wantPart: "根路径",
		},
		{
			name:     "double slash normalizing to root with user denied",
			route:    ActionRouteSpec{Prefix: "///", MinRole: "user"},
			wantPart: "根路径",
		},
		{
			name:     "empty prefix denied",
			route:    ActionRouteSpec{Prefix: "", MinRole: "user"},
			wantPart: "prefix",
		},
		{
			name:     "relative prefix without leading slash denied",
			route:    ActionRouteSpec{Prefix: "status", MinRole: "user"},
			wantPart: "prefix",
		},
		{
			name:     "dotdot traversal denied",
			route:    ActionRouteSpec{Prefix: "/status/../admin", MinRole: "user"},
			wantPart: "穿越",
		},
		{
			name:     "single dot segment denied",
			route:    ActionRouteSpec{Prefix: "/status/./detail", MinRole: "user"},
			wantPart: "穿越",
		},
		{
			name:     "encoded dotdot traversal denied",
			route:    ActionRouteSpec{Prefix: "/%2e%2e/secret", MinRole: "user"},
			wantPart: "编码",
		},
		{
			name:     "encoded slash denied",
			route:    ActionRouteSpec{Prefix: "/status%2fadmin", MinRole: "user"},
			wantPart: "编码",
		},
		{
			name:     "encoded backslash denied",
			route:    ActionRouteSpec{Prefix: "/status%5cadmin", MinRole: "user"},
			wantPart: "编码",
		},
		{
			name:     "backslash denied",
			route:    ActionRouteSpec{Prefix: `/status\admin`, MinRole: "user"},
			wantPart: "非法字符",
		},
		{
			name:     "query string denied",
			route:    ActionRouteSpec{Prefix: "/status?foo=1", MinRole: "user"},
			wantPart: "非法字符",
		},
		{
			name:     "fragment denied",
			route:    ActionRouteSpec{Prefix: "/status#frag", MinRole: "user"},
			wantPart: "非法字符",
		},
		{
			name:     "internal reserved prefix user denied",
			route:    ActionRouteSpec{Prefix: "/_internal", MinRole: "user"},
			wantPart: "保留前缀",
		},
		{
			name:     "internal subpath reserved prefix denied",
			route:    ActionRouteSpec{Prefix: "/_internal/health", MinRole: "admin"},
			wantPart: "保留前缀",
		},
		{
			name:     "proxy reserved prefix denied",
			route:    ActionRouteSpec{Prefix: "/_proxy/public", MinRole: "user"},
			wantPart: "保留前缀",
		},
		{
			name:     "uppercase internal reserved prefix denied",
			route:    ActionRouteSpec{Prefix: "/_INTERNAL/init", MinRole: "user"},
			wantPart: "保留前缀",
		},
		{
			name:     "control char denied",
			route:    ActionRouteSpec{Prefix: "/status\x01", MinRole: "user"},
			wantPart: "控制字符",
		},
		{
			name:     "invalid percent escape denied",
			route:    ActionRouteSpec{Prefix: "/status%ZZ", MinRole: "user"},
			wantPart: "百分号编码",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			m := Manifest{
				APIVersion:   CurrentAPIVersion,
				Runtime:      RuntimeBinary,
				ID:           "BadActionRoutes",
				Version:      "1.0.0",
				Binary:       "./demo",
				ActionRoutes: []ActionRouteSpec{tc.route},
			}
			m.Normalize()
			err := m.Validate()
			if err == nil {
				t.Fatalf("expected Validate() to reject %+v, but got nil", tc.route)
			}
			if tc.wantPart != "" && !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("expected error containing %q, got %q", tc.wantPart, err.Error())
			}
		})
	}
}
