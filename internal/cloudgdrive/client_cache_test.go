package cloudgdrive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloudGDrive_CacheTTL_QueryEscape_DuplicateDisambig_SubtreeInvalidate(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_750_000_000, 0)
	var curNow atomic.Int64
	curNow.Store(now.Unix())

	var (
		mu              sync.Mutex
		seenQueries     []string
		createdDirs     int
		deletedChildren atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qStr := r.URL.Query().Get("q")
		if qStr != "" {
			mu.Lock()
			seenQueries = append(seenQueries, qStr)
			mu.Unlock()
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			if deletedChildren.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
				return
			}
			// 同名普通文件冲突场景（CK-14）
			if strings.Contains(qStr, `name = 'NovelFile'`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": "plain-file-1", "name": "NovelFile", "mimeType": "video/x-matroska", "size": "4096", "parents": []string{"safe-root"}},
					},
				})
				return
			}
			// 单引号/反斜杠特殊文件名查询转义验证
			if strings.Contains(qStr, `Director\'s Cut`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": "f-special", "name": `Director's Cut & HDR10+.mkv`, "mimeType": "video/x-matroska", "size": "2048", "parents": []string{"safe-root"}},
					},
				})
				return
			}
			if strings.Contains(qStr, `Slash\\Name`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": "f-backslash", "name": `Slash\Name.mkv`, "mimeType": "video/x-matroska", "size": "1024", "parents": []string{"safe-root"}},
					},
				})
				return
			}
			// 并发建目录：首次返回空，建完后返回已建目录
			if strings.Contains(qStr, `name = 'Movies'`) {
				mu.Lock()
				cnt := createdDirs
				mu.Unlock()
				if cnt > 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"files": []map[string]any{
							{"id": "dir-movies", "name": "Movies", "mimeType": FolderMimeType, "parents": []string{"safe-root"}},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})
				return
			}
			// 同目录两个同名文件（确定性选择 modifiedTime 更新的 f-dup-new）+ 目录 d-sub
			if strings.Contains(qStr, `'safe-root' in parents`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": "f-dup-old", "name": "Avatar.mkv", "mimeType": "video/x-matroska", "size": "5000", "modifiedTime": "2025-01-01T00:00:00Z", "parents": []string{"safe-root"}},
						{"id": "f-dup-new", "name": "Avatar.mkv", "mimeType": "video/x-matroska", "size": "4000", "modifiedTime": "2026-01-01T00:00:00Z", "parents": []string{"safe-root"}},
						{"id": "d-sub", "name": "Action", "mimeType": FolderMimeType, "parents": []string{"safe-root"}},
					},
				})
				return
			}
			if strings.Contains(qStr, `'d-sub' in parents`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{
						{"id": "f-child-1", "name": "Child.mkv", "mimeType": "video/x-matroska", "size": "1234", "parents": []string{"d-sub"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []any{}})

		case r.Method == http.MethodPost && r.URL.Path == "/drive/v3/files":
			mu.Lock()
			createdDirs++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "dir-movies", "name": "Movies", "mimeType": FolderMimeType, "parents": []string{"safe-root"},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			switch fid {
			case "d-sub":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "d-sub", "name": "Action", "mimeType": FolderMimeType, "parents": []string{"safe-root"}})
			case "d-grandchild":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "d-grandchild", "name": "Grand", "mimeType": FolderMimeType, "parents": []string{"d-sub"}})
			case "f-child-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "f-child-1", "name": "Child.mkv", "mimeType": "video/x-matroska", "size": "1234", "parents": []string{"d-sub"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
			fid := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fid, "parents": []string{"safe-root"}})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		APIBaseURL:   srv.URL,
		AllowAnyHost: true,
		APIQPS:       -1,
		Clock:        func() time.Time { return time.Unix(curNow.Load(), 0) },
	})
	cli.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "at-cache-test",
		TokenExpiry: now.Add(2 * time.Hour).Unix(),
		RootID:      "safe-root",
	})

	// 1. GD-41：ListDir 按 FileID 去重完整保留同目录同名不同 ID 的两个真实文件；pathIndex 确定性消歧选出 modifiedTime 更新的 f-dup-new
	entries, err := cli.ListDir(ctx, "safe-root", "/")
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	avatarIDs := make(map[string]bool)
	for _, it := range entries {
		if it.Name == "Avatar.mkv" {
			avatarIDs[it.FileID] = true
		}
	}
	if len(avatarIDs) != 2 || !avatarIDs["f-dup-old"] || !avatarIDs["f-dup-new"] {
		t.Fatalf("GD-41: expected ListDir keeping both duplicate-name siblings (f-dup-old & f-dup-new), got %+v", avatarIDs)
	}
	if chosen, ok := cli.lookupCachedItemByPath("/Avatar.mkv"); !ok || chosen.FileID != "f-dup-new" {
		t.Fatalf("expected pathIndex deterministic newest duplicate f-dup-new, got ok=%v item=%+v", ok, chosen)
	}

	// 2. CK-14: EnsureFolder 遇同名普通文件必须报 ErrNameConflictWithFile，绝不包装为目录
	if _, err := cli.EnsureFolder(ctx, "/NovelFile"); !errors.Is(err, ErrNameConflictWithFile) {
		t.Fatalf("CK-14: expected ErrNameConflictWithFile, got %v", err)
	}

	// 3. 并发 EnsureFolder 同一目录必须由 keylock 互斥只创建 1 次，绝不建出双同名文件夹
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if it, err := cli.EnsureFolder(ctx, "/Movies"); err != nil || it.FileID != "dir-movies" {
				t.Errorf("concurrent EnsureFolder failed: it=%+v err=%v", it, err)
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	cDirs := createdDirs
	mu.Unlock()
	if cDirs != 1 {
		t.Fatalf("expected exactly 1 folder created under concurrency, got %d", cDirs)
	}

	// 4. 含单引号、&、+ 与反斜杠特殊文件名查询转义验证
	if got := EscapeDriveQueryLiteral(`Director's Cut \ Vol.1`); got != `Director\'s Cut \\ Vol.1` {
		t.Fatalf("EscapeDriveQueryLiteral mismatch: got %q", got)
	}
	if it, err := cli.GetItemStrict(ctx, `/Director's Cut & HDR10+.mkv`); err != nil || it.FileID != "f-special" {
		t.Fatalf("special char query escape failed: it=%+v err=%v", it, err)
	}
	if items, err := cli.findDirectChildStrict(ctx, cli.SnapshotCredential(), "safe-root", "/", `Slash\Name.mkv`); err != nil || len(items) != 1 || items[0].FileID != "f-backslash" {
		t.Fatalf("backslash direct child query escape failed: items=%+v err=%v", items, err)
	}

	// 5. CK-09: RootID 隔离下的 GetFileDetail 必须返回相对路径 /Action/Child.mkv
	det, err := cli.GetFileDetail(ctx, "f-child-1")
	if err != nil || det.Path != "/Action/Child.mkv" {
		t.Fatalf("CK-09: expected relative path /Action/Child.mkv under RootID, got det=%+v err=%v", det, err)
	}

	// 6. GY-35: 严禁将目录移动到自身或子孙目录
	if err := cli.Move(ctx, []string{"d-sub"}, "d-grandchild"); err == nil {
		t.Fatal("GY-35: expected moving directory into its own descendant rejected")
	}

	// 7. CK-11: Trash 父目录 d-sub 必须级联清理子文件 f-child-1 的 linkCache 和 pathIndex
	if _, err := cli.ListDir(ctx, "d-sub", "/Action"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: StorageSlug, RemoteFileID: "f-child-1"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Trash(ctx, []string{"d-sub"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := cli.LookupCachedItemByID("f-child-1"); ok {
		t.Fatal("CK-11: child idIndex should be cleared after trashing parent dir")
	}
	if _, ok := cli.linkCache.Get("proxy_stream:f-child-1", cli.credGen.Load(), true); ok {
		t.Fatal("CK-11: child linkCache must be cascaded invalidated after trashing parent dir")
	}

	// 8. CK-10: 超过 45s TTL 后 LookupCachedItemByID 与 GetCloudItem 必须严格失效不再返回已删僵尸节点
	if _, err := cli.ListDir(ctx, "d-sub", "/Action"); err != nil {
		t.Fatal(err)
	}
	deletedChildren.Store(true)
	curNow.Store(now.Add(2 * time.Hour).Unix())
	if _, ok := cli.LookupCachedItemByID("f-child-1"); ok {
		t.Fatal("CK-10: expired idIndex entry must not hit after TTL")
	}
	if _, err := cli.GetCloudItem(ctx, "/Action/Child.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CK-10: expired GetCloudItem must query upstream and return ErrNotFound, got %v", err)
	}
}
