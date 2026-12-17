package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue50_TMDBGetDetailExposesStatusAndForceRefreshUpdatesEpisodes(t *testing.T) {
	var epCount atomic.Int32
	epCount.Store(4)
	statusVal := "Returning Series"
	inProdVal := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n := int(epCount.Load())
		eps := make([]map[string]any, 0, n)
		for i := 1; i <= n; i++ {
			eps = append(eps, map[string]any{"episode_number": i})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":                 900501,
			"name":               "Frieren",
			"original_name":      "葬送のフリーレン",
			"first_air_date":     "2026-01-01",
			"status":             statusVal,
			"in_production":      inProdVal,
			"number_of_seasons":  1,
			"number_of_episodes": n,
			"seasons": []map[string]any{
				{
					"season_number": 1,
					"episode_count": n,
					"name":          "Season 1",
					"air_date":      "2026-01-01",
				},
			},
		})
		_ = eps
	}))
	defer srv.Close()

	client := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "test-key",
		BaseURL:       srv.URL,
	})

	ctx := context.Background()
	res1, err := client.getDetailWithOptions(ctx, domain.MediaTypeTV, 900501, 1, "", true, false, false)
	if err != nil {
		t.Fatalf("initial getDetail failed: %v", err)
	}
	if len(res1.Media.Seasons[1]) != 4 {
		t.Fatalf("expected 4 episodes initially, got %d", len(res1.Media.Seasons[1]))
	}
	if res1.Media.Extra["status"] != "Returning Series" {
		t.Fatalf("expected status=Returning Series, got %#v", res1.Media.Extra["status"])
	}
	if res1.Media.Extra["in_production"] != true {
		t.Fatalf("expected in_production=true, got %#v", res1.Media.Extra["in_production"])
	}

	// 上游新增到 6 集，ForceRefresh=true 必须穿透 6h 缓存拿到最新 6 集
	epCount.Store(6)
	res2, err := client.getDetailWithOptions(ctx, domain.MediaTypeTV, 900501, 1, "", true, false, true)
	if err != nil {
		t.Fatalf("forceRefresh getDetail failed: %v", err)
	}
	if len(res2.Media.Seasons[1]) != 6 {
		t.Fatalf("expected 6 episodes after forceRefresh, got %d", len(res2.Media.Seasons[1]))
	}
}
