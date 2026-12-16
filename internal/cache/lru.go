// Package cache 提供基于 otter/v2（自适应 W-TinyLFU）的进程内内存缓存底座、
// 泛型 TTL/按字节加权缓存与统一观测注册表，属于 L1 基础设施层，仅依赖标准库与第三方纯 Go 缓存库。
package cache

import (
	"math"
	"strings"
	"time"

	"github.com/maypok86/otter/v2"
	"github.com/maypok86/otter/v2/stats"
)

// NeverExpire 表示永不过期的缓存 TTL（otter/v2 文档约定的最大时长哨兵值）。
const NeverExpire = time.Duration(math.MaxInt64)

// Store 定义统一缓存契约（兼容历史调用与前缀批量失效）。
type Store interface {
	Get(key string) (any, bool)
	Set(key string, val any, ttl time.Duration)
	Delete(key string)
	DeleteByPrefix(prefix string) int
	Clear()
	Stats() Stats
}

// Stats 汇总缓存命中、淘汰与容量统计。
type Stats struct {
	Hits      int64 `json:"hits"`
	Misses    int64 `json:"misses"`
	Evictions int64 `json:"evictions"`
	Size      int   `json:"size"`
	Capacity  int   `json:"capacity"`
}

type ttlValue[V any] struct {
	val V
	ttl time.Duration
}

func resolveExpiryDuration(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return NeverExpire
	}
	return ttl
}

// ShardedLRU 基于 otter/v2（W-TinyLFU）提供线程安全、支持单键 TTL 与前缀批量失效的内存缓存。
// 保留原类型名与构造函数签名以保持全仓向后兼容。
type ShardedLRU struct {
	inner *otter.Cache[string, ttlValue[any]]
}

// NewShardedLRU 创建容量上限为 totalCapacity 的高性能内存缓存（底层由 otter/v2 管理并发分桶与 W-TinyLFU 淘汰）。
func NewShardedLRU(totalCapacity int, _ int) *ShardedLRU {
	if totalCapacity < 16 {
		totalCapacity = 256
	}
	initCap := totalCapacity
	if initCap > 128 {
		initCap = 128
	}
	c := otter.Must(&otter.Options[string, ttlValue[any]]{
		MaximumSize:     totalCapacity,
		InitialCapacity: initCap,
		StatsRecorder:   stats.NewCounter(),
		ExpiryCalculator: otter.ExpiryWritingFunc(func(e otter.Entry[string, ttlValue[any]]) time.Duration {
			return resolveExpiryDuration(e.Value.ttl)
		}),
	})
	return &ShardedLRU{
		inner: c,
	}
}

// Get 读取未过期的缓存值。
func (c *ShardedLRU) Get(key string) (any, bool) {
	if c == nil || c.inner == nil {
		return nil, false
	}
	ent, ok := c.inner.GetIfPresent(key)
	if !ok {
		return nil, false
	}
	return ent.val, true
}

// Set 写入缓存项；ttl <= 0 表示永不过期。
func (c *ShardedLRU) Set(key string, val any, ttl time.Duration) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.Set(key, ttlValue[any]{val: val, ttl: ttl})
}

// Delete 删除指定键。
func (c *ShardedLRU) Delete(key string) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.Invalidate(key)
}

// DeleteByPrefix 删除所有以 prefix 开头的缓存键，返回清除条数。
func (c *ShardedLRU) DeleteByPrefix(prefix string) int {
	if c == nil || c.inner == nil {
		return 0
	}
	c.inner.CleanUp()
	var keys []string
	for k := range c.inner.Keys() {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	removed := 0
	for _, k := range keys {
		if _, ok := c.inner.Invalidate(k); ok {
			removed++
		}
	}
	return removed
}

// Clear 清空全部缓存项。
func (c *ShardedLRU) Clear() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.InvalidateAll()
}

// CleanUp 立即执行挂起的淘汰与过期条目清理。
func (c *ShardedLRU) CleanUp() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.CleanUp()
}

// Close 停止后台过期清理协程（适用于优雅停机与单测回收）。
func (c *ShardedLRU) Close() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.StopAllGoroutines()
}

// Stats 返回缓存当前统计信息（常态 O(1) 无锁读，仅当估算条数超过容量上限时收敛挂起淘汰）。
func (c *ShardedLRU) Stats() Stats {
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

// AsBucket 将当前核心缓存包装为统一观测注册表的 Bucket。
func (c *ShardedLRU) AsBucket(name, label string) Bucket {
	return &FuncBucket{
		BucketName:  name,
		BucketLabel: label,
		StatsFn: func() BucketStats {
			st := c.Stats()
			return makeCountBucketStats(name, label, BackendOtterWTinyLFU, st.Size, int64(st.Capacity), st.Hits, st.Misses, st.Evictions)
		},
		CleanUpFn: c.CleanUp,
		ClearFn: func() int {
			if c == nil || c.inner == nil {
				return 0
			}
			c.inner.CleanUp()
			n := c.inner.EstimatedSize()
			c.inner.InvalidateAll()
			return n
		},
	}
}
