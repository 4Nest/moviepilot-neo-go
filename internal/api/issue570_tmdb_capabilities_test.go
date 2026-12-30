package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestIssue570_HostCapabilitiesTMDBStatusEpisodesAndSanitization(t *testing.T) {
	ctx := context.Background()
	const fakeAPIKey = "fedcba9876543210fedcba9876543210"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/57011":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 57011,
				"name":               "测试剧集",
				"original_name":      "Sample Series",
				"first_air_date":     "2026-01-05",
				"status":             "Returning Series",
				"in_production":      true,
				"number_of_seasons":  1,
				"number_of_episodes": 12,
				"last_episode_to_air": map[string]any{
					"id":             7001,
					"season_number":  1,
					"episode_number": 6,
					"name":           "季中转折",
					"overview":       "<b>上半季结束</b>",
					"air_date":       "2026-02-09",
					"runtime":        24,
					"still_path":     "/ep6.jpg",
					"vote_average":   8.5,
					"episode_type":   "mid_season",
				},
				"next_episode_to_air": map[string]any{
					"id":             7002,
					"season_number":  1,
					"episode_number": 7,
					"name":           "下半季开启",
					"air_date":       "2026-04-06",
					"episode_type":   "standard",
				},
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 12, "name": "第 1 季"},
				},
			})
		case "/tv/57011/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第 1 季",
				"air_date":      "2026-01-05",
				"episodes": []map[string]any{
					{"id": 7001, "season_number": 1, "episode_number": 6, "name": "季中转折", "air_date": "2026-02-09", "episode_type": "mid_season"},
					{"id": 7012, "season_number": 1, "episode_number": 12, "name": "最终话", "air_date": "2026-05-11", "episode_type": "finale"},
				},
			})
		case "/tv/episode_group/grp570cap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "grp570cap",
				"name": "分篇",
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "篇一",
						"episodes": []map[string]any{
							{"id": 7001, "show_id": 57011, "order": 0, "season_number": 1, "episode_number": 6, "name": "季中转折", "air_date": "2026-02-09", "episode_type": "mid_season"},
							{"id": 7012, "show_id": 57011, "order": 1, "season_number": 1, "episode_number": 12, "name": "最终话", "air_date": "2026-05-11", "episode_type": "finale"},
						},
					},
				},
			})
		case "/movie/57012":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           57012,
				"title":        "测试电影",
				"release_date": "2026-01-20",
				"status":       "Released",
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

	// 1. GetTMDB TV 完整投影 status / next_episode_to_air / last_episode_to_air 且不含 API Key
	tvMeta, err := caps.Metadata.GetTMDB(ctx, "tv", 57011, "zh-CN")
	if err != nil {
		t.Fatalf("GetTMDB tv failed: %v", err)
	}
	if tvMeta.Status != "Returning Series" {
		t.Fatalf("expected status=Returning Series, got %q", tvMeta.Status)
	}
	if tvMeta.LastEpisodeToAir == nil ||
		tvMeta.LastEpisodeToAir.ID != 7001 ||
		tvMeta.LastEpisodeToAir.SeasonNumber != 1 ||
		tvMeta.LastEpisodeToAir.EpisodeNumber != 6 ||
		tvMeta.LastEpisodeToAir.Overview != "上半季结束" ||
		tvMeta.LastEpisodeToAir.EpisodeType != "mid_season" {
		t.Fatalf("unexpected LastEpisodeToAir: %+v", tvMeta.LastEpisodeToAir)
	}
	if tvMeta.NextEpisodeToAir == nil ||
		tvMeta.NextEpisodeToAir.ID != 7002 ||
		tvMeta.NextEpisodeToAir.EpisodeNumber != 7 ||
		tvMeta.NextEpisodeToAir.AirDate != "2026-04-06" ||
		tvMeta.NextEpisodeToAir.EpisodeType != "standard" {
		t.Fatalf("unexpected NextEpisodeToAir: %+v", tvMeta.NextEpisodeToAir)
	}
	tvJSON, _ := json.Marshal(tvMeta)
	if strings.Contains(string(tvJSON), fakeAPIKey) {
		t.Fatalf("TV metadata response leaked API key: %s", string(tvJSON))
	}

	// 2. GetTMDB Movie 保留 status，不输出 next/last episode 字段
	movieMeta, err := caps.Metadata.GetTMDB(ctx, "movie", 57012, "zh-CN")
	if err != nil {
		t.Fatalf("GetTMDB movie failed: %v", err)
	}
	if movieMeta.Status != "Released" || movieMeta.NextEpisodeToAir != nil || movieMeta.LastEpisodeToAir != nil {
		t.Fatalf("unexpected movie metadata: %+v", movieMeta)
	}
	movieJSON, _ := json.Marshal(movieMeta)
	if strings.Contains(string(movieJSON), `"next_episode_to_air"`) || strings.Contains(string(movieJSON), `"last_episode_to_air"`) {
		t.Fatalf("movie metadata should omit episode fields: %s", string(movieJSON))
	}

	// 3. 逐集接口与剧集组接口均投影 episode_type（含 mid_season 与 finale）
	egGW, ok := caps.Metadata.(pluginhost.TMDBEpisodeGroupGateway)
	if !ok || egGW == nil {
		t.Fatal("expected TMDBEpisodeGroupGateway on caps.Metadata")
	}
	s1 := 1
	seasonRes, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 57011, &s1, "zh-CN", "")
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodes season=1 failed: %v", err)
	}
	if len(seasonRes.Episodes) != 2 || seasonRes.Episodes[0].EpisodeType != "mid_season" || seasonRes.Episodes[1].EpisodeType != "finale" {
		t.Fatalf("unexpected season episodes episode_type: %+v", seasonRes.Episodes)
	}

	grpRes, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 57011, &s1, "zh-CN", "grp570cap")
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodesWithGroup failed: %v", err)
	}
	if len(grpRes.Episodes) != 2 || grpRes.Episodes[0].EpisodeType != "mid_season" || grpRes.Episodes[1].EpisodeType != "finale" {
		t.Fatalf("unexpected group episodes episode_type: %+v", grpRes.Episodes)
	}
	grpJSON, _ := json.Marshal(grpRes)
	if strings.Contains(string(grpJSON), fakeAPIKey) {
		t.Fatalf("group episodes response leaked API key: %s", string(grpJSON))
	}

	// 4. buildTMDBMetadataResponse 对 map[string]any 缓存载荷的白名单脱敏投影与空值容错
	built := buildTMDBMetadataResponse(domain.MediaTypeTV, domain.MediaInfo{
		TMDBID: 57011,
		Title:  "MapExtraShow",
		Extra: map[string]any{
			"status": "  Ended  ",
			"last_episode_to_air": map[string]any{
				"id":             float64(8001),
				"season_number":  float64(2),
				"episode_number": float64(10),
				"name":           "完结篇",
				"air_date":       "2026-06-01",
				"episode_type":   "finale",
				"api_key":        "SHOULD_NEVER_LEAK",
				"token":          "SHOULD_NEVER_LEAK",
			},
			"next_episode_to_air": map[string]any{},
		},
	})
	if built.Status != "Ended" || built.NextEpisodeToAir != nil {
		t.Fatalf("unexpected built status/next: status=%q next=%+v", built.Status, built.NextEpisodeToAir)
	}
	if built.LastEpisodeToAir == nil || built.LastEpisodeToAir.EpisodeNumber != 10 || built.LastEpisodeToAir.EpisodeType != "finale" {
		t.Fatalf("unexpected built LastEpisodeToAir: %+v", built.LastEpisodeToAir)
	}
	builtJSON, _ := json.Marshal(built)
	if strings.Contains(string(builtJSON), "SHOULD_NEVER_LEAK") {
		t.Fatalf("buildTMDBMetadataResponse leaked sensitive map key: %s", string(builtJSON))
	}
}
