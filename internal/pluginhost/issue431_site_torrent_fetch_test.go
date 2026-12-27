package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func buildValidMockTorrentBytes() []byte {
	// 含典型非 UTF-8 piece 字节的合法 bencode .torrent 载荷（含 0xff/0xfe/0x80/0x00 与非法多字节序列）
	pieceBytes := []byte{
		0xff, 0xfe, 0x80, 0x00, 0x9a, 0xc3, 0x28, 0xa0, 0xa1, 0xe2,
		0x28, 0xa1, 0xf0, 0x28, 0x8c, 0xbc, 0x81, 0x7f, 0xde, 0xad,
	}
	payload := append(
		[]byte("d8:announce34:https://mock-nexus.example.com/ann4:infod6:lengthi4096e4:name12:mock-vid.mkv12:piece lengthi16384e6:pieces20:"),
		pieceBytes...,
	)
	return append(payload, []byte("ee")...)
}

func TestIssue431_SiteSummarySupportsAPI_MatchesResolveSiteAPIAuth_AndSanitizes(t *testing.T) {
	// 1. Single Source of Truth：SchemaSupportsAPI 必须与 resolveSiteAPIAuth 行为 100% 一致
	schemas := []string{
		"SunnyPT", "sunnypt", "MTorrent", "HDDolby", "PigGo", "Unit3D",
		"RousiPro", "HDArea", "FluxTorrent", "ColaPT", "Gazelle",
		"NexusPhp", "TorrentLeech", "CustomWeb", "", "   ",
	}
	for _, sc := range schemas {
		supports := SchemaSupportsAPI(sc)
		_, _, authErr := resolveSiteAPIAuth(&SiteFetchProfile{
			Schema: sc,
			APIKey: "mock-api-key-val",
			Token:  "mock-token-val",
		})
		if supports && authErr != nil {
			t.Fatalf("schema %q: SchemaSupportsAPI=true 但 resolveSiteAPIAuth 返回错误: %v", sc, authErr)
		}
		if !supports && authErr == nil {
			t.Fatalf("schema %q: SchemaSupportsAPI=false 但 resolveSiteAPIAuth 未拒绝", sc)
		}
		if !supports && authErr != nil && !strings.Contains(authErr.msg, "不支持 API 通道") {
			t.Fatalf("schema %q: 非 API Schema 应返回不支持 API 通道，实际: %q", sc, authErr.msg)
		}
	}

	// 2. SanitizeAPIURLHost 严格仅保留 host，剥离 userinfo/port/path/query/fragment，非法输入 fail-closed
	hostCases := []struct {
		raw  string
		want string
	}{
		{"https://api.mock-mteam.example.com/api/v1?token=secret#frag", "api.mock-mteam.example.com"},
		{"https://user:pass@API.Mock-Unit3D.Example.Com:8443/api/torrents", "api.mock-unit3d.example.com"},
		{"api.mock-nexus.example.com", "api.mock-nexus.example.com"},
		{"api.mock-nexus.example.com:9000", "api.mock-nexus.example.com"},
		{"", ""},
		{"   ", ""},
		{"https://bad host.example.com/api", ""},
	}
	for _, tc := range hostCases {
		if got := SanitizeAPIURLHost(tc.raw); got != tc.want {
			t.Fatalf("SanitizeAPIURLHost(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// 3. /host/v1/sites 白名单投影：强制由单一数据源计算 SupportsAPI，并脱敏 APIURLHost
	provider := &mockSiteFetchProvider{
		sites: []pluginsdk.SiteSummary{
			{
				ID:          1,
				Name:        "MockMTeam",
				Domain:      "mock-mteam.example.com",
				Enabled:     true,
				RSS:         true,
				Schema:      "MTorrent",
				SupportsAPI: false, // 刻意传入错误值，验证 host bridge 强制以单一数据源对齐
				APIURLHost:  "https://user:secret@api.mock-mteam.example.com:8443/api?apikey=LEAK_KEY",
				HasAPIKey:   true,
				HasCookie:   false,
			},
			{
				ID:          2,
				Name:        "MockNexus",
				Domain:      "mock-nexus.example.com",
				Enabled:     true,
				RSS:         true,
				Schema:      "NexusPhp",
				SupportsAPI: true, // 刻意传入错误值，验证 host bridge 纠正为 false
				APIURLHost:  "",
				HasAPIKey:   false,
				HasCookie:   true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteRead}, provider)
	defer cleanup()

	got, err := client.ListSites(context.Background())
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 sites, got %d", len(got))
	}
	if !got[0].SupportsAPI || got[0].APIURLHost != "api.mock-mteam.example.com" {
		t.Fatalf("MockMTeam summary unexpected: %+v", got[0])
	}
	if got[1].SupportsAPI || got[1].APIURLHost != "" {
		t.Fatalf("MockNexus summary unexpected: %+v", got[1])
	}
	rawJSON, _ := json.Marshal(got)
	for _, leak := range []string{"secret", "LEAK_KEY", "user:", "/api", "8443"} {
		if strings.Contains(string(rawJSON), leak) {
			t.Fatalf("SiteSummary JSON 泄露敏感或多余片段 %q: %s", leak, string(rawJSON))
		}
	}

	// 4. Capabilities 宣告 site.fetch_torrent.v1
	caps, err := client.GetHostCapabilities(context.Background())
	if err != nil {
		t.Fatalf("GetHostCapabilities failed: %v", err)
	}
	if !caps.HasFeature(pluginsdk.HostFeatureSiteFetchTorrent) {
		t.Fatalf("expected feature %q in %v", pluginsdk.HostFeatureSiteFetchTorrent, caps.Features)
	}
}

func TestIssue431_FetchSiteTorrent_AllSiteStrategies(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	validTorrent := buildValidMockTorrentBytes()

	// 1. Cookie + download_url（相对路径 & 同站完整 URL）+ 通用 Passkey 补全
	t.Run("cookie download_url and passkey enrichment", func(t *testing.T) {
		var gotCookie, gotUA, gotQuery string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCookie = r.Header.Get("Cookie")
			gotUA = r.Header.Get("User-Agent")
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="mock-release.torrent"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validTorrent)
		}))
		defer srv.Close()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				1: {
					ID:      1,
					Name:    "MockNexusCookie",
					Domain:  "mock-nexus.example.com",
					URL:     srv.URL,
					Schema:  "NexusPhp",
					Cookie:  "uid=101; pass=mock-cookie-secret",
					UA:      "MockAgent/1.0",
					Enabled: true,
				},
				2: {
					ID:      2,
					Name:    "MockNexusPasskeyFromRSS",
					Domain:  "mock-nexus.example.com",
					URL:     srv.URL,
					RSS:     srv.URL + "/torrentrss.php?rows=50&passkey=pk_from_rss_99999",
					Schema:  "NexusPhp",
					Cookie:  "uid=102; pass=mock-cookie-2",
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		// 1a. Cookie + 相对 download_url
		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      1,
			DownloadURL: "/download.php?id=501",
		})
		if err != nil {
			t.Fatalf("FetchSiteTorrent cookie download_url failed: %v", err)
		}
		if !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("decoded torrent bytes mismatch")
		}
		if resp.Filename != "mock-release.torrent" || resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected metadata: filename=%q status=%d", resp.Filename, resp.StatusCode)
		}
		if gotCookie != "uid=101; pass=mock-cookie-secret" || gotUA != "MockAgent/1.0" {
			t.Fatalf("unexpected headers: cookie=%q ua=%q", gotCookie, gotUA)
		}
		if gotQuery != "id=501" {
			t.Fatalf("unexpected query: %q", gotQuery)
		}

		// 1b. 同站完整 download_url + 宿主从 RSS 自动补全 passkey
		resp2, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      2,
			DownloadURL: srv.URL + "/download.php?id=502",
		})
		if err != nil {
			t.Fatalf("FetchSiteTorrent passkey enrichment failed: %v", err)
		}
		if !bytes.Equal(resp2.Data, validTorrent) {
			t.Fatalf("decoded torrent bytes mismatch")
		}
		if !strings.Contains(gotQuery, "id=502") || !strings.Contains(gotQuery, "passkey=pk_from_rss_99999") {
			t.Fatalf("expected passkey auto-enrichment, got query=%q", gotQuery)
		}

		// 1c. 仅传 torrent_id，NexusPHP 通用模板自动构造 download.php?id=...&passkey=...
		resp3, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    2,
			TorrentID: "777",
		})
		if err != nil {
			t.Fatalf("FetchSiteTorrent nexusphp torrent_id failed: %v", err)
		}
		if !bytes.Equal(resp3.Data, validTorrent) {
			t.Fatalf("decoded torrent bytes mismatch")
		}
		if !strings.Contains(gotQuery, "id=777") || !strings.Contains(gotQuery, "passkey=pk_from_rss_99999") {
			t.Fatalf("expected torrent_id + passkey query, got %q", gotQuery)
		}
	})

	// 2. MTorrent API Schema + torrent_id 换票链路（独立下载节点，严禁泄露临时 token URL 和 API Key）
	t.Run("mtorrent api exchange and download", func(t *testing.T) {
		const secretAPIKey = "mt-api-key-secret-abc"
		const secretCookie = "mt-cookie-must-not-send"
		const oneTimeToken = "onetime-token-secret-xyz987"

		var dlNodeGotAPIKey, dlNodeGotCookie, dlNodeGotAuth string
		dlNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dlNodeGotAPIKey = r.Header.Get("x-api-key")
			dlNodeGotCookie = r.Header.Get("Cookie")
			dlNodeGotAuth = r.Header.Get("Authorization")
			if r.URL.Path != "/dl/file.torrent" || r.URL.Query().Get("token") != oneTimeToken {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="mt-8899.torrent"`)
			_, _ = w.Write(validTorrent)
		}))
		defer dlNode.Close()

		var apiGotMethod, apiGotKey, apiGotCookie, apiGotTorrentID string
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiGotMethod = r.Method
			apiGotKey = r.Header.Get("x-api-key")
			apiGotCookie = r.Header.Get("Cookie")
			_ = r.ParseForm()
			apiGotTorrentID = r.FormValue("id")
			if r.URL.Path != "/api/torrent/genDlToken" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "0",
				"message": "SUCCESS",
				"data":    dlNode.URL + "/dl/file.torrent?token=" + oneTimeToken,
			})
		}))
		defer apiSrv.Close()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				10: {
					ID:      10,
					Name:    "MockMTeam",
					Domain:  "mock-mteam.example.com",
					URL:     "https://mock-mteam.example.com",
					APIURL:  apiSrv.URL + "/api",
					Schema:  "MTorrent",
					APIKey:  secretAPIKey,
					Cookie:  secretCookie,
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    10,
			TorrentID: "8899",
		})
		if err != nil {
			t.Fatalf("MTorrent FetchSiteTorrent failed: %v", err)
		}
		if !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("MTorrent decoded torrent bytes mismatch")
		}
		if resp.Filename != "mt-8899.torrent" {
			t.Fatalf("unexpected filename: %q", resp.Filename)
		}
		if apiGotMethod != http.MethodPost || apiGotKey != secretAPIKey || apiGotTorrentID != "8899" {
			t.Fatalf("MTorrent exchange request unexpected: method=%q key=%q id=%q", apiGotMethod, apiGotKey, apiGotTorrentID)
		}
		if apiGotCookie != "" {
			t.Fatalf("MTorrent API 换票请求绝不应发送 Cookie，实际: %q", apiGotCookie)
		}
		if dlNodeGotAPIKey != "" || dlNodeGotCookie != "" || dlNodeGotAuth != "" {
			t.Fatalf("换票后下载节点严禁透传凭据头: apiKey=%q cookie=%q auth=%q", dlNodeGotAPIKey, dlNodeGotCookie, dlNodeGotAuth)
		}
		respJSON, _ := json.Marshal(resp)
		for _, secret := range []string{secretAPIKey, secretCookie, oneTimeToken, dlNode.URL} {
			if strings.Contains(string(respJSON), secret) {
				t.Fatalf("响应中严禁泄露凭据或一次性下载链接 %q", secret)
			}
		}

		// 也验证传相对路径 /torrent/genDlToken?id=... 同样安全走换票流程
		respRel, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      10,
			DownloadURL: "/torrent/genDlToken?id=8899",
		})
		if err != nil || !bytes.Equal(respRel.Data, validTorrent) {
			t.Fatalf("MTorrent 相对路径 genDlToken 换票失败: err=%v", err)
		}
	})

	// 3. UNIT3D 通用框架：从 RSS URL（路径模式 /rss/<uid>.<rsskey> 和 query 模式 ?rsskey=）提取 rsskey 构造下载请求
	t.Run("unit3d rsskey extraction path and query modes", func(t *testing.T) {
		var gotPaths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPaths = append(gotPaths, r.URL.Path)
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		}))
		defer srv.Close()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				20: {
					ID:      20,
					Name:    "MockUnit3DPath",
					Domain:  "mock-unit3d.example.com",
					URL:     srv.URL,
					RSS:     srv.URL + "/rss/42.Unit3DPathKey_998877",
					Schema:  "Unit3d",
					Enabled: true,
				},
				21: {
					ID:      21,
					Name:    "MockUnit3DQuery",
					Domain:  "mock-unit3d.example.com",
					URL:     srv.URL,
					RSS:     srv.URL + "/torrents/rss?rsskey=Unit3DQueryKey_665544",
					Schema:  "Unit3D",
					Enabled: true,
				},
				22: {
					ID:      22,
					Name:    "MockUnit3DCookieOnly",
					Domain:  "mock-unit3d.example.com",
					URL:     srv.URL,
					Schema:  "Unit3d",
					Cookie:  "laravel_session=mock-u3d-cookie",
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		// 3a. 路径模式 /rss/<uid>.<rsskey> + torrent_id
		r1, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    20,
			TorrentID: "12345",
		})
		if err != nil || !bytes.Equal(r1.Data, validTorrent) {
			t.Fatalf("Unit3D path rsskey fetch failed: err=%v", err)
		}
		// 3b. 查询参数模式 ?rsskey=... + download_url 补全 .<rsskey>
		r2, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      21,
			DownloadURL: "/torrents/download/54321",
		})
		if err != nil || !bytes.Equal(r2.Data, validTorrent) {
			t.Fatalf("Unit3D query rsskey enrich failed: err=%v", err)
		}
		// 3c. 无 RSS 回退 Cookie
		r3, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    22,
			TorrentID: "67890",
		})
		if err != nil || !bytes.Equal(r3.Data, validTorrent) {
			t.Fatalf("Unit3D cookie fallback failed: err=%v", err)
		}

		wantPaths := []string{
			"/torrents/download/12345.Unit3DPathKey_998877",
			"/torrents/download/54321.Unit3DQueryKey_665544",
			"/torrents/download/67890",
		}
		if len(gotPaths) != len(wantPaths) {
			t.Fatalf("paths count mismatch: got=%v want=%v", gotPaths, wantPaths)
		}
		for i := range wantPaths {
			if gotPaths[i] != wantPaths[i] {
				t.Fatalf("path[%d] = %q, want %q", i, gotPaths[i], wantPaths[i])
			}
		}
		// 验证响应体绝不回传 rsskey
		for _, r := range []*pluginsdk.SiteFetchTorrentResponse{r1, r2, r3} {
			b, _ := json.Marshal(r)
			if strings.Contains(string(b), "Unit3DPathKey_998877") || strings.Contains(string(b), "Unit3DQueryKey_665544") {
				t.Fatalf("UNIT3D 响应泄露 rsskey: %s", string(b))
			}
		}
	})

	// 4. Gazelle 通用框架：从 RSS 提取 authkey & torrent_pass
	t.Run("gazelle authkey and torrent_pass enrichment", func(t *testing.T) {
		var gotPath, gotQuery string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		}))
		defer srv.Close()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				30: {
					ID:      30,
					Name:    "MockGazelle",
					Domain:  "mock-gazelle.example.com",
					URL:     srv.URL,
					RSS:     srv.URL + "/feeds.php?feed=torrents_all&authkey=gz_auth_111&passkey=gz_pass_222",
					Schema:  "Gazelle",
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    30,
			TorrentID: "3344",
		})
		if err != nil || !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("Gazelle fetch failed: err=%v", err)
		}
		if gotPath != "/torrents.php" ||
			!strings.Contains(gotQuery, "action=download") ||
			!strings.Contains(gotQuery, "id=3344") ||
			!strings.Contains(gotQuery, "authkey=gz_auth_111") ||
			!strings.Contains(gotQuery, "torrent_pass=gz_pass_222") {
			t.Fatalf("Gazelle URL mismatch: path=%q query=%q", gotPath, gotQuery)
		}
	})

	// 5. 自定义无 Schema 站点（Schema == ""）：按 UNIT3D 通用 RSS 形态自动补全 .<rsskey>（无单站硬编码，不泄露密钥）
	t.Run("custom empty schema site generalizes unit3d rsskey for torrent_id and download_url", func(t *testing.T) {
		const customRSSKey = "CustomUnit3DRssKey_8899"
		var gotPaths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPaths = append(gotPaths, r.URL.Path)
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		}))
		defer srv.Close()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				40: {
					ID:      40,
					Name:    "MockCustomUnit3D",
					Domain:  "mock-unit3d.example.com",
					URL:     srv.URL,
					RSS:     srv.URL + "/rss/77." + customRSSKey,
					Schema:  "",
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		r1, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    40,
			TorrentID: "24680",
		})
		if err != nil || !bytes.Equal(r1.Data, validTorrent) {
			t.Fatalf("custom empty schema torrent_id fetch failed: err=%v", err)
		}
		r2, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      40,
			DownloadURL: "/torrents/download/13579",
		})
		if err != nil || !bytes.Equal(r2.Data, validTorrent) {
			t.Fatalf("custom empty schema download_url fetch failed: err=%v", err)
		}

		wantPaths := []string{
			"/torrents/download/24680." + customRSSKey,
			"/torrents/download/13579." + customRSSKey,
		}
		if len(gotPaths) != len(wantPaths) || gotPaths[0] != wantPaths[0] || gotPaths[1] != wantPaths[1] {
			t.Fatalf("custom empty schema paths mismatch: got=%v want=%v", gotPaths, wantPaths)
		}
		for _, r := range []*pluginsdk.SiteFetchTorrentResponse{r1, r2} {
			rawJSON, _ := json.Marshal(r)
			if strings.Contains(string(rawJSON), customRSSKey) {
				t.Fatalf("响应中严禁泄露自定义站点 rsskey: %s", string(rawJSON))
			}
		}
	})

	// 6. Gazelle useAPI 同源与 HTTPS 守卫：webBase 与 apiBase 不同源或明文 HTTP 时绝不发送 Authorization API Key
	t.Run("gazelle useAPI guards same-origin and https before sending API key", func(t *testing.T) {
		const secretGazelleKey = "gazelle-secret-api-key-555"
		var webGotAuth string
		webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			webGotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		}))
		defer webSrv.Close()

		// 6a. 端到端：webBase (webSrv) 与 apiBase (不同 host) 不同源时，绝不把 APIKey 发送给 webBase
		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				50: {
					ID:      50,
					Name:    "MockGazelleCrossOriginAPI",
					Domain:  "mock-gazelle.example.com",
					URL:     webSrv.URL,
					APIURL:  "https://api.mock-gazelle.example.com",
					Schema:  "Gazelle",
					APIKey:  secretGazelleKey,
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    50,
			TorrentID: "9001",
		})
		if err != nil || !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("Gazelle cross-origin fetch failed: err=%v", err)
		}
		if webGotAuth != "" {
			t.Fatalf("Gazelle webBase 与 apiBase 不同源时严禁发送 Authorization API Key，实际收到: %q", webGotAuth)
		}

		// 6b. 单元测试 buildTorrentDownloadURLBySchema 在不同源 / 明文 HTTP / 合法 HTTPS 同源场景下的 useAPI 判定
		prof := &SiteFetchProfile{Schema: "Gazelle", APIKey: secretGazelleKey}
		httpsWeb, _ := url.Parse("https://mock-gazelle.example.com")
		httpWeb, _ := url.Parse("http://mock-gazelle.example.com")
		httpsSameAPI, _ := url.Parse("https://mock-gazelle.example.com/api")
		httpsDiffAPI, _ := url.Parse("https://api.mock-gazelle.example.com")
		httpSameAPI, _ := url.Parse("http://mock-gazelle.example.com/api")

		// 模拟生产环境（非 loopback 测试模式）
		siteFetchAllowLoopbackForTest = false
		defer func() { siteFetchAllowLoopbackForTest = true }()

		if _, useAPI, err := buildTorrentDownloadURLBySchema(context.Background(), httpsWeb, httpsDiffAPI, "gazelle", "10", prof, siteDerivedSecrets{}); err != nil || useAPI {
			t.Fatalf("webBase 与 apiBase 不同 host 时 useAPI 必须为 false，got useAPI=%v err=%v", useAPI, err)
		}
		if _, useAPI, err := buildTorrentDownloadURLBySchema(context.Background(), httpWeb, httpsSameAPI, "gazelle", "10", prof, siteDerivedSecrets{}); err != nil || useAPI {
			t.Fatalf("webBase 为明文 HTTP 而 apiBase 为 HTTPS 时 useAPI 必须为 false，got useAPI=%v err=%v", useAPI, err)
		}
		if _, useAPI, err := buildTorrentDownloadURLBySchema(context.Background(), httpWeb, httpSameAPI, "gazelle", "10", prof, siteDerivedSecrets{}); err != nil || useAPI {
			t.Fatalf("非测试模式下明文 HTTP 目标 useAPI 必须为 false，got useAPI=%v err=%v", useAPI, err)
		}
		if _, useAPI, err := buildTorrentDownloadURLBySchema(context.Background(), httpsWeb, httpsSameAPI, "gazelle", "10", prof, siteDerivedSecrets{}); err != nil || !useAPI {
			t.Fatalf("同源 HTTPS 且无 Cookie/torrent_pass 时 useAPI 应为 true，got useAPI=%v err=%v", useAPI, err)
		}
	})
}

func TestIssue431_FetchSiteTorrent_RejectsInvalidTorrentContent(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html-login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Please login</body></html>"))
		case "/json-err":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":"not allowed"}`))
		case "/empty":
			w.WriteHeader(http.StatusOK)
		case "/bad-bencode":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce10:not-enough"))
		case "/missing-info":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("d8:announce19:https://example.comee"))
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html>403 Forbidden</html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "MockNexus",
				Domain:  "mock-nexus.example.com",
				URL:     srv.URL,
				Schema:  "NexusPhp",
				Cookie:  "uid=1; pass=mock-secret",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	cases := []struct {
		name        string
		downloadURL string
		wantSubstr  string
	}{
		{"HTML login page", "/html-login", "HTML/XML"},
		{"JSON response", "/json-err", "JSON"},
		{"Empty body", "/empty", "空内容"},
		{"Corrupted bencode", "/bad-bencode", "不是有效的 .torrent"},
		{"Bencode dict without info", "/missing-info", "不是有效的 .torrent"},
		{"HTTP 403 page", "/forbidden", "HTTP 403"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
				SiteID:      1,
				DownloadURL: tc.downloadURL,
			})
			if err == nil {
				t.Fatalf("%s 期望被拒绝，但成功返回", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("%s 错误文案期望包含 %q，实际: %v", tc.name, tc.wantSubstr, err)
			}
			if strings.Contains(err.Error(), "mock-secret") {
				t.Fatalf("%s 错误文案泄露了 Cookie: %v", tc.name, err)
			}
		})
	}
}

func TestIssue431_FetchSiteTorrent_SecurityGuards_SSRF_CrossSite_RedirectStrip_And_Redaction(t *testing.T) {
	validTorrent := buildValidMockTorrentBytes()

	// 1. 权限拦截（仅授 site:read 无 site:fetch）
	t.Run("permission denied without site:fetch", func(t *testing.T) {
		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				1: {ID: 1, Name: "MockNexus", Domain: "mock-nexus.example.com", URL: "https://mock-nexus.example.com", Enabled: true},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteRead}, provider)
		defer cleanup()

		_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    1,
			TorrentID: "100",
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("未授权 site:fetch 应返回 ErrForbidden，实际: %v", err)
		}
		if errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("纯权限拦截不应伪装为 ErrPolicyBlocked，实际: %v", err)
		}
	})

	// 2. 站点禁用拦截 & 参数非法拦截
	t.Run("disabled site and invalid params", func(t *testing.T) {
		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				1: {ID: 1, Name: "DisabledSite", Domain: "mock-nexus.example.com", URL: "https://mock-nexus.example.com", Enabled: false},
				2: {ID: 2, Name: "EnabledSite", Domain: "mock-nexus.example.com", URL: "https://mock-nexus.example.com", Enabled: true},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    1,
			TorrentID: "100",
		})
		if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("禁用站点应被安全策略拒绝 (403)，实际: %v", err)
		}

		// 缺少 torrent_id 与 download_url
		if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{SiteID: 2}); err == nil {
			t.Fatal("同时缺少 torrent_id 与 download_url 应报错")
		}
		// 非法 torrent_id（路径穿越）
		if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{SiteID: 2, TorrentID: "../secret"}); err == nil {
			t.Fatal("包含路径穿越的 torrent_id 应报错")
		}
	})

	// 3. 跨站 URL & SSRF 目标拦截（真实 SSRF 守卫启用：siteFetchAllowLoopbackForTest=false）
	t.Run("cross-site URL and SSRF targets blocked", func(t *testing.T) {
		oldHook := siteFetchAllowLoopbackForTest
		siteFetchAllowLoopbackForTest = false
		defer func() { siteFetchAllowLoopbackForTest = oldHook }()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				1: {ID: 1, Name: "MockNexus", Domain: "mock-nexus.example.com", URL: "https://mock-nexus.example.com", Enabled: true},
				2: {ID: 2, Name: "LoopbackSite", Domain: "127.0.0.1", URL: "http://127.0.0.1:18080", Enabled: true},
				3: {ID: 3, Name: "IMDSSite", Domain: "169.254.169.254", URL: "http://169.254.169.254", Enabled: true},
				4: {ID: 4, Name: "PrivateSite", Domain: "10.0.0.5", URL: "http://10.0.0.5", Enabled: true},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		blockedURLs := []string{
			"https://evil.example.com/download.php?id=1",
			"//evil.example.com/download.php?id=1",
			"http://mock-nexus.example.com/download.php?id=1", // HTTPS -> HTTP 降级
			"https://user:pass@mock-nexus.example.com/download.php?id=1",
			"file:///etc/passwd",
			"ftp://mock-nexus.example.com/file.torrent",
		}
		for _, target := range blockedURLs {
			_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
				SiteID:      1,
				DownloadURL: target,
			})
			if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("跨站/非法 URL %q 应返回 ErrPolicyBlocked (403)，实际: %v", target, err)
			}
		}

		for _, siteID := range []int64{2, 3, 4} {
			_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
				SiteID:    siteID,
				TorrentID: "42",
			})
			if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("SSRF 目标 siteID=%d 应返回 ErrPolicyBlocked (403)，实际: %v", siteID, err)
			}
		}
	})

	// 4. 跨 Host 重定向严格剥离 Cookie / X-API-Key / Authorization / Referer（端到端双 Server + 单元测试）
	t.Run("cross-host redirect strips Cookie, APIKey, Authorization and Referer", func(t *testing.T) {
		oldHook := siteFetchAllowLoopbackForTest
		siteFetchAllowLoopbackForTest = true
		defer func() { siteFetchAllowLoopbackForTest = oldHook }()

		var cdnGotCookie, cdnGotAPIKey, cdnGotAuth, cdnGotReferer string
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cdnGotCookie = r.Header.Get("Cookie")
			cdnGotAPIKey = r.Header.Get("X-API-Key")
			cdnGotAuth = r.Header.Get("Authorization")
			cdnGotReferer = r.Header.Get("Referer")
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		}))
		defer cdnSrv.Close()

		siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, cdnSrv.URL+"/cdn/file.torrent", http.StatusFound)
		}))
		defer siteSrv.Close()

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				1: {
					ID:      1,
					Name:    "MockNexusRedirect",
					Domain:  "mock-nexus.example.com",
					URL:     siteSrv.URL,
					Schema:  "NexusPhp",
					Cookie:  "uid=99; pass=must-not-leak-to-cdn",
					Enabled: true,
				},
				2: {
					ID:      2,
					Name:    "MockAPIHostRedirect",
					Domain:  "mock-unit3d.example.com",
					URL:     "https://mock-unit3d.example.com",
					APIURL:  siteSrv.URL + "/api",
					Schema:  "Unit3d",
					APIKey:  "api-key-must-not-leak-to-cdn",
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		// 4a. Cookie 站点跨源重定向到 CDN 节点：下载成功但绝不携带 Cookie / Referer
		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      1,
			DownloadURL: "/download.php?id=10",
		})
		if err != nil || !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("跨源重定向下载失败: err=%v", err)
		}
		if cdnGotCookie != "" || cdnGotAPIKey != "" || cdnGotAuth != "" || cdnGotReferer != "" {
			t.Fatalf("跨源重定向未剥离凭据头: cookie=%q apiKey=%q auth=%q referer=%q",
				cdnGotCookie, cdnGotAPIKey, cdnGotAuth, cdnGotReferer)
		}

		// 4b. API 鉴权通道跨源重定向：下载成功但绝不携带 Authorization / X-API-Key
		cdnGotCookie, cdnGotAPIKey, cdnGotAuth, cdnGotReferer = "", "", "", ""
		resp2, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:      2,
			DownloadURL: siteSrv.URL + "/api/torrents/10/download",
		})
		if err != nil || !bytes.Equal(resp2.Data, validTorrent) {
			t.Fatalf("API 跨源重定向下载失败: err=%v", err)
		}
		if cdnGotCookie != "" || cdnGotAPIKey != "" || cdnGotAuth != "" || cdnGotReferer != "" {
			t.Fatalf("API 跨源重定向未剥离凭据头: cookie=%q apiKey=%q auth=%q referer=%q",
				cdnGotCookie, cdnGotAPIKey, cdnGotAuth, cdnGotReferer)
		}

		// 4c. 直接单元测试不同域名重定向与 HTTPS->HTTP 降级拦截
		originU, _ := url.Parse("https://mock-nexus.example.com/download.php?id=1")
		checker := buildTorrentRedirectChecker(torrentFetchAuthConfig{
			originURL:     originU,
			ua:            "MockUA/1.0",
			useAPIAuth:    true,
			apiAuthHeader: "X-API-Key",
			apiAuthValue:  "secret-api-key",
			cookie:        "secret-cookie",
		})
		// 跨不同域名：必须剥离所有凭据头
		crossReq, _ := http.NewRequest(http.MethodGet, "https://cdn.example.com/t/1.torrent", nil)
		crossReq.Header.Set("Cookie", "secret-cookie")
		crossReq.Header.Set("X-API-Key", "secret-api-key")
		crossReq.Header.Set("Authorization", "Bearer secret-api-key")
		crossReq.Header.Set("Referer", "https://mock-nexus.example.com/")
		prevReq, _ := http.NewRequest(http.MethodGet, originU.String(), nil)
		if err := checker(crossReq, []*http.Request{prevReq}); err != nil {
			t.Fatalf("合法外网跨 host 重定向应放行且剥离凭据，实际报错: %v", err)
		}
		if crossReq.Header.Get("Cookie") != "" ||
			crossReq.Header.Get("X-API-Key") != "" ||
			crossReq.Header.Get("Authorization") != "" ||
			crossReq.Header.Get("Referer") != "" {
			t.Fatalf("跨不同域名重定向未剥离全部敏感头: %+v", crossReq.Header)
		}

		// HTTPS -> HTTP 降级必须拒绝
		downgradeReq, _ := http.NewRequest(http.MethodGet, "http://cdn.example.com/t/1.torrent", nil)
		if err := checker(downgradeReq, []*http.Request{prevReq}); err == nil {
			t.Fatal("HTTPS -> HTTP 重定向降级必须被拒绝")
		}
	})

	// 5. 错误文案严格脱敏（触发真实 *url.Error 网络报错，验证 passkey/rsskey/token/apikey/proxy/cookie 零泄露）
	t.Run("error message redacts rsskey, passkey, token, apikey, cookie and proxy credentials", func(t *testing.T) {
		oldHook := siteFetchAllowLoopbackForTest
		siteFetchAllowLoopbackForTest = true
		defer func() { siteFetchAllowLoopbackForTest = oldHook }()

		// 开启后立即关闭的 server，确保 Go net/http 返回带完整请求 URL 的 *url.Error
		deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		deadURL := deadSrv.URL
		deadSrv.Close()

		const (
			secretRSSKey  = "SecretUnit3DRssKey987654"
			secretPasskey = "SecretNexusPasskey123456"
			secretCookie  = "uid=1; pass=SecretCookieVal"
			secretAPIKey  = "SecretAPIKeyVal777"
		)

		provider := &mockSiteFetchProvider{
			profiles: map[int64]*SiteFetchProfile{
				1: {
					ID:      1,
					Name:    "DeadUnit3D",
					Domain:  "mock-unit3d.example.com",
					URL:     deadURL,
					RSS:     deadURL + "/rss/11." + secretRSSKey,
					Schema:  "Unit3d",
					Cookie:  secretCookie,
					Enabled: true,
				},
				2: {
					ID:      2,
					Name:    "DeadNexus",
					Domain:  "mock-nexus.example.com",
					URL:     deadURL,
					RSS:     deadURL + "/torrentrss.php?passkey=" + secretPasskey,
					Schema:  "NexusPhp",
					Cookie:  secretCookie,
					Enabled: true,
				},
				3: {
					ID:      3,
					Name:    "DeadMTeam",
					Domain:  "mock-mteam.example.com",
					URL:     deadURL,
					APIURL:  deadURL + "/api",
					Schema:  "MTorrent",
					APIKey:  secretAPIKey,
					Enabled: true,
				},
			},
		}
		client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
		defer cleanup()

		for _, tc := range []struct {
			siteID int64
			secret string
		}{
			{1, secretRSSKey},
			{2, secretPasskey},
			{3, secretAPIKey},
		} {
			_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
				SiteID:    tc.siteID,
				TorrentID: "42",
			})
			if err == nil {
				t.Fatalf("siteID=%d 期望网络错误，实际 nil", tc.siteID)
			}
			for _, s := range []string{tc.secret, secretCookie} {
				if strings.Contains(err.Error(), s) {
					t.Fatalf("siteID=%d 错误文案泄露凭据 %q: %v", tc.siteID, s, err)
				}
			}
		}

		// 额外验证 sanitizeSiteFetchErrMsg 对路径型与查询型凭据的正则脱敏
		rawErr := `Get "https://u:p@mock-unit3d.example.com/torrents/download/99.MyPathSecretKey?passkey=PK999&rsskey=RK888&token=TK777&apikey=AK666&torrent_pass=TP555": dial failed`
		cleaned := sanitizeSiteFetchErrMsg(rawErr, nil)
		for _, leak := range []string{"u:p@", "MyPathSecretKey", "PK999", "RK888", "TK777", "AK666", "TP555"} {
			if strings.Contains(cleaned, leak) {
				t.Fatalf("sanitizeSiteFetchErrMsg 未脱敏 %q: %q", leak, cleaned)
			}
		}
	})
}

func TestIssue431_PrivateAPIHTTP_AllowedOnlyWhenExplicitlyWhitelisted(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = false
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	validTorrent := buildValidMockTorrentBytes()
	const (
		secretAPIKey = "private-sim-api-key-999"
		oneTimeToken = "private-sim-onetime-tok-888"
	)

	var dlGotAPIKey, dlGotCookie string
	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/torrent/genDlToken":
			if r.Method != http.MethodPost || r.Header.Get("x-api-key") != secretAPIKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = r.ParseForm()
			if r.FormValue("id") != "43501" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "0",
				"message": "SUCCESS",
				"data":    apiSrv.URL + "/dl/sim-43501.torrent?token=" + oneTimeToken,
			})
		case "/api/ping":
			if r.Header.Get("x-api-key") != secretAPIKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/dl/sim-43501.torrent":
			dlGotAPIKey = r.Header.Get("x-api-key")
			dlGotCookie = r.Header.Get("Cookie")
			if r.URL.Query().Get("token") != oneTimeToken {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/x-bittorrent")
			w.Header().Set("Content-Disposition", `attachment; filename="sim-43501.torrent"`)
			_, _ = w.Write(validTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "SimMTeamLoopback",
				Domain:  "mock-mteam.example.com",
				URL:     apiSrv.URL,
				APIURL:  apiSrv.URL + "/api",
				Schema:  "MTorrent",
				APIKey:  secretAPIKey,
				Cookie:  "sim-cookie-must-not-leak",
				Enabled: true,
			},
			2: {
				ID:      2,
				Name:    "PublicHTTPMTeam",
				Domain:  "mock-mteam.example.com",
				URL:     "http://mock-mteam.example.com",
				APIURL:  "http://mock-mteam.example.com/api",
				Schema:  "MTorrent",
				APIKey:  secretAPIKey,
				Enabled: true,
			},
			3: {
				ID:      3,
				Name:    "UnlistedPrivateMTeam",
				Domain:  "10.0.0.5",
				URL:     "http://10.0.0.5",
				APIURL:  "http://10.0.0.5/api",
				Schema:  "MTorrent",
				APIKey:  secretAPIKey,
				Enabled: true,
			},
			4: {
				ID:      4,
				Name:    "IMDSHTTPMTeam",
				Domain:  "169.254.169.254",
				URL:     "http://169.254.169.254",
				APIURL:  "http://169.254.169.254/api",
				Schema:  "MTorrent",
				APIKey:  secretAPIKey,
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1. 默认（未设置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）：所有 HTTP api_url（含回环与公网）均被 403 拒绝
	t.Run("default without whitelist blocks loopback and public HTTP api_url", func(t *testing.T) {
		t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")
		for _, siteID := range []int64{1, 2, 3} {
			_, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
				SiteID:    siteID,
				TorrentID: "43501",
			})
			if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
				t.Fatalf("未配置白名单时 siteID=%d HTTP api_url 应返回 ErrPolicyBlocked (403)，实际: %v", siteID, err)
			}
		}
		_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
			SiteID: 1,
			Target: pluginsdk.SiteFetchTargetAPI,
			URL:    "/ping",
		})
		if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("未配置白名单时 SiteFetch(TargetAPI) HTTP api_url 应返回 ErrPolicyBlocked (403)，实际: %v", err)
		}
	})

	// 2. 显式设置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES=127.0.0.0/8：
	//    - 命中白名单的 127.0.0.1 HTTP MTorrent 站完成完整两步换票与 .torrent 抓取，且 SiteFetch(TargetAPI) 亦正常放行；
	//    - 公网 HTTP api_url、未命中白名单的 10.0.0.5 以及 IMDS 169.254.169.254 依然被 403 严格拒绝。
	t.Run("explicit whitelist allows matched private HTTP api_url while keeping public and unlisted blocked", func(t *testing.T) {
		t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "127.0.0.0/8")

		resp, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    1,
			TorrentID: "43501",
		})
		if err != nil {
			t.Fatalf("白名单放行 127.0.0.0/8 后 MTorrent 两步换票应成功，实际 err=%v", err)
		}
		if !bytes.Equal(resp.Data, validTorrent) {
			t.Fatalf("换票下载得到的 .torrent 字节不一致")
		}
		if resp.Filename != "sim-43501.torrent" {
			t.Fatalf("unexpected filename: %q", resp.Filename)
		}
		if dlGotAPIKey != "" || dlGotCookie != "" {
			t.Fatalf("换票下载节点严禁携带凭据头: apiKey=%q cookie=%q", dlGotAPIKey, dlGotCookie)
		}

		apiResp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
			SiteID: 1,
			Target: pluginsdk.SiteFetchTargetAPI,
			URL:    "/ping",
		})
		if err != nil || apiResp.StatusCode != http.StatusOK || !strings.Contains(apiResp.Body, `"ok":true`) {
			t.Fatalf("白名单放行 127.0.0.0/8 后 SiteFetch(TargetAPI) 应成功，resp=%+v err=%v", apiResp, err)
		}

		// 公网 HTTP api_url 绝不放宽，依然 403 拒绝
		if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    2,
			TorrentID: "43501",
		}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("公网 HTTP api_url 必须依然被 403 拒绝，实际: %v", err)
		}
		// 未命中白名单的私网段 10.0.0.5 依然 403 拒绝
		if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    3,
			TorrentID: "43501",
		}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("未命中白名单的私网段 10.0.0.5 必须依然被 403 拒绝，实际: %v", err)
		}
		// IMDS 链路本地地址即使误配白名单也绝不放行
		t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "127.0.0.0/8,169.254.0.0/16")
		if _, err := client.FetchSiteTorrent(context.Background(), pluginsdk.SiteFetchTorrentRequest{
			SiteID:    4,
			TorrentID: "43501",
		}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("IMDS 169.254.169.254 必须始终被 403 拒绝，实际: %v", err)
		}
	})
}
