package notify

import (
	"strings"
	"testing"
)

func TestBuildRichHTMLCard_MultilineCommentValueNotDropped(t *testing.T) {
	text := strings.Join([]string{
		"站点：观众",
		"标题：新评论",
		"发件人：系统",
		"时间：2026-12-29 09:34:38",
		"内容：你发布的种子收到了新评论 Signal S02 2026 1080p AMZN WEB-DL H264 DDP2.0-BiVerse@ADWeb.",
		"",
		"评论者：zcan",
		"评论内容：",
		"感谢压制分享！",
		"画质非常清晰。",
	}, "\n")

	card := BuildRichHTMLCard("📩 站点站内信：观众", text, RichRenderOptions{AllowExtended: true})
	if strings.Contains(card, ">-<") {
		t.Fatalf("评论内容续行不应渲染为占位符 '-': %s", card)
	}
	if !strings.Contains(card, "感谢压制分享！") || !strings.Contains(card, "画质非常清晰。") {
		t.Fatalf("多行评论正文被丢弃: %s", card)
	}
}
