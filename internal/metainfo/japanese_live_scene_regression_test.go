package metainfo

import (
	"context"
	"strings"
	"testing"
)

func TestJapaneseLiveDotSceneTruncationAndYear(t *testing.T) {
	eng := NewEngine(ParseOptions{})
	raw := "オルケリア 1st LIVE「PRINCESS RESONANCE」LIVE.2026.1080i.BluRay.Remux.AVC.FLAC.2.0-LIVE@ADE.mkv"
	pm, err := eng.Parse(context.Background(), raw, "", nil, true)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if pm.Year != "2026" {
		t.Fatalf("Year = %q, want 2026 (title=%q)", pm.Year, pm.Title)
	}
	if pm.ResourcePix != "1080i" {
		t.Fatalf("ResourcePix = %q, want 1080i", pm.ResourcePix)
	}
	if pm.ResourceType != "BluRay REMUX" {
		t.Fatalf("ResourceType = %q, want BluRay REMUX", pm.ResourceType)
	}
	if pm.VideoEncode != "AVC" {
		t.Fatalf("VideoEncode = %q, want AVC", pm.VideoEncode)
	}
	if pm.AudioEncode != "FLAC 2.0" {
		t.Fatalf("AudioEncode = %q, want FLAC 2.0", pm.AudioEncode)
	}
	if pm.ResourceTeam != "ADE" {
		t.Fatalf("ResourceTeam = %q, want ADE", pm.ResourceTeam)
	}
	for _, leak := range []string{"1080i", "BluRay", "Bluray", "Remux", "AVC", "FLAC", "2026"} {
		if strings.Contains(pm.Title, leak) {
			t.Fatalf("Title leaked tech/year token %q: %q", leak, pm.Title)
		}
	}
	if !strings.Contains(pm.Title, "オルケリア") {
		t.Fatalf("Title lost primary Japanese name: %q", pm.Title)
	}
}
