package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// TestBatch2D_H20R0304_LifeEventMultiCloudStorageIsolation 验证 H20-R03-04：
// u139 与 u115 共享相同 cloud_dir（/Shared）但指向各自本地 STRM 目录时，
// 文件级 LifeEvent 删除/新增/改名严格按 StorageSlug 隔离，绝不跨云误删或错写。
func TestBatch2D_H20R0304_LifeEventMultiCloudStorageIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dir139 := filepath.Join(tmp, "strm139")
	dir115 := filepath.Join(tmp, "strm115")
	for _, d := range []string{dir139, dir115} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "lifeevent.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// u139 映射刻意排在 u115 之前
	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir": dir115,
		"custom_mappings": []map[string]any{
			{
				"id":           "m139",
				"name":         "c139",
				"storage_slug": "u139",
				"cloud_dir":    "/Shared",
				"strm_dir":     dir139,
				"enabled":      true,
				"auto_sync":    true,
			},
			{
				"id":           "m115",
				"name":         "c115",
				"storage_slug": "u115",
				"cloud_dir":    "/Shared",
				"strm_dir":     dir115,
				"enabled":      true,
				"auto_sync":    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/Shared", StrmRoot: dir115},
		RedirectBaseURL: "http://example.com/redirect",
		SigningSecret:   "batch2d-lifeevent-secret",
		Store:           database,
	})
	writer.SetPathGuard([]string{dir139, dir115}, nil, nil)

	relMovie, err := domain.NewMediaRelPath("movie.mkv")
	if err != nil {
		t.Fatal(err)
	}
	strm139Path := filepath.Join(dir139, "movie.strm")
	if _, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:   relMovie,
		TargetStrmPath: strm139Path,
		StorageSlug:    "u139",
		RemoteFileID:   "fid139own",
		CloudPath:      "/Shared/movie.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	u115MovieStrm := filepath.Join(dir115, "movie.strm")
	if _, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:   relMovie,
		TargetStrmPath: u115MovieStrm,
		StorageSlug:    "u115",
		RemoteFileID:   "fid115own",
		PickCode:       "pc115own",
		CloudPath:      "/Shared/movie.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.New(16)
	unsub := bindCloudLifeEventToStrm(bus, database, dir115, "http://example.com/redirect", writer, nil)
	defer unsub()

	// 1. u115 云端删除事件 -> 仅删 u115 自己的 movie.strm，严禁误删 u139 的 movie.strm 与 DB 记录
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeDelete,
		StorageSlug:  "u115",
		RemoteFileID: "fid115own",
		PickCode:     "pc115own",
		CloudPath:    "/Shared/movie.mkv",
		IsDir:        false,
	})
	if err := bus.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(strm139Path); err != nil {
		t.Fatalf("u139 的 movie.strm 不应被 u115 删除事件误删: %v", err)
	}
	if rec139, _ := database.GetStrmByPath(ctx, strm139Path); rec139 == nil {
		t.Fatalf("u139 的 DB 记录不应被误删")
	}
	if _, err := os.Stat(u115MovieStrm); !os.IsNotExist(err) {
		t.Fatalf("u115 的 movie.strm 应已被删除: %v", err)
	}
	if rec115, _ := database.GetStrmByPath(ctx, u115MovieStrm); rec115 != nil {
		t.Fatalf("u115 的 DB 记录应已被删除: %+v", rec115)
	}

	// 2. u115 云端新增事件 -> STRM 必须写入 dir115，绝不写进 dir139
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeAdd,
		StorageSlug:  "u115",
		RemoteFileID: "fid115add",
		PickCode:     "pc115add",
		CloudPath:    "/Shared/new115.mkv",
		FileSize:     2048,
		IsDir:        false,
	})
	if err := bus.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir115, "new115.strm")); err != nil {
		t.Fatalf("u115 新增事件应写入 dir115: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir139, "new115.strm")); !os.IsNotExist(err) {
		t.Fatalf("u115 新增事件不应串写进 dir139: %v", err)
	}

	// 3. u115 云端改名事件 -> 仅在 dir115 内迁移，不影响 dir139
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeRename,
		StorageSlug:  "u115",
		RemoteFileID: "fid115add",
		PickCode:     "pc115add",
		OldCloudPath: "/Shared/new115.mkv",
		CloudPath:    "/Shared/renamed115.mkv",
		FileSize:     2048,
		IsDir:        false,
	})
	if err := bus.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir115, "renamed115.strm")); err != nil {
		t.Fatalf("u115 改名事件应在 dir115 生成 renamed115.strm: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir115, "new115.strm")); !os.IsNotExist(err) {
		t.Fatalf("u115 旧 new115.strm 应已清理: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir139, "renamed115.strm")); !os.IsNotExist(err) {
		t.Fatalf("u115 改名事件不应串写进 dir139: %v", err)
	}
}
