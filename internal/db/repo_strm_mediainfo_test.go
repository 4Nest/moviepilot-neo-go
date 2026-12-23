package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestSTRM02_RenamePreservesMediaInfoReadyAndUpdatesRelPath 验证 STRM-02：
// 文件改名或移动后写入新 strm_path / media_rel_path 时，通过 (storage_slug, media_key) 兜底保留 ready 状态，
// 同步更新 strm_mediainfo_cache.media_rel_path，避免再次进入 ListPendingMediaInfoStrms 重复拉流探测。
func TestSTRM02_RenamePreservesMediaInfoReadyAndUpdatesRelPath(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "strm_mi_rename.db")
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer d.Close()

	cases := []struct {
		name         string
		storageSlug  string
		remoteFileID string
		pickCode     string
		mediaKey     string
		oldStrmPath  string
		oldRelPath   string
		newStrmPath  string
		newRelPath   string
		useBatch     bool
	}{
		{
			name:         "u115_raw_pickcode_single_upsert",
			storageSlug:  "u115",
			remoteFileID: "fid_115_1",
			pickCode:     "pc_115_1",
			mediaKey:     "pc_115_1",
			oldStrmPath:  "/strm/Movies/Old1/Old1.strm",
			oldRelPath:   "Movies/Old1/Old1.mkv",
			newStrmPath:  "/strm/Movies/New1/New1.strm",
			newRelPath:   "Movies/New1/New1.mkv",
		},
		{
			name:         "u115_pc_prefix_key_single_upsert",
			storageSlug:  "u115",
			remoteFileID: "fid_115_2",
			pickCode:     "pc_115_2",
			mediaKey:     "pc:pc_115_2",
			oldStrmPath:  "/strm/Movies/Old2/Old2.strm",
			oldRelPath:   "Movies/Old2/Old2.mkv",
			newStrmPath:  "/strm/Movies/New2/New2.strm",
			newRelPath:   "Movies/New2/New2.mkv",
		},
		{
			name:         "u139_file_prefix_key_batch_upsert",
			storageSlug:  "u139",
			remoteFileID: "fid_139_3",
			pickCode:     "",
			mediaKey:     "file:fid_139_3",
			oldStrmPath:  "/strm/Movies/Old3/Old3.strm",
			oldRelPath:   "Movies/Old3/Old3.mkv",
			newStrmPath:  "/strm/Movies/New3/New3.strm",
			newRelPath:   "Movies/New3/New3.mkv",
			useBatch:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldRec := &domain.StrmRecord{
				StrmPath:     tc.oldStrmPath,
				MediaRelPath: tc.oldRelPath,
				StorageSlug:  tc.storageSlug,
				RemoteFileID: tc.remoteFileID,
				PickCode:     tc.pickCode,
				CloudPath:    "/media/" + tc.oldRelPath,
				FileSize:     1024,
				Source:       "organize",
			}
			if err := d.UpsertStrmRecord(ctx, oldRec); err != nil {
				t.Fatalf("写入初始 strm_record 失败: %v", err)
			}
			if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
				StorageSlug:  tc.storageSlug,
				MediaKey:     tc.mediaKey,
				MediaRelPath: tc.oldRelPath,
				PickCode:     tc.pickCode,
				FileSize:     1024,
				Container:    "mkv",
				VideoRange:   "HDR10",
				ProbedSource: "cloud_head",
				ProbeStatus:  "ready",
				UpdatedAt:    time.Now(),
			}); err != nil {
				t.Fatalf("写入 ready MediaInfo 缓存失败: %v", err)
			}

			// 模拟云端改名/移动：以新路径重新 Upsert
			newRec := &domain.StrmRecord{
				StrmPath:     tc.newStrmPath,
				MediaRelPath: tc.newRelPath,
				StorageSlug:  tc.storageSlug,
				RemoteFileID: tc.remoteFileID,
				PickCode:     tc.pickCode,
				CloudPath:    "/media/" + tc.newRelPath,
				FileSize:     1024,
				Source:       "life_event",
			}
			if tc.useBatch {
				if err := d.UpsertStrmRecordsBatch(ctx, []*domain.StrmRecord{newRec}); err != nil {
					t.Fatalf("UpsertStrmRecordsBatch 失败: %v", err)
				}
			} else {
				if err := d.UpsertStrmRecord(ctx, newRec); err != nil {
					t.Fatalf("UpsertStrmRecord 失败: %v", err)
				}
			}

			// 1. 新记录绝不应进入 pending 探测队列
			pending, err := d.ListPendingMediaInfoStrms(ctx, 50)
			if err != nil {
				t.Fatalf("ListPendingMediaInfoStrms 失败: %v", err)
			}
			for _, p := range pending {
				if p.StrmPath == tc.newStrmPath {
					t.Fatalf("改名后不应重新进入 pending 探测队列: %+v", p)
				}
			}

			// 2. strm_mediainfo_cache.media_rel_path 必须已同步更新为新路径且保持 ready
			cachedByNewRel, err := d.GetStrmMediaInfoByStorageAndRelPath(ctx, tc.storageSlug, tc.newRelPath)
			if err != nil || cachedByNewRel == nil {
				t.Fatalf("按新 media_rel_path 查询 MediaInfo 缓存应命中: info=%+v err=%v", cachedByNewRel, err)
			}
			if cachedByNewRel.ProbeStatus != "ready" || cachedByNewRel.MediaRelPath != tc.newRelPath {
				t.Fatalf("MediaInfo 缓存状态或路径异常: %+v", cachedByNewRel)
			}
		})
	}
}

// TestSTRM01_GetStrmByFilename_UniqueAndAmbiguousFailClosed 验证 DB.GetStrmByFilename 唯一命中与同名 Fail-Closed。
func TestSTRM01_GetStrmByFilename_UniqueAndAmbiguousFailClosed(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "strm_by_filename.db")
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer d.Close()

	records := []*domain.StrmRecord{
		{
			StrmPath:     "/strm/Movies/Dune2/Dune2 (2024).strm",
			MediaRelPath: "Movies/Dune2/Dune2 (2024).mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid_dune2",
			PickCode:     "pc_dune2_new",
			CloudPath:    "/media/Movies/Dune2/Dune2 (2024).mkv",
		},
		{
			StrmPath:     "/strm/Shows/A/E01.strm",
			MediaRelPath: "Shows/A/E01.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid_a1",
			PickCode:     "pc_a1",
			CloudPath:    "/media/Shows/A/E01.mkv",
		},
		{
			StrmPath:     "/strm/Shows/B/E01.strm",
			MediaRelPath: "Shows/B/E01.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid_b1",
			PickCode:     "pc_b1",
			CloudPath:    "/media/Shows/B/E01.mkv",
		},
	}
	for _, r := range records {
		if err := d.UpsertStrmRecord(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, err := d.GetStrmByFilename(ctx, "u115", "Dune2 (2024).mkv")
	if err != nil || got == nil || got.PickCode != "pc_dune2_new" {
		t.Fatalf("唯一文件名应精确命中最新记录，实际 got=%+v err=%v", got, err)
	}

	dup, err := d.GetStrmByFilename(ctx, "u115", "E01.mkv")
	if err != nil || dup != nil {
		t.Fatalf("同名多条记录必须 Fail-Closed 返回 nil，实际 dup=%+v err=%v", dup, err)
	}
}
