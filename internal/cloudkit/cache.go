package cloudkit

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// DoSingleflightDetached 执行与首个调用方 ctx 解耦的 singleflight：
// 防止首个调用方取消请求时连带中断同 key 的其他并发等待者，同时调用方自身仍通过 select 立即响应 ctx.Done()。
func DoSingleflightDetached(
	ctx context.Context,
	sf *singleflight.Group,
	key string,
	timeout time.Duration,
	fn func(sfCtx context.Context) (any, error),
) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ch := sf.DoChan(key, func() (any, error) {
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		return fn(sfCtx)
	})
	select {
	case res := <-ch:
		return res.Val, res.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type linkCacheEntry struct {
	link      domain.CloudDirectLink
	credGen   uint64
	expiresAt time.Time
	refreshAt time.Time
}

// LinkCache 提供按 credGen 隔离、带容量上限驱逐与提前刷新窗口的直链内存缓存。
type LinkCache struct {
	mu           sync.RWMutex
	maxEntries   int
	refreshAhead time.Duration
	nowFn        func() time.Time
	entries      map[string]linkCacheEntry
}

// NewLinkCache 创建直链缓存。maxEntries <= 0 默认 2048；refreshAhead <= 0 默认 30s。
func NewLinkCache(maxEntries int, refreshAhead time.Duration) *LinkCache {
	if maxEntries <= 0 {
		maxEntries = 2048
	}
	if refreshAhead <= 0 {
		refreshAhead = 30 * time.Second
	}
	return &LinkCache{
		maxEntries:   maxEntries,
		refreshAhead: refreshAhead,
		entries:      make(map[string]linkCacheEntry),
	}
}

// SetNowFunc 注入时钟函数（仅用于单元测试）。
func (c *LinkCache) SetNowFunc(fn func() time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.nowFn = fn
	c.mu.Unlock()
}

func (c *LinkCache) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// Get 获取有效直链缓存。allowNearExpiry=true 允许在临期但未真正过期时作为降级兜底返回。
func (c *LinkCache) Get(key string, credGen uint64, allowNearExpiry bool) (*domain.CloudDirectLink, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	now := c.now()
	c.mu.RLock()
	ent, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if ent.credGen != credGen || !now.Before(ent.expiresAt) {
		// CK-16: 滞后旧 credGen 查询仅允许淘汰更老代际或已过期的条目，严禁误删新账号刚写入的有效缓存
		if ent.credGen < credGen || !now.Before(ent.expiresAt) {
			c.mu.Lock()
			if cur, exists := c.entries[key]; exists && (cur.credGen < credGen || !now.Before(cur.expiresAt)) {
				delete(c.entries, key)
			}
			c.mu.Unlock()
		}
		return nil, false
	}
	if !allowNearExpiry && !ent.refreshAt.IsZero() && !now.Before(ent.refreshAt) {
		return nil, false
	}
	cp := ent.link
	cp.FromCache = true
	return &cp, true
}

// Put 写入直链缓存，自动淘汰过期条目并在超容时驱逐最早过期的条目。
func (c *LinkCache) Put(key string, credGen uint64, link domain.CloudDirectLink) {
	if c == nil || key == "" {
		return
	}
	now := c.now()
	exp := link.ExpiresAt
	if !exp.After(now) {
		return
	}
	refreshAt := exp.Add(-c.refreshAhead)
	if !refreshAt.After(now) {
		// 极短有效期直链保留到实际过期时间，避免每次请求都被判临期击穿缓存
		refreshAt = exp
	}

	c.mu.Lock()
	if len(c.entries) >= c.maxEntries {
		for k, v := range c.entries {
			if v.credGen != credGen || !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= c.maxEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
				}
			}
			if oldestKey == "" {
				break
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = linkCacheEntry{
		link:      link,
		credGen:   credGen,
		expiresAt: exp,
		refreshAt: refreshAt,
	}
	c.mu.Unlock()
}

// Delete 精确删除一个或多个直链缓存键（用于删除/移动/覆写后定点失效，避免全盘清缓存）。
func (c *LinkCache) Delete(keys ...string) {
	if c == nil || len(keys) == 0 {
		return
	}
	c.mu.Lock()
	for _, k := range keys {
		delete(c.entries, k)
	}
	c.mu.Unlock()
}

// Clear 清空全部直链缓存（仅在登出/切号时调用）。
func (c *LinkCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[string]linkCacheEntry)
	c.mu.Unlock()
}

// Len 返回当前缓存条目数。
func (c *LinkCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}

// QuotaCache 提供带 TTL、credGen + invGen 双代际隔离与 DetachedSingleflight 的泛型配额缓存，防止前端/状态轮询高频打穿上游与在途旧请求回填。
type QuotaCache[T any] struct {
	mu      sync.RWMutex
	ttl     time.Duration
	val     T
	hasVal  bool
	credGen uint64
	invGen  uint64
	expAt   time.Time
	nowFn   func() time.Time
	sf      singleflight.Group
}

// NewQuotaCache 创建配额缓存，ttl <= 0 默认 60s。
func NewQuotaCache[T any](ttl time.Duration) *QuotaCache[T] {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &QuotaCache[T]{ttl: ttl}
}

// GetOrFetch 优先返回未过期且 credGen 匹配的缓存，否则通过按 (credGen, invGen) 隔离的单飞拉取并回填缓存。
func (q *QuotaCache[T]) GetOrFetch(ctx context.Context, credGen uint64, fetch func(context.Context) (T, error)) (T, error) {
	var zero T
	if q == nil {
		return fetch(ctx)
	}
	now := q.now()
	q.mu.RLock()
	startInvGen := q.invGen
	if q.hasVal && q.credGen == credGen && now.Before(q.expAt) {
		v := q.val
		q.mu.RUnlock()
		return v, nil
	}
	q.mu.RUnlock()

	key := "quota:" + strconv.FormatUint(credGen, 10) + ":" + strconv.FormatUint(startInvGen, 10)
	raw, err := DoSingleflightDetached(ctx, &q.sf, key, 15*time.Second, func(sfCtx context.Context) (any, error) {
		n := q.now()
		q.mu.RLock()
		if q.hasVal && q.credGen == credGen && q.invGen == startInvGen && n.Before(q.expAt) {
			v := q.val
			q.mu.RUnlock()
			return v, nil
		}
		q.mu.RUnlock()

		fetched, ferr := fetch(sfCtx)
		if ferr != nil {
			return nil, ferr
		}
		// CK-13: 回写前校验期间未触发 Invalidate()，防止在途旧配额覆盖新状态并锁死 60s TTL
		q.mu.Lock()
		if q.invGen == startInvGen {
			q.val = fetched
			q.hasVal = true
			q.credGen = credGen
			q.expAt = q.now().Add(q.ttl)
		}
		q.mu.Unlock()
		return fetched, nil
	})
	if err != nil {
		return zero, err
	}
	v, _ := raw.(T)
	return v, nil
}

// Invalidate 立即递增失效代际并清空配额缓存（切号、上传或删除完成后调用）。
func (q *QuotaCache[T]) Invalidate() {
	if q == nil {
		return
	}
	q.mu.Lock()
	var zero T
	q.val = zero
	q.hasVal = false
	q.invGen++
	q.expAt = time.Time{}
	q.mu.Unlock()
}

func (q *QuotaCache[T]) now() time.Time {
	if q != nil && q.nowFn != nil {
		return q.nowFn()
	}
	return time.Now()
}

// InferSignedURLExpiry 统一解析 OSS/CDN 签名下载直链的真实过期时间：
// 支持 x-oss-expires(+x-oss-date)、Expires/expires/e/t（秒或毫秒时间戳），
// 并根据剩余时长预留安全提前刷新窗口，同时受 maxTTL 上限约束。
func InferSignedURLExpiry(rawURL string, now time.Time, defaultTTL, maxTTL time.Duration) time.Time {
	if defaultTTL <= 0 {
		defaultTTL = 20 * time.Minute
	}
	if maxTTL <= 0 {
		maxTTL = 90 * time.Minute
	}
	fallbackExp := now.Add(defaultTTL)
	maxExp := now.Add(maxTTL)

	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return fallbackExp
	}
	q := u.Query()
	var ossDate time.Time
	for k, vals := range q {
		if strings.EqualFold(k, "x-oss-date") && len(vals) > 0 {
			if parsed, perr := time.Parse("20060102T150405Z", strings.TrimSpace(vals[0])); perr == nil {
				ossDate = parsed
				break
			}
		}
	}

	var matchedExp time.Time
	found := false
	for _, targetKey := range []string{"x-oss-expires", "expires", "e", "t"} {
		for k, vals := range q {
			if !strings.EqualFold(k, targetKey) || len(vals) == 0 {
				continue
			}
			raw := strings.TrimSpace(vals[0])
			if raw == "" {
				continue
			}
			n, perr := strconv.ParseInt(raw, 10, 64)
			if perr != nil || n <= 0 {
				continue
			}
			if n > 1e12 {
				n /= 1000
			}
			if n > 1_000_000_000 && n < 4_102_444_800 {
				matchedExp = time.Unix(n, 0)
				found = true
				break
			}
			if strings.EqualFold(targetKey, "x-oss-expires") && n <= 7*24*3600 {
				base := now
				if !ossDate.IsZero() {
					base = ossDate
				}
				matchedExp = base.Add(time.Duration(n) * time.Second)
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		return fallbackExp
	}

	rem := matchedExp.Sub(now)
	var effective time.Time
	switch {
	case rem <= 0:
		effective = matchedExp
	case rem > 2*time.Minute:
		effective = matchedExp.Add(-30 * time.Second)
	case rem > 10*time.Second:
		effective = matchedExp.Add(-2 * time.Second)
	default:
		effective = matchedExp
	}
	if effective.After(maxExp) {
		return maxExp
	}
	return effective
}
