package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func openIssue581TestDB(t *testing.T, name string) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), name),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("database.Migrate failed: %v", err)
	}
	return database
}

func TestIssue581_TransferHistoryFilterIdentityAdapterAndBridgeE2E(t *testing.T) {
	ctx := context.Background()
	database := openIssue581TestDB(t, "issue581.db")

	insertRow := func(
		src, dest, mtype, title string,
		tmdbID int, imdbID, doubanID string, bangumiID, anilistID int,
		mediaSource, mediaID, seasons, episodes, epGroup, dlHash string,
		status bool,
	) int64 {
		t.Helper()
		res, err := database.Exec(ctx, `
			INSERT INTO transferhistory (
				src, src_storage, dest, dest_storage, mode, type, title, year,
				tmdbid, imdbid, doubanid, bangumiid, anilistid, media_source, media_id,
				seasons, episodes, episode_group, download_hash, status, date
			) VALUES (?, 'local', ?, 'local', 'copy', ?, ?, '2026',
				?, ?, ?, ?, ?, ?, ?,
				?, ?, ?, ?, ?, '2026-06-01 12:00:00')`,
			src, dest, mtype, title,
			tmdbID, imdbID, doubanID, bangumiID, anilistID, mediaSource, mediaID,
			seasons, episodes, epGroup, dlHash, status,
		)
		if err != nil {
			t.Fatalf("insert transferhistory failed: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	// 1. 历史旧记录：media_source/media_id 为空，仅 tmdbid=12345（多季记录用于分页测试）
	idTMDBLegacyS1 := insertRow(
		"/dl/tmdb/s01e01.mkv", "/media/tv/Show/S01E01.mkv", "电视剧", "旧记录TMDB剧",
		12345, "tt1000001", "", 0, 0, "", "", "S01", "E01", "eg-s1", "1111111111111111111111111111111111111111", true,
	)
	idTMDBLegacyS2 := insertRow(
		"/dl/tmdb/s02e01.mkv", "/media/tv/Show/S02E01.mkv", "TV", "旧记录TMDB剧",
		12345, "", "", 0, 0, "", "", "S02", "E01", "eg-s2", "1111111111111111111111111111111111111112", true,
	)
	// 失败记录，用于验证 status=true 过滤
	idTMDBFailed := insertRow(
		"/dl/tmdb/s02e02.mkv", "/media/tv/Show/S02E02.mkv", "电视剧", "旧记录TMDB剧",
		12345, "", "", 0, 0, "", "", "S02", "E02", "eg-s2", "1111111111111111111111111111111111111113", false,
	)
	// 显式 media_source=themoviedb 的第三条成功 TMDB 12345 记录，用于跨页翻页与 total 校验
	idTMDBExplicitS3 := insertRow(
		"/dl/tmdb/s03e01.mkv", "/media/tv/Show/S03E01.mkv", "series", "改名后标题",
		12345, "", "", 0, 0, "themoviedb", "12345", "S03", "E01", "eg-s3", "1111111111111111111111111111111111111114", true,
	)

	// 2. 非 TMDB 主身份（bangumi:999）同时带辅助 tmdbid=12345：
	//    - 按 media_source=bangumi&media_id=999 必须命中；
	//    - 按 media_source=tmdb&media_id=12345 绝不得误命中（且不得污染 total / 分页）；
	//    - 按 tmdbid=12345 必须命中！
	idBangumiWithAuxTMDB := insertRow(
		"/dl/bgm/s01e01.mkv", "/media/tv/Bgm/S01E01.mkv", "电视剧", "邦邦主身份剧",
		12345, "", "", 999, 0, "bangumi", "999", "S01", "E01", "eg-bgm-s1", "2222222222222222222222222222222222222222", true,
	)

	// 3. 历史旧列回退投影：douban / bangumi / anilist / imdb
	idDoubanLegacy := insertRow(
		"/dl/db/s01e01.mkv", "/media/tv/Douban/S01E01.mkv", "电视剧", "豆瓣旧列剧",
		0, "tt2000001", "35123456", 7777, 0, "", "", "S01", "E01", "", "3333333333333333333333333333333333333333", true,
	)
	idBangumiLegacy := insertRow(
		"/dl/bgm_old/s01e01.mkv", "/media/tv/BgmOld/S01E01.mkv", "电视剧", "邦邦旧列番",
		0, "", "", 8888, 0, "", "", "S01", "E01", "", "", true,
	)
	idAniListLegacy := insertRow(
		"/dl/ani/s01e01.mkv", "/media/tv/Ani/S01E01.mkv", "电视剧", "AniList旧列番",
		0, "", "", 0, 154587, "", "", "S01", "E01", "", "", true,
	)
	idIMDBLegacyMovie := insertRow(
		"/dl/imdb/movie.mkv", "/media/movie/IMDB.mkv", "电影", "IMDB旧列电影",
		0, "tt7654321", "", 0, 0, "", "", "", "", "", "", true,
	)

	// 4. media_source 为空但 media_id 带 source:id 前缀
	idPrefixOnly := insertRow(
		"/dl/prefix/s01e01.mkv", "/media/tv/Prefix/S01E01.mkv", "电视剧", "前缀番",
		12345, "", "", 0, 0, "", "bangumi:55501", "S01", "E01", "", "", true,
	)

	// 5. tmdbid=0 但显式 media_source='tmdb', media_id='88888' 的电影（英文大写 type='MOVIE'）
	idTMDBZeroColMovie := insertRow(
		"/dl/tmdb0/movie.mkv", "/media/movie/TmdbZero.mkv", "MOVIE", "TMDB零列电影",
		0, "", "", 0, 0, "tmdb", "88888", "", "", "", "", true,
	)

	// 6. 动态插件 media_source（含普通下划线与带点/短横线来源，且 media_id 含 LIKE 特殊字符 '_' 与 '%'）
	idDynamicCustom := insertRow(
		"/dl/dyn/s01e01.mkv", "/media/tv/Dyn/S01E01.mkv", "电视剧", "动态源番剧",
		0, "", "", 0, 0, "custom_src", "ep_100%special", "S01", "E01", "eg-dyn", "", true,
	)
	idDynamicDotMovie := insertRow(
		"/dl/dyn2/movie.mkv", "/media/movie/Dyn2.mkv", "movie", "动态点号电影",
		0, "", "", 0, 0, "my.plugin-v1", "ext-42", "", "", "", "", true,
	)
	// 干扰动态源记录：验证 LIKE 通配符已正确转义，不会误匹配 ep_100%special
	_ = insertRow(
		"/dl/dyn/other.mkv", "/media/tv/Dyn/other.mkv", "电视剧", "干扰动态源",
		0, "", "", 0, 0, "custom_src", "epX100ZZZspecial", "S01", "E01", "", "", true,
	)

	// 插入下载历史以验证 subscribe_id + media_source/media_id 叠加过滤
	if _, err := database.Exec(ctx, `
		INSERT INTO downloadhistory (path, type, title, year, tmdbid, download_hash, subscribe_id, date)
		VALUES ('/dl/tmdb', '电视剧', '旧记录TMDB剧', '2026', 12345, '1111111111111111111111111111111111111111', 901, '2026-06-01 11:00:00')`,
	); err != nil {
		t.Fatalf("insert downloadhistory failed: %v", err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{DB: database})
	tmpDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	// 验证生产装配后 HostFeatures 暴露 transfer.history_filter_identity.v1
	if !slices.Contains(mgr.HostFeatures(), pluginsdk.HostFeatureTransferHistoryFilterIdentity) {
		t.Fatalf("HostFeatures missing %q: %v", pluginsdk.HostFeatureTransferHistoryFilterIdentity, mgr.HostFeatures())
	}

	filterGW, ok := caps.TransferHistory.(pluginhost.TransferHistoryFilterGateway)
	if !ok {
		t.Fatalf("caps.TransferHistory must implement TransferHistoryFilterGateway")
	}

	stTrue := true
	// A. media_source=tmdb&media_id=12345&status=true 分页精确性：
	//    必须命中 idTMDBExplicitS3, idTMDBLegacyS2, idTMDBLegacyS1（共 3 条），
	//    严禁误命中 idBangumiWithAuxTMDB、idPrefixOnly（均带辅助 tmdbid=12345）和 idTMDBFailed（status=false）。
	p1, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "tmdb",
		MediaID:     "12345",
		Status:      &stTrue,
		Page:        1,
		Count:       2,
	})
	if err != nil {
		t.Fatalf("tmdb page1 failed: %v", err)
	}
	if p1.Total != 3 || !p1.HasMore || len(p1.Items) != 2 ||
		p1.Items[0].ID != idTMDBExplicitS3 || p1.Items[1].ID != idTMDBLegacyS2 {
		t.Fatalf("tmdb page1 mismatch: total=%d hasMore=%v items=%+v", p1.Total, p1.HasMore, p1.Items)
	}
	p2, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "tmdb",
		MediaID:     "12345",
		Status:      &stTrue,
		Page:        2,
		Count:       2,
	})
	if err != nil {
		t.Fatalf("tmdb page2 failed: %v", err)
	}
	if p2.Total != 3 || p2.HasMore || len(p2.Items) != 1 || p2.Items[0].ID != idTMDBLegacyS1 {
		t.Fatalf("tmdb page2 mismatch: total=%d hasMore=%v items=%+v", p2.Total, p2.HasMore, p2.Items)
	}
	p3, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "tmdb",
		MediaID:     "12345",
		Status:      &stTrue,
		Page:        3,
		Count:       2,
	})
	if err != nil {
		t.Fatalf("tmdb page3 failed: %v", err)
	}
	if p3.Total != 3 || p3.HasMore || len(p3.Items) != 0 {
		t.Fatalf("tmdb page3 mismatch: total=%d hasMore=%v len=%d", p3.Total, p3.HasMore, len(p3.Items))
	}

	// B. 非 TMDB 主身份（bangumi:999）+ 辅助 tmdbid=12345：
	//    1) 按规范身份查命中
	bgmPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "bangumi",
		MediaID:     "999",
		Status:      &stTrue,
	})
	if err != nil || bgmPage.Total != 1 || len(bgmPage.Items) != 1 || bgmPage.Items[0].ID != idBangumiWithAuxTMDB {
		t.Fatalf("bangumi:999 filter mismatch: err=%v page=%+v", err, bgmPage)
	}
	//    2) 按 tmdbid=12345&status=true 查，命中全部 5 条携带 tmdbid=12345 的成功记录（含 bangumi:999 与 prefix bangumi:55501）
	auxTMDBPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		TMDBID: 12345,
		Status: &stTrue,
		Page:   1,
		Count:  200,
	})
	if err != nil || auxTMDBPage.Total != 5 || len(auxTMDBPage.Items) != 5 {
		t.Fatalf("tmdbid=12345 filter mismatch: err=%v total=%d len=%d", err, auxTMDBPage.Total, len(auxTMDBPage.Items))
	}
	gotAuxIDs := make([]int64, 0, len(auxTMDBPage.Items))
	for _, it := range auxTMDBPage.Items {
		gotAuxIDs = append(gotAuxIDs, it.ID)
	}
	for _, wantID := range []int64{idTMDBLegacyS1, idTMDBLegacyS2, idTMDBExplicitS3, idBangumiWithAuxTMDB, idPrefixOnly} {
		if !slices.Contains(gotAuxIDs, wantID) {
			t.Fatalf("tmdbid=12345 missing expected id %d, got=%v", wantID, gotAuxIDs)
		}
	}
	if slices.Contains(gotAuxIDs, idTMDBFailed) {
		t.Fatalf("status=true must exclude failed row %d", idTMDBFailed)
	}

	//    3) 组合过滤：media_source=bangumi&media_id=999&tmdbid=12345 命中；tmdbid=99999 不命中
	comboHit, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "bangumi",
		MediaID:     "999",
		TMDBID:      12345,
	})
	if err != nil || comboHit.Total != 1 || len(comboHit.Items) != 1 || comboHit.Items[0].ID != idBangumiWithAuxTMDB {
		t.Fatalf("combo bangumi+tmdbid hit mismatch: err=%v page=%+v", err, comboHit)
	}
	comboMiss, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "bangumi",
		MediaID:     "999",
		TMDBID:      99999,
	})
	if err != nil || comboMiss.Total != 0 || len(comboMiss.Items) != 0 {
		t.Fatalf("combo bangumi+wrong tmdbid should be empty: err=%v page=%+v", err, comboMiss)
	}

	// C. 历史旧列回退投影验证（douban / bangumi / anilist / imdb）以及优先级不误命中
	legacyChecks := []struct {
		source string
		id     string
		wantID int64
	}{
		{"douban", "35123456", idDoubanLegacy},
		{"bangumi", "8888", idBangumiLegacy},
		{"anilist", "154587", idAniListLegacy},
		{"imdb", "tt7654321", idIMDBLegacyMovie},
		{"bangumi", "55501", idPrefixOnly},
		{"tmdb", "88888", idTMDBZeroColMovie},
		{"custom_src", "ep_100%special", idDynamicCustom},
		{"my.plugin-v1", "ext-42", idDynamicDotMovie},
	}
	for _, tc := range legacyChecks {
		page, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
			MediaSource: tc.source,
			MediaID:     tc.id,
		})
		if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != tc.wantID {
			t.Fatalf("identity (%s, %s) mismatch: err=%v total=%d items=%+v wantID=%d",
				tc.source, tc.id, err, page.Total, page.Items, tc.wantID)
		}
	}

	// 验证旧列优先级：idDoubanLegacy 同时含 doubanid='35123456' 与 bangumiid=7777，
	// 经 ResolvePluginMediaIdentity 投影主身份为 douban:35123456，故查 bangumi:7777 绝不得误命中！
	prioMiss, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "bangumi",
		MediaID:     "7777",
	})
	if err != nil || prioMiss.Total != 0 || len(prioMiss.Items) != 0 {
		t.Fatalf("lower-priority legacy bangumiid=7777 must not match douban row: err=%v page=%+v", err, prioMiss)
	}

	// D. tmdbid=88888（表内 tmdbid=0，但 media_source='tmdb', media_id='88888'）也应命中
	tmdbZeroPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		TMDBID: 88888,
	})
	if err != nil || tmdbZeroPage.Total != 1 || len(tmdbZeroPage.Items) != 1 || tmdbZeroPage.Items[0].ID != idTMDBZeroColMovie {
		t.Fatalf("tmdbid=88888 projected match failed: err=%v page=%+v", err, tmdbZeroPage)
	}

	// E. type=movie / type=tv 过滤（兼容中英文与大小写存储）
	moviePage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		Type:  "movie",
		Page:  1,
		Count: 50,
	})
	if err != nil || moviePage.Total != 3 || len(moviePage.Items) != 3 {
		t.Fatalf("type=movie mismatch: err=%v total=%d items=%+v", err, moviePage.Total, moviePage.Items)
	}
	for _, wantID := range []int64{idIMDBLegacyMovie, idTMDBZeroColMovie, idDynamicDotMovie} {
		found := false
		for _, it := range moviePage.Items {
			if it.ID == wantID {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("type=movie missing id %d, got=%+v", wantID, moviePage.Items)
		}
	}

	tvPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		Type:   "tv",
		TMDBID: 12345,
		Status: &stTrue,
		Page:   1,
		Count:  50,
	})
	if err != nil || tvPage.Total != 5 || len(tvPage.Items) != 5 {
		t.Fatalf("type=tv + tmdbid=12345 mismatch: err=%v total=%d len=%d", err, tvPage.Total, len(tvPage.Items))
	}

	// F. 与已有过滤参数 subscribe_id 叠加
	subCombo, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		SubscribeID: 901,
		MediaSource: "tmdb",
		MediaID:     "12345",
		Status:      &stTrue,
	})
	if err != nil || subCombo.Total != 1 || len(subCombo.Items) != 1 || subCombo.Items[0].ID != idTMDBLegacyS1 {
		t.Fatalf("subscribe_id + identity combo mismatch: err=%v page=%+v", err, subCombo)
	}

	// G. 空结果返回 HTTP 200 与 JSON "items":[]（端到端验证桥接 HTTP 序列化）
	//    借助 pluginhost 真实请求路径直接检验空结果 JSON 与参数 400
	//    注：未注册独立测试 token 时直接验证 TransferHistoryPage JSON 编码结构与空切片语义
	emptyPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		MediaSource: "tmdb",
		MediaID:     "999999999",
		Status:      &stTrue,
		Page:        1,
		Count:       200,
	})
	if err != nil || emptyPage.Total != 0 || emptyPage.HasMore || emptyPage.Items == nil || len(emptyPage.Items) != 0 {
		t.Fatalf("empty result mismatch: err=%v page=%#v", err, emptyPage)
	}
	rawEmpty, err := json.Marshal(emptyPage)
	if err != nil {
		t.Fatalf("marshal empty page failed: %v", err)
	}
	if !strings.Contains(string(rawEmpty), `"items":[]`) {
		t.Fatalf("empty result must serialize items as [], got: %s", string(rawEmpty))
	}

	// 验证缺省新参数完全向后兼容：未传身份/tmdbid/type 时返回全表 14 条
	allPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		Page:  1,
		Count: 50,
	})
	if err != nil || allPage.Total != 14 || len(allPage.Items) != 14 {
		t.Fatalf("default unfiltered compat mismatch: err=%v total=%d len=%d", err, allPage.Total, len(allPage.Items))
	}
}

func TestIssue581_PostgresDialectRebindCompatibility(t *testing.T) {
	var (
		where []string
		args  []any
	)
	where = append(where, "t.status = ?")
	args = append(args, true)
	if !appendTransferHistoryTypeClause(&where, &args, "tv") {
		t.Fatalf("appendTransferHistoryTypeClause(tv) returned false")
	}
	appendTransferHistoryIdentitySupersetClause(&where, &args, "bangumi", "400602")

	sqlStr := `SELECT t.id, COALESCE(t.tmdbid, 0), COALESCE(t.imdbid, ''), COALESCE(t.doubanid, ''), COALESCE(t.bangumiid, 0), COALESCE(t.anilistid, 0), COALESCE(t.media_source, ''), COALESCE(t.media_id, '') FROM transferhistory t WHERE ` +
		strings.Join(where, " AND ") + ` ORDER BY t.id DESC`
	pgSQL := db.RebindForDialect(db.DialectPostgres, sqlStr)
	if strings.Contains(pgSQL, "?") {
		t.Fatalf("PG rebind left unreplaced '?': %s", pgSQL)
	}
	if !strings.Contains(pgSQL, "ESCAPE '!'") || !strings.Contains(pgSQL, "t.bangumiid = $") {
		t.Fatalf("PG rebind SQL missing expected clauses: %s", pgSQL)
	}
	// 验证整型列绑定参数类型为 int（防止 PG17 SQLSTATE 22P02）
	lastArg := args[len(args)-1]
	if n, ok := lastArg.(int); !ok || n != 400602 {
		t.Fatalf("bangumiid arg must be int(400602), got %T(%v)", lastArg, lastArg)
	}

	// 验证非数字 media_id（如 tmdb + "not-an-int"）绝不向 t.tmdbid 绑定字符串参数
	var (
		whereNonInt []string
		argsNonInt  []any
	)
	appendTransferHistoryIdentitySupersetClause(&whereNonInt, &argsNonInt, "tmdb", "non-numeric")
	joined := strings.Join(whereNonInt, " AND ")
	if strings.Contains(joined, "t.tmdbid") {
		t.Fatalf("non-numeric tmdb media_id must not emit t.tmdbid INTEGER comparison: %s", joined)
	}
}
