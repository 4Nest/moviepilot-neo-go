package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestBatch7A_SearchBlockedSSEConsumerExitsPromptlyOnCancel(t *testing.T) {
	spiders := NewSpiderRegistry(nil, nil)
	eng := NewSearchEngine(spiders, nil)

	st := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "batch7a-unreachable.local",
			Name:   "Batch7AStuckSSE",
		},
		Runtime: RuntimeSiteConfig{
			Name:     "Batch7AStuckSSE",
			Domain:   "batch7a-unreachable.local",
			URL:      "http://127.0.0.1:1/",
			IsActive: true,
			Timeout:  1,
		},
	}

	emitStarted := make(chan struct{})
	releaseEmit := make(chan struct{})
	emit := func(ev SearchSSEEvent) {
		select {
		case <-emitStarted:
		default:
			close(emitStarted)
		}
		<-releaseEmit
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_ = eng.Search(ctx, SearchRequest{
			Keywords:     []string{"batch7a"},
			Sites:        []*ResolvedSite{st},
			TotalTimeout: 200 * time.Millisecond,
		}, emit)
	}()

	select {
	case <-emitStarted:
	case <-time.After(2 * time.Second):
		close(releaseEmit)
		t.Fatal("emit callback was never invoked")
	}

	// 取消调用方 ctx 后，Search 即使遇到卡死的慢消费者也必须迅速退出，绝不永久挂起
	cancel()
	select {
	case <-doneCh:
	case <-time.After(500 * time.Millisecond):
		close(releaseEmit)
		t.Fatal("expected Search to return promptly after ctx cancel even when emit consumer is blocked")
	}

	// 放行阻塞的 emit 回调，确保后台 emitter 协程干净退出
	close(releaseEmit)
}

func TestBatch7A_SearchEmitQueueBoundedAndPreservesFinalReplace(t *testing.T) {
	// 构造多站点快速响应产生大量进度与结果事件，同时让首个 emit 回调短暂阻塞以制造背压
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><table class="torrents"></table></body></html>`))
	}))
	defer srv.Close()

	spiders := NewSpiderRegistry(nil, nil)
	eng := NewSearchEngine(spiders, nil)

	const siteCount = 300
	sites := make([]*ResolvedSite, 0, siteCount)
	for i := range siteCount {
		dom := fmt.Sprintf("site-%03d.local", i)
		sites = append(sites, &ResolvedSite{
			Def: SiteDefinition{Domain: dom, Name: dom},
			Runtime: RuntimeSiteConfig{
				Name:     dom,
				Domain:   dom,
				URL:      srv.URL + "/",
				IsActive: true,
				Timeout:  2,
			},
		})
	}

	firstSeen := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var events []SearchSSEEvent
	emit := func(ev SearchSSEEvent) {
		select {
		case <-firstSeen:
		default:
			close(firstSeen)
			<-release
		}
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_ = eng.Search(ctx, SearchRequest{
			Keywords:       []string{"batch7a"},
			Sites:          sites,
			MaxConcurrency: 16,
			TotalTimeout:   5 * time.Second,
		}, emit)
	}()

	select {
	case <-firstSeen:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first emit never arrived")
	}
	// 等待站点在背压下产生一批进度事件后放行消费者
	time.Sleep(150 * time.Millisecond)
	close(release)

	select {
	case <-doneCh:
	case <-time.After(8 * time.Second):
		t.Fatal("Search did not complete after releasing slow consumer")
	}

	mu.Lock()
	defer mu.Unlock()
	hasReplace := false
	hasDone := false
	for _, ev := range events {
		if ev.Event == SSEEventReplace {
			hasReplace = true
		}
		if ev.Event == SSEEventDone {
			hasDone = true
		}
	}
	if !hasReplace || !hasDone {
		t.Fatalf("expected terminal replace and done events after backpressure, got replace=%v done=%v (total events=%d)", hasReplace, hasDone, len(events))
	}
}
