package metadata

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestMetadataLoggingScopeIsolationAndDegradeWarn(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/movie/100") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":100,"title":"测试电影","original_title":"Test Movie","release_date":"2025-01-01"}`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: srv.URL, APIKeyOrToken: "secret_tmdb_key_999"})
	agg := NewAggregator(AggregatorConfig{
		TMDB:   tmdb,
		Logger: logMgr.Logger(domain.ScopeMetadata),
	})

	ctx := logging.WithTraceID(context.Background(), "trace-meta-001")
	// 1. 正常刮削：INFO 留在 metadata，不进 all
	if _, err := agg.Scrape(ctx, ScrapeQuery{TMDBID: 100, MediaType: domain.MediaTypeMovie}); err != nil {
		t.Fatal(err)
	}
	// 2. 限流失败：WARN 同时镜像进 all
	_, _ = agg.Scrape(ctx, ScrapeQuery{TMDBID: 429, MediaType: domain.MediaTypeMovie, Title: "限流影片"})

	metaRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeMetadata, Limit: 20})
	allRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeAll, Limit: 20})

	var metaInfo, allWarn int
	for _, rec := range metaRes.Items {
		if strings.Contains(rec.Message, "secret_tmdb_key_999") {
			t.Fatalf("泄露 TMDB Key: %+v", rec)
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "元数据刮削完成") {
			metaInfo++
		}
	}
	for _, rec := range allRes.Items {
		if rec.Scope == domain.ScopeMetadata && rec.Level == "INFO" {
			t.Fatalf("metadata 正常 INFO 不应镜像进 all: %+v", rec)
		}
		if rec.Scope == domain.ScopeMetadata && rec.Level == "WARN" && strings.Contains(rec.Message, "元数据多源识别失败") {
			allWarn++
		}
	}
	if metaInfo != 1 || allWarn != 1 {
		t.Fatalf("metadata 日志隔离不符预期: metaInfo=%d allWarn=%d", metaInfo, allWarn)
	}
}

func TestMetadataScrapeInfoThrottleAndFallbackWarn(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/movie/200"):
			_, _ = w.Write([]byte(`{"id":200,"title":"来自远方","original_title":"From Afar","release_date":"2024-05-01"}`))
		case strings.Contains(r.URL.Path, "/search/multi") && strings.Contains(r.URL.RawQuery, "429"):
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/search") {
			_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"movie","target":{"id":"3600001","title":"冷门佳片","year":"2023","rating":{"value":8.2}}}]}}`))
			return
		}
		if strings.Contains(r.URL.Path, "/subject/3600001") {
			_, _ = w.Write([]byte(`{"id":"3600001","title":"冷门佳片","year":"2023","type":"movie","intro":"简介"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer doubanSrv.Close()

	tmdb := NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "secret_key_abc"})
	douban := NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL})
	agg := NewAggregator(AggregatorConfig{
		TMDB:   tmdb,
		Douban: douban,
		Logger: logMgr.Logger(domain.ScopeMetadata),
	})

	ctx := logging.WithTraceID(context.Background(), "trace-meta-throttle")
	// 同一部片在 10 分钟窗口内以不同模式/强刷连续触发 3 次 uncached 刮削，INFO 仅应记录 1 条
	for _, q := range []ScrapeQuery{
		{TMDBID: 200, MediaType: domain.MediaTypeMovie, RecognizeMode: true},
		{TMDBID: 200, MediaType: domain.MediaTypeMovie, RecognizeMode: false},
		{TMDBID: 200, MediaType: domain.MediaTypeMovie, ForceRefresh: true},
	} {
		if _, err := agg.Scrape(ctx, q); err != nil {
			t.Fatalf("刮削失败: %v", err)
		}
	}

	// TMDB 未命中回退豆瓣次源 -> 应输出 WARN
	res, err := agg.Scrape(ctx, ScrapeQuery{Title: "冷门佳片", Year: "2023", MediaType: domain.MediaTypeMovie})
	if err != nil || res == nil || res.Media == nil || res.Media.DoubanID != "3600001" {
		t.Fatalf("回退豆瓣次源失败: res=%+v err=%v", res, err)
	}

	// SearchBySource 429 限流 -> 应输出 WARN
	_, _ = agg.SearchBySource(ctx, "themoviedb", "429限流测试", domain.MediaTypeUnknown, 1)

	metaRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeMetadata, Limit: 50})
	var infoCount, fallbackWarn, searchWarn int
	for _, rec := range metaRes.Items {
		if strings.Contains(rec.Message, "secret_key_abc") {
			t.Fatalf("泄露 TMDB Key: %+v", rec)
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "元数据刮削完成：来自远方") {
			infoCount++
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "已回退次源：冷门佳片") && rec.Fields["fallback_from"] == SourceTMDB {
			fallbackWarn++
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "元数据搜索失败[tmdb]") && rec.Fields["reason"] == "rate_limited" {
			searchWarn++
		}
	}
	if infoCount != 1 {
		t.Fatalf("10 分钟窗口内同片重复刮削应节流为 1 条 INFO，实际=%d items=%+v", infoCount, metaRes.Items)
	}
	if fallbackWarn != 1 || searchWarn != 1 {
		t.Fatalf("回退次源或搜索限流 WARN 缺失: fallbackWarn=%d searchWarn=%d items=%+v", fallbackWarn, searchWarn, metaRes.Items)
	}
}
