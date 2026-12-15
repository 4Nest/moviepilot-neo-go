package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestListSafeTransferredItemsLinksMuvyoLegacyLocalDestByRelPath(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "safety.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	insertHist := func(src, dest, destStorage, hash, title string) {
		t.Helper()
		if _, err := database.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, download_hash, type, title, status, date) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			src, "local", dest, destStorage, hash, string(domain.MediaTypeTV), title, true, nowStr,
		); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Muvyo 迁移的旧记录：transferhistory.dest_storage='local' (/media/link/...)，strm_record.transfer_id=NULL 但 cloud_uploaded=true
	insertHist(
		"/media/Raw/AnimeBT/[Studio GreenTea] FX Senshi Kurumi-chan [09].mkv",
		"/media/link/Anime/日番/FX战士久留美 (2026) {tmdb-311842}/Season 01/FX战士久留美 - S01E09 - [1080p].mkv",
		"local",
		"14a3e4d1687cea1bd5027b65af56c57fc7e95dd5",
		"FX战士久留美",
	)
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/media/strm/Anime/日番/FX战士久留美 (2026) {tmdb-311842}/Season 01/FX战士久留美 - S01E09 - [1080p].strm",
		MediaRelPath:  "Anime/日番/FX战士久留美 (2026) {tmdb-311842}/Season 01/FX战士久留美 - S01E09 - [1080p].mkv",
		StorageSlug:   "u115",
		CloudPath:     "/media/Anime/日番/FX战士久留美 (2026) {tmdb-311842}/Season 01/FX战士久留美 - S01E09 - [1080p].mkv",
		Source:        "muvyo_migrate",
		CloudUploaded: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. 纯本地未上云记录：dest_storage='local' 且无 strm_record，绝不能标记为 CloudUploaded=true
	insertHist(
		"/media/Raw/AnimeBT/OnlyLocal.mkv",
		"/media/link/Anime/日番/未上云番剧 (2026)/Season 01/未上云番剧 - S01E01.mkv",
		"local",
		"2222222222222222222222222222222222222222",
		"未上云番剧",
	)

	// 3. 存在 strm_record 但 cloud_uploaded=false：绝不能放行
	insertHist(
		"/media/Raw/AnimeBT/NotUploadedYet.mkv",
		"/media/link/Anime/日番/待上云番剧 (2026)/Season 01/待上云番剧 - S01E01.mkv",
		"local",
		"3333333333333333333333333333333333333333",
		"待上云番剧",
	)
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/media/strm/Anime/日番/待上云番剧 (2026)/Season 01/待上云番剧 - S01E01.strm",
		MediaRelPath:  "Anime/日番/待上云番剧 (2026)/Season 01/待上云番剧 - S01E01.mkv",
		StorageSlug:   "u115",
		CloudPath:     "/media/Anime/日番/待上云番剧 (2026)/Season 01/待上云番剧 - S01E01.mkv",
		Source:        "muvyo_migrate",
		CloudUploaded: false,
	}); err != nil {
		t.Fatal(err)
	}

	items, err := database.ListSafeTransferredItems(ctx)
	if err != nil {
		t.Fatalf("ListSafeTransferredItems 失败: %v", err)
	}

	byHash := make(map[string]domain.TransferSafetyItem, len(items))
	for _, it := range items {
		byHash[it.DownloadHash] = it
	}

	if got := byHash["14a3e4d1687cea1bd5027b65af56c57fc7e95dd5"]; !got.CloudUploaded || got.CloudPath == "" {
		t.Fatalf("Muvyo 迁移且已实证上云的旧记录应识别为 CloudUploaded=true，实际=%+v", got)
	}
	if got := byHash["2222222222222222222222222222222222222222"]; got.CloudUploaded {
		t.Fatalf("纯本地未上云记录严禁放行，实际=%+v", got)
	}
	if got := byHash["3333333333333333333333333333333333333333"]; got.CloudUploaded {
		t.Fatalf("cloud_uploaded=false 的 STRM 记录严禁放行，实际=%+v", got)
	}
}
