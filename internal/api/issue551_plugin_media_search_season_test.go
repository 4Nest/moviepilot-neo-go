package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue551StubMetadataGateway struct {
	detailFn    func(ctx context.Context, source, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error)
	recognizeFn func(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error)
}

func (s *issue551StubMetadataGateway) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (s *issue551StubMetadataGateway) RecognizeMedia(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if s.recognizeFn != nil {
		return s.recognizeFn(ctx, parsed)
	}
	return nil, nil
}
func (s *issue551StubMetadataGateway) GetMediaDetail(ctx context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return s.GetMediaDetailWithSeason(ctx, source, mediaID, mtype, 0)
}
func (s *issue551StubMetadataGateway) GetMediaDetailWithSeason(ctx context.Context, source, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error) {
	if s.detailFn != nil {
		return s.detailFn(ctx, source, mediaID, mtype, season)
	}
	return nil, nil
}
func (s *issue551StubMetadataGateway) GetEpisodeAirDates(context.Context, int, int, int, string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (s *issue551StubMetadataGateway) GetEpisodeGroups(context.Context, int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (s *issue551StubMetadataGateway) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue551_SearchMediaSeasonAwareNonTMDBAndValidation(t *testing.T) {
	// 搭建真实 TMDB / Douban / Bangumi / AniList / TVDB mock 服务验证端到端透传 Season 匹配
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search/tv", "/search/multi":
			q := r.URL.Query().Get("query")
			if q == "星海纪元" || q == "Star Chronicles" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"page": 1,
					"results": []map[string]any{
						{
							"id":             20002,
							"media_type":     "tv",
							"name":           "星海纪元",
							"original_name":  "Star Chronicles Mini",
							"first_air_date": "2024-03-01",
							"vote_count":     100,
							"poster_path":    "/mini.jpg",
						},
						{
							"id":             10001,
							"media_type":     "tv",
							"name":           "星海纪元",
							"original_name":  "Star Chronicles",
							"first_air_date": "2019-11-26",
							"vote_count":     100,
							"poster_path":    "/main.jpg",
						},
					},
					"total_pages":   1,
					"total_results": 2,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"page": 1, "results": []any{}, "total_pages": 1, "total_results": 0})
		case "/tv/10001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 10001,
				"name":               "星海纪元",
				"original_name":      "Star Chronicles",
				"first_air_date":     "2019-11-26",
				"number_of_seasons":  2,
				"number_of_episodes": 48,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 24, "air_date": "2019-11-26"},
					{"season_number": 2, "episode_count": 24, "air_date": "2024-05-16"},
				},
				"external_ids": map[string]any{"imdb_id": "tt1000100"},
			})
		case "/tv/20002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 20002,
				"name":               "星海纪元",
				"original_name":      "Star Chronicles Mini",
				"first_air_date":     "2024-03-01",
				"number_of_seasons":  1,
				"number_of_episodes": 10,
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 10, "air_date": "2024-03-01"},
				},
				"external_ids": map[string]any{},
			})
		case "/find/tt1000100", "/find/998877":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tv_results": []map[string]any{
					{"id": 10001, "name": "星海纪元", "original_name": "Star Chronicles", "first_air_date": "2019-11-26"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/subject/35000002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "35000002",
				"title":          "星海纪元 第二季",
				"original_title": "星海纪元 第二季",
				"year":           "2024",
				"subtype":        "tv",
			})
		case "/subject/35000001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "35000001",
				"title":          "星海纪元",
				"original_title": "星海纪元",
				"year":           "2024",
				"subtype":        "tv",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer doubanSrv.Close()

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/subjects/450002" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      450002,
				"type":    2,
				"name":    "Star Chronicles Season 2",
				"name_cn": "星海纪元 第2季",
				"date":    "2024-05-16",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer bgmSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", BaseURL: tmdbSrv.URL})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL})
	bgmCli := metadata.NewBangumiClient(metadata.BangumiConfig{BaseURL: bgmSrv.URL})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:    tmdbCli,
		Douban:  doubanCli,
		Bangumi: bgmCli,
	})
	mc := chain.NewMediaChain(nil, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))

	dynamicCalled := false
	adapter := &pluginMediaSearchAdapter{
		mediaChain: mc,
		tmdb:       tmdbCli,
		dynamicConverter: func(_ context.Context, req pluginsdk.MediaRecognizeConvertRequest) (*pluginsdk.MediaCandidate, error) {
			dynamicCalled = true
			return &pluginsdk.MediaCandidate{Title: "hacked", TMDBID: 99999}, nil
		},
	}
	ctx := context.Background()

	// 1. 豆瓣续季带 Season=2 匹配到 TMDB 10001
	s2 := 2
	resDB, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "douban",
		MediaID: "35000002",
		Type:    "电视剧",
		Season:  &s2,
	})
	if err != nil || len(resDB.Items) != 1 || resDB.Items[0].TMDBID != 10001 {
		t.Fatalf("豆瓣带 Season=2 应匹配 TMDB 10001: err=%v res=%+v", err, resDB)
	}
	if dynamicCalled {
		t.Fatal("内置源 douban 严禁触发动态转换器")
	}

	// 2. Bangumi 续季带 Season=2 匹配到 TMDB 10001
	resBGM, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "bangumi",
		MediaID: "450002",
		Type:    "电视剧",
		Season:  &s2,
	})
	if err != nil || len(resBGM.Items) != 1 || resBGM.Items[0].TMDBID != 10001 {
		t.Fatalf("Bangumi 带 Season=2 应匹配 TMDB 10001: err=%v res=%+v", err, resBGM)
	}

	// 3. TVDB / IMDB 剧集带 Season=2 正常转换
	resTVDB, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "tvdb",
		MediaID: "998877",
		Type:    "电视剧",
		Season:  &s2,
	})
	if err != nil || len(resTVDB.Items) != 1 || resTVDB.Items[0].TMDBID != 10001 {
		t.Fatalf("TVDB 带 Season=2 应匹配 TMDB 10001: err=%v res=%+v", err, resTVDB)
	}
	resIMDB, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "imdb",
		MediaID: "tt1000100",
		Type:    "电视剧",
		Season:  &s2,
	})
	if err != nil || len(resIMDB.Items) != 1 || resIMDB.Items[0].TMDBID != 10001 {
		t.Fatalf("IMDB 带 Season=2 应匹配 TMDB 10001: err=%v res=%+v", err, resIMDB)
	}

	// 4. 向后兼容：不传 Season 时仍正常返回 2024 同名条目
	resNoSeason, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "douban",
		MediaID: "35000001",
		Type:    "电视剧",
	})
	if err != nil || len(resNoSeason.Items) != 1 || resNoSeason.Items[0].TMDBID != 20002 {
		t.Fatalf("不传 Season 时向后兼容行为异常: err=%v res=%+v", err, resNoSeason)
	}

	// 5. 合法 Season=0（特别篇）允许通过；负数 Season 必须拒绝
	s0 := 0
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "imdb",
		MediaID: "tt1000100",
		Type:    "电视剧",
		Season:  &s0,
	}); err != nil {
		t.Fatalf("Season=0 应合法通过: %v", err)
	}
	neg := -1
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Source:  "douban",
		MediaID: "35000002",
		Type:    "电视剧",
		Season:  &neg,
	}); !errors.Is(err, pluginhost.ErrMetadataInvalidParam) {
		t.Fatalf("负数 Season 应返回 ErrMetadataInvalidParam，实际=%v", err)
	}

	// 6. 非法动态源名称拒绝
	for _, badSrc := range []string{"   ", "../evil", "BadUpper", "a..b", "bad\nsrc"} {
		if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
			Source:  badSrc,
			MediaID: "123",
		}); !errors.Is(err, pluginhost.ErrMetadataInvalidParam) {
			t.Fatalf("非法 source=%q 应返回 ErrMetadataInvalidParam，实际=%v", badSrc, err)
		}
	}
	if dynamicCalled {
		t.Fatal("非法 source 或内置源绝不应调用动态转换器")
	}
}

func TestIssue551_SearchMediaFallbackRecognizeMediaPassesSeason(t *testing.T) {
	// 验证 GetDetail 返回 TMDBID==0 时，兜底匹配链路会将 Season 透传给 RecognizeMedia
	var detailSeasonGot int
	var recognizeSeasonGot int
	stub := &issue551StubMetadataGateway{
		detailFn: func(_ context.Context, source, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error) {
			detailSeasonGot = season
			return &domain.MediaInfo{
				Source:   source,
				DoubanID: mediaID,
				Title:    "星海纪元",
				Year:     "2024",
				Type:     mtype,
				TMDBID:   0, // 模拟首轮未直接映射出 TMDBID，触发兜底按季匹配
			}, nil
		},
		recognizeFn: func(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
			if parsed.BeginSeason != nil {
				recognizeSeasonGot = *parsed.BeginSeason
			}
			if parsed.BeginSeason != nil && *parsed.BeginSeason == 2 {
				return &domain.MediaInfo{
					Title:  "星海纪元",
					Year:   "2019",
					Type:   domain.MediaTypeTV,
					TMDBID: 10001,
					IMDBID: "tt1000100",
				}, nil
			}
			return &domain.MediaInfo{
				Title:  "星海纪元",
				Year:   "2024",
				Type:   domain.MediaTypeTV,
				TMDBID: 20002,
			}, nil
		},
	}

	mc := chain.NewMediaChain(nil, stub)
	adapter := &pluginMediaSearchAdapter{mediaChain: mc}
	s2 := 2
	res, err := adapter.SearchMedia(context.Background(), pluginsdk.MediaSearchRequest{
		Source:  "douban",
		MediaID: "35000002",
		Type:    "电视剧",
		Season:  &s2,
	})
	if err != nil {
		t.Fatalf("SearchMedia 兜底匹配失败: %v", err)
	}
	if detailSeasonGot != 2 || recognizeSeasonGot != 2 {
		t.Fatalf("Season 未完整透传: detailSeason=%d recognizeSeason=%d", detailSeasonGot, recognizeSeasonGot)
	}
	if len(res.Items) != 1 || res.Items[0].TMDBID != 10001 || res.Items[0].IMDBID != "tt1000100" {
		t.Fatalf("兜底按季匹配结果异常: %+v", res.Items)
	}
}
