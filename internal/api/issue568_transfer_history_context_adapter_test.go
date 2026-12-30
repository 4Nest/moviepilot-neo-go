package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func openIssue568TestDB(t *testing.T, name string) *db.DB {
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

func TestIssue568_TransferHistoryAdapterProjectsIdentityAndEpisodeGroup(t *testing.T) {
	ctx := context.Background()
	database := openIssue568TestDB(t, "issue568.db")

	// 1. 显式非 TMDB 主身份（bangumi）+ 辅助 tmdbid + 带空白 episode_group（通过 DBTransferHistoryStore 真实写入链路）
	histStore := chain.NewDBTransferHistoryStore(database)
	recBangumi := chain.BuildTransferHistoryRecord(chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      "/downloads/anime/s01e01.mkv",
		DestStorage:  "local",
		Mode:         chain.TransferModeLocalCopy,
		Season:       1,
		HasSeason:    true,
		Episodes:     []int{1},
		EpisodeGroup: "  5e9f63150020110018a0c7f2  ",
		DownloadHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Media: &domain.MediaInfo{
			Source:    "bangumi",
			Type:      domain.MediaTypeTV,
			Title:     "邦邦示例剧",
			Year:      "2026",
			TMDBID:    209867,
			BangumiID: 400602,
		},
	}, "/media/tv/Bangumi/S01E01.mkv", "local", true, "")
	id1, err := histStore.InsertTransferHistory(ctx, recBangumi)
	if err != nil {
		t.Fatalf("InsertTransferHistory(bangumi) failed: %v", err)
	}

	// 2. 显式 douban 主身份 + 辅助 tmdbid + 显式 episode_group（直接按表结构写入验证 PG/SQLite 兼容列）
	res2, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title, year,
			tmdbid, imdbid, doubanid, media_source, media_id, seasons, episodes, episode_group,
			download_hash, status, date
		) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', '豆瓣示例剧', '2025',
			157336, 'tt0816692', '35123456', 'douban', '35123456', 'S02', 'E03', ' grp-douban-s2 ',
			'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', ?, '2026-01-02 10:00:00')`,
		"/downloads/douban/s02e03.mkv", "/media/tv/Douban/S02E03.mkv", true,
	)
	if err != nil {
		t.Fatalf("insert douban row failed: %v", err)
	}
	id2, _ := res2.LastInsertId()

	// 3. 存量行：无 media_source/media_id，仅 tmdbid + imdbid（按优先级回退至 tmdb）
	res3, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title, year,
			tmdbid, imdbid, seasons, episodes, status, date
		) VALUES (?, 'local', ?, 'local', 'link', '电视剧', 'TMDB回退剧', '2024',
			1396, 'tt0903747', 'S01', 'E01', ?, '2026-01-02 10:01:00')`,
		"/downloads/tmdb/s01e01.mkv", "/media/tv/TMDB/S01E01.mkv", true,
	)
	if err != nil {
		t.Fatalf("insert tmdb fallback row failed: %v", err)
	}
	id3, _ := res3.LastInsertId()

	// 4. 存量行：无 media_source/media_id/tmdbid，仅 imdbid（回退至 imdb）
	res4, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title, year,
			imdbid, status, date
		) VALUES (?, 'local', ?, 'local', 'link', '电影', 'IMDB回退电影', '2023',
			'tt1234567', ?, '2026-01-02 10:02:00')`,
		"/downloads/imdb/movie.mkv", "/media/movie/IMDB.mkv", true,
	)
	if err != nil {
		t.Fatalf("insert imdb fallback row failed: %v", err)
	}
	id4, _ := res4.LastInsertId()

	// 5. 空身份 + 脏/纯空白/路径/凭据 episode_group（验证空字段 omitempty 与安全清洗）
	res5, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title,
			episode_group, status, date
		) VALUES (?, 'local', ?, 'local', 'copy', '电影', '无身份电影',
			'   ', ?, '2026-01-02 10:03:00')`,
		"/downloads/empty/movie.mkv", "/media/movie/Empty.mkv", true,
	)
	if err != nil {
		t.Fatalf("insert empty identity row failed: %v", err)
	}
	id5, _ := res5.LastInsertId()

	// 6. anilist 主身份 + 辅助 tmdbid（通过 MediaInfo.Extra["anilist_id"] 落库）
	recAniList := chain.BuildTransferHistoryRecord(chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      "/downloads/anilist/s01e02.mkv",
		DestStorage:  "local",
		Mode:         chain.TransferModeLocalCopy,
		Season:       1,
		HasSeason:    true,
		Episodes:     []int{2},
		EpisodeGroup: "grp-anilist-1",
		Media: &domain.MediaInfo{
			Source: "anilist",
			Type:   domain.MediaTypeTV,
			Title:  "AniList示例番",
			Year:   "2026",
			TMDBID: 300001,
			Extra:  map[string]any{"anilist_id": 154587},
		},
	}, "/media/tv/AniList/S01E02.mkv", "local", true, "")
	id6, err := histStore.InsertTransferHistory(ctx, recAniList)
	if err != nil {
		t.Fatalf("InsertTransferHistory(anilist) failed: %v", err)
	}

	// 7. 脏 episode_group（本机路径/凭据 URL）在 adapter 层即被 Fail-Closed 清洗
	res7, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, mode, type, title,
			tmdbid, episode_group, status, date
		) VALUES (?, 'local', ?, 'local', 'copy', '电视剧', '脏分组剧',
			555001, 'https://evil.example.test/eg?passkey=LEAK_568', ?, '2026-01-02 10:04:00')`,
		"/downloads/dirty/s01e01.mkv", "/media/tv/Dirty/S01E01.mkv", true,
	)
	if err != nil {
		t.Fatalf("insert dirty episode_group row failed: %v", err)
	}
	id7, _ := res7.LastInsertId()

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{DB: database})
	sinceItems, hasMore, err := caps.TransferHistory.ListTransferHistorySince(ctx, 0, 50)
	if err != nil {
		t.Fatalf("ListTransferHistorySince failed: %v", err)
	}
	if hasMore || len(sinceItems) != 7 {
		t.Fatalf("ListTransferHistorySince len=%d hasMore=%v, want len=7 hasMore=false", len(sinceItems), hasMore)
	}

	filterGW, ok := caps.TransferHistory.(pluginhost.TransferHistoryFilterGateway)
	if !ok {
		t.Fatalf("caps.TransferHistory must implement TransferHistoryFilterGateway")
	}
	filteredPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		Page:  1,
		Count: 50,
	})
	if err != nil {
		t.Fatalf("ListTransferHistoryFiltered failed: %v", err)
	}
	if len(filteredPage.Items) != 7 {
		t.Fatalf("ListTransferHistoryFiltered len=%d, want 7", len(filteredPage.Items))
	}

	assertEntries := func(mode string, items []pluginsdk.TransferHistoryEntry) {
		t.Helper()
		byID := make(map[int64]pluginsdk.TransferHistoryEntry, len(items))
		for _, it := range items {
			byID[it.ID] = it
		}

		// Row 1: bangumi 主身份不被 tmdbid 覆盖 + episode_group 去空白
		e1 := byID[id1]
		if e1.MediaSource != "bangumi" || e1.MediaID != "400602" || e1.EpisodeGroup != "5e9f63150020110018a0c7f2" || e1.TMDBID != 209867 {
			t.Fatalf("%s row1(bangumi) mismatch: %+v", mode, e1)
		}
		// Row 2: douban 主身份不被 tmdbid 覆盖 + episode_group 去空白
		e2 := byID[id2]
		if e2.MediaSource != "douban" || e2.MediaID != "35123456" || e2.EpisodeGroup != "grp-douban-s2" || e2.TMDBID != 157336 {
			t.Fatalf("%s row2(douban) mismatch: %+v", mode, e2)
		}
		// Row 3: 缺省按 tmdbid 推导
		e3 := byID[id3]
		if e3.MediaSource != "tmdb" || e3.MediaID != "1396" || e3.EpisodeGroup != "" {
			t.Fatalf("%s row3(tmdb fallback) mismatch: %+v", mode, e3)
		}
		// Row 4: 缺省按 imdbid 回退推导
		e4 := byID[id4]
		if e4.MediaSource != "imdb" || e4.MediaID != "tt1234567" || e4.EpisodeGroup != "" {
			t.Fatalf("%s row4(imdb fallback) mismatch: %+v", mode, e4)
		}
		// Row 5: 空身份与空 episode_group 省略 JSON 键
		e5 := byID[id5]
		if e5.MediaSource != "" || e5.MediaID != "" || e5.EpisodeGroup != "" {
			t.Fatalf("%s row5(empty) mismatch: %+v", mode, e5)
		}
		raw5, err := json.Marshal(e5)
		if err != nil {
			t.Fatalf("%s marshal row5 failed: %v", mode, err)
		}
		for _, omitted := range []string{`"media_source"`, `"media_id"`, `"episode_group"`} {
			if strings.Contains(string(raw5), omitted) {
				t.Fatalf("%s row5 should omit %s: %s", mode, omitted, string(raw5))
			}
		}
		// Row 6: anilist 主身份不被辅助 tmdbid 覆盖 + episode_group
		e6 := byID[id6]
		if e6.MediaSource != "anilist" || e6.MediaID != "154587" || e6.EpisodeGroup != "grp-anilist-1" || e6.TMDBID != 300001 {
			t.Fatalf("%s row6(anilist) mismatch: %+v", mode, e6)
		}
		// Row 7: 脏 episode_group 被清空，仍保留合法 tmdb 推导身份
		e7 := byID[id7]
		if e7.MediaSource != "tmdb" || e7.MediaID != "555001" || e7.EpisodeGroup != "" {
			t.Fatalf("%s row7(dirty episode_group) mismatch: %+v", mode, e7)
		}
	}

	assertEntries("ListTransferHistorySince", sinceItems)
	assertEntries("ListTransferHistoryFiltered", filteredPage.Items)

	// 验证过滤查询按 download_hash 精准命中时依然完整投影 media_source/media_id/episode_group
	stTrue := true
	byHashPage, err := filterGW.ListTransferHistoryFiltered(ctx, pluginsdk.ListTransferHistoryRequest{
		DownloadHash: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
		Status:       &stTrue,
		Page:         1,
		Count:        10,
	})
	if err != nil {
		t.Fatalf("ListTransferHistoryFiltered(by hash) failed: %v", err)
	}
	if len(byHashPage.Items) != 1 || byHashPage.Items[0].ID != id2 ||
		byHashPage.Items[0].MediaSource != "douban" || byHashPage.Items[0].MediaID != "35123456" ||
		byHashPage.Items[0].EpisodeGroup != "grp-douban-s2" {
		t.Fatalf("filtered by hash mismatch: %+v", byHashPage.Items)
	}
}

func TestIssue568_PostgresDialectRebindCompatibility(t *testing.T) {
	// 验证新增 transferhistory 投影列（COALESCE + ? 占位符）在 PostgreSQL 17 方言下无 SQLite 专属语法且占位符重绑正确
	sinceSQL := `SELECT t.id, COALESCE(t.tmdbid, 0), COALESCE(t.imdbid, ''), COALESCE(t.doubanid, ''), COALESCE(t.bangumiid, 0), COALESCE(t.anilistid, 0), COALESCE(t.media_source, ''), COALESCE(t.media_id, ''), COALESCE(t.episode_group, '') FROM transferhistory t WHERE t.id > ? ORDER BY t.id ASC LIMIT ?`
	pgSince := db.RebindForDialect(db.DialectPostgres, sinceSQL)
	if strings.Contains(pgSince, "?") || !strings.Contains(pgSince, "WHERE t.id > $1 ORDER BY t.id ASC LIMIT $2") {
		t.Fatalf("PG rebind mismatch for ListTransferHistorySince SQL: %s", pgSince)
	}

	filteredSQL := `SELECT t.id, COALESCE(t.media_source, ''), COALESCE(t.media_id, ''), COALESCE(t.episode_group, '') FROM transferhistory t WHERE LOWER(COALESCE(t.download_hash, '')) = ? AND t.status = ? ORDER BY t.id DESC LIMIT ? OFFSET ?`
	pgFiltered := db.RebindForDialect(db.DialectPostgres, filteredSQL)
	if strings.Contains(pgFiltered, "?") || !strings.Contains(pgFiltered, "= $1 AND t.status = $2 ORDER BY t.id DESC LIMIT $3 OFFSET $4") {
		t.Fatalf("PG rebind mismatch for ListTransferHistoryFiltered SQL: %s", pgFiltered)
	}
}
