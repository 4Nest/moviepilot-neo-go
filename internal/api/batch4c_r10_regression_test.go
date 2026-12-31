package api

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// H20-R10-01: DB 与 pluginLocalUserAdapter 双层保护禁止修改/改名/删除任何 is_superuser=true 账号，同时保留系统内部 SetUserActive 能力。
func TestBatch4C_R10_01_DBAndAdapterProtectNonDefaultSuperuser(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if _, err := database.CreateUser(ctx, &db.User{Name: "admin", IsActive: true, IsSuperuser: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{Name: "secadmin", IsActive: true, IsSuperuser: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{Name: "member", IsActive: true, IsSuperuser: false}); err != nil {
		t.Fatal(err)
	}

	adapter := &pluginLocalUserAdapter{db: database}

	// 1. 插件适配器层拒绝停用、改名、删除非默认超管 secadmin
	if err := adapter.SetMPUserStatus(ctx, "secadmin", false); !errors.Is(err, pluginhost.ErrSuperuserProtected) {
		t.Fatalf("expected ErrSuperuserProtected on SetMPUserStatus(secadmin), got %v", err)
	}
	if err := adapter.RenameMPUserCascade(ctx, "secadmin", "secadmin_new"); !errors.Is(err, pluginhost.ErrSuperuserProtected) {
		t.Fatalf("expected ErrSuperuserProtected on RenameMPUserCascade(secadmin), got %v", err)
	}
	if err := adapter.RenameMPUserCascade(ctx, "member", "secadmin"); !errors.Is(err, pluginhost.ErrSuperuserProtected) {
		t.Fatalf("expected ErrSuperuserProtected on RenameMPUserCascade(->secadmin), got %v", err)
	}
	if err := adapter.DeleteMPUser(ctx, "secadmin"); !errors.Is(err, pluginhost.ErrSuperuserProtected) {
		t.Fatalf("expected ErrSuperuserProtected on DeleteMPUser(secadmin), got %v", err)
	}

	// 2. DB 底层 SetNonSuperuserActive 与 UpdateUserNameCascade 同样直接拦截
	if err := database.SetNonSuperuserActive(ctx, "secadmin", false); !errors.Is(err, db.ErrSuperuserProtected) {
		t.Fatalf("expected db.ErrSuperuserProtected on SetNonSuperuserActive(secadmin), got %v", err)
	}
	if err := database.UpdateUserNameCascade(ctx, "secadmin", "secadmin_new"); !errors.Is(err, db.ErrSuperuserProtected) {
		t.Fatalf("expected db.ErrSuperuserProtected on UpdateUserNameCascade(secadmin), got %v", err)
	}

	// 3. 普通用户操作正常生效
	if err := adapter.SetMPUserStatus(ctx, "member", false); err != nil {
		t.Fatalf("SetMPUserStatus(member) failed: %v", err)
	}
	if err := adapter.RenameMPUserCascade(ctx, "member", "member_renamed"); err != nil {
		t.Fatalf("RenameMPUserCascade(member) failed: %v", err)
	}
	renamed, err := database.GetUserByName(ctx, "member_renamed")
	if err != nil || renamed == nil || renamed.IsActive {
		t.Fatalf("expected disabled member_renamed, got user=%+v err=%v", renamed, err)
	}

	// 4. 确认 secadmin 仍活跃且未改名
	sec, err := database.GetUserByName(ctx, "secadmin")
	if err != nil || sec == nil || !sec.IsActive || !sec.IsSuperuser {
		t.Fatalf("secadmin must stay intact, got user=%+v err=%v", sec, err)
	}
}

// H20-R10-07: 存在老版 plugin.<id> 迁移键时，显式保存空配置 {} 或 DeletePluginConfig 后绝不回退复活旧配置。
func TestBatch4C_R10_07_LegacyPluginConfigDoesNotRevive(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	const pluginID = "B4CLegacyDemo"
	legacyVal := map[string]any{"enabled": true, "secret_mode": "legacy_value"}
	if err := database.SetConfig(ctx, "plugin."+pluginID, legacyVal); err != nil {
		t.Fatal(err)
	}

	caps := NewPluginCapabilities(database, nil, nil, nil, nil, nil, nil, nil)
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  tmpDir,
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	// 1. 首次读取迁移老配置到 PluginConfig:<id>
	cfg1, err := mgr.GetPluginConfig(ctx, pluginID)
	if err != nil {
		t.Fatal(err)
	}
	if cfg1["secret_mode"] != "legacy_value" {
		t.Fatalf("expected initial migrated legacy config, got %v", cfg1)
	}

	// 2. 即使老键被外部再次写入，显式保存空配置 {} 后读取仍必须返回空 map，不得回退复活老键
	if err := database.SetConfig(ctx, "plugin."+pluginID, legacyVal); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	cfgAfterEmpty, err := mgr.GetPluginConfig(ctx, pluginID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgAfterEmpty) != 0 {
		t.Fatalf("expected empty config {} preserved without reviving legacy key, got %v", cfgAfterEmpty)
	}

	// 3. 即使老键仍完整保留在 DB 中，调用 DeletePluginConfig（ResetPlugin / Uninstall purge）后读取仍必须返回空 map
	if rawLegacy, okLegacy, lerr := database.GetConfig(ctx, "plugin."+pluginID); lerr != nil || !okLegacy || rawLegacy == nil {
		t.Fatalf("expected legacy key preserved without destruction, ok=%v err=%v", okLegacy, lerr)
	}
	if err := caps.Config.DeletePluginConfig(ctx, pluginID); err != nil {
		t.Fatal(err)
	}
	cfgAfterDelete, err := mgr.GetPluginConfig(ctx, pluginID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgAfterDelete) != 0 {
		t.Fatalf("expected deleted config to stay empty without reviving legacy key, got %v", cfgAfterDelete)
	}
}

type batch4CStubDownloader struct {
	downloader.Downloader
	mu       sync.Mutex
	name     string
	typ      string
	stopped  []string
	started  []string
	addErr   error
	startErr error
}

func (d *batch4CStubDownloader) Name() string { return d.name }
func (d *batch4CStubDownloader) Type() string { return d.typ }

func (d *batch4CStubDownloader) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	h := strings.Repeat("a", 40)
	if len(filter.Hashes) > 0 {
		h = filter.Hashes[0]
	}
	return []downloader.TorrentItem{{Hash: h, Name: "sample_movie.mkv"}}, nil
}

func (d *batch4CStubDownloader) ExportTorrent(_ context.Context, _ string) ([]byte, error) {
	return []byte("d4:infod6:lengthi1e4:name1:aee"), nil
}

func (d *batch4CStubDownloader) GetTorrentFiles(_ context.Context, _ string) ([]downloader.TorrentFile, error) {
	return []downloader.TorrentFile{{Index: 0, Name: "a", Size: 1, Progress: 100, Priority: 1, Wanted: true}}, nil
}

func (d *batch4CStubDownloader) StopTorrents(_ context.Context, hashes []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = append(d.stopped, hashes...)
	return nil
}

func (d *batch4CStubDownloader) StartTorrents(_ context.Context, hashes []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, hashes...)
	return d.startErr
}

func (d *batch4CStubDownloader) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	if d.addErr != nil {
		return nil, d.addErr
	}
	return &downloader.AddResult{Hash: strings.Repeat("a", 40)}, nil
}

// H20-R10-08: TransferTorrent 在 stop_source=true 且目标 AddTorrent 失败时，必须自动尝试恢复启动源种。
func TestBatch4C_R10_08_TransferTorrentResumesSourceOnTargetAddFailure(t *testing.T) {
	ctx := context.Background()
	h := strings.Repeat("a", 40)

	t.Run("resumes_source_when_target_add_fails", func(t *testing.T) {
		src := &batch4CStubDownloader{name: "src-qb", typ: downloader.TypeQBittorrent}
		dst := &batch4CStubDownloader{name: "dst-qb", typ: downloader.TypeQBittorrent, addErr: errors.New("injected target disk full")}

		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-qb", Type: downloader.TypeQBittorrent}, dst)

		a := &pluginDownloaderAdapter{dl: mm}
		res, err := a.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "src-qb",
			TargetDownloader: "dst-qb",
			Hash:             h,
			StopSource:       true,
		})
		if err == nil || res != nil {
			t.Fatalf("expected error on target add failure, got res=%+v err=%v", res, err)
		}

		src.mu.Lock()
		defer src.mu.Unlock()
		if len(src.stopped) != 1 || src.stopped[0] != h {
			t.Fatalf("expected source stopped once, got %v", src.stopped)
		}
		if len(src.started) != 1 || src.started[0] != h {
			t.Fatalf("expected source resumed once after target add failure, got started=%v", src.started)
		}
	})

	t.Run("reports_combined_error_when_resume_also_fails", func(t *testing.T) {
		src := &batch4CStubDownloader{name: "src-qb", typ: downloader.TypeQBittorrent, startErr: errors.New("src rpc offline")}
		dst := &batch4CStubDownloader{name: "dst-qb", typ: downloader.TypeQBittorrent, addErr: errors.New("dst disk full")}

		mm := downloader.NewMultiManager(nil)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "src-qb", Type: downloader.TypeQBittorrent}, src)
		mm.RegisterDriver(downloader.InstanceConfig{Name: "dst-qb", Type: downloader.TypeQBittorrent}, dst)

		a := &pluginDownloaderAdapter{dl: mm}
		_, err := a.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
			SourceDownloader: "src-qb",
			TargetDownloader: "dst-qb",
			Hash:             h,
			StopSource:       true,
		})
		if err == nil || !strings.Contains(err.Error(), "dst disk full") || !strings.Contains(err.Error(), "src rpc offline") {
			t.Fatalf("expected combined target+resume error, got %v", err)
		}
	})
}
