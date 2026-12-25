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
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type fixedScrapeRecognizer struct {
	pm *domain.ParsedMedia
}

func (r *fixedScrapeRecognizer) Parse(_ context.Context, _ string, _ string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	cp := *r.pm
	return &cp, nil
}

func (r *fixedScrapeRecognizer) ParseBatch(_ context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, 0, len(items))
	for range items {
		cp := *r.pm
		out = append(out, &cp)
	}
	return out, nil
}

func TestManualScrape_ExplicitIDFailureProtectsExistingNFO(t *testing.T) {
	ctx := context.Background()
	const missingTMDBID = 619901
	var detailAttempts atomic.Int32
	var searchAttempts atomic.Int32

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/619901":
			detailAttempts.Add(1)
			http.NotFound(w, r)
		case "/3/search/movie":
			searchAttempts.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1, "results": []any{}, "total_results": 0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	cfgDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(cfgDir, "scrape_fail_closed.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"movie_nfo":      "overwrite",
		"movie_poster":   "skip",
		"movie_backdrop": "skip",
	}); err != nil {
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL + "/3",
		ImageBaseURL:  tmdbSrv.URL + "/img",
		Language:      "zh-CN",
		HTTPClient:    tmdbSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Priority: []string{metadata.SourceTMDB},
	})
	defer agg.Close()

	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		Aggregator:            agg,
		TMDB:                  tmdbCli,
		HTTPClient:            tmdbSrv.Client(),
		AllowPrivateImageURLs: true,
	})

	boot := &config.BootstrapConfig{
		ConfigDir:                cfgDir,
		ProjectName:              "MoviePilot",
		SecretKey:                "manual-scrape-guard-secret-32bytes",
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

	// 独立媒体目录，避免位于 ConfigDir 下触发敏感路径拦截
	mediaRoot, err := os.MkdirTemp("", "mp-scrape-guard-media-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaRoot)
	if resolved, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = resolved
	}

	movieDir := filepath.Join(mediaRoot, "Unknown.Movie.2024")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Unknown.Movie.2024.mkv")
	if err := os.WriteFile(movieFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	nfoPath := filepath.Join(movieDir, "Unknown.Movie.2024.nfo")
	goodNFO := `<?xml version="1.0" encoding="utf-8"?><movie><title>原有完整电影</title><plot>RICH_EXISTING_PLOT_MUST_SURVIVE</plot><tmdbid>619901</tmdbid></movie>`
	if err := os.WriteFile(nfoPath, []byte(goodNFO), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "ExplicitTMDBIDNotFound",
			payload: map[string]any{"path": movieFile, "tmdbid": missingTMDBID, "type_name": "movie"},
		},
		{
			name:    "ExplicitMediaIDNotFound",
			payload: map[string]any{"path": movieFile, "media_source": "themoviedb", "media_id": "619901", "type_name": "movie"},
		},
		{
			name:    "ExplicitInvalidMediaID",
			payload: map[string]any{"path": movieFile, "media_source": "bangumi", "media_id": "not-a-number", "type_name": "movie"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.payload)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape/local", bytes.NewReader(raw))
			req.SetPathValue("storage", "local")
			rec := httptest.NewRecorder()
			srv.handleMediaScrape(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var resp APIResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if resp.Success {
				t.Fatalf("%s: 显式外部 ID 查询失败必须 Fail-Closed 返回 success=false，实际=%+v", tc.name, resp)
			}
			if strings.TrimSpace(resp.Message) == "" {
				t.Fatalf("%s: 失败响应必须包含明确中文错误提示", tc.name)
			}
			afterNFO, err := os.ReadFile(nfoPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterNFO) != goodNFO {
				t.Fatalf("%s: 原有优质 NFO 绝不可被回退 stub 覆盖，实际内容=%s", tc.name, string(afterNFO))
			}
		})
	}

	if detailAttempts.Load() == 0 {
		t.Fatalf("期望至少触发一次指定 TMDB ID 详情查询")
	}
	if searchAttempts.Load() != 0 {
		t.Fatalf("显式指定外部 ID 失败后不应回退标题模糊搜索，实际 searchAttempts=%d", searchAttempts.Load())
	}
}

func TestManualScrape_AppliesExplicitSeasonEpisodeTitleAndYearOverrides(t *testing.T) {
	ctx := context.Background()
	cfgDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(cfgDir, "scrape_overrides.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	switches := map[string]any{
		"movie_nfo": "overwrite", "movie_poster": "skip", "movie_backdrop": "skip", "movie_logo": "skip", "movie_thumb": "skip",
		"tv_nfo": "overwrite", "tv_poster": "skip", "tv_backdrop": "skip", "tv_logo": "skip",
		"season_poster": "skip", "episode_nfo": "overwrite", "episode_thumb": "skip",
	}
	if err := database.SetConfig(ctx, "ScrapingSwitchs", switches); err != nil {
		t.Fatalf("SetConfig ScrapingSwitchs: %v", err)
	}

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/tv/770001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             770001,
				"name":           "远端默认剧名",
				"original_name":  "Remote Default Show",
				"overview":       "远端剧集总简介",
				"first_air_date": "2019-01-01",
			})
		case "/3/tv/770001/season/0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 0,
				"name":          "特别篇",
				"air_date":      "2024-05-01",
				"episodes": []map[string]any{
					{
						"id":             887000,
						"season_number":  0,
						"episode_number": 0,
						"name":           "特别篇第零集",
						"overview":       "S00E00 简介",
						"air_date":       "2024-05-01",
					},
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
		ImageBaseURL:  tmdbSrv.URL + "/img",
		HTTPClient:    tmdbSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Priority: []string{metadata.SourceTMDB},
	})
	defer agg.Close()

	boot := &config.BootstrapConfig{
		ConfigDir:                cfgDir,
		ProjectName:              "MoviePilot",
		SecretKey:                "manual-scrape-override-key-32bytes",
		Superuser:                "admin",
		SuperuserPassword:        "admin-pass-123",
		AccessTokenExpireMinutes: 60,
	}
	s1, e1 := 1, 1
	recog := &fixedScrapeRecognizer{pm: &domain.ParsedMedia{
		IsFile:       true,
		Type:         domain.MediaTypeTV,
		Title:        "FilenameParsedTitle",
		Year:         "2022",
		BeginSeason:  &s1,
		BeginEpisode: &e1,
		EpisodeList:  []int{1},
	}}

	mediaBase, err := os.MkdirTemp("", "mp-scrape-override-media-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaBase)
	if resolved, rerr := filepath.EvalSymlinks(mediaBase); rerr == nil {
		mediaBase = resolved
	}

	t.Run("NumericSeasonEpisodeAndTitleYearOverrideFallback", func(t *testing.T) {
		srvNoMeta := NewServer(Dependencies{
			Config:     config.NewManager(boot, database),
			DB:         database,
			Auth:       auth.NewService(boot, database, nil, nil, nil),
			Recognizer: recog,
		})

		showDir := filepath.Join(mediaBase, "ShowNumeric")
		seasonDir := filepath.Join(showDir, "Season 1")
		if err := os.MkdirAll(seasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		videoPath := filepath.Join(seasonDir, "S01E01.mkv")
		if err := os.WriteFile(videoPath, []byte("fake video"), 0o644); err != nil {
			t.Fatal(err)
		}

		payload := map[string]any{
			"storage": "local", "path": videoPath, "name": "S01E01.mkv", "type": "file",
			"type_name": "电视剧", "media_type": "电视剧", "tmdbid": 0,
			"title": "CustomOverrideTitle", "year": "2020", "season": 3, "episode": 7,
		}
		rawBody, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape/local", bytes.NewReader(rawBody))
		req.SetPathValue("storage", "local")
		rec := httptest.NewRecorder()
		srvNoMeta.handleMediaScrape(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
			t.Fatalf("handleMediaScrape failed: err=%v resp=%+v", err, resp)
		}

		epNFOBytes, err := os.ReadFile(filepath.Join(seasonDir, "S01E01.nfo"))
		if err != nil {
			t.Fatalf("read episode NFO: %v", err)
		}
		epXML := string(epNFOBytes)
		for _, want := range []string{"<season>3</season>", "<episode>7</episode>", "<showtitle>CustomOverrideTitle</showtitle>", "<year>2020</year>"} {
			if !strings.Contains(epXML, want) {
				t.Fatalf("单集 NFO 缺少显式覆盖值 %q:\n%s", want, epXML)
			}
		}

		tvshowBytes, err := os.ReadFile(filepath.Join(showDir, "tvshow.nfo"))
		if err != nil {
			t.Fatalf("read tvshow.nfo: %v", err)
		}
		tvXML := string(tvshowBytes)
		for _, want := range []string{"<title>CustomOverrideTitle</title>", "<year>2020</year>"} {
			if !strings.Contains(tvXML, want) {
				t.Fatalf("tvshow.nfo 缺少显式覆盖值 %q:\n%s", want, tvXML)
			}
		}
	})

	t.Run("StringZeroSeasonEpisodeAndNumericYearWithTMDBMetadata", func(t *testing.T) {
		localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
			Aggregator:            agg,
			TMDB:                  tmdbCli,
			HTTPClient:            tmdbSrv.Client(),
			AllowPrivateImageURLs: true,
		})
		srvWithMeta := NewServer(Dependencies{
			Config:       config.NewManager(boot, database),
			DB:           database,
			Auth:         auth.NewService(boot, database, nil, nil, nil),
			Metadata:     agg,
			LocalScraper: localScraper,
			Recognizer:   recog,
		})

		showDir := filepath.Join(mediaBase, "ShowSpecialZero")
		seasonDir := filepath.Join(showDir, "Season 1")
		if err := os.MkdirAll(seasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		videoPath := filepath.Join(seasonDir, "S01E01.mkv")
		if err := os.WriteFile(videoPath, []byte("fake video"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 验证字符串形式 "0" 季/集与数字形式年份 2024 均可正确解码并覆盖
		payload := map[string]any{
			"storage": "local", "path": videoPath,
			"media_type": "电视剧", "tmdbid": "770001",
			"title": "手动覆盖剧名", "year": 2024, "season": "0", "episode": "0",
		}
		rawBody, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape/local", bytes.NewReader(rawBody))
		req.SetPathValue("storage", "local")
		rec := httptest.NewRecorder()
		srvWithMeta.handleMediaScrape(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp APIResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
			t.Fatalf("handleMediaScrape failed: err=%v resp=%+v", err, resp)
		}

		epNFOBytes, err := os.ReadFile(filepath.Join(seasonDir, "S01E01.nfo"))
		if err != nil {
			t.Fatalf("read episode NFO: %v", err)
		}
		epXML := string(epNFOBytes)
		for _, want := range []string{"<season>0</season>", "<episode>0</episode>", "<title>特别篇第零集</title>", "<showtitle>手动覆盖剧名</showtitle>", "<tmdbid>887000</tmdbid>"} {
			if !strings.Contains(epXML, want) {
				t.Fatalf("单集 NFO 未正确应用 S00E00 与标题覆盖 %q:\n%s", want, epXML)
			}
		}

		tvshowBytes, err := os.ReadFile(filepath.Join(showDir, "tvshow.nfo"))
		if err != nil {
			t.Fatalf("read tvshow.nfo: %v", err)
		}
		tvXML := string(tvshowBytes)
		for _, want := range []string{"<title>手动覆盖剧名</title>", "<year>2024</year>", "<tmdbid>770001</tmdbid>"} {
			if !strings.Contains(tvXML, want) {
				t.Fatalf("tvshow.nfo 未正确应用片名与年份覆盖 %q:\n%s", want, tvXML)
			}
		}
	})

	t.Run("RejectsNegativeSeasonOrEpisode", func(t *testing.T) {
		srv := NewServer(Dependencies{
			Config:     config.NewManager(boot, database),
			DB:         database,
			Auth:       auth.NewService(boot, database, nil, nil, nil),
			Recognizer: recog,
		})
		videoPath := filepath.Join(mediaBase, "ShowNumeric", "Season 1", "S01E01.mkv")
		for _, body := range []map[string]any{
			{"path": videoPath, "season": -1},
			{"path": videoPath, "episode": -2},
		} {
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/media/scrape/local", bytes.NewReader(raw))
			req.SetPathValue("storage", "local")
			rec := httptest.NewRecorder()
			srv.handleMediaScrape(rec, req)
			var resp APIResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Success {
				t.Fatalf("负数季/集应返回 success=false，body=%s", rec.Body.String())
			}
		}
	})
}
