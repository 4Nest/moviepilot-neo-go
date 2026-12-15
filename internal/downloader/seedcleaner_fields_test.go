package downloader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQBittorrentSeedingTimeTrackerAndTrackerMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_, _ = w.Write([]byte(`[
				{
					"hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"name": "Demo.Seeding.mkv",
					"size": 1073741824,
					"progress": 1,
					"state": "stalledUP",
					"save_path": "/media/Raw/AnimeBT",
					"content_path": "/media/Raw/AnimeBT/Demo.Seeding.mkv",
					"tags": "MOVIEPILOT, 已整理",
					"ratio": 2.5,
					"upspeed": 51200,
					"dlspeed": 0,
					"added_on": 1700000000,
					"completion_on": 1700000100,
					"seeding_time": 605000,
					"tracker": "http://tracker.example/announce"
				},
				{
					"hash": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					"name": "Demo.Unregistered.mkv",
					"size": 536870912,
					"progress": 1,
					"state": "stalledUP",
					"save_path": "/media/Raw/Movie",
					"tags": "MOVIEPILOT",
					"seeding_time": 1200,
					"tracker": ""
				}
			]`))
		case "/api/v2/torrents/trackers":
			if r.URL.Query().Get("hash") == "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
				_, _ = w.Write([]byte(`[
					{"url": "** [DHT] **", "status": 0, "msg": "Disabled"},
					{"url": "https://pt.example/announce", "status": 4, "msg": "Torrent not registered with this tracker"}
				]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli, err := NewQBittorrentClient(InstanceConfig{
		Name:   "BT",
		Type:   TypeQBittorrent,
		Host:   srv.URL,
		APIKey: "test-key",
	}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	items, err := cli.ListTorrents(context.Background(), ListFilter{})
	if err != nil {
		t.Fatalf("ListTorrents 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("期望 2 个种子，实际 %d", len(items))
	}
	if items[0].SeedingTime != 605000 {
		t.Fatalf("期望 seeding_time=605000，实际 %d", items[0].SeedingTime)
	}
	if items[0].Tracker != "http://tracker.example/announce" {
		t.Fatalf("期望 tracker URL，实际 %q", items[0].Tracker)
	}
	if items[0].UploadSpeed != 51200 || items[0].CompletionOn != 1700000100 {
		t.Fatalf("期望 upspeed=51200 completion_on=1700000100，实际 %+v", items[0])
	}

	msgs := cli.FetchTrackerMessages(context.Background(), []string{items[1].Hash})
	if msgs[items[1].Hash] != "Torrent not registered with this tracker" {
		t.Fatalf("期望解析到红种 tracker_msg，实际 %+v", msgs)
	}
}
