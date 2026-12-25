package metadata

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestSingleCharKeywordDoesNotPrefixMatchLongTitle(t *testing.T) {
	odyssey := DiscoverItem{
		TMDBID:        1368337,
		Type:          domain.MediaTypeMovie,
		Title:         "奥德赛",
		OriginalTitle: "オデュッセイア",
		Year:          "2026",
		VoteCount:     120,
		PosterPath:    "/odyssey.jpg",
	}
	_, titleScore := scoreDiscoverCandidateWithRawKeywords(
		odyssey,
		[]string{"オ"},
		[]string{"オデュッセイア"},
		2026,
		domain.MediaTypeMovie,
		0,
		0,
	)
	if titleScore >= 5 {
		t.Fatalf("single-char keyword 'オ' must not prefix-match long title 'オデュッセイア', got titleScore=%.2f", titleScore)
	}

	// 精确相等的合法单字片名仍得满分 20
	shadow := DiscoverItem{
		TMDBID:        463319,
		Type:          domain.MediaTypeMovie,
		Title:         "影",
		OriginalTitle: "影",
		Year:          "2018",
		VoteCount:     500,
	}
	_, exactScore := scoreDiscoverCandidateWithRawKeywords(
		shadow,
		[]string{"影"},
		nil,
		2018,
		domain.MediaTypeMovie,
		0,
		0,
	)
	if exactScore < 20 {
		t.Fatalf("exact single-char title '影' should score 20, got %.2f", exactScore)
	}
}
