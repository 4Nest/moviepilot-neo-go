package downloader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestIssue533_QBittorrentTagInventoryAndDelete(t *testing.T) {
	ctx := context.Background()

	var (
		mu          sync.Mutex
		serverTags  = []string{"zeta", "Alpha", "beta", "Alpha", "  ", "bad\x00tag"}
		tagsHits    int
		deletedForm []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/tags":
			tagsHits++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(serverTags)
		case "/api/v2/torrents/deleteTags":
			_ = r.ParseForm()
			raw := r.FormValue("tags")
			deletedForm = append(deletedForm, raw)
			toRemove := make(map[string]struct{})
			for _, part := range strings.Split(raw, ",") {
				toRemove[part] = struct{}{}
			}
			var remain []string
			for _, st := range serverTags {
				if _, hit := toRemove[st]; !hit {
					remain = append(remain, st)
				}
			}
			serverTags = remain
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mgr := NewMultiManager(srv.Client())
	mgr.SetLogger(logger)
	if _, err := mgr.Register(InstanceConfig{
		Name:    "qb-tags",
		Type:    TypeQBittorrent,
		BaseURL: srv.URL,
	}); err != nil {
		t.Fatalf("register qb failed: %v", err)
	}
	drv, err := mgr.Get("qb-tags")
	if err != nil {
		t.Fatalf("get qb failed: %v", err)
	}

	if !SupportsTagInventory(drv) {
		t.Fatal("expected SupportsTagInventory=true for qBittorrent (through loggedDownloader)")
	}

	// 1. 首次查询标签清册：去重、过滤空串与控制字符、按字典序排序
	tags, err := ListTags(ctx, drv)
	if err != nil {
		t.Fatalf("ListTags failed: %v", err)
	}
	wantInitial := []string{"Alpha", "beta", "zeta"}
	if !slices.Equal(tags, wantInitial) {
		t.Fatalf("unexpected tags: got %v, want %v", tags, wantInitial)
	}

	// 2. 删除标签参数严格校验：空列表、空元素、逗号注入、控制字符必须被拒绝
	for _, bad := range [][]string{
		nil,
		{},
		{""},
		{"   "},
		{"unused,keep"},
		{"bad\ntag"},
		{"bad\x00tag"},
	} {
		if err := DeleteTags(ctx, drv, bad); err == nil {
			t.Fatalf("expected DeleteTags(%v) to fail, got nil", bad)
		}
	}

	// 3. 合法删除并验证实时重查反映最新标签列表（不命中过期缓存）
	if err := DeleteTags(ctx, drv, []string{"zeta", "beta", "zeta"}); err != nil {
		t.Fatalf("DeleteTags failed: %v", err)
	}
	mu.Lock()
	gotForms := append([]string(nil), deletedForm...)
	mu.Unlock()
	if len(gotForms) != 1 || gotForms[0] != "zeta,beta" {
		t.Fatalf("unexpected deleteTags form payload: %v", gotForms)
	}

	tagsAfter, err := ListTags(ctx, drv)
	if err != nil {
		t.Fatalf("ListTags after delete failed: %v", err)
	}
	if !slices.Equal(tagsAfter, []string{"Alpha"}) {
		t.Fatalf("expected remaining tags [Alpha], got %v", tagsAfter)
	}
	mu.Lock()
	hits := tagsHits
	mu.Unlock()
	if hits != 2 {
		t.Fatalf("expected 2 live /api/v2/torrents/tags requests, got %d", hits)
	}
}

func TestIssue533_QBittorrentSyncChangesIsolationAndSanitization(t *testing.T) {
	ctx := context.Background()
	const (
		hashA = "1111111111111111111111111111111111111111"
		hashB = "2222222222222222222222222222222222222222"
		hashC = "3333333333333333333333333333333333333333"
		hashD = "4444444444444444444444444444444444444444"
	)

	var (
		mu        sync.Mutex
		step      int
		seenRids  []int64
		responses []map[string]any
	)

	responses = []map[string]any{
		// Step 0: rid=0 初始全量，故意夹带大量敏感字段验证绝不透出
		{
			"rid":         1,
			"full_update": true,
			"torrents": map[string]any{
				strings.ToUpper(hashA): map[string]any{
					"hash":      strings.ToUpper(hashA),
					"name":      "Movie.A",
					"save_path": "/secret/path/a",
					"tracker":   "https://tracker.example.invalid/announce?passkey=SECRET_PASSKEY_533",
				},
				hashB: map[string]any{
					"hash":      hashB,
					"name":      "Movie.B",
					"save_path": "/secret/path/b",
				},
			},
			"server_state": map[string]any{
				"free_space_on_disk": 1024000,
				"connection_status":  "connected",
			},
			"preferences": map[string]any{
				"web_ui_password": "TOP_SECRET_PASSWORD",
			},
		},
		// Step 1: 删种 hashA，更新 hashC
		{
			"rid":              2,
			"torrents_removed": []string{strings.ToUpper(hashA)},
			"torrents": map[string]any{
				hashC: map[string]any{"hash": hashC, "name": "Movie.C"},
			},
		},
		// Step 2: 由宿主 ListTorrents 消费的删种 hashB（验证插件游标绝不丢失宿主消费过的删种）
		{
			"rid":              3,
			"torrents_removed": []string{hashB},
		},
		// Step 3: 无变更空 delta（不污染 changelog）
		{
			"rid": 4,
		},
		// Step 4: 删种 hashC，新增 hashD
		{
			"rid":              5,
			"torrents_removed": []string{hashC},
			"torrents": map[string]any{
				hashD: map[string]any{"hash": hashD, "name": "Movie.D"},
			},
		},
		// Step 5: 无变更
		{
			"rid": 6,
		},
		// Step 6: qB 重启触发 full_update=true
		{
			"rid":         1,
			"full_update": true,
			"torrents": map[string]any{
				hashD: map[string]any{"hash": hashD, "name": "Movie.D"},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/sync/maindata":
			rid, _ := strconv.ParseInt(r.URL.Query().Get("rid"), 10, 64)
			mu.Lock()
			seenRids = append(seenRids, rid)
			idx := step
			if idx >= len(responses) {
				idx = len(responses) - 1
			} else {
				step++
			}
			payload := responses[idx]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr := NewMultiManager(srv.Client())
	if _, err := mgr.Register(InstanceConfig{
		Name:    "qb-sync",
		Type:    TypeQBittorrent,
		BaseURL: srv.URL,
	}); err != nil {
		t.Fatalf("register qb failed: %v", err)
	}
	drv, err := mgr.Get("qb-sync")
	if err != nil {
		t.Fatalf("get qb failed: %v", err)
	}

	if !SupportsIncrementalChangeSync(drv) {
		t.Fatal("expected SupportsIncrementalChangeSync=true for qBittorrent")
	}

	// 负数 cursor 必须拒绝
	if _, err := SyncChanges(ctx, drv, -1, 100); err == nil {
		t.Fatal("expected negative cursor error, got nil")
	}

	// Step 0: 插件 A 以 cursor=0 建立基线
	resA0, err := SyncChanges(ctx, drv, 0, 100)
	if err != nil {
		t.Fatalf("SyncChanges A0 failed: %v", err)
	}
	if !resA0.FullUpdate || resA0.NextCursor <= 0 {
		t.Fatalf("expected initial full_update=true and next_cursor>0, got %+v", resA0)
	}
	if !slices.Equal(resA0.UpdatedHashes, []string{hashA, hashB}) || len(resA0.RemovedHashes) != 0 {
		t.Fatalf("unexpected initial hashes: %+v", resA0)
	}
	cursorA := resA0.NextCursor
	cursorB := resA0.NextCursor // 模拟插件 B 也在同一基线游标

	// Step 1: 插件 A 增量拉取，捕获 hashA 删除与 hashC 更新
	resA1, err := SyncChanges(ctx, drv, cursorA, 100)
	if err != nil {
		t.Fatalf("SyncChanges A1 failed: %v", err)
	}
	if resA1.FullUpdate || resA1.NextCursor <= cursorA {
		t.Fatalf("expected incremental update for A1, got %+v", resA1)
	}
	if !slices.Equal(resA1.RemovedHashes, []string{hashA}) || !slices.Equal(resA1.UpdatedHashes, []string{hashC}) {
		t.Fatalf("unexpected A1 delta: %+v", resA1)
	}
	cursorA = resA1.NextCursor

	// Step 2: 宿主 ListTorrents 消费了包含 hashB 删除的 sync/maindata
	torrents, err := drv.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("host ListTorrents failed: %v", err)
	}
	if len(torrents) != 1 || torrents[0].Hash != hashC {
		t.Fatalf("expected host ListTorrents to remain consistent with hashC, got %+v", torrents)
	}

	// Step 3: 插件 B 仍持旧游标 cursorB 拉取，即使本次 qB 返回空 delta，也能完整收到 hashA 和 hashB 两次删种（隔离 + 不丢宿主消费的事件）
	resB1, err := SyncChanges(ctx, drv, cursorB, 100)
	if err != nil {
		t.Fatalf("SyncChanges B1 failed: %v", err)
	}
	if resB1.FullUpdate {
		t.Fatalf("expected incremental update for B1, got full_update=true: %+v", resB1)
	}
	if !slices.Equal(resB1.RemovedHashes, []string{hashA, hashB}) || !slices.Equal(resB1.UpdatedHashes, []string{hashC}) {
		t.Fatalf("unexpected B1 delta: %+v", resB1)
	}
	cursorB = resB1.NextCursor

	// Step 4: 插件 A 拉取，应同时拿到宿主消费的 hashB 与本次新删的 hashC，且按 limit=1 触发 Truncated=true
	resA2, err := SyncChanges(ctx, drv, cursorA, 1)
	if err != nil {
		t.Fatalf("SyncChanges A2 failed: %v", err)
	}
	if resA2.FullUpdate || !resA2.Truncated {
		t.Fatalf("expected incremental truncated update for A2, got %+v", resA2)
	}
	if len(resA2.RemovedHashes) != 1 || resA2.RemovedHashes[0] != hashB {
		t.Fatalf("expected truncated removed_hashes=[%s], got %v", hashB, resA2.RemovedHashes)
	}
	cursorA = resA2.NextCursor

	// Step 5: 插件 C 新加入传 cursor=0（不应破坏宿主 rid，只对插件 C 返回 full_update=true）
	resC0, err := SyncChanges(ctx, drv, 0, 100)
	if err != nil {
		t.Fatalf("SyncChanges C0 failed: %v", err)
	}
	if !resC0.FullUpdate || resC0.NextCursor != cursorA {
		t.Fatalf("expected C0 full_update=true at current cursor %d, got %+v", cursorA, resC0)
	}

	// Step 6: qB 重启返回 full_update=true，插件 B 下次拉取感知基线重置
	resB2, err := SyncChanges(ctx, drv, cursorB, 100)
	if err != nil {
		t.Fatalf("SyncChanges B2 failed: %v", err)
	}
	if !resB2.FullUpdate || resB2.NextCursor <= cursorB {
		t.Fatalf("expected full_update=true after qB reset, got %+v", resB2)
	}
	if !slices.Equal(resB2.UpdatedHashes, []string{hashD}) {
		t.Fatalf("expected updated_hashes=[%s], got %v", hashD, resB2.UpdatedHashes)
	}

	// 验证传给 qB 的 rid 序列单调推进，绝不被插件 cursor=0 重置打断
	mu.Lock()
	rids := append([]int64(nil), seenRids...)
	mu.Unlock()
	wantRids := []int64{0, 1, 2, 3, 4, 5, 6}
	if !slices.Equal(rids, wantRids) {
		t.Fatalf("expected monotonic qB rid sequence %v, got %v", wantRids, rids)
	}
}

func TestIssue533_NonQBittorrentUnsupported(t *testing.T) {
	ctx := context.Background()

	trSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"success","arguments":{}}`))
	}))
	defer trSrv.Close()

	rtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer rtSrv.Close()

	mgr := NewMultiManager(trSrv.Client())
	if _, err := mgr.Register(InstanceConfig{Name: "tr-1", Type: TypeTransmission, BaseURL: trSrv.URL}); err != nil {
		t.Fatalf("register tr failed: %v", err)
	}
	if _, err := mgr.Register(InstanceConfig{Name: "rt-1", Type: TypeRTorrent, BaseURL: rtSrv.URL}); err != nil {
		t.Fatalf("register rt failed: %v", err)
	}

	for _, name := range []string{"tr-1", "rt-1"} {
		drv, err := mgr.Get(name)
		if err != nil {
			t.Fatalf("get %s failed: %v", name, err)
		}
		if SupportsTagInventory(drv) {
			t.Fatalf("%s must not support TagInventory", name)
		}
		if SupportsIncrementalChangeSync(drv) {
			t.Fatalf("%s must not support IncrementalChangeSync", name)
		}
		if _, err := ListTags(ctx, drv); !errors.Is(err, ErrActionUnsupported) {
			t.Fatalf("%s ListTags expected ErrActionUnsupported, got %v", name, err)
		}
		if err := DeleteTags(ctx, drv, []string{"unused"}); !errors.Is(err, ErrActionUnsupported) {
			t.Fatalf("%s DeleteTags expected ErrActionUnsupported, got %v", name, err)
		}
		if _, err := SyncChanges(ctx, drv, 0, 100); !errors.Is(err, ErrActionUnsupported) {
			t.Fatalf("%s SyncChanges expected ErrActionUnsupported, got %v", name, err)
		}
	}
}

func TestIssue533_QBittorrentSyncChangesChangelogEvictionTriggersFullUpdate(t *testing.T) {
	ctx := context.Background()
	var (
		mu  sync.Mutex
		rid int64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		rid++
		w.Header().Set("Content-Type", "application/json")
		if rid == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rid":         rid,
				"full_update": true,
				"torrents":    map[string]any{},
			})
			return
		}
		h := fmt.Sprintf("%040x", rid)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rid":              rid,
			"torrents_removed": []string{h},
		})
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-evict", Type: TypeQBittorrent, BaseURL: srv.URL}, srv.Client())
	if err != nil {
		t.Fatalf("new qb failed: %v", err)
	}

	initRes, err := qb.SyncChanges(ctx, 0, 100)
	if err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	staleCursor := initRes.NextCursor
	cur := staleCursor

	// 推进超过 maxQBSyncChangelogEntries 批次，确保最早记录被有界队列淘汰
	for i := 0; i < maxQBSyncChangelogEntries+5; i++ {
		res, err := qb.SyncChanges(ctx, cur, 100)
		if err != nil {
			t.Fatalf("step %d failed: %v", i, err)
		}
		if res.FullUpdate {
			t.Fatalf("step %d expected incremental, got full_update=true", i)
		}
		cur = res.NextCursor
	}

	// 持有过期游标的慢消费者应安全回落为 full_update=true
	evictedRes, err := qb.SyncChanges(ctx, staleCursor, 100)
	if err != nil {
		t.Fatalf("stale cursor sync failed: %v", err)
	}
	if !evictedRes.FullUpdate || evictedRes.NextCursor <= cur {
		t.Fatalf("expected full_update=true with advanced cursor for evicted cursor, got %+v", evictedRes)
	}
}
