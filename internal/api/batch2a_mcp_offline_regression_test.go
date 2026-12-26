package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// TestBatch2A_R0203_DBOfflinePollConditionalUpdate 验证 H20-R02-03（数据库层 SQLite/PG 标准 SQL 兼容路径）：
// PollOfflineTasks 通过 dbOfflineTaskStore.UpdatePendingFromPoll 条件写回时，
// 并发标记 transferred 或 DeleteOfflineTaskTrackByHash 后绝不覆写终态、不复活已删行且保留并发 Retries/TargetCID。
func TestBatch2A_R0203_DBOfflinePollConditionalUpdate(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "batch2a_poll_race.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	const (
		hashDone    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hashDeleted = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		hashPending = "cccccccccccccccccccccccccccccccccccccccc"
	)

	pollInFlight := make(chan struct{})
	releasePoll := make(chan struct{})
	var once sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/open/offline/get_task_list" {
			once.Do(func() { close(pollInFlight) })
			<-releasePoll
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":  0,
				"state": true,
				"data": map[string]any{
					"page_count": 1,
					"count":      3,
					"page_size":  30,
					"tasks": []map[string]any{
						{"info_hash": hashDone, "name": "Done.mkv", "status": 2, "percentDone": 100, "file_id": "9001", "wp_path_id": "500"},
						{"info_hash": hashDeleted, "name": "Deleted.mkv", "status": 1, "percentDone": 40, "wp_path_id": "500"},
						{"info_hash": hashPending, "name": "Pending.mkv", "status": 2, "percentDone": 100, "file_id": "9003", "wp_path_id": "500"},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "tok"},
		OfflineStore:   NewDBOfflineTaskStore(database),
		APIQPS:         100,
	})
	defer cli.Close()

	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{StorageSlug: "u115", InfoHash: hashDone, Name: "Done.mkv", WPPathID: "500", Status: "2", Percent: 100, TransferState: "pending", UpdatedAt: time.Now().UTC()})
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{StorageSlug: "u115", InfoHash: hashDeleted, Name: "Deleted.mkv", WPPathID: "500", Status: "1", Percent: 20, TransferState: "pending", UpdatedAt: time.Now().UTC()})
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{StorageSlug: "u115", InfoHash: hashPending, Name: "Pending.mkv", WPPathID: "500", TargetCID: "8888", Status: "1", Percent: 50, TransferState: "pending", Retries: 2, UpdatedAt: time.Now().UTC()})

	type pollOut struct {
		ready []cloud115.OfflineTaskRecord
		err   error
	}
	ch := make(chan pollOut, 1)
	go func() {
		r, e := cli.PollOfflineTasks(ctx)
		ch <- pollOut{ready: r, err: e}
	}()

	<-pollInFlight
	if err := database.UpdateOfflineTaskTrackState(ctx, "u115", hashDone, "transferred", "", 0, "9001", "500"); err != nil {
		close(releasePoll)
		t.Fatal(err)
	}
	if err := database.DeleteOfflineTaskTrackByHash(ctx, "u115", hashDeleted); err != nil {
		close(releasePoll)
		t.Fatal(err)
	}
	close(releasePoll)

	out := <-ch
	if out.err != nil {
		t.Fatalf("PollOfflineTasks 报错: %v", out.err)
	}
	if len(out.ready) != 1 || out.ready[0].InfoHash != hashPending {
		t.Fatalf("ready 应仅含仍 pending 的 hashPending，实际=%+v", out.ready)
	}
	rowDone, _ := database.GetOfflineTaskTrack(ctx, "u115", hashDone)
	if rowDone == nil || rowDone.TransferState != "transferred" {
		t.Fatalf("DB 已整理任务不得被陈旧轮询覆写，实际=%+v", rowDone)
	}
	rowDel, _ := database.GetOfflineTaskTrack(ctx, "u115", hashDeleted)
	if rowDel != nil {
		t.Fatalf("DB 已删除任务不得被陈旧轮询复活，实际=%+v", rowDel)
	}
	rowPend, _ := database.GetOfflineTaskTrack(ctx, "u115", hashPending)
	if rowPend == nil || rowPend.Status != "2" || rowPend.Retries != 2 || rowPend.TargetCID != "8888" {
		t.Fatalf("DB 活跃任务进展更新必须保留 retries 与 target_cid，实际=%+v", rowPend)
	}
}

// TestBatch2A_R0213_MCPSubmitOfflineValidatesTargetCIDs 验证 H20-R02-13：
// MCP SubmitOffline 与 HTTP 保持一致的 Fail-Closed 校验：拒绝 wp_path_id="0"/"abc"、save_path="/"/"0"、非法 target_cid，且 0 次上游请求。
func TestBatch2A_R0213_MCPSubmitOfflineValidatesTargetCIDs(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "batch2a_mcp_offline.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	var upstreamAddCalls atomic.Int32
	var lastWPPathID string
	var mu sync.Mutex

	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true, "data": map[string]any{"count": 100, "surplus": 99}})
		case "/open/offline/add_task_urls":
			_ = r.ParseForm()
			upstreamAddCalls.Add(1)
			mu.Lock()
			lastWPPathID = r.FormValue("wp_path_id")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true, "data": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true, "data": map[string]any{}})
		}
	}))
	defer mock115.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mock115.URL,
		WebAPIBaseURL:  mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "tok"},
		OfflineStore:   NewDBOfflineTaskStore(database),
		APIQPS:         100,
	})
	defer cli.Close()

	adapter := newMCPCloudAdapter(Dependencies{DB: database, Cloud115: cli})
	mag := "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	invalidCases := []struct {
		name      string
		wpPathID  string
		savePath  string
		targetCID string
	}{
		{"root_wp_path_id", "0", "", ""},
		{"zero_padded_root_wp", "00", "", ""},
		{"non_numeric_wp_path_id", "abc", "", ""},
		{"negative_wp_path_id", "-10", "", ""},
		{"root_save_path_slash", "", "/", ""},
		{"root_save_path_zero", "", "0", ""},
		{"traversal_save_path", "", "/../secret", ""},
		{"root_target_cid", "500", "", "0"},
		{"non_numeric_target_cid", "500", "", "xyz"},
	}
	for _, tc := range invalidCases {
		if _, err := adapter.SubmitOffline(ctx, []string{mag}, tc.wpPathID, tc.savePath, tc.targetCID); err == nil {
			t.Fatalf("非法用例 %s (wp=%q save=%q target=%q) 必须被拒绝", tc.name, tc.wpPathID, tc.savePath, tc.targetCID)
		}
	}
	if upstreamAddCalls.Load() != 0 {
		t.Fatalf("非法参数拒绝阶段必须严格 0 次上游请求，实际=%d", upstreamAddCalls.Load())
	}

	// 合法非根正整数 CID（含前导零规范化）应正常提交
	res, err := adapter.SubmitOffline(ctx, []string{mag}, "00500", "", "00777")
	if err != nil || len(res.Submitted) != 1 {
		t.Fatalf("合法非根 CID 应正常提交，实际 res=%+v err=%v", res, err)
	}
	mu.Lock()
	gotWP := lastWPPathID
	mu.Unlock()
	if gotWP != "500" || res.WPPathID != "500" || res.TargetCID != "777" {
		t.Fatalf("期望规范化 wp_path_id=500 target_cid=777，实际 upstream=%q res=%+v", gotWP, res)
	}
}

// TestBatch2A_R0215_MCPListOfflineTasksClassifiesDownloadingStatus1AsPending 验证 H20-R02-15：
// MCP 离线任务状态过滤中 status=1（下载中）属于 pending，绝不归入 failed。
func TestBatch2A_R0215_MCPListOfflineTasksClassifiesDownloadingStatus1AsPending(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "batch2a_status_filter.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	const (
		queuedHash      = "0000000000000000000000000000000000000001"
		downloadingHash = "1111111111111111111111111111111111111111"
		failedHash      = "2222222222222222222222222222222222222222"
	)

	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{StorageSlug: "u115", InfoHash: queuedHash, Name: "Queued.mkv", Status: "0", Percent: 0, TransferState: "pending", UpdatedAt: time.Now().UTC()})
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{StorageSlug: "u115", InfoHash: downloadingHash, Name: "Downloading.mkv", Status: "1", Percent: 42.5, TransferState: "pending", UpdatedAt: time.Now().UTC()})
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{StorageSlug: "u115", InfoHash: failedHash, Name: "Failed.mkv", Status: "-1", Percent: 0, TransferState: "failed", LastError: "无有效资源", UpdatedAt: time.Now().UTC()})

	adapter := newMCPCloudAdapter(Dependencies{DB: database})

	pendingItems, _, _, err := adapter.ListOfflineTasks(ctx, "pending", false, 20)
	if err != nil {
		t.Fatalf("查询 pending 失败: %v", err)
	}
	if len(pendingItems) != 2 {
		t.Fatalf("pending 应同时包含 status=0 排队与 status=1 下载中（共 2 条），实际=%+v", pendingItems)
	}

	failedItems, _, _, err := adapter.ListOfflineTasks(ctx, "failed", false, 20)
	if err != nil {
		t.Fatalf("查询 failed 失败: %v", err)
	}
	if len(failedItems) != 1 || failedItems[0].InfoHash != failedHash {
		t.Fatalf("failed 应仅包含真正失败任务，不得混入 status=1 下载中任务，实际=%+v", failedItems)
	}
}
