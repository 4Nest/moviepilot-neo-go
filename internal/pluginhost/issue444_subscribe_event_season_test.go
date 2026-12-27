package pluginhost

import (
	"encoding/json"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue444_SubscribeEventSeasonMatchesEffectiveContract(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	intPtr := func(v int) *int { return &v }

	cases := []struct {
		name       string
		evType     domain.EventType
		payload    map[string]any
		wantSeason *int
	}{
		{
			name:   "tv_default_season_omitted_from_record_omitempty",
			evType: domain.EventSubscribeAdded,
			payload: map[string]any{
				"id":   int64(4441),
				"name": "默认季剧集",
				"type": "电视剧",
			},
			wantSeason: intPtr(1),
		},
		{
			name:   "tv_default_season_raw_zero_without_explicit_marker",
			evType: domain.EventSubscribeModified,
			payload: map[string]any{
				"subscribe_id": int64(4442),
				"subscribe_info": map[string]any{
					"id":     int64(4442),
					"name":   "默认季剧集原始零",
					"type":   "电视剧",
					"season": 0,
				},
			},
			wantSeason: intPtr(1),
		},
		{
			name:   "tv_explicit_s00_via_explicit_season_zero_note",
			evType: domain.EventSubscribeAdded,
			payload: map[string]any{
				"id":   int64(4443),
				"name": "特别篇A",
				"type": "电视剧",
				"note": map[string]any{"explicit_season_zero": true},
			},
			wantSeason: intPtr(0),
		},
		{
			name:   "tv_explicit_s00_via_special_season_note",
			evType: domain.EventSubscribeComplete,
			payload: map[string]any{
				"id":   int64(4444),
				"name": "特别篇B",
				"type": "电视剧",
				"note": map[string]any{"special_season": true},
			},
			wantSeason: intPtr(0),
		},
		{
			name:   "tv_explicit_s00_via_missing_episodes_zero_key",
			evType: domain.EventSubscribeModified,
			payload: map[string]any{
				"subscribe_id": int64(4445),
				"subscribe_info": map[string]any{
					"id":               int64(4445),
					"name":             "特别篇C",
					"type":             "电视剧",
					"missing_episodes": map[string]any{"0": []int{1, 2}},
				},
			},
			wantSeason: intPtr(0),
		},
		{
			name:   "tv_regular_season",
			evType: domain.EventSubscribeAdded,
			payload: map[string]any{
				"id":     int64(4446),
				"name":   "常规季剧集",
				"type":   "电视剧",
				"season": 3,
			},
			wantSeason: intPtr(3),
		},
		{
			name:   "movie_with_zero_season_omits_season",
			evType: domain.EventSubscribeAdded,
			payload: map[string]any{
				"id":     int64(4447),
				"name":   "示例电影",
				"type":   "电影",
				"season": 0,
			},
			wantSeason: nil,
		},
		{
			name:   "minimal_deleted_payload_without_type_stays_nil",
			evType: domain.EventSubscribeDeleted,
			payload: map[string]any{
				"subscribe_id": int64(4448),
			},
			wantSeason: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := mgr.convertDomainEvent(domain.Event{
				ID:      "ev-444-" + tc.name,
				Type:    tc.evType,
				Payload: tc.payload,
			})
			if !ok {
				t.Fatalf("convertDomainEvent(%s) 应返回 true", tc.evType)
			}
			raw, err := json.Marshal(ev.Payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			var dto pluginsdk.SubscribeLifecycleEventData
			if err := json.Unmarshal(raw, &dto); err != nil {
				t.Fatalf("unmarshal SubscribeLifecycleEventData: %v", err)
			}
			if tc.wantSeason == nil {
				if dto.Season != nil {
					t.Fatalf("Season=%d, want nil (raw=%s)", *dto.Season, string(raw))
				}
				if _, exists := ev.Payload["season"]; exists {
					t.Fatalf("Season 为 nil 时 JSON 不应包含 season 键: %s", string(raw))
				}
			} else {
				if dto.Season == nil || *dto.Season != *tc.wantSeason {
					t.Fatalf("Season=%v, want &%d (raw=%s)", dto.Season, *tc.wantSeason, string(raw))
				}
			}
		})
	}

	t.Run("subscribe_matched_movie_strips_zero_season", func(t *testing.T) {
		ev, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-444-matched-movie",
			Type: domain.EventSubscribeMatched,
			Payload: map[string]any{
				"subscribe_id":  int64(4449),
				"title":         "示例电影",
				"media_type":    "电影",
				"season":        0,
				"torrent_title": "Sample.Movie.2026.1080p",
			},
		})
		if !ok {
			t.Fatal("convertDomainEvent(subscribe.matched) 应返回 true")
		}
		raw, _ := json.Marshal(ev.Payload)
		var dto pluginsdk.SubscribeMatchedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatal(err)
		}
		if dto.Season != nil {
			t.Fatalf("电影 subscribe.matched Season=%d, want nil", *dto.Season)
		}
	})
}
