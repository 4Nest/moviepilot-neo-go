package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue462_ListDownloadersProjectsHybridInfoHashesAndOmitsEmpty(t *testing.T) {
	const (
		v1OnlyHash      = "1111111111111111111111111111111111111101"
		v2OnlyFull      = "2222222222222222222222222222222222222202abcdef0123456789abcdef01"
		v2OnlyTrunc     = "2222222222222222222222222222222222222202"
		hybridV1        = "3333333333333333333333333333333333333303"
		hybridV2Full    = "4444444444444444444444444444444444444404fedcba9876543210fedcba98"
		hybridV2Trunc   = "4444444444444444444444444444444444444404"
		legacyEmptyHash = "5555555555555555555555555555555555555505"
	)

	qbRows := []map[string]any{
		{
			"hash":        v1OnlyHash,
			"infohash_v1": v1OnlyHash,
			"infohash_v2": "",
			"name":        "V1.Only.2026.1080p",
			"size":        int64(4 << 30),
			"completed":   int64(4 << 30),
			"progress":    1.0,
			"state":       "uploading",
		},
		{
			"hash":        v2OnlyTrunc,
			"infohash_v1": "",
			"infohash_v2": v2OnlyFull,
			"name":        "V2.Only.2026.1080p",
			"size":        int64(5 << 30),
			"completed":   int64(5 << 30),
			"progress":    1.0,
			"state":       "stalledUP",
		},
		{
			// BEP-52 Hybrid：主 hash 为 40 位 v2 截断索引，同时带 40 位 v1 与 64 位 v2（含大写与空白测试归一化）
			"hash":        hybridV2Trunc,
			"infohash_v1": "  " + strings.ToUpper(hybridV1) + "  ",
			"infohash_v2": "  " + strings.ToUpper(hybridV2Full) + "  ",
			"name":        "Hybrid.BEP52.2026.2160p",
			"size":        int64(12 << 30),
			"completed":   int64(12 << 30),
			"progress":    1.0,
			"state":       "uploading",
		},
		{
			"hash":        legacyEmptyHash,
			"infohash_v1": "",
			"infohash_v2": "   ",
			"name":        "Empty.V1V2.2026.1080p",
			"size":        int64(2 << 30),
			"completed":   int64(2 << 30),
			"progress":    1.0,
			"state":       "pausedUP",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "test-sid-462"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/transfer/info":
			_, _ = w.Write([]byte(`{"dl_info_speed":0,"up_info_speed":1024,"free_space_on_disk":214748364800}`))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode(qbRows)
		case "/api/v2/torrents/trackers":
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	qb, err := downloader.NewQBittorrentClient(downloader.InstanceConfig{
		Name: "qb-issue462", Type: downloader.TypeQBittorrent, BaseURL: srv.URL, Enabled: true,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewQBittorrentClient failed: %v", err)
	}

	trStatic := &issue416StaticDriver{
		name:  "tr-issue462",
		dtype: downloader.TypeTransmission,
		items: []downloader.TorrentItem{
			{
				Hash:     hybridV1,
				Name:     "Hybrid.BEP52.2026.2160p",
				Size:     int64(12 << 30),
				Progress: 100,
				State:    "seeding",
				RawState: "seeding",
			},
		},
	}

	mgr := downloader.NewMultiManager(srv.Client())
	mgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-issue462", Type: downloader.TypeQBittorrent, BaseURL: srv.URL, Enabled: true, Default: true,
	}, qb)
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "tr-issue462", Type: downloader.TypeTransmission, Enabled: true,
	}, trStatic)

	snaps, err := (&pluginDownloaderAdapter{dl: mgr}).ListDownloaders(context.Background())
	if err != nil {
		t.Fatalf("ListDownloaders failed: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 downloader snapshots, got %d", len(snaps))
	}

	// 验证真实 JSON 序列化后的键存在性与字段值（确保空值不会输出冗余空字符串键）
	rawBytes, err := json.Marshal(snaps)
	if err != nil {
		t.Fatalf("marshal snapshots failed: %v", err)
	}
	var decoded []pluginsdk.DownloaderSnapshot
	if err := json.Unmarshal(rawBytes, &decoded); err != nil {
		t.Fatalf("unmarshal snapshots failed: %v", err)
	}

	snapByName := make(map[string]pluginsdk.DownloaderSnapshot, len(decoded))
	for _, s := range decoded {
		snapByName[s.Name] = s
	}

	qbSnap := snapByName["qb-issue462"]
	qbByHash := make(map[string]map[string]any, len(qbSnap.Torrents))
	for _, row := range qbSnap.Torrents {
		h, _ := row["hash"].(string)
		qbByHash[h] = row
	}

	// 1) v1-only
	v1Row := qbByHash[v1OnlyHash]
	if v1Row == nil {
		t.Fatalf("missing v1-only torrent row")
	}
	if v1Row["hash"] != v1OnlyHash || v1Row["infohash_v1"] != v1OnlyHash {
		t.Fatalf("v1-only hash fields mismatch: %+v", v1Row)
	}
	if _, exists := v1Row["infohash_v2"]; exists {
		t.Fatalf("v1-only should omit empty infohash_v2, got %+v", v1Row)
	}

	// 2) v2-only
	v2Row := qbByHash[v2OnlyTrunc]
	if v2Row == nil {
		t.Fatalf("missing v2-only torrent row")
	}
	if v2Row["hash"] != v2OnlyTrunc || v2Row["infohash_v2"] != v2OnlyFull {
		t.Fatalf("v2-only hash fields mismatch: %+v", v2Row)
	}
	if _, exists := v2Row["infohash_v1"]; exists {
		t.Fatalf("v2-only should omit empty infohash_v1, got %+v", v2Row)
	}

	// 3) BEP-52 Hybrid：hash 保持下载器主索引 v2Trunc，infohash_v1 与 infohash_v2 规范化投影
	hybridRow := qbByHash[hybridV2Trunc]
	if hybridRow == nil {
		t.Fatalf("missing hybrid torrent row")
	}
	if hybridRow["hash"] != hybridV2Trunc || hybridRow["infohash_v1"] != hybridV1 || hybridRow["infohash_v2"] != hybridV2Full {
		t.Fatalf("hybrid hash fields mismatch: %+v", hybridRow)
	}
	if _, exists := hybridRow["hash_aliases"]; exists {
		t.Fatalf("wire JSON should stay minimal without redundant hash_aliases array: %+v", hybridRow)
	}

	// 4) 空值场景（qB 空串 + Transmission 无 v1/v2 字段）
	emptyRow := qbByHash[legacyEmptyHash]
	if emptyRow == nil {
		t.Fatalf("missing empty v1/v2 torrent row")
	}
	if _, exists := emptyRow["infohash_v1"]; exists {
		t.Fatalf("empty infohash_v1 should be omitted, got %+v", emptyRow)
	}
	if _, exists := emptyRow["infohash_v2"]; exists {
		t.Fatalf("empty infohash_v2 should be omitted, got %+v", emptyRow)
	}

	trSnap := snapByName["tr-issue462"]
	if len(trSnap.Torrents) != 1 {
		t.Fatalf("unexpected transmission torrents: %+v", trSnap.Torrents)
	}
	trRow := trSnap.Torrents[0]
	if trRow["hash"] != hybridV1 {
		t.Fatalf("transmission primary hash mismatch: %+v", trRow)
	}
	if _, exists := trRow["infohash_v1"]; exists {
		t.Fatalf("transmission snapshot should omit empty infohash_v1: %+v", trRow)
	}
	if _, exists := trRow["infohash_v2"]; exists {
		t.Fatalf("transmission snapshot should omit empty infohash_v2: %+v", trRow)
	}

	// 5) 端到端跨下载器对账验证：qB Hybrid 快照行反序列化为 DownloaderTorrent 后与 Transmission v1 命中同一身份
	var qbHybridTyped, trTyped pluginsdk.DownloaderTorrent
	hb, _ := json.Marshal(hybridRow)
	tb, _ := json.Marshal(trRow)
	if err := json.Unmarshal(hb, &qbHybridTyped); err != nil {
		t.Fatalf("unmarshal qb hybrid DownloaderTorrent failed: %v", err)
	}
	if err := json.Unmarshal(tb, &trTyped); err != nil {
		t.Fatalf("unmarshal tr DownloaderTorrent failed: %v", err)
	}
	if !qbHybridTyped.MatchesTorrent(trTyped) || !trTyped.MatchesTorrent(qbHybridTyped) {
		t.Fatalf("expected qB Hybrid and Transmission v1 to match: qb=%+v tr=%+v", qbHybridTyped, trTyped)
	}
}
