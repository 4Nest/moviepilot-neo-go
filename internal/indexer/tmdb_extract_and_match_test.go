package indexer

import (
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestRSSAndTorznabTMDBExtraction(t *testing.T) {
	xmlDoc := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>TestSiteA Torrents</title>
    <item>
      <title><![CDATA[[电影]The Human Centipede 2 2011 1080p Blu-ray AVC-BLoz[人体蜈蚣2 | 类型：恐怖][43.26 GB][官方]]]></title>
      <link>https://tracker-a.example/details.php?id=760959</link>
      <description><![CDATA[<p><a href="https://www.themoviedb.org/movie/74997">TMDB</a> · <a href="https://movie.douban.com/subject/4099277/">豆瓣</a></p>]]></description>
      <category>电影</category>
      <enclosure url="https://tracker-a.example/download.php?id=760959" length="46448001484" type="application/x-bittorrent" />
    </item>
    <item>
      <title><![CDATA[[剧集]Show Without Subtitle S01E05 2026 1080p WEB-DL H265-ADWeb[1.20 GB][官方]]]></title>
      <link>https://tracker-a.example/details.php?id=760960</link>
      <description><![CDATA[<p><a href="https://www.themoviedb.org/tv/296785">TMDB</a> · <a href="https://movie.douban.com/subject/37862630/">豆瓣</a> · <a href="https://www.imdb.com/title/tt31234567/">IMDb</a></p>]]></description>
      <category>剧集</category>
      <enclosure url="https://tracker-a.example/download.php?id=760960" length="1288490188" type="application/x-bittorrent" />
    </item>
    <item>
      <title><![CDATA[[剧集]Little Busters S02 2013 1080p BluRay x264-ADE[19.36 GB][官方 | 动画]]]></title>
      <link>https://tracker-a.example/details.php?id=760957</link>
      <description><![CDATA[<p><a href="https://movie.douban.com/subject/23712033/">豆瓣</a></p>]]></description>
      <category>剧集</category>
      <enclosure url="https://tracker-a.example/download.php?id=760957" length="20787866206" type="application/x-bittorrent" />
    </item>
    <item>
      <title>Custom XML Tag Release 2026 2160p WEB-DL</title>
      <link>https://example.org/details.php?id=1001</link>
      <description><![CDATA[官方中字首发版本 <a href="https://www.themoviedb.org/movie/550">TMDB</a>]]></description>
      <enclosure url="https://example.org/download.php?id=1001" length="1000000000" type="application/x-bittorrent" />
    </item>
    <item>
      <title>Torznab Attr Release S01E01 1080p</title>
      <link>https://example.org/details.php?id=1002</link>
      <tmdbid>tmdb:tv:1399</tmdbid>
      <enclosure url="https://example.org/download.php?id=1002" length="1000000000" type="application/x-bittorrent" />
    </item>
    <item>
      <title>Torznab Numeric Attr Release 2025 1080p</title>
      <link>https://example.org/details.php?id=1003</link>
      <torznab:attr name="tmdbid" value="87" />
      <torznab:attr name="tmdbtype" value="movie" />
      <enclosure url="https://example.org/download.php?id=1003" length="1000000000" type="application/x-bittorrent" />
    </item>
  </channel>
</rss>`

	site := &ResolvedSite{
		Def:     SiteDefinition{Name: "TestSiteA", Domain: "tracker-a.example"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "TestSiteA", Domain: "tracker-a.example"},
	}
	rssURL := "https://tracker-a.example/torrentrss.php?rows=50&icat=1&ismalldescr=1&isize=1&itags=1"
	items, err := ParseRSSStreamWithURL(strings.NewReader(xmlDoc), site, rssURL)
	if err != nil {
		t.Fatalf("ParseRSSStreamWithURL 失败: %v", err)
	}
	if len(items) != 6 {
		t.Fatalf("期望解析 6 条 RSS，实际=%d", len(items))
	}

	// 1. 电影带标题副标题 + description 纯 TMDB/豆瓣外链
	if items[0].TMDBID != 74997 || items[0].TMDBMediaType != domain.MediaTypeMovie {
		t.Fatalf("item[0] TMDB 解析异常: id=%d type=%q", items[0].TMDBID, items[0].TMDBMediaType)
	}
	if !strings.Contains(items[0].Description, "人体蜈蚣2") {
		t.Fatalf("item[0] 副标题应保留标题中提取的中文副标题，实际=%q", items[0].Description)
	}

	// 2. 剧集无标题副标题 + description 纯外链行（TMDB + 豆瓣 + IMDb）：应提取双 ID 且清空无意义 "TMDB · 豆瓣 · IMDb"
	if items[1].TMDBID != 296785 || items[1].TMDBMediaType != domain.MediaTypeTV || items[1].IMDBID != "tt31234567" {
		t.Fatalf("item[1] 外部 ID 提取异常: tmdb=%d type=%q imdb=%q", items[1].TMDBID, items[1].TMDBMediaType, items[1].IMDBID)
	}
	if items[1].Description != "" {
		t.Fatalf("item[1] 纯外链标签 description 应清空防污染，实际=%q", items[1].Description)
	}

	// 3. 仅有豆瓣链接的纯外链行：无 TMDB 且 description 清空
	if items[2].TMDBID != 0 || items[2].Description != "" {
		t.Fatalf("item[2] 仅豆瓣纯外链 description 应清空且无 TMDB，实际 tmdb=%d desc=%q", items[2].TMDBID, items[2].Description)
	}

	// 4. 混合正文副标题 + TMDB 链接：提取 TMDB 且保留正文副标题
	if items[3].TMDBID != 550 || items[3].TMDBMediaType != domain.MediaTypeMovie {
		t.Fatalf("item[3] TMDB 提取异常: id=%d type=%q", items[3].TMDBID, items[3].TMDBMediaType)
	}
	if !strings.Contains(items[3].Description, "官方中字首发版本") {
		t.Fatalf("item[3] 含正文的 description 不得被误清，实际=%q", items[3].Description)
	}

	// 5. XML 直接子元素 <tmdbid>tmdb:tv:1399</tmdbid>
	if items[4].TMDBID != 1399 || items[4].TMDBMediaType != domain.MediaTypeTV {
		t.Fatalf("item[4] 直接子元素 TMDB 提取异常: id=%d type=%q", items[4].TMDBID, items[4].TMDBMediaType)
	}

	// 6. Torznab attr tmdbid + tmdbtype
	if items[5].TMDBID != 87 || items[5].TMDBMediaType != domain.MediaTypeMovie {
		t.Fatalf("item[5] Torznab attr TMDB 提取异常: id=%d type=%q", items[5].TMDBID, items[5].TMDBMediaType)
	}
}

func TestHTMLSpiderTMDBExtraction(t *testing.T) {
	reg, err := NewBundleRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("加载站点包失败: %v", err)
	}
	rs, ok := reg.ResolveSite("tracker-a.example", 2, &RuntimeSiteConfig{
		ID:     3,
		Name:   "TestSiteA",
		Domain: "tracker-a.example",
		URL:    "https://tracker-a.example/",
	})
	if !ok {
		t.Fatal("无法解析 tracker-a.example")
	}

	htmlDoc := `<html><body><table class="torrents"><tbody>
	<tr>
		<td class="rowfollow"><img alt="电影" title="电影" /></td>
		<td class="rowfollow"><table class="torrentname"><tr>
			<td class="embedded">
				<a href="details.php?id=760940&amp;hit=1" title="Sample Movie 1950 1080p BluRay x265-ADE"><b>Sample Movie 1950 1080p BluRay x265-ADE</b></a>
				<br /><span class="torrent-subtitle-text">示例老片中文副标题</span>
			</td>
			<td class="embedded">
				<a href="https://movie.douban.com/subject/1297494/">豆瓣</a>
				<a href="https://www.imdb.com/title/tt0041859/">IMDb</a>
				<a href="https://www.themoviedb.org/movie/17218" title="TMDB评分: 7.4/10"><span>7.4</span></a>
				<a href="download.php?id=760940">下载</a>
			</td>
		</tr></table></td>
		<td class="rowfollow">0</td>
		<td class="rowfollow">2026-12-18 22:00:00</td>
		<td class="rowfollow">5.20 GB</td>
		<td class="rowfollow">42</td>
		<td class="rowfollow">2</td>
		<td class="rowfollow">100</td>
	</tr>
	<tr>
		<td class="rowfollow"><img alt="剧集" title="剧集" /></td>
		<td class="rowfollow"><table class="torrentname"><tr>
			<td class="embedded">
				<a href="details.php?id=760944&amp;hit=1" title="Sample Show S01E14 2026 1080p WEB-DL-ADWeb"><b>Sample Show S01E14 2026 1080p WEB-DL-ADWeb</b></a>
				<br /><span class="torrent-subtitle-text">示例剧集 第一季 第14集</span>
			</td>
			<td class="embedded">
				<a href="https://www.themoviedb.org/tv/296785" title="TMDB评分: --/10"><span>--</span></a>
				<a href="download.php?id=760944">下载</a>
			</td>
		</tr></table></td>
		<td class="rowfollow">0</td>
		<td class="rowfollow">2026-12-18 22:12:00</td>
		<td class="rowfollow">267.04 MB</td>
		<td class="rowfollow">47</td>
		<td class="rowfollow">1</td>
		<td class="rowfollow">88</td>
	</tr>
	</tbody></table></body></html>`

	sp := NewHTMLSpider(rs, nil, nil)
	items, err := sp.ParseHTML(htmlDoc, false)
	if err != nil {
		t.Fatalf("ParseHTML 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("期望解析 2 条种子，实际=%d", len(items))
	}
	if items[0].TMDBID != 17218 || items[0].TMDBMediaType != domain.MediaTypeMovie || items[0].IMDBID != "tt0041859" {
		t.Fatalf("电影行 TMDB/IMDb 解析异常: tmdb=%d type=%q imdb=%q", items[0].TMDBID, items[0].TMDBMediaType, items[0].IMDBID)
	}
	if items[1].TMDBID != 296785 || items[1].TMDBMediaType != domain.MediaTypeTV {
		t.Fatalf("剧集行 TMDB 解析异常: tmdb=%d type=%q", items[1].TMDBID, items[1].TMDBMediaType)
	}

	// 验证兜底现代 div 卡片路径同样能提取 TMDB 链接
	fallbackHTML := `<html><body>
	<div class="card">
		<a href="details.php?id=90001"><b>Fallback Show S01E01 2026 1080p</b></a>
		<a href="download.php?id=90001">DL</a>
		<a href="https://www.themoviedb.org/tv/303973">TMDB</a>
		<div>2.5 GB</div>
	</div>
	</body></html>`
	fbItems, ferr := sp.ParseHTML(fallbackHTML, false)
	if ferr != nil || len(fbItems) != 1 || fbItems[0].TMDBID != 303973 || fbItems[0].TMDBMediaType != domain.MediaTypeTV {
		t.Fatalf("fallback HTML 解析 TMDB 异常: err=%v items=%+v", ferr, fbItems)
	}
}

func TestMatchTorrentTMDBAndSearchPriority(t *testing.T) {
	movieMedia := &domain.MediaInfo{
		Type:   domain.MediaTypeMovie,
		Title:  "夺宝奇兵2",
		Year:   "1984",
		TMDBID: 87,
		IMDBID: "tt0087469",
	}

	// 1. TMDB 一致且类型一致：即便片名完全不同、无年份且 IMDb 错绑，仍以 TMDB 优先放行
	torHit := domain.TorrentInfo{
		Title:         "Obscure Alias Release 2160p WEB-DL",
		TMDBID:        87,
		TMDBMediaType: domain.MediaTypeMovie,
		IMDBID:        "tt9999999",
	}
	if !matchesExpectedMedia(torHit, &domain.ParsedMedia{Title: "Obscure Alias Release"}, movieMedia) {
		t.Fatal("TMDB 一致时应优先于 IMDb 与片名直接放行")
	}

	// 2. TMDB 不同：即便片名和 IMDb 完全一致，仍一票否决拦截
	torMismatch := domain.TorrentInfo{
		Title:         "Indiana Jones and the Temple of Doom 1984 2160p WEB-DL",
		Description:   "夺宝奇兵2",
		TMDBID:        99999,
		TMDBMediaType: domain.MediaTypeMovie,
		IMDBID:        "tt0087469",
	}
	if matchesExpectedMedia(torMismatch, &domain.ParsedMedia{Title: "夺宝奇兵2", Year: "1984"}, movieMedia) {
		t.Fatal("TMDB 不同时即使 IMDb 与片名相同也应一票否决拦截")
	}

	// 3. 同数字 ID 但电影 vs 剧集跨类型撞号：严格拦截
	torCrossType := domain.TorrentInfo{
		Title:         "Cross Type Show S01E01 2024 1080p",
		TMDBID:        87,
		TMDBMediaType: domain.MediaTypeTV,
	}
	if matchesExpectedMedia(torCrossType, &domain.ParsedMedia{Title: "Cross Type Show", Type: domain.MediaTypeTV}, movieMedia) {
		t.Fatal("movie#87 与 tv#87 跨类型撞号必须拦截")
	}

	// 4. 无显式类型的纯数字 TMDBID + 电影目标遇到 S01E01 剧集特征：严格拦截
	s1, e1 := 1, 1
	torNumericCross := domain.TorrentInfo{
		Title:  "Some Series S01E01 2024 1080p",
		TMDBID: 87,
	}
	if matchesExpectedMedia(torNumericCross, &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s1, BeginEpisode: &e1}, movieMedia) {
		t.Fatal("无类型纯数字 TMDBID 遇到剧集特征不得命中电影目标")
	}

	// 5. isQualifiedHit：TMDB 优先级同样生效
	req := SearchRequest{
		MediaType:      domain.MediaTypeMovie,
		ExpectedTMDBID: 87,
		ExpectedIMDBID: "tt0087469",
	}
	if !isQualifiedHit(SearchResultItem{Torrent: torHit}, req) {
		t.Fatal("isQualifiedHit: TMDB 命中时应优先于冲突 IMDb 放行")
	}
	if isQualifiedHit(SearchResultItem{Torrent: torMismatch}, req) {
		t.Fatal("isQualifiedHit: TMDB 冲突时必须拦截")
	}
	if isQualifiedHit(SearchResultItem{Torrent: torCrossType}, req) {
		t.Fatal("isQualifiedHit: TMDB 跨类型冲突必须拦截")
	}
}
