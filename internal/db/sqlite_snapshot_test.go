package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestSQLiteReadPoolNoStaleSnapshotAfterCancel 回归 Issue #34：
// 验证高频并发读查询在请求 ctx 被取消/超时中断后，SQLite ReadPool 连接不会泄漏未 finalize 的语句、
// 不会钉死在旧 WAL 读快照导致并发请求交替返回新旧数据，且 WAL checkpoint 可无阻塞截断。
func TestSQLiteReadPoolNoStaleSnapshotAfterCancel(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "issue34_wal_snapshot.db")
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open SQLite 失败: %v", err)
	}
	defer d.Close()

	// 1. 写入初始 1 条站点统计（模拟 10:00:11 的旧数据）
	if err := d.RecordSiteStatistic(ctx, "old.site", true, 1, ""); err != nil {
		t.Fatalf("写入初始统计失败: %v", err)
	}

	// 2. 模拟真实 Web 端切页/轮询取消：8 协程高频触发微秒级超时取消的 ReadPool 查询
	var cancelWg sync.WaitGroup
	for g := 0; g < 8; g++ {
		cancelWg.Add(1)
		go func() {
			defer cancelWg.Done()
			for i := 0; i < 400; i++ {
				qctx, cancel := context.WithTimeout(ctx, time.Duration((i%40)+1)*time.Microsecond)
				rows, qerr := d.Query(qctx, `SELECT id, domain, success, fail, seconds, lst_state, lst_mod_date, note,
					id+1, id+2, id+3, id+4, id+5, id+6, id+7, id+8, id+9, id+10 FROM sitestatistic`)
				if qerr == nil {
					_ = rows.Close()
				}
				cancel()
			}
		}()
	}
	cancelWg.Wait()

	// 3. 批量写入 9 条新站点统计（共 10 条，模拟批量测活完成后的最新状态）
	for i := 0; i < 9; i++ {
		if err := d.RecordSiteStatistic(ctx, fmt.Sprintf("new%d.site", i), true, 1, ""); err != nil {
			t.Fatalf("写入第 %d 条新统计失败: %v", i, err)
		}
	}

	// 4. 64 并发请求 ListSiteStatistics，必须 100% 稳定返回最新 10 条记录
	var (
		mu         sync.Mutex
		staleCount int
		wg         sync.WaitGroup
	)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			list, lerr := d.ListSiteStatistics(ctx)
			if lerr != nil {
				t.Errorf("并发读 #%d 失败: %v", idx, lerr)
				return
			}
			if len(list) != 10 {
				mu.Lock()
				staleCount++
				mu.Unlock()
				t.Errorf("并发读 #%d 返回旧快照: got %d rows, want 10", idx, len(list))
			}
		}(i)
	}
	wg.Wait()
	if staleCount > 0 {
		t.Fatalf("检测到 %d/64 次并发读命中旧 WAL 快照", staleCount)
	}

	// 5. 验证无泄漏读快照阻塞 WAL checkpoint（busy 必须为 0）
	var busy, logFrames, checkpointed int
	if err := d.WritePool.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		t.Fatalf("wal_checkpoint(TRUNCATE) 失败: %v", err)
	}
	if busy != 0 {
		t.Fatalf("存在未释放的 WAL 读快照阻塞 checkpoint: busy=%d log=%d checkpointed=%d", busy, logFrames, checkpointed)
	}
}
