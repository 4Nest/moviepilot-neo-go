package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue584_TMDBSeasonAirDateProjectionAndSanitization(t *testing.T) {
	ctx := context.Background()
	const fakeAPIKey = "fedcba9876543210fedcba9876543210"
	var seasonEndpointHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/season/") {
			seasonEndpointHits.Add(1)
		}
		switch r.URL.Path {
		case "/tv/58411":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                58411,
				"name":              "远星物语",
				"original_name":     "Distant Star Tale",
				"first_air_date":    "2022-04-01",
				"status":            "Returning Series",
				"number_of_seasons": 4,
				"seasons": []map[string]any{
					{"season_number": 0, "episode_count": 1, "name": "特别篇", "air_date": "2023-01-15"},
					{"season_number": 1, "episode_count": 12, "name": "第 1 季", "air_date": "2022-04-01"},
					// 预播新季 S02：episode_count=0 且带时间戳格式日期，须规范化为 YYYY-MM-DD，绝不误用 first_air_date
					{"season_number": 2, "episode_count": 0, "name": "第 2 季", "air_date": "2026-07-01T00:00:00Z"},
					// 未提供日期的 S03：必须省略 air_date，绝不回退整剧 first_air_date
					{"season_number": 3, "episode_count": 0, "name": "第 3 季"},
					// 非法日期的 S04：必须清洗置空并省略 air_date
					{"season_number": 4, "episode_count": 0, "name": "第 4 季", "air_date": "TBA"},
				},
				"external_ids": map[string]any{"imdb_id": "tt5841100"},
			})
		case "/movie/58412":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           58412,
				"title":        "示例剧场版",
				"release_date": "2025-11-10",
				"status":       "Released",
				"external_ids": map[string]any{"imdb_id": "tt5841200"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: fakeAPIKey,
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})
	defer tmdbCli.Close()

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{TMDB: tmdbCli})

	// 1. GetTMDB (对应 GET /host/v1/metadata/tmdb/tv/58411) 逐季 air_date 投影与零额外 /season/ 请求
	tvMeta, err := caps.Metadata.GetTMDB(ctx, "tv", 58411, "zh-CN")
	if err != nil {
		t.Fatalf("GetTMDB tv failed: %v", err)
	}
	if seasonEndpointHits.Load() != 0 {
		t.Fatalf("GetTMDB should not issue extra /season/ HTTP calls, got %d", seasonEndpointHits.Load())
	}
	if tvMeta.ReleaseDate != "2022-04-01" {
		t.Fatalf("expected show release_date=2022-04-01, got %q", tvMeta.ReleaseDate)
	}
	if len(tvMeta.Seasons) != 5 {
		t.Fatalf("expected 5 seasons (S00..S04), got %d: %+v", len(tvMeta.Seasons), tvMeta.Seasons)
	}

	rawJSON, err := json.Marshal(tvMeta)
	if err != nil {
		t.Fatalf("marshal tvMeta failed: %v", err)
	}
	if strings.Contains(string(rawJSON), fakeAPIKey) {
		t.Fatalf("TV metadata response leaked API key: %s", string(rawJSON))
	}

	var decoded struct {
		ReleaseDate string           `json:"release_date"`
		Seasons     []map[string]any `json:"seasons"`
	}
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal tvMeta JSON failed: %v", err)
	}

	seasonByNum := make(map[int]map[string]any, len(decoded.Seasons))
	for _, s := range decoded.Seasons {
		sn := int(s["season_number"].(float64))
		seasonByNum[sn] = s
	}

	if got := seasonByNum[0]["air_date"]; got != "2023-01-15" {
		t.Fatalf("S00 air_date = %v, want 2023-01-15", got)
	}
	if got := seasonByNum[1]["air_date"]; got != "2022-04-01" {
		t.Fatalf("S01 air_date = %v, want 2022-04-01", got)
	}
	// 预播季 S02：episode_count=0、episodes=[]、规范化 air_date=2026-07-01，绝不是整剧 2022-04-01
	s2 := seasonByNum[2]
	if got := s2["air_date"]; got != "2026-07-01" {
		t.Fatalf("pre-air S02 air_date = %v, want 2026-07-01", got)
	}
	if cnt := int(s2["episode_count"].(float64)); cnt != 0 {
		t.Fatalf("pre-air S02 episode_count = %d, want 0", cnt)
	}
	if eps, ok := s2["episodes"].([]any); !ok || len(eps) != 0 {
		t.Fatalf("pre-air S02 episodes should be empty JSON array [], got %#v", s2["episodes"])
	}
	// 未提供日期的 S03 与非法日期的 S04：必须省略 air_date 键，绝不回退整剧 first_air_date
	for _, sn := range []int{3, 4} {
		if val, exists := seasonByNum[sn]["air_date"]; exists {
			t.Fatalf("S%02d should omit air_date key (and never fallback to first_air_date), got %v", sn, val)
		}
	}

	// 2. RecognizeMedia 路径（显式 TMDBID）同步携带逐季 air_date
	recResp, err := caps.MediaRecognize.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		TMDBID:    58411,
		MediaType: "tv",
	})
	if err != nil {
		t.Fatalf("Recognize by TMDBID failed: %v", err)
	}
	if len(recResp.Seasons) != 5 {
		t.Fatalf("expected 5 seasons from Recognize, got %d", len(recResp.Seasons))
	}
	if got := recResp.Seasons[2]["air_date"]; got != "2026-07-01" {
		t.Fatalf("Recognize S02 air_date = %v, want 2026-07-01", got)
	}
	if _, exists := recResp.Seasons[3]["air_date"]; exists {
		t.Fatalf("Recognize S03 should omit air_date, got %+v", recResp.Seasons[3])
	}

	// 3. buildTMDBMetadataResponse 兼容缓存 JSON 反序列化后的 map[string]any、仅含 air_date 的预播季与严格白名单脱敏
	built := buildTMDBMetadataResponse(domain.MediaTypeTV, domain.MediaInfo{
		TMDBID:      58411,
		Title:       "CacheRoundTripShow",
		ReleaseDate: "2021-01-01",
		Seasons: map[int][]int{
			1: {1, 2, 3},
		},
		Extra: map[string]any{
			"seasons_air_dates": map[string]any{
				"0":       "2022-05-01(日本)",
				"1":       "2021-01-01",
				" 2 ":     "2026-09-15T12:00:00Z", // 仅存在于 seasons_air_dates 的预播季也应保留
				"3":       "invalid-date",
				"4":       float64(20270101), // 非字符串值忽略
				"-1":      "2020-01-01",      // 负季号忽略
				"api_key": "SHOULD_NEVER_LEAK",
				"token":   "SHOULD_NEVER_LEAK",
			},
			"secret_token": "SHOULD_NEVER_LEAK",
		},
	})
	if built.NumberOfSeasons != 2 {
		t.Fatalf("expected NumberOfSeasons=2 (S01 + pre-air S02), got %d", built.NumberOfSeasons)
	}
	if len(built.Seasons) != 3 {
		t.Fatalf("expected 3 seasons (S00, S01, S02), got %d: %+v", len(built.Seasons), built.Seasons)
	}
	if built.Seasons[0]["season_number"] != 0 || built.Seasons[0]["air_date"] != "2022-05-01" {
		t.Fatalf("unexpected S00 from map[string]any: %+v", built.Seasons[0])
	}
	if built.Seasons[1]["season_number"] != 1 || built.Seasons[1]["air_date"] != "2021-01-01" {
		t.Fatalf("unexpected S01 from map[string]any: %+v", built.Seasons[1])
	}
	if built.Seasons[2]["season_number"] != 2 || built.Seasons[2]["air_date"] != "2026-09-15" || built.Seasons[2]["episode_count"] != 0 {
		t.Fatalf("unexpected pre-air S02 from map[string]any: %+v", built.Seasons[2])
	}
	builtJSON, _ := json.Marshal(built)
	if strings.Contains(string(builtJSON), "SHOULD_NEVER_LEAK") {
		t.Fatalf("buildTMDBMetadataResponse leaked sensitive map key: %s", string(builtJSON))
	}

	// 4. 电影条目不得因脏 Extra 投影出 seasons
	movieBuilt := buildTMDBMetadataResponse(domain.MediaTypeMovie, domain.MediaInfo{
		TMDBID:      58412,
		Title:       "MovieOnly",
		ReleaseDate: "2025-11-10",
		Extra: map[string]any{
			"seasons_air_dates": map[int]string{1: "2025-11-10"},
		},
	})
	if len(movieBuilt.Seasons) != 0 {
		t.Fatalf("movie metadata should not project seasons from Extra, got %+v", movieBuilt.Seasons)
	}
}
