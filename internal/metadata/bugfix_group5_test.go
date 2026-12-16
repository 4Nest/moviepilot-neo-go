package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug087_DoubanDiscoverCursorSkipsFilteredCardsWithoutDuplicate 验证豆瓣 Discover 过滤 chart/playlist 后跨页零重复、零缺项。
func TestBug087_DoubanDiscoverCursorSkipsFilteredCardsWithoutDuplicate(t *testing.T) {
	allItems := []map[string]any{
		{"id": "101", "type": "movie", "title": "A", "year": "2026"},
		{"id": "chart_1", "type": "chart", "title": "推广榜"},
		{"id": "102", "type": "movie", "title": "B", "year": "2026"},
		{"id": "103", "type": "movie", "title": "C", "year": "2026"},
		{"id": "pl_1", "type": "playlist", "title": "片单"},
		{"id": "104", "type": "movie", "title": "D", "year": "2026"},
		{"id": "105", "type": "movie", "title": "E", "year": "2026"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		count, _ := strconv.Atoi(r.URL.Query().Get("count"))
		if start < 0 {
			start = 0
		}
		if start >= len(allItems) {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			return
		}
		end := start + count
		if end > len(allItems) {
			end = len(allItems)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": allItems[start:end]})
	}))
	defer srv.Close()

	cli := NewDoubanClient(DoubanConfig{RexxarBaseURL: srv.URL, HTTPClient: srv.Client()})
	ctx := context.Background()

	p1, err := cli.Discover(ctx, domain.MediaTypeMovie, "U", "", 0, 2)
	if err != nil || len(p1) != 2 || p1[0].Title != "A" || p1[1].Title != "B" {
		t.Fatalf("第 1 页期望 [A, B]，实际 err=%v items=%+v", err, p1)
	}

	p2, err := cli.Discover(ctx, domain.MediaTypeMovie, "U", "", 2, 2)
	if err != nil || len(p2) != 2 || p2[0].Title != "C" || p2[1].Title != "D" {
		t.Fatalf("第 2 页期望 [C, D]（无重复 B、无遗漏 C），实际 err=%v items=%+v", err, p2)
	}

	p3, err := cli.Discover(ctx, domain.MediaTypeMovie, "U", "", 4, 2)
	if err != nil || len(p3) != 1 || p3[0].Title != "E" {
		t.Fatalf("第 3 页期望 [E]，实际 err=%v items=%+v", err, p3)
	}
}

// TestBug088_DoubanWebSuggestDoesNotPolluteOriginalTitle 验证豆瓣 Web 搜索回退绝不把 sub_title 卡片信息行赋给 OriginalTitle。
func TestBug088_DoubanWebSuggestDoesNotPolluteOriginalTitle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/j/subject_suggest" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":        "36000001",
					"title":     "好东西",
					"sub_title": "2024 / 中国大陆 / 剧情 喜剧",
					"year":      "2024",
					"type":      "movie",
					"img":       "https://img.doubanio.com/a.jpg",
				},
			})
			return
		}
		http.Error(w, "rexxar unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cli := NewDoubanClient(DoubanConfig{RexxarBaseURL: srv.URL + "/rexxar", WebBaseURL: srv.URL, HTTPClient: srv.Client()})
	cands, err := cli.searchWebSuggest(context.Background(), "好东西", 5)
	if err != nil || len(cands) != 1 {
		t.Fatalf("searchWebSuggest 失败: err=%v cands=%+v", err, cands)
	}
	if cands[0].originalTitle != "" {
		t.Fatalf("sub_title 不得写入 originalTitle，实际=%q", cands[0].originalTitle)
	}
	if cands[0].subtitle != "2024 / 中国大陆 / 剧情 喜剧" {
		t.Fatalf("sub_title 应保留在 subtitle 中，实际=%q", cands[0].subtitle)
	}
}

// TestBug143_IsShortDramaTextExplicitOverridesAnimationFlag 验证显式短剧在动漫频道下仍被过滤，同时正规动漫不被剧情词误杀。
func TestBug143_IsShortDramaTextExplicitOverridesAnimationFlag(t *testing.T) {
	if !IsShortDramaText("某部作品", "精彩简介", []string{"短剧", "动漫"}, true) {
		t.Fatalf("带显式短剧标签的动漫频道条目应返回 true")
	}
	if !IsShortDramaText("某部微短剧", "2026 / 动画", []string{"动画"}, true) {
		t.Fatalf("标题含微短剧的动漫条目应返回 true")
	}
	// 正规国漫含修仙/重生等剧情词且无显式短剧标签，仍受动漫防误杀保护
	if IsShortDramaText("凡人修仙传", "重生之突破炼气期", []string{"动画", "国创"}, true) {
		t.Fatalf("正规动漫不应被剧情正则误杀")
	}
}

// TestBug156And160_AggregatorProviderIsolationAndSearchSourceWhitelist 验证人物 provider 隔离与搜索源白名单。
func TestBug156And160_AggregatorProviderIsolationAndSearchSourceWhitelist(t *testing.T) {
	agg := NewAggregator(AggregatorConfig{})
	ctx := context.Background()

	if _, err := agg.GetPersonDetailByProvider(ctx, SourceBangumi, 1); !errors.Is(err, ErrPersonProviderUnsupported) {
		t.Fatalf("bangumi 人物详情应返回 ErrPersonProviderUnsupported，实际=%v", err)
	}
	if _, err := agg.GetPersonCreditsByProvider(ctx, SourceAniList, 1); !errors.Is(err, ErrPersonProviderUnsupported) {
		t.Fatalf("anilist 人物作品应返回 ErrPersonProviderUnsupported，实际=%v", err)
	}
	if _, err := agg.SearchBySource(ctx, "BT4E_BOGUS_SOURCE", "Dune", domain.MediaTypeMovie, 1); !errors.Is(err, ErrUnsupportedSearchSource) {
		t.Fatalf("未知 source 应返回 ErrUnsupportedSearchSource，实际=%v", err)
	}
	if IsValidSearchSource("BT4E_BOGUS_SOURCE") || !IsValidSearchSource("tmdb") || !IsValidSearchSource("douban") {
		t.Fatalf("IsValidSearchSource 白名单判定异常")
	}
}
