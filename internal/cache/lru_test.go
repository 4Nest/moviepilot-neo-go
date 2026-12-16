package cache_test

import (
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
)

func TestShardedLRU(t *testing.T) {
	c := cache.NewShardedLRU(64, 4)
	defer c.Close()

	c.Set("k1", "v1", 0)
	if v, ok := c.Get("k1"); !ok || v != "v1" {
		t.Fatalf("期望命中 k1=v1，实际 v=%v ok=%v", v, ok)
	}

	c.Set("exp", "soon", 60*time.Millisecond)
	if v, ok := c.Get("exp"); !ok || v != "soon" {
		t.Fatalf("短 TTL 键写入后应立即可命中，实际 ok=%v v=%v", ok, v)
	}
	time.Sleep(95 * time.Millisecond)
	if _, ok := c.Get("exp"); ok {
		t.Fatalf("过期键不应命中")
	}

	c.Set("strm:a", 1, 0)
	c.Set("strm:b", 2, 0)
	c.Set("other:c", 3, 0)
	if n := c.DeleteByPrefix("strm:"); n != 2 {
		t.Fatalf("前缀删除数量错误: got=%d", n)
	}
	if _, ok := c.Get("other:c"); !ok {
		t.Fatalf("不匹配前缀的键不应被误删")
	}

	// 并发读写与淘汰压测（配合 -race 检测数据竞争）
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := fmt.Sprintf("g%d:k%d", id, i)
				c.Set(key, i, time.Minute)
				c.Get(key)
			}
		}(g)
	}
	wg.Wait()

	st := c.Stats()
	if st.Size > st.Capacity || st.Evictions == 0 {
		t.Fatalf("LRU 淘汰异常: %+v", st)
	}
}

func TestTTLCache_WTinyLFUAndTTL(t *testing.T) {
	c := cache.NewTTLCache[string, int](16)
	defer c.Close()

	c.Set("hot", 42, time.Hour)
	c.Set("seed", 1, time.Hour) // 将 hot 从 window 推进 probation
	c.CleanUp()
	// 在 probation 中命中 hot，将其晋升至 W-TinyLFU protected 区
	for i := 0; i < 4; i++ {
		if v, ok := c.Get("hot"); !ok || v != 42 {
			t.Fatalf("热点键读取失败: ok=%v v=%d", ok, v)
		}
	}
	c.CleanUp()
	for i := 0; i < 64; i++ {
		c.Set(fmt.Sprintf("cold-%d", i), i, time.Hour)
	}
	c.CleanUp()

	st := c.Stats()
	if st.Size == 0 || st.Size > 16 || st.Evictions == 0 {
		t.Fatalf("W-TinyLFU 淘汰状态异常: %+v", st)
	}
	if v, ok := c.Get("hot"); !ok || v != 42 {
		t.Fatalf("W-TinyLFU 应保留高频热点键 hot，实际 ok=%v v=%d", ok, v)
	}

	// 在独立空缓存上验证短 TTL 先命中后过期（防被满容淘汰掩盖）
	ttlC := cache.NewTTLCache[string, int](16)
	defer ttlC.Close()
	ttlC.Set("ephemeral", 7, 60*time.Millisecond)
	if v, ok := ttlC.Get("ephemeral"); !ok || v != 7 {
		t.Fatalf("ephemeral 写入后应立即可命中，实际 ok=%v v=%d", ok, v)
	}
	time.Sleep(95 * time.Millisecond)
	if _, ok := ttlC.Get("ephemeral"); ok {
		t.Fatalf("过期键 ephemeral 不应命中")
	}
}

func TestWeightedCache_ByteBudgetAndDynamicResize(t *testing.T) {
	if got := cache.ClampWeight(-5); got != 1 {
		t.Fatalf("ClampWeight(-5) 期望 1，实际 %d", got)
	}
	if got := cache.ClampWeight(0); got != 1 {
		t.Fatalf("ClampWeight(0) 期望 1，实际 %d", got)
	}
	if got := cache.ClampWeight(int64(math.MaxUint32) + 100); got != math.MaxUint32 {
		t.Fatalf("ClampWeight 溢出夹紧失败: %d", got)
	}

	wc := cache.NewWeightedCache[string, []byte](4096, func(k string, v []byte) uint32 {
		return cache.ClampWeight(int64(len(k) + len(v)))
	})
	defer wc.Close()

	for i := 0; i < 20; i++ {
		payload := make([]byte, 512)
		payload[0] = byte(i)
		wc.Set(fmt.Sprintf("img-%02d", i), payload, time.Hour)
	}
	wc.CleanUp()

	used := wc.UsedBytes()
	st := wc.AsBucket("w", "w").BucketStats()
	if used <= 0 || used > 4096 || st.Evictions == 0 {
		t.Fatalf("加权缓存字节预算/淘汰异常: used=%d max=%d stats=%+v", used, wc.MaxBytes(), st)
	}

	wc.SetMaxBytes(2048)
	wc.CleanUp()
	if used2 := wc.UsedBytes(); used2 <= 0 || used2 > 2048 {
		t.Fatalf("动态调容后字节预算异常: used=%d max=%d", used2, wc.MaxBytes())
	}

	wc.Set("short", make([]byte, 64), 60*time.Millisecond)
	if _, ok := wc.Get("short"); !ok {
		t.Fatalf("加权缓存短 TTL 键写入后应立即可命中")
	}
	time.Sleep(95 * time.Millisecond)
	if _, ok := wc.Get("short"); ok {
		t.Fatalf("加权缓存短 TTL 键过期后不应命中")
	}
}

func TestRegistryAndEffectiveMemoryBudget(t *testing.T) {
	reg := cache.NewRegistry()
	core := cache.NewShardedLRU(32, 4)
	defer core.Close()
	wc := cache.NewWeightedCache[string, []byte](8192, func(k string, v []byte) uint32 {
		return cache.ClampWeight(int64(len(k) + len(v)))
	})
	defer wc.Close()

	unregCore := reg.Register(core.AsBucket("core", "通用缓存"))
	unregImg := reg.Register(wc.AsBucket("mediaproxy:images", "图片边缘缓存"))

	core.Set("a", 1, time.Minute)
	_, _ = core.Get("a")
	wc.Set("img1", make([]byte, 1024), time.Minute)
	_, _ = wc.Get("img1")

	snap := reg.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("期望 2 个分区，实际 %d", len(snap))
	}
	if snap[0].Name != "core" || snap[0].Hits < 1 || snap[0].Backend != cache.BackendOtterWTinyLFU {
		t.Fatalf("core 分区指标异常: %+v", snap[0])
	}
	if snap[1].Name != "mediaproxy:images" || !snap[1].Weighted || snap[1].UsedBytes < 1024 {
		t.Fatalf("images 分区指标异常: %+v", snap[1])
	}

	reg.CleanUpAll()
	if removed := reg.ClearByPrefix("mediaproxy:"); removed != 1 {
		t.Fatalf("按前缀清理 mediaproxy: 期望 1，实际 %d", removed)
	}
	if _, ok := core.Get("a"); !ok {
		t.Fatalf("清理 mediaproxy: 不应影响 core")
	}

	// 同名替换时，旧注销函数不得误删新注册的 bucket
	wcNew := cache.NewWeightedCache[string, []byte](8192, func(k string, v []byte) uint32 {
		return cache.ClampWeight(int64(len(k) + len(v)))
	})
	defer wcNew.Close()
	unregImgNew := reg.Register(wcNew.AsBucket("mediaproxy:images", "图片边缘缓存-新"))
	unregImg() // 旧注销应为 no-op
	if len(reg.Snapshot()) != 2 {
		t.Fatalf("旧注销函数误删了同名新分区: %+v", reg.Snapshot())
	}
	unregImgNew()
	if len(reg.Snapshot()) != 1 {
		t.Fatalf("新注销后期望剩 1 个分区，实际 %d", len(reg.Snapshot()))
	}

	// ClearByName / ClearAll
	if _, ok := reg.ClearByName("missing"); ok {
		t.Fatalf("清理不存在的分区不应返回 matched=true")
	}
	if n, ok := reg.ClearByName("core"); !ok || n != 1 {
		t.Fatalf("ClearByName(core) 期望 ok=true n=1，实际 ok=%v n=%d", ok, n)
	}
	core.Set("b", 2, time.Minute)
	if n := reg.ClearAll(); n != 1 {
		t.Fatalf("ClearAll 期望 1，实际 %d", n)
	}
	unregCore()

	// 并发注册/注销/快照压测
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				b := &cache.FuncBucket{
					BucketName:  fmt.Sprintf("b-%d", id%3),
					BucketLabel: "test",
					StatsFn:     func() cache.BucketStats { return cache.BucketStats{Name: fmt.Sprintf("b-%d", id%3)} },
				}
				u := reg.Register(b)
				_ = reg.Snapshot()
				reg.CleanUpAll()
				u()
			}
		}(g)
	}
	wg.Wait()

	if got := cache.EffectiveMemoryBudget(128<<20, 0.125, 16<<20); got <= 0 || got > 128<<20 {
		t.Fatalf("EffectiveMemoryBudget 返回非法值: %d", got)
	}
	if cache.NeverExpire != time.Duration(math.MaxInt64) {
		t.Fatalf("NeverExpire 哨兵值异常")
	}
}
