package indexer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type stubFilter struct{}

func (stubFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, t *domain.TorrentInfo) (*domain.FilterDecision, error) {
	if strings.Contains(t.Title, "REJECT") {
		return &domain.FilterDecision{Passed: false, RejectReason: "低画质"}, nil
	}
	return &domain.FilterDecision{Passed: true, EncodedPriority: 100}, nil
}

type stubSpider struct {
	results map[string]SpiderResult
	errs    map[string]error
}

func (s *stubSpider) Name() string  { return "stub_log" }
func (s *stubSpider) PageSize() int { return 50 }
func (s *stubSpider) Search(_ context.Context, site *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
	if err, ok := s.errs[site.Def.Domain]; ok {
		return s.results[site.Def.Domain], err
	}
	return s.results[site.Def.Domain], nil
}

func TestSearchEngineAndSentinelStructuredLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	sentinel := NewSiteHealthSentinel(nil)
	sentinel.Configure(true, 1, time.Minute)
	sentinel.SetLogger(logMgr.Logger(domain.ScopeSearch))

	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&stubSpider{
		results: map[string]SpiderResult{
			"good.test": {
				PageSize: 50,
				Torrents: []domain.TorrentInfo{
					{SiteDomain: "good.test", SiteName: "GoodSite", Title: "Movie.2025.2160p", InfoHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
					{SiteDomain: "good.test", SiteName: "GoodSite", Title: "Movie.2025.2160p.DUP", InfoHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
					{SiteDomain: "good.test", SiteName: "GoodSite", Title: "Movie.2025.REJECT", InfoHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
				},
			},
			"bad.test": {AuthFailed: true},
		},
		errs: map[string]error{
			"bad.test": errors.New("HTTP 403 cookie expired"),
		},
	})

	eng := NewSearchEngine(spiders, sentinel)
	eng.SetLogger(logMgr.Logger(domain.ScopeSearch))

	ctx := logging.WithTraceID(context.Background(), "trace-search-001")
	items := eng.Search(ctx, SearchRequest{
		Keywords: []string{"Movie"},
		Filter:   stubFilter{},
		Sites: []*ResolvedSite{
			{Def: SiteDefinition{Domain: "good.test", Name: "GoodSite", Schema: "stub_log"}},
			{Def: SiteDefinition{Domain: "bad.test", Name: "BadSite", Schema: "stub_log"}},
		},
	}, nil)
	if len(items) != 2 {
		t.Fatalf("去重后应保留 2 条，实际=%d", len(items))
	}

	// 恢复熔断站点应打恢复 INFO
	sentinel.RecordSuccess("bad.test")

	res, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var hasSummary, hasSiteWarn, hasTrip, hasRecover bool
	for _, rec := range res.Items {
		if strings.Contains(rec.Message, "多站聚合搜索完成") {
			hasSummary = true
			if rec.TraceID != "trace-search-001" {
				t.Fatalf("搜索汇总未透传 trace_id: %q", rec.TraceID)
			}
			if rec.Fields["raw_count"] != float64(3) && rec.Fields["raw_count"] != int64(3) && rec.Fields["raw_count"] != 3 {
				t.Fatalf("raw_count 字段异常: %+v", rec.Fields)
			}
			if rec.Fields["dup_skipped"] != float64(1) && rec.Fields["dup_skipped"] != int64(1) && rec.Fields["dup_skipped"] != 1 {
				t.Fatalf("dup_skipped 字段异常: %+v", rec.Fields)
			}
			if rec.Fields["l1_filtered"] != float64(1) && rec.Fields["l1_filtered"] != int64(1) && rec.Fields["l1_filtered"] != 1 {
				t.Fatalf("l1_filtered 字段异常: %+v", rec.Fields)
			}
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "BadSite") && strings.Contains(rec.Message, "搜索异常") {
			hasSiteWarn = true
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "触发健康熔断") {
			hasTrip = true
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "恢复健康，已解除熔断") {
			hasRecover = true
		}
	}
	if !hasSummary || !hasSiteWarn || !hasTrip || !hasRecover {
		t.Fatalf("搜索与哨兵日志覆盖不全: summary=%v warn=%v trip=%v recover=%v items=%+v", hasSummary, hasSiteWarn, hasTrip, hasRecover, res.Items)
	}
}

func TestSearchEngineSkipSummarySiteAuthAndUserDataLogging(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())
	searchLog := logMgr.Logger(domain.ScopeSearch)

	// 1. 聚合搜索：验证熔断跳过、流控跳过与 site_summary 字段
	sentinel := NewSiteHealthSentinel(nil)
	sentinel.Configure(true, 1, 5*time.Minute)
	sentinel.SetLogger(searchLog)
	// 先把 circuit.test 触发熔断
	sentinel.RecordFailure(context.Background(), "circuit.test", "HTTP 502", false)
	// 先把 rate.test 打满限流窗口（1 次 / 60s）
	if limited, _ := sentinel.CheckRateLimit("rate.test", 60, 1, 0); limited {
		t.Fatal("首次限流检查不应被限流")
	}

	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&stubSpider{
		results: map[string]SpiderResult{
			"ok.test": {
				PageSize: 50,
				Torrents: []domain.TorrentInfo{
					{SiteDomain: "ok.test", SiteName: "OkSite", Title: "Show.S01E01.1080p", InfoHash: "1111111111111111111111111111111111111111"},
				},
			},
		},
	})
	eng := NewSearchEngine(spiders, sentinel)
	eng.SetLogger(searchLog)

	items := eng.Search(context.Background(), SearchRequest{
		Keywords: []string{"Show"},
		Sites: []*ResolvedSite{
			{Def: SiteDefinition{Domain: "ok.test", Name: "OkSite", Schema: "stub_log"}},
			{Def: SiteDefinition{Domain: "circuit.test", Name: "CircuitSite", Schema: "stub_log"}},
			{
				Def:     SiteDefinition{Domain: "rate.test", Name: "RateSite", Schema: "stub_log"},
				Runtime: RuntimeSiteConfig{LimitInterval: 60, LimitCount: 1},
			},
		},
	}, nil)
	if len(items) != 1 {
		t.Fatalf("应仅从 OkSite 返回 1 条，实际=%d", len(items))
	}

	// 2. SiteAuthManager 认证成功与失败日志（含诊断码，严禁泄露凭据）
	reg, err := NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	authMgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		SecretKey: "test-secret",
		Logger:    searchLog,
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, params map[string]string) (AuthDiagCode, string) {
			if params["apikey"] == "good-secret-key-999" {
				return DiagOK, "核验通过"
			}
			return DiagInvalidCredentials, "APIKey 无效"
		},
	})
	if r := authMgr.Authenticate(context.Background(), UserSiteAuthParams{
		Site:   "mteam",
		Params: FlexStringMap{"apikey": "bad-secret-key-123"},
	}); r.Success {
		t.Fatal("错误凭据应认证失败")
	}
	if r := authMgr.Authenticate(context.Background(), UserSiteAuthParams{
		Site:   "mteam",
		Params: FlexStringMap{"apikey": "good-secret-key-999"},
	}); !r.Success {
		t.Fatalf("正确凭据应认证成功: %+v", r)
	}

	// 3. UserDataEngine 鉴权失败告警日志（绝不泄露 Cookie）
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	ude := NewUserDataEngine(srv.Client())
	ude.SetLogger(searchLog)
	_, _ = ude.FetchAndParse(context.Background(), &ResolvedSite{
		Def:     SiteDefinition{Domain: "authfail.test", Name: "AuthFailSite", Schema: "NexusPhp", URL: srv.URL},
		Runtime: RuntimeSiteConfig{Name: "AuthFailSite", URL: srv.URL, Cookie: "c_secure_pass=SUPER_SECRET_COOKIE_VALUE"},
	})

	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var hasSkipSummary, hasAuthFailWarn, hasAuthOKInfo, hasUserDataWarn bool
	for _, rec := range qRes.Items {
		if strings.Contains(rec.Message, "SUPER_SECRET_COOKIE_VALUE") ||
			strings.Contains(rec.Message, "good-secret-key-999") ||
			strings.Contains(rec.Message, "bad-secret-key-123") {
			t.Fatalf("日志严禁泄露凭据明文: %+v", rec)
		}
		if strings.Contains(rec.Message, "多站聚合搜索完成") &&
			strings.Contains(rec.Message, "熔断跳过 1 站[CircuitSite]") &&
			strings.Contains(rec.Message, "流控跳过 1 站[RateSite]") {
			if _, ok := rec.Fields["site_summary"]; ok {
				if _, ok2 := rec.Fields["circuit_skipped"]; ok2 {
					if _, ok3 := rec.Fields["rate_skipped"]; ok3 {
						hasSkipSummary = true
					}
				}
			}
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "站点认证失败[mteam]") && rec.Fields["diag_code"] == string(DiagInvalidCredentials) {
			hasAuthFailWarn = true
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "站点认证成功[mteam]") && rec.Fields["diag_code"] == string(DiagOK) {
			hasAuthOKInfo = true
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "站点[AuthFailSite]用户数据刷新失败") {
			hasUserDataWarn = true
		}
	}
	if !hasSkipSummary || !hasAuthFailWarn || !hasAuthOKInfo || !hasUserDataWarn {
		t.Fatalf("搜索/认证/用户数据日志覆盖不全: skipSummary=%v authFail=%v authOK=%v userDataWarn=%v items=%+v",
			hasSkipSummary, hasAuthFailWarn, hasAuthOKInfo, hasUserDataWarn, qRes.Items)
	}
}
