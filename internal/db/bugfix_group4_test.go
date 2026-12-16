package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bug257Gate struct {
	entered chan struct{}
	release chan struct{}
	armed   atomic.Bool
}

type bug257Driver struct {
	mu   sync.Mutex
	base driver.Driver
	gate *bug257Gate
}

func (d *bug257Driver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &bug257Conn{Conn: c, gate: d.gate}, nil
}

type bug257Conn struct {
	driver.Conn
	gate *bug257Gate
}

func (c *bug257Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.gate != nil && strings.Contains(query, `INSERT INTO "user"`) && strings.Contains(query, `RETURNING id`) {
		if c.gate.armed.CompareAndSwap(true, false) {
			close(c.gate.entered)
			<-c.gate.release
		}
		// 在 SQLite 底层把 $1..$10 转回 ? 以模拟 Postgres RETURNING 写路径
		sqlQuery := query
		for i := 10; i >= 1; i-- {
			sqlQuery = strings.ReplaceAll(sqlQuery, fmt.Sprintf("$%d", i), "?")
		}
		if qc, ok := c.Conn.(driver.QueryerContext); ok {
			return qc.QueryContext(ctx, sqlQuery, args)
		}
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *bug257Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

var bug257DriverSeq atomic.Int64

// BUG-257：QueryRowWrite 不得在写入提交前清缓存，且缓存代数 CAS 保护并发读不得把旧用户快照永久写回。
func TestBUG257_QueryRowWriteAndCacheGenPreventsStaleUserSnapshot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "bug257.db")

	// 先用标准 SQLite 初始化表结构
	initDB, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open initDB 失败: %v", err)
	}
	if err := initDB.Close(); err != nil {
		t.Fatal(err)
	}

	baseDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	baseDrv := baseDB.Driver()
	_ = baseDB.Close()

	gate := &bug257Gate{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	gate.armed.Store(true)

	drvName := fmt.Sprintf("bug257_pg_emul_%d", bug257DriverSeq.Add(1))
	sql.Register(drvName, &bug257Driver{base: baseDrv, gate: gate})

	writePool, err := sql.Open(drvName, dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	writePool.SetMaxOpenConns(1)
	defer writePool.Close()

	readPool, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer readPool.Close()

	d := &DB{
		Dialect:   DialectPostgres,
		WritePool: writePool,
		ReadPool:  readPool,
	}

	// 1. 预热空用户缓存
	if cnt, err := d.CountUsers(ctx); err != nil || cnt != 0 {
		t.Fatalf("初始 CountUsers 应为 0: cnt=%d err=%v", cnt, err)
	}

	// 2. 启动 PG 路径 CreateUser（在 INSERT RETURNING 提交前阻塞）
	createDone := make(chan error, 1)
	go func() {
		_, cerr := d.CreateUser(ctx, &User{
			Name:           "alice",
			HashedPassword: "hash",
			IsActive:       true,
		})
		createDone <- cerr
	}()

	// 等待进入 QueryRowWrite 底层写路径
	<-gate.entered

	// 3. 在写入提交前并发触发读缓存加载（强行制造写中 miss 回填旧空快照）
	d.userCache.Store(nil)
	if cnt, err := d.CountUsers(ctx); err != nil || cnt != 0 {
		t.Fatalf("写提交前并发读应读到 0: cnt=%d err=%v", cnt, err)
	}
	if d.userCache.Load() == nil {
		t.Fatalf("写提交前并发读应已加载旧空快照到缓存")
	}

	// 4. 释放写提交并等待 CreateUser 完成
	close(gate.release)
	if err := <-createDone; err != nil {
		t.Fatalf("CreateUser 失败: %v", err)
	}

	// 5. 写完成后缓存必须已被失效且代数递增，GetUserByName 必须立即可见新用户
	got, err := d.GetUserByName(ctx, "alice")
	if err != nil {
		t.Fatalf("GetUserByName 失败: %v", err)
	}
	if got == nil || got.Name != "alice" || got.ID <= 0 {
		t.Fatalf("BUG-257 回归：写提交后 GetUserByName 返回空或错误用户: %+v", got)
	}
	if cnt, err := d.CountUsers(ctx); err != nil || cnt != 1 {
		t.Fatalf("BUG-257 回归：写提交后 CountUsers 期望 1，实际=%d err=%v", cnt, err)
	}

	// 6. 验证代数保护：如果在 loadUserSnapshot 期间发生写失效，旧快照绝不会覆盖新缓存
	genBefore := d.userCacheGen.Load()
	d.invalidateUserCache()
	if d.userCacheGen.Load() <= genBefore {
		t.Fatalf("invalidateUserCache 必须单调递增 userCacheGen")
	}
}

// BUG-258：CountMediaServerItems 对无 tmdbid 条目必须按规范化 type+title+year 去重，不得合并跨年份同名独立电影。
func TestBUG258_CountMediaServerItemsDistinguishesYearsWithoutTMDB(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	rows := []struct {
		server, itemID, itemType, title, year string
		tmdbID                                int
	}{
		{"emby-1", "m1", "电影", "Same Title", "2000", 0},
		{"emby-1", "m2", "电影", "Same Title", "2020", 0},
		{"emby-1", "m3", "电影", "Known Film", "2022", 12345},
		// 多服务器同片同年份无 tmdb 仍应去重为 1 部
		{"emby-1", "m4", "movie", "Shared Indie", "2019", 0},
		{"plex-1", "m5", "电影", "Shared Indie", "2019", 0},
		// 同名不同年份电视剧也不应合并
		{"emby-1", "t1", "电视剧", "Classic Show", "1995", 0},
		{"emby-1", "t2", "tv", "Classic Show", "2024", 0},
	}
	for _, r := range rows {
		if _, err := d.Exec(ctx,
			`INSERT INTO mediaserveritem (server, item_id, item_type, title, year, tmdbid) VALUES (?, ?, ?, ?, ?, ?)`,
			r.server, r.itemID, r.itemType, r.title, r.year, r.tmdbID,
		); err != nil {
			t.Fatal(err)
		}
	}

	movies, tvs, err := d.CountMediaServerItems(ctx)
	if err != nil {
		t.Fatalf("CountMediaServerItems 失败: %v", err)
	}
	if movies != 4 || tvs != 2 {
		t.Fatalf("BUG-258 回归：期望 movies=4, tvs=2，实际 movies=%d, tvs=%d", movies, tvs)
	}
}

// BUG-259：RecordSchedulerHistory 在裁剪失败时不得静默吞错，必须返回结构化 *SchedulerHistoryPruneError 明确区分写入已成功。
func TestBUG259_RecordSchedulerHistorySurfacesPruneFailure(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 注入 BEFORE DELETE 失败触发器模拟裁剪失败
	if _, err := d.Exec(ctx, `
		CREATE TRIGGER block_sched_delete
		BEFORE DELETE ON schedulerhistory
		BEGIN
			SELECT RAISE(FAIL, 'prune blocked by trigger');
		END
	`); err != nil {
		t.Fatal(err)
	}

	var pruneErrCount int
	for i := 1; i <= 7; i++ {
		err := d.RecordSchedulerHistory(ctx, SchedulerHistoryRecord{
			JobID:      "job-a",
			Name:       "Job A",
			Success:    true,
			FinishedAt: fmt.Sprintf("2026-12-16 10:00:%02d", i),
		}, 5)
		if i > 5 {
			var pruneErr *SchedulerHistoryPruneError
			if !errors.As(err, &pruneErr) {
				t.Fatalf("BUG-259 回归：第 %d 次写入超出 keepPerJob=5 且 DELETE 失败，期望 *SchedulerHistoryPruneError，实际=%v", i, err)
			}
			if pruneErr.JobID != "job-a" || pruneErr.KeepPerJob != 5 || !strings.Contains(pruneErr.Error(), "prune blocked") {
				t.Fatalf("SchedulerHistoryPruneError 详情不符: %+v", pruneErr)
			}
			pruneErrCount++
		}
	}
	if pruneErrCount != 2 {
		t.Fatalf("期望捕获 2 次裁剪失败错误，实际=%d", pruneErrCount)
	}

	// 验证 INSERT 记录本身已落盘（共 7 行）
	var cnt int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM schedulerhistory WHERE job_id = ?`, "job-a").Scan(&cnt); err != nil || cnt != 7 {
		t.Fatalf("裁剪失败前已 INSERT 的记录应保留，期望 7 行，实际=%d err=%v", cnt, err)
	}

	// 移除触发器后下次记录应成功裁剪到 5 行并返回 nil
	if _, err := d.Exec(ctx, `DROP TRIGGER block_sched_delete`); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordSchedulerHistory(ctx, SchedulerHistoryRecord{
		JobID:      "job-a",
		Name:       "Job A",
		Success:    true,
		FinishedAt: "2026-12-16 10:00:08",
	}, 5); err != nil {
		t.Fatalf("移除触发器后 RecordSchedulerHistory 应成功: %v", err)
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM schedulerhistory WHERE job_id = ?`, "job-a").Scan(&cnt); err != nil || cnt != 5 {
		t.Fatalf("裁剪恢复后应精确保留 5 行，实际=%d err=%v", cnt, err)
	}
}

// BUG-265：transferhistory 存量英文/别名 type（tv/TV/movie/Movie/动漫）在月统计与防重 presence 查询中必须统一归一化。
func TestBUG265_TransferHistoryNormalizesLegacyEnglishTypes(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	inserts := []struct {
		src, dest, mtype, title, seasons, episodes string
		tmdbID                                     int
	}{
		{"/dl/a1.mkv", "/lib/a1.mkv", "tv", "Legacy Show A", "S01", "E01", 9001},
		{"/dl/b1.mkv", "/lib/b1.mkv", "电视剧", "Legacy Show B", "S01", "E02", 9002},
		{"/dl/c1.mkv", "/lib/c1.mkv", "动漫", "Legacy Anime C", "S01", "E03", 9004},
		{"/dl/m1.mkv", "/lib/m1.mkv", "Movie", "Legacy Movie M", "", "", 9003},
	}
	for _, it := range inserts {
		if _, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, dest, mode, type, title, tmdbid, seasons, episodes, status, date)
			 VALUES (?, ?, 'move', ?, ?, ?, ?, ?, ?, ?)`,
			it.src, it.dest, it.mtype, it.title, it.tmdbID, it.seasons, it.episodes, true, nowStr,
		); err != nil {
			t.Fatal(err)
		}
	}

	stats, err := d.GetMonthlyTransferStats(ctx)
	if err != nil {
		t.Fatalf("GetMonthlyTransferStats 失败: %v", err)
	}
	if stats.MovieCount != 1 || stats.TVCount != 3 || stats.EpisodeCount != 3 {
		t.Fatalf("BUG-265 回归：期望 Movie=1, TV=3, Episode=3，实际=%+v", stats)
	}

	since := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		tmdbID int
		mtype  domain.MediaType
		wantEp int
	}{
		{9001, domain.MediaTypeTV, 1},
		{9004, domain.MediaTypeTV, 3},
		{9003, domain.MediaTypeMovie, 0},
	} {
		anyRes, err := d.QueryAnySuccessfulTransferPresence(ctx, tc.mtype, tc.tmdbID)
		if err != nil || !anyRes.HasRows {
			t.Fatalf("BUG-265 回归：QueryAnySuccessfulTransferPresence(%v,%d) 未命中: res=%+v err=%v", tc.mtype, tc.tmdbID, anyRes, err)
		}
		recentRes, err := d.QueryRecentTransferPresence(ctx, tc.mtype, tc.tmdbID, since)
		if err != nil || !recentRes.HasRows {
			t.Fatalf("BUG-265 回归：QueryRecentTransferPresence(%v,%d) 未命中: res=%+v err=%v", tc.mtype, tc.tmdbID, recentRes, err)
		}
		if tc.mtype == domain.MediaTypeMovie && (!anyRes.MovieExists || !recentRes.MovieExists) {
			t.Fatalf("电影防重应标记 MovieExists=true: any=%+v recent=%+v", anyRes, recentRes)
		}
		if tc.mtype == domain.MediaTypeTV {
			if len(anyRes.SeasonEpisodes[1]) != 1 || anyRes.SeasonEpisodes[1][0] != tc.wantEp {
				t.Fatalf("剧集防重季集不符: tmdb=%d got=%v wantEp=%d", tc.tmdbID, anyRes.SeasonEpisodes, tc.wantEp)
			}
		}
	}
}

// BUG-266：ListLatestSiteUserData 外层必须过滤 err_msg，防止同日后续失败刷新行遮蔽早先的有效成功快照。
func TestBUG266_ListLatestSiteUserDataIgnoresSameDayFailedRow(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 同日 10:00 成功快照
	if _, err := d.Exec(ctx,
		`INSERT INTO siteuserdata (domain, name, username, upload, download, ratio, err_msg, updated_day, updated_time)
		 VALUES ('s1.example.com', 'Site1', 'alice', 1234.5, 100.0, 12.345, '', '2026-12-16', '10:00:00')`,
	); err != nil {
		t.Fatal(err)
	}
	// 同日 11:00 失败刷新行（时间更晚、id 更大）
	if _, err := d.Exec(ctx,
		`INSERT INTO siteuserdata (domain, name, username, upload, download, ratio, err_msg, updated_day, updated_time)
		 VALUES ('s1.example.com', 'Site1', 'alice', 0, 0, 0, 'cookie expired', '2026-12-16', '11:00:00')`,
	); err != nil {
		t.Fatal(err)
	}

	rows, err := d.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListLatestSiteUserData 失败: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("期望返回 1 条站点最新快照，实际=%d", len(rows))
	}
	got := rows[0]
	if got.Upload != 1234.5 || got.ErrMsg != "" || got.UpdatedTime != "10:00:00" {
		t.Fatalf("BUG-266 回归：应返回同日 10:00 有效成功快照，实际=%+v", got)
	}
}
