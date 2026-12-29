package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubTMDBEpisodeGroupMetadataGateway struct {
	stubTMDBEpisodesMetadataGateway
	tmdbFn func(ctx context.Context, mediaType string, tmdbID int, language string) (*pluginsdk.TMDBMetadataResponse, error)
	grpFn  func(ctx context.Context, tmdbID int, season *int, language, episodeGroup string) (*pluginsdk.TMDBTVEpisodesResponse, error)
}

func (s *stubTMDBEpisodeGroupMetadataGateway) GetTMDB(ctx context.Context, mediaType string, tmdbID int, language string) (*pluginsdk.TMDBMetadataResponse, error) {
	if s.tmdbFn != nil {
		return s.tmdbFn(ctx, mediaType, tmdbID, language)
	}
	return &pluginsdk.TMDBMetadataResponse{
		MediaType:   mediaType,
		TMDBID:      tmdbID,
		Title:       "Interstellar",
		Year:        "2014",
		ReleaseDate: "2014-11-05",
	}, nil
}

func (s *stubTMDBEpisodeGroupMetadataGateway) GetTMDBTVEpisodesWithGroup(ctx context.Context, tmdbID int, season *int, language, episodeGroup string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
	if s.grpFn == nil {
		return nil, ErrMetadataNotFound
	}
	return s.grpFn(ctx, tmdbID, season, language, episodeGroup)
}

func TestIssue534_HostBridgeEpisodeGroupFeaturesAndValidation(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. 仅实现旧 TMDBEpisodesGateway（未实现 TMDBEpisodeGroupGateway）时：
	//    - HostFeatures 不宣告 HostFeatureTMDBEpisodeGroup
	//    - 但因 Metadata 已装配，宣告 HostFeatureMetadataReleaseDate
	//    - 带 episode_group 参数的请求 fail-closed 返回 501
	legacyMgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Metadata: &stubTMDBEpisodesMetadataGateway{
			fn: func(_ context.Context, tmdbID int, _ *int, _ string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
				return &pluginsdk.TMDBTVEpisodesResponse{TMDBID: tmdbID}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager legacy failed: %v", err)
	}
	defer legacyMgr.Shutdown(context.Background())

	legacyFeatures := legacyMgr.HostFeatures()
	if slices.Contains(legacyFeatures, pluginsdk.HostFeatureTMDBEpisodeGroup) {
		t.Fatalf("legacy gateway must not advertise %q: %v", pluginsdk.HostFeatureTMDBEpisodeGroup, legacyFeatures)
	}
	if !slices.Contains(legacyFeatures, pluginsdk.HostFeatureMetadataReleaseDate) {
		t.Fatalf("wired metadata must advertise %q: %v", pluginsdk.HostFeatureMetadataReleaseDate, legacyFeatures)
	}

	registerBridgeTestPlugin(legacyMgr, "Plug534", "tok-534", []string{pluginsdk.PermMetadataRead}, []string{pluginsdk.PermMetadataRead})
	legacyHandler := legacyMgr.buildHostBridgeHandler()
	req501 := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/metadata/tmdb/tv/53401/episodes?season=1&episode_group=grp_1", nil)
	req501.Header.Set(pluginsdk.HeaderPluginToken, "tok-534")
	rec501 := httptest.NewRecorder()
	legacyHandler.ServeHTTP(rec501, req501)
	if rec501.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 when TMDBEpisodeGroupGateway unwired, got %d: %s", rec501.Code, rec501.Body.String())
	}

	// 2. 未装配 Metadata 与 MediaRecognize 时，不宣告两个新 feature
	bareMgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager bare failed: %v", err)
	}
	defer bareMgr.Shutdown(context.Background())
	bareFeatures := bareMgr.HostFeatures()
	if slices.Contains(bareFeatures, pluginsdk.HostFeatureTMDBEpisodeGroup) || slices.Contains(bareFeatures, pluginsdk.HostFeatureMetadataReleaseDate) {
		t.Fatalf("bare manager must not advertise new metadata features: %v", bareFeatures)
	}

	// 3. 完整装配 TMDBEpisodeGroupGateway
	var gotGroup, gotLang string
	var gotSeason *int
	fullStub := &stubTMDBEpisodeGroupMetadataGateway{
		stubTMDBEpisodesMetadataGateway: stubTMDBEpisodesMetadataGateway{
			fn: func(_ context.Context, tmdbID int, season *int, _ string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
				return &pluginsdk.TMDBTVEpisodesResponse{
					TMDBID: tmdbID,
					Season: season,
					Episodes: []pluginsdk.TMDBEpisodeItem{{
						SeasonNumber: 1, EpisodeNumber: 1, Name: "Default", AirDate: "2025-01-01",
					}},
				}, nil
			},
		},
		grpFn: func(_ context.Context, tmdbID int, season *int, language, episodeGroup string) (*pluginsdk.TMDBTVEpisodesResponse, error) {
			gotGroup = episodeGroup
			gotLang = language
			gotSeason = season
			if episodeGroup == "missing_grp" {
				return nil, fmt.Errorf("%w: group %s", ErrMetadataNotFound, episodeGroup)
			}
			if episodeGroup == "secret_err" {
				return nil, errors.New("upstream failed api_key=FAKE_SECRET_534 token=TOK_534")
			}
			return &pluginsdk.TMDBTVEpisodesResponse{
				TMDBID:       tmdbID,
				Season:       season,
				EpisodeGroup: episodeGroup,
				TotalSeasons: 1,
				Seasons: []pluginsdk.TMDBSeasonEpisodes{{
					SeasonNumber: 2,
					Name:         "Part 2",
					EpisodeCount: 1,
					Episodes: []pluginsdk.TMDBEpisodeItem{{
						ID:            8801,
						SeasonNumber:  2,
						EpisodeNumber: 1,
						Name:          "Grouped Ep 1",
						AirDate:       "2025-05-10",
					}},
				}},
				Episodes: []pluginsdk.TMDBEpisodeItem{{
					ID:            8801,
					SeasonNumber:  2,
					EpisodeNumber: 1,
					Name:          "Grouped Ep 1",
					AirDate:       "2025-05-10",
				}},
			}, nil
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Metadata: fullStub,
	})
	if err != nil {
		t.Fatalf("NewManager full failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	fullFeatures := mgr.HostFeatures()
	for _, wantFeat := range []string{
		pluginsdk.HostFeatureTMDBTVEpisodes,
		pluginsdk.HostFeatureTMDBEpisodeGroup,
		pluginsdk.HostFeatureMetadataReleaseDate,
	} {
		if !slices.Contains(fullFeatures, wantFeat) {
			t.Fatalf("expected HostFeatures to contain %q, got %v", wantFeat, fullFeatures)
		}
	}

	registerBridgeTestPlugin(mgr, "NoMeta", "tok-no-meta", []string{pluginsdk.PermKVRead}, []string{pluginsdk.PermKVRead})
	registerBridgeTestPlugin(mgr, "MetaOK", "tok-meta-ok", []string{pluginsdk.PermMetadataRead}, []string{pluginsdk.PermMetadataRead})
	handler := mgr.buildHostBridgeHandler()
	doReq := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://plugin-host"+path, nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 权限复用 metadata:read 不放宽
	if rec := doReq("/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=grp_1", "tok-no-meta"); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without metadata:read, got %d", rec.Code)
	}

	// 非法 episode_group 返回 400
	for _, bad := range []string{
		"/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=../etc",
		"/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=a/b",
		"/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=-dash",
		"/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=bad%20space",
		"/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=" + strings.Repeat("x", 65),
	} {
		if rec := doReq(bad, "tok-meta-ok"); rec.Code != http.StatusBadRequest {
			t.Fatalf("path %s expected 400, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// 正常分组查询透传 season/language/episode_group
	recOK := doReq("/host/v1/metadata/tmdb/tv/53401/episodes?season=2&language=zh-CN&episode_group=5e9f63150020110018a0c7f2", "tok-meta-ok")
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", recOK.Code, recOK.Body.String())
	}
	if gotGroup != "5e9f63150020110018a0c7f2" || gotLang != "zh-CN" || gotSeason == nil || *gotSeason != 2 {
		t.Fatalf("unexpected forwarded params: group=%q lang=%q season=%v", gotGroup, gotLang, gotSeason)
	}
	var out pluginsdk.TMDBTVEpisodesResponse
	if err := json.Unmarshal(recOK.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if out.EpisodeGroup != "5e9f63150020110018a0c7f2" || len(out.Episodes) != 1 || out.Episodes[0].AirDate != "2025-05-10" {
		t.Fatalf("unexpected response payload: %+v", out)
	}

	// 分组不存在 404 与 500 脱敏
	if rec := doReq("/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=missing_grp", "tok-meta-ok"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	rec500 := doReq("/host/v1/metadata/tmdb/tv/53401/episodes?episode_group=secret_err", "tok-meta-ok")
	if rec500.Code != http.StatusInternalServerError || strings.Contains(rec500.Body.String(), "FAKE_SECRET_534") {
		t.Fatalf("expected sanitized 500, got %d: %s", rec500.Code, rec500.Body.String())
	}

	// 电影 TMDB 元数据透出 release_date
	recMovie := doReq("/host/v1/metadata/tmdb/movie/157336", "tok-meta-ok")
	if recMovie.Code != http.StatusOK {
		t.Fatalf("expected 200 for movie metadata, got %d", recMovie.Code)
	}
	var movieOut pluginsdk.TMDBMetadataResponse
	if err := json.Unmarshal(recMovie.Body.Bytes(), &movieOut); err != nil {
		t.Fatalf("decode movie metadata failed: %v", err)
	}
	if movieOut.ReleaseDate != "2014-11-05" {
		t.Fatalf("expected movie release_date 2014-11-05, got %+v", movieOut)
	}
}
