package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestDownloadAddedPayloadsIncludeResourceEffectAndSizeBytes(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "notify_payload_test_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3898,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "notify_payload.db"),
		DBWALEnable:                      true,
		SecretKey:                        "notify_payload_secret_001",
		ResourceSecretKey:                "notify_payload_res_secret_001",
		APIToken:                         apiKey,
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("创建日志管理器失败: %v", err)
	}
	defer func() { _ = logMgr.Close(ctx) }()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	bus := eventbus.New(16)
	defer bus.Close()

	var (
		mu       sync.Mutex
		payloads []map[string]any
	)
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			mu.Lock()
			payloads = append(payloads, m)
			mu.Unlock()
		}
	})
	defer unsub()

	drv := &h03ConcurrentQBStubDriver{name: "TestQB"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "TestQB",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, drv)

	deps := Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Auth:       authSvc,
		Logs:       logMgr,
		Downloader: dlMgr,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Bus:        bus,
	}
	srv := NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Web POST /api/v1/download/add
	webSize := int64(1567663063)
	rawWeb, _ := json.Marshal(map[string]any{
		"torrent_in": map[string]any{
			"title":     "Sample.Show.S01E27.2026.2160p.TX.WEB-DL.H265.DV.DDP5.1-ExampleGroup",
			"enclosure": "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"site_name": "SampleSite",
			"size":      webSize,
		},
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/add", bytes.NewReader(rawWeb))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-KEY", apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Web download/add 请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Web download/add 状态码异常: %d", resp.StatusCode)
	}

	// 2. MCP download_add
	mcpSize := int64(2147483648)
	backend := NewMCPBackend(deps)
	ok, msg, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"title":      "Sample.Show.S01E28.2026.2160p.TX.WEB-DL.H265.DV.DDP5.1-ExampleGroup",
		"site_name":  "SampleSite",
		"size_bytes": mcpSize,
	})
	if !ok || err != nil {
		t.Fatalf("MCP download_add 失败: ok=%v msg=%q err=%v", ok, msg, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("期望收到 2 条 EventDownloadAdded，实际 %d", len(payloads))
	}

	var webPayload, mcpPayload map[string]any
	for _, p := range payloads {
		if p["channel"] == "MCP" {
			mcpPayload = p
		} else {
			webPayload = p
		}
	}
	if webPayload == nil || mcpPayload == nil {
		t.Fatalf("未同时收到 Web 与 MCP 载荷: %+v", payloads)
	}
	for name, p := range map[string]map[string]any{"web": webPayload, "mcp": mcpPayload} {
		rt, _ := p["resource_term"].(string)
		re, _ := p["resource_effect"].(string)
		if !strings.Contains(rt, "DV") || re != "DV" {
			t.Fatalf("%s 载荷未拼入/透传 DV 特效: resource_term=%q resource_effect=%q", name, rt, re)
		}
	}
	if webPayload["size_bytes"] != webSize {
		t.Fatalf("Web 载荷 size_bytes 异常: got=%v want=%d", webPayload["size_bytes"], webSize)
	}
	if mcpPayload["size_bytes"] != mcpSize || mcpPayload["size"] != "2.00 GB" {
		t.Fatalf("MCP 载荷 size_bytes/size 异常: bytes=%v size=%v", mcpPayload["size_bytes"], mcpPayload["size"])
	}
}
