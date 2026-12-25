package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestSentinel_RateLimitCooldownResistsRecordSuccessAndBlocksNonConsumingHalfOpen(t *testing.T) {
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	s := NewSiteHealthSentinel(nil)
	s.nowFunc = func() time.Time { return now }

	// 1. 单次 429 尊重 Retry-After 并立即开启冷却，且穿插 RecordSuccess 绝不抹除冷却
	backoff := s.RecordRateLimit(context.Background(), "audiences.me", 120*time.Second, "HTTP 429")
	if backoff < 120*time.Second {
		t.Fatalf("期望退避至少 120s，实际 %v", backoff)
	}
	s.RecordSuccess("audiences.me")
	if open, until := s.IsCircuitOpen("audiences.me", true); !open || until == nil {
		t.Fatalf("RecordSuccess 不得清除未过期的 429 限流冷却: open=%v until=%v", open, until)
	}
	if limited, _ := s.WaitRateLimit(context.Background(), "audiences.me", 0, 0, 0, 0); !limited {
		t.Fatalf("WaitRateLimit 在未配 Limit* 时也必须拦截未过期的 429 冷却")
	}

	// 2. 冷却期满后恢复；再测常规熔断到期时非消费检查 IsCircuitOpen(..., false) 不得放行并发穿孔
	now = now.Add(3 * time.Minute)
	s.RecordSuccess("audiences.me")
	for i := 0; i < DefaultCircuitThreshold; i++ {
		s.RecordFailure(context.Background(), "other.test", "500", false)
	}
	// 推进时钟刚好越过冷却期 -> 此时仅 consumeHalfOpen=true 可申领唯一半开探针，false 必须保守拦住
	now = now.Add(DefaultCircuitCooldown + time.Second)
	if open, _ := s.IsCircuitOpen("other.test", false); !open {
		t.Fatalf("冷却刚到期时非消费型 IsCircuitOpen(false) 不得放行，防止并发击穿半开护栏")
	}
	if open, _ := s.IsCircuitOpen("other.test", true); open {
		t.Fatalf("冷却到期后首个消费型探针 IsCircuitOpen(true) 应获准放行")
	}
	s.ReleaseHalfOpen("other.test")
	if open, _ := s.IsCircuitOpen("other.test", false); !open {
		t.Fatalf("halfOpenPending 状态下非消费型 IsCircuitOpen(false) 必须返回 open=true")
	}
}

func TestFetchDetailSubtitle_SingleflightAndSentinelRateLimitDefense(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("Too Many Requests"))
	}))
	defer srv.Close()

	sent := NewSiteHealthSentinel(nil)
	reg := NewSpiderRegistry(srv.Client(), nil)
	reg.SetSentinel(sent)

	tor := domain.TorrentInfo{
		SiteDomain: "audiences.me",
		PageURL:    srv.URL + "/details.php?id=999",
	}

	// 6 并发回查同一详情页 -> 必须被 singleflight 合并为 1 次 HTTP，且 429 后写入负缓存与哨兵冷却
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = reg.FetchDetailSubtitle(context.Background(), tor)
		}()
	}
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("期望 6 并发同 URL 回查被 singleflight 合并为 1 次请求，实际 %d 次", got)
	}
	// 同站另一个详情页也应因哨兵 429 冷却直接被拦截，0 次新请求
	tor2 := domain.TorrentInfo{SiteDomain: "audiences.me", PageURL: srv.URL + "/details.php?id=1000"}
	if _, err := reg.FetchDetailSubtitle(context.Background(), tor2); err == nil {
		t.Fatalf("哨兵处于 429 冷却时同站其他详情页回查应被拦截")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("429 冷却期间不应再发出新详情页请求，实际总请求 %d 次", got)
	}
}

func TestSearchEngine_CategoryNormalizationAndMTorrent429Detection(t *testing.T) {
	k1 := makeSiteSearchCacheKey(&ResolvedSite{Def: SiteDefinition{Domain: "a.test"}, Runtime: RuntimeSiteConfig{ID: 1}}, "Arrival", domain.MediaTypeMovie, "402, 401", 0)
	k2 := makeSiteSearchCacheKey(&ResolvedSite{Def: SiteDefinition{Domain: "a.test"}, Runtime: RuntimeSiteConfig{ID: 1}}, "Arrival", domain.MediaTypeMovie, "401,402", 0)
	if k1 != k2 {
		t.Fatalf("无序分类字符串应归一化为同一缓存键: k1=%q k2=%q", k1, k2)
	}

	// 验证 M-Team 返回 HTTP 429 + 空 JSON `{}` 不再被误判为成功
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	reg := NewSpiderRegistry(srv.Client(), nil)
	adapter := &mtorrentAdapter{cli: srv.Client(), reg: reg}
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "m-team.cc", APIURL: srv.URL},
		Runtime: RuntimeSiteConfig{ID: 2, Name: "MT", APIKey: "k"},
	}
	_, err := adapter.Search(context.Background(), site, "Demo", domain.MediaTypeMovie, "", 0)
	if err == nil {
		t.Fatal("M-Team HTTP 429 + 空 JSON 必须返回错误，严禁静默吞错触发 RecordSuccess")
	}
	if isRL, ra := IsRateLimitError(err); !isRL || ra != 60*time.Second {
		t.Fatalf("期望识别为 429 限流并提取 Retry-After=60s，实际 isRL=%v ra=%v err=%v", isRL, ra, err)
	}
}

func TestFetchTorrent_SingleflightAnd429NegativeCache(t *testing.T) {
	ResetTorrentFetchCaches()
	defer ResetTorrentFetchCaches()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(35 * time.Millisecond)
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("rate limited"))
	}))
	defer srv.Close()

	opts := TorrentFetchOptions{
		URL:            srv.URL + "/download.php?id=555",
		SiteName:       "MockSite",
		AllowedSiteURL: srv.URL,
	}

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = FetchTorrent(context.Background(), srv.Client(), opts)
		}()
	}
	wg.Wait()

	// 第二轮立即再查同一链接应命中 429 负缓存
	_, err := FetchTorrent(context.Background(), srv.Client(), opts)
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("期望命中 429 负缓存返回 429 错误，实际 %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("5 并发 + 二轮重试应合计仅发 1 次 HTTP 请求，实际 %d 次", got)
	}
}
