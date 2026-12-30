package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

func TestIssue592_CapabilitiesEventWhitelistAndDTOCompat(t *testing.T) {
	if HostFeatureEventMediaScrapedDetails != "event.media_scraped.details.v1" {
		t.Fatalf("unexpected HostFeatureEventMediaScrapedDetails: %q", HostFeatureEventMediaScrapedDetails)
	}
	if HostFeatureMediaExistsLibraries != "mediaserver.exists.libraries.v1" {
		t.Fatalf("unexpected HostFeatureMediaExistsLibraries: %q", HostFeatureMediaExistsLibraries)
	}

	// 严格校验未新增禁止事件进白名单
	for _, forbidden := range []string{
		"sync.completed",
		"organizer.completed",
		"metadata.scrape.completed",
		"mediaserver.refresh",
	} {
		if IsKnownPluginEvent(forbidden) {
			t.Fatalf("事件 %q 不得加入插件事件白名单", forbidden)
		}
	}
	known := KnownPluginEvents()
	if !slices.Contains(known, EventMediaScraped) || !slices.Contains(known, EventTransferComplete) {
		t.Fatalf("既有事件缺失: %v", known)
	}

	// 校验 MediaScrapedEventData 旧字段向后兼容 + 新增可选脱敏字段 omitempty
	s1, e2 := 1, 2
	legacy := MediaScrapedEventData{
		TargetPath: "/media/tv/Show/S01E02.mkv",
		Title:      "示例剧集",
		Year:       "2025",
		MediaType:  "电视剧",
		TMDBID:     209867,
		Season:     &s1,
		Episode:    &e2,
	}
	rawLegacy, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy MediaScrapedEventData failed: %v", err)
	}
	var legacyMap map[string]any
	if err := json.Unmarshal(rawLegacy, &legacyMap); err != nil {
		t.Fatalf("unmarshal legacy map failed: %v", err)
	}
	for _, omitemptyKey := range []string{"media_source", "media_id", "generated_files", "items"} {
		if _, exists := legacyMap[omitemptyKey]; exists {
			t.Fatalf("空值可选字段 %q 应 omitempty，raw=%s", omitemptyKey, string(rawLegacy))
		}
	}

	extended := legacy
	extended.MediaSource = "tmdb"
	extended.MediaID = "209867"
	extended.GeneratedFiles = []string{"tvshow.nfo", "poster.jpg"}
	extended.Items = []MediaScrapedItem{{
		MediaSource: "tmdb",
		MediaID:     "209867",
		TMDBID:      209867,
		Title:       "示例剧集",
		Year:        "2025",
		MediaType:   "电视剧",
	}}
	rawExt, err := json.Marshal(extended)
	if err != nil {
		t.Fatalf("marshal extended MediaScrapedEventData failed: %v", err)
	}
	var decoded MediaScrapedEventData
	if err := json.Unmarshal(rawExt, &decoded); err != nil {
		t.Fatalf("unmarshal extended MediaScrapedEventData failed: %v", err)
	}
	if decoded.MediaSource != "tmdb" || decoded.MediaID != "209867" ||
		len(decoded.GeneratedFiles) != 2 || decoded.GeneratedFiles[0] != "tvshow.nfo" ||
		len(decoded.Items) != 1 || decoded.Items[0].TMDBID != 209867 {
		t.Fatalf("extended MediaScrapedEventData roundtrip mismatch: %+v", decoded)
	}
}

func TestIssue592_HostClientCheckMediaExistsLocationsAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	const token = "sdk-test-token-592"

	t.Run("multi_server_locations_and_media_identity_request", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/media/exists", func(w http.ResponseWriter, r *http.Request) {
			var got MediaExistsRequest
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode req failed: %v", err)
				http.Error(w, "bad req", http.StatusBadRequest)
				return
			}
			if got.MediaSource != "tmdb" || got.MediaID != "693134" || got.MediaType != "movie" {
				t.Errorf("unexpected req payload: %+v", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(MediaExistsResponse{
				Exists:      true,
				MovieExists: true,
				ServerID:    "emby-main",
				LibraryIDs:  []string{"lib-1", "lib-2"},
				Locations: []MediaExistsLocation{
					{ServerID: "emby-main", LibraryIDs: []string{"lib-1", "lib-2"}},
					{ServerID: "jf-backup", LibraryIDs: []string{"jf-movies"}},
				},
				QueriedLive: true,
			})
		})
		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)
		res, err := cli.CheckMediaExists(ctx, MediaExistsRequest{
			MediaType:   "movie",
			MediaSource: "tmdb",
			MediaID:     "693134",
			Title:       "Dune: Part Two",
			Year:        "2024",
		})
		if err != nil {
			t.Fatalf("CheckMediaExists failed: %v", err)
		}
		if !res.Exists || !res.MovieExists || res.ServerID != "emby-main" || len(res.LibraryIDs) != 2 || len(res.Locations) != 2 {
			t.Fatalf("unexpected response: %+v", res)
		}
	})

	t.Run("legacy_host_response_fallback_and_miss_empty_slices", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/media/exists", func(w http.ResponseWriter, r *http.Request) {
			var got MediaExistsRequest
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.Header().Set("Content-Type", "application/json")
			if got.TMDBID == 1001 {
				// 模拟旧宿主仅返回 movie_exists，未返回 exists/library_ids/locations
				_, _ = w.Write([]byte(`{"movie_exists":true,"queried_live":true}`))
				return
			}
			// 未命中
			_, _ = w.Write([]byte(`{"exists":false,"movie_exists":false,"library_ids":[],"locations":[]}`))
		})
		sockPath, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		cli := NewHostClient(sockPath, token)
		hit, err := cli.CheckMediaExists(ctx, MediaExistsRequest{Type: "movie", TMDBID: 1001})
		if err != nil {
			t.Fatalf("legacy CheckMediaExists failed: %v", err)
		}
		if !hit.Exists || !hit.MovieExists || hit.LibraryIDs == nil || hit.Locations == nil {
			t.Fatalf("legacy fallback mismatch: %+v", hit)
		}

		miss, err := cli.CheckMediaExists(ctx, MediaExistsRequest{Type: "movie", TMDBID: 999999})
		if err != nil {
			t.Fatalf("miss CheckMediaExists failed: %v", err)
		}
		if miss.Exists || miss.MovieExists || miss.ServerID != "" || miss.LibraryIDs == nil || len(miss.LibraryIDs) != 0 || miss.Locations == nil || len(miss.Locations) != 0 {
			t.Fatalf("miss response mismatch: %+v", miss)
		}
	})
}
