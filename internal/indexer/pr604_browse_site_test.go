package indexer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func mustParseRowForTest(t *testing.T, raw string) *html.Node {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("html.Parse failed: %v", err)
	}
	row := queryFirstCSS(doc, "tr")
	if row == nil {
		t.Fatal("missing tr node")
	}
	return row
}

type pr604BrowseAdapter struct {
	name  string
	calls atomic.Int32
}

func (a *pr604BrowseAdapter) Name() string  { return a.name }
func (a *pr604BrowseAdapter) PageSize() int { return 50 }
func (a *pr604BrowseAdapter) Search(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
	a.calls.Add(1)
	return SpiderResult{
		Torrents: []domain.TorrentInfo{{Title: "Browse.Release.1080p", Enclosure: "https://browse.example.com/download.php?id=9"}},
		PageSize: 50,
	}, nil
}

func TestPR604_BrowseSiteReusesSiteCache(t *testing.T) {
	adapter := &pr604BrowseAdapter{name: "pr604-browse"}
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(adapter)
	engine := NewSearchEngine(spiders, nil)
	site := makeBugTestSite(1, "BrowseSite", "browse.example.com", "pr604-browse")

	for i := 0; i < 2; i++ {
		res, err := engine.BrowseSite(context.Background(), site, "", "", 0)
		if err != nil {
			t.Fatalf("BrowseSite failed: %v", err)
		}
		if len(res.Torrents) != 1 {
			t.Fatalf("expected 1 torrent, got %d", len(res.Torrents))
		}
	}
	if got := adapter.calls.Load(); got != 1 {
		t.Fatalf("BrowseSite 应命中 120s 站点缓存，实际上游调用 %d 次", got)
	}

	if _, err := engine.BrowseSite(context.Background(), site, "", "", 1); err != nil {
		t.Fatalf("BrowseSite page=1 failed: %v", err)
	}
	if got := adapter.calls.Load(); got != 2 {
		t.Fatalf("不同 page 应穿透缓存发起新请求，实际 %d 次", got)
	}
}

func TestPR604_BrowseSiteRespectsCircuitOpen(t *testing.T) {
	adapter := &pr604BrowseAdapter{name: "pr604-browse-circuit"}
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(adapter)
	sentinel := NewSiteHealthSentinel(nil)
	sentinel.Configure(true, 1, time.Minute)
	site := makeBugTestSite(2, "BrowseSiteCircuit", "browse-circuit.example.com", "pr604-browse-circuit")
	sentinel.RecordFailure(context.Background(), site.Def.Domain, "mock failure", false)

	engine := NewSearchEngine(spiders, sentinel)
	_, err := engine.BrowseSite(context.Background(), site, "", "", 0)
	if err == nil {
		t.Fatal("站点熔断期内 BrowseSite 应拒绝请求")
	}
	var rlErr *siteSearchRateLimitError
	if !errors.As(err, &rlErr) || !strings.Contains(err.Error(), "circuit_open") {
		t.Fatalf("熔断期应返回 circuit_open 流控错误，实际: %v", err)
	}
	if got := adapter.calls.Load(); got != 0 {
		t.Fatalf("熔断期内不应发起上游请求，实际调用 %d 次", got)
	}
}

func TestPR604_FindFallbackDownloadHrefParsesFormAction(t *testing.T) {
	row := mustParseRowForTest(t, `<table><tr>
		<td><a href="details.php?id=321">Title</a></td>
		<td><form action="download.php?id=321&amp;t=abc&amp;sign=SECRET_SIGN" method="get"></form></td>
	</tr></table>`)

	href := findFallbackDownloadHref(row, true)
	if !strings.Contains(href, "download.php?id=321") || !strings.Contains(href, "sign=SECRET_SIGN") {
		t.Fatalf("表单 action 应作为下载回退解析，实际: %q", href)
	}

	zipRow := mustParseRowForTest(t, `<table><tr>
		<td><a href="details.php?id=321">Title</a></td>
		<td><form action="download.php?id=321&amp;type=zip"></form></td>
	</tr></table>`)
	if got := findFallbackDownloadHref(zipRow, true); got != "" {
		t.Fatalf("ZIP 打包下载不应作为种子下载回退，实际: %q", got)
	}
}
