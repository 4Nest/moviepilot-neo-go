package chain

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
)

func TestIssue245_Batch2_ExistingMediaBaselinePassesRequireFreeleech(t *testing.T) {
	ctx := context.Background()
	eng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "free-upgrade",
			Enabled: true,
			L1: domain.L1HardGates{
				RequireFreeleech: true,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p", Resolutions: []string{"1080p"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "free", Label: "免费", Feature: "freeleech", Weight: 15},
			},
		},
	})
	sc := NewSubscribeChain(SubscribeChainDeps{
		StrmStore: &countingStrmStore{},
		Filter:    eng,
	})
	sub := &SubscribeRecord{
		ID:               1,
		Name:             "Sample.Show",
		FilterGroups:     []string{"free-upgrade"},
		ExistingRelPaths: map[int]string{1: "Sample.Show/Season 01/Sample.Show.S01E01.1080p.WEB-DL.mkv"},
	}

	enc, dec, usedReal := sc.evaluateExistingMediaBaselineDetailForVersion(ctx, sub, "", "free-upgrade", 1)
	if !usedReal || dec == nil || !dec.Passed || enc <= 0 {
		t.Fatalf("本地洗版基线在 RequireFreeleech 规则组下必须放行并算出真实基线, usedReal=%v enc=%d dec=%+v", usedReal, enc, dec)
	}
}
