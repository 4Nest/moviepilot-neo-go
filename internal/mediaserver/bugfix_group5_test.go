package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug134_ConcurrentApproveDeleteExecutesOnlyOnce 验证同一 pending 删除记录并发审批时回调严格仅执行一次。
func TestBug134_ConcurrentApproveDeleteExecutesOnlyOnce(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryDeleteConfirmStore()
	id, err := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "emby",
		ItemID:     "42",
		ItemName:   "Dune",
		StrmPath:   "/strm/Movies/Dune.strm",
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	proc := &WebhookProcessor{
		ConfirmStore: store,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			calls.Add(1)
			time.Sleep(25 * time.Millisecond)
			return nil
		},
	}

	const concurrency = 10
	errs := make([]error, concurrency)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = proc.ApproveDelete(ctx, id, true)
		}(i)
	}
	close(start)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("并发审批破坏性删除回调应严格只执行 1 次，实际 calls=%d", calls.Load())
	}
	okCnt := 0
	for _, e := range errs {
		if e == nil {
			okCnt++
		}
	}
	if okCnt != 1 {
		t.Fatalf("并发审批应仅有 1 个成功响应，实际 okCnt=%d errs=%v", okCnt, errs)
	}
}

// TestBug199_EmbyPresenceFallback500ReturnsErrorAndQueriedAnyFalse 验证 TMDB 未命中后 SearchTerm 回退遇到 HTTP 500 必须返回错误且 QueriedAny=false。
func TestBug199_EmbyPresenceFallback500ReturnsErrorAndQueriedAnyFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
				return
			}
			if r.URL.Query().Get("SearchTerm") != "" {
				http.Error(w, "emby internal error", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "emby-test",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "k",
		Enabled: true,
	})

	pres, err := cli.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 157336, "", "Interstellar", "2014")
	if err == nil {
		t.Fatalf("SearchTerm 回退返回 HTTP 500 时必须返回错误，实际 err=nil pres=%+v", pres)
	}
	if pres.QueriedAny {
		t.Fatalf("回退失败时 QueriedAny 必须为 false，实际=%+v", pres)
	}
}
