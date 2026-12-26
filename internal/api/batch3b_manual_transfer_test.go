package api_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type batch3BCopyExec struct{}

func (batch3BCopyExec) TransferLocal(_ context.Context, srcPath, destPath string, mode chain.TransferMode) error {
	b, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(destPath, b, 0o644); err != nil {
		return err
	}
	if mode == chain.TransferModeLocalMove {
		return os.Remove(srcPath)
	}
	return nil
}

type batch3BScraperSpy struct {
	mu    sync.Mutex
	calls int
}

func (s *batch3BScraperSpy) ScrapeAfterTransfer(_ context.Context, _ chain.TransferTask, _ *chain.TransferOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return nil
}

func (s *batch3BScraperSpy) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type batch3BEnv struct {
	tmpDir   string
	cfgDir   string
	database *db.DB
	bus      *eventbus.Bus
	gw       *guardStubMetaGateway
	scraper  *batch3BScraperSpy
	ts       *httptest.Server
	adminTok string
	userTok  string
}

func newBatch3BEnv(t *testing.T, gw *guardStubMetaGateway, metaAgg *metadata.Aggregator) *batch3BEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "mp-config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3829,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "batch3b.db"),
		DBWALEnable:                      true,
		SecretKey:                        "batch3b_secret_key_0123456789abcdef",
		ResourceSecretKey:                "batch3b_res_secret_0123456789abcdef",
		APIToken:                         "batch3b_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Batch3BAdminPass123!",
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
	t.Cleanup(func() { logMgr.Close(ctx) })

	bus := eventbus.New(64)
	t.Cleanup(func() { bus.Close() })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	userHash, err := auth.HashPassword("Batch3BUserPass123!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "normal_user",
		HashedPassword: userHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}

	if gw == nil {
		gw = &guardStubMetaGateway{}
	}
	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(engine, gw)
	scraper := &batch3BScraperSpy{}

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "library"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(cfgDir, "strm"),
		},
		LocalExec:    batch3BCopyExec{},
		Scraper:      scraper,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Events:       bus,
		Logger:       logMgr.Logger(domain.ScopeTransfer),
	})
	t.Cleanup(func() { tc.Close() })

	srv := api.NewServer(api.Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Cache:           cache.NewShardedLRU(128, 4),
		Bus:             bus,
		Auth:            authSvc,
		Recognizer:      engine,
		MediaChain:      mediaChain,
		Metadata:        metaAgg,
		TransferChain:   tc,
		DefaultStrmRoot: filepath.Join(cfgDir, "strm"),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close() })

	adminTok := loginTestToken(t, ts.URL, "admin", "Batch3BAdminPass123!")
	userTok := loginTestToken(t, ts.URL, "normal_user", "Batch3BUserPass123!")
	return &batch3BEnv{
		tmpDir:   tmpDir,
		cfgDir:   cfgDir,
		database: database,
		bus:      bus,
		gw:       gw,
		scraper:  scraper,
		ts:       ts,
		adminTok: adminTok,
		userTok:  userTok,
	}
}

func (e *batch3BEnv) postManual(t *testing.T, payload map[string]any) (int, api.APIResponse, []byte) {
	t.Helper()
	res, body := doAuthedJSON(t, http.MethodPost, e.ts.URL+"/api/v1/transfer/manual", e.adminTok, payload)
	var resp api.APIResponse
	_ = json.Unmarshal(body, &resp)
	return res.StatusCode, resp, body
}

func batch3BWriteFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// H20-R04-07: 手动整理/历史重试携带 download_hash 时，元数据未匹配或前置拦截绝不将健康种子写入 7 天黑名单。
func TestBatch3B_H20R0407_ManualMetadataBlockDoesNotBlacklistTorrent(t *testing.T) {
	ctx := context.Background()
	gw := &guardStubMetaGateway{media: nil, err: nil}
	env := newBatch3BEnv(t, gw, nil)

	repo := chain.NewDBSubscribeRepository(env.database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: repo})
	unsub := subChain.BindEvents(env.bus)
	defer unsub()

	var failedEventCount atomic.Int32
	unsubSpy := env.bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, _ domain.Event) {
		failedEventCount.Add(1)
	})
	defer unsubSpy()

	srcFile := filepath.Join(env.tmpDir, "downloads", "movie", "Random.Unknown.Movie.2024.1080p.mkv")
	batch3BWriteFile(t, srcFile, []byte("healthy-video-bytes"))
	hash := "0123456789abcdef0123456789abcdef0123456789"
	customLib := filepath.Join(env.tmpDir, "custom_lib", "movies")

	code, resp, raw := env.postManual(t, map[string]any{
		"path":           srcFile,
		"target_storage": "local",
		"dest_root":      customLib,
		"transfer_type":  "copy",
		"download_hash":  hash,
		"dry_run":        false,
	})
	if code != http.StatusOK || resp.Success {
		t.Fatalf("元数据未识别时应拦截整理，code=%d body=%s", code, string(raw))
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := env.bus.WaitIdle(waitCtx); err != nil {
		t.Fatalf("等待事件总线空闲失败: %v", err)
	}

	if failedEventCount.Load() == 0 {
		t.Fatalf("前置拦截仍应广播 EventTransferFailed 供失败通知聚合消费")
	}
	blacklisted, err := repo.IsDownloadBlacklisted(ctx, hash, time.Now())
	if err != nil {
		t.Fatalf("查询坏种黑名单失败: %v", err)
	}
	if blacklisted {
		t.Fatalf("手动整理元数据拦截不应把健康种子 %s 写入 7 天坏种黑名单", hash)
	}
	var rowCnt int
	if err := env.database.QueryRow(ctx, `SELECT COUNT(*) FROM downloadfailure WHERE fingerprint = ?`, hash).Scan(&rowCnt); err != nil {
		t.Fatalf("查询 downloadfailure 失败: %v", err)
	}
	if rowCnt != 0 {
		t.Fatalf("期望 downloadfailure 记录数为 0，实际=%d", rowCnt)
	}

	// 对照校验：自动订阅链路真实整理失败（Manual=false, SkipBlacklist=false）仍正常拉黑坏种。
	autoHash := "fedcba9876543210fedcba9876543210fedcba98"
	if err := subChain.HandleTransferFailed(ctx, chain.TransferFailedEventPayload{
		DownloadHash: autoHash,
		SrcPath:      "/downloads/corrupt.mkv",
		Reason:       "corrupt archive stream",
	}); err != nil {
		t.Fatalf("自动整理失败处理出错: %v", err)
	}
	autoBlacklisted, err := repo.IsDownloadBlacklisted(ctx, autoHash, time.Now())
	if err != nil || !autoBlacklisted {
		t.Fatalf("自动链路真实坏种应正常拉黑: blacklisted=%v err=%v", autoBlacklisted, err)
	}
}

// H20-R04-14: 手动整理完整接通 scrape、min_filesize 与 episode_format 字段，且预览与实盘一致。
func TestBatch3B_H20R0414_ManualScrapeMinFileSizeEpisodeFormat(t *testing.T) {
	ctx := context.Background()
	gw := &guardStubMetaGateway{media: &domain.MediaInfo{
		Title: "Interstellar", Year: "2014", Type: domain.MediaTypeMovie, TMDBID: 157336,
	}}
	env := newBatch3BEnv(t, gw, nil)

	dlDir := filepath.Join(env.tmpDir, "downloads")
	libA := filepath.Join(env.tmpDir, "library", "libA")
	setRule := func(scraping bool) {
		if err := env.database.SetConfig(ctx, "Directories", []map[string]any{{
			"name":            "movie-dl",
			"download_path":   dlDir,
			"library_path":    libA,
			"library_storage": "local",
			"transfer_type":   "copy",
			"scraping":        scraping,
			"overwrite_mode":  "always",
			"media_type":      "电影",
		}}); err != nil {
			t.Fatal(err)
		}
	}

	// 1) 目录规则 scraping=true，显式传 scrape=false -> 不触发刮削
	setRule(true)
	srcA := filepath.Join(dlDir, "Interstellar.2014.1080p.A.mkv")
	batch3BWriteFile(t, srcA, []byte("movie-payload-a"))
	codeA, respA, rawA := env.postManual(t, map[string]any{
		"path":          srcA,
		"transfer_type": "copy",
		"scrape":        false,
	})
	if codeA != http.StatusOK || !respA.Success {
		t.Fatalf("scrape=false 手动整理失败: code=%d body=%s", codeA, string(rawA))
	}
	if env.scraper.count() != 0 {
		t.Fatalf("请求显式 scrape=false 时不应刮削，实际调用次数=%d", env.scraper.count())
	}

	// 2) 目录规则 scraping=false，显式传 scrape=true -> 触发刮削
	setRule(false)
	srcB := filepath.Join(dlDir, "Interstellar.2014.1080p.B.mkv")
	batch3BWriteFile(t, srcB, []byte("movie-payload-b"))
	codeB, respB, rawB := env.postManual(t, map[string]any{
		"path":          srcB,
		"transfer_type": "copy",
		"scrape":        true,
	})
	if codeB != http.StatusOK || !respB.Success {
		t.Fatalf("scrape=true 手动整理失败: code=%d body=%s", codeB, string(rawB))
	}
	if env.scraper.count() != 1 {
		t.Fatalf("请求显式 scrape=true 时应触发 1 次刮削，实际=%d", env.scraper.count())
	}

	// 3) min_filesize: 过滤小体积文件，保留大体积文件（dry_run 与实盘一致）
	smallSample := filepath.Join(dlDir, "Interstellar.2014.1080p.Sample.mkv")
	largeFeature := filepath.Join(dlDir, "Interstellar.2014.1080p.Feature.mkv")
	batch3BWriteFile(t, smallSample, make([]byte, 64*1024))           // 64KB
	batch3BWriteFile(t, largeFeature, make([]byte, 2*1024*1024+1024)) // >2MB

	// 3a) dry_run: min_filesize=100MB 过滤全部 2 个文件 -> 返回空预览项
	_, respDryAll, rawDryAll := env.postManual(t, map[string]any{
		"fileitems": []map[string]any{
			{"path": smallSample, "storage": "local", "type": "file"},
			{"path": largeFeature, "storage": "local", "type": "file"},
		},
		"min_filesize": 100,
		"dry_run":      true,
	})
	if !respDryAll.Success {
		t.Fatalf("min_filesize 全过滤 dry_run 应返回 success=true 空列表: %s", string(rawDryAll))
	}
	var dryAllData struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawDryAll, &dryAllData); err != nil {
		t.Fatal(err)
	}
	if len(dryAllData.Data.Items) != 0 {
		t.Fatalf("min_filesize=100MB 应过滤全部小文件，预览剩余=%d", len(dryAllData.Data.Items))
	}

	// 3b) dry_run: min_filesize=1MB -> 仅保留 2MB 正片
	_, respDryPart, rawDryPart := env.postManual(t, map[string]any{
		"fileitems": []map[string]any{
			{"path": smallSample, "storage": "local", "type": "file"},
			{"path": largeFeature, "storage": "local", "type": "file"},
		},
		"min_filesize": 1,
		"dry_run":      true,
	})
	if !respDryPart.Success {
		t.Fatalf("min_filesize=1MB dry_run 失败: %s", string(rawDryPart))
	}
	var dryPartData struct {
		Data struct {
			Items []struct {
				Src string `json:"src"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawDryPart, &dryPartData); err != nil {
		t.Fatal(err)
	}
	if len(dryPartData.Data.Items) != 1 || dryPartData.Data.Items[0].Src != largeFeature {
		t.Fatalf("min_filesize=1MB 应仅保留大文件，实际=%+v", dryPartData.Data.Items)
	}

	// 3c) 实盘: 单小文件 + min_filesize=50MB -> 被拦截跳过，绝不入库
	libSampleCheck := filepath.Join(env.tmpDir, "library", "sample_check")
	_, respSmallExec, _ := env.postManual(t, map[string]any{
		"path":          smallSample,
		"dest_root":     libSampleCheck,
		"transfer_type": "copy",
		"scrape":        false,
		"min_filesize":  50,
	})
	if respSmallExec.Success {
		t.Fatalf("全部文件小于 min_filesize 时实盘不应返回成功")
	}
	var foundSmall bool
	_ = filepath.WalkDir(libSampleCheck, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			foundSmall = true
		}
		return nil
	})
	if foundSmall {
		t.Fatalf("小于 min_filesize 的小文件不应被搬运到目标库")
	}

	// 4) episode_format: 自定义 [{ep}] 提取集号并在 transfer/name、dry_run 与实盘三端一致生效
	gw.mu.Lock()
	gw.media = &domain.MediaInfo{
		Title: "Demo Anime", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 998877,
	}
	gw.mu.Unlock()

	epSrc := filepath.Join(dlDir, "Demo_Anime_Release_[07]_1080p.mkv")
	batch3BWriteFile(t, epSrc, []byte("episode-07-video"))
	tvDest := filepath.Join(env.tmpDir, "library", "tv_epfmt")

	// 4a) GET /api/v1/transfer/name 实时预览
	q := url.Values{
		"path":           {epSrc},
		"filetype":       {"电视剧"},
		"season":         {"2"},
		"episode_format": {"[{ep}]"},
		"episode_offset": {"EP+1"},
		"dest_root":      {tvDest},
	}
	nameRes, nameRaw := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/transfer/name?"+q.Encode(), env.adminTok, nil)
	if nameRes.StatusCode != http.StatusOK {
		t.Fatalf("transfer/name 失败: code=%d body=%s", nameRes.StatusCode, string(nameRaw))
	}
	var nameEnv struct {
		Success bool `json:"success"`
		Data    struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(nameRaw, &nameEnv); err != nil || !nameEnv.Success {
		t.Fatalf("解析 transfer/name 失败: %s", string(nameRaw))
	}
	if !strings.Contains(nameEnv.Data.Name, "S02E08") {
		t.Fatalf("transfer/name 应通过 episode_format=[{ep}] + EP+1 渲染出 S02E08，实际=%q", nameEnv.Data.Name)
	}

	// 4b) POST /api/v1/transfer/manual (dry_run)
	_, respEpDry, rawEpDry := env.postManual(t, map[string]any{
		"path":           epSrc,
		"dest_root":      tvDest,
		"type_name":      "电视剧",
		"season":         2,
		"episode_format": "[{ep}]",
		"episode_offset": "EP+1",
		"dry_run":        true,
	})
	if !respEpDry.Success || !strings.Contains(string(rawEpDry), "S02E08") {
		t.Fatalf("manual dry_run 应通过 episode_format 渲染出 S02E08，body=%s", string(rawEpDry))
	}

	// 4c) POST /api/v1/transfer/manual (实盘)
	_, respEpRun, rawEpRun := env.postManual(t, map[string]any{
		"path":           epSrc,
		"dest_root":      tvDest,
		"transfer_type":  "copy",
		"type_name":      "电视剧",
		"season":         2,
		"episode_format": "[{ep}]",
		"episode_offset": "EP+1",
		"scrape":         false,
		"dry_run":        false,
	})
	if !respEpRun.Success || !strings.Contains(string(rawEpRun), "S02E08") {
		t.Fatalf("manual 实盘应落盘 S02E08，body=%s", string(rawEpRun))
	}
}

// H20-R04-15: 手动整理自定义 dest_root 未命中规则 library_path 时不借用无关规则的 overwrite_mode。
func TestBatch3B_H20R0415_CustomDestRootDoesNotBorrowUnrelatedOverwriteMode(t *testing.T) {
	ctx := context.Background()
	gw := &guardStubMetaGateway{media: &domain.MediaInfo{
		Title: "Interstellar", Year: "2014", Type: domain.MediaTypeMovie, TMDBID: 157336,
	}}
	env := newBatch3BEnv(t, gw, nil)

	dlDir := filepath.Join(env.tmpDir, "downloads")
	ruleLib := filepath.Join(env.tmpDir, "library", "rule_lib")
	customDest := filepath.Join(env.tmpDir, "custom_lib", "handpicked_dest")
	if err := env.database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":            "rule-with-never",
		"download_path":   filepath.Join(env.tmpDir, "other_unrelated_download"),
		"library_path":    ruleLib,
		"library_storage": "local",
		"overwrite_mode":  "never",
		"transfer_type":   "copy",
	}}); err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(dlDir, "Interstellar.2014.1080p.mkv")
	batch3BWriteFile(t, src, []byte("new-version-content"))

	// 1) 自定义 dest_root 未命中 ruleLib -> 不应借用 never，正常覆盖同名文件
	customTarget := filepath.Join(customDest, "Movie.mkv")
	batch3BWriteFile(t, customTarget, []byte("pre-existing-content"))

	code, resp, raw := env.postManual(t, map[string]any{
		"path":          src,
		"dest_root":     customDest,
		"target_path":   "Movie.mkv",
		"transfer_type": "copy",
		"scrape":        false,
	})
	if code != http.StatusOK || !resp.Success {
		t.Fatalf("自定义目录手动整理失败: code=%d body=%s", code, string(raw))
	}
	gotCustom, err := os.ReadFile(customTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotCustom) != "new-version-content" {
		t.Fatalf("自定义目录不应借用无关规则 overwrite_mode=never，期望覆盖写入 new-version-content，实际=%q", string(gotCustom))
	}

	// 2) 对照校验：目标目录精确命中 ruleLib 时，仍应遵守该规则的 overwrite_mode=never
	ruleTarget := filepath.Join(ruleLib, "Movie.mkv")
	batch3BWriteFile(t, ruleTarget, []byte("rule-protected-content"))
	code2, resp2, raw2 := env.postManual(t, map[string]any{
		"path":          src,
		"dest_root":     ruleLib,
		"target_path":   "Movie.mkv",
		"transfer_type": "copy",
		"scrape":        false,
	})
	if code2 != http.StatusOK || !resp2.Success {
		t.Fatalf("命中规则目录整理失败: code=%d body=%s", code2, string(raw2))
	}
	gotRule, err := os.ReadFile(ruleTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotRule) != "rule-protected-content" {
		t.Fatalf("精确命中 ruleLib 时应尊重规则 overwrite_mode=never，实际=%q", string(gotRule))
	}

	// 3) 非法 overwrite_mode 应返回 400
	badCode, _, _ := env.postManual(t, map[string]any{
		"path":           src,
		"dest_root":      customDest,
		"overwrite_mode": "invalid_mode",
	})
	if badCode != http.StatusBadRequest {
		t.Fatalf("非法 overwrite_mode 应返回 400，实际=%d", badCode)
	}
}

// H20-R04-16: GET /api/v1/transfer/name 收口至 RequireAdmin，消除普通用户本地目录与 ConfigDir Stat Oracle。
func TestBatch3B_H20R0416_TransferNameRequiresAdminNoStatOracle(t *testing.T) {
	env := newBatch3BEnv(t, nil, nil)

	probeBase := t.TempDir()
	existingDir := filepath.Join(probeBase, "Existing.Movie.Dir.2025")
	missingDir := filepath.Join(probeBase, "Missing.Movie.Dir.2025")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherBase := t.TempDir()

	// 普通用户所有探测均统一返回 403，无任何状态码或 body 差异
	probes := []string{
		"/api/v1/transfer/name?path=" + url.QueryEscape(existingDir),
		"/api/v1/transfer/name?path=" + url.QueryEscape(missingDir),
		"/api/v1/transfer/name?filename=Fight.Club.1999.mkv&dest_root=" + url.QueryEscape(filepath.Dir(env.cfgDir)),
		"/api/v1/transfer/name?filename=Fight.Club.1999.mkv&dest_root=" + url.QueryEscape(otherBase),
	}
	var firstBody string
	for i, u := range probes {
		res, body := doAuthedJSON(t, http.MethodGet, env.ts.URL+u, env.userTok, nil)
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("普通用户访问 %s 应返回 403，实际=%d body=%s", u, res.StatusCode, string(body))
		}
		if i == 0 {
			firstBody = string(body)
		} else if string(body) != firstBody {
			t.Fatalf("普通用户探测响应应完全一致以杜绝 Oracle: first=%s cur=%s", firstBody, string(body))
		}
	}

	// 管理员正常访问合法预览返回 200
	adminRes, adminBody := doAuthedJSON(t, http.MethodGet,
		env.ts.URL+"/api/v1/transfer/name?filename=Fight.Club.1999.1080p.mkv&dest_root="+url.QueryEscape(otherBase),
		env.adminTok, nil)
	if adminRes.StatusCode != http.StatusOK {
		t.Fatalf("管理员访问 transfer/name 应返回 200，实际=%d body=%s", adminRes.StatusCode, string(adminBody))
	}
}

// H20-R20-05: 手动整理非 TMDB 数据源（豆瓣/Bangumi/AniList）经 media_source + media_id 精准绑定元数据。
func TestBatch3B_H20R2005_ManualNonTMDBMediaSourceBinding(t *testing.T) {
	var doubanHits, bangumiHits, anilistHits atomic.Int32

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doubanHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"36210581","title":"豆瓣指定电影","original_title":"Douban Bound Film","year":"2023","subtype":"movie"}`))
	}))
	defer doubanSrv.Close()

	bangumiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bangumiHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/episodes") {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":400602,"type":2,"name":"Bangumi Original","name_cn":"番组指定动画","date":"2023-09-29","eps":28}`))
	}))
	defer bangumiSrv.Close()

	anilistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anilistHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Media":{"id":154587,"format":"TV","title":{"native":"アニリスト指定作","english":"AniList Bound Anime","romaji":"AniList Bound"},"startDate":{"year":2024,"month":4,"day":1},"episodes":12}}}`))
	}))
	defer anilistSrv.Close()

	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		Douban:  metadata.NewDoubanClient(metadata.DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL}),
		Bangumi: metadata.NewBangumiClient(metadata.BangumiConfig{BaseURL: bangumiSrv.URL}),
		AniList: metadata.NewAniListClient(metadata.AniListConfig{Endpoint: anilistSrv.URL}),
	})

	// 默认识别网关返回空，确保任何回退文件名自动识别都会失败，唯有显式绑定生效才会成功重命名
	env := newBatch3BEnv(t, &guardStubMetaGateway{media: nil, err: nil}, agg)

	dlDir := filepath.Join(env.tmpDir, "downloads")
	destDir := filepath.Join(env.tmpDir, "library", "non_tmdb")
	movieSrc := filepath.Join(dlDir, "Unrecognized.Release.1080p.mkv")
	tvSrc := filepath.Join(dlDir, "Random.Anime.S01E03.1080p.mkv")
	batch3BWriteFile(t, movieSrc, []byte("douban-video"))
	batch3BWriteFile(t, tvSrc, []byte("anime-video"))

	// 1) 豆瓣绑定（与 ReorganizeDialog payload 完全一致：media_source=douban, media_id=36210581, tmdbid=0）
	code1, resp1, raw1 := env.postManual(t, map[string]any{
		"src":           movieSrc,
		"src_storage":   "local",
		"dest_root":     destDir,
		"transfer_type": "copy",
		"media_source":  "douban",
		"media_id":      "36210581",
		"tmdbid":        0,
		"type_name":     "电影",
		"scrape":        false,
		"dry_run":       false,
	})
	if code1 != http.StatusOK || !resp1.Success {
		t.Fatalf("豆瓣绑定手动整理失败: code=%d body=%s", code1, string(raw1))
	}
	if doubanHits.Load() == 0 || !strings.Contains(string(raw1), "豆瓣指定电影 (2023)") {
		t.Fatalf("未命中豆瓣元数据或重命名结果不符: hits=%d body=%s", doubanHits.Load(), string(raw1))
	}

	// 2) Bangumi 绑定（dry_run 预览 + 实盘）
	code2, resp2, raw2 := env.postManual(t, map[string]any{
		"src":           tvSrc,
		"src_storage":   "local",
		"dest_root":     destDir,
		"transfer_type": "copy",
		"media_source":  "bangumi",
		"media_id":      "400602",
		"type_name":     "电视剧",
		"scrape":        false,
		"dry_run":       false,
	})
	if code2 != http.StatusOK || !resp2.Success {
		t.Fatalf("Bangumi 绑定手动整理失败: code=%d body=%s", code2, string(raw2))
	}
	if bangumiHits.Load() == 0 || !strings.Contains(string(raw2), "番组指定动画 (2023)") {
		t.Fatalf("未命中 Bangumi 元数据或重命名结果不符: hits=%d body=%s", bangumiHits.Load(), string(raw2))
	}

	// 3) AniList 绑定（含 transfer/name 实时预览 + 实盘）
	q := url.Values{
		"path":         {tvSrc},
		"media_source": {"anilist"},
		"media_id":     {"154587"},
		"filetype":     {"电视剧"},
		"dest_root":    {destDir},
	}
	prevRes, prevRaw := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/transfer/name?"+q.Encode(), env.adminTok, nil)
	if prevRes.StatusCode != http.StatusOK || !strings.Contains(string(prevRaw), "アニリスト指定作") {
		t.Fatalf("transfer/name 未命中 AniList 绑定: code=%d body=%s", prevRes.StatusCode, string(prevRaw))
	}
	code3, resp3, raw3 := env.postManual(t, map[string]any{
		"src":           tvSrc,
		"src_storage":   "local",
		"dest_root":     destDir,
		"transfer_type": "copy",
		"media_source":  "anilist",
		"media_id":      "154587",
		"type_name":     "电视剧",
		"scrape":        false,
		"dry_run":       false,
	})
	if code3 != http.StatusOK || !resp3.Success {
		t.Fatalf("AniList 绑定手动整理失败: code=%d body=%s", code3, string(raw3))
	}
	if anilistHits.Load() == 0 || !strings.Contains(string(raw3), "アニリスト指定作") {
		t.Fatalf("未命中 AniList 元数据或重命名结果不符: hits=%d body=%s", anilistHits.Load(), string(raw3))
	}

	// 4) 非法数据源与非法数字 ID 返回 400
	badSrcCode, _, _ := env.postManual(t, map[string]any{
		"src":          movieSrc,
		"media_source": "unknown_source",
		"media_id":     "123",
		"dry_run":      true,
	})
	if badSrcCode != http.StatusBadRequest {
		t.Fatalf("未知 media_source 应返回 400，实际=%d", badSrcCode)
	}
	badBgmCode, _, _ := env.postManual(t, map[string]any{
		"src":          movieSrc,
		"media_source": "bangumi",
		"media_id":     "not-a-number",
		"dry_run":      true,
	})
	if badBgmCode != http.StatusBadRequest {
		t.Fatalf("非法 Bangumi ID 应返回 400，实际=%d", badBgmCode)
	}
}

// H20-R20-07: from_history=true 时按源路径查最近整理历史补全媒体标识/季集，无历史时平滑回退常规识别。
func TestBatch3B_H20R2007_ManualFromHistoryReadsLatestHistoryAndFallsBack(t *testing.T) {
	ctx := context.Background()
	gw := &guardStubMetaGateway{media: &domain.MediaInfo{
		Title: "Fallback Regular Movie", Year: "2022", Type: domain.MediaTypeMovie, TMDBID: 600100,
	}}
	env := newBatch3BEnv(t, gw, nil)

	dlDir := filepath.Join(env.tmpDir, "downloads")
	destDir := filepath.Join(env.tmpDir, "library", "from_history")
	histSrc := filepath.Join(dlDir, "Cryptic.File.Without.Clear.Name.mkv")
	freshSrc := filepath.Join(dlDir, "Fresh.NoHistory.2022.1080p.mkv")
	batch3BWriteFile(t, histSrc, []byte("history-video"))
	batch3BWriteFile(t, freshSrc, []byte("fresh-video"))

	// 写入一条历史记录，将 histSrc 关联为剧集 History Restored Show (2024) TMDB=778899 S03 E05
	histStore := chain.NewDBTransferHistoryStore(env.database)
	if _, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         histSrc,
		SrcStorage:  "local",
		Dest:        filepath.Join(destDir, "old.mkv"),
		DestStorage: "local",
		Mode:        "copy",
		Type:        domain.MediaTypeTV,
		Title:       "History Restored Show",
		Year:        "2024",
		TMDBID:      778899,
		Seasons:     "S03",
		Episodes:    "E05",
		Status:      true,
		Date:        "2026-12-20 12:00:00",
	}); err != nil {
		t.Fatalf("写入种子历史失败: %v", err)
	}

	// 1) GET /api/v1/transfer/name?from_history=true 应补全历史片名与 S03E05
	q := url.Values{
		"path":         {histSrc},
		"src_storage":  {"local"},
		"dest_root":    {destDir},
		"from_history": {"true"},
	}
	nameRes, nameRaw := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/transfer/name?"+q.Encode(), env.adminTok, nil)
	if nameRes.StatusCode != http.StatusOK {
		t.Fatalf("from_history transfer/name 失败: code=%d body=%s", nameRes.StatusCode, string(nameRaw))
	}
	if !strings.Contains(string(nameRaw), "History Restored Show (2024)") || !strings.Contains(string(nameRaw), "S03E05") {
		t.Fatalf("from_history 预览未从历史补全媒体标识与季集: %s", string(nameRaw))
	}

	// 2) POST /api/v1/transfer/manual (dry_run + 实盘) 应补全历史片名与 S03E05 并成功落盘
	_, respDry, rawDry := env.postManual(t, map[string]any{
		"src":          histSrc,
		"src_storage":  "local",
		"dest_root":    destDir,
		"from_history": true,
		"dry_run":      true,
	})
	if !respDry.Success || !strings.Contains(string(rawDry), "History Restored Show (2024)") || !strings.Contains(string(rawDry), "S03E05") {
		t.Fatalf("from_history dry_run 未补全历史片名与季集: %s", string(rawDry))
	}

	codeRun, respRun, rawRun := env.postManual(t, map[string]any{
		"src":           histSrc,
		"src_storage":   "local",
		"dest_root":     destDir,
		"transfer_type": "copy",
		"from_history":  true,
		"scrape":        false,
		"dry_run":       false,
	})
	if codeRun != http.StatusOK || !respRun.Success {
		t.Fatalf("from_history 实盘整理失败: code=%d body=%s", codeRun, string(rawRun))
	}
	if !strings.Contains(string(rawRun), "History Restored Show (2024)") || !strings.Contains(string(rawRun), "S03E05") {
		t.Fatalf("from_history 实盘整理未按历史补全重命名: %s", string(rawRun))
	}

	// 3) 显式指定外部 ID 时优先使用显式 ID，不被历史记录覆盖
	_, respExplicit, rawExplicit := env.postManual(t, map[string]any{
		"src":          histSrc,
		"src_storage":  "local",
		"dest_root":    destDir,
		"from_history": true,
		"tmdbid":       550,
		"type_name":    "电影",
		"dry_run":      true,
	})
	if !respExplicit.Success {
		t.Fatalf("from_history + 显式 tmdbid dry_run 失败: %s", string(rawExplicit))
	}
	if strings.Contains(string(rawExplicit), "History Restored Show") {
		t.Fatalf("显式指定外部 ID 时不应被历史记录标题覆盖: %s", string(rawExplicit))
	}

	// 4) 无历史记录的文件开启 from_history=true -> 平滑回退常规识别
	codeFb, respFb, rawFb := env.postManual(t, map[string]any{
		"src":           freshSrc,
		"src_storage":   "local",
		"dest_root":     destDir,
		"transfer_type": "copy",
		"from_history":  true,
		"scrape":        false,
		"dry_run":       false,
	})
	if codeFb != http.StatusOK || !respFb.Success {
		t.Fatalf("无历史时 from_history 应平滑回退常规识别: code=%d body=%s", codeFb, string(rawFb))
	}
	if !strings.Contains(string(rawFb), "Fallback Regular Movie (2022)") {
		t.Fatalf("无历史回退常规识别输出不符: %s", string(rawFb))
	}
}
