package api

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue510_PluginDirectoryAdapterFilteringAndDownloaderRoots(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	cfgDir := filepath.Join(base, "config")
	pluginsDir := filepath.Join(cfgDir, "plugins")
	libRoot := filepath.Join(base, "library")
	dlOnlyRoot := filepath.Join(base, "seeding")
	dlDisabledRoot := filepath.Join(base, "disabled_seeding")
	for _, d := range []string{cfgDir, pluginsDir, libRoot, dlOnlyRoot, dlDisabledRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3812,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue510_secret_key",
		ResourceSecretKey:                "issue510_res_secret_key",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	cfgMgr := config.NewManager(boot, database)

	// 构造指向敏感目录的符号链接候选根，验证插件目录适配器按 realpath 同样过滤
	linkToEtc := filepath.Join(base, "link_etc")
	linkToCfg := filepath.Join(base, "link_cfg")
	if err := os.Symlink("/etc", linkToEtc); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cfgDir, linkToCfg); err != nil {
		t.Fatal(err)
	}

	// 写入包含非法本地根、合法本地根、以及云盘目录的原始 Directories 配置
	origDirs := []map[string]any{
		{"name": "bad-slash", "storage": "local", "download_path": "/", "enabled": true},
		{"name": "bad-etc", "storage": "local", "download_path": "/etc", "enabled": true},
		{"name": "bad-cfg", "storage": "local", "library_storage": "local", "library_path": cfgDir, "enabled": true},
		{"name": "bad-link-etc", "storage": "local", "download_path": linkToEtc, "enabled": true},
		{"name": "mixed-bad-dl-good-lib", "storage": "local", "download_path": "/", "library_storage": "local", "library_path": libRoot, "media_type": "电影", "enabled": true},
		{"name": "cloud-115", "storage": "u115", "download_path": "/movies", "library_storage": "u115", "library_path": "/Media/Movies", "enabled": true},
	}
	if err := database.SetConfig(ctx, "Directories", origDirs); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}
	if err := database.SetConfig(ctx, "Downloaders", []map[string]any{
		{"name": "qb-main", "enabled": true, "save_path": dlOnlyRoot},
		{"name": "qb-dup-lib", "enabled": true, "save_path": libRoot},
		{"name": "qb-disabled", "enabled": false, "save_path": dlDisabledRoot},
		{"name": "qb-bad-roots", "enabled": true, "save_path": "/", "config": map[string]any{"bt_save_path": "/etc", "download_root": cfgDir}},
		{"name": "qb-bad-link", "enabled": true, "save_path": linkToCfg},
	}); err != nil {
		t.Fatalf("写入 Downloaders 失败: %v", err)
	}

	dirAdapter := &pluginDirectoryAdapter{
		db:         database,
		cfg:        cfgMgr,
		pluginsDir: pluginsDir,
	}
	got, err := dirAdapter.ListDirectories(ctx)
	if err != nil {
		t.Fatalf("ListDirectories 失败: %v", err)
	}

	// 期望仅返回 3 项：mixed-bad-dl-good-lib（非法 download_path="/" 被清空，保留 libRoot）、cloud-115、以及去重后的 dlOnlyRoot
	if len(got) != 3 {
		t.Fatalf("期望 3 条过滤并合并后的目录项，实际(%d): %+v", len(got), got)
	}

	var foundLib, foundCloud, foundDL bool
	for _, d := range got {
		if d.DownloadPath == "/" || d.DownloadPath == "/etc" || d.DownloadPath == cfgDir || d.DownloadPath == dlDisabledRoot {
			t.Fatalf("不应暴露非法或禁用下载器路径: %+v", d)
		}
		if d.LibraryPath == "/" || d.LibraryPath == "/etc" || d.LibraryPath == cfgDir {
			t.Fatalf("不应暴露非法媒体库路径: %+v", d)
		}
		switch {
		case d.Name == "mixed-bad-dl-good-lib":
			foundLib = true
			if d.DownloadPath != "" || d.LibraryPath != libRoot {
				t.Fatalf("mixed 项应仅清空非法 download_path 并保留合法 library_path: %+v", d)
			}
		case d.Name == "cloud-115":
			foundCloud = true
			if d.Storage != "u115" || d.LibraryPath != "/Media/Movies" {
				t.Fatalf("云盘项应保持原样: %+v", d)
			}
		case d.DownloadPath == dlOnlyRoot:
			foundDL = true
			if d.Storage != "local" || d.LibraryStorage != "" || d.LibraryPath != "" || d.StrmPath != "" || d.MonitorType != "" || d.TransferType != "" {
				t.Fatalf("补充的下载器只读项不得伪造媒体库/STRM/监控字段: %+v", d)
			}
		}
	}
	if !foundLib || !foundCloud || !foundDL {
		t.Fatalf("目录项缺失: lib=%v cloud=%v dl=%v got=%+v", foundLib, foundCloud, foundDL, got)
	}

	// 验证原始数据库 Directories 配置未被改写
	rawStored, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok {
		t.Fatalf("读取原始 Directories 配置失败: ok=%v err=%v", ok, err)
	}
	storedArr, _ := rawStored.([]any)
	if len(storedArr) != len(origDirs) {
		t.Fatalf("插件视角过滤不得修改原始 Directories 配置，期望 %d 项，实际 %d 项", len(origDirs), len(storedArr))
	}

	// 验证下载器补充项不会污染 pluginLibraryAdapter 的授权媒体库边界
	insertTransferHistoryRow(t, database, filepath.Join(dlOnlyRoot, "SeededMovie", "SeededMovie.mkv"), "local", "电影", "做种目录电影", "2026", 77001, "", "", "", "2026-12-20 10:00:00", 1024, "")
	insertTransferHistoryRow(t, database, filepath.Join(libRoot, "LibMovie", "LibMovie.mkv"), "local", "电影", "媒体库电影", "2026", 77002, "", "", "", "2026-12-20 10:00:00", 2048, "")

	libAdapter := &pluginLibraryAdapter{db: database, cfg: cfgMgr, signSecret: boot.ResourceSecretKey}
	page, err := libAdapter.ListLibraryMedia(ctx, pluginhost.LibraryRequestContext{
		PluginID:    "LibraryCheckPlug",
		AllowedDirs: got,
	}, pluginsdk.LibraryMediaQuery{})
	if err != nil {
		t.Fatalf("ListLibraryMedia 失败: %v", err)
	}
	if page.Total != 1 || page.Items[0].TMDBID != 77002 {
		t.Fatalf("下载器只读下载目录项不应被视为媒体库根，实际: %+v", page.Items)
	}
}
