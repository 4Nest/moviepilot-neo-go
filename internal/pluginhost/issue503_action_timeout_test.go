package pluginhost

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue503_ResolveActionTimeoutAndHostFeature(t *testing.T) {
	if LongActionTimeout != time.Duration(pluginsdk.MaxActionRouteTimeoutSeconds)*time.Second {
		t.Fatalf("LongActionTimeout (%s) must match MaxActionRouteTimeoutSeconds (%ds)", LongActionTimeout, pluginsdk.MaxActionRouteTimeoutSeconds)
	}

	tmp := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmp, "plugins"),
		ConfigDir:  tmp,
		RunDir:     filepath.Join(tmp, "run"),
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// HostFeatures 必须宣告动作超时能力标识
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureActionTimeout) {
		t.Fatalf("expected HostFeatures() to include %q, got %v", pluginsdk.HostFeatureActionTimeout, mgr.HostFeatures())
	}

	addPlugin := func(id string, routes []pluginsdk.ActionRouteSpec) *managedPlugin {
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
		mp.state = StateRunning
		mp.enabled = true
		mgr.mu.Lock()
		mgr.plugins[normalizePluginIDKey(id)] = mp
		mgr.mu.Unlock()
		return mp
	}

	addPlugin("TimeoutDemo", []pluginsdk.ActionRouteSpec{
		// 仅配置 timeout_seconds，省略 min_role（须保持 admin）
		{Prefix: "/custom_long", TimeoutSeconds: 180},
		{Prefix: "/max_long/", TimeoutSeconds: 600},
		// 父前缀声明 timeout_seconds，子前缀仅配置 min_role（timeout_seconds == 0）不得遮蔽父超时
		{Prefix: "/items", MinRole: "admin", TimeoutSeconds: 240},
		{Prefix: "/items/export", MinRole: "user"},
		// 更长前缀显式覆盖父超时
		{Prefix: "/items/fast", MinRole: "user", TimeoutSeconds: 30},
		// 仅配置 min_role 且 timeout_seconds == 0，不得遮蔽内置长动作兜底
		{Prefix: "/cleanup_history", MinRole: "admin"},
		{Prefix: "/scan", MinRole: "user"},
		// 同长度冲突：先大后小与先小后大均取更保守（较小）值
		{Prefix: "/tie-a", TimeoutSeconds: 300},
		{Prefix: "/tie-a/", TimeoutSeconds: 120},
		{Prefix: "/tie-b", TimeoutSeconds: 90},
		{Prefix: "/tie-b", TimeoutSeconds: 420},
		// 显式声明优先于内置长动作兜底
		{Prefix: "/run/quick", TimeoutSeconds: 45},
		// 防御性测试：绕过 ParseManifest 注入超限、负值、根路径与保留前缀
		{Prefix: "/overcap", TimeoutSeconds: 9999},
		{Prefix: "/overflow", TimeoutSeconds: math.MaxInt},
		{Prefix: "/negative", TimeoutSeconds: -30},
		{Prefix: "/", TimeoutSeconds: 600},
		{Prefix: "/_internal", TimeoutSeconds: 600},
	})
	addPlugin("LegacyHardDiskGuard", nil)

	cases := []struct {
		name     string
		pluginID string
		action   string
		want     time.Duration
	}{
		{name: "declared 180s exact", pluginID: "TimeoutDemo", action: "/custom_long", want: 180 * time.Second},
		{name: "declared 180s nested segment", pluginID: "TimeoutDemo", action: "/custom_long/batch", want: 180 * time.Second},
		{name: "segment boundary rejects sibling prefix", pluginID: "TimeoutDemo", action: "/custom_long-other", want: DefaultActionTimeout},
		{name: "trailing slash normalized 600s", pluginID: "TimeoutDemo", action: "/max_long", want: 600 * time.Second},
		{name: "trailing slash normalized child 600s", pluginID: "TimeoutDemo", action: "/max_long/job", want: 600 * time.Second},
		{name: "trailing slash rejects sibling", pluginID: "TimeoutDemo", action: "/max_long_extra", want: DefaultActionTimeout},
		{name: "child min_role-only rule does not shadow parent timeout", pluginID: "TimeoutDemo", action: "/items/export", want: 240 * time.Second},
		{name: "child min_role-only nested does not shadow parent timeout", pluginID: "TimeoutDemo", action: "/items/export/csv", want: 240 * time.Second},
		{name: "longest prefix explicit timeout overrides parent", pluginID: "TimeoutDemo", action: "/items/fast", want: 30 * time.Second},
		{name: "min_role-only rule does not shadow builtin cleanup_history fallback", pluginID: "TimeoutDemo", action: "/cleanup_history", want: LongActionTimeout},
		{name: "min_role-only rule does not shadow builtin scan fallback", pluginID: "TimeoutDemo", action: "/scan", want: LongActionTimeout},
		{name: "equal length conflict large then small picks smaller", pluginID: "TimeoutDemo", action: "/tie-a", want: 120 * time.Second},
		{name: "equal length conflict small then large picks smaller", pluginID: "TimeoutDemo", action: "/tie-b/sub", want: 90 * time.Second},
		{name: "explicit timeout overrides builtin /run fallback", pluginID: "TimeoutDemo", action: "/run/quick", want: 45 * time.Second},
		{name: "unmatched /run sibling keeps builtin fallback", pluginID: "TimeoutDemo", action: "/run/full", want: LongActionTimeout},
		{name: "runtime clamps over-cap timeout to LongActionTimeout", pluginID: "TimeoutDemo", action: "/overcap", want: LongActionTimeout},
		{name: "runtime clamps huge int timeout without overflow", pluginID: "TimeoutDemo", action: "/overflow", want: LongActionTimeout},
		{name: "negative timeout ignored falls back to default", pluginID: "TimeoutDemo", action: "/negative", want: DefaultActionTimeout},
		{name: "root slash timeout ignored falls back to default", pluginID: "TimeoutDemo", action: "/overview", want: DefaultActionTimeout},
		{name: "invalid traversal path fails closed to default", pluginID: "TimeoutDemo", action: "/cleanup_history/../secret", want: DefaultActionTimeout},
		{name: "reserved internal path fails closed to default", pluginID: "TimeoutDemo", action: "/_internal/health", want: DefaultActionTimeout},
		// 未配置 action_routes 的旧版插件走内置兜底
		{name: "legacy plugin /cleanup_history uses builtin LongActionTimeout", pluginID: "LegacyHardDiskGuard", action: "/cleanup_history", want: LongActionTimeout},
		{name: "legacy plugin /cleanup_history/batch uses builtin LongActionTimeout", pluginID: "LegacyHardDiskGuard", action: "/cleanup_history/batch", want: LongActionTimeout},
		{name: "legacy plugin /cleanup uses builtin LongActionTimeout", pluginID: "LegacyHardDiskGuard", action: "/cleanup", want: LongActionTimeout},
		{name: "legacy plugin /cleanup/items uses builtin LongActionTimeout", pluginID: "LegacyHardDiskGuard", action: "/cleanup/items", want: LongActionTimeout},
		{name: "legacy plugin /cleanup-other does not match /cleanup", pluginID: "LegacyHardDiskGuard", action: "/cleanup-other", want: DefaultActionTimeout},
		{name: "legacy plugin /cleanup_other does not match /cleanup", pluginID: "LegacyHardDiskGuard", action: "/cleanup_other", want: DefaultActionTimeout},
		{name: "legacy plugin /cleanup_history_extra does not match", pluginID: "LegacyHardDiskGuard", action: "/cleanup_history_extra", want: DefaultActionTimeout},
		{name: "legacy plugin /overview uses DefaultActionTimeout", pluginID: "LegacyHardDiskGuard", action: "/overview", want: DefaultActionTimeout},
		{name: "unknown plugin falls back to builtin cleanup_history", pluginID: "UnknownPlug", action: "/cleanup_history", want: LongActionTimeout},
		{name: "unknown plugin falls back to default", pluginID: "UnknownPlug", action: "/overview", want: DefaultActionTimeout},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mgr.ResolveActionTimeout(tc.pluginID, tc.action)
			if got != tc.want {
				t.Fatalf("ResolveActionTimeout(%q, %q) = %s, want %s", tc.pluginID, tc.action, got, tc.want)
			}
		})
	}

	// 仅声明 timeout_seconds 而省略 min_role 的路由，ResolveActionMinRole 必须仍为 admin
	if role := mgr.ResolveActionMinRole("TimeoutDemo", "/custom_long"); role != "admin" {
		t.Fatalf("timeout-only route must keep min_role=admin, got %q", role)
	}

	// 原有内置白名单回归校验
	for _, act := range []string{"/run", "/run/1", "/dry-run", "/dry-run/1", "/workflow/exec", "/scan", "/sync", "/backfill", "/refresh", "/execute", "/test", "/cleanup", "/cleanup/1", "/cleanup_history", "/cleanup_history/1"} {
		if got := actionTimeoutFor(act); got != LongActionTimeout {
			t.Fatalf("actionTimeoutFor(%q) = %s, want %s", act, got, LongActionTimeout)
		}
	}

	// nil Manager 回退内置兜底
	var nilMgr *Manager
	if got := nilMgr.ResolveActionTimeout("LegacyHardDiskGuard", "/cleanup_history"); got != LongActionTimeout {
		t.Fatalf("nil Manager cleanup_history = %s, want %s", got, LongActionTimeout)
	}
	if got := nilMgr.ResolveActionTimeout("LegacyHardDiskGuard", "/overview"); got != DefaultActionTimeout {
		t.Fatalf("nil Manager overview = %s, want %s", got, DefaultActionTimeout)
	}

	// PluginDetail 序列化 action_routes 正确透出 timeout_seconds（非零输出、零值 omitempty）
	detail := mgr.GetPluginDetail("TimeoutDemo")
	if detail == nil {
		t.Fatalf("expected non-nil PluginDetail for TimeoutDemo")
	}
	rawDetail, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("marshal PluginDetail failed: %v", err)
	}
	var decoded struct {
		ActionRoutes []map[string]any `json:"action_routes"`
	}
	if err := json.Unmarshal(rawDetail, &decoded); err != nil {
		t.Fatalf("unmarshal PluginDetail failed: %v", err)
	}
	var sawCustomLong, sawCleanupOnlyRole bool
	for _, item := range decoded.ActionRoutes {
		switch item["prefix"] {
		case "/custom_long":
			sawCustomLong = true
			if v, ok := item["timeout_seconds"].(float64); !ok || int(v) != 180 {
				t.Fatalf("expected /custom_long timeout_seconds=180 in PluginDetail, got %+v", item)
			}
		case "/cleanup_history":
			sawCleanupOnlyRole = true
			if _, exists := item["timeout_seconds"]; exists {
				t.Fatalf("expected zero timeout_seconds to be omitted in PluginDetail, got %+v", item)
			}
		}
	}
	if !sawCustomLong || !sawCleanupOnlyRole {
		t.Fatalf("missing expected action_routes in PluginDetail: custom=%v cleanup=%v", sawCustomLong, sawCleanupOnlyRole)
	}
}

func TestIssue503_InvokeActionAppliesResolvedContextDeadline(t *testing.T) {
	var observedRemaining time.Duration
	var observedHasDeadline bool

	captureClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			dl, ok := req.Context().Deadline()
			observedHasDeadline = ok
			if ok {
				observedRemaining = time.Until(dl)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
				Request:    req,
			}, nil
		}),
	}

	mpCustom := newManagedPlugin(t.TempDir(), pluginsdk.Manifest{
		ID:   "CustomTimeout",
		Name: "CustomTimeout",
		ActionRoutes: []pluginsdk.ActionRouteSpec{
			{Prefix: "/custom_batch", TimeoutSeconds: 180},
			{Prefix: "/full_rebuild", TimeoutSeconds: 600},
		},
	})
	mpCustom.state = StateRunning
	mpCustom.enabled = true
	mpCustom.runtime = &fakeSlowRuntime{client: captureClient, token: "tok"}

	mpLegacy := newManagedPlugin(t.TempDir(), pluginsdk.Manifest{
		ID:   "HardDiskGuard",
		Name: "HardDiskGuard",
	})
	mpLegacy.state = StateRunning
	mpLegacy.enabled = true
	mpLegacy.runtime = &fakeSlowRuntime{client: captureClient, token: "tok"}

	mgr := &Manager{
		plugins: map[string]*managedPlugin{
			normalizePluginIDKey("CustomTimeout"): mpCustom,
			normalizePluginIDKey("HardDiskGuard"): mpLegacy,
		},
	}

	assertDeadlineNear := func(pluginID, action string, want time.Duration) {
		t.Helper()
		observedHasDeadline = false
		observedRemaining = 0
		status, _, _, err := mgr.InvokeAction(context.Background(), pluginID, action, http.MethodPost, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("InvokeAction(%s, %s) failed: status=%d err=%v", pluginID, action, status, err)
		}
		if !observedHasDeadline {
			t.Fatalf("InvokeAction(%s, %s) did not set context deadline", pluginID, action)
		}
		if observedRemaining < want-5*time.Second || observedRemaining > want+2*time.Second {
			t.Fatalf("InvokeAction(%s, %s) deadline remaining=%s, want ~%s", pluginID, action, observedRemaining, want)
		}
	}

	assertDeadlineNear("CustomTimeout", "/custom_batch", 180*time.Second)
	assertDeadlineNear("CustomTimeout", "/full_rebuild", 600*time.Second)
	assertDeadlineNear("CustomTimeout", "/overview", DefaultActionTimeout)
	assertDeadlineNear("HardDiskGuard", "/cleanup_history", LongActionTimeout)
	assertDeadlineNear("HardDiskGuard", "/overview", DefaultActionTimeout)
}

func TestIssue503_InvokeActionDeclarativeTimeoutTriggers504(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	baseClient := srv.Client()
	origTransport := baseClient.Transport
	redirectClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = "http"
			cloned.URL.Host = strings.TrimPrefix(srv.URL, "http://")
			return origTransport.RoundTrip(cloned)
		}),
	}

	// 对原本走内置 10m 的 /run 声明 timeout_seconds=1，验证声明式超时实际触发取消并返回 504
	mp := newManagedPlugin(t.TempDir(), pluginsdk.Manifest{
		ID:   "ShortTimeoutDemo",
		Name: "ShortTimeoutDemo",
		ActionRoutes: []pluginsdk.ActionRouteSpec{
			{Prefix: "/run", TimeoutSeconds: 1},
		},
	})
	mp.state = StateRunning
	mp.enabled = true
	mp.runtime = &fakeSlowRuntime{client: redirectClient, token: "tok"}

	mgr := &Manager{
		plugins: map[string]*managedPlugin{
			normalizePluginIDKey("ShortTimeoutDemo"): mp,
		},
	}

	start := time.Now()
	status, body, _, err := mgr.InvokeAction(context.Background(), "ShortTimeoutDemo", "/run", http.MethodPost, nil, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected timeout error from declared 1s timeout, got nil")
	}
	if status != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 Gateway Timeout, got %d (body=%s)", status, string(body))
	}
	if elapsed < 900*time.Millisecond || elapsed > 2400*time.Millisecond {
		t.Fatalf("expected timeout around 1s, got %s", elapsed)
	}
}
