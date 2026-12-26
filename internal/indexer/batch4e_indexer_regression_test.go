package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch4EConfigStore struct {
	mu   sync.Mutex
	data map[string]any
}

func (s *batch4EConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *batch4EConfigStore) SetConfig(_ context.Context, key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]any)
	}
	s.data[key] = value
	return nil
}

func (s *batch4EConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]any, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out, nil
}

func pickNeutralAuthSiteForTest(t *testing.T, reg *BundleRegistry) (string, FlexStringMap, string) {
	t.Helper()
	keys := reg.SortedAuthSiteKeys()
	if len(keys) == 0 {
		t.Fatal("sites bundle has no auth sites")
	}
	authSites := reg.GetAuthSites()
	for _, k := range keys {
		spec := authSites[k]
		if len(spec.Params) == 0 {
			continue
		}
		params := make(FlexStringMap, len(spec.Params))
		var mutKey string
		for pk := range spec.Params {
			params[pk] = "sim-val-" + pk
			if mutKey == "" || strings.Contains(strings.ToLower(pk), "key") || strings.Contains(strings.ToLower(pk), "token") {
				mutKey = pk
			}
		}
		if mutKey != "" {
			return k, params, mutKey
		}
	}
	t.Fatal("no suitable auth site spec found")
	return "", nil, ""
}

// H20-R15-02: 并发交错的过期 Reverify 不得覆写或降级 Authenticate 已写入的新认证状态与票据。
func TestBatch4E_SiteAuthEpochPreventsStaleReverifyDowngrade(t *testing.T) {
	ctx := context.Background()
	reg, err := NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry: %v", err)
	}
	siteKey, baseParams, secretField := pickNeutralAuthSiteForTest(t, reg)
	store := &batch4EConfigStore{}

	reverifyStarted := make(chan struct{})
	releaseOldReverify := make(chan struct{})
	var phase atomic.Int32

	mgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "batch4e-auth-secret",
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, params map[string]string) (AuthDiagCode, string) {
			if phase.Load() == 1 && params[secretField] == "old-revoked-secret" {
				close(reverifyStarted)
				<-releaseOldReverify
				return DiagInvalidCredentials, "old credentials revoked"
			}
			if params[secretField] == "new-valid-secret" || params[secretField] == "init-valid-secret" {
				return DiagOK, "ok"
			}
			return DiagInvalidCredentials, "invalid"
		},
	})

	cloneParams := func(secret string) FlexStringMap {
		cp := make(FlexStringMap, len(baseParams))
		for k, v := range baseParams {
			cp[k] = v
		}
		cp[secretField] = secret
		return cp
	}

	initRes := mgr.Authenticate(ctx, UserSiteAuthParams{
		Site:   siteKey,
		Params: cloneParams("init-valid-secret"),
	})
	if !initRes.Success || initRes.AuthLevel != 2 {
		t.Fatalf("initial auth failed: %+v", initRes)
	}
	if err := mgr.saveStoredParams(ctx, UserSiteAuthParams{
		Site:   siteKey,
		Params: cloneParams("old-revoked-secret"),
	}); err != nil {
		t.Fatalf("saveStoredParams: %v", err)
	}

	phase.Store(1)
	reverifyDone := make(chan AuthResult, 1)
	go func() {
		res, _ := mgr.Reverify(ctx)
		reverifyDone <- res
	}()

	select {
	case <-reverifyStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stale Reverify to start")
	}

	newRes := mgr.Authenticate(ctx, UserSiteAuthParams{
		Site:   siteKey,
		Params: cloneParams("new-valid-secret"),
	})
	if !newRes.Success || newRes.AuthLevel != 2 {
		t.Fatalf("new Authenticate failed: %+v", newRes)
	}

	close(releaseOldReverify)
	staleRes := <-reverifyDone

	if staleRes.AuthLevel != 2 || !staleRes.Success {
		t.Fatalf("stale Reverify should return preserved auth_level=2, got %+v", staleRes)
	}
	if mgr.AuthLevel(ctx) != 2 || !mgr.Status().Authenticated {
		t.Fatalf("stale Reverify downgraded new auth state: level=%d status=%+v", mgr.AuthLevel(ctx), mgr.Status())
	}
	if mgr.Status().GraceUntil == nil {
		t.Fatalf("expected valid receipt preserved after stale Reverify")
	}
}

// H20-R15-03: 权威体积字段（torznab:attr size / <size> / <contentLength> / 标题体积）优先覆盖 <enclosure length> 占位小值。
func TestBatch4E_RSSAuthoritativeSizeOverridesEnclosurePlaceholder(t *testing.T) {
	site := &ResolvedSite{
		Def:     SiteDefinition{Name: "SimTracker", Domain: "sim.example.com"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "SimTracker", Domain: "sim.example.com"},
	}

	t.Run("torznab_attr_and_size_override_placeholder", func(t *testing.T) {
		const feed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>Sim Torznab</title>
    <item>
      <title>Demo.Movie.2026.2160p.BluRay.REMUX.HEVC-SIM [10.00 GB]</title>
      <link>https://sim.example.com/details.php?id=101</link>
      <enclosure url="https://sim.example.com/download.php?id=101" length="1" type="application/x-bittorrent" />
      <torznab:attr name="size" value="10737418240" />
      <torznab:attr name="seeders" value="42" />
    </item>
  </channel>
</rss>`
		items, err := ParseRSSStreamWithURL(strings.NewReader(feed), site, "https://sim.example.com/rss.php?isize=1")
		if err != nil || len(items) != 1 {
			t.Fatalf("ParseRSSStreamWithURL failed: len=%d err=%v", len(items), err)
		}
		if items[0].Size != 10737418240 {
			t.Fatalf("expected authoritative torznab size 10737418240, got %d", items[0].Size)
		}
	})

	t.Run("size_tag_overrides_placeholder", func(t *testing.T) {
		const feed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Demo.Show.S01E01.1080p-SIM</title>
      <enclosure url="https://sim.example.com/dl/202" length="32768" type="application/x-bittorrent" />
      <size>4294967296</size>
    </item>
  </channel>
</rss>`
		items, err := ParseRSSStreamWithURL(strings.NewReader(feed), site, "https://sim.example.com/rss.php")
		if err != nil || len(items) != 1 {
			t.Fatalf("ParseRSSStreamWithURL failed: len=%d err=%v", len(items), err)
		}
		if items[0].Size != 4294967296 {
			t.Fatalf("expected <size> 4294967296 to override enclosure placeholder, got %d", items[0].Size)
		}
	})

	t.Run("title_size_overrides_small_enclosure_placeholder", func(t *testing.T) {
		const feed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Demo.Movie.2026.1080p.WEB-DL-SIM [8.00 GB]</title>
      <enclosure url="https://sim.example.com/dl/303" length="1" type="application/x-bittorrent" />
    </item>
  </channel>
</rss>`
		items, err := ParseRSSStreamWithURL(strings.NewReader(feed), site, "https://sim.example.com/rss.php?isize=1")
		if err != nil || len(items) != 1 {
			t.Fatalf("ParseRSSStreamWithURL failed: len=%d err=%v", len(items), err)
		}
		if items[0].Size < 8*1024*1024*1024-1024 {
			t.Fatalf("expected title size ~8GB to override 1B enclosure placeholder, got %d", items[0].Size)
		}
	})

	t.Run("real_enclosure_size_preserved_when_no_authoritative", func(t *testing.T) {
		const feed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Demo.Movie.2026.1080p.WEB-DL-SIM</title>
      <enclosure url="https://sim.example.com/dl/404" length="2147483648" type="application/x-bittorrent" />
    </item>
  </channel>
</rss>`
		items, err := ParseRSSStreamWithURL(strings.NewReader(feed), site, "https://sim.example.com/rss.php")
		if err != nil || len(items) != 1 {
			t.Fatalf("ParseRSSStreamWithURL failed: len=%d err=%v", len(items), err)
		}
		if items[0].Size != 2147483648 {
			t.Fatalf("expected real enclosure size 2147483648 preserved, got %d", items[0].Size)
		}
	})
}

type batch4EFilterStubAdapter struct{}

func (batch4EFilterStubAdapter) Name() string  { return "batch4efilterstub" }
func (batch4EFilterStubAdapter) PageSize() int { return 50 }
func (batch4EFilterStubAdapter) Search(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
	return SpiderResult{Torrents: []domain.TorrentInfo{
		{
			Title:     "Demo.Movie.AlphaOnly.2026.1080p.WEB-DL",
			Enclosure: "https://sim.example.com/dl/alpha.torrent",
			PageURL:   "https://sim.example.com/details/alpha",
			Size:      1 << 30,
			Seeders:   20,
		},
		{
			Title:     "Demo.Movie.BetaOther.2026.1080p.WEB-DL",
			Enclosure: "https://sim.example.com/dl/beta.torrent",
			PageURL:   "https://sim.example.com/details/beta",
			Size:      1 << 30,
			Seeders:   20,
		},
	}}, nil
}

// H20-R15-07: 站点过滤正则 (Runtime.Filter) 在搜索与 RSS 均正确消费，且无效/超长正则安全降级。
func TestBatch4E_SiteFilterRegexAppliedToSearchAndRSS(t *testing.T) {
	reg := NewSpiderRegistry(nil, nil)
	reg.register(batch4EFilterStubAdapter{})

	mkSite := func(filter string) *ResolvedSite {
		return &ResolvedSite{
			Def: SiteDefinition{
				ID:     "simfilter",
				Name:   "SimFilterSite",
				Domain: "filter.example.com",
				URL:    "https://filter.example.com/",
				Schema: "batch4efilterstub",
				Parser: "batch4efilterstub",
			},
			Runtime: RuntimeSiteConfig{
				ID:       78011,
				Name:     "SimFilterSite",
				Domain:   "filter.example.com",
				URL:      "https://filter.example.com/",
				IsActive: true,
				Timeout:  10,
				Filter:   filter,
			},
		}
	}

	eng := NewSearchEngine(reg, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	got := eng.Search(ctx, SearchRequest{
		Keywords:        []string{"Demo"},
		Sites:           []*ResolvedSite{mkSite(`^Demo\.Movie\.AlphaOnly`)},
		MaxPagesPerSite: 1,
		MaxConcurrency:  1,
		BypassCache:     true,
		DisableFilter:   true,
	}, nil)
	if len(got) != 1 || !strings.Contains(got[0].Torrent.Title, "AlphaOnly") {
		t.Fatalf("expected only AlphaOnly item after site filter, got=%d items=%+v", len(got), got)
	}

	// 无效正则降级跳过，不中断搜索
	gotInvalid := eng.Search(ctx, SearchRequest{
		Keywords:        []string{"Demo"},
		Sites:           []*ResolvedSite{mkSite("[unclosed-regex")},
		MaxPagesPerSite: 1,
		MaxConcurrency:  1,
		BypassCache:     true,
		DisableFilter:   true,
	}, nil)
	if len(gotInvalid) != 2 {
		t.Fatalf("expected invalid site filter regex to fallback safely and return 2 items, got=%d", len(gotInvalid))
	}

	// 超长正则安全降级跳过
	gotTooLong := eng.Search(ctx, SearchRequest{
		Keywords:        []string{"Demo"},
		Sites:           []*ResolvedSite{mkSite(strings.Repeat("a", maxSiteFilterRegexLen+50))},
		MaxPagesPerSite: 1,
		MaxConcurrency:  1,
		BypassCache:     true,
		DisableFilter:   true,
	}, nil)
	if len(gotTooLong) != 2 {
		t.Fatalf("expected oversized site filter regex to fallback safely and return 2 items, got=%d", len(gotTooLong))
	}

	// RSS 解析路径同步消费 Runtime.Filter
	const rssFeed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item><title>Demo.Movie.AlphaOnly.2026.2160p</title><enclosure url="https://filter.example.com/a.torrent" length="2147483648" /></item>
  <item><title>Demo.Movie.BetaOther.2026.2160p</title><enclosure url="https://filter.example.com/b.torrent" length="2147483648" /></item>
</channel></rss>`
	rssItems, err := ParseRSSStreamWithURL(strings.NewReader(rssFeed), mkSite(`AlphaOnly`), "https://filter.example.com/rss.xml")
	if err != nil {
		t.Fatalf("ParseRSSStreamWithURL: %v", err)
	}
	if len(rssItems) != 1 || !strings.Contains(rssItems[0].Title, "AlphaOnly") {
		t.Fatalf("expected RSS to apply Runtime.Filter and keep only AlphaOnly, got=%+v", rssItems)
	}
}

// H20-R15-08: HTMLSpider 按 site.Runtime.Render 精确门控 FlareSolverr。
func TestBatch4E_RenderFlagGatesFlareSolverr(t *testing.T) {
	var fsHits atomic.Int32
	fsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fsHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"message": "ok",
			"solution": map[string]any{
				"url":      "https://render.example.com/torrents.php",
				"status":   200,
				"response": "<html><body><table class='torrents'></table></body></html>",
			},
		})
	}))
	defer fsSrv.Close()

	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Server", "cloudflare")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head><body>Enable JavaScript and cookies to continue</body></html>`))
	}))
	defer siteSrv.Close()

	fsClient := NewFlareSolverrClient(fsSrv.URL, 5000, fsSrv.Client())
	site := &ResolvedSite{
		Def: SiteDefinition{
			ID:     "simrender",
			Name:   "SimRenderSite",
			Domain: "render.example.com",
			URL:    siteSrv.URL + "/",
			Schema: "NexusPhp",
			Public: true,
		},
		Runtime: RuntimeSiteConfig{
			ID:       78012,
			Name:     "SimRenderSite",
			Domain:   "render.example.com",
			URL:      siteSrv.URL + "/",
			Render:   false,
			IsActive: true,
			Timeout:  5,
		},
	}

	sp := NewHTMLSpider(site, siteSrv.Client(), fsClient)
	_, _, err := sp.Search(context.Background(), "Demo", domain.MediaTypeMovie, "", 0)
	if err == nil {
		t.Fatalf("expected CF challenge error when render=false")
	}
	if fsHits.Load() != 0 {
		t.Fatalf("expected render=false NOT to invoke FlareSolverr, got %d calls", fsHits.Load())
	}

	site.Runtime.Render = true
	_, _, err = sp.Search(context.Background(), "Demo", domain.MediaTypeMovie, "", 0)
	if err != nil {
		t.Fatalf("expected render=true to succeed via FlareSolverr, got err=%v", err)
	}
	if fsHits.Load() != 1 {
		t.Fatalf("expected render=true to invoke FlareSolverr once, got %d calls", fsHits.Load())
	}
}

// [RB-03]: CSS 选择器未闭合 '[' / '(' 安全解析不触发切片越界 panic。
func TestBatch4E_CSSSelectorUnclosedDelimiterNoPanic(t *testing.T) {
	cases := []string{
		"a[",
		"tr:has(",
		"a[href",
		"div:contains(abc",
		"span[data-id='123",
		"td:nth-child(",
	}
	for _, sel := range cases {
		t.Run(sel, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("selector %q panicked: %v", sel, r)
				}
			}()
			_ = compileSelectorGroup(sel)
		})
	}
}
