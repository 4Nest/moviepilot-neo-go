package cloud139

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestR4_03_GetItemStrictBypassesStaleDirCacheAndRefreshes 验证 R4-03：
// 即使 45s 内存 dirCache 中仍存在已被远端外部删除的文件，GetItemStrict 也必须强制旁路缓存实时回源 /file/list，
// 准确返回 ErrNotFound 避免 sync_delete 误判，同时将最新远端目录内容刷新回 dirCache 供普通浏览使用。
func TestR4_03_GetItemStrictBypassesStaleDirCacheAndRefreshes(t *testing.T) {
	var (
		oldDeleted atomic.Bool
		listHits   atomic.Int32
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(object{
				"success": true,
				"data": object{
					"routePolicyList": []object{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/hcy/file/list":
			listHits.Add(1)
			pid := strVal(body["parentFileId"])
			switch pid {
			case "/":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "dir-media", "name": "media", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-media":
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "dir-movies", "name": "Movies", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-movies":
				if !oldDeleted.Load() {
					_ = json.NewEncoder(w).Encode(object{
						"success": true,
						"data": object{
							"items": []object{
								{"fileId": "file-old", "name": "Old.mkv", "type": "file", "size": 1024},
							},
							"nextPageCursor": nil,
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items": []object{
							{"fileId": "file-new", "name": "New.mkv", "type": "file", "size": 2048},
						},
						"nextPageCursor": nil,
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(object{
					"success": true,
					"data": object{
						"items":          []object{},
						"nextPageCursor": nil,
					},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     srv.URL + "/route",
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeTestAuth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          ModePersonalNew,
	})
	ctx := context.Background()

	// 1. 先通过 ListDir 预热 45s 内存 dirCache（此时 /media/Movies 下有 Old.mkv）
	if _, err := cli.ListDir(ctx, "/", "/"); err != nil {
		t.Fatalf("ListDir / 失败: %v", err)
	}
	if _, err := cli.ListDir(ctx, "dir-media", "/media"); err != nil {
		t.Fatalf("ListDir /media 失败: %v", err)
	}
	initialItems, err := cli.ListDir(ctx, "dir-movies", "/media/Movies")
	if err != nil || len(initialItems) != 1 || initialItems[0].Name != "Old.mkv" {
		t.Fatalf("ListDir /media/Movies 预热失败: items=%+v err=%v", initialItems, err)
	}

	// 2. 模拟外部直接在移动云盘删除 Old.mkv 并新增 New.mkv（远未到 45s TTL）
	oldDeleted.Store(true)
	hitsBefore := listHits.Load()

	// 3. GetItemStrict 必须旁路 45s 陈旧缓存实时回源，准确报告 ErrNotFound
	gotOld, err := cli.GetItemStrict(ctx, "/media/Movies/Old.mkv")
	if !errors.Is(err, ErrNotFound) || gotOld != nil {
		t.Fatalf("远端已删除文件时 GetItemStrict 必须旁路 45s 缓存返回 ErrNotFound，实际 item=%+v err=%v", gotOld, err)
	}
	if listHits.Load() <= hitsBefore {
		t.Fatalf("GetItemStrict 应实时回源 /file/list，调用次数未增长: before=%d after=%d", hitsBefore, listHits.Load())
	}

	// 4. 验证实查结果已顺手刷新回 dirCache，且旧 pathIndex 已被清理
	cached, ok := cli.cachedDirItems("/media/Movies")
	if !ok || len(cached) != 1 || cached[0].Name != "New.mkv" {
		t.Fatalf("GetItemStrict 回源后应将最新列表刷新回 dirCache，实际 ok=%v cached=%+v", ok, cached)
	}
	if stale, hit := cli.LookupCachedItemByID("file-old"); hit {
		t.Fatalf("已删除文件 file-old 不应继续残留在内存索引中: %+v", stale)
	}

	// 5. GetItemStrict 校验新文件存在
	gotNew, err := cli.GetItemStrict(ctx, "/media/Movies/New.mkv")
	if err != nil || gotNew == nil || gotNew.FileID != "file-new" {
		t.Fatalf("GetItemStrict 查询新文件失败: item=%+v err=%v", gotNew, err)
	}
}
