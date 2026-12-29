package cloud139

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestGY2C_GY15_WaitThrottleCanceledCtxZeroSlotDebt 正向回归 GY-15（原 G01-GEM-06）：
// waitThrottleFor 在大量短超时/取消请求退出后不得留下预占的未来时间槽债务，
// 后续健康请求在经过单个限流间隔后必须立刻放行（API 桶与 DownURL 桶均验证）。
func TestGY2C_GY15_WaitThrottleCanceledCtxZeroSlotDebt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		isDownURL bool
	}{
		{name: "api_bucket", isDownURL: false},
		{name: "downurl_bucket", isDownURL: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := NewClient(Config{
				AllowAnyHost:       true,
				MinRequestInterval: 200 * time.Millisecond,
			})
			cli.SetRateLimits(4.0, 4.0) // 250ms 间隔

			// 1. 首次健康请求在 t0 放行
			if err := cli.waitThrottleFor(context.Background(), tc.isDownURL); err != nil {
				t.Fatalf("initial waitThrottleFor failed: %v", err)
			}

			// 2. 并发 8 个 5ms 超时请求全部取消：不得把 lastRequestAt/lastDownURLAt 推到 2s 后的未来
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					cctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
					defer cancel()
					_ = cli.waitThrottleFor(cctx, tc.isDownURL)
				}()
			}
			wg.Wait()

			// 3. 静默等待 280ms（超过单个 250ms 限流间隔且期间零放行）
			time.Sleep(280 * time.Millisecond)

			// 4. 健康请求应几乎立即放行，绝不再因历史取消请求堆积槽位而超时
			healthyCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := cli.waitThrottleFor(healthyCtx, tc.isDownURL); err != nil {
				t.Fatalf("healthy waitThrottleFor should succeed without leaked slot debt, got err=%v after %v", err, time.Since(start))
			}
			if elapsed := time.Since(start); elapsed > 120*time.Millisecond {
				t.Fatalf("healthy request waited too long (%v), suspected slot debt leak", elapsed)
			}
		})
	}
}

// TestGY2C_GY15_SetRateLimitsHotRaiseImmediateAndResetDefault 正向回归 GY-15（原 G01-K3-08）：
// 1. 慢速限流（0.5 QPS）下并发短超时请求取消后不堆积未来债务，热调升至 10 QPS 后健康请求立即成功到达服务端；
// 2. 正在阻塞等待慢速间隔（0.5 QPS / 2s）的长超时请求，在 SetRateLimits 热调升至 10 QPS 后应被立即唤醒放行；
// 3. SetRateLimits 收到 <= 0（含全清零、单维度清零及 NaN）时将对应维度恢复为 139 构造默认间隔（180ms）。
func TestGY2C_GY15_SetRateLimitsHotRaiseImmediateAndResetDefault(t *testing.T) {
	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"items":[],"nextPageCursor":null}}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:  DefaultStorageSlug,
		AllowAnyHost: true,
	})
	defAPI, defDL := cli.RateLimits()
	wantDefQPS := float64(time.Second) / float64(defaultMinRequestInterval)
	if math.Abs(defAPI-wantDefQPS) > 0.05 || math.Abs(defDL-wantDefQPS) > 0.05 {
		t.Fatalf("unexpected default 139 QPS: got %.3f/%.3f want %.3f", defAPI, defDL, wantDefQPS)
	}

	// 场景 1：0.5 QPS 下并发 6 个 15ms 超时请求（仅第 1 个到达服务端，其余 5 个本地取消）
	cli.SetRateLimits(0.5, 0.5)
	ctxB, cancelB := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelB()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctxB, 15*time.Millisecond)
			defer cancel()
			_, _ = cli.mobileDo(c, "dGVzdA==", srv.URL+"/hcy/file/list", map[string]any{"k": 1}, false)
		}()
	}
	wg.Wait()

	if got := serverHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 request to reach server during 0.5 QPS burst, got %d", got)
	}

	// 热调升至 10 QPS（间隔 100ms）后，健康请求应迅速到达服务端
	cli.SetRateLimits(10, 10)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	start := time.Now()
	if _, err := cli.mobileDo(ctx2, "dGVzdA==", srv.URL+"/hcy/file/list", map[string]any{"k": 2}, false); err != nil {
		t.Fatalf("healthy request after hot-raising to 10 QPS failed after %v: %v", time.Since(start), err)
	}
	if serverHits.Load() != 2 {
		t.Fatalf("expected serverHits=2 after healthy request, got %d", serverHits.Load())
	}

	// 场景 2：在途等待 0.5 QPS（2s 间隔）的请求在热调升至 10 QPS 后被立即唤醒，不必傻等 2s
	cli.SetRateLimits(0.5, 0.5)
	if err := cli.waitThrottleFor(context.Background(), false); err != nil {
		t.Fatalf("prime throttle failed: %v", err)
	}
	waitErrCh := make(chan error, 1)
	waitStart := time.Now()
	go func() {
		wctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		waitErrCh <- cli.waitThrottleFor(wctx, false)
	}()
	time.Sleep(40 * time.Millisecond)
	cli.SetRateLimits(10, 10)
	if err := <-waitErrCh; err != nil {
		t.Fatalf("in-flight waiter should be woken up by SetRateLimits hot raise, got %v", err)
	}
	if elapsed := time.Since(waitStart); elapsed > 600*time.Millisecond {
		t.Fatalf("in-flight waiter took too long (%v) after hot raise to 10 QPS", elapsed)
	}

	// 场景 3：SetRateLimits 收到 <= 0 / NaN 参数时按维度恢复构造默认速率（180ms ≈ 5.556 QPS）
	cli.SetRateLimits(3.0, 0)
	apiQPS, dlQPS := cli.RateLimits()
	if math.Abs(apiQPS-3.0) > 0.05 || math.Abs(dlQPS-wantDefQPS) > 0.05 {
		t.Fatalf("partial reset (3.0, 0) failed: got %.3f/%.3f want 3.0/%.3f", apiQPS, dlQPS, wantDefQPS)
	}

	cli.SetRateLimits(0, 2.0)
	apiQPS, dlQPS = cli.RateLimits()
	if math.Abs(apiQPS-wantDefQPS) > 0.05 || math.Abs(dlQPS-2.0) > 0.05 {
		t.Fatalf("partial reset (0, 2.0) failed: got %.3f/%.3f want %.3f/2.0", apiQPS, dlQPS, wantDefQPS)
	}

	cli.SetRateLimits(math.NaN(), -1)
	apiQPS, dlQPS = cli.RateLimits()
	if math.Abs(apiQPS-wantDefQPS) > 0.05 || math.Abs(dlQPS-wantDefQPS) > 0.05 {
		t.Fatalf("full reset (NaN, -1) failed: got %.3f/%.3f want %.3f/%.3f", apiQPS, dlQPS, wantDefQPS, wantDefQPS)
	}
}

// TestGY2C_GY15_WaitThrottleConcurrentSerialSpacing 验证改用放行时推进时间戳后，
// 多协程并发进入 waitThrottleFor 仍保持严格串行限速（无同批唤醒突刺）且 -race 干净。
func TestGY2C_GY15_WaitThrottleConcurrentSerialSpacing(t *testing.T) {
	cli := NewClient(Config{AllowAnyHost: true})
	cli.SetRateLimits(10.0, 10.0) // 100ms 间隔

	const workers = 4
	start := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := cli.waitThrottleFor(ctx, false); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("waitThrottleFor failed: %v", err)
	}
	// 4 个请求在 100ms 间隔下至少跨越 3 个间隔（放宽容差至 250ms 防调度抖动）
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("concurrent waitThrottleFor burst detected: 4 requests finished in %v (expected >= 250ms)", elapsed)
	}
}
