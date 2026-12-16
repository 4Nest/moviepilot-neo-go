package filter

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBug229_CustomSizeRangeStrictOperators(t *testing.T) {
	const oneGiB = int64(1024 * 1024 * 1024)
	const oneMiB = int64(1024 * 1024)

	cases := []struct {
		name      string
		sizeRange string
		sizeBytes int64
		episodes  []int
		wantPass  bool
	}{
		{name: "strict_gt_rejects_exact_boundary", sizeRange: ">5", sizeBytes: 5 * oneGiB, wantPass: false},
		{name: "strict_gt_accepts_above_boundary", sizeRange: ">5", sizeBytes: 5*oneGiB + oneMiB, wantPass: true},
		{name: "strict_gt_rejects_below_boundary", sizeRange: ">5", sizeBytes: 5*oneGiB - oneMiB, wantPass: false},
		{name: "ge_accepts_exact_boundary", sizeRange: ">=5", sizeBytes: 5 * oneGiB, wantPass: true},
		{name: "ge_rejects_below_boundary", sizeRange: ">=5", sizeBytes: 5*oneGiB - oneMiB, wantPass: false},
		{name: "strict_lt_rejects_exact_boundary", sizeRange: "<5", sizeBytes: 5 * oneGiB, wantPass: false},
		{name: "strict_lt_accepts_below_boundary", sizeRange: "<5", sizeBytes: 5*oneGiB - oneMiB, wantPass: true},
		{name: "strict_lt_rejects_above_boundary", sizeRange: "<5", sizeBytes: 5*oneGiB + oneMiB, wantPass: false},
		{name: "le_accepts_exact_boundary", sizeRange: "<=5", sizeBytes: 5 * oneGiB, wantPass: true},
		{name: "le_rejects_above_boundary", sizeRange: "<=5", sizeBytes: 5*oneGiB + oneMiB, wantPass: false},
		{name: "strict_gt_per_episode_exact_boundary", sizeRange: ">2GB", sizeBytes: 4 * oneGiB, episodes: []int{1, 2}, wantPass: false},
		{name: "strict_lt_per_episode_exact_boundary", sizeRange: "<2GB", sizeBytes: 4 * oneGiB, episodes: []int{1, 2}, wantPass: false},
		{name: "closed_range_accepts_both_boundaries_low", sizeRange: "5-10", sizeBytes: 5 * oneGiB, wantPass: true},
		{name: "closed_range_accepts_both_boundaries_high", sizeRange: "5-10", sizeBytes: 10 * oneGiB, wantPass: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := NewEngine([]domain.StructuredFilterProfile{
				{
					Name:    "size-profile",
					Enabled: true,
					L1: domain.L1HardGates{
						IncludeRuleIDs: []string{"SIZE"},
					},
					L2Tiers: []domain.L2QualityTier{{Name: "All"}},
				},
			})
			eng.SetCustomRules([]domain.CustomFilterRule{
				{ID: "SIZE", Name: "体积门槛", SizeRange: tc.sizeRange},
			})

			var parsed *domain.ParsedMedia
			if len(tc.episodes) > 0 {
				parsed = &domain.ParsedMedia{Title: "Demo", EpisodeList: tc.episodes}
			} else {
				parsed = &domain.ParsedMedia{Title: "Demo"}
			}
			tor := &domain.TorrentInfo{Title: "Demo.2024.1080p.WEB-DL.mkv", Size: tc.sizeBytes}

			dec, err := eng.Evaluate(context.Background(), "size-profile", parsed, tor)
			if err != nil {
				t.Fatalf("Evaluate 返回错误: %v", err)
			}
			if dec.Passed != tc.wantPass {
				t.Fatalf("size_range=%q size=%d eps=%v: passed=%v, want %v (reason=%q)",
					tc.sizeRange, tc.sizeBytes, tc.episodes, dec.Passed, tc.wantPass, dec.RejectReason)
			}
		})
	}
}
