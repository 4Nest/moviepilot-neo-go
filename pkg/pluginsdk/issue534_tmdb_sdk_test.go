package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue534_ValidateTMDBEpisodeGroup(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"5e9f63150020110018a0c7f2", "5e9f63150020110018a0c7f2"},
		{"  grp_01-abc  ", "grp_01-abc"},
		{strings.Repeat("a", 64), strings.Repeat("a", 64)},
	}
	for _, tc := range validCases {
		got, err := ValidateTMDBEpisodeGroup(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ValidateTMDBEpisodeGroup(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	invalidCases := []string{
		"../tv/100",
		"a/b",
		"a\\b",
		"grp?foo=bar",
		"grp#hash",
		"grp%2f1",
		"grp with space",
		"-abc",
		"_abc",
		"grp.dot",
		"grp\nnewline",
		strings.Repeat("a", 65),
	}
	for _, bad := range invalidCases {
		if got, err := ValidateTMDBEpisodeGroup(bad); err == nil {
			t.Fatalf("ValidateTMDBEpisodeGroup(%q) expected error, got %q", bad, got)
		}
	}
}

func TestIssue534_HostClientEpisodeGroupFeatureGuardAndReleaseDate(t *testing.T) {
	ctx := context.Background()
	const validToken = "sdk-test-token-534"

	// 场景 A：支持新能力的宿主（宣告 metadata.tmdb_episode_group.v1 与 metadata.release_date.v1）
	var capCalls atomic.Int32
	muxNew := http.NewServeMux()
	muxNew.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		capCalls.Add(1)
		_ = json.NewEncoder(w).Encode(HostCapabilitiesResponse{
			CoreVersion: "v1.0.20",
			APIVersion:  1,
			Features: []string{
				HostFeatureCapabilitiesEndpoint,
				HostFeatureTMDBTVEpisodes,
				HostFeatureTMDBEpisodeGroup,
				HostFeatureMetadataReleaseDate,
			},
		})
	})
	muxNew.HandleFunc("/host/v1/metadata/tmdb/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/host/v1/metadata/tmdb/tv/53401/episodes" {
			q := r.URL.Query()
			eg := q.Get("episode_group")
			if eg == "" {
				_ = json.NewEncoder(w).Encode(TMDBTVEpisodesResponse{
					TMDBID:       53401,
					TotalSeasons: 1,
					Seasons:      []TMDBSeasonEpisodes{{SeasonNumber: 1, EpisodeCount: 1, Episodes: []TMDBEpisodeItem{{SeasonNumber: 1, EpisodeNumber: 1, Name: "Default E1", AirDate: "2025-01-01"}}}},
					Episodes:     []TMDBEpisodeItem{{SeasonNumber: 1, EpisodeNumber: 1, Name: "Default E1", AirDate: "2025-01-01"}},
				})
				return
			}
			s2 := 2
			_ = json.NewEncoder(w).Encode(TMDBTVEpisodesResponse{
				TMDBID:       53401,
				Season:       &s2,
				EpisodeGroup: eg,
				TotalSeasons: 1,
				Seasons: []TMDBSeasonEpisodes{{
					SeasonNumber: 2,
					Name:         "第二篇",
					EpisodeCount: 1,
					Episodes: []TMDBEpisodeItem{{
						ID:            5021,
						SeasonNumber:  2,
						EpisodeNumber: 1,
						Name:          "Grouped E1 (" + q.Get("language") + ")",
						AirDate:       "2025-02-02",
					}},
				}},
				Episodes: []TMDBEpisodeItem{{
					ID:            5021,
					SeasonNumber:  2,
					EpisodeNumber: 1,
					Name:          "Grouped E1 (" + q.Get("language") + ")",
					AirDate:       "2025-02-02",
				}},
			})
			return
		}
		if r.URL.Path == "/host/v1/metadata/tmdb/movie/693134" {
			_ = json.NewEncoder(w).Encode(TMDBMetadataResponse{
				MediaType:   "movie",
				TMDBID:      693134,
				Title:       "沙丘2",
				Year:        "2024",
				ReleaseDate: "2024-02-27",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	muxNew.HandleFunc("/host/v1/media/recognize", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(MediaRecognizeResponse{
			Title:       "沙丘2",
			Year:        "2024",
			ReleaseDate: "2024-02-27",
			Type:        "电影",
			TMDBID:      693134,
		})
	})

	sockNew, cleanupNew := startMockHostUDS(t, muxNew)
	defer cleanupNew()
	cliNew := NewHostClient(sockNew, validToken)

	// 1. 空 episode_group 保持原兼容路径，不额外探测 capabilities
	defRes, err := cliNew.GetTMDBTVEpisodesWithOptions(ctx, 53401, TMDBTVEpisodesOptions{})
	if err != nil {
		t.Fatalf("empty episode_group failed: %v", err)
	}
	if defRes.EpisodeGroup != "" || len(defRes.Episodes) != 1 || defRes.Episodes[0].Name != "Default E1" {
		t.Fatalf("unexpected default episodes response: %+v", defRes)
	}
	if capCalls.Load() != 0 {
		t.Fatalf("empty episode_group must not probe capabilities, got %d calls", capCalls.Load())
	}

	// 2. 非法 episode_group 在客户端本地拒绝，不发网络请求
	if _, err := cliNew.GetTMDBTVEpisodesWithOptions(ctx, 53401, TMDBTVEpisodesOptions{EpisodeGroup: "../bad"}); err == nil {
		t.Fatal("expected local validation error for traversal episode_group")
	}
	if capCalls.Load() != 0 {
		t.Fatalf("invalid episode_group must fail locally without probing capabilities, got %d", capCalls.Load())
	}

	// 3. 指定合法 episode_group + season + language
	s2 := 2
	grpRes, err := cliNew.GetTMDBTVEpisodesWithOptions(ctx, 53401, TMDBTVEpisodesOptions{
		Season:       &s2,
		Language:     "ja-JP",
		EpisodeGroup: " 5e9f63150020110018a0c7f2 ",
	})
	if err != nil {
		t.Fatalf("grouped episodes failed: %v", err)
	}
	if grpRes.EpisodeGroup != "5e9f63150020110018a0c7f2" || grpRes.Season == nil || *grpRes.Season != 2 {
		t.Fatalf("unexpected grouped metadata: %+v", grpRes)
	}
	if len(grpRes.Episodes) != 1 || grpRes.Episodes[0].AirDate != "2025-02-02" || grpRes.Episodes[0].Name != "Grouped E1 (ja-JP)" {
		t.Fatalf("unexpected grouped episode: %+v", grpRes.Episodes)
	}
	if !cliNew.HasHostFeature(ctx, HostFeatureTMDBEpisodeGroup) || !cliNew.HasHostFeature(ctx, HostFeatureMetadataReleaseDate) {
		t.Fatal("expected HasHostFeature true for episode_group and release_date")
	}

	// 4. TMDBMetadataResponse 与 MediaRecognizeResponse 投影 release_date
	metaRes, err := cliNew.GetTMDBMetadata(ctx, "movie", 693134, "zh-CN")
	if err != nil {
		t.Fatalf("GetTMDBMetadata failed: %v", err)
	}
	if metaRes.ReleaseDate != "2024-02-27" || metaRes.Year != "2024" {
		t.Fatalf("unexpected movie metadata release_date: %+v", metaRes)
	}
	recRes, err := cliNew.RecognizeMedia(ctx, MediaRecognizeRequest{Title: "Dune.Part.Two.2024.mkv"})
	if err != nil {
		t.Fatalf("RecognizeMedia failed: %v", err)
	}
	if recRes.ReleaseDate != "2024-02-27" || recRes.TMDBID != 693134 {
		t.Fatalf("unexpected recognize response release_date: %+v", recRes)
	}

	// 场景 B：旧宿主（仅宣告 metadata.tmdb_episodes.v1，未宣告 metadata.tmdb_episode_group.v1）
	var oldEpisodesHit atomic.Int32
	muxOld := http.NewServeMux()
	muxOld.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(HostCapabilitiesResponse{
			CoreVersion: "v1.0.18",
			APIVersion:  1,
			Features:    []string{HostFeatureCapabilitiesEndpoint, HostFeatureTMDBTVEpisodes},
		})
	})
	muxOld.HandleFunc("/host/v1/metadata/tmdb/tv/53401/episodes", func(w http.ResponseWriter, r *http.Request) {
		oldEpisodesHit.Add(1)
		_ = json.NewEncoder(w).Encode(TMDBTVEpisodesResponse{TMDBID: 53401})
	})

	sockOld, cleanupOld := startMockHostUDS(t, muxOld)
	defer cleanupOld()
	cliOld := NewHostClient(sockOld, validToken)

	if _, err := cliOld.GetTMDBTVEpisodesWithOptions(ctx, 53401, TMDBTVEpisodesOptions{
		Season:       &s2,
		EpisodeGroup: "5e9f63150020110018a0c7f2",
	}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("expected ErrUnsupportedCapability on legacy host, got %v", err)
	}
	if oldEpisodesHit.Load() != 0 {
		t.Fatalf("legacy host episodes endpoint must not be called when episode_group unsupported, hits=%d", oldEpisodesHit.Load())
	}
	// 旧宿主上空 episode_group 仍正常兼容
	if _, err := cliOld.GetTMDBTVEpisodes(ctx, 53401, &s2); err != nil {
		t.Fatalf("legacy host default episodes should remain compatible, got %v", err)
	}
}
