package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestGetDownloadHistoryByHash(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "dl_hash.db"),
	})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	defer database.Close()

	// 写入两条同 hash（大小写不同）记录，验证返回最新 ID 且大小写不敏感
	id1, err := database.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:         "/mnt/mock/v1.mkv",
		Type:         "电视剧",
		Title:        "旧记录",
		DownloadHash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
		Date:         "2025-01-01 10:00:00",
	})
	if err != nil {
		t.Fatalf("insert 1 failed: %v", err)
	}
	id2, err := database.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:               "/mnt/mock/v2.mkv",
		Type:               "电视剧",
		Title:              "新记录",
		Year:               "2025",
		TMDBID:             22601,
		Seasons:            "S01",
		Episodes:           "E13",
		DownloadHash:       "AbCdEf0123456789abcdef0123456789abcdef01",
		TorrentName:        "Sample.S01E13.mkv",
		TorrentDescription: "第13话",
		Date:               "2025-04-06 10:00:00",
	})
	if err != nil {
		t.Fatalf("insert 2 failed: %v", err)
	}
	if id2 <= id1 {
		t.Fatalf("expected id2 (%d) > id1 (%d)", id2, id1)
	}

	got, found, err := database.GetDownloadHistoryByHash(ctx, "abcdef0123456789abcdef0123456789abcdef01")
	if err != nil {
		t.Fatalf("GetDownloadHistoryByHash failed: %v", err)
	}
	if !found || got == nil {
		t.Fatal("expected record to be found")
	}
	if got.ID != id2 || got.Title != "新记录" || got.TMDBID != 22601 || got.TorrentName != "Sample.S01E13.mkv" {
		t.Fatalf("unexpected row: %+v", got)
	}

	if _, found, err := database.GetDownloadHistoryByHash(ctx, "nonexistenthash"); err != nil || found {
		t.Fatalf("expected not found without error, got found=%v err=%v", found, err)
	}
	if _, found, err := database.GetDownloadHistoryByHash(ctx, "   "); err != nil || found {
		t.Fatalf("expected empty hash not found without error, got found=%v err=%v", found, err)
	}
}
