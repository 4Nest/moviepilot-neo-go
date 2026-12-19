package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func setupIssue111TransferNameServer(t *testing.T, tmdbBaseURL string, tmdbHTTPClient *http.Client) (*httptest.Server, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	cfgDir := filepath.Join(tmpDir, "config")
	dlRoot := filepath.Join(tmpDir, "downloads")
	animeDir := filepath.Join(dlRoot, "anime")
	mediaRoot := filepath.Join(tmpDir, "media")
	for _, dir := range []string{cfgDir, animeDir, mediaRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3821,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue111_secret_key_001",
		ResourceSecretKey:                "issue111_res_secret_001",
		APIToken:                         "issue111_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(16)
	t.Cleanup(bus.Close)
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	_ = database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":                    "默认",
		"download_path":           dlRoot,
		"library_path":            mediaRoot,
		"library_storage":         "local",
		"library_type_folder":     false,
		"library_category_folder": false,
	}})

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbBaseURL,
		HTTPClient:    tmdbHTTPClient,
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	t.Cleanup(agg.Close)

	recognizer := metainfo.NewEngine(metainfo.ParseOptions{})
	metaGW := chain.NewMetadataAggregatorAdapter(agg, tmdbCli)
	mediaChain := chain.NewMediaChain(recognizer, metaGW)

	srv := api.NewServer(api.Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Cache:      lru,
		Bus:        bus,
		Auth:       authSvc,
		Metadata:   agg,
		Recognizer: recognizer,
		MediaChain: mediaChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	adminToken := loginTestToken(t, ts.URL, "admin", "Admin@2026!")
	return ts, adminToken, animeDir
}

func TestIssue111TransferNameBracketEpisodeAndShortTitleTMDB(t *testing.T) {
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch r.URL.Path {
		case "/search/tv", "/search/multi":
			query := q.Get("query")
			switch {
			case strings.EqualFold(query, "Sample Chronicle"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":             910001,
							"media_type":     "tv",
							"name":           "示例编年史",
							"original_name":  "サンプル年代記",
							"first_air_date": "2023-10-01",
							"poster_path":    "/p910001.jpg",
							"vote_count":     420,
							"genre_ids":      []int{16},
						},
					},
				})
				return
			case strings.EqualFold(query, "Short Title"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{
							"id":             910002,
							"media_type":     "tv",
							"name":           "某短名测试番",
							"original_name":  "とある短名テスト",
							"first_air_date": "2026-10-03",
							"poster_path":    "/p910002.jpg",
							"vote_count":     22,
							"genre_ids":      []int{16},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/tv/910001/alternative_titles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"iso_3166_1": "JP", "title": "Sample Chronicle"}},
			})
		case "/tv/910001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                910001,
				"name":              "示例编年史",
				"original_name":     "サンプル年代記",
				"original_language": "ja",
				"first_air_date":    "2023-10-01",
				"origin_country":    []string{"JP"},
				"genres":            []map[string]any{{"id": 16, "name": "动画"}},
			})
		case "/tv/910002/alternative_titles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"iso_3166_1": "JP", "title": "Short Middle no Title"}},
			})
		case "/tv/910002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                910002,
				"name":              "某短名测试番",
				"original_name":     "とある短名テスト",
				"original_language": "ja",
				"first_air_date":    "2026-10-03",
				"origin_country":    []string{"JP"},
				"genres":            []map[string]any{{"id": 16, "name": "动画"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	ts, adminToken, animeDir := setupIssue111TransferNameServer(t, tmdbSrv.URL, tmdbSrv.Client())

	t.Run("季集_总集括号端到端保留S03E12并命中TMDB", func(t *testing.T) {
		fullPath := filepath.Join(animeDir, "[TestSub][Sample Chronicle S3][12_60][CHS][1080P][x264_AAC].mp4")
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/transfer/name?path="+url.QueryEscape(fullPath), nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		var out struct {
			Success bool `json:"success"`
			Data    struct {
				Name   string `json:"name"`
				Parsed struct {
					BeginSeason   *int   `json:"begin_season"`
					BeginEpisode  *int   `json:"begin_episode"`
					TotalEpisode  int    `json:"total_episode"`
					SeasonEpisode string `json:"season_episode"`
				} `json:"parsed"`
				Media struct {
					TMDBID int    `json:"tmdb_id"`
					Title  string `json:"title"`
				} `json:"media"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if !out.Success {
			t.Fatalf("transfer/name 返回失败: %+v", out)
		}
		if out.Data.Parsed.BeginSeason == nil || *out.Data.Parsed.BeginSeason != 3 {
			t.Fatalf("begin_season=%v want=3", out.Data.Parsed.BeginSeason)
		}
		if out.Data.Parsed.BeginEpisode == nil || *out.Data.Parsed.BeginEpisode != 12 {
			t.Fatalf("begin_episode=%v want=12", out.Data.Parsed.BeginEpisode)
		}
		if out.Data.Parsed.TotalEpisode != 1 || out.Data.Parsed.SeasonEpisode != "S03E12" {
			t.Fatalf("total_episode=%d season_episode=%q want 1 / S03E12", out.Data.Parsed.TotalEpisode, out.Data.Parsed.SeasonEpisode)
		}
		if out.Data.Media.TMDBID != 910001 {
			t.Fatalf("tmdb_id=%d want=910001", out.Data.Media.TMDBID)
		}
		if !strings.Contains(out.Data.Name, "S03E12") {
			t.Fatalf("渲染目标路径应包含 S03E12，实际=%q", out.Data.Name)
		}
	})

	t.Run("短英文标题经transfer_name与media_search一致命中TMDB", func(t *testing.T) {
		// 1. 先验证 /api/v1/media/search?keyword=Short Title 命中 910002
		sReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/media/search?keyword="+url.QueryEscape("Short Title"), nil)
		sReq.Header.Set("Authorization", "Bearer "+adminToken)
		sResp, err := http.DefaultClient.Do(sReq)
		if err != nil {
			t.Fatal(err)
		}
		defer sResp.Body.Close()
		var searchItems []struct {
			TMDBID int `json:"tmdb_id"`
		}
		if err := json.NewDecoder(sResp.Body).Decode(&searchItems); err != nil {
			t.Fatal(err)
		}
		if len(searchItems) == 0 || searchItems[0].TMDBID != 910002 {
			t.Fatalf("/api/v1/media/search 期望命中 910002，实际=%+v", searchItems)
		}

		// 2. 再验证 GET /api/v1/transfer/name 针对 [TestGroup][Short_Title][10]...mkv 同样命中 910002
		fullPath := filepath.Join(animeDir, "[TestGroup][Short_Title][10][GB_CN][AV1_opus][1080p].mkv")
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/transfer/name?path="+url.QueryEscape(fullPath), nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		var out struct {
			Success bool `json:"success"`
			Data    struct {
				Name   string `json:"name"`
				Parsed struct {
					Title        string `json:"title"`
					BeginEpisode *int   `json:"begin_episode"`
				} `json:"parsed"`
				Media struct {
					TMDBID int    `json:"tmdb_id"`
					Title  string `json:"title"`
				} `json:"media"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if !out.Success {
			t.Fatalf("transfer/name 返回失败: %+v", out)
		}
		if out.Data.Parsed.Title != "Short Title" {
			t.Fatalf("parsed.title=%q want=%q", out.Data.Parsed.Title, "Short Title")
		}
		if out.Data.Parsed.BeginEpisode == nil || *out.Data.Parsed.BeginEpisode != 10 {
			t.Fatalf("parsed.begin_episode=%v want=10", out.Data.Parsed.BeginEpisode)
		}
		if out.Data.Media.TMDBID != 910002 || out.Data.Media.Title != "某短名测试番" {
			t.Fatalf("media=%+v want tmdb_id=910002 title=某短名测试番", out.Data.Media)
		}
	})
}
