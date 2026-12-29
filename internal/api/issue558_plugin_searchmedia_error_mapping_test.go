package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue558StubMetadataGateway struct {
	detailFn func(ctx context.Context, source, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error)
	searchFn func(ctx context.Context, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error)
}

func (s *issue558StubMetadataGateway) SearchMedia(ctx context.Context, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
	if s.searchFn != nil {
		return s.searchFn(ctx, keyword, mtype, page)
	}
	return nil, nil
}
func (s *issue558StubMetadataGateway) RecognizeMedia(context.Context, *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (s *issue558StubMetadataGateway) GetMediaDetail(ctx context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return s.GetMediaDetailWithSeason(ctx, source, mediaID, mtype, 0)
}
func (s *issue558StubMetadataGateway) GetMediaDetailWithSeason(ctx context.Context, source, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error) {
	if s.detailFn != nil {
		return s.detailFn(ctx, source, mediaID, mtype, season)
	}
	return nil, nil
}
func (s *issue558StubMetadataGateway) GetEpisodeAirDates(context.Context, int, int, int, string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (s *issue558StubMetadataGateway) GetEpisodeGroups(context.Context, int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (s *issue558StubMetadataGateway) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue558_SearchMediaNonIMDBErrorMappingEndToEnd(t *testing.T) {
	ctx := context.Background()

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/find/tt9999999", "/find/999999":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []any{},
				"tv_results":    []any{},
			})
		case "/find/tt5000000", "/movie/500001":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/subject/500001" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer doubanSrv.Close()

	bgmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/subjects/500001" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer bgmSrv.Close()

	anilistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id, _ := body.Variables["id"].(float64)
		w.Header().Set("Content-Type", "application/json")
		if int(id) == 500001 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Media": nil}})
	}))
	defer anilistSrv.Close()

	tvdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"token": "mock-jwt"}})
		case "/series/500001/extended":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tvdbSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", BaseURL: tmdbSrv.URL})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:    tmdbCli,
		Douban:  metadata.NewDoubanClient(metadata.DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL}),
		Bangumi: metadata.NewBangumiClient(metadata.BangumiConfig{BaseURL: bgmSrv.URL}),
		AniList: metadata.NewAniListClient(metadata.AniListConfig{Endpoint: anilistSrv.URL}),
		TVDB:    metadata.NewTVDBClient(metadata.TVDBConfig{APIKey: "test-tvdb", BaseURL: tvdbSrv.URL}),
	})
	adapter := &pluginMediaSearchAdapter{
		mediaChain: chain.NewMediaChain(nil, chain.NewMetadataAggregatorAdapter(agg, tmdbCli)),
		tmdb:       tmdbCli,
	}

	// 1. 内置非 IMDB 来源（douban / bangumi / anilist / tvdb / tmdb）无匹配应统一映射为 ErrMetadataNotFound
	notFoundReqs := []pluginsdk.MediaSearchRequest{
		{Source: "douban", MediaID: "404001", Type: "电视剧"},
		{Source: "bangumi", MediaID: "404001", Type: "电视剧"},
		{Source: "anilist", MediaID: "404001", Type: "电视剧"},
		{Source: "tvdb", MediaID: "999999", Type: "电视剧"},
		{Source: "tmdb", MediaID: "404001", Type: "电影"},
	}
	for _, req := range notFoundReqs {
		if _, err := adapter.SearchMedia(ctx, req); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
			t.Fatalf("source=%s media_id=%s 无匹配应返回 ErrMetadataNotFound，实际=%v", req.Source, req.MediaID, err)
		}
	}

	// 2. 内置非 IMDB 来源真实上游 500 错误不得被误映射为 ErrMetadataNotFound 或 ErrMetadataUnavailable
	upstreamErrReqs := []pluginsdk.MediaSearchRequest{
		{Source: "douban", MediaID: "500001", Type: "电视剧"},
		{Source: "bangumi", MediaID: "500001", Type: "电视剧"},
		{Source: "anilist", MediaID: "500001", Type: "电视剧"},
		{Source: "tvdb", MediaID: "500001", Type: "电视剧"},
		{Source: "tmdb", MediaID: "500001", Type: "电影"},
	}
	for _, req := range upstreamErrReqs {
		_, err := adapter.SearchMedia(ctx, req)
		if err == nil || errors.Is(err, pluginhost.ErrMetadataNotFound) || errors.Is(err, pluginhost.ErrMetadataUnavailable) {
			t.Fatalf("source=%s 上游 500 应透传为 500 类错误，实际=%v", req.Source, err)
		}
	}

	// 3. IMDB 现有行为不回归：无效 ID (400)、无匹配 (404)、上游 500、未配置 (503)
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Source: "imdb", MediaID: "bad-id"}); !errors.Is(err, pluginhost.ErrMetadataInvalidParam) {
		t.Fatalf("IMDB 非法 ID 应返回 ErrMetadataInvalidParam，实际=%v", err)
	}
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Source: "imdb", MediaID: "tt9999999"}); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("IMDB 未命中应返回 ErrMetadataNotFound，实际=%v", err)
	}
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Source: "imdb", MediaID: "tt5000000"}); err == nil || errors.Is(err, pluginhost.ErrMetadataNotFound) || errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("IMDB 上游 500 应透传错误，实际=%v", err)
	}

	unconfiguredAgg := metadata.NewAggregator(metadata.AggregatorConfig{})
	unconfiguredAdapter := &pluginMediaSearchAdapter{
		mediaChain: chain.NewMediaChain(nil, chain.NewMetadataAggregatorAdapter(unconfiguredAgg, nil)),
	}
	if _, err := unconfiguredAdapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{IMDBID: "tt0133093"}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("IMDB 未配置 TMDB 应返回 ErrMetadataUnavailable，实际=%v", err)
	}
	// 未装配对应客户端时，Aggregator 返回裸 ErrNoMetadataResult，非 IMDB 来源同样应映射为 ErrMetadataNotFound
	if _, err := unconfiguredAdapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Source: "douban", MediaID: "123456", Type: "电视剧"}); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("未装配豆瓣客户端触发 ErrNoMetadataResult 时应返回 ErrMetadataNotFound，实际=%v", err)
	}
}

func TestIssue558_SearchMediaNegCacheUnavailableAndKeywordMapping(t *testing.T) {
	ctx := context.Background()

	stub := &issue558StubMetadataGateway{
		detailFn: func(_ context.Context, source, mediaID string, _ domain.MediaType, _ int) (*domain.MediaInfo, error) {
			switch mediaID {
			case "negcache":
				return nil, fmt.Errorf("%w: 缓存命中：未匹配到对应影视条目（负缓存剩余 29m）", metadata.ErrNoMetadataResult)
			case "unavailable":
				return nil, fmt.Errorf("%w: %s 提供者暂不可用", metadata.ErrMetadataProviderUnavailable, source)
			default:
				return nil, metadata.ErrNoMetadataResult
			}
		},
		searchFn: func(_ context.Context, keyword string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
			switch keyword {
			case "kw-not-found":
				return nil, metadata.ErrNoMetadataResult
			case "kw-unavailable":
				return nil, fmt.Errorf("%w: 上游暂不可用", metadata.ErrMetadataProviderUnavailable)
			default:
				return nil, errors.New("unexpected upstream error")
			}
		},
	}
	adapter := &pluginMediaSearchAdapter{
		mediaChain: chain.NewMediaChain(nil, stub),
	}

	// 1. 内置非 IMDB 来源负缓存命中 -> ErrMetadataNotFound
	for _, src := range []string{"douban", "bangumi", "anilist", "tvdb", "tmdb"} {
		if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
			Source:  src,
			MediaID: "negcache",
			Type:    "电视剧",
		}); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
			t.Fatalf("source=%s 负缓存未命中应返回 ErrMetadataNotFound，实际=%v", src, err)
		}
	}

	// 2. 内置非 IMDB 来源提供者不可用 -> ErrMetadataUnavailable
	for _, src := range []string{"douban", "bangumi", "anilist", "tvdb", "tmdb"} {
		if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
			Source:  src,
			MediaID: "unavailable",
			Type:    "电视剧",
		}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
			t.Fatalf("source=%s 提供者不可用应返回 ErrMetadataUnavailable，实际=%v", src, err)
		}
	}

	// 3. 关键词搜索路径统一映射哨兵错误
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Keyword: "kw-not-found"}); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("关键词搜索 ErrNoMetadataResult 应返回 ErrMetadataNotFound，实际=%v", err)
	}
	if _, err := adapter.SearchMedia(ctx, pluginsdk.MediaSearchRequest{Keyword: "kw-unavailable"}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("关键词搜索 ErrMetadataProviderUnavailable 应返回 ErrMetadataUnavailable，实际=%v", err)
	}
}

func TestIssue558_PluginMetadataAdapterGetTMDBAndMatchTMDBErrors(t *testing.T) {
	ctx := context.Background()

	// 未初始化客户端 -> ErrMetadataUnavailable
	nilMeta := &pluginMetadataAdapter{}
	if _, err := nilMeta.GetTMDB(ctx, "movie", 123, ""); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("GetTMDB 未初始化应返回 ErrMetadataUnavailable，实际=%v", err)
	}
	if _, err := nilMeta.MatchTMDB(ctx, pluginsdk.TMDBMatchRequest{Name: "测试"}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("MatchTMDB 未初始化应返回 ErrMetadataUnavailable，实际=%v", err)
	}
	if _, err := nilMeta.GetDouban(ctx, "123456", "tv"); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("GetDouban 未初始化应返回 ErrMetadataUnavailable，实际=%v", err)
	}

	// TMDB 404 -> ErrMetadataNotFound，未配置凭证 -> ErrMetadataUnavailable
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rexxar/subject/404001" || r.URL.Path == "/web/subject/404001/":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/rexxar/subject/35004031" || r.URL.Path == "/web/subject/35004031/":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/rexxar/subject/403001" || r.URL.Path == "/web/subject/403001/":
			w.WriteHeader(http.StatusForbidden)
		case r.URL.Path == "/rexxar/subject/500001" || r.URL.Path == "/web/subject/500001/":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer doubanSrv.Close()

	configuredMeta := &pluginMetadataAdapter{
		tmdb:   metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: "test-key", BaseURL: tmdbSrv.URL}),
		douban: metadata.NewDoubanClient(metadata.DoubanConfig{RexxarBaseURL: doubanSrv.URL + "/rexxar", WebBaseURL: doubanSrv.URL + "/web"}),
	}
	if _, err := configuredMeta.GetTMDB(ctx, "movie", 404001, ""); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("GetTMDB 404 应返回 ErrMetadataNotFound，实际=%v", err)
	}
	if _, err := configuredMeta.MatchTMDB(ctx, pluginsdk.TMDBMatchRequest{Name: "   "}); !errors.Is(err, pluginhost.ErrMetadataInvalidParam) {
		t.Fatalf("MatchTMDB 空名称应返回 ErrMetadataInvalidParam，实际=%v", err)
	}
	if _, err := configuredMeta.GetDouban(ctx, "invalid-id", "tv"); !errors.Is(err, pluginhost.ErrMetadataInvalidParam) {
		t.Fatalf("GetDouban 无效 ID 应返回 ErrMetadataInvalidParam，实际=%v", err)
	}
	if _, err := configuredMeta.GetDouban(ctx, "404001", "tv"); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("GetDouban 404 应返回 ErrMetadataNotFound，实际=%v", err)
	}
	if _, err := configuredMeta.GetDouban(ctx, "35004031", "tv"); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("GetDouban 含 500/403 数字的 404 ID 应返回 ErrMetadataNotFound，实际=%v", err)
	}
	if rlRes, err := configuredMeta.GetDouban(ctx, "403001", "tv"); err != nil || rlRes == nil || !rlRes.RateLimited {
		t.Fatalf("GetDouban 403 限流应保持 RateLimited=true 不回归，实际 res=%+v err=%v", rlRes, err)
	}
	if errRes, err := configuredMeta.GetDouban(ctx, "500001", "tv"); err != nil || errRes == nil || errRes.RateLimited || errRes.Error == "" {
		t.Fatalf("GetDouban 上游 500 应保持原有 DoubanMetadataResponse.Error 语义，实际 res=%+v err=%v", errRes, err)
	}

	unconfiguredTMDB := &pluginMetadataAdapter{
		tmdb: metadata.NewTMDBClient(metadata.TMDBConfig{BaseURL: tmdbSrv.URL}),
	}
	if _, err := unconfiguredTMDB.GetTMDB(ctx, "movie", 123, ""); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("GetTMDB 凭证未配置应返回 ErrMetadataUnavailable，实际=%v", err)
	}
	if _, err := unconfiguredTMDB.MatchTMDB(ctx, pluginsdk.TMDBMatchRequest{Name: "测试"}); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("MatchTMDB 凭证未配置应返回 ErrMetadataUnavailable，实际=%v", err)
	}
}
