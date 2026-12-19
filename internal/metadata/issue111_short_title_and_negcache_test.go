package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue111ShortLatinTitleTokenSubsequenceAndAltTitles(t *testing.T) {
	t.Run("zh-CN仅返回中日文名且alternative_titles含完整罗马音时命中目标TMDB", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query()
			switch r.URL.Path {
			case "/search/tv":
				if strings.EqualFold(q.Get("query"), "Short Title") {
					if q.Get("language") == "en-US" {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"results": []map[string]any{
								{
									"id":             900111,
									"name":           "A Certain Fictional Show",
									"original_name":  "とある架空のタイトル",
									"first_air_date": "2026-10-03",
									"poster_path":    "/poster900111.jpg",
									"vote_count":     18,
									"genre_ids":      []int{16},
								},
							},
						})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"results": []map[string]any{
							{
								"id":             900111,
								"name":           "某架空测试剧集",
								"original_name":  "とある架空のタイトル",
								"first_air_date": "2026-10-03",
								"poster_path":    "/poster900111.jpg",
								"vote_count":     18,
								"genre_ids":      []int{16},
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			case "/tv/900111/alternative_titles":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "JP", "title": "Short Middle no Title"},
					},
				})
			case "/tv/900111":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":                900111,
					"name":              "某架空测试剧集",
					"original_name":     "とある架空のタイトル",
					"original_language": "ja",
					"first_air_date":    "2026-10-03",
					"poster_path":       "/poster900111.jpg",
					"vote_count":        18,
					"origin_country":    []string{"JP"},
					"genres":            []map[string]any{{"id": 16, "name": "动画"}},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "test-key", HTTPClient: srv.Client()})
		agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

		res, err := agg.Scrape(context.Background(), ScrapeQuery{
			Title:         "Short Title",
			ENName:        "Short Title",
			Episode:       10,
			MediaType:     domain.MediaTypeTV,
			RecognizeMode: true,
		})
		if err != nil || res == nil || res.Media == nil {
			t.Fatalf("短英文/罗马音简称识别失败: err=%v res=%+v", err, res)
		}
		if res.Media.TMDBID != 900111 || res.Media.Title != "某架空测试剧集" {
			t.Fatalf("期望命中 TMDB #900111 某架空测试剧集，实际=%d %q", res.Media.TMDBID, res.Media.Title)
		}
	})

	t.Run("alternative_titles为空但translations含完整罗马音时经轻量详情核验命中且复用缓存", func(t *testing.T) {
		var detailHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/search/tv":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":             900112,
							"name":           "某架空译名测试",
							"original_name":  "とある訳名テスト",
							"first_air_date": "2026-10-05",
							"poster_path":    "/poster900112.jpg",
							"vote_count":     12,
						},
					},
				})
			case "/tv/900112/alternative_titles":
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			case "/tv/900112":
				detailHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":                900112,
					"name":              "某架空译名测试",
					"original_name":     "とある訳名テスト",
					"original_language": "ja",
					"first_air_date":    "2026-10-05",
					"poster_path":       "/poster900112.jpg",
					"vote_count":        12,
					"translations": map[string]any{
						"translations": []map[string]any{
							{"iso_639_1": "en", "data": map[string]any{"name": "Alpha Chronicle of Omega"}},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "test-key", HTTPClient: srv.Client()})
		agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

		res, err := agg.Scrape(context.Background(), ScrapeQuery{
			Title:         "Alpha Omega",
			ENName:        "Alpha Omega",
			Episode:       3,
			MediaType:     domain.MediaTypeTV,
			RecognizeMode: true,
		})
		if err != nil || res == nil || res.Media == nil {
			t.Fatalf("translations 补拉核验失败: err=%v res=%+v", err, res)
		}
		if res.Media.TMDBID != 900112 {
			t.Fatalf("期望命中 TMDB #900112，实际=%d", res.Media.TMDBID)
		}
		if detailHits.Load() != 1 {
			t.Fatalf("Phase2 应复用轻量详情缓存仅发 1 次 /tv/900112 请求，实际=%d", detailHits.Load())
		}
	})

	t.Run("zh-CN与en-US搜空时按ja-JP克制回退且不触发search_multi", func(t *testing.T) {
		var jaHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/search/multi":
				t.Errorf("显式带集号的 TV 查询严禁触发 /search/multi")
				w.WriteHeader(http.StatusNotFound)
			case "/search/tv":
				if r.URL.Query().Get("language") == "ja-JP" {
					jaHits.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"results": []map[string]any{
							{
								"id":             900113,
								"name":           "架空日语回退剧",
								"original_name":  "架空テスト作品",
								"first_air_date": "2026-04-01",
								"poster_path":    "/poster900113.jpg",
								"vote_count":     25,
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			case "/tv/900113/alternative_titles":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "JP", "title": "Sample Saga of Test"},
					},
				})
			case "/tv/900113":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":                900113,
					"name":              "架空日语回退剧",
					"original_name":     "架空テスト作品",
					"original_language": "ja",
					"first_air_date":    "2026-04-01",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "test-key", HTTPClient: srv.Client()})
		agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

		res, err := agg.Scrape(context.Background(), ScrapeQuery{
			Title:         "Sample Test",
			ENName:        "Sample Test",
			Episode:       1,
			MediaType:     domain.MediaTypeTV,
			RecognizeMode: true,
		})
		if err != nil || res == nil || res.Media == nil {
			t.Fatalf("ja-JP 回退识别失败: err=%v res=%+v", err, res)
		}
		if res.Media.TMDBID != 900113 || jaHits.Load() != 1 {
			t.Fatalf("期望经 1 次 ja-JP 回退命中 #900113，实际 id=%d jaHits=%d", res.Media.TMDBID, jaHits.Load())
		}
	})
}

func TestIssue111ShortTitleFalsePositiveGuards(t *testing.T) {
	t.Run("词序列匹配严格阻断宽泛短词与无关长标题误匹配", func(t *testing.T) {
		rejectCases := []struct {
			name string
			kw   string
			cand string
		}{
			{"单实词加停用词", "The Item", "The Middle No Item"},
			{"全停用词", "In The", "In The Dark Of Night"},
			{"过短实词组合", "La Li", "La Middle Li"},
			{"首词未锚定且跨越长句", "Dark Story", "The Chronicles of a Dark Forest and Its Forgotten Story of Hope"},
			{"首词未锚定覆盖率不足", "Dark Item", "A Certain Dark Side's Item"},
			{"仅部分词命中", "Short Title", "Short Other Story"},
			{"词序颠倒", "Short Title", "Title Short Story"},
			{"非整词前缀误拼", "Short Title", "Shortened Titleless Story"},
			{"续集编号缺失", "Sample Saga 2", "Sample Grand Saga"},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				if sc := scoreLatinTokenSubsequence(tc.kw, tc.cand); sc > 0 {
					t.Fatalf("(%q vs %q) 应被严格拒绝(0分)，实际得分=%.2f", tc.kw, tc.cand, sc)
				}
			})
		}
	})

	t.Run("端到端短词对无关候选依然被ts门禁拦截", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/search/tv":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":             999001,
							"name":           "某无关剧集",
							"original_name":  "The Chronicles of a Dark Forest and Its Forgotten Story of Hope",
							"first_air_date": "2026-01-01",
							"poster_path":    "/p999001.jpg",
							"vote_count":     500,
						},
					},
				})
			case "/tv/999001/alternative_titles":
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			case "/tv/999001":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":            999001,
					"name":          "某无关剧集",
					"original_name": "The Chronicles of a Dark Forest and Its Forgotten Story of Hope",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "test-key", HTTPClient: srv.Client()})
		agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

		cand, err := agg.resolveBestTMDBCandidate(context.Background(), ScrapeQuery{
			Title:         "Dark Story",
			ENName:        "Dark Story",
			Year:          "2026",
			Season:        1,
			Episode:       1,
			MediaType:     domain.MediaTypeTV,
			RecognizeMode: true,
		})
		if err != nil {
			t.Fatalf("unexpected err=%v", err)
		}
		if cand != nil {
			t.Fatalf("宽泛短标题不应误匹配无关长标题，实际命中=%+v", cand)
		}
	})
}

func TestIssue111RecognizeNegCacheIncludesRemainingTTL(t *testing.T) {
	t.Run("formatCacheRemainingTTL边界格式化", func(t *testing.T) {
		if got := formatCacheRemainingTTL(0); got != "0秒" {
			t.Fatalf("0s -> %q", got)
		}
		if got := formatCacheRemainingTTL(45 * time.Second); got != "45秒" {
			t.Fatalf("45s -> %q", got)
		}
		if got := formatCacheRemainingTTL(2 * time.Minute); got != "2分钟" {
			t.Fatalf("2m -> %q", got)
		}
		if got := formatCacheRemainingTTL(29*time.Minute + 58*time.Second); got != "29分58秒" {
			t.Fatalf("29m58s -> %q", got)
		}
	})

	t.Run("负缓存命中错误附带剩余时间且不重发搜索请求", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		}))
		defer srv.Close()

		tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "test-key", HTTPClient: srv.Client()})
		agg := NewAggregator(AggregatorConfig{TMDB: tmdb})

		q := ScrapeQuery{
			Title:         "Synthetic Missing Title XYZ",
			Year:          "2099",
			MediaType:     domain.MediaTypeMovie,
			RecognizeMode: true,
		}
		if _, err := agg.Scrape(context.Background(), q); err == nil {
			t.Fatalf("首次未命中应返回错误")
		}
		firstHits := hits.Load()
		_, err := agg.Scrape(context.Background(), q)
		if err == nil {
			t.Fatalf("二次查询应命中负缓存返回错误")
		}
		if hits.Load() != firstHits {
			t.Fatalf("负缓存命中不应重发请求: before=%d after=%d", firstHits, hits.Load())
		}
		msg := err.Error()
		if !strings.Contains(msg, "缓存命中：未匹配到对应影视条目") || !strings.Contains(msg, "负缓存剩余") {
			t.Fatalf("负缓存提示应附带剩余时间，实际=%q", msg)
		}
		if !strings.Contains(msg, "分") && !strings.Contains(msg, "秒") {
			t.Fatalf("负缓存剩余时间格式异常，实际=%q", msg)
		}
	})
}
