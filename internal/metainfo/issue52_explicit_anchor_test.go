package metainfo

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue52ExplicitAnchorPreservedAcrossSubsequentRules(t *testing.T) {
	in := "[WOLF][Koroshiiya San][01][GB][720P].mp4"
	rules := []string{
		`Koroshiiya San => 限制级杀手.{[tmdbid=79056;type=tv]}`,
		`\[WOLF\] => [WOLF字幕组]`,
		`(?<=[\[【].*?(?:组|組|sub|S(?:UB|ub|tudio)|Raw(?:|s)|社)[\]】])(?:(?:\[|【|★|)\d{1,2}月新番(?:\]|】|★|)|)[\[【](.*?)[\]】] => \1`,
	}

	r := ApplyOverlay(in, rules, nil)
	if r.Anchor.TMDBID == nil || *r.Anchor.TMDBID != 79056 {
		t.Fatalf("Anchor.TMDBID = %v, want 79056 (PreparedText=%q, Warnings=%v)", r.Anchor.TMDBID, r.PreparedText, r.Warnings)
	}
	if r.Anchor.MediaType != domain.MediaTypeTV {
		t.Fatalf("Anchor.MediaType = %q, want %q", r.Anchor.MediaType, domain.MediaTypeTV)
	}
	if strings.Contains(r.PreparedText, "tmdbid=") {
		t.Fatalf("PreparedText still contains anchor residue: %q", r.PreparedText)
	}
	wantPrepared := "[WOLF字幕组]限制级杀手. [01][GB][720P].mp4"
	if r.PreparedText != wantPrepared {
		t.Fatalf("PreparedText = %q, want %q", r.PreparedText, wantPrepared)
	}
	if len(r.Warnings) != 0 {
		t.Fatalf("unexpected Warnings: %v", r.Warnings)
	}

	eng := NewEngine(ParseOptions{CustomIdentifiers: rules})
	pm, err := eng.ParseWithLabels(context.Background(), in, "", nil)
	if err != nil {
		t.Fatalf("ParseWithLabels error: %v", err)
	}
	if pm.ExplicitTMDBID == nil || *pm.ExplicitTMDBID != 79056 {
		t.Fatalf("pm.ExplicitTMDBID = %v, want 79056 (title=%q)", pm.ExplicitTMDBID, pm.Title)
	}
	if strings.Contains(strings.ToLower(pm.Title), "tmdbid") {
		t.Fatalf("pm.Title leaked anchor residue: %q", pm.Title)
	}
}

func TestIssue52MultiRuleAnchorMergePriority(t *testing.T) {
	// 规则 1 先命中并注入 TMDBID=111 与 type=tv；规则 2 后命中并注入 TMDBID=222 与 s=2
	// 期望：先命中规则优先保留 TMDBID=111、type=tv，同时互补合并 BeginSeason=2，且后续括号剥离不破坏锚点
	in := "[SubGroup][ShowA][ArcB][05].mkv"
	rules := []string{
		`ShowA => 剧集A.{[tmdbid=111;type=tv]}`,
		`ArcB => 篇章B.{[tmdbid=222;s=2]}`,
		`(?<=[\[【].*?Group[\]】])[\[【](.*?)[\]】] => \1`,
	}

	r := ApplyOverlay(in, rules, nil)
	if r.Anchor.TMDBID == nil || *r.Anchor.TMDBID != 111 {
		t.Fatalf("Anchor.TMDBID = %v, want 111", r.Anchor.TMDBID)
	}
	if r.Anchor.MediaType != domain.MediaTypeTV {
		t.Fatalf("Anchor.MediaType = %q, want %q", r.Anchor.MediaType, domain.MediaTypeTV)
	}
	if r.Anchor.BeginSeason == nil || *r.Anchor.BeginSeason != 2 {
		t.Fatalf("Anchor.BeginSeason = %v, want 2", r.Anchor.BeginSeason)
	}
	if strings.Contains(r.PreparedText, "tmdbid=") || strings.Contains(r.PreparedText, "{[") {
		t.Fatalf("PreparedText still contains anchor residue: %q", r.PreparedText)
	}

	// 入口原文本身已有锚点时，入口锚点优先，规则锚点仅补全缺失字段
	r2 := ApplyOverlay("[SubGroup][ShowA][05] {[tmdbid=999]}.mkv", rules, nil)
	if r2.Anchor.TMDBID == nil || *r2.Anchor.TMDBID != 999 {
		t.Fatalf("entry Anchor.TMDBID = %v, want 999", r2.Anchor.TMDBID)
	}
	if r2.Anchor.MediaType != domain.MediaTypeTV {
		t.Fatalf("merged Anchor.MediaType = %q, want %q", r2.Anchor.MediaType, domain.MediaTypeTV)
	}
}

func TestIssue52BrokenAnchorWarnings(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		rules    []string
		wantWarn bool
	}{
		{
			name:     "unclosed_braced_tmdbid_no_rules",
			input:    "限制级杀手.{[tmdbid=79056;type=tv}[01].mp4",
			wantWarn: true,
		},
		{
			name:     "invalid_tmdbid_value",
			input:    "限制级杀手.{[tmdbid=abc]}[01].mp4",
			wantWarn: true,
		},
		{
			name:     "unclosed_braced_season_episode",
			input:    "剧集.{[s=1;e=2}[01].mp4",
			wantWarn: true,
		},
		{
			name:     "bare_tmdbid_residue",
			input:    "限制级杀手.tmdbid=79056;type=tv}[01].mp4",
			wantWarn: true,
		},
		{
			name:     "broken_after_prefilter_bypass",
			input:    "限制级杀手.{[tmdbid=79056;type=tv}[01].mp4",
			rules:    []string{`UnrelatedRule => Something`},
			wantWarn: true,
		},
		{
			name:     "normal_tmdb_word_no_false_positive",
			input:    "TMDB Top 100 Movie 2024 1080p.mkv",
			wantWarn: false,
		},
		{
			name:     "normal_identifier_prefix_no_false_positive",
			input:    "Show mytmdbid=1 1080p.mkv",
			wantWarn: false,
		},
		{
			name:     "non_anchor_braced_bracket_no_false_positive",
			input:    "[WOLF] Test {[something]} 2024.mkv",
			wantWarn: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := ApplyOverlay(tc.input, tc.rules, nil)
			hasWarn := len(r.Warnings) > 0
			if hasWarn != tc.wantWarn {
				t.Fatalf("Warnings = %v (hasWarn=%v), wantWarn=%v", r.Warnings, hasWarn, tc.wantWarn)
			}
		})
	}
}
