package db_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func explainQueryPlan(ctx context.Context, d *db.DB, query string, args ...any) ([]string, error) {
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

func TestMediaServerIMDBFallbackUsesIndexAndPreservesSemantics(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "imdb_idx.db")
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	// 1. 验证索引存在且重复迁移幂等
	var idxName string
	if err := d.QueryRow(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='ix_mediaserveritem_imdbid_lower_item_type'`).Scan(&idxName); err != nil || idxName != "ix_mediaserveritem_imdbid_lower_item_type" {
		t.Fatalf("缺少表达式索引 ix_mediaserveritem_imdbid_lower_item_type: idx=%q err=%v", idxName, err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 应幂等成功: %v", err)
	}

	// 2. 写入多类型、多大小写与 NULL/空值存量数据
	seedSQL := []struct {
		server     string
		itemID     string
		itemType   string
		title      string
		imdbid     any
		seasonInfo string
	}{
		{"emby", "m-upper", "电影", "Test Movie Upper", "TT0000001", "{}"},
		{"emby", "m-lower", "Movie", "Test Movie Lower", "tt0000002", "{}"},
		{"emby", "m-mixed", "movie", "Test Movie Mixed", "Tt0000003", "{}"},
		{"emby", "m-null", "电影", "Test Movie Null", nil, "{}"},
		{"emby", "m-empty", "电影", "Test Movie Empty", "", "{}"},
		{"emby", "t-upper", "电视剧", "Test Series Upper", "TT0000010", `{"1":[1,2,3]}`},
		{"emby", "t-same-imdb", "Series", "Test Series SameIMDB", "tt0000001", `{"1":[1]}`},
	}
	for _, row := range seedSQL {
		if _, err := d.Exec(
			ctx,
			`INSERT INTO mediaserveritem (server, item_id, item_type, title, tmdbid, imdbid, seasoninfo) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			row.server, row.itemID, row.itemType, row.title, 0, row.imdbid, row.seasonInfo,
		); err != nil {
			t.Fatalf("插入测试行 %s 失败: %v", row.itemID, err)
		}
	}

	// 3. 验证 EXPLAIN QUERY PLAN 命中索引且无 SCAN mediaserveritem
	moviePlan, err := explainQueryPlan(
		ctx,
		d,
		`SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND LOWER(COALESCE(imdbid,'')) = ?`,
		"tt0000001",
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN (Movie) 失败: %v", err)
	}
	moviePlanJoined := strings.Join(moviePlan, " | ")
	if strings.Contains(moviePlanJoined, "SCAN mediaserveritem") || !strings.Contains(moviePlanJoined, "USING INDEX") {
		t.Fatalf("Movie IMDb 查询未命中索引: %s", moviePlanJoined)
	}

	tvPlan, err := explainQueryPlan(
		ctx,
		d,
		`SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电视剧','Series','TV','tv','show') AND LOWER(COALESCE(imdbid,'')) = ?`,
		"tt0000010",
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN (TV) 失败: %v", err)
	}
	tvPlanJoined := strings.Join(tvPlan, " | ")
	if strings.Contains(tvPlanJoined, "SCAN mediaserveritem") || !strings.Contains(tvPlanJoined, "USING INDEX") {
		t.Fatalf("TV IMDb 查询未命中索引: %s", tvPlanJoined)
	}

	// 4. 验证大小写不敏感匹配、item_type 隔离与未命中语义
	cases := []struct {
		name      string
		mtype     domain.MediaType
		imdbID    string
		wantFound bool
		wantMovie bool
		wantS1Eps int
	}{
		{"movie upper row queried by lower", domain.MediaTypeMovie, "tt0000001", true, true, 0},
		{"movie lower row queried by upper", domain.MediaTypeMovie, "TT0000002", true, true, 0},
		{"movie mixed row queried by mixed with spaces", domain.MediaTypeMovie, "  tT0000003 ", true, true, 0},
		{"tv upper row queried by lower", domain.MediaTypeTV, "tt0000010", true, false, 3},
		{"tv shares imdb with movie isolated by item_type", domain.MediaTypeTV, "TT0000001", true, false, 1},
		{"missing imdbid", domain.MediaTypeMovie, "tt9999999", false, false, 0},
		{"empty imdbid ignored", domain.MediaTypeMovie, "   ", false, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := d.QueryMediaServerPresence(ctx, tc.mtype, 0, tc.imdbID, "", "")
			if err != nil {
				t.Fatalf("QueryMediaServerPresence 失败: %v", err)
			}
			if res.HasRows != tc.wantFound {
				t.Fatalf("HasRows=%v, want %v", res.HasRows, tc.wantFound)
			}
			if res.MovieExists != tc.wantMovie {
				t.Fatalf("MovieExists=%v, want %v", res.MovieExists, tc.wantMovie)
			}
			if gotEps := len(res.SeasonEpisodes[1]); gotEps != tc.wantS1Eps {
				t.Fatalf("SeasonEpisodes[1] len=%d, want %d", gotEps, tc.wantS1Eps)
			}
		})
	}
}

func TestMediaServerIMDBFallbackSynthetic50kQueryLatency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "imdb_50k.db")
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	// 写入 50,000 行电影记录（含混合大小写与部分 NULL）
	const totalRows = 50000
	const batchSize = 500
	if err := d.WithTx(ctx, func(tx *db.Tx) error {
		for start := 0; start < totalRows; start += batchSize {
			end := start + batchSize
			if end > totalRows {
				end = totalRows
			}
			placeholders := make([]string, 0, end-start)
			args := make([]any, 0, (end-start)*7)
			for i := start; i < end; i++ {
				placeholders = append(placeholders, "(?,?,?,?,?,?,?)")
				var imdbVal any = fmt.Sprintf("tt%07d", i+1)
				if i%10 == 0 {
					imdbVal = fmt.Sprintf("TT%07d", i+1)
				} else if i%15 == 0 {
					imdbVal = nil
				}
				args = append(args, "emby", fmt.Sprintf("item-%d", i), "电影", fmt.Sprintf("Test Movie %d", i), i+1, imdbVal, "{}")
			}
			q := `INSERT INTO mediaserveritem (server, item_id, item_type, title, tmdbid, imdbid, seasoninfo) VALUES ` + strings.Join(placeholders, ",")
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("批量构造 50k 测试数据失败: %v", err)
	}

	// 验证执行计划走索引
	plan, err := explainQueryPlan(
		ctx,
		d,
		`SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE item_type IN ('电影','Movie','movie') AND LOWER(COALESCE(imdbid,'')) = ?`,
		"tt9999999",
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", err)
	}
	planStr := strings.Join(plan, " | ")
	if strings.Contains(planStr, "SCAN mediaserveritem") || !strings.Contains(planStr, "USING INDEX") {
		t.Fatalf("50k 表下 IMDb 查询必须走索引，实际=%s", planStr)
	}

	// 100 次未命中查询耗时统计
	start := time.Now()
	for i := 0; i < 100; i++ {
		res, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 9000000+i, fmt.Sprintf("TT99%05d", i), "", "")
		if err != nil {
			t.Fatalf("第 %d 次查询失败: %v", i, err)
		}
		if res.HasRows {
			t.Fatalf("预期未命中却返回 HasRows=true")
		}
	}
	elapsed := time.Since(start)
	t.Logf("50k rows / 100 misses QueryMediaServerPresence elapsed=%v plan=%s", elapsed, planStr)
}
