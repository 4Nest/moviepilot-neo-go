package pluginhost

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type pr604BrowseProvider struct {
	sites      []pluginsdk.SiteSummary
	profiles   map[int64]*SiteFetchProfile
	browseResp *pluginsdk.SiteBrowseResponse
	browseReq  pluginsdk.SiteBrowseRequest

	ticket     string
	ticketSite int64
	ticketURL  string
}

func (m *pr604BrowseProvider) ListSites(_ context.Context) ([]pluginsdk.SiteSummary, error) {
	return m.sites, nil
}

func (m *pr604BrowseProvider) GetSiteFetchProfile(_ context.Context, siteID int64) (*SiteFetchProfile, error) {
	if p, ok := m.profiles[siteID]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func (m *pr604BrowseProvider) BrowseSite(_ context.Context, req pluginsdk.SiteBrowseRequest) (*pluginsdk.SiteBrowseResponse, error) {
	m.browseReq = req
	return m.browseResp, nil
}

func (m *pr604BrowseProvider) ResolveSiteBrowseDownloadTicket(ticket string, siteID int64) (string, bool) {
	if m.ticket != "" && ticket == m.ticket && siteID == m.ticketSite {
		return m.ticketURL, true
	}
	return "", false
}

func startPR604Bridge(t *testing.T, provider SiteGateway) (*pluginsdk.HostClient, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	token := "pr604-bridge-token"
	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{Sites: provider})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "PR604Test",
			Name:        "PR604Test",
			Version:     "1.0.0",
			Binary:      "pr604-test",
			Permissions: []string{pluginsdk.PermSiteFetch},
		},
		grants: &PluginGrantRecord{PluginID: "PR604Test", Version: "1.0.0", Granted: []string{pluginsdk.PermSiteFetch}},
	}
	mgr.mu.Lock()
	mgr.plugins["PR604Test"] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()
	return pluginsdk.NewHostClient(mgr.hostSocketPath, token), func() {
		_ = mgr.Shutdown(context.Background())
	}
}

func TestPR604_HostSiteBrowseAndTicketFlow(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	validTorrent := buildValidMockTorrentBytes()
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/x-bittorrent")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(validTorrent)
	}))
	defer srv.Close()

	provider := &pr604BrowseProvider{
		sites: []pluginsdk.SiteSummary{{ID: 1, Name: "Mock", Domain: "mock-nexus.example.com", Enabled: true}},
		profiles: map[int64]*SiteFetchProfile{
			1: {ID: 1, Name: "Mock", Domain: "mock-nexus.example.com", URL: srv.URL, Schema: "NexusPhp", Cookie: "uid=101; pass=x", Enabled: true},
		},
		browseResp: &pluginsdk.SiteBrowseResponse{SiteID: 1, Items: []pluginsdk.SiteBrowseItem{{SiteID: 1, Title: "Browse.Item.1080p", DownloadTicket: "tkt-1", TorrentID: "900"}}},
		ticket:     "tkt-1",
		ticketSite: 1,
		ticketURL:  srv.URL + "/download.php?id=900",
	}
	client, cleanup := startPR604Bridge(t, provider)
	defer cleanup()

	// 1. /host/v1/sites/browse 路由可用并透传参数。
	res, err := client.BrowseSite(context.Background(), pluginsdk.SiteBrowseRequest{SiteID: 1, Keyword: "search", Category: "cat", Page: 2})
	if err != nil {
		t.Fatalf("BrowseSite failed: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].DownloadTicket != "tkt-1" {
		t.Fatalf("unexpected browse response: %+v", res)
	}
	if provider.browseReq.Keyword != "search" || provider.browseReq.Category != "cat" || provider.browseReq.Page != 2 {
		t.Fatalf("browse request not forwarded: %+v", provider.browseReq)
	}

	// 2. download_ticket 解析后由宿主代取种子。
	resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{SiteID: 1, DownloadTicket: "tkt-1"})
	if err != nil {
		t.Fatalf("FetchSiteTorrent by ticket failed: %v", err)
	}
	if !bytes.Equal(resp.Data, validTorrent) {
		t.Fatal("decoded torrent bytes mismatch")
	}
	if !strings.Contains(gotQuery, "id=900") {
		t.Fatalf("resolved ticket URL not used, query=%q", gotQuery)
	}

	// 3. 跨站票据应被拒绝。
	if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{SiteID: 2, DownloadTicket: "tkt-1"}); err == nil {
		t.Fatal("跨站票据应失败")
	}
	// 4. 过期/未签发票据应被拒绝。
	if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{SiteID: 1, DownloadTicket: "tkt-expired"}); err == nil {
		t.Fatal("过期或未签发票据应失败")
	}
}
