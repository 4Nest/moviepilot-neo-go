package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBangumiDiscoverBrowseSubjectsDistinctFromCalendar(t *testing.T) {
	var hitPaths []string
	var hitQueries []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPaths = append(hitPaths, r.URL.Path)
		hitQueries = append(hitQueries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v0/subjects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":       400602,
						"name":     "葬送のフリーレン",
						"name_cn":  "葬送的芙莉莲",
						"platform": "TV",
						"date":     "2023-09-29",
						"summary":  "勇者一行打倒魔王之后的故事",
						"rating":   map[string]any{"score": 8.8, "total": 12000, "rank": 12},
						"images":   map[string]any{"large": "https://lain.bgm.tv/pic/cover/l/frieren.jpg"},
					},
				},
			})
		case "/calendar":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"weekday": map[string]any{"id": 5, "en": "Fri", "cn": "星期五"},
					"items": []map[string]any{
						{
							"id":      500001,
							"name":    "每日放送条目",
							"name_cn": "每日放送条目",
							"images":  map[string]any{"large": "https://lain.bgm.tv/pic/cover/l/cal.jpg"},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	bgm := NewBangumiClient(BangumiConfig{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{Bangumi: bgm})

	discoverItems, err := agg.Discover(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
		SortBy:      "rank",
		Page:        1,
		Limit:       20,
	})
	if err != nil {
		t.Fatalf("Discover bangumi failed: %v", err)
	}
	if len(discoverItems) != 1 || discoverItems[0].BangumiID != 400602 || discoverItems[0].Title != "葬送的芙莉莲" {
		t.Fatalf("unexpected discover items: %+v", discoverItems)
	}
	if hitPaths[0] != "/v0/subjects" || hitQueries[0] == "" {
		t.Fatalf("expected /v0/subjects, got path=%q query=%q", hitPaths[0], hitQueries[0])
	}

	calItems, err := agg.Recommend(context.Background(), DiscoverRequest{
		Sources:  []string{SourceBangumi},
		Category: "calendar",
		Page:     1,
		Limit:    20,
	})
	if err != nil {
		t.Fatalf("Recommend bangumi calendar failed: %v", err)
	}
	if len(calItems) != 1 || calItems[0].BangumiID != 500001 {
		t.Fatalf("unexpected calendar items: %+v", calItems)
	}
	if hitPaths[1] != "/calendar" {
		t.Fatalf("expected /calendar, got %q", hitPaths[1])
	}
}

func TestDoubanDiscoverVarietyFallbackUsesVarietyChart(t *testing.T) {
	var hitPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPaths = append(hitPaths, r.URL.Path)
		if r.URL.Path == "/rexxar/api/v2/tv/recommend" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"subject_collection_items": []map[string]any{
				{
					"id":            "36900001",
					"title":         "热门测试综艺",
					"type":          "tv",
					"year":          "2026",
					"card_subtitle": "2026 / 中国大陆 / 真人秀",
					"rating":        map[string]any{"value": 8.4, "count": 5000},
				},
			},
		})
	}))
	defer srv.Close()

	cli := NewDoubanClient(DoubanConfig{
		RexxarBaseURL: srv.URL + "/rexxar/api/v2",
		WebBaseURL:    srv.URL,
		HTTPClient:    srv.Client(),
	})
	items, err := cli.Discover(context.Background(), domain.MediaTypeTV, "T", "综艺", 0, 10)
	if err != nil {
		t.Fatalf("Discover douban variety fallback failed: %v", err)
	}
	if len(items) != 1 || items[0].Title != "热门测试综艺" {
		t.Fatalf("unexpected items: %+v", items)
	}
	if len(hitPaths) < 2 || hitPaths[1] != "/rexxar/api/v2/subject_collection/tv_variety_show/items" {
		t.Fatalf("expected tv_variety_show fallback chart, got %v", hitPaths)
	}
}
