package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestEnrichHeroBackdrops_AllSourcesAndCaching(t *testing.T) {
	var detailHits atomic.Int32
	var searchHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/311842":
			detailHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            311842,
				"name":          "FX战士久留美",
				"backdrop_path": "/fx-bg.jpg",
				"poster_path":   "/fx-poster.jpg",
				"overview":      "FX交易喜剧",
				"vote_average":  8.2,
				"external_ids":  map[string]any{},
			})
		case "/search/tv":
			searchHits.Add(1)
			q := r.URL.Query().Get("query")
			year := r.URL.Query().Get("first_air_date_year")
			switch {
			case q == "名侦探柯南":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":             30983,
							"name":           "名侦探柯南",
							"original_name":  "名探偵コナン",
							"first_air_date": "1996-01-08",
							"backdrop_path":  "/conan-bg.jpg",
							"poster_path":    "/conan-poster.jpg",
							"overview":       "高中生侦探工藤新一",
							"vote_average":   8.1,
							"vote_count":     600,
						},
					},
				})
			case q == "药屋少女的呢喃" && year == "2026":
				// 续季 2026 带年份无结果，验证自动降级无年份搜到 2023 首播剧
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			case q == "药屋少女的呢喃" && year == "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":             210507,
							"name":           "药屋少女的呢喃",
							"first_air_date": "2023-10-22",
							"backdrop_path":  "/kusuriya-bg.jpg",
							"overview":       "猫猫宫廷推理",
							"vote_average":   8.7,
							"vote_count":     400,
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			}
		case "/search/movie":
			searchHits.Add(1)
			q := r.URL.Query().Get("query")
			if q == "异年老片测试" {
				// 仅返回 1995 年老电影，目标年份为 2026，电影严禁跨 2 年误配
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":            9991,
							"title":         "异年老片测试",
							"release_date":  "1995-05-01",
							"backdrop_path": "/wrong-old.jpg",
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken:   "0123456789abcdef0123456789abcdef",
		BaseURL:         srv.URL,
		ImageBaseURL:    "https://img.example/w500",
		BackdropBaseURL: "https://img.example/original",
		HTTPClient:      srv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})
	defer agg.Close()

	ctx := context.Background()
	items := []DiscoverItem{
		{
			Source:     "library",
			Type:       domain.MediaTypeTV,
			Title:      "FX战士久留美",
			Year:       "2026",
			TMDBID:     311842,
			PosterPath: "https://keep-poster/fx.jpg",
		},
		{
			Source:     SourceBilibili,
			Type:       domain.MediaTypeTV,
			Title:      "名侦探柯南（中配）",
			PosterPath: "https://keep-poster/conan.jpg",
		},
		{
			Source:     SourceDouban,
			Type:       domain.MediaTypeTV,
			Title:      "药屋少女的呢喃 第3季",
			Year:       "2026",
			PosterPath: "https://keep-poster/kusuriya.jpg",
		},
		{
			Source:     SourceDouban,
			Type:       domain.MediaTypeMovie,
			Title:      "异年老片测试",
			Year:       "2026",
			PosterPath: "https://keep-poster/old.jpg",
		},
		{
			Source:       SourceAniList,
			Type:         domain.MediaTypeTV,
			Title:        "已有横图跳过",
			BackdropPath: "https://s4.anilist.co/banner.jpg",
		},
	}

	enriched := agg.EnrichDiscoverBackdrops(ctx, items, 8)
	// 不原地污染输入切片
	if items[0].BackdropPath != "" {
		t.Fatalf("EnrichDiscoverBackdrops 不应修改输入切片")
	}
	if enriched[0].BackdropPath != "https://img.example/original/fx-bg.jpg" || enriched[0].Overview != "FX交易喜剧" || enriched[0].VoteAverage != 8.2 {
		t.Fatalf("TMDBID 直查补全失败: %+v", enriched[0])
	}
	if enriched[0].PosterPath != "https://keep-poster/fx.jpg" {
		t.Fatalf("已有 PosterPath 不应被覆盖: %s", enriched[0].PosterPath)
	}
	if enriched[1].BackdropPath != "https://img.example/original/conan-bg.jpg" {
		t.Fatalf("B站括号后缀清洗补全失败: %+v", enriched[1])
	}
	if enriched[2].BackdropPath != "https://img.example/original/kusuriya-bg.jpg" {
		t.Fatalf("剧集续季自动去年代降级补全失败: %+v", enriched[2])
	}
	if enriched[3].BackdropPath != "" {
		t.Fatalf("电影跨多年份严禁误配横图，实际=%q", enriched[3].BackdropPath)
	}
	if enriched[4].BackdropPath != "https://s4.anilist.co/banner.jpg" {
		t.Fatalf("已有横图条目不应被改动: %q", enriched[4].BackdropPath)
	}

	// 二次调用应 100% 命中缓存，零新增上游请求
	beforeDetail := detailHits.Load()
	beforeSearch := searchHits.Load()
	enriched2 := agg.EnrichDiscoverBackdrops(ctx, items, 8)
	if detailHits.Load() != beforeDetail || searchHits.Load() != beforeSearch {
		t.Fatalf("二次补全应完全命中缓存: detail %d->%d search %d->%d", beforeDetail, detailHits.Load(), beforeSearch, searchHits.Load())
	}
	if !strings.HasSuffix(enriched2[1].BackdropPath, "/conan-bg.jpg") {
		t.Fatalf("缓存命中结果异常: %+v", enriched2[1])
	}
}

func TestEnrichHeroBackdrops_PreserveExistingOverviewAndChineseFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/70001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            70001,
				"name":          "Show A",
				"backdrop_path": "/a-bg.jpg",
				"poster_path":   "/a-poster.jpg",
				"overview":      "English overview from TMDB",
				"vote_average":  7.5,
				"external_ids":  map[string]any{},
			})
		case "/tv/70002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            70002,
				"name":          "Show B",
				"backdrop_path": "/b-bg.jpg",
				"overview":      "",
				"vote_average":  8.4,
				"external_ids":  map[string]any{},
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_3166_1": "US", "iso_639_1": "en", "data": map[string]any{"overview": "English summary"}},
						{"iso_3166_1": "CN", "iso_639_1": "zh", "data": map[string]any{"overview": "简体中文翻译简介"}},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken:   "0123456789abcdef0123456789abcdef",
		BaseURL:         srv.URL,
		ImageBaseURL:    "https://img.example/w500",
		BackdropBaseURL: "https://img.example/original",
		HTTPClient:      srv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})
	defer agg.Close()

	targets := []HeroBackdropTarget{
		{
			Type:        domain.MediaTypeTV,
			Title:       "中文库内剧集",
			TMDBID:      70001,
			Overview:    "库内已有中文简介，必须优先保留。",
			VoteAverage: 9.0,
		},
		{
			Type:   domain.MediaTypeTV,
			Title:  "空简介剧集",
			TMDBID: 70002,
		},
	}
	agg.EnrichHeroBackdrops(context.Background(), targets, 10)

	if targets[0].Overview != "库内已有中文简介，必须优先保留。" || targets[0].VoteAverage != 9.0 {
		t.Fatalf("已有中文简介或评分被 TMDB 覆盖: %+v", targets[0])
	}
	if targets[0].BackdropPath != "https://img.example/original/a-bg.jpg" {
		t.Fatalf("应正常补全缺失的 BackdropPath: %+v", targets[0])
	}
	if targets[1].Overview != "简体中文翻译简介" || targets[1].BackdropPath != "https://img.example/original/b-bg.jpg" {
		t.Fatalf("空简介应按中文优先从 translations 补全: %+v", targets[1])
	}
}
