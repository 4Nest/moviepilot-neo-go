package db

import (
	"context"
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func openGroup5TestDB(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "group5.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// TestBug078And108_PaginationOverflowSafe 验证极大 page 乘法溢出时不返回 500/SQL 错误，而是安全返回空页。
func TestBug078And108_PaginationOverflowSafe(t *testing.T) {
	ctx := context.Background()
	d := openGroup5TestDB(t)

	// 预置各表 1 条记录，确保正常分页可查出，溢出分页返回空列表且 err==nil
	if _, err := d.Exec(ctx, `INSERT INTO transferhistory (src, dest, title, status, date) VALUES ('/a.mkv','/b.mkv','Dune',1,'2026-12-16 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO downloadhistory (path, type, title, date) VALUES ('/dl/a','电影','Dune','2026-12-16 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO subscribehistory (name, type, date) VALUES ('Dune','电影','2026-12-16 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertMessage(ctx, &MessageRow{Title: "hello", Text: "world", UserID: "alice"}); err != nil {
		t.Fatal(err)
	}

	overflowPage := math.MaxInt

	thList, total, err := d.ListTransferHistory(ctx, "", nil, overflowPage, 200)
	if err != nil || len(thList) != 0 || total != 1 {
		t.Fatalf("ListTransferHistory 溢出分页异常: len=%d total=%d err=%v", len(thList), total, err)
	}

	dlList, err := d.ListDownloadHistory(ctx, overflowPage, 200)
	if err != nil || len(dlList) != 0 {
		t.Fatalf("ListDownloadHistory 溢出分页异常: len=%d err=%v", len(dlList), err)
	}

	subList, err := d.ListSubscribeHistory(ctx, "", overflowPage, 200)
	if err != nil || len(subList) != 0 {
		t.Fatalf("ListSubscribeHistory 溢出分页异常: len=%d err=%v", len(subList), err)
	}

	msgList, err := d.ListMessages(ctx, overflowPage, 200)
	if err != nil || len(msgList) != 0 {
		t.Fatalf("ListMessages 溢出分页异常: len=%d err=%v", len(msgList), err)
	}

	userMsgList, err := d.ListMessagesForUser(ctx, "alice", "1", overflowPage, 200)
	if err != nil || len(userMsgList) != 0 {
		t.Fatalf("ListMessagesForUser 溢出分页异常: len=%d err=%v", len(userMsgList), err)
	}
}

// TestBug138_StrmMediaInfoStatusIsolatedByStorageSlug 验证不同云盘相同 media_rel_path 绝不跨云盘继承 ready 状态。
func TestBug138_StrmMediaInfoStatusIsolatedByStorageSlug(t *testing.T) {
	ctx := context.Background()
	d := openGroup5TestDB(t)

	// 1. 仅写入 u115 的 MediaInfo ready 缓存（pick_code 为空以命中同 relPath 场景）
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "key-u115-1",
		MediaRelPath: "Movies/Dune (2021)/Dune.mkv",
		PickCode:     "",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. 插入 u139 的 STRM 记录（相同 media_rel_path、空 pick_code）
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm-u139/Movies/Dune (2021)/Dune.strm",
		MediaRelPath: "Movies/Dune (2021)/Dune.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "u139-file-1",
		CloudPath:    "/Movies/Dune (2021)/Dune.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. 批量写入另一条 u139 STRM 记录
	if err := d.UpsertStrmRecordsBatch(ctx, []*domain.StrmRecord{{
		StrmPath:     "/strm-u139-b/Movies/Dune (2021)/Dune.strm",
		MediaRelPath: "Movies/Dune (2021)/Dune.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "u139-file-2",
		CloudPath:    "/Movies/Dune (2021)/Dune.mkv",
	}}); err != nil {
		t.Fatal(err)
	}

	// 4. u139 的两条记录必须均为 pending，绝不能继承 u115 的 ready
	ready, pending, failed, err := d.CountStrmRecordMediaInfoStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ready != 0 || pending != 2 || failed != 0 {
		t.Fatalf("u139 不应继承 u115 ready 状态: ready=%d pending=%d failed=%d", ready, pending, failed)
	}

	// 5. 同云盘 u115 写入新记录应正常继承 ready
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm-u115/Movies/Dune (2021)/Dune.strm",
		MediaRelPath: "Movies/Dune (2021)/Dune.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc1",
		CloudPath:    "/Movies/Dune (2021)/Dune.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	ready, pending, failed, err = d.CountStrmRecordMediaInfoStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ready != 1 || pending != 2 || failed != 0 {
		t.Fatalf("u115 应继承自身 ready 状态: ready=%d pending=%d failed=%d", ready, pending, failed)
	}
}

// TestBug187_CloudFileCacheSubtreeRenameAndDelete 验证事务化子树前缀重命名与子树删除（含中文路径、兄弟前缀隔离、跨存储隔离）。
func TestBug187_CloudFileCacheSubtreeRenameAndDelete(t *testing.T) {
	ctx := context.Background()
	d := openGroup5TestDB(t)

	seed := []CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "dir-old", ParentCID: "0", CloudPath: "/影视/旧目录", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "child-1", ParentCID: "dir-old", CloudPath: "/影视/旧目录/S01/ep01.mkv", IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "child-2", ParentCID: "dir-old", CloudPath: "/影视/旧目录/ep02.mkv", IsDir: false},
		// 同前缀但非子目录的兄弟节点，绝不能被误改或误删
		{StorageSlug: "u115", RemoteFileID: "sibling", ParentCID: "0", CloudPath: "/影视/旧目录2/keep.mkv", IsDir: false},
		// 另一存储的同名目录，绝不能被误改或误删
		{StorageSlug: "u139", RemoteFileID: "other-cloud", ParentCID: "0", CloudPath: "/影视/旧目录/other.mkv", IsDir: false},
		// 待删除子树
		{StorageSlug: "u115", RemoteFileID: "dir-gone", ParentCID: "0", CloudPath: "/Gone", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "gone-child", ParentCID: "dir-gone", CloudPath: "/Gone/sub/ep.mkv", IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "gone-sib", ParentCID: "0", CloudPath: "/Gone2/keep.mkv", IsDir: false},
	}
	if err := d.UpsertCloudFileCacheBatch(ctx, seed); err != nil {
		t.Fatal(err)
	}

	// 1. 事务化重命名目录前缀（测试尾斜杠兼容与中文字符）
	if err := d.RenameCloudFileCachePathPrefix(ctx, "u115", "/影视/旧目录/", "/影视/新目录"); err != nil {
		t.Fatalf("RenameCloudFileCachePathPrefix 失败: %v", err)
	}

	if rec, _ := d.GetCloudFileCacheByPath(ctx, "u115", "/影视/旧目录/S01/ep01.mkv"); rec != nil {
		t.Fatalf("旧后代路径仍存在: %+v", rec)
	}
	if rec, err := d.GetCloudFileCacheByPath(ctx, "u115", "/影视/新目录"); err != nil || rec == nil || rec.RemoteFileID != "dir-old" {
		t.Fatalf("目录节点本身未更新: rec=%+v err=%v", rec, err)
	}
	if rec, err := d.GetCloudFileCacheByPath(ctx, "u115", "/影视/新目录/S01/ep01.mkv"); err != nil || rec == nil || rec.RemoteFileID != "child-1" {
		t.Fatalf("深层后代路径未更新: rec=%+v err=%v", rec, err)
	}
	if rec, err := d.GetCloudFileCacheByPath(ctx, "u115", "/影视/新目录/ep02.mkv"); err != nil || rec == nil || rec.RemoteFileID != "child-2" {
		t.Fatalf("直接子文件未更新: rec=%+v err=%v", rec, err)
	}
	if rec, _ := d.GetCloudFileCacheByPath(ctx, "u115", "/影视/旧目录2/keep.mkv"); rec == nil {
		t.Fatalf("相似前缀兄弟路径被误改")
	}
	if rec, _ := d.GetCloudFileCacheByPath(ctx, "u139", "/影视/旧目录/other.mkv"); rec == nil {
		t.Fatalf("其他存储同路径被误改")
	}

	// 2. 事务化删除子树
	if err := d.DeleteCloudFileCacheSubtree(ctx, "u115", "/Gone"); err != nil {
		t.Fatalf("DeleteCloudFileCacheSubtree 失败: %v", err)
	}
	if rec, _ := d.GetCloudFileCacheByID(ctx, "u115", "dir-gone"); rec != nil {
		t.Fatalf("目录节点未被删除: %+v", rec)
	}
	if rec, _ := d.GetCloudFileCacheByID(ctx, "u115", "gone-child"); rec != nil {
		t.Fatalf("后代幽灵节点未被删除: %+v", rec)
	}
	if rec, _ := d.GetCloudFileCacheByID(ctx, "u115", "gone-sib"); rec == nil {
		t.Fatalf("相似前缀兄弟节点被误删")
	}
}

// TestBug134_DBEmbyDeleteConfirmAtomicClaim 验证 DB 层原子 pending -> executing 占位在高并发下仅允许一次成功。
func TestBug134_DBEmbyDeleteConfirmAtomicClaim(t *testing.T) {
	ctx := context.Background()
	d := openGroup5TestDB(t)

	id, err := d.CreateEmbyDeleteConfirm(ctx, &EmbyDeleteConfirmRecord{
		ServerName: "emby",
		ItemID:     "100",
		ItemName:   "Test",
		StrmPath:   "/strm/Test.strm",
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	var claimed atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, cerr := d.ClaimEmbyDeleteConfirm(ctx, id, "pending", "executing")
			if cerr == nil && ok {
				claimed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if claimed.Load() != 1 {
		t.Fatalf("并发原子 ClaimEmbyDeleteConfirm 应仅成功 1 次，实际=%d", claimed.Load())
	}
	if err := d.UpdateEmbyDeleteConfirmStatus(ctx, id, "executing", ""); err != ErrEmbyDeleteConfirmNotPending {
		t.Fatalf("已非 pending 记录再次进入 executing 应返回 ErrEmbyDeleteConfirmNotPending，实际=%v", err)
	}
}
