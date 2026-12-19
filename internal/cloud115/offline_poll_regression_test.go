package cloud115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOfflinePollStateMachineIsolationPaginationAndDelete(t *testing.T) {
	var quotaCalls atomic.Int32
	var listCalls atomic.Int32
	var delCalled atomic.Int32
	var delSourceFileVal string
	var delHashVal string

	downloadingHash := "1111111111111111111111111111111111111111"
	completedHash := "2222222222222222222222222222222222222222"
	failedHash := "3333333333333333333333333333333333333333"
	externalHash := "9999999999999999999999999999999999999999"
	missingHash := "4444444444444444444444444444444444444444"
	ed2kRemoteHash := "5555555555555555555555555555555555555555"

	var currentPage1Tasks []map[string]any
	var currentPage2Tasks []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			quotaCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 90}})
		case "/open/offline/add_task_urls":
			_ = r.ParseForm()
			urls := r.FormValue("urls")
			if urls != "" && urls[:4] == "ed2k" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":  0,
					"state": true,
					"data": []map[string]any{
						{"state": true, "info_hash": ed2kRemoteHash, "name": "Demo.ED2K.mkv", "wp_path_id": "777"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/offline/get_task_list":
			listCalls.Add(1)
			page := r.URL.Query().Get("page")
			tasks := currentPage1Tasks
			if page == "2" {
				tasks = currentPage2Tasks
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 2,
					"count":      len(currentPage1Tasks) + len(currentPage2Tasks),
					"page_size":  2,
					"tasks":      tasks,
				},
			})
		case "/open/offline/del_task":
			_ = r.ParseForm()
			delCalled.Add(1)
			delHashVal = r.FormValue("info_hash")
			delSourceFileVal = r.FormValue("del_source_file")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/folder/get_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		APIQPS:         100,
	})
	defer cli.Close()
	cli.SetOfflineMissingGrace(10 * time.Millisecond)

	ctx := context.Background()

	// 1. 无活跃任务时 PollOfflineTasks 必须严格 0 API 调用
	ready0, err := cli.PollOfflineTasks(ctx)
	if err != nil || len(ready0) != 0 || listCalls.Load() != 0 {
		t.Fatalf("无活跃任务不应调用 115 get_task_list: ready=%v err=%v calls=%d", ready0, err, listCalls.Load())
	}

	// 2. 连续提交多条离线（含 ed2k 返回真实 info_hash），验证配额 60s 缓存只查 1 次
	_, err = cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+downloadingHash+"&dn=Demo.Downloading", "500", "")
	if err != nil {
		t.Fatalf("提交 downloading 任务失败: %v", err)
	}
	_, err = cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+completedHash+"&dn=Demo.Completed", "500", "")
	if err != nil {
		t.Fatalf("提交 completed 任务失败: %v", err)
	}
	_, err = cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+failedHash+"&dn=Demo.Failed", "500", "")
	if err != nil {
		t.Fatalf("提交 failed 任务失败: %v", err)
	}
	ed2kRec, err := cli.AddOfflineTask(ctx, "ed2k://|file|Demo.ED2K.mkv|1048576|0123456789abcdef0123456789abcdef|/", "", "")
	if err != nil {
		t.Fatalf("提交 ed2k 任务失败: %v", err)
	}
	if ed2kRec.InfoHash != ed2kRemoteHash || ed2kRec.WPPathID != "777" {
		t.Fatalf("ed2k 应回填远端真实 info_hash 与 wp_path_id: %+v", ed2kRec)
	}
	if quotaCalls.Load() != 1 {
		t.Fatalf("60s 配额缓存应将 4 次提交合并为 1 次配额查询，实际=%d", quotaCalls.Load())
	}

	// 3. 构造两页响应：
	//    - status=1 (下载中) 不得误判 failed
	//    - status=-1 标记 failed
	//    - status=2 (带数字型 file_id/wp_path_id) 正确落盘并进入 readyToTransfer
	//    - externalHash 不在本地追踪中，严禁写入本地库
	currentPage1Tasks = []map[string]any{
		{"info_hash": downloadingHash, "name": "Demo.Downloading.mkv", "status": 1, "percentDone": 42.5, "wp_path_id": 500},
		{"info_hash": externalHash, "name": "User.Private.File.mkv", "status": 2, "percentDone": 100, "file_id": "999001"},
	}
	currentPage2Tasks = []map[string]any{
		{"info_hash": completedHash, "name": "Demo.Completed.mkv", "status": 2, "percentDone": 100, "file_id": 888001, "wp_path_id": 500},
		{"info_hash": failedHash, "name": "Demo.Failed.mkv", "status": -1, "percentDone": 0, "error_msg": "无有效资源"},
		{"info_hash": ed2kRemoteHash, "name": "Demo.ED2K.mkv", "status": 2, "percentDone": "100", "file_id": "888002", "wp_path_id": "777"},
	}

	ready, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("PollOfflineTasks 失败: %v", err)
	}
	if len(ready) != 2 {
		t.Fatalf("期望 2 条已完成任务进入 ready，实际=%d (%+v)", len(ready), ready)
	}

	dlRec, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", downloadingHash)
	if dlRec == nil || dlRec.Status != 1 || dlRec.Percent != 42.5 || dlRec.TransferState != "pending" {
		t.Fatalf("status=1 下载中必须保持 pending 且更新进度，实际=%+v", dlRec)
	}
	compRec, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", completedHash)
	if compRec == nil || compRec.FileID != "888001" || compRec.WPPathID != "500" || compRec.Status != 2 {
		t.Fatalf("已完成任务应正确落盘 file_id/wp_path_id，实际=%+v", compRec)
	}
	failRec, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", failedHash)
	if failRec == nil || failRec.TransferState != "failed" || failRec.LastError != "无有效资源" {
		t.Fatalf("status=-1 应标 failed 并保留错误原因，实际=%+v", failRec)
	}
	if extRec, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", externalHash); extRec != nil {
		t.Fatalf("未追踪的外部离线任务绝不得写入本地库: %+v", extRec)
	}

	// 4. 验证远端消失且超宽限期的本地 pending 任务收敛为 skipped
	_ = cli.OfflineStore().UpsertTask(ctx, OfflineTaskRecord{
		StorageSlug:   "u115",
		InfoHash:      missingHash,
		Name:          "Vanished.Task",
		Status:        0,
		TransferState: "pending",
		UpdatedAt:     time.Now().UTC().Add(-time.Minute),
	})
	if _, err := cli.PollOfflineTasks(ctx); err != nil {
		t.Fatalf("二次 PollOfflineTasks 失败: %v", err)
	}
	vanished, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", missingHash)
	if vanished == nil || vanished.TransferState != "skipped" {
		t.Fatalf("远端消失超宽限期的僵尸任务应收敛为 skipped，实际=%+v", vanished)
	}

	// 5. 验证 DeleteOfflineTask 调用 /open/offline/del_task 且强制 del_source_file=0
	if err := cli.DeleteOfflineTask(ctx, downloadingHash, false); err != nil {
		t.Fatalf("DeleteOfflineTask 失败: %v", err)
	}
	if delCalled.Load() != 1 || delHashVal != downloadingHash || delSourceFileVal != "0" {
		t.Fatalf("DeleteOfflineTask 参数不符: calls=%d hash=%s del_source_file=%s", delCalled.Load(), delHashVal, delSourceFileVal)
	}
}

func TestParseOfflineURL_UnsupportedErrorMessage(t *testing.T) {
	_, err := ParseOfflineURL("https://example.com/release.torrent")
	if err == nil {
		t.Fatalf("HTTP .torrent 链接应返回不支持协议错误")
	}
	msg := err.Error()
	if strings.Contains(msg, "torrent") {
		t.Fatalf("报错文案不应误导用户声称支持 torrent，实际=%q", msg)
	}
	if !strings.Contains(msg, "magnet") || !strings.Contains(msg, "ed2k") {
		t.Fatalf("报错文案应明确提示当前仅支持 magnet 与 ed2k，实际=%q", msg)
	}
}
