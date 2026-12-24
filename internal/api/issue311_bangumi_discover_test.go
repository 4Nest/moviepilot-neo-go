package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func TestIssue311_BangumiDiscoverParamsValidationDualTrackAndHeaders(t *testing.T) {
	var searchCalls atomic.Int32
	var browseCalls atomic.Int32

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v0/subjects":
			browseCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 180,
				"data": []map[string]any{
					{
						"id":       5101,
						"type":     2,
						"name":     "Browse Subject",
						"name_cn":  "索引番剧",
						"platform": "TV",
						"rating":   map[string]any{"score": 8.1, "total": 500, "rank": 40},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v0/search/subjects":
			searchCalls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 2500,
				"data": []map[string]any{
					{
						"id":         5201,
						"type":       2,
						"name":       "Search Subject",
						"name_cn":    "搜索榜番剧",
						"platform":   "TV",
						"rating":     map[string]any{"score": 8.9, "total": 3200, "rank": 7},
						"collection": map[string]any{"doing": 6400},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bgmSrv.Close()

	bgmCli := metadata.NewBangumiClient(metadata.BangumiConfig{
		BaseURL:    bgmSrv.URL,
		HTTPClient: bgmSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{Bangumi: bgmCli})
	defer agg.Close()

	t.Setenv("CORS_ALLOW_ORIGINS", "https://ui.example.test")
	env := newGroup5Env(t, func(d *api.Dependencies, _ string) {
		d.Metadata = agg
	})

	doGet := func(path string, origin string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, env.ts.URL+path, nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+env.adminJWT)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("请求 %s 失败: %v", path, err)
		}
		return resp
	}

	// 1. 非法参数组合均返回 400
	badPaths := []string{
		"/api/v1/discover/bangumi?year=abc",
		"/api/v1/discover/bangumi?year=2025s",
		"/api/v1/discover/bangumi?year=1800",
		"/api/v1/discover/bangumi?month=0",
		"/api/v1/discover/bangumi?month=13",
		"/api/v1/discover/bangumi?month=foo",
		"/api/v1/discover/bangumi?season=UNKNOWN",
		"/api/v1/discover/bangumi?sort=invalid",
		"/api/v1/discover/bangumi?type=-1",
		"/api/v1/discover/bangumi?cat=abc",
		"/api/v1/discover/bangumi?year=2026&month=4&season=SPRING",
		"/api/v1/discover/bangumi?year=2020s&month=4",
		"/api/v1/discover/bangumi?year=2020s&season=WINTER",
	}
	for _, p := range badPaths {
		resp := doGet(p, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 期望 400，实际=%d", p, resp.StatusCode)
		}
	}

	// 2. 索引轨默认 50/页，透传 X-Total-Count 与 X-Page-Limit，CORS 暴露完整分页头
	respIdx := doGet("/api/v1/discover/bangumi?type=2&sort=rank&year=2026&month=4&page=1", "https://ui.example.test")
	var idxItems []metadata.DiscoverItem
	err := json.NewDecoder(respIdx.Body).Decode(&idxItems)
	respIdx.Body.Close()
	if respIdx.StatusCode != http.StatusOK || err != nil || len(idxItems) != 1 {
		t.Fatalf("索引轨响应异常: status=%d err=%v len=%d", respIdx.StatusCode, err, len(idxItems))
	}
	if respIdx.Header.Get("X-Total-Count") != "180" || respIdx.Header.Get("X-Page-Limit") != "50" || respIdx.Header.Get("X-Max-Offset") != "" {
		t.Fatalf("索引轨响应头异常: total=%q limit=%q maxOffset=%q",
			respIdx.Header.Get("X-Total-Count"), respIdx.Header.Get("X-Page-Limit"), respIdx.Header.Get("X-Max-Offset"))
	}
	expose := respIdx.Header.Get("Access-Control-Expose-Headers")
	for _, hdr := range []string{"X-Total-Count", "X-Page-Limit", "X-Max-Offset"} {
		if !strings.Contains(expose, hdr) {
			t.Fatalf("CORS Access-Control-Expose-Headers 缺少 %s，实际=%q", hdr, expose)
		}
	}

	// 3. 搜索轨（热度榜 + 年代）默认 20/页，透传 X-Total-Count / X-Page-Limit=20 / X-Max-Offset=1000
	respSearch := doGet("/api/v1/discover/bangumi?type=2&sort=heat&year=2020s&page=1", "")
	var searchItems []metadata.DiscoverItem
	err = json.NewDecoder(respSearch.Body).Decode(&searchItems)
	respSearch.Body.Close()
	if respSearch.StatusCode != http.StatusOK || err != nil || len(searchItems) != 1 {
		t.Fatalf("搜索轨响应异常: status=%d err=%v len=%d", respSearch.StatusCode, err, len(searchItems))
	}
	if respSearch.Header.Get("X-Total-Count") != "2500" ||
		respSearch.Header.Get("X-Page-Limit") != "20" ||
		respSearch.Header.Get("X-Max-Offset") != "1000" {
		t.Fatalf("搜索轨响应头异常: total=%q limit=%q maxOffset=%q",
			respSearch.Header.Get("X-Total-Count"), respSearch.Header.Get("X-Page-Limit"), respSearch.Header.Get("X-Max-Offset"))
	}

	// 4. 搜索轨 offset >= 1000（page=51）直接返回空数组且不发上游请求
	beforeSearchCalls := searchCalls.Load()
	respEnd := doGet("/api/v1/discover/bangumi?type=2&sort=score&page=51", "")
	var endItems []metadata.DiscoverItem
	err = json.NewDecoder(respEnd.Body).Decode(&endItems)
	respEnd.Body.Close()
	if respEnd.StatusCode != http.StatusOK || err != nil || len(endItems) != 0 {
		t.Fatalf("offset>=1000 期望 200 空数组，实际 status=%d err=%v len=%d", respEnd.StatusCode, err, len(endItems))
	}
	if searchCalls.Load() != beforeSearchCalls {
		t.Fatalf("offset>=1000 应短路，严禁打上游: before=%d after=%d", beforeSearchCalls, searchCalls.Load())
	}
	if respEnd.Header.Get("X-Page-Limit") != "20" || respEnd.Header.Get("X-Max-Offset") != "1000" {
		t.Fatalf("offset>=1000 应保留上限元信息头: limit=%q maxOffset=%q",
			respEnd.Header.Get("X-Page-Limit"), respEnd.Header.Get("X-Max-Offset"))
	}
	if browseCalls.Load() != 1 || searchCalls.Load() != 1 {
		t.Fatalf("上游命中次数不符合预期: browse=%d search=%d", browseCalls.Load(), searchCalls.Load())
	}
}
