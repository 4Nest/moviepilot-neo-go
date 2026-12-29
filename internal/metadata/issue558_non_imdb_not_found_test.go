package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue558_NonIMDBNotFoundAndNegCacheReturnErrNoMetadataResult(t *testing.T) {
	ctx := context.Background()

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/999999", "/find/30429001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []any{},
				"tv_results":    []any{},
			})
		case "/movie/500001":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/subject/404001"):
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(r.URL.Path, "/subject/404002"):
			if strings.HasPrefix(r.URL.Path, "/rexxar/") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>页面不存在 (豆瓣)</title></head><body>404</body></html>`))
		case strings.Contains(r.URL.Path, "/subject/35004031"):
			if strings.HasPrefix(r.URL.Path, "/rexxar/") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>页面不存在 35004031 (豆瓣)</title></head><body>404</body></html>`))
		case strings.Contains(r.URL.Path, "/subject/500001"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.Contains(r.URL.Path, "/subject/403404"):
			// Rexxar 限流 403、Web 兜底 404：混合故障严禁误判为无匹配
			if strings.HasPrefix(r.URL.Path, "/rexxar/") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer doubanSrv.Close()

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/subjects/500001" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer bgmSrv.Close()

	anilistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id, _ := body.Variables["id"].(float64)
		w.Header().Set("Content-Type", "application/json")
		switch int(id) {
		case 404001:
			w.WriteHeader(http.StatusNotFound)
		case 404002:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": nil}})
		case 404003:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":   map[string]any{"Media": nil},
				"errors": []map[string]any{{"message": "Not Found."}},
			})
		case 500001:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": nil}})
		}
	}))
	defer anilistSrv.Close()

	tvdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"token": "mock-jwt"}})
		case "/series/500001/extended":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tvdbSrv.Close()

	agg := NewAggregator(AggregatorConfig{
		TMDB:    NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-key", BaseURL: tmdbSrv.URL}),
		Douban:  NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL + "/rexxar", WebBaseURL: doubanSrv.URL + "/web"}),
		Bangumi: NewBangumiClient(BangumiConfig{BaseURL: bgmSrv.URL}),
		AniList: NewAniListClient(AniListConfig{Endpoint: anilistSrv.URL}),
		TVDB:    NewTVDBClient(TVDBConfig{APIKey: "test-tvdb", BaseURL: tvdbSrv.URL}),
	})

	notFoundCases := []struct {
		name string
		q    ScrapeQuery
	}{
		{name: "douban-404", q: ScrapeQuery{DoubanID: "404001", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "douban-web-not-found-page", q: ScrapeQuery{DoubanID: "404002", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "douban-404-id-contains-500-403", q: ScrapeQuery{DoubanID: "35004031", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "bangumi-404", q: ScrapeQuery{BangumiID: 404001, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "bangumi-404-id-contains-500-403", q: ScrapeQuery{BangumiID: 35004031, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "bangumi-404-id-contains-401", q: ScrapeQuery{BangumiID: 26401999, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "anilist-404", q: ScrapeQuery{AniListID: 404001, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "anilist-null", q: ScrapeQuery{AniListID: 404002, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "anilist-graphql-not-found", q: ScrapeQuery{AniListID: 404003, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "tvdb-404", q: ScrapeQuery{TVDBID: "999999", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "tvdb-404-id-contains-429", q: ScrapeQuery{TVDBID: "30429001", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "tmdb-404", q: ScrapeQuery{TMDBID: 404001, MediaType: domain.MediaTypeMovie, Lightweight: true}},
		{name: "tmdb-404-id-contains-500-403", q: ScrapeQuery{TMDBID: 35004031, MediaType: domain.MediaTypeMovie, Lightweight: true}},
	}
	for _, tc := range notFoundCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := agg.Scrape(ctx, tc.q)
			if res != nil {
				t.Fatalf("期望无匹配返回 nil，实际=%+v", res)
			}
			if !errors.Is(err, ErrNoMetadataResult) {
				t.Fatalf("期望返回 ErrNoMetadataResult，实际 err=%v", err)
			}
		})
	}

	// 负缓存路径验证：RecognizeMode 首次无匹配写入负缓存，二次查询命中负缓存仍可被 errors.Is(err, ErrNoMetadataResult) 识别
	t.Run("negcache-hit-wraps-ErrNoMetadataResult", func(t *testing.T) {
		q := ScrapeQuery{DoubanID: "404001", MediaType: domain.MediaTypeTV, RecognizeMode: true}
		if _, err := agg.Scrape(ctx, q); !errors.Is(err, ErrNoMetadataResult) {
			t.Fatalf("首次无匹配应返回 ErrNoMetadataResult，实际=%v", err)
		}
		_, err := agg.Scrape(ctx, q)
		if !errors.Is(err, ErrNoMetadataResult) {
			t.Fatalf("负缓存命中应可被 errors.Is(err, ErrNoMetadataResult) 识别，实际=%v", err)
		}
		if !strings.Contains(err.Error(), "缓存命中") {
			t.Fatalf("二次查询应命中负缓存，实际 err=%v", err)
		}
	})

	// 真实上游错误（5xx / 403 混合故障）严禁伪装成 ErrNoMetadataResult
	upstreamErrCases := []struct {
		name string
		q    ScrapeQuery
	}{
		{name: "douban-500", q: ScrapeQuery{DoubanID: "500001", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "douban-403-and-404-mixed", q: ScrapeQuery{DoubanID: "403404", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "bangumi-500", q: ScrapeQuery{BangumiID: 500001, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "anilist-500", q: ScrapeQuery{AniListID: 500001, MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "tvdb-502", q: ScrapeQuery{TVDBID: "500001", MediaType: domain.MediaTypeTV, Lightweight: true}},
		{name: "tmdb-500", q: ScrapeQuery{TMDBID: 500001, MediaType: domain.MediaTypeMovie, Lightweight: true}},
	}
	for _, tc := range upstreamErrCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := agg.Scrape(ctx, tc.q)
			if err == nil {
				t.Fatalf("期望返回真实上游错误，实际 nil")
			}
			if errors.Is(err, ErrNoMetadataResult) {
				t.Fatalf("真实上游故障严禁伪装为 ErrNoMetadataResult，实际 err=%v", err)
			}
		})
	}
}
