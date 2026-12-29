package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue534_NormalizePluginReleaseDate(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"2024-02-27", "2024-02-27"},
		{"  2024-02-27  ", "2024-02-27"},
		{"2024-02-27T00:00:00.000Z", "2024-02-27"},
		{"2024-02-27 08:00:00", "2024-02-27"},
		{"2024-02-27(中国大陆)", "2024-02-27"},
		{"2024-02-27（日本）", "2024-02-27"},
		{"", ""},
		{"2024", ""},
		{"2024-02", ""},
		{"2024-13-40", ""},
		{"2024-02-27extra", ""},
		{"invalid-date", ""},
	}
	for _, tc := range cases {
		if got := normalizePluginReleaseDate(tc.in); got != tc.want {
			t.Fatalf("normalizePluginReleaseDate(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIssue534_FullCapabilitiesEpisodeGroupAndReleaseDateProjection(t *testing.T) {
	ctx := context.Background()
	const fakeAPIKey = "0123456789abcdef0123456789abcdef"

	var groupCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/693134":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             693134,
				"title":          "沙丘2",
				"original_title": "Dune: Part Two",
				"release_date":   "2024-02-27",
				"overview":       "史诗科幻续作",
			})
		case "/tv/53401":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                53401,
				"name":              "星光物语",
				"original_name":     "Starlight Tale",
				"first_air_date":    "2025-01-05",
				"number_of_seasons": 1,
				"seasons": []map[string]any{
					{"season_number": 1, "name": "第 1 季", "episode_count": 2},
				},
			})
		case "/tv/53401/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "默认第 1 季",
				"air_date":      "2025-01-05",
				"episodes": []map[string]any{
					{"id": 9101, "season_number": 1, "episode_number": 1, "name": "默认第 1 话", "air_date": "2025-01-05"},
					{"id": 9102, "season_number": 1, "episode_number": 2, "name": "默认第 2 话", "air_date": "2025-01-12"},
				},
			})
		case "/tv/episode_group/5e9f63150020110018a0c7f2":
			groupCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "5e9f63150020110018a0c7f2",
				"name": "DVD Order",
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "篇一",
						"episodes": []map[string]any{
							{"id": 9101, "show_id": 53401, "order": 0, "season_number": 1, "episode_number": 1, "name": "篇一第 1 话", "air_date": "2025-01-05", "runtime": 24},
						},
					},
					{
						"order": 2,
						"name":  "篇二",
						"episodes": []map[string]any{
							{"id": 9102, "show_id": 53401, "order": 0, "season_number": 1, "episode_number": 2, "name": "篇二第 1 话", "air_date": "2025-02-02", "runtime": 24},
							{"id": 9103, "show_id": 53401, "order": 1, "season_number": 1, "episode_number": 3, "name": "篇二第 2 话", "air_date": "2025-02-09", "runtime": 24},
						},
					},
				},
			})
		case "/tv/episode_group/other_show_group":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "other_show_group",
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "Other",
						"episodes": []map[string]any{
							{"id": 9999, "show_id": 99999, "order": 0, "season_number": 1, "episode_number": 1, "name": "Other Show Ep", "air_date": "2025-03-01"},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_code": 34, "status_message": "not found"})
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

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		TMDB: tmdbCli,
	})

	egGW, ok := caps.Metadata.(pluginhost.TMDBEpisodeGroupGateway)
	if !ok || egGW == nil {
		t.Fatal("NewFullPluginCapabilities must wire TMDBEpisodeGroupGateway on caps.Metadata")
	}

	// 1. 空 episode_group 保持默认分季行为
	s1 := 1
	defRes, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, &s1, "", "")
	if err != nil {
		t.Fatalf("empty episode_group failed: %v", err)
	}
	if defRes.EpisodeGroup != "" || len(defRes.Episodes) != 2 || defRes.Episodes[0].Name != "默认第 1 话" {
		t.Fatalf("unexpected default season result: %+v", defRes)
	}

	// 2. 指定 episode_group + season=2 返回分组第 2 季与准确 air_date
	s2 := 2
	grpS2, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, &s2, "", "5e9f63150020110018a0c7f2")
	if err != nil {
		t.Fatalf("grouped season=2 failed: %v", err)
	}
	if grpS2.EpisodeGroup != "5e9f63150020110018a0c7f2" || grpS2.Season == nil || *grpS2.Season != 2 || len(grpS2.Seasons) != 1 || grpS2.Seasons[0].Name != "篇二" {
		t.Fatalf("unexpected grouped season=2 metadata: %+v", grpS2)
	}
	if len(grpS2.Episodes) != 2 || grpS2.Episodes[0].SeasonNumber != 2 || grpS2.Episodes[0].EpisodeNumber != 1 || grpS2.Episodes[0].AirDate != "2025-02-02" || grpS2.Episodes[1].AirDate != "2025-02-09" {
		t.Fatalf("unexpected grouped season=2 episodes: %+v", grpS2.Episodes)
	}

	// 3. 指定 episode_group 全剧查询（season=nil）复用缓存
	grpAll, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, nil, "", "5e9f63150020110018a0c7f2")
	if err != nil {
		t.Fatalf("grouped all seasons failed: %v", err)
	}
	if grpAll.TotalSeasons != 2 || len(grpAll.Seasons) != 2 || len(grpAll.Episodes) != 3 {
		t.Fatalf("unexpected grouped all seasons: %+v", grpAll)
	}
	if got := groupCalls.Load(); got != 1 {
		t.Fatalf("expected TMDB episode_group cache hit (1 upstream call), got %d", got)
	}
	rawJSON, _ := json.Marshal(grpAll)
	if strings.Contains(string(rawJSON), fakeAPIKey) {
		t.Fatalf("grouped episodes response leaked API key: %s", string(rawJSON))
	}

	// 4. 错误路径：分组中无该季 / 跨剧分组 / 分组不存在 / 非法字符
	s9 := 9
	if _, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, &s9, "", "5e9f63150020110018a0c7f2"); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("expected ErrMetadataNotFound for missing season in group, got %v", err)
	}
	if _, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, nil, "", "other_show_group"); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("expected ErrMetadataNotFound for mismatched show_id group, got %v", err)
	}
	if _, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, nil, "", "nonexistent_group"); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("expected ErrMetadataNotFound for 404 group, got %v", err)
	}
	if _, err := egGW.GetTMDBTVEpisodesWithGroup(ctx, 53401, nil, "", "../bad"); err == nil {
		t.Fatal("expected error for invalid episode_group")
	}

	// 5. 电影 release_date 在 TMDBMetadataResponse（GetTMDB / buildTMDBMetadataResponse）中完整投影
	movieMeta, err := caps.Metadata.GetTMDB(ctx, "movie", 693134, "")
	if err != nil {
		t.Fatalf("GetTMDB movie failed: %v", err)
	}
	if movieMeta.ReleaseDate != "2024-02-27" || movieMeta.Year != "2024" {
		t.Fatalf("unexpected movie TMDBMetadataResponse: %+v", movieMeta)
	}
	tvMeta, err := caps.Metadata.GetTMDB(ctx, "tv", 53401, "")
	if err != nil {
		t.Fatalf("GetTMDB tv failed: %v", err)
	}
	if tvMeta.ReleaseDate != "2025-01-05" {
		t.Fatalf("expected tv first_air_date projected as release_date, got %+v", tvMeta)
	}
	dirtyBuilt := buildTMDBMetadataResponse(domain.MediaTypeMovie, domain.MediaInfo{
		TMDBID:      1,
		Title:       "DirtyDateMovie",
		Year:        "2024",
		ReleaseDate: "not-a-date",
	})
	if dirtyBuilt.ReleaseDate != "" {
		t.Fatalf("dirty release_date must be dropped, got %q", dirtyBuilt.ReleaseDate)
	}

	// 6. 电影 release_date 在 MediaRecognizeResponse 中完整投影
	recMovie, err := caps.MediaRecognize.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		TMDBID:    693134,
		MediaType: "movie",
	})
	if err != nil {
		t.Fatalf("Recognize movie by tmdb_id failed: %v", err)
	}
	if recMovie.ReleaseDate != "2024-02-27" || recMovie.Year != "2024" || recMovie.TMDBID != 693134 {
		t.Fatalf("unexpected MediaRecognizeResponse for movie: %+v", recMovie)
	}
	recTV, err := caps.MediaRecognize.Recognize(ctx, pluginsdk.MediaRecognizeRequest{
		TMDBID:    53401,
		MediaType: "tv",
	})
	if err != nil {
		t.Fatalf("Recognize tv by tmdb_id failed: %v", err)
	}
	if recTV.ReleaseDate != "2025-01-05" {
		t.Fatalf("unexpected MediaRecognizeResponse for tv: %+v", recTV)
	}
}
