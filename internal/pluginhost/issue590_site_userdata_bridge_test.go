package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type mockSiteUserDataRefreshGateway struct {
	mockSiteUserDataGateway
	refreshFn func(ctx context.Context, siteIDs []int64) (*pluginsdk.SiteUserDataRefreshResponse, error)
}

func (m *mockSiteUserDataRefreshGateway) RefreshSiteUserData(ctx context.Context, siteIDs []int64) (*pluginsdk.SiteUserDataRefreshResponse, error) {
	if m.refreshFn != nil {
		return m.refreshFn(ctx, siteIDs)
	}
	return &pluginsdk.SiteUserDataRefreshResponse{
		Scope:          "all",
		RequestedCount: 1,
		SucceededCount: 1,
		RefreshedAt:    time.Now().UTC().Format(time.RFC3339),
		Results:        []pluginsdk.SiteUserDataRefreshSiteResult{{SiteID: 1, OK: true}},
	}, nil
}

func TestIssue590_SanitizeSiteSummaryURL(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://user:pass@site-a.example.test:8443/portal/index.php?passkey=mock-secret#top", "https://site-a.example.test:8443/portal/index.php"},
		{"http://SITE-B.EXAMPLE.TEST/?token=mock-token", "http://site-b.example.test/"},
		{"https://site-c.example.test", "https://site-c.example.test"},
		{"javascript:alert(1)", ""},
		{"file:///etc/passwd", ""},
		{"ftp://site.example.test/path", ""},
		{"site-no-scheme.example.test", ""},
		{"", ""},
		{"https://bad\nurl.example.test/", ""},
	}
	for _, tc := range cases {
		if got := SanitizeSiteSummaryURL(tc.raw); got != tc.want {
			t.Fatalf("SanitizeSiteSummaryURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	gw := &mockSiteUserDataGateway{
		sites: []pluginsdk.SiteSummary{
			{
				ID:      1,
				Name:    "SiteA",
				Domain:  "site-a.example.test",
				URL:     "https://alice:mock-pw@site-a.example.test:8443/torrents?passkey=mock-passkey#frag",
				Enabled: true,
			},
			{
				ID:      2,
				Name:    "BadScheme",
				Domain:  "site-b.example.test",
				URL:     "javascript:void(0)",
				Enabled: true,
			},
		},
	}
	mgr, cli, _ := newTestSiteUserDataManager(t, gw, []string{pluginsdk.PermSiteRead}, []string{pluginsdk.PermSiteRead})
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureSiteSummaryURL) {
		t.Fatalf("HostFeatures should advertise %q: %v", pluginsdk.HostFeatureSiteSummaryURL, mgr.HostFeatures())
	}
	sites, err := cli.ListSites(context.Background())
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(sites) != 2 {
		t.Fatalf("expected 2 sites, got %d", len(sites))
	}
	if sites[0].URL != "https://site-a.example.test:8443/torrents" {
		t.Fatalf("sanitized site[0].URL mismatch: got=%q", sites[0].URL)
	}
	if sites[1].URL != "" {
		t.Fatalf("invalid scheme url must be omitted, got=%q", sites[1].URL)
	}
	raw, _ := json.Marshal(sites)
	for _, leak := range []string{"mock-pw", "mock-passkey", "javascript:", "#frag"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("SiteSummary JSON leaked %q: %s", leak, string(raw))
		}
	}
}

func TestIssue590_SiteUserDataRefresh_PermissionsValidationCooldownAndSingleflight(t *testing.T) {
	// 1. 能力位按接口精确宣告：未实现 SiteUserDataRefresher 时不宣告且返回 503
	mgrNoRefresh, cliNoRefresh, _ := newTestSiteUserDataManager(
		t,
		&mockSiteUserDataGateway{},
		[]string{pluginsdk.PermSiteUserDataRefresh},
		[]string{pluginsdk.PermSiteUserDataRefresh},
	)
	if !slices.Contains(mgrNoRefresh.HostFeatures(), pluginsdk.HostFeatureSiteUserDataStatus) {
		t.Fatalf("expected %q in HostFeatures", pluginsdk.HostFeatureSiteUserDataStatus)
	}
	if slices.Contains(mgrNoRefresh.HostFeatures(), pluginsdk.HostFeatureSiteUserDataRefresh) {
		t.Fatalf("unexpected %q when refresher not wired", pluginsdk.HostFeatureSiteUserDataRefresh)
	}
	_, err := cliNoRefresh.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{})
	if !pluginsdk.IsHostStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("expected 503 when refresher missing, got: %v", err)
	}

	// 2. 权限 Fail-Closed：无权限 / 仅 site:userdata:read / 仅 site:fetch / 声明未授权 一律 403
	gw := &mockSiteUserDataRefreshGateway{}
	for _, tc := range []struct {
		name     string
		manifest []string
		granted  []string
		wantOK   bool
	}{
		{"no_perm", nil, nil, false},
		{"only_userdata_read_must_403", []string{pluginsdk.PermSiteUserDataRead}, []string{pluginsdk.PermSiteUserDataRead}, false},
		{"only_site_fetch_must_403", []string{pluginsdk.PermSiteFetch}, []string{pluginsdk.PermSiteFetch}, false},
		{"declared_not_granted_must_403", []string{pluginsdk.PermSiteUserDataRefresh}, nil, false},
		{"granted_not_declared_must_403", nil, []string{pluginsdk.PermSiteUserDataRefresh}, false},
		{"declared_and_granted_ok", []string{pluginsdk.PermSiteUserDataRefresh}, []string{pluginsdk.PermSiteUserDataRefresh}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, cli, _ := newTestSiteUserDataManager(t, gw, tc.manifest, tc.granted)
			if tc.wantOK && !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureSiteUserDataRefresh) {
				t.Fatalf("expected %q in HostFeatures", pluginsdk.HostFeatureSiteUserDataRefresh)
			}
			_, err := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{})
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected 200 OK, got: %v", err)
				}
				return
			}
			if !errors.Is(err, pluginsdk.ErrForbidden) || !pluginsdk.IsHostStatus(err, http.StatusForbidden) {
				t.Fatalf("expected 403 ErrForbidden, got: %v", err)
			}
		})
	}

	// 3. 参数校验（400 / 405）+ 脱敏返回校验
	t.Run("validation_and_sanitization", func(t *testing.T) {
		valGW := &mockSiteUserDataRefreshGateway{
			refreshFn: func(_ context.Context, siteIDs []int64) (*pluginsdk.SiteUserDataRefreshResponse, error) {
				if len(siteIDs) == 1 && siteIDs[0] == 999 {
					return nil, &SiteUserDataRefreshValidationError{Message: "站点 ID 999 不存在"}
				}
				return &pluginsdk.SiteUserDataRefreshResponse{
					Scope:          "sites",
					RequestedCount: 2,
					SucceededCount: 1,
					FailedCount:    1,
					RefreshedAt:    "2026-12-30T08:00:00Z",
					Results: []pluginsdk.SiteUserDataRefreshSiteResult{
						{SiteID: 2, OK: false, ErrorCode: "raw cookie=mock-secret-leak"},
						{SiteID: 1, OK: true, ErrorCode: "should-be-cleared"},
					},
				}, nil
			},
		}
		mgr, cli, token := newTestSiteUserDataManager(
			t,
			valGW,
			[]string{pluginsdk.PermSiteUserDataRefresh},
			[]string{pluginsdk.PermSiteUserDataRefresh},
		)
		handler := mgr.buildHostBridgeHandler()

		// GET -> 405
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/sites/user-data/refresh", nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET expected 405, got %d", rec.Code)
		}

		// 非法 JSON -> 400
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/sites/user-data/refresh", bytes.NewBufferString("{bad"))
		req.Header.Set(pluginsdk.HeaderPluginToken, token)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad JSON expected 400, got %d", rec.Code)
		}

		// 非正数 ID -> 400
		_, err := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{SiteIDs: []int64{1, 0}})
		if !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("non-positive site_id expected 400, got: %v", err)
		}

		// 超过上限 50 -> 400
		tooMany := make([]int64, 51)
		for i := range tooMany {
			tooMany[i] = int64(i + 1)
		}
		_, err = cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{SiteIDs: tooMany})
		if !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("over limit expected 400, got: %v", err)
		}

		// 业务校验失败（站点不存在）-> 400，且不污染冷却窗
		_, err = cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{SiteIDs: []int64{999}})
		if !pluginsdk.IsHostStatus(err, http.StatusBadRequest) {
			t.Fatalf("validation error expected 400, got: %v", err)
		}

		// 正常返回强制脱敏非白名单 error_code
		resp, err := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{SiteIDs: []int64{2, 1, 2}})
		if err != nil {
			t.Fatalf("expected 200 OK, got: %v", err)
		}
		if len(resp.Results) != 2 || resp.Results[0].SiteID != 1 || resp.Results[0].ErrorCode != "" ||
			resp.Results[1].SiteID != 2 || resp.Results[1].ErrorCode != pluginsdk.SiteUserDataErrorUnknown {
			t.Fatalf("response sanitization mismatch: %+v", resp.Results)
		}
	})

	// 4. 冷却限流（429 + Retry-After）+ Singleflight 并发合并
	t.Run("cooldown_and_singleflight", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		sfGW := &mockSiteUserDataRefreshGateway{
			refreshFn: func(_ context.Context, siteIDs []int64) (*pluginsdk.SiteUserDataRefreshResponse, error) {
				n := calls.Add(1)
				if n == 1 {
					close(started)
					<-release
				}
				return &pluginsdk.SiteUserDataRefreshResponse{
					Scope:          "all",
					RequestedCount: 2,
					SucceededCount: 2,
					RefreshedAt:    "2026-12-30T08:00:00Z",
					Results: []pluginsdk.SiteUserDataRefreshSiteResult{
						{SiteID: 1, OK: true},
						{SiteID: 2, OK: true},
					},
				}, nil
			},
		}
		mgr, cli, _ := newTestSiteUserDataManager(
			t,
			sfGW,
			[]string{pluginsdk.PermSiteUserDataRefresh},
			[]string{pluginsdk.PermSiteUserDataRefresh},
		)

		// 注入可控时钟与短冷却窗口
		nowMu := sync.Mutex{}
		curTime := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
		guard := mgr.ensureSiteUserDataRefreshGuard()
		guard.allCooldown = 120 * time.Second
		guard.siteCooldown = 30 * time.Second
		guard.nowFunc = func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curTime
		}

		// 两个并发全量请求应被 singleflight 合并为 1 次底层调用
		var wg sync.WaitGroup
		resCh := make(chan *pluginsdk.SiteUserDataRefreshResponse, 2)
		errCh := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			r, e := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{})
			if e != nil {
				errCh <- e
				return
			}
			resCh <- r
		}()
		<-started
		secondStarted := make(chan struct{})
		go func() {
			defer wg.Done()
			close(secondStarted)
			r, e := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{})
			if e != nil {
				errCh <- e
				return
			}
			resCh <- r
		}()
		<-secondStarted
		// 给第二个 UDS 请求充足窗口挂入 singleflight 后再释放，避免高负载 CI 下竞态错过合并
		time.Sleep(150 * time.Millisecond)
		close(release)
		wg.Wait()
		close(errCh)
		close(resCh)

		for e := range errCh {
			t.Fatalf("concurrent singleflight failed: %v", e)
		}
		if calls.Load() != 1 {
			t.Fatalf("singleflight must execute underlying refresh once, got %d", calls.Load())
		}
		coalescedSeen := false
		for r := range resCh {
			if r.Coalesced {
				coalescedSeen = true
			}
		}
		if !coalescedSeen {
			t.Fatal("expected one concurrent caller to observe coalesced=true")
		}

		// 冷却期内再次请求全量 -> 429 + RetryAfter ~ 120s
		_, err := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{})
		if !pluginsdk.IsRateLimited(err) || pluginsdk.RateLimitRetryAfter(err) <= 0 {
			t.Fatalf("expected 429 HostRateLimitError during all cooldown, got: %v", err)
		}
		// 刚全量刷完的站点 1 在单站冷却窗内请求 -> 也应返回 429
		_, err = cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{SiteIDs: []int64{1}})
		if !pluginsdk.IsRateLimited(err) {
			t.Fatalf("expected 429 for site 1 right after all refresh, got: %v", err)
		}

		// 拨快时钟 31 秒：单站冷却解除，全量仍在冷却中
		nowMu.Lock()
		curTime = curTime.Add(31 * time.Second)
		nowMu.Unlock()
		if _, err := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{}); !pluginsdk.IsRateLimited(err) {
			t.Fatalf("all refresh should still be in cooldown at +31s, got: %v", err)
		}
		if _, err := cli.RefreshSiteUserData(context.Background(), pluginsdk.SiteUserDataRefreshRequest{SiteIDs: []int64{1}}); err != nil {
			t.Fatalf("site 1 refresh should succeed after 30s cooldown, got: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 total calls after cooldown expiry, got %d", calls.Load())
		}
	})
}

func TestIssue590_SiteUserDataRefreshedEvent_SanitizeAndPermissionGate(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:  filepath.Join(tmpDir, "plugins"),
		ConfigDir:   tmpDir,
		RunDir:      filepath.Join(tmpDir, "run"),
		CoreVersion: "v1.0.16",
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	// 1. 宿主事件脱敏投影：严禁泄露 domain/url/cookie/err_msg 等非白名单字段
	ev, ok := mgr.convertDomainEvent(domain.Event{
		Type: domain.EventSiteUserDataRefreshed,
		Payload: map[string]any{
			"scope":           "all",
			"site_ids":        []int64{20, 10, 20, -1, 0},
			"succeeded_count": 2,
			"failed_count":    1,
			"trigger":         "scheduler",
			"refreshed_at":    "2026-12-30T08:00:00Z",
			"domain":          "private-site.example.test",
			"url":             "https://private-site.example.test/?passkey=mock-secret",
			"cookie":          "uid=1; pass=mock-cookie",
			"err_msg":         "raw upstream error trace",
		},
	})
	if !ok {
		t.Fatal("convertDomainEvent should accept site.userdata.refreshed")
	}
	raw, _ := json.Marshal(ev.Payload)
	for _, leak := range []string{"private-site.example.test", "mock-secret", "mock-cookie", "raw upstream error"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("site.userdata.refreshed event leaked %q: %s", leak, string(raw))
		}
	}
	if ev.Payload["scope"] != "all" || ev.Payload["trigger"] != "scheduler" {
		t.Fatalf("unexpected sanitized event payload: %+v", ev.Payload)
	}

	// 2. 权限门禁：仅同时声明并获授 site:userdata:read 的运行中插件可收到事件
	makePlugin := func(id string, manifestPerms, grantedPerms []string) (*managedPlugin, chan pluginsdk.PluginEvent) {
		ch := make(chan pluginsdk.PluginEvent, 4)
		mp := &managedPlugin{
			state:   StateRunning,
			enabled: true,
			runtime: &binaryRuntime{},
			eventCh: ch,
			manifest: pluginsdk.Manifest{
				APIVersion:  pluginsdk.CurrentAPIVersion,
				Runtime:     pluginsdk.RuntimeBinary,
				ID:          id,
				Permissions: manifestPerms,
				Events:      []string{pluginsdk.EventSiteUserDataRefreshed},
			},
			grants: &PluginGrantRecord{
				PluginID: id,
				Granted:  grantedPerms,
			},
		}
		return mp, ch
	}

	mpAuthorized, chAuth := makePlugin("AuthorizedPlugin", []string{pluginsdk.PermSiteUserDataRead}, []string{pluginsdk.PermSiteUserDataRead})
	mpNoPerm, chNoPerm := makePlugin("NoPermPlugin", []string{pluginsdk.PermSiteRead}, []string{pluginsdk.PermSiteRead})
	mpNotGranted, chNotGranted := makePlugin("NotGrantedPlugin", []string{pluginsdk.PermSiteUserDataRead}, nil)

	mgr.mu.Lock()
	mgr.plugins["authorizedplugin"] = mpAuthorized
	mgr.plugins["nopermplugin"] = mpNoPerm
	mgr.plugins["notgrantedplugin"] = mpNotGranted
	mgr.mu.Unlock()

	mgr.EnqueueEvent(ev)

	select {
	case got := <-chAuth:
		if got.Type != pluginsdk.EventSiteUserDataRefreshed {
			t.Fatalf("unexpected event type: %q", got.Type)
		}
	default:
		t.Fatal("authorized plugin must receive site.userdata.refreshed")
	}
	if len(chNoPerm) != 0 {
		t.Fatal("plugin without site:userdata:read must not receive site.userdata.refreshed")
	}
	if len(chNotGranted) != 0 {
		t.Fatal("plugin with ungranted site:userdata:read must not receive site.userdata.refreshed")
	}

	// 3. 禁止插件通过 /host/v1/events/emit 伪造宿主保留事件 site.userdata.refreshed
	if !isHostReservedEvent(pluginsdk.EventSiteUserDataRefreshed) {
		t.Fatal("site.userdata.refreshed must be host-reserved")
	}
	if _, err := mgr.validatePluginEmitEvent(mpAuthorized, pluginsdk.EventSiteUserDataRefreshed); err == nil {
		t.Fatal("plugin must not be allowed to emit site.userdata.refreshed")
	}
}

func TestIssue590_EnsureSiteUserDataRefreshGuard_ConcurrentLazyInit(t *testing.T) {
	// 非 NewManager 构造的零值 Manager 下并发调用 ensureSiteUserDataRefreshGuard 必须无 DATA RACE 且返回同一实例
	m := &Manager{}
	const goroutines = 16
	results := make([]*siteUserDataRefreshGuard, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = m.ensureSiteUserDataRefreshGuard()
		}(i)
	}
	wg.Wait()
	if results[0] == nil {
		t.Fatal("ensureSiteUserDataRefreshGuard returned nil")
	}
	for i := 1; i < goroutines; i++ {
		if results[i] != results[0] {
			t.Fatalf("concurrent lazy init returned different guard instances: idx=%d", i)
		}
	}
}
