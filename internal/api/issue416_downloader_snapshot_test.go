package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type issue416StaticDriver struct {
	downloader.Downloader
	name  string
	dtype string
	items []downloader.TorrentItem
}

func (d *issue416StaticDriver) Name() string { return d.name }
func (d *issue416StaticDriver) Type() string { return d.dtype }
func (d *issue416StaticDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue416StaticDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return d.items, nil
}

func TestIssue416_QBittorrentSnapshotIncludesRawStateCompletedAndQueueWaiting(t *testing.T) {
	const totalSize = int64(10 << 30) // 10 GiB
	qbRows := []map[string]any{
		{
			"hash":          "1111111111111111111111111111111111111101",
			"name":          "Queued.Zero.2026.1080p",
			"size":          totalSize,
			"completed":     int64(0),
			"progress":      0.0,
			"state":         "queuedDL",
			"completion_on": int64(0),
			"seeding_time":  int64(0),
		},
		{
			// 关键回归：排队中且已下载部分字节（Completed > 0 && Completed < Size, Progress < 100），completed 必须为 false
			"hash":          "1111111111111111111111111111111111111102",
			"name":          "Queued.Partial.2026.1080p",
			"size":          totalSize,
			"completed":     int64(3 << 30),
			"progress":      0.3,
			"state":         "queuedDL",
			"completion_on": int64(0),
			"seeding_time":  int64(0),
		},
		{
			// 关键回归：下载中且已下部分字节，completed 必须为 false
			"hash":          "1111111111111111111111111111111111111103",
			"name":          "Active.Downloading.2026.1080p",
			"size":          totalSize,
			"completed":     int64(4 << 30),
			"progress":      0.4,
			"state":         "downloading",
			"dlspeed":       int64(20 << 20),
			"completion_on": int64(0),
		},
		{
			// 关键回归：下载停滞且几乎下完（含历史 CompletionOn），completed 仍必须为 false
			"hash":          "1111111111111111111111111111111111111104",
			"name":          "Stalled.Download.Partial.2026.1080p",
			"size":          totalSize,
			"completed":     totalSize - 4096,
			"progress":      0.99995,
			"state":         "stalledDL",
			"completion_on": int64(1700000100),
		},
		{
			// 关键回归：暂停下载且已下部分字节，completed 必须为 false
			"hash":          "1111111111111111111111111111111111111105",
			"name":          "Paused.Download.Partial.2026.1080p",
			"size":          totalSize,
			"completed":     int64(6 << 30),
			"progress":      0.6,
			"state":         "pausedDL",
			"completion_on": int64(0),
		},
		{
			// 关键回归：stalledUP 保持 state=="stalled" 向后兼容，同时 raw_state=="stalledUP" 且 completed==true
			"hash":          "1111111111111111111111111111111111111106",
			"name":          "Stalled.Seeding.NoTimestamp.2026.1080p",
			"size":          totalSize,
			"completed":     totalSize,
			"progress":      1.0,
			"state":         "stalledUP",
			"completion_on": int64(0),
			"seeding_time":  int64(0),
		},
		{
			"hash":          "1111111111111111111111111111111111111107",
			"name":          "Uploading.Seeding.2026.1080p",
			"size":          totalSize,
			"completed":     totalSize,
			"progress":      1.0,
			"state":         "uploading",
			"upspeed":       int64(5 << 20),
			"completion_on": int64(1700000200),
			"seeding_time":  int64(7200),
		},
		{
			// 做种排队 queuedUP 已完成做种，queue_waiting 必须为 false
			"hash":          "1111111111111111111111111111111111111108",
			"name":          "Queued.Seeding.2026.1080p",
			"size":          totalSize,
			"completed":     totalSize,
			"progress":      1.0,
			"state":         "queuedUP",
			"completion_on": int64(1700000200),
		},
		{
			"hash":          "1111111111111111111111111111111111111109",
			"name":          "Paused.Seeding.2026.1080p",
			"size":          totalSize,
			"completed":     totalSize,
			"progress":      1.0,
			"state":         "pausedUP",
			"completion_on": int64(1700000200),
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "test-sid"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/transfer/info":
			_, _ = w.Write([]byte(`{"dl_info_speed":1024,"up_info_speed":2048,"free_space_on_disk":107374182400}`))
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
		Name: "qb-issue416", Type: downloader.TypeQBittorrent, BaseURL: srv.URL, Enabled: true,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewQBittorrentClient failed: %v", err)
	}
	mgr := downloader.NewMultiManager(srv.Client())
	mgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "qb-issue416", Type: downloader.TypeQBittorrent, BaseURL: srv.URL, Enabled: true, Default: true,
	}, qb)

	snaps, err := (&pluginDownloaderAdapter{dl: mgr}).ListDownloaders(context.Background())
	if err != nil {
		t.Fatalf("ListDownloaders failed: %v", err)
	}
	if len(snaps) != 1 || len(snaps[0].Torrents) != len(qbRows) {
		t.Fatalf("unexpected snapshots count: %+v", snaps)
	}

	byHash := make(map[string]map[string]any, len(snaps[0].Torrents))
	for _, row := range snaps[0].Torrents {
		h, _ := row["hash"].(string)
		byHash[h] = row
	}

	want := []struct {
		hash         string
		state        string
		rawState     string
		completed    bool
		queueWaiting bool
	}{
		{"1111111111111111111111111111111111111101", "downloading", "queuedDL", false, true},
		{"1111111111111111111111111111111111111102", "downloading", "queuedDL", false, true},
		{"1111111111111111111111111111111111111103", "downloading", "downloading", false, false},
		{"1111111111111111111111111111111111111104", "stalled", "stalledDL", false, false},
		{"1111111111111111111111111111111111111105", "paused", "pausedDL", false, false},
		{"1111111111111111111111111111111111111106", "stalled", "stalledUP", true, false},
		{"1111111111111111111111111111111111111107", "seeding", "uploading", true, false},
		{"1111111111111111111111111111111111111108", "seeding", "queuedUP", true, false},
		{"1111111111111111111111111111111111111109", "paused", "pausedUP", true, false},
	}

	for _, tc := range want {
		row := byHash[tc.hash]
		if row == nil {
			t.Fatalf("missing torrent hash=%s", tc.hash)
		}
		gotState, _ := row["state"].(string)
		gotRawState, okRaw := row["raw_state"].(string)
		gotCompleted, okComp := row["completed"].(bool)
		gotQueueWaiting, okQueue := row["queue_waiting"].(bool)
		if !okRaw || !okComp || !okQueue {
			t.Fatalf("hash=%s missing typed fields: raw_state(%v)=%T completed(%v)=%T queue_waiting(%v)=%T",
				tc.hash, okRaw, row["raw_state"], okComp, row["completed"], okQueue, row["queue_waiting"])
		}
		if gotState != tc.state || gotRawState != tc.rawState || gotCompleted != tc.completed || gotQueueWaiting != tc.queueWaiting {
			t.Fatalf("hash=%s got=(state=%q raw_state=%q completed=%v queue_waiting=%v), want=(state=%q raw_state=%q completed=%v queue_waiting=%v)",
				tc.hash, gotState, gotRawState, gotCompleted, gotQueueWaiting,
				tc.state, tc.rawState, tc.completed, tc.queueWaiting)
		}
	}
}

func TestIssue416_TransmissionSnapshotIncludesRawStateCompletedAndQueueWaiting(t *testing.T) {
	const totalSize = int64(5 << 30) // 5 GiB
	trRows := []map[string]any{
		{
			// Status=3: download_pending（下载排队，含部分已下字节）
			"hashString":    "2222222222222222222222222222222222222201",
			"name":          "TR.Download.Pending.2026",
			"status":        3,
			"totalSize":     totalSize,
			"leftUntilDone": totalSize - (512 << 20),
			"percentDone":   0.1,
			"rateDownload":  0,
			"doneDate":      0,
			"downloadDir":   "/downloads/movies",
		},
		{
			// Status=4: downloading（正常下载中，Completed > 0 && Completed < Size）
			"hashString":    "2222222222222222222222222222222222222202",
			"name":          "TR.Downloading.Active.2026",
			"status":        4,
			"totalSize":     totalSize,
			"leftUntilDone": totalSize - (2 << 30),
			"percentDone":   0.4,
			"rateDownload":  10 << 20,
			"doneDate":      0,
			"downloadDir":   "/downloads/movies",
		},
		{
			// Status=4, rateDownload=0: downloading 停滞
			"hashString":    "2222222222222222222222222222222222222203",
			"name":          "TR.Downloading.Stalled.2026",
			"status":        4,
			"totalSize":     totalSize,
			"leftUntilDone": totalSize - (3 << 30),
			"percentDone":   0.6,
			"rateDownload":  0,
			"doneDate":      0,
			"downloadDir":   "/downloads/movies",
		},
		{
			// Status=5: seed_pending（做种排队，已完成，queue_waiting 必须为 false）
			"hashString":    "2222222222222222222222222222222222222204",
			"name":          "TR.Seed.Pending.2026",
			"status":        5,
			"totalSize":     totalSize,
			"leftUntilDone": 0,
			"percentDone":   1.0,
			"doneDate":      1700000300,
			"downloadDir":   "/downloads/movies",
		},
		{
			// Status=6: seeding（做种中）
			"hashString":    "2222222222222222222222222222222222222205",
			"name":          "TR.Seeding.2026",
			"status":        6,
			"totalSize":     totalSize,
			"leftUntilDone": 0,
			"percentDone":   1.0,
			"rateUpload":    2 << 20,
			"doneDate":      1700000300,
			"downloadDir":   "/downloads/movies",
		},
		{
			// Status=0: stopped 未完成暂停（已下部分字节，completed 必须为 false）
			"hashString":    "2222222222222222222222222222222222222206",
			"name":          "TR.Stopped.Partial.2026",
			"status":        0,
			"totalSize":     totalSize,
			"leftUntilDone": totalSize - (2 << 30),
			"percentDone":   0.4,
			"doneDate":      0,
			"downloadDir":   "/downloads/movies",
		},
		{
			// Status=0: stopped 已完成暂停
			"hashString":    "2222222222222222222222222222222222222207",
			"name":          "TR.Stopped.Completed.2026",
			"status":        0,
			"totalSize":     totalSize,
			"leftUntilDone": 0,
			"percentDone":   1.0,
			"doneDate":      1700000400,
			"downloadDir":   "/downloads/movies",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "session-stats":
			_, _ = w.Write([]byte(`{"result":"success","arguments":{"downloadSpeed":1024,"uploadSpeed":2048}}`))
		case "session-get":
			_, _ = w.Write([]byte(`{"result":"success","arguments":{"download-dir":"/downloads/movies","download-dir-free-space":107374182400}}`))
		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": trRows,
				},
			})
		default:
			_, _ = w.Write([]byte(`{"result":"success","arguments":{}}`))
		}
	}))
	defer srv.Close()

	tr, err := downloader.NewTransmissionClient(downloader.InstanceConfig{
		Name: "tr-issue416", Type: downloader.TypeTransmission, Host: srv.URL, Enabled: true,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewTransmissionClient failed: %v", err)
	}
	mgr := downloader.NewMultiManager(srv.Client())
	mgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "tr-issue416", Type: downloader.TypeTransmission, Host: srv.URL, Enabled: true, Default: true,
	}, tr)

	snaps, err := (&pluginDownloaderAdapter{dl: mgr}).ListDownloaders(context.Background())
	if err != nil {
		t.Fatalf("ListDownloaders failed: %v", err)
	}
	if len(snaps) != 1 || len(snaps[0].Torrents) != len(trRows) {
		t.Fatalf("unexpected snapshots count: %+v", snaps)
	}

	byHash := make(map[string]map[string]any, len(snaps[0].Torrents))
	for _, row := range snaps[0].Torrents {
		h, _ := row["hash"].(string)
		byHash[h] = row
	}

	want := []struct {
		hash         string
		state        string
		rawState     string
		completed    bool
		queueWaiting bool
	}{
		{"2222222222222222222222222222222222222201", "downloading", "download_pending", false, true},
		{"2222222222222222222222222222222222222202", "downloading", "downloading", false, false},
		{"2222222222222222222222222222222222222203", "stalled", "downloading", false, false},
		{"2222222222222222222222222222222222222204", "seeding", "seed_pending", true, false},
		{"2222222222222222222222222222222222222205", "seeding", "seeding", true, false},
		{"2222222222222222222222222222222222222206", "paused", "stopped", false, false},
		{"2222222222222222222222222222222222222207", "paused", "stopped", true, false},
	}

	for _, tc := range want {
		row := byHash[tc.hash]
		if row == nil {
			t.Fatalf("missing torrent hash=%s", tc.hash)
		}
		gotState, _ := row["state"].(string)
		gotRawState, _ := row["raw_state"].(string)
		gotCompleted, _ := row["completed"].(bool)
		gotQueueWaiting, _ := row["queue_waiting"].(bool)
		if gotState != tc.state || gotRawState != tc.rawState || gotCompleted != tc.completed || gotQueueWaiting != tc.queueWaiting {
			t.Fatalf("hash=%s got=(state=%q raw_state=%q completed=%v queue_waiting=%v), want=(state=%q raw_state=%q completed=%v queue_waiting=%v)",
				tc.hash, gotState, gotRawState, gotCompleted, gotQueueWaiting,
				tc.state, tc.rawState, tc.completed, tc.queueWaiting)
		}
	}
}

func TestIssue416_AdapterEdgeSemanticsAndPartialCompletedRegression(t *testing.T) {
	items := []downloader.TorrentItem{
		{
			// 回归：部分下载中 Completed > 0 && Completed < Size 且 Progress < 100 时 completed 必须为 false
			Hash:      "3333333333333333333333333333333333333301",
			Name:      "Partial.Downloading.NoIsCompleted",
			Size:      10000,
			Completed: 1,
			Progress:  0.01,
			State:     "downloading",
			RawState:  "downloading",
		},
		{
			// 空格分隔的 "download pending" 同样判定为 queue_waiting=true、completed=false
			Hash:      "3333333333333333333333333333333333333302",
			Name:      "Space.Download.Pending",
			Size:      10000,
			Completed: 2048,
			Progress:  20.48,
			State:     "downloading",
			RawState:  " download pending ",
		},
		{
			// 空格分隔的 "seed pending" 判定为 completed=true、queue_waiting=false
			Hash:     "3333333333333333333333333333333333333303",
			Name:     "Space.Seed.Pending",
			Size:     10000,
			State:    "seeding",
			RawState: "seed pending",
		},
		{
			// 通用 queued（未完成）判定为 queue_waiting=true、completed=false
			Hash:      "3333333333333333333333333333333333333304",
			Name:      "Generic.Queued.Incomplete",
			Size:      10000,
			Completed: 500,
			Progress:  5.0,
			State:     "downloading",
			RawState:  "queued",
		},
		{
			// 通用 queued 但进度已满 100%：completed=true、queue_waiting=false
			Hash:        "3333333333333333333333333333333333333305",
			Name:        "Generic.Queued.Completed",
			Size:        10000,
			Completed:   10000,
			Progress:    100.0,
			State:       "downloading",
			RawState:    "queued",
			IsCompleted: true,
		},
		{
			// 极端缺字段的 stalledUP（无 CompletionOn / SeedingTime / Progress / IsCompleted）：
			// 仍保持 state=="stalled" 兼容，且 raw_state=="stalledUP"、completed==true
			Hash:     "3333333333333333333333333333333333333306",
			Name:     "StalledUP.MinimalFields",
			State:    "seeding",
			RawState: "stalledUP",
		},
		{
			// 未完成 stopped 且有部分字节（Completed > 0 && Completed < Size）：completed 必须为 false
			Hash:      "3333333333333333333333333333333333333307",
			Name:      "Stopped.Partial.BytesOnly",
			Size:      10000,
			Completed: 4500,
			Progress:  45.0,
			State:     "paused",
			RawState:  "stopped",
		},
		{
			// 仅填 Size 与 Completed == Size 的停滞/暂停完成态（无 Progress/IsCompleted）：兜底判 completed=true
			Hash:      "3333333333333333333333333333333333333308",
			Name:      "Stopped.FullBytes",
			Size:      10000,
			Completed: 10000,
			State:     "paused",
			RawState:  "stopped",
		},
	}

	drv := &issue416StaticDriver{
		name:  "mock-edge",
		dtype: downloader.TypeQBittorrent,
		items: items,
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	mgr.RegisterDriver(downloader.InstanceConfig{
		Name: "mock-edge", Type: downloader.TypeQBittorrent, Enabled: true, Default: true,
	}, drv)

	snaps, err := (&pluginDownloaderAdapter{dl: mgr}).ListDownloaders(context.Background())
	if err != nil {
		t.Fatalf("ListDownloaders failed: %v", err)
	}
	if len(snaps) != 1 || len(snaps[0].Torrents) != len(items) {
		t.Fatalf("unexpected snapshots: %+v", snaps)
	}

	byHash := make(map[string]map[string]any, len(snaps[0].Torrents))
	for _, row := range snaps[0].Torrents {
		h, _ := row["hash"].(string)
		byHash[h] = row
	}

	want := []struct {
		hash         string
		state        string
		rawState     string
		completed    bool
		queueWaiting bool
	}{
		{"3333333333333333333333333333333333333301", "downloading", "downloading", false, false},
		{"3333333333333333333333333333333333333302", "downloading", "download pending", false, true},
		{"3333333333333333333333333333333333333303", "seeding", "seed pending", true, false},
		{"3333333333333333333333333333333333333304", "downloading", "queued", false, true},
		{"3333333333333333333333333333333333333305", "downloading", "queued", true, false},
		{"3333333333333333333333333333333333333306", "stalled", "stalledUP", true, false},
		{"3333333333333333333333333333333333333307", "paused", "stopped", false, false},
		{"3333333333333333333333333333333333333308", "paused", "stopped", true, false},
	}

	for _, tc := range want {
		row := byHash[tc.hash]
		if row == nil {
			t.Fatalf("missing hash=%s", tc.hash)
		}
		gotState, _ := row["state"].(string)
		gotRawState, _ := row["raw_state"].(string)
		gotCompleted, _ := row["completed"].(bool)
		gotQueueWaiting, _ := row["queue_waiting"].(bool)
		if gotState != tc.state || gotRawState != tc.rawState || gotCompleted != tc.completed || gotQueueWaiting != tc.queueWaiting {
			t.Fatalf("hash=%s got=(state=%q raw_state=%q completed=%v queue_waiting=%v), want=(state=%q raw_state=%q completed=%v queue_waiting=%v)",
				tc.hash, gotState, gotRawState, gotCompleted, gotQueueWaiting,
				tc.state, tc.rawState, tc.completed, tc.queueWaiting)
		}
	}
}
