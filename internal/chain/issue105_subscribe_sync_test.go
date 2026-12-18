package chain

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type issue105StaticChecker struct {
	presence LibraryPresence
}

func (c *issue105StaticChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	return c.presence, nil
}

func TestIssue105SubscribeSearchSyncsPartialCoveredProgress(t *testing.T) {
	ctx := context.Background()
	sb := newSubscribeSandbox(t)
	sb.chain.deps.LibraryChecker = &issue105StaticChecker{
		presence: LibraryPresence{
			SeasonEpisodes: map[int][]int{1: {1}},
		},
	}

	subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "Sample Drama",
		Type:         domain.MediaTypeTV,
		TMDBID:       77001,
		Season:       1,
		TotalEpisode: 18,
		LackEpisode:  18,
		StartEpisode: 1,
		State:        SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatal(err)
	}

	round, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "schedule", []indexer.SearchResultItem{
		mkCand("Sample.Drama.S01E01.1080p.WEB-DL.H264-TestGroup", "e1_cand", &domain.ParsedMedia{
			BeginSeason:  ptrInt(1),
			BeginEpisode: ptrInt(1),
			ResourcePix:  "1080p",
			ResourceType: "WEB-DL",
		}),
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.CoveredExisting != 1 {
		t.Fatalf("CoveredExisting = %d, want 1", round.CoveredExisting)
	}

	persisted, err := sb.repo.GetSubscribe(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.LackEpisode != 17 {
		t.Fatalf("持久化 LackEpisode = %d, want 17", persisted.LackEpisode)
	}
	if len(persisted.CompletedEpisodes) != 1 || persisted.CompletedEpisodes[0] != 1 {
		t.Fatalf("持久化 CompletedEpisodes = %v, want [1]", persisted.CompletedEpisodes)
	}
}
