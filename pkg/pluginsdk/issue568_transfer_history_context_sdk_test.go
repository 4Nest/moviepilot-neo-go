package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIssue568_FeatureConstantsAndDTOSerialization(t *testing.T) {
	if HostFeatureTransferHistoryContext != "transfer.history_context.v1" {
		t.Fatalf("HostFeatureTransferHistoryContext = %q, want %q", HostFeatureTransferHistoryContext, "transfer.history_context.v1")
	}
	if HostFeatureEventTransferCompleteContext != "event.transfer_complete.context.v1" {
		t.Fatalf("HostFeatureEventTransferCompleteContext = %q, want %q", HostFeatureEventTransferCompleteContext, "event.transfer_complete.context.v1")
	}

	// 1. TransferHistoryEntry JSON 编解码与空字段 omitempty
	entry := TransferHistoryEntry{
		ID:           56801,
		SrcPath:      "/downloads/anime/ep01.mkv",
		DestPath:     "/media/anime/Show (2026)/Season 01/Show - S01E01.mkv",
		DestStorage:  "local",
		Type:         "电视剧",
		Title:        "示例番剧",
		Year:         "2026",
		TMDBID:       209867,
		IMDBID:       "tt1234567",
		MediaSource:  "bangumi",
		MediaID:      "400602",
		Season:       "S01",
		Episode:      "E01",
		EpisodeGroup: "5e9f63150020110018a0c7f2",
		Status:       true,
	}
	rawEntry, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal TransferHistoryEntry failed: %v", err)
	}
	var decodedEntry TransferHistoryEntry
	if err := json.Unmarshal(rawEntry, &decodedEntry); err != nil {
		t.Fatalf("unmarshal TransferHistoryEntry failed: %v", err)
	}
	if decodedEntry.MediaSource != "bangumi" ||
		decodedEntry.MediaID != "400602" ||
		decodedEntry.EpisodeGroup != "5e9f63150020110018a0c7f2" ||
		decodedEntry.TMDBID != 209867 ||
		decodedEntry.IMDBID != "tt1234567" {
		t.Fatalf("decoded TransferHistoryEntry mismatch: %+v", decodedEntry)
	}

	minimalEntryRaw, err := json.Marshal(TransferHistoryEntry{
		ID:      56802,
		SrcPath: "/downloads/movie.mkv",
		Status:  true,
	})
	if err != nil {
		t.Fatalf("marshal minimal TransferHistoryEntry failed: %v", err)
	}
	for _, omitted := range []string{`"media_source"`, `"media_id"`, `"episode_group"`} {
		if strings.Contains(string(minimalEntryRaw), omitted) {
			t.Fatalf("empty field %s should be omitted in TransferHistoryEntry: %s", omitted, string(minimalEntryRaw))
		}
	}

	// 旧宿主 JSON 向后兼容反序列化（缺少新字段时不报错，保持零值）
	legacyEntryJSON := `{"id":56803,"src_path":"/downloads/old.mkv","tmdb_id":550,"status":true}`
	var legacyEntry TransferHistoryEntry
	if err := json.Unmarshal([]byte(legacyEntryJSON), &legacyEntry); err != nil {
		t.Fatalf("unmarshal legacy TransferHistoryEntry failed: %v", err)
	}
	if legacyEntry.ID != 56803 || legacyEntry.TMDBID != 550 ||
		legacyEntry.MediaSource != "" || legacyEntry.MediaID != "" || legacyEntry.EpisodeGroup != "" {
		t.Fatalf("legacy TransferHistoryEntry mismatch: %+v", legacyEntry)
	}

	// 2. TransferCompleteEventData JSON 编解码与空字段 omitempty
	s1, e2 := 1, 2
	ev := TransferCompleteEventData{
		TransferID:   56811,
		Title:        "示例番剧",
		Year:         "2026",
		MediaType:    "电视剧",
		TMDBID:       209867,
		MediaSource:  "douban",
		MediaID:      "35123456",
		Season:       &s1,
		Episode:      &e2,
		Episodes:     []int{2},
		EpisodeGroup: "grp-abs-01",
		Success:      true,
	}
	rawEv, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal TransferCompleteEventData failed: %v", err)
	}
	var decodedEv TransferCompleteEventData
	if err := json.Unmarshal(rawEv, &decodedEv); err != nil {
		t.Fatalf("unmarshal TransferCompleteEventData failed: %v", err)
	}
	if decodedEv.MediaSource != "douban" ||
		decodedEv.MediaID != "35123456" ||
		decodedEv.EpisodeGroup != "grp-abs-01" ||
		decodedEv.TMDBID != 209867 ||
		decodedEv.Season == nil || *decodedEv.Season != 1 ||
		decodedEv.Episode == nil || *decodedEv.Episode != 2 {
		t.Fatalf("decoded TransferCompleteEventData mismatch: %+v", decodedEv)
	}

	minimalEvRaw, err := json.Marshal(TransferCompleteEventData{
		TransferID: 56812,
		Success:    true,
	})
	if err != nil {
		t.Fatalf("marshal minimal TransferCompleteEventData failed: %v", err)
	}
	for _, omitted := range []string{`"media_source"`, `"media_id"`, `"episode_group"`} {
		if strings.Contains(string(minimalEvRaw), omitted) {
			t.Fatalf("empty field %s should be omitted in TransferCompleteEventData: %s", omitted, string(minimalEvRaw))
		}
	}

	// 旧宿主事件 JSON 向后兼容反序列化
	legacyEvJSON := `{"transfer_id":56813,"tmdb_id":1396,"success":true}`
	var legacyEv TransferCompleteEventData
	if err := json.Unmarshal([]byte(legacyEvJSON), &legacyEv); err != nil {
		t.Fatalf("unmarshal legacy TransferCompleteEventData failed: %v", err)
	}
	if legacyEv.TransferID != 56813 || legacyEv.TMDBID != 1396 ||
		legacyEv.MediaSource != "" || legacyEv.MediaID != "" || legacyEv.EpisodeGroup != "" {
		t.Fatalf("legacy TransferCompleteEventData mismatch: %+v", legacyEv)
	}
}
