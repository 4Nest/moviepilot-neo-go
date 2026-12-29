package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// TestBatch2A_R0205_U115MonitorPartialCacheFallsBackToAPIExpand 验证 H20-R02-05：
// 当 cloud_file_cache 仅缓存了空子目录节点或非视频封面图时，expandFromCloudFileCache 返回 cacheComplete=false，
// 触发 expandFromCloud115API 补全目录列举并将子目录视频成功整理入库。
func TestBatch2A_R0205_U115MonitorPartialCacheFallsBackToAPIExpand(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "115目录监控部分缓存测试",
			"priority":        0,
			"storage":         "u115",
			"download_path":   "/待整理",
			"monitor_type":    "monitor",
			"transfer_type":   "move",
			"library_storage": "u115",
			"library_path":    "/媒体库",
			"strm_output_dir": strmRoot,
			"renaming":        true,
			"scraping":        false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var listAPICalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open/ufile/files" {
			listAPICalls.Add(1)
			switch r.URL.Query().Get("cid") {
			case "dir-show":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": []map[string]any{
						{"fid": "dir-s01", "pid": "dir-show", "fn": "Season 01", "fc": "0"},
						{"fid": "fid-poster", "pid": "dir-show", "fn": "poster.jpg", "fc": "1", "fs": 1024},
					},
				})
				return
			case "dir-s01":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": []map[string]any{
						{"fid": "fid-ep01", "pid": "dir-s01", "fn": "PartialCacheShow.S01E01.mkv", "pc": "pc-ep01", "sha1": "SHA1EP01", "fs": 2048000, "fc": "1"},
					},
				})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": []any{}})
	}))
	defer srv.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
	})
	defer cli.Close()

	// 仅预置顶层目录、空子目录节点与封面图（Season 01 下视频未入缓存）
	seed := []db.CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "dir-show", ParentCID: "dir-watch", CloudPath: "/待整理/PartialCacheShow/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "dir-s01", ParentCID: "dir-show", CloudPath: "/待整理/PartialCacheShow/Season 01/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "fid-poster", ParentCID: "dir-show", CloudPath: "/待整理/PartialCacheShow/poster.jpg", FileSize: 1024, IsDir: false},
	}
	if err := database.UpsertCloudFileCacheBatch(ctx, seed); err != nil {
		t.Fatal(err)
	}

	mon := newU115DirectoryMonitor(transferJobDeps{
		DB:                     database,
		MediaChain:             newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}),
		Recognizer:             fakeOfflineMediaRecognizer{},
		TransferChain:          tc,
		Cloud115:               cli,
		CloudGuardChecker:      cli,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus:               bus,
	}, u115DirectoryMonitorOptions{
		StableWindow:     0,
		DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeMove,
		StorageSlug:  "u115",
		RemoteFileID: "dir-show",
		OldCloudPath: "/临时/PartialCacheShow/",
		CloudPath:    "/待整理/PartialCacheShow/",
		IsDir:        true,
	})

	st, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("FlushNow 失败: %v", err)
	}
	if listAPICalls.Load() < 2 || st.Processed != 1 {
		t.Fatalf("部分缓存必须回退 API 展开并整理入库，实际 api_calls=%d stats=%+v", listAPICalls.Load(), st)
	}
	spyExec.mu.Lock()
	_, moved := spyExec.movedByID["fid-ep01"]
	spyExec.mu.Unlock()
	if !moved {
		t.Fatalf("期望 fid-ep01 被成功移动入库")
	}
}

// TestBatch2A_R0209_U115MonitorTransientFailureRequeuesAndRetries 验证 H20-R02-09：
// 非风控瞬时错误（如网络瞬断）不直接丢弃 pending，按退避重新入队；
// 故障恢复后无需新 LifeEvent，自动 FlushDue 与手动 FlushNow 均可重试入库，且连续失败达上限后自动收敛不死循环。
func TestBatch2A_R0209_U115MonitorTransientFailureRequeuesAndRetries(t *testing.T) {
	ctx := context.Background()
	database := openIssue296TestDB(t)
	strmRoot := t.TempDir()
	spyExec := newSpyCloudExec()
	tc, _, bus := newIssue296TransferEnv(t, database, spyExec, strmRoot)

	if err := database.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name": "115目录监控", "storage": "u115", "download_path": "/待整理",
			"monitor_type": "monitor", "transfer_type": "move",
			"library_storage": "u115", "library_path": "/媒体库",
			"strm_output_dir": strmRoot, "renaming": true, "scraping": false,
			"library_type_folder": true, "library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	curNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mon := newU115DirectoryMonitor(transferJobDeps{
		DB: database, MediaChain: newTestMatchedMediaChain(fakeOfflineMediaRecognizer{}), Recognizer: fakeOfflineMediaRecognizer{}, TransferChain: tc,
		DefaultStrmRoot: strmRoot, DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		EventBus: bus,
	}, u115DirectoryMonitorOptions{
		NowFn: func() time.Time { return curNow }, StableWindow: 0, DisableAutoTimer: true,
	})
	defer mon.Close(context.Background())

	// 1. 瞬时失败应重新入队并保留 pending
	spyExec.moveErr = errors.New("connection reset by peer")
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind: cloud115.TreeChangeAdd, StorageSlug: "u115", RemoteFileID: "fid-r2-retry",
		PickCode: "pc-r2-retry", CloudPath: "/待整理/Retry.Movie.2025.mkv", FileSize: 1024,
	})
	st1, err := mon.FlushNow(ctx)
	if err != nil {
		t.Fatalf("first FlushNow 失败: %v", err)
	}
	if st1.Failed != 1 || mon.PendingCount() != 1 {
		t.Fatalf("非风控瞬时失败应计数 Failed=1 并重入队 PendingCount=1，实际 stats=%+v pending=%d", st1, mon.PendingCount())
	}

	// 2. 故障恢复并推进退避时间后，FlushDue 自动重试成功入库
	spyExec.moveErr = nil
	curNow = curNow.Add(2 * time.Minute)
	st2, err := mon.FlushDue(ctx)
	if err != nil {
		t.Fatalf("FlushDue 重试失败: %v", err)
	}
	if st2.Processed != 1 || mon.PendingCount() != 0 {
		t.Fatalf("故障恢复后 FlushDue 应成功重试入库并清空 pending，实际 stats=%+v pending=%d", st2, mon.PendingCount())
	}

	// 3. 持续永久故障在达到最大重试次数后不再无限重入队
	spyExec.moveErr = errors.New("persistent backend error")
	mon.OnLifeEvent(ctx, cloud115.TreeChangeEvent{
		Kind: cloud115.TreeChangeAdd, StorageSlug: "u115", RemoteFileID: "fid-r2-poison",
		PickCode: "pc-r2-poison", CloudPath: "/待整理/Poison.Movie.2025.mkv", FileSize: 1024,
	})
	for attempt := 0; attempt <= u115MonitorMaxTransientRetries; attempt++ {
		_, _ = mon.FlushNow(ctx)
	}
	if mon.PendingCount() != 0 {
		t.Fatalf("超过最大重试次数(%d)后毒丸任务应退出 pending，实际 pending=%d", u115MonitorMaxTransientRetries, mon.PendingCount())
	}
}

// TestBatch2A_R0214_OfflineSyncConsumesTargetCIDWithGuardrails 验证 H20-R02-14：
// 1. 离线任务显式指定合法非根非中转 target_cid 时，优先解析对应云盘路径并整理到该目标目录（含无 Directories 规则场景）；
// 2. 非法或指向中转目录的 target_cid 严格 Fail-Closed 跳过，绝不落回中转目录或根目录。
func TestBatch2A_R0214_OfflineSyncConsumesTargetCIDWithGuardrails(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, cli, deps, _ := setupOfflineWiringFixture(t, fake)

	// 规则仅指向 /media/Movie，而任务显式指定 target_cid="777001" -> /指定整理目录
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
	fake.folderByPath["/云下载"] = "500100"
	fake.folderByPath["/media/Movie"] = "111001"
	fake.folderByPath["/指定整理目录"] = "777001"
	fake.infoByID["777001"] = map[string]any{
		"file_id":       "777001",
		"file_name":     "指定整理目录",
		"file_category": "0",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
	}
	fake.infoByID["888001"] = map[string]any{
		"file_id":       "888001",
		"file_name":     "云下载",
		"file_category": "0",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}},
	}

	linkOK := "magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddddd&dn=MovieA.2024.1080p.mkv"
	recOK, err := cli.AddOfflineTask(ctx, linkOK, "500100", "777001")
	if err != nil {
		t.Fatalf("提交带 target_cid 任务失败: %v", err)
	}
	linkStaging := "magnet:?xt=urn:btih:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee&dn=MovieB.2024.1080p.mkv"
	recStaging, err := cli.AddOfflineTask(ctx, linkStaging, "500100", "888001")
	if err != nil {
		t.Fatalf("提交中转目录 target_cid 任务失败: %v", err)
	}

	fake.tasks = []map[string]any{
		{"info_hash": recOK.InfoHash, "name": "MovieA.2024.1080p.mkv", "status": 2, "percentDone": 100, "file_id": "fid-tc-ok", "wp_path_id": "500100"},
		{"info_hash": recStaging.InfoHash, "name": "MovieB.2024.1080p.mkv", "status": 2, "percentDone": 100, "file_id": "fid-tc-stg", "wp_path_id": "500100"},
	}
	fake.infoByID["fid-tc-ok"] = map[string]any{
		"file_id": "fid-tc-ok", "file_name": "MovieA.2024.1080p.mkv", "file_category": "1",
		"pick_code": "pc-tc-ok", "size_byte": 1048576,
		"paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "500100", "file_name": "云下载"}},
	}
	fake.infoByID["fid-tc-stg"] = map[string]any{
		"file_id": "fid-tc-stg", "file_name": "MovieB.2024.1080p.mkv", "file_category": "1",
		"pick_code": "pc-tc-stg", "size_byte": 1048576,
		"paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "500100", "file_name": "云下载"}},
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("离线同步任务执行失败: %v", err)
	}

	rowOK, _ := database.GetOfflineTaskTrack(ctx, "u115", recOK.InfoHash)
	if rowOK == nil || rowOK.TransferState != "transferred" {
		t.Fatalf("合法 target_cid 任务应成功整理为 transferred，实际=%+v", rowOK)
	}
	fake.mu.Lock()
	movedDestCID := fake.moved["fid-tc-ok"]
	movedFolderPath := ""
	for p, cid := range fake.folderByPath {
		if cid == movedDestCID {
			movedFolderPath = p
			break
		}
	}
	_, movedStaging := fake.moved["fid-tc-stg"]
	fake.mu.Unlock()

	if movedFolderPath == "" || movedFolderPath == "/media/Movie" || len(movedFolderPath) < len("/指定整理目录/") || movedFolderPath[:len("/指定整理目录/")] != "/指定整理目录/" {
		t.Fatalf("任务应移动到 target_cid 对应的 /指定整理目录 子目录，实际 destCID=%q path=%q", movedDestCID, movedFolderPath)
	}

	rowStg, _ := database.GetOfflineTaskTrack(ctx, "u115", recStaging.InfoHash)
	if rowStg == nil || rowStg.TransferState != "skipped" || movedStaging {
		t.Fatalf("指向中转目录 /云下载 的 target_cid 必须 Fail-Closed 拦截为 skipped 且不移动，实际 row=%+v moved=%v", rowStg, movedStaging)
	}

	// 3. 即使未配置任何 Directories 规则，显式指定合法非根非中转 target_cid 仍能安全整理到指定目录
	_ = database.SetConfig(ctx, "Directories", []any{})
	linkNoRule := "magnet:?xt=urn:btih:ffffffffffffffffffffffffffffffffffffffff&dn=MovieC.2024.1080p.mkv"
	recNoRule, err := cli.AddOfflineTask(ctx, linkNoRule, "500100", "777001")
	if err != nil {
		t.Fatalf("提交无规则 target_cid 任务失败: %v", err)
	}
	fake.mu.Lock()
	fake.tasks = []map[string]any{
		{"info_hash": recNoRule.InfoHash, "name": "MovieC.2024.1080p.mkv", "status": 2, "percentDone": 100, "file_id": "fid-tc-norule", "wp_path_id": "500100"},
	}
	fake.infoByID["fid-tc-norule"] = map[string]any{
		"file_id": "fid-tc-norule", "file_name": "MovieC.2024.1080p.mkv", "file_category": "1",
		"pick_code": "pc-tc-norule", "size_byte": 1048576,
		"paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "500100", "file_name": "云下载"}},
	}
	fake.mu.Unlock()
	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("无规则 target_cid 离线同步失败: %v", err)
	}
	rowNoRule, _ := database.GetOfflineTaskTrack(ctx, "u115", recNoRule.InfoHash)
	if rowNoRule == nil || rowNoRule.TransferState != "transferred" {
		t.Fatalf("无 Directories 规则但带合法 target_cid 的任务应整理为 transferred，实际=%+v", rowNoRule)
	}
}
