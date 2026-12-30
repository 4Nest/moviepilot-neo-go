package chain

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

func seedIssue607LeaseAndRSSCache(sc *SubscribeChain, subID int64) {
	now := time.Now().UTC()
	sc.leaseMu.Lock()
	sc.leases[EpisodeLeaseKey{
		SubscribeID: subID,
		Season:      1,
		Episode:     1,
	}] = &InFlightEpisodeLease{
		Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1},
		DownloadHash: "issue607hash0000000000000000000000000001",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}
	sc.leaseMu.Unlock()

	sc.rssMu.Lock()
	key := rssSeenKey{subID: subID, fp: "issue607-rss-fp"}
	sc.rssSeenMap[key] = now.Add(time.Hour)
	sc.rssSeenOrder = append(sc.rssSeenOrder, key)
	sc.rssMu.Unlock()
}

func countIssue607Leases(sc *SubscribeChain, subID int64) int {
	sc.leaseMu.Lock()
	defer sc.leaseMu.Unlock()
	n := 0
	for k := range sc.leases {
		if k.SubscribeID == subID {
			n++
		}
	}
	return n
}

func countIssue607RSSSeen(sc *SubscribeChain, subID int64) int {
	sc.rssMu.Lock()
	defer sc.rssMu.Unlock()
	n := 0
	for k := range sc.rssSeenMap {
		if k.subID == subID {
			n++
		}
	}
	return n
}

func TestIssue607_MutateBestVersionArchive_CompletionCheckAllowAndPublishEvent(t *testing.T) {
	t.Run("with_completion_check_hook_allow", func(t *testing.T) {
		ctx := context.Background()
		database, repo := openPhase3TestDB(t)
		bus := eventbus.New(64)
		subLock := keylock.NewSubscribeLock()

		var (
			evMu         sync.Mutex
			completeSubs []*SubscribeRecord
			completeCnt  atomic.Int32
		)
		unsub := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, ev domain.Event) {
			if rec, ok := ev.Payload.(*SubscribeRecord); ok && rec != nil {
				evMu.Lock()
				completeSubs = append(completeSubs, cloneSubscribeRecordShallow(rec))
				evMu.Unlock()
			}
			completeCnt.Add(1)
		})
		defer unsub()

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Archive Hook Series",
			Year:              "2025",
			Type:              domain.MediaTypeTV,
			TMDBID:            60701,
			Season:            1,
			State:             SubscribeStateRunning,
			TotalEpisode:      3,
			StartEpisode:      1,
			LackEpisode:       0,
			CompletedEpisodes: []int{1, 2, 3},
			BestVersion:       true,
			Username:          "admin",
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		var (
			hookCalls atomic.Int32
			hookMu    sync.Mutex
			gotInput  domain.SubscribeCompletionCheckInput
		)
		hook := &phase3StubCompletionCheckHook{
			fn: func(_ context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
				hookCalls.Add(1)
				hookMu.Lock()
				gotInput = in
				hookMu.Unlock()
				return domain.SubscribeCompletionCheckResult{Cancel: false}
			},
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:                repo,
			Events:              bus,
			SubLock:             subLock,
			CompletionCheckHook: hook,
		})
		seedIssue607LeaseAndRSSCache(sc, subID)

		res, err := sc.MutateSubscribeBestVersion(ctx, subID, SubscribeBestVersionMutationOptions{
			Action:            BestVersionActionMarkSatisfied,
			ArchiveIfComplete: true,
		})
		if err != nil {
			t.Fatalf("MutateSubscribeBestVersion failed: %v", err)
		}
		if res == nil || !res.Archived || res.Subscribe == nil {
			t.Fatalf("expected archived=true with subscribe, got %+v", res)
		}
		if !res.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(res.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 2, 3}) {
			t.Fatalf("expected satisfied=true eps=[1 2 3], got sat=%v eps=%v", res.Subscribe.BestVersionSatisfied, res.Subscribe.BestVersionSatisfiedEpisodes)
		}
		if res.Subscribe.ArchiveReason == ArchiveReasonBestVersionTimeout {
			t.Fatalf("archive_reason must not be best_version_timeout, got %q", res.Subscribe.ArchiveReason)
		}

		if hookCalls.Load() != 1 {
			t.Fatalf("expected completion_check hook called once, got %d", hookCalls.Load())
		}
		hookMu.Lock()
		in := gotInput
		hookMu.Unlock()
		if in.Trigger != "best_version_mutation" {
			t.Fatalf("expected hook trigger=best_version_mutation, got %q", in.Trigger)
		}
		if in.Subscribe.SubscribeID != subID || in.Subscribe.TMDBID != 60701 {
			t.Fatalf("unexpected hook subscribe snapshot: %+v", in.Subscribe)
		}
		if !in.BestVersion || !in.BestVersionSatisfied || !in.TopTierReached || !in.AllCollected {
			t.Fatalf("expected best-version completion flags true, got bv=%v sat=%v top=%v all=%v",
				in.BestVersion, in.BestVersionSatisfied, in.TopTierReached, in.AllCollected)
		}

		if active, gerr := repo.GetSubscribe(ctx, subID); gerr != nil || active != nil {
			t.Fatalf("archived subscribe must be removed from active table, got=%+v err=%v", active, gerr)
		}
		hist, err := database.ListSubscribeHistory(ctx, "", 1, 10)
		if err != nil || len(hist) != 1 {
			t.Fatalf("expected 1 subscribehistory entry, got len=%d err=%v", len(hist), err)
		}
		if gotTMDB := hist[0]["tmdbid"]; gotTMDB != int64(60701) && gotTMDB != 60701 {
			t.Fatalf("unexpected history tmdbid: %v (%T)", gotTMDB, gotTMDB)
		}
		if reason, _ := hist[0]["archive_reason"].(string); reason == ArchiveReasonBestVersionTimeout {
			t.Fatalf("history archive_reason must not be best_version_timeout, got %q", reason)
		}

		if n := countIssue607Leases(sc, subID); n != 0 {
			t.Fatalf("expected leases released after archive, remain=%d", n)
		}
		if n := countIssue607RSSSeen(sc, subID); n != 0 {
			t.Fatalf("expected rss seen cache invalidated after archive, remain=%d", n)
		}

		waitForAtomicCount(t, &completeCnt, 1)
		if completeCnt.Load() != 1 {
			t.Fatalf("expected EventSubscribeComplete published once, got %d", completeCnt.Load())
		}
		evMu.Lock()
		evSub := completeSubs[0]
		evMu.Unlock()
		if evSub.ID != subID || evSub.TMDBID != 60701 || evSub.Name != "Archive Hook Series" {
			t.Fatalf("unexpected EventSubscribeComplete payload: %+v", evSub)
		}
		if evSub.ArchiveReason == ArchiveReasonBestVersionTimeout {
			t.Fatalf("EventSubscribeComplete archive_reason must not be best_version_timeout, got %q", evSub.ArchiveReason)
		}

		// 验证锁已释放，无死锁残留
		lockCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		unlockCheck, lerr := subLock.Acquire(lockCtx, subID)
		if lerr != nil {
			t.Fatalf("SubLock should be released after archive, err=%v", lerr)
		}
		unlockCheck()
	})

	t.Run("without_completion_check_hook_still_publishes_complete_event", func(t *testing.T) {
		ctx := context.Background()
		_, repo := openPhase3TestDB(t)
		bus := eventbus.New(64)
		subLock := keylock.NewSubscribeLock()

		var completeCnt atomic.Int32
		unsub := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
			completeCnt.Add(1)
		})
		defer unsub()

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Archive Movie NoHook",
			Year:              "2025",
			Type:              domain.MediaTypeMovie,
			TMDBID:            60702,
			State:             SubscribeStateRunning,
			CompletedEpisodes: []int{0},
			BestVersion:       true,
			Username:          "admin",
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    repo,
			Events:  bus,
			SubLock: subLock,
		})
		seedIssue607LeaseAndRSSCache(sc, subID)

		res, err := sc.MutateSubscribeBestVersion(ctx, subID, SubscribeBestVersionMutationOptions{
			Action:            BestVersionActionMarkSatisfied,
			ArchiveIfComplete: true,
		})
		if err != nil || res == nil || !res.Archived {
			t.Fatalf("expected archived=true without hook, res=%+v err=%v", res, err)
		}
		if n := countIssue607Leases(sc, subID); n != 0 {
			t.Fatalf("expected leases released, remain=%d", n)
		}
		if n := countIssue607RSSSeen(sc, subID); n != 0 {
			t.Fatalf("expected rss seen invalidated, remain=%d", n)
		}
		waitForAtomicCount(t, &completeCnt, 1)
		if completeCnt.Load() != 1 {
			t.Fatalf("expected EventSubscribeComplete published once without hook, got %d", completeCnt.Load())
		}
	})
}

func TestIssue607_MutateBestVersionArchive_CompletionCheckVetoWithNextStatePreservesMutation(t *testing.T) {
	cases := []struct {
		name           string
		nextState      string
		wantState      string
		wantModifiedEv int32
	}{
		{
			name:           "veto_with_next_state_pending",
			nextState:      SubscribeStatePending,
			wantState:      SubscribeStatePending,
			wantModifiedEv: 1,
		},
		{
			name:           "veto_without_next_state",
			nextState:      "",
			wantState:      SubscribeStateRunning,
			wantModifiedEv: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			database, repo := openPhase3TestDB(t)
			bus := eventbus.New(64)
			subLock := keylock.NewSubscribeLock()

			var completeCnt atomic.Int32
			var modifiedCnt atomic.Int32
			unsubC := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
				completeCnt.Add(1)
			})
			defer unsubC()
			unsubM := bus.Subscribe(domain.EventSubscribeModified, func(_ context.Context, _ domain.Event) {
				modifiedCnt.Add(1)
			})
			defer unsubM()

			subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
				Name:              "Vetoed BestVersion Series",
				Year:              "2025",
				Type:              domain.MediaTypeTV,
				TMDBID:            60711,
				Season:            1,
				State:             SubscribeStateRunning,
				TotalEpisode:      2,
				StartEpisode:      1,
				LackEpisode:       1,
				CompletedEpisodes: []int{1},
				MissingEpisodes:   map[string][]int{"1": {2}},
				BestVersion:       true,
				Username:          "admin",
			})
			if err != nil {
				t.Fatalf("CreateSubscribe: %v", err)
			}

			hook := &phase3StubCompletionCheckHook{
				fn: func(_ context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
					if in.Trigger != "best_version_mutation" {
						t.Errorf("expected trigger=best_version_mutation, got %q", in.Trigger)
					}
					return domain.SubscribeCompletionCheckResult{
						Cancel:    true,
						Source:    "CompletionGuard",
						Reason:    "pending final episode verification",
						NextState: tc.nextState,
					}
				},
			}

			sc := NewSubscribeChain(SubscribeChainDeps{
				Repo:                repo,
				Events:              bus,
				SubLock:             subLock,
				CompletionCheckHook: hook,
			})

			res, err := sc.MutateSubscribeBestVersion(ctx, subID, SubscribeBestVersionMutationOptions{
				Action:            BestVersionActionMarkSatisfied,
				ArchiveIfComplete: true,
			})
			if err != nil {
				t.Fatalf("MutateSubscribeBestVersion failed: %v", err)
			}
			if res == nil || res.Archived || res.Subscribe == nil {
				t.Fatalf("vetoed mutation must return Archived=false with latest subscribe, got %+v", res)
			}
			if res.Subscribe.State != tc.wantState {
				t.Fatalf("expected returned state=%q, got %q", tc.wantState, res.Subscribe.State)
			}
			if !res.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(res.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 2}) {
				t.Fatalf("expected returned best_version_satisfied=true eps=[1 2], got sat=%v eps=%v",
					res.Subscribe.BestVersionSatisfied, res.Subscribe.BestVersionSatisfiedEpisodes)
			}

			if tc.wantModifiedEv > 0 {
				waitForAtomicCount(t, &modifiedCnt, tc.wantModifiedEv)
			} else {
				time.Sleep(30 * time.Millisecond)
			}
			if completeCnt.Load() != 0 {
				t.Fatalf("vetoed archive must never publish EventSubscribeComplete, got %d", completeCnt.Load())
			}
			if modifiedCnt.Load() != tc.wantModifiedEv {
				t.Fatalf("expected EventSubscribeModified=%d, got %d", tc.wantModifiedEv, modifiedCnt.Load())
			}

			// 校验活跃表中 mutation 字段全部持久化且状态正确
			stored, gerr := repo.GetSubscribe(ctx, subID)
			if gerr != nil || stored == nil {
				t.Fatalf("vetoed subscribe must remain in active table, stored=%+v err=%v", stored, gerr)
			}
			if stored.State != tc.wantState {
				t.Fatalf("expected persisted state=%q, got %q", tc.wantState, stored.State)
			}
			if !reflect.DeepEqual(stored.CompletedEpisodes, []int{1, 2}) || stored.LackEpisode != 0 {
				t.Fatalf("persisted episodes mismatch: completed=%v lack=%d", stored.CompletedEpisodes, stored.LackEpisode)
			}
			if stored.EpisodePriority["1"] <= 0 || stored.EpisodePriority["2"] <= 0 || stored.CurrentPriority <= 0 {
				t.Fatalf("persisted priorities must not be lost: epPri=%v cur=%d", stored.EpisodePriority, stored.CurrentPriority)
			}
			if sat, satEps := sc.EvaluateBestVersionStatus(ctx, stored); !sat || !reflect.DeepEqual(satEps, []int{1, 2}) {
				t.Fatalf("re-evaluated persisted best version status mismatch: sat=%v eps=%v", sat, satEps)
			}

			hist, herr := database.ListSubscribeHistory(ctx, "", 1, 10)
			if herr != nil || len(hist) != 0 {
				t.Fatalf("vetoed archive must not write subscribehistory, len=%d err=%v", len(hist), herr)
			}

			// 校验锁未泄露
			lockCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			unlockCheck, lerr := subLock.Acquire(lockCtx, subID)
			if lerr != nil {
				t.Fatalf("SubLock should be released after veto, err=%v", lerr)
			}
			unlockCheck()
		})
	}
}

func TestIssue607_MutateBestVersionArchive_HookReentrancyConcurrencyAndConcurrentDelete(t *testing.T) {
	t.Run("hook_reentrant_lock_and_concurrent_state_change_aborts_archive", func(t *testing.T) {
		ctx := context.Background()
		_, repo := openPhase3TestDB(t)
		bus := eventbus.New(64)
		subLock := keylock.NewSubscribeLock()

		var completeCnt atomic.Int32
		unsub := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
			completeCnt.Add(1)
		})
		defer unsub()

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Reentrant Guard Series",
			Year:              "2025",
			Type:              domain.MediaTypeTV,
			TMDBID:            60721,
			Season:            1,
			State:             SubscribeStateRunning,
			TotalEpisode:      2,
			StartEpisode:      1,
			LackEpisode:       0,
			CompletedEpisodes: []int{1, 2},
			BestVersion:       true,
			Username:          "admin",
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		var sc *SubscribeChain
		var reacquired atomic.Bool
		var sawPersistedSat atomic.Bool
		hook := &phase3StubCompletionCheckHook{
			fn: func(hCtx context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
				// 并发重入获取同 subID 锁：验证钩子严格在锁外执行，绝不自死锁
				lockCtx, cancel := context.WithTimeout(hCtx, 2*time.Second)
				defer cancel()
				unlock, lerr := subLock.Acquire(lockCtx, in.Subscribe.SubscribeID)
				if lerr != nil {
					t.Errorf("failed to reacquire SubLock inside hook (possible deadlock): %v", lerr)
					return domain.SubscribeCompletionCheckResult{Cancel: false}
				}
				reacquired.Store(true)
				// 回调期间检查数据库已落盘本次 mutation，并模拟外部并发将订阅置为暂停态 S
				cur, gerr := repo.GetSubscribe(hCtx, in.Subscribe.SubscribeID)
				if gerr == nil && cur != nil {
					if sat, _ := sc.EvaluateBestVersionStatus(hCtx, cur); sat {
						sawPersistedSat.Store(true)
					}
					cur.State = SubscribeStatePaused
					_ = repo.SaveSubscribe(hCtx, cur)
				}
				unlock()
				// 钩子本身放行，但宿主持锁二次核验应发现最新状态已变更为 S 并中止归档
				return domain.SubscribeCompletionCheckResult{Cancel: false}
			},
		}

		sc = NewSubscribeChain(SubscribeChainDeps{
			Repo:                repo,
			Events:              bus,
			SubLock:             subLock,
			CompletionCheckHook: hook,
		})

		res, err := sc.MutateSubscribeBestVersion(ctx, subID, SubscribeBestVersionMutationOptions{
			Action:            BestVersionActionMarkSatisfied,
			ArchiveIfComplete: true,
		})
		if err != nil {
			t.Fatalf("MutateSubscribeBestVersion failed: %v", err)
		}
		if !reacquired.Load() {
			t.Fatalf("completion_check must run outside SubLock")
		}
		if !sawPersistedSat.Load() {
			t.Fatalf("mutation changes must be persisted before invoking completion_check")
		}
		if res == nil || res.Archived || res.Subscribe == nil {
			t.Fatalf("secondary check must abort archive when state became paused, got %+v", res)
		}
		if res.Subscribe.State != SubscribeStatePaused {
			t.Fatalf("expected latest paused state returned, got %q", res.Subscribe.State)
		}
		if !res.Subscribe.BestVersionSatisfied {
			t.Fatalf("expected mutation best_version_satisfied=true preserved")
		}
		time.Sleep(30 * time.Millisecond)
		if completeCnt.Load() != 0 {
			t.Fatalf("aborted archive must not publish EventSubscribeComplete, got %d", completeCnt.Load())
		}

		// 验证二次核验中止返回后 defer 正确释放了重新获取的锁
		lockCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		unlockCheck, lerr := subLock.Acquire(lockCtx, subID)
		if lerr != nil {
			t.Fatalf("SubLock leaked after secondary check abort: %v", lerr)
		}
		unlockCheck()
	})

	t.Run("concurrent_delete_during_hook_returns_not_found", func(t *testing.T) {
		ctx := context.Background()
		database, repo := openPhase3TestDB(t)
		bus := eventbus.New(64)
		subLock := keylock.NewSubscribeLock()

		var completeCnt atomic.Int32
		unsub := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
			completeCnt.Add(1)
		})
		defer unsub()

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Concurrent Delete Movie",
			Year:              "2025",
			Type:              domain.MediaTypeMovie,
			TMDBID:            60722,
			State:             SubscribeStateRunning,
			CompletedEpisodes: []int{0},
			BestVersion:       true,
			Username:          "admin",
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		hook := &phase3StubCompletionCheckHook{
			fn: func(hCtx context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
				if _, derr := database.Exec(hCtx, `DELETE FROM subscribe WHERE id = ?`, in.Subscribe.SubscribeID); derr != nil {
					t.Errorf("DELETE subscribe inside hook failed: %v", derr)
				}
				return domain.SubscribeCompletionCheckResult{Cancel: false}
			},
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:                repo,
			Events:              bus,
			SubLock:             subLock,
			CompletionCheckHook: hook,
		})

		res, err := sc.MutateSubscribeBestVersion(ctx, subID, SubscribeBestVersionMutationOptions{
			Action:            BestVersionActionMarkSatisfied,
			ArchiveIfComplete: true,
		})
		if !errors.Is(err, ErrSubscribeNotFound) || res != nil {
			t.Fatalf("expected ErrSubscribeNotFound when deleted during hook, res=%+v err=%v", res, err)
		}
		time.Sleep(30 * time.Millisecond)
		if completeCnt.Load() != 0 {
			t.Fatalf("concurrently deleted subscribe must not publish EventSubscribeComplete, got %d", completeCnt.Load())
		}

		lockCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		unlockCheck, lerr := subLock.Acquire(lockCtx, subID)
		if lerr != nil {
			t.Fatalf("SubLock leaked after concurrent delete: %v", lerr)
		}
		unlockCheck()
	})
}
