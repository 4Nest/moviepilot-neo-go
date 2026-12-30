package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setQBTestLimits(t *testing.T, maxRespBytes int64, pageSize int64) {
	t.Helper()
	origMax := qbMaxResponseBytes.Swap(maxRespBytes)
	origPage := qbTorrentsPageSize.Swap(pageSize)
	t.Cleanup(func() {
		qbMaxResponseBytes.Store(origMax)
		qbTorrentsPageSize.Store(origPage)
	})
}

func makeQBHash(i int) string {
	return fmt.Sprintf("%040x", i)
}

func TestIssue520_QBResponseSizeBoundaryAndErrorClassification(t *testing.T) {
	ctx := context.Background()

	// 构造恰好固定大小的合法单条种子 JSON，精确测试 == limit 与 == limit+1 临界点
	buildPayloadOfExactSize := func(target int) []byte {
		base := `[{"hash":"0000000000000000000000000000000000000001","name":"`
		tail := `","size":1024,"progress":0.5,"state":"downloading","tags":"MP"}]`
		padLen := target - len(base) - len(tail)
		if padLen < 1 {
			t.Fatalf("target %d too small", target)
		}
		return []byte(base + strings.Repeat("a", padLen) + tail)
	}

	const testLimit int64 = 4096
	setQBTestLimits(t, testLimit, 50)

	var mode atomic.Int32 // 0=exact limit, 1=limit+1, 2=invalid json
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			switch mode.Load() {
			case 0:
				_, _ = w.Write(buildPayloadOfExactSize(int(testLimit)))
			case 1:
				// 模拟不支持 limit 的服务端返回超过上限 1 字节的合法 JSON
				_, _ = w.Write(buildPayloadOfExactSize(int(testLimit) + 1))
			case 2:
				_, _ = w.Write([]byte(`[{"hash":"bad-json"`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-boundary", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	// 1. 恰好等于上限（limit 字节）：必须完整成功
	mode.Store(0)
	items, err := qb.ListTorrents(ctx, ListFilter{})
	if err != nil {
		t.Fatalf("响应恰好等于上限时应成功，实际错误: %v", err)
	}
	if len(items) != 1 || items[0].Hash != makeQBHash(1) {
		t.Fatalf("期望返回 1 条种子，实际=%+v", items)
	}

	// 2. 超过上限 1 字节（limit+1）且服务端忽略 limit：必须显式返回 ErrResponseTooLarge（不能伪装为 JSON 解析错误）
	mode.Store(1)
	_, err = qb.ListTorrents(ctx, ListFilter{})
	if err == nil {
		t.Fatal("响应超限时必须返回错误")
	}
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("期望错误包含 ErrResponseTooLarge，实际=%v", err)
	}
	if errors.Is(err, ErrResponseDecode) {
		t.Fatalf("超限错误不应误判为 ErrResponseDecode: %v", err)
	}
	if code, _ := classifyDriverError(err); code != "response_too_large" {
		t.Fatalf("期望 classifyDriverError=response_too_large，实际=%q", code)
	}

	// 3. 未超限但 JSON 损坏：必须显式返回 ErrResponseDecode
	mode.Store(2)
	_, err = qb.ListTorrents(ctx, ListFilter{})
	if err == nil {
		t.Fatal("非法 JSON 时必须返回错误")
	}
	if !errors.Is(err, ErrResponseDecode) {
		t.Fatalf("期望错误包含 ErrResponseDecode，实际=%v", err)
	}
	if errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("解析错误不应误判为 ErrResponseTooLarge: %v", err)
	}
	if code, _ := classifyDriverError(err); code != "decode_failed" {
		t.Fatalf("期望 classifyDriverError=decode_failed，实际=%q", code)
	}
}

func TestIssue520_QBBoundedPaginationDriftDedupAndAdaptiveShrink(t *testing.T) {
	ctx := context.Background()

	t.Run("翻页间删增与状态变化不漏条且按hash去重保留最新状态", func(t *testing.T) {
		setQBTestLimits(t, 1<<20, 4) // pageSize=4, overlap=1, step=3

		var mu sync.Mutex
		rows := make([]map[string]any, 0, 10)
		for i := 1; i <= 10; i++ {
			rows = append(rows, map[string]any{
				"hash":     makeQBHash(i),
				"name":     fmt.Sprintf("Torrent-%02d", i),
				"size":     1024,
				"progress": 0.5,
				"state":    "downloading",
				"tags":     "MP",
			})
		}

		var pageCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/tags":
				_ = json.NewEncoder(w).Encode([]string{"MP", "已整理"})
			case "/api/v2/torrents/info":
				call := pageCalls.Add(1)
				offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

				mu.Lock()
				// 第 2 页请求前模拟并发变化：
				// 1) 删除已读过的 hash(2) 导致后续元素整体前移 1 位（靠 overlap=1 防止漏掉 hash(5)）；
				// 2) 末尾追加新种子 hash(11)
				if call == 2 {
					filtered := make([]map[string]any, 0, len(rows))
					for _, row := range rows {
						if row["hash"] == makeQBHash(2) {
							continue
						}
						filtered = append(filtered, row)
					}
					filtered = append(filtered, map[string]any{
						"hash":     makeQBHash(11),
						"name":     "Torrent-11-New",
						"size":     2048,
						"progress": 0.1,
						"state":    "downloading",
						"tags":     "MP",
					})
					sort.Slice(filtered, func(i, j int) bool {
						return filtered[i]["hash"].(string) < filtered[j]["hash"].(string)
					})
					rows = filtered
				}
				// 第 3 页请求前更新重叠边界 hash(8) 状态（downloading -> uploading），验证去重并覆盖为最新状态
				if call == 3 {
					for _, row := range rows {
						if row["hash"] == makeQBHash(8) {
							row["state"] = "uploading"
							row["progress"] = 1.0
						}
					}
				}
				snapshot := append([]map[string]any(nil), rows...)
				mu.Unlock()

				if offset >= len(snapshot) {
					_ = json.NewEncoder(w).Encode([]map[string]any{})
					return
				}
				end := len(snapshot)
				if limit > 0 && offset+limit < end {
					end = offset + limit
				}
				_ = json.NewEncoder(w).Encode(snapshot[offset:end])
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-drift", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		items, err := qb.ListTorrents(ctx, ListFilter{Tags: []string{"MP"}})
		if err != nil {
			t.Fatalf("分页拉取失败: %v", err)
		}
		if pageCalls.Load() < 3 {
			t.Fatalf("期望触发多页拉取，实际页数=%d", pageCalls.Load())
		}

		byHash := make(map[string]TorrentItem, len(items))
		for _, it := range items {
			if _, dup := byHash[it.Hash]; dup {
				t.Fatalf("发现重复 hash=%s", it.Hash)
			}
			byHash[it.Hash] = it
		}
		// 原本 1..10 + 新增 11，hash(2) 在第 1 页已被读入，重点确保前移的 hash(5) 及后续 6..11 均未丢失
		for _, expect := range []int{1, 3, 4, 5, 6, 7, 8, 9, 10, 11} {
			if _, ok := byHash[makeQBHash(expect)]; !ok {
				t.Fatalf("翻页间删增后漏掉 hash(%d)，实际结果数=%d", expect, len(byHash))
			}
		}
		if h8 := byHash[makeQBHash(8)]; h8.State != "seeding" || !h8.IsCompleted {
			t.Fatalf("重叠边界 hash(8) 应更新为最新状态 seeding，实际=%+v", h8)
		}
	})

	t.Run("单页超限时自动试探并自适应缩页无损拉回全部任务", func(t *testing.T) {
		// 单条约 ~350B，默认 pageSize=20 单页 ~7KB > limit(1500B)，自动缩页后每页 1~2 条完整拉回 12 条
		setQBTestLimits(t, 1500, 20)

		all := make([]map[string]any, 0, 12)
		for i := 1; i <= 12; i++ {
			all = append(all, map[string]any{
				"hash":     makeQBHash(i),
				"name":     fmt.Sprintf("LargeName-%02d-%s", i, strings.Repeat("X", 220)),
				"size":     4096,
				"progress": 0.5,
				"state":    "downloading",
				"tags":     "MP",
			})
		}

		var sawShrink atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v2/torrents/info" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit > 0 && limit < 20 {
				sawShrink.Store(true)
			}
			if offset >= len(all) {
				_ = json.NewEncoder(w).Encode([]map[string]any{})
				return
			}
			end := len(all)
			if limit > 0 && offset+limit < end {
				end = offset + limit
			}
			_ = json.NewEncoder(w).Encode(all[offset:end])
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-shrink", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		items, err := qb.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("自适应缩页拉取应成功，实际错误=%v", err)
		}
		if !sawShrink.Load() {
			t.Fatalf("期望触发页大小自适应收缩")
		}
		if len(items) != 12 {
			t.Fatalf("期望无损拉回 12 条种子，实际=%d", len(items))
		}
	})

	t.Run("服务端忽略offset时不死循环", func(t *testing.T) {
		setQBTestLimits(t, 1<<20, 3)

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v2/torrents/info" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			calls.Add(1)
			// 忽略 offset，总是返回相同 3 条
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"hash": makeQBHash(1), "name": "A", "progress": 0.5, "state": "downloading"},
				{"hash": makeQBHash(2), "name": "B", "progress": 0.5, "state": "downloading"},
				{"hash": makeQBHash(3), "name": "C", "progress": 0.5, "state": "downloading"},
			})
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-no-offset", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		items, err := qb.ListTorrents(ctx, ListFilter{})
		if err != nil {
			t.Fatalf("ListTorrents 失败: %v", err)
		}
		if len(items) != 3 {
			t.Fatalf("期望去重返回 3 条，实际=%d", len(items))
		}
		if calls.Load() > 3 {
			t.Fatalf("忽略 offset 时应迅速终止防死循环，实际请求=%d 次", calls.Load())
		}
	})
}

func TestIssue520_QBMaindataIncrementalSyncFallbackAndIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("maindata增量同步保留未变保种任务且仅拉取差量并支持删除与状态更新", func(t *testing.T) {
		setQBTestLimits(t, 4<<20, 50)

		var (
			mu            sync.Mutex
			seenRids      []string
			infoHits      atomic.Int32
			maindataBytes atomic.Int64
		)
		const seedCount = 200
		fullTorrents := make(map[string]any, seedCount+2)
		for i := 1; i <= seedCount; i++ {
			h := makeQBHash(i)
			fullTorrents[h] = map[string]any{
				"name":     fmt.Sprintf("Seed-%04d", i),
				"size":     10 << 20,
				"progress": 1.0,
				"state":    "stalledUP",
				"tags":     "MP, 已整理",
			}
		}
		activeHash := makeQBHash(9001)
		removeHash := makeQBHash(9002)
		fullTorrents[activeHash] = map[string]any{
			"name":     "Active.Show.S01E01",
			"size":     2 << 20,
			"progress": 0.25,
			"state":    "downloading",
			"tags":     "MP",
			"dlspeed":  1024,
		}
		fullTorrents[removeHash] = map[string]any{
			"name":     "ToBeRemoved.mkv",
			"size":     1 << 20,
			"progress": 0.1,
			"state":    "pausedDL",
			"tags":     "MP",
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/sync/maindata":
				rid := r.URL.Query().Get("rid")
				mu.Lock()
				seenRids = append(seenRids, rid)
				mu.Unlock()
				var payload []byte
				switch rid {
				case "0":
					payload, _ = json.Marshal(map[string]any{
						"rid":          10,
						"full_update":  true,
						"torrents":     fullTorrents,
						"server_state": map[string]any{"free_space_on_disk": int64(500_000_000)},
					})
				case "10":
					// 增量 patch：仅更新 activeHash 的 progress/dlspeed（省略未变字段 name/tags/state）并删除 removeHash
					payload, _ = json.Marshal(map[string]any{
						"rid": 11,
						"torrents": map[string]any{
							activeHash: map[string]any{
								"progress": 0.80,
								"dlspeed":  4096,
							},
						},
						"torrents_removed": []string{removeHash},
					})
				default:
					payload, _ = json.Marshal(map[string]any{"rid": 12})
				}
				maindataBytes.Add(int64(len(payload)))
				_, _ = w.Write(payload)
			case "/api/v2/torrents/info":
				infoHits.Add(1)
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-sync", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		// 第 1 轮：全量建立基线
		items1, err := qb.ListTorrents(ctx, ListFilter{Tags: []string{"MP"}})
		if err != nil {
			t.Fatalf("第 1 轮增量同步失败: %v", err)
		}
		if len(items1) != seedCount+2 {
			t.Fatalf("第 1 轮期望 %d 条，实际=%d", seedCount+2, len(items1))
		}
		firstRoundBytes := maindataBytes.Load()

		// 第 2 轮：增量同步仅拉取几百字节，保留未变字段且删除 removeHash
		items2, err := qb.ListTorrents(ctx, ListFilter{Tags: []string{"MP"}})
		if err != nil {
			t.Fatalf("第 2 轮增量同步失败: %v", err)
		}
		deltaBytes := maindataBytes.Load() - firstRoundBytes
		if deltaBytes >= firstRoundBytes/5 {
			t.Fatalf("增量同步流量应远低于全量: first=%d delta=%d", firstRoundBytes, deltaBytes)
		}
		if len(items2) != seedCount+1 {
			t.Fatalf("第 2 轮删除 1 条后期望 %d 条，实际=%d", seedCount+1, len(items2))
		}
		var foundActive *TorrentItem
		for i := range items2 {
			if items2[i].Hash == removeHash {
				t.Fatalf("removeHash 应已从增量缓存删除")
			}
			if items2[i].Hash == activeHash {
				cp := items2[i]
				foundActive = &cp
			}
		}
		if foundActive == nil || foundActive.Name != "Active.Show.S01E01" || foundActive.Progress != 80 || foundActive.DownloadSpeed != 4096 || foundActive.State != "downloading" {
			t.Fatalf("增量部分字段 patch 后应保留 name/state 并更新 progress/dlspeed，实际=%+v", foundActive)
		}
		if infoHits.Load() != 0 {
			t.Fatalf("增量同步生效时不应再回退 /torrents/info，实际 hits=%d", infoHits.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenRids) != 2 || seenRids[0] != "0" || seenRids[1] != "10" {
			t.Fatalf("期望 rid 序列 [0 10]，实际=%v", seenRids)
		}
	})

	t.Run("maindata首次超限时自动熔断并回退有界分页无损拉取且多实例并发隔离", func(t *testing.T) {
		// 上限 6 KiB：总量 40 条约 ~10 KiB 会令 maindata?rid=0 超限，回退到 limit=10 有界分页无损拉回
		setQBTestLimits(t, 6*1024, 10)

		newBigServer := func(prefix string, total int) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
			var maindataHits atomic.Int32
			var infoHits atomic.Int32
			all := make([]map[string]any, 0, total)
			fullMap := make(map[string]any, total)
			for i := 1; i <= total; i++ {
				h := makeQBHash(i)
				row := map[string]any{
					"hash":     h,
					"name":     fmt.Sprintf("%s-%03d-%s", prefix, i, strings.Repeat("Z", 120)),
					"size":     1024,
					"progress": 1.0,
					"state":    "stalledUP",
					"tags":     "MP, 已整理",
				}
				if i == 1 {
					row["progress"] = 0.4
					row["state"] = "downloading"
					row["tags"] = "MP"
				}
				all = append(all, row)
				fullMap[h] = row
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/transfer/info":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"dl_info_speed":     1024,
						"up_info_speed":     2048,
						"connection_status": "connected",
					})
				case "/api/v2/sync/maindata":
					maindataHits.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"rid":         1,
						"full_update": true,
						"torrents":    fullMap,
					})
				case "/api/v2/torrents/tags":
					_ = json.NewEncoder(w).Encode([]string{"MP", "已整理"})
				case "/api/v2/torrents/info":
					infoHits.Add(1)
					offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
					limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
					if offset >= len(all) {
						_ = json.NewEncoder(w).Encode([]map[string]any{})
						return
					}
					end := len(all)
					if limit > 0 && offset+limit < end {
						end = offset + limit
					}
					_ = json.NewEncoder(w).Encode(all[offset:end])
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			return srv, &maindataHits, &infoHits
		}

		srvA, mdA, infoA := newBigServer("InstA", 40)
		defer srvA.Close()
		srvB, mdB, _ := newBigServer("InstB", 35)
		defer srvB.Close()

		qbA, err := NewQBittorrentClient(InstanceConfig{Name: "qb-A", Type: TypeQBittorrent, Host: srvA.URL}, srvA.Client())
		if err != nil {
			t.Fatal(err)
		}
		qbB, err := NewQBittorrentClient(InstanceConfig{Name: "qb-B", Type: TypeQBittorrent, Host: srvB.URL}, srvB.Client())
		if err != nil {
			t.Fatal(err)
		}

		// 并发查询两个实例，验证实例完全隔离且超限回退有界分页不丢任务
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for g := 0; g < 4; g++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				items, lerr := qbA.ListTorrents(ctx, ListFilter{Tags: []string{"MP"}})
				if lerr != nil {
					errCh <- fmt.Errorf("qbA 失败: %w", lerr)
					return
				}
				if len(items) != 40 {
					errCh <- fmt.Errorf("qbA 期望 40 条，实际=%d", len(items))
					return
				}
				for _, it := range items {
					if !strings.HasPrefix(it.Name, "InstA-") {
						errCh <- fmt.Errorf("qbA 混入他实例数据: %s", it.Name)
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				items, lerr := qbB.ListTorrents(ctx, ListFilter{Tags: []string{"MP"}})
				if lerr != nil {
					errCh <- fmt.Errorf("qbB 失败: %w", lerr)
					return
				}
				if len(items) != 35 {
					errCh <- fmt.Errorf("qbB 期望 35 条，实际=%d", len(items))
					return
				}
				for _, it := range items {
					if !strings.HasPrefix(it.Name, "InstB-") {
						errCh <- fmt.Errorf("qbB 混入他实例数据: %s", it.Name)
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		// 再次轮询 qbA：因 maindata 已处于超限冷却期，不再反复触发 16 MiB 超限请求
		mdBefore := mdA.Load()
		items, err := qbA.ListTorrents(ctx, ListFilter{Tags: []string{"MP"}})
		if err != nil || len(items) != 40 {
			t.Fatalf("冷却期内回退分页失败: len=%d err=%v", len(items), err)
		}
		if mdA.Load() != mdBefore {
			t.Fatalf("maindata 超限退避期间不应重复请求 maindata: before=%d after=%d", mdBefore, mdA.Load())
		}
		if infoA.Load() == 0 || mdB.Load() == 0 {
			t.Fatalf("期望回退分页与 maindata 探测均已执行: infoA=%d mdB=%d", infoA.Load(), mdB.Load())
		}

		// 退避期内调用 GetTransferStats（fetchFreeSpace）也不得反复请求必然超限的 /api/v2/sync/maindata
		statsNoCache, err := qbA.GetTransferStats(ctx)
		if err != nil {
			t.Fatalf("退避期内 GetTransferStats 失败: %v", err)
		}
		if statsNoCache.HasFreeSpace || statsNoCache.DownloadSpeed != 1024 {
			t.Fatalf("无磁盘空间缓存时应返回 HasFreeSpace=false 并保留传输速率，实际=%+v", statsNoCache)
		}
		if mdA.Load() != mdBefore {
			t.Fatalf("退避期内 fetchFreeSpace 不应请求 /api/v2/sync/maindata: before=%d after=%d", mdBefore, mdA.Load())
		}

		// 若此前存在已知磁盘空间缓存且已过 30s TTL，在退避期内应沿用旧缓存且仍不请求 maindata
		qbA.stateMu.Lock()
		qbA.freeSpaceKnown = true
		qbA.freeSpaceCached = 888_000_000
		qbA.freeSpaceCachedAt = qbA.maindataTooLargeUntil.Add(-time.Hour)
		qbA.stateMu.Unlock()

		statsWithCache, err := qbA.GetTransferStats(ctx)
		if err != nil {
			t.Fatalf("退避期内带旧缓存 GetTransferStats 失败: %v", err)
		}
		if !statsWithCache.HasFreeSpace || statsWithCache.FreeSpace != 888_000_000 {
			t.Fatalf("退避期内应沿用已知 freeSpace 缓存，实际=%+v", statsWithCache)
		}
		if mdA.Load() != mdBefore {
			t.Fatalf("退避期内带过期缓存的 fetchFreeSpace 仍不应请求 maindata: before=%d after=%d", mdBefore, mdA.Load())
		}
	})
}

func TestIssue589_QBMaindataDeterministicOrderMatchesPagedFallback(t *testing.T) {
	ctx := context.Background()
	setQBTestLimits(t, 4<<20, 7) // pageSize=7 触发多页拉取，验证与分页路径顺序一致

	const total = 24
	fullTorrents := make(map[string]any, total)
	pagedRows := make([]map[string]any, 0, total)
	expectedHashes := make([]string, 0, total)
	for i := 1; i <= total; i++ {
		h := makeQBHash(i)
		expectedHashes = append(expectedHashes, h)
		row := map[string]any{
			"hash":     h,
			"name":     fmt.Sprintf("Item-%02d", i),
			"size":     int64(1024 * i),
			"progress": 0.5,
			"state":    "downloading",
			"tags":     "MP",
			"added_on": int64(1700000000 + i),
		}
		fullTorrents[h] = row
		pagedRows = append(pagedRows, row)
	}
	sort.Strings(expectedHashes)
	sort.Slice(pagedRows, func(i, j int) bool {
		return pagedRows[i]["hash"].(string) < pagedRows[j]["hash"].(string)
	})

	var ridCounter atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/maindata":
			rid := r.URL.Query().Get("rid")
			nextRid := ridCounter.Add(1)
			if rid == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         nextRid,
					"full_update": true,
					"torrents":    fullTorrents,
				})
				return
			}
			// 增量轮询：微调单条进度，触发次轮增量路径
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rid": nextRid,
				"torrents": map[string]any{
					makeQBHash(5): map[string]any{"progress": 0.6},
				},
			})
		case "/api/v2/torrents/info":
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if offset >= len(pagedRows) {
				_ = json.NewEncoder(w).Encode([]map[string]any{})
				return
			}
			end := len(pagedRows)
			if limit > 0 && offset+limit < end {
				end = offset + limit
			}
			_ = json.NewEncoder(w).Encode(pagedRows[offset:end])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-sort", Type: TypeQBittorrent, Host: srv.URL}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	extractHashes := func(rows []qbRawTorrent) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, NormalizeHash(r.Hash))
		}
		return out
	}

	// 连续多次调用 tryFetchRawTorrentsViaMaindata（覆盖首轮全量 + 多轮增量），每次输出顺序必须完全一致且严格按 hash 升序
	var baseline []string
	for round := 0; round < 20; round++ {
		rows, ok := qb.tryFetchRawTorrentsViaMaindata(ctx)
		if !ok {
			t.Fatalf("第 %d 轮 tryFetchRawTorrentsViaMaindata 意外返回 false", round)
		}
		got := extractHashes(rows)
		if len(got) != total {
			t.Fatalf("第 %d 轮期望 %d 条，实际=%d", round, total, len(got))
		}
		if round == 0 {
			baseline = got
			if !sameStringSlice(baseline, expectedHashes) {
				t.Fatalf("首轮顺序未按规范化 hash 升序排列:\nwant=%v\ngot=%v", expectedHashes, baseline)
			}
		} else if !sameStringSlice(got, baseline) {
			t.Fatalf("第 %d 轮顺序发生漂移:\nbaseline=%v\ngot=%v", round, baseline, got)
		}
	}

	// 验证与分页回退路径 fetchRawTorrentsPagedUnlocked 输出顺序完全一致
	paged, err := qb.fetchRawTorrentsPagedUnlocked(ctx, url.Values{})
	if err != nil {
		t.Fatalf("fetchRawTorrentsPagedUnlocked 失败: %v", err)
	}
	pagedHashes := extractHashes(paged)
	if !sameStringSlice(pagedHashes, baseline) {
		t.Fatalf("maindata 路径与分页路径返回顺序不一致:\nmaindata=%v\npaged=%v", baseline, pagedHashes)
	}
}
