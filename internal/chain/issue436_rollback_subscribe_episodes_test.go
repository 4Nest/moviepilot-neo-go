package chain

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

func newIssue436TestChain(t *testing.T) (*SubscribeChain, *DBSubscribeRepository, *eventbus.Bus) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmp, "issue436.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	repo := NewDBSubscribeRepository(database)
	bus := eventbus.New(32)
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:    repo,
		Events:  bus,
		SubLock: keylock.NewSubscribeLock(),
		NowFunc: func() time.Time { return time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC) },
	})
	return sc, repo, bus
}

func TestRollbackSubscribeEpisodesTVSingleVersionAndIdempotency(t *testing.T) {
	ctx := context.Background()
	sc, repo, bus := newIssue436TestChain(t)

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "测试单版本剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       436001,
		Season:       1,
		TotalEpisode: 4,
		BestVersion:  true,
		Username:     "admin",
		State:        SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 回填 [1,2,3] 并标记洗版达标
	if _, err := sc.BackfillSubscribeEpisodes(ctx, subID, SubscribeBackfillOptions{
		Episodes:          []int{3, 1, 2},
		MarkBestSatisfied: true,
	}); err != nil {
		t.Fatalf("BackfillSubscribeEpisodes failed: %v", err)
	}

	// 写入 RSS seen 缓存以验证回退后被精确失效
	sc.rssMu.Lock()
	if sc.rssSeenMap == nil {
		sc.rssSeenMap = make(map[rssSeenKey]time.Time)
	}
	seenKey := rssSeenKey{subID: subID, fp: "fp-ep2"}
	sc.rssSeenMap[seenKey] = time.Now()
	sc.rssSeenOrder = append(sc.rssSeenOrder, seenKey)
	genBefore := sc.rssSubGen[subID]
	sc.rssMu.Unlock()

	modCh := make(chan *SubscribeRecord, 4)
	unsub := bus.Subscribe(domain.EventSubscribeModified, func(cbCtx context.Context, ev domain.Event) {
		// 锁外广播验证：在事件回调内重新获取同一 subID 的 SubLock 不得自死锁
		lockCtx, cancel := context.WithTimeout(cbCtx, 2*time.Second)
		defer cancel()
		unlock, lerr := sc.AcquireSubscribeLock(lockCtx, subID)
		if lerr != nil {
			t.Errorf("事件回调重入 SubLock 失败: %v", lerr)
			return
		}
		unlock()
		if rec, ok := ev.Payload.(*SubscribeRecord); ok {
			modCh <- rec
		}
	})
	defer unsub()

	// 1. 回退第 2 集：移除 2，保留 [1,3]，清理第 2 集优先级与显式达标标记，重算 missing=[2,4]、lack=2，失效 RSS seen 并广播 subscribe.modified
	res, err := sc.RollbackSubscribeEpisodes(ctx, subID, SubscribeRollbackOptions{
		Episodes: []int{2, 2},
	})
	if err != nil || res == nil || !res.Changed || res.Subscribe == nil {
		t.Fatalf("RollbackSubscribeEpisodes [2] 失败: res=%+v err=%v", res, err)
	}
	if !reflect.DeepEqual(res.RemovedEpisodes, []int{2}) {
		t.Fatalf("RemovedEpisodes 应为 [2]，实际=%v", res.RemovedEpisodes)
	}
	if !reflect.DeepEqual(res.Subscribe.CompletedEpisodes, []int{1, 3}) {
		t.Fatalf("CompletedEpisodes 应为 [1,3]，实际=%v", res.Subscribe.CompletedEpisodes)
	}
	if res.Subscribe.LackEpisode != 2 || !reflect.DeepEqual(res.Subscribe.MissingEpisodes["1"], []int{2, 4}) {
		t.Fatalf("重算缺集不正确: lack=%d missing=%v", res.Subscribe.LackEpisode, res.Subscribe.MissingEpisodes)
	}
	if res.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(res.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 3}) {
		t.Fatalf("洗版达标集应仅保留 [1,3]: sat=%v eps=%v", res.Subscribe.BestVersionSatisfied, res.Subscribe.BestVersionSatisfiedEpisodes)
	}

	// 验证落库数据一致性
	persisted, err := repo.GetSubscribe(ctx, subID)
	if err != nil || persisted == nil {
		t.Fatalf("GetSubscribe 失败: %v", err)
	}
	if !reflect.DeepEqual(persisted.CompletedEpisodes, []int{1, 3}) || persisted.LackEpisode != 2 {
		t.Fatalf("持久化数据异常: completed=%v lack=%d", persisted.CompletedEpisodes, persisted.LackEpisode)
	}
	if persisted.EpisodePriority["2"] != 0 || persisted.EpisodePriority["1"] <= 0 || persisted.EpisodePriority["3"] <= 0 {
		t.Fatalf("应清理第 2 集优先级且保留第 1/3 集: %+v", persisted.EpisodePriority)
	}
	if persisted.CurrentPriority != 0 {
		t.Fatalf("受影响后 CurrentPriority 应清零，实际=%d", persisted.CurrentPriority)
	}

	// 验证 RSS seen 已被清空且代际号递增
	sc.rssMu.Lock()
	_, stillSeen := sc.rssSeenMap[seenKey]
	genAfter := sc.rssSubGen[subID]
	sc.rssMu.Unlock()
	if stillSeen || genAfter <= genBefore {
		t.Fatalf("RSS seen 应已失效且代际号递增: stillSeen=%v genBefore=%d genAfter=%d", stillSeen, genBefore, genAfter)
	}

	select {
	case gotEv := <-modCh:
		if gotEv == nil || gotEv.ID != subID || !reflect.DeepEqual(gotEv.CompletedEpisodes, []int{1, 3}) {
			t.Fatalf("subscribe.modified 事件载荷异常: %+v", gotEv)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 subscribe.modified 事件超时")
	}

	// 2. 幂等重复回退第 2 集与未完成的第 4 集：不报错、Changed=false、不再触发事件广播
	idem, err := sc.RollbackSubscribeEpisodes(ctx, subID, SubscribeRollbackOptions{
		Episodes: []int{2, 4},
	})
	if err != nil || idem == nil || idem.Changed || len(idem.RemovedEpisodes) != 0 {
		t.Fatalf("幂等重复回退应返回 Changed=false 且 RemovedEpisodes 为空: res=%+v err=%v", idem, err)
	}
	if !reflect.DeepEqual(idem.Subscribe.CompletedEpisodes, []int{1, 3}) || !reflect.DeepEqual(idem.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 3}) {
		t.Fatalf("幂等无变更调用不应误伤保留集: completed=%v satEps=%v", idem.Subscribe.CompletedEpisodes, idem.Subscribe.BestVersionSatisfiedEpisodes)
	}
	select {
	case extra := <-modCh:
		t.Fatalf("幂等无变更调用不应重复广播 subscribe.modified，收到=%+v", extra)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestRollbackSubscribeEpisodesMovieEmptyAndZero(t *testing.T) {
	ctx := context.Background()
	sc, repo, _ := newIssue436TestChain(t)

	movieID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:        "测试示例电影",
		Year:        "2025",
		Type:        domain.MediaTypeMovie,
		TMDBID:      436002,
		BestVersion: true,
		Username:    "admin",
		State:       SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe movie failed: %v", err)
	}

	// 1. 回填电影并标记顶档，使用空切片回退
	if _, err := sc.BackfillSubscribeEpisodes(ctx, movieID, SubscribeBackfillOptions{
		Episodes:          nil,
		MarkBestSatisfied: true,
	}); err != nil {
		t.Fatalf("Backfill movie failed: %v", err)
	}
	rbEmpty, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{
		Episodes: nil,
	})
	if err != nil || rbEmpty == nil || !rbEmpty.Changed || !reflect.DeepEqual(rbEmpty.RemovedEpisodes, []int{0}) {
		t.Fatalf("电影空切片回退失败: res=%+v err=%v", rbEmpty, err)
	}
	if len(rbEmpty.Subscribe.CompletedEpisodes) != 0 || rbEmpty.Subscribe.LackEpisode != 1 || rbEmpty.Subscribe.BestVersionSatisfied {
		t.Fatalf("电影回退后应清空完成态与洗版达标态: %+v", rbEmpty.Subscribe)
	}

	// 幂等再调一次 [0]
	rbIdem, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{
		Episodes: []int{0},
	})
	if err != nil || rbIdem == nil || rbIdem.Changed {
		t.Fatalf("电影二次回退应幂等返回 Changed=false: res=%+v err=%v", rbIdem, err)
	}

	// 2. 再次回填，验证传 [0] 同样可完整回退
	if _, err := sc.BackfillSubscribeEpisodes(ctx, movieID, SubscribeBackfillOptions{
		Episodes:          []int{0},
		MarkBestSatisfied: true,
	}); err != nil {
		t.Fatalf("Backfill movie [0] failed: %v", err)
	}
	rbZero, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{
		Episodes: []int{0},
	})
	if err != nil || rbZero == nil || !rbZero.Changed || !reflect.DeepEqual(rbZero.RemovedEpisodes, []int{0}) {
		t.Fatalf("电影 [0] 回退失败: res=%+v err=%v", rbZero, err)
	}
	persisted, _ := repo.GetSubscribe(ctx, movieID)
	if len(persisted.CompletedEpisodes) != 0 || persisted.LackEpisode != 1 || persisted.CurrentPriority != 0 || len(persisted.EpisodePriority) != 0 {
		t.Fatalf("电影落库后应清空完成态与优先级: %+v", persisted)
	}
}

func TestRollbackSubscribeEpisodesMultiVersionIsolation(t *testing.T) {
	ctx := context.Background()
	sc, repo, _ := newIssue436TestChain(t)

	// 场景 A：VersionMode = "all" 双版本隔离回退
	subAllID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "双版本隔离剧集ALL",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       436003,
		Season:       1,
		TotalEpisode: 2,
		BestVersion:  true,
		VersionMode:  "all",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K", BestVersion: true},
			{VersionID: "v2", Name: "1080p", BestVersion: true},
		},
		Username: "admin",
		State:    SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe all-mode failed: %v", err)
	}
	for _, vid := range []string{"v1", "v2"} {
		if _, err := sc.BackfillSubscribeEpisodes(ctx, subAllID, SubscribeBackfillOptions{
			Episodes:          []int{1, 2},
			VersionID:         vid,
			MarkBestSatisfied: true,
		}); err != nil {
			t.Fatalf("Backfill %s failed: %v", vid, err)
		}
	}

	// 仅回退 v1 第 1 集：v2 的 completed_episodes、episode_priority 与显式达标标记必须完好无损
	rbV1, err := sc.RollbackSubscribeEpisodes(ctx, subAllID, SubscribeRollbackOptions{
		Episodes:  []int{1},
		VersionID: "v1",
	})
	if err != nil || !rbV1.Changed || !reflect.DeepEqual(rbV1.RemovedEpisodes, []int{1}) {
		t.Fatalf("rollback(v1, [1]) 失败: res=%+v err=%v", rbV1, err)
	}
	if !reflect.DeepEqual(rbV1.Subscribe.CompletedEpisodes, []int{2}) || rbV1.Subscribe.LackEpisode != 1 {
		t.Fatalf("all 模式下 v1 回退 [1] 后聚合应为 completed=[2] lack=1: completed=%v lack=%d", rbV1.Subscribe.CompletedEpisodes, rbV1.Subscribe.LackEpisode)
	}
	if !reflect.DeepEqual(rbV1.Subscribe.BestVersionSatisfiedEpisodes, []int{2}) || rbV1.Subscribe.BestVersionSatisfied {
		t.Fatalf("all 模式下仅第 2 集双版本达标: sat=%v eps=%v", rbV1.Subscribe.BestVersionSatisfied, rbV1.Subscribe.BestVersionSatisfiedEpisodes)
	}

	rawAll, _ := repo.GetSubscribe(ctx, subAllID)
	if !reflect.DeepEqual(rawAll.VersionProgress["v1"].CompletedEpisodes, []int{2}) {
		t.Fatalf("v1.CompletedEpisodes 应为 [2]，实际=%v", rawAll.VersionProgress["v1"].CompletedEpisodes)
	}
	if !reflect.DeepEqual(rawAll.VersionProgress["v2"].CompletedEpisodes, []int{1, 2}) {
		t.Fatalf("v2.CompletedEpisodes 不得受污染，实际=%v", rawAll.VersionProgress["v2"].CompletedEpisodes)
	}
	if rawAll.VersionProgress["v1"].EpisodePriority["1"] != 0 || rawAll.VersionProgress["v1"].EpisodePriority["2"] <= 0 {
		t.Fatalf("v1 优先级应仅清第 1 集保留第 2 集: %+v", rawAll.VersionProgress["v1"].EpisodePriority)
	}
	if rawAll.VersionProgress["v2"].EpisodePriority["1"] <= 0 || rawAll.VersionProgress["v2"].EpisodePriority["2"] <= 0 {
		t.Fatalf("v2 优先级不得受污染: %+v", rawAll.VersionProgress["v2"].EpisodePriority)
	}
	byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(rawAll)
	if !reflect.DeepEqual(byVer["v1"], []int{2}) || !reflect.DeepEqual(byVer["v2"], []int{1, 2}) {
		t.Fatalf("多版本显式洗版达标标记不得串味: byVer=%+v", byVer)
	}

	// 再次回退 v1 第 1 集应幂等返回 Changed=false，且仍不污染 v2
	rbV1Dup, err := sc.RollbackSubscribeEpisodes(ctx, subAllID, SubscribeRollbackOptions{
		Episodes:  []int{1},
		VersionID: "v1",
	})
	if err != nil || rbV1Dup.Changed {
		t.Fatalf("重复回退 v1 第 1 集应幂等返回 Changed=false: res=%+v err=%v", rbV1Dup, err)
	}

	// 未指定 version_id 回退第 2 集：双版本均移除第 2 集
	rbAllE2, err := sc.RollbackSubscribeEpisodes(ctx, subAllID, SubscribeRollbackOptions{
		Episodes: []int{2},
	})
	if err != nil || !rbAllE2.Changed || !reflect.DeepEqual(rbAllE2.RemovedEpisodes, []int{2}) {
		t.Fatalf("未指定 version_id 回退 [2] 失败: res=%+v err=%v", rbAllE2, err)
	}
	rawAllAfterE2, _ := repo.GetSubscribe(ctx, subAllID)
	if len(rawAllAfterE2.VersionProgress["v1"].CompletedEpisodes) != 0 || !reflect.DeepEqual(rawAllAfterE2.VersionProgress["v2"].CompletedEpisodes, []int{1}) {
		t.Fatalf("全版本回退 [2] 后 v1 应为空、v2 应剩 [1]: v1=%v v2=%v",
			rawAllAfterE2.VersionProgress["v1"].CompletedEpisodes, rawAllAfterE2.VersionProgress["v2"].CompletedEpisodes)
	}

	// 场景 B：VersionMode = "any"（仅 v1 有 [1,2]、v2 为空），回退 v1 第 1 集不得被旧顶层 CompletedEpisodes 倒灌回来
	subAnyID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "双版本隔离剧集ANY",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       436004,
		Season:       1,
		TotalEpisode: 2,
		BestVersion:  true,
		VersionMode:  "any",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K", BestVersion: true},
			{VersionID: "v2", Name: "1080p", BestVersion: true},
		},
		Username: "admin",
		State:    SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe any-mode failed: %v", err)
	}
	if _, err := sc.BackfillSubscribeEpisodes(ctx, subAnyID, SubscribeBackfillOptions{
		Episodes:          []int{1, 2},
		VersionID:         "v1",
		MarkBestSatisfied: true,
	}); err != nil {
		t.Fatalf("Backfill any v1 failed: %v", err)
	}
	rbAny, err := sc.RollbackSubscribeEpisodes(ctx, subAnyID, SubscribeRollbackOptions{
		Episodes:  []int{1},
		VersionID: "v1",
	})
	if err != nil || !rbAny.Changed || !reflect.DeepEqual(rbAny.Subscribe.CompletedEpisodes, []int{2}) || rbAny.Subscribe.LackEpisode != 1 {
		t.Fatalf("any 模式回退 v1 [1] 不得被倒灌: res=%+v err=%v", rbAny, err)
	}
	rawAny, _ := repo.GetSubscribe(ctx, subAnyID)
	if !reflect.DeepEqual(rawAny.VersionProgress["v1"].CompletedEpisodes, []int{2}) {
		t.Fatalf("any 模式落库后 v1 应仅剩 [2]，实际=%v", rawAny.VersionProgress["v1"].CompletedEpisodes)
	}
}

func TestRollbackSubscribeEpisodesHoldToRunningPreservesHistory(t *testing.T) {
	ctx := context.Background()
	sc, repo, _ := newIssue436TestChain(t)

	// 1. 电影处于 Hold 态 + DecisionSummary.HoldMode=true + 历史 Rounds
	holdMovieID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "测试待机电影",
		Year:               "2024",
		Type:               domain.MediaTypeMovie,
		TMDBID:             436005,
		UserNote:           "保留用户备注",
		BestVersion:        true,
		HoldForBestVersion: true,
		Username:           "admin",
		State:              SubscribeStateHold,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe hold movie failed: %v", err)
	}
	fullMovie, _ := repo.GetSubscribe(ctx, holdMovieID)
	fullMovie.State = SubscribeStateHold
	fullMovie.CompletedEpisodes = []int{0}
	fullMovie.LackEpisode = 0
	fullMovie.CurrentPriority = domain.EncodePriority(1, 0, maxEncodableL3Score)
	fullMovie.EpisodePriority = map[string]int{"0": domain.EncodePriority(1, 0, maxEncodableL3Score)}
	fullMovie.DecisionSummary = &SubscribeDecisionHistory{
		HoldMode: true,
		Rounds: []DecisionRoundSummary{
			{RoundID: "round-movie-1", Trigger: "schedule", TotalFound: 3, SelectedCount: 1},
		},
	}
	if err := repo.SaveSubscribe(ctx, fullMovie); err != nil {
		t.Fatalf("SaveSubscribe hold movie fixture failed: %v", err)
	}

	rbMovie, err := sc.RollbackSubscribeEpisodes(ctx, holdMovieID, SubscribeRollbackOptions{})
	if err != nil || !rbMovie.Changed || rbMovie.Subscribe.State != SubscribeStateRunning {
		t.Fatalf("Hold 态电影回退应切回 Running: res=%+v err=%v", rbMovie, err)
	}
	persistedMovie, _ := repo.GetSubscribe(ctx, holdMovieID)
	if persistedMovie.State != SubscribeStateRunning || persistedMovie.DecisionSummary == nil || persistedMovie.DecisionSummary.HoldMode {
		t.Fatalf("落库后应切回 Running 且清除 HoldMode: state=%s ds=%+v", persistedMovie.State, persistedMovie.DecisionSummary)
	}
	if len(persistedMovie.DecisionSummary.Rounds) != 1 || persistedMovie.DecisionSummary.Rounds[0].RoundID != "round-movie-1" || persistedMovie.UserNote != "保留用户备注" {
		t.Fatalf("Hold 态回退必须完整保留历史 Rounds 与用户字段: %+v", persistedMovie)
	}

	// 2. 剧集处于 Hold 态（仅开 HoldForBestVersion，未开 BestVersion）回退第 2 集 -> 不再满足 Hold 条件，切回 Running
	holdTVID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "测试待机剧集",
		Year:               "2024",
		Type:               domain.MediaTypeTV,
		TMDBID:             436006,
		Season:             1,
		TotalEpisode:       2,
		HoldForBestVersion: true,
		Username:           "admin",
		State:              SubscribeStateHold,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe hold tv failed: %v", err)
	}
	fullTV, _ := repo.GetSubscribe(ctx, holdTVID)
	fullTV.State = SubscribeStateHold
	fullTV.CompletedEpisodes = []int{1, 2}
	fullTV.LackEpisode = 0
	fullTV.DecisionSummary = &SubscribeDecisionHistory{
		HoldMode: true,
		Rounds:   []DecisionRoundSummary{{RoundID: "round-tv-1", Trigger: "rss"}},
	}
	if err := repo.SaveSubscribe(ctx, fullTV); err != nil {
		t.Fatalf("SaveSubscribe hold tv fixture failed: %v", err)
	}

	rbTV, err := sc.RollbackSubscribeEpisodes(ctx, holdTVID, SubscribeRollbackOptions{Episodes: []int{2}})
	if err != nil || !rbTV.Changed || rbTV.Subscribe.State != SubscribeStateRunning || rbTV.Subscribe.LackEpisode != 1 {
		t.Fatalf("Hold 态剧集回退应切回 Running 且缺集 1: res=%+v err=%v", rbTV, err)
	}
	persistedTV, _ := repo.GetSubscribe(ctx, holdTVID)
	if persistedTV.State != SubscribeStateRunning || persistedTV.DecisionSummary == nil || persistedTV.DecisionSummary.HoldMode || len(persistedTV.DecisionSummary.Rounds) != 1 {
		t.Fatalf("剧集 Hold 态回退落库异常: state=%s ds=%+v", persistedTV.State, persistedTV.DecisionSummary)
	}
}

func TestRollbackSubscribeEpisodesValidationErrors(t *testing.T) {
	ctx := context.Background()
	sc, _, _ := newIssue436TestChain(t)

	tvID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "校验测试剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       436007,
		Season:       1,
		TotalEpisode: 6,
		Username:     "admin",
		State:        SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe TV failed: %v", err)
	}

	movieID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:     "校验测试电影",
		Year:     "2025",
		Type:     domain.MediaTypeMovie,
		TMDBID:   436008,
		Username: "admin",
		State:    SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe Movie failed: %v", err)
	}

	disabled := false
	mvID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "校验多版本剧集",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       436009,
		Season:       1,
		TotalEpisode: 6,
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "4K"},
			{VersionID: "v2", Name: "禁用版", Enabled: &disabled},
		},
		Username: "admin",
		State:    SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe multi-version failed: %v", err)
	}

	cases := []struct {
		name    string
		subID   int64
		opts    SubscribeRollbackOptions
		wantErr error
	}{
		{name: "subscribe_id<=0", subID: 0, opts: SubscribeRollbackOptions{Episodes: []int{1}}, wantErr: ErrInvalidSubscribeParam},
		{name: "not_found", subID: 999436, opts: SubscribeRollbackOptions{Episodes: []int{1}}, wantErr: ErrSubscribeNotFound},
		{name: "tv_empty_episodes", subID: tvID, opts: SubscribeRollbackOptions{}, wantErr: ErrInvalidSubscribeParam},
		{name: "tv_zero_episode", subID: tvID, opts: SubscribeRollbackOptions{Episodes: []int{0}}, wantErr: ErrInvalidSubscribeParam},
		{name: "tv_negative_episode", subID: tvID, opts: SubscribeRollbackOptions{Episodes: []int{-1}}, wantErr: ErrInvalidSubscribeParam},
		{name: "tv_over_max_episode", subID: tvID, opts: SubscribeRollbackOptions{Episodes: []int{MaxBackfillEpisodeNumber + 1}}, wantErr: ErrInvalidSubscribeParam},
		{name: "tv_over_total_episode", subID: tvID, opts: SubscribeRollbackOptions{Episodes: []int{7}}, wantErr: ErrInvalidSubscribeParam},
		{name: "movie_nonzero_episode", subID: movieID, opts: SubscribeRollbackOptions{Episodes: []int{1}}, wantErr: ErrInvalidSubscribeParam},
		{name: "single_sub_with_version_id", subID: tvID, opts: SubscribeRollbackOptions{Episodes: []int{1}, VersionID: "v1"}, wantErr: ErrInvalidSubscribeParam},
		{name: "unknown_version_id", subID: mvID, opts: SubscribeRollbackOptions{Episodes: []int{1}, VersionID: "v99"}, wantErr: ErrInvalidSubscribeParam},
		{name: "disabled_version_id", subID: mvID, opts: SubscribeRollbackOptions{Episodes: []int{1}, VersionID: "v2"}, wantErr: ErrInvalidSubscribeParam},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sc.RollbackSubscribeEpisodes(ctx, tc.subID, tc.opts)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("case %s: want error %v, got %v", tc.name, tc.wantErr, err)
			}
		})
	}
}
