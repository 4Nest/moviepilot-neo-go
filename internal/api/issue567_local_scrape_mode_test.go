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
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func setupIssue567ScrapeTestEnv(t *testing.T) (*Server, *db.DB, string, string, []byte) {
	t.Helper()
	ctx := context.Background()

	freshPoster := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 'I', 'D', 'A',
		'T', 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N',
		'D', 0xae, 0x42, 0x60, 0x82,
	}

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/img/") || strings.HasPrefix(r.URL.Path, "/orig/") {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(freshPoster)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/3") {
		case "/movie/656701":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             656701,
				"title":          "全新覆盖电影标题",
				"original_title": "Fresh Overwritten Movie",
				"overview":       "FRESH_REMOTE_PLOT_567",
				"release_date":   "2025-06-15",
				"poster_path":    "/fresh-poster.png",
				"backdrop_path":  "/fresh-backdrop.png",
				"vote_average":   8.9,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tmdbSrv.Close)

	cfgDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(cfgDir, "issue567.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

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
	t.Cleanup(agg.Close)

	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		Aggregator:            agg,
		TMDB:                  tmdbCli,
		HTTPClient:            tmdbSrv.Client(),
		AllowPrivateImageURLs: true,
	})

	boot := &config.BootstrapConfig{
		ConfigDir:                cfgDir,
		ProjectName:              "MoviePilot",
		SecretKey:                "issue567-test-secret-key-32bytes",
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

	mediaRoot, err := os.MkdirTemp("", "mp-issue567-media-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(mediaRoot) })
	if resolved, rerr := filepath.EvalSymlinks(mediaRoot); rerr == nil {
		mediaRoot = resolved
	}

	return srv, database, cfgDir, mediaRoot, freshPoster
}

func TestIssue567_RESTLocalScrapeModeAndGlobalSettingIsolation(t *testing.T) {
	ctx := context.Background()
	srv, database, _, mediaRoot, freshPoster := setupIssue567ScrapeTestEnv(t)

	initialSwitches := map[string]any{
		"movie_nfo":      "missingOnly",
		"movie_poster":   "missingOnly",
		"movie_backdrop": "skip",
		"movie_logo":     "skip",
		"movie_thumb":    "skip",
	}
	if err := database.SetConfig(ctx, "ScrapingSwitchs", initialSwitches); err != nil {
		t.Fatal(err)
	}

	movieDir := filepath.Join(mediaRoot, "Demo.Movie.2025")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Demo.Movie.2025.mkv")
	if err := os.WriteFile(movieFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	nfoPath := filepath.Join(movieDir, "Demo.Movie.2025.nfo")
	posterPath := filepath.Join(movieDir, "poster.jpg")
	backdropPath := filepath.Join(movieDir, "fanart.jpg")
	oldNFO := `<?xml version="1.0" encoding="utf-8"?><movie><title>旧版电影</title><plot>OLD_NFO_MARKER</plot></movie>`
	oldPoster := []byte("OLD_POSTER_BYTES")

	resetOldAssets := func() {
		t.Helper()
		if err := os.WriteFile(nfoPath, []byte(oldNFO), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(posterPath, oldPoster, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(backdropPath)
	}

	postScrape := func(query string, payload map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		targetURL := "/api/v1/media/scrape/local"
		if query != "" {
			targetURL += "?" + query
		}
		req := httptest.NewRequest(http.MethodPost, targetURL, bytes.NewReader(raw))
		req.SetPathValue("storage", "local")
		rec := httptest.NewRecorder()
		srv.handleMediaScrape(rec, req)
		return rec
	}

	// 1. 非法 mode 必须返回 HTTP 400（body 与 query 均校验）
	recBadBody := postScrape("", map[string]any{
		"path": movieFile, "tmdbid": 656701, "type_name": "movie", "mode": "overwrite_everything",
	})
	if recBadBody.Code != http.StatusBadRequest {
		t.Fatalf("非法 body mode 预期 HTTP 400，实际=%d body=%s", recBadBody.Code, recBadBody.Body.String())
	}
	recBadQuery := postScrape("mode=unknown_mode", map[string]any{
		"path": movieFile, "tmdbid": 656701, "type_name": "movie",
	})
	if recBadQuery.Code != http.StatusBadRequest {
		t.Fatalf("非法 query mode 预期 HTTP 400，实际=%d body=%s", recBadQuery.Code, recBadQuery.Body.String())
	}

	// 2. 空 mode 沿用系统默认 missingOnly：保留已有 NFO 和海报
	resetOldAssets()
	recDefault := postScrape("", map[string]any{
		"path": movieFile, "tmdbid": 656701, "type_name": "movie",
	})
	if recDefault.Code != http.StatusOK {
		t.Fatalf("默认模式预期 HTTP 200，实际=%d body=%s", recDefault.Code, recDefault.Body.String())
	}
	gotNFO, _ := os.ReadFile(nfoPath)
	gotPoster, _ := os.ReadFile(posterPath)
	if string(gotNFO) != oldNFO || !bytes.Equal(gotPoster, oldPoster) {
		t.Fatalf("空 mode 应沿用系统 missingOnly 保留已有文件，实际 NFO=%s poster=%q", string(gotNFO), string(gotPoster))
	}

	// 3. mode=force_all 在系统为 missingOnly 时覆盖已有 NFO 和海报，但仍尊重系统显式 skip 的 backdrop，且不污染系统全局设置
	recForce := postScrape("", map[string]any{
		"path": movieFile, "tmdbid": 656701, "type_name": "movie", "mode": "force_all",
	})
	if recForce.Code != http.StatusOK {
		t.Fatalf("force_all 预期 HTTP 200，实际=%d body=%s", recForce.Code, recForce.Body.String())
	}
	gotNFO, _ = os.ReadFile(nfoPath)
	gotPoster, _ = os.ReadFile(posterPath)
	if !strings.Contains(string(gotNFO), "FRESH_REMOTE_PLOT_567") {
		t.Fatalf("force_all 应覆盖 NFO，实际=%s", string(gotNFO))
	}
	if !bytes.Equal(gotPoster, freshPoster) {
		t.Fatalf("force_all 应覆盖海报，实际长度=%d", len(gotPoster))
	}
	if _, err := os.Stat(backdropPath); !os.IsNotExist(err) {
		t.Fatalf("force_all 应尊重系统 movie_backdrop=skip，不应写入 fanart.jpg")
	}
	// 验证持久化系统设置完全未被修改
	rawSw, ok, err := database.GetConfig(ctx, "ScrapingSwitchs")
	if err != nil || !ok {
		t.Fatalf("读取 ScrapingSwitchs 失败: ok=%v err=%v", ok, err)
	}
	swAfterForce := metadata.ParseScrapingSwitches(rawSw)
	if swAfterForce.MovieNFO != metadata.ScrapingPolicyMissingOnly || swAfterForce.MoviePoster != metadata.ScrapingPolicyMissingOnly || swAfterForce.MovieBackdrop != metadata.ScrapingPolicySkip {
		t.Fatalf("请求级 force_all 绝不可修改持久化 ScrapingSwitchs，实际=%+v", swAfterForce)
	}

	// 4. 系统设置为 overwrite 时：mode=missing_only 保留已有文件；空 mode 沿用系统 overwrite 覆盖已有文件
	overwriteSwitches := map[string]any{
		"movie_nfo":      "overwrite",
		"movie_poster":   "overwrite",
		"movie_backdrop": "skip",
		"movie_logo":     "skip",
		"movie_thumb":    "skip",
	}
	if err := database.SetConfig(ctx, "ScrapingSwitchs", overwriteSwitches); err != nil {
		t.Fatal(err)
	}
	resetOldAssets()

	recMissingOnly := postScrape("", map[string]any{
		"path": movieFile, "tmdbid": 656701, "type_name": "movie", "mode": "missing_only",
	})
	if recMissingOnly.Code != http.StatusOK {
		t.Fatalf("missing_only 预期 HTTP 200，实际=%d body=%s", recMissingOnly.Code, recMissingOnly.Body.String())
	}
	gotNFO, _ = os.ReadFile(nfoPath)
	gotPoster, _ = os.ReadFile(posterPath)
	if string(gotNFO) != oldNFO || !bytes.Equal(gotPoster, oldPoster) {
		t.Fatalf("mode=missing_only 必须保留已有 NFO/海报，实际 NFO=%s poster=%q", string(gotNFO), string(gotPoster))
	}
	rawSw, _, _ = database.GetConfig(ctx, "ScrapingSwitchs")
	if swAfterMissing := metadata.ParseScrapingSwitches(rawSw); swAfterMissing.MovieNFO != metadata.ScrapingPolicyOverwrite || swAfterMissing.MoviePoster != metadata.ScrapingPolicyOverwrite {
		t.Fatalf("请求级 missing_only 绝不可修改持久化 ScrapingSwitchs，实际=%+v", swAfterMissing)
	}

	recDefaultOverwrite := postScrape("", map[string]any{
		"path": movieFile, "tmdbid": 656701, "type_name": "movie",
	})
	if recDefaultOverwrite.Code != http.StatusOK {
		t.Fatalf("空 mode 沿用系统 overwrite 预期 200，实际=%d body=%s", recDefaultOverwrite.Code, recDefaultOverwrite.Body.String())
	}
	gotNFO, _ = os.ReadFile(nfoPath)
	gotPoster, _ = os.ReadFile(posterPath)
	if !strings.Contains(string(gotNFO), "FRESH_REMOTE_PLOT_567") || !bytes.Equal(gotPoster, freshPoster) {
		t.Fatalf("空 mode 应沿用系统 overwrite 覆盖已有文件，实际 NFO=%s", string(gotNFO))
	}
}

func TestIssue567_PluginBridgeLocalScrapeEndToEnd(t *testing.T) {
	ctx := context.Background()
	srv, database, cfgDir, mediaRoot, freshPoster := setupIssue567ScrapeTestEnv(t)

	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"movie_nfo":      "missingOnly",
		"movie_poster":   "missingOnly",
		"movie_backdrop": "skip",
		"movie_logo":     "skip",
		"movie_thumb":    "skip",
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "Movies",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    mediaRoot,
		},
	}); err != nil {
		t.Fatal(err)
	}

	movieDir := filepath.Join(mediaRoot, "Plugin.Scrape.2025")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Plugin.Scrape.2025.mkv")
	if err := os.WriteFile(movieFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	nfoPath := filepath.Join(movieDir, "Plugin.Scrape.2025.nfo")
	posterPath := filepath.Join(movieDir, "poster.jpg")
	oldNFO := `<?xml version="1.0" encoding="utf-8"?><movie><title>旧插件电影</title></movie>`
	if err := os.WriteFile(nfoPath, []byte(oldNFO), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posterPath, []byte("OLD_POSTER"), 0o644); err != nil {
		t.Fatal(err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		Config:           srv.deps.Config,
		DB:               database,
		Recognizer:       srv.deps.Recognizer,
		DefaultMediaRoot: mediaRoot,
		PluginsDir:       filepath.Join(cfgDir, "plugins"),
	})
	BindPluginAPIServer(caps, srv)

	// 直接通过 pluginhost.MediaScrapeGateway 校验端到端执行 + mode 覆盖与系统配置零污染
	respMissing, err := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
		PluginID:     "LibraryScraper",
		AllowedRoots: []string{mediaRoot},
		Request: pluginsdk.LocalMediaScrapeRequest{
			Path:     movieFile,
			Type:     "movie",
			TMDBID:   656701,
			Mode:     pluginsdk.LocalScrapeModeMissingOnly,
		},
	})
	if err != nil {
		t.Fatalf("missing_only 端到端刮削报错: %v", err)
	}
	if !respMissing.Success || len(respMissing.WrittenFiles) != 0 || len(respMissing.SkippedFiles) == 0 {
		t.Fatalf("missing_only 应跳过已有文件，实际=%+v", respMissing)
	}

	respForce, err := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
		PluginID:     "LibraryScraper",
		AllowedRoots: []string{mediaRoot},
		Request: pluginsdk.LocalMediaScrapeRequest{
			Path:   movieFile,
			Type:   "movie",
			TMDBID: 656701,
			Mode:   pluginsdk.LocalScrapeModeForceAll,
		},
	})
	if err != nil {
		t.Fatalf("force_all 端到端刮削报错: %v", err)
	}
	if !respForce.Success || !respForce.PosterDownloaded || respForce.Media == nil || respForce.Media.TMDBID != 656701 {
		t.Fatalf("force_all 端到端刮削结果异常: %+v", respForce)
	}
	gotNFO, _ := os.ReadFile(nfoPath)
	gotPoster, _ := os.ReadFile(posterPath)
	if !strings.Contains(string(gotNFO), "FRESH_REMOTE_PLOT_567") || !bytes.Equal(gotPoster, freshPoster) {
		t.Fatalf("force_all 未覆盖磁盘资产: nfo=%s posterLen=%d", string(gotNFO), len(gotPoster))
	}

	// 验证非法 media_id 返回 ErrMediaScrapeBadRequest
	_, badErr := caps.MediaScrape.ScrapeLocalMedia(ctx, pluginhost.LocalMediaScrapeExecRequest{
		PluginID:     "LibraryScraper",
		AllowedRoots: []string{mediaRoot},
		Request: pluginsdk.LocalMediaScrapeRequest{
			Path:        movieFile,
			MediaSource: "bangumi",
			MediaID:     "not-a-number",
		},
	})
	if badErr == nil || !strings.Contains(badErr.Error(), "无效") {
		t.Fatalf("非法 bangumi media_id 应返回参数错误，实际=%v", badErr)
	}

	// 验证持久化 ScrapingSwitchs 保持未变
	rawSw, _, _ := database.GetConfig(ctx, "ScrapingSwitchs")
	if sw := metadata.ParseScrapingSwitches(rawSw); sw.MovieNFO != metadata.ScrapingPolicyMissingOnly {
		t.Fatalf("插件桥刮削绝不可修改全局 ScrapingSwitchs，实际=%+v", sw)
	}
}
