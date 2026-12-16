package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestCollectLocalDirectoryPathsAndAggregateDiskUsage(t *testing.T) {
	rawDirs := []map[string]any{
		{
			"name":            "电影本地",
			"storage":         "local",
			"download_path":   "/media/downloads/movies",
			"library_storage": "local",
			"library_path":    "/media/library/movies",
		},
		{
			"name":            "剧集上传115",
			"storage":         "local",
			"download_path":   "/media/downloads/tv",
			"library_storage": "u115",
			"library_path":    "/云盘/剧集",
		},
		{
			"name":            "纯云盘整理",
			"storage":         "u115",
			"download_path":   "/云盘/待整理",
			"library_storage": "u115",
			"library_path":    "/云盘/电影",
		},
		{
			"name":            "第二块机械盘",
			"storage":         "",
			"download_path":   "/media2/movies/",
			"library_storage": "local",
			"library_path":    "/media/library/movies/", // 重复路径应去重
		},
	}

	paths := collectLocalDirectoryPaths(rawDirs)
	wantPaths := []string{
		filepath.Clean("/media/downloads/movies"),
		filepath.Clean("/media/library/movies"),
		filepath.Clean("/media/downloads/tv"),
		filepath.Clean("/media2/movies"),
	}
	if len(paths) != len(wantPaths) {
		t.Fatalf("collectLocalDirectoryPaths count mismatch: got=%v want=%v", paths, wantPaths)
	}
	for i := range wantPaths {
		if paths[i] != wantPaths[i] {
			t.Fatalf("path[%d]=%q want %q", i, paths[i], wantPaths[i])
		}
	}

	// 模拟两块物理盘：/media/* 共享同一 FSID（含 Btrfs 多子卷），/media2/* 为独立 FSID，/config 为小 SSD
	fakeMounts := map[string]fsUsageSample{
		filepath.Clean("/media/downloads/movies"): {fsKey: "fsid:{[101 202]}", total: 20_000, used: 8_000, avail: 12_000},
		filepath.Clean("/media/library/movies"):   {fsKey: "fsid:{[101 202]}", total: 20_000, used: 8_000, avail: 12_000},
		filepath.Clean("/media/downloads/tv"):     {fsKey: "fsid:{[101 202]}", total: 20_000, used: 8_000, avail: 12_000},
		filepath.Clean("/media2/movies"):          {fsKey: "fsid:{[303 404]}", total: 10_000, used: 3_000, avail: 7_000},
		"/config":                                 {fsKey: "fsid:{[999 888]}", total: 2_000, used: 500, avail: 1_500},
	}
	probe := func(p string) (fsUsageSample, bool) {
		s, ok := fakeMounts[p]
		return s, ok
	}

	// 1. 多盘累加且同 FSID 去重（不统计 /config SSD）
	total, used, avail := aggregateLocalDiskUsage(paths, "/config", probe)
	if total != 30_000 || used != 11_000 || avail != 19_000 {
		t.Fatalf("multi-volume aggregation wrong: total=%d used=%d avail=%d", total, used, avail)
	}

	// 2. 配置的本地目录全部不存在时，回退至 fallbackPath (/config)
	fbTotal, fbUsed, fbAvail := aggregateLocalDiskUsage([]string{"/nonexistent/a", "/nonexistent/b"}, "/config", probe)
	if fbTotal != 2_000 || fbUsed != 500 || fbAvail != 1_500 {
		t.Fatalf("fallback to ConfigDir failed: total=%d used=%d avail=%d", fbTotal, fbUsed, fbAvail)
	}
}

func TestDashboardAndLocalStorageUsageEndpointsUseConfiguredDirectories(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	mediaDir1 := filepath.Join(tmpRoot, "media", "movies")
	mediaDir2 := filepath.Join(tmpRoot, "media", "tv")
	for _, d := range []string{cfgDir, mediaDir1, mediaDir2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(cfgDir, "test.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "本地电影",
			"storage":         "local",
			"download_path":   mediaDir1,
			"library_storage": "local",
			"library_path":    mediaDir2,
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	srv := NewServer(Dependencies{
		DB: database,
		Config: &config.Manager{
			Bootstrap: &config.BootstrapConfig{ConfigDir: cfgDir},
		},
	})

	// 同一物理分区下配置两个子目录，容量应被去重为单次分区容量，且两接口数值一致
	wantSample, ok := statFSUsage(mediaDir1)
	if !ok || wantSample.total == 0 {
		t.Fatalf("statFSUsage failed on temp dir %s", mediaDir1)
	}

	dashRec := httptest.NewRecorder()
	srv.handleDashboardStorage(dashRec, httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/storage", nil))
	if dashRec.Code != http.StatusOK {
		t.Fatalf("dashboard storage status=%d body=%s", dashRec.Code, dashRec.Body.String())
	}
	var dashBody struct {
		TotalStorage uint64 `json:"total_storage"`
		UsedStorage  uint64 `json:"used_storage"`
	}
	if err := json.Unmarshal(dashRec.Body.Bytes(), &dashBody); err != nil {
		t.Fatalf("unmarshal dashboard storage: %v", err)
	}
	if dashBody.TotalStorage != wantSample.total {
		t.Fatalf("dashboard total_storage=%d want=%d (must deduplicate same filesystem)", dashBody.TotalStorage, wantSample.total)
	}

	usageReq := httptest.NewRequest(http.MethodGet, "/api/v1/storage/usage/local", nil)
	usageReq.SetPathValue("name", "local")
	usageRec := httptest.NewRecorder()
	srv.handleStorageUsage(usageRec, usageReq)
	if usageRec.Code != http.StatusOK {
		t.Fatalf("storage usage local status=%d body=%s", usageRec.Code, usageRec.Body.String())
	}
	var usageBody struct {
		Total      uint64 `json:"total"`
		Used       uint64 `json:"used"`
		Available  uint64 `json:"available"`
		Configured bool   `json:"configured"`
	}
	if err := json.Unmarshal(usageRec.Body.Bytes(), &usageBody); err != nil {
		t.Fatalf("unmarshal storage usage: %v", err)
	}
	if !usageBody.Configured || usageBody.Total != wantSample.total || usageBody.Total != dashBody.TotalStorage {
		t.Fatalf("storage/usage/local mismatch: %+v vs dashboard total=%d", usageBody, dashBody.TotalStorage)
	}
}
