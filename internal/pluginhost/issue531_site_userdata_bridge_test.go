package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type mockSiteUserDataGateway struct {
	sites []pluginsdk.SiteSummary
	items []pluginsdk.SiteUserDataItem
	err   error
}

func (m *mockSiteUserDataGateway) ListSites(_ context.Context) ([]pluginsdk.SiteSummary, error) {
	return m.sites, nil
}

func (m *mockSiteUserDataGateway) ListSiteUserData(_ context.Context) ([]pluginsdk.SiteUserDataItem, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.items, nil
}

type mockSiteGatewayWithoutUserData struct{}

func (mockSiteGatewayWithoutUserData) ListSites(_ context.Context) ([]pluginsdk.SiteSummary, error) {
	return nil, nil
}

func newTestSiteUserDataManager(t *testing.T, sitesGW SiteGateway, manifestPerms, grantedPerms []string) (*Manager, *pluginsdk.HostClient, string) {
	t.Helper()
	tmpDir := t.TempDir()
	token := "issue531-scoped-token"

	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		CoreVersion: "v1.0.16",
	}, Capabilities{
		Sites: sitesGW,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "SiteStatsPlugin",
			Name:        "SiteStatsPlugin",
			Version:     "1.0.0",
			Binary:      "sitestats",
			Permissions: append([]string(nil), manifestPerms...),
		},
		grants: &PluginGrantRecord{
			PluginID: "SiteStatsPlugin",
			Version:  "1.0.0",
			Granted:  append([]string(nil), grantedPerms...),
		},
	}
	mgr.registerPluginToken(mp, token)
	return mgr, pluginsdk.NewHostClient(mgr.hostSocketPath, token), token
}

func TestIssue531_SiteUserDataCapabilityFeatureAdvertising(t *testing.T) {
	// 1. 装配 SiteUserDataProvider 时宣告 site.userdata.v1
	mgrWith, cliWith, _ := newTestSiteUserDataManager(
		t,
		&mockSiteUserDataGateway{},
		[]string{pluginsdk.PermSiteUserDataRead},
		[]string{pluginsdk.PermSiteUserDataRead},
	)
	if !slices.Contains(mgrWith.HostFeatures(), pluginsdk.HostFeatureSiteUserData) {
		t.Fatalf("HostFeatures 应包含 %q, got=%v", pluginsdk.HostFeatureSiteUserData, mgrWith.HostFeatures())
	}
	caps, err := cliWith.GetHostCapabilities(context.Background())
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureSiteUserData) {
		t.Fatalf("/host/v1/capabilities 应包含 %q, got=%v", pluginsdk.HostFeatureSiteUserData, caps.Features)
	}

	// 2. 未实现 SiteUserDataProvider 时不宣告 site.userdata.v1，且端点返回 503
	mgrWithout, cliWithout, _ := newTestSiteUserDataManager(
		t,
		mockSiteGatewayWithoutUserData{},
		[]string{pluginsdk.PermSiteUserDataRead},
		[]string{pluginsdk.PermSiteUserDataRead},
	)
	if slices.Contains(mgrWithout.HostFeatures(), pluginsdk.HostFeatureSiteUserData) {
		t.Fatalf("未实现 SiteUserDataProvider 不应宣告 %q: %v", pluginsdk.HostFeatureSiteUserData, mgrWithout.HostFeatures())
	}
	_, err = cliWithout.ListSiteUserData(context.Background())
	if !pluginsdk.IsHostStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("未配置 SiteUserDataProvider 预期 503, got: %v", err)
	}
}

func TestIssue531_SiteUserDataPermissionIsolation(t *testing.T) {
	gw := &mockSiteUserDataGateway{
		items: []pluginsdk.SiteUserDataItem{
			{
				SiteID:     1,
				Name:       "SiteA",
				Domain:     "site-a.example.test",
				SiteUserID: "1001",
				Username:   "tester",
				UpdatedDay: "2026-12-29",
			},
		},
	}

	cases := []struct {
		name     string
		manifest []string
		granted  []string
		wantOK   bool
	}{
		{name: "no_permissions", manifest: nil, granted: nil, wantOK: false},
		{name: "only_site_read_must_403", manifest: []string{pluginsdk.PermSiteRead}, granted: []string{pluginsdk.PermSiteRead}, wantOK: false},
		{name: "only_site_fetch_must_403", manifest: []string{pluginsdk.PermSiteFetch}, granted: []string{pluginsdk.PermSiteFetch}, wantOK: false},
		{name: "declared_but_not_granted_pending_upgrade", manifest: []string{pluginsdk.PermSiteRead, pluginsdk.PermSiteUserDataRead}, granted: []string{pluginsdk.PermSiteRead}, wantOK: false},
		{name: "granted_but_not_declared_in_manifest", manifest: []string{pluginsdk.PermSiteRead}, granted: []string{pluginsdk.PermSiteRead, pluginsdk.PermSiteUserDataRead}, wantOK: false},
		{name: "declared_and_granted_site_userdata_read", manifest: []string{pluginsdk.PermSiteUserDataRead}, granted: []string{pluginsdk.PermSiteUserDataRead}, wantOK: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, cli, _ := newTestSiteUserDataManager(t, gw, tc.manifest, tc.granted)
			resp, err := cli.ListSiteUserData(context.Background())
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected 200 OK, got error: %v", err)
				}
				if !resp.Ready || len(resp.Items) != 1 || resp.Items[0].SiteID != 1 {
					t.Fatalf("unexpected response: %+v", resp)
				}
				return
			}
			if !errors.Is(err, pluginsdk.ErrForbidden) || !pluginsdk.IsHostStatus(err, http.StatusForbidden) {
				t.Fatalf("expected 403 ErrForbidden, got resp=%+v err=%v", resp, err)
			}
		})
	}
}

func TestIssue531_SiteUserDataEmptyReadyFalseAndMethodNotAllowed(t *testing.T) {
	mgr, _, token := newTestSiteUserDataManager(
		t,
		&mockSiteUserDataGateway{items: nil},
		[]string{pluginsdk.PermSiteUserDataRead},
		[]string{pluginsdk.PermSiteUserDataRead},
	)
	handler := mgr.buildHostBridgeHandler()

	// 空数据集：必须返回 200 + {"ready":false,"items":[]}（items 绝不能是 null）
	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/sites/user-data", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty dataset expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rawBody := strings.TrimSpace(rec.Body.String())
	if !strings.Contains(rawBody, `"ready":false`) || !strings.Contains(rawBody, `"items":[]`) || strings.Contains(rawBody, `"items":null`) {
		t.Fatalf("empty JSON must be ready=false with items=[] (never null), got: %s", rawBody)
	}

	// 非 GET 请求返回 405
	postReq := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/sites/user-data", nil)
	postReq.Header.Set(pluginsdk.HeaderPluginToken, token)
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST expected 405, got %d: %s", postRec.Code, postRec.Body.String())
	}
}

func TestIssue531_SiteUserDataSanitizeDedupeSortAndStrictWhitelistKeys(t *testing.T) {
	gw := &mockSiteUserDataGateway{
		items: []pluginsdk.SiteUserDataItem{
			// 站点 20：老记录 + 脏域名凭据 + NaN/负值
			{
				SiteID:        20,
				Name:          "SiteB",
				Domain:        "https://user:mock-url-pass@www.Site-B.Example.Test:8443/usercp.php?passkey=mock-passkey-secret",
				SiteUserID:    "2002",
				Username:      "bob-old",
				Bonus:         math.NaN(),
				Upload:        -100,
				Ratio:         math.Inf(1),
				UpdatedDay:    "2026-12-27",
				UpdatedTime:   "08:00:00",
			},
			// 站点 20：新记录（应覆盖旧记录）
			{
				SiteID:        20,
				Name:          "SiteB",
				Domain:        "https://user:mock-url-pass@www.site-b.example.test/?token=mock-token-secret",
				SiteUserID:    "2002",
				Username:      "bob-new",
				UserLevel:     "VIP",
				JoinAt:        "2023-05-01",
				Bonus:         8888.25,
				Upload:        5000,
				Download:      1000,
				Ratio:         5.0,
				Seeding:       12,
				SeedingSize:   90000,
				Leeching:      0,
				LeechingSize:  0,
				MessageUnread: 1,
				UpdatedDay:    "2026-12-29",
				UpdatedTime:   "10:15:00",
			},
			// 站点 10：应排在站点 20 前面
			{
				SiteID:        10,
				Name:          "SiteA",
				Domain:        "site-a.example.test",
				SiteUserID:    "1001",
				Username:      "alice",
				UserLevel:     "Elite",
				JoinAt:        "2022-01-01",
				Bonus:         3200,
				Upload:        20000,
				Download:      4000,
				Ratio:         5.0,
				Seeding:       30,
				SeedingSize:   300000,
				Leeching:      2,
				LeechingSize:  2048,
				MessageUnread: 0,
				UpdatedDay:    "2026-12-28",
				UpdatedTime:   "23:59:59",
			},
			// 非法 site_id=0 必须被忽略
			{
				SiteID:   0,
				Name:     "Orphan",
				Domain:   "orphan.example.test",
				Username: "ghost",
			},
		},
	}

	mgr, _, token := newTestSiteUserDataManager(
		t,
		gw,
		[]string{pluginsdk.PermSiteUserDataRead},
		[]string{pluginsdk.PermSiteUserDataRead},
	)
	handler := mgr.buildHostBridgeHandler()

	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/sites/user-data", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rawBody := rec.Body.String()
	for _, forbidden := range []string{
		"mock-url-pass",
		"mock-passkey-secret",
		"mock-token-secret",
		"cookie",
		"passkey",
		"api_key",
		"proxy",
		"err_msg",
		"message_unread_contents",
		"bob-old",
		"orphan.example.test",
	} {
		if strings.Contains(strings.ToLower(rawBody), strings.ToLower(forbidden)) {
			t.Fatalf("response must not contain %q: %s", forbidden, rawBody)
		}
	}

	var parsed struct {
		Ready bool             `json:"ready"`
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if !parsed.Ready || len(parsed.Items) != 2 {
		t.Fatalf("expected ready=true and 2 items, got %+v", parsed)
	}

	allowedKeys := map[string]bool{
		"site_id":        true,
		"name":           true,
		"domain":         true,
		"site_user_id":   true,
		"username":       true,
		"user_level":     true,
		"join_at":        true,
		"bonus":          true,
		"upload":         true,
		"download":       true,
		"ratio":          true,
		"seeding":        true,
		"seeding_size":   true,
		"leeching":       true,
		"leeching_size":  true,
		"message_unread": true,
		"updated_day":    true,
		"updated_time":   true,
		"updated_at":     true,
	}
	for i, item := range parsed.Items {
		for k := range item {
			if !allowedKeys[k] {
				t.Fatalf("item[%d] contains non-whitelisted key %q: %+v", i, k, item)
			}
		}
	}

	if parsed.Items[0]["site_id"] != float64(10) || parsed.Items[1]["site_id"] != float64(20) {
		t.Fatalf("items must be sorted by site_id ascending: %+v", parsed.Items)
	}
	if parsed.Items[1]["domain"] != "site-b.example.test" || parsed.Items[1]["username"] != "bob-new" {
		t.Fatalf("site 20 domain/dedupe mismatch: %+v", parsed.Items[1])
	}
	if parsed.Items[1]["updated_at"] != "2026-12-29 10:15:00" {
		t.Fatalf("site 20 updated_at mismatch: %+v", parsed.Items[1])
	}
}
