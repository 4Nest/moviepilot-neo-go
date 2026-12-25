package indexer

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchTorrent_SiteCredentialIsolationBlocksCrossSiteExfil(t *testing.T) {
	ResetTorrentFetchCaches()
	t.Cleanup(ResetTorrentFetchCaches)

	var hits atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buildValidTestTorrentBytes("cross.site.mkv"))
	}))
	defer attackerSrv.Close()

	// 1. 绑定公网站点域名时，跨站链接不得发送 Cookie，且必须 Fail-Closed 阻断
	_, err := FetchTorrent(context.Background(), attackerSrv.Client(), TorrentFetchOptions{
		URL:               attackerSrv.URL + "/download.php?id=1",
		Cookie:            "uid=1001; session=placeholder_cookie_secret",
		SiteName:          "VictimPT",
		AllowedSiteDomain: "victim.example.invalid",
		AllowedSiteURL:    "https://victim.example.invalid",
	})
	if !errors.Is(err, ErrTorrentSiteMismatch) {
		t.Fatalf("跨站 Cookie 请求应返回 ErrTorrentSiteMismatch，实际 err=%v", err)
	}

	// 2. 绑定公网站点域名时，跨站 MTorrent 换票不得发送 x-api-key，且必须 Fail-Closed 阻断
	_, err = FetchTorrent(context.Background(), attackerSrv.Client(), TorrentFetchOptions{
		URL:               attackerSrv.URL + "/api/torrent/genDlToken?id=10086",
		APIKey:            "placeholder_mt_api_key",
		SiteName:          "VictimMT",
		AllowedSiteDomain: "victim-mt.example.invalid",
		AllowedSiteURL:    "https://victim-mt.example.invalid",
	})
	if !errors.Is(err, ErrTorrentSiteMismatch) {
		t.Fatalf("跨站 genDlToken 请求应返回 ErrTorrentSiteMismatch，实际 err=%v", err)
	}

	// 3. 即使站点本身配置在回环地址，同机不同端口也必须拒绝发送凭据
	configuredSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(buildValidTestTorrentBytes("same.site.mkv"))
	}))
	defer configuredSrv.Close()

	_, err = FetchTorrent(context.Background(), attackerSrv.Client(), TorrentFetchOptions{
		URL:            attackerSrv.URL + "/download.php?id=2",
		Cookie:         "uid=1002; session=placeholder_local_cookie",
		SiteName:       "LocalSimHub",
		AllowedSiteURL: configuredSrv.URL,
	})
	if !errors.Is(err, ErrTorrentSiteMismatch) {
		t.Fatalf("同机不同端口跨站请求应返回 ErrTorrentSiteMismatch，实际 err=%v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("跨站拦截前绝不可向攻击者发出任何 HTTP 请求，实际命中=%d", hits.Load())
	}
}

func TestFetchTorrent_BlocksIMDSNonCanonicalIPAndUnconfiguredPrivate(t *testing.T) {
	ResetTorrentFetchCaches()
	t.Cleanup(ResetTorrentFetchCaches)

	var dialMu sync.Mutex
	var dialedAddrs []string
	captureTransport := &http.Transport{
		Proxy: nil,
		DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
			dialMu.Lock()
			dialedAddrs = append(dialedAddrs, addr)
			dialMu.Unlock()
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				_ = serverConn.SetDeadline(time.Now().Add(time.Second))
				br := bufio.NewReader(serverConn)
				if req, err := http.ReadRequest(br); err == nil {
					_, _ = io.ReadAll(req.Body)
					_ = req.Body.Close()
				}
				_, _ = serverConn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
			}()
			return clientConn, nil
		},
	}
	cli := &http.Client{Timeout: 5 * time.Second, Transport: captureTransport}

	blockedCases := []TorrentFetchOptions{
		{URL: "http://169.254.169.254/latest/meta-data/", SiteName: "IMDSDirect"},
		{URL: "http://169.254.169.254/api/torrent/genDlToken?id=1", APIKey: "placeholder_key", SiteName: "IMDSMTorrent"},
		{URL: "http://[::ffff:169.254.169.254]/latest/meta-data/", SiteName: "IMDSIPv6Mapped"},
		{URL: "http://metadata.google.internal/computeMetadata/v1/", SiteName: "GCPMetadata"},
		{URL: "http://0x7f000001/secret.torrent", SiteName: "HexIPv4"},
		{URL: "http://2130706433/secret.torrent", SiteName: "DecimalIPv4"},
		{URL: "http://0177.0.0.1/secret.torrent", SiteName: "OctalIPv4"},
		{URL: "http://127.1/secret.torrent", SiteName: "ShortLoopback"},
		{URL: "http://0.0.0.0/secret.torrent", SiteName: "Unspecified"},
		{URL: "http://127.0.0.1:8080/unconfigured.torrent", SiteName: "UnconfiguredLoopback"},
		{URL: "http://10.0.0.5/internal.torrent", SiteName: "UnconfiguredPrivate"},
		// 即使显式把 AllowedSiteURL 设成 IMDS 也必须永久阻断
		{URL: "http://169.254.169.254/latest/meta-data/", AllowedSiteURL: "http://169.254.169.254", SiteName: "ConfiguredIMDSDenied"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.SiteName, func(t *testing.T) {
			_, err := FetchTorrent(context.Background(), cli, tc)
			if err == nil {
				t.Fatalf("受限目标 %s 必须被 SSRF 策略阻断", tc.URL)
			}
			if !errors.Is(err, ErrTorrentRedirectBlocked) && !errors.Is(err, ErrTorrentSiteMismatch) {
				t.Fatalf("受限目标 %s 应返回安全拦截错误，实际 err=%v", tc.URL, err)
			}
		})
	}

	dialMu.Lock()
	gotDials := append([]string(nil), dialedAddrs...)
	dialMu.Unlock()
	if len(gotDials) != 0 {
		t.Fatalf("受限目标拦截后拨号层调用次数必须为 0，实际 dialed=%v", gotDials)
	}
}

func TestFetchTorrent_BlocksDNSRebindingTOCTOUInDialContext(t *testing.T) {
	ResetTorrentFetchCaches()
	t.Cleanup(ResetTorrentFetchCaches)

	// 第 1 次 DNS 解析（前置校验）返回公网测试 IP，第 2 次 DNS 解析（拨号期）漂移为 IMDS 169.254.169.254
	var lookupCount atomic.Int32
	restoreLookup := SetTorrentFetchLookupIPAddrForTest(func(_ context.Context, host string) ([]net.IPAddr, error) {
		if !strings.EqualFold(host, "rebind.example.invalid") {
			return nil, errors.New("unexpected host: " + host)
		}
		if lookupCount.Add(1) == 1 {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
	})
	t.Cleanup(restoreLookup)

	var baseDialHits atomic.Int32
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(_ context.Context, _ string, _ string) (net.Conn, error) {
			baseDialHits.Add(1)
			return nil, errors.New("should never dial rebinding target")
		},
	}
	cli := &http.Client{Timeout: 5 * time.Second, Transport: tr}

	_, err := FetchTorrent(context.Background(), cli, TorrentFetchOptions{
		URL:      "http://rebind.example.invalid/item.torrent",
		SiteName: "RebindTest",
	})
	if err == nil || !strings.Contains(err.Error(), ErrTorrentRedirectBlocked.Error()) {
		t.Fatalf("DNS Rebinding 漂移到 IMDS 必须在拨号层被拦截，实际 err=%v", err)
	}
	if lookupCount.Load() < 2 {
		t.Fatalf("期望前置校验与拨号层均执行 DNS 解析（>=2 次），实际=%d", lookupCount.Load())
	}
	if baseDialHits.Load() != 0 {
		t.Fatalf("DNS Rebinding 拦截后底层 TCP 拨号次数必须为 0，实际=%d", baseDialHits.Load())
	}
}

func TestFetchTorrent_NilAndDefaultClientEnforceDialContextDNSRebindingGuard(t *testing.T) {
	ResetTorrentFetchCaches()
	t.Cleanup(ResetTorrentFetchCaches)

	// 清理代理环境变量，确保 ProxyFromEnvironment 无代理时同样走拨号层守卫
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(k, "")
	}

	cases := []struct {
		name       string
		client     *http.Client
		rebindIP   string
		mtorrent   bool
	}{
		{name: "NilClientRebindToIMDS", client: nil, rebindIP: "169.254.169.254"},
		{name: "NilClientRebindToLoopback", client: nil, rebindIP: "127.0.0.1"},
		{name: "DefaultClientRebindToIMDS", client: &http.Client{Timeout: 5 * time.Second}, rebindIP: "169.254.169.254"},
		{name: "DefaultClientRebindToLoopback", client: &http.Client{Timeout: 5 * time.Second}, rebindIP: "127.0.0.1"},
		{name: "EnvProxyNoEnvTransportRebindToLoopback", client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}, rebindIP: "127.0.0.1"},
		{name: "ExchangeMTorrentNilClientRebindToIMDS", client: nil, rebindIP: "169.254.169.254", mtorrent: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetTorrentFetchCaches()
			var lookupCount atomic.Int32
			restore := SetTorrentFetchLookupIPAddrForTest(func(_ context.Context, host string) ([]net.IPAddr, error) {
				if !strings.EqualFold(host, "rebind-default.example.invalid") {
					return nil, errors.New("unexpected host: " + host)
				}
				if lookupCount.Add(1) == 1 {
					return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
				}
				return []net.IPAddr{{IP: net.ParseIP(tc.rebindIP)}}, nil
			})
			defer restore()

			var err error
			if tc.mtorrent {
				_, err = ExchangeMTorrentDlToken(
					context.Background(),
					tc.client,
					"http://rebind-default.example.invalid/api/torrent/genDlToken?id=42",
					"placeholder_api_key",
					"",
					"",
					"RebindMT",
				)
			} else {
				_, err = FetchTorrent(context.Background(), tc.client, TorrentFetchOptions{
					URL:      "http://rebind-default.example.invalid/item.torrent",
					SiteName: "RebindDefault",
				})
			}
			if err == nil || !strings.Contains(err.Error(), ErrTorrentRedirectBlocked.Error()) {
				t.Fatalf("%s: DNS Rebinding 到 %s 必须在拨号层拦截并返回 ErrTorrentRedirectBlocked，实际 err=%v", tc.name, tc.rebindIP, err)
			}
			if lookupCount.Load() < 2 {
				t.Fatalf("%s: 期望前置校验与拨号层均触发 DNS 解析（>=2 次），实际=%d", tc.name, lookupCount.Load())
			}
		})
	}
}

func TestFetchTorrent_AllowsConfiguredSiteAndStripsCrossOriginRedirectAuth(t *testing.T) {
	ResetTorrentFetchCaches()
	t.Cleanup(ResetTorrentFetchCaches)

	const siteCookie = "uid=42; pass=placeholder_site_cookie"
	torrentRaw := buildValidTestTorrentBytes("configured.simhub.mkv")

	// 1. 已显式配置的本地仿真站点同源请求正常放行并附带 Cookie
	var gotCookie atomic.Value
	simHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-same" {
			http.Redirect(w, r, "/dl/real.torrent", http.StatusFound)
			return
		}
		gotCookie.Store(r.Header.Get("Cookie"))
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentRaw)
	}))
	defer simHub.Close()

	res, err := FetchTorrent(context.Background(), simHub.Client(), TorrentFetchOptions{
		URL:            simHub.URL + "/redirect-same",
		Cookie:         siteCookie,
		SiteName:       "SimHub",
		AllowedSiteURL: simHub.URL,
	})
	if err != nil {
		t.Fatalf("已配置仿真站同源下载与同源跳转应成功，实际 err=%v", err)
	}
	if string(res.TorrentBytes) != string(torrentRaw) {
		t.Fatalf("下载的种子内容不匹配")
	}
	if c, _ := gotCookie.Load().(string); c != siteCookie {
		t.Fatalf("同源跳转应保留 Cookie=%q，实际=%q", siteCookie, c)
	}

	// 2. 跨源重定向至公网目标时必须剥离 Cookie 与 x-api-key
	var crossHeadersMu sync.Mutex
	var crossCookie, crossAPIKey string
	crossOriginCli := &http.Client{
		Transport: h06RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "origin.example.invalid" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://cdn.example.invalid/file.torrent"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			crossHeadersMu.Lock()
			crossCookie = req.Header.Get("Cookie")
			crossAPIKey = req.Header.Get("x-api-key")
			crossHeadersMu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/x-bittorrent"}},
				Body:       io.NopCloser(strings.NewReader(string(torrentRaw))),
				Request:    req,
			}, nil
		}),
	}

	res2, err := FetchTorrent(context.Background(), crossOriginCli, TorrentFetchOptions{
		URL:               "https://origin.example.invalid/download.php?id=9",
		Cookie:            siteCookie,
		APIKey:            "placeholder_api_key",
		SiteName:          "PublicOrigin",
		AllowedSiteDomain: "origin.example.invalid",
		AllowedSiteURL:    "https://origin.example.invalid",
	})
	if err != nil || len(res2.TorrentBytes) == 0 {
		t.Fatalf("跨源公网重定向拉取失败: err=%v", err)
	}
	crossHeadersMu.Lock()
	gotCrossCookie, gotCrossKey := crossCookie, crossAPIKey
	crossHeadersMu.Unlock()
	if gotCrossCookie != "" || gotCrossKey != "" {
		t.Fatalf("跨源重定向必须剥离 Cookie 与 x-api-key，实际 cookie=%q apiKey=%q", gotCrossCookie, gotCrossKey)
	}
}
