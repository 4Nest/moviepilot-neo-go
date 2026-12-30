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
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type parityMultiMediaMetaGateway struct {
	guardStubMetaGateway
	byTitle map[string]*domain.MediaInfo
}

func (p *parityMultiMediaMetaGateway) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if parsed == nil {
		return nil, nil
	}
	hay := strings.ToLower(strings.TrimSpace(parsed.Title + " " + parsed.ENName + " " + parsed.CNName))
	for k, m := range p.byTitle {
		if strings.Contains(hay, strings.ToLower(k)) {
			cp := *m
			return &cp, nil
		}
	}
	return nil, nil
}

type parityCloudExec struct {
	mu      sync.Mutex
	uploads []struct {
		slug      string
		cloudPath string
	}
}

func (c *parityCloudExec) UploadToCloud(_ context.Context, storageSlug, _, targetCloudPath string) (*chain.CloudUploadResult, error) {
	c.mu.Lock()
	c.uploads = append(c.uploads, struct {
		slug      string
		cloudPath string
	}{slug: storageSlug, cloudPath: targetCloudPath})
	c.mu.Unlock()
	return &chain.CloudUploadResult{
		RemoteFileID: "fid-" + storageSlug + "-" + filepath.Base(targetCloudPath),
		PickCode:     "pc-" + storageSlug,
		CloudPath:    targetCloudPath,
		FileSize:     1024,
		Rapid:        true,
	}, nil
}

func (c *parityCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error { return nil }

func (c *parityCloudExec) MoveCloudFile(_ context.Context, _, fid, targetDir string) (*chain.CloudUploadResult, error) {
	return &chain.CloudUploadResult{
		RemoteFileID: fid,
		CloudPath:    strings.TrimRight(targetDir, "/") + "/moved.mkv",
		FileSize:     1024,
	}, nil
}

func (c *parityCloudExec) StatCloudPath(_ context.Context, _, _ string) (*chain.CloudFileStat, error) {
	return nil, os.ErrNotExist
}

func (c *parityCloudExec) lastUpload() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.uploads) == 0 {
		return "", ""
	}
	last := c.uploads[len(c.uploads)-1]
	return last.slug, last.cloudPath
}

type parityEnv struct {
	tmpDir      string
	dlDir       string
	strmMovie   string
	strmTv      string
	db          *db.DB
	cloudExec   *parityCloudExec
	tc          *chain.TransferChain
	ts          *httptest.Server
	token       string
	tvMedia     *domain.MediaInfo
	movieMedia  *domain.MediaInfo
	tvSrcFile   string
	movieSrc    string
	tvHistID    int64
	movieHistID int64
}

func setupCloudDestRootParityEnv(t *testing.T, dirLibStorage string, reverseMappingOrder bool) *parityEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlDir := filepath.Join(tmpDir, "downloads")
	strmBase := filepath.Join(tmpDir, "strm")
	strmMovie := filepath.Join(strmBase, "Movie")
	strmTv := filepath.Join(strmBase, "Tv")
	for _, d := range []string{dlDir, strmMovie, strmTv} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	tvSrc := filepath.Join(dlDir, "Goblin.2016.S01E15.1080p.WEB-DL.mkv")
	movieSrc := filepath.Join(dlDir, "Eight.Immortals.2026.2160p.WEB-DL.mkv")
	if err := os.WriteFile(tvSrc, []byte("tv-video-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(movieSrc, []byte("movie-video-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3839,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "parity.db"),
		DBWALEnable:                      true,
		SecretKey:                        "parity_secret_key_001",
		ResourceSecretKey:                "parity_res_secret_key_001",
		APIToken:                         "parity_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 写入用户配置的 2 条光鸭云盘 STRM 同步映射（支持 A/B 正反序）
	movieMap := map[string]any{
		"id":           "gy-movie",
		"name":         "电影库",
		"storage_slug": "guangya",
		"cloud_dir":    "/media/Movie",
		"strm_dir":     strmMovie,
		"enabled":      true,
		"auto_sync":    true,
	}
	tvMap := map[string]any{
		"id":           "gy-tv",
		"name":         "电视剧",
		"storage_slug": "guangya",
		"cloud_dir":    "/media/Tv",
		"strm_dir":     strmTv,
		"enabled":      true,
		"auto_sync":    true,
	}
	customMappings := []any{movieMap, tvMap}
	firstCloudRoot := "/media/Movie"
	if reverseMappingOrder {
		customMappings = []any{tvMap, movieMap}
		firstCloudRoot = "/media/Tv"
	}
	if err := database.SetConfig(ctx, api.U115StrmConfigKey, map[string]any{
		"strm_output_dir": strmBase,
		"custom_mappings": customMappings,
	}); err != nil {
		t.Fatal(err)
	}

	// 写入 2 条目录规则（分别测 library_storage=local 跨存储手选 guangya，以及 library_storage=guangya）
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "电影库",
			"storage":                 "local",
			"download_path":           dlDir,
			"media_type":              "电影",
			"library_storage":         dirLibStorage,
			"library_path":            "/media/Movie",
			"library_type_folder":     false,
			"library_category_folder": true,
			"enabled":                 true,
		},
		map[string]any{
			"name":                    "电视剧",
			"storage":                 "local",
			"download_path":           dlDir,
			"media_type":              "电视剧",
			"library_storage":         dirLibStorage,
			"library_path":            "/media/Tv",
			"library_type_folder":     false,
			"library_category_folder": true,
			"enabled":                 true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	tvMedia := &domain.MediaInfo{
		TMDBID:   67915,
		Title:    "孤单又灿烂的神：鬼怪",
		Year:     "2016",
		Type:     domain.MediaTypeTV,
		Category: "日韩剧",
	}
	movieMedia := &domain.MediaInfo{
		TMDBID:   998877,
		Title:    "八仙！",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		Category: "动画电影",
	}

	gw := &parityMultiMediaMetaGateway{
		byTitle: map[string]*domain.MediaInfo{
			"goblin":          tvMedia,
			"eight immortals": movieMedia,
			"eight.immortals": movieMedia,
		},
	}

	// 故意将全局 Projector.CloudRoot 设为当前同步目录第 1 条（精准模拟 applyStrmRuntimeConfig 现场毒丸条件）
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local_lib"),
		CloudRoot: firstCloudRoot,
		StrmRoot:  strmBase,
	}
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://127.0.0.1:3839/redirect",
		AllowedStrmRoots: []string{strmBase, strmMovie, strmTv},
		Store:            database,
	})
	cloudExec := &parityCloudExec{}
	histStore := chain.NewDBTransferHistoryStore(database)
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:  proj,
		LocalExec:  &reorgAPILocalExec{},
		CloudExec:  cloudExec,
		StrmWriter: &reorgAPIStrmAdapter{w: strmWriter},
		StrmPathResolverForStorage: func(storageSlug, cloudPath string, rel domain.MediaRelPath, p domain.PathProjector) string {
			curCfg := api.LoadStrmRuntimeConfig(context.Background(), database, strmBase, "http://127.0.0.1:3839/redirect")
			return api.ResolveStrmPathForCloudForStorage(storageSlug, cloudPath, rel, curCfg, p)
		},
		CloudDestRootResolver: func(storageSlug string, mediaType domain.MediaType, mediaCategory string) string {
			curCfg := api.LoadStrmRuntimeConfig(context.Background(), database, strmBase, "http://127.0.0.1:3839/redirect")
			return api.ResolveCloudDestRootFromMappings(storageSlug, curCfg.EffectiveMappings, "", mediaType, mediaCategory)
		},
		StrmStore:    database,
		HistoryStore: histStore,
	})
	t.Cleanup(func() { tc.Close() })

	// 预置两条本地历史记录，模拟用户从整理历史打开「重新整理 (from_history=true)」并切换目标存储为光鸭云盘
	tvHistID, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         tvSrc,
		SrcStorage:  "local",
		Dest:        "/media/Tv/日韩剧/孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E15.mkv",
		DestStorage: "local",
		Mode:        "link",
		Type:        domain.MediaTypeTV,
		Title:       tvMedia.Title,
		Year:        tvMedia.Year,
		TMDBID:      tvMedia.TMDBID,
		Seasons:     "S01",
		Episodes:    "E15",
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	movieHistID, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         movieSrc,
		SrcStorage:  "local",
		Dest:        "/media/Movie/动画电影/八仙！ (2026)/八仙！ (2026).mkv",
		DestStorage: "local",
		Mode:        "link",
		Type:        domain.MediaTypeMovie,
		Title:       movieMedia.Title,
		Year:        movieMedia.Year,
		TMDBID:      movieMedia.TMDBID,
		Status:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML("movie:\n  动画电影:\n    {}\ntv:\n  日韩剧:\n    {}\n")
	if err != nil {
		t.Fatal(err)
	}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(rec, gw)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })
	bus := eventbus.New(32)
	t.Cleanup(func() { bus.Close() })
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(api.Dependencies{
		Config:                 config.NewManager(boot, database),
		DB:                     database,
		Auth:                   authSvc,
		Logs:                   logMgr,
		Cache:                  cache.NewShardedLRU(128, 4),
		Bus:                    bus,
		Recognizer:             rec,
		CategoryMatcher:        catMatcher,
		MediaChain:             mediaChain,
		TransferChain:          tc,
		StrmWriter:             strmWriter,
		DefaultStrmRoot:        strmBase,
		DefaultRedirectBaseURL: "http://127.0.0.1:3839/redirect",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	tok := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	return &parityEnv{
		tmpDir:      tmpDir,
		dlDir:       dlDir,
		strmMovie:   strmMovie,
		strmTv:      strmTv,
		db:          database,
		cloudExec:   cloudExec,
		tc:          tc,
		ts:          ts,
		token:       tok,
		tvMedia:     tvMedia,
		movieMedia:  movieMedia,
		tvSrcFile:   tvSrc,
		movieSrc:    movieSrc,
		tvHistID:    tvHistID,
		movieHistID: movieHistID,
	}
}

func TestCloudTransferDestRootPreviewParity_ABMappingOrders(t *testing.T) {
	configs := []struct {
		name          string
		dirLibStorage string
		reverseOrder  bool
	}{
		{name: "local_rules_order_Movie_then_Tv", dirLibStorage: "local", reverseOrder: false},
		{name: "local_rules_order_Tv_then_Movie", dirLibStorage: "local", reverseOrder: true},
		{name: "guangya_rules_order_Movie_then_Tv", dirLibStorage: "guangya", reverseOrder: false},
		{name: "guangya_rules_order_Tv_then_Movie", dirLibStorage: "guangya", reverseOrder: true},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			env := setupCloudDestRootParityEnv(t, cfg.dirLibStorage, cfg.reverseOrder)

			verifyCase := func(
				caseName string,
				srcPath string,
				fromHistory bool,
				logID int64,
				explicitDestRoot string,
				useTargetPathField bool,
				wantRoot string,
				wantStrmPrefix string,
				wantCatSegment string,
			) {
				t.Helper()
				// 1. 实时预览 GET /api/v1/transfer/name
				q := url.Values{}
				q.Set("filename", srcPath)
				q.Set("src_storage", "local")
				q.Set("target_storage", "guangya")
				if explicitDestRoot != "" {
					q.Set("dest_root", explicitDestRoot)
				}
				if fromHistory {
					q.Set("from_history", "true")
				}
				resp, body := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/transfer/name?"+q.Encode(), env.token, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("[%s] transfer/name status=%d body=%s", caseName, resp.StatusCode, string(body))
				}
				var previewResp struct {
					Success bool `json:"success"`
					Data    struct {
						Name        string `json:"name"`
						DestRoot    string `json:"dest_root"`
						DestStorage string `json:"dest_storage"`
					} `json:"data"`
				}
				if err := json.Unmarshal(body, &previewResp); err != nil || !previewResp.Success {
					t.Fatalf("[%s] transfer/name unmarshal/success failed: err=%v body=%s", caseName, err, string(body))
				}
				if previewResp.Data.DestStorage != "guangya" {
					t.Fatalf("[%s] 预览 dest_storage=%q, want guangya", caseName, previewResp.Data.DestStorage)
				}
				if previewResp.Data.DestRoot != wantRoot {
					t.Fatalf("[%s] 预览 dest_root=%q, want %q", caseName, previewResp.Data.DestRoot, wantRoot)
				}
				previewFull := strings.TrimRight(previewResp.Data.DestRoot, "/") + "/" + strings.TrimLeft(previewResp.Data.Name, "/")

				// 2. 手动整理 DryRun 预览 POST /api/v1/transfer/manual (dry_run=true)
				manualReq := map[string]any{
					"path":             srcPath,
					"src_storage":      "local",
					"target_storage":   "guangya",
					"from_history":     fromHistory,
					"reorganize":       fromHistory,
					"cleanup_old_dest": false,
					"dry_run":          true,
				}
				if explicitDestRoot != "" {
					if useTargetPathField {
						manualReq["target_path"] = explicitDestRoot
					} else {
						manualReq["dest_root"] = explicitDestRoot
					}
				}
				if fromHistory && logID > 0 {
					manualReq["logid"] = logID
				}
				resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", env.token, manualReq)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("[%s] manual dry_run status=%d body=%s", caseName, resp.StatusCode, string(body))
				}
				var dryResp struct {
					Success bool `json:"success"`
					Data    struct {
						Items []struct {
							Target        string `json:"target"`
							TargetPath    string `json:"target_path"`
							TargetStorage string `json:"target_storage"`
							DestRoot      string `json:"dest_root"`
						} `json:"items"`
					} `json:"data"`
				}
				if err := json.Unmarshal(body, &dryResp); err != nil || !dryResp.Success || len(dryResp.Data.Items) != 1 {
					t.Fatalf("[%s] manual dry_run failed: err=%v body=%s", caseName, err, string(body))
				}
				if dryResp.Data.Items[0].Target != previewFull {
					t.Fatalf("[%s] manual dry_run target(%q) != transfer/name 预览(%q)", caseName, dryResp.Data.Items[0].Target, previewFull)
				}

				// 3. 真实执行 POST /api/v1/transfer/manual (dry_run=false)
				manualReq["dry_run"] = false
				resp, body = doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", env.token, manualReq)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("[%s] manual execute status=%d body=%s", caseName, resp.StatusCode, string(body))
				}
				var execResp struct {
					Success bool `json:"success"`
					Message string `json:"message"`
					Data    struct {
						DestStorage string `json:"dest_storage"`
						CloudPath   string `json:"cloud_path"`
						StrmPath    string `json:"strm_path"`
					} `json:"data"`
				}
				if err := json.Unmarshal(body, &execResp); err != nil || !execResp.Success {
					t.Fatalf("[%s] manual execute failed: err=%v body=%s", caseName, err, string(body))
				}
				gotSlug, gotUploadedCloud := env.cloudExec.lastUpload()
				if gotSlug != "guangya" {
					t.Fatalf("[%s] 实际上传存储=%q, want guangya", caseName, gotSlug)
				}
				if gotUploadedCloud != previewFull {
					t.Fatalf("[%s] 实际落盘 cloud_path(%q) 与实时预览(%q) 不一致！", caseName, gotUploadedCloud, previewFull)
				}
				if execResp.Data.CloudPath != previewFull {
					t.Fatalf("[%s] 返回 cloud_path(%q) 与实时预览(%q) 不一致！", caseName, execResp.Data.CloudPath, previewFull)
				}
				if !strings.HasPrefix(gotUploadedCloud, wantRoot+"/"+wantCatSegment+"/") {
					t.Fatalf("[%s] cloud_path=%q 未落入期望前缀 %q", caseName, gotUploadedCloud, wantRoot+"/"+wantCatSegment+"/")
				}
				if wantStrmPrefix != "" {
					if !strings.HasPrefix(execResp.Data.StrmPath, wantStrmPrefix+string(os.PathSeparator)) {
						t.Fatalf("[%s] strm_path=%q 未落入期望 STRM 目录 %q", caseName, execResp.Data.StrmPath, wantStrmPrefix)
					}
					if _, serr := os.Stat(execResp.Data.StrmPath); serr != nil {
						t.Fatalf("[%s] 生成的 STRM 文件不存在(%s): %v", caseName, execResp.Data.StrmPath, serr)
					}
				}
			}

			// 1. 电视剧：from_history=true 切换 local -> guangya 且目标目录留空
			verifyCase("tv_from_history", env.tvSrcFile, true, env.tvHistID, "", false, "/media/Tv", env.strmTv, "日韩剧")
			// 2. 电视剧：非历史手动整理且目标目录留空
			verifyCase("tv_direct_manual", env.tvSrcFile, false, 0, "", false, "/media/Tv", env.strmTv, "日韩剧")
			// 3. 电影：非历史手动整理且目标目录留空
			verifyCase("movie_direct_manual", env.movieSrc, false, 0, "", false, "/media/Movie", env.strmMovie, "动画电影")
			// 4. 电影：from_history=true 切换 local -> guangya 且目标目录留空
			verifyCase("movie_from_history", env.movieSrc, true, env.movieHistID, "", false, "/media/Movie", env.strmMovie, "动画电影")
			// 5. 显式填写 dest_root 与 target_path 时均必须优先尊重显式路径
			verifyCase("explicit_dest_root_override", env.tvSrcFile, false, 0, "/media/CustomTv", false, "/media/CustomTv", "", "日韩剧")
			verifyCase("explicit_target_path_override", env.movieSrc, false, 0, "/media/CustomMovie", true, "/media/CustomMovie", "", "动画电影")
		})
	}
}

func TestResolveCloudDestRootFromMappings_OrderIndependentAndMultiCloudIsolated(t *testing.T) {
	mappingsAB := []strm.SyncMapping{
		{ID: "u115-lib", Name: "115媒体库", StorageSlug: "u115", CloudDir: "/115Lib", StrmDir: "/strm/115", Enabled: true},
		{ID: "gy-movie", Name: "电影库", StorageSlug: "guangya", CloudDir: "/media/Movie", StrmDir: "/strm/Movie", Enabled: true},
		{ID: "gy-tv", Name: "电视剧", StorageSlug: "guangya", CloudDir: "/media/Tv", StrmDir: "/strm/Tv", Enabled: true},
	}
	mappingsBA := []strm.SyncMapping{
		{ID: "gy-tv", Name: "电视剧", StorageSlug: "guangya", CloudDir: "/media/Tv", StrmDir: "/strm/Tv", Enabled: true},
		{ID: "gy-movie", Name: "电影库", StorageSlug: "guangya", CloudDir: "/media/Movie", StrmDir: "/strm/Movie", Enabled: true},
		{ID: "u115-lib", Name: "115媒体库", StorageSlug: "u115", CloudDir: "/115Lib", StrmDir: "/strm/115", Enabled: true},
	}

	for _, tc := range []struct {
		name      string
		storage   string
		crossRoot string
		mediaType domain.MediaType
		category  string
		want      string
	}{
		{
			name:      "exact_cross_root_tv",
			storage:   "guangya",
			crossRoot: "/media/Tv",
			mediaType: domain.MediaTypeTV,
			category:  "日韩剧",
			want:      "/media/Tv",
		},
		{
			name:      "exact_cross_root_movie",
			storage:   "guangya",
			crossRoot: "/media/Movie",
			mediaType: domain.MediaTypeMovie,
			category:  "动画电影",
			want:      "/media/Movie",
		},
		{
			name:      "host_mount_prefix_suffix_align_tv",
			storage:   "guangya",
			crossRoot: "/mnt/user/media/Tv",
			mediaType: domain.MediaTypeTV,
			category:  "国产剧",
			want:      "/media/Tv",
		},
		{
			name:      "host_mount_prefix_suffix_align_movie",
			storage:   "guangya",
			crossRoot: "/mnt/user/media/Movie",
			mediaType: domain.MediaTypeMovie,
			category:  "外语电影",
			want:      "/media/Movie",
		},
		{
			name:      "no_cross_root_semantic_tv",
			storage:   "guangya",
			crossRoot: "",
			mediaType: domain.MediaTypeTV,
			category:  "日韩剧",
			want:      "/media/Tv",
		},
		{
			name:      "no_cross_root_semantic_movie",
			storage:   "guangya",
			crossRoot: "",
			mediaType: domain.MediaTypeMovie,
			category:  "动画电影",
			want:      "/media/Movie",
		},
		{
			name:      "multicloud_isolated_u115_only",
			storage:   "u115",
			crossRoot: "/media/Tv",
			mediaType: domain.MediaTypeTV,
			category:  "日韩剧",
			want:      "/115Lib",
		},
		{
			name:      "multicloud_isolated_u139_unconfigured",
			storage:   "u139",
			crossRoot: "/media/Tv",
			mediaType: domain.MediaTypeTV,
			category:  "日韩剧",
			want:      "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotAB := api.ResolveCloudDestRootFromMappings(tc.storage, mappingsAB, tc.crossRoot, tc.mediaType, tc.category)
			gotBA := api.ResolveCloudDestRootFromMappings(tc.storage, mappingsBA, tc.crossRoot, tc.mediaType, tc.category)
			if gotAB != tc.want || gotBA != tc.want {
				t.Fatalf("gotAB=%q gotBA=%q want=%q", gotAB, gotBA, tc.want)
			}
		})
	}

	// 无语义歧义映射（既无目录规则对齐也无法从路径/名称区分电影剧集）：严禁按列表首条拍脑袋
	ambiguous := []strm.SyncMapping{
		{ID: "a", Name: "库A", StorageSlug: "guangya", CloudDir: "/LibA", Enabled: true},
		{ID: "b", Name: "库B", StorageSlug: "guangya", CloudDir: "/LibB", Enabled: true},
	}
	if got := api.ResolveCloudDestRootFromMappings("guangya", ambiguous, "", domain.MediaTypeTV, ""); got != "" {
		t.Fatalf("歧义映射不应按首条拍脑袋，got=%q", got)
	}

	// 跳过自动合成的 default-media 兜底占位项
	synthetic := []strm.SyncMapping{
		{ID: "default-media", Name: "默认 115 媒体库", StorageSlug: "u115", CloudDir: "/media", Enabled: true},
	}
	if got := api.ResolveCloudDestRootFromMappings("u115", synthetic, "", domain.MediaTypeMovie, ""); got != "" {
		t.Fatalf("不应采纳合成的 default-media 占位项，got=%q", got)
	}
}

func TestTransferChainExecute_EmptyDestRootUsesCloudDestRootResolverNotFirstMapping(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcTV := filepath.Join(tmpDir, "Goblin.S01E15.mkv")
	srcMovie := filepath.Join(tmpDir, "Eight.Immortals.2026.mkv")
	if err := os.WriteFile(srcTV, []byte("tv"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcMovie, []byte("movie"), 0o644); err != nil {
		t.Fatal(err)
	}

	mappings := []strm.SyncMapping{
		{ID: "gy-movie", Name: "电影库", StorageSlug: "guangya", CloudDir: "/media/Movie", StrmDir: filepath.Join(tmpDir, "strm/Movie"), Enabled: true},
		{ID: "gy-tv", Name: "电视剧", StorageSlug: "guangya", CloudDir: "/media/Tv", StrmDir: filepath.Join(tmpDir, "strm/Tv"), Enabled: true},
	}
	cloudExec := &parityCloudExec{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		// 故意把全局 Projector.CloudRoot 设成第 1 条 /media/Movie
		Projector: domain.PathProjector{CloudRoot: "/media/Movie", StrmRoot: filepath.Join(tmpDir, "strm")},
		CloudExec: cloudExec,
		CloudDestRootResolver: func(storageSlug string, mediaType domain.MediaType, mediaCategory string) string {
			return api.ResolveCloudDestRootFromMappings(storageSlug, mappings, "", mediaType, mediaCategory)
		},
	})

	tvRel, _ := domain.NewMediaRelPath("日韩剧/孤单又灿烂的神：鬼怪 (2016)/Season 01/孤单又灿烂的神：鬼怪 - S01E15.mkv")
	outTV, err := tc.Execute(ctx, chain.TransferTask{
		Mode:         chain.TransferModeLocalUploadGuangya,
		SrcStorage:   "local",
		SrcPath:      srcTV,
		DestStorage:  "guangya",
		DestRoot:     "", // 故意留空，验证 TransferChain 纵深防线
		StorageSlug:  "guangya",
		MediaRelPath: tvRel,
		Media:        &domain.MediaInfo{Title: "孤单又灿烂的神：鬼怪", Type: domain.MediaTypeTV, Category: "日韩剧"},
	})
	if err != nil || outTV == nil {
		t.Fatalf("Execute TV failed: err=%v", err)
	}
	if !strings.HasPrefix(outTV.CloudPath, "/media/Tv/日韩剧/") {
		t.Fatalf("TV 留空 DestRoot 应通过 CloudDestRootResolver 落入 /media/Tv，实际=%q", outTV.CloudPath)
	}

	movieRel, _ := domain.NewMediaRelPath("动画电影/八仙！ (2026)/八仙！ (2026).mkv")
	outMovie, err := tc.Execute(ctx, chain.TransferTask{
		Mode:         chain.TransferModeLocalUploadGuangya,
		SrcStorage:   "local",
		SrcPath:      srcMovie,
		DestStorage:  "guangya",
		DestRoot:     "",
		StorageSlug:  "guangya",
		MediaRelPath: movieRel,
		Media:        &domain.MediaInfo{Title: "八仙！", Type: domain.MediaTypeMovie, Category: "动画电影"},
	})
	if err != nil || outMovie == nil {
		t.Fatalf("Execute Movie failed: err=%v", err)
	}
	if !strings.HasPrefix(outMovie.CloudPath, "/media/Movie/动画电影/") {
		t.Fatalf("Movie 留空 DestRoot 应通过 CloudDestRootResolver 落入 /media/Movie，实际=%q", outMovie.CloudPath)
	}
}

func TestCloudManualReorganize_InheritsTypeFolderFromCrossStorageAutoRule(t *testing.T) {
	ctx := context.Background()
	env := setupCloudDestRootParityEnv(t, "local", false)
	defer env.ts.Close()
	defer env.db.Close()

	// 覆盖为“全自动单条规则”：local dlDir -> local /media，启用按类型目录 + 按二级分类目录
	if err := env.db.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "媒体库",
			"storage":                 "local",
			"download_path":           env.dlDir,
			"media_type":              "",
			"library_storage":         "local",
			"library_path":            "/media",
			"library_type_folder":     true,
			"library_category_folder": true,
			"enabled":                 true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	// 仅配置 115 同步目录 /media -> /strm（故意不配光鸭同步目录）
	if err := env.db.SetConfig(ctx, api.U115StrmConfigKey, map[string]any{
		"strm_output_dir": filepath.Join(env.tmpDir, "strm"),
		"custom_mappings": []any{
			map[string]any{
				"id":           "u115-media",
				"name":         "media",
				"storage_slug": "u115",
				"cloud_dir":    "/media",
				"strm_dir":     filepath.Join(env.tmpDir, "strm"),
				"enabled":      true,
				"auto_sync":    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 预览目标存储=guangya（无光鸭目录规则/无光鸭同步目录）：应跨存储继承 library_type_folder=true 并补齐 电视剧/ 一级目录
	reqGY, _ := http.NewRequest(http.MethodGet,
		env.ts.URL+"/api/v1/transfer/name?filename="+url.QueryEscape(env.tvSrcFile)+"&src_storage=local&target_storage=guangya",
		nil)
	reqGY.Header.Set("Authorization", "Bearer "+env.token)
	respGY, err := http.DefaultClient.Do(reqGY)
	if err != nil {
		t.Fatalf("preview guangya request failed: %v", err)
	}
	defer respGY.Body.Close()
	var gyOut struct {
		Success bool `json:"success"`
		Data    struct {
			Name                  string `json:"name"`
			DestRoot              string `json:"dest_root"`
			LibraryTypeFolder     bool   `json:"library_type_folder"`
			LibraryCategoryFolder bool   `json:"library_category_folder"`
		} `json:"data"`
	}
	if err := json.NewDecoder(respGY.Body).Decode(&gyOut); err != nil {
		t.Fatalf("decode guangya preview: %v", err)
	}
	if !gyOut.Success || !gyOut.Data.LibraryTypeFolder || !gyOut.Data.LibraryCategoryFolder {
		t.Fatalf("expected cross-storage inherited library_type_folder=true & library_category_folder=true for guangya, got=%+v", gyOut)
	}
	if !strings.HasPrefix(gyOut.Data.Name, "电视剧/日韩剧/") {
		t.Fatalf("expected guangya preview path prefixed with 电视剧/日韩剧/, got=%q", gyOut.Data.Name)
	}

	// 2. 预览目标存储=u115（有 115 同步目录 /media，无 115 目录规则）：自动补全 dest_root=/media 且继承 library_type_folder=true
	req115, _ := http.NewRequest(http.MethodGet,
		env.ts.URL+"/api/v1/transfer/name?filename="+url.QueryEscape(env.tvSrcFile)+"&src_storage=local&target_storage=u115",
		nil)
	req115.Header.Set("Authorization", "Bearer "+env.token)
	resp115, err := http.DefaultClient.Do(req115)
	if err != nil {
		t.Fatalf("preview u115 request failed: %v", err)
	}
	defer resp115.Body.Close()
	var u115Out struct {
		Success bool `json:"success"`
		Data    struct {
			Name              string `json:"name"`
			DestRoot          string `json:"dest_root"`
			LibraryTypeFolder bool   `json:"library_type_folder"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp115.Body).Decode(&u115Out); err != nil {
		t.Fatalf("decode u115 preview: %v", err)
	}
	if !u115Out.Success || u115Out.Data.DestRoot != "/media" || !u115Out.Data.LibraryTypeFolder || !strings.HasPrefix(u115Out.Data.Name, "电视剧/日韩剧/") {
		t.Fatalf("expected u115 preview dest_root=/media & 电视剧/日韩剧/..., got=%+v", u115Out)
	}

	// 3. 手动显式传 library_type_folder=false 时仍严格尊重关闭开关
	reqOff, _ := http.NewRequest(http.MethodGet,
		env.ts.URL+"/api/v1/transfer/name?filename="+url.QueryEscape(env.tvSrcFile)+"&src_storage=local&target_storage=guangya&library_type_folder=false",
		nil)
	reqOff.Header.Set("Authorization", "Bearer "+env.token)
	respOff, err := http.DefaultClient.Do(reqOff)
	if err != nil {
		t.Fatalf("preview explicit false request failed: %v", err)
	}
	defer respOff.Body.Close()
	var offOut struct {
		Success bool `json:"success"`
		Data    struct {
			Name              string `json:"name"`
			LibraryTypeFolder bool   `json:"library_type_folder"`
		} `json:"data"`
	}
	if err := json.NewDecoder(respOff.Body).Decode(&offOut); err != nil {
		t.Fatalf("decode explicit false preview: %v", err)
	}
	if !offOut.Success || offOut.Data.LibraryTypeFolder || strings.HasPrefix(offOut.Data.Name, "电视剧/") {
		t.Fatalf("explicit library_type_folder=false must be respected, got=%+v", offOut)
	}

	// 4. 手动执行整理到 u115（不传 library_type_folder）：上传路径应为 /media/电视剧/日韩剧/...
	manualBody, _ := json.Marshal(map[string]any{
		"src":            env.tvSrcFile,
		"src_storage":    "local",
		"target_storage": "u115",
		"fileitems": []map[string]any{
			{"storage": "local", "path": env.tvSrcFile, "name": filepath.Base(env.tvSrcFile)},
		},
	})
	reqMan, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/transfer/manual", strings.NewReader(string(manualBody)))
	reqMan.Header.Set("Authorization", "Bearer "+env.token)
	reqMan.Header.Set("Content-Type", "application/json")
	respMan, err := http.DefaultClient.Do(reqMan)
	if err != nil {
		t.Fatalf("manual transfer request failed: %v", err)
	}
	defer respMan.Body.Close()
	if respMan.StatusCode != http.StatusOK {
		t.Fatalf("manual transfer status=%d", respMan.StatusCode)
	}
	slug, cloudPath := env.cloudExec.lastUpload()
	if slug != "u115" || !strings.HasPrefix(cloudPath, "/media/电视剧/日韩剧/") {
		t.Fatalf("expected manual cloud upload path /media/电视剧/日韩剧/..., got slug=%q path=%q", slug, cloudPath)
	}
}
