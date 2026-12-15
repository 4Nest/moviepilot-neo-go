package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestStage2DB_PGCompatMultiCloudAndOrphanMediaInfoStats(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "stage2_db.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 1. 验证 idx_strm_record_storage_remote_file 索引已创建
	var idxName string
	if err := d.QueryRow(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='idx_strm_record_storage_remote_file'`).Scan(&idxName); err != nil || idxName != "idx_strm_record_storage_remote_file" {
		t.Fatalf("缺少 strm_record(storage_slug, remote_file_id) 索引: idx=%q err=%v", idxName, err)
	}

	// 2. mediaserveritem.tvdbid 统一 string 绑定（数字与非数字均不丢失）
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{Server: "emby", Library: "TV", ItemID: "it-num", ItemType: "电视剧", Title: "ShowNum", TVDBID: "12345"},
		{Server: "emby", Library: "TV", ItemID: "it-str", ItemType: "电视剧", Title: "ShowStr", TVDBID: "tvdb-9981"},
	}); err != nil {
		t.Fatalf("UpsertMediaServerItems failed: %v", err)
	}
	var gotNum, gotStr string
	_ = d.QueryRow(ctx, `SELECT tvdbid FROM mediaserveritem WHERE item_id = ?`, "it-num").Scan(&gotNum)
	_ = d.QueryRow(ctx, `SELECT tvdbid FROM mediaserveritem WHERE item_id = ?`, "it-str").Scan(&gotStr)
	if gotNum != "12345" || gotStr != "tvdb-9981" {
		t.Fatalf("mediaserveritem.tvdbid 读写异常: num=%q str=%q", gotNum, gotStr)
	}

	// 3. 多云同 media_rel_path 隔离 + ListPendingMediaInfoStrms 支持 u139 + ListStrmRecords 搜索 remote_file_id 与转义通配符
	sharedRel := "Movies/Dune_2021/Dune_100%.mkv"
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u115/Dune.strm",
		MediaRelPath:  sharedRel,
		StorageSlug:   "u115",
		PickCode:      "pc115_dune",
		CloudPath:     "/media/Dune.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u139/Dune.strm",
		MediaRelPath:  sharedRel,
		StorageSlug:   "u139",
		RemoteFileID:  "u139_file_ABC999",
		CloudPath:     "/media139/Dune.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	pending, err := d.ListPendingMediaInfoStrms(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	hasU139 := false
	for _, r := range pending {
		if r.StorageSlug == "u139" && r.RemoteFileID == "u139_file_ABC999" {
			hasU139 = true
		}
	}
	if !hasU139 {
		t.Fatalf("ListPendingMediaInfoStrms 必须包含 u139 记录，实际=%+v", pending)
	}

	// 仅写入 u115 的 MediaInfo ready，不应污染 u139 的 mediainfo_status
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc115_dune",
		MediaRelPath: sharedRel,
		PickCode:     "pc115_dune",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatal(err)
	}
	// 写入 2 条孤儿缓存（无对应 strm_record）
	for _, orphanKey := range []string{"orphan_1", "orphan_2"} {
		if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
			StorageSlug:  "u115",
			MediaKey:     orphanKey,
			MediaRelPath: "Movies/Deleted/" + orphanKey + ".mkv",
			PickCode:     orphanKey,
			ProbeStatus:  "ready",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 验证 u139 仍为 pending，且多云隔离查询不串库
	pendingAfter, err := d.ListPendingMediaInfoStrms(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(pendingAfter) != 1 || pendingAfter[0].StorageSlug != "u139" {
		t.Fatalf("u115 ready 后 u139 应仍为 pending，实际=%+v", pendingAfter)
	}
	mi139, err := d.GetStrmMediaInfoByStorageAndRelPath(ctx, "u139", sharedRel)
	if err != nil || mi139 != nil {
		t.Fatalf("多云隔离查询 u139 不应命中 u115 MediaInfo: mi=%+v err=%v", mi139, err)
	}
	mi115, err := d.GetStrmMediaInfoByStorageAndRelPath(ctx, "u115", sharedRel)
	if err != nil || mi115 == nil || mi115.StorageSlug != "u115" {
		t.Fatalf("多云隔离查询 u115 应命中 u115 MediaInfo: mi=%+v err=%v", mi115, err)
	}

	// 验证 CountStrmMediaInfoStats 与 CountStrmRecordMediaInfoStats 同口径且排除孤儿缓存（cached=1, pending=1, total=2）
	cached, pend, err := d.CountStrmMediaInfoStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ready2, pend2, failed2, err := d.CountStrmRecordMediaInfoStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cached != 1 || pend != 1 || ready2 != 1 || pend2 != 1 || failed2 != 0 {
		t.Fatalf("MediaInfo 统计口径异常（孤儿污染或多云串扰）: cached=%d pend=%d | ready2=%d pend2=%d failed2=%d", cached, pend, ready2, pend2, failed2)
	}

	// ListStrmRecords 搜索移动云盘 remote_file_id（大小写不敏感）与通配符转义
	byRemoteID, err := d.ListStrmRecords(ctx, "abc999", 10, 0)
	if err != nil || len(byRemoteID) != 1 || byRemoteID[0].StorageSlug != "u139" {
		t.Fatalf("ListStrmRecords 应支持按 remote_file_id 大小写不敏感搜索: got=%+v err=%v", byRemoteID, err)
	}
	byPercent, err := d.ListStrmRecords(ctx, "100%", 10, 0)
	if err != nil || len(byPercent) != 2 {
		t.Fatalf("ListStrmRecords 转义 %% 匹配异常: got=%d err=%v", len(byPercent), err)
	}

	// 4. ListSafeTransferredItems 放行 dest_storage == "u139"
	if _, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, dest, dest_storage, download_hash, status) VALUES (?, ?, ?, ?, ?)`,
		"/downloads/movie.mkv", "/media139/movie.mkv", "u139", "hash_u139_1", true,
	); err != nil {
		t.Fatal(err)
	}
	safeItems, err := d.ListSafeTransferredItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundSafe139 := false
	for _, it := range safeItems {
		if it.DownloadHash == "hash_u139_1" && it.CloudUploaded {
			foundSafe139 = true
		}
	}
	if !foundSafe139 {
		t.Fatalf("ListSafeTransferredItems 应将 dest_storage=u139 标记为 CloudUploaded=true: %+v", safeItems)
	}
}
