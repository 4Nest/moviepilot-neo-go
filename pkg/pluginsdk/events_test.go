package pluginsdk_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestKnownPluginEventsIncludesIssue387Phase1(t *testing.T) {
	wantEvents := []string{
		pluginsdk.EventTransferComplete,
		pluginsdk.EventSubscribeAdded,
		pluginsdk.EventSubscribeMatched,
		pluginsdk.EventSubscribeModified,
		pluginsdk.EventSubscribeComplete,
		pluginsdk.EventSubscribeDeleted,
		pluginsdk.EventDownloadAdded,
		pluginsdk.EventDownloadFileDeleted,
		pluginsdk.EventMediaScraped,
		pluginsdk.EventMessageAction,
		pluginsdk.EventPluginAction,
		pluginsdk.EventNoticeMessage,
	}

	known := pluginsdk.KnownPluginEvents()
	if len(known) != len(wantEvents) {
		t.Fatalf("KnownPluginEvents() 长度=%d，期望=%d (%v)", len(known), len(wantEvents), known)
	}
	for _, ev := range wantEvents {
		if !pluginsdk.IsKnownPluginEvent(ev) {
			t.Errorf("IsKnownPluginEvent(%q) = false, want true", ev)
		}
		if !slices.Contains(known, ev) {
			t.Errorf("KnownPluginEvents() 缺少事件 %q", ev)
		}
	}

	for _, unknown := range []string{"", "system.error", "config.updated", "subscribe.unknown", "download.failed"} {
		if pluginsdk.IsKnownPluginEvent(unknown) {
			t.Errorf("IsKnownPluginEvent(%q) = true, want false", unknown)
		}
	}
}

func TestManifestAcceptsIssue387Phase1Events(t *testing.T) {
	manifestYAML := `
api_version: 1
runtime: binary
id: SubscribeEventConsumer
name: 订阅生命周期事件测试插件
version: 1.0.0
binary: sub-consumer
events:
  - subscribe.added
  - subscribe.modified
  - subscribe.complete
  - subscribe.deleted
  - download.file_deleted
`
	m, err := pluginsdk.ParseManifest([]byte(manifestYAML))
	if err != nil {
		t.Fatalf("包含 Phase 1 新事件的 manifest 应校验通过: %v", err)
	}
	for _, ev := range []string{
		pluginsdk.EventSubscribeAdded,
		pluginsdk.EventSubscribeModified,
		pluginsdk.EventSubscribeComplete,
		pluginsdk.EventSubscribeDeleted,
		pluginsdk.EventDownloadFileDeleted,
	} {
		if !m.SubscribesEvent(ev) {
			t.Errorf("manifest.SubscribesEvent(%q) = false, want true", ev)
		}
	}
}

func TestIssue387Phase1EventDTOJSONRoundTrip(t *testing.T) {
	zero := 0
	total := 12
	start := 1
	subDTO := pluginsdk.SubscribeLifecycleEventData{
		SubscribeID:         88,
		Name:                "示例剧集",
		Year:                "2025",
		Type:                "电视剧",
		TMDBID:              123456,
		DoubanID:            "35000001",
		BangumiID:           456789,
		IMDBID:              "tt1234567",
		MediaSource:         "themoviedb",
		MediaID:             "123456",
		Season:              &zero,
		EpisodeGroup:        "group-a",
		State:               "R",
		TotalEpisode:        &total,
		StartEpisode:        &start,
		LackEpisode:         &zero,
		ManualTotalEpisode:  true,
		SavePath:            "/downloads/tv",
		Downloader:          "qb",
		TargetStorage:       "local",
		BestVersion:         true,
		BestVersionFull:     true,
		HoldForBestVersion:  true,
		ReplaceOldOnUpgrade: true,
		MediaCategory:       "日韩剧",
		Username:            "alice",
		Source:              "api",
		Date:                "2026-12-27 09:00:00",
		LastUpdate:          "2026-12-27 09:30:00",
	}
	raw, err := json.Marshal(subDTO)
	if err != nil {
		t.Fatalf("marshal SubscribeLifecycleEventData: %v", err)
	}
	var gotSub pluginsdk.SubscribeLifecycleEventData
	if err := json.Unmarshal(raw, &gotSub); err != nil {
		t.Fatalf("unmarshal SubscribeLifecycleEventData: %v", err)
	}
	if gotSub.SubscribeID != 88 || gotSub.Season == nil || *gotSub.Season != 0 ||
		gotSub.TotalEpisode == nil || *gotSub.TotalEpisode != 12 ||
		gotSub.StartEpisode == nil || *gotSub.StartEpisode != 1 ||
		gotSub.LackEpisode == nil || *gotSub.LackEpisode != 0 ||
		!gotSub.BestVersion || !gotSub.ManualTotalEpisode || gotSub.MediaID != "123456" {
		t.Fatalf("SubscribeLifecycleEventData JSON 往返异常: %+v", gotSub)
	}

	dlDTO := pluginsdk.DownloadFileDeletedEventData{
		DownloadHash:      "0123456789abcdef0123456789abcdef01234567",
		Hash:              "0123456789abcdef0123456789abcdef01234567",
		Downloader:        "qb",
		Storage:           "local",
		Src:               "/downloads/movies/sample.mkv",
		Dest:              "/media/movies/sample.mkv",
		FilePath:          "/downloads/movies/sample.mkv",
		MediaType:         "电影",
		Reason:            "transfer_history_delete",
		TransferID:        99,
		DownloadHistoryID: 12,
		TorrentsDeleted:   1,
		RemovedFiles:      2,
	}
	rawDL, err := json.Marshal(dlDTO)
	if err != nil {
		t.Fatalf("marshal DownloadFileDeletedEventData: %v", err)
	}
	var gotDL pluginsdk.DownloadFileDeletedEventData
	if err := json.Unmarshal(rawDL, &gotDL); err != nil {
		t.Fatalf("unmarshal DownloadFileDeletedEventData: %v", err)
	}
	if gotDL != dlDTO {
		t.Fatalf("DownloadFileDeletedEventData JSON 往返异常: got=%+v want=%+v", gotDL, dlDTO)
	}
}
