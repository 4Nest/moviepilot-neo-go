package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue551_NonTMDBSeasonAwareSequelAndSameTitleDisambiguation(t *testing.T) {
	// 构造两个同名剧集候选：
	// - TMDB 10001：《星海纪元》2019 首播，共 2 季（S01: 2019, S02: 2024），豆瓣续季条目年份为 2024（与首播差 5 年 > 2）
	// - TMDB 20002：《星海纪元》2024 首播，仅 1 季（10 集短剧），若不传 Season=2 会因年份精确匹配 2024 而误选 20002
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv", "/search/multi":
			q := r.URL.Query().Get("query")
			if q == "星海纪元" || q == "Star Chronicles" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"page": 1,
					"results": []map[string]any{
						{
							"id":             20002,
							"media_type":     "tv",
							"name":           "星海纪元",
							"original_name":  "Star Chronicles Mini",
							"first_air_date": "2024-03-01",
							"vote_count":     120,
							"poster_path":    "/mini.jpg",
						},
						{
							"id":             10001,
							"media_type":     "tv",
							"name":           "星海纪元",
							"original_name":  "Star Chronicles",
							"first_air_date": "2019-11-26",
							"vote_count":     120,
							"poster_path":    "/main.jpg",
						},
					},
					"total_pages":   1,
					"total_results": 2,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"page": 1, "results": []any{}, "total_pages": 1, "total_results": 0})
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
				"external_ids": map[string]any{"imdb_id": "tt1000100"},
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
				"external_ids": map[string]any{},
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
				"episodes_count": 24,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer doubanSrv.Close()

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/subjects/450002" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      450002,
				"type":    2,
				"name":    "Star Chronicles Season 2",
				"name_cn": "星海纪元 第2季",
				"date":    "2024-05-16",
				"eps":     24,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer bgmSrv.Close()

	aniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":         98002,
					"format":     "TV",
					"seasonYear": 2024,
					"episodes":   24,
					"title": map[string]any{
						"romaji":  "Star Chronicles Season 2",
						"english": "Star Chronicles Season 2",
						"native":  "星海纪元 第二季",
					},
				},
			},
		})
	}))
	defer aniSrv.Close()

	tmdbCli := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-key", BaseURL: tmdbSrv.URL})
	doubanCli := NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL})
	bgmCli := NewBangumiClient(BangumiConfig{BaseURL: bgmSrv.URL})
	aniCli := NewAniListClient(AniListConfig{Endpoint: aniSrv.URL})
	agg := NewAggregator(AggregatorConfig{
		TMDB:    tmdbCli,
		Douban:  doubanCli,
		Bangumi: bgmCli,
		AniList: aniCli,
	})

	ctx := context.Background()

	// 1. 豆瓣续季条目带 Season=2：应剥离“第二季”并按 S02 匹配到 2019 首播、共 2 季的 TMDB 10001
	dbRes, err := agg.Scrape(ctx, ScrapeQuery{
		DoubanID:    "35000002",
		MediaType:   domain.MediaTypeTV,
		Season:      2,
		Lightweight: true,
	})
	if err != nil || dbRes == nil || dbRes.Media == nil {
		t.Fatalf("豆瓣续季带 Season=2 刮削失败: err=%v res=%+v", err, dbRes)
	}
	if dbRes.Media.TMDBID != 10001 {
		t.Fatalf("豆瓣续季带 Season=2 应匹配多季主条目 TMDB 10001，实际 TMDBID=%d (title=%q year=%q)", dbRes.Media.TMDBID, dbRes.Media.Title, dbRes.Media.Year)
	}

	// 2. Bangumi 续季条目带 Season=2：应匹配 TMDB 10001
	bgmRes, err := agg.Scrape(ctx, ScrapeQuery{
		BangumiID:   450002,
		MediaType:   domain.MediaTypeTV,
		Season:      2,
		Lightweight: true,
	})
	if err != nil || bgmRes == nil || bgmRes.Media == nil {
		t.Fatalf("Bangumi 续季带 Season=2 刮削失败: err=%v res=%+v", err, bgmRes)
	}
	if bgmRes.Media.TMDBID != 10001 {
		t.Fatalf("Bangumi 续季带 Season=2 应匹配 TMDB 10001，实际 TMDBID=%d", bgmRes.Media.TMDBID)
	}

	// 3. AniList 续季条目带 Season=2：应匹配 TMDB 10001
	aniRes, err := agg.Scrape(ctx, ScrapeQuery{
		AniListID:   98002,
		MediaType:   domain.MediaTypeTV,
		Season:      2,
		Lightweight: true,
	})
	if err != nil || aniRes == nil || aniRes.Media == nil {
		t.Fatalf("AniList 续季带 Season=2 刮削失败: err=%v res=%+v", err, aniRes)
	}
	if aniRes.Media.TMDBID != 10001 {
		t.Fatalf("AniList 续季带 Season=2 应匹配 TMDB 10001，实际 TMDBID=%d", aniRes.Media.TMDBID)
	}

	// 4. 同名但仅 1 季（Season=1）的条目不走续季跨年放宽，仍应匹配 2024 首播的 TMDB 20002
	s1Res, err := agg.Scrape(ctx, ScrapeQuery{
		Title:       "星海纪元",
		Year:        "2024",
		MediaType:   domain.MediaTypeTV,
		Season:      1,
		Lightweight: true,
	})
	if err != nil || s1Res == nil || s1Res.Media == nil || s1Res.Media.TMDBID != 20002 {
		t.Fatalf("2024 同名第 1 季剧集应匹配 TMDB 20002，实际 err=%v res=%+v", err, s1Res)
	}
}

func TestIssue551_StripTrailingSeasonMarkerBoundaries(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// 英文 Season/S 季标识必须有前置分隔符，严禁误截断以 s+数字 结尾的正常片名
		{in: "Macross7", want: "Macross7"},
		{in: "Boss2", want: "Boss2"},
		{in: "Class02", want: "Class02"},
		{in: "Pass12", want: "Pass12"},
		// 合法带分隔符的英文季后缀应正常剥离
		{in: "Show S02", want: "Show"},
		{in: "Show-S2", want: "Show"},
		{in: "Star Chronicles Season 2", want: "Star Chronicles"},
		{in: "Star Chronicles: Season 3", want: "Star Chronicles"},
		// 中文“第...季”支持无空格直连与带分隔符两种写法
		{in: "庆余年第二季", want: "庆余年"},
		{in: "庆余年 第二季", want: "庆余年"},
		{in: "星海纪元 第2季", want: "星海纪元"},
		{in: "星海纪元·第10季", want: "星海纪元"},
		// 剥离后不足 2 字符时保留原标题
		{in: "S02", want: "S02"},
		{in: "A S02", want: "A S02"},
		{in: "第2季", want: "第2季"},
	}
	for _, tc := range cases {
		if got := stripTrailingSeasonMarker(tc.in); got != tc.want {
			t.Errorf("stripTrailingSeasonMarker(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
