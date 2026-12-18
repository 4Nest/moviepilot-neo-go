package mediaproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestEdgeCache_WeightedEvictionGuardsCopyIsolationAndBucket(t *testing.T) {
	// maxBytes < 1024 时自动对齐到 WeightedCache 的 1024 下限
	small := NewEdgeCache(512, time.Minute)
	defer small.Close()
	if small.maxBytes != 1024 {
		t.Fatalf("EdgeCache.maxBytes 应对齐到 1024，实际=%d", small.maxBytes)
	}

	ec := NewEdgeCache(4096, 80*time.Millisecond)
	defer ec.Close()

	// 空 body 或总权重超过 maxBytes/4（含 key+header+64 开销）应被拒绝
	ec.Set("empty", nil, "image/jpeg", "e1")
	if _, _, _, ok := ec.Get("empty"); ok {
		t.Fatalf("空 body 不应写入 EdgeCache")
	}
	ec.Set("too-big-body", make([]byte, 1025), "image/jpeg", "e2")
	if _, _, _, ok := ec.Get("too-big-body"); ok {
		t.Fatalf("超过 maxBytes/4 的 body 不应写入 EdgeCache")
	}
	// 小 body 但超大 key/etag 导致总权重 > 1024 也应被拒绝
	ec.Set(string(bytes.Repeat([]byte("k"), 950)), []byte("tiny"), "image/jpeg", string(bytes.Repeat([]byte("e"), 100)))
	if ec.inner.Len() != 0 {
		t.Fatalf("总权重超 maxBytes/4 的条目不应写入 EdgeCache")
	}

	// 写入后校验切片深拷贝隔离（调用方修改入参/返回值不得污染缓存）
	orig := []byte("HELLO_IMG")
	ec.Set("iso", orig, "image/png", `"etag-1"`)
	orig[0] = 'X'
	got, ct, etag, ok := ec.Get("iso")
	if !ok || string(got) != "HELLO_IMG" || ct != "image/png" || etag != `"etag-1"` {
		t.Fatalf("拷贝隔离或元数据异常: ok=%v got=%q ct=%q etag=%q", ok, string(got), ct, etag)
	}
	got[0] = 'Y'
	got2, _, _, ok2 := ec.Get("iso")
	if !ok2 || string(got2) != "HELLO_IMG" {
		t.Fatalf("修改返回值污染了缓存内容: got2=%q", string(got2))
	}

	// 字节预算淘汰与 Bucket 观测验证
	for i := 0; i < 16; i++ {
		ec.Set(fmt.Sprintf("img-%02d", i), bytes.Repeat([]byte{byte(i + 1)}, 512), "image/jpeg", "e")
	}
	ec.CleanUp()
	st := ec.AsBucket("mediaproxy:images", "图片").BucketStats()
	if !st.Weighted || st.UsedBytes <= 0 || st.UsedBytes > 4096 || st.Evictions == 0 {
		t.Fatalf("EdgeCache 字节淘汰/指标异常: %+v", st)
	}

	if cleared := ec.Clear(); cleared == 0 {
		t.Fatalf("Clear 应返回清除条数 > 0")
	}

	// TTL 过期验证（先命中再过期）
	ec.Set("ttl-key", []byte("PAYLOAD"), "text/vtt", "e3")
	if _, _, _, hit := ec.Get("ttl-key"); !hit {
		t.Fatalf("TTL 条目写入后应立即可命中")
	}
	time.Sleep(120 * time.Millisecond)
	if _, _, _, hit := ec.Get("ttl-key"); hit {
		t.Fatalf("TTL 条目过期后不应命中")
	}
}

func TestLinkCache_CleanUpClearNoResurrectAndBucketStats(t *testing.T) {
	ctx := context.Background()
	bgStarted := make(chan struct{}, 1)
	bgRelease := make(chan struct{})
	var calls atomic.Int32

	resolver := &stubCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			n := calls.Add(1)
			if n == 1 {
				// 首次返回一个即将进入提前 120s 续期窗口的直链（剩余 30s < 120s）
				return &domain.CloudDirectLink{
					URL:       "https://cdn.115.test/first",
					ExpiresAt: time.Now().Add(30 * time.Second),
				}, nil
			}
			// 第二次是后台静默续期：阻塞等待 Clear() 发生
			select {
			case bgStarted <- struct{}{}:
			default:
			}
			<-bgRelease
			return &domain.CloudDirectLink{
				URL:       "https://cdn.115.test/stale-bg-refresh",
				ExpiresAt: time.Now().Add(30 * time.Minute),
			}, nil
		},
	}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	req := domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_bg_clear", UserAgent: "Infuse"}

	if _, _, err := lc.GetOrResolve(ctx, req, "egress"); err != nil {
		t.Fatalf("首次解析失败: %v", err)
	}
	// 将缓存条目的 refreshAt 拨回过去，确定性触发提前续期窗口
	lc.mu.Lock()
	for k, ent := range lc.entries {
		ent.refreshAt = time.Now().Add(-time.Second)
		lc.entries[k] = ent
	}
	lc.mu.Unlock()

	// 第二次读取命中缓存并触发 bgRefreshSF
	if _, fromCache, err := lc.GetOrResolve(ctx, req, "egress"); err != nil || !fromCache {
		t.Fatalf("期望命中缓存: fromCache=%v err=%v", fromCache, err)
	}
	select {
	case <-bgStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("后台静默续期未触发")
	}

	// 在后台续期在途期间调用 Clear()，然后放行后台续期——不得复活已清理条目
	if removed := lc.Clear(); removed != 1 {
		t.Fatalf("Clear 期望移除 1 条，实际=%d", removed)
	}
	close(bgRelease)
	time.Sleep(40 * time.Millisecond)

	b := lc.AsBucket("mediaproxy:links", "直链")
	if st := b.BucketStats(); st.Size != 0 || st.Hits != 1 || st.Misses != 1 {
		t.Fatalf("Clear 后在途后台续期不应复活条目，指标=%+v", st)
	}

	// 手动注入 1 条过期 + 1 条有效条目验证只读 StatsFn 与 CleanUp()
	lc.mu.Lock()
	lc.entries["expired"] = linkCacheEntry{link: domain.CloudDirectLink{ExpiresAt: time.Now().Add(-time.Minute)}}
	lc.entries["live"] = linkCacheEntry{link: domain.CloudDirectLink{ExpiresAt: time.Now().Add(time.Hour)}}
	lc.mu.Unlock()

	if st := b.BucketStats(); st.Size != 1 {
		t.Fatalf("只读 StatsFn 应只计入 1 条未过期项，实际=%+v", st)
	}
	b.CleanUp()
	lc.mu.RLock()
	rawLen := len(lc.entries)
	lc.mu.RUnlock()
	if rawLen != 1 || b.BucketStats().Evictions != 1 {
		t.Fatalf("CleanUp 应清扫过期项并保留有效项: rawLen=%d stats=%+v", rawLen, b.BucketStats())
	}
}

func TestController_CacheRegistryHotReloadAndFailedBindPreservesBuckets(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	reg := cache.NewRegistry()
	ctrl := NewController(ControllerDeps{
		SigningSecret: "secret-ctrl",
		CacheRegistry: reg,
	})
	defer func() { _ = ctrl.Stop(context.Background()) }()

	baseCfg := Config{
		Enabled:     true,
		ListenAddr:  "127.0.0.1:0",
		ServerType:  "emby",
		UpstreamURL: upstream.URL,
	}
	if err := ctrl.Start(context.Background(), baseCfg); err != nil {
		t.Fatalf("首次 Start 失败: %v", err)
	}
	if snap := reg.Snapshot(); len(snap) != 3 {
		t.Fatalf("启动后期望注册 3 个 mediaproxy 缓存分区，实际=%d (%+v)", len(snap), snap)
	}

	// 占用另一个端口并尝试切换到该端口：bind 必须失败且旧运行实例与 3 个缓存分区完好无损
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	badCfg := baseCfg
	badCfg.ListenAddr = occupied.Addr().String()
	if err := ctrl.Start(context.Background(), badCfg); err == nil {
		t.Fatalf("切换到已占用端口应返回错误")
	}
	if snap := reg.Snapshot(); len(snap) != 3 {
		t.Fatalf("失败切换不得破坏已注册的 3 个缓存分区，实际=%d", len(snap))
	}

	// 成功切换到新端口 + 同端口重启：始终恰好 3 个分区
	if err := ctrl.Start(context.Background(), baseCfg); err != nil {
		t.Fatalf("切换新端口热重载失败: %v", err)
	}
	sameAddrCfg := baseCfg
	sameAddrCfg.ListenAddr = ctrl.Status()["listen_addr"].(string)
	if err := ctrl.Start(context.Background(), sameAddrCfg); err != nil {
		t.Fatalf("同端口热重载失败: %v", err)
	}
	if snap := reg.Snapshot(); len(snap) != 3 {
		t.Fatalf("热重载后期望仍为 3 个分区，实际=%d", len(snap))
	}

	// 并发 Start/Stop 压测验证 opMu 串行化无竞态、无分区泄漏
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_ = ctrl.Start(context.Background(), baseCfg)
			} else {
				_ = ctrl.Stop(context.Background())
			}
		}(i)
	}
	wg.Wait()

	if err := ctrl.Stop(context.Background()); err != nil {
		t.Fatalf("最终 Stop 失败: %v", err)
	}
	if snap := reg.Snapshot(); len(snap) != 0 {
		t.Fatalf("Stop 后应注销全部 mediaproxy 缓存分区，实际残留=%+v", snap)
	}
}

func waitForFlightWaiters(t *testing.T, lc *LinkCache, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lc.flightMu.Lock()
		fl := lc.flights[key]
		var got int
		if fl != nil {
			got = fl.waiters
		}
		lc.flightMu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待 flight=%q waiters=%d 超时", key, want)
}

func TestLinkCache_GetOrResolve_FirstCallerCancelDoesNotPoisonPeer(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var upstreamCanceled atomic.Bool

	resolver := &stubCloudResolver{
		fn: func(ctx context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			calls.Add(1)
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				upstreamCanceled.Store(true)
				return nil, ctx.Err()
			}
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.invalid/video.mkv",
				ExpiresAt: time.Now().Add(10 * time.Minute),
			}, nil
		},
	}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	req := domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_sf_a", UserAgent: "Player"}
	key := lc.cacheKey(req, "egress")

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	type res struct {
		link *domain.CloudDirectLink
		err  error
	}
	ch1 := make(chan res, 1)
	ch2 := make(chan res, 1)

	go func() {
		l, _, err := lc.GetOrResolve(ctx1, req, "egress")
		ch1 <- res{l, err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("上游 resolver 未启动")
	}

	go func() {
		l, _, err := lc.GetOrResolve(ctx2, req, "egress")
		ch2 <- res{l, err}
	}()
	waitForFlightWaiters(t, lc, key, 2)

	// 取消首个调用者：首个立即返回 Canceled，共享上游不被取消
	cancel1()
	select {
	case r1 := <-ch1:
		if !errors.Is(r1.err, context.Canceled) {
			t.Fatalf("首个调用者应返回 context.Canceled，实际=%v", r1.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("首个调用者取消后未立即退出")
	}

	if upstreamCanceled.Load() {
		t.Fatalf("首个调用者取消不应取消共享上游")
	}

	close(release)
	select {
	case r2 := <-ch2:
		if r2.err != nil || r2.link == nil || r2.link.URL != "https://cdn.example.invalid/video.mkv" {
			t.Fatalf("第二个调用者应正常拿到直链，实际 link=%+v err=%v", r2.link, r2.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("第二个调用者未收到结果")
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("上游应仅被调用 1 次，实际=%d", got)
	}
}

func TestLinkCache_GetOrResolve_SecondCallerCancelExitsImmediately(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	resolver := &stubCloudResolver{
		fn: func(ctx context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			calls.Add(1)
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.invalid/video2.mkv",
				ExpiresAt: time.Now().Add(10 * time.Minute),
			}, nil
		},
	}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	req := domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_sf_b", UserAgent: "Player"}
	key := lc.cacheKey(req, "egress")

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	type res struct {
		link *domain.CloudDirectLink
		err  error
	}
	ch1 := make(chan res, 1)
	ch2 := make(chan res, 1)

	go func() {
		l, _, err := lc.GetOrResolve(ctx1, req, "egress")
		ch1 <- res{l, err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("上游 resolver 未启动")
	}

	go func() {
		l, _, err := lc.GetOrResolve(ctx2, req, "egress")
		ch2 <- res{l, err}
	}()
	waitForFlightWaiters(t, lc, key, 2)

	// 取消第二个调用者：在上游仍阻塞时立即独立退出
	cancel2()
	select {
	case r2 := <-ch2:
		if !errors.Is(r2.err, context.Canceled) {
			t.Fatalf("第二个调用者应返回 context.Canceled，实际=%v", r2.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("第二个调用者取消后未立即退出")
	}

	close(release)
	select {
	case r1 := <-ch1:
		if r1.err != nil || r1.link == nil || r1.link.URL != "https://cdn.example.invalid/video2.mkv" {
			t.Fatalf("首个调用者应正常拿到直链，实际 link=%+v err=%v", r1.link, r1.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("首个调用者未收到结果")
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("上游应仅被调用 1 次，实际=%d", got)
	}
}

func TestLinkCache_GetOrResolve_AllCallersCancelCancelsUpstreamAndNoCachePoison(t *testing.T) {
	started := make(chan struct{})
	upstreamDone := make(chan struct{})
	upstreamFinished := make(chan struct{})
	var calls atomic.Int32

	resolver := &stubCloudResolver{
		fn: func(ctx context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			n := calls.Add(1)
			if n == 1 {
				close(started)
				<-ctx.Done()
				close(upstreamDone)
				defer close(upstreamFinished)
				// 故意返回非 nil 结果，验证已取消的上游结果不会误写入缓存
				return &domain.CloudDirectLink{
					URL:       "https://cdn.example.invalid/poison.mkv",
					ExpiresAt: time.Now().Add(10 * time.Minute),
				}, nil
			}
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.invalid/fresh.mkv",
				ExpiresAt: time.Now().Add(10 * time.Minute),
			}, nil
		},
	}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	req := domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_sf_c", UserAgent: "Player"}
	key := lc.cacheKey(req, "egress")

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())

	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)

	go func() {
		_, _, err := lc.GetOrResolve(ctx1, req, "egress")
		errCh1 <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("上游 resolver 未启动")
	}

	go func() {
		_, _, err := lc.GetOrResolve(ctx2, req, "egress")
		errCh2 <- err
	}()
	waitForFlightWaiters(t, lc, key, 2)

	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("首个调用者应返回 context.Canceled，实际=%v", err)
	}
	// 仍有 1 个等待者，上游此时不应被取消
	select {
	case <-upstreamDone:
		t.Fatalf("仍有等待者时不应取消上游")
	default:
	}

	// 最后一个等待者取消后，立即触发共享上游 flightCtx 取消
	cancel2()
	if err := <-errCh2; !errors.Is(err, context.Canceled) {
		t.Fatalf("第二个调用者应返回 context.Canceled，实际=%v", err)
	}
	select {
	case <-upstreamDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("所有等待者离开后未取消共享上游")
	}
	<-upstreamFinished

	// 确认未污染缓存，且后续新请求可正常重新解析
	lc.mu.RLock()
	entriesLen := len(lc.entries)
	lc.mu.RUnlock()
	if entriesLen != 0 {
		t.Fatalf("已取消的上游结果不应写入缓存，entries=%d", entriesLen)
	}

	link, fromCache, err := lc.GetOrResolve(context.Background(), req, "egress")
	if err != nil || fromCache || link == nil || link.URL != "https://cdn.example.invalid/fresh.mkv" {
		t.Fatalf("后续新请求应正常重新解析: link=%+v fromCache=%v err=%v", link, fromCache, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("总上游调用次数应为 2，实际=%d", got)
	}
}
