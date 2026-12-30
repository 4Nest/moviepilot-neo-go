package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue582_PluginBridgeTVDirectoryRecursiveScrapeAndDedup(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00}

	var (
		mu        sync.Mutex
		hitCounts = make(map[string]int)
	)
	resetCounts := func() {
		mu.Lock()
		clear(hitCounts)
		mu.Unlock()
	}
	getCount := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return hitCounts[path]
	}

	s1Eps := make([]map[string]any, 0, 8)
	for ep := 1; ep <= 8; ep++ {
		s1Eps = append(s1Eps, map[string]any{
			"id":             5828100 + ep,
			"season_number":  1,
			"episode_number": ep,
			"name":           fmt.Sprintf("桥接第1季第%d集", ep),
			"overview":       fmt.Sprintf("第1季第%d集剧情", ep),
			"air_date":       fmt.Sprintf("2025-02-%02d", ep),
			"still_path":     fmt.Sprintf("/b-s01e%02d.jpg", ep),
		})
	}
	s2Eps := []map[string]any{
		{"id": 5828201, "season_number": 2, "episode_number": 1, "name": "桥接第2季第1集", "overview": "S2E1", "air_date": "2026-01-01", "still_path": "/b-s02e01.jpg"},
		{"id": 5828202, "season_number": 2, "episode_number": 2, "name": "桥接第2季第2集", "overview": "S2E2", "air_date": "2026-01-08", "still_path": "/b-s02e02.jpg"},
	}

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hitCounts[r.URL.Path]++
		mu.Unlock()

		switch {
		case r.URL.Path == "/3/tv/582800":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             582800,
				"name":           "星海航线",
				"original_name":  "Starline",
				"overview":       "全新剧集总简介582",
				"first_air_date": "2025-02-01",
				"poster_path":    "/b-show-poster.jpg",
				"backdrop_path":  "/b-show-fanart.jpg",
				"images": map[string]any{
					"logos": []map[string]any{{"file_path": "/b-show-logo.png", "iso_639_1": "zh"}},
				},
			})
		case r.URL.Path == "/3/tv/582800/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季·全新",
				"overview":      "第一季简介",
				"air_date":      "2025-02-01",
				"poster_path":   "/b-s01-poster.jpg",
				"episodes":      s1Eps,
			})
		case r.URL.Path == "/3/tv/582800/season/2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "第二季·全新",
				"overview":      "第二季简介",
				"air_date":      "2026-01-01",
				"poster_path":   "/b-s02-poster.jpg",
				"episodes":      s2Eps,
			})
		case r.URL.Path == "/3/tv/episode_group/grp-bridge-582":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "grp-bridge-582",
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "分组第1季",
						"episodes": []map[string]any{
							{"id": 5829101, "episode_number": 1, "order": 0, "name": "分组标题E01", "overview": "分组简介E01", "air_date": "2025-02-01", "still_path": "/b-grp-e01.jpg"},
							{"id": 5829102, "episode_number": 2, "order": 1, "name": "分组标题E02", "overview": "分组简介E02", "air_date": "2025-02-02", "still_path": "/b-grp-e02.jpg"},
							{"id": 5829103, "episode_number": 3, "order": 2, "name": "分组标题E03", "overview": "分组简介E03", "air_date": "2025-02-03", "still_path": "/b-grp-e03.jpg"},
						},
					},
				},
			})
		case r.URL.Path == "/3/movie/582900":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           582900,
				"title":        "回归电影",
				"overview":     "电影简介582",
				"release_date": "2025-05-01",
				"poster_path":  "/b-movie-poster.jpg",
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
	defer tmdbSrv.Close()

	cfgDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(cfgDir, "issue582.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	mediaRoot, err := os.MkdirTemp("", "mp-issue582-lib-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(mediaRoot)
	if resolved, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = resolved
	}
	outsideRoot, err := os.MkdirTemp("", "mp-issue582-outside-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(outsideRoot)

	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"movie_nfo": "missingOnly", "movie_poster": "missingOnly", "movie_backdrop": "skip", "movie_logo": "skip", "movie_thumb": "skip",
		"tv_nfo": "missingOnly", "tv_poster": "missingOnly", "tv_backdrop": "missingOnly", "tv_logo": "missingOnly",
		"season_poster": "missingOnly", "episode_nfo": "missingOnly", "episode_thumb": "missingOnly",
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "MediaLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    mediaRoot,
		},
	}); err != nil {
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken:   "0123456789abcdef0123456789abcdef",
		BaseURL:         tmdbSrv.URL + "/3",
		ImageBaseURL:    tmdbSrv.URL + "/img",
		BackdropBaseURL: tmdbSrv.URL + "/img",
		Language:        "zh-CN",
		HTTPClient:      tmdbSrv.Client(),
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
		SecretKey:                "issue582-test-secret-key-32bytes",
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

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		Config:           srv.deps.Config,
		DB:               database,
		Recognizer:       srv.deps.Recognizer,
		DefaultMediaRoot: mediaRoot,
		PluginsDir:       filepath.Join(cfgDir, "plugins"),
	})
	BindPluginAPIServer(caps, srv)

	// 1. 季目录经由插件桥 + force_all + season=1 + episode_group + 逃逸符号链接测试
	t.Run("SeasonDirForceAllWithEpisodeGroupAndSymlinkGuard", func(t *testing.T) {
		resetCounts()
		showDir := filepath.Join(mediaRoot, "Starline (2025)")
		seasonDir := filepath.Join(showDir, "Season 01")
		if err := os.MkdirAll(seasonDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, oldAsset := range []string{
			filepath.Join(showDir, "tvshow.nfo"),
			filepath.Join(showDir, "poster.jpg"),
			filepath.Join(showDir, "fanart.jpg"),
			filepath.Join(showDir, "clearlogo.png"),
			filepath.Join(showDir, "season01-poster.jpg"),
			filepath.Join(seasonDir, "season.nfo"),
		} {
			if err := os.WriteFile(oldAsset, []byte("STALE_ASSET"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		epMulti := filepath.Join(seasonDir, "Starline.S01E01-E02.mkv")
		ep3 := filepath.Join(seasonDir, "Starline.S01E03.mkv")
		for _, f := range []string{epMulti, ep3} {
			if err := os.WriteFile(f, []byte("vid"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		outsideSecret := filepath.Join(outsideRoot, "outside.S01E08.mkv")
		if err := os.WriteFile(outsideSecret, []byte("outside"), 0o644); err != nil {
			t.Fatal(err)
		}
		escapeLink := filepath.Join(seasonDir, "escape.S01E08.mkv")
		if err := os.Symlink(outsideSecret, escapeLink); err != nil {
			t.Fatal(err)
		}

		s1 := 1
		resp, err := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
			PluginID:     "LibraryScraper",
			AllowedRoots: []string{mediaRoot},
			Request: pluginsdk.LocalMediaScrapeRequest{
				Path:         seasonDir,
				Type:         "tv",
				TMDBID:       582800,
				Season:       &s1,
				EpisodeGroup: "grp-bridge-582",
				Mode:         pluginsdk.LocalScrapeModeForceAll,
			},
		})
		if err != nil {
			t.Fatalf("ScrapeLocalMedia(seasonDir) error: %v", err)
		}
		if !resp.Success {
			t.Fatalf("ScrapeLocalMedia(seasonDir) failed: %+v", resp)
		}

		// 严格断言剧集根资产与季级资产下载计数均为 1
		for _, p := range []string{"/img/b-show-poster.jpg", "/img/b-show-fanart.jpg", "/img/b-show-logo.png", "/img/b-s01-poster.jpg"} {
			if got := getCount(p); got != 1 {
				t.Fatalf("资产 %s 预期仅下载 1 次，实际=%d", p, got)
			}
		}

		// 断言多集 NFO 包含分组的两集 <episodedetails>
		multiNFO, err := os.ReadFile(strings.TrimSuffix(epMulti, ".mkv") + ".nfo")
		if err != nil {
			t.Fatalf("读取多集 NFO 失败: %v", err)
		}
		if strings.Count(string(multiNFO), "<episodedetails>") != 2 ||
			!strings.Contains(string(multiNFO), "分组标题E01") ||
			!strings.Contains(string(multiNFO), "分组标题E02") {
			t.Fatalf("多集 NFO 未完整应用 episode_group 元数据:\n%s", string(multiNFO))
		}
		ep3NFO, err := os.ReadFile(strings.TrimSuffix(ep3, ".mkv") + ".nfo")
		if err != nil || !strings.Contains(string(ep3NFO), "分组标题E03") {
			t.Fatalf("单集 E03 NFO 未应用 episode_group 元数据: err=%v content=%s", err, string(ep3NFO))
		}

		// 断言逃逸符号链接被拦截且外部目录零写入
		if !strings.Contains(strings.Join(resp.Warnings, "\n"), "escape.S01E08.mkv") {
			t.Fatalf("期望告警记录逃逸符号链接，实际 warnings=%v", resp.Warnings)
		}
		for _, forbidden := range []string{
			filepath.Join(seasonDir, "escape.S01E08.nfo"),
			filepath.Join(outsideRoot, "outside.S01E08.nfo"),
		} {
			if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
				t.Fatalf("不应为越界符号链接写入 %s", forbidden)
			}
		}

		// 验证全局 ScrapingSwitchs 零污染
		rawSw, _, _ := database.GetConfig(ctx, "ScrapingSwitchs")
		if sw := metadata.ParseScrapingSwitches(rawSw); sw.TVNFO != metadata.ScrapingPolicyMissingOnly || sw.EpisodeNFO != metadata.ScrapingPolicyMissingOnly {
			t.Fatalf("force_all 目录刮削绝不可污染持久化 ScrapingSwitchs: %+v", sw)
		}
	})

	// 2. 剧集根目录多季（Season 01 + Season 02）经插件桥递归刮削
	t.Run("ShowRootMultiSeasonForceAllViaBridge", func(t *testing.T) {
		resetCounts()
		showDir := filepath.Join(mediaRoot, "Starline MultiSeason (2025)")
		s1Dir := filepath.Join(showDir, "Season 01")
		s2Dir := filepath.Join(showDir, "Season 02")
		for _, d := range []string{s1Dir, s2Dir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "season.nfo"), []byte("<season>OLD</season>"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		files := []string{
			filepath.Join(s1Dir, "Starline.S01E01.mkv"),
			filepath.Join(s1Dir, "Starline.S01E02.mkv"),
			filepath.Join(s2Dir, "Starline.S02E01.mkv"),
			filepath.Join(s2Dir, "Starline.S02E02.mkv"),
		}
		for _, f := range files {
			if err := os.WriteFile(f, []byte("vid"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		resp, err := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
			PluginID:     "LibraryScraper",
			AllowedRoots: []string{mediaRoot},
			Request: pluginsdk.LocalMediaScrapeRequest{
				Path:   showDir,
				Type:   "tv",
				TMDBID: 582800,
				Mode:   pluginsdk.LocalScrapeModeForceAll,
			},
		})
		if err != nil || !resp.Success {
			t.Fatalf("多季剧集根刮削失败: err=%v resp=%+v", err, resp)
		}

		for _, p := range []string{"/img/b-show-poster.jpg", "/img/b-show-fanart.jpg", "/img/b-show-logo.png", "/img/b-s01-poster.jpg", "/img/b-s02-poster.jpg"} {
			if got := getCount(p); got != 1 {
				t.Fatalf("多季剧集根资产 %s 预期仅下载 1 次，实际=%d", p, got)
			}
		}
		if s1Raw, _ := os.ReadFile(filepath.Join(s1Dir, "season.nfo")); !strings.Contains(string(s1Raw), "第一季·全新") {
			t.Fatalf("Season 01/season.nfo 未覆写: %s", string(s1Raw))
		}
		if s2Raw, _ := os.ReadFile(filepath.Join(s2Dir, "season.nfo")); !strings.Contains(string(s2Raw), "第二季·全新") {
			t.Fatalf("Season 02/season.nfo 未覆写: %s", string(s2Raw))
		}
		for _, f := range files {
			stem := strings.TrimSuffix(f, ".mkv")
			if _, err := os.Stat(stem + ".nfo"); err != nil {
				t.Fatalf("缺少单集 NFO %s: %v", stem+".nfo", err)
			}
			if _, err := os.Stat(stem + "-thumb.jpg"); err != nil {
				t.Fatalf("缺少单集缩略图 %s: %v", stem+"-thumb.jpg", err)
			}
		}
	})

	// 3. 单集文件目标与电影目标向后兼容回归
	t.Run("SingleEpisodeAndMovieBackwardCompat", func(t *testing.T) {
		resetCounts()
		epDir := filepath.Join(mediaRoot, "SingleEpShow (2025)", "Season 01")
		movieDir := filepath.Join(mediaRoot, "SingleMovie (2025)")
		for _, d := range []string{epDir, movieDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		epFile := filepath.Join(epDir, "SingleEpShow.S01E01.mkv")
		movieFile := filepath.Join(movieDir, "SingleMovie.2025.mkv")
		for _, f := range []string{epFile, movieFile} {
			if err := os.WriteFile(f, []byte("vid"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		s1, e1 := 1, 1
		respTV, err := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
			PluginID:     "LibraryScraper",
			AllowedRoots: []string{mediaRoot},
			Request: pluginsdk.LocalMediaScrapeRequest{
				Path:    epFile,
				Type:    "tv",
				TMDBID:  582800,
				Season:  &s1,
				Episode: &e1,
			},
		})
		if err != nil || !respTV.Success {
			t.Fatalf("单集文件刮削回归失败: err=%v resp=%+v", err, respTV)
		}
		if _, err := os.Stat(strings.TrimSuffix(epFile, ".mkv") + ".nfo"); err != nil {
			t.Fatalf("单集文件缺少 NFO: %v", err)
		}

		respMovie, err := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
			PluginID:     "LibraryScraper",
			AllowedRoots: []string{mediaRoot},
			Request: pluginsdk.LocalMediaScrapeRequest{
				Path:   movieFile,
				Type:   "movie",
				TMDBID: 582900,
			},
		})
		if err != nil || !respMovie.Success {
			t.Fatalf("电影文件刮削回归失败: err=%v resp=%+v", err, respMovie)
		}
		if raw, err := os.ReadFile(strings.TrimSuffix(movieFile, ".mkv") + ".nfo"); err != nil || !strings.Contains(string(raw), "电影简介582") {
			t.Fatalf("电影 NFO 内容不符: err=%v content=%s", err, string(raw))
		}
		if gotPoster, err := os.ReadFile(filepath.Join(movieDir, "poster.jpg")); err != nil || !bytes.Equal(gotPoster, fakeJPG) {
			t.Fatalf("电影海报下载回归失败: err=%v", err)
		}
	})
}
