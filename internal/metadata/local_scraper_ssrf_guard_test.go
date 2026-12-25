package metadata

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type scrapeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f scrapeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestLocalScraper_BlocksDirectLoopbackPrivateIMDSAndNonCanonicalIP(t *testing.T) {
	var hits atomic.Int32
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("INTERNAL_SECRET_BYTES"))
	}))
	defer loopSrv.Close()

	blockedURLs := []struct {
		name string
		raw  string
	}{
		{name: "LoopbackServer", raw: loopSrv.URL + "/poster.png"},
		{name: "IMDSIPv4", raw: "http://169.254.169.254/latest/meta-data/poster.jpg"},
		{name: "IMDSIPv6Mapped", raw: "http://[::ffff:169.254.169.254]/latest/meta-data/poster.jpg"},
		{name: "GCPMetadataHost", raw: "http://metadata.google.internal/computeMetadata/v1/poster.jpg"},
		{name: "Localhost", raw: "http://localhost:8080/poster.jpg"},
		{name: "DotInternal", raw: "http://service.internal/poster.jpg"},
		{name: "DotLocal", raw: "http://nas.local/poster.jpg"},
		{name: "RFC1918Private", raw: "http://10.0.0.8/poster.jpg"},
		{name: "HexIPv4Loopback", raw: "http://0x7f000001/poster.jpg"},
		{name: "DecimalIPv4Loopback", raw: "http://2130706433/poster.jpg"},
		{name: "OctalIPv4Loopback", raw: "http://0177.0.0.1/poster.jpg"},
		{name: "ShortLoopback", raw: "http://127.1/poster.jpg"},
		{name: "Unspecified", raw: "http://0.0.0.0/poster.jpg"},
		{name: "EmbeddedCredentials", raw: "https://user:pass@images.example.invalid/poster.jpg"},
		{name: "UnsupportedScheme", raw: "file:///etc/hosts"},
	}

	sw := DefaultScrapingSwitches()
	sw.MoviePoster = ScrapingPolicyOverwrite
	sw.MovieNFO = ScrapingPolicySkip
	sw.MovieBackdrop = ScrapingPolicySkip
	sw.MovieLogo = ScrapingPolicySkip
	sw.MovieThumb = ScrapingPolicySkip

	scraper := NewLocalScraper(LocalScraperDeps{
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	})

	for _, tc := range blockedURLs {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rep, err := scraper.ScrapeLocalMedia(context.Background(), LocalScrapeRequest{
				DestPath: dir,
				Media: &domain.MediaInfo{
					Title:      "SSRF Guard Movie",
					Type:       domain.MediaTypeMovie,
					PosterPath: tc.raw,
				},
				Switches: sw,
			})
			if err != nil {
				t.Fatalf("ScrapeLocalMedia 返回硬错误: %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "poster.jpg")); !os.IsNotExist(statErr) {
				t.Fatalf("%s: 受限目标绝不可落盘 poster.jpg (rep=%+v)", tc.name, rep)
			}
			if len(rep.Warnings) == 0 {
				t.Fatalf("%s: 受限目标被拦截后应记录告警", tc.name)
			}
		})
	}

	if hits.Load() != 0 {
		t.Fatalf("受限目标被拦截前不应访问本地回环服务，实际命中=%d", hits.Load())
	}
}

func TestLocalScraper_BlocksDNSRebindingTOCTOUInDialContext(t *testing.T) {
	// 清理代理环境变量，确保 ProxyFromEnvironment 无代理时同样强制启用拨号层守卫
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(k, "")
	}

	var baseDialHits atomic.Int32
	explicitDirectClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				baseDialHits.Add(1)
				return nil, errors.New("should never dial rebinding target")
			},
		},
	}

	cases := []struct {
		name     string
		client   *http.Client
		rebindIP string
	}{
		{name: "NilClientRebindIMDS", client: nil, rebindIP: "169.254.169.254"},
		{name: "NilClientRebindLoopback", client: nil, rebindIP: "127.0.0.1"},
		{name: "DefaultClientRebindIMDS", client: &http.Client{Timeout: 5 * time.Second}, rebindIP: "169.254.169.254"},
		{name: "DefaultClientRebindPrivate", client: &http.Client{Timeout: 5 * time.Second}, rebindIP: "10.0.0.1"},
		{name: "EnvProxyNoEnvRebindLoopback", client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}, rebindIP: "127.0.0.1"},
		{name: "ExplicitDirectTransportRebindIMDS", client: explicitDirectClient, rebindIP: "169.254.169.254"},
	}

	sw := DefaultScrapingSwitches()
	sw.MoviePoster = ScrapingPolicyOverwrite
	sw.MovieNFO = ScrapingPolicySkip
	sw.MovieBackdrop = ScrapingPolicySkip
	sw.MovieLogo = ScrapingPolicySkip
	sw.MovieThumb = ScrapingPolicySkip

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lookupCount atomic.Int32
			restore := SetLocalScraperLookupIPAddrForTest(func(_ context.Context, host string) ([]net.IPAddr, error) {
				if !strings.EqualFold(host, "rebind-poster.example.invalid") {
					return nil, errors.New("unexpected host: " + host)
				}
				if lookupCount.Add(1) == 1 {
					// 首次前置校验返回 RFC 2606 示例公网 IP
					return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
				}
				// 第二次拨号期 DNS 漂移为受限 IP
				return []net.IPAddr{{IP: net.ParseIP(tc.rebindIP)}}, nil
			})
			defer restore()

			dir := t.TempDir()
			scraper := NewLocalScraper(LocalScraperDeps{
				HTTPClient: tc.client,
			})
			rep, err := scraper.ScrapeLocalMedia(context.Background(), LocalScrapeRequest{
				DestPath: dir,
				Media: &domain.MediaInfo{
					Title:      "DNS Rebinding Movie",
					Type:       domain.MediaTypeMovie,
					PosterPath: "http://rebind-poster.example.invalid/poster.jpg",
				},
				Switches: sw,
			})
			if err != nil {
				t.Fatalf("%s: ScrapeLocalMedia 返回硬错误: %v", tc.name, err)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "poster.jpg")); !os.IsNotExist(statErr) {
				t.Fatalf("%s: DNS Rebinding 到 %s 不得落盘 poster.jpg", tc.name, tc.rebindIP)
			}
			if lookupCount.Load() < 2 {
				t.Fatalf("%s: 期望前置校验与拨号层均执行 DNS 解析（>=2 次），实际=%d", tc.name, lookupCount.Load())
			}
			foundGuardWarn := false
			for _, w := range rep.Warnings {
				if strings.Contains(w, ErrScrapeImageSSRFBlocked.Error()) {
					foundGuardWarn = true
					break
				}
			}
			if !foundGuardWarn {
				t.Fatalf("%s: 期望告警包含 ErrScrapeImageSSRFBlocked，实际 warnings=%v", tc.name, rep.Warnings)
			}
		})
	}

	if baseDialHits.Load() != 0 {
		t.Fatalf("DNS Rebinding 拦截后底层拨号次数必须为 0，实际=%d", baseDialHits.Load())
	}
}

func TestLocalScraper_BlocksUnsafeRedirectsAllowsPublicAndProxyDownloads(t *testing.T) {
	validJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xFF, 0xD9}

	var loopHits atomic.Int32
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopHits.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(validJPG)
	}))
	defer loopSrv.Close()

	sw := DefaultScrapingSwitches()
	sw.MoviePoster = ScrapingPolicyOverwrite
	sw.MovieNFO = ScrapingPolicySkip
	sw.MovieBackdrop = ScrapingPolicySkip
	sw.MovieLogo = ScrapingPolicySkip
	sw.MovieThumb = ScrapingPolicySkip

	t.Run("RedirectToLoopbackAndIMDSAndDowngradeBlocked", func(t *testing.T) {
		targets := []struct {
			name     string
			startURL string
			location string
		}{
			{name: "RedirectToLoopback", startURL: "https://cdn.example.invalid/p1.jpg", location: loopSrv.URL + "/secret.jpg"},
			{name: "RedirectToIMDS", startURL: "https://cdn.example.invalid/p2.jpg", location: "http://169.254.169.254/latest/meta-data/"},
			{name: "RedirectToPrivate", startURL: "https://cdn.example.invalid/p3.jpg", location: "https://192.168.1.10/poster.jpg"},
			{name: "HTTPSDowngradeToHTTP", startURL: "https://cdn.example.invalid/p4.jpg", location: "http://cdn2.example.invalid/poster.jpg"},
		}
		for _, tc := range targets {
			t.Run(tc.name, func(t *testing.T) {
				var secondHopHits atomic.Int32
				rt := scrapeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == tc.startURL {
						return &http.Response{
							StatusCode: http.StatusFound,
							Header:     http.Header{"Location": []string{tc.location}},
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    req,
						}, nil
					}
					secondHopHits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
						Body:       io.NopCloser(bytes.NewReader(validJPG)),
						Request:    req,
					}, nil
				})
				dir := t.TempDir()
				scraper := NewLocalScraper(LocalScraperDeps{
					HTTPClient: &http.Client{Timeout: 5 * time.Second, Transport: rt},
				})
				rep, err := scraper.ScrapeLocalMedia(context.Background(), LocalScrapeRequest{
					DestPath: dir,
					Media: &domain.MediaInfo{
						Title:      "Redirect Guard Movie",
						Type:       domain.MediaTypeMovie,
						PosterPath: tc.startURL,
					},
					Switches: sw,
				})
				if err != nil {
					t.Fatalf("ScrapeLocalMedia 硬错误: %v", err)
				}
				if secondHopHits.Load() != 0 {
					t.Fatalf("%s: 不安全跳转不应发出第二跳请求，hits=%d", tc.name, secondHopHits.Load())
				}
				if _, statErr := os.Stat(filepath.Join(dir, "poster.jpg")); !os.IsNotExist(statErr) {
					t.Fatalf("%s: 不安全跳转绝不可落盘 poster.jpg (rep=%+v)", tc.name, rep)
				}
			})
		}
		if loopHits.Load() != 0 {
			t.Fatalf("重定向拦截后回环服务命中数应为 0，实际=%d", loopHits.Load())
		}
	})

	t.Run("CrossOriginRedirectStripsSensitiveHeadersAndRejectsExcessiveHops", func(t *testing.T) {
		var mu sync.Mutex
		var gotAuth, gotCookie, gotAPIKey string
		rt := scrapeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "origin.example.invalid" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://cdn.example.invalid/final.jpg"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			mu.Lock()
			gotAuth = req.Header.Get("Authorization")
			gotCookie = req.Header.Get("Cookie")
			gotAPIKey = req.Header.Get("X-Api-Key")
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:       io.NopCloser(bytes.NewReader(validJPG)),
				Request:    req,
			}, nil
		})
		startURL, _ := url.Parse("https://origin.example.invalid/start.jpg")
		cli, closeIdle := cloneScrapeImageHTTPClient(&http.Client{Timeout: 5 * time.Second, Transport: rt}, startURL, false)
		defer closeIdle()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, startURL.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer placeholder_token")
		req.Header.Set("Cookie", "sid=placeholder_cookie")
		req.Header.Set("X-Api-Key", "placeholder_key")
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("合法跨源公网重定向应成功: %v", err)
		}
		_ = resp.Body.Close()

		mu.Lock()
		a, c, k := gotAuth, gotCookie, gotAPIKey
		mu.Unlock()
		if a != "" || c != "" || k != "" {
			t.Fatalf("跨源重定向必须剥离敏感请求头，实际 auth=%q cookie=%q apiKey=%q", a, c, k)
		}

		// 验证超过 5 次重定向被拒绝
		hopRT := scrapeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://loop-hop.example.invalid/next.jpg"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		})
		loopStart, _ := url.Parse("https://loop-hop.example.invalid/start.jpg")
		cliLoop, closeLoop := cloneScrapeImageHTTPClient(&http.Client{Timeout: 5 * time.Second, Transport: hopRT}, loopStart, false)
		defer closeLoop()
		loopReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, loopStart.String(), nil)
		_, loopErr := cliLoop.Do(loopReq)
		if !errors.Is(loopErr, ErrScrapeImageSSRFBlocked) {
			t.Fatalf("超过重定向上限应返回 ErrScrapeImageSSRFBlocked，实际=%v", loopErr)
		}
	})

	t.Run("PublicDirectAndCrossOriginDialPinningSucceeds", func(t *testing.T) {
		var mu sync.Mutex
		var dialedAddrs []string
		restore := SetLocalScraperLookupIPAddrForTest(func(_ context.Context, host string) ([]net.IPAddr, error) {
			switch strings.ToLower(host) {
			case "img-origin.example.invalid":
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			case "img-cdn.example.invalid":
				return []net.IPAddr{{IP: net.ParseIP("198.51.100.20")}}, nil
			default:
				return nil, errors.New("unexpected host: " + host)
			}
		})
		defer restore()

		// 使用 net.Pipe 模拟真实 TCP 拨号固定公网 IP 后的 HTTP 交互（零真实外网依赖）
		tr := &http.Transport{
			Proxy: nil,
			DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
				mu.Lock()
				dialedAddrs = append(dialedAddrs, addr)
				mu.Unlock()
				cConn, sConn := net.Pipe()
				go func() {
					defer sConn.Close()
					_ = sConn.SetDeadline(time.Now().Add(2 * time.Second))
					br := bufio.NewReader(sConn)
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					_, _ = io.ReadAll(req.Body)
					_ = req.Body.Close()
					if strings.HasPrefix(addr, "93.184.216.34:") {
						_, _ = sConn.Write([]byte("HTTP/1.1 302 Found\r\nLocation: http://img-cdn.example.invalid/final.jpg\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
						return
					}
					hdr := "HTTP/1.1 200 OK\r\nContent-Type: image/jpeg\r\nConnection: close\r\n\r\n"
					_, _ = sConn.Write(append([]byte(hdr), validJPG...))
				}()
				return cConn, nil
			},
		}

		dir := t.TempDir()
		scraper := NewLocalScraper(LocalScraperDeps{
			HTTPClient: &http.Client{Timeout: 5 * time.Second, Transport: tr},
		})
		rep, err := scraper.ScrapeLocalMedia(context.Background(), LocalScrapeRequest{
			DestPath: dir,
			Media: &domain.MediaInfo{
				Title:      "Public Poster Movie",
				Type:       domain.MediaTypeMovie,
				PosterPath: "http://img-origin.example.invalid/poster.jpg",
			},
			Switches: sw,
		})
		if err != nil || len(rep.Warnings) > 0 {
			t.Fatalf("合法公网图片源（含跨源公网重定向）应成功下载: err=%v warnings=%v", err, rep.Warnings)
		}
		got, rerr := os.ReadFile(filepath.Join(dir, "poster.jpg"))
		if rerr != nil || !bytes.Equal(got, validJPG) {
			t.Fatalf("合法公网图片落盘不符: err=%v len=%d", rerr, len(got))
		}
		mu.Lock()
		gotDials := append([]string(nil), dialedAddrs...)
		mu.Unlock()
		if len(gotDials) != 2 || gotDials[0] != "93.184.216.34:80" || gotDials[1] != "198.51.100.20:80" {
			t.Fatalf("期望拨号层固定连接解析后的公网 IP，实际 dialed=%v", gotDials)
		}
	})

	t.Run("ExplicitProxyAllowsPublicImageWhileBlockingLoopback", func(t *testing.T) {
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(validJPG)
		}))
		defer proxySrv.Close()
		proxyURL, err := url.Parse(proxySrv.URL)
		if err != nil {
			t.Fatal(err)
		}

		// 模拟代理环境下本机 DNS 无法解析公网域名，仅靠显式代理访问公网图片
		restore := SetLocalScraperLookupIPAddrForTest(func(_ context.Context, host string) ([]net.IPAddr, error) {
			return nil, errors.New("offline local dns")
		})
		defer restore()

		proxyClient := &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Proxy: http.ProxyURL(proxyURL),
			},
		}
		scraper := NewLocalScraper(LocalScraperDeps{
			HTTPClient: proxyClient,
		})

		dirOK := t.TempDir()
		repOK, err := scraper.ScrapeLocalMedia(context.Background(), LocalScrapeRequest{
			DestPath: dirOK,
			Media: &domain.MediaInfo{
				Title:      "Proxy Public Movie",
				Type:       domain.MediaTypeMovie,
				PosterPath: "http://tmdb-img.example.invalid/poster.jpg",
			},
			Switches: sw,
		})
		if err != nil || len(repOK.Warnings) > 0 {
			t.Fatalf("显式配置代理时合法公网图片应正常下载: err=%v warnings=%v", err, repOK.Warnings)
		}
		if got, rerr := os.ReadFile(filepath.Join(dirOK, "poster.jpg")); rerr != nil || !bytes.Equal(got, validJPG) {
			t.Fatalf("代理下载的合法公网图片落盘不符: err=%v len=%d", rerr, len(got))
		}

		// 即使配置了显式代理，字面量回环/IMDS 目标仍必须在前置校验直接拦截
		dirBlocked := t.TempDir()
		repBlocked, err := scraper.ScrapeLocalMedia(context.Background(), LocalScrapeRequest{
			DestPath: dirBlocked,
			Media: &domain.MediaInfo{
				Title:      "Proxy Blocked IMDS",
				Type:       domain.MediaTypeMovie,
				PosterPath: "http://169.254.169.254/latest/meta-data/",
			},
			Switches: sw,
		})
		if err != nil {
			t.Fatalf("ScrapeLocalMedia 硬错误: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dirBlocked, "poster.jpg")); !os.IsNotExist(statErr) {
			t.Fatalf("代理模式下 IMDS 目标仍必须拦截且不得落盘: rep=%+v", repBlocked)
		}
	})
}
