package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type stubLinkedDeleteDownloader struct {
	mu       sync.Mutex
	name     string
	torrents []downloader.TorrentItem
	files    map[string][]downloader.TorrentFile
	removed  []string
}

func (d *stubLinkedDeleteDownloader) Name() string { return d.name }
func (d *stubLinkedDeleteDownloader) Type() string { return downloader.TypeQBittorrent }
func (d *stubLinkedDeleteDownloader) Ping(context.Context) (string, error) {
	return "v5.2.0", nil
}
func (d *stubLinkedDeleteDownloader) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]downloader.TorrentItem, len(d.torrents))
	copy(out, d.torrents)
	return out, nil
}
func (d *stubLinkedDeleteDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *stubLinkedDeleteDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *stubLinkedDeleteDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *stubLinkedDeleteDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	drop := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		drop[h] = true
		d.removed = append(d.removed, h)
	}
	kept := make([]downloader.TorrentItem, 0, len(d.torrents))
	for _, t := range d.torrents {
		if !drop[t.Hash] {
			kept = append(kept, t)
		}
	}
	d.torrents = kept
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (d *stubLinkedDeleteDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *stubLinkedDeleteDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *stubLinkedDeleteDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *stubLinkedDeleteDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *stubLinkedDeleteDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]downloader.TorrentFile(nil), d.files[hash]...), nil
}
func (d *stubLinkedDeleteDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *stubLinkedDeleteDownloader) Reannounce(context.Context, []string) error { return nil }

func TestHistoryTransferDelete_LinkedTorrentCleanup(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3829,
		ConfigDir:                tmp,
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "hist_link_del.db"),
		DBWALEnable:              true,
		SecretKey:                "hist_link_del_secret_001",
		ResourceSecretKey:        "hist_link_del_res_001",
		APIToken:                 "hist_link_del_api_001",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	dlMgr := downloader.NewMultiManager(nil)
	srv := api.NewServer(api.Dependencies{
		DB:         database,
		Config:     cfgMgr,
		Logs:       logMgr,
		Auth:       authSvc,
		Downloader: dlMgr,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	dlRoot := filepath.Join(t.TempDir(), "media", "TV")

	// 1. 单文件目录型种子 + 同路径辅种（模拟《火旺》S01E05）
	singleTorDir := filepath.Join(dlRoot, "HuoWang.S01.2026.2160p-ADWeb")
	if err := os.MkdirAll(singleTorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	singleFile := filepath.Join(singleTorDir, "HuoWang.S01E05.2026.2160p-ADWeb.mkv")
	if err := os.WriteFile(singleFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. 多文件整季包（E01 + E02）
	packDir := filepath.Join(dlRoot, "SeasonPack.S01.2026")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	packE1 := filepath.Join(packDir, "SeasonPack.S01E01.mkv")
	packE2 := filepath.Join(packDir, "SeasonPack.S01E02.mkv")
	if err := os.WriteFile(packE1, []byte("e1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packE2, []byte("e2"), 0o644); err != nil {
		t.Fatal(err)
	}

	const (
		hashMain   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hashCross  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		hashSeason = "cccccccccccccccccccccccccccccccccccccccc"
	)

	stubDrv := &stubLinkedDeleteDownloader{
		name: "Main",
		torrents: []downloader.TorrentItem{
			{
				Hash:        hashMain,
				Name:        "HuoWang.S01.2026.2160p-ADWeb",
				SavePath:    dlRoot,
				ContentPath: singleTorDir,
			},
			{
				Hash:        hashCross,
				Name:        "HuoWang.S01.2026.2160p-ADWeb",
				SavePath:    dlRoot,
				ContentPath: singleTorDir,
			},
			{
				Hash:        hashSeason,
				Name:        "SeasonPack.S01.2026",
				SavePath:    dlRoot,
				ContentPath: packDir,
			},
		},
		files: map[string][]downloader.TorrentFile{
			hashMain:   {{Index: 0, Name: "HuoWang.S01.2026.2160p-ADWeb/HuoWang.S01E05.2026.2160p-ADWeb.mkv", Wanted: true}},
			hashCross:  {{Index: 0, Name: "HuoWang.S01.2026.2160p-ADWeb/HuoWang.S01E05.2026.2160p-ADWeb.mkv", Wanted: true}},
			hashSeason: {{Index: 0, Name: "SeasonPack.S01.2026/SeasonPack.S01E01.mkv", Wanted: true}, {Index: 1, Name: "SeasonPack.S01.2026/SeasonPack.S01E02.mkv", Wanted: true}},
		},
	}
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "Main", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, stubDrv)

	// 插入历史记录
	resSingle, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '/media/lib/e5.mkv', 'local', 'link', '电视剧', '火旺', 261305, ?, ?, '2026-12-19 19:30:00')`,
		singleFile, hashMain, true)
	if err != nil {
		t.Fatal(err)
	}
	idSingle, _ := resSingle.LastInsertId()

	resPack1, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '/media/lib/p1.mkv', 'local', 'link', '电视剧', '合集', 261306, ?, ?, '2026-12-19 19:31:00')`,
		packE1, hashSeason, true)
	if err != nil {
		t.Fatal(err)
	}
	idPack1, _ := resPack1.LastInsertId()

	resPack2, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '/media/lib/p2.mkv', 'local', 'link', '电视剧', '合集', 261306, ?, ?, '2026-12-19 19:32:00')`,
		packE2, hashSeason, true)
	if err != nil {
		t.Fatal(err)
	}
	idPack2, _ := resPack2.LastInsertId()

	type delResp struct {
		Success bool `json:"success"`
		Data    struct {
			SrcDeleted      bool `json:"src_deleted"`
			TorrentsDeleted int  `json:"torrents_deleted"`
		} `json:"data"`
	}

	// 场景 1：删单文件整理记录（deletesrc=true）→ 删本地文件 + 清理空种子目录 + 联动删主种与同路径辅种
	resp, body := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idSingle, 10)+"&deletesrc=true", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
	}
	var out1 delResp
	if err := json.Unmarshal(body, &out1); err != nil {
		t.Fatal(err)
	}
	if !out1.Success || !out1.Data.SrcDeleted || out1.Data.TorrentsDeleted != 2 {
		t.Fatalf("期望删除源文件并联动删除主种+辅种(2个)，实际=%s", string(body))
	}
	if _, err := os.Stat(singleFile); !os.IsNotExist(err) {
		t.Fatalf("源文件应已删除: %v", err)
	}
	if _, err := os.Stat(singleTorDir); !os.IsNotExist(err) {
		t.Fatalf("空种子子目录应已清理: %v", err)
	}

	// 场景 2：多文件整季包先删 E01 → 删 E01 本地文件，但 E02 仍存在，绝不误删整季种子
	resp2, body2 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idPack1, 10)+"&deletesrc=true", token, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp2.StatusCode, string(body2))
	}
	var out2 delResp
	_ = json.Unmarshal(body2, &out2)
	if !out2.Success || !out2.Data.SrcDeleted || out2.Data.TorrentsDeleted != 0 {
		t.Fatalf("整季包仍有 E02 未删时不得误删种子，实际=%s", string(body2))
	}
	if _, err := os.Stat(packE2); err != nil {
		t.Fatalf("E02 文件必须保留: %v", err)
	}

	// 场景 3：再删 E02 → 整季包所有文件均已删除，联动清理整季种子与空目录
	resp3, body3 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(idPack2, 10)+"&deletesrc=true", token, nil)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp3.StatusCode, string(body3))
	}
	var out3 delResp
	_ = json.Unmarshal(body3, &out3)
	if !out3.Success || !out3.Data.SrcDeleted || out3.Data.TorrentsDeleted != 1 {
		t.Fatalf("整季包最后文件删除后应联动删种(1个)，实际=%s", string(body3))
	}
	if _, err := os.Stat(packDir); !os.IsNotExist(err) {
		t.Fatalf("整季包空目录应已清理: %v", err)
	}
}
