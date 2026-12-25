package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func buildAPITestTorrent(t *testing.T, name string) ([]byte, string) {
	t.Helper()
	raw, err := downloader.BencodeEncode(map[string]any{
		"announce": "https://tracker.example/announce",
		"info": map[string]any{
			"name":         name,
			"length":       int64(4096),
			"piece length": int64(16384),
			"pieces":       "01234567890123456789",
		},
	})
	if err != nil {
		t.Fatalf("构造测试种子失败: %v", err)
	}
	h, err := downloader.ComputeTorrentInfoHash(raw)
	if err != nil {
		t.Fatalf("计算测试种子 InfoHash 失败: %v", err)
	}
	return raw, h
}

func TestIssue107_MTorrentGenDlToken_NoFallback_AndQBConfirm(t *testing.T) {
	ctx := context.Background()
	const testAPIKey = "test_api_key_placeholder"
	torrentBytes, wantHash := buildAPITestTorrent(t, "Issue107.Sample.2026.2160p.mkv")

	// 1. 模拟独立下载节点：校验跨主机 GET 下载不泄露 x-api-key
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			http.Error(w, "x-api-key leaked", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/dl/10001.torrent" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(torrentBytes)
	}))
	defer dlSrv.Close()

	// 2. 模拟 MTorrent /api/torrent/genDlToken 换票接口
	var genMode atomic.Int32 // 0=ok, 1=403, 2=biz_err, 3=html, 4=empty_data
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/torrent/genDlToken" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("x-api-key") != testAPIKey {
			http.Error(w, "forbidden "+testAPIKey, http.StatusForbidden)
			return
		}
		_ = r.ParseForm()
		if r.PostForm.Get("id") != "10001" {
			http.Error(w, "missing id", http.StatusBadRequest)
			return
		}
		switch genMode.Load() {
		case 1:
			http.Error(w, "forbidden "+testAPIKey, http.StatusForbidden)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "403", "message": "denied " + testAPIKey, "data": nil})
		case 3:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>blocked</body></html>"))
		case 4:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "message": "SUCCESS", "data": ""})
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "0",
				"message": "SUCCESS",
				"data":    dlSrv.URL + "/dl/10001.torrent?sign=test_sig_placeholder",
			})
		}
	}))
	defer apiSrv.Close()

	// 3. 模拟真实 qBittorrent 4.6.7 服务（返回 Ok.；URL 异步拉取失败时 /torrents/info 保持空队列）
	var (
		qbMu              sync.Mutex
		qbAddCalls        int
		qbUploadedTorrent []byte
		qbSubmittedURLs   []string
	)
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v4.6.7"))
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case "/api/v2/torrents/add":
			_ = r.ParseMultipartForm(8 << 20)
			qbMu.Lock()
			qbAddCalls++
			if u := strings.TrimSpace(r.FormValue("urls")); u != "" {
				qbSubmittedURLs = append(qbSubmittedURLs, u)
			}
			if f, _, ferr := r.FormFile("torrents"); ferr == nil {
				b, _ := io.ReadAll(f)
				_ = f.Close()
				qbUploadedTorrent = b
			}
			qbMu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	// 4. 装配完整 API Server + EventBus + Logging + DB + 真 qB 驱动
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3819,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue107.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue107_test_secret_key_001",
		ResourceSecretKey:                "issue107_test_res_secret_001",
		APIToken:                         "issue107_test_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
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

	bus := eventbus.New(64)
	defer bus.Close()

	var downloadAddedEvents atomic.Int32
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, _ domain.Event) {
		downloadAddedEvents.Add(1)
	})
	defer unsub()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	dlMgr := downloader.NewMultiManager(qbSrv.Client())
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:     "qb-main",
		Type:     downloader.TypeQBittorrent,
		Host:     qbSrv.URL,
		Username: "admin",
		Password: "pwd",
		Default:  true,
		Enabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	deps := api.Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Cache:      cache.NewShardedLRU(128, 4),
		Bus:        bus,
		Logs:       logMgr,
		Auth:       authSvc,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Downloader: dlMgr,
	}
	srv := api.NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	// 写入仅配置 API Key（Cookie 为空）的私有站点 TestMTorrent 与公开站点 TestPublicSite
	_, err = database.Exec(ctx, `
		INSERT INTO site (id, name, domain, url, cookie, apikey, public, is_active)
		VALUES (201, 'TestMTorrent', 'tracker.example', ?, '', ?, 0, 1),
		       (202, 'TestPublicSite', 'public.tracker.example', 'https://public.tracker.example', '', '', 1, 1)`,
		apiSrv.URL, testAPIKey)
	if err != nil {
		t.Fatalf("写入测试站点失败: %v", err)
	}

	// ==================== 场景 1：MTorrent genDlToken 换票手动推送成功 ====================
	resp, body := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/download", adminTok, map[string]any{
		"torrent_in": map[string]any{
			"site":      201,
			"site_name": "TestMTorrent",
			"title":     "Issue107.Sample.2026.2160p",
			"enclosure": apiSrv.URL + "/api/torrent/genDlToken?id=10001",
		},
		"media_in": map[string]any{
			"title":  "示例影片",
			"year":   "2026",
			"type":   "电影",
			"tmdbid": 107001,
		},
		"save_path": "/downloads/movies",
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"success":true`) || !strings.Contains(string(body), wantHash) {
		t.Fatalf("MTorrent 手动推送应成功并返回真实 hash=%s: status=%d body=%s", wantHash, resp.StatusCode, string(body))
	}
	qbMu.Lock()
	gotCalls := qbAddCalls
	gotTorrent := string(qbUploadedTorrent)
	gotURLs := append([]string(nil), qbSubmittedURLs...)
	qbMu.Unlock()
	if gotCalls != 1 || gotTorrent != string(torrentBytes) || len(gotURLs) != 0 {
		t.Fatalf("qB 必须收到换票后的真实 .torrent 字节且绝不收到 genDlToken URL: calls=%d urls=%v torrentLen=%d", gotCalls, gotURLs, len(gotTorrent))
	}
	waitCondition(t, 2*time.Second, func() bool { return downloadAddedEvents.Load() == 1 }, "期望发送 1 次开始下载通知")
	hist, err := database.ListDownloadHistory(ctx, 1, 10)
	if err != nil || len(hist) != 1 || hist[0].DownloadHash != wantHash {
		t.Fatalf("下载历史应写入非空真实 hash=%s: err=%v hist=%+v", wantHash, err, hist)
	}

	// ==================== 场景 2：API Key 私有站（Cookie 空）预拉取失败禁止回退 ====================
	for _, tc := range []struct {
		name string
		mode int32
	}{
		{"HTTP 403", 1},
		{"业务错误码", 2},
		{"HTML 拦截页", 3},
		{"空 data", 4},
	} {
		genMode.Store(tc.mode)
		resp, body = doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/download", adminTok, map[string]any{
			"torrent_in": map[string]any{
				"site":      201,
				"site_name": "TestMTorrent",
				"title":     "Issue107.Failed.2026.2160p",
				"enclosure": apiSrv.URL + "/api/torrent/genDlToken?id=10001",
			},
		})
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"success":false`) {
			t.Fatalf("%s: 应返回 success=false，实际 status=%d body=%s", tc.name, resp.StatusCode, string(body))
		}
		if strings.Contains(string(body), testAPIKey) {
			t.Fatalf("%s: 响应正文严禁泄露 API Key: %s", tc.name, string(body))
		}
	}
	qbMu.Lock()
	afterFailCalls := qbAddCalls
	qbMu.Unlock()
	if afterFailCalls != 1 {
		t.Fatalf("私有站预拉取失败严禁回退调用 qB AddTorrent，期望仍为 1 次，实际=%d", afterFailCalls)
	}
	time.Sleep(50 * time.Millisecond)
	if downloadAddedEvents.Load() != 1 {
		t.Fatalf("私有站预拉取失败严禁发送开始下载通知，期望仍为 1 次，实际=%d", downloadAddedEvents.Load())
	}
	hist, _ = database.ListDownloadHistory(ctx, 1, 10)
	if len(hist) != 1 {
		t.Fatalf("私有站预拉取失败严禁写入下载历史，期望仍为 1 条，实际=%d", len(hist))
	}

	// 检查日志绝不泄露 API Key
	dlLogs, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeDownload, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range dlLogs.Items {
		if strings.Contains(it.Message, testAPIKey) {
			t.Fatalf("下载日志消息泄露 API Key: %s", it.Message)
		}
		for k, v := range it.Fields {
			if strings.Contains(fmt.Sprint(v), testAPIKey) {
				t.Fatalf("下载日志字段 %s 泄露 API Key: %v", k, v)
			}
		}
	}

	// ==================== 场景 3：公开直链回退 opts.URL 但 qB 未创建任务（空 Hash）绝不报成功/发通知 ====================
	deadPubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadPubURL := deadPubSrv.URL + "/public/10002.torrent"
	deadPubSrv.Close()
	if _, err := database.Exec(ctx, `UPDATE site SET url = ? WHERE id = 202`, deadPubSrv.URL); err != nil {
		t.Fatalf("更新公开测试站点地址失败: %v", err)
	}

	resp, body = doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/download", adminTok, map[string]any{
		"torrent_in": map[string]any{
			"site":        202,
			"site_name":   "TestPublicSite",
			"site_public": true,
			"title":       "Public.Unconfirmed.2026.1080p",
			"enclosure":   deadPubURL,
		},
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"success":false`) || !strings.Contains(string(body), `"unconfirmed":true`) {
		t.Fatalf("qB 未确认创建任务时应返回 success=false 且 unconfirmed=true: status=%d body=%s", resp.StatusCode, string(body))
	}
	time.Sleep(50 * time.Millisecond)
	if downloadAddedEvents.Load() != 1 {
		t.Fatalf("任务未创建时严禁发送开始下载通知，期望仍为 1 次，实际=%d", downloadAddedEvents.Load())
	}
	hist, _ = database.ListDownloadHistory(ctx, 1, 10)
	if len(hist) != 1 {
		t.Fatalf("任务未创建时严禁写入下载历史，期望仍为 1 条，实际=%d", len(hist))
	}

	// ==================== 场景 4：MCP 适配器下载入口覆盖 genDlToken 换票、禁回退与未确认拦截 ====================
	mcpBackend := api.NewMCPBackend(deps)
	genMode.Store(0)
	ok, msg, resAny, addErr := mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure": apiSrv.URL + "/api/torrent/genDlToken?id=10001",
		"site_id":   201,
		"site_name": "TestMTorrent",
		"title":     "MCP.Issue107.Sample",
	})
	if !ok || addErr != nil {
		t.Fatalf("MCP 入口 MTorrent 换票推送失败: ok=%v msg=%q err=%v", ok, msg, addErr)
	}
	if addRes, _ := resAny.(*downloader.AddResult); addRes == nil || addRes.Hash != wantHash {
		t.Fatalf("MCP 入口应返回真实 hash=%s，实际=%+v", wantHash, resAny)
	}

	// MCP 入口私有站换票失败不得回退
	genMode.Store(1)
	qbMu.Lock()
	callsBeforeMCPFail := qbAddCalls
	qbMu.Unlock()
	ok, msg, _, addErr = mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure": apiSrv.URL + "/api/torrent/genDlToken?id=10001",
		"site_id":   201,
		"site_name": "TestMTorrent",
	})
	if ok || addErr == nil {
		t.Fatalf("MCP 入口私有站换票失败必须拒绝回退: ok=%v msg=%q err=%v", ok, msg, addErr)
	}
	if strings.Contains(msg, testAPIKey) || strings.Contains(addErr.Error(), testAPIKey) {
		t.Fatalf("MCP 错误消息严禁泄露 API Key: msg=%s err=%v", msg, addErr)
	}
	qbMu.Lock()
	callsAfterMCPFail := qbAddCalls
	qbMu.Unlock()
	if callsAfterMCPFail != callsBeforeMCPFail {
		t.Fatalf("MCP 私有站失败严禁调用 qB AddTorrent: before=%d after=%d", callsBeforeMCPFail, callsAfterMCPFail)
	}

	// MCP 入口公开直链回退但 qB 未确认任务创建时返回失败
	ok, _, _, addErr = mcpBackend.Download.Add(ctx, "admin", map[string]any{
		"enclosure": deadPubURL,
		"site_id":   202,
		"site_name": "TestPublicSite",
	})
	if ok || addErr == nil {
		t.Fatalf("MCP 入口未确认下载任务创建时必须返回失败: ok=%v err=%v", ok, addErr)
	}
}

func waitCondition(t *testing.T, timeout time.Duration, pred func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}
