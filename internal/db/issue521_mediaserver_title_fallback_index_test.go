package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func explainTitleFallbackQueryPlan(ctx context.Context, d *DB, query string, args ...any) ([]string, error) {
	rows, err := d.Query(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			return nil, err
		}
		plans = append(plans, detail)
	}
	return plans, rows.Err()
}

func TestIssue521MediaServerTitleFallbackIndexMigrationAndPG17DDL(t *testing.T) {
	ctx := context.Background()

	// 1. 校验 DDL 双引擎（SQLite & PG17）语法契约
	ddl := idxMediaServerItemTitleLowerItemTypeYearDDL
	if !strings.HasPrefix(ddl, "CREATE INDEX IF NOT EXISTS ix_mediaserveritem_title_lower_item_type_year ON mediaserveritem ") {
		t.Fatalf("索引 DDL 前缀不符合规范: %s", ddl)
	}
	for _, want := range []string{"LOWER(COALESCE(title, ''))", "item_type", "COALESCE(year, '')"} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("索引 DDL 缺少表达式片段 %q: %s", want, ddl)
		}
	}
	if strings.Contains(strings.ToUpper(ddl), "COLLATE NOCASE") {
		t.Fatalf("双引擎表达式索引禁止使用 SQLite 专有语法 COLLATE NOCASE: %s", ddl)
	}

	// 2. 全新 SQLite 库自动建索引且二次迁移幂等，同时保留原有普通联合索引
	t.Run("FreshDatabase", func(t *testing.T) {
		d, err := Open(ctx, Config{
			Type:       "sqlite",
			SQLitePath: filepath.Join(t.TempDir(), "fresh_title_fallback.db"),
			WALEnable:  true,
		})
		if err != nil {
			t.Fatalf("打开新库失败: %v", err)
		}
		defer d.Close()

		assertIndexSQLContains(t, ctx, d, "ix_mediaserveritem_title_lower_item_type_year", "LOWER(COALESCE(title, '')), item_type, COALESCE(year, '')")
		assertIndexSQLContains(t, ctx, d, "ix_mediaserveritem_title_year_item_type", "(title, year, item_type)")

		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("重复执行 Migrate 应幂等成功: %v", err)
		}
		assertIndexSQLContains(t, ctx, d, "ix_mediaserveritem_title_lower_item_type_year", "LOWER(COALESCE(title, '')), item_type, COALESCE(year, '')")
	})

	// 3. 存量旧库增量补建索引且保留数据无损
	t.Run("LegacyDatabaseIncrementalMigration", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy_title_fallback.db")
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
			`CREATE INDEX ix_mediaserveritem_title_year_item_type ON mediaserveritem (title, year, item_type)`,
			`INSERT INTO mediaserveritem (server, library, item_id, item_type, title, year, tmdbid)
			 VALUES ('Emby', 'Movies', 'old-1', '电影', 'Interstellar', '2014', 0)`,
		}
		for _, stmt := range legacyStmts {
			if _, err := rawConn.ExecContext(ctx, stmt); err != nil {
				_ = rawConn.Close()
				t.Fatalf("初始化旧库失败: %v\nSQL: %s", err, stmt)
			}
		}
		_ = rawConn.Close()

		d, err := Open(ctx, Config{
			Type:       "sqlite",
			SQLitePath: dbPath,
			WALEnable:  true,
		})
		if err != nil {
			t.Fatalf("旧库迁移接管失败: %v", err)
		}
		defer d.Close()

		assertIndexSQLContains(t, ctx, d, "ix_mediaserveritem_title_lower_item_type_year", "LOWER(COALESCE(title, '')), item_type, COALESCE(year, '')")
		pres, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "interstellar", "2014")
		if err != nil || !pres.HasRows || !pres.MovieExists {
			t.Fatalf("存量数据片名兜底查询异常: pres=%+v err=%v", pres, err)
		}
	})
}

func assertIndexSQLContains(t *testing.T, ctx context.Context, d *DB, idxName, substr string) {
	t.Helper()
	var gotName, gotDDL string
	if err := d.QueryRow(ctx, `SELECT COALESCE(name,''), COALESCE(sql,'') FROM sqlite_master WHERE type='index' AND name=?`, idxName).Scan(&gotName, &gotDDL); err != nil || gotName != idxName {
		t.Fatalf("索引 %s 不存在: name=%q err=%v", idxName, gotName, err)
	}
	if !strings.Contains(gotDDL, substr) {
		t.Fatalf("索引 %s 定义缺少 %q: ddl=%q", idxName, substr, gotDDL)
	}
}

func TestIssue521MediaServerTitleFallbackQueryPlansAndSemantics(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "title_fallback_plan.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	// 写入混合大小写、NULL/空值、同名异年、同名电影与剧集、多服务器季集聚合测试样本
	seedRows := []struct {
		server     string
		itemID     string
		itemType   string
		title      any
		year       any
		tmdbid     int
		imdbid     any
		seasonInfo string
	}{
		{"EmbyA", "m-dune-2021", "Movie", "Dune", "2021", 0, "", "{}"},
		{"EmbyA", "m-dune-1984", "电影", "DUNE", "1984", 0, "", "{}"},
		{"EmbyB", "m-noyear-null", "movie", "NoYear Null Film", nil, 0, nil, "{}"},
		{"EmbyB", "m-noyear-empty", "电影", "NoYear Empty Film", "", 0, "", "{}"},
		{"EmbyA", "m-null-title", "电影", nil, "2022", 0, nil, "{}"},
		{"EmbyA", "m-empty-title", "电影", "", "2022", 0, "", "{}"},
		{"EmbyA", "m-fargo", "电影", "Fargo", "1996", 0, "", "{}"},
		{"EmbyA", "tv-fargo-a", "电视剧", "FaRgO", "2014", 0, "", `{"1":[1,2,3],"2":[1]}`},
		{"EmbyB", "tv-fargo-b", "Series", "fargo", "2014", 0, "", `{"1":[3,4,5],"3":[1,2]}`},
		{"EmbyB", "tv-noyear-null", "TV", "NullYear Series", nil, 0, nil, `{"1":[1,2]}`},
		{"EmbyA", "m-imdb-only", "电影", "Fallback By IMDB Miss", "2023", 0, "tt1111111", "{}"},
	}
	for _, r := range seedRows {
		if _, err := d.Exec(
			ctx,
			`INSERT INTO mediaserveritem (server, item_id, item_type, title, year, tmdbid, imdbid, seasoninfo) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			r.server, r.itemID, r.itemType, r.title, r.year, r.tmdbid, r.imdbid, r.seasonInfo,
		); err != nil {
			t.Fatalf("写入测试行 %s 失败: %v", r.itemID, err)
		}
	}

	// 1. 验证全部查询形态 EXPLAIN QUERY PLAN 均命中新表达式索引，零 SCAN mediaserveritem
	planCases := []struct {
		name     string
		query    string
		args     []any
		withYear bool
	}{
		{
			name:     "movie_title_year",
			query:    `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND LOWER(COALESCE(title,'')) = LOWER(?) AND COALESCE(year,'') = ?`,
			args:     []any{"Dune", "2021"},
			withYear: true,
		},
		{
			name:     "movie_title_only",
			query:    `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND LOWER(COALESCE(title,'')) = LOWER(?)`,
			args:     []any{"Dune"},
			withYear: false,
		},
		{
			name:     "movie_title_year_server",
			query:    `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND COALESCE(server,'') IN (?) AND LOWER(COALESCE(title,'')) = LOWER(?) AND COALESCE(year,'') = ?`,
			args:     []any{"EmbyA", "Dune", "2021"},
			withYear: true,
		},
		{
			name:     "movie_title_only_server",
			query:    `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND COALESCE(server,'') IN (?) AND LOWER(COALESCE(title,'')) = LOWER(?)`,
			args:     []any{"EmbyA", "Dune"},
			withYear: false,
		},
		{
			name:     "tv_title_year",
			query:    `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电视剧','Series','TV','tv','show') AND LOWER(COALESCE(title,'')) = LOWER(?) AND COALESCE(year,'') = ?`,
			args:     []any{"Fargo", "2014"},
			withYear: true,
		},
		{
			name:     "tv_title_only_multi_server",
			query:    `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电视剧','Series','TV','tv','show') AND COALESCE(server,'') IN (?,?) AND LOWER(COALESCE(title,'')) = LOWER(?)`,
			args:     []any{"EmbyA", "EmbyB", "Fargo"},
			withYear: false,
		},
	}
	for _, pc := range planCases {
		t.Run("plan/"+pc.name, func(t *testing.T) {
			plans, err := explainTitleFallbackQueryPlan(ctx, d, pc.query, pc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
			}
			joined := strings.Join(plans, " | ")
			if strings.Contains(joined, "SCAN mediaserveritem") {
				t.Fatalf("查询 %s 触发了全表扫描: %s", pc.name, joined)
			}
			wantIdx := "SEARCH mediaserveritem USING INDEX ix_mediaserveritem_title_lower_item_type_year"
			if !strings.Contains(joined, wantIdx) {
				t.Fatalf("查询 %s 未命中新表达式索引: got=%s", pc.name, joined)
			}
			if pc.withYear && strings.Count(joined, "<expr>=?") < 2 {
				t.Fatalf("带年份查询应同时命中 title 与 year 两个表达式索引列: got=%s", joined)
			}
		})
	}

	// 2. 验证 QueryMediaServerPresence 全边界语义
	// 2.1 大小写混合 + 4 位年份及日期后缀截断
	res, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "  dUnE ", "2021-10-22")
	if err != nil || !res.HasRows || !res.MovieExists {
		t.Fatalf("混合大小写+日期截断年份电影应命中: res=%+v err=%v", res, err)
	}
	resMissYear, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "dune", "2020")
	if err != nil || resMissYear.HasRows || resMissYear.MovieExists {
		t.Fatalf("错误年份电影不应命中: res=%+v err=%v", resMissYear, err)
	}

	// 2.2 NULL / 空值 year 在无年份查询下命中，带年份查询不误命中
	resNullYr, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "noyear null film", "")
	if err != nil || !resNullYr.HasRows || !resNullYr.MovieExists {
		t.Fatalf("NULL year 无年份兜底查询应命中: res=%+v err=%v", resNullYr, err)
	}
	resEmptyYr, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "NOYEAR EMPTY FILM", "20")
	if err != nil || !resEmptyYr.HasRows || !resEmptyYr.MovieExists {
		t.Fatalf("空 year 且输入短年份(<4位)查询应按无年份命中: res=%+v err=%v", resEmptyYr, err)
	}
	resNullYrWithYr, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "NoYear Null Film", "2021")
	if err != nil || resNullYrWithYr.HasRows {
		t.Fatalf("NULL year 记录在指定 2021 年份时不应命中: res=%+v err=%v", resNullYrWithYr, err)
	}

	// 2.3 空/空白 title 不应命中库里 NULL 或空字符串 title 行
	resBlankTitle, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "   ", "2022")
	if err != nil || resBlankTitle.HasRows {
		t.Fatalf("空白片名查询不应命中 NULL/空片名记录: res=%+v err=%v", resBlankTitle, err)
	}

	// 2.4 剧集跨多服季集聚合 + 按服务器过滤 + 电影/剧集 item_type 隔离
	tvAll, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 0, "", "FARGO", "2014")
	if err != nil || !tvAll.HasRows || tvAll.MovieExists {
		t.Fatalf("剧集跨服片名+年份兜底应命中: res=%+v err=%v", tvAll, err)
	}
	wantAll := map[int][]int{
		1: {1, 2, 3, 4, 5},
		2: {1},
		3: {1, 2},
	}
	if !reflect.DeepEqual(tvAll.SeasonEpisodes, wantAll) {
		t.Fatalf("跨多服剧集季集聚合不符: got=%v want=%v", tvAll.SeasonEpisodes, wantAll)
	}

	tvOnlyA, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 0, "", "fargo", "2014", "EmbyA")
	if err != nil || !tvOnlyA.HasRows {
		t.Fatalf("按单服 EmbyA 过滤应命中: res=%+v err=%v", tvOnlyA, err)
	}
	wantA := map[int][]int{1: {1, 2, 3}, 2: {1}}
	if !reflect.DeepEqual(tvOnlyA.SeasonEpisodes, wantA) {
		t.Fatalf("单服 EmbyA 季集聚合不符: got=%v want=%v", tvOnlyA.SeasonEpisodes, wantA)
	}

	tvOtherSrv, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 0, "", "fargo", "2014", "EmbyC")
	if err != nil || tvOtherSrv.HasRows {
		t.Fatalf("不匹配服务器 EmbyC 不应命中: res=%+v err=%v", tvOtherSrv, err)
	}

	// 同名电影(1996)与剧集(2014)按 item_type 严格隔离
	mvFargo2014, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", "fargo", "2014")
	if err != nil || mvFargo2014.HasRows {
		t.Fatalf("剧集 Fargo(2014) 不应被电影查询命中: res=%+v err=%v", mvFargo2014, err)
	}
	tvFargo1996, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 0, "", "fargo", "1996")
	if err != nil || tvFargo1996.HasRows {
		t.Fatalf("电影 Fargo(1996) 不应被剧集查询命中: res=%+v err=%v", tvFargo1996, err)
	}

	// NULL year 剧集无年份兜底查询
	tvNullYr, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 0, "", "nullyear series", "")
	if err != nil || !tvNullYr.HasRows || !reflect.DeepEqual(tvNullYr.SeasonEpisodes[1], []int{1, 2}) {
		t.Fatalf("NULL year 剧集无年份兜底查询异常: res=%+v err=%v", tvNullYr, err)
	}

	// 2.5 tmdbID > 0 不回落片名兜底；tmdbID <= 0 且 imdbID 未命中时正确回落片名兜底
	tmdbNoFallback, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 999888, "", "Dune", "2021")
	if err != nil || tmdbNoFallback.HasRows {
		t.Fatalf("tmdbID > 0 未命中时不得回落片名兜底: res=%+v err=%v", tmdbNoFallback, err)
	}
	imdbMissFallback, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "tt9999999", "fallback by imdb miss", "2023")
	if err != nil || !imdbMissFallback.HasRows || !imdbMissFallback.MovieExists {
		t.Fatalf("tmdbID <= 0 且 imdbID 未命中时应回落片名+年份兜底: res=%+v err=%v", imdbMissFallback, err)
	}
}

func TestIssue521MediaServerTitleFallback50kPlanAndLatency(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "title_fallback_50k.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	const totalRows = 50000
	const batchSize = 500
	if err := d.WithTx(ctx, func(tx *Tx) error {
		for start := 0; start < totalRows; start += batchSize {
			end := start + batchSize
			if end > totalRows {
				end = totalRows
			}
			placeholders := make([]string, 0, end-start)
			args := make([]any, 0, (end-start)*7)
			for i := start; i < end; i++ {
				placeholders = append(placeholders, "(?,?,?,?,?,?,?)")
				var yr any = fmt.Sprintf("%d", 1980+(i%46))
				if i%20 == 0 {
					yr = nil
				}
				args = append(args, "Emby", fmt.Sprintf("item-%d", i), "电影", fmt.Sprintf("Synthetic Movie Title %05d", i), yr, 0, "{}")
			}
			q := `INSERT INTO mediaserveritem (server, item_id, item_type, title, year, tmdbid, seasoninfo) VALUES ` + strings.Join(placeholders, ",")
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("写入 50k 测试数据失败: %v", err)
	}

	plan, err := explainTitleFallbackQueryPlan(
		ctx,
		d,
		`SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND LOWER(COALESCE(title,'')) = LOWER(?) AND COALESCE(year,'') = ?`,
		"synthetic movie title 42345",
		"2005",
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
	}
	planStr := strings.Join(plan, " | ")
	if strings.Contains(planStr, "SCAN mediaserveritem") || !strings.Contains(planStr, "SEARCH mediaserveritem USING INDEX ix_mediaserveritem_title_lower_item_type_year") {
		t.Fatalf("50k 表下片名兜底查询必须命中新表达式索引，实际=%s", planStr)
	}

	// 验证命中与未命中查询均正常且高速
	hitStart := time.Now()
	for i := 0; i < 50; i++ {
		idx := 1001 + i*7
		yr := fmt.Sprintf("%d", 1980+(idx%46))
		if idx%20 == 0 {
			yr = ""
		}
		res, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", fmt.Sprintf("synthetic movie title %05d", idx), yr)
		if err != nil || !res.HasRows || !res.MovieExists {
			t.Fatalf("50k 命中查询失败 idx=%d yr=%q res=%+v err=%v", idx, yr, res, err)
		}
	}
	hitElapsed := time.Since(hitStart)

	missStart := time.Now()
	for i := 0; i < 50; i++ {
		res, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 0, "", fmt.Sprintf("missing movie title %05d", i), "2026")
		if err != nil || res.HasRows {
			t.Fatalf("50k 未命中查询异常 i=%d res=%+v err=%v", i, res, err)
		}
	}
	missElapsed := time.Since(missStart)
	t.Logf("50k rows plan=%s | 50 hits=%v | 50 misses=%v", planStr, hitElapsed, missElapsed)
}
