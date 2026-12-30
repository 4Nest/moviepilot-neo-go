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
		pluginsdk.EventTransferFailed,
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
		pluginsdk.EventSiteUserDataRefreshed,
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
		Keyword:             "示例关键词",
		TMDBID:              123456,
		DoubanID:            "35000001",
		BangumiID:           456789,
		IMDBID:              "tt1234567",
		MediaSource:         "themoviedb",
		MediaID:             "123456",
		Season:              &zero,
		EpisodeGroup:        "group-a",
		Poster:              "https://image.tmdb.org/t/p/w500/demo.jpg",
		State:               "R",
		TotalEpisode:        &total,
		StartEpisode:        &start,
		LackEpisode:         &zero,
		ManualTotalEpisode:  true,
		Sites:               []int64{1, 3},
		SavePath:            "/downloads/tv",
		Downloader:          "qb",
		TargetStorage:       "local",
		Filter:              "4K-HDR",
		FilterGroups:        []string{"4K-HDR", "Remux"},
		Include:             "1080p|2160p",
		Exclude:             "CAM|TS",
		Quality:             "WEB-DL",
		Resolution:          "2160p",
		Effect:              "Dolby Vision",
		ReleaseGroup:        "DemoSub",
		EpisodeOffset:       "EP-12",
		CustomWords:         "旧词 => 新词",
		UpgradeMinDelta:     25,
		SearchIMDBID:        true,
		SkipLibraryCheck:    true,
		BestVersion:         true,
		BestVersionFull:     true,
		HoldForBestVersion:  true,
		ReplaceOldOnUpgrade: true,
		MediaCategory:       "日韩剧",
		IncludeVariants:     true,
		IncludeVariantTypes: []string{"Plus", "Special"},
		VersionMode:         "all",
		Username:            "alice",
		Source:              "api",
		Date:                "2026-12-27 09:00:00",
		LastUpdate:          "2026-12-27 09:30:00",
	}
	raw, err := json.Marshal(subDTO)
	if err != nil {
		t.Fatalf("marshal SubscribeLifecycleEventData: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal SubscribeLifecycleEventData map: %v", err)
	}
	if _, hasLegacy := rawMap["mediaid"]; hasLegacy {
		t.Fatalf("SubscribeLifecycleEventData 不应再输出旧键名 mediaid: %s", string(raw))
	}
	if gotMediaID, _ := rawMap["media_id"].(string); gotMediaID != "123456" {
		t.Fatalf("SubscribeLifecycleEventData 缺少规范字段 media_id=123456: %s", string(raw))
	}
	for _, key := range []string{
		"keyword", "include", "exclude", "quality", "resolution", "effect",
		"custom_words", "upgrade_min_delta", "search_imdbid", "skip_library_check",
		"filter", "filter_groups", "sites", "release_group", "episode_offset", "poster",
		"include_variants", "include_variant_types", "version_mode",
	} {
		if _, ok := rawMap[key]; !ok {
			t.Fatalf("SubscribeLifecycleEventData 序列化缺少字段 %q: %s", key, string(raw))
		}
	}
	var gotSub pluginsdk.SubscribeLifecycleEventData
	if err := json.Unmarshal(raw, &gotSub); err != nil {
		t.Fatalf("unmarshal SubscribeLifecycleEventData: %v", err)
	}
	if gotSub.SubscribeID != 88 || gotSub.Season == nil || *gotSub.Season != 0 ||
		gotSub.TotalEpisode == nil || *gotSub.TotalEpisode != 12 ||
		gotSub.StartEpisode == nil || *gotSub.StartEpisode != 1 ||
		gotSub.LackEpisode == nil || *gotSub.LackEpisode != 0 ||
		!gotSub.BestVersion || !gotSub.ManualTotalEpisode || gotSub.MediaID != "123456" ||
		gotSub.Keyword != "示例关键词" || gotSub.Include != "1080p|2160p" ||
		gotSub.Exclude != "CAM|TS" || gotSub.Quality != "WEB-DL" ||
		gotSub.Resolution != "2160p" || gotSub.Effect != "Dolby Vision" ||
		gotSub.CustomWords != "旧词 => 新词" || gotSub.UpgradeMinDelta != 25 ||
		!gotSub.SearchIMDBID || !gotSub.SkipLibraryCheck ||
		gotSub.Filter != "4K-HDR" || !slices.Equal(gotSub.FilterGroups, []string{"4K-HDR", "Remux"}) ||
		!slices.Equal(gotSub.Sites, []int64{1, 3}) || gotSub.ReleaseGroup != "DemoSub" ||
		gotSub.EpisodeOffset != "EP-12" || gotSub.Poster != "https://image.tmdb.org/t/p/w500/demo.jpg" ||
		!gotSub.IncludeVariants || !slices.Equal(gotSub.IncludeVariantTypes, []string{"Plus", "Special"}) ||
		gotSub.VersionMode != "all" {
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

func TestIssue440_SubscribeRequestAndItemJSONRoundTrip(t *testing.T) {
	req := pluginsdk.CreateSubscribeRequest{
		Title:               "示例多版本剧集",
		Type:                "电视剧",
		Backdrop:            "https://image.tmdb.org/t/p/w780/demo_bg.jpg",
		Description:         "剧情简介样例",
		UpgradeMinDelta:     25,
		SkipLibraryCheck:    true,
		MediaCategory:       "日番",
		IncludeVariants:     true,
		IncludeVariantTypes: []string{"Plus", "Special"},
		VersionMode:         "all",
		Username:            "alice",
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal CreateSubscribeRequest: %v", err)
	}
	var reqMap map[string]any
	if err := json.Unmarshal(rawReq, &reqMap); err != nil {
		t.Fatalf("unmarshal CreateSubscribeRequest map: %v", err)
	}
	for _, key := range []string{
		"upgrade_min_delta", "skip_library_check", "media_category",
		"include_variants", "include_variant_types", "version_mode",
		"backdrop", "description",
	} {
		if _, ok := reqMap[key]; !ok {
			t.Fatalf("CreateSubscribeRequest 序列化缺少字段 %q: %s", key, string(rawReq))
		}
	}
	var gotReq pluginsdk.AddSubscribeRequest
	if err := json.Unmarshal(rawReq, &gotReq); err != nil {
		t.Fatalf("unmarshal AddSubscribeRequest: %v", err)
	}
	if gotReq.UpgradeMinDelta != 25 || !gotReq.SkipLibraryCheck || gotReq.MediaCategory != "日番" ||
		!gotReq.IncludeVariants || !slices.Equal(gotReq.IncludeVariantTypes, []string{"Plus", "Special"}) ||
		gotReq.VersionMode != "all" {
		t.Fatalf("AddSubscribeRequest JSON 往返异常: %+v", gotReq)
	}

	item := pluginsdk.SubscribeItem{
		ID:          440,
		Name:        "示例多版本剧集",
		Type:        "电视剧",
		Poster:      "https://image.tmdb.org/t/p/w500/demo.jpg",
		Backdrop:    "https://image.tmdb.org/t/p/w780/demo_bg.jpg",
		Description: "剧情简介样例",
	}
	rawItem, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal SubscribeItem: %v", err)
	}
	var gotItem pluginsdk.SubscribeItem
	if err := json.Unmarshal(rawItem, &gotItem); err != nil {
		t.Fatalf("unmarshal SubscribeItem: %v", err)
	}
	if gotItem.Backdrop != item.Backdrop || gotItem.Description != item.Description {
		t.Fatalf("SubscribeItem JSON 往返异常: %+v", gotItem)
	}
}

func TestIssue456_NoticeMessageEventDataJSONRoundTripAndOmitEmpty(t *testing.T) {
	t.Run("full_structured_payload_round_trip", func(t *testing.T) {
		dto := pluginsdk.NoticeMessageEventData{
			Channel:    "telegram",
			MType:      "整理入库",
			NoticeType: "plugin:DemoForwarder:sync_done",
			Title:      "同步完成",
			Text:       "共处理 3 个文件",
			Content: &pluginsdk.NotificationContent{
				Title:    "同步完成",
				Subtitle: "媒体库增量入库",
				Summary:  "全部成功，无失败条目",
				Fields: []pluginsdk.NotificationField{
					{Label: "数量", Value: "3", Short: true},
					{Label: "耗时", Value: "1.2s", Inline: true},
				},
				Blocks: []pluginsdk.NotificationBlock{
					{
						Title:     "明细",
						Text:      "文件A\n文件B",
						Lines:     []string{"文件A", "文件B"},
						Collapsed: true,
						MaxLines:  10,
						MaxChars:  500,
					},
				},
				Links: []pluginsdk.NotificationLink{
					{Label: "查看日志", URL: "https://example.com/logs/1"},
				},
				Footer:      "MoviePilot Demo",
				ImagePolicy: pluginsdk.NotificationImagePolicyPrefer,
			},
			Image:    "https://image.tmdb.org/t/p/w500/demo.jpg",
			Link:     "https://example.com/detail/1",
			UserID:   "10001",
			Username: "alice",
			Buttons: [][]pluginsdk.NoticeMessageButton{
				{
					{Text: "打开详情", URL: "https://example.com/detail/1", Style: "primary"},
					{Text: "重试", Style: "danger"},
				},
			},
		}
		raw, err := json.Marshal(dto)
		if err != nil {
			t.Fatalf("marshal NoticeMessageEventData: %v", err)
		}
		var rawMap map[string]any
		if err := json.Unmarshal(raw, &rawMap); err != nil {
			t.Fatalf("unmarshal NoticeMessageEventData map: %v", err)
		}
		for _, key := range []string{
			"channel", "mtype", "notice_type", "title", "text",
			"content", "image", "link", "userid", "username", "buttons",
		} {
			if _, ok := rawMap[key]; !ok {
				t.Fatalf("NoticeMessageEventData 序列化缺少字段 %q: %s", key, string(raw))
			}
		}

		var got pluginsdk.NoticeMessageEventData
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal NoticeMessageEventData: %v", err)
		}
		if got.NoticeType != dto.NoticeType || got.Channel != dto.Channel || got.MType != dto.MType ||
			got.Title != dto.Title || got.Text != dto.Text || got.Image != dto.Image ||
			got.Link != dto.Link || got.UserID != dto.UserID || got.Username != dto.Username {
			t.Fatalf("NoticeMessageEventData 顶层字段往返不一致: got=%+v want=%+v", got, dto)
		}
		if got.Content == nil || got.Content.Title != "同步完成" || got.Content.Footer != "MoviePilot Demo" ||
			got.Content.ImagePolicy != pluginsdk.NotificationImagePolicyPrefer ||
			len(got.Content.Fields) != 2 || len(got.Content.Blocks) != 1 || len(got.Content.Links) != 1 ||
			!got.Content.Blocks[0].Collapsed || got.Content.Links[0].URL != "https://example.com/logs/1" {
			t.Fatalf("NoticeMessageEventData.Content 往返异常: %+v", got.Content)
		}
		if len(got.Buttons) != 1 || len(got.Buttons[0]) != 2 ||
			got.Buttons[0][0].Text != "打开详情" || got.Buttons[0][0].URL != "https://example.com/detail/1" || got.Buttons[0][0].Style != "primary" ||
			got.Buttons[0][1].Text != "重试" || got.Buttons[0][1].URL != "" || got.Buttons[0][1].Style != "danger" {
			t.Fatalf("NoticeMessageEventData.Buttons 往返异常: %+v", got.Buttons)
		}
	})

	t.Run("legacy_flat_payload_omits_optional_structured_fields", func(t *testing.T) {
		legacy := pluginsdk.NoticeMessageEventData{
			Channel:  "wechat",
			MType:    "下载",
			Title:    "开始下载",
			Text:     "示例电影已加入队列",
			Image:    "https://image.tmdb.org/t/p/w500/legacy.jpg",
			Link:     "https://example.com/tasks/9",
			UserID:   "u1",
			Username: "bob",
		}
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatalf("marshal legacy NoticeMessageEventData: %v", err)
		}
		var rawMap map[string]any
		if err := json.Unmarshal(raw, &rawMap); err != nil {
			t.Fatalf("unmarshal legacy map: %v", err)
		}
		for _, omitted := range []string{"notice_type", "content", "buttons"} {
			if _, exists := rawMap[omitted]; exists {
				t.Fatalf("空结构化字段 %q 必须被 omitempty 省略，实际=%s", omitted, string(raw))
			}
		}
	})
}

func TestIssue467_TransferFailedEventConstantAndDTO(t *testing.T) {
	if pluginsdk.EventTransferFailed != "transfer.failed" {
		t.Fatalf("EventTransferFailed = %q, want %q", pluginsdk.EventTransferFailed, "transfer.failed")
	}
	if !pluginsdk.IsKnownPluginEvent(pluginsdk.EventTransferFailed) {
		t.Fatal("IsKnownPluginEvent(EventTransferFailed) = false, want true")
	}
	if !slices.Contains(pluginsdk.KnownPluginEvents(), pluginsdk.EventTransferFailed) {
		t.Fatalf("KnownPluginEvents() 缺少 %q: %v", pluginsdk.EventTransferFailed, pluginsdk.KnownPluginEvents())
	}

	manifestYAML := `
api_version: 1
runtime: binary
id: TransferFailureObserver
name: 整理失败事件测试插件
version: 1.0.0
binary: tf-observer
events:
  - transfer.complete
  - transfer.failed
`
	m, err := pluginsdk.ParseManifest([]byte(manifestYAML))
	if err != nil {
		t.Fatalf("包含 transfer.failed 的 manifest 应校验通过: %v", err)
	}
	if !m.SubscribesEvent(pluginsdk.EventTransferFailed) || !m.SubscribesEvent(pluginsdk.EventTransferComplete) {
		t.Fatalf("manifest 事件订阅解析异常: %+v", m.Events)
	}

	season := 0
	ep := 1
	dto := pluginsdk.TransferFailedEventData{
		TransferID:   46701,
		SubscribeID:  88,
		DownloadHash: "0123456789abcdef0123456789abcdef01234567",
		Mode:         "move",
		SrcPath:      "/downloads/tv/Special.S00E01.mkv",
		DestPath:     "/media/tv/Special/Season 00/Special - S00E01.mkv",
		DestStorage:  "local",
		CloudPath:    "/cloud/tv/Special/Season 00/Special - S00E01.mkv",
		StrmPath:     "/strm/tv/Special/Season 00/Special - S00E01.strm",
		Title:        "示例剧集",
		Year:         "2026",
		MediaType:    "电视剧",
		TMDBID:       123456,
		Season:       &season,
		Episode:      &ep,
		Episodes:     []int{1},
		Success:      false,
		Reason:       "目标磁盘空间不足",
	}
	raw, err := json.Marshal(dto)
	if err != nil {
		t.Fatalf("marshal TransferFailedEventData: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("unmarshal TransferFailedEventData map: %v", err)
	}
	if v, ok := rawMap["success"].(bool); !ok || v {
		t.Fatalf("TransferFailedEventData 必须显式序列化 success=false: %s", string(raw))
	}
	if gotReason, _ := rawMap["reason"].(string); gotReason != "目标磁盘空间不足" {
		t.Fatalf("TransferFailedEventData 缺少 reason 字段: %s", string(raw))
	}
	var got pluginsdk.TransferFailedEventData
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal TransferFailedEventData: %v", err)
	}
	if got.TransferID != dto.TransferID || got.SubscribeID != dto.SubscribeID ||
		got.DownloadHash != dto.DownloadHash || got.Mode != dto.Mode ||
		got.SrcPath != dto.SrcPath || got.DestPath != dto.DestPath ||
		got.DestStorage != dto.DestStorage || got.CloudPath != dto.CloudPath ||
		got.StrmPath != dto.StrmPath || got.Title != dto.Title ||
		got.Year != dto.Year || got.MediaType != dto.MediaType ||
		got.TMDBID != dto.TMDBID || got.Season == nil || *got.Season != 0 ||
		got.Episode == nil || *got.Episode != 1 || !slices.Equal(got.Episodes, []int{1}) ||
		got.Success || got.Reason != dto.Reason {
		t.Fatalf("TransferFailedEventData JSON 往返异常: got=%+v want=%+v", got, dto)
	}

	// 最小失败载荷仍须显式输出 success:false 且省略未设置的可选字段
	minimal := pluginsdk.TransferFailedEventData{
		SrcPath: "/downloads/broken.mkv",
		Success: false,
		Reason:  "元数据识别失败",
	}
	minRaw, err := json.Marshal(minimal)
	if err != nil {
		t.Fatalf("marshal minimal TransferFailedEventData: %v", err)
	}
	var minMap map[string]any
	if err := json.Unmarshal(minRaw, &minMap); err != nil {
		t.Fatalf("unmarshal minimal map: %v", err)
	}
	if v, ok := minMap["success"].(bool); !ok || v {
		t.Fatalf("最小失败 DTO 必须显式包含 success=false: %s", string(minRaw))
	}
	for _, omitted := range []string{"transfer_id", "subscribe_id", "download_hash", "dest_path", "season", "episode", "episodes"} {
		if _, exists := minMap[omitted]; exists {
			t.Fatalf("最小失败 DTO 空字段 %q 应被省略: %s", omitted, string(minRaw))
		}
	}
}
