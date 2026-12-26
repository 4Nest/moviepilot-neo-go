package indexer

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type fixedSeederTestAdapter struct {
	name     string
	torrents []domain.TorrentInfo
}

func (a *fixedSeederTestAdapter) Name() string  { return a.name }
func (a *fixedSeederTestAdapter) PageSize() int { return 50 }
func (a *fixedSeederTestAdapter) Search(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
	if page > 1 {
		return SpiderResult{PageSize: 50}, nil
	}
	return SpiderResult{Torrents: a.torrents, PageSize: 50}, nil
}

type fixedPriorityFilter struct{}

func (fixedPriorityFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, tor *domain.TorrentInfo) (*domain.FilterDecision, error) {
	score := 2600
	if strings.Contains(tor.Title, "HIGHSCORE") {
		score = 4800
	}
	return &domain.FilterDecision{
		Passed:          true,
		TierCount:       2,
		TierIndex:       0,
		EncodedPriority: score,
	}, nil
}

func TestSearchEngine_DeprioritizesDeadAndSingleSeeder(t *testing.T) {
	reg := NewSpiderRegistry(nil, nil)
	reg.register(&fixedSeederTestAdapter{
		name: "SiteA",
		torrents: []domain.TorrentInfo{
			{
				SiteName:     "SiteA",
				SiteDomain:   "sitea.example.test",
				Title:        "Sample.Movie.2023.2160p.HDR.HIGHSCORE-Dead",
				Enclosure:    "https://sitea.example.test/dl/1",
				Size:         9 * 1024 * 1024 * 1024,
				Seeders:      0,
				SeedersKnown: true,
			},
			{
				SiteName:     "SiteA",
				SiteDomain:   "sitea.example.test",
				Title:        "Sample.Movie.2023.2160p.HDR.HIGHSCORE-Single",
				Enclosure:    "https://sitea.example.test/dl/2",
				Size:         9 * 1024 * 1024 * 1024,
				Seeders:      1,
				SeedersKnown: true,
			},
			{
				SiteName:     "SiteA",
				SiteDomain:   "sitea.example.test",
				Title:        "Sample.Movie.2023.2160p.WEB-DL-Healthy",
				Enclosure:    "https://sitea.example.test/dl/3",
				Size:         10 * 1024 * 1024 * 1024,
				Seeders:      24,
				SeedersKnown: true,
			},
		},
	})

	eng := NewSearchEngine(reg, nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Name: "SiteA", Domain: "sitea.example.test", URL: "https://sitea.example.test/", Schema: "SiteA"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "SiteA", Domain: "sitea.example.test", URL: "https://sitea.example.test/", Pri: 1},
	}

	items := eng.Search(context.Background(), SearchRequest{
		Keywords: []string{"Sample Movie"},
		Sites:    []*ResolvedSite{site},
		Filter:   fixedPriorityFilter{},
	}, nil)

	if len(items) != 3 {
		t.Fatalf("期望返回 3 条搜索结果，实际 %d", len(items))
	}
	if items[0].Torrent.Seeders != 24 {
		t.Fatalf("健康多做种(24)应排第一，实际 items[0]=%q seeders=%d", items[0].Torrent.Title, items[0].Torrent.Seeders)
	}
	if items[1].Torrent.Seeders != 1 {
		t.Fatalf("1 保种应排第二，实际 items[1]=%q seeders=%d", items[1].Torrent.Title, items[1].Torrent.Seeders)
	}
	if items[2].Torrent.Seeders != 0 {
		t.Fatalf("断种(0)应排最后，实际 items[2]=%q seeders=%d", items[2].Torrent.Title, items[2].Torrent.Seeders)
	}
}

func TestSearchEngine_DedupPrefersHealthySeederOverSingleAndDead(t *testing.T) {
	dead := SearchResultItem{
		Torrent:  domain.TorrentInfo{Title: "Same.Movie.2023.2160p", Seeders: 0, SeedersKnown: true, DownloadVolumeFactor: 0},
		Decision: &domain.FilterDecision{Passed: true, EncodedPriority: 4500},
	}
	single := SearchResultItem{
		Torrent:  domain.TorrentInfo{Title: "Same.Movie.2023.2160p", Seeders: 1, SeedersKnown: true, DownloadVolumeFactor: 0},
		Decision: &domain.FilterDecision{Passed: true, EncodedPriority: 4500},
	}
	healthy := SearchResultItem{
		Torrent:  domain.TorrentInfo{Title: "Same.Movie.2023.2160p", Seeders: 8, SeedersKnown: true, DownloadVolumeFactor: 1},
		Decision: &domain.FilterDecision{Passed: true, EncodedPriority: 2600},
	}

	if !isBetterDedupCandidate(healthy, single) {
		t.Fatalf("跨站去重时健康多做种(8)应优于 1 保种")
	}
	if !isBetterDedupCandidate(single, dead) {
		t.Fatalf("跨站去重时 1 保种应优于确凿断种(0)")
	}
	if isBetterDedupCandidate(dead, healthy) {
		t.Fatalf("跨站去重时确凿断种(0)不得覆盖健康多做种(8)")
	}
}

func TestParseRSSStream_TracksSeedersKnownWithoutPenalizingPlainRSS(t *testing.T) {
	site := &ResolvedSite{
		Def:     SiteDefinition{Name: "SiteA", Domain: "sitea.example.test", URL: "https://sitea.example.test/"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "SiteA", Domain: "sitea.example.test"},
	}

	plainRSS := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Demo.Movie.2023.2160p.WEB-DL-GroupA</title>
    <link>https://sitea.example.test/details.php?id=101</link>
    <enclosure url="https://sitea.example.test/download.php?id=101" length="1073741824" type="application/x-bittorrent"/>
  </item>
</channel></rss>`

	plainItems, err := ParseRSSStream(strings.NewReader(plainRSS), site)
	if err != nil || len(plainItems) != 1 {
		t.Fatalf("解析普通 RSS 失败: len=%d err=%v", len(plainItems), err)
	}
	if plainItems[0].SeedersKnown {
		t.Fatalf("普通无 <seeders> 标签的 RSS 不应标记 SeedersKnown=true")
	}
	if got := domain.SeederHealthTier(plainItems[0]); got != 2 {
		t.Fatalf("普通 RSS 未上报做种数应保持健康档 2 不误伤，实际 %d", got)
	}

	torznabRSS := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>
  <item>
    <title>Demo.Movie.2023.2160p.WEB-DL-Dead</title>
    <link>https://sitea.example.test/details.php?id=102</link>
    <enclosure url="https://sitea.example.test/download.php?id=102" length="1073741824" type="application/x-bittorrent"/>
    <torznab:attr name="seeders" value="0"/>
  </item>
</channel></rss>`

	tzItems, err := ParseRSSStream(strings.NewReader(torznabRSS), site)
	if err != nil || len(tzItems) != 1 {
		t.Fatalf("解析 Torznab RSS 失败: len=%d err=%v", len(tzItems), err)
	}
	if !tzItems[0].SeedersKnown || tzItems[0].Seeders != 0 {
		t.Fatalf("显式上报 seeders=0 的 RSS 应标记 SeedersKnown=true, actual=%+v", tzItems[0])
	}
	if got := domain.SeederHealthTier(tzItems[0]); got != 0 {
		t.Fatalf("显式上报 seeders=0 应判为断种档 0，实际 %d", got)
	}
}

func TestHTMLSpider_RestoresFullSubtitleFromTitleAttributeAndMarksSeedersKnown(t *testing.T) {
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "sitea.example.test",
			Name:   "SiteA",
			URL:    "https://sitea.example.test/",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{Selector: "table.torrents > tbody > tr:has(table.torrentname)"},
				Fields: map[string]FieldConfig{
					"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
					"description": {Selector: "table.torrentname td.embedded"},
					"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
					"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
					"size":        {Selector: "td:nth-child(5)"},
					"seeders":     {Selector: "td:nth-child(6)"},
					"leechers":    {Selector: "td:nth-child(7)"},
					"grabs":       {Selector: "td:nth-child(8)"},
				},
			},
		},
		Runtime: RuntimeSiteConfig{
			ID:     1,
			Name:   "SiteA",
			Domain: "sitea.example.test",
			URL:    "https://sitea.example.test/",
		},
	}

	fullSub := "示例电影/别名A/别名B | 4K 高码 HDR | 国韩双音轨/简中硬字幕 | 类型:剧情/动作/冒险 | 主演:演员甲/演员乙"
	truncatedSub := "示例电影/别名A/别名B | 4K 高码 HDR | 国韩双音轨/简中硬字幕 | 类型:剧情/动作/冒.."

	sampleHTML := `<html><body><table class="torrents"><tbody>
<tr>
  <td class="rowfollow">电影</td>
  <td class="rowfollow">
    <table class="torrentname"><tr>
      <td class="embedded">
        <a title="Demo.Movie.2013.2160p.WEB-DL.H265.HDR-GroupA" href="details.php?id=2001"><b>Demo.Movie.2013.2160p.WEB-DL.H265.HDR-GroupA</b></a>
        <br/>
        <span class="tag">官方</span><span class="tag">中字</span>
        <span title="` + fullSub + `">` + truncatedSub + `</span>
      </td>
    </tr></table>
  </td>
  <td>0</td><td>2023-08-01</td><td>9.09 GB</td><td>0</td><td>0</td><td>12</td>
</tr>
</tbody></table></body></html>`

	sp := NewHTMLSpider(site, nil, nil)
	items, err := sp.ParseHTML(sampleHTML, false)
	if err != nil || len(items) != 1 {
		t.Fatalf("ParseHTML 失败: len=%d err=%v", len(items), err)
	}
	got := items[0]
	if got.Description != fullSub {
		t.Fatalf("应从 span[title] 恢复完整副标题，got=%q want=%q", got.Description, fullSub)
	}
	if !got.SeedersKnown || got.Seeders != 0 {
		t.Fatalf("HTML 列表明确解析到 0 做种应标记 SeedersKnown=true，actual seeders=%d known=%v", got.Seeders, got.SeedersKnown)
	}
	if domain.SeederHealthTier(got) != 0 {
		t.Fatalf("HTML 列表 0 做种应判定为断种档 0，actual=%d", domain.SeederHealthTier(got))
	}

	// 验证显式 font.subtitle（无内嵌标签）同样优先读取完整 title 属性
	explicitSite := *site
	explicitSite.Def.Torrents = &TorrentsConfig{
		List: ListSelectorConfig{Selector: "table.torrents > tbody > tr:has(table.torrentname)"},
		Fields: map[string]FieldConfig{
			"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
			"description": {Selector: "table.torrentname font.subtitle"},
			"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
			"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
			"size":        {Selector: "td:nth-child(5)"},
			"seeders":     {Selector: "td:nth-child(6)"},
			"leechers":    {Selector: "td:nth-child(7)"},
			"grabs":       {Selector: "td:nth-child(8)"},
		},
	}
	explicitHTML := `<html><body><table class="torrents"><tbody>
<tr>
  <td class="rowfollow">电影</td>
  <td class="rowfollow">
    <table class="torrentname"><tr>
      <td class="embedded">
        <a title="Demo.Movie.2013.2160p.WEB-DL.H265.HDR-GroupA" href="details.php?id=2002"><b>Demo.Movie.2013.2160p.WEB-DL.H265.HDR-GroupA</b></a>
        <br/>
        <font class="subtitle" title="` + fullSub + `">` + truncatedSub + `</font>
      </td>
    </tr></table>
  </td>
  <td>0</td><td>2023-08-01</td><td>9.09 GB</td><td>12</td><td>1</td><td>50</td>
</tr>
</tbody></table></body></html>`

	sp2 := NewHTMLSpider(&explicitSite, nil, nil)
	items2, err := sp2.ParseHTML(explicitHTML, false)
	if err != nil || len(items2) != 1 {
		t.Fatalf("显式 font.subtitle 解析失败: len=%d err=%v", len(items2), err)
	}
	if items2[0].Description != fullSub {
		t.Fatalf("显式 font.subtitle 应优先读取完整 title 属性，got=%q want=%q", items2[0].Description, fullSub)
	}
}
