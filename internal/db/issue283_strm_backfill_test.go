package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue283_ListMediaInfoBackfillStrms_IncludeFailed(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "issue283_backfill.db")
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open DB 失败: %v", err)
	}
	defer d.Close()

	records := []*domain.StrmRecord{
		{
			StrmPath:     "/strm/u115/pending.strm",
			MediaRelPath: "Movies/Backfill/pending.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc_pending",
			CloudPath:    "/media/u115/pending.mkv",
		},
		{
			StrmPath:     "/strm/u115/failed.strm",
			MediaRelPath: "Movies/Backfill/failed.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc_failed",
			CloudPath:    "/media/u115/failed.mkv",
		},
		{
			StrmPath:     "/strm/u139/failed_139.strm",
			MediaRelPath: "Movies/Backfill/failed_139.mkv",
			StorageSlug:  "u139",
			RemoteFileID: "fid_139_failed",
			CloudPath:    "/media/u139/failed_139.mkv",
		},
		{
			StrmPath:     "/strm/u115/ready.strm",
			MediaRelPath: "Movies/Backfill/ready.mkv",
			StorageSlug:  "u115",
			PickCode:     "pc_ready",
			CloudPath:    "/media/u115/ready.mkv",
		},
	}
	for _, rec := range records {
		if err := d.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatalf("UpsertStrmRecord 失败: %v", err)
		}
	}

	// 标记 failed 与 ready 状态
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_failed",
		MediaRelPath: "Movies/Backfill/failed.mkv",
		PickCode:     "pc_failed",
		ProbeStatus:  "failed",
		LastError:    "远端文件首段全为零字节 [HTTP 206, bytes_read=4096, head_hex=00000000000000000000000000000000]",
	}); err != nil {
		t.Fatalf("写入 u115 failed MediaInfo 失败: %v", err)
	}
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u139",
		MediaKey:     "file:fid_139_failed",
		MediaRelPath: "Movies/Backfill/failed_139.mkv",
		ProbeStatus:  "failed",
		LastError:    "未识别到有效的视频容器魔数头",
	}); err != nil {
		t.Fatalf("写入 u139 failed MediaInfo 失败: %v", err)
	}
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_ready",
		MediaRelPath: "Movies/Backfill/ready.mkv",
		PickCode:     "pc_ready",
		Container:    "mkv",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatalf("写入 ready MediaInfo 失败: %v", err)
	}

	// 1. 默认（includeFailed=false）仅返回 pending
	onlyPending, err := d.ListMediaInfoBackfillStrms(ctx, false, 20)
	if err != nil {
		t.Fatalf("ListMediaInfoBackfillStrms(false) 失败: %v", err)
	}
	if len(onlyPending) != 1 || onlyPending[0].PickCode != "pc_pending" {
		t.Fatalf("includeFailed=false 应仅返回 1 条 pending 记录，实际=%+v", onlyPending)
	}

	// 2. includeFailed=true 应返回 pending + failed（排除 ready）
	withFailed, err := d.ListMediaInfoBackfillStrms(ctx, true, 20)
	if err != nil {
		t.Fatalf("ListMediaInfoBackfillStrms(true) 失败: %v", err)
	}
	if len(withFailed) != 3 {
		t.Fatalf("includeFailed=true 应返回 3 条记录（1 pending + 2 failed），实际=%d list=%+v", len(withFailed), withFailed)
	}
	for _, r := range withFailed {
		if r.PickCode == "pc_ready" {
			t.Fatalf("不应包含 ready 记录: %+v", r)
		}
	}

	// 3. 按 storage_slug 过滤 + includeFailed=true
	u139Only, err := d.ListMediaInfoBackfillStrmsForStorages(ctx, []string{"u139"}, true, 20)
	if err != nil {
		t.Fatalf("ListMediaInfoBackfillStrmsForStorages(u139, true) 失败: %v", err)
	}
	if len(u139Only) != 1 || u139Only[0].RemoteFileID != "fid_139_failed" {
		t.Fatalf("u139 includeFailed=true 应仅返回 u139 的 failed 记录，实际=%+v", u139Only)
	}
}
