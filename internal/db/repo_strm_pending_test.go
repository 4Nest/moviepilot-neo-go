package db

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestListPendingMediaInfoStrmsForStorages_FiltersBeforeLimit(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "pending_storages.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 先写入 1 条较早的 u139 pending 记录
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/u139/OlderMovie.strm",
		MediaRelPath:  "Movies/OlderMovie/OlderMovie.mkv",
		StorageSlug:   "u139",
		RemoteFileID:  "file_u139_older",
		CloudPath:     "/cloud139/OlderMovie.mkv",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}
	// 再写入 20 条较新的 u115 pending 记录
	for i := 1; i <= 20; i++ {
		if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      fmt.Sprintf("/strm/u115/Newer_%02d.strm", i),
			MediaRelPath:  fmt.Sprintf("Movies/Newer_%02d/Newer_%02d.mkv", i, i),
			StorageSlug:   "u115",
			PickCode:      fmt.Sprintf("pc_u115_%02d", i),
			CloudPath:     fmt.Sprintf("/cloud115/Newer_%02d.mkv", i),
			CloudUploaded: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 显式拉大时间戳差距，确保 u139 比所有 u115 记录更早
	olderAt := time.Now().UTC().Add(-2 * time.Hour)
	if _, err := d.Exec(ctx, `UPDATE strm_record SET updated_at = ? WHERE storage_slug = 'u139'`, olderAt); err != nil {
		t.Fatal(err)
	}

	// 原有全量查询取前 20 条会被较新的 u115 占满
	allTop20, err := d.ListPendingMediaInfoStrms(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(allTop20) != 20 {
		t.Fatalf("expected 20 pending records, got %d", len(allTop20))
	}
	for _, r := range allTop20 {
		if r.StorageSlug == "u139" {
			t.Fatalf("expected unfiltered top 20 to be saturated by newer u115 records, but found u139")
		}
	}

	// 空切片或仅含空白应直接返回空结果且不报错
	for _, emptySlugs := range [][]string{nil, {}, {"", "   "}} {
		gotEmpty, err := d.ListPendingMediaInfoStrmsForStorages(ctx, emptySlugs, 20)
		if err != nil {
			t.Fatalf("empty slugs %v returned error: %v", emptySlugs, err)
		}
		if len(gotEmpty) != 0 {
			t.Fatalf("empty slugs %v expected 0 rows, got %d", emptySlugs, len(gotEmpty))
		}
	}

	// 大小写与空白归一化 + 去重后仅筛选 u139，应命中较早的 u139 记录
	filtered, err := d.ListPendingMediaInfoStrmsForStorages(ctx, []string{" U139 ", "u139", ""}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) != 1 {
		t.Fatalf("expected 1 u139 pending record, got %d", len(filtered))
	}
	if filtered[0].StorageSlug != "u139" || filtered[0].RemoteFileID != "file_u139_older" {
		t.Fatalf("unexpected u139 record: %+v", filtered[0])
	}
}
