package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue60MetaGateway struct {
	byQuery map[string]*domain.MediaInfo
	calls   []string
}

func (g *issue60MetaGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue60MetaGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue60MetaGateway) GetMediaDetail(_ context.Context, source, id string, _ domain.MediaType) (*domain.MediaInfo, error) {
	key := source + ":" + id
	g.calls = append(g.calls, key)
	if info, ok := g.byQuery[key]; ok && info != nil {
		cp := *info
		return &cp, nil
	}
	return nil, nil
}

func (g *issue60MetaGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}

func (g *issue60MetaGateway) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue60MetaGateway) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type issue60Recognizer struct{}

func (r *issue60Recognizer) Parse(_ context.Context, title, subtitle string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	return metainfo.ParseTitle(title, subtitle), nil
}

func (r *issue60Recognizer) ParseBatch(_ context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		out[i] = metainfo.ParseTitle(it.Title, it.Subtitle)
	}
	return out, nil
}

type issue60Dispatcher struct {
	calls []string
}

func (d *issue60Dispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.calls = append(d.calls, tor.Title)
	return "mock-hash-001", nil
}

func (d *issue60Dispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *issue60Dispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func TestIssue60_SubscribeMediaIdentityPersistenceAndBackfill(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)

	// 1. 仅传 tmdbid 时自动持久化 media_source=themoviedb, media_id=311842
	id1, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:   "FX战士久留美",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 311842,
		Season: 1,
		State:  SubscribeStateNew,
	})
	if err != nil {
		t.Fatalf("create sub 1: %v", err)
	}
	got1, err := repo.GetSubscribe(ctx, id1)
	if err != nil || got1 == nil {
		t.Fatalf("get sub 1: %v", err)
	}
	if got1.MediaSource != "themoviedb" || got1.MediaID != "311842" || got1.TMDBID != 311842 {
		t.Fatalf("期望 media_source=themoviedb, media_id=311842, tmdbid=311842，实际: %+v", got1)
	}

	// 2. 仅传 media_source + media_id（tmdbid=0）时反向归一化填充 tmdbid
	rec2 := &SubscribeRecord{
		Name:        "测试剧集",
		Year:        "2026",
		Type:        domain.MediaTypeTV,
		MediaSource: "tmdb",
		MediaID:     "998877",
		Season:      1,
		State:       SubscribeStateNew,
	}
	NormalizeSubscribeMediaIdentity(rec2)
	if rec2.TMDBID != 998877 || rec2.MediaSource != "themoviedb" || rec2.MediaID != "998877" {
		t.Fatalf("NormalizeSubscribeMediaIdentity 反向补全失败: %+v", rec2)
	}

	// 3. 历史旧数据（数据库 media_source/media_id 为 NULL，tmdbid=0，doubanid 有值）读取时自动推导回填
	_, err = database.Exec(ctx,
		`INSERT INTO subscribe (name, year, type, tmdbid, doubanid, media_source, media_id, season, state)
		 VALUES (?, ?, ?, 0, ?, NULL, NULL, 1, 'R')`,
		"旧豆瓣订阅", "2026", "电视剧", "37923549",
	)
	if err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	list, err := repo.ListAllSubscribesLite(ctx)
	if err != nil {
		t.Fatalf("list lite: %v", err)
	}
	var legacy *SubscribeRecord
	for _, it := range list {
		if it.DoubanID == "37923549" {
			legacy = it
			break
		}
	}
	if legacy == nil {
		t.Fatalf("未找到历史豆瓣订阅")
	}
	if legacy.MediaSource != "douban" || legacy.MediaID != "37923549" {
		t.Fatalf("历史记录期望推导为 douban/37923549，实际: %s/%s", legacy.MediaSource, legacy.MediaID)
	}
}

func TestIssue60_SubscribeSearchWithoutTMDBIDEnrichesAliasesFromDouban(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 模拟脱敏公开站点 RSS 返回英文主标题候选
	ptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>FX Senshi Kurumi chan S01E12 2026 1080p LINETV WEB-DL H264 AAC-TEST</title>
    <enclosure url="https://mock.example.com/download.php?id=1001" length="886886400" type="application/x-bittorrent" />
    <link>https://mock.example.com/details.php?id=1001</link>
  </item>
</channel></rss>`))
	}))
	defer ptSrv.Close()

	// 构造仅有 doubanid=37923549、tmdbid=0 的订阅（复现 Issue #60 旧订阅 ID 25 场景）
	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "FX战士久留美",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       0,
		DoubanID:     "37923549",
		Season:       1,
		TotalEpisode: 12,
		StartEpisode: 12,
		LackEpisode:  1,
		MissingEpisodes: map[string][]int{
			"1": {12},
		},
		State:            SubscribeStateRunning,
		SkipLibraryCheck: true,
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	metaGW := &issue60MetaGateway{
		byQuery: map[string]*domain.MediaInfo{
			"douban:37923549": {
				Type:          domain.MediaTypeTV,
				Title:         "FX战士久留美",
				EnTitle:       "FX Senshi Kurumi-chan",
				OriginalTitle: "FX戦士くるみちゃん",
				Year:          "2026",
				TMDBID:        311842,
				DoubanID:      "37923549",
			},
		},
	}
	recog := &issue60Recognizer{}
	mediaChain := NewMediaChain(recog, metaGW)

	ptURL, err := url.Parse(ptSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	offlineClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = ptURL.Scheme
			cloned.URL.Host = ptURL.Host
			return http.DefaultTransport.RoundTrip(cloned)
		}),
	}

	bundle, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	siteRepo := &memSiteRepo{
		sites: []indexer.RuntimeSiteConfig{{
			ID:       1,
			Name:     "MockPublicRSS",
			Domain:   "nyaa.si",
			URL:      ptSrv.URL,
			Public:   true,
			IsActive: true,
			Timeout:  5,
		}},
	}
	siteChain := NewSiteChain(bundle, nil, nil, nil, siteRepo)
	spiders := indexer.NewSpiderRegistry(offlineClient, nil)
	engine := indexer.NewSearchEngine(spiders, nil)
	searchChain := NewSearchChain(siteChain, engine, recog, nil)

	dl := &issue60Dispatcher{}
	subChain := NewSubscribeChain(SubscribeChainDeps{
		Repo:        repo,
		SearchChain: searchChain,
		MediaChain:  mediaChain,
		Recognizer:  recog,
		Dispatcher:  dl,
	})

	round, err := subChain.ExecuteSubscribeSearch(ctx, subID, "manual", nil)
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch err: %v", err)
	}
	if round.TotalFound != 1 {
		t.Fatalf("期望命中 1 条候选（不被相关性误过滤），实际 TotalFound=%d, SkipReason=%q", round.TotalFound, round.SkipReason)
	}
	if round.SelectedCount != 1 || len(dl.calls) != 1 {
		t.Fatalf("期望选中并推送 1 条 E12 资源，实际 SelectedCount=%d, dlCalls=%d, cands=%+v", round.SelectedCount, len(dl.calls), round.Candidates)
	}
}
