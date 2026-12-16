package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

const sampleNexusPHPBrowseHTML = `<html><body><table class="torrents"><tbody>
<tr>
	<td class="rowfollow">Cat</td>
	<td class="rowfollow"><table class="torrentname"><tr><td class="embedded">
		<a href="details.php?id=9981" title="Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.DV-Audies">Dune 2</a>
		<img class="pro_free2up" /><img class="hitandrun" />
		<br/>沙丘2 杜比视界 特效中字
		<a href="download.php?id=9981">DL</a>
		<a href="https://www.imdb.com/title/tt15239678/">IMDb</a>
	</td></tr></table></td>
	<td class="rowfollow"><span title="2026-01-01 12:00:00">1d</span></td>
	<td class="rowfollow">68.5 GB</td>
	<td class="rowfollow">120</td>
	<td class="rowfollow">15</td>
	<td class="rowfollow">300</td>
	<td class="rowfollow">Audies</td>
</tr>
</tbody></table></body></html>`

func TestSiteChainFetchSpiderFeeds_PreservesWebMetaAndSupportsNoRSSAndFallback(t *testing.T) {
	ctx := context.Background()

	var (
		htmlHits        atomic.Int32
		fallbackHTMLHit atomic.Int32
		fallbackRSSHit  atomic.Int32
		cfHTMLHit       atomic.Int32
		cfRSSHit        atomic.Int32
		emptyHTMLHit    atomic.Int32
		emptyRSSHit     atomic.Int32
		authFailRSSHit  atomic.Int32
		circuitHits     atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/torrents.php":
			htmlHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleNexusPHPBrowseHTML))
		case "/fallback/torrents.php":
			fallbackHTMLHit.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal error"))
		case "/fallback/rss":
			fallbackRSSHit.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>FallbackSite</title>
  <item>
    <title>Fallback.Show.S01E01.1080p.WEB-DL</title>
    <description>降级回退剧集</description>
    <enclosure url="https://fallback.local/dl?id=7" length="1024000" type="application/x-bittorrent" />
  </item>
</channel></rss>`))
		case "/cf/torrents.php":
			cfHTMLHit.Add(1)
			w.Header().Set("Server", "cloudflare")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><title>Just a moment...</title><body>Checking your browser before accessing... cf-challenge</body></html>`))
		case "/cf/rss":
			cfRSSHit.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>CFSite</title>
  <item>
    <title>CF.Fallback.Show.S01E01.1080p.WEB-DL</title>
    <description>CF 403 降级回退剧集</description>
    <enclosure url="https://cf.local/dl?id=8" length="1024000" type="application/x-bittorrent" />
  </item>
</channel></rss>`))
		case "/empty/torrents.php":
			emptyHTMLHit.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><div>no torrents table</div></body></html>`))
		case "/empty/rss":
			emptyRSSHit.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>EmptySite</title>
  <item>
    <title>EmptyHTML.Fallback.S01E01.1080p.WEB-DL</title>
    <description>空列表降级回退剧集</description>
    <enclosure url="https://empty.local/dl?id=9" length="1024000" type="application/x-bittorrent" />
  </item>
</channel></rss>`))
		case "/authfail/torrents.php":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden"))
		case "/authfail/rss":
			authFailRSSHit.Add(1)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<rss version="2.0"><channel></channel></rss>`))
		case "/circuit/torrents.php":
			circuitHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleNexusPHPBrowseHTML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载站点 registry 失败: %v", err)
	}
	sentinel := indexer.NewSiteHealthSentinel(nil)
	// 预先将 circuit.local 熔断，验证 Spider 抓取会尊重熔断冷却
	for i := 0; i < 4; i++ {
		sentinel.RecordFailure(ctx, "circuit.local", "timeout", false)
	}

	siteRepo := &staticSiteRepo{
		sites: []indexer.RuntimeSiteConfig{
			// 1. 未配置 RSS 的站点（模拟仅网页/API 站点，带流控验证）
			{ID: 1, Name: "NoRSSSpider", Domain: "norss.local", URL: srv.URL + "/html/", RSS: "", Public: true, IsActive: true, LimitInterval: 60, LimitCount: 1},
			// 2. Spider 500 报错但具备 RSS 源 -> 应自动降级至 RSS
			{ID: 2, Name: "FallbackSite", Domain: "fallback.local", URL: srv.URL + "/fallback/", RSS: srv.URL + "/fallback/rss", Public: true, IsActive: true},
			// 3. 真实鉴权失败（非 CF 403，带 Cookie）-> 不应静默降级掩盖 Cookie 失效，应记录 AuthFailed
			{ID: 3, Name: "AuthFailSite", Domain: "authfail.local", URL: srv.URL + "/authfail/", RSS: srv.URL + "/authfail/rss", Cookie: "c_secure_uid=1", Public: true, IsActive: true},
			// 4. 熔断站点 -> 直接跳过
			{ID: 4, Name: "CircuitSite", Domain: "circuit.local", URL: srv.URL + "/circuit/", RSS: "", Public: true, IsActive: true},
			// 5. Cloudflare 403 质询（带 Cookie + RSS）-> 不应误判 AuthFailed，应降级至 RSS
			{ID: 5, Name: "CFSite", Domain: "cf.local", URL: srv.URL + "/cf/", RSS: srv.URL + "/cf/rss", Cookie: "c_secure_uid=2", Public: true, IsActive: true},
			// 6. 列表页无报错但静默返回 0 条且具备 RSS 源 -> 自动降级至 RSS
			{ID: 6, Name: "EmptyHTMLSite", Domain: "empty.local", URL: srv.URL + "/empty/", RSS: srv.URL + "/empty/rss", Public: true, IsActive: true},
		},
	}

	siteChain := NewSiteChain(reg, nil, sentinel, nil, siteRepo)
	siteChain.SetHTTPClient(srv.Client())
	siteChain.SetSpiders(indexer.NewSpiderRegistry(srv.Client(), nil))

	torrents, err := siteChain.FetchSpiderFeeds(ctx, nil, 2)
	if err != nil {
		t.Fatalf("FetchSpiderFeeds 失败: %v", err)
	}
	if len(torrents) != 4 {
		t.Fatalf("期望拿到 4 条种子（1 Spider + 3 降级 RSS），实际 %d 条: %+v", len(torrents), torrents)
	}
	if htmlHits.Load() != 1 {
		t.Fatalf("无 RSS 站点应被 Spider 抓取 1 次，实际 %d", htmlHits.Load())
	}
	if fallbackHTMLHit.Load() != 1 || fallbackRSSHit.Load() != 1 {
		t.Fatalf("降级站应先走 Spider 再降级 RSS，实际 html=%d rss=%d", fallbackHTMLHit.Load(), fallbackRSSHit.Load())
	}
	if cfHTMLHit.Load() != 1 || cfRSSHit.Load() != 1 {
		t.Fatalf("CF 403 站点应自动降级 RSS 而非误判鉴权失败，实际 html=%d rss=%d", cfHTMLHit.Load(), cfRSSHit.Load())
	}
	if st := sentinel.GetStatus("cf.local"); st.AuthFailed || st.CircuitOpen {
		t.Fatalf("CF 403 降级成功后不应标记 AuthFailed 或熔断，实际 %+v", st)
	}
	if emptyHTMLHit.Load() != 1 || emptyRSSHit.Load() != 1 {
		t.Fatalf("静默 0 条 HTML 站应自动降级 RSS，实际 html=%d rss=%d", emptyHTMLHit.Load(), emptyRSSHit.Load())
	}
	if authFailRSSHit.Load() != 0 {
		t.Fatalf("鉴权失败站不应绕过鉴权检查静默降级 RSS，实际 rss=%d", authFailRSSHit.Load())
	}
	if circuitHits.Load() != 0 {
		t.Fatalf("熔断站点应被跳过，实际请求 %d 次", circuitHits.Load())
	}

	// 验证站点流控：norss.local 配置 60s 内限 1 次，立即再次触发 FetchSpiderFeeds 应跳过不再发请求
	if _, err := siteChain.FetchSpiderFeeds(ctx, []int64{1}, 1); err != nil {
		t.Fatalf("二次 FetchSpiderFeeds 失败: %v", err)
	}
	if htmlHits.Load() != 1 {
		t.Fatalf("触发流控后 norss.local 不应再次发起请求，实际 htmlHits=%d", htmlHits.Load())
	}

	// 验证网页级完整元数据被保留
	foundSpider := false
	foundFallback := false
	for _, it := range torrents {
		switch it.SiteID {
		case 1:
			foundSpider = true
			if it.Freeleech != "2X免费" || it.DownloadVolumeFactor != 0 || it.UploadVolumeFactor != 2 {
				t.Errorf("Spider 抓取应保留网页促销信息，实际 freeleech=%q dl=%v ul=%v", it.Freeleech, it.DownloadVolumeFactor, it.UploadVolumeFactor)
			}
			if it.Seeders != 120 || it.Peers != 15 || !it.HitAndRun || it.IMDBID != "tt15239678" {
				t.Errorf("Spider 抓取应保留做种数/H&R/IMDb，实际 seeders=%d peers=%d hr=%v imdb=%q", it.Seeders, it.Peers, it.HitAndRun, it.IMDBID)
			}
		case 2:
			foundFallback = true
			if it.Title != "Fallback.Show.S01E01.1080p.WEB-DL" {
				t.Errorf("降级 RSS 条目标题不符: %q", it.Title)
			}
		}
	}
	if !foundSpider || !foundFallback {
		t.Fatalf("期望同时包含 Spider 条目(%v)与降级 RSS 条目(%v)", foundSpider, foundFallback)
	}
	if st := sentinel.GetStatus("authfail.local"); !st.AuthFailed {
		t.Fatalf("鉴权失败站点应在健康哨兵中标记 AuthFailed=true，实际 %+v", st)
	}
}
