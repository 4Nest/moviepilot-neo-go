package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

func TestIssue592_EmbyJellyfinLocateLibrariesStrategies(t *testing.T) {
	ctx := context.Background()

	t.Run("emby_direct_path_and_ancestor_resolution", func(t *testing.T) {
		var ancestorCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Users":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
				})
			case "/emby/Users/u1/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"Id": "lib-movies", "Name": "电影", "Type": "CollectionFolder", "CollectionType": "movies"},
						{"Id": "lib-4k", "Name": "4K电影", "Type": "CollectionFolder", "CollectionType": "movies"},
						{"Id": "lib-anime", "Name": "动画", "Type": "CollectionFolder", "CollectionType": "tvshows"},
					},
				})
			case "/emby/Library/VirtualFolders/Query":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"ItemId": "lib-movies", "Name": "电影", "Locations": []string{"/mnt/media/movies"}},
						{"ItemId": "lib-4k", "Name": "4K电影", "Locations": []string{"/mnt/media/movies/4k"}},
					},
				})
			case "/emby/Items/item-anc/Ancestors":
				ancestorCalls.Add(1)
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "folder-sub", "Type": "Folder"},
					{"Id": "lib-anime", "Type": "CollectionFolder"},
					{"Id": "root-view", "Type": "AggregateFolder"},
				})
			case "/emby/Items/item-orphan/Ancestors":
				ancestorCalls.Add(1)
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "unknown-folder", "Type": "Folder"},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewEmbyClient(ServerConfig{
			Name:    "EmbyMain",
			Type:    ServerTypeEmby,
			Host:    srv.URL,
			APIKey:  "secret-emby-key",
			Enabled: true,
		})

		got, err := cli.LocateLibrariesForItems(ctx, []MediaItem{
			// 策略 1：ParentId 直接命中顶层库 ID
			{ItemID: "item-direct", LibraryID: "lib-movies"},
			// 策略 2：ParentId 为子文件夹，按 Path 最长前缀命中 lib-4k（非 lib-movies）
			{ItemID: "item-4k", LibraryID: "subfolder-999", Path: "/mnt/media/movies/4k/Dune (2024)/Dune.mkv"},
			// 策略 3：无 VirtualFolders 路径，走 /Items/{id}/Ancestors 回溯命中 lib-anime
			{ItemID: "item-anc", LibraryID: "subfolder-888", Path: "/unmapped/anime/Frieren"},
			// 无法匹配合法顶层库 ID 的孤立条目不得把 subfolder ID 当 library_id 返回
			{ItemID: "item-orphan", LibraryID: "subfolder-777"},
		})
		if err != nil {
			t.Fatalf("LocateLibrariesForItems failed: %v", err)
		}
		want := []string{"lib-4k", "lib-anime", "lib-movies"}
		if !slices.Equal(got, want) {
			t.Fatalf("LocateLibrariesForItems mismatch: got=%v want=%v", got, want)
		}
		if ancestorCalls.Load() != 2 {
			t.Fatalf("期望仅对无法通过 ParentId/Path 命中的 2 个条目调用 Ancestors，实际=%d", ancestorCalls.Load())
		}
	})

	t.Run("jellyfin_views_outage_returns_error_gracefully", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Users":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "u-jf", "Name": "admin"},
				})
			case "/Users/u-jf/Views":
				w.WriteHeader(http.StatusBadGateway)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewJellyfinClient(ServerConfig{
			Name:    "JellyfinDown",
			Type:    ServerTypeJellyfin,
			Host:    srv.URL,
			APIKey:  "secret-jf-key",
			Enabled: true,
		})
		if libs, err := cli.LocateLibrariesForItems(ctx, []MediaItem{{ItemID: "m1", LibraryID: "lib-1"}}); err == nil || len(libs) != 0 {
			t.Fatalf("Views 502 时应返回错误且不输出不可信库 ID: libs=%v err=%v", libs, err)
		}
	})
}
