package downloader

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func TestIssue633_IsPadFilePath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{path: ".pad/15384", want: true},
		{path: "Show.S01/.pad/6384", want: true},
		{path: `Show.S01\.pad\6384`, want: true},
		{path: "_____padding_file_0_if you see this file, please update____", want: true},
		{path: `Show.S01\_____padding_file_1`, want: true},
		{path: "Show.S01/E01.mkv", want: false},
		{path: "Show.S01/my.pad.mkv", want: false},
		{path: "Show.S01/.padding/E01.mkv", want: false},
		{path: "", want: false},
	}
	for _, tc := range cases {
		if got := isPadFilePath(tc.path); got != tc.want {
			t.Fatalf("isPadFilePath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestIssue633_QBittorrentHybridPadAndPartialFileSelection(t *testing.T) {
	ctx := context.Background()

	const (
		hHybridOmitPad        = "6330000000000000000000000000000000000001"
		hHybridExplicitPad    = "6330000000000000000000000000000000000002"
		hHybridBitCometPad    = "6330000000000000000000000000000000000003"
		hHybridPartial        = "6330000000000000000000000000000000000004"
		hV1PartialDone        = "6330000000000000000000000000000000000005"
		hV1PartialDownloading = "6330000000000000000000000000000000000006"
		hAllUnwanted          = "6330000000000000000000000000000000000007"
		hNegativeSize         = "6330000000000000000000000000000000000008"
	)

	var (
		mu         sync.Mutex
		filesCalls = make(map[string]int)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":        hHybridOmitPad,
					"name":        "Hybrid.OmitPad.Seeding",
					"size":        3000,
					"total_size":  3512,
					"amount_left": 0,
					"completed":   3000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
				{
					"hash":        hHybridExplicitPad,
					"name":        "Hybrid.ExplicitPad.Seeding",
					"size":        3000,
					"total_size":  3512,
					"amount_left": 0,
					"completed":   3000,
					"progress":    1.0,
					"state":       "uploading",
				},
				{
					"hash":        hHybridBitCometPad,
					"name":        "Hybrid.BitCometPad.Seeding",
					"size":        3000,
					"total_size":  3512,
					"amount_left": 0,
					"completed":   3000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
				{
					"hash":        hHybridPartial,
					"name":        "Hybrid.Pad.Partial",
					"size":        1000,
					"total_size":  3512,
					"amount_left": 0,
					"completed":   1000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
				{
					"hash":        hV1PartialDone,
					"name":        "V1.Partial.Done",
					"size":        1000,
					"total_size":  3000,
					"amount_left": 0,
					"completed":   1000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
				{
					"hash":        hV1PartialDownloading,
					"name":        "V1.Partial.Downloading",
					"size":        1000,
					"total_size":  3000,
					"amount_left": 400,
					"completed":   600,
					"progress":    0.6,
					"state":       "downloading",
				},
				{
					"hash":        hAllUnwanted,
					"name":        "All.Unwanted.ZeroRPC",
					"size":        0,
					"total_size":  3000,
					"amount_left": 0,
					"completed":   0,
					"progress":    1.0,
					"state":       "pausedUP",
				},
				{
					"hash":        hNegativeSize,
					"name":        "Invalid.Negative.Size",
					"size":        -1,
					"total_size":  3000,
					"amount_left": 0,
					"completed":   0,
					"progress":    0.0,
					"state":       "metaDL",
				},
			})
		case "/api/v2/torrents/files":
			h := NormalizeHash(r.URL.Query().Get("hash"))
			mu.Lock()
			filesCalls[h]++
			mu.Unlock()
			switch h {
			case hHybridOmitPad:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Hybrid.OmitPad.Seeding/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Hybrid.OmitPad.Seeding/E02.mkv", "size": 2000, "progress": 1.0, "priority": 1},
				})
			case hHybridExplicitPad:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Hybrid.ExplicitPad.Seeding/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Hybrid.ExplicitPad.Seeding/.pad/512", "size": 512, "progress": 0.0, "priority": 0},
					{"index": 2, "name": "Hybrid.ExplicitPad.Seeding/E02.mkv", "size": 2000, "progress": 1.0, "priority": 1},
				})
			case hHybridBitCometPad:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": `Hybrid.BitCometPad.Seeding\E01.mkv`, "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": `Hybrid.BitCometPad.Seeding\_____padding_file_0`, "size": 512, "progress": 0.0, "priority": 0},
					{"index": 2, "name": `Hybrid.BitCometPad.Seeding\E02.mkv`, "size": 2000, "progress": 1.0, "priority": 1},
				})
			case hHybridPartial:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Hybrid.Pad.Partial/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Hybrid.Pad.Partial/.pad/512", "size": 512, "progress": 0.0, "priority": 0},
					{"index": 2, "name": "Hybrid.Pad.Partial/E02.mkv", "size": 2000, "progress": 0.0, "priority": 0},
				})
			case hV1PartialDone:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "V1.Partial.Done/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "V1.Partial.Done/E02.mkv", "size": 2000, "progress": 0.0, "priority": 0},
				})
			case hV1PartialDownloading:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "V1.Partial.Downloading/E01.mkv", "size": 1000, "progress": 0.6, "priority": 1},
					{"index": 1, "name": "V1.Partial.Downloading/E02.mkv", "size": 2000, "progress": 0.0, "priority": 0},
				})
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli, err := NewQBittorrentClient(InstanceConfig{Name: "qb", Type: TypeQBittorrent, BaseURL: srv.URL, APIKey: "k"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	items, err := cli.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
	if err != nil {
		t.Fatalf("ListTorrents failed: %v", err)
	}
	byHash := make(map[string]TorrentItem, len(items))
	for _, it := range items {
		byHash[it.Hash] = it
	}

	for _, h := range []string{hHybridOmitPad, hHybridExplicitPad, hHybridBitCometPad} {
		it := byHash[h]
		if it.TotalSize != 3000 || it.SelectedSize == nil || *it.SelectedSize != 3000 ||
			it.HasUnwantedFiles == nil || *it.HasUnwantedFiles ||
			it.AllFilesComplete == nil || !*it.AllFilesComplete {
			t.Fatalf("hybrid full seeding %s mismatch: %+v", h, it)
		}
	}

	hybridPartial := byHash[hHybridPartial]
	if hybridPartial.TotalSize != 3000 || hybridPartial.SelectedSize == nil || *hybridPartial.SelectedSize != 1000 ||
		hybridPartial.HasUnwantedFiles == nil || !*hybridPartial.HasUnwantedFiles ||
		hybridPartial.AllFilesComplete == nil || *hybridPartial.AllFilesComplete {
		t.Fatalf("hybrid partial mismatch: %+v", hybridPartial)
	}

	for _, h := range []string{hV1PartialDone, hV1PartialDownloading} {
		it := byHash[h]
		if it.TotalSize != 3000 || it.SelectedSize == nil || *it.SelectedSize != 1000 ||
			it.HasUnwantedFiles == nil || !*it.HasUnwantedFiles ||
			it.AllFilesComplete == nil || *it.AllFilesComplete {
			t.Fatalf("v1 partial %s mismatch: %+v", h, it)
		}
	}

	allUnwanted := byHash[hAllUnwanted]
	if allUnwanted.TotalSize != 3000 || allUnwanted.SelectedSize == nil || *allUnwanted.SelectedSize != 0 ||
		allUnwanted.HasUnwantedFiles == nil || !*allUnwanted.HasUnwantedFiles ||
		allUnwanted.AllFilesComplete == nil || *allUnwanted.AllFilesComplete {
		t.Fatalf("all unwanted mismatch: %+v", allUnwanted)
	}

	negSize := byHash[hNegativeSize]
	if negSize.TotalSize != 0 || negSize.SelectedSize != nil || negSize.HasUnwantedFiles != nil || negSize.AllFilesComplete != nil {
		t.Fatalf("negative size must omit all file selection fields: %+v", negSize)
	}

	mu.Lock()
	if filesCalls[hAllUnwanted] != 0 || filesCalls[hNegativeSize] != 0 {
		t.Fatalf("zero-RPC cases must not call /torrents/files: %+v", filesCalls)
	}
	mu.Unlock()
}

func TestIssue633_QBittorrentEffectiveTotalCacheMaindataDeltaAndPrune(t *testing.T) {
	ctx := context.Background()
	const (
		h1 = "6331000000000000000000000000000000000001"
		h2 = "6331000000000000000000000000000000000002"
	)

	var (
		maindataCall int
		filesCalls   atomic.Int64
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/maindata":
			maindataCall++
			switch maindataCall {
			case 1:
				// 第 1 轮：Hybrid 全选做种（含 512B pad），h2 也存在
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         1,
					"full_update": true,
					"torrents": map[string]any{
						h1: map[string]any{
							"hash":        h1,
							"name":        "Hybrid.Cache.Test",
							"size":        3000,
							"total_size":  3512,
							"amount_left": 0,
							"completed":   3000,
							"progress":    1.0,
							"state":       "stalledUP",
						},
						h2: map[string]any{
							"hash":        h2,
							"name":        "Hybrid.Second",
							"size":        2000,
							"total_size":  2256,
							"amount_left": 0,
							"completed":   2000,
							"progress":    1.0,
							"state":       "stalledUP",
						},
					},
				})
			case 2:
				// 第 2 轮：增量更新模拟用户取消勾选 h1 中 2000B 文件，size 降为 1000
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         2,
					"full_update": false,
					"torrents": map[string]any{
						h1: map[string]any{
							"size":      1000,
							"completed": 1000,
						},
					},
				})
			case 3:
				// 第 3 轮：增量移除 h1
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":              3,
					"full_update":      false,
					"torrents_removed": []string{h1},
				})
			default:
				// 第 4 轮：h2 极端异常上报 size 超过缓存 effectiveTotal（2200 > 2000，但 < 2256）
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid":         4,
					"full_update": false,
					"torrents": map[string]any{
						h2: map[string]any{
							"size": 2200,
						},
					},
				})
			}
		case "/api/v2/torrents/info":
			// 子集过滤查询（Hashes=[h2]）路径
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":        h2,
					"name":        "Hybrid.Second",
					"size":        2000,
					"total_size":  2256,
					"amount_left": 0,
					"completed":   2000,
					"progress":    1.0,
					"state":       "stalledUP",
				},
			})
		case "/api/v2/torrents/files":
			filesCalls.Add(1)
			switch NormalizeHash(r.URL.Query().Get("hash")) {
			case h1:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Hybrid.Cache.Test/E01.mkv", "size": 1000, "progress": 1.0, "priority": 1},
					{"index": 1, "name": "Hybrid.Cache.Test/E02.mkv", "size": 2000, "progress": 1.0, "priority": 1},
				})
			case h2:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Hybrid.Second/E01.mkv", "size": 2000, "progress": 1.0, "priority": 1},
				})
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli, err := NewQBittorrentClient(InstanceConfig{Name: "qb", Type: TypeQBittorrent, BaseURL: srv.URL, APIKey: "k"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	// 第 1 轮：冷启动各调 1 次 /torrents/files
	items1, err := cli.ListTorrents(ctx, ListFilter{})
	if err != nil || len(items1) != 2 {
		t.Fatalf("round 1 failed: items=%+v err=%v", items1, err)
	}
	if filesCalls.Load() != 2 {
		t.Fatalf("expected 2 /torrents/files calls on cold start, got %d", filesCalls.Load())
	}
	byHash1 := map[string]TorrentItem{}
	for _, it := range items1 {
		byHash1[it.Hash] = it
	}
	if byHash1[h1].TotalSize != 3000 || byHash1[h1].HasUnwantedFiles == nil || *byHash1[h1].HasUnwantedFiles ||
		byHash1[h1].AllFilesComplete == nil || !*byHash1[h1].AllFilesComplete {
		t.Fatalf("round 1 h1 mismatch: %+v", byHash1[h1])
	}

	// 子集过滤查询绝不能误删 h1 缓存，且命中缓存零额外 RPC
	subItems, err := cli.ListTorrents(ctx, ListFilter{Hashes: []string{h2}})
	if err != nil || len(subItems) != 1 {
		t.Fatalf("subset query failed: items=%+v err=%v", subItems, err)
	}
	if filesCalls.Load() != 2 {
		t.Fatalf("subset query must hit cache with 0 extra RPC, got %d", filesCalls.Load())
	}
	if _, ok := cli.lookupEffectiveTotal(h1, 3512); !ok {
		t.Fatalf("subset query must not prune active hash %s from cache", h1)
	}

	// 第 2 轮：增量更新后 0 额外 RPC，仅凭 size(1000) < cachedEffectiveTotal(3000) 检出 has_unwanted_files=true
	items2, err := cli.ListTorrents(ctx, ListFilter{})
	if err != nil || len(items2) != 2 {
		t.Fatalf("round 2 failed: items=%+v err=%v", items2, err)
	}
	if filesCalls.Load() != 2 {
		t.Fatalf("round 2 must stay at 2 /torrents/files calls (0 extra RPC), got %d", filesCalls.Load())
	}
	byHash2 := map[string]TorrentItem{}
	for _, it := range items2 {
		byHash2[it.Hash] = it
	}
	if byHash2[h1].TotalSize != 3000 || byHash2[h1].SelectedSize == nil || *byHash2[h1].SelectedSize != 1000 ||
		byHash2[h1].HasUnwantedFiles == nil || !*byHash2[h1].HasUnwantedFiles ||
		byHash2[h1].AllFilesComplete == nil || *byHash2[h1].AllFilesComplete {
		t.Fatalf("round 2 h1 partial detection mismatch: %+v", byHash2[h1])
	}

	// 第 3 轮：移除 h1 后缓存自动清理，h2 仍保留
	items3, err := cli.ListTorrents(ctx, ListFilter{})
	if err != nil || len(items3) != 1 || items3[0].Hash != h2 {
		t.Fatalf("round 3 failed: items=%+v err=%v", items3, err)
	}
	if _, ok := cli.lookupEffectiveTotal(h1, 3512); ok {
		t.Fatalf("removed hash %s must be pruned from effectiveTotalCache", h1)
	}
	if _, ok := cli.lookupEffectiveTotal(h2, 2256); !ok {
		t.Fatalf("active hash %s must remain in effectiveTotalCache", h2)
	}

	// 第 4 轮：极端防御兜底（size > cachedEffectiveTotal 时勿误报 unwanted=true）
	items4, err := cli.ListTorrents(ctx, ListFilter{})
	if err != nil || len(items4) != 1 {
		t.Fatalf("round 4 failed: items=%+v err=%v", items4, err)
	}
	if items4[0].TotalSize != 2256 || items4[0].SelectedSize == nil || *items4[0].SelectedSize != 2200 ||
		items4[0].HasUnwantedFiles == nil || *items4[0].HasUnwantedFiles ||
		items4[0].AllFilesComplete == nil || !*items4[0].AllFilesComplete {
		t.Fatalf("defensive fallback for size > effectiveTotal mismatch: %+v", items4[0])
	}
}

func TestIssue633_QBittorrentFailSafeAndBudget(t *testing.T) {
	ctx := context.Background()

	t.Run("files_error_and_empty_fail_safe", func(t *testing.T) {
		const (
			hErrDone = "6332000000000000000000000000000000000001"
			hErrDL   = "6332000000000000000000000000000000000002"
			hEmpty   = "6332000000000000000000000000000000000003"
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":        hErrDone,
						"name":        "FailSafe.Done",
						"size":        3000,
						"total_size":  3512,
						"amount_left": 0,
						"completed":   3000,
						"progress":    1.0,
						"state":       "stalledUP",
					},
					{
						"hash":        hErrDL,
						"name":        "FailSafe.Downloading",
						"size":        3000,
						"total_size":  3512,
						"amount_left": 500,
						"completed":   2500,
						"progress":    0.8,
						"state":       "downloading",
					},
					{
						"hash":        hEmpty,
						"name":        "FailSafe.EmptyFiles",
						"size":        3000,
						"total_size":  3512,
						"amount_left": 0,
						"completed":   3000,
						"progress":    1.0,
						"state":       "stalledUP",
					},
				})
			case "/api/v2/torrents/files":
				if NormalizeHash(r.URL.Query().Get("hash")) == hEmpty {
					_, _ = w.Write([]byte(`[]`))
					return
				}
				http.Error(w, "boom", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli, err := NewQBittorrentClient(InstanceConfig{Name: "qb", Type: TypeQBittorrent, BaseURL: srv.URL, APIKey: "k"}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		items, err := cli.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil || len(items) != 3 {
			t.Fatalf("ListTorrents failed: items=%+v err=%v", items, err)
		}
		byHash := map[string]TorrentItem{}
		for _, it := range items {
			byHash[it.Hash] = it
		}

		for _, h := range []string{hErrDone, hEmpty} {
			it := byHash[h]
			if it.TotalSize != 3512 || it.SelectedSize == nil || *it.SelectedSize != 3000 ||
				it.HasUnwantedFiles != nil || it.AllFilesComplete != nil {
				t.Fatalf("fail-safe complete %s must omit booleans while keeping sizes: %+v", h, it)
			}
		}

		dl := byHash[hErrDL]
		if dl.TotalSize != 3512 || dl.SelectedSize == nil || *dl.SelectedSize != 3000 ||
			dl.HasUnwantedFiles != nil || dl.AllFilesComplete == nil || *dl.AllFilesComplete {
			t.Fatalf("fail-safe downloading must omit HasUnwantedFiles and set AllFilesComplete=false: %+v", dl)
		}
	})

	t.Run("cold_start_budget_bounds_rpc_and_converges_next_round", func(t *testing.T) {
		const totalCount = qbEffectiveTotalFetchBudget + 6
		rows := make([]map[string]any, 0, totalCount)
		for i := range totalCount {
			rows = append(rows, map[string]any{
				"hash":        fmt.Sprintf("633300000000000000000000000000000000%04d", i),
				"name":        fmt.Sprintf("Hybrid.Bulk.%02d", i),
				"size":        3000,
				"total_size":  3512,
				"amount_left": 0,
				"completed":   3000,
				"progress":    1.0,
				"state":       "stalledUP",
			})
		}

		var filesCalls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode(rows)
			case "/api/v2/torrents/files":
				filesCalls.Add(1)
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"index": 0, "name": "Bulk/E01.mkv", "size": 3000, "progress": 1.0, "priority": 1},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli, err := NewQBittorrentClient(InstanceConfig{Name: "qb", Type: TypeQBittorrent, BaseURL: srv.URL, APIKey: "k"}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		// 第 1 轮：最多补齐 qbEffectiveTotalFetchBudget 条，其余走 Fail-Safe 省略
		items1, err := cli.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil || len(items1) != totalCount {
			t.Fatalf("round 1 failed: len=%d err=%v", len(items1), err)
		}
		if got := filesCalls.Load(); got != qbEffectiveTotalFetchBudget {
			t.Fatalf("round 1 /torrents/files calls = %d, want %d", got, qbEffectiveTotalFetchBudget)
		}
		resolvedCount, omittedCount := 0, 0
		for _, it := range items1 {
			if it.HasUnwantedFiles != nil && !*it.HasUnwantedFiles && it.AllFilesComplete != nil && *it.AllFilesComplete && it.TotalSize == 3000 {
				resolvedCount++
			} else if it.HasUnwantedFiles == nil && it.AllFilesComplete == nil && it.TotalSize == 3512 {
				omittedCount++
			} else {
				t.Fatalf("unexpected item state in round 1: %+v", it)
			}
		}
		if resolvedCount != qbEffectiveTotalFetchBudget || omittedCount != totalCount-qbEffectiveTotalFetchBudget {
			t.Fatalf("round 1 counts mismatch: resolved=%d omitted=%d", resolvedCount, omittedCount)
		}

		// 第 2 轮：只补齐剩余 6 条，总 RPC 恰好 totalCount，全部精确收敛
		items2, err := cli.ListTorrents(ctx, ListFilter{IncludeTrackers: true})
		if err != nil || len(items2) != totalCount {
			t.Fatalf("round 2 failed: len=%d err=%v", len(items2), err)
		}
		if got := filesCalls.Load(); got != totalCount {
			t.Fatalf("round 2 cumulative /torrents/files calls = %d, want %d", got, totalCount)
		}
		for _, it := range items2 {
			if it.TotalSize != 3000 || it.SelectedSize == nil || *it.SelectedSize != 3000 ||
				it.HasUnwantedFiles == nil || *it.HasUnwantedFiles ||
				it.AllFilesComplete == nil || !*it.AllFilesComplete {
				t.Fatalf("round 2 item not converged: %+v", it)
			}
		}

		// 第 3 轮：全量稳态 0 额外 RPC
		if _, err := cli.ListTorrents(ctx, ListFilter{IncludeTrackers: true}); err != nil {
			t.Fatalf("round 3 failed: %v", err)
		}
		if got := filesCalls.Load(); got != totalCount {
			t.Fatalf("round 3 must issue 0 extra /torrents/files calls, got cumulative %d", got)
		}
	})
}
