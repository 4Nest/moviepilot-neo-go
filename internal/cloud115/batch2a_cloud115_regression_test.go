package cloud115

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch2AEventRecorder struct {
	mu     sync.Mutex
	events []TreeChangeEvent
}

func (r *batch2AEventRecorder) Publish(_ context.Context, topic domain.EventType, payload any) {
	if topic != domain.EventCloudLifeEvent {
		return
	}
	if ev, ok := payload.(TreeChangeEvent); ok {
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.mu.Unlock()
	}
}

func (r *batch2AEventRecorder) DispatchChain(_ context.Context, _ domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Payload: payload}, nil
}

// TestBatch2A_R0201_LifeEventHealPreservesTriggeringAndSiblingEvents 验证 H20-R02-01：
// 父目录未缓存触发单点自愈时，不得因 HealSingleCID 提前写库而吞掉触发文件或同目录兄弟文件的 TreeChangeAdd 事件，且不重复发出。
func TestBatch2A_R0201_LifeEventHealPreservesTriggeringAndSiblingEvents(t *testing.T) {
	nowTS := time.Now().Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			if r.URL.Query().Get("file_id") == "99" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"file_id":       "99",
						"file_name":     "ShowA",
						"file_category": "0",
						"pick_code":     "pcdir99",
						"paths": []map[string]any{
							{"file_id": "0", "file_name": "根目录"},
							{"file_id": "10", "file_name": "云下载"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/open/ufile/files":
			if r.URL.Query().Get("cid") == "99" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": []map[string]any{
						{"fid": "991", "fn": "ep01.mkv", "fc": "1", "fs": 1000, "pc": "pc991"},
						{"fid": "992", "fn": "ep02.mkv", "fc": "1", "fs": 2000, "pc": "pc992"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []any{}})
		case "/behavior/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"count":     1,
					"next_page": false,
					"list": []map[string]any{
						{
							"id":            "ev-992",
							"type":          lifeTypeUploadFile,
							"file_id":       "992",
							"parent_id":     "99",
							"file_name":     "ep02.mkv",
							"pick_code":     "pc992",
							"file_size":     2000,
							"file_category": 1,
							"update_time":   nowTS,
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	pub := &batch2AEventRecorder{}
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		Cookies:        []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
		EventPublisher: pub,
		APIQPS:         100,
	})
	defer cli.Close()

	ctx := context.Background()
	if err := cli.TreeStore().SetCursor(ctx, "u115", nowTS-10); err != nil {
		t.Fatal(err)
	}

	syncer := NewTreeSynchronizer(cli, []WatchRoot{{CID: "10", CloudPath: "/云下载/"}})
	res, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("SyncIncremental 失败: %v", err)
	}

	addCounts := make(map[string]int)
	for _, ch := range res.Changes {
		if ch.Kind == TreeChangeAdd {
			addCounts[ch.RemoteFileID]++
		}
	}
	if addCounts["992"] != 1 || addCounts["991"] != 1 {
		t.Fatalf("期望 992 与 991 各产出 1 条 TreeChangeAdd，实际 addCounts=%v changes=%+v", addCounts, res.Changes)
	}

	pub.mu.Lock()
	pubCounts := make(map[string]int)
	for _, ev := range pub.events {
		if ev.Kind == TreeChangeAdd {
			pubCounts[ev.RemoteFileID]++
		}
	}
	pub.mu.Unlock()
	if pubCounts["992"] != 1 || pubCounts["991"] != 1 {
		t.Fatalf("期望 EventBus 收到 992 与 991 各 1 条新增事件，实际 pubCounts=%v", pubCounts)
	}
}

// TestBatch2A_R0202_LifeEventPureCookieHealFallbackAndNoCursorSkipOnFail 验证 H20-R02-02：
// 1. 纯 Cookie 模式下 GetInfoByID 自动回退 Cookie /category/get（或 /files），可正常自愈未缓存父目录；
// 2. 当单点自愈遇到可重试服务端失败时，绝不静默跳过并推进游标，故障恢复后下轮成功补发。
func TestBatch2A_R0202_LifeEventPureCookieHealFallbackAndNoCursorSkipOnFail(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Unix()
	eventTS := now - 120

	var failCategory atomic.Bool
	failCategory.Store(true)
	var cookieInfoCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/behavior/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"count":     1,
					"next_page": false,
					"list": []map[string]any{
						{
							"id":            "ev-cookie-heal-1",
							"type":          lifeTypeUploadFile,
							"file_id":       "90001",
							"parent_id":     "888",
							"file_name":     "ep01.mkv",
							"pick_code":     "pc90001",
							"file_size":     1024,
							"file_category": 1,
							"update_time":   eventTS,
						},
					},
				},
			})
		case "/category/get":
			cookieInfoCalls.Add(1)
			if failCategory.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_id":       "888",
				"file_name":     "UnCachedShow",
				"file_category": "0",
				"pick_code":     "pc888",
				"paths": []map[string]any{
					{"file_id": "0", "file_name": "根目录"},
					{"file_id": "10", "file_name": "media"},
				},
			})
		case "/files":
			if failCategory.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": []map[string]any{
					{"fid": "90001", "cid": "888", "n": "ep01.mkv", "s": 1024, "pc": "pc90001"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	cli := NewClient(Config{
		StorageSlug:    "u115",
		WebAPIBaseURL:  srv.URL,
		OpenAPIBaseURL: srv.URL,
		Cookies:        []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
		TreeStore:      store,
		APIQPS:         100,
	})
	defer cli.Close()

	cursor0 := now - 600
	if err := store.SetCursor(ctx, "u115", cursor0); err != nil {
		t.Fatal(err)
	}

	syncer := NewTreeSynchronizer(cli, nil)

	// 1. 故障期间：返回错误且游标保持在 cursor0（绝不越过 eventTS）
	if _, err := syncer.SyncIncremental(ctx); err == nil {
		t.Fatalf("自愈失败时 SyncIncremental 应返回错误而非静默成功")
	}
	if cookieInfoCalls.Load() == 0 {
		t.Fatalf("纯 Cookie 模式下 GetInfoByID 应回退 Cookie 通道查询目录信息")
	}
	curAfterFail, _ := store.GetCursor(ctx, "u115")
	if curAfterFail != cursor0 {
		t.Fatalf("自愈失败后游标不得推进，期望=%d 实际=%d", cursor0, curAfterFail)
	}

	// 2. 恢复后下一轮：通过 Cookie 通道成功自愈并产出 90001 事件与完整路径缓存
	failCategory.Store(false)
	res2, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("恢复后 SyncIncremental 失败: %v", err)
	}
	node, _ := store.GetByFileID(ctx, "u115", "90001")
	if node == nil || node.CloudPath != "/media/UnCachedShow/ep01.mkv" {
		t.Fatalf("期望恢复后文件 90001 正确写入缓存，实际 node=%+v", node)
	}
	foundAdd := false
	for _, ch := range res2.Changes {
		if ch.Kind == TreeChangeAdd && ch.RemoteFileID == "90001" {
			foundAdd = true
		}
	}
	if !foundAdd {
		t.Fatalf("期望恢复后产出 90001 的 TreeChangeAdd，实际 changes=%+v", res2.Changes)
	}

	// 3. 额外验证 /category/get 返回 404 时，纯 Cookie GetInfoByID 自动回退 /files 顶层 path 数组解析父目录
	srvFilesFallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/category/get":
			w.WriteHeader(http.StatusNotFound)
		case "/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"path": []map[string]any{
					{"cid": "0", "name": "根目录"},
					{"cid": "10", "name": "media"},
					{"cid": "777", "name": "Season 02"},
				},
				"data": []any{},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvFilesFallback.Close()
	cliFallback := NewClient(Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: srvFilesFallback.URL,
		Cookies:       []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1"}},
		APIQPS:        100,
	})
	defer cliFallback.Close()
	fbInfo, err := cliFallback.GetInfoByID(ctx, domain.QoSP2Backfill, "777")
	if err != nil || fbInfo == nil || fbInfo.FullCloudPath() != "/media/Season 02/" {
		t.Fatalf("/category/get 404 时应回退 /files 顶层 path 解析完整路径，实际 info=%+v err=%v", fbInfo, err)
	}
}

// TestBatch2A_R0203_PollOfflineTasksConcurrentStateNoOverwriteOrResurrect 验证 H20-R02-03：
// PollOfflineTasks 跨 HTTP 往返窗口并发遇到 MarkOfflineTransferred 与 DeleteByInfoHash 时，
// 绝不把已整理任务回滚为 pending、绝不复活已删除任务、且不把已终态任务重复放进 readyToTransfer。
func TestBatch2A_R0203_PollOfflineTasksConcurrentStateNoOverwriteOrResurrect(t *testing.T) {
	const (
		hashDone    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hashDeleted = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		hashActive  = "cccccccccccccccccccccccccccccccccccccccc"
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
						{"info_hash": hashDone, "name": "Completed.Movie.mkv", "status": 2, "percentDone": 100, "file_id": "90001", "wp_path_id": "500"},
						{"info_hash": hashDeleted, "name": "Deleted.Movie.mkv", "status": 1, "percentDone": 40, "wp_path_id": "500"},
						{"info_hash": hashActive, "name": "StillPending.Movie.mkv", "status": 2, "percentDone": 100, "file_id": "90003", "wp_path_id": "500"},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	store := NewMemoryOfflineStore()
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		OfflineStore:   store,
		APIQPS:         100,
	})
	defer cli.Close()

	ctx := context.Background()
	_ = store.UpsertTask(ctx, OfflineTaskRecord{StorageSlug: "u115", InfoHash: hashDone, Name: "Completed.Movie.mkv", FileID: "90001", WPPathID: "500", Status: 2, Percent: 100, TransferState: "pending"})
	_ = store.UpsertTask(ctx, OfflineTaskRecord{StorageSlug: "u115", InfoHash: hashDeleted, Name: "Deleted.Movie.mkv", WPPathID: "500", Status: 1, Percent: 20, TransferState: "pending"})
	_ = store.UpsertTask(ctx, OfflineTaskRecord{StorageSlug: "u115", InfoHash: hashActive, Name: "StillPending.Movie.mkv", WPPathID: "500", TargetCID: "777", Status: 1, Percent: 50, TransferState: "pending", Retries: 2})

	type pollRes struct {
		ready []OfflineTaskRecord
		err   error
	}
	resCh := make(chan pollRes, 1)
	go func() {
		ready, err := cli.PollOfflineTasks(ctx)
		resCh <- pollRes{ready: ready, err: err}
	}()

	<-pollInFlight
	if err := cli.MarkOfflineTransferred(ctx, hashDone); err != nil {
		close(releasePoll)
		t.Fatalf("MarkOfflineTransferred 失败: %v", err)
	}
	if err := store.DeleteByInfoHash(ctx, "u115", hashDeleted); err != nil {
		close(releasePoll)
		t.Fatalf("DeleteByInfoHash 失败: %v", err)
	}
	close(releasePoll)

	pr := <-resCh
	if pr.err != nil {
		t.Fatalf("PollOfflineTasks 返回错误: %v", pr.err)
	}
	if len(pr.ready) != 1 || pr.ready[0].InfoHash != hashActive {
		t.Fatalf("readyToTransfer 应仅包含仍为 pending 的 hashActive，实际=%+v", pr.ready)
	}

	doneRec, _ := store.GetByInfoHash(ctx, "u115", hashDone)
	if doneRec == nil || doneRec.TransferState != "transferred" {
		t.Fatalf("已整理任务不得被陈旧快照回滚，实际=%+v", doneRec)
	}
	delRec, _ := store.GetByInfoHash(ctx, "u115", hashDeleted)
	if delRec != nil {
		t.Fatalf("已删除任务不得被陈旧快照复活，实际=%+v", delRec)
	}
	activeRec, _ := store.GetByInfoHash(ctx, "u115", hashActive)
	if activeRec == nil || activeRec.Status != 2 || activeRec.Retries != 2 || activeRec.TargetCID != "777" {
		t.Fatalf("活跃任务更新进展时必须保留 Retries 与 TargetCID，实际=%+v", activeRec)
	}
}

// TestBatch2A_R0204_PollOfflineTasksMatchesED2KPrefixAndURL 验证 H20-R02-04：
// 本地以 "ed2k:<md4>" 追踪的任务在远端返回纯 <md4> 或 40 位内部 hash + 原始 url 时均能准确匹配并进入 readyToTransfer。
func TestBatch2A_R0204_PollOfflineTasksMatchesED2KPrefixAndURL(t *testing.T) {
	const (
		ed2kMD4A    = "0123456789abcdef0123456789abcdef"
		ed2kRemoteA = "9999999999999999999999999999999999999999"
		ed2kURLA    = "ed2k://|file|Anime.Movie.A.mkv|2097152|" + ed2kMD4A + "|/"
		ed2kMD4B    = "fedcba9876543210fedcba9876543210"
		ed2kURLB    = "ed2k://|file|Anime.Movie.B.mkv|4096000|" + ed2kMD4B + "|/"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 99}})
		case "/open/offline/add_task_urls":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/offline/get_task_list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":  0,
				"state": true,
				"data": map[string]any{
					"page_count": 1,
					"count":      2,
					"page_size":  30,
					"tasks": []map[string]any{
						{"info_hash": ed2kRemoteA, "name": "Anime.Movie.A.mkv", "status": 2, "percentDone": 100, "file_id": "771234", "wp_path_id": "500", "url": ed2kURLA},
						{"info_hash": ed2kMD4B, "name": "Anime.Movie.B.mkv", "status": 2, "percentDone": 100, "file_id": "771235", "wp_path_id": "500"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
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
	recA, err := cli.AddOfflineTask(ctx, ed2kURLA, "500", "")
	if err != nil {
		t.Fatalf("提交 ed2k A 失败: %v", err)
	}
	recB, err := cli.AddOfflineTask(ctx, ed2kURLB, "500", "")
	if err != nil {
		t.Fatalf("提交 ed2k B 失败: %v", err)
	}

	time.Sleep(20 * time.Millisecond)
	ready, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("PollOfflineTasks 失败: %v", err)
	}
	if len(ready) != 2 {
		t.Fatalf("期望 2 条 ed2k 任务均匹配进入 ready，实际=%d (%+v)", len(ready), ready)
	}
	storedA, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", recA.InfoHash)
	storedB, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", recB.InfoHash)
	if storedA == nil || storedA.TransferState != "pending" || storedA.Status != 2 || storedA.FileID != "771234" {
		t.Fatalf("ed2k A 应准确更新为 status=2 pending，实际=%+v", storedA)
	}
	if storedB == nil || storedB.TransferState != "pending" || storedB.Status != 2 || storedB.FileID != "771235" {
		t.Fatalf("ed2k B 应准确更新为 status=2 pending，实际=%+v", storedB)
	}
}

// TestBatch2A_R0206_LifeEventResumeBurstNoPrematureReplayAndCursorSeenAligned 验证 H20-R02-06：
// 顶部突发 > pendingOffset 条新事件时，第 2 轮续传不得提前回放 > capturedMaxTS 的半截新事件；
// 且 recordSeenAtCursor 与钳位后的 SetCursor 严格对齐，后续轮次零重复回放边界事件。
func TestBatch2A_R0206_LifeEventResumeBurstNoPrematureReplayAndCursorSeenAligned(t *testing.T) {
	ctx := context.Background()
	const (
		initialCursor = int64(900)
		round1MaxTS   = int64(1000)
		burstUploadTS = int64(1005)
		burstDeleteTS = int64(1006)
	)

	baseEvents := make([]map[string]any, 0, 1865)
	baseEvents = append(baseEvents, map[string]any{
		"id": "r1-ev-del", "type": lifeTypeDeleteFile, "file_id": "r1-fid-del", "parent_id": "0",
		"file_name": "old-deleted.mkv", "file_category": 1, "update_time": round1MaxTS,
	})
	for i := 0; i < 1864; i++ {
		ts := round1MaxTS
		if i == 1863 {
			ts = 950
		}
		baseEvents = append(baseEvents, map[string]any{
			"id": fmt.Sprintf("r1-ev-%d", i), "type": lifeTypeUploadFile,
			"file_id": fmt.Sprintf("r1-fid-%d", i), "parent_id": "0",
			"file_name": fmt.Sprintf("r1-file-%04d.mkv", i), "pick_code": fmt.Sprintf("r1-pc-%d", i),
			"file_size": 1024, "file_category": 1, "update_time": ts,
		})
	}

	burstEvents := make([]map[string]any, 0, 1950)
	burstEvents = append(burstEvents, map[string]any{
		"id": "burst-del-ghost", "type": lifeTypeDeleteFile, "file_id": "fid-ghost-burst", "parent_id": "0",
		"file_name": "ghost-burst.mkv", "file_category": 1, "update_time": burstDeleteTS,
	})
	for i := 1; i < 1949; i++ {
		burstEvents = append(burstEvents, map[string]any{
			"id": fmt.Sprintf("burst-ev-%d", i), "type": lifeTypeUploadFile,
			"file_id": fmt.Sprintf("burst-fid-%d", i), "parent_id": "0",
			"file_name": fmt.Sprintf("burst-%04d.mkv", i), "pick_code": fmt.Sprintf("burst-pc-%d", i),
			"file_size": 2048, "file_category": 1, "update_time": burstUploadTS,
		})
	}
	burstEvents = append(burstEvents, map[string]any{
		"id": "burst-add-ghost", "type": lifeTypeUploadFile, "file_id": "fid-ghost-burst", "parent_id": "0",
		"file_name": "ghost-burst.mkv", "pick_code": "pc-ghost-burst",
		"file_size": 4096, "file_category": 1, "update_time": burstUploadTS,
	})

	var insertBurst atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/behavior/detail" {
			http.NotFound(w, r)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 64
		}
		src := baseEvents
		if insertBurst.Load() {
			src = make([]map[string]any, 0, len(burstEvents)+len(baseEvents))
			src = append(src, burstEvents...)
			src = append(src, baseEvents...)
		}
		if offset > len(src) {
			offset = len(src)
		}
		end := offset + limit
		if end > len(src) {
			end = len(src)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"count":     len(src),
				"next_page": end < len(src),
				"list":      src[offset:end],
			},
		})
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	_ = store.SetCursor(ctx, "u115", initialCursor)
	cli := NewClient(Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: srv.URL,
		APIQPS:        1000,
		DownURLQPS:    1000,
		Cookies:       []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"}},
		TreeStore:     store,
	})
	defer cli.Close()

	syncer := NewTreeSynchronizer(cli, nil)
	syncer.nowFunc = func() time.Time { return time.Unix(1010, 0) }

	// 第 1 轮：截断在 offset=1864，capturedMaxTS=1000
	res1, err := syncer.SyncIncremental(ctx)
	if err != nil || len(res1.Changes) != 0 {
		t.Fatalf("round 1 应截断暂存且 0 变更，err=%v changes=%d", err, len(res1.Changes))
	}

	// 插入顶部 1950 条突发新事件后执行第 2 轮续传
	insertBurst.Store(true)
	res2, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("round 2 失败: %v", err)
	}
	if res2.Cursor != round1MaxTS {
		t.Fatalf("round 2 游标应钳位在 %d，实际=%d", round1MaxTS, res2.Cursor)
	}
	// 不得提前回放 TS=1005 的半截突发事件
	if ghostNode, _ := store.GetByFileID(ctx, "u115", "fid-ghost-burst"); ghostNode != nil {
		t.Fatalf("round 2 续传不得提前落盘半截突发幽灵节点: %+v", ghostNode)
	}

	// 第 3~4 轮完整消费突发事件，且不得重复回放 cursor=1000 处已消费的 r1-fid-del
	res3, err := syncer.SyncIncremental(ctx)
	if err != nil || len(res3.Changes) != 0 {
		t.Fatalf("round 3 应截断暂存且 0 变更，err=%v changes=%d", err, len(res3.Changes))
	}
	res4, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("round 4 失败: %v", err)
	}
	for _, ch := range res4.Changes {
		if ch.Kind == TreeChangeDelete && ch.RemoteFileID == "r1-fid-del" {
			t.Fatalf("cursor=1000 已消费事件 r1-fid-del 不得在第 4 轮被重复回放")
		}
	}
	// 突发批次里先上传后删除的 fid-ghost-burst 最终不应残留在 store 中
	if ghostAfterR4, _ := store.GetByFileID(ctx, "u115", "fid-ghost-burst"); ghostAfterR4 != nil {
		t.Fatalf("第 4 轮完整正序回放突发批次后 fid-ghost-burst 不应残留缓存: %+v", ghostAfterR4)
	}
}

// TestBatch2A_R0207_PollOfflineStateFalseAndTransientEmptyListSafe 验证 H20-R02-07：
// 1. 远端显式 state=false 时返回错误，不误标在途任务 skipped；
// 2. 单次风控/瞬态空列表 tasks=[] 不把在途任务批量标 skipped；
// 3. 连续多次确认远端彻底清空且超宽限期后，仍能安全收敛防僵尸轮询。
func TestBatch2A_R0207_PollOfflineStateFalseAndTransientEmptyListSafe(t *testing.T) {
	ctx := context.Background()
	const activeHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var mode atomic.Int32 // 0=state:false, 1=empty list

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open/offline/get_task_list" {
			http.NotFound(w, r)
			return
		}
		if mode.Load() == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": false,
				"code":  0,
				"error": "风控拦截",
				"data":  map[string]any{"tasks": []any{}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"code":  0,
			"data":  map[string]any{"page_count": 0, "count": 0, "page_size": 30, "tasks": []any{}},
		})
	}))
	defer srv.Close()

	store := NewMemoryOfflineStore()
	_ = store.UpsertTask(ctx, OfflineTaskRecord{
		StorageSlug:   "u115",
		InfoHash:      activeHash,
		Name:          "Slow.Torrent.mkv",
		Status:        1,
		Percent:       45,
		TransferState: "pending",
		UpdatedAt:     time.Now().UTC().Add(-5 * time.Minute),
	})

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		APIQPS:         1000,
		OfflineStore:   store,
	})
	defer cli.Close()

	// 1. state=false 必须报错且保持 pending
	if _, err := cli.PollOfflineTasks(ctx); err == nil {
		t.Fatalf("远端返回 state=false 时 PollOfflineTasks 必须报错")
	}
	rec, _ := store.GetByInfoHash(ctx, "u115", activeHash)
	if rec == nil || rec.TransferState != "pending" {
		t.Fatalf("state=false 不得改写任务状态，实际=%+v", rec)
	}

	// 2. 单次与第二次空列表均不得误标 skipped
	mode.Store(1)
	for i := 1; i < offlineEmptyListConfirmThreshold; i++ {
		if _, err := cli.PollOfflineTasks(ctx); err != nil {
			t.Fatalf("第 %d 次空列表不应报错: %v", i, err)
		}
		rec, _ = store.GetByInfoHash(ctx, "u115", activeHash)
		if rec == nil || rec.TransferState != "pending" {
			t.Fatalf("第 %d 次瞬态空列表不得误标 skipped，实际=%+v", i, rec)
		}
	}

	// 3. 达到连续确认阈值后仍能安全收敛为 skipped
	if _, err := cli.PollOfflineTasks(ctx); err != nil {
		t.Fatalf("达到连续空列表阈值轮询失败: %v", err)
	}
	rec, _ = store.GetByInfoHash(ctx, "u115", activeHash)
	if rec == nil || rec.TransferState != "skipped" {
		t.Fatalf("连续 %d 次确认远端无任务后应收敛为 skipped，实际=%+v", offlineEmptyListConfirmThreshold, rec)
	}
}

// TestBatch2A_R0208_LifeEventMoveIntoThenDeleteDirRemovesOldStoreGhost 验证 H20-R02-08：
// 批内文件先移入目录 D，随后目录 D 在同批被删除时，必须同步清除 store 中停留在旧路径的 F 节点，不留幽灵缓存。
func TestBatch2A_R0208_LifeEventMoveIntoThenDeleteDirRemovesOldStoreGhost(t *testing.T) {
	ctx := context.Background()
	nowTS := time.Now().Add(-120 * time.Second).Unix()
	events := []map[string]any{
		{
			"id": "ev-del", "type": lifeTypeDeleteFile, "file_id": "D", "parent_id": "0",
			"file_name": "D", "file_category": 0, "update_time": nowTS + 10,
		},
		{
			"id": "ev-move", "type": lifeTypeMoveFile, "file_id": "F", "parent_id": "D",
			"file_name": "f.mkv", "pick_code": "pcF", "file_size": 100, "file_category": 1, "update_time": nowTS + 5,
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/behavior/detail" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data":  map[string]any{"count": len(events), "next_page": false, "list": events},
		})
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	slug := "u115"
	for _, n := range []CloudTreeNode{
		{StorageSlug: slug, RemoteFileID: "P", CloudPath: "/P/", IsDir: true},
		{StorageSlug: slug, RemoteFileID: "D", CloudPath: "/D/", IsDir: true},
		{StorageSlug: slug, RemoteFileID: "F", ParentCID: "P", CloudPath: "/P/f.mkv", PickCode: "pcF", FileSize: 100, IsDir: false},
	} {
		if err := store.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.SetCursor(ctx, slug, nowTS)

	cli := NewClient(Config{
		StorageSlug:   slug,
		WebAPIBaseURL: srv.URL,
		APIQPS:        1000,
		DownURLQPS:    1000,
		Cookies:       []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1"}},
		TreeStore:     store,
	})
	defer cli.Close()

	syncer := NewTreeSynchronizer(cli, nil)
	if _, err := syncer.SyncIncremental(ctx); err != nil {
		t.Fatalf("SyncIncremental 失败: %v", err)
	}
	if nD, _ := store.GetByFileID(ctx, slug, "D"); nD != nil {
		t.Fatalf("目录 D 应已删除，实际=%+v", nD)
	}
	if nF, _ := store.GetByFileID(ctx, slug, "F"); nF != nil {
		t.Fatalf("随目录 D 删除的批内移入文件 F 不得在 store 中残留幽灵节点，实际=%+v", nF)
	}
	if byPath, _ := store.GetByPath(ctx, slug, "/P/f.mkv"); byPath != nil {
		t.Fatalf("旧路径 /P/f.mkv 不得残留幽灵节点，实际=%+v", byPath)
	}
}

// TestBatch2A_R0210_LifeEventHealedParentPreservesParentCIDAndPickCode 验证 H20-R02-10：
// 单点自愈父目录节点必须正确回填 ParentCID 与 PickCode，确保按祖父目录 ListChildren 可正常查见。
func TestBatch2A_R0210_LifeEventHealedParentPreservesParentCIDAndPickCode(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Unix()
	eventTS := now - 100

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/behavior/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"count": 1, "next_page": false,
					"list": []map[string]any{
						{"id": "ev-parent-cid", "type": lifeTypeUploadFile, "file_id": "7002", "parent_id": "99", "file_name": "ep01.mkv", "pick_code": "pc7002", "file_size": 1000, "file_category": 1, "update_time": eventTS},
					},
				},
			})
		case "/open/folder/get_info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"file_id": "99", "file_name": "Season 01", "file_category": "0", "pick_code": "pcdir99",
					"paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "10", "file_name": "media"}},
				},
			})
		case "/open/ufile/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": []map[string]any{{"fid": "7002", "fn": "ep01.mkv", "fc": "1", "fs": 1000, "pc": "pc7002"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	_ = store.UpsertNode(ctx, CloudTreeNode{StorageSlug: "u115", RemoteFileID: "10", CloudPath: "/media/", IsDir: true})
	_ = store.SetCursor(ctx, "u115", now-600)

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		Cookies:        []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1"}},
		TreeStore:      store,
		APIQPS:         100,
	})
	defer cli.Close()

	syncer := NewTreeSynchronizer(cli, []WatchRoot{{CID: "10", CloudPath: "/media/"}})
	if _, err := syncer.SyncIncremental(ctx); err != nil {
		t.Fatalf("SyncIncremental 失败: %v", err)
	}

	node99, _ := store.GetByFileID(ctx, "u115", "99")
	if node99 == nil || node99.ParentCID != "10" || node99.PickCode != "pcdir99" || node99.CloudPath != "/media/Season 01/" {
		t.Fatalf("自愈父目录节点必须完整保留 ParentCID=10 与 PickCode=pcdir99，实际=%+v", node99)
	}
	children, err := store.ListChildren(ctx, "u115", "10")
	if err != nil || len(children) != 1 || children[0].RemoteFileID != "99" {
		t.Fatalf("祖父目录 10 ListChildren 必须能查见自愈子目录 99，实际 children=%+v err=%v", children, err)
	}
}

// TestBatch2A_R0211_PollOfflineTasksReachesPage6AndContinuesAcrossRounds 验证 H20-R02-11：
// PollOfflineTasks 显式传递 page_size 且可扫至第 6 页及更深页码（超单轮页数上限时通过跨轮游标续传），不永久饥饿。
func TestBatch2A_R0211_PollOfflineTasksReachesPage6AndContinuesAcrossRounds(t *testing.T) {
	ctx := context.Background()
	const targetPage6 = "cccccccccccccccccccccccccccccccccccccccc"
	const targetPage22 = "dddddddddddddddddddddddddddddddddddddddd"

	var mu sync.Mutex
	var gotPageSize string
	var requestedPages []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open/offline/get_task_list" {
			http.NotFound(w, r)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		mu.Lock()
		if gotPageSize == "" {
			gotPageSize = r.URL.Query().Get("page_size")
		}
		requestedPages = append(requestedPages, page)
		mu.Unlock()

		tasks := make([]map[string]any, 0, 30)
		if page == 6 {
			tasks = append(tasks, map[string]any{"info_hash": targetPage6, "name": "Page6.mkv", "status": 2, "percentDone": 100, "file_id": "888006"})
		}
		if page == 22 {
			tasks = append(tasks, map[string]any{"info_hash": targetPage22, "name": "Page22.mkv", "status": 2, "percentDone": 100, "file_id": "888022"})
		}
		for i := len(tasks); i < 30; i++ {
			tasks = append(tasks, map[string]any{"info_hash": fmt.Sprintf("%040x", page*1000+i), "name": "ext.mkv", "status": 1, "percentDone": 50})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":  0,
			"state": true,
			"data":  map[string]any{"page_count": 25, "count": 750, "page_size": 30, "tasks": tasks},
		})
	}))
	defer srv.Close()

	store := NewMemoryOfflineStore()
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		OfflineStore:   store,
		APIQPS:         1000,
	})
	defer cli.Close()

	_ = store.UpsertTask(ctx, OfflineTaskRecord{StorageSlug: "u115", InfoHash: targetPage6, Name: "Page6.mkv", Status: 0, TransferState: "pending", UpdatedAt: time.Now().UTC()})
	_ = store.UpsertTask(ctx, OfflineTaskRecord{StorageSlug: "u115", InfoHash: targetPage22, Name: "Page22.mkv", Status: 0, TransferState: "pending", UpdatedAt: time.Now().UTC()})

	// 第 1 轮：覆盖 1..20 页，命中第 6 页任务，记录跨轮续传游标 21
	ready1, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("第 1 轮轮询失败: %v", err)
	}
	if len(ready1) != 1 || ready1[0].InfoHash != targetPage6 || ready1[0].FileID != "888006" {
		t.Fatalf("第 1 轮应命中第 6 页任务，实际 ready1=%+v", ready1)
	}
	// 第 2 轮：从第 21 页续传，命中第 22 页任务
	ready2, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("第 2 轮轮询失败: %v", err)
	}
	if len(ready2) != 1 || ready2[0].InfoHash != targetPage22 || ready2[0].FileID != "888022" {
		t.Fatalf("第 2 轮跨轮续传应命中第 22 页任务，实际 ready2=%+v", ready2)
	}

	mu.Lock()
	ps := gotPageSize
	mu.Unlock()
	if ps != strconv.Itoa(offlinePollPageSize) {
		t.Fatalf("期望请求携带 page_size=%d，实际=%q", offlinePollPageSize, ps)
	}
}

// TestBatch2A_R0212_OpenAPIPollBrokenWatchRootDoesNotStarveHealthyRoots 验证 H20-R02-12：
// OpenAPI 降级巡检遇到坏 WatchRoot 时 Fail-Closed 跳过该根，不阻断后续健康 WatchRoot 巡检。
func TestBatch2A_R0212_OpenAPIPollBrokenWatchRootDoesNotStarveHealthyRoots(t *testing.T) {
	ctx := context.Background()
	var healthyListCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/folder/get_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		case "/open/ufile/files":
			if r.URL.Query().Get("cid") == "20" {
				healthyListCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": []map[string]any{{"fid": "3001", "fn": "healthy01.mkv", "fc": "1", "fs": 2048, "pc": "pc3001"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok"},
		TreeStore:      store,
		APIQPS:         100,
	})
	defer cli.Close()

	syncer := NewTreeSynchronizer(cli, []WatchRoot{
		{CID: "", CloudPath: "/deleted/"},
		{CID: "20", CloudPath: "/healthy/"},
	})
	res, err := syncer.SyncIncremental(ctx)
	if err != nil || res == nil || res.Mode != "openapi_poll" {
		t.Fatalf("存在健康监控根时 OpenAPI 巡检应成功返回，实际 res=%+v err=%v", res, err)
	}
	if healthyListCalls.Load() != 1 {
		t.Fatalf("期望健康根被巡检 1 次，实际=%d", healthyListCalls.Load())
	}
	node, _ := store.GetByFileID(ctx, "u115", "3001")
	if node == nil || node.CloudPath != "/healthy/healthy01.mkv" {
		t.Fatalf("健康根内新文件 3001 必须同步进缓存，实际=%+v", node)
	}

	// 若全部监控根均损坏，仍应 Fail-Closed 返回错误
	brokenOnly := NewTreeSynchronizer(cli, []WatchRoot{{CID: "", CloudPath: "/deleted/"}})
	if _, err := brokenOnly.SyncIncremental(ctx); err == nil {
		t.Fatalf("全部监控根均不可用时应返回错误")
	}
}

// TestBatch2A_R0216_SwitchAccountInvalidatesOfflineQuotaCache 验证 H20-R02-16：
// 切换账号后 invalidateCredentialDependentCaches 立即清空 offlineQuotaCache，新账号不受旧账号 Surplus=0 缓存阻断。
func TestBatch2A_R0216_SwitchAccountInvalidatesOfflineQuotaCache(t *testing.T) {
	ctx := context.Background()
	var addCallsForB atomic.Int32
	var quotaCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			quotaCalls.Add(1)
			if auth == "Bearer token-account-A" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 15, "surplus": 0}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 1500, "surplus": 1500}})
		case "/open/offline/add_task_urls":
			if auth == "Bearer token-account-B" {
				addCallsForB.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "token-account-A"},
		APIQPS:         1000,
	})
	defer cli.Close()

	if _, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:1111111111111111111111111111111111111111", "500", ""); err == nil {
		t.Fatalf("账号 A 配额耗尽应拒单")
	}

	cli.UpdateOpenAPI(OpenAPICredential{AccessToken: "token-account-B"})

	recB, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:2222222222222222222222222222222222222222", "500", "")
	if err != nil || recB == nil {
		t.Fatalf("切号至账号 B 后应重新查询配额并成功提交离线任务，实际 err=%v", err)
	}
	if quotaCalls.Load() != 2 || addCallsForB.Load() != 1 {
		t.Fatalf("期望账号 B 重新查配额并提交，实际 quotaCalls=%d addCallsForB=%d", quotaCalls.Load(), addCallsForB.Load())
	}
}
