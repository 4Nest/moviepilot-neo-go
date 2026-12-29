package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

func TestTransferAndWorkflowScraperInjectProtectedRoots(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}

	var srvURL string
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/60572/season/6":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 6,
				"name":          "超世代",
				"air_date":      "2002-11-21",
				"poster_path":   "/s06.jpg",
				"episodes": []map[string]any{
					{
						"id":             605720601,
						"season_number":  6,
						"episode_number": 1,
						"name":           "新的大地! 新的冒险!!",
						"air_date":       "2002-11-21",
						"still_path":     "/still.jpg",
					},
				},
			})
		case "/img/show.jpg", "/img/s06.jpg", "/img/still.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()
	srvURL = tmdbSrv.URL

	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "Library")
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmp, "app_scrape_guard.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":                    "日番库",
			"storage":                 "local",
			"library_storage":         "local",
			"library_path":            libRoot,
			"media_type":              "电视剧",
			"media_category":          "日番",
			"library_type_folder":     true,
			"library_category_folder": true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "test-token",
		BaseURL:       srvURL + "/3",
		ImageBaseURL:  srvURL + "/img",
		HTTPClient:    tmdbSrv.Client(),
	})
	scraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		TMDB:                  tmdbCli,
		HTTPClient:            tmdbSrv.Client(),
		AllowPrivateImageURLs: true,
	})
	media := &domain.MediaInfo{
		Title:         "宝可梦",
		OriginalTitle: "ポケットモンスター",
		Year:          "1997",
		Type:          domain.MediaTypeTV,
		TMDBID:        60572,
		Overview:      "剧集简介",
		PosterPath:    srvURL + "/img/show.jpg",
		BackdropPath:  srvURL + "/img/show.jpg",
		Extra:         map[string]any{"detail_enriched": true},
	}

	adapter := &transferScraperAdapter{
		scraper:          scraper,
		database:         database,
		defaultLocalRoot: libRoot,
	}
	wfGW := &workflowMediaGateway{
		database:         database,
		defaultLocalRoot: libRoot,
		localScraper:     scraper,
	}

	// 1. 合法目录：Library/电视剧/日番/宝可梦 (1997)/S06.480p.../ep.mkv 正确提升至 宝可梦 (1997)/
	showDir := filepath.Join(libRoot, "电视剧", "日番", "宝可梦 (1997)")
	validSeasonDir := filepath.Join(showDir, "S06.480p.WEB-DL.ポケットモンスター")
	if err := os.MkdirAll(validSeasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	validEp := filepath.Join(validSeasonDir, "宝可梦.S06E01.mkv")
	if err := os.WriteFile(validEp, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := adapter.ScrapeAfterTransfer(ctx, chain.TransferTask{
		DestStorage: "local",
		DestRoot:    libRoot,
		Media:       media,
		Season:      6,
		HasSeason:   true,
		Episodes:    []int{1},
	}, &chain.TransferOutcome{
		Status:      true,
		DestStorage: "local",
		DestPath:    validEp,
	}); err != nil {
		t.Fatalf("ScrapeAfterTransfer(valid) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(showDir, "tvshow.nfo")); err != nil {
		t.Fatalf("整理后刮削应在剧集目录生成 tvshow.nfo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(validSeasonDir, "season.nfo")); err != nil {
		t.Fatalf("整理后刮削应在季目录生成 season.nfo: %v", err)
	}

	// 2. 扁平落在受保护分类根 Library/电视剧/日番/Season 06/ep.mkv：绝不能污染 日番/
	catDir := filepath.Join(libRoot, "电视剧", "日番")
	badSeasonDir := filepath.Join(catDir, "Season 06")
	if err := os.MkdirAll(badSeasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badEp := filepath.Join(badSeasonDir, "宝可梦.S06E01.mkv")
	if err := os.WriteFile(badEp, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	s6 := 6
	e1 := 1
	if err := wfGW.ScrapeMetadata(ctx, workflow.FileItem{Storage: "local", Path: badEp}, &domain.ParsedMedia{
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s6,
		BeginEpisode: &e1,
	}, media); err != nil {
		t.Fatalf("workflow ScrapeMetadata failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(catDir, "tvshow.nfo")); !os.IsNotExist(err) {
		t.Fatalf("工作流刮削通过 ProtectedRoots 保护，绝不能污染分类目录 电视剧/日番/tvshow.nfo")
	}
}
