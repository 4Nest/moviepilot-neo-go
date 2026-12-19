package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestOfflineTaskTrackMigrationAndCRUD(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "offline_track.db")
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	// 1. 模拟旧版无 file_id 列的 offline_task_track 表，验证幂等增量迁移补列与索引
	if _, err := d.Exec(ctx, `DROP TABLE IF EXISTS offline_task_track`); err != nil {
		t.Fatalf("删除初始化表失败: %v", err)
	}
	if _, err := d.Exec(ctx, `CREATE TABLE offline_task_track (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		storage_slug TEXT NOT NULL,
		info_hash TEXT NOT NULL,
		name TEXT DEFAULT '',
		wp_path_id TEXT DEFAULT '',
		target_cid TEXT DEFAULT '',
		status TEXT DEFAULT '',
		percent REAL DEFAULT 0,
		transfer_state TEXT NOT NULL DEFAULT 'pending',
		retries INTEGER NOT NULL DEFAULT 0,
		last_error TEXT DEFAULT '',
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(storage_slug, info_hash)
	)`); err != nil {
		t.Fatalf("构造旧版表失败: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("首次增量迁移失败: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("重复增量迁移应幂等通过: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	oldTime := now.Add(-10 * 24 * time.Hour)

	// 2. 写入 4 条不同状态记录，验证 file_id、CountActive、ListByState、UpdateState
	records := []OfflineTaskTrackRecord{
		{
			StorageSlug: "u115", InfoHash: "AAAA1111", Name: "Demo.Movie.2025",
			FileID: "fid-1001", WPPathID: "wp-500", TargetCID: "cid-600",
			Status: "1", Percent: 45.5, TransferState: "pending", UpdatedAt: now,
		},
		{
			StorageSlug: "u115", InfoHash: "bbbb2222", Name: "Demo.Show.S01",
			FileID: "fid-1002", WPPathID: "wp-500",
			Status: "2", Percent: 100, TransferState: "transferred", UpdatedAt: oldTime,
		},
		{
			StorageSlug: "u115", InfoHash: "cccc3333", Name: "Demo.Skipped",
			Status: "2", Percent: 100, TransferState: "skipped", LastError: "无规则", UpdatedAt: now,
		},
		{
			StorageSlug: "u115", InfoHash: "dddd4444", Name: "Demo.Failed",
			Status: "-1", Percent: 0, TransferState: "failed", Retries: 3, LastError: "超时", UpdatedAt: now,
		},
	}
	for _, r := range records {
		if err := d.UpsertOfflineTaskTrack(ctx, r); err != nil {
			t.Fatalf("UpsertOfflineTaskTrack 失败: %v", err)
		}
	}

	activeCnt, err := d.CountActiveOfflineTaskTracks(ctx, "u115")
	if err != nil || activeCnt != 1 {
		t.Fatalf("CountActiveOfflineTaskTracks 期望 1，实际 cnt=%d err=%v", activeCnt, err)
	}

	got, err := d.GetOfflineTaskTrack(ctx, "u115", "aaaa1111")
	if err != nil || got == nil || got.FileID != "fid-1001" || got.WPPathID != "wp-500" {
		t.Fatalf("GetOfflineTaskTrack 字段回读异常: got=%+v err=%v", got, err)
	}

	byID, err := d.GetOfflineTaskTrackByID(ctx, got.ID)
	if err != nil || byID == nil || byID.InfoHash != "aaaa1111" {
		t.Fatalf("GetOfflineTaskTrackByID 异常: byID=%+v err=%v", byID, err)
	}

	pendingList, err := d.ListOfflineTaskTracksByState(ctx, "u115", []string{"pending"}, 20)
	if err != nil || len(pendingList) != 1 || pendingList[0].InfoHash != "aaaa1111" {
		t.Fatalf("ListOfflineTaskTracksByState 异常: list=%+v err=%v", pendingList, err)
	}

	if err := d.UpdateOfflineTaskTrackState(ctx, "u115", "dddd4444", "pending", "", 0, "fid-4444", "wp-999"); err != nil {
		t.Fatalf("UpdateOfflineTaskTrackState 失败: %v", err)
	}
	reloaded, _ := d.GetOfflineTaskTrack(ctx, "u115", "dddd4444")
	if reloaded == nil || reloaded.TransferState != "pending" || reloaded.Retries != 0 || reloaded.FileID != "fid-4444" || reloaded.WPPathID != "wp-999" {
		t.Fatalf("UpdateOfflineTaskTrackState 未生效: %+v", reloaded)
	}

	// 3. Prune 仅清理超期终态，不碰 pending
	cutoff := now.Add(-24 * time.Hour)
	pruned, err := d.PruneOfflineTaskTracks(ctx, "u115", []string{"transferred", "skipped", "failed"}, &cutoff)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneOfflineTaskTracks(stale) 期望清理 1 条，实际 pruned=%d err=%v", pruned, err)
	}

	// 4. DeleteOfflineTaskTrack 按 ID 单条删除
	deletedRec, err := d.DeleteOfflineTaskTrack(ctx, got.ID)
	if err != nil || deletedRec == nil || deletedRec.InfoHash != "aaaa1111" {
		t.Fatalf("DeleteOfflineTaskTrack 失败: rec=%+v err=%v", deletedRec, err)
	}
	if check, _ := d.GetOfflineTaskTrackByID(ctx, got.ID); check != nil {
		t.Fatalf("删除后仍查到记录: %+v", check)
	}
}
