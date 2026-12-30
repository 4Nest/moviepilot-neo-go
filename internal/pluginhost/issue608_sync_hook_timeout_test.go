package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestToSDKSubscribeHookSnapshot_BestVersionTimeoutDays(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	cases := []struct {
		name            string
		inTimeout       *int
		wantNil         bool
		wantVal         int
		wantJSONPresent bool
		wantJSONSnippet string
	}{
		{
			name:            "nil_inherit_global",
			inTimeout:       nil,
			wantNil:         true,
			wantJSONPresent: false,
		},
		{
			name:            "zero_unlimited",
			inTimeout:       intPtr(0),
			wantNil:         false,
			wantVal:         0,
			wantJSONPresent: true,
			wantJSONSnippet: `"best_version_timeout_days":0`,
		},
		{
			name:            "positive_days",
			inTimeout:       intPtr(15),
			wantNil:         false,
			wantVal:         15,
			wantJSONPresent: true,
			wantJSONSnippet: `"best_version_timeout_days":15`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := domain.SubscribeHookSnapshot{
				SubscribeID:            42,
				Name:                   "Sample Series",
				Type:                   "电视剧",
				BestVersion:            true,
				BestVersionFull:        true,
				BestVersionTimeoutDays: tc.inTimeout,
				HoldForBestVersion:     true,
			}

			out := toSDKSubscribeHookSnapshot(in)

			if tc.wantNil {
				if out.BestVersionTimeoutDays != nil {
					t.Fatalf("expected nil BestVersionTimeoutDays, got %d", *out.BestVersionTimeoutDays)
				}
			} else {
				if out.BestVersionTimeoutDays == nil {
					t.Fatalf("expected non-nil BestVersionTimeoutDays=%d, got nil", tc.wantVal)
				}
				if *out.BestVersionTimeoutDays != tc.wantVal {
					t.Fatalf("expected BestVersionTimeoutDays=%d, got %d", tc.wantVal, *out.BestVersionTimeoutDays)
				}
				// 确认深拷贝隔离：输出指针与输入指针解耦，修改输入不会污染输出
				if out.BestVersionTimeoutDays == in.BestVersionTimeoutDays {
					t.Fatalf("BestVersionTimeoutDays pointer must be deep-copied, got shared pointer")
				}
				*in.BestVersionTimeoutDays = 999
				if *out.BestVersionTimeoutDays != tc.wantVal {
					t.Fatalf("mutating input affected output: want %d, got %d", tc.wantVal, *out.BestVersionTimeoutDays)
				}
			}

			raw, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("json.Marshal(out): %v", err)
			}
			jsonStr := string(raw)
			if tc.wantJSONPresent {
				if !strings.Contains(jsonStr, tc.wantJSONSnippet) {
					t.Fatalf("expected JSON to contain %s, got %s", tc.wantJSONSnippet, jsonStr)
				}
			} else if strings.Contains(jsonStr, `"best_version_timeout_days"`) {
				t.Fatalf("expected nil BestVersionTimeoutDays to be omitted in JSON, got %s", jsonStr)
			}

			var decoded pluginsdk.SubscribeLifecycleEventData
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			if tc.wantNil {
				if decoded.BestVersionTimeoutDays != nil {
					t.Fatalf("expected decoded BestVersionTimeoutDays=nil, got %d", *decoded.BestVersionTimeoutDays)
				}
			} else if decoded.BestVersionTimeoutDays == nil || *decoded.BestVersionTimeoutDays != tc.wantVal {
				t.Fatalf("expected decoded BestVersionTimeoutDays=%d, got %v", tc.wantVal, decoded.BestVersionTimeoutDays)
			}
		})
	}
}

func TestToSDKSubscribeHookSnapshot_SyncHooksCarryBestVersionTimeoutDays(t *testing.T) {
	ctx := context.Background()
	mgr := newPhase3TestManager(t, 200*time.Millisecond, 200*time.Millisecond)

	var (
		mu                   sync.Mutex
		gotCompletionTimeout *int
		gotRefreshTimeout    *int
		gotSelectionTimeout  *int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_internal/hook/subscribe-completion-check":
			var req pluginsdk.SubscribeCompletionCheckRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode completion_check: %v", err)
			}
			mu.Lock()
			gotCompletionTimeout = req.Subscribe.BestVersionTimeoutDays
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeCompletionCheckResponse{Cancel: false})
		case "/_internal/hook/subscribe-episodes-refresh":
			var req pluginsdk.SubscribeEpisodesRefreshRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode episodes_refresh: %v", err)
			}
			mu.Lock()
			gotRefreshTimeout = req.Subscribe.BestVersionTimeoutDays
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(pluginsdk.SubscribeEpisodesRefreshResponse{Override: false})
		case "/_internal/hook/resource-selection":
			var req pluginsdk.ResourceSelectionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode resource_selection: %v", err)
			}
			if req.Subscribe != nil {
				mu.Lock()
				gotSelectionTimeout = req.Subscribe.BestVersionTimeoutDays
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(pluginsdk.ResourceSelectionResponse{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	attachMockSyncHookPlugin(mgr, "timeout-probe", 10, []string{
		pluginsdk.HookSubscribeCompletionCheck,
		pluginsdk.HookSubscribeEpisodesRefresh,
		pluginsdk.HookResourceSelection,
	}, srv)

	zero := 0
	days15 := 15

	mgr.InvokeSubscribeCompletionCheck(ctx, domain.SubscribeCompletionCheckInput{
		Subscribe: domain.SubscribeHookSnapshot{
			SubscribeID:            101,
			Name:                   "Completion Case",
			BestVersion:            true,
			BestVersionTimeoutDays: &zero,
		},
	})
	mu.Lock()
	comp := gotCompletionTimeout
	mu.Unlock()
	if comp == nil || *comp != 0 {
		t.Fatalf("completion_check expected best_version_timeout_days=0, got %v", comp)
	}

	mgr.InvokeSubscribeEpisodesRefresh(ctx, domain.SubscribeEpisodesRefreshInput{
		Subscribe: domain.SubscribeHookSnapshot{
			SubscribeID:            102,
			Name:                   "Refresh Case",
			BestVersion:            true,
			BestVersionTimeoutDays: &days15,
		},
		TotalEpisode: 12,
	})
	mu.Lock()
	ref := gotRefreshTimeout
	mu.Unlock()
	if ref == nil || *ref != 15 {
		t.Fatalf("episodes_refresh expected best_version_timeout_days=15, got %v", ref)
	}

	mgr.InvokeResourceSelection(ctx, domain.ResourceSelectionHookInput{
		Subscribe: &domain.SubscribeHookSnapshot{
			SubscribeID:            103,
			Name:                   "Selection Case",
			BestVersion:            true,
			BestVersionTimeoutDays: nil,
		},
		Candidates: []domain.ResourceSelectionCandidate{
			{CandidateID: "c1", Title: "Candidate 1"},
		},
	})
	mu.Lock()
	sel := gotSelectionTimeout
	mu.Unlock()
	if sel != nil {
		t.Fatalf("resource_selection expected best_version_timeout_days=nil, got %d", *sel)
	}
}
