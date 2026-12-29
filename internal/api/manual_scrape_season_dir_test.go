package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func newManualScrapeSeasonDirTestServer(t *testing.T, libRoot string) (*Server, func()) {
	t.Helper()
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00}

	var srvURL string
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/60572":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             60572,
				"name":           "宝可梦",
				"original_name":  "ポケットモンスター",
				"overview":       "成为宝可梦大师的冒险旅程",
				"first_air_date": "1997-04-01",
				"poster_path":    "/show-poster.jpg",
				"backdrop_path":  "/show-fanart.jpg",
				"images": map[string]any{
					"logos": []map[string]any{
						{"file_path": "/show-logo.png", "iso_639_1": "zh"},
					},
				},
			})
		case r.URL.Path == "/3/tv/60572/season/6":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 6,
				"name":          "超世代",
				"overview":      "第6季剧情简介",
				"air_date":      "2002-11-21",
				"poster_path":   "/s06-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             605720601,
						"season_number":  6,
						"episode_number": 1,
						"name":           "新的大地! 新的冒险!!",
						"overview":       "第1集简介",
						"air_date":       "2002-11-21",
						"still_path":     "/s06e01-still.jpg",
					},
					{
						"id":             605720602,
						"season_number":  6,
						"episode_number": 2,
						"name":           "古代宝可梦与神秘军团!",
						"overview":       "第2集简介",
						"air_date":       "2002-11-28",
						"still_path":     "/s06e02-still.jpg",
					},
				},
			})
		case r.URL.Path == "/3/tv/60572/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "无印篇",
				"air_date":      "1997-04-01",
				"poster_path":   "/s01-poster.jpg",
				"episodes":      []map[string]any{},
			})
		case strings.HasSuffix(r.URL.Path, ".png"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(fakePNG)
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = tmdbSrv.URL

	cfgDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(cfgDir, "manual_scrape_season.db"), WALEnable: true})
	if err != nil {
		tmdbSrv.Close()
		t.Fatalf("db.Open: %v", err)
	}
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":                    "日番库",
			"storage":                 "local",
			"download_path":           filepath.Join(libRoot, "Downloads"),
			"library_storage":         "local",
			"library_path":            libRoot,
			"media_type":              "电视剧",
			"media_category":          "日番",
			"library_type_folder":     true,
			"library_category_folder": true,
		},
	}); err != nil {
		database.Close()
		tmdbSrv.Close()
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken:   "0123456789abcdef0123456789abcdef",
		BaseURL:         srvURL + "/3",
		ImageBaseURL:    srvURL + "/img",
		BackdropBaseURL: srvURL + "/img",
		Language:        "zh-CN",
		HTTPClient:      tmdbSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Priority: []string{metadata.SourceTMDB},
	})
	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		Aggregator:            agg,
		TMDB:                  tmdbCli,
		HTTPClient:            tmdbSrv.Client(),
		AllowPrivateImageURLs: true,
	})
	boot := &config.BootstrapConfig{
		ConfigDir:                cfgDir,
		ProjectName:              "MoviePilot",
		SecretKey:                "manual-scrape-season-dir-secret-32b",
		Superuser:                "admin",
		SuperuserPassword:        "admin-pass-123",
		AccessTokenExpireMinutes: 60,
	}
	srv := NewServer(Dependencies{
		Config:       config.NewManager(boot, database),
		DB:           database,
		Auth:         auth.NewService(boot, database, nil, nil, nil),
		Metadata:     agg,
		LocalScraper: localScraper,
		Recognizer:   metainfo.NewEngine(metainfo.ParseOptions{}),
	})
	return srv, func() {
		agg.Close()
		_ = database.Close()
		tmdbSrv.Close()
	}
}

func invokeManualScrape(t *testing.T, srv *Server, payload map[string]any) APIResponse {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape/local", bytes.NewReader(raw))
	req.SetPathValue("storage", "local")
	rec := httptest.NewRecorder()
	srv.handleMediaScrape(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp APIResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success {
		t.Fatalf("handleMediaScrape failed: %+v", resp)
	}
	return resp
}

func TestManualScrape_SeasonFolderAndParentShowFolder(t *testing.T) {
	mediaRoot, err := os.MkdirTemp("", "mp-manual-scrape-season-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaRoot)
	if resolved, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = resolved
	}

	libRoot := filepath.Join(mediaRoot, "Library")
	srv, cleanup := newManualScrapeSeasonDirTestServer(t, libRoot)
	defer cleanup()

	// 1. 选中季目录 S06.480p.WEB-DL... 手动刮削：剧集资产落至上一级 宝可梦 (1997)/，单集与 season.nfo 落季目录
	t.Run("SelectSeasonDir", func(t *testing.T) {
		showDir := filepath.Join(mediaRoot, "Case1", "Workspace", "宝可梦 (1997)")
		seasonDir := filepath.Join(showDir, "S06.480p.WEB-DL.ポケットモンスター アドバンスジェネレーション")
		if err := os.MkdirAll(seasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ep1 := filepath.Join(seasonDir, "宝可梦.S06E01.新的大地! 新的冒险!!.mkv")
		ep2 := filepath.Join(seasonDir, "宝可梦.S06E02.古代宝可梦与神秘军团!.mkv")
		for _, f := range []string{ep1, ep2} {
			if err := os.WriteFile(f, []byte("v"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		invokeManualScrape(t, srv, map[string]any{
			"path":      seasonDir,
			"tmdbid":    60572,
			"type_name": "tv",
		})

		for _, mustShow := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(showDir, mustShow)); err != nil {
				t.Fatalf("选中季目录刮削时剧集根目录缺少 %s: %v", mustShow, err)
			}
		}
		for _, mustSeason := range []string{
			"season.nfo",
			"宝可梦.S06E01.新的大地! 新的冒险!!.nfo",
			"宝可梦.S06E01.新的大地! 新的冒险!!-thumb.jpg",
			"宝可梦.S06E02.古代宝可梦与神秘军团!.nfo",
			"宝可梦.S06E02.古代宝可梦与神秘军团!-thumb.jpg",
		} {
			if _, err := os.Stat(filepath.Join(seasonDir, mustSeason)); err != nil {
				t.Fatalf("选中季目录刮削时季目录缺少 %s: %v", mustSeason, err)
			}
		}
		for _, forbidden := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(seasonDir, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("季目录内不应写入剧集级资产 %s", forbidden)
			}
		}
	})

	// 2. 选中父目录 宝可梦 (1997) 手动刮削：透进 S06.480p... 刮削全部单集，生成 season06-poster.jpg（绝不误生成 season01-poster.jpg）
	t.Run("SelectParentShowDir", func(t *testing.T) {
		showDir := filepath.Join(mediaRoot, "Case2", "Workspace", "宝可梦 (1997)")
		seasonDir := filepath.Join(showDir, "S06.480p.WEB-DL.ポケットモンスター アドバンスジェネレーション")
		if err := os.MkdirAll(seasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ep1 := filepath.Join(seasonDir, "宝可梦.S06E01.新的大地! 新的冒险!!.mkv")
		ep2 := filepath.Join(seasonDir, "宝可梦.S06E02.古代宝可梦与神秘军团!.mkv")
		for _, f := range []string{ep1, ep2} {
			if err := os.WriteFile(f, []byte("v"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		invokeManualScrape(t, srv, map[string]any{
			"path":      showDir,
			"tmdbid":    60572,
			"type_name": "tv",
		})

		for _, mustShow := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(showDir, mustShow)); err != nil {
				t.Fatalf("选中剧集目录刮削时缺少 %s: %v", mustShow, err)
			}
		}
		if _, err := os.Stat(filepath.Join(showDir, "season01-poster.jpg")); !os.IsNotExist(err) {
			t.Fatalf("选中仅含 S06 的剧集目录刮削绝不应误生成 season01-poster.jpg")
		}
		for _, mustSeason := range []string{
			"season.nfo",
			"宝可梦.S06E01.新的大地! 新的冒险!!.nfo",
			"宝可梦.S06E01.新的大地! 新的冒险!!-thumb.jpg",
			"宝可梦.S06E02.古代宝可梦与神秘军团!.nfo",
			"宝可梦.S06E02.古代宝可梦与神秘军团!-thumb.jpg",
		} {
			if _, err := os.Stat(filepath.Join(seasonDir, mustSeason)); err != nil {
				t.Fatalf("选中剧集目录刮削时漏刮季目录内资产 %s: %v", mustSeason, err)
			}
		}
	})

	// 3. 负向防污染：扁平目录 Workspace/S06.480p... 与受保护分类目录 Library/电视剧/日番/S06.480p... 绝不污染父目录
	t.Run("NegativeNoParentPollution", func(t *testing.T) {
		workspaceDir := filepath.Join(mediaRoot, "Case3", "Workspace")
		flatDir := filepath.Join(workspaceDir, "S06.480p.WEB-DL.ポケットモンスター")
		if err := os.MkdirAll(flatDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(flatDir, "宝可梦.S06E01.mkv"), []byte("v"), 0o644); err != nil {
			t.Fatal(err)
		}
		invokeManualScrape(t, srv, map[string]any{
			"path":      flatDir,
			"tmdbid":    60572,
			"type_name": "tv",
		})
		for _, forbidden := range []string{"tvshow.nfo", "poster.jpg", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(workspaceDir, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("扁平单季目录手动刮削绝不能污染 Workspace/%s", forbidden)
			}
		}

		catDir := filepath.Join(libRoot, "电视剧", "日番")
		catSeasonDir := filepath.Join(catDir, "S06.480p.WEB-DL.ポケットモンスター")
		if err := os.MkdirAll(catSeasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(catSeasonDir, "宝可梦.S06E01.mkv"), []byte("v"), 0o644); err != nil {
			t.Fatal(err)
		}
		invokeManualScrape(t, srv, map[string]any{
			"path":      catSeasonDir,
			"tmdbid":    60572,
			"type_name": "tv",
		})
		for _, forbidden := range []string{"tvshow.nfo", "poster.jpg", "season06-poster.jpg"} {
			if _, err := os.Stat(filepath.Join(catDir, forbidden)); !os.IsNotExist(err) {
				t.Fatalf("分类目录下扁平单季目录手动刮削绝不能污染 电视剧/日番/%s", forbidden)
			}
		}
	})
}
