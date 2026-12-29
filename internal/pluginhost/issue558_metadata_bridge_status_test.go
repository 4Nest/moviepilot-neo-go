package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type issue558StubMetadataGateway struct {
	getTMDBFn   func(ctx context.Context, mediaType string, tmdbID int, lang string) (*pluginsdk.TMDBMetadataResponse, error)
	matchTMDBFn func(ctx context.Context, req pluginsdk.TMDBMatchRequest) (*pluginsdk.TMDBMetadataResponse, error)
	getDoubanFn func(ctx context.Context, doubanID string, mediaType string) (*pluginsdk.DoubanMetadataResponse, error)
}

func (s *issue558StubMetadataGateway) GetTMDB(ctx context.Context, mediaType string, tmdbID int, lang string) (*pluginsdk.TMDBMetadataResponse, error) {
	return s.getTMDBFn(ctx, mediaType, tmdbID, lang)
}

func (s *issue558StubMetadataGateway) MatchTMDB(ctx context.Context, req pluginsdk.TMDBMatchRequest) (*pluginsdk.TMDBMetadataResponse, error) {
	return s.matchTMDBFn(ctx, req)
}

func (s *issue558StubMetadataGateway) GetDouban(ctx context.Context, doubanID string, mediaType string) (*pluginsdk.DoubanMetadataResponse, error) {
	return s.getDoubanFn(ctx, doubanID, mediaType)
}

func TestIssue558_MetadataBridgeHTTPStatusMappingForBuiltinSources(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir, CoreVersion: "v1.0.17"}, Capabilities{
		MediaSearch: issue536StubMediaSearchGateway{
			fn: func(_ context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error) {
				switch req.MediaID {
				case "notfound", "negcache", "tt9999999":
					return nil, fmt.Errorf("%w: 无法通过 %s ID %s 匹配到影视条目", ErrMetadataNotFound, req.Source, req.MediaID)
				case "unavailable", "tt5030000":
					return nil, fmt.Errorf("%w: %s 提供者未配置或暂不可用", ErrMetadataUnavailable, req.Source)
				case "bad-imdb":
					return nil, fmt.Errorf("%w: 无效的 IMDB ID", ErrMetadataInvalidParam)
				case "upstream-500":
					return nil, errors.New("upstream 500 error")
				default:
					return &pluginsdk.MediaSearchResponse{Items: []pluginsdk.MediaCandidate{}}, nil
				}
			},
		},
		Metadata: &issue558StubMetadataGateway{
			getTMDBFn: func(_ context.Context, _ string, tmdbID int, _ string) (*pluginsdk.TMDBMetadataResponse, error) {
				switch tmdbID {
				case 404:
					return nil, fmt.Errorf("%w: TMDB 条目不存在", ErrMetadataNotFound)
				case 503:
					return nil, fmt.Errorf("%w: TMDB 未配置", ErrMetadataUnavailable)
				default:
					return nil, errors.New("tmdb 500")
				}
			},
			matchTMDBFn: func(_ context.Context, req pluginsdk.TMDBMatchRequest) (*pluginsdk.TMDBMetadataResponse, error) {
				switch req.Name {
				case "unavailable":
					return nil, fmt.Errorf("%w: TMDB 未配置", ErrMetadataUnavailable)
				case "notfound":
					return nil, fmt.Errorf("%w: 未匹配到条目", ErrMetadataNotFound)
				default:
					return nil, errors.New("match 500")
				}
			},
			getDoubanFn: func(_ context.Context, doubanID string, _ string) (*pluginsdk.DoubanMetadataResponse, error) {
				switch doubanID {
				case "bad":
					return nil, fmt.Errorf("%w: 无效的豆瓣条目 ID", ErrMetadataInvalidParam)
				case "404":
					return nil, fmt.Errorf("%w: 未找到豆瓣条目 404", ErrMetadataNotFound)
				case "unavail":
					return nil, fmt.Errorf("%w: 豆瓣客户端未初始化", ErrMetadataUnavailable)
				default:
					return nil, errors.New("douban 500")
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "SubscribeReminderTest",
			Permissions: []string{pluginsdk.PermMetadataRead},
		},
		grants: &PluginGrantRecord{
			PluginID: "SubscribeReminderTest",
			Granted:  []string{pluginsdk.PermMetadataRead},
		},
	}
	mgr.registerPluginToken(mp, "tok-issue558")
	handler := mgr.buildHostBridgeHandler()

	postJSON := func(path string, payload any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host"+path, bytes.NewReader(body))
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue558")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	getReq := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://plugin-host"+path, nil)
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-issue558")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. /host/v1/metadata/search：内置非 IMDB 来源无匹配/负缓存 -> 404，不可用 -> 503，上游错误 -> 500
	for _, src := range []string{"douban", "bangumi", "anilist", "tvdb", "tmdb"} {
		for _, tc := range []struct {
			mediaID  string
			wantCode int
		}{
			{"notfound", http.StatusNotFound},
			{"negcache", http.StatusNotFound},
			{"unavailable", http.StatusServiceUnavailable},
			{"upstream-500", http.StatusInternalServerError},
		} {
			rec := postJSON("/host/v1/metadata/search", pluginsdk.MediaSearchRequest{
				Source:  src,
				MediaID: tc.mediaID,
				Type:    "电视剧",
			})
			if rec.Code != tc.wantCode {
				t.Fatalf("source=%s media_id=%s 预期 HTTP %d，实际 %d: %s", src, tc.mediaID, tc.wantCode, rec.Code, rec.Body.String())
			}
		}
	}

	// 2. /host/v1/metadata/search：IMDB 400/404/503/500 不回归
	for _, tc := range []struct {
		mediaID  string
		wantCode int
	}{
		{"bad-imdb", http.StatusBadRequest},
		{"tt9999999", http.StatusNotFound},
		{"tt5030000", http.StatusServiceUnavailable},
		{"upstream-500", http.StatusInternalServerError},
	} {
		rec := postJSON("/host/v1/metadata/search", pluginsdk.MediaSearchRequest{
			Source:  "imdb",
			MediaID: tc.mediaID,
		})
		if rec.Code != tc.wantCode {
			t.Fatalf("imdb media_id=%s 预期 HTTP %d，实际 %d: %s", tc.mediaID, tc.wantCode, rec.Code, rec.Body.String())
		}
	}

	// 3. 其它 /host/v1/metadata/* 端点状态码映射一致
	if rec := getReq("/host/v1/metadata/tmdb/movie/404"); rec.Code != http.StatusNotFound {
		t.Fatalf("/host/v1/metadata/tmdb/movie/404 预期 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := getReq("/host/v1/metadata/tmdb/movie/503"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/host/v1/metadata/tmdb/movie/503 预期 503，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := getReq("/host/v1/metadata/tmdb/movie/500"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("/host/v1/metadata/tmdb/movie/500 预期 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/host/v1/metadata/tmdb/match", pluginsdk.TMDBMatchRequest{Name: "unavailable"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/host/v1/metadata/tmdb/match unavailable 预期 503，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/host/v1/metadata/tmdb/match", pluginsdk.TMDBMatchRequest{Name: "notfound"}); rec.Code != http.StatusNotFound {
		t.Fatalf("/host/v1/metadata/tmdb/match notfound 预期 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := getReq("/host/v1/metadata/douban/bad"); rec.Code != http.StatusBadRequest {
		t.Fatalf("/host/v1/metadata/douban/bad 预期 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := getReq("/host/v1/metadata/douban/404"); rec.Code != http.StatusNotFound {
		t.Fatalf("/host/v1/metadata/douban/404 预期 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := getReq("/host/v1/metadata/douban/unavail"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/host/v1/metadata/douban/unavail 预期 503，实际 %d: %s", rec.Code, rec.Body.String())
	}
}
