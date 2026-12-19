package main

import (
	"context"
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
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type fakeOfflineMediaRecognizer struct{}

func (fakeOfflineMediaRecognizer) Parse(_ context.Context, title string, _ string, dirChain []string, isFile bool) (*domain.ParsedMedia, error) {
	eng := metainfo.NewEngine(metainfo.ParseOptions{})
	return eng.Parse(context.Background(), title, "", dirChain, isFile)
}

func (f fakeOfflineMediaRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		p, _ := f.Parse(ctx, it.Title, it.Subtitle, it.DirChain, it.IsFile)
		out[i] = p
	}
	return out, nil
}

type fakeOfflineCloudServer struct {
	mu               sync.Mutex
	httpCalls        atomic.Int32
	listTaskCalls    atomic.Int32
	moveFailRemain   int
	renamed          map[string]string
	moved            map[string]string
	tasks            []map[string]any
	infoByID         map[string]map[string]any
	dirChildren      map[string][]map[string]any
	folderByPath     map[string]string
	nextFolderID     int
}

func newFakeOfflineCloudServer() *fakeOfflineCloudServer {
	return &fakeOfflineCloudServer{
		renamed:      make(map[string]string),
		moved:        make(map[string]string),
		infoByID:     make(map[string]map[string]any),
		dirChildren:  make(map[string][]map[string]any),
		folderByPath: map[string]string{"/": "0"},
		nextFolderID: 9000,
	}
}

func (f *fakeOfflineCloudServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.httpCalls.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()

		switch r.URL.Path {
		case "/open/offline/get_task_list":
			f.listTaskCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 1,
					"count":      len(f.tasks),
					"page_size":  50,
					"tasks":      f.tasks,
				},
			})
		case "/open/folder/get_info":
			if r.Method == http.MethodGet {
				fid := r.URL.Query().Get("file_id")
				if info, ok := f.infoByID[fid]; ok {
					cp := make(map[string]any, len(info))
					for k, v := range info {
						cp[k] = v
					}
					if newName, ok := f.renamed[fid]; ok {
						cp["file_name"] = newName
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": cp})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
				return
			}
			_ = r.ParseForm()
			p := strings.TrimSpace(r.FormValue("path"))
			if cid, ok := f.folderByPath[p]; ok {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"file_id":       cid,
						"file_name":     filepath.Base(p),
						"file_category": "0",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/open/folder/add":
			_ = r.ParseForm()
			pid := r.FormValue("pid")
			name := r.FormValue("file_name")
			f.nextFolderID++
			newCID := string(rune('0'))
			_ = newCID
			cidStr := "cid-" + name
			parentPath := "/"
			for k, v := range f.folderByPath {
				if v == pid {
					parentPath = k
					break
				}
			}
			full := strings.TrimRight(parentPath, "/") + "/" + name
			if cid, exists := f.folderByPath[full]; exists {
				cidStr = cid
			} else {
				f.folderByPath[full] = cidStr
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":  0,
				"state": true,
				"data":  map[string]any{"file_id": cidStr, "file_name": name},
			})
		case "/open/ufile/files":
			cid := r.URL.Query().Get("cid")
			entries := f.dirChildren[cid]
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": entries})
		case "/open/ufile/update":
			_ = r.ParseForm()
			fid := r.FormValue("file_id")
			newName := r.FormValue("file_name")
			f.renamed[fid] = newName
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/ufile/move":
			_ = r.ParseForm()
			if f.moveFailRemain > 0 {
				f.moveFailRemain--
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": false, "error": "模拟云端秒移临时失败"})
				return
			}
			fids := strings.Split(r.FormValue("file_ids"), ",")
			toCID := r.FormValue("to_cid")
			for _, fid := range fids {
				if strings.TrimSpace(fid) != "" {
					f.moved[strings.TrimSpace(fid)] = toCID
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		}
	})
}

func setupOfflineWiringFixture(t *testing.T, fake *fakeOfflineCloudServer) (*db.DB, *cloud115.Client, offlineSyncJobDeps, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "test-token"},
		TreeStore:      api.NewDBCloudTreeStore(database),
		OfflineStore:   api.NewDBOfflineTaskStore(database),
		APIQPS:         100,
	})
	t.Cleanup(cli.Close)

	strmRoot := filepath.Join(tmpDir, "strm")
	projector := domain.PathProjector{
		LocalRoot: filepath.Join(tmpDir, "local"),
		CloudRoot: "/media",
		StrmRoot:  strmRoot,
	}
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:       projector,
		RedirectBaseURL: "http://127.0.0.1:8097",
		Store:           database,
	})

	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    projector,
		CloudExec:    &cloudExecAdapter{client: cli},
		StrmWriter:   &strmWriterAdapter{writer: strmWriter},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		StrmStore:    database,
	})

	deps := offlineSyncJobDeps{
		Cloud115: cli,
		Transfer: transferJobDeps{
			DB:                database,
			Recognizer:        fakeOfflineMediaRecognizer{},
			TransferChain:     tfChain,
			CloudGuardChecker: cli,
			DefaultMediaRoot:  filepath.Join(tmpDir, "local"),
		},
	}
	return database, cli, deps, strmRoot
}

func TestCloud115OfflineSync_ZeroActiveZeroAPICallsAndGuardCooling(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, cli, deps, _ := setupOfflineWiringFixture(t, fake)

	// 1. 无活跃任务 -> 严格 0 次 115 HTTP 请求
	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("0 活跃任务巡检报错: %v", err)
	}
	if fake.httpCalls.Load() != 0 {
		t.Fatalf("0 活跃任务必须严格 0 次 115 API 调用，实际=%d", fake.httpCalls.Load())
	}

	// 2. 插入 1 条活跃任务并触发风控冷却 -> 0 次 API 调用且不消耗 retries
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      "aaaa000000000000000000000000000000000001",
		Name:          "Guard.Test.2025.mkv",
		FileID:        "fid-g1",
		Status:        "2",
		Percent:       100,
		TransferState: "pending",
		Retries:       0,
	})
	cli.QoS().CoolChannel("openapi", 5*time.Minute)
	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("风控冷却期巡检应安静返回 nil: %v", err)
	}
	if fake.httpCalls.Load() != 0 {
		t.Fatalf("风控冷却期必须 0 次 115 API 调用，实际=%d", fake.httpCalls.Load())
	}
	row, _ := database.GetOfflineTaskTrack(ctx, "u115", "aaaa000000000000000000000000000000000001")
	if row == nil || row.TransferState != "pending" || row.Retries != 0 {
		t.Fatalf("风控冷却期不应消耗 retries 或标 failed: %+v", row)
	}
}

func TestCloud115OfflineSync_NoU115RuleMarksSkippedNoLocalFallback(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	// 仅配置本地整理目录规则（无 library_storage=u115 规则）
	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "仅本地电影库",
			"storage":         "local",
			"download_path":   "/downloads",
			"library_storage": "local",
			"library_path":    "/media/local-movies",
			"monitor_type":    "downloader",
		},
	})

	h := "bbbb000000000000000000000000000000000002"
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      h,
		Name:          "Sample.Movie.2024.1080p.mkv",
		Status:        "1",
		Percent:       50,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{"info_hash": h, "name": "Sample.Movie.2024.1080p.mkv", "status": 2, "percentDone": 100, "file_id": "fid-m1", "wp_path_id": "wp-dl"},
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("巡检异常: %v", err)
	}
	row, _ := database.GetOfflineTaskTrack(ctx, "u115", h)
	if row == nil || row.TransferState != "skipped" {
		t.Fatalf("无 u115 目录规则时必须幂等标 skipped，绝不回退本地整理: %+v", row)
	}
	if len(fake.moved) != 0 || len(fake.renamed) != 0 {
		t.Fatalf("无 u115 规则时不应执行任何云端改名或移动: renamed=%v moved=%v", fake.renamed, fake.moved)
	}
}

func TestCloud115OfflineSync_EndToEndDirAndSingleFileCacheRefreshAndRetryCap(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "115 电影库",
			"storage":                 "u115",
			"download_path":           "/云下载",
			"media_type":              "电影",
			"library_storage":         "u115",
			"library_path":            "/media/Movie",
			"monitor_type":            "downloader",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "115 剧集库",
			"storage":                 "u115",
			"download_path":           "/云下载",
			"media_type":              "电视剧",
			"library_storage":         "u115",
			"library_path":            "/media/TV",
			"monitor_type":            "downloader",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	})
	_ = database.SetConfig(ctx, "TransferExcludeWords", []string{"EXCLUDED_PROMO"})

	// 场景 A：多集离线目录（含正片 + 伴生字幕 + Sample 噪音 + 屏蔽词视频）
	hDir := "cccc000000000000000000000000000000000003"
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      hDir,
		Name:          "Starlight.Chronicles.S01.1080p",
		Status:        "0",
		Percent:       0,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{"info_hash": hDir, "name": "Starlight.Chronicles.S01.1080p", "status": 2, "percentDone": 100, "file_id": "dir-s01", "wp_path_id": "wp-dl"},
	}
	fake.infoByID["dir-s01"] = map[string]any{
		"file_id":       "dir-s01",
		"file_name":     "Starlight.Chronicles.S01.1080p",
		"file_category": "0",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "wp-dl", "file_name": "云下载"}},
	}
	fake.dirChildren["dir-s01"] = []map[string]any{
		{"fid": "vid-ep1", "fn": "Starlight.Chronicles.S01E01.1080p.mkv", "fc": "1", "fs": 104857600, "pc": "pc-ep1", "sha1": "SHA1EP1"},
		{"fid": "sub-ep1", "fn": "Starlight.Chronicles.S01E01.1080p.zh-cn.ass", "fc": "1", "fs": 40960, "pc": "pc-sub1"},
		{"fid": "vid-sample", "fn": "Starlight.Chronicles.S01E01.sample.mkv", "fc": "1", "fs": 1024000, "pc": "pc-smp"},
		{"fid": "vid-excl", "fn": "Starlight.Chronicles.S01E02.EXCLUDED_PROMO.mkv", "fc": "1", "fs": 1024000, "pc": "pc-exc"},
	}
	fake.infoByID["vid-ep1"] = map[string]any{
		"file_id":       "vid-ep1",
		"file_name":     "Starlight.Chronicles.S01E01.1080p.mkv",
		"file_category": "1",
		"pick_code":     "pc-ep1",
		"size_byte":     104857600,
		"sha1":          "SHA1EP1",
	}
	fake.infoByID["sub-ep1"] = map[string]any{
		"file_id":       "sub-ep1",
		"file_name":     "Starlight.Chronicles.S01E01.1080p.zh-cn.ass",
		"file_category": "1",
		"pick_code":     "pc-sub1",
		"size_byte":     40960,
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("多集离线整理失败: %v", err)
	}
	rowDir, _ := database.GetOfflineTaskTrack(ctx, "u115", hDir)
	if rowDir == nil || rowDir.TransferState != "transferred" {
		t.Fatalf("多集离线应标记为 transferred，实际=%+v", rowDir)
	}
	if _, ok := fake.moved["vid-ep1"]; !ok {
		t.Fatalf("正片 vid-ep1 未执行云端移动")
	}
	if _, ok := fake.moved["sub-ep1"]; !ok {
		t.Fatalf("伴生字幕 sub-ep1 未随正片同步云端移动")
	}
	if _, ok := fake.moved["vid-sample"]; ok {
		t.Fatalf("sample 噪音视频不应被整理")
	}
	if _, ok := fake.moved["vid-excl"]; ok {
		t.Fatalf("命中 TransferExcludeWords 的视频不应被整理")
	}

	// 验证 MoveCloudFile 成功后已单点刷新 cloud_file_cache 至最终媒体库路径
	cachedNode, err := database.GetCloudFileCacheByID(ctx, "u115", "vid-ep1")
	if err != nil || cachedNode == nil || !strings.HasPrefix(cachedNode.CloudPath, "/media/TV/") {
		t.Fatalf("MoveCloudFile 应单点刷新 cloud_file_cache 至 /media/TV/...，实际=%+v err=%v", cachedNode, err)
	}

	// 二次运行应 0 活跃任务、0 API 调用
	callsBefore := fake.httpCalls.Load()
	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("二次巡检报错: %v", err)
	}
	if fake.httpCalls.Load() != callsBefore {
		t.Fatalf("全部完成后二次巡检必须 0 API 调用，before=%d after=%d", callsBefore, fake.httpCalls.Load())
	}

	// 场景 B：单文件整理失败 3 次（含 5m/15m 退避期内 0 触发）后转 failed，停止自动重试
	hFail := "dddd000000000000000000000000000000000004"
	baseNow := time.Now().UTC()
	curNow := baseNow
	deps.Now = func() time.Time { return curNow }

	fake.moveFailRemain = 10
	fake.tasks = []map[string]any{
		{"info_hash": hFail, "name": "Orbit.Zero.2025.2160p.mkv", "status": 2, "percentDone": 100, "file_id": "vid-fail", "wp_path_id": "wp-dl"},
	}
	fake.infoByID["vid-fail"] = map[string]any{
		"file_id":       "vid-fail",
		"file_name":     "Orbit.Zero.2025.2160p.mkv",
		"file_category": "1",
		"pick_code":     "pc-fail",
		"size_byte":     209715200,
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "wp-dl", "file_name": "云下载"}},
	}
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      hFail,
		Name:          "Orbit.Zero.2025.2160p.mkv",
		FileID:        "vid-fail",
		WPPathID:      "wp-dl",
		Status:        "2",
		Percent:       100,
		TransferState: "pending",
		UpdatedAt:     curNow,
	})

	// 第 1 次失败 -> retries=1, state=pending
	_ = runCloud115OfflineSyncJob(ctx, deps, nil)
	r1, _ := database.GetOfflineTaskTrack(ctx, "u115", hFail)
	if r1.Retries != 1 || r1.TransferState != "pending" {
		t.Fatalf("第 1 次失败应 retries=1 且 pending，实际=%+v", r1)
	}

	// 1 分钟内（处于 5m 退避期）-> 0 API 调用短路
	curNow = time.Now().UTC().Add(1 * time.Minute)
	callsDuringBackoff := fake.listTaskCalls.Load()
	_ = runCloud115OfflineSyncJob(ctx, deps, nil)
	if fake.listTaskCalls.Load() != callsDuringBackoff {
		t.Fatalf("退避期内不应再次拉取 115 get_task_list")
	}

	// 过 6 分钟 -> 第 2 次失败 -> retries=2, state=pending
	curNow = time.Now().UTC().Add(6 * time.Minute)
	_ = runCloud115OfflineSyncJob(ctx, deps, nil)
	r2, _ := database.GetOfflineTaskTrack(ctx, "u115", hFail)
	if r2.Retries != 2 || r2.TransferState != "pending" {
		t.Fatalf("第 2 次失败应 retries=2 且 pending，实际=%+v", r2)
	}

	// 过 20 分钟 -> 第 3 次失败 -> retries=3, state=failed（停止自动重试）
	curNow = time.Now().UTC().Add(20 * time.Minute)
	_ = runCloud115OfflineSyncJob(ctx, deps, nil)
	r3, _ := database.GetOfflineTaskTrack(ctx, "u115", hFail)
	if r3.Retries != 3 || r3.TransferState != "failed" {
		t.Fatalf("第 3 次失败应达上限转为 failed，实际=%+v", r3)
	}

	// 再次巡检应 0 API 调用
	callsAfterFail := fake.listTaskCalls.Load()
	_ = runCloud115OfflineSyncJob(ctx, deps, nil)
	if fake.listTaskCalls.Load() != callsAfterFail {
		t.Fatalf("转 failed 后不应再触发 115 API 轮询")
	}
}
