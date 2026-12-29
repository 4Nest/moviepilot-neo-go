package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue536_PluginSearchMediaIMDBConversionAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/tt0133093":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{
					{"id": 603, "title": "黑客帝国", "original_title": "The Matrix", "release_date": "1999-03-31"},
				},
			})
		case "/movie/603":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             603,
				"title":          "黑客帝国",
				"original_title": "The Matrix",
				"release_date":   "1999-03-31",
				"overview":       "A computer hacker learns about the true nature of reality.",
				"external_ids":   map[string]any{"imdb_id": "tt0133093"},
			})
		case "/find/tt0944947":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tv_results": []map[string]any{
					{"id": 1399, "name": "权力的游戏", "original_name": "Game of Thrones", "first_air_date": "2011-04-17"},
				},
			})
		case "/tv/1399":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                1399,
				"name":              "权力的游戏",
				"original_name":     "Game of Thrones",
				"first_air_date":    "2011-04-17",
				"number_of_seasons": 8,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 10},
				},
				"external_ids": map[string]any{},
			})
		case "/find/tt9999999":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []any{},
				"tv_results":    []any{},
			})
		case "/find/tt5000000":
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_message": "tmdb internal error"})
		case "/search/multi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{"id": 603, "media_type": "movie", "title": "黑客帝国", "original_title": "The Matrix", "release_date": "1999-03-31"},
				},
				"total_pages":   1,
				"total_results": 1,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", BaseURL: srv.URL})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	mc := chain.NewMediaChain(nil, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
	adapter := &pluginMediaSearchAdapter{
		mediaChain: mc,
		tmdb:       tmdbCli,
	}
	ctx := context.Background()

	// 1. source=imdb + media_id 转换电影
	res1, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  " IMDB ",
		MediaID: " tt0133093 ",
		Type:    "电影",
	})
	if err != nil {
		t.Fatalf("source=imdb + media_id 转换电影失败: %v", err)
	}
	if len(res1.Items) != 1 || res1.Items[0].TMDBID != 603 || res1.Items[0].IMDBID != "tt0133093" || res1.Items[0].Type != "电影" || res1.Items[0].Year != "1999" {
		t.Fatalf("电影候选字段异常: %+v", res1.Items)
	}

	// 2. 仅通过 imdb_id 请求字段转换电视剧（带大小写/空白，且 TMDB external_ids 缺失时自动回填 imdb_id）
	res2, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		IMDBID: " TT0944947 ",
		Type:   "电视剧",
	})
	if err != nil {
		t.Fatalf("imdb_id 字段转换电视剧失败: %v", err)
	}
	if len(res2.Items) != 1 || res2.Items[0].TMDBID != 1399 || res2.Items[0].IMDBID != "tt0944947" || res2.Items[0].Type != "电视剧" || res2.Items[0].Title != "权力的游戏" {
		t.Fatalf("电视剧候选字段异常: %+v", res2.Items)
	}

	// 3. source=imdb + imdb_id（media_id 留空）及两者一致时正常转换
	res3, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source: "imdb",
		IMDBID: "tt0133093",
	})
	if err != nil || len(res3.Items) != 1 || res3.Items[0].TMDBID != 603 {
		t.Fatalf("source=imdb + imdb_id 转换失败: res=%+v err=%v", res3, err)
	}
	res4, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "imdb",
		MediaID: "TT0133093",
		IMDBID:  "tt0133093",
	})
	if err != nil || len(res4.Items) != 1 || res4.Items[0].TMDBID != 603 {
		t.Fatalf("source=imdb 且 media_id/imdb_id 大小写等价应通过: res=%+v err=%v", res4, err)
	}

	// 4. 明确错误语义：缺失 ID / 非法格式 / 路径穿越 / 冲突 / 带 keyword 也不得静默降级
	invalidReqs := []pluginsdk.MediaSearchRequest{
		{Source: "imdb"},
		{Source: "imdb", MediaID: "123456"},
		{IMDBID: "tt0133093/../movie/603"},
		{IMDBID: "invalid-imdb", Keyword: "黑客帝国"},
		{Source: "imdb", MediaID: "tt0133093", IMDBID: "tt0944947"},
	}
	for i, req := range invalidReqs {
		if _, err := adapter.SearchMedia(ctx, req); !errors.Is(err, pluginhost.ErrMetadataInvalidParam) {
			t.Fatalf("用例 %d 应返回 ErrMetadataInvalidParam，实际=%v", i, err)
		}
	}

	// 5. 查无结果返回 ErrMetadataNotFound（严禁返回空成功列表）
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{IMDBID: "tt9999999"}); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("IMDB 未命中应返回 ErrMetadataNotFound，实际=%v", err)
	}

	// 6. 上游 500 报错必须返回明确错误
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Source: "imdb", MediaID: "tt5000000"}); err == nil || errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("IMDB 上游报错应透传错误，实际=%v", err)
	}

	// 7. 未配置 TMDB 或 mediaChain 为空返回 ErrMetadataUnavailable
	unconfiguredMC := chain.NewMediaChain(nil, chain.NewMetadataAggregatorAdapter(metadata.NewAggregator(metadata.AggregatorConfig{}), nil))
	unconfiguredAdapter := &pluginMediaSearchAdapter{mediaChain: unconfiguredMC}
	if _, err := unconfiguredAdapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{IMDBID: "tt0133093"}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("TMDB 未配置应返回 ErrMetadataUnavailable，实际=%v", err)
	}
	nilAdapter := &pluginMediaSearchAdapter{}
	if _, err := nilAdapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{IMDBID: "tt0133093"}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("mediaChain 为空时 IMDB 请求应返回 ErrMetadataUnavailable，实际=%v", err)
	}

	// 8. 向后兼容：原有 tmdb_id、source=tmdb、关键词搜索与空请求均无回归
	tmdbRes, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{TMDBID: 603, Type: "电影"})
	if err != nil || len(tmdbRes.Items) != 1 || tmdbRes.Items[0].TMDBID != 603 || tmdbRes.Items[0].IMDBID != "tt0133093" {
		t.Fatalf("原有 tmdb_id 查询回归: res=%+v err=%v", tmdbRes, err)
	}
	kwRes, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Keyword: "黑客帝国", Limit: 5})
	if err != nil || len(kwRes.Items) != 1 || kwRes.Items[0].TMDBID != 603 {
		t.Fatalf("原有关键词搜索回归: res=%+v err=%v", kwRes, err)
	}
	emptyRes, err := nilAdapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Keyword: "黑客帝国"})
	if err != nil || len(emptyRes.Items) != 0 {
		t.Fatalf("原有 mediaChain=nil 非 IMDB 行为回归: res=%+v err=%v", emptyRes, err)
	}
}
