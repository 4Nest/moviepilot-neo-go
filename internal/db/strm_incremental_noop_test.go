package db_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func querySQLiteTotalChanges(t *testing.T, ctx context.Context, database *db.DB) int64 {
	t.Helper()
	var total int64
	if err := database.WithTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `SELECT total_changes()`).Scan(&total)
	}); err != nil {
		t.Fatalf("查询 total_changes() 失败: %v", err)
	}
	return total
}

func TestStrmIncrementalSyncSQLiteTotalChangesZeroOnNoopAndPreservesRepair(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmp, "strm_noop.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer database.Close()

	strmRoot := filepath.Join(tmp, "strm")
	cloudRoot := "/Media/Movies"
	proj := domain.PathProjector{
		LocalRoot: filepath.Join(tmp, "local"),
		CloudRoot: cloudRoot,
		StrmRoot:  strmRoot,
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "http://127.0.0.1:8080/redirect",
		Store:           database,
	})

	entries := make([]strm.CloudEntry, 0, 500)
	for i := 1; i <= 500; i++ {
		name := fmt.Sprintf("movie_%03d.mkv", i)
		entries = append(entries, strm.CloudEntry{
			FileID:    fmt.Sprintf("fid_%03d", i),
			ParentCID: "cid_root",
			PickCode:  fmt.Sprintf("pc_%03d", i),
			Name:      name,
			Path:      fmt.Sprintf("%s/%s", cloudRoot, name),
			Size:      int64(1000000 + i),
			SHA1:      fmt.Sprintf("sha1_%03d", i),
		})
	}

	lister := func(_ context.Context, _, _, _ string) ([]strm.CloudEntry, error) {
		out := make([]strm.CloudEntry, len(entries))
		copy(out, entries)
		return out, nil
	}

	gen := strm.NewGenerator(writer, database, lister, nil, nil, nil)
	gen.SetBatchCacheRecorder(func(ctx context.Context, storageSlug string, list []strm.CloudEntry) {
		recs := make([]db.CloudFileCacheRecord, 0, len(list))
		for _, ch := range list {
			recs = append(recs, db.CloudFileCacheRecord{
				StorageSlug:  storageSlug,
				RemoteFileID: ch.FileID,
				ParentCID:    ch.ParentCID,
				PickCode:     ch.PickCode,
				CloudPath:    ch.Path,
				SHA1:         ch.SHA1,
				FileSize:     ch.Size,
				IsDir:        ch.IsDir,
			})
		}
		if err := database.UpsertCloudFileCacheBatch(ctx, recs); err != nil {
			t.Errorf("UpsertCloudFileCacheBatch 失败: %v", err)
		}
	})

	req := strm.GenerateRequest{
		Mode: strm.GenerateModeIncremental,
		Mappings: []strm.SyncMapping{{
			ID:          "m1",
			StorageSlug: "u115",
			CloudDir:    cloudRoot,
			StrmDir:     strmRoot,
			Enabled:     true,
		}},
	}

	// 第 1 轮：初始全量生成 500 个文件（cloud_file_cache 500 + strm_record 500 + strm_mediainfo_cache 500 = 1500）
	baseChanges := querySQLiteTotalChanges(t, ctx, database)
	st1, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("第 1 轮增量同步失败: %v", err)
	}
	if st1.Created != 500 || st1.Unchanged != 0 {
		t.Fatalf("第 1 轮状态异常: %+v", st1)
	}
	afterRun1 := querySQLiteTotalChanges(t, ctx, database)
	if delta1 := afterRun1 - baseChanges; delta1 != 1500 {
		t.Fatalf("第 1 轮期望 total_changes 增量=1500，实际=%d", delta1)
	}

	// 第 2 轮：500 个文件均为 unchanged（MediaInfo 仍为 pending），total_changes() 增量必须为 0
	st2, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("第 2 轮增量同步失败: %v", err)
	}
	if st2.Unchanged != 500 || st2.Created != 0 || st2.Updated != 0 {
		t.Fatalf("第 2 轮状态异常: %+v", st2)
	}
	afterRun2 := querySQLiteTotalChanges(t, ctx, database)
	if delta2 := afterRun2 - afterRun1; delta2 != 0 {
		t.Fatalf("第 2 轮 500 个 unchanged 期望 total_changes 增量=0，实际=%d", delta2)
	}

	// 将 500 条 MediaInfo 全部设为 ready 后再跑第 3 轮，total_changes() 增量同样必须为 0
	for _, ch := range entries {
		rel := filepath.Base(ch.Path)
		rec := &domain.StrmRecord{
			StorageSlug:  "u115",
			PickCode:     ch.PickCode,
			RemoteFileID: ch.FileID,
			CloudPath:    ch.Path,
			MediaRelPath: rel,
		}
		if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
			StorageSlug:  "u115",
			MediaKey:     strm.MediaKeyForRecord(rec),
			MediaRelPath: rel,
			PickCode:     ch.PickCode,
			FileSize:     ch.Size,
			Container:    "mkv",
			ProbeStatus:  "ready",
			ProbedSource: "local_ingest",
		}); err != nil {
			t.Fatalf("设置 MediaInfo ready 失败: %v", err)
		}
	}

	beforeRun3 := querySQLiteTotalChanges(t, ctx, database)
	st3, err := gen.RunSync(ctx, req)
	if err != nil {
		t.Fatalf("第 3 轮增量同步失败: %v", err)
	}
	if st3.Unchanged != 500 {
		t.Fatalf("第 3 轮状态异常: %+v", st3)
	}
	afterRun3 := querySQLiteTotalChanges(t, ctx, database)
	if delta3 := afterRun3 - beforeRun3; delta3 != 0 {
		t.Fatalf("第 3 轮 MediaInfo=ready 后期望 total_changes 增量=0，实际=%d", delta3)
	}

	// 边界修复 1：删除 3 条 strm_record（模拟索引缺失）后再跑增量同步，能自动补回且仅变更 3 行
	delPaths := []string{
		filepath.Join(strmRoot, "movie_001.strm"),
		filepath.Join(strmRoot, "movie_250.strm"),
		filepath.Join(strmRoot, "movie_500.strm"),
	}
	for _, p := range delPaths {
		if err := database.DeleteStrmByPath(ctx, p); err != nil {
			t.Fatalf("删除索引失败(%s): %v", p, err)
		}
	}
	beforeRepairMissing := querySQLiteTotalChanges(t, ctx, database)
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatalf("补回缺失索引同步失败: %v", err)
	}
	afterRepairMissing := querySQLiteTotalChanges(t, ctx, database)
	if delta := afterRepairMissing - beforeRepairMissing; delta != 3 {
		t.Fatalf("补回 3 条缺失索引期望 total_changes 增量=3，实际=%d", delta)
	}
	cnt, err := database.CountStrmRecords(ctx)
	if err != nil || cnt != 500 {
		t.Fatalf("补回后 strm_record 总数应为 500，实际=%d err=%v", cnt, err)
	}

	// 边界修复 2：修改某个文件的业务字段（file_size / sha1）后再跑增量同步，能准确更新该行
	entries[41].Size = 88888888
	entries[41].SHA1 = "sha1_updated_042"
	beforeDrift := querySQLiteTotalChanges(t, ctx, database)
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatalf("字段漂移修复同步失败: %v", err)
	}
	afterDrift := querySQLiteTotalChanges(t, ctx, database)
	if delta := afterDrift - beforeDrift; delta != 2 {
		// 1 条 cloud_file_cache + 1 条 strm_record
		t.Fatalf("单文件字段漂移期望 total_changes 增量=2(cache+record)，实际=%d", delta)
	}
	updatedRec, err := database.GetStrmByPath(ctx, filepath.Join(strmRoot, "movie_042.strm"))
	if err != nil || updatedRec == nil || updatedRec.FileSize != 88888888 || updatedRec.SHA1 != "sha1_updated_042" {
		t.Fatalf("漂移记录未准确更新: rec=%+v err=%v", updatedRec, err)
	}

	// 边界修复 3：存在待关联整理记录（transfer_id 由 NULL 绑定为非空）时能正确关联更新，且后续 full_scan 不会覆盖已有 transfer_id
	tid := int64(9001)
	bindRec := *updatedRec
	bindRec.Source = "organize"
	bindRec.TransferID = &tid
	if err := database.UpsertStrmRecord(ctx, &bindRec); err != nil {
		t.Fatalf("关联 transfer_id 更新失败: %v", err)
	}
	gotBound, err := database.GetStrmByTransferID(ctx, tid)
	if err != nil || gotBound == nil || gotBound.StrmPath != updatedRec.StrmPath {
		t.Fatalf("按 transfer_id 反查失败: rec=%+v err=%v", gotBound, err)
	}
	beforeBoundNoop := querySQLiteTotalChanges(t, ctx, database)
	if _, err := gen.RunSync(ctx, req); err != nil {
		t.Fatalf("已绑定整理记录后再跑增量同步失败: %v", err)
	}
	afterBoundNoop := querySQLiteTotalChanges(t, ctx, database)
	if delta := afterBoundNoop - beforeBoundNoop; delta != 0 {
		t.Fatalf("已绑定整理记录的未变文件期望 total_changes 增量=0，实际=%d", delta)
	}
	gotAfterScan, err := database.GetStrmByTransferID(ctx, tid)
	if err != nil || gotAfterScan == nil || gotAfterScan.TransferID == nil || *gotAfterScan.TransferID != tid {
		t.Fatalf("增量同步后不应丢失已绑定的 transfer_id: rec=%+v err=%v", gotAfterScan, err)
	}
}
