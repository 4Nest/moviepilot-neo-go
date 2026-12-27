package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

func TestIssue393_WebAndMCPDownloadAddedPayloadsCarryHashSubscribeIDAndMediaFields(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "issue393_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue393.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue393_secret_001",
		ResourceSecretKey:                "issue393_res_secret_001",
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

	bus := eventbus.New(32)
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

	drv := &h03ConcurrentQBStubDriver{name: "Issue393QB"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "Issue393QB",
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

	postWebDownload := func(body map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/add", bytes.NewReader(raw))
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
	}

	// 1. Web 添加下载（携带 subscribe_id 与完整脱敏媒体字段）
	const webSubHash = "1010101010101010101010101010101010101010"
	postWebDownload(map[string]any{
		"subscribe_id": 501,
		"torrent_in": map[string]any{
			"title":     "Sample.Drama.S01E01-E03.2026.2160p.WEB-DL.H265-ExampleGroup",
			"enclosure": "magnet:?xt=urn:btih:" + webSubHash,
			"site_name": "SampleSite",
			"size":      int64(3221225472),
		},
		"media_in": map[string]any{
			"title":  "示例剧集A",
			"year":   "2026",
			"type":   "电视剧",
			"tmdbid": 393201,
		},
	})

	// 2. Web 添加下载（无 subscribe_id，绝不伪造）
	const webNoSubHash = "2020202020202020202020202020202020202020"
	postWebDownload(map[string]any{
		"torrent_in": map[string]any{
			"title":     "Sample.Movie.2025.1080p.WEB-DL-ExampleGroup",
			"enclosure": "magnet:?xt=urn:btih:" + webNoSubHash,
			"site_name": "SampleSite",
			"size":      int64(2147483648),
		},
		"media_in": map[string]any{
			"title":  "示例电影B",
			"year":   "2025",
			"type":   "电影",
			"tmdbid": 393202,
		},
	})

	// 3. MCP 推送下载（携带 subscribe_id 与脱敏媒体字段）
	const mcpSubHash = "3030303030303030303030303030303030303030"
	backend := NewMCPBackend(deps)
	if ok, msg, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":    "magnet:?xt=urn:btih:" + mcpSubHash,
		"title":        "Sample.Show.S02E05-E06.2026.1080p.WEB-DL-ExampleGroup",
		"site_name":    "SampleSite",
		"tmdbid":       393301,
		"subscribe_id": int64(601),
		"size_bytes":   int64(4294967296),
	}); !ok || err != nil {
		t.Fatalf("MCP download_add(带 subscribe_id) 失败: ok=%v msg=%q err=%v", ok, msg, err)
	}

	// 4. MCP 推送下载（无 subscribe_id，绝不伪造）
	const mcpNoSubHash = "4040404040404040404040404040404040404040"
	if ok, msg, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:" + mcpNoSubHash,
		"title":      "Sample.Doc.S01E02.2026.1080p.WEB-DL-ExampleGroup",
		"site_name":  "SampleSite",
		"tmdb_id":    393302,
		"size_bytes": int64(1073741824),
	}); !ok || err != nil {
		t.Fatalf("MCP download_add(无 subscribe_id) 失败: ok=%v msg=%q err=%v", ok, msg, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(payloads)
		mu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 4 {
		t.Fatalf("期望收到 4 条 EventDownloadAdded，实际 %d", len(payloads))
	}

	byHash := make(map[string]map[string]any, 4)
	for _, p := range payloads {
		h, _ := p["download_hash"].(string)
		byHash[h] = p
	}

	// 验证场景 1：Web 带 subscribe_id
	p1 := byHash[webSubHash]
	if p1 == nil {
		t.Fatalf("未收到 Web(带 subscribe_id) 事件: %+v", payloads)
	}
	if p1["subscribe_id"] != int64(501) ||
		p1["downloader"] != "Issue393QB" ||
		p1["title"] != "示例剧集A" ||
		p1["title_year"] != "示例剧集A (2026)" ||
		p1["torrent_title"] != "Sample.Drama.S01E01-E03.2026.2160p.WEB-DL.H265-ExampleGroup" ||
		p1["season_episode"] != "S01E01-E03" ||
		p1["download_episodes"] != "E01-E03" ||
		p1["tmdbid"] != 393201 ||
		p1["size_bytes"] != int64(3221225472) {
		t.Fatalf("Web(带 subscribe_id) 载荷异常: %+v", p1)
	}

	// 验证场景 2：Web 无 subscribe_id（不得伪造）
	p2 := byHash[webNoSubHash]
	if p2 == nil {
		t.Fatalf("未收到 Web(无 subscribe_id) 事件: %+v", payloads)
	}
	if _, hasSub := p2["subscribe_id"]; hasSub {
		t.Fatalf("Web 未传 subscribe_id 时绝不得伪造 subscribe_id: %+v", p2)
	}
	if p2["title"] != "示例电影B" || p2["title_year"] != "示例电影B (2025)" || p2["tmdbid"] != 393202 {
		t.Fatalf("Web(无 subscribe_id) 媒体字段异常: %+v", p2)
	}

	// 验证场景 3：MCP 带 subscribe_id
	p3 := byHash[mcpSubHash]
	if p3 == nil {
		t.Fatalf("未收到 MCP(带 subscribe_id) 事件: %+v", payloads)
	}
	if p3["subscribe_id"] != int64(601) ||
		p3["downloader"] != "Issue393QB" ||
		p3["title"] != "Sample.Show.S02E05-E06.2026.1080p.WEB-DL-ExampleGroup" ||
		p3["torrent_title"] != "Sample.Show.S02E05-E06.2026.1080p.WEB-DL-ExampleGroup" ||
		p3["season_episode"] != "S02E05-E06" ||
		p3["download_episodes"] != "E05-E06" ||
		p3["tmdbid"] != 393301 ||
		p3["size_bytes"] != int64(4294967296) {
		t.Fatalf("MCP(带 subscribe_id) 载荷异常: %+v", p3)
	}

	// 验证场景 4：MCP 无 subscribe_id（不得伪造）
	p4 := byHash[mcpNoSubHash]
	if p4 == nil {
		t.Fatalf("未收到 MCP(无 subscribe_id) 事件: %+v", payloads)
	}
	if _, hasSub := p4["subscribe_id"]; hasSub {
		t.Fatalf("MCP 未传 subscribe_id 时绝不得伪造 subscribe_id: %+v", p4)
	}
	if p4["tmdbid"] != 393302 || p4["season_episode"] != "S01E02" || p4["download_episodes"] != "E02" {
		t.Fatalf("MCP(无 subscribe_id) 媒体字段异常: %+v", p4)
	}
}
