package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	torrentFetchNegRateLimitTTL = 5 * time.Minute
	torrentFetchNegInvalidTTL   = 10 * time.Minute
	torrentFetchNegOtherTTL     = 90 * time.Second
	torrentFetchMaxCacheEntries = 512
)

type torrentFetchCacheEntry struct {
	res       *TorrentFetchResult
	err       error
	expiresAt time.Time
}

type torrentFetchFlight struct {
	done chan struct{}
	res  *TorrentFetchResult
	err  error
}

var (
	torrentFetchSentinelMu sync.RWMutex
	torrentFetchSentinel   *SiteHealthSentinel

	torrentFetchCacheMu sync.RWMutex
	torrentFetchCache   = make(map[string]torrentFetchCacheEntry)

	torrentFetchSFMu    sync.Mutex
	torrentFetchFlights = make(map[string]*torrentFetchFlight)
)

// SetTorrentFetchSentinel 绑定全局站点健康哨兵，使 .torrent 拉取与 genDlToken 换票共享 429 冷却与熔断防线。
func SetTorrentFetchSentinel(s *SiteHealthSentinel) {
	torrentFetchSentinelMu.Lock()
	torrentFetchSentinel = s
	torrentFetchSentinelMu.Unlock()
}

func getTorrentFetchSentinel() *SiteHealthSentinel {
	torrentFetchSentinelMu.RLock()
	s := torrentFetchSentinel
	torrentFetchSentinelMu.RUnlock()
	return s
}

// ResetTorrentFetchCaches 清空进程级种子预取缓存（供单元测试隔离使用）。
func ResetTorrentFetchCaches() {
	torrentFetchCacheMu.Lock()
	torrentFetchCache = make(map[string]torrentFetchCacheEntry)
	torrentFetchCacheMu.Unlock()
}

func cloneTorrentFetchResult(src *TorrentFetchResult) *TorrentFetchResult {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.TorrentBytes) > 0 {
		cp.TorrentBytes = append([]byte(nil), src.TorrentBytes...)
	}
	return &cp
}

func buildTorrentFetchCacheKey(rawURI string, opts TorrentFetchOptions) string {
	// 仅对相同 URL + 凭据摘要 + ValidateBencode 标志复用缓存，避免跨账号/跨校验级别串扰
	credSum := sha256.Sum256([]byte(strings.TrimSpace(opts.APIKey) + "|" + strings.TrimSpace(opts.Cookie)))
	return fmt.Sprintf("%s|%v|%s", strings.TrimSpace(rawURI), opts.ValidateTorrent != nil, hex.EncodeToString(credSum[:8]))
}

func resolveTorrentFetchDomain(rawURI string, opts TorrentFetchOptions) string {
	if u, err := url.Parse(strings.TrimSpace(rawURI)); err == nil && u != nil && u.Hostname() != "" {
		return NormalizeDomain(u.Hostname())
	}
	if opts.Referer != "" {
		if u, err := url.Parse(strings.TrimSpace(opts.Referer)); err == nil && u != nil && u.Hostname() != "" {
			return NormalizeDomain(u.Hostname())
		}
	}
	return ""
}

func fetchTorrentWithGuard(
	ctx context.Context,
	baseClient *http.Client,
	opts TorrentFetchOptions,
	fetchFn func(context.Context, *http.Client, TorrentFetchOptions) (*TorrentFetchResult, error),
) (*TorrentFetchResult, error) {
	rawURI := strings.TrimSpace(opts.URL)
	if rawURI == "" {
		return nil, errors.New("种子下载链接为空")
	}
	if strings.HasPrefix(strings.ToLower(rawURI), "magnet:") {
		return &TorrentFetchResult{Magnet: rawURI}, nil
	}

	cacheKey := buildTorrentFetchCacheKey(rawURI, opts)
	now := time.Now()
	torrentFetchCacheMu.RLock()
	if ent, ok := torrentFetchCache[cacheKey]; ok && now.Before(ent.expiresAt) {
		torrentFetchCacheMu.RUnlock()
		return cloneTorrentFetchResult(ent.res), ent.err
	}
	torrentFetchCacheMu.RUnlock()

	// 同 URL 并发 singleflight 合并（防多订阅/并发 worker 重复换票与重复拉取）
	torrentFetchSFMu.Lock()
	if fl, inFlight := torrentFetchFlights[cacheKey]; inFlight {
		torrentFetchSFMu.Unlock()
		select {
		case <-fl.done:
			return cloneTorrentFetchResult(fl.res), fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &torrentFetchFlight{done: make(chan struct{})}
	torrentFetchFlights[cacheKey] = fl
	torrentFetchSFMu.Unlock()

	var (
		res *TorrentFetchResult
		err error
	)
	defer func() {
		fl.res = cloneTorrentFetchResult(res)
		fl.err = err
		close(fl.done)
		torrentFetchSFMu.Lock()
		if torrentFetchFlights[cacheKey] == fl {
			delete(torrentFetchFlights, cacheKey)
		}
		torrentFetchSFMu.Unlock()
	}()

	// 二次查缓存
	now = time.Now()
	torrentFetchCacheMu.RLock()
	if ent, ok := torrentFetchCache[cacheKey]; ok && now.Before(ent.expiresAt) {
		torrentFetchCacheMu.RUnlock()
		res = cloneTorrentFetchResult(ent.res)
		err = ent.err
		return res, err
	}
	torrentFetchCacheMu.RUnlock()

	// 联动站点哨兵 429 冷却（仅当该域名处于 429 冷却期时直接拦截，避免预检/换票打穿 429 防线）
	dom := resolveTorrentFetchDomain(rawURI, opts)
	sent := getTorrentFetchSentinel()
	if sent != nil && dom != "" {
		if rlActive, _ := sent.RateLimitedUntil(dom); rlActive {
			err = &HTTPStatusError{
				StatusCode: http.StatusTooManyRequests,
				Message:    fmt.Sprintf("站点[%s]处于 HTTP 429 限流冷却中，暂缓种子/换票拉取", dom),
			}
			return nil, err
		}
	}

	res, err = fetchFn(ctx, baseClient, opts)
	now = time.Now()
	if err == nil && res != nil {
		// 成功结果由本次 singleflight 共享并由调用方（如预检 prefetchedBytes）就地复用；
		// 不跨轮长期缓存成功字节，避免远端权限/内容变化后返回陈旧缓存，同时清除该 key 历史负缓存。
		torrentFetchCacheMu.Lock()
		delete(torrentFetchCache, cacheKey)
		torrentFetchCacheMu.Unlock()
		return res, nil
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		if isRL, ra := IsRateLimitError(err); isRL {
			negTTL := torrentFetchNegRateLimitTTL
			if sent != nil && dom != "" {
				if backoff := sent.RecordRateLimit(context.WithoutCancel(ctx), dom, ra, err.Error()); backoff > negTTL {
					negTTL = backoff
				}
			} else if ra > negTTL {
				negTTL = ra
			}
			torrentFetchCacheMu.Lock()
			pruneTorrentFetchCacheLocked(now)
			torrentFetchCache[cacheKey] = torrentFetchCacheEntry{
				err:       err,
				expiresAt: now.Add(negTTL),
			}
			torrentFetchCacheMu.Unlock()
		} else if errors.Is(err, ErrTorrentInvalidContent) || errors.Is(err, ErrTorrentNotBencodeHTML) {
			torrentFetchCacheMu.Lock()
			pruneTorrentFetchCacheLocked(now)
			torrentFetchCache[cacheKey] = torrentFetchCacheEntry{
				err:       err,
				expiresAt: now.Add(torrentFetchNegInvalidTTL),
			}
			torrentFetchCacheMu.Unlock()
		} else {
			var httpErr *HTTPStatusError
			if errors.As(err, &httpErr) && httpErr.StatusCode >= 500 {
				torrentFetchCacheMu.Lock()
				pruneTorrentFetchCacheLocked(now)
				torrentFetchCache[cacheKey] = torrentFetchCacheEntry{
					err:       err,
					expiresAt: now.Add(torrentFetchNegOtherTTL),
				}
				torrentFetchCacheMu.Unlock()
			}
		}
	}
	return res, err
}

func pruneTorrentFetchCacheLocked(now time.Time) {
	if len(torrentFetchCache) < torrentFetchMaxCacheEntries {
		return
	}
	for k, v := range torrentFetchCache {
		if now.After(v.expiresAt) {
			delete(torrentFetchCache, k)
		}
	}
	if len(torrentFetchCache) >= torrentFetchMaxCacheEntries {
		torrentFetchCache = make(map[string]torrentFetchCacheEntry)
	}
}
