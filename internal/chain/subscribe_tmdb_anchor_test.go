package chain

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestSubscribeTMDBBidirectionalAnchorAndPriority(t *testing.T) {
	ctx := context.Background()

	// 1. 电影订阅：生僻译名 + 无年份，靠站点 RSS TMDBID 直接命中，且 TMDB 优先于冲突 IMDb
	movieSub := &SubscribeRecord{
		ID:     101,
		Name:   "夺宝奇兵2",
		Type:   domain.MediaTypeMovie,
		Year:   "1984",
		TMDBID: 87,
		IMDBID: "tt0087469",
	}
	hitTor := domain.TorrentInfo{
		SiteID:        1,
		Title:         "Maharaja Temple Mystery 2160p WEB-DL H265-XEBEC",
		TMDBID:        87,
		TMDBMediaType: domain.MediaTypeMovie,
		IMDBID:        "tt9999999", // 故意冲突，验证 TMDB 优先于 IMDb
	}
	hitItem := indexer.SearchResultItem{
		Torrent: hitTor,
		Parsed:  &domain.ParsedMedia{Title: "Maharaja Temple Mystery", Type: domain.MediaTypeMovie},
	}
	if !rssItemMatchesSubscribe(movieSub, hitItem) {
		t.Fatal("电影订阅应通过站点 TMDBID 强锚定直接命中（且优先于冲突 IMDb）")
	}
	if ok, reason := matchSubscribeFilters(movieSub, hitTor, hitItem.Parsed); !ok {
		t.Fatalf("matchSubscribeFilters 应放行 TMDB 强锚定电影（即使无年份）: %s", reason)
	}

	// 2. 同名异作（片名与 IMDb 完全相同，但 TMDBID 不同）：一票否决拦截
	wrongTMDBTor := domain.TorrentInfo{
		SiteID:        1,
		Title:         "Indiana Jones and the Temple of Doom 1984 2160p WEB-DL",
		Description:   "夺宝奇兵2",
		TMDBID:        55555,
		TMDBMediaType: domain.MediaTypeMovie,
		IMDBID:        "tt0087469",
	}
	wrongItem := indexer.SearchResultItem{
		Torrent: wrongTMDBTor,
		Parsed:  &domain.ParsedMedia{Title: "夺宝奇兵2", Year: "1984", Type: domain.MediaTypeMovie},
	}
	if rssItemMatchesSubscribe(movieSub, wrongItem) {
		t.Fatal("TMDBID 不同时必须一票否决拦截")
	}
	if ok, _ := matchSubscribeFilters(movieSub, wrongTMDBTor, wrongItem.Parsed); ok {
		t.Fatal("matchSubscribeFilters 对不同 TMDBID 必须拦截")
	}

	// 3. 跨电影/剧集 ID 空间撞号（movie#87 vs tv#87）：严格拦截
	crossTypeTor := domain.TorrentInfo{
		SiteID:        1,
		Title:         "Some Series S01E01 2024 1080p",
		TMDBID:        87,
		TMDBMediaType: domain.MediaTypeTV,
	}
	if rssItemMatchesSubscribe(movieSub, indexer.SearchResultItem{Torrent: crossTypeTor, Parsed: &domain.ParsedMedia{Type: domain.MediaTypeTV}}) {
		t.Fatal("movie#87 与 tv#87 跨类型撞号必须拦截")
	}

	// 4. 剧集订阅：同 TMDBID 仍必须执行季号校验（S01 订阅放行 S01E14，拒绝 S02E01 串季）
	tvSub := &SubscribeRecord{
		ID:           202,
		Name:         "打歌2026",
		Type:         domain.MediaTypeTV,
		Year:         "2025",
		Season:       1,
		TotalEpisode: 20,
		TMDBID:       296785,
	}
	s1, s2, e14, e1 := 1, 2, 14, 1
	s1Item := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:        1,
			Title:         "Unrelated English Name S01E14 2026 1080p WEB-DL-ADWeb",
			TMDBID:        296785,
			TMDBMediaType: domain.MediaTypeTV,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Unrelated English Name",
			Type:         domain.MediaTypeTV,
			BeginSeason:  &s1,
			BeginEpisode: &e14,
		},
	}
	if !rssItemMatchesSubscribe(tvSub, s1Item) {
		t.Fatal("同 TMDBID 同季 S01E14 剧集候选应命中")
	}
	s2Item := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:        1,
			Title:         "Da Ge S02E01 2026 1080p WEB-DL-ADWeb",
			TMDBID:        296785,
			TMDBMediaType: domain.MediaTypeTV,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Da Ge",
			Type:         domain.MediaTypeTV,
			BeginSeason:  &s2,
			BeginEpisode: &e1,
		},
	}
	if rssItemMatchesSubscribe(tvSub, s2Item) {
		t.Fatal("同 TMDBID 但不同季（S02 vs 订阅 S01）必须拦截防串季")
	}

	// 5. verifyCandidateSameWork：命中站点 TMDBID 免除二次 Recognize 网络消歧，不同 TMDBID 直接拦截
	metaGW := &disambigStubMetaGateway{
		byTitle: map[string]*domain.MediaInfo{
			"unrelated english name": {TMDBID: 999999, Type: domain.MediaTypeTV, Title: "Other Show"},
		},
	}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	subChain := NewSubscribeChain(SubscribeChainDeps{MediaChain: NewMediaChain(rec, metaGW)})
	okSame, reason := subChain.verifyCandidateSameWork(ctx, tvSub, s1Item.Torrent, s1Item.Parsed, nil, map[string]*domain.MediaInfo{})
	if !okSame {
		t.Fatalf("TMDB 强命中应跳过二次消歧直接放行，实际拒绝: %s", reason)
	}
	if metaGW.calls != 0 {
		t.Fatalf("TMDB 强命中不应触发 MediaChain.Recognize，实际调用=%d", metaGW.calls)
	}
	wrongTVTor := s1Item.Torrent
	wrongTVTor.TMDBID = 123456
	okSame2, _ := subChain.verifyCandidateSameWork(ctx, tvSub, wrongTVTor, s1Item.Parsed, nil, map[string]*domain.MediaInfo{})
	if okSame2 {
		t.Fatal("verifyCandidateSameWork 遇到不同 TMDBID 必须直接拦截")
	}
}

func TestRSSEndToEndProcessBatchTMDBAnchor(t *testing.T) {
	ctx := context.Background()
	xmlDoc := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0">
  <channel>
    <title>TestSiteA Torrents</title>
    <item>
      <title><![CDATA[[电影]Obscure Title Without Year 2160p WEB-DL H265-XEBEC[冷门别名][20.92 GB][官方]]]></title>
      <link>https://tracker-a.example/details.php?id=800001</link>
      <description><![CDATA[<p><a href="https://www.themoviedb.org/movie/87">TMDB</a> · <a href="https://movie.douban.com/subject/1301434/">豆瓣</a></p>]]></description>
      <category>电影</category>
      <enclosure url="https://tracker-a.example/download.php?id=800001" length="22460382197" type="application/x-bittorrent" />
    </item>
    <item>
      <title><![CDATA[[电影]Indiana Jones and the Temple of Doom 1984 2160p WEB-DL H265-FAKE[夺宝奇兵2][20.92 GB][官方]]]></title>
      <link>https://tracker-a.example/details.php?id=800002</link>
      <description><![CDATA[<p><a href="https://www.themoviedb.org/movie/999999">TMDB</a></p>]]></description>
      <category>电影</category>
      <enclosure url="https://tracker-a.example/download.php?id=800002" length="22460382197" type="application/x-bittorrent" />
    </item>
    <item>
      <title><![CDATA[[剧集]Unrelated English Title S01E14 2026 1080p WEB-DL H265-ADWeb[打歌2026 第14期][267.04 MB][官方]]]></title>
      <link>https://tracker-a.example/details.php?id=800003</link>
      <description><![CDATA[<p><a href="https://www.themoviedb.org/tv/296785">TMDB</a></p>]]></description>
      <category>剧集</category>
      <enclosure url="https://tracker-a.example/download.php?id=800003" length="280012345" type="application/x-bittorrent" />
    </item>
    <item>
      <title><![CDATA[[剧集]Unrelated English Title S02E01 2026 1080p WEB-DL H265-ADWeb[打歌2026 第二季 第1期][267.04 MB][官方]]]></title>
      <link>https://tracker-a.example/details.php?id=800004</link>
      <description><![CDATA[<p><a href="https://www.themoviedb.org/tv/296785">TMDB</a></p>]]></description>
      <category>剧集</category>
      <enclosure url="https://tracker-a.example/download.php?id=800004" length="280012345" type="application/x-bittorrent" />
    </item>
  </channel>
</rss>`

	site := &indexer.ResolvedSite{
		Def:     indexer.SiteDefinition{Name: "TestSiteA", Domain: "tracker-a.example"},
		Runtime: indexer.RuntimeSiteConfig{ID: 5, Name: "TestSiteA", Domain: "tracker-a.example"},
	}
	torrents, err := indexer.ParseRSSStreamWithURL(
		strings.NewReader(xmlDoc),
		site,
		"https://tracker-a.example/torrentrss.php?rows=50&icat=1&ismalldescr=1&isize=1&itags=1",
	)
	if err != nil || len(torrents) != 4 {
		t.Fatalf("解析站点 RSS 失败: len=%d err=%v", len(torrents), err)
	}

	repo := newMockSubRepo()
	movieSub := &SubscribeRecord{
		ID:     1,
		Name:   "夺宝奇兵2",
		Type:   domain.MediaTypeMovie,
		Year:   "1984",
		TMDBID: 87,
		State:  SubscribeStateRunning,
	}
	tvSub := &SubscribeRecord{
		ID:           2,
		Name:         "打歌2026",
		Type:         domain.MediaTypeTV,
		Year:         "2025",
		Season:       1,
		TotalEpisode: 20,
		LackEpisode:  20,
		TMDBID:       296785,
		State:        SubscribeStateRunning,
	}
	repo.subs[1] = movieSub
	repo.subs[2] = tvSub

	dl := &captureSubscribeDispatcher{}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: rec,
		Dispatcher: dl,
	})

	dlCount, err := sc.ProcessRSSBatchWithSubs(ctx, torrents, []*SubscribeRecord{movieSub, tvSub})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
	}
	if dlCount != 2 || len(dl.dispatched) != 2 {
		t.Fatalf("期望精确下载电影 800001 与剧集 S01E14 800003 共 2 条，实际 dlCount=%d dispatched=%d (%+v)", dlCount, len(dl.dispatched), dl.dispatched)
	}
	gotURLs := map[string]bool{}
	for _, d := range dl.dispatched {
		gotURLs[d.PageURL] = true
	}
	if !gotURLs["https://tracker-a.example/details.php?id=800001"] || !gotURLs["https://tracker-a.example/details.php?id=800003"] {
		t.Fatalf("下单命中列表不符，期望 800001 & 800003，实际=%v", gotURLs)
	}
}
