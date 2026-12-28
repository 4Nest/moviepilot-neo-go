package api_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestIssue469_ProductionWiringDownloaderLocalRootsAndCapability(t *testing.T) {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("/tmp", "mp-api-469-*")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(cfgDir, "test.db")})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	dlQB := filepath.Join(tmpDir, "dl_qb")
	dlBT := filepath.Join(tmpDir, "dl_bt")
	dlRoot := filepath.Join(tmpDir, "dl_root")
	dlMapped := filepath.Join(tmpDir, "dl_mapped")
	dlDisabled := filepath.Join(tmpDir, "dl_disabled")
	for _, d := range []string{dlQB, dlBT, dlRoot, dlMapped, dlDisabled} {
		_ = os.MkdirAll(d, 0o755)
	}

	if err := database.SetConfig(ctx, "Downloaders", []map[string]any{
		{
			"name":    "qb-main",
			"enabled": true,
			"config": map[string]any{
				"save_path":     "local:" + dlQB,
				"bt_save_path":  dlBT,
				"download_root": dlRoot,
				"path_mappings": []map[string]any{
					{"remote_prefix": "/container_only_remote", "local_prefix": dlMapped},
				},
			},
		},
		{
			"name":    "tr-disabled",
			"enabled": false,
			"config": map[string]any{
				"save_path": dlDisabled,
			},
		},
		{
			"name":    "cloud-entry",
			"enabled": true,
			"config": map[string]any{
				"save_path": "u115:/CloudDownloads",
			},
		},
	}); err != nil {
		t.Fatalf("SetConfig Downloaders failed: %v", err)
	}

	dlMgr := downloader.NewMultiManager(nil)
	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		DB:         database,
		Downloader: dlMgr,
	})

	provider, ok := caps.Downloader.(pluginhost.DownloaderLocalRootProvider)
	if !ok {
		t.Fatal("生产装配的 caps.Downloader 必须实现 pluginhost.DownloaderLocalRootProvider")
	}

	roots, err := provider.ListDownloaderLocalRoots(ctx)
	if err != nil {
		t.Fatalf("ListDownloaderLocalRoots failed: %v", err)
	}
	for _, want := range []string{dlQB, dlBT, dlRoot, dlMapped} {
		if !slices.Contains(roots, filepath.Clean(want)) {
			t.Fatalf("期望包含下载器本地根目录 %q，实际=%v", want, roots)
		}
	}
	for _, forbidden := range []string{
		filepath.Clean("/container_only_remote"),
		filepath.Clean(dlDisabled),
		"/CloudDownloads",
	} {
		if slices.Contains(roots, forbidden) {
			t.Fatalf("不应包含远端容器/禁用下载器/云盘路径 %q，实际=%v", forbidden, roots)
		}
	}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(cfgDir, "plugins"),
		ConfigDir:  cfgDir,
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(ctx)

	if features := mgr.HostFeatures(); !slices.Contains(features, "storage.move.v1") {
		t.Fatalf("生产装配后 HostFeatures 必须宣告 storage.move.v1，实际=%v", features)
	}
}
