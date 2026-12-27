package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue454_SiteCapabilitiesProfileLimitsAndSharedSentinel(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "test.db"),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	defer database.Close()

	saved1, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:          "AlphaTracker",
		Domain:        "alpha.example.test",
		URL:           "https://alpha.example.test",
		Cookie:        "uid=100; pass=redacted-test-cookie",
		LimitInterval: 3600,
		LimitCount:    25,
		LimitSeconds:  20,
		Timeout:       15,
		IsActive:      true,
	})
	if err != nil {
		t.Fatalf("upsert site 1 failed: %v", err)
	}
	saved2, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:          "ZeroLimitTracker",
		Domain:        "zero.example.test",
		URL:           "https://zero.example.test",
		LimitInterval: 0,
		LimitCount:    0,
		LimitSeconds:  0,
		IsActive:      true,
	})
	if err != nil {
		t.Fatalf("upsert site 2 failed: %v", err)
	}

	sharedSentinel := indexer.NewSiteHealthSentinel(nil)
	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:           database,
		SiteSentinel: sharedSentinel,
	})

	// 1. 验证 GetSiteFetchProfile 正确从 SiteRow 填充 LimitInterval / LimitCount / LimitSeconds
	profileProvider, ok := caps.Sites.(pluginhost.SiteProfileProvider)
	if !ok || profileProvider == nil {
		t.Fatal("caps.Sites must implement pluginhost.SiteProfileProvider")
	}
	prof, err := profileProvider.GetSiteFetchProfile(ctx, saved1.ID)
	if err != nil || prof == nil {
		t.Fatalf("GetSiteFetchProfile failed: prof=%v err=%v", prof, err)
	}
	if prof.LimitInterval != 3600 || prof.LimitCount != 25 || prof.LimitSeconds != 20 {
		t.Fatalf("SiteFetchProfile limits mismatch: got (%d, %d, %d), want (3600, 25, 20)",
			prof.LimitInterval, prof.LimitCount, prof.LimitSeconds)
	}

	// 2. 验证 caps.Sites 实现 SiteRateLimiter 且与宿主共享同一个 SiteHealthSentinel
	limiter, ok := caps.Sites.(pluginhost.SiteRateLimiter)
	if !ok || limiter == nil {
		t.Fatal("caps.Sites must implement pluginhost.SiteRateLimiter")
	}

	// 插件通道写入 429 冷却 -> 宿主共享 SiteHealthSentinel 立即感知
	backoff := limiter.RecordSiteRateLimit(ctx, "alpha.example.test", 90*time.Second, "plugin upstream 429")
	if backoff < 90*time.Second {
		t.Fatalf("expected backoff >= 90s, got %v", backoff)
	}
	rlActive, rlUntil := sharedSentinel.RateLimitedUntil("alpha.example.test")
	if !rlActive || rlUntil == nil {
		t.Fatal("shared SiteHealthSentinel must reflect 429 cooldown recorded via plugin SiteRateLimiter")
	}

	// 宿主共享 SiteHealthSentinel 写入冷却 -> 插件通道 WaitSiteRateLimit 立即被拦截并返回剩余冷却时长
	sharedSentinel.RecordRateLimit(ctx, "zero.example.test", 70*time.Second, "host search 429")
	limited, reason, retryAfter := limiter.WaitSiteRateLimit(ctx, "zero.example.test", 0, 0, 0, 2*time.Second)
	if !limited || !strings.Contains(reason, "429") || retryAfter <= 0 {
		t.Fatalf("expected plugin WaitSiteRateLimit blocked by host 429 cooldown, got limited=%v reason=%q retryAfter=%v", limited, reason, retryAfter)
	}

	// 3. 验证通过真实 Manager / HostBridge 暴露 /host/v1/sites 投影、/host/v1/capabilities 以及 429 拦截契约
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  tmpDir,
		RunDir:     filepath.Join(tmpDir, "run"),
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	features := mgr.HostFeatures()
	hasFeature := false
	for _, f := range features {
		if f == pluginsdk.HostFeatureSiteRateLimit {
			hasFeature = true
			break
		}
	}
	if !hasFeature {
		t.Fatalf("Manager.HostFeatures must include %q, got %v", pluginsdk.HostFeatureSiteRateLimit, features)
	}

	// 通过 ListSites + JSON 编码校验 omitempty 语义与凭据零泄露
	summaries, err := caps.Sites.ListSites(ctx)
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 site summaries, got %d", len(summaries))
	}
	byID := map[int64]pluginsdk.SiteSummary{}
	for _, s := range summaries {
		byID[s.ID] = s
	}
	s1 := byID[saved1.ID]
	if s1.LimitInterval != 3600 || s1.LimitCount != 25 || s1.LimitSeconds != 20 {
		t.Fatalf("SiteSummary[1] limits mismatch: %+v", s1)
	}
	rawS2, _ := json.Marshal(byID[saved2.ID])
	for _, omitKey := range []string{"limit_interval", "limit_count", "limit_seconds"} {
		if strings.Contains(string(rawS2), omitKey) {
			t.Fatalf("zero limit field %q must be omitted by omitempty: %s", omitKey, string(rawS2))
		}
	}
	rawAll, _ := json.Marshal(summaries)
	if strings.Contains(string(rawAll), "redacted-test-cookie") {
		t.Fatalf("SiteSummary leaked cookie: %s", string(rawAll))
	}

	// 4. 验证宿主侧记录的滑动窗口配额会被插件侧共享校验，避免跨链路穿透
	sharedSentinel.ClearState("alpha.example.test")
	if limited, _ := sharedSentinel.WaitRateLimit(ctx, "alpha.example.test", 3600, 25, 20, 0); limited {
		t.Fatal("first host request should pass rate limit")
	}
	// 插件侧紧接着请求同一站点应立即被 20s 最小间隔流控拦截，且返回精确剩余秒数
	limited, reason, retryAfter = limiter.WaitSiteRateLimit(ctx, "alpha.example.test", 3600, 25, 20, 2*time.Second)
	if !limited || retryAfter < 15*time.Second || retryAfter > 21*time.Second {
		t.Fatalf("expected shared sliding window rate limit (~20s), got limited=%v reason=%q retryAfter=%v", limited, reason, retryAfter)
	}

	// 5. 未显式传入 SiteSentinel 时仍应自动装配可用限流器，不会静默失效
	fallbackCaps := NewFullPluginCapabilities(PluginCapabilitiesDeps{DB: database})
	fallbackLimiter, ok := fallbackCaps.Sites.(pluginhost.SiteRateLimiter)
	if !ok || fallbackLimiter == nil {
		t.Fatal("fallback caps.Sites must still implement SiteRateLimiter")
	}
	if lim, _, _ := fallbackLimiter.WaitSiteRateLimit(ctx, "alpha.example.test", 3600, 1, 20, 0); lim {
		t.Fatal("first fallback request should pass")
	}
	if lim, _, ra := fallbackLimiter.WaitSiteRateLimit(ctx, "alpha.example.test", 3600, 1, 20, 0); !lim || ra <= 0 {
		t.Fatalf("second fallback request must be rate limited, got lim=%v ra=%v", lim, ra)
	}
}
