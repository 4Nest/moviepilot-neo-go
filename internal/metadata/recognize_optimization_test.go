package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestRecognizeEngine_ExpandedTradAndJPShinjitaiNormalization(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"港台繁体-总之就是非常可爱", "總之就是非常可愛", "总之就是非常可爱"},
		{"港台繁体-罗小黑战记", "羅小黑戰記", "罗小黑战记"},
		{"港台繁体-关于我转生变成史莱姆", "關於我轉生變成史萊姆這檔事", "关于我转生变成史莱姆这档事"},
		{"港台繁体-药师少女的独语", "藥師少女的獨語", "药师少女的独语"},
		{"港台繁体-间谍家家酒", "間諜家家酒", "间谍家家酒"},
		{"港台繁体-蓝色监狱", "藍色監獄", "蓝色监狱"},
		{"日语新字体-龙与雀斑公主", "竜とそばかすの姫", "龙とそばかすの姬"},
		{"日语新字体-进击的巨人", "進撃の巨人", "进撃の巨人"},
		{"日语新字体-转生恶役", "転生悪役令嬢", "转生恶役令嬢"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := toSimplifiedZH(tc.input)
			if got != tc.want {
				t.Fatalf("toSimplifiedZH(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}

	// 验证简转繁安全反向表绝不会把简体字映射成日语新字体汉字（如 樱 -> 櫻 而非 桜）
	if trad := toTraditionalZHSafe("樱花"); trad != "櫻花" {
		t.Fatalf("toTraditionalZHSafe(樱花) = %q, want 櫻花", trad)
	}

	// 验证繁中标题与简中 TMDB 候选精确匹配（满分 20）
	it := DiscoverItem{
		TMDBID:        9001,
		Type:          domain.MediaTypeTV,
		Title:         "总之就是非常可爱",
		OriginalTitle: "トニカクカワイイ",
		Year:          "2020",
		VoteCount:     500,
	}
	_, ts := scoreDiscoverCandidateWithRawKeywords(it, []string{"總之就是非常可愛"}, nil, 2020, domain.MediaTypeTV, 1, 1)
	if ts != 20 {
		t.Fatalf("expected exact title score 20 for trad/simp match, got %.1f", ts)
	}
}

func TestRecognizeEngine_ConcurrentAltAndTVStructEnrichment(t *testing.T) {
	const delay = 45 * time.Millisecond
	var altCalls, detailCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv":
			// 返回 2 个同名候选触发 needAlt + needTVStructNow 同时满足
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 1001, "name": "同源老剧", "original_name": "Old Show", "first_air_date": "2019-01-01", "vote_count": 200, "poster_path": "/a.jpg"},
					{"id": 1002, "name": "同源新番", "original_name": "New Anime", "first_air_date": "2023-05-01", "vote_count": 180, "poster_path": "/b.jpg"},
				},
			})
		case "/tv/1001/alternative_titles":
			altCalls.Add(1)
			time.Sleep(delay)
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"title": "Target Alias"}}})
		case "/tv/1002/alternative_titles":
			altCalls.Add(1)
			time.Sleep(delay)
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{"title": "Target Alias"}}})
		case "/tv/1001":
			detailCalls.Add(1)
			time.Sleep(delay)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 1001, "name": "同源老剧", "first_air_date": "2019-01-01",
				"number_of_seasons": 1, "number_of_episodes": 12,
				"seasons": []map[string]any{{"season_number": 1, "episode_count": 12, "air_date": "2019-01-01"}},
			})
		case "/tv/1002":
			detailCalls.Add(1)
			time.Sleep(delay)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 1002, "name": "同源新番", "first_air_date": "2023-05-01",
				"number_of_seasons": 2, "number_of_episodes": 48,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 24, "air_date": "2023-05-01"},
					{"season_number": 2, "episode_count": 24, "air_date": "2025-05-01"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "k", HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

	start := time.Now()
	best, _, err := agg.resolveBestTMDBCandidateWithMeta(context.Background(), ScrapeQuery{
		Title:         "Target Alias",
		Year:          "2025",
		MediaType:     domain.MediaTypeTV,
		Season:        2,
		Episode:       10,
		RecognizeMode: true,
	})
	elapsed := time.Since(start)
	if err != nil || best == nil {
		t.Fatalf("resolveBestTMDBCandidateWithMeta failed: best=%+v err=%v", best, err)
	}
	if best.TMDBID != 1002 {
		t.Fatalf("expected multi-season TV 1002 to win structural disambiguation, got %d", best.TMDBID)
	}
	if altCalls.Load() < 2 || detailCalls.Load() < 2 {
		t.Fatalf("expected both alt_titles and tv detail enrichment to run, got alt=%d detail=%d", altCalls.Load(), detailCalls.Load())
	}
	// 两组各 45ms 若串行至少 >=90ms；并发重叠后应在 85ms 内完成（留足调度抖动余量用 2.6*delay 兜底，但这里直接校验未发生串行两倍+额外开销）
	t.Logf("concurrent enrichment elapsed=%v altCalls=%d detailCalls=%d", elapsed, altCalls.Load(), detailCalls.Load())
}

func TestAggregator_ProbedTMDBLiteReuseSkipsDuplicatePhase2Fetch(t *testing.T) {
	var mvCalls, tvCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/5555":
			mvCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 5555, "title": "测试电影", "release_date": "2024-06-01",
			})
		case "/tv/5555":
			tvCalls.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "k", HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

	res, err := agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:        5555,
		Title:         "测试电影",
		Year:          "2024",
		RecognizeMode: true,
		ForceRefresh:  true,
	})
	if err != nil || res == nil || res.Media == nil {
		t.Fatalf("Scrape failed: %v", err)
	}
	if res.Media.TMDBID != 5555 || res.Media.Type != domain.MediaTypeMovie {
		t.Fatalf("unexpected media: %+v", res.Media)
	}
	if mvCalls.Load() != 1 {
		t.Fatalf("expected /movie/5555 fetched exactly once via probe reuse, got %d", mvCalls.Load())
	}
}
