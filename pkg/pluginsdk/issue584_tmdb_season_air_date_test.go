package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestIssue584_TMDBSeasonSummaryJSONOmitEmptyAndBackwardCompat(t *testing.T) {
	// 1. 缺省/空 AirDate 必须被 omitempty 省略，保持与旧协议完全一致
	withoutAirDate := TMDBSeasonSummary{
		SeasonNumber: 3,
		Episodes:     []int{1, 2},
		EpisodeCount: 2,
	}
	rawNoDate, err := json.Marshal(withoutAirDate)
	if err != nil {
		t.Fatalf("marshal TMDBSeasonSummary without air_date failed: %v", err)
	}
	if strings.Contains(string(rawNoDate), `"air_date"`) {
		t.Fatalf("expected air_date omitted when empty, got %s", string(rawNoDate))
	}

	// 2. 含 AirDate（含预播待开播 0 集季）正常序列化与反序列化往返一致
	preAirSeason := TMDBSeasonSummary{
		SeasonNumber: 2,
		EpisodeCount: 0,
		AirDate:      "2026-07-01",
	}
	rawPreAir, err := json.Marshal(preAirSeason)
	if err != nil {
		t.Fatalf("marshal pre-air TMDBSeasonSummary failed: %v", err)
	}
	if !strings.Contains(string(rawPreAir), `"air_date":"2026-07-01"`) {
		t.Fatalf("expected air_date in JSON, got %s", string(rawPreAir))
	}
	var decodedPreAir TMDBSeasonSummary
	if err := json.Unmarshal(rawPreAir, &decodedPreAir); err != nil {
		t.Fatalf("unmarshal pre-air TMDBSeasonSummary failed: %v", err)
	}
	if decodedPreAir.SeasonNumber != 2 || decodedPreAir.EpisodeCount != 0 || decodedPreAir.AirDate != "2026-07-01" {
		t.Fatalf("round-trip mismatch: %+v", decodedPreAir)
	}

	// 3. 兼容老宿主 JSON（seasons[] 无 air_date 字段）反序列化
	legacyPayload := `{"media_type":"tv","tmdb_id":58401,"title":"Legacy Show","release_date":"2022-04-01","number_of_seasons":2,"seasons":[{"season_number":1,"episodes":[1,2],"episode_count":2},{"season_number":2,"episodes":[],"episode_count":0}]}`
	var legacyMeta TMDBMetadataResponse
	if err := json.Unmarshal([]byte(legacyPayload), &legacyMeta); err != nil {
		t.Fatalf("unmarshal legacy TMDBMetadataResponse failed: %v", err)
	}
	if len(legacyMeta.Seasons) != 2 {
		t.Fatalf("expected 2 seasons, got %d", len(legacyMeta.Seasons))
	}
	for i, s := range legacyMeta.Seasons {
		if _, exists := s["air_date"]; exists {
			t.Fatalf("legacy season[%d] should not contain air_date: %+v", i, s)
		}
	}
}

func TestIssue584_HostClientTMDBSeasonAirDateRoundTrip(t *testing.T) {
	ctx := context.Background()
	const validToken = "sdk-test-token-584"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/metadata/tmdb/tv/58401", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(TMDBMetadataResponse{
			MediaType:       "tv",
			TMDBID:          58401,
			Title:           "Horizon Chronicles",
			ReleaseDate:     "2022-04-01",
			NumberOfSeasons: 3,
			Seasons: []map[string]any{
				{
					"season_number": 0,
					"episodes":      []int{1},
					"episode_count": 1,
					"air_date":      "2023-01-15",
				},
				{
					"season_number": 1,
					"episodes":      []int{1, 2, 3},
					"episode_count": 3,
					"air_date":      "2022-04-01",
				},
				{
					"season_number": 2,
					"episodes":      []int{},
					"episode_count": 0,
					"air_date":      "2026-07-01",
				},
				{
					"season_number": 3,
					"episodes":      []int{},
					"episode_count": 0,
				},
			},
		})
	})

	sock, cleanup := startMockHostUDS(t, mux)
	defer cleanup()
	cli := NewHostClient(sock, validToken)

	meta, err := cli.GetTMDBMetadata(ctx, "tv", 58401, "zh-CN")
	if err != nil {
		t.Fatalf("GetTMDBMetadata failed: %v", err)
	}
	if len(meta.Seasons) != 4 {
		t.Fatalf("expected 4 seasons, got %d: %+v", len(meta.Seasons), meta.Seasons)
	}
	rawSeasons, err := json.Marshal(meta.Seasons)
	if err != nil {
		t.Fatalf("marshal seasons failed: %v", err)
	}
	var summaries []TMDBSeasonSummary
	if err := json.Unmarshal(rawSeasons, &summaries); err != nil {
		t.Fatalf("unmarshal into []TMDBSeasonSummary failed: %v", err)
	}
	if summaries[0].SeasonNumber != 0 || summaries[0].AirDate != "2023-01-15" {
		t.Fatalf("unexpected S00 summary: %+v", summaries[0])
	}
	if summaries[1].SeasonNumber != 1 || summaries[1].AirDate != "2022-04-01" || summaries[1].EpisodeCount != 3 {
		t.Fatalf("unexpected S01 summary: %+v", summaries[1])
	}
	if summaries[2].SeasonNumber != 2 || summaries[2].AirDate != "2026-07-01" || summaries[2].EpisodeCount != 0 {
		t.Fatalf("unexpected pre-air S02 summary: %+v", summaries[2])
	}
	if summaries[3].SeasonNumber != 3 || summaries[3].AirDate != "" {
		t.Fatalf("expected S03 without air_date, got %+v", summaries[3])
	}
	if _, exists := meta.Seasons[3]["air_date"]; exists {
		t.Fatalf("expected S03 map to omit air_date key, got %+v", meta.Seasons[3])
	}
}
