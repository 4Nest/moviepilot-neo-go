package chain

import (
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

func openRebaseRegressionRepo(t *testing.T, dbName string) (*db.DB, *DBSubscribeRepository) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), dbName+".db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, NewDBSubscribeRepository(database)
}

type concurrentStateInjectingRepo struct {
	*DBSubscribeRepository
	database     *db.DB
	concurrentTo string
	injectOnCall int
	mu           sync.Mutex
	calls        int
	injected     bool
}

func (r *concurrentStateInjectingRepo) GetSubscribeLite(ctx context.Context, id int64) (*SubscribeRecord, error) {
	// 精确在第 injectOnCall 次 GetSubscribeLite（rebaseAndSaveStateOnlyLocked 落盘前重读最新行时）
	// 注入并发状态变更，确保变更发生在 initSnap 采集之后、applyUserSnapshotRebase 之前。
	r.mu.Lock()
	r.calls++
	targetCall := r.injectOnCall
	if targetCall <= 0 {
		targetCall = 3
	}
	shouldInject := !r.injected && r.calls == targetCall && r.concurrentTo != ""
	toState := r.concurrentTo
	if shouldInject {
		r.injected = true
	}
	r.mu.Unlock()
	if shouldInject {
		if _, err := r.database.UpdateSubscribeStateChecked(ctx, id, toState); err != nil {
			return nil, err
		}
	}
	return r.DBSubscribeRepository.GetSubscribeLite(ctx, id)
}

type seasonLibraryPresenceStub struct {
	bySeason map[int][]int
}

func (s seasonLibraryPresenceStub) CheckLibraryPresence(_ context.Context, sub *SubscribeRecord) (LibraryPresence, error) {
	return LibraryPresence{
		SeasonEpisodes: map[int][]int{
			sub.Season: append([]int(nil), s.bySeason[sub.Season]...),
		},
	}, nil
}

func sortedEpisodeSlice(in []int) []int {
	out := append([]int(nil), in...)
	sort.Ints(out)
	return out
}

// TestRebaseStateOnlyPreservesConcurrentStatusTransitions 验证并发外部修改订阅状态（R->H / H->R / R->N）
// 在后台 rebaseAndSaveStateOnlyLocked 落盘后绝不被旧快照回滚，同时不影响无并发改态时的合法状态推进。
func TestRebaseStateOnlyPreservesConcurrentStatusTransitions(t *testing.T) {
	ctx := context.Background()
	database, baseRepo := openRebaseRegressionRepo(t, "rebase_status_transitions")

	t.Run("R_to_H_preserved_across_background_ingest_rebase", func(t *testing.T) {
		subID, err := baseRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Concurrent Status Show A",
			Type:            domain.MediaTypeTV,
			TMDBID:          830001,
			Season:          1,
			TotalEpisode:    12,
			LackEpisode:     12,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		hookRepo := &concurrentStateInjectingRepo{
			DBSubscribeRepository: baseRepo,
			database:              database,
			concurrentTo:          SubscribeStateHold,
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    hookRepo,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: time.Now,
		})
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subID,
			MediaType:   domain.MediaTypeTV,
			Season:      1,
			Episodes:    []int{1},
		}); err != nil {
			t.Fatalf("HandleIngestEvent: %v", err)
		}

		if !hookRepo.injected {
			t.Fatalf("测试注入未触发：GetSubscribeLite calls=%d", hookRepo.calls)
		}
		got, err := baseRepo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		if got.State != SubscribeStateHold {
			t.Fatalf("外部并发修改为 H 后被旧快照回滚：want=%s got=%s", SubscribeStateHold, got.State)
		}
		if got.LackEpisode != 11 || !containsInt(got.CompletedEpisodes, 1) {
			t.Fatalf("入库进度应正常保留：completed=%v lack=%d", got.CompletedEpisodes, got.LackEpisode)
		}
	})

	t.Run("H_to_R_preserved_and_clears_hold_mode", func(t *testing.T) {
		subID, err := baseRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Concurrent Status Show B",
			Type:            domain.MediaTypeTV,
			TMDBID:          830002,
			Season:          1,
			TotalEpisode:    12,
			LackEpisode:     12,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
			State:           SubscribeStateHold,
			DecisionSummary: &SubscribeDecisionHistory{
				HoldMode: true,
				Rounds:   []DecisionRoundSummary{{RoundID: "round-keep-1", Trigger: "schedule"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		hookRepo := &concurrentStateInjectingRepo{
			DBSubscribeRepository: baseRepo,
			database:              database,
			concurrentTo:          SubscribeStateRunning,
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    hookRepo,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: time.Now,
		})
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subID,
			MediaType:   domain.MediaTypeTV,
			Season:      1,
			Episodes:    []int{1},
		}); err != nil {
			t.Fatalf("HandleIngestEvent: %v", err)
		}

		if !hookRepo.injected {
			t.Fatalf("测试注入未触发：GetSubscribeLite calls=%d", hookRepo.calls)
		}
		got, err := baseRepo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		if got.State != SubscribeStateRunning {
			t.Fatalf("外部并发恢复为 R 后被旧快照回滚：want=%s got=%s", SubscribeStateRunning, got.State)
		}
		if got.DecisionSummary == nil || got.DecisionSummary.HoldMode || len(got.DecisionSummary.Rounds) != 1 {
			t.Fatalf("并发切出 H 态后应清理 HoldMode 且保留历史轮次：%#v", got.DecisionSummary)
		}
	})

	t.Run("R_to_N_preserved_in_rebase", func(t *testing.T) {
		subID, err := baseRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Concurrent Status Show C",
			Type:            domain.MediaTypeTV,
			TMDBID:          830003,
			Season:          1,
			TotalEpisode:    6,
			LackEpisode:     6,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3, 4, 5, 6}},
			State:           SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    baseRepo,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: time.Now,
		})
		sub, err := baseRepo.GetSubscribeLite(ctx, subID)
		if err != nil || sub == nil {
			t.Fatalf("GetSubscribeLite: %v", err)
		}
		initSnap := cloneSubscribeUserSnapshot(sub)

		if _, err := database.UpdateSubscribeStateChecked(ctx, subID, SubscribeStateNew); err != nil {
			t.Fatalf("UpdateSubscribeStateChecked: %v", err)
		}
		unlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("AcquireSubscribeLock: %v", err)
		}
		err = sc.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
		unlock()
		if err != nil {
			t.Fatalf("rebaseAndSaveStateOnlyLocked: %v", err)
		}

		got, err := baseRepo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		if got.State != SubscribeStateNew {
			t.Fatalf("外部并发切换为 N 不应被回滚：want=%s got=%s", SubscribeStateNew, got.State)
		}
	})

	t.Run("legitimate_transitions_N_to_R_and_R_to_H_still_commit", func(t *testing.T) {
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    baseRepo,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: time.Now,
		})

		subID1, err := baseRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "Legit Transition N to R",
			Type:         domain.MediaTypeTV,
			TMDBID:       830004,
			Season:       1,
			TotalEpisode: 6,
			LackEpisode:  6,
			State:        SubscribeStateNew,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}
		sub1, err := baseRepo.GetSubscribeLite(ctx, subID1)
		if err != nil || sub1 == nil {
			t.Fatalf("GetSubscribeLite: %v", err)
		}
		snap1 := cloneSubscribeUserSnapshot(sub1)
		sub1.State = SubscribeStateRunning
		unlock1, err := sc.AcquireSubscribeLock(ctx, subID1)
		if err != nil {
			t.Fatalf("AcquireSubscribeLock: %v", err)
		}
		err = sc.rebaseAndSaveStateOnlyLocked(ctx, sub1, snap1)
		unlock1()
		if err != nil {
			t.Fatalf("rebaseAndSaveStateOnlyLocked(N->R): %v", err)
		}
		got1, err := baseRepo.GetSubscribe(ctx, subID1)
		if err != nil || got1 == nil || got1.State != SubscribeStateRunning {
			t.Fatalf("合法 N->R 推进不应被阻止：got=%+v err=%v", got1, err)
		}

		subID2, err := baseRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "Legit Transition R to H",
			Type:               domain.MediaTypeTV,
			TMDBID:             830005,
			Season:             1,
			TotalEpisode:       1,
			LackEpisode:        1,
			MissingEpisodes:    map[string][]int{"1": {1}},
			HoldForBestVersion: true,
			State:              SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subID2,
			MediaType:   domain.MediaTypeTV,
			Season:      1,
			Episodes:    []int{1},
		}); err != nil {
			t.Fatalf("HandleIngestEvent(R->H): %v", err)
		}
		got2, err := baseRepo.GetSubscribe(ctx, subID2)
		if err != nil || got2 == nil || got2.State != SubscribeStateHold {
			t.Fatalf("合法 R->H 完结待机推进不应被阻止：got=%+v err=%v", got2, err)
		}
		if got2.DecisionSummary == nil || !got2.DecisionSummary.HoldMode {
			t.Fatalf("合法 R->H 后 HoldMode 应为 true：%#v", got2.DecisionSummary)
		}
	})
}

// TestRebaseSearchOutcomeGuardsCrossSeasonAndIdentityChange 验证无锁搜索窗口期间并发改季/换剧后，
// 旧搜索快照收集的 coveredEpisodes / coveredMovie 不会污染新季或新作品的缺集与完成集。
func TestRebaseSearchOutcomeGuardsCrossSeasonAndIdentityChange(t *testing.T) {
	ctx := context.Background()
	_, repo := openRebaseRegressionRepo(t, "rebase_cross_season_guard")

	t.Run("cross_season_S01_to_S02_does_not_pollute_S02_missing", func(t *testing.T) {
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Cross Season Regression Show",
			Type:              domain.MediaTypeTV,
			TMDBID:            840001,
			Season:            1,
			TotalEpisode:      12,
			StartEpisode:      1,
			LackEpisode:       9,
			CompletedEpisodes: []int{1, 2, 3},
			MissingEpisodes:   map[string][]int{"1": {4, 5, 6, 7, 8, 9, 10, 11, 12}},
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:           repo,
			SubLock:        keylock.NewSubscribeLock(),
			LibraryChecker: seasonLibraryPresenceStub{bySeason: map[int][]int{2: {1}}},
			NowFunc:        func() time.Time { return time.Now().UTC() },
		})

		searchSnapshot, err := repo.GetSubscribe(ctx, subID)
		if err != nil || searchSnapshot == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		initSnap := cloneSubscribeUserSnapshot(searchSnapshot)

		// 并发 PUT 切换为 S02 并按 S02 媒体库（仅有第 1 集）重建进度。
		putUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("AcquireSubscribeLock: %v", err)
		}
		putRec := *searchSnapshot
		putRec.Season = 2
		sc.RebuildSubscribeProgress(ctx, &putRec, true)
		if err := repo.SaveSubscribeWithoutDecision(ctx, &putRec); err != nil {
			putUnlock()
			t.Fatalf("SaveSubscribeWithoutDecision: %v", err)
		}
		putUnlock()

		// 旧 S01 搜索完成，带着 S01 的 coveredEpisodes={2,3} 执行写前 Rebase。
		saveUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("reacquire SubLock: %v", err)
		}
		err = sc.rebaseSearchOutcomeAndSaveLocked(ctx, searchSnapshot, initSnap, false, searchRoundOutcomeDelta{
			coveredEpisodes: map[int]bool{2: true, 3: true},
		}, nil)
		saveUnlock()
		if err != nil {
			t.Fatalf("rebaseSearchOutcomeAndSaveLocked: %v", err)
		}

		got, err := repo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("reload after rebase: %v", err)
		}
		wantMissing := []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
		if got.Season != 2 {
			t.Fatalf("expected season=2, got=%d", got.Season)
		}
		if !reflect.DeepEqual(sortedEpisodeSlice(got.CompletedEpisodes), []int{1}) {
			t.Fatalf("旧 S01 coveredEpisodes 不得污染 S02 已完成集：want=[1] got=%v", got.CompletedEpisodes)
		}
		if got.LackEpisode != 11 || !reflect.DeepEqual(getSeasonMissingEpisodes(got), wantMissing) {
			t.Fatalf("S02 缺集应完整保留：want lack=11 missing=%v, got lack=%d missing=%v", wantMissing, got.LackEpisode, got.MissingEpisodes)
		}
	})

	t.Run("explicit_special_season_S00_switch_guarded", func(t *testing.T) {
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Special Season Switch Show",
			Type:              domain.MediaTypeTV,
			TMDBID:            840002,
			Season:            0,
			TotalEpisode:      4,
			StartEpisode:      1,
			LackEpisode:       3,
			CompletedEpisodes: []int{1},
			MissingEpisodes:   map[string][]int{"0": {2, 3, 4}},
			Note:              map[string]any{"explicit_season_zero": true},
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:           repo,
			SubLock:        keylock.NewSubscribeLock(),
			LibraryChecker: seasonLibraryPresenceStub{bySeason: map[int][]int{1: {1}}},
			NowFunc:        func() time.Time { return time.Now().UTC() },
		})
		searchSnapshot, err := repo.GetSubscribe(ctx, subID)
		if err != nil || searchSnapshot == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		initSnap := cloneSubscribeUserSnapshot(searchSnapshot)

		putUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("AcquireSubscribeLock: %v", err)
		}
		putRec := *searchSnapshot
		putRec.Season = 1
		putRec.Note = map[string]any{}
		sc.RebuildSubscribeProgress(ctx, &putRec, true)
		if err := repo.SaveSubscribeWithoutDecision(ctx, &putRec); err != nil {
			putUnlock()
			t.Fatalf("SaveSubscribeWithoutDecision: %v", err)
		}
		putUnlock()

		saveUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("reacquire SubLock: %v", err)
		}
		err = sc.rebaseSearchOutcomeAndSaveLocked(ctx, searchSnapshot, initSnap, false, searchRoundOutcomeDelta{
			coveredEpisodes: map[int]bool{2: true, 3: true},
		}, nil)
		saveUnlock()
		if err != nil {
			t.Fatalf("rebaseSearchOutcomeAndSaveLocked: %v", err)
		}

		got, err := repo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("reload: %v", err)
		}
		if !reflect.DeepEqual(sortedEpisodeSlice(got.CompletedEpisodes), []int{1}) || got.LackEpisode != 3 {
			t.Fatalf("S00 切 S01 后旧特别篇覆盖集不得污染 S01：completed=%v lack=%d missing=%v", got.CompletedEpisodes, got.LackEpisode, got.MissingEpisodes)
		}
	})

	t.Run("movie_tmdb_change_guards_coveredMovie", func(t *testing.T) {
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:        "Movie Identity Guard",
			Type:        domain.MediaTypeMovie,
			TMDBID:      840010,
			LackEpisode: 1,
			State:       SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    repo,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: func() time.Time { return time.Now().UTC() },
		})
		searchSnapshot, err := repo.GetSubscribe(ctx, subID)
		if err != nil || searchSnapshot == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		initSnap := cloneSubscribeUserSnapshot(searchSnapshot)

		putUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("AcquireSubscribeLock: %v", err)
		}
		putRec := *searchSnapshot
		putRec.TMDBID = 840011
		putRec.Name = "Another Movie"
		if err := repo.SaveSubscribeWithoutDecision(ctx, &putRec); err != nil {
			putUnlock()
			t.Fatalf("SaveSubscribeWithoutDecision: %v", err)
		}
		putUnlock()

		saveUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("reacquire SubLock: %v", err)
		}
		err = sc.rebaseSearchOutcomeAndSaveLocked(ctx, searchSnapshot, initSnap, false, searchRoundOutcomeDelta{
			coveredMovie: true,
		}, nil)
		saveUnlock()
		if err != nil {
			t.Fatalf("rebaseSearchOutcomeAndSaveLocked: %v", err)
		}

		got, err := repo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("reload: %v", err)
		}
		if got.TMDBID != 840011 || len(got.CompletedEpisodes) != 0 || got.LackEpisode != 1 {
			t.Fatalf("更换电影 TMDBID 后旧搜索 coveredMovie 不得污染新电影：tmdb=%d completed=%v lack=%d", got.TMDBID, got.CompletedEpisodes, got.LackEpisode)
		}
	})

	t.Run("same_season_same_identity_still_syncs_covered_episodes", func(t *testing.T) {
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "Same Season Sync Show",
			Type:              domain.MediaTypeTV,
			TMDBID:            840020,
			Season:            1,
			TotalEpisode:      6,
			StartEpisode:      1,
			LackEpisode:       5,
			CompletedEpisodes: []int{1},
			MissingEpisodes:   map[string][]int{"1": {2, 3, 4, 5, 6}},
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("CreateSubscribe: %v", err)
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    repo,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: func() time.Time { return time.Now().UTC() },
		})
		searchSnapshot, err := repo.GetSubscribe(ctx, subID)
		if err != nil || searchSnapshot == nil {
			t.Fatalf("GetSubscribe: %v", err)
		}
		initSnap := cloneSubscribeUserSnapshot(searchSnapshot)

		saveUnlock, err := sc.AcquireSubscribeLock(ctx, subID)
		if err != nil {
			t.Fatalf("AcquireSubscribeLock: %v", err)
		}
		err = sc.rebaseSearchOutcomeAndSaveLocked(ctx, searchSnapshot, initSnap, false, searchRoundOutcomeDelta{
			coveredEpisodes: map[int]bool{2: true, 3: true},
		}, nil)
		saveUnlock()
		if err != nil {
			t.Fatalf("rebaseSearchOutcomeAndSaveLocked: %v", err)
		}

		got, err := repo.GetSubscribe(ctx, subID)
		if err != nil || got == nil {
			t.Fatalf("reload: %v", err)
		}
		if !reflect.DeepEqual(sortedEpisodeSlice(got.CompletedEpisodes), []int{1, 2, 3}) || got.LackEpisode != 3 {
			t.Fatalf("同季同身份搜索覆盖集应正常同步：completed=%v lack=%d missing=%v", got.CompletedEpisodes, got.LackEpisode, got.MissingEpisodes)
		}
	})
}
