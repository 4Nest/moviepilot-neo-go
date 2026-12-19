package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type libraryRecommendTestEnv struct {
	ctx     context.Context
	db      *db.DB
	srv     *Server
	handler http.Handler
	token   string
}

func newLibraryRecommendTestEnv(t *testing.T) *libraryRecommendTestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "library_recommend.db"),
		SecretKey:                        "lib_recommend_test_secret_key_001",
		ResourceSecretKey:                "lib_recommend_res_secret_key_001",
		APIToken:                         "lib_recommend_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "TestPass@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("new log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure default admin: %v", err)
	}

	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
		Auth:   authSvc,
	})
	handler := srv.Handler()

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "TestPass@2026!")
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRW := httptest.NewRecorder()
	handler.ServeHTTP(loginRW, loginReq)
	if loginRW.Code != http.StatusOK {
		t.Fatalf("login failed: code=%d body=%s", loginRW.Code, loginRW.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRW.Body.Bytes(), &loginResp); err != nil || loginResp.AccessToken == "" {
		t.Fatalf("parse login token failed: %v body=%s", err, loginRW.Body.String())
	}
	return &libraryRecommendTestEnv{
		ctx:     ctx,
		db:      database,
		srv:     srv,
		handler: handler,
		token:   loginResp.AccessToken,
	}
}

func (e *libraryRecommendTestEnv) doGET(target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	rw := httptest.NewRecorder()
	e.handler.ServeHTTP(rw, req)
	return rw
}

func TestRecommendLibrarySourcesWhitelistAndNoPathLeak(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	// 1. 未配置 Directories 时返回空数组
	emptyRec := env.doGET("/api/v1/recommend/library/sources")
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty sources status=%d body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptySources []LibraryRecommendSource
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptySources); err != nil {
		t.Fatalf("unmarshal empty sources: %v", err)
	}
	if len(emptySources) != 0 {
		t.Fatalf("expected 0 sources when Directories empty, got %d", len(emptySources))
	}

	// 2. 配置多种目录（含重复路径、停用目录、空 library_path、云盘存储）
	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "AnimeLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/AnimeLib",
			"media_type":      "电视剧",
		},
		{
			"name":            "MovieLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/MovieLib/",
			"media_type":      "电影",
		},
		{
			"name":            "AnimeLibDup",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/AnimeLib/", // 重复物理路径应去重
			"media_type":      "电视剧",
		},
		{
			"name":            "CloudDramaLib",
			"storage":         "u115",
			"library_storage": "", // 应继承 storage=u115
			"library_path":    "/cloud/DramaLib",
			"media_type":      "电视剧",
		},
		{
			"name":            "DisabledLib",
			"enabled":         false,
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/DisabledLib",
		},
		{
			"name":            "DownloadOnly",
			"storage":         "local",
			"download_path":   "/srv/downloads/temp",
			"library_path":    "",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	rec := env.doGET("/api/v1/recommend/library/sources")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawBody := rec.Body.String()
	// 严禁在响应中泄露底层物理路径
	for _, forbidden := range []string{"/srv/media", "/cloud/DramaLib", "library_path", "DisabledLib", "DownloadOnly"} {
		if strings.Contains(rawBody, forbidden) {
			t.Fatalf("sources response leaked forbidden substring %q: %s", forbidden, rawBody)
		}
	}

	var sources []LibraryRecommendSource
	if err := json.Unmarshal(rec.Body.Bytes(), &sources); err != nil {
		t.Fatalf("unmarshal sources: %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("expected 3 deduplicated active sources, got %d: %+v", len(sources), sources)
	}
	if sources[0].Name != "AnimeLib" || sources[0].Storage != "local" || sources[0].MediaType != "电视剧" {
		t.Fatalf("unexpected source[0]: %+v", sources[0])
	}
	if sources[1].Name != "MovieLib" || sources[1].Storage != "local" || sources[1].MediaType != "电影" {
		t.Fatalf("unexpected source[1]: %+v", sources[1])
	}
	if sources[2].Name != "CloudDramaLib" || sources[2].Storage != "u115" {
		t.Fatalf("unexpected source[2]: %+v", sources[2])
	}
	for _, src := range sources {
		if !strings.HasPrefix(src.ID, "lib-") {
			t.Fatalf("expected opaque safe source ID with lib- prefix, got %q", src.ID)
		}
	}
}

func TestRecommendLibraryAggregationDedupFilterOrderAndSecurity(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	// 配置含父子目录关系的白名单目录（验证最长前缀优先），以及云盘媒体库
	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "RootMediaLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media",
		},
		{
			"name":            "AnimeLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/AnimeLib",
			"media_type":      "电视剧",
		},
		{
			"name":            "MovieLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/MovieLib",
			"media_type":      "电影",
		},
		{
			"name":            "CloudDramaLib",
			"storage":         "u115",
			"library_storage": "u115",
			"library_path":    "/cloud/DramaLib",
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 插入 12 集同一番剧（应去重为 1 条并保留最新入库时间与海报）
	for ep := 1; ep <= 12; ep++ {
		img := ""
		if ep == 3 {
			img = "/anime_frieren_poster.jpg"
		}
		_, err := env.db.Exec(env.ctx, `
			INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, seasons, episodes, image, status, date)
			VALUES (?, 'local', ?, 'local', '电视剧', '星辰旅人', '2025', 200101, 'S01', ?, ?, ?, ?)
		`,
			fmt.Sprintf("/srv/dl/ep%02d.mkv", ep),
			fmt.Sprintf("/srv/media/AnimeLib/星辰旅人/S01E%02d.mkv", ep),
			fmt.Sprintf("E%02d", ep),
			img,
			true,
			fmt.Sprintf("2026-12-10 10:%02d:00", ep),
		)
		if err != nil {
			t.Fatalf("insert anime ep %d: %v", ep, err)
		}
	}

	// 插入无海报、无 TMDBID 的纯本地电影（缺海报绝不能被丢弃）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/indie.mkv', 'local', '/srv/media/MovieLib/独立短片 (2024)/indie.mkv', 'local', '电影', '独立短片', '2024', 0, '', ?, '2026-12-12 08:00:00')
	`, true); err != nil {
		t.Fatalf("insert no-poster movie: %v", err)
	}

	// 插入失败记录（status=false，必须忽略）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/fail.mkv', 'local', '/srv/media/MovieLib/失败影片/fail.mkv', 'local', '电影', '失败影片', '2024', 999999, '/fail.jpg', ?, '2026-12-18 09:00:00')
	`, false); err != nil {
		t.Fatalf("insert failed transfer: %v", err)
	}

	// 插入 115 云盘剧集记录（零扫盘兼容云盘存储）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/cloud/dl/drama.mkv', 'u115', '/cloud/DramaLib/山海行/S01E01.mkv', 'u115', '电视剧', '山海行', '2026', 300202, 'https://image.tmdb.org/t/p/w500/shanhai.jpg', ?, '2026-12-14 12:00:00')
	`, true); err != nil {
		t.Fatalf("insert cloud drama: %v", err)
	}

	// 插入不在任何白名单目录下的越界记录（应被过滤）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/secret.mkv', 'local', '/var/private/SecretFilm/a.mkv', 'local', '电影', '私密越界片', '2025', 888888, '/sec.jpg', ?, '2026-12-18 12:00:00')
	`, true); err != nil {
		t.Fatalf("insert outside transfer: %v", err)
	}

	// 插入 mediaserveritem：
	// 1) 同作品「星辰旅人」补充 mediaserver_item_id 与 HTML 简介（需经过清洗）
	// 2) 存量未走本机整理的电影「旧日重现」（通过路径归属 MovieLib）
	// 3) 存量仅按 library 名称归属的番剧「异界手札」（Docker 路径不同但 library == AnimeLib）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES
		('MockEmby', 'AnimeLib', 'ms-anime-1', '电视剧', '星辰旅人', 'Star Traveler', '2025', 200101, '/srv/media/AnimeLib/星辰旅人', '{"overview":"<p>穿越星海的<b>奇幻</b>旅程</p>","backdrop_path":"/star_bg.jpg","vote_average":8.7}', '2026-12-15 11:00:00'),
		('MockEmby', 'MovieLib', 'ms-movie-2', '电影', '旧日重现', 'Old Days', '2023', 400303, '/srv/media/MovieLib/旧日重现 (2023)', '{"poster_path":"/old_days.jpg"}', '2026-12-11 09:00:00'),
		('MockEmby', 'AnimeLib', 'ms-anime-3', '电视剧', '异界手札', 'Otherworld Notes', '2026', 500404, '/container_mount/anime/异界手札', '{}', '2026-12-13 15:00:00'),
		('MockEmby', 'UnlistedLib', 'ms-skip-4', '电影', '未授权库影片', '', '2024', 600505, '/other/unlisted/film', '{}', '2026-12-18 15:00:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	// Case 1: 全部库最近入库排序（验证联合聚合 + 12 集作品级去重 + HTML 清洗 + 缺海报保留 + 零物理路径泄露）
	allRec := env.doGET("/api/v1/recommend/library?order=recent&count=20")
	if allRec.Code != http.StatusOK {
		t.Fatalf("recommend library all status=%d body=%s", allRec.Code, allRec.Body.String())
	}
	allRaw := allRec.Body.String()
	for _, forbidden := range []string{"/srv/media", "/cloud/DramaLib", "/var/private", "/container_mount", "失败影片", "私密越界片", "未授权库影片"} {
		if strings.Contains(allRaw, forbidden) {
			t.Fatalf("recommend library response leaked or included forbidden data %q: %s", forbidden, allRaw)
		}
	}

	var allItems []LibraryRecommendItem
	if err := json.Unmarshal(allRec.Body.Bytes(), &allItems); err != nil {
		t.Fatalf("unmarshal all items: %v", err)
	}
	// 期望共 5 部去重后作品，按 added_at 降序：星辰旅人(12-15) > 山海行(12-14) > 异界手札(12-13) > 独立短片(12-12) > 旧日重现(12-11)
	wantTitles := []string{"星辰旅人", "山海行", "异界手札", "独立短片", "旧日重现"}
	if len(allItems) != len(wantTitles) {
		t.Fatalf("expected %d deduplicated items, got %d: %+v", len(wantTitles), len(allItems), allItems)
	}
	for i, want := range wantTitles {
		if allItems[i].Title != want {
			t.Fatalf("item[%d].Title=%q want %q (all=%+v)", i, allItems[i].Title, want, allItems)
		}
		if !allItems[i].FromLibrary {
			t.Fatalf("item[%d] missing from_library=true", i)
		}
	}

	// 验证作品级合并字段完整且 HTML 简介已清洗
	star := allItems[0]
	if star.TMDBID != 200101 || star.PosterPath != "/anime_frieren_poster.jpg" || star.BackdropPath != "/star_bg.jpg" ||
		star.MediaServerItemID != "ms-anime-1" || star.LibraryName != "AnimeLib" || star.LibraryStorage != "local" {
		t.Fatalf("merged anime item unexpected: %+v", star)
	}
	if strings.Contains(star.Overview, "<p>") || strings.Contains(star.Overview, "<b>") || !strings.Contains(star.Overview, "穿越星海的奇幻旅程") {
		t.Fatalf("overview not sanitized cleanly: %q", star.Overview)
	}

	// 验证缺海报且无 TMDBID 条目被完整保留
	indie := allItems[3]
	if indie.TMDBID != 0 || indie.PosterPath != "" || indie.LibraryName != "MovieLib" {
		t.Fatalf("no-poster indie movie unexpected: %+v", indie)
	}

	// Case 2: 按指定库名过滤 & 最长前缀隔离（查 RootMediaLib 不应串出 AnimeLib/MovieLib 的条目）
	rootRec := env.doGET("/api/v1/recommend/library?library=RootMediaLib")
	if rootRec.Code != http.StatusOK {
		t.Fatalf("RootMediaLib status=%d", rootRec.Code)
	}
	var rootItems []LibraryRecommendItem
	if err := json.Unmarshal(rootRec.Body.Bytes(), &rootItems); err != nil {
		t.Fatalf("unmarshal RootMediaLib: %v", err)
	}
	if len(rootItems) != 0 {
		t.Fatalf("longest-prefix isolation failed: RootMediaLib should have 0 items, got %+v", rootItems)
	}

	animeRec := env.doGET("/api/v1/recommend/library?library=AnimeLib&order=added")
	if animeRec.Code != http.StatusOK {
		t.Fatalf("AnimeLib status=%d", animeRec.Code)
	}
	var animeItems []LibraryRecommendItem
	if err := json.Unmarshal(animeRec.Body.Bytes(), &animeItems); err != nil {
		t.Fatalf("unmarshal AnimeLib: %v", err)
	}
	if len(animeItems) != 2 || animeItems[0].Title != "星辰旅人" || animeItems[1].Title != "异界手札" {
		t.Fatalf("AnimeLib items unexpected: %+v", animeItems)
	}

	// Case 3: 分页与多库逗号分隔筛选
	pageRec := env.doGET("/api/v1/recommend/library?library=AnimeLib,CloudDramaLib&order=recent&page=2&count=2")
	if pageRec.Code != http.StatusOK {
		t.Fatalf("paged multi-library status=%d", pageRec.Code)
	}
	var pageItems []LibraryRecommendItem
	if err := json.Unmarshal(pageRec.Body.Bytes(), &pageItems); err != nil {
		t.Fatalf("unmarshal paged items: %v", err)
	}
	if len(pageItems) != 1 || pageItems[0].Title != "异界手札" {
		t.Fatalf("paged page=2 count=2 unexpected: %+v", pageItems)
	}

	// Case 4: 随机漫游 order=random（不破坏原缓存池顺序）
	randRec := env.doGET("/api/v1/recommend/library?order=random&count=3")
	if randRec.Code != http.StatusOK {
		t.Fatalf("random status=%d body=%s", randRec.Code, randRec.Body.String())
	}
	var randItems []LibraryRecommendItem
	if err := json.Unmarshal(randRec.Body.Bytes(), &randItems); err != nil {
		t.Fatalf("unmarshal random items: %v", err)
	}
	if len(randItems) != 3 {
		t.Fatalf("expected 3 random items, got %d", len(randItems))
	}
	// 再次请求 order=recent 确认缓存未被 random 洗牌污染
	recentAgain := env.doGET("/api/v1/recommend/library?order=recent&count=5")
	var recentAgainItems []LibraryRecommendItem
	_ = json.Unmarshal(recentAgain.Body.Bytes(), &recentAgainItems)
	if len(recentAgainItems) != 5 || recentAgainItems[0].Title != "星辰旅人" || recentAgainItems[4].Title != "旧日重现" {
		t.Fatalf("random shuffle mutated cached pool order: %+v", recentAgainItems)
	}

	// Case 5: path 参数严格白名单放行与越权/穿越 400 硬拦截
	okPathRec := env.doGET("/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/MovieLib"))
	if okPathRec.Code != http.StatusOK {
		t.Fatalf("whitelisted path should succeed, got %d body=%s", okPathRec.Code, okPathRec.Body.String())
	}
	var moviePathItems []LibraryRecommendItem
	_ = json.Unmarshal(okPathRec.Body.Bytes(), &moviePathItems)
	if len(moviePathItems) != 2 {
		t.Fatalf("MovieLib path expected 2 items, got %+v", moviePathItems)
	}

	badRequests := []string{
		"/api/v1/recommend/library?path=" + url.QueryEscape("/etc/passwd"),
		"/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/AnimeLib/../etc/passwd"),
		"/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/AnimeLib/sub/.."),
		"/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/AnimeLib/Season1"),
		"/api/v1/recommend/library?path=" + url.QueryEscape("relative/AnimeLib"),
		"/api/v1/recommend/library?library=" + url.QueryEscape("../../etc/passwd"),
		"/api/v1/recommend/library?library=" + url.QueryEscape("/srv/media/AnimeLib"),
	}
	for _, target := range badRequests {
		badRec := env.doGET(target)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %s, got %d body=%s", target, badRec.Code, badRec.Body.String())
		}
	}
}

func TestRecommendLibraryCacheHitAndInvalidation(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)
	env.srv.libRecommendTTL = 2 * time.Minute

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "MovieLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/MovieLib",
			"media_type":      "电影",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/m1.mkv', 'local', '/srv/media/MovieLib/电影一/m1.mkv', 'local', '电影', '电影一', '2025', 1001, '/m1.jpg', ?, '2026-12-10 10:00:00')
	`, true); err != nil {
		t.Fatalf("insert movie 1: %v", err)
	}

	// 首次请求写入缓存
	rec1 := env.doGET("/api/v1/recommend/library?library=MovieLib")
	var items1 []LibraryRecommendItem
	if err := json.Unmarshal(rec1.Body.Bytes(), &items1); err != nil || len(items1) != 1 {
		t.Fatalf("first query expected 1 item, got %d err=%v", len(items1), err)
	}

	// 直接向 DB 插入第 2 部影片：TTL 内应命中缓存仍返回 1 条
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/m2.mkv', 'local', '/srv/media/MovieLib/电影二/m2.mkv', 'local', '电影', '电影二', '2026', 1002, '/m2.jpg', ?, '2026-12-16 10:00:00')
	`, true); err != nil {
		t.Fatalf("insert movie 2: %v", err)
	}

	rec2 := env.doGET("/api/v1/recommend/library?library=MovieLib")
	var items2 []LibraryRecommendItem
	_ = json.Unmarshal(rec2.Body.Bytes(), &items2)
	if len(items2) != 1 {
		t.Fatalf("expected cache hit returning 1 item within TTL, got %d", len(items2))
	}

	// 失效缓存后立即反映新增影片
	env.srv.invalidateLibraryRecommendCache()
	rec3 := env.doGET("/api/v1/recommend/library?library=MovieLib")
	var items3 []LibraryRecommendItem
	_ = json.Unmarshal(rec3.Body.Bytes(), &items3)
	if len(items3) != 2 || items3[0].Title != "电影二" {
		t.Fatalf("after cache invalidation expected 2 items with newest first, got %+v", items3)
	}
}
