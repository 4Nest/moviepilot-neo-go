package metainfo

import (
	"testing"
)

func TestRecC13_ReDoSGuardBlocksNestedAndRepeatChainsInIdentifiersAndGroups(t *testing.T) {
	malicious := []string{
		`((a)+)+$`,
		`(?=a)a+a+a+a+a+a+a+!`,
		`a+a+a+a+a+a+b`,
	}
	for _, pat := range malicious {
		if !hasOverlayReDoSRisk(pat) {
			t.Fatalf("expected hasOverlayReDoSRisk(%q) == true", pat)
		}
	}
	// 确认恶意制作组正则不会被编译进 customRegex
	m := buildReleaseGroupMatcher([]string{`(?=((a)+)+)x`})
	if len(m.customRegex) != 0 {
		t.Fatalf("expected ReDoS custom release group regex rejected, got %d", len(m.customRegex))
	}
}

func TestRecC16_SubtitleEnglishSxxEyyBlockedOnMainSeasonConflict(t *testing.T) {
	pm := ParseTitle("Show.Name.S01.1080p.WEB-DL.H265-GRP", "精彩回顾 S02E05 中文字幕")
	if pm.BeginSeason == nil || *pm.BeginSeason != 1 {
		t.Fatalf("expected main BeginSeason=1, got %v", pm.BeginSeason)
	}
	if pm.BeginEpisode != nil && *pm.BeginEpisode == 5 {
		t.Fatalf("cross-season subtitle S02E05 must not inject BeginEpisode=5 into S01 pack: %+v", pm)
	}
}

func TestRecC17_DoubleNegationDoesNotStripMainPositiveFeatures(t *testing.T) {
	pm := ParseTitle("Movie.2025.2160p.WEB-DL.DV.H265-GRP", "并非无DV | 不是没有中字")
	if pm.Negated.NoDV {
		t.Fatalf("double negation '并非无DV' must not set Negated.NoDV=true")
	}
	if pm.Negated.NoChineseSub {
		t.Fatalf("double negation '不是没有中字' must not set Negated.NoChineseSub=true")
	}
	if pm.ResourceEffect == "" {
		t.Fatalf("double negation must not strip positive DV from ResourceEffect")
	}
}
