package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue311_BangumiYearSeasonSortAndAirDateParsing(t *testing.T) {
	yearCases := []struct {
		raw       string
		wantYear  int
		wantStart int
		wantEnd   int
		wantOK    bool
	}{
		{"", 0, 0, 0, true},
		{"2026", 2026, 0, 0, true},
		{"1999", 1999, 0, 0, true},
		{"2020s", 0, 2020, 2029, true},
		{"2010S", 0, 2010, 2019, true},
		{"1980s", 0, 1980, 1989, true},
		{"2025s", 0, 0, 0, false},
		{"1800", 0, 0, 0, false},
		{"abc", 0, 0, 0, false},
		{"20260", 0, 0, 0, false},
	}
	for _, tc := range yearCases {
		y, ys, ye, ok := ParseBangumiYearParam(tc.raw)
		if y != tc.wantYear || ys != tc.wantStart || ye != tc.wantEnd || ok != tc.wantOK {
			t.Errorf("ParseBangumiYearParam(%q) = (%d,%d,%d,%v), want (%d,%d,%d,%v)",
				tc.raw, y, ys, ye, ok, tc.wantYear, tc.wantStart, tc.wantEnd, tc.wantOK)
		}
	}

	seasonCases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"", "", true},
		{"winter", "WINTER", true},
		{"Q1", "WINTER", true},
		{"spring", "SPRING", true},
		{"q2", "SPRING", true},
		{"SUMMER", "SUMMER", true},
		{"Q3", "SUMMER", true},
		{"fall", "FALL", true},
		{"autumn", "FALL", true},
		{"q4", "FALL", true},
		{"Q5", "", false},
		{"invalid", "", false},
	}
	for _, tc := range seasonCases {
		got, ok := NormalizeBangumiSeason(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeBangumiSeason(%q) = (%q,%v), want (%q,%v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}

	airDateCases := []struct {
		name string
		opts BangumiDiscoverOptions
		want []string
	}{
		{
			name: "decade",
			opts: BangumiDiscoverOptions{YearStart: 2020, YearEnd: 2029},
			want: []string{">=2020-01-01", "<2030-01-01"},
		},
		{
			name: "winter",
			opts: BangumiDiscoverOptions{Year: 2026, Season: "WINTER"},
			want: []string{">=2026-01-01", "<2026-04-01"},
		},
		{
			name: "spring",
			opts: BangumiDiscoverOptions{Year: 2026, Season: "SPRING"},
			want: []string{">=2026-04-01", "<2026-07-01"},
		},
		{
			name: "summer",
			opts: BangumiDiscoverOptions{Year: 2026, Season: "SUMMER"},
			want: []string{">=2026-07-01", "<2026-10-01"},
		},
		{
			name: "fall_year_rollover",
			opts: BangumiDiscoverOptions{Year: 2026, Season: "FALL"},
			want: []string{">=2026-10-01", "<2027-01-01"},
		},
		{
			name: "month_december_rollover",
			opts: BangumiDiscoverOptions{Year: 2026, Month: 12},
			want: []string{">=2026-12-01", "<2027-01-01"},
		},
		{
			name: "single_year_only",
			opts: BangumiDiscoverOptions{Year: 2025},
			want: []string{">=2025-01-01", "<2026-01-01"},
		},
	}
	for _, tc := range airDateCases {
		if got := BuildBangumiAirDateRange(tc.opts); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: BuildBangumiAirDateRange = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIssue311_BangumiDualTrackRoutingSearchRankGuardAndShortCircuit(t *testing.T) {
	var getSubjectsHits atomic.Int32
	var postSearchHits atomic.Int32
	var lastGetQuery string
	var lastPostQuery string
	var lastPostBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v0/subjects":
			getSubjectsHits.Add(1)
			lastGetQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 240,
				"data": []map[string]any{
					{
						"id":             1001,
						"type":           2,
						"name":           "Index Anime",
						"name_cn":        "索引动画",
						"date":           "2026-04-02",
						"platform":       "TV",
						"eps":            12,
						"total_episodes": 12,
						"rating":         map[string]any{"score": 8.2, "total": 900, "rank": 33},
						"collection":     map[string]any{"doing": 2100},
						"meta_tags":      []string{"TV", "原创"},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v0/search/subjects":
			postSearchHits.Add(1)
			lastPostQuery = r.URL.RawQuery
			lastPostBody = nil
			_ = json.NewDecoder(r.Body).Decode(&lastPostBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 3456,
				"data": []map[string]any{
					{
						"id":             2001,
						"type":           2,
						"name":           "Hot Show",
						"name_cn":        "热度榜首",
						"date":           "2025-07-05",
						"platform":       "TV",
						"eps":            24,
						"total_episodes": 24,
						"rating":         map[string]any{"score": 8.7, "total": 4500, "rank": 9},
						"collection":     map[string]any{"doing": 9800},
						"meta_tags":      []string{"TV", "奇幻", "TV"},
						"tags":           []map[string]any{{"name": "奇幻", "count": 100}, {"name": "冒险", "count": 80}},
					},
					{
						"id":       2002,
						"type":     6,
						"name":     "Real Film",
						"name_cn":  "三次元电影",
						"date":     "2025-08-01",
						"platform": "电影",
						"rating":   map[string]any{"score": 0, "total": 0, "rank": 0},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	agg := NewAggregator(AggregatorConfig{Bangumi: cli})
	defer agg.Close()

	// 1. 索引轨：单年+单月+精确 cat 走 GET /v0/subjects，默认 limit=50，MaxOffset=0
	resIndex, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
		SubjectCat:  "1",
		SortBy:      "rank",
		Year:        2026,
		YearRaw:     "2026",
		Month:       4,
		Page:        1,
	})
	if err != nil {
		t.Fatalf("index discover failed: %v", err)
	}
	if getSubjectsHits.Load() != 1 || postSearchHits.Load() != 0 {
		t.Fatalf("期望走 GET /v0/subjects 索引轨，实际 get=%d post=%d", getSubjectsHits.Load(), postSearchHits.Load())
	}
	if resIndex.PageLimit != 50 || resIndex.MaxOffset != 0 || !resIndex.HasTotal || resIndex.Total != 240 {
		t.Fatalf("索引轨分页元信息异常: %+v", resIndex)
	}
	if lastGetQuery != "cat=1&limit=50&month=4&offset=0&sort=rank&type=2&year=2026" {
		t.Fatalf("GET /v0/subjects 查询参数不符: %q", lastGetQuery)
	}

	// 2. 搜索轨：年代区间 + sort=rank 必须走 POST /v0/search/subjects 且强制带 rank:[">0"]、limit=20、MaxOffset=1000
	resDecadeRank, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
		SortBy:      "rank",
		YearRaw:     "2020s",
		Page:        1,
		Limit:       50, // 超出搜索硬上限 20，应自动 clamp 为 20
	})
	if err != nil {
		t.Fatalf("decade rank discover failed: %v", err)
	}
	if postSearchHits.Load() != 1 {
		t.Fatalf("年代区间应走 POST /v0/search/subjects，实际 post=%d", postSearchHits.Load())
	}
	if resDecadeRank.PageLimit != 20 || resDecadeRank.MaxOffset != 1000 || !resDecadeRank.HasTotal || resDecadeRank.Total != 3456 {
		t.Fatalf("搜索轨分页元信息异常: %+v", resDecadeRank)
	}
	if lastPostQuery != "limit=20&offset=0" {
		t.Fatalf("POST /v0/search/subjects 应强制 limit<=20，实际 query=%q", lastPostQuery)
	}
	filterMap, _ := lastPostBody["filter"].(map[string]any)
	if lastPostBody["sort"] != "rank" {
		t.Fatalf("期望 sort=rank，实际=%v", lastPostBody["sort"])
	}
	if !reflect.DeepEqual(filterMap["rank"], []any{">0"}) {
		t.Fatalf("sort=rank 必须强制附加 rank:[\">0\"]，实际=%v", filterMap["rank"])
	}
	if !reflect.DeepEqual(filterMap["air_date"], []any{">=2020-01-01", "<2030-01-01"}) {
		t.Fatalf("2020s air_date 区间异常: %v", filterMap["air_date"])
	}
	// 验证搜索轨复用 PR #315 字段解析规则（rank/doing/genres/platform/eps/三次元电影）
	if len(resDecadeRank.Items) != 2 {
		t.Fatalf("期望 2 条，实际=%d", len(resDecadeRank.Items))
	}
	if resDecadeRank.Items[0].Rank != 9 || resDecadeRank.Items[0].Extra["doing"] != 9800 ||
		!reflect.DeepEqual(resDecadeRank.Items[0].Genres, []string{"TV", "奇幻", "冒险"}) {
		t.Fatalf("搜索轨字段解析异常: %+v", resDecadeRank.Items[0])
	}
	if resDecadeRank.Items[1].Rank != 0 || resDecadeRank.Items[1].Type != domain.MediaTypeMovie {
		t.Fatalf("搜索轨未上榜 rank 与三次元电影识别异常: %+v", resDecadeRank.Items[1])
	}

	// 3. 搜索轨：热度榜（sort=heat）+ 季度（SPRING）不强制带 rank:[">0"]，且支持 cat->meta_tags 映射
	resHeatSeason, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
		SubjectCat:  "1",
		SortBy:      "heat",
		Year:        2026,
		YearRaw:     "2026",
		AnimeSeason: "SPRING",
		Page:        2,
	})
	if err != nil {
		t.Fatalf("heat season discover failed: %v", err)
	}
	if postSearchHits.Load() != 2 {
		t.Fatalf("期望第 2 次命中 POST /v0/search/subjects，实际=%d", postSearchHits.Load())
	}
	if lastPostQuery != "limit=20&offset=20" {
		t.Fatalf("第 2 页 offset 应为 20，实际=%q", lastPostQuery)
	}
	filterMap, _ = lastPostBody["filter"].(map[string]any)
	if lastPostBody["sort"] != "heat" {
		t.Fatalf("期望 sort=heat，实际=%v", lastPostBody["sort"])
	}
	if _, hasRank := filterMap["rank"]; hasRank {
		t.Fatalf("sort=heat 不应附加 rank 过滤，实际=%v", filterMap["rank"])
	}
	if !reflect.DeepEqual(filterMap["air_date"], []any{">=2026-04-01", "<2026-07-01"}) {
		t.Fatalf("2026 SPRING air_date 异常: %v", filterMap["air_date"])
	}
	if !reflect.DeepEqual(filterMap["meta_tags"], []any{"TV"}) {
		t.Fatalf("cat=1 应映射为 meta_tags=[\"TV\"]，实际=%v", filterMap["meta_tags"])
	}
	if resHeatSeason.PageLimit != 20 || resHeatSeason.MaxOffset != 1000 {
		t.Fatalf("热度榜分页元信息异常: %+v", resHeatSeason)
	}

	// 4. offset >= 1000（page=51, limit=20 -> offset=1000）直接短路返回空列表，不发上游请求
	hitsBefore := postSearchHits.Load()
	resOverLimit, err := agg.DiscoverWithMeta(context.Background(), DiscoverRequest{
		Sources:     []string{SourceBangumi},
		Category:    "discover",
		SubjectType: 2,
		SortBy:      "score",
		Page:        51,
	})
	if err != nil {
		t.Fatalf("offset>=1000 short circuit returned error: %v", err)
	}
	if postSearchHits.Load() != hitsBefore {
		t.Fatalf("offset>=1000 应直接短路，严禁发上游请求: before=%d after=%d", hitsBefore, postSearchHits.Load())
	}
	if len(resOverLimit.Items) != 0 || resOverLimit.PageLimit != 20 || resOverLimit.MaxOffset != 1000 {
		t.Fatalf("offset>=1000 返回结果异常: %+v", resOverLimit)
	}
}
