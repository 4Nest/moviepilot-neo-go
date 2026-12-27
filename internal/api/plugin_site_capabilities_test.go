package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestPluginSiteAdapter_SunnyPT_SummaryAndFetchProfile(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	saved, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "Sunny",
		Domain:   "sunnypt.top",
		URL:      "https://sunnypt.top/",
		APIKey:   "sunny-secret-key-xyz",
		Cookie:   "cookie-secret-abc",
		Token:    "token-secret-def",
		IsActive: true,
	})
	if err != nil || saved == nil || saved.ID <= 0 {
		t.Fatalf("UpsertSite failed: saved=%+v err=%v", saved, err)
	}
	siteID := saved.ID

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry failed: %v", err)
	}
	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:           database,
		SiteRegistry: reg,
	})

	sites, err := caps.Sites.ListSites(ctx)
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("期望 1 个站点，实际 %d", len(sites))
	}
	s := sites[0]
	if s.Schema != "SunnyPT" || !s.SupportsAPI || s.APIURLHost != "api.sunnypt.top" || !s.HasAPIKey || !s.HasCookie {
		t.Fatalf("SiteSummary 字段不符合预期: %+v", s)
	}
	rawJSON, _ := json.Marshal(s)
	for _, secret := range []string{"sunny-secret-key-xyz", "cookie-secret-abc", "token-secret-def"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("SiteSummary 严禁泄露任何凭据明文: %s", string(rawJSON))
		}
	}

	provider, ok := caps.Sites.(pluginhost.SiteProfileProvider)
	if !ok {
		t.Fatal("caps.Sites 未实现 pluginhost.SiteProfileProvider")
	}
	prof, err := provider.GetSiteFetchProfile(ctx, siteID)
	if err != nil || prof == nil {
		t.Fatalf("GetSiteFetchProfile failed: prof=%+v err=%v", prof, err)
	}
	if prof.Schema != "SunnyPT" || prof.APIURL != "https://api.sunnypt.top/api/v1/mp" || prof.APIKey != "sunny-secret-key-xyz" {
		t.Fatalf("SiteFetchProfile 字段不符合预期: %+v", prof)
	}
}

func TestIssue431_PluginSiteAdapter_SupportsAPI_And_RSSNeverLeaksInSummary(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	const (
		rssSecret = "MockUnit3DRssSecretKey_001"
		pkSecret  = "MockNexusPasskeySecret_002"
	)
	savedNexus, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "MockNexus",
		Domain:   "mock-nexus.example.com",
		URL:      "https://mock-nexus.example.com/",
		RSS:      "https://mock-nexus.example.com/torrentrss.php?rows=50&passkey=" + pkSecret,
		Cookie:   "uid=1; pass=mock-cookie-secret",
		IsActive: true,
	})
	if err != nil || savedNexus == nil {
		t.Fatalf("UpsertSite nexus failed: %v", err)
	}
	savedUnit3D, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "MockUnit3D",
		Domain:   "mock-unit3d.example.com",
		URL:      "https://mock-unit3d.example.com/",
		RSS:      "https://mock-unit3d.example.com/rss/12." + rssSecret,
		Cookie:   "session=mock-u3d-secret",
		IsActive: true,
	})
	if err != nil || savedUnit3D == nil {
		t.Fatalf("UpsertSite unit3d failed: %v", err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB: database,
	})
	sites, err := caps.Sites.ListSites(ctx)
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(sites) != 2 {
		t.Fatalf("期望 2 个站点，实际 %d", len(sites))
	}
	rawJSON, _ := json.Marshal(sites)
	for _, secret := range []string{rssSecret, pkSecret, "mock-cookie-secret", "mock-u3d-secret", "torrentrss.php", "/rss/12."} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("SiteSummary 严禁泄露 RSS URL 或任何凭据明文 %q: %s", secret, string(rawJSON))
		}
	}
	for _, s := range sites {
		if !s.RSS || s.SupportsAPI {
			t.Fatalf("未匹配 API Schema 的自定义占位站点预期 RSS=true, SupportsAPI=false，实际: %+v", s)
		}
	}

	provider, ok := caps.Sites.(pluginhost.SiteProfileProvider)
	if !ok {
		t.Fatal("caps.Sites 未实现 pluginhost.SiteProfileProvider")
	}
	profU3D, err := provider.GetSiteFetchProfile(ctx, savedUnit3D.ID)
	if err != nil || profU3D == nil {
		t.Fatalf("GetSiteFetchProfile unit3d failed: prof=%+v err=%v", profU3D, err)
	}
	if profU3D.RSS != "https://mock-unit3d.example.com/rss/12."+rssSecret {
		t.Fatalf("宿主内部 SiteFetchProfile 应保留 RSS URL 供内存提取 rsskey，实际: %q", profU3D.RSS)
	}
}
