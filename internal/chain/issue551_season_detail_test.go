package chain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func TestIssue551_MediaChainGetDetailWithSeasonPassesSeasonToAggregator(t *testing.T) {
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv", "/search/multi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{
						"id":             20002,
						"media_type":     "tv",
						"name":           "星海纪元",
						"original_name":  "Star Chronicles Mini",
						"first_air_date": "2024-03-01",
						"vote_count":     100,
						"poster_path":    "/mini.jpg",
					},
					{
						"id":             10001,
						"media_type":     "tv",
						"name":           "星海纪元",
						"original_name":  "Star Chronicles",
						"first_air_date": "2019-11-26",
						"vote_count":     100,
						"poster_path":    "/main.jpg",
					},
				},
				"total_pages":   1,
				"total_results": 2,
			})
		case "/tv/10001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 10001,
				"name":               "星海纪元",
				"original_name":      "Star Chronicles",
				"first_air_date":     "2019-11-26",
				"number_of_seasons":  2,
				"number_of_episodes": 48,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 24, "air_date": "2019-11-26"},
					{"season_number": 2, "episode_count": 24, "air_date": "2024-05-16"},
				},
			})
		case "/tv/20002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 20002,
				"name":               "星海纪元",
				"original_name":      "Star Chronicles Mini",
				"first_air_date":     "2024-03-01",
				"number_of_seasons":  1,
				"number_of_episodes": 10,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 10, "air_date": "2024-03-01"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/subject/35000002" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "35000002",
				"title":          "星海纪元 第二季",
				"original_title": "星海纪元 第二季",
				"year":           "2024",
				"subtype":        "tv",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer doubanSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", BaseURL: tmdbSrv.URL})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:   tmdbCli,
		Douban: doubanCli,
	})
	mc := NewMediaChain(nil, NewMetadataAggregatorAdapter(agg, tmdbCli))

	det, err := mc.GetDetailWithSeason(context.Background(), "douban", "35000002", domain.MediaTypeTV, 2)
	if err != nil || det == nil {
		t.Fatalf("GetDetailWithSeason 失败: err=%v det=%+v", err, det)
	}
	if det.TMDBID != 10001 {
		t.Fatalf("GetDetailWithSeason(season=2) 应匹配 TMDB 10001，实际 TMDBID=%d", det.TMDBID)
	}
}
