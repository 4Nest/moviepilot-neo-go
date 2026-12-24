package cloud115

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

type spyTreeEventPublisher struct {
	mu     sync.Mutex
	events []TreeChangeEvent
}

func (p *spyTreeEventPublisher) Publish(_ context.Context, _ domain.EventType, payload any) {
	if ev, ok := payload.(TreeChangeEvent); ok {
		p.mu.Lock()
		p.events = append(p.events, ev)
		p.mu.Unlock()
	}
}

func (p *spyTreeEventPublisher) DispatchChain(_ context.Context, _ domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Payload: payload}, nil
}

// TestIssue296_TreeSynchronizerConcurrentSyncIncrementalSerialized 验证：
// 1. 多个 goroutine 并发调用 SyncIncremental 时被严格串行化（服务端 maxInFlight == 1，零 DATA RACE）；
// 2. 游标推进与 seenAtCursor 去重严格一致，同一 LifeEvent 仅被发布一次；
// 3. 当某次同步持锁执行期间，另一并发调用方若 ctx 取消，应立即返回 context.Canceled，绝不阻塞优雅停机。
func TestIssue296_TreeSynchronizerConcurrentSyncIncrementalSerialized(t *testing.T) {
	nowTS := time.Now().Unix()

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		totalCalls  atomic.Int32
		firstEntered = make(chan struct{})
		releaseFirst = make(chan struct{})
		enteredOnce  sync.Once
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/behavior/detail") {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": map[string]any{}})
			return
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		callNo := totalCalls.Add(1)
		if callNo == 1 {
			enteredOnce.Do(func() { close(firstEntered) })
			<-releaseFirst
		} else {
			time.Sleep(5 * time.Millisecond)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"count":     1,
				"next_page": false,
				"list": []map[string]any{
					{
						"id":            "ev-conc-1",
						"type":          lifeTypeReceiveFiles,
						"file_id":       "fid-conc-1",
						"parent_id":     "cid-inbox",
						"file_name":     "Concurrent.Movie.2025.mkv",
						"pick_code":     "pc-conc-1",
						"sha1":          "SHA1CONC1",
						"file_size":     4096,
						"file_category": 1,
						"update_time":   nowTS,
					},
				},
			},
		})
	}))
	defer srv.Close()

	store := newCountingBatchTreeStore()
	_ = store.UpsertNode(context.Background(), CloudTreeNode{
		StorageSlug:  "u115",
		RemoteFileID: "cid-inbox",
		ParentCID:    "0",
		CloudPath:    "/待整理/",
		IsDir:        true,
	})
	_ = store.SetCursor(context.Background(), "u115", nowTS-10)

	pub := &spyTreeEventPublisher{}
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		APIQPS:         100,
		DownURLQPS:     100,
		TreeStore:      store,
		EventPublisher: pub,
		Cookies:        []CookieCredential{{ID: "ck1", Cookie: "UID=1_A1_1; CID=abc; SEID=def", App: AppWeb}},
	})
	defer cli.Close()

	ts := NewTreeSynchronizer(cli, []WatchRoot{{CID: "cid-inbox", CloudPath: "/待整理"}})
	ts.nowFunc = func() time.Time { return time.Unix(nowTS, 0) }

	// 1. 启动第 1 个调用并等待其进入 HTTP 处理持锁
	firstDone := make(chan error, 1)
	go func() {
		_, err := ts.SyncIncremental(context.Background())
		firstDone <- err
	}()
	<-firstEntered

	// 2. 在持锁期间，验证带短超时的调用方会响应 ctx.Done 立即退出，不阻塞优雅停机
	cancelCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := ts.SyncIncremental(cancelCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("持锁等待期间 ctx 超时应返回 DeadlineExceeded，实际=%v", err)
	}

	// 3. 并发发起多路 SyncIncremental，放行第 1 次调用后验证全部串行且事件不重复发布
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ts.SyncIncremental(context.Background())
			errs <- err
		}()
	}
	close(releaseFirst)

	if err := <-firstDone; err != nil {
		t.Fatalf("首次 SyncIncremental 失败: %v", err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发 SyncIncremental 不应报错: %v", err)
		}
	}

	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("并发 SyncIncremental 必须严格串行，期望 maxInFlight=1，实际=%d", got)
	}
	pub.mu.Lock()
	publishedCount := len(pub.events)
	pub.mu.Unlock()
	if publishedCount != 1 {
		t.Fatalf("同一 LifeEvent 在并发同步后应仅发布 1 次，实际=%d", publishedCount)
	}
	cur, _ := store.GetCursor(context.Background(), "u115")
	if cur != nowTS {
		t.Fatalf("游标应严格推进至 %d，实际=%d", nowTS, cur)
	}
}
