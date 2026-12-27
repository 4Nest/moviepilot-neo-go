package chain

import (
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBuildTransferCompletePayloadIncludesRichTemplateMetadata(t *testing.T) {
	rel, err := domain.NewMediaRelPath("电视剧/示例剧集 (2024)/Season 01/示例剧集 - S01E01.mkv")
	if err != nil {
		t.Fatalf("NewMediaRelPath 失败: %v", err)
	}
	task := TransferTask{
		SubscribeID:  42,
		Season:       1,
		Episodes:     []int{1},
		DownloadHash: "ABCDEF1234567890",
		Mode:         TransferModeLocalMove,
		FileSize:     2 * 1024 * 1024 * 1024,
		Parsed: &domain.ParsedMedia{
			OriginalName:       "Sample.Series.S01E01.2024.1080p.WEB-DL.H265.10bit.AAC-SampleGroup",
			ResourcePix:        "1080p",
			ResourceType:       "WEB-DL",
			VideoEncode:        "H.265",
			VideoBit:           "10bit",
			AudioEncode:        "AAC",
			ResourceTeam:       "SampleGroup",
			ReleaseGroupSource: "Encoder@SampleGroup",
		},
		Media: &domain.MediaInfo{
			TMDBID:        200001,
			IMDBID:        "tt0000001",
			DoubanID:      "10000001",
			BangumiID:     300001,
			Title:         "示例剧集",
			OriginalTitle: "Sample Series",
			Year:          "2024",
			VoteAverage:   8.8,
			Category:      "国产剧",
			Type:          domain.MediaTypeTV,
			Overview:      "脱敏示例简介",
			BackdropPath:  "https://example.com/backdrop.jpg",
		},
	}
	outcome := &TransferOutcome{TransferID: 101}

	p := buildTransferCompletePayload(task, outcome, rel)
	if p.TMDBID != 200001 || p.IMDBID != "tt0000001" || p.DoubanID != "10000001" || p.BangumiID != 300001 {
		t.Fatalf("媒体 ID 字段透传不完整: %+v", p)
	}
	if p.SubscribeID != 42 || p.DownloadHash != "abcdef1234567890" || p.Mode != "move" || !reflect.DeepEqual(p.Episodes, []int{1}) {
		t.Fatalf("最小闭环字段写入不完整: sub=%d hash=%q mode=%q episodes=%v", p.SubscribeID, p.DownloadHash, p.Mode, p.Episodes)
	}
	if p.ReleaseGroup != "SampleGroup" {
		t.Fatalf("期望 ReleaseGroup=SampleGroup，实际=%q", p.ReleaseGroup)
	}
	if p.ResourceType != "WEB-DL" || p.VideoFormat != "1080p" || p.VideoCodec != "H.265" || p.VideoBit != "10bit" || p.AudioCodec != "AAC" {
		t.Fatalf("编码规格字段透传不完整: %+v", p)
	}
	if p.OriginalTitle != "Sample Series" || p.Overview != "脱敏示例简介" {
		t.Fatalf("媒体详情字段透传不完整: %+v", p)
	}

	// 验证 ResourceTeam 为空时回退 ReleaseGroupSource
	task.Parsed.ResourceTeam = ""
	p2 := buildTransferCompletePayload(task, outcome, rel)
	if p2.ReleaseGroup != "Encoder@SampleGroup" {
		t.Fatalf("期望回退 ReleaseGroup=Encoder@SampleGroup，实际=%q", p2.ReleaseGroup)
	}
}

func TestBuildTransferCompletePayloadMinimumClosureFields(t *testing.T) {
	rel, err := domain.NewMediaRelPath("TV/Sample Show (2025)/Season 01/Sample Show - S01E01-E02.mkv")
	if err != nil {
		t.Fatalf("NewMediaRelPath 失败: %v", err)
	}

	t.Run("normalizes_mode_hash_and_copies_episodes", func(t *testing.T) {
		origEpisodes := []int{1, 2}
		task := TransferTask{
			SubscribeID:  88,
			Season:       1,
			Episodes:     origEpisodes,
			DownloadHash: "  AA11BB22CC33DD44EE55FF6677889900AABBCCDD  ",
			Mode:         TransferMode("  MOVE  "),
		}
		p := buildTransferCompletePayload(task, nil, rel)
		origEpisodes[0] = 99

		if p.SubscribeID != 88 {
			t.Fatalf("期望 SubscribeID=88，实际=%d", p.SubscribeID)
		}
		if p.DownloadHash != "aa11bb22cc33dd44ee55ff6677889900aabbccdd" {
			t.Fatalf("期望 DownloadHash 归一化为小写去空白，实际=%q", p.DownloadHash)
		}
		if p.Mode != "move" {
			t.Fatalf("期望 Mode=move，实际=%q", p.Mode)
		}
		if !reflect.DeepEqual(p.Episodes, []int{1, 2}) {
			t.Fatalf("期望 Episodes=[1 2] 且不受原切片修改影响，实际=%v", p.Episodes)
		}
		if p.Episode != nil {
			t.Fatalf("多集场景 Episode 应为 nil，实际=%d", *p.Episode)
		}
	})

	t.Run("prefers_outcome_actual_mode_over_task_mode", func(t *testing.T) {
		task := TransferTask{
			SubscribeID:  99,
			Season:       2,
			Episodes:     []int{5},
			DownloadHash: "1234ABCD",
			Mode:         TransferModeLocalLink,
		}
		outcome := &TransferOutcome{
			TransferID: 205,
			ActualMode: TransferMode(" COPY "),
		}
		p := buildTransferCompletePayload(task, outcome, rel)
		if p.Mode != "copy" {
			t.Fatalf("跨挂载降级后应优先使用 outcome.ActualMode=copy，实际=%q", p.Mode)
		}
		if p.Episode == nil || *p.Episode != 5 {
			t.Fatalf("单集场景期望 Episode=5，实际=%v", p.Episode)
		}
		if !reflect.DeepEqual(p.Episodes, []int{5}) {
			t.Fatalf("期望 Episodes=[5]，实际=%v", p.Episodes)
		}
	})

	t.Run("cloud_rapid_mode_propagated_from_outcome", func(t *testing.T) {
		task := TransferTask{
			SubscribeID:  105,
			DownloadHash: "FEDCBA9876543210",
			Mode:         TransferModeLocalUpload115,
			DestStorage:  "u115",
		}
		outcome := &TransferOutcome{
			TransferID:    301,
			DestStorage:   "u115",
			CloudPath:     "/media/tv/Sample.mkv",
			CloudUploaded: true,
			ActualMode:    TransferModeLocalRapid115,
		}
		p := buildTransferCompletePayload(task, outcome, rel)
		if p.Mode != "rapid_115" {
			t.Fatalf("期望云盘秒传 Mode=rapid_115，实际=%q", p.Mode)
		}
	})
}
