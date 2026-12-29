package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// TestGY3_DirLifeEventCrossCloudIsolation 验证 GY-30：
// u115 目录级删除 LifeEvent 按 mappedLocalDir 前缀收集待删记录时，必须严格校验 rec.StorageSlug == eventSlug，
// 绝不跨云物理删除重叠/共享本地 StrmDir 下的光鸭 .strm、伴生 .srt 与 DB 索引记录，同时正常清理本云 u115 记录。
func TestGY3_DirLifeEventCrossCloudIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "gy30_lifeevent.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	sharedLocalRoot := filepath.Join(tmp, "strm")
	u115MapStrmDir := filepath.Join(sharedLocalRoot, "movies")
	localSubDir := filepath.Join(u115MapStrmDir, "sub")

	gyStrmPath := filepath.Join(localSubDir, "GuangYaFilm.strm")
	gySrtPath := filepath.Join(localSubDir, "GuangYaFilm.srt")
	u115StrmPath := filepath.Join(localSubDir, "U115Film.strm")
	u115SrtPath := filepath.Join(localSubDir, "U115Film.srt")
	if err := os.MkdirAll(localSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		p string
		c string
	}{
		{gyStrmPath, "http://mp.local/redirect/s/guangya/f/gy_life_fid_1/GuangYaFilm.mkv\n"},
		{gySrtPath, "1\n00:00:00,000 --> 00:00:01,000\n光鸭字幕\n"},
		{u115StrmPath, "http://mp.local/redirect/p/pc_u115_1/U115Film.mkv\n"},
		{u115SrtPath, "1\n00:00:00,000 --> 00:00:01,000\n115字幕\n"},
	} {
		if err := os.WriteFile(f.p, []byte(f.c), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     gyStrmPath,
		MediaRelPath: "sub/GuangYaFilm.mkv",
		CloudPath:    "/gy-videos/sub/GuangYaFilm.mkv",
		StorageSlug:  "guangya",
		RemoteFileID: "gy_life_fid_1",
	}); err != nil {
		t.Fatalf("upsert gy rec: %v", err)
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u115StrmPath,
		MediaRelPath: "sub/U115Film.mkv",
		CloudPath:    "/media115/sub/U115Film.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "u115_life_fid_1",
		PickCode:     "pc_u115_1",
	}); err != nil {
		t.Fatalf("upsert u115 rec: %v", err)
	}

	proj := domain.PathProjector{CloudRoot: "/media115", StrmRoot: sharedLocalRoot}
	w := strm.NewWriter(strm.WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://mp.local/redirect",
		SigningSecret:    "gy30-secret",
		Store:            d,
		AllowedStrmRoots: []string{sharedLocalRoot},
	})
	w.SetPathGuard([]string{sharedLocalRoot}, nil, nil)
	w.SetProtectedBoundaryDirs([]string{sharedLocalRoot})

	rtCfg := api.StrmRuntimeConfig{
		StrmOutputDir: sharedLocalRoot,
		EffectiveMappings: []strm.SyncMapping{
			{ID: "m-u115", StorageSlug: "u115", CloudDir: "/media115", StrmDir: u115MapStrmDir, Enabled: true},
			{ID: "m-gy", StorageSlug: "guangya", CloudDir: "/gy-videos", StrmDir: filepath.Join(sharedLocalRoot, "gy"), Enabled: true},
		},
	}

	handleCloudDirLifeEvent(ctx, d, sharedLocalRoot, rtCfg, proj, w, cloud115.TreeChangeEvent{
		Kind:        cloud115.TreeChangeDelete,
		StorageSlug: "u115",
		CloudPath:   "/media115/sub",
		IsDir:       true,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// 1. 光鸭 .strm、伴生 .srt 与 DB 索引必须完好保留
	if _, err := os.Stat(gyStrmPath); err != nil {
		t.Fatalf("光鸭 .strm 不应被 u115 目录删除事件误删: %v", err)
	}
	if _, err := os.Stat(gySrtPath); err != nil {
		t.Fatalf("光鸭伴生 .srt 不应被 u115 目录删除事件误删: %v", err)
	}
	if gyDBRec, err := d.GetStrmByPath(ctx, gyStrmPath); err != nil || gyDBRec == nil {
		t.Fatalf("光鸭 DB strm_record 不应被 u115 目录删除事件误删: rec=%+v err=%v", gyDBRec, err)
	}

	// 2. 同目录归属 u115 自身的 .strm、伴生 .srt 与 DB 记录应正常清理
	if _, err := os.Stat(u115StrmPath); !os.IsNotExist(err) {
		t.Fatalf("u115 自身 .strm 应被清理，statErr=%v", err)
	}
	if _, err := os.Stat(u115SrtPath); !os.IsNotExist(err) {
		t.Fatalf("u115 自身伴生 .srt 应被清理，statErr=%v", err)
	}
	if u115DBRec, err := d.GetStrmByPath(ctx, u115StrmPath); err != nil || u115DBRec != nil {
		t.Fatalf("u115 自身 DB 记录应被清理: rec=%+v err=%v", u115DBRec, err)
	}
}
