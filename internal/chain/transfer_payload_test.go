package chain

import (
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
