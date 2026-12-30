package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestStrmScopedQueriesByRootPrefix(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "strm-scope.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	recs := []*domain.StrmRecord{
		{StrmPath: "/downloads6/strm/电影/a.strm", MediaRelPath: "电影/a.mkv", StorageSlug: "u115", CloudPath: "/media/电影/a.mkv", RemoteFileID: "f-a", PickCode: "p-a"},
		{StrmPath: "/downloads6/strm/电视剧/b.strm", MediaRelPath: "电视剧/b.mkv", StorageSlug: "u115", CloudPath: "/media/电视剧/b.mkv", RemoteFileID: "f-b", PickCode: "p-b"},
		{StrmPath: "/downloads6/strmav/日本AV/c.strm", MediaRelPath: "日本AV/c.mkv", StorageSlug: "u115", CloudPath: "/media/日本AV/c.mkv", RemoteFileID: "f-c", PickCode: "p-c"},
	}
	for _, rec := range recs {
		if err := d.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatalf("UpsertStrmRecord: %v", err)
		}
	}

	total, err := d.CountStrmRecords(ctx)
	if err != nil || total != 3 {
		t.Fatalf("CountStrmRecords = %d, err=%v", total, err)
	}
	mainCnt, err := d.CountStrmRecordsScoped(ctx, []string{"/downloads6/strm"})
	if err != nil || mainCnt != 2 {
		t.Fatalf("CountStrmRecordsScoped(main) = %d, err=%v", mainCnt, err)
	}
	avCnt, err := d.CountStrmRecordsScoped(ctx, []string{"/downloads6/strmav"})
	if err != nil || avCnt != 1 {
		t.Fatalf("CountStrmRecordsScoped(strmav) = %d, err=%v", avCnt, err)
	}

	scopedList, err := d.ListStrmRecordsFilteredScoped(ctx, "", "", []string{"/downloads6/strm"}, 50, 0)
	if err != nil || len(scopedList) != 2 {
		t.Fatalf("ListStrmRecordsFilteredScoped(main) len=%d err=%v", len(scopedList), err)
	}
	for _, rec := range scopedList {
		if rec.StrmPath != "/downloads6/strm/电影/a.strm" && rec.StrmPath != "/downloads6/strm/电视剧/b.strm" {
			t.Fatalf("作用域列表混入其他根: %s", rec.StrmPath)
		}
	}
	if list, err := d.ListStrmRecordsFilteredScoped(ctx, "", "", []string{"/downloads6/strmav"}, 50, 0); err != nil || len(list) != 1 {
		t.Fatalf("ListStrmRecordsFilteredScoped(strmav) len=%d err=%v", len(list), err)
	}

	ready, pending, failed, err := d.CountStrmRecordMediaInfoStatsScoped(ctx, []string{"/downloads6/strm"})
	if err != nil || ready+pending+failed != 2 {
		t.Fatalf("CountStrmRecordMediaInfoStatsScoped = %d/%d/%d err=%v", ready, pending, failed, err)
	}

	stats, err := d.SummarizeStrmPartitionsScoped(ctx, []string{"电影", "电视剧", "其他"}, []string{"/downloads6/strm"})
	if err != nil {
		t.Fatalf("SummarizeStrmPartitionsScoped: %v", err)
	}
	got := map[string]int{}
	totalFromStats := 0
	for _, s := range stats {
		got[s.Name] += s.Total
		totalFromStats += s.Total
	}
	if totalFromStats != 2 || got["电影"] != 1 || got["电视剧"] != 1 {
		t.Fatalf("作用域分区统计异常: total=%d stats=%+v", totalFromStats, stats)
	}

	// 前缀必须以目录边界匹配：不能把 /downloads6/strm2 当作 /downloads6/strm 的子项。
	if c, err := d.CountStrmRecordsScoped(ctx, []string{"/downloads6/str"}); err != nil || c != 0 {
		t.Fatalf("非目录边界前缀不应命中: count=%d err=%v", c, err)
	}
}
