package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func seedIssue250OutsideRows(t testing.TB, ctx context.Context, d *DB, fromIdx, toIdx int) {
	t.Helper()
	if toIdx < fromIdx {
		return
	}
	sql := fmt.Sprintf(`
		WITH RECURSIVE seq(i) AS (
			SELECT %d
			UNION ALL
			SELECT i + 1 FROM seq WHERE i < %d
		)
		INSERT INTO strm_record (
			strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, file_size, source
		)
		SELECT
			'/outside/u139/Series_' || i || '/S01E01.strm',
			'Series_' || i || '/S01E01.mkv',
			'u139',
			'fid-out-' || i,
			'',
			'/u139/Series_' || i || '/S01E01.mkv',
			1024000,
			'full_scan'
		FROM seq`, fromIdx, toIdx)
	if _, err := d.Exec(ctx, sql); err != nil {
		t.Fatalf("填充映射范围外测试数据失败(%d..%d): %v", fromIdx, toIdx, err)
	}
}

func assertIssue250SQLitePlanUsesIndex(t *testing.T, ctx context.Context, d *DB, query string, args []any, forbidTempSort bool) {
	t.Helper()
	rows, err := d.Query(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v\nSQL: %s", err, query)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if serr := rows.Scan(&id, &parent, &notused, &detail); serr != nil {
			t.Fatalf("读取 EXPLAIN QUERY PLAN 行失败: %v", serr)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 EXPLAIN QUERY PLAN 失败: %v", err)
	}
	plan := strings.Join(details, " | ")
	upper := strings.ToUpper(plan)
	if strings.Contains(upper, "SCAN STRM_RECORD") {
		t.Fatalf("执行计划退化为全表扫描 SCAN strm_record: %s\nSQL: %s", plan, query)
	}
	if !strings.Contains(upper, "USING INDEX") && !strings.Contains(upper, "USING COVERING INDEX") && !strings.Contains(upper, "SEARCH STRM_RECORD") {
		t.Fatalf("执行计划未命中 strm_record 索引: %s\nSQL: %s", plan, query)
	}
	if forbidTempSort && strings.Contains(upper, "TEMP B-TREE") {
		t.Fatalf("游标分页执行计划不应使用 TEMP B-TREE 排序: %s\nSQL: %s", plan, query)
	}
}

func TestIssue250_SQLiteExplainPlansAndPrefixBoundaries(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue250_plan.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 写入海量映射范围外记录与少量同前缀边界干扰项
	seedIssue250OutsideRows(t, ctx, d, 1, 5000)

	tid := int64(4201)
	samples := []*domain.StrmRecord{
		{
			StrmPath:         "/library/strm/Movies/电影A (2025)/电影A.strm",
			MediaRelPath:     "Movies/电影A (2025)/电影A.mkv",
			StorageSlug:      "u115",
			RemoteFileID:     "fid-a",
			PickCode:         "pc-a",
			ShareCode:        "sc-a",
			ShareReceiveCode: "rc-a",
			CloudPath:        "/u115/Movies/电影A (2025)/电影A.mkv",
			FileSize:         4096000,
			SHA1:             "sha1-a",
			Source:           "organize",
			TransferID:       &tid,
			CloudUploaded:    true,
		},
		{
			StrmPath:     "/library/strm/TV/剧集B/S01E01.strm",
			MediaRelPath: "TV/剧集B/S01E01.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-b1",
			PickCode:     "pc-b1",
			CloudPath:    "/u115/TV/剧集B/S01E01.mkv",
			FileSize:     2048000,
			Source:       "full_scan",
		},
		{
			StrmPath:     "/library/strm/TV/剧集B/S01E02.strm",
			MediaRelPath: "TV/剧集B/S01E02.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-b2",
			PickCode:     "pc-b2",
			CloudPath:    "/u115/TV/剧集B/S01E02.mkv",
			FileSize:     2048001,
			Source:       "life_event",
		},
		// 相邻名称前缀干扰项：绝不能被 /library/strm 误命中
		{
			StrmPath:     "/library/strm2/Movies/Neighbor2.strm",
			MediaRelPath: "Movies/Neighbor2.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-n2",
			PickCode:     "pc-n2",
			CloudPath:    "/u115/Movies/Neighbor2.mkv",
		},
		{
			StrmPath:     "/library/strm-old/Movies/NeighborDash.strm",
			MediaRelPath: "Movies/NeighborDash.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-ndash",
			PickCode:     "pc-ndash",
			CloudPath:    "/u115/Movies/NeighborDash.mkv",
		},
		{
			StrmPath:     "/library/strm.bak/Movies/NeighborDot.strm",
			MediaRelPath: "Movies/NeighborDot.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-ndot",
			PickCode:     "pc-ndot",
			CloudPath:    "/u115/Movies/NeighborDot.mkv",
		},
	}
	if err := d.UpsertStrmRecordsBatch(ctx, samples); err != nil {
		t.Fatal(err)
	}
	_, _ = d.Exec(ctx, `ANALYZE`)

	// 1. 验证 EXPLAIN QUERY PLAN：全部作用域查询必须命中 strm_path 索引且无全表扫描
	assertIssue250SQLitePlanUsesIndex(t, ctx, d,
		`SELECT `+strmRecordCols+` FROM strm_record WHERE strm_path = ? OR (strm_path >= ? AND strm_path < ?) ORDER BY id ASC`,
		[]any{"/library/strm", "/library/strm/", "/library/strm0"},
		false,
	)
	assertIssue250SQLitePlanUsesIndex(t, ctx, d,
		`SELECT `+strmMatchProjectionCols+` FROM strm_record WHERE strm_path = ? OR (strm_path >= ? AND strm_path < ?)`,
		[]any{"/library/strm", "/library/strm/", "/library/strm0"},
		false,
	)
	assertIssue250SQLitePlanUsesIndex(t, ctx, d,
		`SELECT strm_path, storage_slug, remote_file_id, pick_code, share_code, cloud_path FROM (`+
			`SELECT strm_path, storage_slug, remote_file_id, pick_code, share_code, cloud_path FROM strm_record WHERE strm_path = ? `+
			`UNION ALL `+
			`SELECT * FROM (SELECT strm_path, storage_slug, remote_file_id, pick_code, share_code, cloud_path FROM strm_record WHERE strm_path >= ? AND strm_path < ? ORDER BY strm_path ASC LIMIT ?)`+
			`) LIMIT ?`,
		[]any{"/library/strm", "/library/strm/", "/library/strm0", 500, 500},
		true,
	)
	assertIssue250SQLitePlanUsesIndex(t, ctx, d,
		`SELECT strm_path, storage_slug, remote_file_id, pick_code, share_code, cloud_path FROM strm_record WHERE strm_path > ? AND strm_path < ? ORDER BY strm_path ASC LIMIT ?`,
		[]any{"/library/strm/Movies/电影A (2025)/电影A.strm", "/library/strm0", 500},
		true,
	)

	// 2. 验证空/无效前缀不扫描全库
	emptyMap, err := d.LoadStrmRecordsByPathPrefixes(ctx, []string{"", ".", "/", "   "})
	if err != nil || len(emptyMap) != 0 {
		t.Fatalf("无效前缀应直接返回空 map，实际 len=%d err=%v", len(emptyMap), err)
	}

	// 3. 验证父子前缀收拢 + 兄弟前缀严格隔离 + 最小投影字段保真
	loaded, err := d.LoadStrmRecordsByPathPrefixes(ctx, []string{"/library/strm/TV", "/library/strm/"})
	if err != nil {
		t.Fatalf("LoadStrmRecordsByPathPrefixes 失败: %v", err)
	}
	if len(loaded) != 3 {
		t.Fatalf("期望仅返回 /library/strm 下 3 条记录（含 UTF-8 中文路径，排除 strm2/strm-old/strm.bak 与 5000 条范围外记录），实际=%d (%+v)", len(loaded), loaded)
	}
	recA := loaded["/library/strm/Movies/电影A (2025)/电影A.strm"]
	if recA == nil ||
		recA.MediaRelPath != "Movies/电影A (2025)/电影A.mkv" ||
		recA.StorageSlug != "u115" ||
		recA.RemoteFileID != "fid-a" ||
		recA.PickCode != "pc-a" ||
		recA.ShareCode != "sc-a" ||
		recA.ShareReceiveCode != "rc-a" ||
		recA.CloudPath != "/u115/Movies/电影A (2025)/电影A.mkv" ||
		recA.FileSize != 4096000 ||
		recA.SHA1 != "sha1-a" ||
		recA.Source != "organize" ||
		recA.TransferID == nil || *recA.TransferID != tid ||
		!recA.CloudUploaded {
		t.Fatalf("最小投影字段与原始记录不一致: %+v", recA)
	}

	// 4. 验证游标分页跨页不重不漏（limit=1 逐条翻页）
	var paged []string
	after := ""
	for round := 0; round < 10; round++ {
		batch, lerr := d.ListStrmAuditEntriesByPathPrefixAfter(ctx, "/library/strm", after, 1)
		if lerr != nil {
			t.Fatalf("ListStrmAuditEntriesByPathPrefixAfter 失败: %v", lerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, item := range batch {
			paged = append(paged, item.StrmPath)
		}
		after = batch[len(batch)-1].StrmPath
	}
	if len(paged) != 3 {
		t.Fatalf("limit=1 分页期望扫出 3 条记录，实际=%d (%v)", len(paged), paged)
	}

	// 5. 验证 /library/strm2 独立查询仅返回其自身 1 条
	loaded2, err := d.LoadStrmRecordsByPathPrefixes(ctx, []string{"/library/strm2"})
	if err != nil || len(loaded2) != 1 || loaded2["/library/strm2/Movies/Neighbor2.strm"] == nil {
		t.Fatalf("/library/strm2 独立查询异常: len=%d err=%v", len(loaded2), err)
	}
}

func BenchmarkIssue250_DBPreloadAndAuditCursor_100kOutside(b *testing.B) {
	ctx := context.Background()
	for _, outside := range []int{0, 35_000, 100_000} {
		b.Run(fmt.Sprintf("outside=%d", outside), func(b *testing.B) {
			d, err := Open(ctx, Config{
				Type:       "sqlite",
				SQLitePath: filepath.Join(b.TempDir(), "bench.db"),
				WALEnable:  true,
			})
			if err != nil {
				b.Fatal(err)
			}
			defer d.Close()

			if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
				StrmPath:      "/library/u115/Movies/Demo (2025)/Demo.strm",
				MediaRelPath:  "Movies/Demo (2025)/Demo.mkv",
				StorageSlug:   "u115",
				RemoteFileID:  "fid-demo",
				PickCode:      "pc-demo",
				CloudPath:     "/u115/Movies/Demo (2025)/Demo.mkv",
				FileSize:      1048576,
				Source:        "full_scan",
				CloudUploaded: true,
			}); err != nil {
				b.Fatal(err)
			}
			if outside > 0 {
				seedIssue250OutsideRows(b, ctx, d, 1, outside)
			}
			_, _ = d.Exec(ctx, `ANALYZE`)

			b.Run("LegacyLoadAll", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					recs, lerr := d.LoadAllStrmRecords(ctx)
					if lerr != nil || len(recs) != 1+outside {
						b.Fatalf("unexpected len=%d err=%v", len(recs), lerr)
					}
				}
			})
			b.Run("ScopedLoadByPrefixes", func(b *testing.B) {
				b.ReportAllocs()
				prefixes := []string{"/library/u115"}
				for b.Loop() {
					m, lerr := d.LoadStrmRecordsByPathPrefixes(ctx, prefixes)
					if lerr != nil || len(m) != 1 {
						b.Fatalf("unexpected len=%d err=%v", len(m), lerr)
					}
				}
			})
			b.Run("LegacyCursorAfterID", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var afterID int64
					total := 0
					for {
						batch, lerr := d.ListStrmRecordsAfterID(ctx, afterID, 500)
						if lerr != nil {
							b.Fatal(lerr)
						}
						if len(batch) == 0 {
							break
						}
						total += len(batch)
						afterID = batch[len(batch)-1].ID
						if len(batch) < 500 {
							break
						}
					}
					if total != 1+outside {
						b.Fatalf("unexpected total=%d", total)
					}
				}
			})
			b.Run("ScopedCursorByPrefix", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					afterPath := ""
					total := 0
					for {
						batch, lerr := d.ListStrmAuditEntriesByPathPrefixAfter(ctx, "/library/u115", afterPath, 500)
						if lerr != nil {
							b.Fatal(lerr)
						}
						if len(batch) == 0 {
							break
						}
						total += len(batch)
						afterPath = batch[len(batch)-1].StrmPath
						if len(batch) < 500 {
							break
						}
					}
					if total != 1 {
						b.Fatalf("unexpected total=%d", total)
					}
				}
			})
		})
	}
}
