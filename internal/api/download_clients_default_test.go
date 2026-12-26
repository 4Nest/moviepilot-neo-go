package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type stubDownloaderDriver struct {
	name   string
	dlType string
}

func (s *stubDownloaderDriver) Name() string { return s.name }
func (s *stubDownloaderDriver) Type() string { return s.dlType }
func (s *stubDownloaderDriver) Ping(_ context.Context) (string, error) {
	return "1.0", nil
}
func (s *stubDownloaderDriver) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (s *stubDownloaderDriver) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (s *stubDownloaderDriver) StartTorrents(_ context.Context, _ []string) error { return nil }
func (s *stubDownloaderDriver) StopTorrents(_ context.Context, _ []string) error  { return nil }
func (s *stubDownloaderDriver) RemoveTorrents(_ context.Context, _ []string, _ bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (s *stubDownloaderDriver) SetTorrentTags(_ context.Context, _ []string, _ []string, _ bool) error {
	return nil
}
func (s *stubDownloaderDriver) SetTorrentCategory(_ context.Context, _ []string, _ string) error {
	return nil
}
func (s *stubDownloaderDriver) SetSpeedLimit(_ context.Context, _ downloader.SpeedLimit) error {
	return nil
}
func (s *stubDownloaderDriver) GetTransferStats(_ context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (s *stubDownloaderDriver) GetTorrentFiles(_ context.Context, _ string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (s *stubDownloaderDriver) SetWantedFiles(_ context.Context, _ string, _ []int, _ []int) error {
	return nil
}
func (s *stubDownloaderDriver) Reannounce(_ context.Context, _ []string) error { return nil }

func TestHandleDownloadClients_MarksAndPrioritizesDefaultDownloader(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           tmpDir + "/logs",
		DBType:                           "sqlite",
		DBSQLitePath:                     tmpDir + "/user.db",
		DBWALEnable:                      true,
		SecretKey:                        "download_clients_default_secret_001",
		ResourceSecretKey:                "download_clients_default_res_001",
		APIToken:                         "download_clients_default_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logMgr.Close(ctx) }()

	bus := eventbus.New(16)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 2)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	dlMgr := downloader.NewMultiManager(nil)
	// 故意让非默认下载器 BT 在字典序上排在默认下载器 MainQB 之前
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "BT", Type: "qbittorrent", Default: false, BTDefault: true}, &stubDownloaderDriver{name: "BT", dlType: "qbittorrent"})
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "MainQB", Type: "qbittorrent", Default: true}, &stubDownloaderDriver{name: "MainQB", dlType: "qbittorrent"})
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "SeedTR", Type: "transmission", Default: false}, &stubDownloaderDriver{name: "SeedTR", dlType: "transmission"})

	srv := api.NewServer(api.Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Cache:      lru,
		Bus:        bus,
		Auth:       authSvc,
		Downloader: dlMgr,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/download/clients", nil)
	req.Header.Set("X-API-KEY", boot.APIToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 HTTP 200，实际 %d: %s", rec.Code, rec.Body.String())
	}

	var clients []struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Default bool   `json:"default"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &clients); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if len(clients) != 3 {
		t.Fatalf("期望返回 3 个下载器，实际 %d: %+v", len(clients), clients)
	}
	if clients[0].Name != "MainQB" || !clients[0].Default {
		t.Fatalf("默认下载器 MainQB 应带 default=true 且排在首位，实际 clients[0]=%+v", clients[0])
	}
	if clients[1].Name != "BT" || clients[1].Default {
		t.Fatalf("非默认下载器 BT 应带 default=false，实际 clients[1]=%+v", clients[1])
	}
	if clients[2].Name != "SeedTR" || clients[2].Default {
		t.Fatalf("非默认下载器 SeedTR 应带 default=false，实际 clients[2]=%+v", clients[2])
	}
}
