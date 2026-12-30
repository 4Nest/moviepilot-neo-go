package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestIssue570_TMDBSDKJSONOmitEmptyAndBackwardCompat(t *testing.T) {
	// 1. 零值字段必须被 omitempty 省略，保持与旧协议完全一致
	minimalMeta := TMDBMetadataResponse{
		MediaType: "tv",
		TMDBID:    57001,
		Title:     "Sample Show",
	}
	rawMeta, err := json.Marshal(minimalMeta)
	if err != nil {
		t.Fatalf("marshal minimal TMDBMetadataResponse failed: %v", err)
	}
	metaJSON := string(rawMeta)
	for _, forbidden := range []string{`"status"`, `"next_episode_to_air"`, `"last_episode_to_air"`} {
		if strings.Contains(metaJSON, forbidden) {
			t.Fatalf("expected %s omitted when empty, got %s", forbidden, metaJSON)
		}
	}

	minimalEp := TMDBEpisodeItem{
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Name:          "Ep 1",
	}
	rawEp, err := json.Marshal(minimalEp)
	if err != nil {
		t.Fatalf("marshal minimal TMDBEpisodeItem failed: %v", err)
	}
	if strings.Contains(string(rawEp), `"episode_type"`) {
		t.Fatalf("expected episode_type omitted when empty, got %s", string(rawEp))
	}

	// 2. 兼容老宿主 JSON（无新字段）反序列化
	var legacyMeta TMDBMetadataResponse
	if err := json.Unmarshal([]byte(`{"media_type":"tv","tmdb_id":57001,"title":"Legacy Show"}`), &legacyMeta); err != nil {
		t.Fatalf("unmarshal legacy TMDBMetadataResponse failed: %v", err)
	}
	if legacyMeta.Status != "" || legacyMeta.NextEpisodeToAir != nil || legacyMeta.LastEpisodeToAir != nil {
		t.Fatalf("unexpected non-zero fields from legacy payload: %+v", legacyMeta)
	}

	var legacyEp TMDBEpisodeItem
	if err := json.Unmarshal([]byte(`{"season_number":1,"episode_number":2,"name":"Legacy Ep"}`), &legacyEp); err != nil {
		t.Fatalf("unmarshal legacy TMDBEpisodeItem failed: %v", err)
	}
	if legacyEp.EpisodeType != "" {
		t.Fatalf("expected empty EpisodeType from legacy payload, got %q", legacyEp.EpisodeType)
	}

	// 3. 完整新字段 JSON 往返一致
	fullMeta := TMDBMetadataResponse{
		MediaType: "tv",
		TMDBID:    57001,
		Title:     "Starlight Echo",
		Status:    "Returning Series",
		LastEpisodeToAir: &TMDBEpisodeItem{
			ID:            901,
			SeasonNumber:  1,
			EpisodeNumber: 6,
			Name:          "Mid Season",
			AirDate:       "2026-02-09",
			EpisodeType:   "mid_season",
		},
		NextEpisodeToAir: &TMDBEpisodeItem{
			ID:            902,
			SeasonNumber:  1,
			EpisodeNumber: 7,
			Name:          "Finale",
			AirDate:       "2026-02-16",
			EpisodeType:   "finale",
		},
	}
	encoded, err := json.Marshal(fullMeta)
	if err != nil {
		t.Fatalf("marshal full TMDBMetadataResponse failed: %v", err)
	}
	var decoded TMDBMetadataResponse
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal full TMDBMetadataResponse failed: %v", err)
	}
	if decoded.Status != "Returning Series" ||
		decoded.LastEpisodeToAir == nil || decoded.LastEpisodeToAir.EpisodeType != "mid_season" ||
		decoded.NextEpisodeToAir == nil || decoded.NextEpisodeToAir.EpisodeType != "finale" {
		t.Fatalf("round-trip mismatch: %+v", decoded)
	}
}

func TestIssue570_HostClientTMDBMetadataAndEpisodeTypeRoundTrip(t *testing.T) {
	ctx := context.Background()
	const validToken = "sdk-test-token-570"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(HostCapabilitiesResponse{
			CoreVersion: "v1.0.21",
			APIVersion:  1,
			Features: []string{
				HostFeatureCapabilitiesEndpoint,
				HostFeatureTMDBTVEpisodes,
				HostFeatureTMDBEpisodeGroup,
				HostFeatureMetadataReleaseDate,
			},
		})
	})
	mux.HandleFunc("/host/v1/metadata/tmdb/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/host/v1/metadata/tmdb/tv/57001":
			_ = json.NewEncoder(w).Encode(TMDBMetadataResponse{
				MediaType:   "tv",
				TMDBID:      57001,
				Title:       "Starlight Echo",
				ReleaseDate: "2026-01-05",
				Status:      "Returning Series",
				LastEpisodeToAir: &TMDBEpisodeItem{
					ID:            901,
					SeasonNumber:  1,
					EpisodeNumber: 6,
					Name:          "Mid Season",
					AirDate:       "2026-02-09",
					EpisodeType:   "mid_season",
				},
				NextEpisodeToAir: &TMDBEpisodeItem{
					ID:            902,
					SeasonNumber:  1,
					EpisodeNumber: 7,
					Name:          "Finale",
					AirDate:       "2026-02-16",
					EpisodeType:   "finale",
				},
			})
		case "/host/v1/metadata/tmdb/tv/57001/episodes":
			eg := r.URL.Query().Get("episode_group")
			epType := "mid_season"
			if eg != "" {
				epType = "finale"
			}
			_ = json.NewEncoder(w).Encode(TMDBTVEpisodesResponse{
				TMDBID:       57001,
				EpisodeGroup: eg,
				TotalSeasons: 1,
				Seasons: []TMDBSeasonEpisodes{{
					SeasonNumber: 1,
					EpisodeCount: 1,
					Episodes: []TMDBEpisodeItem{{
						ID:            901,
						SeasonNumber:  1,
						EpisodeNumber: 6,
						Name:          "Target Episode",
						AirDate:       "2026-02-09",
						EpisodeType:   epType,
					}},
				}},
				Episodes: []TMDBEpisodeItem{{
					ID:            901,
					SeasonNumber:  1,
					EpisodeNumber: 6,
					Name:          "Target Episode",
					AirDate:       "2026-02-09",
					EpisodeType:   epType,
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	sock, cleanup := startMockHostUDS(t, mux)
	defer cleanup()
	cli := NewHostClient(sock, validToken)

	meta, err := cli.GetTMDBMetadata(ctx, "tv", 57001, "zh-CN")
	if err != nil {
		t.Fatalf("GetTMDBMetadata failed: %v", err)
	}
	if meta.Status != "Returning Series" ||
		meta.LastEpisodeToAir == nil || meta.LastEpisodeToAir.EpisodeType != "mid_season" ||
		meta.NextEpisodeToAir == nil || meta.NextEpisodeToAir.EpisodeType != "finale" {
		t.Fatalf("unexpected GetTMDBMetadata response: %+v", meta)
	}

	s1 := 1
	seasonEps, err := cli.GetTMDBTVEpisodes(ctx, 57001, &s1)
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodes failed: %v", err)
	}
	if len(seasonEps.Episodes) != 1 || seasonEps.Episodes[0].EpisodeType != "mid_season" {
		t.Fatalf("unexpected season episode_type: %+v", seasonEps.Episodes)
	}

	grpEps, err := cli.GetTMDBTVEpisodesWithOptions(ctx, 57001, TMDBTVEpisodesOptions{
		Season:       &s1,
		EpisodeGroup: "grp570",
	})
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodesWithOptions failed: %v", err)
	}
	if len(grpEps.Episodes) != 1 || grpEps.Episodes[0].EpisodeType != "finale" {
		t.Fatalf("unexpected grouped episode_type: %+v", grpEps.Episodes)
	}
}
