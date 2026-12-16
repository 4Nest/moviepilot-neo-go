package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBug230_DoubanDiscoverValidEmptyAndCancelDoNotFallbackToHotChart(t *testing.T) {
	t.Run("valid_empty_items_returns_empty_without_chart_fallback", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/movie/recommend":
				_, _ = w.Write([]byte(`{"items":[]}`))
			case "/subject_collection/movie_hot_gaia/items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"subject_collection_items": []map[string]any{
						{"id": "123456", "title": "Unrelated Hot Movie", "type": "movie", "year": "2024"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli := NewDoubanClient(DoubanConfig{RexxarBaseURL: srv.URL, HTTPClient: srv.Client()})
		items, err := cli.Discover(context.Background(), domain.MediaTypeMovie, "U", "No Such Tag", 0, 20)
		if err != nil {
			t.Fatalf("合法空结果不应报错，实际 err=%v", err)
		}
		if len(items) != 0 {
			t.Fatalf("合法空结果应返回 0 条，不得回退热门榜，实际=%+v", items)
		}
		for _, p := range paths {
			if strings.Contains(p, "movie_hot_gaia") {
				t.Fatalf("合法空结果不得请求热门兜底榜单，paths=%v", paths)
			}
		}
	})

	t.Run("only_chart_cards_filtered_empty_does_not_fallback", func(t *testing.T) {
		chartRequested := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "subject_collection") {
				chartRequested = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"id": "movie_comedy", "type": "chart", "title": "推广卡"}},
			})
		}))
		defer srv.Close()

		cli := NewDoubanClient(DoubanConfig{RexxarBaseURL: srv.URL, HTTPClient: srv.Client()})
		items, err := cli.Discover(context.Background(), domain.MediaTypeMovie, "U", "冷门标签", 0, 20)
		if err != nil || len(items) != 0 {
			t.Fatalf("仅含推广卡过滤后应返回空且无错，got len=%d err=%v", len(items), err)
		}
		if chartRequested {
			t.Fatalf("推广卡过滤为空不得回退热门榜")
		}
	})

	t.Run("missing_items_field_returns_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"msg":"invalid_request"}`))
		}))
		defer srv.Close()

		cli := NewDoubanClient(DoubanConfig{RexxarBaseURL: srv.URL, HTTPClient: srv.Client()})
		_, err := cli.Discover(context.Background(), domain.MediaTypeMovie, "U", "科幻", 0, 20)
		if err == nil {
			t.Fatalf("缺少 items 字段时应返回解析错误")
		}
	})

	t.Run("cancelled_context_does_not_fallback", func(t *testing.T) {
		chartRequested := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "subject_collection") {
				chartRequested = true
			}
			http.Error(w, "should not reach", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cli := NewDoubanClient(DoubanConfig{RexxarBaseURL: srv.URL, HTTPClient: srv.Client()})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := cli.Discover(ctx, domain.MediaTypeMovie, "U", "科幻", 0, 20)
		if err == nil {
			t.Fatalf("取消 ctx 应返回错误")
		}
		if chartRequested {
			t.Fatalf("客户端主动取消不得回退请求热门榜单")
		}
	})
}

func TestBug231_StreamingDiscoverChecksUpstreamBizCodes(t *testing.T) {
	t.Run("bilibili_minus412_returns_error_and_code0_empty_succeeds", func(t *testing.T) {
		mode := "blocked"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if mode == "blocked" {
				_, _ = w.Write([]byte(`{"code":-412,"message":"请求被拦截","data":null}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[]}}`))
		}))
		defer srv.Close()

		cli := NewStreamingDiscoverClient(srv.Client())
		cli.bilibiliBaseURL = srv.URL

		_, err := cli.DiscoverBilibili(context.Background(), DiscoverRequest{Channel: "bangumi", Page: 1, Limit: 10})
		if err == nil {
			t.Fatalf("B 站返回 code=-412 时应报错，不应静默返回空榜单")
		}
		if !strings.Contains(err.Error(), "-412") || !strings.Contains(err.Error(), "请求被拦截") {
			t.Fatalf("错误消息应包含上游 code 与 message，实际=%q", err.Error())
		}

		mode = "empty"
		items, err := cli.DiscoverBilibili(context.Background(), DiscoverRequest{Channel: "bangumi", Page: 1, Limit: 10})
		if err != nil || len(items) != 0 {
			t.Fatalf("B 站 code=0 空榜单应返回空切片无错，got len=%d err=%v", len(items), err)
		}
	})

	t.Run("tencent_nonzero_ret_returns_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":-1001,"msg":"frequency limit","data":{}}`))
		}))
		defer srv.Close()

		cli := NewStreamingDiscoverClient(srv.Client())
		cli.tencentRPCURL = srv.URL

		_, err := cli.DiscoverTencentVideo(context.Background(), DiscoverRequest{Channel: "tv", Page: 1, Limit: 10})
		if err == nil || !strings.Contains(err.Error(), "-1001") {
			t.Fatalf("腾讯视频 ret=-1001 应返回含错误码的错误，实际=%v", err)
		}
	})

	t.Run("mangguo_code200_succeeds_and_code500_fails", func(t *testing.T) {
		code := 500
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": code,
				"msg":  "upstream blocked",
				"data": map[string]any{"hitDocs": []any{}},
			})
		}))
		defer srv.Close()

		cli := NewStreamingDiscoverClient(srv.Client())
		cli.mangguoBaseURL = srv.URL

		_, err := cli.DiscoverMangguo(context.Background(), DiscoverRequest{Channel: "tv", Page: 1, Limit: 10})
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("芒果TV code=500 应返回错误，实际=%v", err)
		}

		code = 200
		items, err := cli.DiscoverMangguo(context.Background(), DiscoverRequest{Channel: "tv", Page: 1, Limit: 10})
		if err != nil || len(items) != 0 {
			t.Fatalf("芒果TV code=200 空列表应成功返回空切片，got len=%d err=%v", len(items), err)
		}
	})
}

func TestBug232_CrossProviderDiscoverDeduplicationAndMetadataMerge(t *testing.T) {
	ctx := context.Background()

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/popular":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             101,
						"title":          "Shared Film",
						"original_title": "Shared Film Original",
						"release_date":   "2024-06-01",
						"poster_path":    "/tmdb_shared.jpg",
						"vote_average":   8.1,
					},
					{
						"id":           102,
						"title":        "No Year Film",
						"release_date": "",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/subject_collection/movie_hot_gaia/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subject_collection_items": []map[string]any{
					{
						"id":            "99001",
						"title":         "Shared Film",
						"type":          "movie",
						"year":          "2024",
						"card_subtitle": "2024 / 美国 / 科幻 / 导演",
						"rating":        map[string]any{"value": 8.4, "count": 50000},
					},
					{
						"id":    "99002",
						"title": "No Year Film",
						"type":  "movie",
						"year":  "",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer doubanSrv.Close()

	tmdbCli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL,
		HTTPClient:    tmdbSrv.Client(),
	})
	doubanCli := NewDoubanClient(DoubanConfig{
		RexxarBaseURL: doubanSrv.URL,
		HTTPClient:    doubanSrv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdbCli, Douban: doubanCli})

	// 1. TMDB 在前、豆瓣在后：同名同年电影合并为 1 条，保留 TMDB 主数据并补全 DoubanID；缺年份条目不误合并
	items, err := agg.Discover(ctx, DiscoverRequest{
		Sources:   []string{SourceTMDB, SourceDouban},
		Category:  "popular",
		MediaType: domain.MediaTypeMovie,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}
	sharedCount := 0
	noYearCount := 0
	for _, it := range items {
		if it.Title == "Shared Film" {
			sharedCount++
			if it.Source != SourceTMDB || it.TMDBID != 101 || it.DoubanID != "99001" {
				t.Fatalf("期望保留 TMDB 主数据并补全 DoubanID=99001，实际=%+v", it)
			}
		}
		if it.Title == "No Year Film" {
			noYearCount++
		}
	}
	if sharedCount != 1 {
		t.Fatalf("同名同年电影应跨源去重为 1 条，实际=%d items=%+v", sharedCount, items)
	}
	if noYearCount != 2 {
		t.Fatalf("缺失年份的条目不应按标题误合并，期望 2 条，实际=%d", noYearCount)
	}

	// 2. 反序（豆瓣在前、TMDB 在后）：依然去重为 1 条且优先保留 TMDB 主数据并补全 DoubanID
	revItems, err := agg.Discover(ctx, DiscoverRequest{
		Sources:   []string{SourceDouban, SourceTMDB},
		Category:  "popular",
		MediaType: domain.MediaTypeMovie,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("反序 Discover 失败: %v", err)
	}
	revShared := 0
	for _, it := range revItems {
		if it.Title == "Shared Film" {
			revShared++
			if it.Source != SourceTMDB || it.TMDBID != 101 || it.DoubanID != "99001" {
				t.Fatalf("反序合并仍应以 TMDB 为主并保留 DoubanID=99001，实际=%+v", it)
			}
		}
	}
	if revShared != 1 {
		t.Fatalf("反序同名同年电影应去重为 1 条，实际=%d", revShared)
	}
}
