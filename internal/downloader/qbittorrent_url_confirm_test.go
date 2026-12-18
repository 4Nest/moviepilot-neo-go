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
}
