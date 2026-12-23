package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestEmbyJellyfinGetLibrariesFiltersVirtualViewsAndRespectsUserPolicy(t *testing.T) {
	t.Run("Emby 过滤 playlists/livetv/folders 虚拟视图并保留常规与通用媒体库", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Users":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "u-admin", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
				})
			case "/emby/Users/u-admin/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"Id": "lib-movies", "Name": "电影", "CollectionType": "movies"},
						{"Id": "lib-tv", "Name": "剧集", "CollectionType": "tvshows"},
						{"Id": "lib-mixed", "Name": "纪录片合集", "CollectionType": "mixed"},
						{"Id": "lib-generic", "Name": "动漫番剧", "CollectionType": ""},
						{"Id": "lib-boxsets", "Name": "合集", "CollectionType": "boxsets"},
						{"Id": "lib-pl", "Name": "播放列表", "CollectionType": "Playlists"},
						{"Id": "lib-live", "Name": "直播电视", "CollectionType": "livetv"},
						{"Id": "lib-folders", "Name": "文件夹", "CollectionType": "folders"},
					},
				})
			case "/emby/Library/VirtualFolders/Query":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewEmbyClient(ServerConfig{Name: "emby-virtual", Host: srv.URL, APIKey: "tok", Enabled: true})
		libs, err := cli.GetLibraries(context.Background())
		if err != nil {
			t.Fatalf("Emby GetLibraries 失败: %v", err)
		}
		gotIDs := make([]string, 0, len(libs))
		for _, lib := range libs {
			gotIDs = append(gotIDs, lib.ID)
		}
		wantIDs := []string{"lib-movies", "lib-tv", "lib-mixed", "lib-generic", "lib-boxsets"}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("Emby 过滤虚拟视图结果不符: got=%v want=%v", gotIDs, wantIDs)
		}
	})

	t.Run("Jellyfin 同样过滤虚拟视图并支持 /Users/{uid} 实时 Policy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/Users":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "u-normal", "Name": "guest", "Policy": map[string]any{"IsAdministrator": false}},
				})
			case "/Users/u-normal":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":   "u-normal",
					"Name": "guest",
					"Policy": map[string]any{
						"IsAdministrator":  false,
						"EnableAllFolders": false,
						"EnabledFolders":   []string{"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"},
					},
				})
			case "/Users/u-normal/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"Id": "aaaaaaaabbbbccccddddeeeeeeeeeeee", "Name": "电影", "CollectionType": "movies"},
						{"Id": "11111111222233334444555555555555", "Name": "未授权剧集", "CollectionType": "tvshows"},
						{"Id": "pl-id", "Name": "播放列表", "CollectionType": "playlists"},
						{"Id": "live-id", "Name": "直播", "CollectionType": "livetv"},
					},
				})
			case "/Library/VirtualFolders":
				_ = json.NewEncoder(w).Encode([]any{})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewJellyfinClient(ServerConfig{Name: "jf-guest", Host: srv.URL, APIKey: "tok", Username: "guest", Enabled: true})
		libs, err := cli.GetLibraries(context.Background())
		if err != nil {
			t.Fatalf("Jellyfin GetLibraries 失败: %v", err)
		}
		if len(libs) != 1 || libs[0].Name != "电影" {
			t.Fatalf("Jellyfin 应仅放行授权库 电影，实际=%+v", libs)
		}
	})

	t.Run("Emby 普通用户 EnableAllFolders=false 兼容 Id 与 VirtualFolders Guid 并拦截未授权库与播放列表", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Users":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "u-admin", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
					{
						"Id":   "u-member",
						"Name": "member",
						"Policy": map[string]any{
							"IsAdministrator":  false,
							"EnableAllFolders": false,
							"EnabledFolders":   []string{"lib-movies", "f137a2dd21bbc1b99aa5c0f6bf02a805"},
						},
					},
				})
			case "/emby/Users/u-member/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"Id": "lib-movies", "Name": "电影", "CollectionType": "movies"},
						{"Id": "3", "Name": "动漫", "CollectionType": "tvshows"},
						{"Id": "lib-secret", "Guid": "99999999999999999999999999999999", "Name": "未授权库", "CollectionType": "movies"},
						{"Id": "lib-pl", "Name": "播放列表", "CollectionType": "playlists"},
					},
				})
			case "/emby/Library/VirtualFolders/Query":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"ItemId": "3", "Guid": "f137a2dd-21bb-c1b9-9aa5-c0f6bf02a805", "Name": "动漫", "Locations": []string{"/media/anime"}},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewEmbyClient(ServerConfig{Name: "emby-member", Host: srv.URL, APIKey: "tok", Username: "member", Enabled: true})
		libs, err := cli.GetLibraries(context.Background())
		if err != nil {
			t.Fatalf("Emby 普通用户 GetLibraries 失败: %v", err)
		}
		gotNames := make([]string, 0, len(libs))
		for _, lib := range libs {
			gotNames = append(gotNames, lib.Name)
		}
		wantNames := []string{"电影", "动漫"}
		if !reflect.DeepEqual(gotNames, wantNames) {
			t.Fatalf("Emby 普通用户应仅返回授权库，got=%v want=%v", gotNames, wantNames)
		}
	})

	t.Run("上游未返回 Policy 字段时优雅降级不误杀真实媒体库", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Users":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"Id": "u-min", "Name": "reader"},
				})
			case "/emby/Users/u-min/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"Id": "lib-1", "Name": "电影", "CollectionType": "movies"},
						{"Id": "lib-2", "Name": "剧集", "CollectionType": "tvshows"},
						{"Id": "lib-pl", "Name": "播放列表", "CollectionType": "playlists"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewEmbyClient(ServerConfig{Name: "emby-no-policy", Host: srv.URL, APIKey: "tok", Username: "reader", Enabled: true})
		libs, err := cli.GetLibraries(context.Background())
		if err != nil {
			t.Fatalf("无 Policy 时 GetLibraries 失败: %v", err)
		}
		if len(libs) != 2 || libs[0].ID != "lib-1" || libs[1].ID != "lib-2" {
			t.Fatalf("无 Policy 时应保留真实媒体库并仅过滤虚拟视图，实际=%+v", libs)
		}
	})
}

func TestFilterLibrariesBySyncConfig(t *testing.T) {
	all := []Library{
		{ID: "f137a2dd-21bb-c1b9-9aa5-c0f6bf02a805", Name: "Movies"},
		{ID: "lib-tv", Name: "剧集"},
		{ID: "lib-anime", Name: "Anime"},
	}

	if got := FilterLibrariesBySyncConfig(all, nil); len(got) != 3 {
		t.Fatalf("空 sync_libraries 应返回全部，实际=%d", len(got))
	}
	if got := FilterLibrariesBySyncConfig(all, []string{"all"}); len(got) != 3 {
		t.Fatalf("sync_libraries=[\"all\"] 应返回全部，实际=%d", len(got))
	}
	if got := FilterLibrariesBySyncConfig(all, []string{"*"}); len(got) != 3 {
		t.Fatalf("sync_libraries=[\"*\"] 应返回全部，实际=%d", len(got))
	}

	// 兼容按库名（大小写无关）与库 ID（去连字符 GUID）匹配
	filtered := FilterLibrariesBySyncConfig(all, []string{"f137a2dd21bbc1b99aa5c0f6bf02a805", "anime"})
	if len(filtered) != 2 || filtered[0].Name != "Movies" || filtered[1].Name != "Anime" {
		t.Fatalf("按 ID/名称大小写无关过滤结果不符: %+v", filtered)
	}
}
