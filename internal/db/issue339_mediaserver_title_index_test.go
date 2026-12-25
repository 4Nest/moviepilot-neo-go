package db_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestIssue339MediaServerTitleIndexFreshAndLegacyMigration(t *testing.T) {
	ctx := context.Background()

	t.Run("FreshDatabase", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "fresh_title_idx.db")
		d, err := db.Open(ctx, db.Config{
			Type:       "sqlite",
			SQLitePath: dbPath,
			WALEnable:  true,
		})
		if err != nil {
			t.Fatalf("打开新库失败: %v", err)
		}
		defer d.Close()

		assertSQLiteIndexExists(t, ctx, d, "ix_mediaserveritem_title_year_item_type", "(title, year, item_type)")

		// 重复迁移必须完全幂等
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("新库重复执行 Migrate 失败: %v", err)
		}
		assertSQLiteIndexExists(t, ctx, d, "ix_mediaserveritem_title_year_item_type", "(title, year, item_type)")
	})

	t.Run("LegacyDatabaseIncrementalMigration", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy_title_idx.db")

		// 先构造不含 ix_mediaserveritem_title_year_item_type 的旧库表结构与存量数据
		rawConn, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatalf("打开裸 SQLite 失败: %v", err)
		}
		legacyStmts := []string{
			`CREATE TABLE mediaserveritem (
				id INTEGER PRIMARY KEY,
				server VARCHAR,
				library VARCHAR,
				item_id VARCHAR,
				item_type VARCHAR,
				title VARCHAR,
				original_title VARCHAR,
				year VARCHAR,
				tmdbid INTEGER,
				imdbid VARCHAR,
				tvdbid VARCHAR,
				path VARCHAR,
				seasoninfo TEXT,
				note TEXT,
				lst_mod_date VARCHAR
			)`,
			`CREATE UNIQUE INDEX ux_mediaserveritem_server_item_id ON mediaserveritem (server, item_id)`,
			`CREATE INDEX ix_mediaserveritem_tmdbid_item_type ON mediaserveritem (tmdbid, item_type)`,
			`INSERT INTO mediaserveritem (server, library, item_id, item_type, title, year, tmdbid, path)
			 VALUES ('emby', 'Movies', 'legacy-1', 'Movie', 'Legacy Movie', '2021', 1001, '/media/movies/LegacyMovie.mkv')`,
		}
		for _, stmt := range legacyStmts {
			if _, err := rawConn.ExecContext(ctx, stmt); err != nil {
				_ = rawConn.Close()
				t.Fatalf("构造旧库失败: %v\nSQL: %s", err, stmt)
			}
		}
		// 迁移前确认目标索引尚未存在
		var preCnt int
		if err := rawConn.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type='index' AND name='ix_mediaserveritem_title_year_item_type'`).Scan(&preCnt); err != nil || preCnt != 0 {
			_ = rawConn.Close()
			t.Fatalf("旧库迁移前不应存在目标索引: cnt=%d err=%v", preCnt, err)
		}
		_ = rawConn.Close()

		// 使用 db.Open 触发增量迁移
		d, err := db.Open(ctx, db.Config{
			Type:       "sqlite",
			SQLitePath: dbPath,
			WALEnable:  true,
		})
		if err != nil {
			t.Fatalf("旧库接管迁移失败: %v", err)
		}
		defer d.Close()

		assertSQLiteIndexExists(t, ctx, d, "ix_mediaserveritem_title_year_item_type", "(title, year, item_type)")

		// 验证存量数据完整无损
		var gotItemID, gotPath string
		if err := d.QueryRow(ctx,
			`SELECT item_id, path FROM mediaserveritem WHERE title = ? AND year = ? AND item_type IN (?, ?) LIMIT 1`,
			"Legacy Movie", "2021", "Movie", "电影",
		).Scan(&gotItemID, &gotPath); err != nil || gotItemID != "legacy-1" || gotPath != "/media/movies/LegacyMovie.mkv" {
			t.Fatalf("旧库迁移后存量数据查询异常: item_id=%q path=%q err=%v", gotItemID, gotPath, err)
		}

		// 二次迁移保持幂等
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("旧库二次执行 Migrate 失败: %v", err)
		}
	})
}

func TestIssue339MediaServerTitleQueryPlansUseIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "title_plan.db")
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	// 写入多条混合数据，覆盖同名异年、同名电影与剧集、无年份等形态
	rows := []db.MediaServerItemRow{
		{Server: "emby", Library: "Movies", ItemID: "m-2021", ItemType: "Movie", Title: "Dune", Year: "2021", TMDBID: 438631, Path: "/media/movies/Dune.2021.mkv"},
		{Server: "emby", Library: "Movies", ItemID: "m-1984", ItemType: "Movie", Title: "Dune", Year: "1984", TMDBID: 841, Path: "/media/movies/Dune.1984.mkv"},
		{Server: "emby", Library: "Movies", ItemID: "f-mov", ItemType: "电影", Title: "Fargo", Year: "1996", TMDBID: 275, Path: "/media/movies/Fargo.1996.mkv"},
		{Server: "emby", Library: "TV", ItemID: "f-tv", ItemType: "Series", Title: "Fargo", Year: "2014", TMDBID: 60622, Path: "/media/tv/Fargo"},
		{Server: "emby", Library: "Movies", ItemID: "noyear", ItemType: "Movie", Title: "Untimed Film", Year: "", TMDBID: 0, Path: "/media/movies/Untimed.mkv"},
	}
	if err := d.UpsertMediaServerItems(ctx, rows); err != nil {
		t.Fatalf("写入测试数据失败: %v", err)
	}

	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "title+year+item_type",
			query: `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? AND year = ? AND item_type IN (?, ?) LIMIT 1`,
			args:  []any{"Missing", "2026", "Movie", "电影"},
		},
		{
			name:  "title+year",
			query: `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? AND year = ? LIMIT 1`,
			args:  []any{"Dune", "2021"},
		},
		{
			name:  "title+item_type",
			query: `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? AND item_type IN (?, ?) LIMIT 1`,
			args:  []any{"Fargo", "Series", "电视剧"},
		},
		{
			name:  "title_only",
			query: `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? LIMIT 1`,
			args:  []any{"Untimed Film"},
		},
		{
			name:  "legacy_parity_title+year+lower_item_type",
			query: `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE title = ? AND year = ? AND LOWER(COALESCE(item_type,'')) IN ('movie', '电影')`,
			args:  []any{"Dune", "2021"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plans, err := explainQueryPlan(ctx, d, tc.query, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
			}
			joined := strings.Join(plans, " | ")
			if strings.Contains(joined, "SCAN mediaserveritem") {
				t.Fatalf("查询 %s 触发了全表扫描: %s", tc.name, joined)
			}
			if !strings.Contains(joined, "SEARCH mediaserveritem USING INDEX ix_mediaserveritem_title_year_item_type") {
				t.Fatalf("查询 %s 未命中索引 ix_mediaserveritem_title_year_item_type，实际计划: %s", tc.name, joined)
			}
		})
	}
}

func assertSQLiteIndexExists(t *testing.T, ctx context.Context, d *db.DB, idxName, wantCols string) {
	t.Helper()
	var name, ddl string
	err := d.QueryRow(ctx, `SELECT COALESCE(name,''), COALESCE(sql,'') FROM sqlite_master WHERE type='index' AND name=?`, idxName).Scan(&name, &ddl)
	if err != nil || name != idxName {
		t.Fatalf("索引 %s 不存在: name=%q err=%v", idxName, name, err)
	}
	if !strings.Contains(ddl, wantCols) {
		t.Fatalf("索引 %s 定义不包含预期列 %s: ddl=%q", idxName, wantCols, ddl)
	}
}
