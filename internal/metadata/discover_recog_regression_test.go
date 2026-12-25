package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestRecognizeCacheSeparatesEpisodeBucketsPreventsCrossContamination(t *testing.T) {
	ctx := context.Background()
	var searchCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv":
			searchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             1001,
						"name":           "Swallowed Star",
						"original_name":  "吞噬星空",
						"first_air_date": "2020-11-29",
						"vote_count":     200,
						"poster_path":    "/a.jpg",
					},
					{
						"id":             2002,
						"name":           "Swallowed Star",
						"original_name":  "Swallowed Star Reboot",
						"first_air_date": "2024-01-01",
						"vote_count":     200,
						"poster_path":    "/b.jpg",
					},
				},
			})
		case "/tv/1001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 1001,
				"name":               "Swallowed Star",
				"first_air_date":     "2020-11-29",
				"number_of_seasons":  1,
				"number_of_episodes": 150,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 150, "air_date": "2020-11-29"},
				},
			})
		case "/tv/2002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 2002,
				"name":               "Swallowed Star",
				"first_air_date":     "2024-01-01",
				"number_of_seasons":  1,
				"number_of_episodes": 12,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 12, "air_date": "2024-01-01"},
				},
			})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{TMDB: cli})
	defer agg.Close()

	qEp1 := ScrapeQuery{
		Title:         "Swallowed Star",
		Year:          "2024",
		MediaType:     domain.MediaTypeTV,
		Season:        1,
		Episode:       1,
		RecognizeMode: true,
	}
	qEp12 := qEp1
	qEp12.Episode = 12
	qEp120 := qEp1
	qEp120.Episode = 120

	// 1. Episode=1 命中 2024 版 TMDBID=2002 并写入 e1 桶缓存
	resEp1, err := agg.Scrape(ctx, qEp1)
	if err != nil || resEp1 == nil || resEp1.Media == nil || resEp1.Media.TMDBID != 2002 {
		t.Fatalf("expected Ep1 -> 2002, got res=%+v err=%v", resEp1, err)
	}
	callsAfterEp1 := searchCalls.Load()

	// 2. 同桶常规集号 Episode=12 复用缓存不额外触发搜索
	resEp12, err := agg.Scrape(ctx, qEp12)
	if err != nil || resEp12 == nil || resEp12.Media == nil || resEp12.Media.TMDBID != 2002 {
		t.Fatalf("expected Ep12 -> 2002, got res=%+v err=%v", resEp12, err)
	}
	if searchCalls.Load() != callsAfterEp1 {
		t.Fatalf("expected Ep12 to hit same bucket cache without extra search, before=%d after=%d", callsAfterEp1, searchCalls.Load())
	}

	// 3. 长番高集号 Episode=120 落入独立桶 e100，必须精准识别为 150 集长番 TMDBID=1001
	resEp120, err := agg.Scrape(ctx, qEp120)
	if err != nil || resEp120 == nil || resEp120.Media == nil {
		t.Fatalf("Scrape(Ep120) failed: %v", err)
	}
	if resEp120.Media.TMDBID != 1001 {
		t.Fatalf("expected Ep120 to select long-running show 1001 without cache contamination, got %d", resEp120.Media.TMDBID)
	}
}

func TestExplicitTMDBIDDualProbeSiblingErrorAllowsPositiveCacheAndPreservesNegCacheGuard(t *testing.T) {
	t.Run("主源成功且兄弟侧500时不阻断24h正缓存写入", func(t *testing.T) {
		var movieHits atomic.Int32
		var tvHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/3/movie/555":
				movieHits.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":555,"title":"Probe Test Movie","original_title":"Probe Test Movie","release_date":"2024-01-02","overview":"ok","vote_average":7.0,"genres":[],"poster_path":"/p.jpg"}`))
			case "/3/tv/555":
				tvHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"status_message":"Internal Server Error"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-token", Language: "zh-CN"})
		cli.SetHTTPClient(srv.Client())
		cli.SetDomains(srv.URL+"/3", srv.URL+"/t/p/w500", srv.URL+"/t/p/original")
		agg := NewAggregator(AggregatorConfig{TMDB: cli})
		defer agg.Close()

		q := ScrapeQuery{
			TMDBID:              555,
			MediaType:           domain.MediaTypeMovie,
			TypeFromLexicalHint: true,
			RecognizeMode:       true,
		}
		ctx := context.Background()

		res1, err1 := agg.Scrape(ctx, q)
		if err1 != nil || res1 == nil || res1.Media == nil || res1.Media.TMDBID != 555 {
			t.Fatalf("first scrape failed: res=%+v err=%v", res1, err1)
		}
		hitsAfterFirst := movieHits.Load() + tvHits.Load()

		recogKey := buildRecognizeCacheKey(q)
		cached, _, hit := agg.recogCache.getWithTTL(recogKey)
		if !hit || cached == nil || cached.Media == nil || cached.Media.TMDBID != 555 {
			t.Fatalf("expected 24h positive cache written for confirmed primary match, hit=%v cached=%+v", hit, cached)
		}

		res2, err2 := agg.Scrape(ctx, q)
		if err2 != nil || res2 == nil || res2.Media == nil || res2.Media.TMDBID != 555 {
			t.Fatalf("second scrape failed: res=%+v err=%v", res2, err2)
		}
		hitsAfterSecond := movieHits.Load() + tvHits.Load()
		if hitsAfterSecond != hitsAfterFirst {
			t.Fatalf("expected second scrape to hit positive cache without extra upstream calls: %d -> %d", hitsAfterFirst, hitsAfterSecond)
		}
	})

	t.Run("双路均遭遇TMDB500时严守REC-C11不写30m负缓存", func(t *testing.T) {
		var recovered atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if !recovered.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"status_message":"Internal Server Error"}`))
				return
			}
			if r.URL.Path == "/3/movie/556" {
				_, _ = w.Write([]byte(`{"id":556,"title":"Recovered Movie","release_date":"2025-01-01"}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cli := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-token", Language: "zh-CN"})
		cli.SetHTTPClient(srv.Client())
		cli.SetDomains(srv.URL+"/3", srv.URL+"/t/p/w500", srv.URL+"/t/p/original")
		agg := NewAggregator(AggregatorConfig{TMDB: cli})
		defer agg.Close()

		q := ScrapeQuery{
			TMDBID:              556,
			MediaType:           domain.MediaTypeMovie,
			TypeFromLexicalHint: true,
			RecognizeMode:       true,
		}
		if _, err := agg.Scrape(context.Background(), q); err == nil {
			t.Fatalf("expected error when both probes return 500")
		}
		if _, _, negHit := agg.recogCache.getWithTTL(buildRecognizeNegCacheKey(q)); negHit {
			t.Fatalf("transient 500 must not write 30m negative cache")
		}
		recovered.Store(true)
		res, err := agg.Scrape(context.Background(), q)
		if err != nil || res == nil || res.Media == nil || res.Media.TMDBID != 556 {
			t.Fatalf("expected recovery after transient 500, res=%+v err=%v", res, err)
		}
	})
}

func TestDiscoverDedupePreservesConflictingProviderIDsAndMergesCrossSource(t *testing.T) {
	ctx := context.Background()

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/subjects" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 2,
				"data": []map[string]any{
					{
						"id":       10001,
						"type":     2,
						"name":     "Isekai Quest",
						"name_cn":  "异世界冒险",
						"date":     "2026-04-01",
						"platform": "TV",
						"rating":   map[string]any{"score": 8.1, "total": 500, "rank": 10},
					},
					{
						"id":       10002,
						"type":     2,
						"name":     "Isekai Quest",
						"name_cn":  "异世界冒险",
						"date":     "2026-04-15",
						"platform": "OVA",
						"rating":   map[string]any{"score": 7.5, "total": 200, "rank": 80},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer bgmSrv.Close()

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/discover/movie" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             20001,
						"title":          "Home",
						"original_title": "Home",
						"release_date":   "2024-03-01",
						"vote_average":   7.4,
					},
					{
						"id":             20002,
						"title":          "Home",
						"original_title": "Home",
						"release_date":   "2024-09-10",
						"vote_average":   6.8,
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{
					"id":             "30001",
					"title":          "Home",
					"card_subtitle":  "2024 / 剧情",
					"type":           "movie",
					"rating":         map[string]any{"value": 7.6},
				},
			},
		})
	}))
	defer doubanSrv.Close()

	bgmCli := NewBangumiClient(BangumiConfig{BaseURL: bgmSrv.URL, HTTPClient: bgmSrv.Client()})
	tmdbCli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL,
		HTTPClient:    tmdbSrv.Client(),
	})
	doubanCli := NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, HTTPClient: doubanSrv.Client()})
	agg := NewAggregator(AggregatorConfig{Bangumi: bgmCli, TMDB: tmdbCli, Douban: doubanCli})
	defer agg.Close()

	// 1. Bangumi 同年同名 TV 与 OVA 的 BangumiID 冲突，必须各自保留
	bgmRes, err := agg.DiscoverWithMeta(ctx, DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
		SortBy:      "rank",
		Page:        1,
	})
	if err != nil {
		t.Fatalf("Bangumi DiscoverWithMeta failed: %v", err)
	}
	if len(bgmRes.Items) != 2 || bgmRes.Items[0].BangumiID != 10001 || bgmRes.Items[1].BangumiID != 10002 {
		t.Fatalf("expected both conflicting Bangumi items preserved, got=%+v", bgmRes.Items)
	}

	// 2. TMDB 同年同名不同 TMDBID 电影必须各自保留
	tmdbRes, err := agg.DiscoverWithMeta(ctx, DiscoverRequest{
		Sources:   []string{SourceTMDB},
		Category:  "discover",
		MediaType: domain.MediaTypeMovie,
		Page:      1,
	})
	if err != nil {
		t.Fatalf("TMDB DiscoverWithMeta failed: %v", err)
	}
	if len(tmdbRes.Items) != 2 || tmdbRes.Items[0].TMDBID != 20001 || tmdbRes.Items[1].TMDBID != 20002 {
		t.Fatalf("expected both conflicting TMDB items preserved, got=%+v", tmdbRes.Items)
	}

	// 3. 跨源（TMDB + Douban）无冲突同名条目仍正常合并补全 DoubanID，且不吞并同源第 2 条 TMDB 作品
	crossRes, err := agg.DiscoverWithMeta(ctx, DiscoverRequest{
		Sources:   []string{SourceTMDB, SourceDouban},
		Category:  "discover",
		MediaType: domain.MediaTypeMovie,
		Page:      1,
	})
	if err != nil {
		t.Fatalf("Cross-source DiscoverWithMeta failed: %v", err)
	}
	if len(crossRes.Items) != 2 {
		t.Fatalf("expected 2 items after cross-source merge + conflict preservation, got %d: %+v", len(crossRes.Items), crossRes.Items)
	}
	if crossRes.Items[0].TMDBID != 20001 || crossRes.Items[0].DoubanID != "30001" || crossRes.Items[1].TMDBID != 20002 {
		t.Fatalf("unexpected cross-source merge result: %+v", crossRes.Items)
	}
}

func TestTMDBClientSetLanguageConcurrentReadsRaceFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/101/credits":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cast": []map[string]any{{"id": 1, "name": "Actor A"}},
				"crew": []map[string]any{{"id": 2, "name": "Director B", "job": "Director"}},
			})
		case "/person/9":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        9,
				"name":      "Person Name",
				"biography": "",
			})
		case "/person/9/combined_credits":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cast": []map[string]any{{"id": 101, "media_type": "movie", "title": "Sample"}},
			})
		case "/search/person":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"id": 9, "name": "Person Name"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{"id": 101, "media_type": "movie", "title": "Sample Movie", "release_date": "2025-01-01"},
				},
			})
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	ctx := context.Background()
	langs := []string{"zh-CN", "en-US", "ja-JP"}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			cli.SetLanguage(langs[i%len(langs)])
		}
	}()

	readers := []func(){
		func() { _, _ = cli.Search(ctx, "sample", domain.MediaTypeMovie, "2025", 1) },
		func() { _, _ = cli.Discover(ctx, domain.MediaTypeTV, map[string]string{"page": "1"}) },
		func() { _, _ = cli.Trending(ctx, domain.MediaTypeMovie, "week", 1) },
		func() { _, _ = cli.Popular(ctx, domain.MediaTypeTV, 1) },
		func() { _, _ = cli.TopRated(ctx, domain.MediaTypeMovie, 1) },
		func() { _, _ = cli.GetCredits(ctx, domain.MediaTypeMovie, 101) },
		func() { _, _ = cli.GetRecommendations(ctx, domain.MediaTypeMovie, 101, 1) },
		func() { _, _ = cli.GetSimilar(ctx, domain.MediaTypeMovie, 101, 1) },
		func() { _, _ = cli.GetPersonDetail(ctx, 9) },
		func() { _, _ = cli.GetPersonCredits(ctx, 9) },
		func() { _, _ = cli.SearchPersons(ctx, "Person", 1) },
		func() { _, _ = cli.SearchCollections(ctx, "Sample", 1) },
	}
	for _, fn := range readers {
		wg.Add(1)
		go func(call func()) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				call()
			}
		}(fn)
	}
	wg.Wait()
}
