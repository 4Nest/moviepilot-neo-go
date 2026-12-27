package chain

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue444_EffectiveSubscribeSeasonAndHookSnapshot(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	cases := []struct {
		name        string
		sub         *SubscribeRecord
		wantInt     int
		wantPtr     *int
		wantS00Flag bool
	}{
		{
			name:        "nil_record",
			sub:         nil,
			wantInt:     0,
			wantPtr:     nil,
			wantS00Flag: false,
		},
		{
			name: "movie_default_zero",
			sub: &SubscribeRecord{
				Type:   domain.MediaTypeMovie,
				Season: 0,
			},
			wantInt:     0,
			wantPtr:     nil,
			wantS00Flag: false,
		},
		{
			name: "tv_default_season_zero_non_explicit",
			sub: &SubscribeRecord{
				Type:   domain.MediaTypeTV,
				Season: 0,
			},
			wantInt:     1,
			wantPtr:     intPtr(1),
			wantS00Flag: false,
		},
		{
			name: "tv_explicit_s00_note_flag",
			sub: &SubscribeRecord{
				Type:   domain.MediaTypeTV,
				Season: 0,
				Note:   map[string]any{"explicit_season_zero": true},
			},
			wantInt:     0,
			wantPtr:     intPtr(0),
			wantS00Flag: true,
		},
		{
			name: "tv_explicit_s00_special_season_flag",
			sub: &SubscribeRecord{
				Type:   domain.MediaTypeTV,
				Season: 0,
				Note:   map[string]any{"special_season": true},
			},
			wantInt:     0,
			wantPtr:     intPtr(0),
			wantS00Flag: true,
		},
		{
			name: "tv_explicit_s00_missing_episodes_key",
			sub: &SubscribeRecord{
				Type:            domain.MediaTypeTV,
				Season:          0,
				MissingEpisodes: map[string][]int{"0": {1}},
			},
			wantInt:     0,
			wantPtr:     intPtr(0),
			wantS00Flag: true,
		},
		{
			name: "tv_regular_season",
			sub: &SubscribeRecord{
				Type:   domain.MediaTypeTV,
				Season: 2,
			},
			wantInt:     2,
			wantPtr:     intPtr(2),
			wantS00Flag: false,
		},
		{
			name: "unknown_type_zero_season",
			sub: &SubscribeRecord{
				Type:   "",
				Season: 0,
			},
			wantInt:     1,
			wantPtr:     nil,
			wantS00Flag: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsExplicitSpecialSeason(tc.sub); got != tc.wantS00Flag {
				t.Fatalf("IsExplicitSpecialSeason=%v, want %v", got, tc.wantS00Flag)
			}
			if got := EffectiveSubscribeSeason(tc.sub); got != tc.wantInt {
				t.Fatalf("EffectiveSubscribeSeason=%d, want %d", got, tc.wantInt)
			}
			gotPtr := EffectiveSubscribeSeasonPtr(tc.sub)
			if tc.wantPtr == nil {
				if gotPtr != nil {
					t.Fatalf("EffectiveSubscribeSeasonPtr=%d, want nil", *gotPtr)
				}
			} else {
				if gotPtr == nil || *gotPtr != *tc.wantPtr {
					t.Fatalf("EffectiveSubscribeSeasonPtr=%v, want &%d", gotPtr, *tc.wantPtr)
				}
			}
			// 同步验证 buildSubscribeHookSnapshot 与 EffectiveSubscribeSeasonPtr 完全一致
			snap := buildSubscribeHookSnapshot(tc.sub)
			if tc.wantPtr == nil {
				if snap.Season != nil {
					t.Fatalf("buildSubscribeHookSnapshot.Season=%d, want nil", *snap.Season)
				}
			} else {
				if snap.Season == nil || *snap.Season != *tc.wantPtr {
					t.Fatalf("buildSubscribeHookSnapshot.Season=%v, want &%d", snap.Season, *tc.wantPtr)
				}
			}
		})
	}
}
