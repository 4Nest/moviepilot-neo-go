package cache

import (
	"math"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
)

const (
	// BackendOtterWTinyLFU 标识底层由 otter/v2 自适应 W-TinyLFU 驱动的内存缓存。
	BackendOtterWTinyLFU = "otter_wtinylfu"
	// BackendMemory 标识专用进程内内存缓存（如带提前续期的直链缓存）。
	BackendMemory = "memory"
)

// BucketStats 描述单个缓存分区的运行期可观测指标。
type BucketStats struct {
	Name      string  `json:"name"`
	Label     string  `json:"label"`
	Backend   string  `json:"backend"`
	Size      int     `json:"size"`
	Capacity  int64   `json:"capacity"`
	Weighted  bool    `json:"weighted"`
	UsedBytes int64   `json:"used_bytes,omitempty"`
	Hits      int64   `json:"hits"`
	Misses    int64   `json:"misses"`
	Evictions int64   `json:"evictions"`
	HitRate   float64 `json:"hit_rate"`
}

// Bucket 定义可接入全局缓存注册表的统一观测与维护契约。
type Bucket interface {
	Name() string
	Label() string
	BucketStats() BucketStats
	CleanUp()
	Clear() int
}

// FuncBucket 通过回调快速适配任意子模块缓存到 Registry。
type FuncBucket struct {
	BucketName  string
	BucketLabel string
	StatsFn     func() BucketStats
	CleanUpFn   func()
	ClearFn     func() int
}

func (f *FuncBucket) Name() string  { return f.BucketName }
func (f *FuncBucket) Label() string { return f.BucketLabel }

func (f *FuncBucket) BucketStats() BucketStats {
	if f == nil || f.StatsFn == nil {
		return BucketStats{}
	}
	return f.StatsFn()
}

func (f *FuncBucket) CleanUp() {
	if f != nil && f.CleanUpFn != nil {
		f.CleanUpFn()
	}
}

func (f *FuncBucket) Clear() int {
	if f != nil && f.ClearFn != nil {
		return f.ClearFn()
	}
	return 0
}

func computeHitRate(hits, misses int64) float64 {
	total := hits + misses
	if total <= 0 {
		return 0
	}
	return float64(hits) / float64(total)
}

func makeCountBucketStats(name, label, backend string, size int, capacity, hits, misses, evictions int64) BucketStats {
	return BucketStats{
		Name:      name,
		Label:     label,
		Backend:   backend,
		Size:      size,
		Capacity:  capacity,
		Weighted:  false,
		Hits:      hits,
		Misses:    misses,
		Evictions: evictions,
		HitRate:   computeHitRate(hits, misses),
	}
}

func makeWeightedBucketStats(name, label, backend string, size int, usedBytes, maxBytes, hits, misses, evictions int64) BucketStats {
	return BucketStats{
		Name:      name,
		Label:     label,
		Backend:   backend,
		Size:      size,
		Capacity:  maxBytes,
		Weighted:  true,
		UsedBytes: usedBytes,
		Hits:      hits,
		Misses:    misses,
		Evictions: evictions,
		HitRate:   computeHitRate(hits, misses),
	}
}

// NewMemoryBucketStats 构造专用非加权内存缓存分区的指标快照。
func NewMemoryBucketStats(name, label string, size int, capacity, hits, misses, evictions int64) BucketStats {
	return makeCountBucketStats(name, label, BackendMemory, size, capacity, hits, misses, evictions)
}

// Registry 统一管理全进程所有 L1/L2 内存缓存分区的观测、定时过期清理与按分区清理。
type Registry struct {
	mu      sync.RWMutex
	buckets map[string]Bucket
}

// NewRegistry 创建全局缓存观测注册表。
func NewRegistry() *Registry {
	return &Registry{
		buckets: make(map[string]Bucket),
	}
}

// Register 注册一个缓存分区并返回注销函数（适用于热重载组件生命周期管理）。
func (r *Registry) Register(b Bucket) func() {
	if r == nil || b == nil {
		return func() {}
	}
	name := strings.TrimSpace(b.Name())
	if name == "" {
		return func() {}
	}
	r.mu.Lock()
	r.buckets[name] = b
	r.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if cur, ok := r.buckets[name]; ok && cur == b {
				delete(r.buckets, name)
			}
			r.mu.Unlock()
		})
	}
}

// Snapshot 返回全部已注册缓存分区的有序统计快照。
func (r *Registry) Snapshot() []BucketStats {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	list := make([]Bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		list = append(list, b)
	}
	r.mu.RUnlock()

	out := make([]BucketStats, 0, len(list))
	for _, b := range list {
		out = append(out, b.BucketStats())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// CleanUpAll 对所有已注册缓存执行过期项与挂起维护清理。
func (r *Registry) CleanUpAll() {
	if r == nil {
		return
	}
	r.mu.RLock()
	list := make([]Bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		list = append(list, b)
	}
	r.mu.RUnlock()

	for _, b := range list {
		b.CleanUp()
	}
}

// ClearByName 清理指定名称的单个缓存分区。
func (r *Registry) ClearByName(name string) (int, bool) {
	if r == nil {
		return 0, false
	}
	r.mu.RLock()
	b, ok := r.buckets[strings.TrimSpace(name)]
	r.mu.RUnlock()
	if !ok {
		return 0, false
	}
	return b.Clear(), true
}

// ClearByPrefix 清理所有名称以 prefix 开头的缓存分区。
func (r *Registry) ClearByPrefix(prefix string) int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	var matched []Bucket
	for name, b := range r.buckets {
		if strings.HasPrefix(name, prefix) {
			matched = append(matched, b)
		}
	}
	r.mu.RUnlock()

	removed := 0
	for _, b := range matched {
		removed += b.Clear()
	}
	return removed
}

// ClearAll 清空所有已注册缓存分区并返回移除条目总数。
func (r *Registry) ClearAll() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	list := make([]Bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		list = append(list, b)
	}
	r.mu.RUnlock()

	removed := 0
	for _, b := range list {
		removed += b.Clear()
	}
	return removed
}

// EffectiveMemoryBudget 根据当前进程 GOMEMLIMIT（runtime/debug.SetMemoryLimit(-1)）自适应收敛默认缓存字节预算：
// - 未设置 GOMEMLIMIT 时保持 defaultBytes；
// - 设置了 GOMEMLIMIT 时按 limit * memLimitFraction 封顶（但不低于 minBytes，且不超过 defaultBytes）。
func EffectiveMemoryBudget(defaultBytes int64, memLimitFraction float64, minBytes int64) int64 {
	return effectiveMemoryBudgetForLimit(defaultBytes, memLimitFraction, minBytes, debug.SetMemoryLimit(-1))
}

func effectiveMemoryBudgetForLimit(defaultBytes int64, memLimitFraction float64, minBytes int64, memLimit int64) int64 {
	if defaultBytes <= 0 {
		return minBytes
	}
	if memLimit <= 0 || memLimit == math.MaxInt64 || math.IsNaN(memLimitFraction) || math.IsInf(memLimitFraction, 0) || memLimitFraction <= 0 || memLimitFraction >= 1 {
		return defaultBytes
	}
	scaled := int64(float64(memLimit) * memLimitFraction)
	if scaled < minBytes {
		scaled = minBytes
	}
	if scaled > defaultBytes {
		return defaultBytes
	}
	return scaled
}
