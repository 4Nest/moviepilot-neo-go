package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEmbyBatchEpisodesAndIncrementalReuse(t *testing.T) {
	const totalShows = 120
	var (
		totalReqs   atomic.Int32
		batchReqs   atomic.Int32
		perShowReqs atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalReqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib-tv", "Name": "TV", "CollectionType": "tvshows"}},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				batchReqs.Add(1)
				eps := make([]map[string]any, 0, totalShows)
				for i := 1; i <= totalShows; i++ {
					eps = append(eps, map[string]any{
						"Id":                fmt.Sprintf("ep-%03d", i),
						"Type":              "Episode",
						"SeriesId":          fmt.Sprintf("tv-%03d", i),
						"ParentIndexNumber": 1,
						"IndexNumber":       1,
						"LocationType":      "FileSystem",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": totalShows,
					"Items":            eps,
				})
				return
			}
			shows := make([]map[string]any, 0, totalShows)
			for i := 1; i <= totalShows; i++ {
				shows = append(shows, map[string]any{
					"Id":                 fmt.Sprintf("tv-%03d", i),
					"ParentId":           "lib-tv",
					"Type":               "Series",
					"Name":               fmt.Sprintf("Synthetic Show %03d", i),
					"ProductionYear":     2025,
					"ProviderIds":        map[string]string{"Tmdb": fmt.Sprintf("%d", 50000+i)},
					"DateLastMediaAdded": "2026-01-01T00:00:00Z",
					"ChildCount":         1,
					"RecursiveItemCount": 1,
					"Etag":               fmt.Sprintf("etag-%03d-v1", i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": totalShows,
				"Items":            shows,
			})
		default:
			if strings.HasPrefix(r.URL.Path, "/emby/Shows/") && strings.HasSuffix(r.URL.Path, "/Episodes") {
				perShowReqs.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"ParentIndexNumber": 1, "IndexNumber": 1}},
				})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "test-emby",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "test-key",
		Enabled: true,
	})

	// 1. 首次全量同步：走批量 IncludeItemTypes=Episode，0 次逐剧请求
	items, err := cli.ListAllMediaItemsIncremental(context.Background(), nil, true)
	if err != nil {
		t.Fatalf("ListAllMediaItemsIncremental 首次失败: %v", err)
	}
	if len(items) != totalShows {
		t.Fatalf("剧集数量异常: got %d, want %d", len(items), totalShows)
	}
	if perShowReqs.Load() != 0 {
		t.Fatalf("批量模式生效时逐剧请求应为 0，实际=%d", perShowReqs.Load())
	}
	if batchReqs.Load() != 1 {
		t.Fatalf("120 部剧应仅发 1 次批量 Episodes 请求，实际=%d", batchReqs.Load())
	}

	known := make(map[string]MediaSeriesSnapshot, len(items))
	for _, it := range items {
		if len(it.SeasonInfo[1]) != 1 || it.SeasonInfo[1][0] != 1 {
			t.Fatalf("剧集 %s 季集数据异常: %+v", it.ItemID, it.SeasonInfo)
		}
		known[it.ItemID] = MediaSeriesSnapshot{
			Fingerprint: it.SyncFingerprint,
			SeasonInfo:  it.SeasonInfo,
		}
	}

	// 2. 增量同步（全部指纹命中）：既无批量 Episodes 请求也无逐剧请求
	batchReqs.Store(0)
	perShowReqs.Store(0)
	totalReqs.Store(0)
	items2, err := cli.ListAllMediaItemsIncremental(context.Background(), known, false)
	if err != nil {
		t.Fatalf("ListAllMediaItemsIncremental 增量失败: %v", err)
	}
	if len(items2) != totalShows {
		t.Fatalf("增量同步剧集数量异常: got %d, want %d", len(items2), totalShows)
	}
	if batchReqs.Load() != 0 || perShowReqs.Load() != 0 {
		t.Fatalf("全部指纹未变化时不应发起任何 Episodes 请求: batch=%d perShow=%d", batchReqs.Load(), perShowReqs.Load())
	}
	for _, it := range items2 {
		if len(it.SeasonInfo[1]) != 1 || it.SeasonInfo[1][0] != 1 {
			t.Fatalf("增量复用季集丢失: %s %+v", it.ItemID, it.SeasonInfo)
		}
	}
}

func TestEmbyBatchEpisodesFallbackWhenUnsupported(t *testing.T) {
	var perShowReqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib-tv", "Name": "TV", "CollectionType": "tvshows"}},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("IncludeItemTypes") == "Episode" {
				// 模拟旧版/受限服务端不支持 Episode 过滤
				http.Error(w, "unsupported filter", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "tv-1", "ParentId": "lib-tv", "Type": "Series", "Name": "Show 1"},
					{"Id": "tv-2", "ParentId": "lib-tv", "Type": "Series", "Name": "Show 2"},
				},
			})
		case "/emby/Shows/tv-1/Episodes", "/emby/Shows/tv-2/Episodes":
			perShowReqs.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"ParentIndexNumber": 1, "IndexNumber": 1}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "test-emby-fallback",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "test-key",
		Enabled: true,
	})
	items, err := cli.ListAllMediaItemsWithSeasons(context.Background())
	if err != nil {
		t.Fatalf("降级逐剧拉取失败: %v", err)
	}
	if len(items) != 2 || perShowReqs.Load() != 2 {
		t.Fatalf("应降级为 2 次逐剧请求并完整返回 2 部剧: len=%d perShow=%d", len(items), perShowReqs.Load())
	}
}
