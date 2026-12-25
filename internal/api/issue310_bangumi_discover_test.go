package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func TestIssue310_BangumiCalendarFullListWeekdayFilterAndPaginationHeader(t *testing.T) {
	weekdayNames := []struct {
		id int
		en string
		cn string
	}{
		{1, "Mon", "星期一"},
		{2, "Tue", "星期二"},
		{3, "Wed", "星期三"},
		{4, "Thu", "星期四"},
		{5, "Fri", "星期五"},
		{6, "Sat", "星期六"},
		{7, "Sun", "星期日"},
	}

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendar":
			days := make([]map[string]any, 0, len(weekdayNames))
			for _, wd := range weekdayNames {
				items := make([]map[string]any, 0, 4)
				for i := 1; i <= 4; i++ {
					id := wd.id*100 + i
					item := map[string]any{
						"id":       id,
						"type":     2,
						"name":     fmt.Sprintf("Show %d-%d", wd.id, i),
						"name_cn":  fmt.Sprintf("星期%d番%d", wd.id, i),
						"air_date": "2026-04-01",
						"collection": map[string]any{
							"doing": 500 + id,
						},
					}
					if i == 1 {
						item["rank"] = wd.id * 10
					}
					items = append(items, item)
				}
				days = append(days, map[string]any{
					"weekday": map[string]any{"id": wd.id, "en": wd.en, "cn": wd.cn},
					"items":   items,
				})
			}
			_ = json.NewEncoder(w).Encode(days)
		case "/v0/subjects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 35,
				"data": []map[string]any{
					{
						"id":             4001,
						"type":           2,
						"name":           "Ranked Show",
						"name_cn":        "排名番剧",
						"platform":       "TV",
						"eps":            12,
						"total_episodes": 12,
						"rating":         map[string]any{"score": 8.4, "total": 1000, "rank": 22},
						"meta_tags":      []string{"TV", "奇幻", "TV"},
					},
					{
						"id":       4002,
						"type":     2,
						"name":     "New Unranked",
						"name_cn":  "未上榜新番",
						"platform": "WEB",
						"rating":   map[string]any{"score": 0, "total": 0, "rank": 0},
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

	// 1. 三条每日放送入口默认均完整返回 7 天全部 28 条，不被 20 条截断
	for _, ep := range []string{
		"/api/v1/discover/bangumi_calendar",
		"/api/v1/bangumi/calendar",
		"/api/v1/recommend/bangumi_calendar",
		"/api/v1/discover/bangumi_calendar?weekday=0",
	} {
		resp := doGet(ep, "")
		var items []metadata.DiscoverItem
		err := json.NewDecoder(resp.Body).Decode(&items)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("%s 响应异常: status=%d err=%v", ep, resp.StatusCode, err)
		}
		if len(items) != 28 {
			t.Fatalf("%s 应完整返回 28 条，实际=%d", ep, len(items))
		}
		if gotTotal := resp.Header.Get("X-Total-Count"); gotTotal != "28" {
			t.Fatalf("%s 期望 X-Total-Count=28，实际=%q", ep, gotTotal)
		}
	}

	// 2. 显式 count / limit 仍按上限生效
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v1/discover/bangumi_calendar?count=6", 6},
		{"/api/v1/bangumi/calendar?limit=5", 5},
	} {
		resp := doGet(tc.path, "")
		var items []metadata.DiscoverItem
		_ = json.NewDecoder(resp.Body).Decode(&items)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(items) != tc.want {
			t.Fatalf("%s 期望返回 %d 条，实际 status=%d len=%d", tc.path, tc.want, resp.StatusCode, len(items))
		}
	}

	// 3. weekday=4 筛选仅返回周四 4 条，且保留 extra.weekday_id / extra.weekday_cn 与顶层 weekday
	for _, ep := range []string{
		"/api/v1/discover/bangumi_calendar?weekday=4",
		"/api/v1/bangumi/calendar?weekday=4",
	} {
		resp := doGet(ep, "")
		var items []metadata.DiscoverItem
		_ = json.NewDecoder(resp.Body).Decode(&items)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(items) != 4 {
			t.Fatalf("%s 期望返回 4 条，实际 status=%d len=%d", ep, resp.StatusCode, len(items))
		}
		for _, it := range items {
			if it.Weekday != 4 || it.Extra["weekday_cn"] != "星期四" {
				t.Fatalf("%s 返回条目星期字段不匹配: %+v", ep, it)
			}
		}
	}

	// 4. 非法 weekday 返回 400
	for _, ep := range []string{
		"/api/v1/discover/bangumi_calendar?weekday=8",
		"/api/v1/discover/bangumi_calendar?weekday=abc",
		"/api/v1/bangumi/calendar?weekday=-1",
	} {
		resp := doGet(ep, "")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s 期望 400，实际=%d", ep, resp.StatusCode)
		}
	}

	// 5. Bangumi 探索索引：保持裸 JSON 数组响应，透传 X-Total-Count 与 CORS Expose-Headers，未上榜 rank=0
	resp := doGet("/api/v1/discover/bangumi?type=2&sort=date&page=1", "https://ui.example.test")
	var items []metadata.DiscoverItem
	err := json.NewDecoder(resp.Body).Decode(&items)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("/api/v1/discover/bangumi 响应异常: status=%d err=%v", resp.StatusCode, err)
	}
	if len(items) != 2 {
		t.Fatalf("期望 2 条，实际=%d", len(items))
	}
	if items[0].Rank != 22 || items[1].Rank != 0 {
		t.Fatalf("rank 不应造假: item0=%d item1=%d", items[0].Rank, items[1].Rank)
	}
	if got := resp.Header.Get("X-Total-Count"); got != "35" {
		t.Fatalf("期望 X-Total-Count=35，实际=%q", got)
	}
	if expose := resp.Header.Get("Access-Control-Expose-Headers"); !strings.Contains(expose, "X-Total-Count") {
		t.Fatalf("CORS 应透出 X-Total-Count，实际 Access-Control-Expose-Headers=%q", expose)
	}
}
