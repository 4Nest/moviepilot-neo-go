package cache

import (
	"math"
	"time"

	"github.com/maypok86/otter/v2"
	"github.com/maypok86/otter/v2/stats"
)

// TTLCache 提供基于 otter/v2（W-TinyLFU）的泛型按条数有界内存缓存，支持单键 TTL 与自动过期清扫。
type TTLCache[K comparable, V any] struct {
	inner *otter.Cache[K, ttlValue[V]]
}

// NewTTLCache 创建最大容量为 maxEntries 条的泛型 W-TinyLFU 缓存。
func NewTTLCache[K comparable, V any](maxEntries int) *TTLCache[K, V] {
	if maxEntries < 1 {
		maxEntries = 256
	}
	initCap := maxEntries
	if initCap > 128 {
		initCap = 128
	}
	c := otter.Must(&otter.Options[K, ttlValue[V]]{
		MaximumSize:     maxEntries,
		InitialCapacity: initCap,
		StatsRecorder:   stats.NewCounter(),
		ExpiryCalculator: otter.ExpiryWritingFunc(func(e otter.Entry[K, ttlValue[V]]) time.Duration {
			return resolveExpiryDuration(e.Value.ttl)
		}),
	})
	return &TTLCache[K, V]{inner: c}
}

// Get 读取未过期的缓存值。
func (c *TTLCache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil || c.inner == nil {
		return zero, false
	}
	ent, ok := c.inner.GetIfPresent(key)
	if !ok {
		return zero, false
	}
	return ent.val, true
}

// Set 写入缓存项；ttl <= 0 表示永不过期。
func (c *TTLCache[K, V]) Set(key K, val V, ttl time.Duration) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.Set(key, ttlValue[V]{val: val, ttl: ttl})
}

// Delete 删除指定键。
func (c *TTLCache[K, V]) Delete(key K) bool {
	if c == nil || c.inner == nil {
		return false
	}
	_, ok := c.inner.Invalidate(key)
	return ok
}

// Clear 清空全部缓存项并返回清除前的估算条目数。
func (c *TTLCache[K, V]) Clear() int {
	if c == nil || c.inner == nil {
		return 0
	}
	c.inner.CleanUp()
	n := c.inner.EstimatedSize()
	c.inner.InvalidateAll()
	return n
}

// CleanUp 立即触发挂起的淘汰与过期条目清扫。
func (c *TTLCache[K, V]) CleanUp() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.CleanUp()
}

// Len 返回当前有效条目估算数（常态 O(1)，仅超上限时收敛挂起淘汰）。
func (c *TTLCache[K, V]) Len() int {
	if c == nil || c.inner == nil {
		return 0
	}
	if c.inner.EstimatedSize() > int(c.inner.GetMaximum()) {
		c.inner.CleanUp()
	}
	return c.inner.EstimatedSize()
}

// Stats 返回缓存统计快照（常态 O(1) 无锁读，仅超上限时收敛挂起淘汰）。
func (c *TTLCache[K, V]) Stats() Stats {
	if c == nil || c.inner == nil {
		return Stats{}
	}
	maxCap := int(c.inner.GetMaximum())
	if c.inner.EstimatedSize() > maxCap {
		c.inner.CleanUp()
	}
	st := c.inner.Stats()
	return Stats{
		Hits:      int64(st.Hits),
		Misses:    int64(st.Misses),
		Evictions: int64(st.Evictions),
		Size:      c.inner.EstimatedSize(),
		Capacity:  maxCap,
	}
}

// Close 停止后台过期清扫协程。
func (c *TTLCache[K, V]) Close() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.StopAllGoroutines()
}

// AsBucket 将当前泛型缓存包装为统一观测注册表的 Bucket。
func (c *TTLCache[K, V]) AsBucket(name, label string) Bucket {
	return &FuncBucket{
		BucketName:  name,
		BucketLabel: label,
		StatsFn: func() BucketStats {
			st := c.Stats()
			return makeCountBucketStats(name, label, BackendOtterWTinyLFU, st.Size, int64(st.Capacity), st.Hits, st.Misses, st.Evictions)
		},
		CleanUpFn: c.CleanUp,
		ClearFn:   c.Clear,
	}
}

// WeightedCache 提供基于 otter/v2（W-TinyLFU）的按字节权重上限有界内存缓存，支持单键 TTL 与运行期动态调容。
type WeightedCache[K comparable, V any] struct {
	inner *otter.Cache[K, ttlValue[V]]
}

// NewWeightedCache 创建按字节权重上限 maxBytes 约束的泛型缓存；weigher 返回单条估算字节数（至少为 1）。
func NewWeightedCache[K comparable, V any](maxBytes int64, weigher func(K, V) uint32) *WeightedCache[K, V] {
	if maxBytes < 1024 {
		maxBytes = 1024
	}
	if weigher == nil {
		weigher = func(K, V) uint32 { return 1 }
	}
	c := otter.Must(&otter.Options[K, ttlValue[V]]{
		MaximumWeight: uint64(maxBytes),
		StatsRecorder: stats.NewCounter(),
		Weigher: func(k K, ent ttlValue[V]) uint32 {
			w := weigher(k, ent.val)
			if w == 0 {
				return 1
			}
			return w
		},
		ExpiryCalculator: otter.ExpiryWritingFunc(func(e otter.Entry[K, ttlValue[V]]) time.Duration {
			return resolveExpiryDuration(e.Value.ttl)
		}),
	})
	return &WeightedCache[K, V]{inner: c}
}

// ClampWeight 将任意 int64 字节估算安全夹紧到 [1, math.MaxUint32]。
func ClampWeight(bytes int64) uint32 {
	if bytes <= 0 {
		return 1
	}
	if bytes > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(bytes)
}

// Get 读取未过期的缓存值。
func (c *WeightedCache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil || c.inner == nil {
		return zero, false
	}
	ent, ok := c.inner.GetIfPresent(key)
	if !ok {
		return zero, false
	}
	return ent.val, true
}

// Set 写入缓存项；ttl <= 0 表示永不过期。
func (c *WeightedCache[K, V]) Set(key K, val V, ttl time.Duration) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.Set(key, ttlValue[V]{val: val, ttl: ttl})
}

// Delete 删除指定键。
func (c *WeightedCache[K, V]) Delete(key K) bool {
	if c == nil || c.inner == nil {
		return false
	}
	_, ok := c.inner.Invalidate(key)
	return ok
}

// Clear 清空全部缓存项并返回清除前的估算条目数。
func (c *WeightedCache[K, V]) Clear() int {
	if c == nil || c.inner == nil {
		return 0
	}
	c.inner.CleanUp()
	n := c.inner.EstimatedSize()
	c.inner.InvalidateAll()
	return n
}

// CleanUp 立即触发挂起的淘汰与过期条目清扫。
func (c *WeightedCache[K, V]) CleanUp() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.CleanUp()
}

// Len 返回当前条目估算数。
func (c *WeightedCache[K, V]) Len() int {
	if c == nil || c.inner == nil {
		return 0
	}
	if c.inner.WeightedSize() > c.inner.GetMaximum() {
		c.inner.CleanUp()
	}
	return c.inner.EstimatedSize()
}

// UsedBytes 返回当前已占用的估算字节权重（常态 O(1)，仅超限或首次写入待收敛时触发 CleanUp）。
func (c *WeightedCache[K, V]) UsedBytes() int64 {
	if c == nil || c.inner == nil {
		return 0
	}
	w := c.inner.WeightedSize()
	if w > c.inner.GetMaximum() || (w == 0 && c.inner.EstimatedSize() > 0) {
		c.inner.CleanUp()
		w = c.inner.WeightedSize()
	}
	return int64(w)
}

// MaxBytes 返回当前字节容量上限。
func (c *WeightedCache[K, V]) MaxBytes() int64 {
	if c == nil || c.inner == nil {
		return 0
	}
	return int64(c.inner.GetMaximum())
}

// SetMaxBytes 在运行期动态调整字节容量上限（超限时立即淘汰）。
func (c *WeightedCache[K, V]) SetMaxBytes(maxBytes int64) {
	if c == nil || c.inner == nil {
		return
	}
	if maxBytes < 1024 {
		maxBytes = 1024
	}
	c.inner.SetMaximum(uint64(maxBytes))
}

// Close 停止后台过期清扫协程。
func (c *WeightedCache[K, V]) Close() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.StopAllGoroutines()
}

// AsBucket 将当前按字节加权缓存包装为统一观测注册表的 Bucket。
func (c *WeightedCache[K, V]) AsBucket(name, label string) Bucket {
	return &FuncBucket{
		BucketName:  name,
		BucketLabel: label,
		StatsFn: func() BucketStats {
			if c == nil || c.inner == nil {
				return BucketStats{Name: name, Label: label, Backend: BackendOtterWTinyLFU, Weighted: true}
			}
			maxW := c.inner.GetMaximum()
			w := c.inner.WeightedSize()
			if w > maxW || (w == 0 && c.inner.EstimatedSize() > 0) {
				c.inner.CleanUp()
				w = c.inner.WeightedSize()
			}
			st := c.inner.Stats()
			return makeWeightedBucketStats(
				name,
				label,
				BackendOtterWTinyLFU,
				c.inner.EstimatedSize(),
				int64(w),
				int64(maxW),
				int64(st.Hits),
				int64(st.Misses),
				int64(st.Evictions),
			)
		},
		CleanUpFn: c.CleanUp,
		ClearFn:   c.Clear,
	}
}
