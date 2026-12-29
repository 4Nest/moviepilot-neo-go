package chain

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func TestIssue536_MediaChainGetDetailSupportsIMDBAndPreservesExistingSources(t *testing.T) {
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
				"external_ids": map[string]any{"imdb_id": "tt0944947"},
			})
		case "/find/tt9999999":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []any{},
				"tv_results":    []any{},
			})
		case "/find/tt5000000":
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_message": "bad gateway"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", BaseURL: srv.URL})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	adapter := NewMetadataAggregatorAdapter(agg, tmdbCli)
	mc := NewMediaChain(nil, adapter)
	ctx := context.Background()

	// 1. source=imdb 查电影（含大小写与空白归一化）
	mv, err := mc.GetDetail(ctx, " IMDB ", " TT0133093 ", domain.MediaTypeMovie)
	if err != nil || mv == nil {
		t.Fatalf("GetDetail imdb 电影失败: mv=%+v err=%v", mv, err)
	}
	if mv.TMDBID != 603 || mv.IMDBID != "tt0133093" || mv.Type != domain.MediaTypeMovie || mv.Year != "1999" {
		t.Fatalf("电影详情字段不符: %+v", mv)
	}

	// 2. source=imdb_id 查电视剧
	tv, err := mc.GetDetail(ctx, "imdb_id", "tt0944947", domain.MediaTypeTV)
	if err != nil || tv == nil {
		t.Fatalf("GetDetail imdb 电视剧失败: tv=%+v err=%v", tv, err)
	}
	if tv.TMDBID != 1399 || tv.IMDBID != "tt0944947" || tv.Type != domain.MediaTypeTV || tv.Year != "2011" {
		t.Fatalf("电视剧详情字段不符: %+v", tv)
	}

	// 3. 非法 IMDB ID 返回明确错误
	if _, err := mc.GetDetail(ctx, "imdb", "invalid-id", domain.MediaTypeMovie); !errors.Is(err, metadata.ErrInvalidIMDBID) {
		t.Fatalf("非法 IMDB ID 应返回 ErrInvalidIMDBID，实际=%v", err)
	}

	// 4. 查无结果返回 ErrNoMetadataResult
	if _, err := mc.GetDetail(ctx, "imdb", "tt9999999", domain.MediaTypeMovie); !errors.Is(err, metadata.ErrNoMetadataResult) {
		t.Fatalf("未命中 IMDB ID 应返回 ErrNoMetadataResult，实际=%v", err)
	}

	// 5. 上游 502 返回明确错误
	if _, err := mc.GetDetail(ctx, "imdb", "tt5000000", domain.MediaTypeMovie); err == nil || errors.Is(err, metadata.ErrNoMetadataResult) {
		t.Fatalf("上游故障应返回明确错误，实际=%v", err)
	}

	// 6. 原有 source=tmdb 行为无回归
	tmdbMv, err := mc.GetDetail(ctx, "tmdb", "603", domain.MediaTypeMovie)
	if err != nil || tmdbMv == nil || tmdbMv.TMDBID != 603 || tmdbMv.IMDBID != "tt0133093" {
		t.Fatalf("原有 tmdb 源查询出现回归: info=%+v err=%v", tmdbMv, err)
	}

	// 7. 未配置 TMDB 或未装配 metadata 网关时返回明确不可用错误
	unconfiguredAdapter := NewMetadataAggregatorAdapter(metadata.NewAggregator(metadata.AggregatorConfig{}), nil)
	if _, err := unconfiguredAdapter.GetMediaDetail(ctx, "imdb", "tt0133093", domain.MediaTypeMovie); !errors.Is(err, metadata.ErrMetadataProviderUnavailable) {
		t.Fatalf("TMDB 未配置应返回 ErrMetadataProviderUnavailable，实际=%v", err)
	}
	nilMetaChain := NewMediaChain(nil, nil)
	if _, err := nilMetaChain.GetDetail(ctx, "imdb", "tt0133093", domain.MediaTypeMovie); !errors.Is(err, metadata.ErrMetadataProviderUnavailable) {
		t.Fatalf("metadata 网关为空应返回 ErrMetadataProviderUnavailable，实际=%v", err)
	}
}
