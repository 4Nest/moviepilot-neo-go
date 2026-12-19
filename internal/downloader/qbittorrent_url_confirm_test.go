package downloader

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestQBittorrentAddTorrent_URLConfirmation(t *testing.T) {
	origIntervals := qbURLConfirmIntervals
	qbURLConfirmIntervals = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	t.Cleanup(func() { qbURLConfirmIntervals = origIntervals })

	t.Run("远程 URL 返回 Ok 但队列始终无新任务时标记 Unconfirmed", func(t *testing.T) {
		var infoCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"hash":"1111111111111111111111111111111111111111","name":"Existing.mkv","added_on":1700000000}]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-unconfirmed", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(context.Background(), AddOptions{
			URL: "https://dl.tracker.example/broken/10001.torrent",
		})
		if err != nil {
			t.Fatalf("AddTorrent 不应抛出底层协议异常: %v", err)
		}
		if res == nil || res.Hash != "" || res.AlreadyExists || !res.Unconfirmed {
			t.Fatalf("远程 URL 未建出任务时必须返回 Hash=\"\" 且 Unconfirmed=true，实际=%+v", res)
		}
		if infoCalls.Load() < 2 {
			t.Fatalf("期望执行快照与确认轮询，实际 /torrents/info 次数=%d", infoCalls.Load())
		}
	})

	t.Run("远程 URL 返回 Ok 且轮询确认到新任务时带出真实 Hash", func(t *testing.T) {
		const newHash = "2222222222222222222222222222222222222222"
		var infoCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				n := infoCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				rows := []map[string]any{
					{"hash": "1111111111111111111111111111111111111111", "name": "Existing.mkv", "added_on": 1700000000},
				}
				if n >= 3 {
					rows = append(rows, map[string]any{
						"hash":      newHash,
						"name":      "Public.Release.1080p.mkv",
						"save_path": "/downloads/movies",
						"category":  "movies",
						"tags":      "MOVIEPILOT",
						"added_on":  1700000010,
					})
				}
				_ = json.NewEncoder(w).Encode(rows)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-confirmed", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/10002.torrent",
			SavePath: "/downloads/movies",
			Category: "movies",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("AddTorrent 失败: %v", err)
		}
		if res == nil || res.Hash != newHash || res.Unconfirmed || res.Name != "Public.Release.1080p.mkv" {
			t.Fatalf("轮询确认到新任务应返回真实 Hash 且 Unconfirmed=false，实际=%+v", res)
		}
	})

	t.Run("上传合法 TorrentBytes 同步返回预计算 InfoHash 且不触发 URL 轮询", func(t *testing.T) {
		torrentBytes, err := BencodeEncode(map[string]any{
			"announce": "https://tracker.example/announce",
			"info": map[string]any{
				"name":         "Sample.2026.1080p.mkv",
				"length":       int64(4096),
				"piece length": int64(16384),
				"pieces":       "01234567890123456789",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		wantHash, err := ComputeTorrentInfoHash(torrentBytes)
		if err != nil {
			t.Fatal(err)
		}

		var infoCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				infoCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("[]"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-bytes", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(context.Background(), AddOptions{
			TorrentBytes: torrentBytes,
			FileName:     "sample.torrent",
		})
		if err != nil {
			t.Fatalf("AddTorrent 失败: %v", err)
		}
		if res == nil || res.Hash != wantHash || res.Unconfirmed {
			t.Fatalf("TorrentBytes 提交应直接返回真实 Hash=%s 且 Unconfirmed=false，实际=%+v", wantHash, res)
		}
		if infoCalls.Load() != 0 {
			t.Fatalf("TorrentBytes 正常返回 Ok. 时不应触发多余 /torrents/info 轮询，实际=%d", infoCalls.Load())
		}
	})

	t.Run("qBittorrent 5.2+ 远程 URL 返回 HTTP 202 pending_count=1 且轮询确认到新任务", func(t *testing.T) {
		const newHash = "3333333333333333333333333333333333333333"
		var infoCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}`))
			case "/api/v2/torrents/info":
				n := infoCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				rows := []map[string]any{
					{"hash": "1111111111111111111111111111111111111111", "name": "Existing.mkv", "added_on": 1700000000},
				}
				if n >= 3 {
					rows = append(rows, map[string]any{
						"hash":      newHash,
						"name":      "QB52.Async.2160p.mkv",
						"save_path": "/downloads/movies",
						"tags":      "MOVIEPILOT",
						"added_on":  1700000020,
					})
				}
				_ = json.NewEncoder(w).Encode(rows)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-52-pending-ok", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/52001.torrent",
			SavePath: "/downloads/movies",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("qB 5.2+ HTTP 202 pending_count=1 不应误判拒绝: %v", err)
		}
		if res == nil || res.Hash != newHash || res.Unconfirmed || res.Name != "QB52.Async.2160p.mkv" {
			t.Fatalf("轮询确认后应返回真实 Hash 且 Unconfirmed=false，实际=%+v", res)
		}
	})

	t.Run("qBittorrent 5.2+ 远程 URL 返回 HTTP 202 pending_count=1 但队列无新任务时标记 Unconfirmed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}`))
			case "/api/v2/torrents/info":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-52-pending-unconfirmed", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := qb.AddTorrent(context.Background(), AddOptions{
			URL: "https://dl.tracker.example/public/broken.torrent",
		})
		if err != nil {
			t.Fatalf("qB 5.2+ HTTP 202 pending_count=1 应交由轮询确认而非直接协议报错: %v", err)
		}
		if res == nil || res.Hash != "" || !res.Unconfirmed {
			t.Fatalf("后台拉取未落地时应返回 Unconfirmed=true，实际=%+v", res)
		}
	})

	t.Run("qBittorrent 5.2+ 磁力与字节上传返回 HTTP 202 pending_count=1 返回预期 Hash 且不破坏拒绝逻辑", func(t *testing.T) {
		const magHash = "4444444444444444444444444444444444444444"
		var mode atomic.Int32 // 0=pending, 1=success_no_ids, 2=failure, 3=all_zero, 4=mismatch_with_pending
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				w.Header().Set("Content-Type", "application/json")
				switch mode.Load() {
				case 0:
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}`))
				case 1:
					_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":0,"pending_count":0,"success_count":1}`))
				case 2:
					_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":1,"pending_count":0,"success_count":0}`))
				case 3:
					_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":0,"pending_count":0,"success_count":0}`))
				case 4:
					_, _ = w.Write([]byte(`{"added_torrent_ids":["5555555555555555555555555555555555555555"],"failure_count":0,"pending_count":1,"success_count":0}`))
				}
			case "/api/v2/torrents/info":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-52-modes", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		// mode 0: pending_count=1 -> 接受并返回 expectedHash
		mode.Store(0)
		res, err := qb.AddTorrent(context.Background(), AddOptions{Magnet: "magnet:?xt=urn:btih:" + magHash})
		if err != nil || res == nil || res.Hash != magHash || res.Unconfirmed {
			t.Fatalf("pending_count=1 磁力应接受并返回 expectedHash，err=%v res=%+v", err, res)
		}

		// mode 1: success_count=1（无 added_torrent_ids）-> 接受并返回 expectedHash
		mode.Store(1)
		res, err = qb.AddTorrent(context.Background(), AddOptions{Magnet: "magnet:?xt=urn:btih:" + magHash})
		if err != nil || res == nil || res.Hash != magHash {
			t.Fatalf("success_count=1 应接受并返回 expectedHash，err=%v res=%+v", err, res)
		}

		// mode 2: failure_count=1 且队列不存在 -> 拒绝报错
		mode.Store(2)
		if _, err := qb.AddTorrent(context.Background(), AddOptions{Magnet: "magnet:?xt=urn:btih:" + magHash}); err == nil {
			t.Fatalf("failure_count=1 且队列无任务时必须报错")
		}

		// mode 3: 全 0 -> 拒绝报错
		mode.Store(3)
		if _, err := qb.AddTorrent(context.Background(), AddOptions{Magnet: "magnet:?xt=urn:btih:" + magHash}); err == nil {
			t.Fatalf("added/pending/success 全 0 时必须报错")
		}

		// mode 4: added_torrent_ids 不匹配 expectedHash（即使 pending_count=1）-> 严守 BUG-237 拒绝
		mode.Store(4)
		if _, err := qb.AddTorrent(context.Background(), AddOptions{Magnet: "magnet:?xt=urn:btih:" + magHash}); err == nil {
			t.Fatalf("BUG-237：added_torrent_ids 不包含 expectedHash 时即使 pending_count>0 也必须拒绝")
		}
	})

	t.Run("并发多新增候选且均不命中约束时不盲认首项", func(t *testing.T) {
		const (
			otherHashA = "6666666666666666666666666666666666666666"
			otherHashB = "7777777777777777777777777777777777777777"
			targetHash = "8888888888888888888888888888888888888888"
		)
		var (
			infoCalls    atomic.Int32
			spawnMatched atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}`))
			case "/api/v2/torrents/info":
				n := infoCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				var rows []map[string]any
				if n >= 2 {
					rows = append(rows,
						map[string]any{"hash": otherHashA, "name": "Other.A.mkv", "save_path": "/other/a", "category": "other", "tags": "OTHER", "added_on": 1700000100},
						map[string]any{"hash": otherHashB, "name": "Other.B.mkv", "save_path": "/other/b", "category": "other", "tags": "OTHER", "added_on": 1700000101},
					)
				}
				if spawnMatched.Load() && n >= 3 {
					rows = append(rows, map[string]any{
						"hash": targetHash, "name": "Target.Movie.mkv", "save_path": "/downloads/movies", "category": "movies", "tags": "MOVIEPILOT", "added_on": 1700000102,
					})
				}
				_ = json.NewEncoder(w).Encode(rows)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name: "qb-concurrent", Type: TypeQBittorrent, Host: srv.URL, Username: "admin", Password: "pwd",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		// 1. 始终只有不匹配约束的多候选 -> 必须返回 Unconfirmed=true 而非硬认领首项
		res, err := qb.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/concurrent-miss.torrent",
			SavePath: "/downloads/movies",
			Category: "movies",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("AddTorrent 不应报错: %v", err)
		}
		if res == nil || res.Hash != "" || !res.Unconfirmed {
			t.Fatalf("多候选无一命中约束时应返回 Unconfirmed=true 且 Hash 为空，实际=%+v", res)
		}

		// 2. 前一轮仅不匹配候选，下一轮匹配候选落地 -> 应继续轮询并精准认领目标 Hash
		infoCalls.Store(0)
		spawnMatched.Store(true)
		res, err = qb.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/concurrent-hit.torrent",
			SavePath: "/downloads/movies",
			Category: "movies",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("AddTorrent 不应报错: %v", err)
		}
		if res == nil || res.Hash != targetHash || res.Unconfirmed {
			t.Fatalf("等待后匹配候选落地应返回 targetHash=%s 且 Unconfirmed=false，实际=%+v", targetHash, res)
		}
	})
}

func TestQBittorrentURLConfirmIntervals_DefaultDuration(t *testing.T) {
	var total time.Duration
	for _, d := range qbURLConfirmIntervals {
		total += d
	}
	if total < 2500*time.Millisecond {
		t.Fatalf("默认 qB 远程 URL 确认轮询总时长应 >= 2.5s，实际=%v", total)
	}
}
