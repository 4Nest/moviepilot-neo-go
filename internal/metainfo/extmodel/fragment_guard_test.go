package extmodel

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMergePredictionBlocksTruncatedKanaFragment(t *testing.T) {
	pm := &domain.ParsedMedia{
		OrgString: "オルケリア 1st LIVE「PRINCESS RESONANCE」LIVE.2026.1080i.BluRay.Remux.AVC.FLAC.2.0-LIVE@ADE.mkv",
		Title:     "オルケリア 1st LIVE「PRINCESS RESONANCE」LIVE",
		ENName:    "オルケリア 1st LIVE「PRINCESS RESONANCE」LIVE",
		JPName:    "オルケリア 1st LIVE「PRINCESS RESONANCE」LIVE",
	}
	pred := &Prediction{
		Protocol:   "tslm_v2",
		Confidence: 0.95,
		Entities: []EntitySpan{
			{Label: "TITLE_CN", Text: "オ", Start: 0, End: 1, Confidence: 0.96, Source: "title"},
			{Label: "TITLE", Text: "オ", Start: 0, End: 1, Confidence: 0.96, Source: "title"},
			{Label: "YEAR", Text: "2026", Start: 40, End: 44, Confidence: 0.99, Source: "title"},
		},
	}
	mergePredictionIntoMedia(pm, pred, true)
	if pm.Title == "オ" || pm.CNName == "オ" || pm.ENName == "オ" {
		t.Fatalf("truncated katakana fragment overwrote title: title=%q cn=%q en=%q", pm.Title, pm.CNName, pm.ENName)
	}
	if pm.Year != "2026" {
		t.Fatalf("Year = %q, want 2026", pm.Year)
	}

	// 合法独立单字片名仍应正常允许合并
	singleCharFilm := &domain.ParsedMedia{
		OrgString: "影.2018.1080p.BluRay.x264.mkv",
	}
	mergePredictionIntoMedia(singleCharFilm, &Prediction{
		Protocol:   "tslm_v2",
		Confidence: 0.95,
		Entities: []EntitySpan{
			{Label: "TITLE_CN", Text: "影", Start: 0, End: 1, Confidence: 0.96, Source: "title"},
		},
	}, true)
	if singleCharFilm.Title != "影" || singleCharFilm.CNName != "影" {
		t.Fatalf("legitimate single-char film title rejected: title=%q cn=%q", singleCharFilm.Title, singleCharFilm.CNName)
	}
}
