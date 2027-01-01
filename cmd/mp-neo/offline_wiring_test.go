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
	mu             sync.Mutex
	httpCalls      atomic.Int32
	listTaskCalls  atomic.Int32
	moveFailRemain int
	renamed        map[string]string
	moved          map[string]string
	tasks          []map[string]any
	infoByID       map[string]map[string]any
	dirChildren    map[string][]map[string]any
	folderByPath   map[string]string
	nextFolderID   int
	onListFiles    func(cid string)
	onMove         func(fileIDs []string)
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
			entries := append([]map[string]any(nil), f.dirChildren[cid]...)
			hook := f.onListFiles
			f.mu.Unlock()
			if hook != nil {
				hook(cid)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": entries})
			f.mu.Lock()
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
			movedIDs := make([]string, 0, len(fids))
			for _, fid := range fids {
				trimmed := strings.TrimSpace(fid)
				if trimmed != "" {
					f.moved[trimmed] = toCID
					movedIDs = append(movedIDs, trimmed)
				}
			}
			hook := f.onMove
			f.mu.Unlock()
			if hook != nil {
				hook(movedIDs)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
			f.mu.Lock()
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

func TestShouldSkipOfflineVideoCandidate_RootPathRelativeAndEdgeCases(t *testing.T) {
	matcher := chain.CompileTransferExcludeMatcher([]string{
		`^ArchiveVault$`,
		`Season 01/BehindScenes/.*\.mkv$`,
		`\bBonusCut\b`,
		`CustomTag`,
	}, nil)

	cases := []struct {
		name     string
		filePath string
		rootPath string
		matcher  *chain.TransferExcludeMatcher
		wantSkip bool
	}{
		{
			name:     "自定义子目录名正则命中（不依赖硬编码目录名 switch）",
			filePath: "/云下载/Nebula.Saga.S01/ArchiveVault/Nebula.Saga.S01E01.1080p.mkv",
			rootPath: "/云下载/Nebula.Saga.S01",
			matcher:  matcher,
			wantSkip: true,
		},
		{
			name:     "多级嵌套子目录相对路径正则命中",
			filePath: "/云下载/Nebula.Saga.S01/Season 01/BehindScenes/MakingOf.mkv",
			rootPath: "/云下载/Nebula.Saga.S01",
			matcher:  matcher,
			wantSkip: true,
		},
		{
			name:     "rootPath 含尾部斜杠仍正确命中自定义子目录",
			filePath: "/云下载/Nebula.Saga.S01/ArchiveVault/Nebula.Saga.S01E02.mkv",
			rootPath: "/云下载/Nebula.Saga.S01/",
			matcher:  matcher,
			wantSkip: true,
		},
		{
			name:     "rootPath 前缀包含屏蔽词本身绝不误伤正片（与云盘目录展开一致）",
			filePath: "/云下载/ArchiveVault/Nebula.Saga.S01E01.1080p.mkv",
			rootPath: "/云下载/ArchiveVault",
			matcher:  matcher,
			wantSkip: false,
		},
		{
			name:     "单文件离线任务父目录含屏蔽词或硬编码噪音名绝不误伤",
			filePath: "/云下载/SPs/Orbit.Feature.2025.2160p.mkv",
			rootPath: "/云下载/SPs",
			matcher:  matcher,
			wantSkip: false,
		},
		{
			name:     "单文件离线任务根目录位于根路径时正常放行正片",
			filePath: "/Orbit.Feature.2025.2160p.mkv",
			rootPath: "/",
			matcher:  matcher,
			wantSkip: false,
		},
		{
			name:     "单文件离线任务文件名命中屏蔽词时跳过",
			filePath: "/云下载/Orbit.Feature.2025.BonusCut.mkv",
			rootPath: "/云下载",
			matcher:  matcher,
			wantSkip: true,
		},
		{
			name:     "空 rootPath 时文件名规则正常命中",
			filePath: "/云下载/Nebula.Saga.CustomTag.mkv",
			rootPath: "",
			matcher:  matcher,
			wantSkip: true,
		},
		{
			name:     "空 rootPath 时普通正片不误伤且不崩溃",
			filePath: "/云下载/ArchiveVault/Nebula.Saga.S01E01.mkv",
			rootPath: "",
			matcher:  matcher,
			wantSkip: false,
		},
		{
			name:     "空 rootPath 时硬编码噪音目录兜底不回归",
			filePath: "/云下载/Nebula.Saga/SPs/Nebula.Saga.OVA.mkv",
			rootPath: "",
			matcher:  nil,
			wantSkip: true,
		},
		{
			name:     "隐藏文件与空路径直接跳过",
			filePath: "/云下载/Nebula.Saga/.hidden.mkv",
			rootPath: "/云下载/Nebula.Saga",
			matcher:  matcher,
			wantSkip: true,
		},
		{
			name:     "空路径直接跳过",
			filePath: "",
			rootPath: "/云下载/Nebula.Saga",
			matcher:  matcher,
			wantSkip: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldSkipOfflineVideoCandidate(tc.filePath, tc.rootPath, tc.matcher)
			if got != tc.wantSkip {
				t.Fatalf("shouldSkipOfflineVideoCandidate(%q, %q) = %v, want %v", tc.filePath, tc.rootPath, got, tc.wantSkip)
			}
		})
	}
}

func TestCloud115OfflineSync_ExcludeCustomSubdirAndRefreshAfterWalkAndBeforeMove(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	_ = database.SetConfig(ctx, "Directories", []any{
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
	// 初始仅配置自定义目录名屏蔽词（不在硬编码 switch 名单中）
	_ = database.SetConfig(ctx, "TransferExcludeWords", []string{`^ArchiveVault$`})

	hDir := "eeee000000000000000000000000000000000005"
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      hDir,
		Name:          "Aurora.Files.S01.1080p",
		Status:        "0",
		Percent:       0,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{"info_hash": hDir, "name": "Aurora.Files.S01.1080p", "status": 2, "percentDone": 100, "file_id": "dir-aurora", "wp_path_id": "wp-dl"},
	}
	fake.infoByID["dir-aurora"] = map[string]any{
		"file_id":       "dir-aurora",
		"file_name":     "Aurora.Files.S01.1080p",
		"file_category": "0",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "wp-dl", "file_name": "云下载"}},
	}
	fake.dirChildren["dir-aurora"] = []map[string]any{
		{"fid": "vid-ep1", "fn": "Aurora.Files.S01E01.1080p.mkv", "fc": "1", "fs": 104857600, "pc": "pc-a1"},
		{"fid": "vid-walk-excl", "fn": "Aurora.Files.S01E02.WalkUpdatedClip.1080p.mkv", "fc": "1", "fs": 104857600, "pc": "pc-a2"},
		{"fid": "vid-move-excl", "fn": "Aurora.Files.S01E03.MoveUpdatedClip.1080p.mkv", "fc": "1", "fs": 104857600, "pc": "pc-a3"},
		{"fid": "dir-vault", "fn": "ArchiveVault", "fc": "0"},
	}
	fake.dirChildren["dir-vault"] = []map[string]any{
		{"fid": "vid-custom-dir", "fn": "Aurora.Files.S01E04.1080p.mkv", "fc": "1", "fs": 104857600, "pc": "pc-a4"},
	}
	for _, item := range []struct {
		id, name, pc string
	}{
		{"vid-ep1", "Aurora.Files.S01E01.1080p.mkv", "pc-a1"},
		{"vid-walk-excl", "Aurora.Files.S01E02.WalkUpdatedClip.1080p.mkv", "pc-a2"},
		{"vid-move-excl", "Aurora.Files.S01E03.MoveUpdatedClip.1080p.mkv", "pc-a3"},
		{"vid-custom-dir", "Aurora.Files.S01E04.1080p.mkv", "pc-a4"},
	} {
		fake.infoByID[item.id] = map[string]any{
			"file_id":       item.id,
			"file_name":     item.name,
			"file_category": "1",
			"pick_code":     item.pc,
			"size_byte":     104857600,
		}
	}

	// 1. 模拟在大目录遍历子目录期间，用户动态追加针对 WalkUpdatedClip 的屏蔽词
	fake.onListFiles = func(cid string) {
		if cid == "dir-vault" {
			_ = database.SetConfig(ctx, "TransferExcludeWords", []string{`^ArchiveVault$`, `WalkUpdatedClip`})
		}
	}
	// 2. 模拟在第一个正片移动完成后，用户继续动态追加针对 MoveUpdatedClip 的屏蔽词
	fake.onMove = func(fileIDs []string) {
		for _, id := range fileIDs {
			if id == "vid-ep1" {
				_ = database.SetConfig(ctx, "TransferExcludeWords", []string{`^ArchiveVault$`, `WalkUpdatedClip`, `MoveUpdatedClip`})
			}
		}
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("离线整理执行失败: %v", err)
	}

	row, _ := database.GetOfflineTaskTrack(ctx, "u115", hDir)
	if row == nil || row.TransferState != "transferred" {
		t.Fatalf("含有效正片的离线任务应标记为 transferred，实际=%+v", row)
	}
	if _, ok := fake.moved["vid-ep1"]; !ok {
		t.Fatalf("正片 vid-ep1 应被整理入库")
	}
	if _, ok := fake.moved["vid-custom-dir"]; ok {
		t.Fatalf("自定义子目录 ArchiveVault 下的视频应由 TransferExcludeWords 目录段正则拦截，不应被整理")
	}
	if _, ok := fake.moved["vid-walk-excl"]; ok {
		t.Fatalf("遍历期间新增屏蔽词 WalkUpdatedClip 应在当轮过滤阶段生效，不应被整理")
	}
	if _, ok := fake.moved["vid-move-excl"]; ok {
		t.Fatalf("逐文件移动期间新增屏蔽词 MoveUpdatedClip 应在移动前重检生效，不应被整理")
	}
}

func TestCloud115OfflineSync_SingleFileExcludedAfterCompanionListMarksSkipped(t *testing.T) {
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
	})

	hSingle := "ffff000000000000000000000000000000000006"
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      hSingle,
		Name:          "Solar.Drift.2025.LateBlocked.mkv",
		Status:        "0",
		Percent:       0,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{"info_hash": hSingle, "name": "Solar.Drift.2025.LateBlocked.mkv", "status": 2, "percentDone": 100, "file_id": "vid-single", "wp_path_id": "wp-dl"},
	}
	fake.infoByID["vid-single"] = map[string]any{
		"file_id":       "vid-single",
		"file_name":     "Solar.Drift.2025.LateBlocked.mkv",
		"file_category": "1",
		"pick_code":     "pc-single",
		"size_byte":     209715200,
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "wp-dl", "file_name": "云下载"}},
	}
	fake.dirChildren["wp-dl"] = []map[string]any{
		{"fid": "vid-single", "fn": "Solar.Drift.2025.LateBlocked.mkv", "fc": "1", "fs": 209715200, "pc": "pc-single"},
	}
	// 模拟单文件在预加载同目录伴生字幕期间，用户追加了屏蔽词
	fake.onListFiles = func(cid string) {
		if cid == "wp-dl" {
			_ = database.SetConfig(ctx, "TransferExcludeWords", []string{"LateBlocked"})
		}
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("单文件离线整理执行失败: %v", err)
	}
	if len(fake.moved) != 0 {
		t.Fatalf("移动前被最新屏蔽词拦截的单文件不应执行云端移动，moved=%v", fake.moved)
	}
	row, _ := database.GetOfflineTaskTrack(ctx, "u115", hSingle)
	if row == nil || row.TransferState != "skipped" {
		t.Fatalf("全部候选被最新屏蔽词跳过时应标记为 skipped，实际=%+v", row)
	}
	if !strings.Contains(row.LastError, "屏蔽词") {
		t.Fatalf("skipped 原因应明确说明命中屏蔽词过滤，实际=%q", row.LastError)
	}
}

func TestCloud115OfflineSync_FileIDEqualsWPPathIDOnlyTransfersExactSingleFile(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "115 电影库",
			"storage":                 "u115",
			"download_path":           "/最近接收",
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
			"download_path":           "/最近接收",
			"media_type":              "电视剧",
			"library_storage":         "u115",
			"library_path":            "/media/TV",
			"monitor_type":            "downloader",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	})

	// 100% 复现生产事故：单文件 ed2k 离线完成时，115 返回 file_id == wp_path_id（父共享目录 /最近接收）
	const (
		hashED2K     = "6030b3d680fd1195ade4e09deb67f001"
		sharedDirCID = "3422993923003385567"
		targetName   = "Avengers.Doomsday.2026.2160p.DCP.H265.DD5.1-BiVerse.mkv"
	)
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      hashED2K,
		Name:          targetName,
		WPPathID:      sharedDirCID,
		Status:        "0",
		Percent:       0,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{
			"info_hash":   hashED2K,
			"name":        targetName,
			"status":      2,
			"percentDone": 100,
			"file_id":     sharedDirCID,
			"wp_path_id":  sharedDirCID,
		},
	}
	fake.infoByID[sharedDirCID] = map[string]any{
		"file_id":       sharedDirCID,
		"file_name":     "最近接收",
		"file_category": "0",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
	}
	fake.dirChildren[sharedDirCID] = []map[string]any{
		{"fid": "vid-target", "fn": targetName, "fc": "1", "fs": 209715200, "pc": "pc-target", "sha1": "SHA1TARGET"},
		{"fid": "sub-target", "fn": "Avengers.Doomsday.2026.2160p.DCP.H265.DD5.1-BiVerse.zh.ass", "fc": "1", "fs": 32768, "pc": "pc-sub"},
		{"fid": "vid-other-movie", "fn": "Avengers.Doomsday.2026.OtherRelease.mkv", "fc": "1", "fs": 209715200, "pc": "pc-other"},
		{"fid": "dir-hayate", "fn": "旋风管家 (2007)", "fc": "0"},
	}
	fake.dirChildren["dir-hayate"] = []map[string]any{
		{"fid": "vid-hayate-ep1", "fn": "旋风管家(2007)-S01E01.mkv", "fc": "1", "fs": 104857600, "pc": "pc-hayate"},
	}
	fake.infoByID["vid-target"] = map[string]any{
		"file_id":       "vid-target",
		"file_name":     targetName,
		"file_category": "1",
		"pick_code":     "pc-target",
		"size_byte":     209715200,
		"sha1":          "SHA1TARGET",
	}
	fake.infoByID["sub-target"] = map[string]any{
		"file_id":       "sub-target",
		"file_name":     "Avengers.Doomsday.2026.2160p.DCP.H265.DD5.1-BiVerse.zh.ass",
		"file_category": "1",
		"pick_code":     "pc-sub",
		"size_byte":     32768,
	}

	var sharedListCalls, hayateListCalls atomic.Int32
	fake.onListFiles = func(cid string) {
		if cid == sharedDirCID {
			sharedListCalls.Add(1)
		}
		if cid == "dir-hayate" {
			hayateListCalls.Add(1)
		}
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("离线巡检异常: %v", err)
	}

	row, _ := database.GetOfflineTaskTrack(ctx, "u115", hashED2K)
	if row == nil || row.TransferState != "transferred" {
		t.Fatalf("目标单文件应精准定位并标记 transferred，实际=%+v", row)
	}
	if _, ok := fake.moved["vid-target"]; !ok {
		t.Fatalf("目标单文件 vid-target 未被整理移动")
	}
	if _, ok := fake.moved["sub-target"]; !ok {
		t.Fatalf("目标伴生字幕 sub-target 应复用已预加载父目录一并移动")
	}
	if _, ok := fake.moved["vid-other-movie"]; ok {
		t.Fatalf("共享目录内无关电影 vid-other-movie 严禁被误整理")
	}
	if _, ok := fake.moved["vid-hayate-ep1"]; ok {
		t.Fatalf("共享目录内无关子目录影片 vid-hayate-ep1 严禁被误整理")
	}
	if hayateListCalls.Load() != 0 {
		t.Fatalf("绝不能递归进入共享目录下的无关子目录 dir-hayate，实际列举=%d 次", hayateListCalls.Load())
	}
	if sharedListCalls.Load() != 1 {
		t.Fatalf("父目录 /最近接收 应仅列举 1 次（定位与伴生字幕复用），实际=%d 次", sharedListCalls.Load())
	}
}

func TestCloud115OfflineSync_FileIDEqualsWPPathIDMissingTargetFailsClosed(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "115 电影库",
			"storage":         "u115",
			"download_path":   "/最近接收",
			"library_storage": "u115",
			"library_path":    "/media/Movie",
			"monitor_type":    "downloader",
		},
	})

	const (
		hashMissing  = "7030b3d680fd1195ade4e09deb67f002"
		sharedDirCID = "3422993923003385567"
	)
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      hashMissing,
		Name:          "Vanished.Movie.2026.2160p.mkv",
		WPPathID:      sharedDirCID,
		Status:        "0",
		Percent:       0,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{
			"info_hash":   hashMissing,
			"name":        "Vanished.Movie.2026.2160p.mkv",
			"status":      2,
			"percentDone": 100,
			"file_id":     sharedDirCID,
			"wp_path_id":  sharedDirCID,
		},
	}
	fake.infoByID[sharedDirCID] = map[string]any{
		"file_id":       sharedDirCID,
		"file_name":     "最近接收",
		"file_category": "0",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
	}
	fake.dirChildren[sharedDirCID] = []map[string]any{
		{"fid": "vid-unrelated", "fn": "Unrelated.Film.2025.1080p.mkv", "fc": "1", "fs": 209715200, "pc": "pc-u1"},
		{"fid": "dir-unrelated", "fn": "OtherShow.S01", "fc": "0"},
	}
	fake.dirChildren["dir-unrelated"] = []map[string]any{
		{"fid": "vid-sub-unrelated", "fn": "OtherShow.S01E01.mkv", "fc": "1", "fs": 104857600, "pc": "pc-u2"},
	}

	var subDirListCalls atomic.Int32
	fake.onListFiles = func(cid string) {
		if cid == "dir-unrelated" {
			subDirListCalls.Add(1)
		}
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("离线巡检异常: %v", err)
	}

	row, _ := database.GetOfflineTaskTrack(ctx, "u115", hashMissing)
	if row == nil || row.TransferState != "skipped" || row.Retries != 0 {
		t.Fatalf("找不到精确目标子项时必须立刻 Fail-Closed 标记 skipped 且不消耗 retries，实际=%+v", row)
	}
	if !strings.Contains(row.LastError, "共享父目录") {
		t.Fatalf("skipped 原因应明确提示共享父目录护栏，实际=%q", row.LastError)
	}
	if len(fake.moved) != 0 || len(fake.renamed) != 0 {
		t.Fatalf("Fail-Closed 时严禁移动或改名任何无关文件: moved=%v renamed=%v", fake.moved, fake.renamed)
	}
	if subDirListCalls.Load() != 0 {
		t.Fatalf("Fail-Closed 时严禁递归进入无关子目录，实际=%d", subDirListCalls.Load())
	}
}

func TestCloud115OfflineSync_ProtectedRootAndCustomParentGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("wp_path_id 缺失但 file_id 指向 /最近接收 且无任务名时 Fail-Closed 拦截", func(t *testing.T) {
		fake := newFakeOfflineCloudServer()
		database, _, deps, _ := setupOfflineWiringFixture(t, fake)
		_ = database.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "115 电影库",
				"storage":         "u115",
				"download_path":   "/云下载",
				"library_storage": "u115",
				"library_path":    "/media/Movie",
				"monitor_type":    "downloader",
			},
		})
		const h = "8030b3d680fd1195ade4e09deb67f003"
		_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
			StorageSlug:   "u115",
			InfoHash:      h,
			Name:          "",
			FileID:        "cid-recent",
			Status:        "2",
			Percent:       100,
			TransferState: "pending",
		})
		fake.infoByID["cid-recent"] = map[string]any{
			"file_id":       "cid-recent",
			"file_name":     "最近接收",
			"file_category": "0",
			"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
		}
		fake.dirChildren["cid-recent"] = []map[string]any{
			{"fid": "vid-other", "fn": "Innocent.Movie.2025.mkv", "fc": "1", "fs": 209715200, "pc": "pc-inn"},
		}

		outcome := processCompletedOfflineTask(ctx, deps, cloud115.OfflineTaskRecord{
			StorageSlug: "u115",
			InfoHash:    h,
			Name:        "",
			FileID:      "cid-recent",
			WPPathID:    "",
			Status:      2,
			Percent:     100,
		})
		if outcome != "skipped" {
			t.Fatalf("指向 /最近接收 且无任务名时必须 skipped，实际=%q", outcome)
		}
		if len(fake.moved) != 0 {
			t.Fatalf("严禁移动 /最近接收 下任何无关文件: %v", fake.moved)
		}
	})

	t.Run("wp_path_id 缺失且指向未登记自定义目录，但单文件任务名与目录名不匹配时精准下钻仅移单文件", func(t *testing.T) {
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
		})
		const h = "8030b3d680fd1195ade4e09deb67f004"
		const targetFile = "Dune.Part.Three.2026.2160p.mkv"
		_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
			StorageSlug:   "u115",
			InfoHash:      h,
			Name:          targetFile,
			FileID:        "cid-custom-inbox",
			Status:        "2",
			Percent:       100,
			TransferState: "pending",
		})
		fake.infoByID["cid-custom-inbox"] = map[string]any{
			"file_id":       "cid-custom-inbox",
			"file_name":     "我的私有临时目录",
			"file_category": "0",
			"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
		}
		fake.dirChildren["cid-custom-inbox"] = []map[string]any{
			{"fid": "vid-dune3", "fn": targetFile, "fc": "1", "fs": 209715200, "pc": "pc-dune3"},
			{"fid": "vid-bystander", "fn": "Bystander.Film.2025.1080p.mkv", "fc": "1", "fs": 209715200, "pc": "pc-by"},
		}
		fake.infoByID["vid-dune3"] = map[string]any{
			"file_id":       "vid-dune3",
			"file_name":     targetFile,
			"file_category": "1",
			"pick_code":     "pc-dune3",
			"size_byte":     209715200,
		}

		outcome := processCompletedOfflineTask(ctx, deps, cloud115.OfflineTaskRecord{
			StorageSlug: "u115",
			InfoHash:    h,
			Name:        targetFile,
			FileID:      "cid-custom-inbox",
			WPPathID:    "",
			Status:      2,
			Percent:     100,
		})
		if outcome != "transferred" {
			t.Fatalf("自定义目录下精准定位目标单文件应 transferred，实际=%q", outcome)
		}
		if _, ok := fake.moved["vid-dune3"]; !ok {
			t.Fatalf("目标单文件 vid-dune3 应被整理")
		}
		if _, ok := fake.moved["vid-bystander"]; ok {
			t.Fatalf("自定义目录内无关文件 vid-bystander 严禁被误整理")
		}
	})

	t.Run("file_id==wp_path_id 指向 /最近接收 的多文件 BT 任务精准下钻专属子目录且不误伤旁邻文件", func(t *testing.T) {
		fake := newFakeOfflineCloudServer()
		database, _, deps, _ := setupOfflineWiringFixture(t, fake)
		_ = database.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":                    "115 剧集库",
				"storage":                 "u115",
				"download_path":           "/最近接收",
				"media_type":              "电视剧",
				"library_storage":         "u115",
				"library_path":            "/media/TV",
				"monitor_type":            "downloader",
				"library_type_folder":     false,
				"library_category_folder": false,
			},
		})
		const h = "8030b3d680fd1195ade4e09deb67f005"
		_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
			StorageSlug:   "u115",
			InfoHash:      h,
			Name:          "Nova.Chronicles.S01.1080p",
			FileID:        "cid-recent",
			WPPathID:      "cid-recent",
			Status:        "2",
			Percent:       100,
			TransferState: "pending",
		})
		fake.infoByID["cid-recent"] = map[string]any{
			"file_id":       "cid-recent",
			"file_name":     "最近接收",
			"file_category": "0",
			"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
		}
		fake.dirChildren["cid-recent"] = []map[string]any{
			{"fid": "dir-nova", "fn": "Nova.Chronicles.S01.1080p", "fc": "0"},
			{"fid": "vid-neighbor", "fn": "Neighbor.Movie.2025.1080p.mkv", "fc": "1", "fs": 209715200, "pc": "pc-nb"},
		}
		fake.dirChildren["dir-nova"] = []map[string]any{
			{"fid": "vid-nova-e1", "fn": "Nova.Chronicles.S01E01.1080p.mkv", "fc": "1", "fs": 104857600, "pc": "pc-n1"},
		}
		fake.infoByID["vid-nova-e1"] = map[string]any{
			"file_id":       "vid-nova-e1",
			"file_name":     "Nova.Chronicles.S01E01.1080p.mkv",
			"file_category": "1",
			"pick_code":     "pc-n1",
			"size_byte":     104857600,
		}

		outcome := processCompletedOfflineTask(ctx, deps, cloud115.OfflineTaskRecord{
			StorageSlug: "u115",
			InfoHash:    h,
			Name:        "Nova.Chronicles.S01.1080p",
			FileID:      "cid-recent",
			WPPathID:    "cid-recent",
			Status:      2,
			Percent:     100,
		})
		if outcome != "transferred" {
			t.Fatalf("应精准下钻子目录 Nova.Chronicles.S01.1080p 并整理成功，实际=%q", outcome)
		}
		if _, ok := fake.moved["vid-nova-e1"]; !ok {
			t.Fatalf("专属子目录内正片 vid-nova-e1 应被整理")
		}
		if _, ok := fake.moved["vid-neighbor"]; ok {
			t.Fatalf("/最近接收 下无关旁邻电影 vid-neighbor 严禁被误整理")
		}
	})

	t.Run("父目录下存在多个同名不同 FileID 子项时 Fail-Closed 跳过", func(t *testing.T) {
		fake := newFakeOfflineCloudServer()
		database, _, deps, _ := setupOfflineWiringFixture(t, fake)
		_ = database.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "115 电影库",
				"storage":         "u115",
				"download_path":   "/最近接收",
				"library_storage": "u115",
				"library_path":    "/media/Movie",
				"monitor_type":    "downloader",
			},
		})
		const h = "8030b3d680fd1195ade4e09deb67f006"
		const dupName = "Duplicate.Film.2026.mkv"
		_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
			StorageSlug:   "u115",
			InfoHash:      h,
			Name:          dupName,
			FileID:        "cid-recent",
			WPPathID:      "cid-recent",
			Status:        "2",
			Percent:       100,
			TransferState: "pending",
		})
		fake.infoByID["cid-recent"] = map[string]any{
			"file_id":       "cid-recent",
			"file_name":     "最近接收",
			"file_category": "0",
			"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
		}
		fake.dirChildren["cid-recent"] = []map[string]any{
			{"fid": "vid-dup-1", "fn": dupName, "fc": "1", "fs": 209715200, "pc": "pc-d1"},
			{"fid": "vid-dup-2", "fn": dupName, "fc": "1", "fs": 209715200, "pc": "pc-d2"},
		}

		outcome := processCompletedOfflineTask(ctx, deps, cloud115.OfflineTaskRecord{
			StorageSlug: "u115",
			InfoHash:    h,
			Name:        dupName,
			FileID:      "cid-recent",
			WPPathID:    "cid-recent",
			Status:      2,
			Percent:     100,
		})
		if outcome != "skipped" {
			t.Fatalf("同名歧义时必须 Fail-Closed 跳过，实际=%q", outcome)
		}
		if len(fake.moved) != 0 {
			t.Fatalf("同名歧义时严禁移动任一文件: %v", fake.moved)
		}
	})
}

func TestCloud115OfflineSync_Status1Percent100WithParentFileIDWaitsForStatus2(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, cli, _, _ := setupOfflineWiringFixture(t, fake)

	const (
		h     = "9030b3d680fd1195ade4e09deb67f007"
		wpCID = "3422993923003385567"
	)
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      h,
		Name:          "Waiting.Finish.2026.mkv",
		WPPathID:      wpCID,
		Status:        "1",
		Percent:       90,
		TransferState: "pending",
	})
	// status=1 且 file_id==wp_path_id（115 尚未切换至 status=2 完成态）不应提前触发整理
	fake.tasks = []map[string]any{
		{"info_hash": h, "name": "Waiting.Finish.2026.mkv", "status": 1, "percentDone": 100, "file_id": wpCID, "wp_path_id": wpCID},
	}
	ready1, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("PollOfflineTasks 失败: %v", err)
	}
	if len(ready1) != 0 {
		t.Fatalf("status=1 且 file_id==wp_path_id 时不应提前判为完成，实际 ready=%+v", ready1)
	}

	// 远端切换为 status=2 后正常就绪
	fake.tasks[0]["status"] = 2
	ready2, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("第二次 PollOfflineTasks 失败: %v", err)
	}
	if len(ready2) != 1 || ready2[0].InfoHash != h {
		t.Fatalf("status=2 后应进入 readyToTransfer，实际 ready=%+v", ready2)
	}
}
