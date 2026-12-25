package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func TestTMDBLocaleHotReloadInvalidatesSeasonCacheAndUsesDynamicGroupLang(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	var (
		mu             sync.Mutex
		epGroupLangs   []string
		seasonReqLangs []string
	)
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		lang := r.URL.Query().Get("language")
		p := strings.TrimPrefix(r.URL.Path, "/3")
		switch p {
		case "/tv/1399":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                1399,
				"name":              "Sample Show",
				"number_of_seasons": 1,
				"seasons":           []map[string]any{{"season_number": 1, "episode_count": 1}},
			})
		case "/tv/1399/season/1":
			mu.Lock()
			seasonReqLangs = append(seasonReqLangs, lang)
			mu.Unlock()
			epName := "冒险的终点"
			if lang == "en-US" {
				epName = "Beyond Journey's End"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"episodes": []map[string]any{
					{"season_number": 1, "episode_number": 1, "name": epName, "overview": lang},
				},
			})
		case "/tv/episode_group/eg-001":
			mu.Lock()
			epGroupLangs = append(epGroupLangs, lang)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "eg-001",
				"name": "Group 1",
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "Arc 1",
						"episodes": []map[string]any{
							{"order": 0, "season_number": 1, "episode_number": 1, "name": "Ep1-" + lang},
						},
					},
				},
			})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer tmdbSrv.Close()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "tmdb_locale_cache.db"),
		SecretKey:                        "tmdb_locale_test_secret_001",
		ResourceSecretKey:                "tmdb_locale_res_secret_001",
		APIToken:                         "tmdb_locale_test_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	_ = database.SetConfig(ctx, "Env:TMDB_API_KEY", "0123456789abcdef0123456789abcdef")
	_ = database.SetConfig(ctx, "Env:TMDB_API_DOMAIN", tmdbSrv.URL)
	_ = database.SetConfig(ctx, "Env:TMDB_LOCALE", "zh-CN")

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	lru := cache.NewShardedLRU(256, 4)
	defer lru.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL + "/3",
		Language:      "zh-CN",
		HTTPClient:    tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	defer metaAgg.Close()

	srv := api.NewServer(api.Dependencies{
		Config:   cfgMgr,
		DB:       database,
		Logs:     logMgr,
		Cache:    lru,
		Auth:     authSvc,
		Metadata: metaAgg,
	})

	doGet := func(path string) []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-API-KEY", boot.APIToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var out []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	// 1. zh-CN 写入 API 层 ShardedLRU 缓存
	itemsCN := doGet("/api/v1/tmdb/1399/1")
	if len(itemsCN) != 1 || itemsCN[0]["name"] != "冒险的终点" {
		t.Fatalf("expected zh-CN episode name, got %+v", itemsCN)
	}

	// 2. 热更新 TMDB_LOCALE 为 en-US
	if err := database.SetConfig(ctx, "Env:TMDB_LOCALE", "en-US"); err != nil {
		t.Fatal(err)
	}
	tmdbCli.SetLanguage("en-US")
	metaAgg.ClearRecognizeCache()

	// 3. 切换语言后不应命中旧 zh-CN 缓存，必须拉取并返回英文剧集名
	itemsEN := doGet("/api/v1/tmdb/1399/1")
	if len(itemsEN) != 1 || itemsEN[0]["name"] != "Beyond Journey's End" {
		t.Fatalf("expected en-US episode name after locale switch, got %+v", itemsEN)
	}

	// 4. 剧集组直查必须动态使用 en-US 而非硬编码 zh-CN
	groups := doGet("/api/v1/media/group/seasons/eg-001")
	mu.Lock()
	langsCopy := append([]string(nil), epGroupLangs...)
	seasonLangsCopy := append([]string(nil), seasonReqLangs...)
	mu.Unlock()
	if len(langsCopy) != 1 || langsCopy[0] != "en-US" {
		t.Fatalf("expected dynamic en-US in fetchTMDBEpisodeGroupDirect, got langs=%v groups=%+v", langsCopy, groups)
	}
	if len(seasonLangsCopy) < 2 || seasonLangsCopy[0] != "zh-CN" || seasonLangsCopy[1] != "en-US" {
		t.Fatalf("expected season requests [zh-CN, en-US], got %v", seasonLangsCopy)
	}
}

func TestAniListDiscoverPassesFiltersAndSeparatesCacheKeys(t *testing.T) {
	type gqlCapture struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}

	var upstreamHits atomic.Int32
	var mu sync.Mutex
	var captures []gqlCapture

	aliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var capReq gqlCapture
		_ = json.Unmarshal(raw, &capReq)
		mu.Lock()
		captures = append(captures, capReq)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Page": map[string]any{
					"media": []map[string]any{
						{
							"id":           301,
							"format":       "MOVIE",
							"season":       "SPRING",
							"seasonYear":   2026,
							"averageScore": 84,
							"popularity":   2000,
							"genres":       []string{"Action"},
							"title":        map[string]any{"native": "动作剧场版", "english": "Action Movie", "romaji": "Action Movie"},
						},
					},
				},
			},
		})
	}))
	defer aliSrv.Close()

	aliCli := metadata.NewAniListClient(metadata.AniListConfig{
		Endpoint:   aliSrv.URL,
		HTTPClient: aliSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{AniList: aliCli})
	defer agg.Close()

	env := newGroup5Env(t, func(d *api.Dependencies, _ string) {
		d.Metadata = agg
	})

	doGet := func(path string) []metadata.DiscoverItem {
		t.Helper()
		resp, body := doGroup5Req(t, http.MethodGet, env.ts.URL+path, "", "", env.adminJWT)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, resp.StatusCode, string(body))
		}
		var out []metadata.DiscoverItem
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&out); err != nil {
			t.Fatalf("decode %s failed: %v", path, err)
		}
		return out
	}

	// 1. 全参数透传：format + with_genres + season + year + status + country
	items1 := doGet("/api/v1/discover/anilist?sort_by=POPULARITY_DESC&format=MOVIE&with_genres=Action&season=SPRING&year=2026&status=RELEASING&country=JP")
	if len(items1) != 1 || items1[0].AniListID != 301 {
		t.Fatalf("unexpected items1: %+v", items1)
	}

	// 2. 切换 format/status/country 必须不命中同一缓存键，触发第二次上游请求
	items2 := doGet("/api/v1/discover/anilist?sort_by=POPULARITY_DESC&format=TV&with_genres=Action&season=SPRING&year=2026&status=FINISHED&country=CN")
	if len(items2) != 1 || items2[0].AniListID != 301 {
		t.Fatalf("unexpected items2: %+v", items2)
	}

	// 3. 探索页未指定 season/year 时，不应强行附加当前季度/年份覆盖筛选
	_ = doGet("/api/v1/discover/anilist?format=MOVIE&country=CN")

	if upstreamHits.Load() != 3 {
		t.Fatalf("expected 3 distinct AniList upstream calls, got %d", upstreamHits.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	c0 := captures[0]
	if c0.Variables["format"] != "MOVIE" || c0.Variables["status"] != "RELEASING" || c0.Variables["countryOfOrigin"] != "JP" {
		t.Fatalf("first capture missing format/status/countryOfOrigin: %+v", c0.Variables)
	}
	if c0.Variables["season"] != "SPRING" || c0.Variables["seasonYear"] != float64(2026) {
		t.Fatalf("first capture missing season/seasonYear: %+v", c0.Variables)
	}
	genres0, ok := c0.Variables["genre_in"].([]any)
	if !ok || len(genres0) != 1 || genres0[0] != "Action" {
		t.Fatalf("first capture missing genre_in=[Action]: %+v", c0.Variables)
	}
	for _, wantField := range []string{"format: $format", "genre_in: $genre_in", "status: $status", "countryOfOrigin: $countryOfOrigin"} {
		if !strings.Contains(c0.Query, wantField) {
			t.Fatalf("GraphQL query missing %q: %s", wantField, c0.Query)
		}
	}

	c1 := captures[1]
	if c1.Variables["format"] != "TV" || c1.Variables["status"] != "FINISHED" || c1.Variables["countryOfOrigin"] != "CN" {
		t.Fatalf("second capture mismatch: %+v", c1.Variables)
	}

	c2 := captures[2]
	if _, hasSeason := c2.Variables["season"]; hasSeason {
		t.Fatalf("discover without season should not inject default season: %+v", c2.Variables)
	}
	if _, hasYear := c2.Variables["seasonYear"]; hasYear {
		t.Fatalf("discover without year should not inject default seasonYear: %+v", c2.Variables)
	}
}

func TestRecommendTMDBTVsLanguageFilterRoutesToDiscover(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var queries []url.Values

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.Query())
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/tv/popular":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{"id": 201, "name": "K-Drama Popular", "original_name": "K-Drama Popular", "original_language": "ko", "first_air_date": "2025-01-01"},
					{"id": 203, "name": "Chinese Drama", "original_name": "Chinese Drama", "original_language": "zh", "first_air_date": "2025-01-03"},
				},
			})
		case "/3/discover/tv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{"id": 203, "name": "Chinese Drama", "original_name": "Chinese Drama", "original_language": "zh", "first_air_date": "2025-01-03"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL + "/3",
		Language:      "zh-CN",
		HTTPClient:    tmdbSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	defer agg.Close()

	env := newGroup5Env(t, func(d *api.Dependencies, _ string) {
		d.Metadata = agg
	})

	// 1. 携带 with_original_language=zh 时应路由至 /3/discover/tv 并透传语言与默认热门排序
	resp1, body1 := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/recommend/tmdb_tvs?with_original_language=zh&page=1", "", "", env.adminJWT)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("filtered recommend failed: status=%d body=%s", resp1.StatusCode, string(body1))
	}
	var filteredItems []metadata.DiscoverItem
	if err := json.NewDecoder(bytes.NewReader(body1)).Decode(&filteredItems); err != nil {
		t.Fatalf("decode filtered items failed: %v", err)
	}
	if len(filteredItems) != 1 || filteredItems[0].TMDBID != 203 {
		t.Fatalf("expected only zh TV show (203), got %+v", filteredItems)
	}

	// 2. 不带筛选参数时保持走 /3/tv/popular
	resp2, body2 := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/recommend/tmdb_tvs?page=1", "", "", env.adminJWT)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("unfiltered recommend failed: status=%d body=%s", resp2.StatusCode, string(body2))
	}
	var popularItems []metadata.DiscoverItem
	if err := json.NewDecoder(bytes.NewReader(body2)).Decode(&popularItems); err != nil {
		t.Fatalf("decode popular items failed: %v", err)
	}
	if len(popularItems) != 2 {
		t.Fatalf("expected 2 global popular shows, got %+v", popularItems)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "/3/discover/tv" || paths[1] != "/3/tv/popular" {
		t.Fatalf("unexpected upstream paths: %v", paths)
	}
	if gotLang := queries[0].Get("with_original_language"); gotLang != "zh" {
		t.Fatalf("expected with_original_language=zh, got %q", gotLang)
	}
	if gotSort := queries[0].Get("sort_by"); gotSort != "popularity.desc" {
		t.Fatalf("expected sort_by=popularity.desc, got %q", gotSort)
	}
}
