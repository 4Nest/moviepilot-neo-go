package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue641_TMDBChineseTitleFallback_MovieTranslationsPriority(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/64101":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             64101,
				"title":          "Resident Evil: Welcome to Raccoon City",
				"original_title": "Resident Evil: Welcome to Raccoon City",
				"release_date":   "2021-11-24",
				"overview":       "1998年的浣熊市曾是制药巨头保护伞公司的所在地。",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "en", "iso_3166_1": "US", "data": map[string]any{"title": "Resident Evil: Welcome to Raccoon City"}},
						{"iso_639_1": "zh", "iso_3166_1": "TW", "data": map[string]any{"title": "惡靈古堡首部曲：拉昆市"}},
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "生化危机：欢迎来到浣熊市"}},
					},
				},
				"alternative_titles": map[string]any{
					"titles": []map[string]any{
						{"iso_3166_1": "CN", "title": "恶灵古堡（备选）"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	full, err := cli.GetDetail(ctx, domain.MediaTypeMovie, 64101, 0, "")
	if err != nil {
		t.Fatalf("GetDetail failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP call without extra requests, got %d", hits.Load())
	}
	if full.Media.Title != "生化危机：欢迎来到浣熊市" {
		t.Fatalf("expected zh-CN translations title, got %q", full.Media.Title)
	}
	if full.Media.OriginalTitle != "Resident Evil: Welcome to Raccoon City" {
		t.Fatalf("OriginalTitle should stay English, got %q", full.Media.OriginalTitle)
	}
	if full.Media.EnTitle != "Resident Evil: Welcome to Raccoon City" {
		t.Fatalf("EnTitle should stay English, got %q", full.Media.EnTitle)
	}
	names := anyToStrSlice(full.Media.Extra["names"])
	if !slices.Contains(names, "生化危机：欢迎来到浣熊市") || !slices.Contains(names, "Resident Evil: Welcome to Raccoon City") {
		t.Fatalf("Extra[names] should contain both zh fallback and English original, got %v", names)
	}

	// Lite 路径同样走中文标题回退（独立清缓存后验证）
	cli.ClearCache()
	lite, err := cli.GetDetailLite(ctx, domain.MediaTypeMovie, 64101, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite failed: %v", err)
	}
	if lite.Media.Title != "生化危机：欢迎来到浣熊市" {
		t.Fatalf("expected lite zh-CN translations title, got %q", lite.Media.Title)
	}
}

func TestIssue641_TMDBChineseTitleFallback_MovieAlternativeTitles460458And634649(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/460458":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             460458,
				"title":          "Resident Evil: Welcome to Raccoon City",
				"original_title": "Resident Evil: Welcome to Raccoon City",
				"release_date":   "2021-11-24",
				"overview":       "中文简介",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "", "overview": "中文简介"}},
						{"iso_639_1": "en", "iso_3166_1": "US", "data": map[string]any{"title": "Resident Evil: Welcome to Raccoon City"}},
					},
				},
				"alternative_titles": map[string]any{
					"titles": []map[string]any{
						{"iso_3166_1": "TW", "title": "恶灵古堡首部曲：拉昆市"},
						{"iso_3166_1": "HK", "title": "新生化危機"},
						{"iso_3166_1": "CN", "title": "生化危机：欢迎来到浣熊市"},
					},
				},
			})
		case "/movie/634649":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             634649,
				"title":          "Spider-Man: No Way Home",
				"original_title": "Spider-Man: No Way Home",
				"release_date":   "2021-12-15",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "Spider-Man: No Way Home"}},
					},
				},
				"alternative_titles": map[string]any{
					"titles": []map[string]any{
						{"iso_3166_1": "HK", "title": "蜘蛛俠：不戰無歸"},
						{"iso_3166_1": "CN", "title": "蜘蛛侠：英雄无归"},
						{"iso_3166_1": "TW", "title": "蜘蛛人：無家日"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	res460458, err := cli.GetDetail(ctx, domain.MediaTypeMovie, 460458, 0, "")
	if err != nil {
		t.Fatalf("GetDetail 460458 failed: %v", err)
	}
	if res460458.Media.Title != "生化危机：欢迎来到浣熊市" {
		t.Fatalf("460458 expected CN alt title, got %q", res460458.Media.Title)
	}
	if res460458.Media.OriginalTitle != "Resident Evil: Welcome to Raccoon City" {
		t.Fatalf("460458 OriginalTitle mutated: %q", res460458.Media.OriginalTitle)
	}
	if res460458.Media.EnTitle != "Resident Evil: Welcome to Raccoon City" {
		t.Fatalf("460458 EnTitle mutated: %q", res460458.Media.EnTitle)
	}

	res634649, err := cli.GetDetailLite(ctx, domain.MediaTypeMovie, 634649, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite 634649 failed: %v", err)
	}
	if res634649.Media.Title != "蜘蛛侠：英雄无归" {
		t.Fatalf("634649 expected CN alt title, got %q", res634649.Media.Title)
	}
	if res634649.Media.OriginalTitle != "Spider-Man: No Way Home" {
		t.Fatalf("634649 OriginalTitle mutated: %q", res634649.Media.OriginalTitle)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 total HTTP calls (1 per movie), got %d", hits.Load())
	}
}

func TestIssue641_TMDBChineseTitleFallback_TraditionalLocales(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/64102":
			// translations 同时含 CN / zh / TW / HK
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             64102,
				"title":          "Spider-Man: No Way Home",
				"original_title": "Spider-Man: No Way Home",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "蜘蛛侠：英雄无归"}},
						{"iso_639_1": "zh", "iso_3166_1": "", "data": map[string]any{"title": "蜘蛛侠通用"}},
						{"iso_639_1": "zh", "iso_3166_1": "TW", "data": map[string]any{"title": "蜘蛛人：無家日"}},
						{"iso_639_1": "zh", "iso_3166_1": "HK", "data": map[string]any{"title": "蜘蛛俠：不戰無歸"}},
					},
				},
			})
		case "/movie/64103":
			// translations 无中文，仅 alternative_titles 含 CN / TW / HK
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             64103,
				"title":          "Spider-Man: No Way Home",
				"original_title": "Spider-Man: No Way Home",
				"translations":   map[string]any{"translations": []map[string]any{}},
				"alternative_titles": map[string]any{
					"titles": []map[string]any{
						{"iso_3166_1": "CN", "title": "蜘蛛侠：英雄无归"},
						{"iso_3166_1": "TW", "title": "蜘蛛人：無家日"},
						{"iso_3166_1": "HK", "title": "蜘蛛俠：不戰無歸"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tests := []struct {
		lang       string
		movieID    int
		wantTitle  string
	}{
		{"zh-TW", 64102, "蜘蛛人：無家日"},
		{"zh-HK", 64102, "蜘蛛俠：不戰無歸"},
		{"zh-CN", 64102, "蜘蛛侠：英雄无归"},
		{"zh-SG", 64102, "蜘蛛侠：英雄无归"},
		{"zh-TW", 64103, "蜘蛛人：無家日"},
		{"zh-HK", 64103, "蜘蛛俠：不戰無歸"},
		{"zh-CN", 64103, "蜘蛛侠：英雄无归"},
	}

	for _, tc := range tests {
		cli := NewTMDBClient(TMDBConfig{
			APIKeyOrToken: "0123456789abcdef0123456789abcdef",
			BaseURL:       srv.URL,
			Language:      tc.lang,
			HTTPClient:    srv.Client(),
		})
		res, err := cli.GetDetailLite(ctx, domain.MediaTypeMovie, tc.movieID, 0, "")
		cli.Close()
		if err != nil {
			t.Fatalf("lang=%s id=%d failed: %v", tc.lang, tc.movieID, err)
		}
		if res.Media.Title != tc.wantTitle {
			t.Fatalf("lang=%s id=%d want %q, got %q", tc.lang, tc.movieID, tc.wantTitle, res.Media.Title)
		}
	}
}

func TestIssue641_TMDBChineseTitleFallback_TVTranslationsAndAlternativeResults(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/64111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            64111,
				"name":          "House of the Dragon",
				"original_name": "House of the Dragon",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"name": "龙之家族"}},
					},
				},
				"alternative_titles": map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "TW", "title": "龍族前傳"},
					},
				},
			})
		case "/tv/64112":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            64112,
				"name":          "The Last of Us",
				"original_name": "The Last of Us",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"name": ""}},
					},
				},
				"alternative_titles": map[string]any{
					"results": []map[string]any{
						{"iso_3166_1": "US", "title": "The Last of Us"},
						{"iso_3166_1": "TW", "title": "最後生還者"},
						{"iso_3166_1": "CN", "title": "最后生还者"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer cli.Close()

	tvTrans, err := cli.GetDetail(ctx, domain.MediaTypeTV, 64111, 0, "")
	if err != nil {
		t.Fatalf("GetDetail TV 64111 failed: %v", err)
	}
	if tvTrans.Media.Title != "龙之家族" {
		t.Fatalf("expected TV translations data.name fallback, got %q", tvTrans.Media.Title)
	}
	if tvTrans.Media.OriginalTitle != "House of the Dragon" {
		t.Fatalf("TV OriginalTitle should stay English, got %q", tvTrans.Media.OriginalTitle)
	}

	tvAlt, err := cli.GetDetailLite(ctx, domain.MediaTypeTV, 64112, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite TV 64112 failed: %v", err)
	}
	if tvAlt.Media.Title != "最后生还者" {
		t.Fatalf("expected TV alternative_titles.results CN fallback, got %q", tvAlt.Media.Title)
	}
	if tvAlt.Media.OriginalTitle != "The Last of Us" {
		t.Fatalf("TV OriginalTitle should stay English, got %q", tvAlt.Media.OriginalTitle)
	}
}

func TestIssue641_TMDBChineseTitleFallback_GuardsAndEdgeCases(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/64121":
			// 主标题已含中文，绝不覆盖
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             64121,
				"title":          "生化危机2：启示录",
				"original_title": "Resident Evil: Apocalypse",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "不应覆盖的译名"}},
					},
				},
			})
		case "/movie/64122":
			// 无任何中文候选（仅含英文、JP 汉字、ja 翻译），保留原英文标题
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             64122,
				"title":          "Original English Title",
				"original_title": "Original English Title",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "ja", "iso_3166_1": "JP", "data": map[string]any{"title": "進撃の巨人"}},
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "Original English Title"}},
					},
				},
				"alternative_titles": map[string]any{
					"titles": []map[string]any{
						{"iso_3166_1": "JP", "title": "進撃の巨人"},
						{"iso_3166_1": "US", "title": "English Alt"},
					},
				},
			})
		case "/movie/64123":
			// 主标题为纯假名/数字，前序候选为纯英文、纯假名、纯数字时均跳过，命中后续含汉字候选
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             64123,
				"title":          "ドラえもん 2024",
				"original_title": "ドラえもん 2024",
				"translations": map[string]any{
					"translations": []map[string]any{
						{"iso_639_1": "zh", "iso_3166_1": "CN", "data": map[string]any{"title": "Doraemon 2024"}},
						{"iso_639_1": "zh", "iso_3166_1": "SG", "data": map[string]any{"title": "ドラえもん"}},
						{"iso_639_1": "zh", "iso_3166_1": "", "data": map[string]any{"title": "2024"}},
					},
				},
				"alternative_titles": map[string]any{
					"titles": []map[string]any{
						{"iso_3166_1": "CN", "title": "Doraemon"},
						{"iso_3166_1": "CN", "title": "2024"},
						{"iso_3166_1": "CN", "title": "ドラえもん"},
						{"iso_3166_1": "CN", "title": "哆啦A梦"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. 主标题已有中文不覆盖
	zhClient := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer zhClient.Close()

	alreadyZh, err := zhClient.GetDetailLite(ctx, domain.MediaTypeMovie, 64121, 0, "")
	if err != nil {
		t.Fatalf("64121 failed: %v", err)
	}
	if alreadyZh.Media.Title != "生化危机2：启示录" {
		t.Fatalf("already-Chinese title must not be overwritten, got %q", alreadyZh.Media.Title)
	}

	// 2. 无中文候选时保留原英文标题（不误用 ja/JP 汉字，也不置空）
	noZh, err := zhClient.GetDetailLite(ctx, domain.MediaTypeMovie, 64122, 0, "")
	if err != nil {
		t.Fatalf("64122 failed: %v", err)
	}
	if noZh.Media.Title != "Original English Title" {
		t.Fatalf("expected original English title preserved, got %q", noZh.Media.Title)
	}

	// 3. 纯英文/纯假名/纯数字候选被跳过，命中同地区后续含汉字候选
	skipNonHan, err := zhClient.GetDetailLite(ctx, domain.MediaTypeMovie, 64123, 0, "")
	if err != nil {
		t.Fatalf("64123 failed: %v", err)
	}
	if skipNonHan.Media.Title != "哆啦A梦" {
		t.Fatalf("expected non-Han candidates skipped and 哆啦A梦 picked, got %q", skipNonHan.Media.Title)
	}

	// 4. 非中文 locale（en-US）绝不触发中文回退
	enClient := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		Language:      "en-US",
		HTTPClient:    srv.Client(),
	})
	defer enClient.Close()

	enRes, err := enClient.GetDetailLite(ctx, domain.MediaTypeMovie, 64123, 0, "")
	if err != nil {
		t.Fatalf("en-US 64123 failed: %v", err)
	}
	if enRes.Media.Title != "ドラえもん 2024" {
		t.Fatalf("en-US must not trigger Chinese title fallback, got %q", enRes.Media.Title)
	}
}

func TestIssue641_PickPreferredTMDBChineseTitle_RegionPrecedence(t *testing.T) {
	// 验证 translations 完整回退序：zh-CN -> zh-SG -> zh -> zh-TW -> zh-HK
	trans := tmdbTranslationsPayload{}
	raw := `{"translations":[
		{"iso_639_1":"zh","iso_3166_1":"HK","data":{"title":"香港譯名"}},
		{"iso_639_1":"zh","iso_3166_1":"TW","data":{"title":"台灣譯名"}},
		{"iso_639_1":"zh","iso_3166_1":"","data":{"title":"通用中文"}},
		{"iso_639_1":"zh","iso_3166_1":"SG","data":{"title":"新加坡译名"}}
	]}`
	if err := json.Unmarshal([]byte(raw), &trans); err != nil {
		t.Fatalf("unmarshal trans failed: %v", err)
	}

	if got := pickPreferredTMDBChineseTitle("zh-CN", "movie", "English", trans, tmdbAltTitlesPayload{}); got != "新加坡译名" {
		t.Fatalf("zh-CN without CN should pick SG before generic zh, got %q", got)
	}
	if got := pickPreferredTMDBChineseTitle("zh-TW", "movie", "English", trans, tmdbAltTitlesPayload{}); got != "台灣譯名" {
		t.Fatalf("zh-TW should pick TW first, got %q", got)
	}
	if got := pickPreferredTMDBChineseTitle("zh-HK", "movie", "English", trans, tmdbAltTitlesPayload{}); got != "香港譯名" {
		t.Fatalf("zh-HK should pick HK first, got %q", got)
	}

	// 验证 zh-TW 缺少 TW 时退到 HK，再退到通用 zh，再退到 CN/SG
	transNoTW := tmdbTranslationsPayload{}
	rawNoTW := `{"translations":[
		{"iso_639_1":"zh","iso_3166_1":"CN","data":{"title":"大陆译名"}},
		{"iso_639_1":"zh","iso_3166_1":"","data":{"title":"通用中文"}}
	]}`
	if err := json.Unmarshal([]byte(rawNoTW), &transNoTW); err != nil {
		t.Fatalf("unmarshal transNoTW failed: %v", err)
	}
	if got := pickPreferredTMDBChineseTitle("zh-TW", "movie", "English", transNoTW, tmdbAltTitlesPayload{}); got != "通用中文" {
		t.Fatalf("zh-TW without TW/HK should pick generic zh before CN, got %q", got)
	}

	// 验证 zh-CN 缺少 CN/SG 时退到通用 zh，再退到 TW，再退到 HK
	if got := pickPreferredTMDBChineseTitle("zh-CN", "movie", "English", transNoTW, tmdbAltTitlesPayload{}); got != "大陆译名" {
		t.Fatalf("zh-CN with CN should pick CN first, got %q", got)
	}
}
