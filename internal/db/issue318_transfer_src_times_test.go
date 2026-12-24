package db_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestIssue318_FindSucceededTransferSrcLatestTimes(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue318_src_times.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer d.Close()

	baseLocal := time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)
	tOlder := baseLocal
	tLatest := baseLocal.Add(2 * time.Hour)
	tFailedNewer := baseLocal.Add(5 * time.Hour)
	tRFC3339 := baseLocal.Add(3 * time.Hour).UTC()

	srcMulti := "/downloads/watch/Sample.Show.S01E01.mkv"
	srcMixedFormat := "/downloads/watch/Sample.Show.S01E02.mkv"
	srcFailedOnly := "/downloads/watch/Sample.Show.S01E03.mkv"
	srcInvalidOnly := "/downloads/watch/Sample.Show.S01E04.mkv"
	srcValidPlusInvalid := "/downloads/watch/Sample.Show.S01E05.mkv"

	insertRow := func(src string, status bool, dateStr string) {
		t.Helper()
		_, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date) VALUES (?, 'local', '/library/tv/Sample.mkv', 'local', 'copy', '电视剧', 'Sample Show', ?, ?)`,
			src, status, dateStr,
		)
		if err != nil {
			t.Fatalf("插入 transferhistory 失败: %v", err)
		}
	}

	// 1. 同一 src 多条成功记录 + 一条更晚的失败记录：必须取成功记录中的最新时间，忽略失败记录
	insertRow(srcMulti, true, tOlder.Format("2006-01-02 15:04:05"))
	insertRow(srcMulti, true, tLatest.Format("2006-01-02 15:04:05"))
	insertRow(srcMulti, false, tFailedNewer.Format("2006-01-02 15:04:05"))

	// 2. 同一 src 混合无时区本地时间与 RFC3339 带时区时间：按真实时间点比较取最新
	insertRow(srcMixedFormat, true, tLatest.Format("2006-01-02 15:04:05"))
	insertRow(srcMixedFormat, true, tRFC3339.Format(time.RFC3339))

	// 3. 仅有失败记录：不计入
	insertRow(srcFailedOnly, false, tFailedNewer.Format("2006-01-02 15:04:05"))

	// 4. 仅有空日期或非法日期的成功记录：不返回有效时间
	insertRow(srcInvalidOnly, true, "")
	insertRow(srcInvalidOnly, true, "not-a-valid-timestamp")

	// 5. 同时存在合法日期和空/非法日期的成功记录：忽略异常日期，返回合法日期
	insertRow(srcValidPlusInvalid, true, "")
	insertRow(srcValidPlusInvalid, true, "zzz-invalid-date")
	insertRow(srcValidPlusInvalid, true, tOlder.Format("2006-01-02 15:04:05"))

	got, err := d.FindSucceededTransferSrcLatestTimes(ctx, []string{
		srcMulti,
		srcMixedFormat,
		srcFailedOnly,
		srcInvalidOnly,
		srcValidPlusInvalid,
		"/downloads/watch/NonExistent.S01E99.mkv",
	})
	if err != nil {
		t.Fatalf("FindSucceededTransferSrcLatestTimes 失败: %v", err)
	}

	if ts, ok := got[db.NormalizeTransferSrcKey(srcMulti)]; !ok || !ts.Equal(tLatest) {
		t.Fatalf("同一 src 多条记录应取最新成功时间 %v（忽略更晚失败记录），实际 ok=%v ts=%v", tLatest, ok, ts)
	}
	if ts, ok := got[db.NormalizeTransferSrcKey(srcMixedFormat)]; !ok || !ts.Equal(tRFC3339) {
		t.Fatalf("混合本地时间与 RFC3339 应按真实时间点取最新 %v，实际 ok=%v ts=%v", tRFC3339, ok, ts)
	}
	if _, ok := got[db.NormalizeTransferSrcKey(srcFailedOnly)]; ok {
		t.Fatalf("仅失败记录不应出现在结果中")
	}
	if _, ok := got[db.NormalizeTransferSrcKey(srcInvalidOnly)]; ok {
		t.Fatalf("仅空/非法日期记录不应返回有效时间")
	}
	if ts, ok := got[db.NormalizeTransferSrcKey(srcValidPlusInvalid)]; !ok || !ts.Equal(tOlder) {
		t.Fatalf("同时含非法日期与合法日期时应取合法日期 %v，实际 ok=%v ts=%v", tOlder, ok, ts)
	}
}

func TestIssue318_FindSucceededTransferSrcLatestTimesPGSQLCompat(t *testing.T) {
	// 验证 SQL 模板经 PostgreSQL 方言占位符重写后无 GROUP BY 强类型歧义，占位符顺序正确
	rawSQL := `SELECT COALESCE(src, ''), COALESCE(date, '') FROM transferhistory WHERE status = ? AND src IN (?,?)`
	pgSQL := db.RebindForDialect(db.DialectPostgres, rawSQL)
	want := `SELECT COALESCE(src, ''), COALESCE(date, '') FROM transferhistory WHERE status = $1 AND src IN ($2,$3)`
	if pgSQL != want {
		t.Fatalf("PostgreSQL SQL 重写不符:\ngot:  %s\nwant: %s", pgSQL, want)
	}
	if strings.Contains(strings.ToUpper(pgSQL), "GROUP BY") {
		t.Fatalf("查询不应依赖对 VARCHAR date 的 GROUP BY/MAX 字符串排序: %s", pgSQL)
	}
}

func TestIssue318_ParseTransferHistoryDate(t *testing.T) {
	localWant := time.Date(2026, 12, 24, 22, 58, 33, 0, time.Local)
	if got, ok := db.ParseTransferHistoryDate("2026-12-24 22:58:33"); !ok || !got.Equal(localWant) {
		t.Fatalf("无时区本地时间解析失败: ok=%v got=%v want=%v", ok, got, localWant)
	}

	rfcWant := time.Date(2026, 12, 24, 14, 58, 33, 0, time.UTC)
	if got, ok := db.ParseTransferHistoryDate("2026-12-24T22:58:33+08:00"); !ok || !got.Equal(rfcWant) {
		t.Fatalf("带时区 RFC3339 解析失败: ok=%v got=%v want=%v", ok, got, rfcWant)
	}

	for _, bad := range []string{"", "   ", "invalid-date", "2026/99/99"} {
		if got, ok := db.ParseTransferHistoryDate(bad); ok || !got.IsZero() {
			t.Fatalf("非法日期 %q 应解析失败，实际 ok=%v got=%v", bad, ok, got)
		}
	}
}
