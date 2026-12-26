package chain

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBuildTransferCompletePayload_ResourceEffectAndTerm(t *testing.T) {
	rel, err := domain.NewMediaRelPath("TV/Sample (2026)/Season 01/Sample - S01E01.mkv")
	if err != nil {
		t.Fatalf("构造相对路径失败: %v", err)
	}

	withEffect := buildTransferCompletePayload(TransferTask{
		Parsed: &domain.ParsedMedia{
			ResourcePix:    "2160p",
			ResourceType:   "WEB-DL",
			VideoEncode:    "H265",
			ResourceEffect: "DV",
			AudioEncode:    "DDP 5.1",
			WebSource:      "TX",
		},
	}, &TransferOutcome{TransferID: 1}, rel)
	if withEffect.ResourceTerm != "2160p WEB-DL H265 DV DDP 5.1" {
		t.Fatalf("带特效 ResourceTerm 错误: got=%q", withEffect.ResourceTerm)
	}
	if withEffect.ResourceEffect != "DV" {
		t.Fatalf("ResourceEffect 未透传: got=%q", withEffect.ResourceEffect)
	}

	withoutEffect := buildTransferCompletePayload(TransferTask{
		Parsed: &domain.ParsedMedia{
			ResourcePix:  "1080p",
			ResourceType: "BluRay",
			VideoEncode:  "HEVC",
			AudioEncode:  "FLAC 2.0",
		},
	}, &TransferOutcome{TransferID: 2}, rel)
	if withoutEffect.ResourceTerm != "1080p BluRay HEVC FLAC 2.0" {
		t.Fatalf("无特效 ResourceTerm 应与原格式完全一致: got=%q", withoutEffect.ResourceTerm)
	}
	if withoutEffect.ResourceEffect != "" {
		t.Fatalf("无特效 ResourceEffect 应为空: got=%q", withoutEffect.ResourceEffect)
	}
}
