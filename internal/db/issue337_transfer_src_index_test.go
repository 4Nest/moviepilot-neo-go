package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func explainSQLiteQueryPlan(t *testing.T, ctx context.Context, d *DB, query string, args ...any) string {
	t.Helper()
	rows, err := d.Query(ctx, `EXPLAIN QUERY PLAN `+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v\nsql=%s", err, query)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("读取 EXPLAIN QUERY PLAN 结果失败: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 EXPLAIN QUERY PLAN 失败: %v", err)
	}
	return strings.Join(details, " | ")
}

func TestIssue337_FindSucceededTransferSrcQueryPlan(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "issue337_query_plan.db")

	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	// 插入 20,000 条（90% 成功），使表规模显著大于单批 500 条 IN 窗口（模拟存量库并避免 ANALYZE 后因小表 25% 占比触发顺序扫描），同时单测仍毫秒级完成
	_, err = d.Exec(ctx, `
WITH RECURSIVE seq(i) AS (
  SELECT 1 UNION ALL SELECT i + 1 FROM seq WHERE i < 20000
)
INSERT INTO transferhistory(src, dest, title, type, status, date)
SELECT '/inbox/'||i||'.mkv', '/library/'||i||'.mkv',
       'Title'||(i/20), '电视剧', i%10!=0,
       '2026-12-24'||printf(' %02d:%02d:%02d', (i/3600)%24, (i/60)%60, i%60)
FROM seq`)
	if err != nil {
		_ = d.Close()
		t.Fatalf("插入测试历史数据失败: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("关闭初始连接失败: %v", err)
	}

	assertPlans := func(stage string, doAnalyze bool) {
		t.Helper()
		if doAnalyze {
			dw, err := Open(ctx, Config{
				Type:       "sqlite",
				SQLitePath: dbPath,
				WALEnable:  true,
			})
			if err != nil {
				t.Fatalf("[%s] 打开写连接失败: %v", stage, err)
			}
			if _, err := dw.Exec(ctx, `ANALYZE`); err != nil {
				_ = dw.Close()
				t.Fatalf("[%s] 执行 ANALYZE 失败: %v", stage, err)
			}
			if err := dw.Close(); err != nil {
				t.Fatalf("[%s] 关闭写连接失败: %v", stage, err)
			}
		}

		dr, err := Open(ctx, Config{
			Type:       "sqlite",
			SQLitePath: dbPath,
			WALEnable:  true,
		})
		if err != nil {
			t.Fatalf("[%s] 打开读连接失败: %v", stage, err)
		}
		defer dr.Close()

		for _, n := range []int{1, 500} {
			args := make([]any, n)
			for i := 0; i < n; i++ {
				args[i] = fmt.Sprintf("/inbox/%d.mkv", i+1)
			}
			for _, tc := range []struct {
				name string
				sql  string
			}{
				{name: "FindSucceededTransferSrcLatestTimes", sql: buildFindSucceededTransferSrcLatestTimesSQL(n)},
				{name: "FindSucceededTransferSrcs", sql: buildFindSucceededTransferSrcsSQL(n)},
			} {
				plan := explainSQLiteQueryPlan(t, ctx, dr, tc.sql, args...)
				if !strings.Contains(plan, "ix_transferhistory_src") {
					t.Fatalf("[%s] %s(n=%d) 必须命中 ix_transferhistory_src，实际计划: %s", stage, tc.name, n, plan)
				}
				if strings.Contains(plan, "ix_transferhistory_status_date") {
					t.Fatalf("[%s] %s(n=%d) 严禁误选 ix_transferhistory_status_date，实际计划: %s", stage, tc.name, n, plan)
				}
				if strings.Contains(strings.ToUpper(plan), "SCAN TRANSFERHISTORY") {
					t.Fatalf("[%s] %s(n=%d) 严禁退化为全表扫描，实际计划: %s", stage, tc.name, n, plan)
				}
			}
		}
	}

	assertPlans("before_analyze", false)
	assertPlans("after_analyze", true)
}

func TestIssue337_FindSucceededTransferSrcLatestTimesAndSrcsSemantics(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue337_semantics.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer d.Close()

	// 1. 空输入与纯空白输入边界
	for _, emptyInput := range [][]string{nil, {}, {"", "   ", "\t"}} {
		gotTimes, err := d.FindSucceededTransferSrcLatestTimes(ctx, emptyInput)
		if err != nil || len(gotTimes) != 0 {
			t.Fatalf("空输入 FindSucceededTransferSrcLatestTimes 应返回空 map: err=%v len=%d", err, len(gotTimes))
		}
		gotSrcs, err := d.FindSucceededTransferSrcs(ctx, emptyInput)
		if err != nil || len(gotSrcs) != 0 {
			t.Fatalf("空输入 FindSucceededTransferSrcs 应返回空 map: err=%v len=%d", err, len(gotSrcs))
		}
	}

	baseLocal := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	t1 := baseLocal
	t2 := baseLocal.Add(90 * time.Minute)
	t3UTC := baseLocal.Add(3 * time.Hour).UTC()
	tFailNewer := baseLocal.Add(6 * time.Hour)

	insertRow := func(src string, status any, dateStr string) {
		t.Helper()
		_, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date) VALUES (?, 'local', '/library/out.mkv', 'local', 'copy', '电视剧', 'Sample', ?, ?)`,
			src, status, dateStr,
		)
		if err != nil {
			t.Fatalf("插入记录失败: %v", err)
		}
	}

	// 2. 混合日期格式、同路径多条成功/失败/NULL 记录
	srcMixed := "/inbox/Show.S01E01.mkv"
	insertRow(srcMixed, true, t1.Format("2006-01-02 15:04:05"))
	insertRow(srcMixed, true, t3UTC.Format(time.RFC3339))
	insertRow(srcMixed, true, t2.Format("2006-01-02 15:04:05"))
	insertRow(srcMixed, false, tFailNewer.Format("2006-01-02 15:04:05"))
	insertRow(srcMixed, nil, tFailNewer.Add(time.Hour).Format("2006-01-02 15:04:05"))

	srcFailOnly := "/inbox/Show.S01E02.mkv"
	insertRow(srcFailOnly, false, tFailNewer.Format("2006-01-02 15:04:05"))

	srcNullStatusOnly := "/inbox/Show.S01E03.mkv"
	insertRow(srcNullStatusOnly, nil, tFailNewer.Format("2006-01-02 15:04:05"))

	// 3. 跨批次测试（> 500 条分片边界）：插入 1,150 条（每 10 条中 9 条成功、1 条失败）
	const batchTotal = 1150
	_, err = d.Exec(ctx, `
WITH RECURSIVE seq(i) AS (
  SELECT 1 UNION ALL SELECT i + 1 FROM seq WHERE i < 1150
)
INSERT INTO transferhistory(src, dest, title, type, status, date)
SELECT '/inbox/batch_'||i||'.mkv', '/library/batch_'||i||'.mkv',
       'Batch', '电影', i%10!=0,
       '2026-12-24'||printf(' %02d:%02d:%02d', (i/3600)%24, (i/60)%60, i%60)
FROM seq`)
	if err != nil {
		t.Fatalf("插入跨批次数据失败: %v", err)
	}
	// 对跨越 chunk 边界的一条记录再补一条更晚的成功记录与更晚的失败记录，验证跨批次/同路径归并
	const crossSrc = "/inbox/batch_501.mkv"
	crossLatest := time.Date(2026, 12, 25, 12, 30, 45, 0, time.Local)
	insertRow(crossSrc, true, crossLatest.Format("2006-01-02 15:04:05"))
	insertRow(crossSrc, false, crossLatest.Add(2*time.Hour).Format("2006-01-02 15:04:05"))

	// 构造含重复、空白、非规范路径及未命中路径的查询切片（总数 > 1,150，覆盖至少 3 个 chunk）
	querySrcs := make([]string, 0, batchTotal+16)
	querySrcs = append(querySrcs,
		"  "+srcMixed+"  ",
		"/inbox//sub/../Show.S01E01.mkv",
		srcMixed,
		srcFailOnly,
		srcNullStatusOnly,
		"/inbox/not_exists.mkv",
	)
	for i := 1; i <= batchTotal; i++ {
		querySrcs = append(querySrcs, fmt.Sprintf("/inbox/batch_%d.mkv", i))
	}
	// 末尾再重复一次跨批次路径的非规范写法
	querySrcs = append(querySrcs, "/inbox//batch_501.mkv")

	gotTimes, err := d.FindSucceededTransferSrcLatestTimes(ctx, querySrcs)
	if err != nil {
		t.Fatalf("FindSucceededTransferSrcLatestTimes 失败: %v", err)
	}
	gotSrcs, err := d.FindSucceededTransferSrcs(ctx, querySrcs)
	if err != nil {
		t.Fatalf("FindSucceededTransferSrcs 失败: %v", err)
	}

	wantBatchSucceeded := batchTotal - batchTotal/10 // 1,035
	wantTotal := wantBatchSucceeded + 1              // + srcMixed
	if len(gotTimes) != wantTotal {
		t.Fatalf("FindSucceededTransferSrcLatestTimes 返回数量不符: got=%d want=%d", len(gotTimes), wantTotal)
	}
	if len(gotSrcs) != wantTotal {
		t.Fatalf("FindSucceededTransferSrcs 返回数量不符: got=%d want=%d", len(gotSrcs), wantTotal)
	}

	if ts, ok := gotTimes[NormalizeTransferSrcKey(srcMixed)]; !ok || !ts.Equal(t3UTC) {
		t.Fatalf("混合日期同路径应取最新成功时间 %v（忽略更晚失败与 NULL status），实际 ok=%v ts=%v", t3UTC, ok, ts)
	}
	if ts, ok := gotTimes[NormalizeTransferSrcKey(crossSrc)]; !ok || !ts.Equal(crossLatest) {
		t.Fatalf("跨批次同路径应取最新成功时间 %v，实际 ok=%v ts=%v", crossLatest, ok, ts)
	}
	for _, absent := range []string{srcFailOnly, srcNullStatusOnly, "/inbox/not_exists.mkv", "/inbox/batch_10.mkv", "/inbox/batch_500.mkv"} {
		k := NormalizeTransferSrcKey(absent)
		if _, ok := gotTimes[k]; ok {
			t.Fatalf("非成功/不存在路径 %q 不应出现在 FindSucceededTransferSrcLatestTimes 结果中", absent)
		}
		if gotSrcs[k] {
			t.Fatalf("非成功/不存在路径 %q 不应出现在 FindSucceededTransferSrcs 结果中", absent)
		}
	}
	if !gotSrcs[NormalizeTransferSrcKey(srcMixed)] || !gotSrcs[NormalizeTransferSrcKey(crossSrc)] {
		t.Fatalf("成功路径必须出现在 FindSucceededTransferSrcs 结果中")
	}
}

func TestIssue337_FindSucceededTransferSrcPG17Compat(t *testing.T) {
	latestPG := RebindForDialect(DialectPostgres, buildFindSucceededTransferSrcLatestTimesSQL(3))
	wantLatestPG := `SELECT COALESCE(src, ''), status, COALESCE(date, '') FROM transferhistory WHERE src IN ($1,$2,$3)`
	if latestPG != wantLatestPG {
		t.Fatalf("FindSucceededTransferSrcLatestTimes PG17 SQL 重写不符:\ngot:  %s\nwant: %s", latestPG, wantLatestPG)
	}

	srcsPG := RebindForDialect(DialectPostgres, buildFindSucceededTransferSrcsSQL(3))
	wantSrcsPG := `SELECT COALESCE(src, ''), status FROM transferhistory WHERE src IN ($1,$2,$3)`
	if srcsPG != wantSrcsPG {
		t.Fatalf("FindSucceededTransferSrcs PG17 SQL 重写不符:\ngot:  %s\nwant: %s", srcsPG, wantSrcsPG)
	}

	for _, sqlStr := range []string{latestPG, srcsPG} {
		upper := strings.ToUpper(sqlStr)
		if strings.Contains(upper, "GROUP BY") {
			t.Fatalf("PG17 查询不应包含 GROUP BY: %s", sqlStr)
		}
		if strings.Contains(sqlStr, "+status") || strings.Contains(upper, "WHERE STATUS") {
			t.Fatalf("PG17 查询不应含非标准 boolean 算术或低选择性 status WHERE 条件: %s", sqlStr)
		}
	}
}
