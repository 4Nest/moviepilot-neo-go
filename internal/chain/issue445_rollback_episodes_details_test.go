package chain

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type issue445PersistedBestVersionSnap struct {
	method                       string
	bestVersionSatisfied         bool
	bestVersionSatisfiedEpisodes []int
}

// issue445SpySubscribeRepo 包装真实 DBSubscribeRepository，记录每次落盘调用时传入的
// BestVersionSatisfied / BestVersionSatisfiedEpisodes，验证计算与赋值严格发生在保存之前。
type issue445SpySubscribeRepo struct {
	*DBSubscribeRepository
	mu        sync.Mutex
	snapshots []issue445PersistedBestVersionSnap
}

func (r *issue445SpySubscribeRepo) recordSnap(method string, sub *SubscribeRecord) {
	if sub == nil {
		return
	}
	var eps []int
	if len(sub.BestVersionSatisfiedEpisodes) > 0 {
		eps = append([]int(nil), sub.BestVersionSatisfiedEpisodes...)
	}
	r.mu.Lock()
	r.snapshots = append(r.snapshots, issue445PersistedBestVersionSnap{
		method:                       method,
		bestVersionSatisfied:         sub.BestVersionSatisfied,
		bestVersionSatisfiedEpisodes: eps,
	})
	r.mu.Unlock()
}

func (r *issue445SpySubscribeRepo) lastSnap() (issue445PersistedBestVersionSnap, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.snapshots) == 0 {
		return issue445PersistedBestVersionSnap{}, false
	}
	return r.snapshots[len(r.snapshots)-1], true
}

func (r *issue445SpySubscribeRepo) SaveSubscribe(ctx context.Context, sub *SubscribeRecord) error {
	r.recordSnap("SaveSubscribe", sub)
	return r.DBSubscribeRepository.SaveSubscribe(ctx, sub)
}

func (r *issue445SpySubscribeRepo) SaveSubscribeWithoutDecision(ctx context.Context, sub *SubscribeRecord) error {
	r.recordSnap("SaveSubscribeWithoutDecision", sub)
	return r.DBSubscribeRepository.SaveSubscribeWithoutDecision(ctx, sub)
}

// issue445MemSubscribeRepo 直接持久化完整 SubscribeRecord（模拟缓存型/内存型仓储），
// 用于验证 RollbackSubscribeEpisodes 后重新 GetSubscribe 读到的 BestVersionSatisfied* 不再过期。
type issue445MemSubscribeRepo struct {
	mu     sync.Mutex
	nextID int64
	items  map[int64]*SubscribeRecord
}

func newIssue445MemSubscribeRepo() *issue445MemSubscribeRepo {
	return &issue445MemSubscribeRepo{
		items: make(map[int64]*SubscribeRecord),
	}
}

func cloneRecordForMemRepo(src *SubscribeRecord) *SubscribeRecord {
	if src == nil {
		return nil
	}
	cp := cloneSubscribeRecordShallow(src)
	if len(src.CompletedEpisodes) > 0 {
		cp.CompletedEpisodes = append([]int(nil), src.CompletedEpisodes...)
	}
	if len(src.BestVersionSatisfiedEpisodes) > 0 {
		cp.BestVersionSatisfiedEpisodes = append([]int(nil), src.BestVersionSatisfiedEpisodes...)
	}
	if src.EpisodePriority != nil {
		cp.EpisodePriority = make(map[string]int, len(src.EpisodePriority))
		for k, v := range src.EpisodePriority {
			cp.EpisodePriority[k] = v
		}
	}
	if src.MissingEpisodes != nil {
		cp.MissingEpisodes = make(map[string][]int, len(src.MissingEpisodes))
		for k, v := range src.MissingEpisodes {
			cp.MissingEpisodes[k] = append([]int(nil), v...)
		}
	}
	if src.VersionRules != nil {
		cp.VersionRules = append([]VersionRule(nil), src.VersionRules...)
	}
	if src.VersionProgress != nil {
		cp.VersionProgress = make(map[string]VersionProgress, len(src.VersionProgress))
		for k, vp := range src.VersionProgress {
			vpCopy := vp
			if len(vp.CompletedEpisodes) > 0 {
				vpCopy.CompletedEpisodes = append([]int(nil), vp.CompletedEpisodes...)
			}
			if vp.EpisodePriority != nil {
				vpCopy.EpisodePriority = make(map[string]int, len(vp.EpisodePriority))
				for pk, pv := range vp.EpisodePriority {
					vpCopy.EpisodePriority[pk] = pv
				}
			}
			cp.VersionProgress[k] = vpCopy
		}
	}
	if src.Note != nil {
		cp.Note = make(map[string]any, len(src.Note))
		for k, v := range src.Note {
			cp.Note[k] = v
		}
	}
	return cp
}

func (m *issue445MemSubscribeRepo) GetSubscribe(_ context.Context, id int64) (*SubscribeRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneRecordForMemRepo(m.items[id]), nil
}

func (m *issue445MemSubscribeRepo) ListActiveSubscribes(_ context.Context) ([]*SubscribeRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*SubscribeRecord
	for _, it := range m.items {
		out = append(out, cloneRecordForMemRepo(it))
	}
	return out, nil
}

func (m *issue445MemSubscribeRepo) CreateSubscribe(_ context.Context, sub *SubscribeRecord) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	cp := cloneRecordForMemRepo(sub)
	cp.ID = m.nextID
	m.items[cp.ID] = cp
	return cp.ID, nil
}

func (m *issue445MemSubscribeRepo) SaveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[sub.ID] = cloneRecordForMemRepo(sub)
	return nil
}

func (m *issue445MemSubscribeRepo) SaveSubscribeWithoutDecision(_ context.Context, sub *SubscribeRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[sub.ID] = cloneRecordForMemRepo(sub)
	return nil
}

func (m *issue445MemSubscribeRepo) ArchiveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, sub.ID)
	return nil
}

func (m *issue445MemSubscribeRepo) RecordDownloadFailure(context.Context, DownloadFailureRecord) error {
	return nil
}

func (m *issue445MemSubscribeRepo) IsDownloadBlacklisted(context.Context, string, time.Time) (bool, error) {
	return false, nil
}

// TestIssue445_RollbackPersistsBestVersionSatisfiedBeforeSave 验证项 1：
// RollbackSubscribeEpisodes（以及 BackfillSubscribeEpisodes / MutateSubscribeBestVersion）在落盘前
// 完成 EvaluateBestVersionStatus 赋值，确保仓储持久化状态与接口返回值完全一致。
func TestIssue445_RollbackPersistsBestVersionSatisfiedBeforeSave(t *testing.T) {
	ctx := context.Background()

	t.Run("memory_repo_direct_get_subscribe_reflects_updated_best_version_status", func(t *testing.T) {
		memRepo := newIssue445MemSubscribeRepo()
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    memRepo,
			Events:  eventbus.New(16),
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: func() time.Time { return time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC) },
		})

		subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:         "项1持久化校验剧集",
			Year:         "2025",
			Type:         domain.MediaTypeTV,
			TMDBID:       445001,
			Season:       1,
			TotalEpisode: 3,
			BestVersion:  true,
			Username:     "admin",
			State:        SubscribeStateRunning,
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe failed: %v", err)
		}

		// 回填全部 3 集并标记洗版达标 -> 落库后重新 GetSubscribe 应直接读到 BestVersionSatisfied=true 与 [1,2,3]
		bfSub, err := sc.BackfillSubscribeEpisodes(ctx, subID, SubscribeBackfillOptions{
			Episodes:          []int{1, 2, 3},
			MarkBestSatisfied: true,
		})
		if err != nil {
			t.Fatalf("BackfillSubscribeEpisodes failed: %v", err)
		}
		if !bfSub.BestVersionSatisfied || !reflect.DeepEqual(bfSub.BestVersionSatisfiedEpisodes, []int{1, 2, 3}) {
			t.Fatalf("Backfill 返回值应全部达标: sat=%v eps=%v", bfSub.BestVersionSatisfied, bfSub.BestVersionSatisfiedEpisodes)
		}
		persistedAfterBF, err := memRepo.GetSubscribe(ctx, subID)
		if err != nil || persistedAfterBF == nil {
			t.Fatalf("GetSubscribe after backfill failed: %v", err)
		}
		if persistedAfterBF.BestVersionSatisfied != bfSub.BestVersionSatisfied ||
			!reflect.DeepEqual(persistedAfterBF.BestVersionSatisfiedEpisodes, bfSub.BestVersionSatisfiedEpisodes) {
			t.Fatalf("Backfill 落库值与返回值不一致: persisted=(%v,%v) ret=(%v,%v)",
				persistedAfterBF.BestVersionSatisfied, persistedAfterBF.BestVersionSatisfiedEpisodes,
				bfSub.BestVersionSatisfied, bfSub.BestVersionSatisfiedEpisodes)
		}

		// 回退第 2 集 -> 落库后重新 GetSubscribe 应直接读到 BestVersionSatisfied=false 与 [1,3]（不得残留旧值 true / [1,2,3]）
		rbRes, err := sc.RollbackSubscribeEpisodes(ctx, subID, SubscribeRollbackOptions{
			Episodes: []int{2},
		})
		if err != nil || rbRes == nil || !rbRes.Changed || rbRes.Subscribe == nil {
			t.Fatalf("RollbackSubscribeEpisodes failed: res=%+v err=%v", rbRes, err)
		}
		if rbRes.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(rbRes.Subscribe.BestVersionSatisfiedEpisodes, []int{1, 3}) {
			t.Fatalf("Rollback 返回值不正确: sat=%v eps=%v", rbRes.Subscribe.BestVersionSatisfied, rbRes.Subscribe.BestVersionSatisfiedEpisodes)
		}
		persistedAfterRB, err := memRepo.GetSubscribe(ctx, subID)
		if err != nil || persistedAfterRB == nil {
			t.Fatalf("GetSubscribe after rollback failed: %v", err)
		}
		if persistedAfterRB.BestVersionSatisfied != rbRes.Subscribe.BestVersionSatisfied ||
			!reflect.DeepEqual(persistedAfterRB.BestVersionSatisfiedEpisodes, rbRes.Subscribe.BestVersionSatisfiedEpisodes) {
			t.Fatalf("Rollback 落库值与返回值不一致（保存顺序回归）: persisted=(%v,%v) ret=(%v,%v)",
				persistedAfterRB.BestVersionSatisfied, persistedAfterRB.BestVersionSatisfiedEpisodes,
				rbRes.Subscribe.BestVersionSatisfied, rbRes.Subscribe.BestVersionSatisfiedEpisodes)
		}

		// MutateSubscribeBestVersion(rollback) 回滚第 3 集洗版优先级 -> 落库值与返回值同样一致
		bvRes, err := sc.MutateSubscribeBestVersion(ctx, subID, SubscribeBestVersionMutationOptions{
			Action:   BestVersionActionRollback,
			Episodes: []int{3},
		})
		if err != nil || bvRes == nil || bvRes.Subscribe == nil {
			t.Fatalf("MutateSubscribeBestVersion(rollback) failed: %v", err)
		}
		persistedAfterBV, _ := memRepo.GetSubscribe(ctx, subID)
		if persistedAfterBV.BestVersionSatisfied != bvRes.Subscribe.BestVersionSatisfied ||
			!reflect.DeepEqual(persistedAfterBV.BestVersionSatisfiedEpisodes, []int{1}) {
			t.Fatalf("MutateSubscribeBestVersion(rollback) 落库值不一致: persisted=(%v,%v) ret=(%v,%v)",
				persistedAfterBV.BestVersionSatisfied, persistedAfterBV.BestVersionSatisfiedEpisodes,
				bvRes.Subscribe.BestVersionSatisfied, bvRes.Subscribe.BestVersionSatisfiedEpisodes)
		}
	})

	t.Run("sqlite_repo_save_order_and_re_evaluate_consistency", func(t *testing.T) {
		_, baseRepo, bus := newIssue436TestChain(t)
		spyRepo := &issue445SpySubscribeRepo{DBSubscribeRepository: baseRepo}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:    spyRepo,
			Events:  bus,
			SubLock: keylock.NewSubscribeLock(),
			NowFunc: func() time.Time { return time.Date(2026, 12, 27, 18, 5, 0, 0, time.UTC) },
		})

		subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:         "项1SQLite校验剧集",
			Year:         "2025",
			Type:         domain.MediaTypeTV,
			TMDBID:       445002,
			Season:       1,
			TotalEpisode: 2,
			BestVersion:  true,
			Username:     "admin",
			State:        SubscribeStateRunning,
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe failed: %v", err)
		}

		if _, err := sc.BackfillSubscribeEpisodes(ctx, subID, SubscribeBackfillOptions{
			Episodes:          []int{1, 2},
			MarkBestSatisfied: true,
		}); err != nil {
			t.Fatalf("BackfillSubscribeEpisodes failed: %v", err)
		}
		snapBF, ok := spyRepo.lastSnap()
		if !ok || !snapBF.bestVersionSatisfied || !reflect.DeepEqual(snapBF.bestVersionSatisfiedEpisodes, []int{1, 2}) {
			t.Fatalf("Backfill 保存瞬间 BestVersionSatisfied 应已更新: snap=%+v ok=%v", snapBF, ok)
		}

		rbRes, err := sc.RollbackSubscribeEpisodes(ctx, subID, SubscribeRollbackOptions{
			Episodes: []int{2},
		})
		if err != nil || !rbRes.Changed {
			t.Fatalf("RollbackSubscribeEpisodes failed: res=%+v err=%v", rbRes, err)
		}
		snapRB, ok := spyRepo.lastSnap()
		if !ok || snapRB.bestVersionSatisfied || !reflect.DeepEqual(snapRB.bestVersionSatisfiedEpisodes, []int{1}) {
			t.Fatalf("Rollback 保存瞬间 BestVersionSatisfied 应已更新为 (false,[1])，实际=%+v", snapRB)
		}

		// 通过 DB 重新读取订阅并评估（与 GetSubscribe 链路一致），验证与返回值完全一致
		reloaded, err := spyRepo.GetSubscribe(ctx, subID)
		if err != nil || reloaded == nil {
			t.Fatalf("reload from sqlite failed: %v", err)
		}
		sat, satEps := sc.EvaluateBestVersionStatus(ctx, reloaded)
		if sat != rbRes.Subscribe.BestVersionSatisfied || !reflect.DeepEqual(satEps, rbRes.Subscribe.BestVersionSatisfiedEpisodes) {
			t.Fatalf("SQLite 二次读取评估值与返回值不一致: reloaded=(%v,%v) ret=(%v,%v)",
				sat, satEps, rbRes.Subscribe.BestVersionSatisfied, rbRes.Subscribe.BestVersionSatisfiedEpisodes)
		}
	})
}

// TestIssue445_MovieMultiVersionRollbackTopLevelAggregate 验证项 2：
// 电影 + 启用版本规则（单版本 / 多版本 all 模式 / 多版本 any 模式）指定 version_id 回退时，
// 顶层 CompletedEpisodes、LackEpisode、State 与各版本 VersionProgress 的隔离与聚合自洽，且二次读取和重算无倒灌。
func TestIssue445_MovieMultiVersionRollbackTopLevelAggregate(t *testing.T) {
	ctx := context.Background()

	t.Run("single_enabled_version_rule_and_legacy_top_level_no_backflow", func(t *testing.T) {
		sc, repo, _ := newIssue436TestChain(t)

		movieID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:        "单版本规则电影",
			Year:        "2025",
			Type:        domain.MediaTypeMovie,
			TMDBID:      445101,
			BestVersion: true,
			VersionRules: []VersionRule{
				{VersionID: "v1", Name: "4K", BestVersion: true},
			},
			Username: "admin",
			State:    SubscribeStateRunning,
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe failed: %v", err)
		}

		// 1. 正常回填 v1 后指定 version_id="v1" 回退
		if _, err := sc.BackfillSubscribeEpisodes(ctx, movieID, SubscribeBackfillOptions{
			VersionID:         "v1",
			MarkBestSatisfied: true,
		}); err != nil {
			t.Fatalf("Backfill v1 failed: %v", err)
		}
		rb, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{
			VersionID: "v1",
		})
		if err != nil || !rb.Changed || !reflect.DeepEqual(rb.RemovedEpisodes, []int{0}) {
			t.Fatalf("单版本规则电影回退 v1 失败: res=%+v err=%v", rb, err)
		}
		if len(rb.Subscribe.CompletedEpisodes) != 0 || rb.Subscribe.LackEpisode != 1 || rb.Subscribe.BestVersionSatisfied {
			t.Fatalf("单版本规则电影回退后顶层应未完成: comp=%v lack=%d sat=%v",
				rb.Subscribe.CompletedEpisodes, rb.Subscribe.LackEpisode, rb.Subscribe.BestVersionSatisfied)
		}

		// 2. 历史仅顶层残留 CompletedEpisodes=[0]（v1.CompletedEpisodes 为空），指定 version_id="v1" 回退必须清掉顶层并防重算倒灌
		rec, _ := repo.GetSubscribe(ctx, movieID)
		rec.CompletedEpisodes = []int{0}
		rec.LackEpisode = 0
		rec.VersionProgress = map[string]VersionProgress{
			"v1": {Completed: false, LackEpisode: 1},
		}
		if err := repo.SaveSubscribe(ctx, rec); err != nil {
			t.Fatalf("SaveSubscribe legacy fixture failed: %v", err)
		}

		rbLegacy, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{
			VersionID: "v1",
		})
		if err != nil || !rbLegacy.Changed || !reflect.DeepEqual(rbLegacy.RemovedEpisodes, []int{0}) {
			t.Fatalf("历史顶层残留 [0] 回退 v1 应清理成功: res=%+v err=%v", rbLegacy, err)
		}
		if len(rbLegacy.Subscribe.CompletedEpisodes) != 0 || rbLegacy.Subscribe.LackEpisode != 1 {
			t.Fatalf("历史顶层残留 [0] 清理后顶层状态异常: comp=%v lack=%d",
				rbLegacy.Subscribe.CompletedEpisodes, rbLegacy.Subscribe.LackEpisode)
		}

		// 二次读取与 RecomputeSubscribeProgress 均不得倒灌回 v1 或顶层
		recomputed, err := sc.RecomputeSubscribeProgress(ctx, movieID, nil)
		if err != nil || recomputed == nil {
			t.Fatalf("RecomputeSubscribeProgress failed: %v", err)
		}
		if len(recomputed.CompletedEpisodes) != 0 || recomputed.LackEpisode != 1 ||
			len(recomputed.VersionProgress["v1"].CompletedEpisodes) != 0 || recomputed.VersionProgress["v1"].Completed {
			t.Fatalf("单版本规则电影重算发生倒灌: comp=%v lack=%d vp=%+v",
				recomputed.CompletedEpisodes, recomputed.LackEpisode, recomputed.VersionProgress["v1"])
		}
	})

	t.Run("multi_version_all_mode_clears_top_level_and_preserves_other_version", func(t *testing.T) {
		sc, repo, _ := newIssue436TestChain(t)

		movieID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:               "多版本ALL电影",
			Year:               "2025",
			Type:               domain.MediaTypeMovie,
			TMDBID:             445102,
			BestVersion:        true,
			HoldForBestVersion: true,
			VersionMode:        "all",
			VersionRules: []VersionRule{
				{VersionID: "v1", Name: "4K", BestVersion: true},
				{VersionID: "v2", Name: "1080p", BestVersion: true},
			},
			Username: "admin",
			State:    SubscribeStateRunning,
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe failed: %v", err)
		}

		// 仅回填 v1：all 模式下顶层 CompletedEpisodes 应为空且 LackEpisode=1（不得误写 0）
		bfV1, err := sc.BackfillSubscribeEpisodes(ctx, movieID, SubscribeBackfillOptions{
			VersionID:         "v1",
			MarkBestSatisfied: true,
		})
		if err != nil {
			t.Fatalf("Backfill v1 failed: %v", err)
		}
		if len(bfV1.CompletedEpisodes) != 0 || bfV1.LackEpisode != 1 || bfV1.BestVersionSatisfied {
			t.Fatalf("all 模式仅回填 v1 时顶层应未完成且 lack=1: comp=%v lack=%d sat=%v",
				bfV1.CompletedEpisodes, bfV1.LackEpisode, bfV1.BestVersionSatisfied)
		}

		// 再回填 v2：双版本均完成并洗版达标 -> 顶层聚合 CompletedEpisodes=[0], LackEpisode=0, BestVersionSatisfied=true
		bfV2, err := sc.BackfillSubscribeEpisodes(ctx, movieID, SubscribeBackfillOptions{
			VersionID:         "v2",
			MarkBestSatisfied: true,
		})
		if err != nil {
			t.Fatalf("Backfill v2 failed: %v", err)
		}
		if !reflect.DeepEqual(bfV2.CompletedEpisodes, []int{0}) || bfV2.LackEpisode != 0 || !bfV2.BestVersionSatisfied {
			t.Fatalf("all 模式双版本回填后顶层应完成且达标: comp=%v lack=%d sat=%v",
				bfV2.CompletedEpisodes, bfV2.LackEpisode, bfV2.BestVersionSatisfied)
		}

		// 置为 Hold 态以验证回退 v1 后切回 Running 且清除 HoldMode
		full, _ := repo.GetSubscribe(ctx, movieID)
		full.State = SubscribeStateHold
		full.DecisionSummary = &SubscribeDecisionHistory{
			HoldMode: true,
			Rounds:   []DecisionRoundSummary{{RoundID: "r-movie-all-1", Trigger: "schedule"}},
		}
		if err := repo.SaveSubscribe(ctx, full); err != nil {
			t.Fatalf("SaveSubscribe hold fixture failed: %v", err)
		}

		// 指定 version_id="v1" 回退
		rbV1, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{
			VersionID: "v1",
		})
		if err != nil || !rbV1.Changed || !reflect.DeepEqual(rbV1.RemovedEpisodes, []int{0}) {
			t.Fatalf("all 模式电影回退 v1 失败: res=%+v err=%v", rbV1, err)
		}
		if len(rbV1.Subscribe.CompletedEpisodes) != 0 || rbV1.Subscribe.LackEpisode != 1 ||
			rbV1.Subscribe.State != SubscribeStateRunning || rbV1.Subscribe.BestVersionSatisfied {
			t.Fatalf("all 模式回退 v1 后顶层状态未自洽: comp=%v lack=%d state=%s sat=%v",
				rbV1.Subscribe.CompletedEpisodes, rbV1.Subscribe.LackEpisode, rbV1.Subscribe.State, rbV1.Subscribe.BestVersionSatisfied)
		}

		// 校验持久化隔离：v1 已清空，v2 完整保留，HoldMode 清除
		persisted, _ := repo.GetSubscribe(ctx, movieID)
		if len(persisted.CompletedEpisodes) != 0 || persisted.LackEpisode != 1 || persisted.State != SubscribeStateRunning {
			t.Fatalf("all 模式落库顶层状态异常: comp=%v lack=%d state=%s",
				persisted.CompletedEpisodes, persisted.LackEpisode, persisted.State)
		}
		if persisted.DecisionSummary == nil || persisted.DecisionSummary.HoldMode || len(persisted.DecisionSummary.Rounds) != 1 {
			t.Fatalf("HoldMode 应已清除且保留历史 Rounds: %+v", persisted.DecisionSummary)
		}
		vp1 := persisted.VersionProgress["v1"]
		vp2 := persisted.VersionProgress["v2"]
		if len(vp1.CompletedEpisodes) != 0 || vp1.Completed || vp1.LackEpisode != 1 || vp1.CurrentPriority != 0 || len(vp1.EpisodePriority) != 0 {
			t.Fatalf("v1 进度与优先级应完全清空: %+v", vp1)
		}
		if !reflect.DeepEqual(vp2.CompletedEpisodes, []int{0}) || !vp2.Completed || vp2.LackEpisode != 0 || vp2.EpisodePriority["0"] <= 0 {
			t.Fatalf("v2 进度与优先级不得受污染: %+v", vp2)
		}
		byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(persisted)
		if len(byVer["v1"]) != 0 || !reflect.DeepEqual(byVer["v2"], []int{0}) {
			t.Fatalf("多版本显式洗版达标标记应隔离: %+v", byVer)
		}

		// 幂等二次回退 v1 不得报错也不得破坏 v2
		rbDup, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{VersionID: "v1"})
		if err != nil || rbDup.Changed {
			t.Fatalf("二次回退 v1 应幂等返回 Changed=false: res=%+v err=%v", rbDup, err)
		}

		// RecomputeSubscribeProgress 二次重算保持一致无倒灌
		recomputed, err := sc.RecomputeSubscribeProgress(ctx, movieID, nil)
		if err != nil || len(recomputed.CompletedEpisodes) != 0 || recomputed.LackEpisode != 1 ||
			len(recomputed.VersionProgress["v1"].CompletedEpisodes) != 0 ||
			!reflect.DeepEqual(recomputed.VersionProgress["v2"].CompletedEpisodes, []int{0}) {
			t.Fatalf("all 模式重算异常: err=%v comp=%v lack=%d vp=%+v",
				err, recomputed.CompletedEpisodes, recomputed.LackEpisode, recomputed.VersionProgress)
		}

		// 脏数据自愈：v1 未完成、v2 完成，但顶层错误残留 [0]，再次回退 v1 应清理过期顶层 [0]
		dirty, _ := repo.GetSubscribe(ctx, movieID)
		dirty.CompletedEpisodes = []int{0}
		dirty.LackEpisode = 0
		if err := repo.SaveSubscribe(ctx, dirty); err != nil {
			t.Fatalf("SaveSubscribe dirty fixture failed: %v", err)
		}
		healed, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{VersionID: "v1"})
		if err != nil || !healed.Changed || len(healed.Subscribe.CompletedEpisodes) != 0 || healed.Subscribe.LackEpisode != 1 {
			t.Fatalf("all 模式脏顶层 [0] 未被清理: res=%+v err=%v", healed, err)
		}
	})

	t.Run("multi_version_any_mode_respects_other_completed_version_and_clears_when_all_empty", func(t *testing.T) {
		sc, repo, _ := newIssue436TestChain(t)

		movieID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:        "多版本ANY电影",
			Year:        "2025",
			Type:        domain.MediaTypeMovie,
			TMDBID:      445103,
			BestVersion: true,
			VersionMode: "any",
			VersionRules: []VersionRule{
				{VersionID: "v1", Name: "4K", BestVersion: true},
				{VersionID: "v2", Name: "1080p", BestVersion: true},
			},
			Username: "admin",
			State:    SubscribeStateRunning,
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe failed: %v", err)
		}

		// 1. 双版本均完成并达标：回退 v1 后，v2 仍完成 -> any 模式顶层保持 [0]、lack=0、sat=true
		for _, vid := range []string{"v1", "v2"} {
			if _, err := sc.BackfillSubscribeEpisodes(ctx, movieID, SubscribeBackfillOptions{
				VersionID:         vid,
				MarkBestSatisfied: true,
			}); err != nil {
				t.Fatalf("Backfill %s failed: %v", vid, err)
			}
		}

		rbV1, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{VersionID: "v1"})
		if err != nil || !rbV1.Changed || !reflect.DeepEqual(rbV1.RemovedEpisodes, []int{0}) {
			t.Fatalf("any 模式回退 v1 失败: res=%+v err=%v", rbV1, err)
		}
		if !reflect.DeepEqual(rbV1.Subscribe.CompletedEpisodes, []int{0}) || rbV1.Subscribe.LackEpisode != 0 || !rbV1.Subscribe.BestVersionSatisfied {
			t.Fatalf("any 模式 v2 仍完成达标时顶层应保持 [0]/lack=0/sat=true: comp=%v lack=%d sat=%v",
				rbV1.Subscribe.CompletedEpisodes, rbV1.Subscribe.LackEpisode, rbV1.Subscribe.BestVersionSatisfied)
		}
		afterV1, _ := repo.GetSubscribe(ctx, movieID)
		if len(afterV1.VersionProgress["v1"].CompletedEpisodes) != 0 ||
			!reflect.DeepEqual(afterV1.VersionProgress["v2"].CompletedEpisodes, []int{0}) {
			t.Fatalf("any 模式 v1/v2 隔离异常: vp=%+v", afterV1.VersionProgress)
		}

		// 2. 继续回退 v2：不再有任何启用版本完成 -> 顶层必须清空 CompletedEpisodes=[]、LackEpisode=1、sat=false
		rbV2, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{VersionID: "v2"})
		if err != nil || !rbV2.Changed || !reflect.DeepEqual(rbV2.RemovedEpisodes, []int{0}) {
			t.Fatalf("any 模式回退 v2 失败: res=%+v err=%v", rbV2, err)
		}
		if len(rbV2.Subscribe.CompletedEpisodes) != 0 || rbV2.Subscribe.LackEpisode != 1 || rbV2.Subscribe.BestVersionSatisfied {
			t.Fatalf("any 模式全部版本回退后顶层应清空: comp=%v lack=%d sat=%v",
				rbV2.Subscribe.CompletedEpisodes, rbV2.Subscribe.LackEpisode, rbV2.Subscribe.BestVersionSatisfied)
		}
		recomputed, err := sc.RecomputeSubscribeProgress(ctx, movieID, nil)
		if err != nil || len(recomputed.CompletedEpisodes) != 0 || recomputed.LackEpisode != 1 ||
			len(recomputed.VersionProgress["v1"].CompletedEpisodes) != 0 ||
			len(recomputed.VersionProgress["v2"].CompletedEpisodes) != 0 {
			t.Fatalf("any 模式全部回退后重算发生倒灌: err=%v comp=%v lack=%d vp=%+v",
				err, recomputed.CompletedEpisodes, recomputed.LackEpisode, recomputed.VersionProgress)
		}

		// 3. 历史孤立顶层 [0]（v1/v2 VersionProgress 均为空）：回退首个启用版本 v1 应清掉孤立顶层，防重算倒灌
		orphan, _ := repo.GetSubscribe(ctx, movieID)
		orphan.CompletedEpisodes = []int{0}
		orphan.LackEpisode = 0
		if err := repo.SaveSubscribe(ctx, orphan); err != nil {
			t.Fatalf("SaveSubscribe orphan fixture failed: %v", err)
		}
		rbOrphan, err := sc.RollbackSubscribeEpisodes(ctx, movieID, SubscribeRollbackOptions{VersionID: "v1"})
		if err != nil || !rbOrphan.Changed || len(rbOrphan.Subscribe.CompletedEpisodes) != 0 || rbOrphan.Subscribe.LackEpisode != 1 {
			t.Fatalf("any 模式孤立顶层 [0] 回退 v1 应清理成功: res=%+v err=%v", rbOrphan, err)
		}
		recomputedOrphan, err := sc.RecomputeSubscribeProgress(ctx, movieID, nil)
		if err != nil || len(recomputedOrphan.CompletedEpisodes) != 0 || recomputedOrphan.LackEpisode != 1 {
			t.Fatalf("any 模式孤立顶层清理后重算发生倒灌: err=%v comp=%v lack=%d",
				err, recomputedOrphan.CompletedEpisodes, recomputedOrphan.LackEpisode)
		}
	})
}
