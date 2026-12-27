package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestIssue437_SubscribeItemPriorityJSONAndOmitEmpty(t *testing.T) {
	t.Run("empty_priority_and_version_progress_omitted", func(t *testing.T) {
		item := SubscribeItem{
			ID:   43701,
			Name: "空优先级电影",
			Type: "电影",
		}
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal empty SubscribeItem: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal map: %v", err)
		}
		for _, key := range []string{"current_priority", "episode_priority", "version_progress"} {
			if _, exists := m[key]; exists {
				t.Fatalf("空值字段 %q 应被 omitempty 省略，实际 JSON=%s", key, string(raw))
			}
		}
	})

	t.Run("movie_tv_and_multiversion_roundtrip", func(t *testing.T) {
		s1 := 1
		item := SubscribeItem{
			ID:                           43702,
			Name:                         "多版本优先级剧集",
			Type:                         "电视剧",
			Season:                       &s1,
			BestVersion:                  true,
			BestVersionSatisfied:         false,
			BestVersionSatisfiedEpisodes: []int{2},
			CurrentPriority:              200,
			EpisodePriority: map[string]int{
				"1": 100,
				"2": 200,
			},
			VersionProgress: map[string]SubscribeVersionProgress{
				"v1080": {
					CurrentPriority:              200,
					EpisodePriority:              map[string]int{"1": 100, "2": 200},
					CompletedEpisodes:            []int{1, 2},
					MissingEpisodes:              []int{3},
					LackEpisode:                  1,
					Completed:                    false,
					State:                        "R",
					BestVersionSatisfied:         false,
					BestVersionSatisfiedEpisodes: []int{2},
				},
				"v4k": {
					CurrentPriority:              3499,
					EpisodePriority:              map[string]int{"1": 3499, "2": 3499, "3": 3499},
					CompletedEpisodes:            []int{1, 2, 3},
					LackEpisode:                  0,
					Completed:                    true,
					State:                        "H",
					BestVersionSatisfied:         true,
					BestVersionSatisfiedEpisodes: []int{1, 2, 3},
				},
			},
		}

		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal SubscribeItem: %v", err)
		}
		if strings.Contains(string(raw), "existing_rel_paths") {
			t.Fatalf("SubscribeItem JSON 不应包含 existing_rel_paths: %s", string(raw))
		}

		var got SubscribeItem
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal SubscribeItem: %v", err)
		}
		if got.CurrentPriority != 200 {
			t.Fatalf("CurrentPriority=%d, want 200", got.CurrentPriority)
		}
		if !reflect.DeepEqual(got.EpisodePriority, map[string]int{"1": 100, "2": 200}) {
			t.Fatalf("EpisodePriority=%+v, want {1:100 2:200}", got.EpisodePriority)
		}
		if len(got.VersionProgress) != 2 {
			t.Fatalf("VersionProgress len=%d, want 2", len(got.VersionProgress))
		}
		if !reflect.DeepEqual(got.VersionProgress["v1080"], item.VersionProgress["v1080"]) {
			t.Fatalf("v1080 mismatch:\ngot =%+v\nwant=%+v", got.VersionProgress["v1080"], item.VersionProgress["v1080"])
		}
		if !reflect.DeepEqual(got.VersionProgress["v4k"], item.VersionProgress["v4k"]) {
			t.Fatalf("v4k mismatch:\ngot =%+v\nwant=%+v", got.VersionProgress["v4k"], item.VersionProgress["v4k"])
		}
	})
}

func TestIssue437_HostClientListAndGetSubscribePriorityRoundTrip(t *testing.T) {
	movieItem := SubscribeItem{
		ID:              43710,
		Name:            "示例单版本电影",
		Type:            "电影",
		CurrentPriority: 200,
	}
	s1 := 1
	tvItem := SubscribeItem{
		ID:              43711,
		Name:            "示例多版本剧集",
		Type:            "电视剧",
		Season:          &s1,
		CurrentPriority: 200,
		EpisodePriority: map[string]int{"1": 100, "2": 200},
		VersionProgress: map[string]SubscribeVersionProgress{
			"v1": {
				CurrentPriority:              100,
				EpisodePriority:              map[string]int{"1": 100},
				CompletedEpisodes:            []int{1},
				MissingEpisodes:              []int{2},
				LackEpisode:                  1,
				State:                        "R",
				BestVersionSatisfied:         false,
				BestVersionSatisfiedEpisodes: nil,
			},
			"v2": {
				CurrentPriority:              200,
				EpisodePriority:              map[string]int{"1": 200, "2": 200},
				CompletedEpisodes:            []int{1, 2},
				Completed:                    true,
				State:                        "H",
				BestVersionSatisfied:         true,
				BestVersionSatisfiedEpisodes: []int{1, 2},
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/subscribes", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []SubscribeItem{movieItem, tvItem},
		})
	})
	mux.HandleFunc("/host/v1/subscribes/43710", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(movieItem)
	})
	mux.HandleFunc("/host/v1/subscribes/43711", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(tvItem)
	})

	sock, cleanup := startMockHostUDS(t, mux)
	defer cleanup()
	cli := NewHostClient(sock, "test-token-437")
	ctx := context.Background()

	list, err := cli.ListSubscribes(ctx, "")
	if err != nil {
		t.Fatalf("ListSubscribes failed: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListSubscribes len=%d, want 2", len(list))
	}
	if list[0].CurrentPriority != 200 || list[0].EpisodePriority != nil || list[0].VersionProgress != nil {
		t.Fatalf("电影摘要反序列化异常: %+v", list[0])
	}
	if list[1].CurrentPriority != 200 ||
		!reflect.DeepEqual(list[1].EpisodePriority, map[string]int{"1": 100, "2": 200}) ||
		!reflect.DeepEqual(list[1].VersionProgress, tvItem.VersionProgress) {
		t.Fatalf("多版本剧集摘要反序列化异常: %+v", list[1])
	}

	gotMovie, err := cli.GetSubscribe(ctx, 43710)
	if err != nil || gotMovie == nil {
		t.Fatalf("GetSubscribe(43710) failed: got=%+v err=%v", gotMovie, err)
	}
	if gotMovie.CurrentPriority != 200 || gotMovie.EpisodePriority != nil || gotMovie.VersionProgress != nil {
		t.Fatalf("GetSubscribe 电影字段异常: %+v", gotMovie)
	}

	gotTV, err := cli.GetSubscribe(ctx, 43711)
	if err != nil || gotTV == nil {
		t.Fatalf("GetSubscribe(43711) failed: got=%+v err=%v", gotTV, err)
	}
	if !reflect.DeepEqual(gotTV.EpisodePriority, map[string]int{"1": 100, "2": 200}) ||
		!reflect.DeepEqual(gotTV.VersionProgress, tvItem.VersionProgress) {
		t.Fatalf("GetSubscribe 多版本剧集字段异常: %+v", gotTV)
	}
}
