package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func setupIssue520APIServer(t *testing.T, dlMgr *downloader.MultiManager) (*httptest.Server, *db.DB, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "issue520_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue520.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue520_secret_001",
		ResourceSecretKey:                "issue520_res_secret_001",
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
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("创建日志管理器失败: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Auth:       authSvc,
		Logs:       logMgr,
		Downloader: dlMgr,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, database, apiKey
}

func doIssue520AuthedGet(t *testing.T, url, apiKey, origin string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-KEY", apiKey)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s 失败: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

// TestIssue520_ActiveListOver16MiBPaginationPreservesTasksAndFilters 验证 Issue #520 问题 1：
// 1. 总列表字节数超过 16 MiB（17,020 条已整理保种 + 活跃任务）时，通过有界分页无损拉回全部任务不丢报；
// 2. 正常下载中、暂停和已完成待整理任务均保留；
// 3. 带「已整理」标签项隐藏、未打标签但 transferhistory 已成功入库项经历史兜底隐藏、无必需标签 MP 项隐藏；
// 4. 确认向 qB 下推了 tag=MP。
func TestIssue520_ActiveListOver16MiBPaginationPreservesTasksAndFilters(t *testing.T) {
	const (
		hashDownloading   = "0000000000000000000000000000000000000001"
		hashPaused        = "0000000000000000000000000000000000000002"
		hashPending       = "0000000000000000000000000000000000000003"
		hashHistFallback  = "0000000000000000000000000000000000000004"
		hashForeignNoTag  = "0000000000000000000000000000000000000005"
		transferredCount  = 17020 // 单条约 1 KB，总 JSON 超过 16 MiB（16,777,216 bytes）
	)

	// 预先构建按 hash 排序的模拟 qB 列表，总大小 > 16 MiB
	pad := strings.Repeat("p", 820)
	type qbRow struct {
		Hash     string  `json:"hash"`
		Name     string  `json:"name"`
		Size     int64   `json:"size"`
		Progress float64 `json:"progress"`
		State    string  `json:"state"`
		SavePath string  `json:"save_path"`
		Tags     string  `json:"tags"`
		Dlspeed  int64   `json:"dlspeed"`
	}
	mpRows := make([]qbRow, 0, transferredCount+4)
	mpRows = append(mpRows,
		qbRow{Hash: hashDownloading, Name: "", Size: 1 << 30, Progress: 0.42, State: "downloading", SavePath: "/dl/a", Tags: "MP", Dlspeed: 2048},
		qbRow{Hash: hashPaused, Name: "", Size: 1 << 30, Progress: 0.15, State: "pausedDL", SavePath: "/dl/b", Tags: "MP"},
		qbRow{Hash: hashPending, Name: "", Size: 1 << 30, Progress: 1.0, State: "stalledUP", SavePath: "/dl/c", Tags: "MP"},
		qbRow{Hash: hashHistFallback, Name: "", Size: 1 << 30, Progress: 1.0, State: "stalledUP", SavePath: "/dl/d", Tags: "MP"},
	)
	for i := 0; i < transferredCount; i++ {
		mpRows = append(mpRows, qbRow{
			Hash:     fmt.Sprintf("10000000000000000000000000000000%08x", i+1),
			Name:     "",
			Size:     1 << 30,
			Progress: 1.0,
			State:    "stalledUP",
			SavePath: "/dl/seeding/" + pad,
			Tags:     "MP, 已整理",
		})
	}
	allRows := append(append([]qbRow(nil), mpRows...), qbRow{
		Hash:     hashForeignNoTag,
		Name:     "",
		Size:     1 << 30,
		Progress: 0.5,
		State:    "downloading",
		SavePath: "/dl/foreign",
		Tags:     "OtherTag",
	})

	var sawTagPushdown atomic.Bool
	var infoPageHits atomic.Int32
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/tags":
			_ = json.NewEncoder(w).Encode([]string{"MP", "已整理"})
		case "/api/v2/torrents/info":
			infoPageHits.Add(1)
			src := allRows
			if r.URL.Query().Get("tag") == "MP" {
				sawTagPushdown.Store(true)
				src = mpRows
			}
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if offset >= len(src) {
				_ = json.NewEncoder(w).Encode([]qbRow{})
				return
			}
			end := len(src)
			if limit > 0 && offset+limit < end {
				end = offset + limit
			}
			_ = json.NewEncoder(w).Encode(src[offset:end])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer qbSrv.Close()

	dlMgr := downloader.NewMultiManager(qbSrv.Client())
	dlMgr.SetRequiredTags([]string{"MP"})
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "qB-Large",
		Type:    downloader.TypeQBittorrent,
		Host:    qbSrv.URL,
		Default: true,
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	ts, database, apiKey := setupIssue520APIServer(t, dlMgr)

	// 在 transferhistory 中写入 hashHistFallback 已成功整理记录，验证双重历史兜底隐藏仍生效
	if _, err := database.Exec(context.Background(),
		`INSERT INTO transferhistory (src, dest, mode, type, title, download_hash, status, date) VALUES (?, ?, 'link', '电影', 'History Fallback Movie', ?, 1, '2026-12-29 10:00:00')`,
		"/dl/d/movie.mkv", "/media/movie.mkv", hashHistFallback,
	); err != nil {
		t.Fatalf("写入 transferhistory 失败: %v", err)
	}

	resp, body := doIssue520AuthedGet(t, ts.URL+"/api/v1/download/?status=active", apiKey, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("期望 HTTP 200，实际=%d body=%s", resp.StatusCode, string(body))
	}
	if !sawTagPushdown.Load() {
		t.Fatal("期望向 qB 下推 tag=MP 参数")
	}
	if infoPageHits.Load() < 30 {
		t.Fatalf("17,024 条应触发有界分页拉取（>=30 页），实际页数=%d", infoPageHits.Load())
	}

	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("解析响应失败: %v body=%s", err, string(body))
	}
	gotHashes := make(map[string]string, len(list))
	for _, row := range list {
		h, _ := row["hash"].(string)
		st, _ := row["state"].(string)
		gotHashes[h] = st
	}
	if len(gotHashes) != 3 {
		t.Fatalf("期望恰好返回 3 条任务（下载中/暂停/待整理），实际=%d (%+v)", len(gotHashes), gotHashes)
	}
	if gotHashes[hashDownloading] != "downloading" {
		t.Fatalf("下载中任务缺失或状态异常: %+v", gotHashes)
	}
	if gotHashes[hashPaused] != "paused" {
		t.Fatalf("暂停任务缺失或状态异常: %+v", gotHashes)
	}
	if gotHashes[hashPending] != "seeding" {
		t.Fatalf("已完成待整理任务缺失或状态异常: %+v", gotHashes)
	}
	if _, leaked := gotHashes[hashHistFallback]; leaked {
		t.Fatal("transferhistory 已成功整理的 completed 任务应被历史兜底隐藏")
	}
	if _, leaked := gotHashes[hashForeignNoTag]; leaked {
		t.Fatal("无必需标签 MP 的外部任务不应暴露在下载页")
	}
}

// TestIssue520_DownloadListSingleFailureAndMultiInstancePartialFailure 验证：
// 1. 单实例失败（超限 / JSON 解析失败 / 网络错误）不再返回 HTTP 200 []，返回明确错误与实例原因；
// 2. 多实例部分失败保留健康实例结果，并通过 X-Download-Errors / X-Download-Partial 与 CORS 暴露缺失实例信息。
func TestIssue520_DownloadListSingleFailureAndMultiInstancePartialFailure(t *testing.T) {
	// 1. 构造忽略 limit 且返回 > 16 MiB 响应体的超限 qB 模拟服务
	oversizeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// 写入超过 16 MiB（16,777,216 + 1024 bytes）的响应体，触发 ErrResponseTooLarge
		chunk := []byte(strings.Repeat("x", 64*1024))
		_, _ = w.Write([]byte(`[{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","name":"`))
		for written := 0; written <= 16<<20; written += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		_, _ = w.Write([]byte(`"}]`))
	}))
	defer oversizeSrv.Close()

	// 2. 构造 JSON 解析失败的 qB 模拟服务
	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/torrents/info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`[{"hash":"broken-json"`))
	}))
	defer badJSONSrv.Close()

	// 3. 构造健康的 qB 模拟服务
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/tags":
			_ = json.NewEncoder(w).Encode([]string{"MP"})
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":     "cccccccccccccccccccccccccccccccccccccccc",
					"name":     "",
					"size":     1024,
					"progress": 0.6,
					"state":    "downloading",
					"tags":     "MP",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer healthySrv.Close()

	t.Run("单实例超限返回502与response_too_large", func(t *testing.T) {
		dlMgr := downloader.NewMultiManager(oversizeSrv.Client())
		_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qB-Oversize", Type: downloader.TypeQBittorrent, Host: oversizeSrv.URL, Default: true, Enabled: true})
		ts, _, apiKey := setupIssue520APIServer(t, dlMgr)

		resp, body := doIssue520AuthedGet(t, ts.URL+"/api/v1/download/?status=active", apiKey, "")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("单实例超限期望 HTTP 502，实际=%d body=%s", resp.StatusCode, string(body))
		}
		var payload struct {
			Success bool                    `json:"success"`
			Message string                  `json:"message"`
			Errors  []downloadInstanceError `json:"errors"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("解析错误响应失败: %v body=%s", err, string(body))
		}
		if payload.Success || !strings.Contains(payload.Message, "qB-Oversize") || len(payload.Errors) != 1 || payload.Errors[0].Code != "response_too_large" {
			t.Fatalf("期望携带实例名 qB-Oversize 与 code=response_too_large，实际=%+v", payload)
		}
	})

	t.Run("单实例JSON解析失败返回502与decode_failed", func(t *testing.T) {
		dlMgr := downloader.NewMultiManager(badJSONSrv.Client())
		_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qB-BadJSON", Type: downloader.TypeQBittorrent, Host: badJSONSrv.URL, Default: true, Enabled: true})
		ts, _, apiKey := setupIssue520APIServer(t, dlMgr)

		resp, body := doIssue520AuthedGet(t, ts.URL+"/api/v1/download/?status=active", apiKey, "")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("单实例解析失败期望 HTTP 502，实际=%d body=%s", resp.StatusCode, string(body))
		}
		var payload struct {
			Errors []downloadInstanceError `json:"errors"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Errors) != 1 || payload.Errors[0].Downloader != "qB-BadJSON" || payload.Errors[0].Code != "decode_failed" {
			t.Fatalf("期望 decode_failed，实际=%+v", payload.Errors)
		}
	})

	t.Run("多实例部分失败保留健康结果并经响应头标明缺失实例", func(t *testing.T) {
		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.SetRequiredTags([]string{"MP"})
		_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qB-Healthy", Type: downloader.TypeQBittorrent, Host: healthySrv.URL, Default: true, Enabled: true})
		_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qB-Oversize", Type: downloader.TypeQBittorrent, Host: oversizeSrv.URL, Enabled: true})
		_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qB-BadJSON", Type: downloader.TypeQBittorrent, Host: badJSONSrv.URL, Enabled: true})

		ts, _, apiKey := setupIssue520APIServer(t, dlMgr)

		resp, body := doIssue520AuthedGet(t, ts.URL+"/api/v1/download/?status=active", apiKey, ts.URL)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("多实例部分失败应返回 HTTP 200 保留健康结果，实际=%d body=%s", resp.StatusCode, string(body))
		}
		var list []map[string]any
		if err := json.Unmarshal(body, &list); err != nil {
			t.Fatalf("响应体应保持向后兼容 JSON 数组: %v body=%s", err, string(body))
		}
		if len(list) != 1 || list[0]["downloader"] != "qB-Healthy" || list[0]["hash"] != "cccccccccccccccccccccccccccccccccccccccc" {
			t.Fatalf("期望保留 qB-Healthy 的 1 条任务，实际=%+v", list)
		}
		if resp.Header.Get("X-Download-Partial") != "true" {
			t.Fatalf("期望 X-Download-Partial=true，实际=%q", resp.Header.Get("X-Download-Partial"))
		}
		rawErrHdr := resp.Header.Get("X-Download-Errors")
		if rawErrHdr == "" {
			t.Fatal("缺失 X-Download-Errors 响应头")
		}
		// 验证纯 ASCII 合法性
		for i := 0; i < len(rawErrHdr); i++ {
			if rawErrHdr[i] < 0x20 || rawErrHdr[i] > 0x7e {
				t.Fatalf("X-Download-Errors 含非 ASCII 字节 0x%02x", rawErrHdr[i])
			}
		}
		var headerErrors []downloadInstanceError
		if err := json.Unmarshal([]byte(rawErrHdr), &headerErrors); err != nil {
			t.Fatalf("X-Download-Errors 解析失败: %v raw=%s", err, rawErrHdr)
		}
		if len(headerErrors) != 2 {
			t.Fatalf("期望记录 2 个失败实例，实际=%+v", headerErrors)
		}
		errByName := make(map[string]downloadInstanceError, len(headerErrors))
		for _, e := range headerErrors {
			errByName[e.Downloader] = e
		}
		if errByName["qB-Oversize"].Code != "response_too_large" || errByName["qB-BadJSON"].Code != "decode_failed" {
			t.Fatalf("失败实例原因归类异常: %+v", errByName)
		}
		expose := resp.Header.Get("Access-Control-Expose-Headers")
		if !strings.Contains(expose, "X-Download-Errors") || !strings.Contains(expose, "X-Download-Partial") {
			t.Fatalf("CORS Access-Control-Expose-Headers 应暴露 X-Download-Errors 与 X-Download-Partial，实际=%q", expose)
		}
	})
}

// TestIssue589_DownloadListDeterministicSortAndAddedOn 验证 Issue #589：
// 1. handleListDownloads 在响应项中向后兼容地透出 added_on；
// 2. 多下载器聚合与同时间戳场景下，严格按 AddedOn 降序 → Downloader 升序 → Hash 升序返回确定性顺序。
func TestIssue589_DownloadListDeterministicSortAndAddedOn(t *testing.T) {
	newQBStub := func(torrents []map[string]any) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/tags":
				_ = json.NewEncoder(w).Encode([]string{"MP"})
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode(torrents)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	const (
		hNewest      = "0000000000000000000000000000000000000099"
		hTieA1       = "0000000000000000000000000000000000000001"
		hTieA2       = "0000000000000000000000000000000000000002"
		hTieB1       = "0000000000000000000000000000000000000000"
		hOlder       = "0000000000000000000000000000000000000010"
		hZeroAddedOn = "0000000000000000000000000000000000000020"
	)

	// 故意乱序返回，且先注册 qB-B 再注册 qB-A，确保排序结果完全不依赖实例注册或上游返回顺序
	srvB := newQBStub([]map[string]any{
		{"hash": hOlder, "name": "", "size": 1000, "progress": 0.4, "state": "downloading", "tags": "MP", "added_on": int64(1700000100)},
		{"hash": hTieB1, "name": "", "size": 1000, "progress": 0.5, "state": "downloading", "tags": "MP", "added_on": int64(1700000200)},
		{"hash": hNewest, "name": "", "size": 1000, "progress": 0.2, "state": "downloading", "tags": "MP", "added_on": int64(1700000300)},
	})
	defer srvB.Close()

	srvA := newQBStub([]map[string]any{
		{"hash": hZeroAddedOn, "name": "", "size": 1000, "progress": 0.1, "state": "downloading", "tags": "MP", "added_on": int64(0)},
		{"hash": hTieA2, "name": "", "size": 1000, "progress": 0.6, "state": "downloading", "tags": "MP", "added_on": int64(1700000200)},
		{"hash": hTieA1, "name": "", "size": 1000, "progress": 0.7, "state": "downloading", "tags": "MP", "added_on": int64(1700000200)},
	})
	defer srvA.Close()

	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetRequiredTags([]string{"MP"})
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "qB-B", Type: downloader.TypeQBittorrent, Host: srvB.URL, Default: true, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "qB-A", Type: downloader.TypeQBittorrent, Host: srvA.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ts, _, apiKey := setupIssue520APIServer(t, dlMgr)

	type wantRow struct {
		downloader string
		hash       string
		addedOn    int64
	}
	want := []wantRow{
		{downloader: "qB-B", hash: hNewest, addedOn: 1700000300},
		{downloader: "qB-A", hash: hTieA1, addedOn: 1700000200},
		{downloader: "qB-A", hash: hTieA2, addedOn: 1700000200},
		{downloader: "qB-B", hash: hTieB1, addedOn: 1700000200},
		{downloader: "qB-B", hash: hOlder, addedOn: 1700000100},
		{downloader: "qB-A", hash: hZeroAddedOn, addedOn: 0},
	}

	for round := 0; round < 5; round++ {
		resp, body := doIssue520AuthedGet(t, ts.URL+"/api/v1/download/?status=active", apiKey, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("第 %d 轮期望 HTTP 200，实际=%d body=%s", round, resp.StatusCode, string(body))
		}
		var got []map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		if len(got) != len(want) {
			t.Fatalf("第 %d 轮期望 %d 条，实际=%d", round, len(want), len(got))
		}
		for i, w := range want {
			gotDL, _ := got[i]["downloader"].(string)
			gotHash, _ := got[i]["hash"].(string)
			rawAdded, exists := got[i]["added_on"]
			if !exists {
				t.Fatalf("第 %d 轮第 %d 项缺少 added_on 字段: %+v", round, i, got[i])
			}
			gotAdded, ok := rawAdded.(float64)
			if !ok || int64(gotAdded) != w.addedOn {
				t.Fatalf("第 %d 轮第 %d 项 added_on 不符: want=%d got=%v", round, i, w.addedOn, rawAdded)
			}
			if gotDL != w.downloader || gotHash != w.hash {
				t.Fatalf("第 %d 轮第 %d 项排序不符: want=(%s, %s, %d) got=(%s, %s, %v)", round, i, w.downloader, w.hash, w.addedOn, gotDL, gotHash, rawAdded)
			}
		}
	}
}
