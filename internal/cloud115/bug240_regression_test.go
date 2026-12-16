package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bug240FaultTreeStore struct {
	*MemoryTreeStore
	setCursorErr  error
	deleteNodeErr error
	upsertErr     error
}

func (s *bug240FaultTreeStore) SetCursor(ctx context.Context, slug string, cursor int64) error {
	if s.setCursorErr != nil {
		return s.setCursorErr
	}
	return s.MemoryTreeStore.SetCursor(ctx, slug, cursor)
}

func (s *bug240FaultTreeStore) DeleteNode(ctx context.Context, slug, remoteFileID string) error {
	if s.deleteNodeErr != nil {
		return s.deleteNodeErr
	}
	return s.MemoryTreeStore.DeleteNode(ctx, slug, remoteFileID)
}

func (s *bug240FaultTreeStore) UpsertNode(ctx context.Context, node CloudTreeNode) error {
	if s.upsertErr != nil {
		return s.upsertErr
	}
	return s.MemoryTreeStore.UpsertNode(ctx, node)
}

type bug240EventCapturer struct {
	events []TreeChangeEvent
}

func (c *bug240EventCapturer) Publish(_ context.Context, _ domain.EventType, payload any) {
	if ev, ok := payload.(TreeChangeEvent); ok {
		c.events = append(c.events, ev)
	}
}

func (c *bug240EventCapturer) DispatchChain(_ context.Context, _ domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Payload: payload}, nil
}

// TestBug240_TreeSyncPropagatesPersistenceErrors 验证 BUG-240：
// 1. ColdStartBuild 写入游标失败时必须返回错误；
// 2. SyncIncremental 生活事件 delete_file 遇到 DeleteNode 失败时必须返回错误、绝不发布删除事件、绝不推进游标；
// 3. deleteTreeSubtree BFS 兜底删除失败时必须返回错误。
func TestBug240_TreeSyncPropagatesPersistenceErrors(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Unix()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/ufile/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data":  []any{},
			})
		case "/behavior/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"count":     1,
					"next_page": false,
					"list": []map[string]any{
						{
							"id":            "ev-del-1",
							"type":          lifeTypeDeleteFile,
							"file_id":       "fid-a",
							"parent_id":     "cid-anime",
							"file_name":     "a.mkv",
							"file_category": 1,
							"update_time":   now,
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. ColdStartBuild SetCursor 失败必须返回错误
	store1 := &bug240FaultTreeStore{
		MemoryTreeStore: NewMemoryTreeStore(),
		setCursorErr:    errors.New("injected set cursor failure"),
	}
	cli1 := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok", ExpiresIn: 3600, RefreshTime: now},
		APIQPS:         1000,
		DownURLQPS:     1000,
		TreeStore:      store1,
	})
	sync1 := NewTreeSynchronizer(cli1, nil)
	if res, err := sync1.ColdStartBuild(ctx, "0", "/"); err == nil {
		t.Fatalf("BUG-240 回归：ColdStartBuild 写入游标失败必须报错，实际 err=nil res=%+v", res)
	}

	// 2. SyncIncremental delete_file DeleteNode 失败 -> 报错、不发事件、不推进游标
	initCursor := now - 30
	store2 := &bug240FaultTreeStore{
		MemoryTreeStore: NewMemoryTreeStore(),
	}
	_ = store2.MemoryTreeStore.SetCursor(ctx, "u115", initCursor)
	_ = store2.MemoryTreeStore.UpsertNode(ctx, CloudTreeNode{
		StorageSlug:  "u115",
		RemoteFileID: "fid-a",
		ParentCID:    "cid-anime",
		CloudPath:    "/Anime/a.mkv",
		IsDir:        false,
	})
	store2.deleteNodeErr = errors.New("injected delete node failure")

	evCap := &bug240EventCapturer{}
	cli2 := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok", ExpiresIn: 3600, RefreshTime: now},
		APIQPS:         1000,
		DownURLQPS:     1000,
		Cookies:        []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"}},
		TreeStore:      store2,
		EventPublisher: evCap,
	})
	sync2 := NewTreeSynchronizer(cli2, []WatchRoot{{CID: "0", CloudPath: "/"}})
	if res, err := sync2.SyncIncremental(ctx); err == nil {
		t.Fatalf("BUG-240 回归：DeleteNode 失败时 SyncIncremental 必须返回错误，实际 err=nil res=%+v", res)
	}
	if len(evCap.events) != 0 {
		t.Fatalf("BUG-240 回归：删除持久化失败时严禁发布删除事件，实际发布=%+v", evCap.events)
	}
	curAfter, _ := store2.MemoryTreeStore.GetCursor(ctx, "u115")
	if curAfter != initCursor {
		t.Fatalf("BUG-240 回归：删除持久化失败时严禁推进游标，期望=%d 实际=%d", initCursor, curAfter)
	}

	// 3. BFS deleteTreeSubtree DeleteNode 失败必须向上传播
	if err := deleteTreeSubtree(ctx, store2, "u115", "cid-anime", "/Anime/"); err == nil {
		t.Fatalf("BUG-240 回归：deleteTreeSubtree BFS 删除失败必须返回错误")
	}
}
