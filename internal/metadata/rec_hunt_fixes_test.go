package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestRecC01_CacheKeyIncludesTypeFromLexicalHint(t *testing.T) {
	var tvCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/7001":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7001, "title": "同名电影", "release_date": "2024-01-01"})
		case "/tv/7001":
			tvCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7001, "name": "完全无关剧集", "first_air_date": "2010-01-01"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "k", HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

	// 1. 词法猜测 TV 走双路探测选中电影并写入 24h 缓存
	res1, err := agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:              7001,
		Title:               "同名电影",
		Year:                "2024",
		MediaType:           domain.MediaTypeTV,
		TypeFromLexicalHint: true,
		RecognizeMode:       true,
	})
	if err != nil || res1 == nil || res1.Media.Type != domain.MediaTypeMovie {
		t.Fatalf("step1 want movie, got res=%+v err=%v", res1, err)
	}

	// 2. 显式指定 TV（TypeFromLexicalHint=false）必须命中 TV 而非被电影缓存污染
	res2, err := agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:              7001,
		Title:               "同名电影",
		Year:                "2024",
		MediaType:           domain.MediaTypeTV,
		TypeFromLexicalHint: false,
		RecognizeMode:       true,
	})
	if err != nil || res2 == nil || res2.Media.Type != domain.MediaTypeTV {
		t.Fatalf("step2 explicit TV must not be poisoned by lexical hint cache, got res=%+v err=%v", res2, err)
	}
	if tvCalls.Load() < 1 {
		t.Fatalf("expected /tv/7001 queried, got %d", tvCalls.Load())
	}
}

func TestRecC04_ProbeTransientErrorBlocks24hPosCache(t *testing.T) {
	var movieCalls atomic.Int32
	var movieOK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/7002":
			movieCalls.Add(1)
			if !movieOK.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7002, "title": "正主电影", "release_date": "2024-05-01"})
		case "/tv/7002":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7002, "name": "无关剧集", "first_air_date": "2011-01-01"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "k", HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

	// 首次 movie 500 降级到 tv，不应写入 24h 正缓存
	_, _ = agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:        7002,
		Title:         "正主电影",
		Year:          "2024",
		RecognizeMode: true,
	})
	before := movieCalls.Load()
	movieOK.Store(true)

	// 恢复后二次查询必须重新探测 /movie/7002 并拿到正主电影
	res2, err := agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:        7002,
		Title:         "正主电影",
		Year:          "2024",
		RecognizeMode: true,
	})
	if err != nil || res2 == nil || res2.Media.Type != domain.MediaTypeMovie {
		t.Fatalf("expected recovered movie after transient probe error, got res=%+v err=%v", res2, err)
	}
	if movieCalls.Load() <= before {
		t.Fatalf("expected second probe to retry /movie/7002, before=%d after=%d", before, movieCalls.Load())
	}
}

func TestRecC06_FallbackDoubanBangumiDoNotFrankensteinUnrelatedWorks(t *testing.T) {
	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/rexxar/api/v2/search/weixin" || r.URL.Path == "/rexxar/api/v2/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"target_type": "movie", "target": map[string]any{"id": "555001", "title": "示例剧", "year": "2021"}},
				},
			})
		case r.URL.Path == "/rexxar/api/v2/movie/555001":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "555001", "title": "示例剧", "year": "2021", "type": "movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer doubanSrv.Close()

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v0/search/subjects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": 888001, "name": "无关旧番", "name_cn": "示例剧", "date": "2005-04-01", "type": 2},
				},
			})
		case r.URL.Path == "/v0/subjects/888001":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 888001, "name": "无关旧番", "name_cn": "示例剧", "date": "2005-04-01", "type": 2})
		default:
			http.NotFound(w, r)
		}
	}))
	defer bgmSrv.Close()

	douban := NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, HTTPClient: doubanSrv.Client()})
	bgm := NewBangumiClient(BangumiConfig{BaseURL: bgmSrv.URL, HTTPClient: bgmSrv.Client()})
	agg := NewAggregator(AggregatorConfig{Douban: douban, Bangumi: bgm})

	res, err := agg.Scrape(context.Background(), ScrapeQuery{
		Title:         "示例剧",
		Year:          "2021",
		MediaType:     domain.MediaTypeTV,
		RecognizeMode: true,
	})
	if err != nil || res == nil || res.Media == nil {
		t.Fatalf("Scrape failed: %v", err)
	}
	if res.Media.DoubanID != "" && res.Media.BangumiID > 0 {
		t.Fatalf("unrelated 2021 Douban movie and 2005 Bangumi anime must not be merged into one MediaInfo: %+v", res.Media)
	}
}

func TestRecC07_Phase2ReverseTMDBSkippedOnPhase1RateLimit(t *testing.T) {
	var tmdbSearchHits atomic.Int32
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search/tv" || r.URL.Path == "/search/multi" || r.URL.Path == "/search/movie" {
			tmdbSearchHits.Add(1)
			w.Header().Set("Retry-After", "0")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		http.NotFound(w, r)
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rexxar/api/v2/search/weixin", "/rexxar/api/v2/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"target_type": "tv", "target": map[string]any{"id": "6001", "title": "测试番", "year": "2025"}},
				},
			})
		case "/rexxar/api/v2/tv/6001", "/rexxar/api/v2/movie/6001":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "6001", "title": "测试番", "year": "2025", "type": "tv"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer doubanSrv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "k", HTTPClient: tmdbSrv.Client()})
	tmdb.default429Backoff = time.Millisecond
	douban := NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, HTTPClient: doubanSrv.Client()})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb, Douban: douban})

	_, _ = agg.Scrape(context.Background(), ScrapeQuery{
		Title:         "测试番",
		Year:          "2025",
		MediaType:     domain.MediaTypeTV,
		Season:        2,
		RecognizeMode: true,
	})
	// Phase 1 单次 429 最多 1+2=3 次重试，Phase 2 不可再放大成 6 次
	if hits := tmdbSearchHits.Load(); hits > 3 {
		t.Fatalf("Phase 2 must skip reverse TMDB search when Phase 1 hit 429, got tmdbSearchHits=%d", hits)
	}
}

func TestRecC11_LiteDetailTransientErrorDoesNotWriteNegCache(t *testing.T) {
	var detailOK atomic.Bool
	var detailCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 9101, "name": "完全不同译名", "original_name": "日本語タイトル", "first_air_date": "2025-01-01", "vote_count": 50, "poster_path": "/p.jpg"},
				},
			})
		case "/tv/9101/alternative_titles":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/tv/9101":
			detailCalls.Add(1)
			if !detailOK.Load() {
				http.Error(w, "upstream 500", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 9101, "name": "完全不同译名", "first_air_date": "2025-01-01",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "en", "data": map[string]any{"name": "UniqueQueryAlias"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "k", HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

	_, _ = agg.Scrape(context.Background(), ScrapeQuery{
		Title:         "UniqueQueryAlias",
		Year:          "2025",
		MediaType:     domain.MediaTypeTV,
		Season:        1,
		RecognizeMode: true,
	})
	detailOK.Store(true)

	res2, err := agg.Scrape(context.Background(), ScrapeQuery{
		Title:         "UniqueQueryAlias",
		Year:          "2025",
		MediaType:     domain.MediaTypeTV,
		Season:        1,
		RecognizeMode: true,
	})
	if err != nil || res2 == nil || res2.Media == nil || res2.Media.TMDBID != 9101 {
		t.Fatalf("transient lite detail 500 must not poison 30m neg cache: res=%+v err=%v detailCalls=%d", res2, err, detailCalls.Load())
	}
}

func TestRecC12_CacheGenBlocksInFlightStaleWriteAfterDomainSwitch(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 8080, "title": "OLD_DOMAIN_TITLE", "release_date": "2024-01-01"})
	}))
	defer oldSrv.Close()

	var newHits atomic.Int32
	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 8080, "title": "NEW_DOMAIN_TITLE", "release_date": "2024-01-01"})
	}))
	defer newSrv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: oldSrv.URL, APIKeyOrToken: "old-key", HTTPClient: oldSrv.Client()})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = tmdb.GetDetail(context.Background(), domain.MediaTypeMovie, 8080, 0, "")
	}()
	<-entered
	tmdb.SetAPIKey("new-key")
	tmdb.SetDomains(newSrv.URL, "", "")
	close(release)
	wg.Wait()

	res, err := tmdb.GetDetail(context.Background(), domain.MediaTypeMovie, 8080, 0, "")
	if err != nil || res == nil || res.Media.Title != "NEW_DOMAIN_TITLE" {
		t.Fatalf("expected NEW_DOMAIN_TITLE after switching domains, got res=%+v err=%v newHits=%d", res, err, newHits.Load())
	}
	if newHits.Load() < 1 {
		t.Fatalf("expected new server hit >= 1, got %d", newHits.Load())
	}
}
