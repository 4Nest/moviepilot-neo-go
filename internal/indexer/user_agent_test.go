package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBuildSearchAndAPIUserAgent(t *testing.T) {
	token := MoviePilotUserAgentToken()
	if !strings.HasPrefix(token, "MoviePilot-Neo/") {
		t.Fatalf("期望 MoviePilot-Neo/<ver> 令牌，实际 %q", token)
	}

	// 1. 无自定义 UA 时自带浏览器前缀 + MoviePilot-Neo 专属标识
	defSearch := BuildSearchUserAgent("")
	if !strings.Contains(defSearch, "Mozilla/5.0") || !strings.Contains(defSearch, token) {
		t.Fatalf("默认搜索 UA 缺少浏览器前缀或专属标识: %q", defSearch)
	}

	// 2. 自定义浏览器 UA 后幂等追加专属标识
	custom := "Mozilla/5.0 Chrome/142.0.0.0 Safari/537.36"
	withToken := BuildSearchUserAgent(custom)
	if withToken != custom+" "+token {
		t.Fatalf("自定义搜索 UA 未正确追加专属标识: got=%q", withToken)
	}
	if again := BuildSearchUserAgent(withToken); again != withToken {
		t.Fatalf("重复构造搜索 UA 应幂等不重复追加: got=%q", again)
	}

	// 3. API 站点无自定义 UA 时直接返回专属产品令牌
	if got := BuildAPIUserAgent(""); got != token {
		t.Fatalf("API 默认 UA 应为 %q，实际 %q", token, got)
	}
	if got := BuildAPIUserAgent("CustomAPI/1.0"); got != "CustomAPI/1.0 "+token {
		t.Fatalf("API 自定义 UA 追加异常: got=%q", got)
	}
}

func TestHTMLSpiderSearch_UsesExclusiveUAAndFallsBackOnStrictCloudflare(t *testing.T) {
	const rawBrowserUA = "Mozilla/5.0 (Macintosh) Chrome/142.0.0.0"
	var seenUAs []string
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		seenUAs = append(seenUAs, ua)
		n := hits.Add(1)
		if n == 1 && strings.Contains(ua, "MoviePilot-Neo/") {
			// 模拟严格绑定 cf_clearance + 原始浏览器 UA 的 Cloudflare 站点
			w.Header().Set("Server", "cloudflare")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><title>Just a moment...</title><body>cf-browser-verification</body></html>`))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><table class="torrents"><tr>
			<td class="embedded"><a href="details.php?id=101"><b>Test.Movie.2026.2160p-GRP</b></a><br/>测试电影</td>
			<td><a href="download.php?id=101">DL</a></td>
			<td class="rowfollow">10.5 GB</td>
			<td class="rowfollow">25</td>
		</tr></table></body></html>`))
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def: SiteDefinition{
			Name:   "CFMock",
			Domain: "cfmock.local",
			URL:    srv.URL,
			Schema: "NexusPHP",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{Selector: "table.torrents tr"},
				Fields: map[string]FieldConfig{
					"title":   {Selector: "td.embedded a"},
					"details": {Selector: "td.embedded a", Attribute: "href"},
					"size":    {Selector: "td:nth-child(3)"},
					"seeders": {Selector: "td:nth-child(4)"},
				},
			},
		},
		Runtime: RuntimeSiteConfig{
			ID:     1,
			Name:   "CFMock",
			Domain: "cfmock.local",
			URL:    srv.URL,
			Cookie: "cf_clearance=demo; uid=1",
			UA:     rawBrowserUA,
		},
	}

	spider := NewHTMLSpider(site, srv.Client(), nil)
	_, _, err := spider.Search(context.Background(), "Test", domain.MediaTypeMovie, "", 0)
	if err != nil {
		t.Fatalf("CF 回退重试后应成功完成搜索，实际报错: %v", err)
	}
	if len(seenUAs) != 2 {
		t.Fatalf("期望先用专属 UA 再自动回退原始 UA 共 2 次请求，实际 %d 次: %v", len(seenUAs), seenUAs)
	}
	if !strings.Contains(seenUAs[0], "MoviePilot-Neo/") {
		t.Fatalf("首次请求必须带 MoviePilot-Neo 专属 UA，实际 %q", seenUAs[0])
	}
	if seenUAs[1] != rawBrowserUA {
		t.Fatalf("CF 回退请求应恢复原始站点 UA %q，实际 %q", rawBrowserUA, seenUAs[1])
	}
}

func TestFetchSiteRSS_FallsBackToRawUAOnStrictCloudflare(t *testing.T) {
	const rawBrowserUA = "Mozilla/5.0 (Macintosh) Chrome/142.0.0.0"
	var seenUAs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		seenUAs = append(seenUAs, ua)
		if strings.Contains(ua, "MoviePilot-Neo/") {
			w.Header().Set("Server", "cloudflare")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>CF</title><item><title>Demo.S01E01.2160p</title><enclosure url="https://cf.local/dl?id=1" length="1024" type="application/x-bittorrent"/></item></channel></rss>`))
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def: SiteDefinition{Name: "CFMockRSS", Domain: "cf.local"},
		Runtime: RuntimeSiteConfig{
			ID:     9,
			Name:   "CFMockRSS",
			Domain: "cf.local",
			URL:    srv.URL,
			RSS:    srv.URL + "/rss.xml",
			Cookie: "cf_clearance=demo",
			UA:     rawBrowserUA,
		},
	}

	items, err := FetchSiteRSS(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("RSS CF 回退后应成功解析，实际报错: %v", err)
	}
	if len(items) != 1 || len(seenUAs) != 2 || !strings.Contains(seenUAs[0], "MoviePilot-Neo/") || seenUAs[1] != rawBrowserUA {
		t.Fatalf("RSS UA 回退序列不符合预期: items=%d uas=%v", len(items), seenUAs)
	}
}
