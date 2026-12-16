package mediaproxy

import (
	"bytes"
	"context"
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
