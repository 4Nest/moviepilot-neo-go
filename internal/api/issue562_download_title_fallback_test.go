package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue562RecordingMetaGW struct {
	details   map[string]*domain.MediaInfo
	detailCnt atomic.Int32
}

func (g *issue562RecordingMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *issue562RecordingMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *issue562RecordingMetaGW) GetMediaDetail(_ context.Context, source string, mediaID string, _ domain.MediaType) (*domain.MediaInfo, error) {
	g.detailCnt.Add(1)
	key := strings.ToLower(strings.TrimSpace(source)) + ":" + strings.TrimSpace(mediaID)
	if m, ok := g.details[key]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}
func (g *issue562RecordingMetaGW) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *issue562RecordingMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *issue562RecordingMetaGW) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue562_WebAndMCPDownloadTitleBackfillAndFallbackConsistency(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "issue562_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue562.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue562_secret_001",
		ResourceSecretKey:                "issue562_res_secret_001",
		APIToken:                         apiKey,
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("database.Migrate failed: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("logging.NewManager failed: %v", err)
	}
	defer func() { _ = logMgr.Close(ctx) }()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin failed: %v", err)
	}

	bus := eventbus.New(64)
	defer bus.Close()

	var (
		mu         sync.Mutex
		byHashEv   = make(map[string]map[string]any)
		eventTotal int
	)
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, ev domain.Event) {
		if m, ok := ev.Payload.(map[string]any); ok {
			h, _ := m["download_hash"].(string)
			mu.Lock()
			byHashEv[strings.ToLower(strings.TrimSpace(h))] = m
			eventTotal++
			mu.Unlock()
		}
	})
	defer unsub()

	waitEvent := func(hash string) map[string]any {
		t.Helper()
		key := strings.ToLower(strings.TrimSpace(hash))
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ev := byHashEv[key]
			mu.Unlock()
			if ev != nil {
				return ev
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for EventDownloadAdded hash=%s", hash)
		return nil
	}

	getHistoryByHash := func(hash string) db.DownloadHistoryRow {
		t.Helper()
		m, err := database.GetDownloadHistoryByHashes(ctx, []string{hash})
		if err != nil {
			t.Fatalf("GetDownloadHistoryByHashes(%s) failed: %v", hash, err)
		}
		row, ok := m[strings.ToLower(strings.TrimSpace(hash))]
		if !ok {
			t.Fatalf("downloadhistory missing hash=%s", hash)
		}
		return row
	}

	metaGW := &issue562RecordingMetaGW{
		details: map[string]*domain.MediaInfo{
			"tmdb:56201": {
				Title:    "星际示例剧集",
				Year:     "2026",
				Type:     domain.MediaTypeTV,
				TMDBID:   56201,
				GenreIDs: []int{18, 10765},
			},
			"douban:35620002": {
				Title:    "豆瓣示例番剧",
				Year:     "2025",
				Type:     domain.MediaTypeTV,
				DoubanID: "35620002",
			},
			"tmdb:56299": {
				Title:  "",
				Year:   "2026",
				Type:   domain.MediaTypeTV,
				TMDBID: 56299,
			},
		},
	}

	drv := &h03ConcurrentQBStubDriver{name: "Issue562QB"}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "Issue562QB",
		Type:    downloader.TypeQBittorrent,
		Enabled: true,
		Default: true,
	}, drv)

	deps := Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Auth:       authSvc,
		Logs:       logMgr,
		Downloader: dlMgr,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		MediaChain: chain.NewMediaChain(nil, metaGW),
		Bus:        bus,
	}
	srv := NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	mcpBackend := NewMCPBackend(deps)

	postWeb := func(hash, torrentTitle string, mediaIn map[string]any) {
		t.Helper()
		body := map[string]any{
			"downloader": "Issue562QB",
			"save_path":  "/downloads/test",
			"torrent_in": map[string]any{
				"title":     torrentTitle,
				"enclosure": "magnet:?xt=urn:btih:" + hash,
				"site_name": "ExampleSite",
			},
		}
		if mediaIn != nil {
			body["media_in"] = mediaIn
		}
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/add", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-KEY", apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/v1/download/add failed: %v", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/download/add status=%d body=%s", resp.StatusCode, string(respBody))
		}
	}

	// 1. Web 手动下载：MediaIn 带 TMDBID 且 Title == "" -> 自动回填元数据标题，title_is_fallback 为 false/省略
	const webTMDBHash = "1111111111111111111111111111111111111562"
	const sampleTorrent = "Example.Show.S01E01.1080p.WEB-DL-ExampleGroup"
	postWeb(webTMDBHash, sampleTorrent, map[string]any{
		"tmdbid": 56201,
		"title":  "",
	})
	evWebTMDB := waitEvent(webTMDBHash)
	histWebTMDB := getHistoryByHash(webTMDBHash)
	if histWebTMDB.Title != "星际示例剧集" || histWebTMDB.TorrentName != sampleTorrent {
		t.Fatalf("Web TMDB backfill history mismatch: Title=%q TorrentName=%q", histWebTMDB.Title, histWebTMDB.TorrentName)
	}
	if evWebTMDB["title"] != "星际示例剧集" || evWebTMDB["torrent_title"] != sampleTorrent {
		t.Fatalf("Web TMDB backfill event mismatch: title=%v torrent_title=%v", evWebTMDB["title"], evWebTMDB["torrent_title"])
	}
	if fb, exists := evWebTMDB["title_is_fallback"]; exists && fb == true {
		t.Fatalf("Web TMDB backfill must not set title_is_fallback=true, got %#v", fb)
	}
	if cnt := metaGW.detailCnt.Load(); cnt != 1 {
		t.Fatalf("Web TMDB backfill should call GetMediaDetail once, got %d", cnt)
	}

	// 2. Web 手动下载：MediaIn 带 DoubanID 且 Title == "" -> 自动回填豆瓣元数据标题，title_is_fallback 为 false/省略
	const webDoubanHash = "2222222222222222222222222222222222222562"
	postWeb(webDoubanHash, sampleTorrent, map[string]any{
		"doubanid": "35620002",
	})
	evWebDouban := waitEvent(webDoubanHash)
	histWebDouban := getHistoryByHash(webDoubanHash)
	if histWebDouban.Title != "豆瓣示例番剧" || evWebDouban["title"] != "豆瓣示例番剧" {
		t.Fatalf("Web Douban backfill mismatch: hist=%q ev=%v", histWebDouban.Title, evWebDouban["title"])
	}
	if fb, exists := evWebDouban["title_is_fallback"]; exists && fb == true {
		t.Fatalf("Web Douban backfill must not set title_is_fallback=true, got %#v", fb)
	}

	// 3. Web 手动下载：显式传 MediaIn.Title 且自定义 save_path -> 零额外元数据查询
	beforeExplicitCnt := metaGW.detailCnt.Load()
	const webExplicitHash = "3333333333333333333333333333333333333562"
	postWeb(webExplicitHash, sampleTorrent, map[string]any{
		"title":  "显式媒体标题",
		"tmdbid": 56201,
		"type":   "电视剧",
	})
	evWebExplicit := waitEvent(webExplicitHash)
	histWebExplicit := getHistoryByHash(webExplicitHash)
	if histWebExplicit.Title != "显式媒体标题" || evWebExplicit["title"] != "显式媒体标题" {
		t.Fatalf("Web explicit title mismatch: hist=%q ev=%v", histWebExplicit.Title, evWebExplicit["title"])
	}
	if fb, exists := evWebExplicit["title_is_fallback"]; exists && fb == true {
		t.Fatalf("Web explicit title must not set title_is_fallback=true, got %#v", fb)
	}
	if after := metaGW.detailCnt.Load(); after != beforeExplicitCnt {
		t.Fatalf("Web explicit title with custom save_path must not trigger extra GetMediaDetail: before=%d after=%d", beforeExplicitCnt, after)
	}

	// 4. Web vs MCP 同输入一致性（带 TMDBID 无 Title）
	const mcpTMDBHash = "4444444444444444444444444444444444444562"
	if ok, msg, _, err := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:" + mcpTMDBHash,
		"downloader": "Issue562QB",
		"save_path":  "/downloads/test",
		"title":      sampleTorrent,
		"site_name":  "ExampleSite",
		"tmdbid":     56201,
	}); !ok || err != nil {
		t.Fatalf("MCP add (TMDB) failed: ok=%v msg=%s err=%v", ok, msg, err)
	}
	evMCPTMDB := waitEvent(mcpTMDBHash)
	histMCPTMDB := getHistoryByHash(mcpTMDBHash)
	if histMCPTMDB.Title != histWebTMDB.Title || evMCPTMDB["title"] != evWebTMDB["title"] || evMCPTMDB["torrent_title"] != evWebTMDB["torrent_title"] {
		t.Fatalf("Web vs MCP TMDB parity mismatch: web=(%q,%v) mcp=(%q,%v)",
			histWebTMDB.Title, evWebTMDB["title"], histMCPTMDB.Title, evMCPTMDB["title"])
	}
	if fb, exists := evMCPTMDB["title_is_fallback"]; exists && fb == true {
		t.Fatalf("MCP TMDB backfill must not set title_is_fallback=true, got %#v", fb)
	}

	// 5. 未识别种子（metainfo 可解析出干净片名）：Web 与 MCP 同输入一致性
	const webUnrecHash = "5555555555555555555555555555555555555562"
	const mcpUnrecHash = "6666666666666666666666666666666666666562"
	const unrecTorrent = "Example.Show.S01E01.1080p.WEB-DL-ExampleGroup"
	postWeb(webUnrecHash, unrecTorrent, nil)
	if ok, msg, _, err := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:" + mcpUnrecHash,
		"downloader": "Issue562QB",
		"save_path":  "/downloads/test",
		"title":      unrecTorrent,
		"site_name":  "ExampleSite",
	}); !ok || err != nil {
		t.Fatalf("MCP add (unrecognized) failed: ok=%v msg=%s err=%v", ok, msg, err)
	}
	evWebUnrec := waitEvent(webUnrecHash)
	evMCPUnrec := waitEvent(mcpUnrecHash)
	histWebUnrec := getHistoryByHash(webUnrecHash)
	histMCPUnrec := getHistoryByHash(mcpUnrecHash)

	const wantCleanTitle = "Example Show"
	if histWebUnrec.Title != wantCleanTitle || histMCPUnrec.Title != wantCleanTitle {
		t.Fatalf("unrecognized history Title should use clean metainfo title %q: web=%q mcp=%q",
			wantCleanTitle, histWebUnrec.Title, histMCPUnrec.Title)
	}
	if histWebUnrec.TorrentName != unrecTorrent || histMCPUnrec.TorrentName != unrecTorrent {
		t.Fatalf("unrecognized history TorrentName must keep raw torrent name: web=%q mcp=%q",
			histWebUnrec.TorrentName, histMCPUnrec.TorrentName)
	}
	if evWebUnrec["title"] != wantCleanTitle || evMCPUnrec["title"] != wantCleanTitle {
		t.Fatalf("unrecognized event title mismatch: web=%v mcp=%v want=%q",
			evWebUnrec["title"], evMCPUnrec["title"], wantCleanTitle)
	}
	if evWebUnrec["torrent_title"] != unrecTorrent || evMCPUnrec["torrent_title"] != unrecTorrent {
		t.Fatalf("unrecognized event torrent_title must keep raw torrent name: web=%v mcp=%v",
			evWebUnrec["torrent_title"], evMCPUnrec["torrent_title"])
	}
	if evWebUnrec["title_is_fallback"] != true || evMCPUnrec["title_is_fallback"] != true {
		t.Fatalf("unrecognized event must set title_is_fallback=true: web=%#v mcp=%#v",
			evWebUnrec["title_is_fallback"], evMCPUnrec["title_is_fallback"])
	}

	// 6. 未识别种子（metainfo 解析片名为空）：Web 与 MCP 均回退裸种子名并置 title_is_fallback=true
	const webOpaqueHash = "7777777777777777777777777777777777777562"
	const mcpOpaqueHash = "8888888888888888888888888888888888888562"
	const opaqueTorrent = "S01E01.1080p.WEB-DL.H265"
	if parsed := metainfo.ParseTitle(opaqueTorrent, ""); parsed != nil && extractParsedCleanTitle(parsed) != "" {
		t.Fatalf("precondition failed: expected empty parsed title for %q, got %q", opaqueTorrent, extractParsedCleanTitle(parsed))
	}
	postWeb(webOpaqueHash, opaqueTorrent, nil)
	if ok, msg, _, err := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure":  "magnet:?xt=urn:btih:" + mcpOpaqueHash,
		"downloader": "Issue562QB",
		"save_path":  "/downloads/test",
		"title":      opaqueTorrent,
		"site_name":  "ExampleSite",
	}); !ok || err != nil {
		t.Fatalf("MCP add (opaque) failed: ok=%v msg=%s err=%v", ok, msg, err)
	}
	evWebOpaque := waitEvent(webOpaqueHash)
	evMCPOpaque := waitEvent(mcpOpaqueHash)
	histWebOpaque := getHistoryByHash(webOpaqueHash)
	histMCPOpaque := getHistoryByHash(mcpOpaqueHash)

	if histWebOpaque.Title != opaqueTorrent || histMCPOpaque.Title != opaqueTorrent {
		t.Fatalf("opaque unrecognized torrent should fallback to raw torrent name %q: web=%q mcp=%q",
			opaqueTorrent, histWebOpaque.Title, histMCPOpaque.Title)
	}
	if evWebOpaque["title"] != opaqueTorrent || evMCPOpaque["title"] != opaqueTorrent ||
		evWebOpaque["torrent_title"] != opaqueTorrent || evMCPOpaque["torrent_title"] != opaqueTorrent {
		t.Fatalf("opaque event title/torrent_title mismatch: web=(%v,%v) mcp=(%v,%v)",
			evWebOpaque["title"], evWebOpaque["torrent_title"], evMCPOpaque["title"], evMCPOpaque["torrent_title"])
	}
	if evWebOpaque["title_is_fallback"] != true || evMCPOpaque["title_is_fallback"] != true {
		t.Fatalf("opaque event must set title_is_fallback=true: web=%#v mcp=%#v",
			evWebOpaque["title_is_fallback"], evMCPOpaque["title_is_fallback"])
	}

	// 7. 带身份但元数据 Title 为空时：不把裸种子名当真实标题，降级为 metainfo 干净片名且 title_is_fallback=true
	const webEmptyMetaTitleHash = "9999999999999999999999999999999999999562"
	postWeb(webEmptyMetaTitleHash, unrecTorrent, map[string]any{
		"tmdbid": 56299,
	})
	evEmptyMeta := waitEvent(webEmptyMetaTitleHash)
	histEmptyMeta := getHistoryByHash(webEmptyMetaTitleHash)
	if histEmptyMeta.Title != wantCleanTitle || evEmptyMeta["title"] != wantCleanTitle || evEmptyMeta["title_is_fallback"] != true {
		t.Fatalf("empty metadata title should fallback to clean title with title_is_fallback=true: hist=%q ev=%+v",
			histEmptyMeta.Title, evEmptyMeta)
	}
}
