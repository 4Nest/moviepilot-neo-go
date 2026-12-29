package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIssue503_ActionRouteTimeoutManifestParseAndValidate(t *testing.T) {
	t.Run("omitted timeout_seconds stays zero and backward compatible", func(t *testing.T) {
		raw := []byte(`
api_version: 1
id: LegacyTimeoutPlugin
name: LegacyTimeoutPlugin
version: 1.0.0
binary: ./legacy
action_routes:
  - prefix: /status
    min_role: user
  - prefix: /
    min_role: admin
`)
		m, err := ParseManifest(raw)
		if err != nil {
			t.Fatalf("manifest without timeout_seconds must parse cleanly: %v", err)
		}
		if len(m.ActionRoutes) != 2 {
			t.Fatalf("expected 2 routes, got %d", len(m.ActionRoutes))
		}
		if m.ActionRoutes[0].TimeoutSeconds != 0 || m.ActionRoutes[1].TimeoutSeconds != 0 {
			t.Fatalf("expected omitted timeout_seconds to remain 0, got %+v", m.ActionRoutes)
		}
		encoded, err := json.Marshal(m.ActionRoutes[0])
		if err != nil {
			t.Fatalf("marshal ActionRouteSpec failed: %v", err)
		}
		if strings.Contains(string(encoded), "timeout_seconds") {
			t.Fatalf("expected zero timeout_seconds to be omitted in JSON, got %s", string(encoded))
		}
	})

	t.Run("valid timeout_seconds range 1..600 and omitted min_role defaults to admin", func(t *testing.T) {
		raw := []byte(`
api_version: 1
id: LongActionPlugin
name: LongActionPlugin
version: 1.0.0
binary: ./demo
action_routes:
  - prefix: /quick
    timeout_seconds: 1
  - prefix: /batch
    min_role: user
    timeout_seconds: 180
  - prefix: /cleanup_history
    timeout_seconds: 600
`)
		m, err := ParseManifest(raw)
		if err != nil {
			t.Fatalf("valid timeout_seconds routes must pass validation: %v", err)
		}
		if len(m.ActionRoutes) != 3 {
			t.Fatalf("expected 3 routes, got %d", len(m.ActionRoutes))
		}
		// 仅声明 timeout_seconds 而省略 min_role 时，min_role 必须保持 admin
		if m.ActionRoutes[0].MinRole != "admin" || m.ActionRoutes[0].TimeoutSeconds != 1 {
			t.Fatalf("route[0] mismatch: %+v", m.ActionRoutes[0])
		}
		if m.ActionRoutes[1].MinRole != "user" || m.ActionRoutes[1].TimeoutSeconds != 180 {
			t.Fatalf("route[1] mismatch: %+v", m.ActionRoutes[1])
		}
		if m.ActionRoutes[2].MinRole != "admin" || m.ActionRoutes[2].TimeoutSeconds != MaxActionRouteTimeoutSeconds {
			t.Fatalf("route[2] mismatch: %+v", m.ActionRoutes[2])
		}
		encoded, err := json.Marshal(m.ActionRoutes[2])
		if err != nil {
			t.Fatalf("marshal ActionRouteSpec failed: %v", err)
		}
		if !strings.Contains(string(encoded), `"timeout_seconds":600`) {
			t.Fatalf("expected non-zero timeout_seconds in JSON, got %s", string(encoded))
		}
	})

	invalidCases := []struct {
		name     string
		route    ActionRouteSpec
		wantPart string
	}{
		{
			name:     "negative timeout_seconds rejected",
			route:    ActionRouteSpec{Prefix: "/cleanup_history", TimeoutSeconds: -1},
			wantPart: "timeout_seconds",
		},
		{
			name:     "timeout_seconds over 600 rejected",
			route:    ActionRouteSpec{Prefix: "/cleanup_history", TimeoutSeconds: MaxActionRouteTimeoutSeconds + 1},
			wantPart: "timeout_seconds",
		},
		{
			name:     "root slash with timeout_seconds rejected",
			route:    ActionRouteSpec{Prefix: "/", MinRole: "admin", TimeoutSeconds: 600},
			wantPart: "根路径",
		},
		{
			name:     "triple slash normalizing to root with timeout_seconds rejected",
			route:    ActionRouteSpec{Prefix: "///", MinRole: "admin", TimeoutSeconds: 120},
			wantPart: "根路径",
		},
		{
			name:     "reserved internal prefix with timeout_seconds rejected",
			route:    ActionRouteSpec{Prefix: "/_internal/run", TimeoutSeconds: 120},
			wantPart: "保留前缀",
		},
		{
			name:     "reserved proxy prefix with timeout_seconds rejected",
			route:    ActionRouteSpec{Prefix: "/_proxy/cleanup", TimeoutSeconds: 120},
			wantPart: "保留前缀",
		},
		{
			name:     "traversal prefix with timeout_seconds rejected",
			route:    ActionRouteSpec{Prefix: "/cleanup/../secret", TimeoutSeconds: 120},
			wantPart: "穿越",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			m := Manifest{
				APIVersion:   CurrentAPIVersion,
				Runtime:      RuntimeBinary,
				ID:           "BadActionTimeout",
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
