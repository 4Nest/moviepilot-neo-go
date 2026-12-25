package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue310_BangumiCalendarNotTruncatedAndWeekdayFilter(t *testing.T) {
	var calendarHits atomic.Int32
	var lastDiscoverLimit atomic.Int32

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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendar":
			calendarHits.Add(1)
			payload := make([]map[string]any, 0, len(weekdayNames))
			for _, wd := range weekdayNames {
				items := make([]map[string]any, 0, 5)
				for i := 1; i <= 5; i++ {
					id := wd.id*100 + i
					item := map[string]any{
						"id":       id,
						"type":     2,
						"name":     fmt.Sprintf("Anime %d-%d", wd.id, i),
						"name_cn":  fmt.Sprintf("周%d番剧%d", wd.id, i),
						"air_date": "2026-04-01",
						"eps":      12,
						"collection": map[string]any{
							"doing": wd.id*100 + i*10,
						},
						"rating": map[string]any{
							"score": 7.8,
							"total": 500,
						},
						"images": map[string]any{
							"large": fmt.Sprintf("https://lain.bgm.tv/pic/cover/l/%d.jpg", id),
						},
					}
					if i%2 == 1 {
						item["rank"] = wd.id*10 + i
					}
					items = append(items, item)
				}
				payload = append(payload, map[string]any{
					"weekday": map[string]any{"id": wd.id, "en": wd.en, "cn": wd.cn},
					"items":   items,
				})
			}
			_ = json.NewEncoder(w).Encode(payload)
		case "/v0/subjects":
			if l := r.URL.Query().Get("limit"); l != "" {
				var n int
				_, _ = fmt.Sscanf(l, "%d", &n)
				lastDiscoverLimit.Store(int32(n))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 45,
				"data": []map[string]any{
					{"id": 9001, "type": 2, "name": "Demo", "name_cn": "索引测试番"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	bgm := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{Bangumi: bgm})
	defer agg.Close()

	// 1. 不传 Limit 时，每日放送完整返回 7 天全部 35 条（不被默认 20 条截断）
	fullRes, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:  []string{SourceBangumi},
		Category: "calendar",
	})
	if err != nil {
		t.Fatalf("DiscoverWithMeta calendar failed: %v", err)
	}
	if len(fullRes.Items) != 35 || !fullRes.HasTotal || fullRes.Total != 35 {
		t.Fatalf("每日放送应完整返回 35 条且 HasTotal=true，实际 len=%d total=%d hasTotal=%v",
			len(fullRes.Items), fullRes.Total, fullRes.HasTotal)
	}
	seenWeekdays := map[int]int{}
	for _, it := range fullRes.Items {
		seenWeekdays[it.Weekday]++
	}
	if len(seenWeekdays) != 7 {
		t.Fatalf("应覆盖全部 7 天，实际星期分布=%v", seenWeekdays)
	}

	// 2. 按星期筛选：仅返回周三 5 条，且命中全量缓存不重复打上游 /calendar
	wedRes, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:  []string{SourceBangumi},
		Category: "calendar",
		Weekday:  3,
	})
	if err != nil {
		t.Fatalf("DiscoverWithMeta weekday=3 failed: %v", err)
	}
	if len(wedRes.Items) != 5 || wedRes.Total != 5 {
		t.Fatalf("周三应返回 5 条，实际 len=%d total=%d", len(wedRes.Items), wedRes.Total)
	}
	for _, it := range wedRes.Items {
		if it.Weekday != 3 || it.Extra["weekday_id"] != 3 || it.Extra["weekday_cn"] != "星期三" {
			t.Fatalf("周三条目星期字段异常: %+v", it)
		}
	}
	if calendarHits.Load() != 1 {
		t.Fatalf("切换星期筛选应复用 7 天全量缓存，期望上游命中 1 次，实际=%d", calendarHits.Load())
	}

	// 3. 显式传入 Limit 时仍按上限截断
	limitedRes, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:  []string{SourceBangumi},
		Category: "calendar",
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("DiscoverWithMeta with explicit limit failed: %v", err)
	}
	if len(limitedRes.Items) != 10 || limitedRes.Total != 35 {
		t.Fatalf("显式 limit=10 应返回 10 条（total=35），实际 len=%d total=%d", len(limitedRes.Items), limitedRes.Total)
	}

	// 4. 非法 weekday 安全返回空切片
	invalidRes, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:  []string{SourceBangumi},
		Category: "calendar",
		Weekday:  9,
	})
	if err != nil || len(invalidRes.Items) != 0 {
		t.Fatalf("非法 weekday 应安全返回空列表，实际 len=%d err=%v", len(invalidRes.Items), err)
	}

	// 5. 非 calendar 探索列表（discover）索引轨默认分页 limit 提升至 50（遵循 OpenAPI maximum: 50）
	discRes, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
	})
	if err != nil {
		t.Fatalf("DiscoverWithMeta discover failed: %v", err)
	}
	if lastDiscoverLimit.Load() != 50 {
		t.Fatalf("非 calendar 探索索引轨默认 limit 应为 50，实际=%d", lastDiscoverLimit.Load())
	}
	if !discRes.HasTotal || discRes.Total != 45 {
		t.Fatalf("discover 应透传上游 total=45，实际 hasTotal=%v total=%d", discRes.HasTotal, discRes.Total)
	}
	// 再次命中缓存仍保留 total
	discCached, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
	})
	if err != nil || !discCached.HasTotal || discCached.Total != 45 {
		t.Fatalf("缓存命中后应保留 total=45，实际 hasTotal=%v total=%d err=%v", discCached.HasTotal, discCached.Total, err)
	}
}

func TestIssue310_BangumiRankDoingGenresPlatformEpsAndMediaType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendar":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"weekday": map[string]any{"id": 2, "en": "Tue", "cn": "星期二"},
					"items": []map[string]any{
						{
							"id":             701,
							"type":           2,
							"name":           "Ranked Anime",
							"name_cn":        "有排名新番",
							"air_date":       "2026-04-07",
							"rank":           88,
							"eps":            12,
							"platform":       "TV",
							"collection":     map[string]any{"doing": 4321},
							"rating":         map[string]any{"score": 8.3, "total": 1200, "rank": 0},
							"meta_tags":      []string{"TV", "日本", "tv", " ", "奇幻"},
							"tags":           []map[string]any{{"name": "奇幻", "count": 90}, {"name": "治愈", "count": 60}},
						},
						{
							"id":         702,
							"type":       2,
							"name":       "Unranked New Show",
							"name_cn":    "未上榜新番",
							"air_date":   "2026-04-07",
							"collection": map[string]any{"doing": 120},
							"rating":     map[string]any{"score": 0, "total": 5},
						},
					},
				},
			})
		case "/v0/subjects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 123,
				"data": []map[string]any{
					{
						"id":             801,
						"type":           2,
						"name":           "Top Ranked",
						"name_cn":        "上榜作品",
						"date":           "2025-10-01",
						"platform":       "TV",
						"eps":            24,
						"total_episodes": 26,
						"rating":         map[string]any{"score": 8.9, "total": 5000, "rank": 15},
						"collection":     map[string]any{"doing": 980},
						"meta_tags":      []string{"TV", "漫画改", "TV", "", "科幻"},
						"tags":           []map[string]any{{"name": "科幻", "count": 200}, {"name": "热血", "count": 150}},
					},
					{
						"id":       802,
						"type":     2,
						"name":     "No Rank Yet",
						"name_cn":  "未上榜番剧",
						"date":     "2026-10-01",
						"platform": "WEB",
						"eps":      10,
						"rating":   map[string]any{"score": 0, "total": 2, "rank": 0},
					},
					{
						"id":       803,
						"type":     6,
						"name":     "Live Action Film",
						"name_cn":  "三次元电影",
						"date":     "2026-05-01",
						"platform": "电影",
						"rating":   map[string]any{"score": 7.5, "total": 100, "rank": 0},
					},
					{
						"id":       804,
						"type":     6,
						"name":     "Live Action Drama",
						"name_cn":  "三次元日剧",
						"date":     "2026-05-02",
						"platform": "日剧",
						"rating":   map[string]any{"score": 7.9, "total": 200, "rank": 0},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})

	// 1. GetDailyCalendar 字段校验
	days, err := cli.GetDailyCalendar(context.Background())
	if err != nil {
		t.Fatalf("GetDailyCalendar failed: %v", err)
	}
	if len(days) != 1 || len(days[0].Items) != 2 {
		t.Fatalf("unexpected calendar days: %+v", days)
	}
	first := days[0].Items[0]
	if first.Rank != 88 {
		t.Fatalf("应采用上游顶层 rank=88，严禁 idx+1 覆写，实际=%d", first.Rank)
	}
	if first.Weekday != 2 || first.Extra["weekday_id"] != 2 || first.Extra["weekday_cn"] != "星期二" {
		t.Fatalf("星期字段异常: weekday=%d extra=%+v", first.Weekday, first.Extra)
	}
	if first.Extra["doing"] != 4321 || first.Extra["platform"] != "TV" || first.Extra["eps"] != 12 || first.Extra["total_episodes"] != 12 {
		t.Fatalf("doing/platform/eps 透传异常: %+v", first.Extra)
	}
	wantFirstGenres := []string{"TV", "日本", "奇幻", "治愈"}
	if !reflect.DeepEqual(first.Genres, wantFirstGenres) {
		t.Fatalf("meta_tags/tags 去重保序异常: got=%v want=%v", first.Genres, wantFirstGenres)
	}

	second := days[0].Items[1]
	if second.Rank != 0 {
		t.Fatalf("未上榜日历条目 Rank 应保持 0，实际=%d", second.Rank)
	}
	if second.Extra["doing"] != 120 {
		t.Fatalf("未上榜条目 doing 应为 120，实际=%+v", second.Extra)
	}
	if !reflect.DeepEqual(second.Genres, []string{"动画"}) {
		t.Fatalf("动画无标签时应兜底 [动画]，实际=%v", second.Genres)
	}

	// 2. BrowseSubjectsWithTotal 字段校验
	subs, total, err := cli.BrowseSubjectsWithTotal(context.Background(), 2, "", "date", 2026, 20, 40)
	if err != nil {
		t.Fatalf("BrowseSubjectsWithTotal failed: %v", err)
	}
	if total != 123 || len(subs) != 4 {
		t.Fatalf("期望 total=123 且 4 条数据，实际 total=%d len=%d", total, len(subs))
	}
	if subs[0].Rank != 15 {
		t.Fatalf("上榜条目应保留真实 rank=15，实际=%d", subs[0].Rank)
	}
	wantSub0Genres := []string{"TV", "漫画改", "科幻", "热血"}
	if !reflect.DeepEqual(subs[0].Genres, wantSub0Genres) {
		t.Fatalf("BrowseSubjects Genres 去重保序异常: got=%v want=%v", subs[0].Genres, wantSub0Genres)
	}
	if subs[0].Extra["platform"] != "TV" || subs[0].Extra["eps"] != 24 || subs[0].Extra["total_episodes"] != 26 || subs[0].Extra["doing"] != 980 {
		t.Fatalf("BrowseSubjects extra 透传异常: %+v", subs[0].Extra)
	}
	if subs[1].Rank != 0 {
		t.Fatalf("未上榜条目严禁回退为 offset+idx+1 造假排名，期望 0，实际=%d", subs[1].Rank)
	}
	if subs[1].Extra["platform"] != "WEB" || subs[1].Extra["eps"] != 10 {
		t.Fatalf("未上榜条目 platform/eps 异常: %+v", subs[1].Extra)
	}
	if subs[2].Type != domain.MediaTypeMovie {
		t.Fatalf("三次元 platform=电影 应识别为电影，实际=%q", subs[2].Type)
	}
	if subs[3].Type != domain.MediaTypeTV || len(subs[3].Genres) != 0 {
		t.Fatalf("三次元日剧不应错判为电影或硬编码动画标签: type=%q genres=%v", subs[3].Type, subs[3].Genres)
	}

	// 3. bgmMediaType 边界用例
	cases := []struct {
		platform string
		want     domain.MediaType
	}{
		{"剧场版", domain.MediaTypeMovie},
		{"movie", domain.MediaTypeMovie},
		{"Movie", domain.MediaTypeMovie},
		{"电影", domain.MediaTypeMovie},
		{" 电影 ", domain.MediaTypeMovie},
		{"TV", domain.MediaTypeTV},
		{"OVA", domain.MediaTypeTV},
		{"WEB", domain.MediaTypeTV},
		{"电视剧", domain.MediaTypeTV},
		{"日剧", domain.MediaTypeTV},
		{"微电影花絮", domain.MediaTypeTV},
		{"", domain.MediaTypeTV},
	}
	for _, tc := range cases {
		if got := bgmMediaType(bgmSubject{Platform: tc.platform}); got != tc.want {
			t.Errorf("bgmMediaType(platform=%q) = %q, want %q", tc.platform, got, tc.want)
		}
	}
}

func TestIssue310_BuildDiscoverCacheKeyDistinguishesWeekday(t *testing.T) {
	k0 := buildDiscoverCacheKey(DiscoverRequest{Sources: []string{SourceBangumi}, Category: "calendar", Weekday: 0}, false, "")
	k3 := buildDiscoverCacheKey(DiscoverRequest{Sources: []string{SourceBangumi}, Category: "calendar", Weekday: 3}, false, "")
	if k0 == k3 {
		t.Fatalf("不同 weekday 不应共享相同缓存键: %q", k0)
	}
}
