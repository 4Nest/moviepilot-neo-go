package indexer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bug226FuncAdapter struct {
	name string
	fn   func(ctx context.Context, site *ResolvedSite, keyword string, mtype domain.MediaType, cat string, page int) (SpiderResult, error)
}

func (a *bug226FuncAdapter) Name() string  { return a.name }
func (a *bug226FuncAdapter) PageSize() int { return 50 }
func (a *bug226FuncAdapter) Search(ctx context.Context, site *ResolvedSite, keyword string, mtype domain.MediaType, cat string, page int) (SpiderResult, error) {
	return a.fn(ctx, site, keyword, mtype, cat, page)
}

func makeBugTestSite(id int64, name, dom, adapterName string) *ResolvedSite {
	return &ResolvedSite{
		Def: SiteDefinition{
			Name:   name,
			Domain: dom,
			Parser: adapterName,
			Schema: adapterName,
		},
		Runtime: RuntimeSiteConfig{
			ID:      id,
			Name:    name,
			Timeout: 5,
		},
	}
}

func TestBug226_SingleflightCancelsOnLastWaiterAndKeepsSharedAliveForOtherWaiters(t *testing.T) {
	t.Run("cancelled_searches_release_site_slots_immediately", func(t *testing.T) {
		started := make(chan string, 10)
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "bug226-block",
			fn: func(ctx context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				started <- kw
				if kw == "kw3" {
					return SpiderResult{
						Torrents: []domain.TorrentInfo{{Title: "KW3.Release.1080p", Enclosure: "https://example.com/kw3.torrent"}},
						PageSize: 50,
					}, nil
				}
				<-ctx.Done()
				return SpiderResult{}, ctx.Err()
			},
		})

		engine := NewSearchEngine(spiders, nil)
		site := makeBugTestSite(1, "SlotSite", "slot.example.com", "bug226-block")

		// 连续两次搜索进入适配器后立即取消，应释放全部 2 个单站并发槽位
		for _, kw := range []string{"kw1", "kw2"} {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func(k string) {
				defer close(done)
				_ = engine.Search(ctx, SearchRequest{
					Keywords:        []string{k},
					Sites:           []*ResolvedSite{site},
					MaxPagesPerSite: 1,
					DisableFilter:   true,
				}, nil)
			}(kw)
			select {
			case got := <-started:
				if got != kw {
					t.Fatalf("unexpected started kw=%q want=%q", got, kw)
				}
			case <-time.After(time.Second):
				t.Fatalf("等待 %s 进入适配器超时", kw)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatalf("取消 %s 后 Search 未及时返回", kw)
			}
		}

		// 第三次正常搜索必须在 250ms 内进入适配器并成功拿到结果
		ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
		defer cancel3()
		resCh := make(chan []SearchResultItem, 1)
		go func() {
			resCh <- engine.Search(ctx3, SearchRequest{
				Keywords:        []string{"kw3"},
				Sites:           []*ResolvedSite{site},
				MaxPagesPerSite: 1,
				DisableFilter:   true,
			}, nil)
		}()

		select {
		case got := <-started:
			if got != "kw3" {
				t.Fatalf("期望 kw3 启动，实际=%q", got)
			}
		case <-time.After(250 * time.Millisecond):
			t.Fatalf("前两次已取消搜索仍占满站点槽位，kw3 未在 250ms 内启动")
		}

		items := <-resCh
		if len(items) != 1 || items[0].Torrent.Title != "KW3.Release.1080p" {
			t.Fatalf("kw3 应正常返回 1 条结果，实际=%+v", items)
		}
	})

	t.Run("cancelling_one_waiter_does_not_poison_other_shared_waiter", func(t *testing.T) {
		var calls atomic.Int32
		entered := make(chan struct{}, 1)
		release := make(chan struct{})

		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "bug226-shared",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calls.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return SpiderResult{
						Torrents: []domain.TorrentInfo{{Title: "Shared.1080p", Enclosure: "https://example.com/shared.torrent"}},
						PageSize: 50,
					}, nil
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
			},
		})

		engine := NewSearchEngine(spiders, nil)
		site := makeBugTestSite(2, "SharedSite", "shared-sf.example.com", "bug226-shared")

		ctxA, cancelA := context.WithCancel(context.Background())
		errA := make(chan error, 1)
		go func() {
			_, err := engine.cachedSearchSiteWithBypass(ctxA, site, "same-kw", domain.MediaTypeMovie, "", 0, true)
			errA <- err
		}()
		<-entered

		// 等待者 B 加入同一个 inflight
		ctxB, cancelB := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelB()
		type resPair struct {
			res SpiderResult
			err error
		}
		resB := make(chan resPair, 1)
		go func() {
			r, err := engine.cachedSearchSiteWithBypass(ctxB, site, "same-kw", domain.MediaTypeMovie, "", 0, true)
			resB <- resPair{res: r, err: err}
		}()

		// 等 B 注册为第二等待者
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			engine.flightMu.Lock()
			var w int
			for _, fl := range engine.flights {
				w = fl.waiters
			}
			engine.flightMu.Unlock()
			if w == 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 取消 A，不应取消底层共享请求，B 仍能正常拿到结果
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("等待者 A 应收到 context.Canceled，实际=%v", err)
		}
		close(release)

		gotB := <-resB
		if gotB.err != nil || len(gotB.res.Torrents) != 1 {
			t.Fatalf("等待者 B 不应被 A 的取消毒化，实际 res=%+v err=%v", gotB.res, gotB.err)
		}
		if calls.Load() != 1 {
			t.Fatalf("期望 singleflight 仅发起 1 次上游抓取，实际=%d", calls.Load())
		}
	})
}

func TestBug227_ClientCancelDoesNotTripSentinelCircuitBreaker(t *testing.T) {
	started := make(chan struct{}, 10)
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&bug226FuncAdapter{
		name: "bug227-block",
		fn: func(ctx context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			if kw == "real-timeout" {
				return SpiderResult{}, context.DeadlineExceeded
			}
			started <- struct{}{}
			<-ctx.Done()
			return SpiderResult{}, ctx.Err()
		},
	})

	sentinel := NewSiteHealthSentinel(nil)
	engine := NewSearchEngine(spiders, sentinel)
	site := makeBugTestSite(10, "CancelSite", "cancel-sentinel.example.com", "bug227-block")

	// 连续 3 次客户端主动取消，绝不能计入站点故障或触发熔断
	for i := 0; i < DefaultCircuitThreshold; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func(idx int) {
			defer close(done)
			_ = engine.Search(ctx, SearchRequest{
				Keywords:        []string{"cancel-" + string(rune('a'+idx))},
				Sites:           []*ResolvedSite{site},
				MaxPagesPerSite: 1,
				DisableFilter:   true,
			}, nil)
		}(i)
		<-started
		cancel()
		<-done
	}

	st := sentinel.GetStatus(site.Def.Domain)
	if st.ConsecutiveFails != 0 || st.CircuitOpen {
		t.Fatalf("客户端主动取消不应计入站点故障或触发熔断，实际 status=%+v", st)
	}

	// 真实单站超时（非客户端取消）仍须正常累计故障并在阈值处熔断
	for i := 0; i < DefaultCircuitThreshold; i++ {
		_ = engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"real-timeout"},
			Sites:           []*ResolvedSite{site},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			BypassCache:     true,
		}, nil)
	}
	stAfter := sentinel.GetStatus(site.Def.Domain)
	if !stAfter.CircuitOpen || stAfter.ConsecutiveFails < DefaultCircuitThreshold {
		t.Fatalf("真实单站超时应正常累计并触发熔断，实际 status=%+v", stAfter)
	}
}

func TestBug228_TotalTimeoutMarksPendingSitesAndReportsIncompleteDoneEvent(t *testing.T) {
	t.Run("all_sites_timeout_leaves_no_pending_and_marks_done_timeout", func(t *testing.T) {
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "bug228-slow",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				<-ctx.Done()
				return SpiderResult{}, ctx.Err()
			},
		})

		engine := NewSearchEngine(spiders, nil)
		siteA := makeBugTestSite(21, "slow-a", "slow-a.example.com", "bug228-slow")
		siteB := makeBugTestSite(22, "queued-b", "queued-b.example.com", "bug228-slow")

		var mu sync.Mutex
		var events []SearchSSEEvent
		_ = engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"dune"},
			Sites:           []*ResolvedSite{siteA, siteB},
			MaxConcurrency:  1,
			TotalTimeout:    40 * time.Millisecond,
			MaxPagesPerSite: 1,
			DisableFilter:   true,
		}, func(ev SearchSSEEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		})

		if len(events) == 0 {
			t.Fatalf("应推送 SSE 事件")
		}
		doneEv := events[len(events)-1]
		if doneEv.Event != SSEEventDone {
			t.Fatalf("最后一个事件应为 done，实际=%q", doneEv.Event)
		}
		if !doneEv.TimedOut || doneEv.Status != "timeout" {
			t.Fatalf("超时终态应显式标识 timeout，实际 status=%q timed_out=%v text=%q", doneEv.Status, doneEv.TimedOut, doneEv.Text)
		}
		if doneEv.Progress >= 100 || doneEv.Text == "搜索完成" {
			t.Fatalf("超时终态不得伪报 100%% 搜索完成，实际 progress=%d text=%q", doneEv.Progress, doneEv.Text)
		}
		if !strings.Contains(doneEv.Text, "超时") {
			t.Fatalf("超时终态文案应明确提示超时，实际=%q", doneEv.Text)
		}
		if len(doneEv.Sites) != 2 {
			t.Fatalf("终态 done 应携带完整站点快照，实际=%+v", doneEv.Sites)
		}
		for _, sp := range doneEv.Sites {
			if sp.Status == "pending" {
				t.Fatalf("超时终态不得遗留 pending 站点，实际 sites=%+v", doneEv.Sites)
			}
			if sp.Status != "timeout" {
				t.Fatalf("期望两站均为 timeout，实际 sites=%+v", doneEv.Sites)
			}
		}
	})

	t.Run("partial_results_preserved_on_timeout", func(t *testing.T) {
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "bug228-fast",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				return SpiderResult{
					Torrents: []domain.TorrentInfo{{Title: "Fast.Hit.2024.1080p", Enclosure: "https://fast.example.com/1.torrent"}},
					PageSize: 50,
				}, nil
			},
		})
		spiders.register(&bug226FuncAdapter{
			name: "bug228-hang",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				<-ctx.Done()
				return SpiderResult{}, ctx.Err()
			},
		})

		engine := NewSearchEngine(spiders, nil)
		fastSite := makeBugTestSite(31, "fast-a", "fast-a.example.com", "bug228-fast")
		slowSite := makeBugTestSite(32, "slow-b", "slow-b.example.com", "bug228-hang")

		var events []SearchSSEEvent
		items := engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"matrix"},
			Sites:           []*ResolvedSite{fastSite, slowSite},
			MaxConcurrency:  2,
			TotalTimeout:    60 * time.Millisecond,
			MaxPagesPerSite: 1,
			DisableFilter:   true,
		}, func(ev SearchSSEEvent) {
			events = append(events, ev)
		})

		if len(items) != 1 || items[0].Torrent.Title != "Fast.Hit.2024.1080p" {
			t.Fatalf("总超时时必须保留快站已收集的部分结果，实际=%+v", items)
		}
		doneEv := events[len(events)-1]
		if doneEv.Event != SSEEventDone || !doneEv.TimedOut || doneEv.Total != 1 || doneEv.Progress != 50 {
			t.Fatalf("期望 done 事件反映 50%% 超时与 total=1，实际=%+v", doneEv)
		}
		for _, sp := range doneEv.Sites {
			if sp.Status == "pending" {
				t.Fatalf("不得遗留 pending 状态，实际=%+v", doneEv.Sites)
			}
		}
	})
}
