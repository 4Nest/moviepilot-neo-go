package api

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue460MemConfigStore struct {
	mu   sync.RWMutex
	data map[string]any
}

func newIssue460MemConfigStore() *issue460MemConfigStore {
	return &issue460MemConfigStore{data: map[string]any{}}
}

func (s *issue460MemConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *issue460MemConfigStore) SetConfig(_ context.Context, key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *issue460MemConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

func (s *issue460MemConfigStore) DeleteConfig(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

// issue460SpyDriver 用于精确统计 ListTorrents 调用次数（验证快速路径与层级 1 零额外 RPC）。
type issue460SpyDriver struct {
	name             string
	dlType           string
	torrents         []downloader.TorrentItem
	exportPayload    map[string][]byte
	listCalls        atomic.Int64
	addedSavePaths   []string
	addedMu          sync.Mutex
	allowExport      bool
}

func (d *issue460SpyDriver) Name() string                                    { return d.name }
func (d *issue460SpyDriver) Type() string                                    { return d.dlType }
func (d *issue460SpyDriver) Ping(context.Context) (string, error)            { return "ok", nil }
func (d *issue460SpyDriver) StartTorrents(context.Context, []string) error   { return nil }
func (d *issue460SpyDriver) StopTorrents(context.Context, []string) error    { return nil }
func (d *issue460SpyDriver) Reannounce(context.Context, []string) error      { return nil }
func (d *issue460SpyDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue460SpyDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue460SpyDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue460SpyDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue460SpyDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue460SpyDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue460SpyDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{DeletedCount: 1}, nil
}

func (d *issue460SpyDriver) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.listCalls.Add(1)
	if len(filter.Hashes) == 0 {
		out := make([]downloader.TorrentItem, len(d.torrents))
		copy(out, d.torrents)
		return out, nil
	}
	want := make(map[string]struct{}, len(filter.Hashes))
	for _, h := range filter.Hashes {
		want[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	var out []downloader.TorrentItem
	for _, it := range d.torrents {
		if _, ok := want[strings.ToLower(strings.TrimSpace(it.Hash))]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

func (d *issue460SpyDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.addedMu.Lock()
	d.addedSavePaths = append(d.addedSavePaths, opts.SavePath)
	d.addedMu.Unlock()
	h := "0123456789abcdef0123456789abcdef01234567"
	if len(opts.TorrentBytes) > 0 {
		if extracted, err := downloader.ExtractInfoHash(opts.TorrentBytes, ""); err == nil && extracted != "" {
			h = extracted
		}
	}
	return &downloader.AddResult{Hash: h, Name: "Test.Torrent"}, nil
}

func (d *issue460SpyDriver) ExportTorrent(_ context.Context, hash string) ([]byte, error) {
	if !d.allowExport {
		return nil, downloader.ErrTorrentExportUnsupported
	}
	if b, ok := d.exportPayload[strings.ToLower(strings.TrimSpace(hash))]; ok {
		return append([]byte(nil), b...), nil
	}
	return nil, errors.New("torrent not found")
}

func TestIssue460_WhitelistExemptionFastPathUnknownAndHardBaseline(t *testing.T) {
	ctx := context.Background()
	torrentBytes, torrentHash := buildAPITestTorrent(t, "https://tracker.example.invalid/announce", "Issue460.Sample.2026")

	// ==================== 1. Docker /config、/app、/var/lib、/run/media 白名单放行与快速路径零 RPC ====================
	t.Run("docker_and_system_legit_dirs_whitelist_and_fast_path", func(t *testing.T) {
		store := newIssue460MemConfigStore()
		_ = store.SetConfig(ctx, "Directories", []map[string]any{
			{
				"name":          "docker-dl",
				"storage":       "local",
				"download_path": "local:/config/downloads",
				"enabled":       true,
			},
			{
				"name":          "app-dl",
				"storage":       "local",
				"download_path": "/app/downloads",
				"enabled":       true,
			},
		})

		srcSpy := &issue460SpyDriver{
			name:        "qb-src",
			dlType:      downloader.TypeQBittorrent,
			allowExport: true,
			torrents: []downloader.TorrentItem{
				{
					Hash:     torrentHash,
					Name:     "Issue460.Sample.2026",
					SavePath: "/var/lib/transmission-daemon/downloads",
				},
			},
			exportPayload: map[string][]byte{torrentHash: torrentBytes},
		}
		dstSpy := &issue460SpyDriver{
			name:   "tr-dst",
			dlType: downloader.TypeTransmission,
			torrents: []downloader.TorrentItem{
				{
					Hash:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					Name:     "Existing.Seed",
					SavePath: "/config/snapshot-only",
				},
			},
		}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-src",
			Type: downloader.TypeQBittorrent,
			PathMappings: []downloader.PathMapping{
				{RemotePrefix: "/var/lib/transmission-daemon/downloads", LocalPrefix: "/mnt/tr"},
				{RemotePrefix: "/run/media/user/disk1/downloads", LocalPrefix: "/mnt/disk1"},
			},
		}, srcSpy)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "tr-dst",
			Type: downloader.TypeTransmission,
			PathMappings: []downloader.PathMapping{
				{RemotePrefix: "/run/media/user/disk1/downloads", LocalPrefix: "/mnt/disk1"},
			},
		}, dstSpy)

		cfgMgr := config.NewManager(&config.BootstrapConfig{
			ConfigDir:    "/config",
			DBSQLitePath: "/config/user.db",
		}, store)

		caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
			Config:     cfgMgr,
			Downloader: dlMgr,
			PluginsDir: "/config/plugins",
		})
		ctrlGW := caps.Downloader.(pluginhost.DownloaderControlGateway)

		// 1a. 快速路径：普通路径 /downloads/movies 必须零 ListTorrents RPC 放行
		if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
			Downloader: "qb-src",
			SavePath:   "/downloads/movies",
		}, torrentBytes); err != nil {
			t.Fatalf("fast path /downloads/movies failed: %v", err)
		}
		if got := srcSpy.listCalls.Load(); got != 0 {
			t.Fatalf("fast path must not call ListTorrents, got %d calls", got)
		}

		// 1b. 层级 1（Directories + PathMappings）：/config/downloads、/app/downloads、/var/lib/...、/run/media/... 放行且零 ListTorrents RPC
		for _, allowed := range []string{
			"/config/downloads",
			"/config/downloads/movies",
			"/app/downloads",
			"/app/downloads/tv",
			"/var/lib/transmission-daemon/downloads",
			"/var/lib/transmission-daemon/downloads/hd",
			"/run/media/user/disk1/downloads",
			"/run/media/user/disk1/downloads/anime",
		} {
			if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
				Downloader: "qb-src",
				SavePath:   allowed,
			}, torrentBytes); err != nil {
				t.Fatalf("AddTorrent(%q) expected allowed via tier-1 whitelist, got %v", allowed, err)
			}
		}
		if got := srcSpy.listCalls.Load(); got != 0 {
			t.Fatalf("tier-1 whitelist match must not call ListTorrents, got %d calls", got)
		}

		// 1c. 层级 2（下载器快照精确匹配）：/config/snapshot-only 放行，子目录 /config/snapshot-only/sub 拒绝
		if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
			Downloader: "tr-dst",
			SavePath:   "/config/snapshot-only",
		}, torrentBytes); err != nil {
			t.Fatalf("AddTorrent exact snapshot path expected allowed, got %v", err)
		}
		if dstSpy.listCalls.Load() == 0 {
			t.Fatal("expected tier-2 snapshot lookup to call ListTorrents")
		}
		if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
			Downloader: "tr-dst",
			SavePath:   "/config/snapshot-only/sub",
		}, torrentBytes); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
			t.Fatalf("snapshot exact match must not allow child subdir, got %v", err)
		}

		// 1d. TransferTorrent 放行：命中目标 Directories / PathMappings / 快照，以及跨下载器复用源种子 SavePath
		for _, txPath := range []string{
			"/config/downloads/tv",
			"/app/downloads",
			"/run/media/user/disk1/downloads/seed",
			"/var/lib/transmission-daemon/downloads", // 复用源种子 srcItem.SavePath
			"/config/snapshot-only",                  // 命中目标下载器快照
		} {
			if _, err := ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "tr-dst",
				Hash:             torrentHash,
				SavePath:         txPath,
			}); err != nil {
				t.Fatalf("TransferTorrent(%q) expected allowed, got %v", txPath, err)
			}
		}
	})

	// ==================== 2. 祖先目录白名单放行 + 防反渗 ====================
	t.Run("ancestor_config_dir_whitelist_and_anti_infiltration", func(t *testing.T) {
		store := newIssue460MemConfigStore()
		_ = store.SetConfig(ctx, "Directories", []map[string]any{
			{
				"name":          "unraid-share",
				"storage":       "local",
				"download_path": "/mnt/user",
				"enabled":       true,
			},
		})
		srcSpy := &issue460SpyDriver{
			name:          "qb-src",
			dlType:        downloader.TypeQBittorrent,
			allowExport:   true,
			torrents:      []downloader.TorrentItem{{Hash: torrentHash, Name: "T", SavePath: "/mnt/user/downloads"}},
			exportPayload: map[string][]byte{torrentHash: torrentBytes},
		}
		dstSpy := &issue460SpyDriver{name: "tr-dst", dlType: downloader.TypeTransmission}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, srcSpy)
		dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission}, dstSpy)

		cfgMgr := config.NewManager(&config.BootstrapConfig{
			ConfigDir:    "/mnt/user/appdata/moviepilot",
			DBSQLitePath: "/mnt/user/appdata/moviepilot/user.db",
		}, store)
		caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
			Config:     cfgMgr,
			Downloader: dlMgr,
		})
		ctrlGW := caps.Downloader.(pluginhost.DownloaderControlGateway)

		// 祖先目录 /mnt/user 及其普通子目录 /mnt/user/downloads 放行
		for _, allowed := range []string{"/mnt/user", "/mnt/user/downloads"} {
			if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
				Downloader: "qb-src",
				SavePath:   allowed,
			}, torrentBytes); err != nil {
				t.Fatalf("AddTorrent(%q) expected allowed, got %v", allowed, err)
			}
			if _, err := ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "tr-dst",
				Hash:             torrentHash,
				SavePath:         allowed,
			}); err != nil {
				t.Fatalf("TransferTorrent(%q) expected allowed, got %v", allowed, err)
			}
		}

		// 反渗至 ConfigDir、PluginsDir 及 ConfigDir 下其他未显式白名单子目录必须 403
		for _, blocked := range []string{
			"/mnt/user/appdata/moviepilot",
			"/mnt/user/appdata/moviepilot/plugins",
			"/mnt/user/appdata/moviepilot/plugins/myplug",
			"/mnt/user/appdata/moviepilot/plugin_data",
			"/mnt/user/appdata/moviepilot/user.db",
		} {
			if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
				Downloader: "qb-src",
				SavePath:   blocked,
			}, torrentBytes); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
				t.Fatalf("AddTorrent(%q) expected 403 policy denied, got %v", blocked, err)
			}
			if _, err := ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "tr-dst",
				Hash:             torrentHash,
				SavePath:         blocked,
			}); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
				t.Fatalf("TransferTorrent(%q) expected 403 policy denied, got %v", blocked, err)
			}
		}
	})

	// ==================== 3. 未知陌生路径维持严格 403 ====================
	t.Run("unknown_paths_remain_blocked", func(t *testing.T) {
		srcSpy := &issue460SpyDriver{
			name:          "qb-src",
			dlType:        downloader.TypeQBittorrent,
			allowExport:   true,
			torrents:      []downloader.TorrentItem{{Hash: torrentHash, Name: "T", SavePath: "/downloads/other"}},
			exportPayload: map[string][]byte{torrentHash: torrentBytes},
		}
		dstSpy := &issue460SpyDriver{name: "tr-dst", dlType: downloader.TypeTransmission}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-src", Type: downloader.TypeQBittorrent}, srcSpy)
		dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "tr-dst", Type: downloader.TypeTransmission}, dstSpy)

		cfgMgr := config.NewManager(&config.BootstrapConfig{
			ConfigDir:    "/mnt/user/appdata/moviepilot",
			DBSQLitePath: "/mnt/user/appdata/moviepilot/user.db",
		}, newIssue460MemConfigStore())
		caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
			Config:     cfgMgr,
			Downloader: dlMgr,
		})
		ctrlGW := caps.Downloader.(pluginhost.DownloaderControlGateway)

		for _, unknown := range []string{
			"/config/downloads",
			"/app/downloads",
			"/var/lib/transmission-daemon/downloads",
			"/run/media/user/disk1/downloads",
			"/mnt/user",
		} {
			if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
				Downloader: "qb-src",
				SavePath:   unknown,
			}, torrentBytes); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
				t.Fatalf("AddTorrent unknown path %q expected 403 policy denied, got %v", unknown, err)
			}
			if _, err := ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "tr-dst",
				Hash:             torrentHash,
				SavePath:         unknown,
			}); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
				t.Fatalf("TransferTorrent unknown path %q expected 403 policy denied, got %v", unknown, err)
			}
		}
	})

	// ==================== 4. 硬底线永不豁免（即使白名单/快照存在恶意条目 + 软链逃逸） ====================
	t.Run("hard_baseline_never_exempted_even_if_poisoned_whitelist_or_symlink", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "config")
		customPlugDir := filepath.Join(tmp, "custom_plugins")
		wlRoot := filepath.Join(cfgDir, "downloads")
		unwhitelistedCfgSub := filepath.Join(cfgDir, "private_data")
		for _, d := range []string{filepath.Join(cfgDir, "plugins"), customPlugDir, wlRoot, unwhitelistedCfgSub} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		dbPath := filepath.Join(cfgDir, "user.db")
		_ = os.WriteFile(dbPath, []byte("db"), 0o600)

		symEtc := filepath.Join(wlRoot, "to_etc")
		symCfg := filepath.Join(wlRoot, "to_cfg")
		symPlug := filepath.Join(wlRoot, "to_plug")
		symEscapeSibling := filepath.Join(wlRoot, "to_private_data")
		for link, target := range map[string]string{
			symEtc:           "/etc",
			symCfg:           cfgDir,
			symPlug:          customPlugDir,
			symEscapeSibling: unwhitelistedCfgSub,
		} {
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("symlink %s -> %s: %v", link, target, err)
			}
		}

		// 故意往 Directories 与下载器快照投毒
		store := newIssue460MemConfigStore()
		_ = store.SetConfig(ctx, "Directories", []map[string]any{
			{"name": "poison-etc", "storage": "local", "download_path": "/etc", "enabled": true},
			{"name": "poison-root", "storage": "local", "download_path": "/root", "enabled": true},
			{"name": "poison-proc", "storage": "local", "download_path": "/proc", "enabled": true},
			{"name": "poison-cfg", "storage": "local", "download_path": cfgDir, "enabled": true},
			{"name": "poison-plug", "storage": "local", "download_path": customPlugDir, "enabled": true},
			{"name": "poison-slash", "storage": "local", "download_path": "/", "enabled": true},
			{"name": "legit-wl", "storage": "local", "download_path": wlRoot, "enabled": true},
		})

		srcSpy := &issue460SpyDriver{
			name:        "qb-src",
			dlType:      downloader.TypeQBittorrent,
			allowExport: true,
			torrents: []downloader.TorrentItem{
				{Hash: torrentHash, Name: "PoisonedSrc", SavePath: cfgDir},
				{Hash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Name: "PoisonedEtc", SavePath: "/etc"},
				{Hash: "cccccccccccccccccccccccccccccccccccccccc", Name: "PoisonedPlug", SavePath: filepath.Join(cfgDir, "plugins", "foo")},
			},
			exportPayload: map[string][]byte{torrentHash: torrentBytes},
		}
		dstSpy := &issue460SpyDriver{
			name:   "tr-dst",
			dlType: downloader.TypeTransmission,
			torrents: []downloader.TorrentItem{
				{Hash: "dddddddddddddddddddddddddddddddddddddddd", Name: "PoisonedDB", SavePath: dbPath},
			},
		}

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name:     "qb-src",
			Type:     downloader.TypeQBittorrent,
			SavePath: "/etc",
		}, srcSpy)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name:     "tr-dst",
			Type:     downloader.TypeTransmission,
			SavePath: cfgDir,
		}, dstSpy)

		cfgMgr := config.NewManager(&config.BootstrapConfig{
			ConfigDir:    cfgDir,
			DBSQLitePath: dbPath,
		}, store)
		caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
			Config:     cfgMgr,
			Downloader: dlMgr,
			PluginsDir: customPlugDir,
		})
		ctrlGW := caps.Downloader.(pluginhost.DownloaderControlGateway)

		// 400 类硬底线
		for _, badReq := range []string{"/", "relative/dir", "/downloads/\x00a", "/downloads/\r\na"} {
			if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
				Downloader: "qb-src",
				SavePath:   badReq,
			}, torrentBytes); !errors.Is(err, pluginhost.ErrDownloaderBadRequest) {
				t.Fatalf("AddTorrent(%q) expected ErrDownloaderBadRequest, got %v", badReq, err)
			}
		}

		// 403 类硬底线（即使投毒进入白名单与快照也绝不放行）
		for _, forbidden := range []string{
			"/downloads/../etc",
			"/etc",
			"/etc/nginx",
			"/root",
			"/root/dl",
			"/proc/1",
			cfgDir,
			filepath.Join(cfgDir, "plugins"),
			filepath.Join(cfgDir, "plugins", "foo"),
			customPlugDir,
			filepath.Join(customPlugDir, "sub"),
			dbPath,
			dbPath + "-wal",
			filepath.Join(wlRoot, "user.db"),
			filepath.Join(wlRoot, ".env"),
			filepath.Join(wlRoot, ".ssh", "keys"),
			filepath.Join(wlRoot, "priv.key"),
			symEtc,
			symCfg,
			symPlug,
			symEscapeSibling,
		} {
			if _, err := ctrlGW.AddTorrent(ctx, pluginsdk.AddTorrentRequest{
				Downloader: "qb-src",
				SavePath:   forbidden,
			}, torrentBytes); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
				t.Fatalf("AddTorrent(%q) expected ErrDownloaderPolicyDenied, got %v", forbidden, err)
			}
			if _, err := ctrlGW.TransferTorrent(ctx, pluginsdk.TransferTorrentRequest{
				SourceDownloader: "qb-src",
				TargetDownloader: "tr-dst",
				Hash:             torrentHash,
				SavePath:         forbidden,
			}); !errors.Is(err, pluginhost.ErrDownloaderPolicyDenied) {
				t.Fatalf("TransferTorrent(%q) expected ErrDownloaderPolicyDenied, got %v", forbidden, err)
			}
		}
	})
}

// TestIssue460_EndToEndHostBridgeWithRealDownloaderAdapter 通过真实 pluginhost.Manager UDS Host Bridge
// （/host/v1/downloaders/add 与 /host/v1/downloaders/transfer）连同真实 pluginDownloaderAdapter 端到端验证。
func TestIssue460_EndToEndHostBridgeWithRealDownloaderAdapter(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	torrentBytes, torrentHash := buildAPITestTorrent(t, "https://tracker.example.invalid/announce", "Issue460.E2E.2026")
	torrentB64 := base64.StdEncoding.EncodeToString(torrentBytes)

	cfgDir := filepath.Join(tmpDir, "appdata", "moviepilot")
	pluginsDir := filepath.Join(tmpDir, "plugins")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Mock qBittorrent 与 Transmission HTTP Server
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"hash":      torrentHash,
				"name":      "Issue460.E2E.2026",
				"state":     "uploading",
				"progress":  1.0,
				"save_path": "/var/lib/transmission-daemon/downloads",
			}})
		case "/api/v2/torrents/export":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
		case "/api/v2/torrents/files":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"index":    0,
				"name":     "Issue460.E2E.2026",
				"size":     2048,
				"progress": 1.0,
				"priority": 1,
			}})
		case "/api/v2/torrents/add":
			_, _ = w.Write([]byte("Ok."))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer qbSrv.Close()

	trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "session-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":    "success",
				"arguments": map[string]any{"rpc-version": 17, "version": "4.0.0"},
			})
		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{{
						"id":          1,
						"name":        "Existing.TR",
						"status":      6,
						"hashString":  "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
						"totalSize":   1024,
						"percentDone": 1.0,
						"downloadDir": "/run/media/user/disk1/downloads",
					}},
				},
			})
		case "torrent-add":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-added": map[string]any{
						"id":         2,
						"name":       "Issue460.E2E.2026",
						"hashString": torrentHash,
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		}
	}))
	defer trSrv.Close()

	dlMgr := downloader.NewMultiManager(nil)
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "qb-e2e",
		Type:    downloader.TypeQBittorrent,
		BaseURL: qbSrv.URL,
		PathMappings: []downloader.PathMapping{
			{RemotePrefix: "/app/downloads", LocalPrefix: "/mnt/app"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "tr-e2e",
		Type:    downloader.TypeTransmission,
		BaseURL: trSrv.URL,
	}); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(cfgDir, "user.db")
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer func() { _ = database.Close() }()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "cfg-dl", "storage": "local", "download_path": "local:/config/downloads", "enabled": true},
		{"name": "ancestor-dl", "storage": "local", "download_path": tmpDir, "enabled": true},
	}); err != nil {
		t.Fatalf("SetConfig Directories failed: %v", err)
	}

	cfgMgr := config.NewManager(&config.BootstrapConfig{
		ConfigDir:    cfgDir,
		DBSQLitePath: dbPath,
	}, database)
	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		Config:     cfgMgr,
		DB:         database,
		Downloader: dlMgr,
	})

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: pluginsDir,
		ConfigDir:  cfgDir,
	}, caps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	// 构建最小 UDS 探针插件，直发 POST /host/v1/downloaders/add 与 /host/v1/downloaders/transfer 并回传 HTTP 状态码与拒绝头
	plugSrcDir := t.TempDir()
	plugCode := `package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type probePlug struct {
	sock  string
	token string
	cli   *http.Client
}

func (probePlug) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:  1,
		Runtime:     pluginsdk.RuntimeBinary,
		ID:          "SavePathProbePlug",
		Version:     "1.0.0",
		Binary:      "plugbin",
		Permissions: []string{pluginsdk.PermDownloaderRead, pluginsdk.PermDownloaderWrite},
	}
}

func (p *probePlug) Init(_ context.Context, _ *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.sock = os.Getenv(pluginsdk.EnvHostSocket)
	p.token = os.Getenv(pluginsdk.EnvHostToken)
	p.cli = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", p.sock)
			},
		},
	}
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *probePlug) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	var in struct {
		Endpoint string         ` + "`json:\"endpoint\"`" + `
		Payload  map[string]any ` + "`json:\"payload\"`" + `
	}
	if err := json.Unmarshal(req.Body, &in); err != nil {
		return pluginsdk.Fail(err.Error())
	}
	raw, _ := json.Marshal(in.Payload)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://host"+in.Endpoint, bytes.NewReader(raw))
	if err != nil {
		return pluginsdk.Fail(err.Error())
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set(pluginsdk.HeaderPluginToken, p.token)
	resp, err := p.cli.Do(hreq)
	if err != nil {
		return pluginsdk.Fail(err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return pluginsdk.OK(map[string]any{
		"status":        resp.StatusCode,
		"reject_reason": resp.Header.Get(pluginsdk.HeaderHostRejectReason),
		"body":          string(body),
	})
}

func (probePlug) Stop(_ context.Context) error { return nil }
func main()                                    { _ = pluginsdk.Serve(&probePlug{}) }
`
	mainGo := filepath.Join(plugSrcDir, "main.go")
	if err := os.WriteFile(mainGo, []byte(plugCode), 0o644); err != nil {
		t.Fatal(err)
	}
	binOut := filepath.Join(plugSrcDir, "plugbin")
	cmd := exec.Command("go", "build", "-o", binOut, mainGo)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, bErr := cmd.CombinedOutput(); bErr != nil {
		t.Fatalf("build probe plugin failed: %v\n%s", bErr, string(out))
	}
	binBytes, err := os.ReadFile(binOut)
	if err != nil {
		t.Fatal(err)
	}

	archPath := filepath.Join(tmpDir, "SavePathProbePlug.tar.gz")
	f, err := os.Create(archPath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	manifestYAML := "api_version: 1\nruntime: binary\nid: SavePathProbePlug\nname: SavePathProbePlug\nversion: 1.0.0\nbinary: plugbin\npermissions:\n  - downloader:read\n  - downloader:write\n"
	writeEnt := func(name string, mode int64, data []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(data)
	}
	writeEnt("manifest.yaml", 0o644, []byte(manifestYAML))
	writeEnt("plugbin", 0o755, binBytes)
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if _, err := mgr.InstallFromArchive(ctx, archPath, "SavePathProbePlug.tar.gz", []string{
		pluginsdk.PermDownloaderRead,
		pluginsdk.PermDownloaderWrite,
	}, "admin"); err != nil {
		t.Fatalf("InstallFromArchive failed: %v", err)
	}

	callBridge := func(endpoint string, payload map[string]any) (int, string, string) {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{"endpoint": endpoint, "payload": payload})
		status, body, _, err := mgr.InvokeAction(ctx, "SavePathProbePlug", "/probe", http.MethodPost, reqBody, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("InvokeAction(%s) failed: status=%d err=%v body=%s", endpoint, status, err, string(body))
		}
		var env struct {
			Success bool `json:"success"`
			Data    struct {
				Status       int    `json:"status"`
				RejectReason string `json:"reject_reason"`
				Body         string `json:"body"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &env); err != nil || !env.Success {
			t.Fatalf("decode probe response failed: err=%v raw=%s", err, string(body))
		}
		return env.Data.Status, env.Data.RejectReason, env.Data.Body
	}

	// 1. 端到端放行：/host/v1/downloaders/add
	for _, tc := range []struct {
		dl   string
		path string
	}{
		{"qb-e2e", "/config/downloads"},
		{"qb-e2e", "/app/downloads/movies"},
		{"qb-e2e", "/var/lib/transmission-daemon/downloads"},
		{"tr-e2e", "/run/media/user/disk1/downloads"},
		{"qb-e2e", tmpDir},
	} {
		code, reason, body := callBridge("/host/v1/downloaders/add", map[string]any{
			"downloader":     tc.dl,
			"torrent_base64": torrentB64,
			"save_path":      tc.path,
		})
		if code != http.StatusOK {
			t.Fatalf("E2E add(%s, %q) expected 200, got %d (%s): %s", tc.dl, tc.path, code, reason, body)
		}
	}

	// 2. 端到端放行：/host/v1/downloaders/transfer（复用源种子 /var/lib/... 与目标快照 /run/media/...）
	for _, txPath := range []string{
		"/config/downloads",
		"/var/lib/transmission-daemon/downloads",
		"/run/media/user/disk1/downloads",
		tmpDir,
	} {
		code, reason, body := callBridge("/host/v1/downloaders/transfer", map[string]any{
			"source_downloader": "qb-e2e",
			"target_downloader": "tr-e2e",
			"hash":              torrentHash,
			"save_path":         txPath,
		})
		if code != http.StatusOK {
			t.Fatalf("E2E transfer(%q) expected 200, got %d (%s): %s", txPath, code, reason, body)
		}
	}

	// 3. 端到端拦截 403 policy：未命中白名单的陌生路径 + 硬底线（ConfigDir 本身、PluginsDir、/etc、..）
	for _, blocked := range []string{
		"/config/unlisted",
		"/app/unlisted",
		"/var/lib/unlisted",
		"/run/media/unlisted",
		cfgDir,
		filepath.Join(cfgDir, "plugins", "x"),
		filepath.Join(pluginsDir, "SavePathProbePlug"),
		filepath.Join(cfgDir, "plugin_data"),
		"/etc/shadow",
		"/downloads/../etc",
	} {
		code, reason, body := callBridge("/host/v1/downloaders/add", map[string]any{
			"downloader":     "qb-e2e",
			"torrent_base64": torrentB64,
			"save_path":      blocked,
		})
		if code != http.StatusForbidden || reason != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("E2E add(%q) expected 403 policy, got %d (%s): %s", blocked, code, reason, body)
		}

		code, reason, body = callBridge("/host/v1/downloaders/transfer", map[string]any{
			"source_downloader": "qb-e2e",
			"target_downloader": "tr-e2e",
			"hash":              torrentHash,
			"save_path":         blocked,
		})
		if code != http.StatusForbidden || reason != pluginsdk.HostRejectReasonPolicy {
			t.Fatalf("E2E transfer(%q) expected 403 policy, got %d (%s): %s", blocked, code, reason, body)
		}
	}
}
