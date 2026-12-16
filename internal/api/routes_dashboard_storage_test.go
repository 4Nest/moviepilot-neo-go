package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
		{
			"name":            "已停用旧盘规则",
			"enabled":         false,
			"storage":         "local",
			"download_path":   "/mnt/disabled_disk",
			"library_storage": "local",
			"library_path":    "/mnt/disabled_lib",
		},
		{
			"name":            "云盘省略目标存储",
			"storage":         "u115",
			"download_path":   "/云盘/待整理2",
			"library_storage": "",       // 应继承 storage=u115，不误判为 local
			"library_path":    "/media", // 不应被误收集
		},
		{
			"name":            "不整理模式隐藏目标路径",
			"storage":         "local",
			"download_path":   "/media/downloads/tv",
			"monitor_type":    "", // 前端隐藏目标栏，跳过残留默认 library_path
			"library_storage": "local",
			"library_path":    "/media/stale_hidden",
		},
		{
			"name":          "非绝对路径忽略",
			"storage":       "local",
			"download_path": "relative/path",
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

	// 3. 尚未创建的叶子子目录应向上落到最近已挂载的非根祖先卷，但未挂载到根分区的目录不得误算根盘
	ancestorMounts := map[string]fsUsageSample{
		"/":       {fsKey: "fsid:1:1", total: 500, used: 100, avail: 400},
		"/mnt":    {fsKey: "fsid:1:1", total: 500, used: 100, avail: 400}, // 与根分区相同
		"/media":  {fsKey: "btrfs:pool1", total: 20_000, used: 8_000, avail: 12_000},
		"/media2": {fsKey: "zfs:tank", total: 10_000, used: 2_000, avail: 8_000},
		"/config": {fsKey: "fsid:9:9", total: 2_000, used: 500, avail: 1_500},
	}
	ancestorProbe := func(p string) (fsUsageSample, bool) {
		s, ok := ancestorMounts[p]
		return s, ok
	}
	aTotal, aUsed, aAvail := aggregateLocalDiskUsage(
		[]string{"/media/movies/new", "/media2/anime/2026", "/mnt/usb_unmounted/movies"},
		"/config",
		ancestorProbe,
	)
	if aTotal != 30_000 || aUsed != 10_000 || aAvail != 20_000 {
		t.Fatalf("ancestor walkup aggregation wrong: total=%d used=%d avail=%d (must include /media + /media2 and ignore /mnt on rootfs)", aTotal, aUsed, aAvail)
	}
}

func TestParseMountinfoSourceForDev_BtrfsAndZFS(t *testing.T) {
	const sampleMountinfo = `
128 35 0:42 /@downloads /volume1/downloads rw,relatime shared:1 - btrfs /dev/mapper/cachedev_0 rw,ssd
129 35 0:43 /@media /volume1/media rw,relatime shared:2 - btrfs /dev/mapper/cachedev_0 rw,ssd
210 35 0:55 / /tank/downloads rw,relatime - zfs tank/downloads rw,xattr
211 35 0:56 / /tank/media rw,relatime - zfs tank/media rw,xattr
`
	// Linux dev_t encoding for minor <= 255: (major << 8) | minor
	dev42 := uint64(42)
	dev43 := uint64(43)
	maj42, min42 := linuxDevMajorMinor(dev42)
	maj43, min43 := linuxDevMajorMinor(dev43)
	ft1, src1, ok1 := parseMountinfoSourceForDev(sampleMountinfo, maj42, min42)
	ft2, src2, ok2 := parseMountinfoSourceForDev(sampleMountinfo, maj43, min43)
	if !ok1 || !ok2 || ft1 != "btrfs" || ft2 != "btrfs" || src1 != src2 || src1 != "/dev/mapper/cachedev_0" {
		t.Fatalf("btrfs subvolumes should resolve to same mount source: (%v,%q,%q) vs (%v,%q,%q)", ok1, ft1, src1, ok2, ft2, src2)
	}

	maj55, min55 := linuxDevMajorMinor(55)
	maj56, min56 := linuxDevMajorMinor(56)
	_, zsrc1, zok1 := parseMountinfoSourceForDev(sampleMountinfo, maj55, min55)
	_, zsrc2, zok2 := parseMountinfoSourceForDev(sampleMountinfo, maj56, min56)
	if !zok1 || !zok2 {
		t.Fatalf("zfs datasets should match mountinfo")
	}
	pool1 := strings.SplitN(zsrc1, "/", 2)[0]
	pool2 := strings.SplitN(zsrc2, "/", 2)[0]
	if pool1 != "tank" || pool2 != "tank" {
		t.Fatalf("zfs datasets should normalize to same zpool 'tank', got %q and %q", pool1, pool2)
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
