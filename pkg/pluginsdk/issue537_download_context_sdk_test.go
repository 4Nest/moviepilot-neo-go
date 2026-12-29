package pluginsdk

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestIssue537_FeatureConstantsAndDTOSerialization(t *testing.T) {
	if HostFeatureDownloaderTrackers != "downloader.trackers.v1" {
		t.Fatalf("HostFeatureDownloaderTrackers = %q, want %q", HostFeatureDownloaderTrackers, "downloader.trackers.v1")
	}
	if HostFeatureEventDownloadAddedContext != "event.download_added.context.v1" {
		t.Fatalf("HostFeatureEventDownloadAddedContext = %q, want %q", HostFeatureEventDownloadAddedContext, "event.download_added.context.v1")
	}
	if HostFeatureHistoryMediaIdentity != "history.media_identity.v1" {
		t.Fatalf("HostFeatureHistoryMediaIdentity = %q, want %q", HostFeatureHistoryMediaIdentity, "history.media_identity.v1")
	}

	// 1. DownloaderTorrent.Trackers 正常反序列化与空值 omitempty
	tor := DownloaderTorrent{
		Hash:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Tracker:  "https://tracker1.example.test:8443",
		Trackers: []string{"https://tracker1.example.test:8443", "udp://tracker2.example.test:6969"},
	}
	rawTor, err := json.Marshal(tor)
	if err != nil {
		t.Fatalf("marshal DownloaderTorrent failed: %v", err)
	}
	var decodedTor DownloaderTorrent
	if err := json.Unmarshal(rawTor, &decodedTor); err != nil {
		t.Fatalf("unmarshal DownloaderTorrent failed: %v", err)
	}
	if !slices.Equal(decodedTor.Trackers, tor.Trackers) {
		t.Fatalf("decoded Trackers = %v, want %v", decodedTor.Trackers, tor.Trackers)
	}
	emptyTorRaw, err := json.Marshal(DownloaderTorrent{Hash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})
	if err != nil {
		t.Fatalf("marshal minimal DownloaderTorrent failed: %v", err)
	}
	if strings.Contains(string(emptyTorRaw), `"trackers"`) {
		t.Fatalf("empty Trackers should be omitted: %s", string(emptyTorRaw))
	}

	// 2. DownloadAddedEventData 新上下文扩展字段序列化与空值 omitempty
	ev := DownloadAddedEventData{
		DownloadHash: "cccccccccccccccccccccccccccccccccccccccc",
		SiteName:     "ExampleSite",
		MediaType:    "电视剧",
		GenreIDs:     []int{16, 18},
		MediaSource:  "bangumi",
		MediaID:      "400602",
	}
	rawEv, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal DownloadAddedEventData failed: %v", err)
	}
	var decodedEv DownloadAddedEventData
	if err := json.Unmarshal(rawEv, &decodedEv); err != nil {
		t.Fatalf("unmarshal DownloadAddedEventData failed: %v", err)
	}
	if decodedEv.SiteName != "ExampleSite" || decodedEv.MediaType != "电视剧" ||
		!slices.Equal(decodedEv.GenreIDs, []int{16, 18}) ||
		decodedEv.MediaSource != "bangumi" || decodedEv.MediaID != "400602" {
		t.Fatalf("decoded DownloadAddedEventData mismatch: %+v", decodedEv)
	}
	emptyEvRaw, err := json.Marshal(DownloadAddedEventData{DownloadHash: "dddddddddddddddddddddddddddddddddddddddd"})
	if err != nil {
		t.Fatalf("marshal minimal DownloadAddedEventData failed: %v", err)
	}
	for _, omitted := range []string{`"site_name"`, `"media_type"`, `"genre_ids"`, `"media_source"`, `"media_id"`} {
		if strings.Contains(string(emptyEvRaw), omitted) {
			t.Fatalf("empty field %s should be omitted: %s", omitted, string(emptyEvRaw))
		}
	}

	// 3. DownloadHistoryItem 与 DownloadContextResponse 媒体身份字段及 omitempty
	hist := DownloadHistoryItem{
		ID:          1,
		TMDBID:      550,
		MediaSource: "douban",
		MediaID:     "1292000",
	}
	rawHist, err := json.Marshal(hist)
	if err != nil {
		t.Fatalf("marshal DownloadHistoryItem failed: %v", err)
	}
	var decodedHist DownloadHistoryItem
	if err := json.Unmarshal(rawHist, &decodedHist); err != nil {
		t.Fatalf("unmarshal DownloadHistoryItem failed: %v", err)
	}
	if decodedHist.MediaSource != "douban" || decodedHist.MediaID != "1292000" {
		t.Fatalf("decoded DownloadHistoryItem mismatch: %+v", decodedHist)
	}
	emptyHistRaw, _ := json.Marshal(DownloadHistoryItem{ID: 2})
	for _, omitted := range []string{`"media_source"`, `"media_id"`} {
		if strings.Contains(string(emptyHistRaw), omitted) {
			t.Fatalf("empty field %s should be omitted: %s", omitted, string(emptyHistRaw))
		}
	}

	ctxResp := DownloadContextResponse{
		DownloadHash: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		MediaSource:  "tmdb",
		MediaID:      "1396",
		Trackers:     []string{"https://tracker.example.test"},
	}
	rawCtx, err := json.Marshal(ctxResp)
	if err != nil {
		t.Fatalf("marshal DownloadContextResponse failed: %v", err)
	}
	var decodedCtx DownloadContextResponse
	if err := json.Unmarshal(rawCtx, &decodedCtx); err != nil {
		t.Fatalf("unmarshal DownloadContextResponse failed: %v", err)
	}
	if decodedCtx.MediaSource != "tmdb" || decodedCtx.MediaID != "1396" || !slices.Equal(decodedCtx.Trackers, ctxResp.Trackers) {
		t.Fatalf("decoded DownloadContextResponse mismatch: %+v", decodedCtx)
	}
}

func TestIssue561_DownloadAddedGenreIDsTriStateJSON(t *testing.T) {
	t.Run("nil_omits_genre_ids_and_unmarshals_to_nil", func(t *testing.T) {
		ev := DownloadAddedEventData{
			DownloadHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Title:        "未知题材作品",
		}
		for _, raw := range [][]byte{
			mustMarshalJSON(t, ev),
			mustMarshalJSON(t, &ev),
		} {
			if strings.Contains(string(raw), `"genre_ids"`) {
				t.Fatalf("nil GenreIDs must omit genre_ids key: %s", string(raw))
			}
			var decoded DownloadAddedEventData
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if decoded.GenreIDs != nil {
				t.Fatalf("omitted genre_ids must unmarshal to nil, got %#v", decoded.GenreIDs)
			}
		}
	})

	t.Run("explicit_empty_slice_marshals_array_and_unmarshals_non_nil_empty", func(t *testing.T) {
		ev := DownloadAddedEventData{
			DownloadHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			GenreIDs:     []int{},
		}
		for _, raw := range [][]byte{
			mustMarshalJSON(t, ev),
			mustMarshalJSON(t, &ev),
		} {
			rawStr := string(raw)
			if !strings.Contains(rawStr, `"genre_ids":[]`) {
				t.Fatalf("non-nil empty GenreIDs must marshal as \"genre_ids\":[], got: %s", rawStr)
			}
			for _, omitted := range []string{`"site_name"`, `"media_type"`, `"media_source"`, `"media_id"`, `"downloader"`} {
				if strings.Contains(rawStr, omitted) {
					t.Fatalf("unrelated empty field %s should still be omitted: %s", omitted, rawStr)
				}
			}
			var decoded DownloadAddedEventData
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if decoded.GenreIDs == nil || len(decoded.GenreIDs) != 0 {
				t.Fatalf("explicit [] must unmarshal to non-nil empty slice, got %#v", decoded.GenreIDs)
			}
		}
	})

	t.Run("non_empty_slice_round_trip", func(t *testing.T) {
		ev := DownloadAddedEventData{
			DownloadHash: "cccccccccccccccccccccccccccccccccccccccc",
			GenreIDs:     []int{16, 10759},
		}
		raw := mustMarshalJSON(t, ev)
		if !strings.Contains(string(raw), `"genre_ids":[16,10759]`) {
			t.Fatalf("non-empty GenreIDs marshal mismatch: %s", string(raw))
		}
		var decoded DownloadAddedEventData
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if !slices.Equal(decoded.GenreIDs, []int{16, 10759}) {
			t.Fatalf("decoded GenreIDs = %#v, want [16 10759]", decoded.GenreIDs)
		}
	})

	t.Run("explicit_null_unmarshals_to_nil", func(t *testing.T) {
		var decoded DownloadAddedEventData
		if err := json.Unmarshal([]byte(`{"download_hash":"dddddddddddddddddddddddddddddddddddddddd","genre_ids":null}`), &decoded); err != nil {
			t.Fatalf("unmarshal null genre_ids failed: %v", err)
		}
		if decoded.GenreIDs != nil {
			t.Fatalf("null genre_ids must unmarshal to nil, got %#v", decoded.GenreIDs)
		}
	})
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	return raw
}
