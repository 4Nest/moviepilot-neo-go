package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestTMDB_GetDetailExtractsDigitalReleaseDateAndKeywords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/1001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                1001,
				"title":             "测试大片",
				"original_title":    "Test Blockbuster",
				"original_language": "en",
				"release_date":      "2026-05-01",
				"genres":            []map[string]any{{"id": 878, "name": "科幻"}},
				"external_ids":      map[string]any{"imdb_id": "tt1001"},
				"release_dates": map[string]any{
					"results": []map[string]any{
						{
							"iso_3166_1": "US",
							"release_dates": []map[string]any{
								{"certification": "PG-13", "release_date": "2026-05-01T00:00:00.000Z", "type": 3},
								{"certification": "PG-13", "release_date": "2026-06-18T00:00:00.000Z", "type": 4},
							},
						},
						{
							"iso_3166_1": "GB",
							"release_dates": []map[string]any{
								{"certification": "12A", "release_date": "2026-06-10T00:00:00.000Z", "type": 4},
							},
						},
					},
				},
				"keywords": map[string]any{
					"keywords": []map[string]any{
						{"id": 1, "name": "concert"},
						{"id": 2, "name": "space opera"},
					},
				},
			})
		case "/3/tv/2002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                2002,
				"name":              "假面测试",
				"original_name":     "Kamen Test",
				"original_language": "ja",
				"first_air_date":    "2026-04-01",
				"origin_country":    []string{"JP"},
				"external_ids":      map[string]any{"tvdb_id": 20020},
				"keywords": map[string]any{
					"results": []map[string]any{
						{"id": 11, "name": "tokusatsu"},
						{"id": 12, "name": "superhero"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL + "/3",
		HTTPClient:    srv.Client(),
	})

	// 1. 电影完整详情：应取全球最早的 type==4 数字发行日 2026-06-10 及 movie keywords
	mvFull, err := cli.GetDetail(context.Background(), domain.MediaTypeMovie, 1001, 0, "")
	if err != nil {
		t.Fatalf("GetDetail movie failed: %v", err)
	}
	if mvFull.Media.DigitalReleaseDate != "2026-06-10" {
		t.Fatalf("expected digital_release_date=2026-06-10, got %q", mvFull.Media.DigitalReleaseDate)
	}
	if !slices.Contains(mvFull.Media.Keywords, "concert") || !slices.Contains(mvFull.Media.Keywords, "space opera") {
		t.Fatalf("expected movie keywords [concert, space opera], got %+v", mvFull.Media.Keywords)
	}

	// 2. 剧集轻量详情（lite 识别热路径）：同样应提取 tv keywords.results
	tvLite, err := cli.GetDetailLite(context.Background(), domain.MediaTypeTV, 2002, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite tv failed: %v", err)
	}
	if !slices.Contains(tvLite.Media.Keywords, "tokusatsu") || !slices.Contains(tvLite.Media.Keywords, "superhero") {
		t.Fatalf("expected tv lite keywords [tokusatsu, superhero], got %+v", tvLite.Media.Keywords)
	}
}
