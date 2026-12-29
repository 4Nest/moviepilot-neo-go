package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue552StubMetadataGateway struct {
	recognizeFn func(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error)
}

func (g issue552StubMetadataGateway) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g issue552StubMetadataGateway) RecognizeMedia(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if g.recognizeFn != nil {
		return g.recognizeFn(ctx, parsed)
	}
	return nil, metadata.ErrNoMetadataResult
}

func (g issue552StubMetadataGateway) GetMediaDetail(context.Context, string, string, domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g issue552StubMetadataGateway) GetEpisodeAirDates(context.Context, int, int, int, string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}

func (g issue552StubMetadataGateway) GetEpisodeGroups(context.Context, int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}

func (g issue552StubMetadataGateway) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestIssue552_RecognizeMediaAdapter_MatchedSources(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	tests := []struct {
		name       string
		inputTitle string
		media      *domain.MediaInfo
		wantSource string
		wantID     string
		wantTitle  string
	}{
		{
			name:       "TMDB主源命中",
			inputTitle: "The.Matrix.1999.1080p.BluRay.x264-DEMO.mkv",
			media: &domain.MediaInfo{
				Source: metadata.SourceTMDB,
				Type:   domain.MediaTypeMovie,
				Title:  "黑客帝国",
				Year:   "1999",
				TMDBID: 603,
				IMDBID: "tt0133093",
			},
			wantSource: metadata.SourceTMDB,
			wantID:     "603",
			wantTitle:  "黑客帝国",
		},
		{
			name:       "themoviedb别名规范化为tmdb",
			inputTitle: "Inception.2010.2160p.mkv",
			media: &domain.MediaInfo{
				Source: "themoviedb",
				Type:   domain.MediaTypeMovie,
				Title:  "盗梦空间",
				Year:   "2010",
				TMDBID: 27205,
			},
			wantSource: metadata.SourceTMDB,
			wantID:     "27205",
			wantTitle:  "盗梦空间",
		},
		{
			name:       "豆瓣源命中并提取纯数字ID",
			inputTitle: "肖申克的救赎.1994.1080p.mkv",
			media: &domain.MediaInfo{
				Source:   metadata.SourceDouban,
				Type:     domain.MediaTypeMovie,
				Title:    "肖申克的救赎",
				Year:     "1994",
				DoubanID: "https://movie.douban.com/subject/1292052/",
			},
			wantSource: metadata.SourceDouban,
			wantID:     "1292052",
			wantTitle:  "肖申克的救赎",
		},
		{
			name:       "Bangumi源命中",
			inputTitle: "[DemoSub] Frieren S01E01 1080p.mkv",
			media: &domain.MediaInfo{
				Source:    metadata.SourceBangumi,
				Type:      domain.MediaTypeTV,
				Title:     "葬送的芙莉莲",
				Year:      "2023",
				BangumiID: 400602,
			},
			wantSource: metadata.SourceBangumi,
			wantID:     "400602",
			wantTitle:  "葬送的芙莉莲",
		},
		{
			name:       "IMDB源命中并小写规范化",
			inputTitle: "Test.Movie.2001.1080p.mkv",
			media: &domain.MediaInfo{
				Source: "imdb_id",
				Type:   domain.MediaTypeMovie,
				Title:  "千与千寻",
				Year:   "2001",
				IMDBID: "TT0245429",
			},
			wantSource: metadata.SourceIMDB,
			wantID:     "tt0245429",
			wantTitle:  "千与千寻",
		},
		{
			name:       "AniList源命中",
			inputTitle: "[Demo] Anime.2024.E02.mkv",
			media: &domain.MediaInfo{
				Source: metadata.SourceAniList,
				Type:   domain.MediaTypeTV,
				Title:  "测试番剧",
				Year:   "2024",
				Extra:  map[string]any{"anilist_id": 154587},
			},
			wantSource: metadata.SourceAniList,
			wantID:     "154587",
			wantTitle:  "测试番剧",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mc := chain.NewMediaChain(eng, issue552StubMetadataGateway{
				recognizeFn: func(context.Context, *domain.ParsedMedia) (*domain.MediaInfo, error) {
					cp := *tc.media
					return &cp, nil
				},
			})
			adapter := &pluginMediaRecognizeAdapter{
				recognizer: eng,
				mediaChain: mc,
			}
			res, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{Title: tc.inputTitle, IsFile: true})
			if err != nil {
				t.Fatalf("Recognize 失败: %v", err)
			}
			if !res.Recognized {
				t.Fatalf("预期 recognized=true，实际=%+v", res)
			}
			if res.MediaSource != tc.wantSource || res.MediaID != tc.wantID {
				t.Fatalf("规范身份不符: got=(%q,%q) want=(%q,%q)", res.MediaSource, res.MediaID, tc.wantSource, tc.wantID)
			}
			if res.Degraded || res.ErrorCode != "" {
				t.Fatalf("命中元数据不得标记降级: degraded=%v error_code=%q", res.Degraded, res.ErrorCode)
			}
			if res.Title != tc.wantTitle {
				t.Fatalf("标题不符: got=%q want=%q", res.Title, tc.wantTitle)
			}
		})
	}
}

func TestIssue552_RecognizeMediaAdapter_LocalOnlyNoMatchAndNegCache(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	// 真实 Aggregator + 模拟 TMDB 返回空结果，验证首次无匹配与二次命中 30m 负缓存均返回 recognized=false, degraded=false
	mockTMDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"page":1,"results":[],"total_results":0}`))
	}))
	defer mockTMDB.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "test-api-key",
		BaseURL:    mockTMDB.URL,
		HTTPClient: mockTMDB.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Priority: []string{metadata.SourceTMDB},
	})
	mc := chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
	adapter := &pluginMediaRecognizeAdapter{
		recognizer: eng,
		mediaChain: mc,
		tmdb:       tmdbCli,
	}

	req := pluginsdk.MediaRecognizeRequest{
		Title:  "Unmatched.Synthetic.Show.S02E05.2025.1080p.WEB-DL.H265-DemoTeam.mkv",
		IsFile: true,
	}
	for round := 1; round <= 2; round++ {
		res, err := adapter.Recognize(ctx, req)
		if err != nil {
			t.Fatalf("第 %d 轮无匹配不应返回错误: %v", round, err)
		}
		if res.Recognized {
			t.Fatalf("第 %d 轮仅本地解析不得标记 recognized=true: %+v", round, res)
		}
		if res.Degraded || res.ErrorCode != "" {
			t.Fatalf("第 %d 轮确认无匹配不得标记 degraded: degraded=%v error_code=%q", round, res.Degraded, res.ErrorCode)
		}
		if res.MediaSource != "" || res.MediaID != "" {
			t.Fatalf("第 %d 轮确认无匹配不应输出 media_source/media_id: %q/%q", round, res.MediaSource, res.MediaID)
		}
		if res.Title == "" || res.Season == nil || *res.Season != 2 || res.Episode == nil || *res.Episode != 5 || res.Resolution != "1080p" {
			t.Fatalf("第 %d 轮应保留本地解析字段: %+v", round, res)
		}
	}
}

func TestIssue552_RecognizeMediaAdapter_DegradedErrorsAndSanitization(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	cases := []struct {
		name     string
		err      error
		wantCode string
	}{
		{
			name:     "查询超时",
			err:      fmt.Errorf("tmdb request failed: %w", context.DeadlineExceeded),
			wantCode: pluginsdk.MediaRecognizeErrTimeout,
		},
		{
			name:     "上下文取消",
			err:      fmt.Errorf("recognize aborted: %w", context.Canceled),
			wantCode: pluginsdk.MediaRecognizeErrCanceled,
		},
		{
			name:     "上游429限流",
			err:      fmt.Errorf("%w: https://api.example.invalid/3/search?api_key=secret-key", metadata.ErrTMDBRateLimited),
			wantCode: pluginsdk.MediaRecognizeErrRateLimited,
		},
		{
			name:     "上游5xx或网络异常且严格脱敏",
			err:      errors.New("所有元数据来源均未返回结果: map[tmdb:Get \"https://api.example.invalid/v3/search?api_key=super-secret\": dial tcp 203.0.113.10:443: connection refused]"),
			wantCode: pluginsdk.MediaRecognizeErrUpstreamError,
		},
		{
			name:     "元数据提供者不可用",
			err:      metadata.ErrMetadataProviderUnavailable,
			wantCode: pluginsdk.MediaRecognizeErrUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mc := chain.NewMediaChain(eng, issue552StubMetadataGateway{
				recognizeFn: func(context.Context, *domain.ParsedMedia) (*domain.MediaInfo, error) {
					return nil, tc.err
				},
			})
			adapter := &pluginMediaRecognizeAdapter{
				recognizer: eng,
				mediaChain: mc,
			}
			res, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
				Title:  "Transient.Test.Series.S01E03.2025.1080p.mkv",
				IsFile: true,
			})
			if err != nil {
				t.Fatalf("本地解析成功时应降级返回 200 而非硬错误: %v", err)
			}
			if res.Recognized {
				t.Fatalf("异常降级不得标记 recognized=true: %+v", res)
			}
			if !res.Degraded || res.ErrorCode != tc.wantCode {
				t.Fatalf("降级信号不符: degraded=%v error_code=%q want=%q", res.Degraded, res.ErrorCode, tc.wantCode)
			}
			if strings.Contains(res.ErrorCode, "http") || strings.Contains(res.ErrorCode, "secret") || strings.Contains(res.ErrorCode, "203.0.113.10") {
				t.Fatalf("error_code 不得泄露敏感详情: %q", res.ErrorCode)
			}
			if res.Title == "" || res.Season == nil || *res.Season != 1 || res.Episode == nil || *res.Episode != 3 {
				t.Fatalf("降级响应仍应保留本地解析字段: %+v", res)
			}
		})
	}

	// 仅本地解析器可用（mediaChain == nil 或未装配任何元数据提供者）-> degraded=true, error_code=unavailable
	for _, tc := range []struct {
		name    string
		adapter *pluginMediaRecognizeAdapter
	}{
		{
			name:    "仅recognizer无mediaChain",
			adapter: &pluginMediaRecognizeAdapter{recognizer: eng},
		},
		{
			name:    "mediaChain无metadata网关",
			adapter: &pluginMediaRecognizeAdapter{recognizer: eng, mediaChain: chain.NewMediaChain(eng, nil)},
		},
		{
			name: "mediaChain聚合器无任何已配置提供者",
			adapter: &pluginMediaRecognizeAdapter{
				recognizer: eng,
				mediaChain: chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(metadata.NewAggregator(metadata.AggregatorConfig{}), nil)),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
				Title:  "Local.Only.Mode.2025.1080p.mkv",
				IsFile: true,
			})
			if err != nil {
				t.Fatalf("仅本地解析器可用时不应返回硬错误: %v", err)
			}
			if res.Recognized || !res.Degraded || res.ErrorCode != pluginsdk.MediaRecognizeErrUnavailable {
				t.Fatalf("元数据链不可用应标记 degraded=true, error_code=unavailable，实际=%+v", res)
			}
			if res.Title == "" {
				t.Fatalf("应保留本地解析标题: %+v", res)
			}
		})
	}
}

func TestIssue552_RecognizeMediaAdapter_ExplicitIDBoundariesAndAuxFailure(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/40404", "/tv/40404":
			http.Error(w, `{"status_code":34,"status_message":"The resource you requested could not be found."}`, http.StatusNotFound)
		case "/movie/50202", "/tv/50202":
			http.Error(w, `{"status_message":"bad gateway"}`, http.StatusBadGateway)
		case "/movie/603":
			_, _ = w.Write([]byte(`{"id":603,"title":"黑客帝国","original_title":"The Matrix","release_date":"1999-03-31","imdb_id":"tt0133093"}`))
		case "/rexxar/subject/1291843":
			_, _ = w.Write([]byte(`{"id":"1291843","title":"海上钢琴师","original_title":"La leggenda del pianista sull'oceano","year":"1998","subtype":"movie"}`))
		case "/rexxar/subject/9999999":
			http.Error(w, "not found", http.StatusNotFound)
		case "/search/movie", "/search/tv", "/search/multi":
			_, _ = w.Write([]byte(`{"page":1,"results":[],"total_results":0}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer mockSrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "test-api-key",
		BaseURL:    mockSrv.URL,
		HTTPClient: mockSrv.Client(),
	})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{
		RexxarBaseURL: mockSrv.URL + "/rexxar",
		WebBaseURL:    mockSrv.URL + "/web",
		HTTPClient:    mockSrv.Client(),
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Priority: []string{metadata.SourceTMDB},
	})
	mc := chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
	adapter := &pluginMediaRecognizeAdapter{
		recognizer: eng,
		mediaChain: mc,
		tmdb:       tmdbCli,
		douban:     doubanCli,
	}

	// 1. 传入 Title + 不存在的 TMDBID(404) 且标题也无匹配：绝不误标 recognized=true，且确认无匹配（degraded=false）
	res404, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		Title:  "Nonexistent.Title.2025.1080p.mkv",
		TMDBID: 40404,
		IsFile: true,
	})
	if err != nil {
		t.Fatalf("Title + 404 TMDBID 不应返回硬错误: %v", err)
	}
	if res404.Recognized || res404.Degraded || res404.ErrorCode != "" || res404.MediaSource != "" || res404.MediaID != "" || res404.TMDBID != 0 {
		t.Fatalf("Title + 404 TMDBID 无命中响应不符: %+v", res404)
	}

	// 2. 传入 Title + 上游异常 TMDBID(502) 且标题也无匹配：绝不误标 recognized=true，且标记 degraded=true
	res502, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		Title:  "Nonexistent.Title.502.2025.1080p.mkv",
		TMDBID: 50202,
		IsFile: true,
	})
	if err != nil {
		t.Fatalf("Title + 502 TMDBID 有本地解析时不应返回硬错误: %v", err)
	}
	if res502.Recognized || !res502.Degraded || res502.ErrorCode != pluginsdk.MediaRecognizeErrUpstreamError || res502.MediaSource != "" || res502.MediaID != "" {
		t.Fatalf("Title + 502 TMDBID 应标记降级且未识别: %+v", res502)
	}

	// 3. 传入 Title + DoubanID 回显，但元数据未命中：即使请求带 douban_id 也绝不能误标 recognized=true
	resDoubanEcho, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		Title:    "Echo.Only.Unknown.2025.1080p.mkv",
		DoubanID: "9999999",
		IsFile:   true,
	})
	if err != nil {
		t.Fatalf("Title + DoubanID 未命中不应返回硬错误: %v", err)
	}
	if resDoubanEcho.Recognized || resDoubanEcho.MediaSource != "" || resDoubanEcho.MediaID != "" || resDoubanEcho.Degraded {
		t.Fatalf("DoubanID 请求回显不得误标 recognized=true: %+v", resDoubanEcho)
	}

	// 4. 仅传有效 DoubanID（无标题且 TMDB 查无结果）：成功命中真实豆瓣条目，应返回 recognized=true, media_source=douban
	resDoubanOnly, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		DoubanID: "1291843",
	})
	if err != nil {
		t.Fatalf("仅传有效 DoubanID 失败: %v", err)
	}
	if !resDoubanOnly.Recognized || resDoubanOnly.MediaSource != metadata.SourceDouban || resDoubanOnly.MediaID != "1291843" || resDoubanOnly.Degraded || resDoubanOnly.Title != "海上钢琴师" {
		t.Fatalf("仅传有效 DoubanID 应返回豆瓣识别成功: %+v", resDoubanOnly)
	}

	// 5. 仅传无效 TMDBID（无标题）保持返回错误，向后兼容
	if _, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{TMDBID: 40404}); err == nil {
		t.Fatal("仅传不存在的 TMDBID 且无标题时应保持返回错误")
	}

	// 6. 仅传无效 DoubanID（无标题）保持返回错误，向后兼容
	if _, err := adapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{DoubanID: "9999999"}); err == nil {
		t.Fatal("仅传不存在的 DoubanID 且无标题时应保持返回错误")
	}

	// 7. 异常源返回无任何有效身份字段的空壳 MediaInfo -> 绝不误标 recognized=true
	emptyIdentityAdapter := &pluginMediaRecognizeAdapter{
		recognizer: eng,
		mediaChain: chain.NewMediaChain(eng, issue552StubMetadataGateway{
			recognizeFn: func(context.Context, *domain.ParsedMedia) (*domain.MediaInfo, error) {
				return &domain.MediaInfo{Title: "Shell Without Identity", Type: domain.MediaTypeMovie}, nil
			},
		}),
	}
	resShell, err := emptyIdentityAdapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{Title: "Shell.2025.mkv", IsFile: true})
	if err != nil {
		t.Fatalf("空壳 MediaInfo 测试失败: %v", err)
	}
	if resShell.Recognized || resShell.MediaSource != "" || resShell.MediaID != "" {
		t.Fatalf("无任何有效外部身份的 MediaInfo 不得误标 recognized=true: %+v", resShell)
	}

	// 8. 辅源失败但主源 TMDB 成功命中：应视为识别成功（recognized=true, degraded=false）
	auxFailAgg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:     tmdbCli,
		Douban:   doubanCli,
		Priority: []string{metadata.SourceTMDB, metadata.SourceDouban},
	})
	auxAdapter := &pluginMediaRecognizeAdapter{
		recognizer: eng,
		mediaChain: chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(auxFailAgg, tmdbCli)),
		tmdb:       tmdbCli,
		douban:     doubanCli,
	}
	resAux, err := auxAdapter.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		Title:    "The.Matrix.1999.1080p.mkv",
		TMDBID:   603,
		DoubanID: "9999999",
		IsFile:   true,
	})
	if err != nil {
		t.Fatalf("主源命中场景失败: %v", err)
	}
	if !resAux.Recognized || resAux.MediaSource != metadata.SourceTMDB || resAux.MediaID != "603" || resAux.Degraded || resAux.ErrorCode != "" {
		t.Fatalf("主源已命中时应为 recognized=true 且 degraded=false: %+v", resAux)
	}
}
