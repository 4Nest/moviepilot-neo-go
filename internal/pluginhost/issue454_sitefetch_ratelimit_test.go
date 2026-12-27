package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type rateLimitCallRecord struct {
	domain        string
	limitInterval int
	limitCount    int
	limitSeconds  int
	maxWait       time.Duration
}

type rateLimitHitRecord struct {
	domain     string
	retryAfter time.Duration
	reason     string
}

type mockRateLimitedSiteProvider struct {
	mu           sync.Mutex
	sites        []pluginsdk.SiteSummary
	profiles     map[int64]*SiteFetchProfile
	waitCalls    []rateLimitCallRecord
	recordHits   []rateLimitHitRecord
	rateLogs     map[string][]time.Time
	cooldowns    map[string]time.Time
	now          time.Time
	customWaitFn func(domain string, limitInterval, limitCount, limitSeconds int, maxWait time.Duration) (bool, string, time.Duration)
}

func newMockRateLimitedSiteProvider() *mockRateLimitedSiteProvider {
	return &mockRateLimitedSiteProvider{
		profiles:  make(map[int64]*SiteFetchProfile),
		rateLogs:  make(map[string][]time.Time),
		cooldowns: make(map[string]time.Time),
		now:       time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC),
	}
}

func (m *mockRateLimitedSiteProvider) ListSites(_ context.Context) ([]pluginsdk.SiteSummary, error) {
	return m.sites, nil
}

func (m *mockRateLimitedSiteProvider) GetSiteFetchProfile(_ context.Context, siteID int64) (*SiteFetchProfile, error) {
	if p, ok := m.profiles[siteID]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func (m *mockRateLimitedSiteProvider) WaitSiteRateLimit(_ context.Context, domain string, limitInterval, limitCount, limitSeconds int, maxWait time.Duration) (bool, string, time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waitCalls = append(m.waitCalls, rateLimitCallRecord{
		domain:        domain,
		limitInterval: limitInterval,
		limitCount:    limitCount,
		limitSeconds:  limitSeconds,
		maxWait:       maxWait,
	})
	if m.customWaitFn != nil {
		return m.customWaitFn(domain, limitInterval, limitCount, limitSeconds, maxWait)
	}
	if until, ok := m.cooldowns[domain]; ok && m.now.Before(until) {
		rem := until.Sub(m.now)
		if rem > maxWait {
			return true, "站点处于 HTTP 429 限流冷却中", rem
		}
	}
	logs := m.rateLogs[domain]
	if limitInterval > 0 && limitCount > 0 {
		cutoff := m.now.Add(-time.Duration(limitInterval) * time.Second)
		kept := logs[:0]
		for _, ts := range logs {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		logs = kept
	}
	var wait time.Duration
	reason := ""
	if limitSeconds > 0 && len(logs) > 0 {
		nextAllowed := logs[len(logs)-1].Add(time.Duration(limitSeconds) * time.Second)
		if nextAllowed.After(m.now) {
			wait = nextAllowed.Sub(m.now)
			reason = "触发站点最小请求间隔流控"
		}
	}
	if limitInterval > 0 && limitCount > 0 && len(logs) >= limitCount {
		oldest := logs[len(logs)-limitCount]
		nextAllowed := oldest.Add(time.Duration(limitInterval) * time.Second)
		if nextAllowed.After(m.now) && nextAllowed.Sub(m.now) > wait {
			wait = nextAllowed.Sub(m.now)
			reason = "触发站点时间窗口次数流控"
		}
	}
	if wait > 0 {
		m.rateLogs[domain] = logs
		return true, reason, wait
	}
	m.rateLogs[domain] = append(logs, m.now)
	return false, "", 0
}

func (m *mockRateLimitedSiteProvider) RecordSiteRateLimit(_ context.Context, domain string, retryAfter time.Duration, reason string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordHits = append(m.recordHits, rateLimitHitRecord{
		domain:     domain,
		retryAfter: retryAfter,
		reason:     reason,
	})
	backoff := 60 * time.Second
	if retryAfter > backoff {
		backoff = retryAfter
	}
	m.cooldowns[domain] = m.now.Add(backoff)
	return backoff
}

func startRateLimitTestBridge(t *testing.T, granted []string, sites SiteGateway) (*Manager, *pluginsdk.HostClient, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	token := "test-issue454-token"

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Sites: sites,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "SiteRateLimitTest",
			Name:        "SiteRateLimitTest",
			Version:     "1.0.0",
			Binary:      "site-ratelimit-test",
			Permissions: granted,
		},
		grants: &PluginGrantRecord{
			PluginID: "SiteRateLimitTest",
			Version:  "1.0.0",
			Granted:  granted,
		},
	}
	mgr.mu.Lock()
	mgr.plugins["SiteRateLimitTest"] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()

	cleanup := func() {
		_ = mgr.Shutdown(context.Background())
	}
	return mgr, pluginsdk.NewHostClient(mgr.hostSocketPath, token), cleanup
}

func TestIssue454_CapabilitiesAndSitesLimitProjection(t *testing.T) {
	provider := newMockRateLimitedSiteProvider()
	provider.sites = []pluginsdk.SiteSummary{
		{
			ID:            1,
			Name:          "AlphaSite",
			Domain:        "alpha.example.test",
			Enabled:       true,
			Schema:        "NexusPhp",
			HasCookie:     true,
			LimitInterval: 3600,
			LimitCount:    25,
			LimitSeconds:  20,
		},
		{
			ID:            2,
			Name:          "NoLimitSite",
			Domain:        "nolimit.example.test",
			Enabled:       true,
			LimitInterval: -5,
			LimitCount:    0,
			LimitSeconds:  -1,
		},
	}

	_, client, cleanup := startRateLimitTestBridge(t, []string{pluginsdk.PermSiteRead}, provider)
	defer cleanup()

	caps, err := client.GetHostCapabilities(context.Background())
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureSiteRateLimit) {
		t.Fatalf("expected capability %q in %v", pluginsdk.HostFeatureSiteRateLimit, caps.Features)
	}

	sites, err := client.ListSites(context.Background())
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(sites) != 2 {
		t.Fatalf("expected 2 sites, got %d", len(sites))
	}
	if sites[0].LimitInterval != 3600 || sites[0].LimitCount != 25 || sites[0].LimitSeconds != 20 {
		t.Fatalf("site[0] limit projection mismatch: %+v", sites[0])
	}
	if sites[1].LimitInterval != 0 || sites[1].LimitCount != 0 || sites[1].LimitSeconds != 0 {
		t.Fatalf("site[1] negative limits must clamp to 0: %+v", sites[1])
	}

	// 未实现 SiteRateLimiter 的 SiteGateway 不应虚报 site.rate_limit.v1
	plainProvider := &mockSiteFetchProvider{}
	_, plainClient, plainCleanup := startRateLimitTestBridge(t, []string{pluginsdk.PermSiteRead}, plainProvider)
	defer plainCleanup()
	plainCaps, err := plainClient.GetHostCapabilities(context.Background())
	if err != nil {
		t.Fatalf("plain GetHostCapabilities failed: %v", err)
	}
	if plainCaps.HasFeature(pluginsdk.HostFeatureSiteRateLimit) {
		t.Fatalf("provider without SiteRateLimiter must not advertise %q", pluginsdk.HostFeatureSiteRateLimit)
	}
}

func TestIssue454_SiteFetch_RateLimit429AndUpstreamCooldown(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var upstreamHits atomic.Int32
	var return429 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if return429.Load() {
			w.Header().Set("Retry-After", "95")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("slow down"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	provider := newMockRateLimitedSiteProvider()
	provider.profiles[1] = &SiteFetchProfile{
		ID:            1,
		Name:          "AlphaSite",
		Domain:        "alpha.example.test",
		URL:           srv.URL,
		Cookie:        "uid=1; pass=mock",
		LimitInterval: 3600,
		LimitCount:    25,
		LimitSeconds:  20,
		Enabled:       true,
	}
	provider.profiles[2] = &SiteFetchProfile{
		ID:      2,
		Name:    "CooldownSite",
		Domain:  "cooldown.example.test",
		URL:     srv.URL,
		Cookie:  "uid=2; pass=mock",
		Enabled: true,
	}

	mgr, client, cleanup := startRateLimitTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1. 首次 SiteFetch 放行，校验传递了完整 limit 参数
	r1, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 1, URL: "/details.php?id=1"})
	if err != nil {
		t.Fatalf("first SiteFetch failed: %v", err)
	}
	if r1.StatusCode != http.StatusOK || r1.Body != "ok" {
		t.Fatalf("unexpected first response: %+v", r1)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", upstreamHits.Load())
	}

	// 2. 紧随其后的第二次 SiteFetch 触发最小间隔 20s 流控 -> 宿主返回 HTTP 429 + Retry-After + code: rate_limited 且不再命中上游
	handler := mgr.buildHostBridgeHandler()
	reqBody, _ := json.Marshal(pluginsdk.SiteFetchRequest{SiteID: 1, URL: "/details.php?id=2"})
	rawReq := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/sites/fetch", bytes.NewReader(reqBody))
	rawReq.Header.Set(pluginsdk.HeaderPluginToken, "test-issue454-token")
	rawRec := httptest.NewRecorder()
	handler.ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected HTTP 429, got %d: %s", rawRec.Code, rawRec.Body.String())
	}
	if ra := rawRec.Header().Get("Retry-After"); ra != "20" {
		t.Fatalf("expected Retry-After=20, got %q", ra)
	}
	var rlPayload pluginsdk.HostRateLimitErrorResponse
	if err := json.Unmarshal(rawRec.Body.Bytes(), &rlPayload); err != nil {
		t.Fatalf("decode 429 JSON failed: %v", err)
	}
	if rlPayload.Success || rlPayload.Code != pluginsdk.HostErrorCodeRateLimited || rlPayload.RetryAfter != 20 {
		t.Fatalf("unexpected 429 payload: %+v", rlPayload)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("rate-limited request must not reach upstream, hits=%d", upstreamHits.Load())
	}

	// 通过 SDK 客户端调用同样应精确识别 ErrRateLimited 与 RetryAfter
	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 1, URL: "/details.php?id=3"})
	if !pluginsdk.IsRateLimited(err) || !errors.Is(err, pluginsdk.ErrRateLimited) || !pluginsdk.IsHostStatus(err, http.StatusTooManyRequests) {
		t.Fatalf("expected ErrRateLimited/429 from SDK, got: %v", err)
	}
	if gotRA := pluginsdk.RateLimitRetryAfter(err); gotRA != 20*time.Second {
		t.Fatalf("expected SDK RetryAfter=20s, got %v", gotRA)
	}

	// 3. 上游返回 HTTP 429 + Retry-After: 95 -> SiteFetch 保持原响应契约 (StatusCode=429)，同时写入共享冷却窗口并拦截后续请求
	return429.Store(true)
	r429, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 2, URL: "/index.php"})
	if err != nil {
		t.Fatalf("SiteFetch upstream 429 must preserve response contract, got error: %v", err)
	}
	if r429.StatusCode != http.StatusTooManyRequests || r429.Headers["Retry-After"] != "95" {
		t.Fatalf("unexpected upstream 429 response: %+v", r429)
	}
	provider.mu.Lock()
	hitCount := len(provider.recordHits)
	var lastHit rateLimitHitRecord
	if hitCount > 0 {
		lastHit = provider.recordHits[hitCount-1]
	}
	provider.mu.Unlock()
	if hitCount != 1 || lastHit.domain != "cooldown.example.test" || lastHit.retryAfter != 95*time.Second {
		t.Fatalf("expected RecordSiteRateLimit(cooldown.example.test, 95s), got count=%d last=%+v", hitCount, lastHit)
	}

	hitsBeforeBlocked := upstreamHits.Load()
	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 2, URL: "/index.php"})
	if !pluginsdk.IsRateLimited(err) {
		t.Fatalf("subsequent SiteFetch during 429 cooldown must fail with ErrRateLimited, got: %v", err)
	}
	if gotRA := pluginsdk.RateLimitRetryAfter(err); gotRA != 95*time.Second {
		t.Fatalf("expected cooldown RetryAfter=95s, got %v", gotRA)
	}
	if upstreamHits.Load() != hitsBeforeBlocked {
		t.Fatalf("cooldown must block outbound request, hits before=%d after=%d", hitsBeforeBlocked, upstreamHits.Load())
	}
}

func TestIssue454_FetchSiteTorrent_MultiStepMTorrentAndUpstream429(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	validTorrent := buildValidMockTorrentBytes()

	t.Run("mtorrent two-step calls WaitRateLimit before each outbound step", func(t *testing.T) {
		var step1Hits, step2Hits atomic.Int32
		dlNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			step2Hits.Add(1)
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validTorrent)
		}))
		defer dlNode.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			step1Hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": dlNode.URL + "/dl/1001.torrent?token=mock-ephemeral",
			})
		}))
		defer apiSrv.Close()

		provider := newMockRateLimitedSiteProvider()
		provider.profiles[10] = &SiteFetchProfile{
			ID:            10,
			Name:          "MockMT",
			Domain:        "mt.example.test",
			URL:           apiSrv.URL,
			APIURL:        apiSrv.URL + "/api",
			Schema:        "MTorrent",
			APIKey:        "mock-mt-key",
			LimitInterval: 3600,
			LimitCount:    2,
			LimitSeconds:  0,
			Enabled:       true,
		}
		_, client, cleanup := startRateLimitTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		// 第一次完整两步（LimitCount=2 刚好够换票 + 下载两步）
		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    10,
			TorrentID: "1001",
		})
		if err != nil {
			t.Fatalf("first MTorrent FetchSiteTorrent failed: %v", err)
		}
		if !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("torrent bytes mismatch")
		}
		if step1Hits.Load() != 1 || step2Hits.Load() != 1 {
			t.Fatalf("expected 1 exchange + 1 download hit, got %d/%d", step1Hits.Load(), step2Hits.Load())
		}
		provider.mu.Lock()
		waitCount := len(provider.waitCalls)
		provider.mu.Unlock()
		if waitCount != 2 {
			t.Fatalf("expected 2 WaitSiteRateLimit calls (step1 + step2), got %d", waitCount)
		}

		// 第二次请求因窗口配额已满被流控拦截在 Step 1 前
		_, err = client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    10,
			TorrentID: "1002",
		})
		if !pluginsdk.IsRateLimited(err) || pluginsdk.RateLimitRetryAfter(err) != 3600*time.Second {
			t.Fatalf("expected 429 rate limited with 3600s retry_after, got err=%v ra=%v", err, pluginsdk.RateLimitRetryAfter(err))
		}
		if step1Hits.Load() != 1 || step2Hits.Load() != 1 {
			t.Fatalf("rate-limited second call must not hit upstream, got %d/%d", step1Hits.Load(), step2Hits.Load())
		}

		// 若站点只剩 1 次配额（LimitCount=1）：Step 1 换票成功，Step 2 下载前必须被流控拦住且不发出下载请求
		provider.profiles[11] = &SiteFetchProfile{
			ID:            11,
			Name:          "MockMTTight",
			Domain:        "mt-tight.example.test",
			URL:           apiSrv.URL,
			APIURL:        apiSrv.URL + "/api",
			Schema:        "MTorrent",
			APIKey:        "mock-mt-key",
			LimitInterval: 600,
			LimitCount:    1,
			LimitSeconds:  0,
			Enabled:       true,
		}
		_, err = client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    11,
			TorrentID: "1003",
		})
		if !pluginsdk.IsRateLimited(err) || pluginsdk.RateLimitRetryAfter(err) != 600*time.Second {
			t.Fatalf("expected step2 rate limited with 600s retry_after, got err=%v ra=%v", err, pluginsdk.RateLimitRetryAfter(err))
		}
		if step1Hits.Load() != 2 || step2Hits.Load() != 1 {
			t.Fatalf("expected step1=2 and step2 blocked at 1, got %d/%d", step1Hits.Load(), step2Hits.Load())
		}
	})

	t.Run("upstream 429 on exchange or download records cooldown and propagates Retry-After", func(t *testing.T) {
		var dlHits atomic.Int32
		dlNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dlHits.Add(1)
			w.Header().Set("Retry-After", "80")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer dlNode.Close()

		var apiStatus atomic.Int32
		apiStatus.Store(http.StatusTooManyRequests)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if apiStatus.Load() == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "75")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": dlNode.URL + "/dl/2001.torrent?token=mock-step2",
			})
		}))
		defer apiSrv.Close()

		provider := newMockRateLimitedSiteProvider()
		provider.profiles[20] = &SiteFetchProfile{
			ID:      20,
			Name:    "MockMT429Step1",
			Domain:  "mt-step1.example.test",
			URL:     apiSrv.URL,
			APIURL:  apiSrv.URL + "/api",
			Schema:  "MTorrent",
			APIKey:  "mock-mt-key",
			Enabled: true,
		}
		provider.profiles[21] = &SiteFetchProfile{
			ID:      21,
			Name:    "MockMT429Step2",
			Domain:  "mt-step2.example.test",
			URL:     apiSrv.URL,
			APIURL:  apiSrv.URL + "/api",
			Schema:  "MTorrent",
			APIKey:  "mock-mt-key",
			Enabled: true,
		}

		mgr, client, cleanup := startRateLimitTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		// Step 1 上游 429 -> 返回 HTTP 429 + Retry-After: 75，记录共享冷却且不发 Step 2
		handler := mgr.buildHostBridgeHandler()
		body1, _ := json.Marshal(pluginsdk.SiteFetchTorrentRequest{SiteID: 20, TorrentID: "2001"})
		rec1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodPost, "http://plugin-host/host/v1/sites/fetch-torrent", bytes.NewReader(body1))
		req1.Header.Set(pluginsdk.HeaderPluginToken, "test-issue454-token")
		handler.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusTooManyRequests || rec1.Header().Get("Retry-After") != "75" {
			t.Fatalf("expected step1 429 with Retry-After=75, got code=%d ra=%q body=%s", rec1.Code, rec1.Header().Get("Retry-After"), rec1.Body.String())
		}
		if dlHits.Load() != 0 {
			t.Fatalf("step1 429 must not call step2 download node")
		}

		// Step 2 上游 429 -> SDK 解析为 ErrRateLimited 且 RetryAfter=80s，且后续请求被共享冷却拦截
		apiStatus.Store(http.StatusOK)
		_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    21,
			TorrentID: "2002",
		})
		if !pluginsdk.IsRateLimited(err) || pluginsdk.RateLimitRetryAfter(err) != 80*time.Second {
			t.Fatalf("expected step2 429 with RetryAfter=80s, got err=%v ra=%v", err, pluginsdk.RateLimitRetryAfter(err))
		}
		if dlHits.Load() != 1 {
			t.Fatalf("expected 1 step2 hit, got %d", dlHits.Load())
		}

		// 再次请求 mt-step2.example.test 应直接命中共享冷却被拦在 Step 1 前
		_, err = client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    21,
			TorrentID: "2003",
		})
		if !pluginsdk.IsRateLimited(err) || pluginsdk.RateLimitRetryAfter(err) != 80*time.Second {
			t.Fatalf("expected cached cooldown 429 with RetryAfter=80s, got err=%v ra=%v", err, pluginsdk.RateLimitRetryAfter(err))
		}
		if dlHits.Load() != 1 {
			t.Fatalf("cooldown must prevent further download attempts, dlHits=%d", dlHits.Load())
		}

		// 验证非零整数 Retry-After 格式合法
		if sec, convErr := strconv.Atoi(rec1.Header().Get("Retry-After")); convErr != nil || sec != 75 {
			t.Fatalf("invalid Retry-After header: %q", rec1.Header().Get("Retry-After"))
		}
		if !strings.Contains(err.Error(), "冷却") {
			t.Fatalf("expected cooldown reason in error message, got: %v", err)
		}
	})
}
