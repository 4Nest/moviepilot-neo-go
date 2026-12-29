package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue536_NormalizeIMDBID(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{"tt0133093", "tt0133093"},
		{"  TT0944947  ", "tt0944947"},
		{"tt1001", "tt1001"},
		{"tt1234567890", "tt1234567890"},
	}
	for _, tc := range validCases {
		got, err := NormalizeIMDBID(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeIMDBID(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"0133093",
		"tt",
		"nm0000158",
		"tt0133093abc",
		"tt0133093/../movie/603",
		"tt0133093?api_key=leak",
		"tt0133093#frag",
		"tt1234567890123",
	}
	for _, raw := range invalidCases {
		got, err := NormalizeIMDBID(raw)
		if err == nil || !errors.Is(err, ErrInvalidIMDBID) || got != "" {
			t.Fatalf("NormalizeIMDBID(%q) = (%q, %v), want ErrInvalidIMDBID", raw, got, err)
		}
	}
}

func TestIssue536_TMDBFindByExternalIDWithTypeAndValidation(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/tt0133093":
			if r.URL.Query().Get("external_source") != "imdb_id" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// 同时返回 movie_results 与 tv_results，验证 preferType 择优逻辑
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{
					{"id": 603, "title": "黑客帝国", "original_title": "The Matrix", "release_date": "1999-03-31"},
				},
				"tv_results": []map[string]any{
					{"id": 99603, "name": "黑客帝国衍生剧", "original_name": "The Matrix Series", "first_air_date": "2003-01-01"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-key", BaseURL: srv.URL})
	ctx := context.Background()

	// 非法 IMDB ID 应在发请求前被拦截
	if _, err := cli.FindByExternalIDWithType(ctx, "tt0133093/../movie/1", "imdb_id", domain.MediaTypeMovie); !errors.Is(err, ErrInvalidIMDBID) {
		t.Fatalf("非法 IMDB ID 应返回 ErrInvalidIMDBID，实际=%v", err)
	}
	if reqCount.Load() != 0 {
		t.Fatalf("非法 IMDB ID 不应发起上游 HTTP 请求，实际请求次数=%d", reqCount.Load())
	}

	mv, err := cli.FindByExternalIDWithType(ctx, " TT0133093 ", "imdb_id", domain.MediaTypeMovie)
	if err != nil || mv == nil {
		t.Fatalf("按电影偏好反查失败: mv=%+v err=%v", mv, err)
	}
	if mv.TMDBID != 603 || mv.Type != domain.MediaTypeMovie || mv.IMDBID != "tt0133093" {
		t.Fatalf("电影偏好结果不符: %+v", mv)
	}

	tv, err := cli.FindByExternalIDWithType(ctx, "tt0133093", "imdb_id", domain.MediaTypeTV)
	if err != nil || tv == nil {
		t.Fatalf("按剧集偏好反查失败: tv=%+v err=%v", tv, err)
	}
	if tv.TMDBID != 99603 || tv.Type != domain.MediaTypeTV || tv.IMDBID != "tt0133093" {
		t.Fatalf("剧集偏好结果不符: %+v", tv)
	}
}

func TestIssue536_AggregatorScrapeIMDBPathsAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/tt0944947":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tv_results": []map[string]any{
					{"id": 1399, "name": "权力的游戏", "original_name": "Game of Thrones", "first_air_date": "2011-04-17"},
				},
			})
		case "/tv/1399":
			// 刻意省略 external_ids.imdb_id，验证聚合器仍能回填规范化的 imdb_id
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                1399,
				"name":              "权力的游戏",
				"original_name":     "Game of Thrones",
				"first_air_date":    "2011-04-17",
				"number_of_seasons": 8,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 10},
				},
				"external_ids": map[string]any{},
			})
		case "/find/tt9999999":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []any{},
				"tv_results":    []any{},
			})
		case "/find/tt5000000":
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_message": "upstream boom"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdbCli := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-key", BaseURL: srv.URL})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdbCli})
	ctx := context.Background()

	// 1. 正常转换 TV（即使请求方误传 MediaTypeMovie，/find 明确为 TV 时也必须使用 TV 拉详情，防止跨类型撞号）
	res, err := agg.Scrape(ctx, ScrapeQuery{
		IMDBID:      "TT0944947",
		MediaType:   domain.MediaTypeMovie,
		Lightweight: true,
	})
	if err != nil || res == nil || res.Media == nil {
		t.Fatalf("IMDB 刮削剧集失败: res=%+v err=%v", res, err)
	}
	if res.Media.TMDBID != 1399 || res.Media.Type != domain.MediaTypeTV || res.Media.IMDBID != "tt0944947" {
		t.Fatalf("IMDB 转换结果不符: %+v", res.Media)
	}

	// 2. 查无结果返回 ErrNoMetadataResult（而非“缺少 ID 或片名”）
	if _, err := agg.Scrape(ctx, ScrapeQuery{IMDBID: "tt9999999", Lightweight: true}); !errors.Is(err, ErrNoMetadataResult) {
		t.Fatalf("IMDB 未命中应返回 ErrNoMetadataResult，实际=%v", err)
	}

	// 3. 上游 500 报错必须透传，不得静默吞错
	if _, err := agg.Scrape(ctx, ScrapeQuery{IMDBID: "tt5000000", Lightweight: true}); err == nil || errors.Is(err, ErrNoMetadataResult) {
		t.Fatalf("IMDB 上游报错应返回明确错误，实际=%v", err)
	}

	// 4. 非法 IMDB ID 返回 ErrInvalidIMDBID
	if _, err := agg.Scrape(ctx, ScrapeQuery{IMDBID: "bad-imdb", Lightweight: true}); !errors.Is(err, ErrInvalidIMDBID) {
		t.Fatalf("非法 IMDB ID 应返回 ErrInvalidIMDBID，实际=%v", err)
	}

	// 5. 未配置 TMDB 返回 ErrMetadataProviderUnavailable
	unconfiguredAgg := NewAggregator(AggregatorConfig{})
	if _, err := unconfiguredAgg.Scrape(ctx, ScrapeQuery{IMDBID: "tt0133093", Lightweight: true}); !errors.Is(err, ErrMetadataProviderUnavailable) {
		t.Fatalf("TMDB 未配置应返回 ErrMetadataProviderUnavailable，实际=%v", err)
	}
}
