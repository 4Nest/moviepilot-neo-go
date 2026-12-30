package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIssue562_DownloadAddedTitleFallbackFeatureAndJSON(t *testing.T) {
	if HostFeatureEventDownloadAddedTitleFallback != "event.download_added.title_fallback.v1" {
		t.Fatalf("HostFeatureEventDownloadAddedTitleFallback = %q, want %q",
			HostFeatureEventDownloadAddedTitleFallback, "event.download_added.title_fallback.v1")
	}

	caps := &HostCapabilitiesResponse{
		Features: []string{
			HostFeatureCapabilitiesEndpoint,
			HostFeatureEventDownloadAddedContext,
			HostFeatureEventDownloadAddedTitleFallback,
		},
	}
	if !caps.HasFeature(HostFeatureEventDownloadAddedTitleFallback) {
		t.Fatalf("HostCapabilitiesResponse.HasFeature should match %q", HostFeatureEventDownloadAddedTitleFallback)
	}

	t.Run("real_title_omits_title_is_fallback_across_genre_tristate", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			genreIDs []int
		}{
			{"nil_genres", nil},
			{"empty_genres", []int{}},
			{"non_empty_genres", []int{18}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ev := DownloadAddedEventData{
					DownloadHash:    "1111111111111111111111111111111111111562",
					Title:           "示例剧集",
					TitleIsFallback: false,
					TorrentTitle:    "Example.Show.S01E01.1080p.WEB-DL",
					GenreIDs:        tc.genreIDs,
				}
				raw := mustMarshalJSON(t, ev)
				if strings.Contains(string(raw), `"title_is_fallback"`) {
					t.Fatalf("TitleIsFallback=false must be omitted: %s", string(raw))
				}
				var decoded DownloadAddedEventData
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("unmarshal failed: %v", err)
				}
				if decoded.TitleIsFallback {
					t.Fatalf("decoded TitleIsFallback = true, want false")
				}
			})
		}
	})

	t.Run("fallback_title_serializes_true_across_genre_tristate", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			genreIDs []int
		}{
			{"nil_genres", nil},
			{"empty_genres", []int{}},
			{"non_empty_genres", []int{16, 18}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ev := DownloadAddedEventData{
					DownloadHash:    "2222222222222222222222222222222222222562",
					Title:           "Example Show",
					TitleIsFallback: true,
					TorrentTitle:    "Example.Show.S01E01.1080p.WEB-DL",
					GenreIDs:        tc.genreIDs,
				}
				raw := mustMarshalJSON(t, ev)
				rawStr := string(raw)
				if !strings.Contains(rawStr, `"title_is_fallback":true`) {
					t.Fatalf("TitleIsFallback=true must serialize true: %s", rawStr)
				}
				if !strings.Contains(rawStr, `"torrent_title":"Example.Show.S01E01.1080p.WEB-DL"`) {
					t.Fatalf("torrent_title must be preserved: %s", rawStr)
				}
				var decoded DownloadAddedEventData
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("unmarshal failed: %v", err)
				}
				if !decoded.TitleIsFallback || decoded.Title != "Example Show" || decoded.TorrentTitle != "Example.Show.S01E01.1080p.WEB-DL" {
					t.Fatalf("round-trip mismatch: %+v", decoded)
				}
			})
		}
	})
}
