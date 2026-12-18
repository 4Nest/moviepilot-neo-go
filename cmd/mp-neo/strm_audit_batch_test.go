package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func TestBatchCloudExistenceChecker_35kStrm100kCloudEmptyDirDBAlloc(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "audit-alloc.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/cloud"}

	// 快速批量插入 3.5 万行 strm_record 与 10 万行 cloud_file_cache
	strmRecs := make([]*domain.StrmRecord, 35_000)
	for i := 0; i < 35_000; i++ {
		sp := filepath.Join(strmRoot, fmt.Sprintf("电影/华语电影/Movie_%05d/Movie_%05d.strm", i, i))
		rel := fmt.Sprintf("电影/华语电影/Movie_%05d/Movie_%05d.mkv", i, i)
		strmRecs[i] = &domain.StrmRecord{
			StrmPath:      sp,
			MediaRelPath:  rel,
			StorageSlug:   "u115",
			RemoteFileID:  fmt.Sprintf("fid-%06d", i),
			PickCode:      fmt.Sprintf("pc-%06d", i),
			CloudPath:     fmt.Sprintf("/cloud/movies/item_%05d.mkv", i),
			Source:        "organize",
			CloudUploaded: true,
		}
	}
	if err := database.UpsertStrmRecordsBatch(ctx, strmRecs); err != nil {
		t.Fatal(err)
	}

	cloudRecs := make([]db.CloudFileCacheRecord, 100_000)
	for i := 0; i < 100_000; i++ {
		cloudRecs[i] = db.CloudFileCacheRecord{
			StorageSlug:  "u115",
			RemoteFileID: fmt.Sprintf("fid-%06d", i),
			ParentCID:    "0",
			PickCode:     fmt.Sprintf("pc-%06d", i),
			CloudPath:    fmt.Sprintf("/cloud/movies/item_%05d.mkv", i),
		}
	}
	if err := database.UpsertCloudFileCacheBatch(ctx, cloudRecs); err != nil {
		t.Fatal(err)
	}

	writer := strm.NewWriter(strm.WriterConfig{Projector: proj, Store: database})
	auditor := strm.NewAuditor(writer, database, proj, strm.DefaultLibraryPartitions, newCloudExistenceChecker(database, nil, nil, true))
	auditor.SetCloudBatchChecker(newBatchCloudExistenceChecker(database, nil, nil))

	if _, err := auditor.Run(ctx, true); err != nil {
		t.Fatal(err)
	}

	for round := 1; round <= 3; round++ {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rep, err := auditor.Run(ctx, true)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("round %d failed: %v", round, err)
		}
		if rep.TotalStrm != 0 {
			t.Fatalf("round %d expected TotalStrm=0, got %d", round, rep.TotalStrm)
		}
		allocDelta := after.TotalAlloc - before.TotalAlloc
		gcDelta := after.NumGC - before.NumGC
		t.Logf("SQLite DB round %d: TotalAlloc delta = %d bytes, NumGC delta = %d", round, allocDelta, gcDelta)
		if allocDelta > 1<<20 {
			t.Fatalf("round %d TotalAlloc delta too high: %d", round, allocDelta)
		}
		if gcDelta > 1 {
			t.Fatalf("round %d NumGC delta too high: %d", round, gcDelta)
		}
	}
}

func TestBatchCloudExistenceChecker_MultiCloudDBAccuracy(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "audit-multi.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	root1 := t.TempDir()
	root2 := t.TempDir()
	proj := domain.PathProjector{StrmRoot: root1, CloudRoot: "/cloud"}
	writer := strm.NewWriter(strm.WriterConfig{Projector: proj, Store: database})
	writer.SetPathGuard([]string{root1, root2}, nil, nil)

	u115Rel, _ := domain.NewMediaRelPath("电影/华语电影/Item115/Item115.mkv")
	res115, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath: u115Rel,
		StorageSlug:  "u115",
		RemoteFileID: "fid-115-1",
		PickCode:     "pc-115-1",
		CloudPath:    "/cloud/u115/Item115.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	u139Path := filepath.Join(root2, "电视剧", "欧美剧", "Item139", "Item139.strm")
	if err := os.MkdirAll(filepath.Dir(u139Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u139Path, []byte("https://example.com/redirect/s/u139/f/fid-139-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u139Path,
		MediaRelPath: "电视剧/欧美剧/Item139/Item139.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "fid-139-1",
		CloudPath:    "/cloud/u139/Item139.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}

	orphanPath := filepath.Join(root2, "其他", "Orphan.strm")
	if err := os.MkdirAll(filepath.Dir(orphanPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanPath, []byte("orphan\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := database.UpsertCloudFileCacheBatch(ctx, []db.CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "fid-115-1", PickCode: "pc-115-1", CloudPath: "/cloud/u115/Item115.mkv"},
		{StorageSlug: "u139", RemoteFileID: "fid-139-1", CloudPath: "/cloud/u139/Item139.mkv"},
	}); err != nil {
		t.Fatal(err)
	}

	auditor := strm.NewAuditor(writer, database, proj, strm.DefaultLibraryPartitions, newCloudExistenceChecker(database, nil, nil, true))
	auditor.UpdateConfig(proj, []string{root2}, strm.DefaultLibraryPartitions)
	auditor.SetCloudBatchChecker(newBatchCloudExistenceChecker(database, nil, nil))

	rep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("Auditor.Run failed: %v", err)
	}
	if rep.TotalStrm != 3 || rep.TotalDead != 1 || rep.TotalClean != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if _, err := os.Stat(res115.StrmPath); err != nil {
		t.Fatalf("u115 strm should be kept: %v", err)
	}
	if _, err := os.Stat(u139Path); err != nil {
		t.Fatalf("u139 strm should be kept: %v", err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan strm should be cleaned: %v", err)
	}
}
