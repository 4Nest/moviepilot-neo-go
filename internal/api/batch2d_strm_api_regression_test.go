package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatch2D_H20R0304_MultiCloudResolveStrmPathForStorage 验证 H20-R03-04：
// u115 与 u139 同时映射 /media 到各自独立 STRM 目录时，ResolveStrmPathForCloudForStorage 严格按 storage_slug 路由。
func TestBatch2D_H20R0304_MultiCloudResolveStrmPathForStorage(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "multicloud.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	strm115 := filepath.Join(tmp, "strm_u115")
	strm139 := filepath.Join(tmp, "strm_u139")
	defaultStrm := filepath.Join(tmp, "strm_default")

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "115 媒体库",
			"storage":         "local",
			"download_path":   filepath.Join(tmp, "dl_115"),
			"library_storage": "u115",
			"library_path":    "/media",
			"strm_output_dir": strm115,
			"enabled":         true,
		},
		{
			"name":            "139 媒体库",
			"storage":         "local",
			"download_path":   filepath.Join(tmp, "dl_139"),
			"library_storage": "u139",
			"library_path":    "/media",
			"strm_output_dir": strm139,
			"enabled":         true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	cfg := LoadStrmRuntimeConfig(ctx, database, defaultStrm, "http://127.0.0.1:3801/redirect")
	if len(cfg.EffectiveMappings) != 2 {
		t.Fatalf("期望 2 条多云独立映射，实际=%d", len(cfg.EffectiveMappings))
	}

	rel, err := domain.NewMediaRelPath("Movies/Dune (2024)/Dune (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}
	fallbackProj := domain.PathProjector{
		LocalRoot: filepath.Join(tmp, "local_lib"),
		CloudRoot: "/media",
		StrmRoot:  defaultStrm,
	}

	got139 := ResolveStrmPathForCloudForStorage("u139", "/media/Movies/Dune (2024)/Dune (2024).mkv", rel, cfg, fallbackProj)
	want139 := filepath.Join(strm139, "Movies", "Dune (2024)", "Dune (2024).strm")
	if got139 != want139 {
		t.Fatalf("u139 应落盘到 %q，实际=%q", want139, got139)
	}

	got115 := ResolveStrmPathForCloudForStorage("u115", "/media/Movies/Dune (2024)/Dune (2024).mkv", rel, cfg, fallbackProj)
	want115 := filepath.Join(strm115, "Movies", "Dune (2024)", "Dune (2024).strm")
	if got115 != want115 {
		t.Fatalf("u115 应落盘到 %q，实际=%q", want115, got115)
	}
}

// TestBatch2D_H20R0604_PreviewMediaInfoScopedByStorageAndPickCode 验证 H20-R06-04：
// STRM 单条 preview 接口按 (storage_slug, media_key/pick_code) 精确检索 MediaInfo，绝不返回异云或洗版旧版媒体信息。
func TestBatch2D_H20R0604_PreviewMediaInfoScopedByStorageAndPickCode(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "preview_mi.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	u115StrmPath := filepath.Join(tmp, "u115.strm")
	u139StrmPath := filepath.Join(tmp, "u139.strm")
	u115WashStrmPath := filepath.Join(tmp, "u115_wash.strm")
	for _, p := range []string{u115StrmPath, u139StrmPath, u115WashStrmPath} {
		if err := os.WriteFile(p, []byte("http://example.com/redirect/demo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const sharedRel = "Movies/Common/shared.mkv"
	for _, rec := range []*domain.StrmRecord{
		{
			StrmPath:     u115StrmPath,
			MediaRelPath: sharedRel,
			StorageSlug:  "u115",
			RemoteFileID: "fid_prev_115",
			PickCode:     "pc_prev_115",
			CloudPath:    "/media115/shared.mkv",
		},
		{
			StrmPath:     u139StrmPath,
			MediaRelPath: sharedRel,
			StorageSlug:  "u139",
			RemoteFileID: "fid_prev_139",
			CloudPath:    "/media139/shared.mkv",
		},
		{
			StrmPath:     u115WashStrmPath,
			MediaRelPath: sharedRel,
			StorageSlug:  "u115",
			RemoteFileID: "fid_prev_115_wash",
			PickCode:     "pc_prev_115_wash",
			CloudPath:    "/media115/shared_wash.mkv",
		},
	} {
		if err := database.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_prev_115",
		MediaRelPath: sharedRel,
		PickCode:     "pc_prev_115",
		Container:    "mkv",
		VideoRange:   "HDR10",
		ProbeStatus:  "ready",
		Streams:      []domain.MediaStream{{Index: 0, Type: "Video", Codec: "hevc"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u139",
		MediaKey:     "file:fid_prev_139",
		MediaRelPath: sharedRel,
		Container:    "mp4",
		VideoRange:   "SDR",
		ProbeStatus:  "ready",
		Streams:      []domain.MediaStream{{Index: 0, Type: "Video", Codec: "h264"}},
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{deps: Dependencies{DB: database}}
	callPreview := func(strmPath string) *domain.StrmMediaInfo {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"strm_path": strmPath, "action": "preview"})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/records/action", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rw := httptest.NewRecorder()
		srv.handleCloudStrmRecordAction(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("preview status=%d body=%s", rw.Code, rw.Body.String())
		}
		var resp struct {
			Success bool `json:"success"`
			Data    struct {
				MediaInfo *domain.StrmMediaInfo `json:"mediainfo"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rw.Body.Bytes(), &resp); err != nil || !resp.Success {
			t.Fatalf("unmarshal preview failed: err=%v body=%s", err, rw.Body.String())
		}
		return resp.Data.MediaInfo
	}

	// 1. u115 记录必须返回 u115 自己的 HDR10 mkv，不能串到后写入的 u139
	mi115 := callPreview(u115StrmPath)
	if mi115 == nil || mi115.StorageSlug != "u115" || mi115.Container != "mkv" || mi115.VideoRange != "HDR10" {
		t.Fatalf("u115 preview 返回了错误 MediaInfo: %+v", mi115)
	}

	// 2. u139 记录返回 u139 自己的 SDR mp4
	mi139 := callPreview(u139StrmPath)
	if mi139 == nil || mi139.StorageSlug != "u139" || mi139.Container != "mp4" {
		t.Fatalf("u139 preview 返回了错误 MediaInfo: %+v", mi139)
	}

	// 3. u115 未探测的洗版新 pick_code 记录绝不能串用旧 pc_prev_115 缓存
	miWash := callPreview(u115WashStrmPath)
	if miWash != nil {
		t.Fatalf("未探测的新 pick_code 不应串用旧版 MediaInfo: %+v", miWash)
	}
}
