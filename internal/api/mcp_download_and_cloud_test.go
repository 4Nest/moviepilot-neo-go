package api_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
)

func TestMCPDownloadAddSiteParamProxySavePathAndHistory(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mcp_dl.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(&config.BootstrapConfig{
		ConfigDir:    filepath.Join(tmpDir, "config"),
		DBSQLitePath: dbPath,
		Superuser:    "admin",
	}, database)
	bus := eventbus.New(64)
	defer bus.Close()
	logMgr, _ := logging.NewManager(logging.Config{})

	sampleTorrent := []byte("d8:announce24:https://trk.example.test4:infod6:lengthi4096e4:name16:Proxy.Sample.mkv12:piece lengthi16384e6:pieces20:12345678901234567890ee")
	rawInfo, err := downloader.ExtractRawInfoBytes(sampleTorrent)
	if err != nil {
		t.Fatalf("提取 info 字典失败: %v", err)
	}
	sum := sha1.Sum(rawInfo)
	wantHash := hex.EncodeToString(sum[:])

	// 1. 模拟私有站（仅允许通过代理到达，要求 x-api-key 完成 genDlToken 换票）
	var (
		proxyHits   atomic.Int32
		dlTokenHits atomic.Int32
	)
	const testSiteAPIKey = "synthetic-site-key-for-proxy-test"
	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/torrent/genDlToken":
			dlTokenHits.Add(1)
			if r.Header.Get("x-api-key") != testSiteAPIKey {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": "http://" + r.Host + "/dl/signed-sample.torrent",
			})
		case "/dl/signed-sample.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(sampleTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer siteSrv.Close()

	// 2. 模拟 HTTP 正向代理，验证 siteRow.Proxy=1 时 MCP download_add 确实走代理 Transport
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		targetURL := r.RequestURI
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			targetURL = "http://" + r.Host + r.RequestURI
		}
		fwdReq, ferr := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
		if ferr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fwdReq.Header = r.Header.Clone()
		resp, derr := http.DefaultTransport.RoundTrip(fwdReq)
		if derr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		_, _ = w.Write(buf.Bytes())
	}))
	defer proxySrv.Close()

	if err := database.SetConfig(ctx, "PROXY_HOST", proxySrv.URL); err != nil {
		t.Fatalf("写入 PROXY_HOST 失败: %v", err)
	}
	autoDir := filepath.Join(tmpDir, "auto_downloads")
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"enabled":       true,
			"monitor_type":  "downloader",
			"storage":       "local",
			"download_path": autoDir,
		},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	// 站点 Domain 与 siteSrv 不同，同时在 URL 中显式注册测试仿真站地址以通过同站凭据隔离与 SSRF 校验
	siteRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:       "ProxyPrivateSite",
		Domain:     "private-site.example.test",
		URL:        siteSrv.URL,
		APIKey:     testSiteAPIKey,
		Proxy:      1,
		Public:     0,
		Downloader: "qb_site",
		IsActive:   true,
	})
	if err != nil {
		t.Fatalf("写入测试站点失败: %v", err)
	}
	siteID := siteRow.ID

	// 3. 模拟两个 qBittorrent 实例：默认 qb_default 与站点绑定 qb_site
	var (
		qbMu             sync.Mutex
		qbSiteAddCount   int
		qbSiteSavePath   string
		qbSiteAddTags    int
		qbDefaultAddCnt  int
	)
	newMockQB := func(isSiteBound bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_ = r.ParseMultipartForm(4 << 20)
				qbMu.Lock()
				if isSiteBound {
					qbSiteAddCount++
					qbSiteSavePath = r.FormValue("savepath")
				} else {
					qbDefaultAddCnt++
				}
				qbMu.Unlock()
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/addTags":
				qbMu.Lock()
				if isSiteBound {
					qbSiteAddTags++
				}
				qbMu.Unlock()
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"hash": wantHash, "name": "Proxy.Sample.mkv", "state": "downloading"},
				})
			default:
				_, _ = w.Write([]byte("{}"))
			}
		}))
	}
	qbDefaultSrv := newMockQB(false)
	defer qbDefaultSrv.Close()
	qbSiteSrv := newMockQB(true)
	defer qbSiteSrv.Close()

	dlMgr := downloader.NewMultiManager(nil)
	_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qb_default", Type: "qbittorrent", BaseURL: qbDefaultSrv.URL, Enabled: true, Default: true})
	_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qb_site", Type: "qbittorrent", BaseURL: qbSiteSrv.URL, Enabled: true})

	var (
		eventCount atomic.Int32
		eventMu    sync.Mutex
		lastEvent  map[string]any
	)
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, ev domain.Event) {
		eventMu.Lock()
		if m, ok := ev.Payload.(map[string]any); ok {
			lastEvent = m
		}
		eventMu.Unlock()
		eventCount.Add(1)
	})
	defer unsub()

	backend := api.NewMCPBackend(api.Dependencies{
		DB:         database,
		Config:     cfgMgr,
		Downloader: dlMgr,
		Bus:        bus,
		Logs:       logMgr,
	})

	// 场景 A：传非法 save_path（/etc/evil）必须拦截
	if ok, _, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"enclosure": "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"save_path": "/etc/evil",
	}); ok || err == nil {
		t.Fatalf("敏感保存路径 /etc/evil 必须被拦截")
	}

	// 场景 B：传非合法 Bencode 的 torrent_content 必须拦截
	if ok, _, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"torrent_content": base64.StdEncoding.EncodeToString([]byte("<html>not a torrent</html>")),
	}); ok || err == nil {
		t.Fatalf("非 Bencode 的 torrent_content 必须被拒绝")
	}

	// 场景 C：经真实 MCP JSON-RPC（dec.UseNumber -> json.Number）按 Schema 传 site（非 site_id），
	// 验证命中代理站点 + 走代理 Transport + ResolveTargetStrict 选 qb_site + 自动分配 Directories + 写 downloadhistory + 广播事件
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return "test-mcp-dl-token" },
		Superuser:        "alice_admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, backend)
	rpcReqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "download_add",
			"arguments": map[string]any{
				"enclosure": siteSrv.URL + "/api/torrent/genDlToken?id=99",
				"site":      siteID,
				"title":     "Proxy.Sample.2026",
			},
		},
	})
	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(rpcReqBody))
	httpReq.Header.Set("X-API-KEY", "test-mcp-dl-token")
	httpRR := httptest.NewRecorder()
	mcpSrv.ServeHTTP(httpRR, httpReq)
	if httpRR.Code != http.StatusOK || !strings.Contains(httpRR.Body.String(), wantHash) || strings.Contains(httpRR.Body.String(), `"isError":true`) {
		t.Fatalf("MCP HTTP download_add 使用 site(json.Number) 走代理换票失败: code=%d body=%s", httpRR.Code, httpRR.Body.String())
	}
	if proxyHits.Load() == 0 {
		t.Fatalf("siteRow.Proxy=1 时必须走代理 Transport，实际 proxyHits=0")
	}
	if dlTokenHits.Load() != 1 {
		t.Fatalf("期望调用一次 genDlToken，实际 %d", dlTokenHits.Load())
	}
	qbMu.Lock()
	gotSiteAdds := qbSiteAddCount
	gotDefaultAdds := qbDefaultAddCnt
	gotSavePath := qbSiteSavePath
	qbMu.Unlock()
	if gotSiteAdds != 1 || gotDefaultAdds != 0 {
		t.Fatalf("ResolveTargetStrict 应优先命中站点绑定下载器 qb_site，实际 qb_site=%d qb_default=%d", gotSiteAdds, gotDefaultAdds)
	}
	if gotSavePath != autoDir {
		t.Fatalf("未传 save_path 时应自动回退 Directories 下载目录 %q，实际 %q", autoDir, gotSavePath)
	}

	// 验证 downloadhistory 落库含 username 与 Channel="MCP"
	hist, err := database.ListDownloadHistory(ctx, 1, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("MCP download_add 推送成功后必须写入 downloadhistory，实际 len=%d err=%v", len(hist), err)
	}
	if hist[0].Username != "alice_admin" || hist[0].Downloader != "qb_site" || hist[0].DownloadHash != wantHash || hist[0].Channel != "MCP" {
		t.Fatalf("downloadhistory 字段落库异常: %+v", hist[0])
	}
	deadline := time.Now().Add(2 * time.Second)
	for eventCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if eventCount.Load() == 0 {
		t.Fatalf("MCP download_add 推送成功后应广播 EventDownloadAdded 事件")
	}
	eventMu.Lock()
	gotEv := lastEvent
	eventMu.Unlock()
	if gotEv["download_hash"] != wantHash || gotEv["downloader"] != "qb_site" || gotEv["save_path"] != autoDir {
		t.Fatalf("MCP EventDownloadAdded 载荷缺失 download_hash/downloader/save_path: %+v", gotEv)
	}
}

func TestMCPCloudAdapterEndToEndOfflineListAndDeleteGuards(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mcp_cloud.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	// 配置 115 媒体库根目录 /Media/Movies（验证 /Media/Movies 与其祖先 /Media 均禁止删除）
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"enabled":         true,
			"storage":         "local",
			"download_path":   "/downloads",
			"library_storage": "u115",
			"library_path":    "/Media/Movies",
		},
	}); err != nil {
		t.Fatalf("写入 Directories 配置失败: %v", err)
	}

	var (
		mu             sync.Mutex
		lastAddWPPath  string
		pollCalls      atomic.Int32
		deletedFileIDs []string
	)
	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_, _ = w.Write([]byte(`{"state":true,"data":{"count":500,"surplus":498}}`))
		case "/open/offline/add_task_urls":
			_ = r.ParseForm()
			mu.Lock()
			lastAddWPPath = r.FormValue("wp_path_id")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"state":true}`))
		case "/open/offline/get_task_list":
			pollCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":true,"data":{"tasks":[{"info_hash":"0123456789abcdef0123456789abcdef01234567","name":"Sample.Movie","status":2,"percentDone":100,"file_id":"50001"}]}}`))
		case "/open/folder/get_info":
			fid := r.URL.Query().Get("file_id")
			switch fid {
			case "2001":
				_, _ = w.Write([]byte(`{"state":true,"data":{"file_id":"2001","file_name":"Movies","file_category":"0","paths":[{"file_id":"0","file_name":"根目录"},{"file_id":"2000","file_name":"Media"}]}}`))
			case "2000":
				_, _ = w.Write([]byte(`{"state":true,"data":{"file_id":"2000","file_name":"Media","file_category":"0","paths":[{"file_id":"0","file_name":"根目录"}]}}`))
			case "3001":
				_, _ = w.Write([]byte(`{"state":true,"data":{"file_id":"3001","file_name":"clip.mkv","file_category":"1","size_byte":8192,"paths":[{"file_id":"0","file_name":"根目录"},{"file_id":"3000","file_name":"Temp"}]}}`))
			default:
				_, _ = w.Write([]byte(`{"state":false,"error":"not found"}`))
			}
		case "/open/ufile/files":
			cid := r.URL.Query().Get("cid")
			if cid == "3000" {
				_, _ = w.Write([]byte(`{"state":true,"count":1,"data":[{"fid":"3001","pid":"3000","fn":"clip.mkv","fc":"1","fs":8192,"pc":"pc3001"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":true,"count":0,"data":[]}`))
		case "/open/ufile/delete":
			_ = r.ParseForm()
			mu.Lock()
			deletedFileIDs = append(deletedFileIDs, r.FormValue("file_ids"))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"state":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock115.Close()

	c115 := cloud115.NewClient(cloud115.Config{
		OpenAPIBaseURL: mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "tok_test_cloud"},
		OfflineStore:   api.NewDBOfflineTaskStore(database),
	})

	logMgr, _ := logging.NewManager(logging.Config{})
	deps := api.Dependencies{
		DB:       database,
		Cloud115: c115,
		Logs:     logMgr,
	}
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return "test-global-token" },
		Superuser:        "admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, api.NewMCPBackend(deps))

	callTool := func(name string, args map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(body))
		req.Header.Set("X-API-KEY", "test-global-token")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		return rr
	}

	// 1. cloud_offline_submit 显式透传 wp_path_id 与 target_cid，且重复提交归入 duplicated
	mag := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Sample.Movie"
	rrSub1 := callTool("cloud_offline_submit", map[string]any{
		"url":        mag,
		"wp_path_id": "3000",
		"target_cid": "2001",
	})
	if rrSub1.Code != http.StatusOK || !strings.Contains(rrSub1.Body.String(), `"submitted":[{`) {
		t.Fatalf("首次 cloud_offline_submit 应成功: code=%d body=%s", rrSub1.Code, rrSub1.Body.String())
	}
	mu.Lock()
	gotWP := lastAddWPPath
	mu.Unlock()
	if gotWP != "3000" {
		t.Fatalf("115 AddOfflineTask 必须透传 wp_path_id=3000，实际 %q", gotWP)
	}
	rrSub2 := callTool("cloud_offline_submit", map[string]any{"url": mag, "wp_path_id": "3000"})
	if rrSub2.Code != http.StatusOK || !strings.Contains(rrSub2.Body.String(), `"duplicated":[{`) {
		t.Fatalf("重复提交应归类到 duplicated: code=%d body=%s", rrSub2.Code, rrSub2.Body.String())
	}

	// 2. cloud_offline_tasks refresh=true 节流保护（30s 内连续两次仅触发 1 次 PollOfflineTasks）
	rrPoll1 := callTool("cloud_offline_tasks", map[string]any{"refresh": true, "status": "completed"})
	if rrPoll1.Code != http.StatusOK || !strings.Contains(rrPoll1.Body.String(), `"refreshed":true`) || !strings.Contains(rrPoll1.Body.String(), `"Sample.Movie"`) {
		t.Fatalf("首次 refresh=true 应同步远端任务: code=%d body=%s", rrPoll1.Code, rrPoll1.Body.String())
	}
	rrPoll2 := callTool("cloud_offline_tasks", map[string]any{"refresh": true})
	if rrPoll2.Code != http.StatusOK || !strings.Contains(rrPoll2.Body.String(), `"refreshed":false`) {
		t.Fatalf("30 秒内再次 refresh=true 必须命中节流返回 refreshed=false: code=%d body=%s", rrPoll2.Code, rrPoll2.Body.String())
	}
	if pollCalls.Load() != 1 {
		t.Fatalf("30 秒节流期内 PollOfflineTasks 仅应调用 1 次，实际 %d", pollCalls.Load())
	}

	// 3. cloud_files_list 列出目录并写入 cloud_file_cache
	_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug: "u115", RemoteFileID: "3000", ParentCID: "0", CloudPath: "/Temp", IsDir: true, UpdatedAt: time.Now(),
	})
	rrList := callTool("cloud_files_list", map[string]any{"storage": "u115", "fileid": "3000", "limit": 50})
	if rrList.Code != http.StatusOK || !strings.Contains(rrList.Body.String(), `"clip.mkv"`) {
		t.Fatalf("cloud_files_list 查询失败: code=%d body=%s", rrList.Code, rrList.Body.String())
	}

	// 4. cloud_files_delete 严禁删除配置媒体库根 /Media/Movies（2001）及其祖先目录 /Media（2000）
	for _, protectedID := range []string{"2001", "2000"} {
		rrProt := callTool("cloud_files_delete", map[string]any{
			"storage": "u115", "fileid": protectedID, "allow_dir": true, "dry_run": true,
		})
		if !strings.Contains(rrProt.Body.String(), `"isError":true`) && rrProt.Code == http.StatusOK {
			t.Fatalf("受保护配置媒体库根/祖先目录 fileid=%s 必须拒绝删除，实际 body=%s", protectedID, rrProt.Body.String())
		}
	}

	// 5. cloud_files_delete 正常两阶段删除普通文件 /Temp/clip.mkv（3001）并同步清理本地 cloud_file_cache
	rrPrev := callTool("cloud_files_delete", map[string]any{
		"storage": "u115", "fileid": "3001", "dry_run": true,
	})
	if rrPrev.Code != http.StatusOK || strings.Contains(rrPrev.Body.String(), `"isError":true`) {
		t.Fatalf("普通文件预览应成功: code=%d body=%s", rrPrev.Code, rrPrev.Body.String())
	}
	var prevResp struct {
		Result struct {
			StructuredContent struct {
				ConfirmToken string `json:"confirm_token"`
				Path         string `json:"path"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rrPrev.Body.Bytes(), &prevResp); err != nil || prevResp.Result.StructuredContent.ConfirmToken == "" {
		t.Fatalf("解析预览 confirm_token 失败: err=%v body=%s", err, rrPrev.Body.String())
	}
	rrDel := callTool("cloud_files_delete", map[string]any{
		"storage":       "u115",
		"fileid":        "3001",
		"path":          prevResp.Result.StructuredContent.Path,
		"dry_run":       false,
		"confirm_token": prevResp.Result.StructuredContent.ConfirmToken,
	})
	if rrDel.Code != http.StatusOK || strings.Contains(rrDel.Body.String(), `"isError":true`) {
		t.Fatalf("二阶段执行删除失败: code=%d body=%s", rrDel.Code, rrDel.Body.String())
	}
	mu.Lock()
	gotDeleted := append([]string(nil), deletedFileIDs...)
	mu.Unlock()
	if len(gotDeleted) != 1 || gotDeleted[0] != "3001" {
		t.Fatalf("期望 115 删除 fileid=3001，实际 %v", gotDeleted)
	}
	if cachedAfter, _ := database.GetCloudFileCacheByID(ctx, "u115", "3001"); cachedAfter != nil {
		t.Fatalf("删除 115 文件后必须同步清理本地 cloud_file_cache，实际仍存在: %+v", cachedAfter)
	}
}
