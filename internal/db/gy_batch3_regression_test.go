package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func mustQueryStrmMediaInfoStatus(t *testing.T, d *DB, strmPath string) string {
	t.Helper()
	var st string
	if err := d.QueryRow(context.Background(), `SELECT mediainfo_status FROM strm_record WHERE strm_path = ?`, strmPath).Scan(&st); err != nil {
		t.Fatalf("query mediainfo_status for %s: %v", strmPath, err)
	}
	return st
}

// TestGY51_GuangYaMediaInfoStatusIsolatedByRemoteFileID 验证 GY-51：
// 光鸭无 pick_code 但拥有不同 remote_file_id 的兄弟文件即使共享相同 media_rel_path：
//  1. A 探测写入 failed 时，绝不得污染已 ready 的兄弟 B 的 strm_record.mediainfo_status；
//  2. 新入库且未探测的兄弟 C（单条 UpsertStrmRecord 与批量 UpsertStrmRecordsBatch）绝不得继承 A 的 ready，
//     必须保持 pending 并正常进入 ListPendingMediaInfoStrmsForStorages 补全队列；
//  3. EnsurePendingStrmMediaInfoBatch 仅同步对应 remote_file_id 的记录，不跨文件互污染。
func TestGY51_GuangYaMediaInfoStatusIsolatedByRemoteFileID(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "gy51_mi.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	rel := "Sub/Share.mkv"
	recA := &domain.StrmRecord{
		StrmPath:     "/strm/gy-a/Sub/Share.strm",
		MediaRelPath: rel,
		CloudPath:    "/gy-dirA/Sub/Share.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy_fid_AAA",
	}
	recB := &domain.StrmRecord{
		StrmPath:     "/strm/gy-b/Sub/Share.strm",
		MediaRelPath: rel,
		CloudPath:    "/gy-dirB/Sub/Share.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy_fid_BBB",
	}
	for _, r := range []*domain.StrmRecord{recA, recB} {
		if err := d.UpsertStrmRecord(ctx, r); err != nil {
			t.Fatalf("upsert %s: %v", r.StrmPath, err)
		}
	}

	// B 探测成功 ready
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "guangya",
		MediaKey:     "file:gy_fid_BBB",
		MediaRelPath: rel,
		Container:    "mkv",
		ProbeStatus:  "ready",
		Streams:      []domain.MediaStream{{Index: 0, Type: "Video", Codec: "hevc"}},
	}); err != nil {
		t.Fatalf("upsert B ready MI: %v", err)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recB.StrmPath); got != "ready" {
		t.Fatalf("B 应为 ready，实际=%q", got)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recA.StrmPath); got != "pending" {
		t.Fatalf("A 不应被 B 的 ready 污染，期望 pending，实际=%q", got)
	}

	// A 探测失败写入 failed，严禁覆盖 B 的 ready
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "guangya",
		MediaKey:     "file:gy_fid_AAA",
		MediaRelPath: rel,
		ProbeStatus:  "failed",
		LastError:    "云端文件为空",
	}); err != nil {
		t.Fatalf("upsert A failed MI: %v", err)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recA.StrmPath); got != "failed" {
		t.Fatalf("A 自身应更新为 failed，实际=%q", got)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recB.StrmPath); got != "ready" {
		t.Fatalf("A 的 failed 严禁污染兄弟 B 的 ready，实际=%q", got)
	}

	// A 恢复为 ready 后，从未探测的新文件 C（单条）与 D（批量）入库均必须为 pending
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "guangya",
		MediaKey:     "file:gy_fid_AAA",
		MediaRelPath: rel,
		ProbeStatus:  "ready",
		Container:    "mkv",
		Streams:      []domain.MediaStream{{Index: 0, Type: "Video", Codec: "h264"}},
	}); err != nil {
		t.Fatalf("upsert A ready MI: %v", err)
	}
	recC := &domain.StrmRecord{
		StrmPath:     "/strm/gy-c/Sub/Share.strm",
		MediaRelPath: rel,
		CloudPath:    "/gy-dirC/Sub/Share.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy_fid_CCC",
	}
	if err := d.UpsertStrmRecord(ctx, recC); err != nil {
		t.Fatalf("upsert C: %v", err)
	}
	recD := &domain.StrmRecord{
		StrmPath:     "/strm/gy-d/Sub/Share.strm",
		MediaRelPath: rel,
		CloudPath:    "/gy-dirD/Sub/Share.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy_fid_DDD",
	}
	if err := d.UpsertStrmRecordsBatch(ctx, []*domain.StrmRecord{recD}); err != nil {
		t.Fatalf("batch upsert D: %v", err)
	}

	if got := mustQueryStrmMediaInfoStatus(t, d, recC.StrmPath); got != "pending" {
		t.Fatalf("未探测的兄弟 C 必须为 pending，实际=%q", got)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recD.StrmPath); got != "pending" {
		t.Fatalf("批量入库的未探测兄弟 D 必须为 pending，实际=%q", got)
	}

	pendingList, err := d.ListPendingMediaInfoStrmsForStorages(ctx, []string{"GuangYa"}, 10)
	if err != nil {
		t.Fatalf("ListPendingMediaInfoStrmsForStorages failed: %v", err)
	}
	if len(pendingList) != 2 {
		t.Fatalf("期望 C/D 均进入 pending 补全队列(len=2)，实际=%d (%+v)", len(pendingList), pendingList)
	}

	// EnsurePendingStrmMediaInfoBatch 仅同步对应 file:gy_fid_CCC，不污染 D
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "guangya",
		MediaKey:     "file:gy_fid_CCC",
		MediaRelPath: rel,
		FileSize:     123,
		ProbeStatus:  "failed",
		LastError:    "0 字节",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsurePendingStrmMediaInfoBatch(ctx, []*domain.StrmMediaInfo{
		{
			StorageSlug:  "guangya",
			MediaKey:     "file:gy_fid_CCC",
			MediaRelPath: rel,
			FileSize:     123,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recC.StrmPath); got != "failed" {
		t.Fatalf("C 确定性 failed 应保持 failed，实际=%q", got)
	}
	if got := mustQueryStrmMediaInfoStatus(t, d, recD.StrmPath); got != "pending" {
		t.Fatalf("D 不应受 C 的 EnsurePendingStrmMediaInfoBatch 影响，期望 pending，实际=%q", got)
	}
}

// TestGY59_DBNormalizesGuangyaAliasesAcrossStrmAndMediaInfo 验证 GY-59：
// DB 层 normalizeStorageSlug 将光鸭所有常见大小写与中英文别名统一收敛为 "guangya"，
// 保证 GetStrm* / UpsertStrm* / GetStrmByCloudPath / UpsertStrmMediaInfo / ListStrmMediaInfoStatusDetailMap 全部一致收敛。
func TestGY59_DBNormalizesGuangyaAliasesAcrossStrmAndMediaInfo(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "gy59_alias.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	aliases := []string{"guangya", "guangyapan", "GuangYa", "GuangYaPan", "uguangya", "cloudguangya", "gyp", "gy", "GY", "光鸭", "光鸭云盘", "  GuangYa  "}
	for _, a := range aliases {
		if got := normalizeStorageSlug(a); got != "guangya" {
			t.Fatalf("normalizeStorageSlug(%q) = %q, want guangya", a, got)
		}
	}

	// 1. 写入规范 guangya 记录，所有光鸭别名均可经 GetStrm* 全部命中
	canonRec := &domain.StrmRecord{
		StrmPath:      "/strm/Show/S01E01.strm",
		MediaRelPath:  "Show/S01E01.mkv",
		StorageSlug:   "guangya",
		RemoteFileID:  "gy-fid-100",
		CloudPath:     "/GuangYaLib/Show/S01E01.mkv",
		FileSize:      1024,
		CloudUploaded: true,
	}
	if err := d.UpsertStrmRecord(ctx, canonRec); err != nil {
		t.Fatalf("upsert canon strm: %v", err)
	}

	for _, alias := range []string{"guangyapan", "GY", "光鸭", "光鸭云盘"} {
		if got, err := d.GetStrmByRemoteFileID(ctx, alias, "gy-fid-100"); err != nil || got == nil || got.CloudPath != canonRec.CloudPath {
			t.Fatalf("GetStrmByRemoteFileID(%q) 应命中规范 guangya 记录，实际 rec=%+v err=%v", alias, got, err)
		}
		if got, err := d.GetStrmByStorageAndRelPath(ctx, alias, "Show/S01E01.mkv"); err != nil || got == nil {
			t.Fatalf("GetStrmByStorageAndRelPath(%q) 应命中规范 guangya 记录，实际 rec=%+v err=%v", alias, got, err)
		}
		if got, err := d.GetStrmByFilename(ctx, alias, "S01E01.mkv"); err != nil || got == nil {
			t.Fatalf("GetStrmByFilename(%q) 应命中规范 guangya 记录，实际 rec=%+v err=%v", alias, got, err)
		}
		if got, err := d.GetStrmByCloudPath(ctx, alias, "/GuangYaLib/Show/S01E01.mkv"); err != nil || got == nil {
			t.Fatalf("GetStrmByCloudPath(%q) 应命中规范 guangya 记录，实际 rec=%+v err=%v", alias, got, err)
		}
	}

	// 2. MediaInfo 以别名写入后落盘为 guangya，规范键可查且 DetailMap 键对齐
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "光鸭云盘",
		MediaKey:     "file:gy-fid-200",
		MediaRelPath: "Show/S01E02.mkv",
		FileSize:     2048,
		ProbedSource: "cloud_head",
		ProbeStatus:  "ready",
	}); err != nil {
		t.Fatalf("upsert mediainfo: %v", err)
	}
	mi, err := d.GetStrmMediaInfo(ctx, "guangya", "file:gy-fid-200")
	if err != nil || mi == nil || mi.StorageSlug != "guangya" || mi.ProbeStatus != "ready" {
		t.Fatalf("GetStrmMediaInfo(guangya) 应命中别名写入的缓存，实际 mi=%+v err=%v", mi, err)
	}
	detailMap, err := d.ListStrmMediaInfoStatusDetailMap(ctx, []string{"Show/S01E02.mkv"})
	if err != nil {
		t.Fatalf("ListStrmMediaInfoStatusDetailMap failed: %v", err)
	}
	if detail := detailMap["guangya\x00Show/S01E02.mkv\x00"]; detail.Status != "ready" {
		t.Fatalf("DetailMap 应以规范 guangya 键命中 ready，实际=%+v map=%+v", detail, detailMap)
	}

	// 3. 同一 remote_file_id 先后以别名 guangyapan 与 guangya 写入必须收敛为单条最新记录
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/Dup/Old.strm",
		MediaRelPath: "Dup/Old.mkv",
		StorageSlug:  "guangyapan",
		RemoteFileID: "gy-fid-300",
		CloudPath:    "/GuangYaLib/Dup/Old.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/Dup/New.strm",
		MediaRelPath: "Dup/New.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy-fid-300",
		CloudPath:    "/GuangYaLib/Dup/New.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	allDup, err := d.ListStrmsByRemoteFileID(ctx, "guangyapan", "gy-fid-300")
	if err != nil {
		t.Fatal(err)
	}
	if len(allDup) != 1 || allDup[0].StrmPath != "/strm/Dup/New.strm" || allDup[0].StorageSlug != "guangya" {
		t.Fatalf("同 remote_file_id 跨别名写入必须严格收敛为单条最新规范记录，实际=%+v", allDup)
	}

	// 4. repo_entities.go 辅助函数对光鸭别名识别一致
	if !isCloudTransferHistoryRow("copy", "光鸭云盘") || !isCloudTransferHistoryRow("copy", "gy") {
		t.Fatalf("isCloudTransferHistoryRow 应识别光鸭别名")
	}
	view := TransferHistoryView{DestStorage: "GuangYaPan"}
	applyMatchedStrmToTransferHistoryView(&view, nil)
	if !view.CloudUploaded {
		t.Fatalf("applyMatchedStrmToTransferHistoryView 应识别光鸭别名并置 CloudUploaded=true")
	}
}
