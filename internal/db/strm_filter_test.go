package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestListStrmRecordsFilteredStatusIsolation(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "strm_filter.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	records := []struct {
		rec    domain.StrmRecord
		status string
		playOk int64
		playEr int64
	}{
		{
			rec:    domain.StrmRecord{StrmPath: "/strm/ready.strm", MediaRelPath: "Anime/ready.mkv", StorageSlug: "u115", PickCode: "pc_ready", CloudPath: "/media/ready.mkv", FileSize: 1000},
			status: "ready",
		},
		{
			rec:    domain.StrmRecord{StrmPath: "/strm/pending.strm", MediaRelPath: "Anime/pending.mkv", StorageSlug: "u115", PickCode: "pc_pending", CloudPath: "/media/pending.mkv", FileSize: 2000},
			status: "pending",
		},
		{
			rec:    domain.StrmRecord{StrmPath: "/strm/empty_status.strm", MediaRelPath: "Anime/empty.mkv", StorageSlug: "u115", PickCode: "pc_empty", CloudPath: "/media/empty.mkv", FileSize: 3000},
			status: "",
		},
		{
			rec:    domain.StrmRecord{StrmPath: "/strm/failed.strm", MediaRelPath: "Anime/failed.mkv", StorageSlug: "u115", PickCode: "pc_failed", CloudPath: "/media/failed.mkv", FileSize: 595265947},
			status: "failed",
		},
		{
			rec:    domain.StrmRecord{StrmPath: "/strm/ready_play_fail.strm", MediaRelPath: "Anime/ready_pf.mkv", StorageSlug: "u115", PickCode: "pc_pf", CloudPath: "/media/ready_pf.mkv", FileSize: 4000},
			status: "ready",
			playEr: 2,
		},
		{
			rec:    domain.StrmRecord{StrmPath: "/strm/custom_err.strm", MediaRelPath: "Anime/custom_err.mkv", StorageSlug: "u115", PickCode: "pc_cerr", CloudPath: "/media/custom_err.mkv", FileSize: 5000},
			status: "error",
		},
	}

	for _, item := range records {
		if err := d.UpsertStrmRecord(ctx, &item.rec); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(ctx, `UPDATE strm_record SET mediainfo_status = ?, play_ok_count = ?, play_fail_count = ? WHERE strm_path = ?`,
			item.status, item.playOk, item.playEr, item.rec.StrmPath); err != nil {
			t.Fatal(err)
		}
	}

	collect := func(filter string) map[string]bool {
		t.Helper()
		list, err := d.ListStrmRecordsFiltered(ctx, "", filter, 100, 0)
		if err != nil {
			t.Fatalf("ListStrmRecordsFiltered(%q) 失败: %v", filter, err)
		}
		set := make(map[string]bool, len(list))
		for _, r := range list {
			set[r.PickCode] = true
		}
		return set
	}

	// 验证 pending 只含 '' 与 'pending'，绝不包含 failed/error
	pend := collect("pending")
	if len(pend) != 2 || !pend["pc_pending"] || !pend["pc_empty"] || pend["pc_failed"] || pend["pc_cerr"] || pend["pc_ready"] {
		t.Fatalf("pending 筛选结果异常（不得混入 failed/error/ready）: %+v", pend)
	}

	// 验证 ready 只含 ready（含播放失败但探测已就绪记录）
	ready := collect("ready")
	if len(ready) != 2 || !ready["pc_ready"] || !ready["pc_pf"] {
		t.Fatalf("ready 筛选结果异常: %+v", ready)
	}

	// 验证 failed 涵盖 failed、其他非 ready/pending 状态以及 play_fail_count > 0
	failed := collect("failed")
	if len(failed) != 3 || !failed["pc_failed"] || !failed["pc_pf"] || !failed["pc_cerr"] {
		t.Fatalf("failed 筛选结果异常: %+v", failed)
	}

	// 验证统计口径与筛选一致
	rCnt, pCnt, fCnt, err := d.CountStrmRecordMediaInfoStats(ctx)
	if err != nil || rCnt != 2 || pCnt != 2 || fCnt != 2 {
		t.Fatalf("CountStrmRecordMediaInfoStats 口径不一致: ready=%d pending=%d failed=%d err=%v", rCnt, pCnt, fCnt, err)
	}

	// all 覆盖全部 6 条
	if all := collect(""); len(all) != 6 {
		t.Fatalf("all 筛选应返回 6 条，实际 %+v", all)
	}
}

func TestListStrmMediaInfoStatusDetailMapPickCodeIsolation(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "strm_detail_pickcode.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	const rel = "Anime/Show/S01E01.mkv"
	// 旧版本 pick_code 为 failed，新版本 pick_code 为 pending，历史无 pick_code 行单独存在
	for _, info := range []*domain.StrmMediaInfo{
		{StorageSlug: "u115", MediaKey: "pc_old", MediaRelPath: rel, PickCode: "pc_old", ProbeStatus: "failed", LastError: "旧版本已损坏"},
		{StorageSlug: "u115", MediaKey: "pc_new", MediaRelPath: rel, PickCode: "pc_new", ProbeStatus: "pending"},
		{StorageSlug: "u115", MediaKey: "path_legacy", MediaRelPath: rel, PickCode: "", ProbeStatus: "ready"},
	} {
		if err := d.UpsertStrmMediaInfo(ctx, info); err != nil {
			t.Fatal(err)
		}
	}

	details, err := d.ListStrmMediaInfoStatusDetailMap(ctx, []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	if got := details["u115\x00"+rel+"\x00pc_old"]; got.Status != "failed" || got.LastError != "旧版本已损坏" {
		t.Fatalf("旧 pick_code 应精确返回 failed 详情，实际=%+v", got)
	}
	if got := details["u115\x00"+rel+"\x00pc_new"]; got.Status != "pending" || got.LastError != "" {
		t.Fatalf("新 pick_code 应精确返回 pending 且不串入旧状态，实际=%+v", got)
	}
	if got := details["u115\x00"+rel+"\x00"]; got.Status != "ready" {
		t.Fatalf("空 pick_code 兼容键应返回 ready，实际=%+v", got)
	}
}
