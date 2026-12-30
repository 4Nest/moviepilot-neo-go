package chain

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// MaxBackfillEpisodeNumber 限制受控回填与洗版分集操作允许的最大合法集号，防止异常大数撑爆存储。
	MaxBackfillEpisodeNumber = 5000
	// maxEncodableL3Score 与 internal/domain/filter.go 中 priorityScoreMaxL3 对齐（1999 - 500 = 1499）。
	maxEncodableL3Score = 1499

	// BestVersionActionMarkSatisfied 标记整部或指定分集已达到洗版顶档。
	BestVersionActionMarkSatisfied = "mark_satisfied"
	// BestVersionActionRollback 回滚整部或指定分集的洗版优先级以恢复重洗。
	BestVersionActionRollback = "rollback"

	noteKeyBestVersionSatisfiedEpisodes          = "best_version_satisfied_episodes"
	noteKeyBestVersionSatisfiedEpisodesByVersion = "best_version_satisfied_episodes_by_version"
)

// SubscribeBackfillOptions 描述宿主受控已入库集数回填参数。
type SubscribeBackfillOptions struct {
	Episodes          []int
	VersionID         string
	MarkBestSatisfied bool
}

// SubscribeRollbackOptions 描述宿主受控已完成集数回退参数。
type SubscribeRollbackOptions struct {
	Episodes  []int
	VersionID string
}

// SubscribeRollbackResult 返回已完成集数回退后的最新订阅视图与实质变更明细。
type SubscribeRollbackResult struct {
	Subscribe       *SubscribeRecord
	Changed         bool
	RemovedEpisodes []int
}

// SubscribeBestVersionMutationOptions 描述宿主受控洗版达标与优先级回滚参数。
type SubscribeBestVersionMutationOptions struct {
	Action            string
	Episodes          []int
	VersionID         string
	ArchiveIfComplete bool
}

// SubscribeBestVersionMutationResult 返回洗版状态变更后的最新订阅视图与归档标记。
type SubscribeBestVersionMutationResult struct {
	Subscribe *SubscribeRecord
	Archived  bool
}

func isAnyBestVersionEnabled(sub *SubscribeRecord) bool {
	if sub == nil {
		return false
	}
	if sub.BestVersion || sub.HoldForBestVersion {
		return true
	}
	for _, r := range sub.VersionRules {
		if r.IsEnabled() && (r.IsBestVersionEnabled() || r.HoldForBest) {
			return true
		}
	}
	return false
}

func isVersionBestVersionEnabled(sub *SubscribeRecord, versionID string) bool {
	if sub == nil {
		return false
	}
	vid := strings.TrimSpace(versionID)
	if vid == "" || len(sub.VersionRules) == 0 {
		return isAnyBestVersionEnabled(sub)
	}
	for idx, r := range sub.VersionRules {
		if !r.IsEnabled() {
			continue
		}
		if r.ResolvedID(idx) == vid {
			return r.IsBestVersionEnabled() || r.HoldForBest || sub.BestVersion || sub.HoldForBestVersion
		}
	}
	return false
}

func parseEpisodeListFromAny(raw any) []int {
	if raw == nil {
		return nil
	}
	seen := make(map[int]struct{})
	out := make([]int, 0)
	addEp := func(ep int) {
		if ep < 0 || ep > MaxBackfillEpisodeNumber {
			return
		}
		if _, dup := seen[ep]; dup {
			return
		}
		seen[ep] = struct{}{}
		out = append(out, ep)
	}
	switch arr := raw.(type) {
	case []int:
		for _, ep := range arr {
			addEp(ep)
		}
	case []any:
		for _, item := range arr {
			switch v := item.(type) {
			case float64:
				if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v {
					addEp(int(v))
				}
			case int:
				addEp(v)
			case int64:
				addEp(int(v))
			case string:
				if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					addEp(n)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Ints(out)
	return out
}

func normalizeEpisodeList(eps []int) []int {
	if len(eps) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(eps))
	clean := make([]int, 0, len(eps))
	for _, ep := range eps {
		if ep < 0 || ep > MaxBackfillEpisodeNumber {
			continue
		}
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}
		clean = append(clean, ep)
	}
	if len(clean) == 0 {
		return nil
	}
	sort.Ints(clean)
	return clean
}

func extractExplicitBestVersionSatisfiedEpisodes(sub *SubscribeRecord) []int {
	if sub == nil || sub.Note == nil {
		return nil
	}
	raw, exists := sub.Note[noteKeyBestVersionSatisfiedEpisodes]
	if !exists {
		return nil
	}
	return parseEpisodeListFromAny(raw)
}

func extractExplicitBestVersionSatisfiedEpisodesByVersion(sub *SubscribeRecord) map[string][]int {
	if sub == nil || sub.Note == nil {
		return nil
	}
	raw, exists := sub.Note[noteKeyBestVersionSatisfiedEpisodesByVersion]
	if !exists || raw == nil {
		return nil
	}
	out := make(map[string][]int)
	switch m := raw.(type) {
	case map[string][]int:
		for k, v := range m {
			vid := strings.TrimSpace(k)
			if vid == "" {
				continue
			}
			if clean := normalizeEpisodeList(v); len(clean) > 0 {
				out[vid] = clean
			}
		}
	case map[string]any:
		for k, v := range m {
			vid := strings.TrimSpace(k)
			if vid == "" {
				continue
			}
			if clean := parseEpisodeListFromAny(v); len(clean) > 0 {
				out[vid] = clean
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func setExplicitBestVersionSatisfiedEpisodes(sub *SubscribeRecord, eps []int) {
	if sub == nil {
		return
	}
	clean := normalizeEpisodeList(eps)
	if len(clean) == 0 {
		if sub.Note != nil {
			delete(sub.Note, noteKeyBestVersionSatisfiedEpisodes)
		}
		return
	}
	if sub.Note == nil {
		sub.Note = make(map[string]any)
	}
	sub.Note[noteKeyBestVersionSatisfiedEpisodes] = clean
}

func setExplicitBestVersionSatisfiedEpisodesByVersion(sub *SubscribeRecord, byVersion map[string][]int) {
	if sub == nil {
		return
	}
	cleaned := make(map[string][]int)
	for k, v := range byVersion {
		vid := strings.TrimSpace(k)
		if vid == "" {
			continue
		}
		if norm := normalizeEpisodeList(v); len(norm) > 0 {
			cleaned[vid] = norm
		}
	}
	if len(cleaned) == 0 {
		if sub.Note != nil {
			delete(sub.Note, noteKeyBestVersionSatisfiedEpisodesByVersion)
		}
		return
	}
	if sub.Note == nil {
		sub.Note = make(map[string]any)
	}
	sub.Note[noteKeyBestVersionSatisfiedEpisodesByVersion] = cleaned
}

func extractExplicitBestVersionSatisfiedEpisodesForVersion(sub *SubscribeRecord, versionID string) []int {
	if sub == nil {
		return nil
	}
	vid := strings.TrimSpace(versionID)
	if vid != "" && len(sub.VersionRules) > 0 {
		// 多版本场景按 versionID 严格隔离，绝不回退读取订阅级全局键以免跨版本串味
		byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub)
		if byVer == nil {
			return nil
		}
		return byVer[vid]
	}
	return extractExplicitBestVersionSatisfiedEpisodes(sub)
}

func isExplicitBestVersionSatisfiedEpisode(sub *SubscribeRecord, versionID string, episode int) bool {
	for _, ep := range extractExplicitBestVersionSatisfiedEpisodesForVersion(sub, versionID) {
		if ep == episode {
			return true
		}
	}
	return false
}

func validateVersionIDForSubscribe(sub *SubscribeRecord, versionID string) (string, error) {
	vid := strings.TrimSpace(versionID)
	if vid == "" {
		return "", nil
	}
	if sub == nil || len(sub.VersionRules) == 0 {
		return "", fmt.Errorf("%w: 该订阅未配置多版本规则，不能指定 version_id", ErrInvalidSubscribeParam)
	}
	for idx, r := range sub.VersionRules {
		if r.ResolvedID(idx) == vid {
			if !r.IsEnabled() {
				return "", fmt.Errorf("%w: 版本规则 %s 当前已禁用", ErrInvalidSubscribeParam, vid)
			}
			return vid, nil
		}
	}
	return "", fmt.Errorf("%w: 未找到指定的版本规则 %s", ErrInvalidSubscribeParam, vid)
}

func (c *SubscribeChain) resolveFilterScopeStatsForVersion(
	sub *SubscribeRecord,
	versionID string,
) (tierCount int, maxPossibleL3 int, upgradeDelta int, ok bool) {
	if c == nil || c.deps.Filter == nil || sub == nil {
		return 0, 0, 0, false
	}
	effSub, useBestScene := resolveEffectiveScopeForVersion(sub, versionID)
	var ordered []string
	if effSub != nil && len(effSub.FilterGroups) > 0 {
		ordered = append([]string(nil), effSub.FilterGroups...)
	} else if len(sub.FilterGroups) > 0 {
		ordered = append([]string(nil), sub.FilterGroups...)
	}
	profileName := ""
	var orderedNames []string
	if len(ordered) > 1 {
		orderedNames = ordered
	} else if len(ordered) == 1 {
		profileName = strings.TrimSpace(ordered[0])
	}
	scene := "subscribe"
	if useBestScene {
		scene = "best_version"
	}

	resolvedDelta := 0
	if statsProvider, okSP := c.deps.Filter.(filterMediaScopeStatsProvider); okSP {
		tierCount, maxPossibleL3, resolvedDelta, ok = statsProvider.ResolveMediaScopeStats(profileName, domain.FilterMediaContext{
			MediaType:        sub.Type,
			Category:         strings.TrimSpace(sub.MediaCategory),
			OrderedRuleNames: orderedNames,
			Scene:            scene,
		})
	}
	if !ok {
		provider, okFP := c.deps.Filter.(filterProfileProvider)
		if !okFP {
			return 0, 0, 0, false
		}
		if len(ordered) > 1 {
			const maxCombinedTiers = 10000
			combinedTiers := 1
			totalMaxL3 := 0
			matchedAny := false
			for _, name := range ordered {
				prof, found := resolveFilterProfileFromProvider(provider, name)
				if !found {
					return 0, 0, 0, false
				}
				matchedAny = true
				tc := len(prof.L2Tiers)
				if tc < 1 {
					tc = 1
				}
				if combinedTiers <= maxCombinedTiers/tc {
					combinedTiers *= tc
				}
				for _, w := range prof.L3Weights {
					if w.Weight > 0 {
						totalMaxL3 += w.Weight
					}
				}
				if resolvedDelta <= 0 && prof.UpgradeMinDelta > 0 {
					resolvedDelta = prof.UpgradeMinDelta
				}
			}
			if !matchedAny {
				return 0, 0, 0, false
			}
			tierCount = combinedTiers
			maxPossibleL3 = totalMaxL3
			ok = true
		} else {
			prof, found := resolveFilterProfileFromProvider(provider, profileName)
			if !found {
				return 0, 0, 0, false
			}
			tierCount = len(prof.L2Tiers)
			if tierCount < 1 {
				tierCount = 1
			}
			for _, w := range prof.L3Weights {
				if w.Weight > 0 {
					maxPossibleL3 += w.Weight
				}
			}
			resolvedDelta = prof.UpgradeMinDelta
			ok = true
		}
	}
	if tierCount < 1 {
		tierCount = 1
	}
	upgradeDelta = sub.UpgradeMinDelta
	if versionID != "" && len(sub.VersionRules) > 0 {
		for idx, rule := range sub.VersionRules {
			if rule.IsEnabled() && rule.ResolvedID(idx) == versionID && rule.UpgradeMinDelta > 0 {
				upgradeDelta = rule.UpgradeMinDelta
				break
			}
		}
	}
	if upgradeDelta <= 0 {
		upgradeDelta = resolvedDelta
	}
	if upgradeDelta <= 0 {
		upgradeDelta = 10
	}
	return tierCount, maxPossibleL3, upgradeDelta, true
}

// resolveTopTierEncodedPriority 依据订阅当前生效过滤规则组计算宿主内部洗版顶档优先级编码，
// 彻底隔离外部插件与 Neo 内部 EncodePriority 公式。
func (c *SubscribeChain) resolveTopTierEncodedPriority(sub *SubscribeRecord, versionID string) int {
	if tierCount, maxPossibleL3, _, ok := c.resolveFilterScopeStatsForVersion(sub, versionID); ok {
		return domain.EncodePriority(tierCount, 0, maxPossibleL3)
	}
	return domain.EncodePriority(1, 0, maxEncodableL3Score)
}

func (c *SubscribeChain) isSingleEpisodeBestVersionSatisfied(
	ctx context.Context,
	sub *SubscribeRecord,
	versionID string,
	ep int,
) bool {
	if sub == nil || !isVersionBestVersionEnabled(sub, versionID) {
		return false
	}
	if isTopTierReached(sub) {
		return true
	}
	profileName := ""
	if versionID != "" && len(sub.VersionRules) > 0 {
		for idx, r := range sub.VersionRules {
			if r.IsEnabled() && r.ResolvedID(idx) == versionID {
				if fgs := r.resolvedFilterGroups(); len(fgs) > 0 {
					profileName = fgs[0]
				}
				break
			}
		}
	}
	if profileName == "" && len(sub.FilterGroups) > 0 {
		profileName = sub.FilterGroups[0]
	}

	enc, realDec, usedReal := c.evaluateExistingMediaBaselineDetailForVersion(ctx, sub, versionID, profileName, ep)
	if enc <= 0 {
		return false
	}
	tierCount, maxPossibleL3, upgradeDelta, ok := c.resolveFilterScopeStatsForVersion(sub, versionID)
	if !ok {
		defaultTop := domain.EncodePriority(1, 0, maxEncodableL3Score)
		return isExplicitBestVersionSatisfiedEpisode(sub, versionID, ep) || enc >= defaultTop
	}
	effectiveMaxL3 := maxPossibleL3
	if effectiveMaxL3 > maxEncodableL3Score {
		effectiveMaxL3 = maxEncodableL3Score
	}
	if usedReal && realDec != nil {
		if realDec.TierCount > 0 && realDec.TierCount != tierCount {
			return false
		}
		if realDec.TierIndex != 0 {
			return false
		}
		realL3 := realDec.L3Score
		if realL3 > maxEncodableL3Score {
			realL3 = maxEncodableL3Score
		}
		return (effectiveMaxL3 - realL3) < upgradeDelta
	}
	tierIdx, curL3, valid := domain.DecodePriorityChecked(enc, tierCount)
	if !valid || tierIdx != 0 {
		return false
	}
	return (effectiveMaxL3 - curL3) < upgradeDelta
}

// EvaluateBestVersionStatus 统一计算订阅的只读洗版达标契约（整部 best_version_satisfied 与电视剧分集 best_version_satisfied_episodes）。
// 复用与宿主洗版封顶归档完全同源的规则组与优先级编码判定逻辑，避免插件依赖上游不存在的 priority == 100 约定。
func (c *SubscribeChain) EvaluateBestVersionStatus(ctx context.Context, sub *SubscribeRecord) (bool, []int) {
	if sub == nil || !isAnyBestVersionEnabled(sub) {
		return false, nil
	}
	if c == nil {
		return EvaluateBestVersionStatusFallback(sub)
	}

	allCollected, wantHold, wantKeepBest, topTierReached := c.evaluateCollectionCompletion(ctx, sub)
	overallSatisfied := allCollected && (wantHold || wantKeepBest) && topTierReached

	if sub.Type == domain.MediaTypeMovie {
		return overallSatisfied, nil
	}

	candSet := make(map[int]struct{})
	for _, ep := range sub.CompletedEpisodes {
		if ep > 0 {
			candSet[ep] = struct{}{}
		}
	}
	for k, p := range sub.EpisodePriority {
		if p <= 0 {
			continue
		}
		if ep, err := strconv.Atoi(strings.TrimSpace(k)); err == nil && ep > 0 {
			candSet[ep] = struct{}{}
		}
	}
	for _, ep := range extractExplicitBestVersionSatisfiedEpisodes(sub) {
		if ep > 0 {
			candSet[ep] = struct{}{}
		}
	}
	for _, vp := range sub.VersionProgress {
		for _, ep := range vp.CompletedEpisodes {
			if ep > 0 {
				candSet[ep] = struct{}{}
			}
		}
		for k, p := range vp.EpisodePriority {
			if p <= 0 {
				continue
			}
			if ep, err := strconv.Atoi(strings.TrimSpace(k)); err == nil && ep > 0 {
				candSet[ep] = struct{}{}
			}
		}
	}
	for _, eps := range extractExplicitBestVersionSatisfiedEpisodesByVersion(sub) {
		for _, ep := range eps {
			if ep > 0 {
				candSet[ep] = struct{}{}
			}
		}
	}
	if len(candSet) == 0 {
		return overallSatisfied, nil
	}

	cands := make([]int, 0, len(candSet))
	for ep := range candSet {
		cands = append(cands, ep)
	}
	sort.Ints(cands)

	enabled := enabledIndexedVersionRules(sub)
	var satEps []int
	if len(enabled) == 0 {
		for _, ep := range cands {
			if c.isSingleEpisodeBestVersionSatisfied(ctx, sub, "", ep) {
				satEps = append(satEps, ep)
			}
		}
		return overallSatisfied, satEps
	}

	modeAny := strings.EqualFold(strings.TrimSpace(sub.VersionMode), "any")
	var bestEnabled []indexedVersionRule
	for _, ir := range enabled {
		if ir.Rule.IsBestVersionEnabled() || ir.Rule.HoldForBest || sub.BestVersion || sub.HoldForBestVersion {
			bestEnabled = append(bestEnabled, ir)
		}
	}
	if len(bestEnabled) == 0 {
		return overallSatisfied, nil
	}
	for _, ep := range cands {
		epSat := !modeAny
		for _, ir := range bestEnabled {
			ok := c.isSingleEpisodeBestVersionSatisfied(ctx, sub, ir.Rule.ResolvedID(ir.Index), ep)
			if modeAny {
				if ok {
					epSat = true
					break
				}
			} else if !ok {
				epSat = false
				break
			}
		}
		if epSat {
			satEps = append(satEps, ep)
		}
	}
	return overallSatisfied, satEps
}

// EvaluateBestVersionStatusFallback 在未装配 SubscribeChain 时提供基于订阅持久化运行态的轻量降级评估。
func EvaluateBestVersionStatusFallback(sub *SubscribeRecord) (bool, []int) {
	if sub == nil || !isAnyBestVersionEnabled(sub) {
		return false, nil
	}
	defaultTop := domain.EncodePriority(1, 0, maxEncodableL3Score)
	enabled := enabledIndexedVersionRules(sub)
	if sub.Type == domain.MediaTypeMovie {
		if len(sub.CompletedEpisodes) == 0 {
			return false, nil
		}
		if isTopTierReached(sub) {
			return true, nil
		}
		if len(enabled) > 0 {
			modeAny := strings.EqualFold(strings.TrimSpace(sub.VersionMode), "any")
			var bestEnabled []indexedVersionRule
			for _, ir := range enabled {
				if ir.Rule.IsBestVersionEnabled() || ir.Rule.HoldForBest || sub.BestVersion || sub.HoldForBestVersion {
					bestEnabled = append(bestEnabled, ir)
				}
			}
			if len(bestEnabled) == 0 {
				return false, nil
			}
			sat := !modeAny
			for _, ir := range bestEnabled {
				vid := ir.Rule.ResolvedID(ir.Index)
				vp := sub.VersionProgress[vid]
				vOK := isExplicitBestVersionSatisfiedEpisode(sub, vid, 0) || vp.CurrentPriority >= defaultTop || vp.EpisodePriority["0"] >= defaultTop
				if modeAny {
					if vOK {
						return true, nil
					}
				} else if !vOK {
					sat = false
					break
				}
			}
			return sat, nil
		}
		if isExplicitBestVersionSatisfiedEpisode(sub, "", 0) {
			return true, nil
		}
		if sub.CurrentPriority >= defaultTop || sub.EpisodePriority["0"] >= defaultTop {
			return true, nil
		}
		return false, nil
	}

	satSet := make(map[int]struct{})
	if len(enabled) > 0 {
		modeAny := strings.EqualFold(strings.TrimSpace(sub.VersionMode), "any")
		var bestEnabled []indexedVersionRule
		for _, ir := range enabled {
			if ir.Rule.IsBestVersionEnabled() || ir.Rule.HoldForBest || sub.BestVersion || sub.HoldForBestVersion {
				bestEnabled = append(bestEnabled, ir)
			}
		}
		candSet := make(map[int]struct{})
		for _, ep := range sub.CompletedEpisodes {
			if ep > 0 {
				candSet[ep] = struct{}{}
			}
		}
		for _, vp := range sub.VersionProgress {
			for k, p := range vp.EpisodePriority {
				if p <= 0 {
					continue
				}
				if ep, err := strconv.Atoi(strings.TrimSpace(k)); err == nil && ep > 0 {
					candSet[ep] = struct{}{}
				}
			}
		}
		for _, eps := range extractExplicitBestVersionSatisfiedEpisodesByVersion(sub) {
			for _, ep := range eps {
				if ep > 0 {
					candSet[ep] = struct{}{}
				}
			}
		}
		for ep := range candSet {
			if isTopTierReached(sub) {
				satSet[ep] = struct{}{}
				continue
			}
			if len(bestEnabled) == 0 {
				continue
			}
			epSat := !modeAny
			for _, ir := range bestEnabled {
				vid := ir.Rule.ResolvedID(ir.Index)
				vp := sub.VersionProgress[vid]
				epKey := strconv.Itoa(ep)
				vOK := (vp.EpisodePriority[epKey] > 0 && isExplicitBestVersionSatisfiedEpisode(sub, vid, ep)) || vp.EpisodePriority[epKey] >= defaultTop
				if modeAny {
					if vOK {
						epSat = true
						break
					}
				} else if !vOK {
					epSat = false
					break
				}
			}
			if epSat {
				satSet[ep] = struct{}{}
			}
		}
	} else {
		for _, ep := range extractExplicitBestVersionSatisfiedEpisodes(sub) {
			if ep > 0 {
				satSet[ep] = struct{}{}
			}
		}
		if isTopTierReached(sub) {
			for _, ep := range sub.CompletedEpisodes {
				if ep > 0 {
					satSet[ep] = struct{}{}
				}
			}
		}
		for k, p := range sub.EpisodePriority {
			if p < defaultTop {
				continue
			}
			if ep, err := strconv.Atoi(strings.TrimSpace(k)); err == nil && ep > 0 {
				satSet[ep] = struct{}{}
			}
		}
	}

	var satEps []int
	for ep := range satSet {
		satEps = append(satEps, ep)
	}
	sort.Ints(satEps)
	expected := expectedEpisodeRange(sub)
	overall := isTopTierReached(sub) && len(sub.CompletedEpisodes) > 0 && sub.LackEpisode == 0 && (len(expected) > 0)
	if !overall && len(expected) > 0 && sub.LackEpisode == 0 {
		allSat := true
		for _, ep := range expected {
			if _, ok := satSet[ep]; !ok {
				allSat = false
				break
			}
		}
		overall = allSat
	}
	return overall, satEps
}

// VersionBestVersionStatus 表示多版本订阅下单个版本的只读缺集与洗版达标评估结果。
type VersionBestVersionStatus struct {
	MissingEpisodes              []int
	BestVersionSatisfied         bool
	BestVersionSatisfiedEpisodes []int
}

func computeVersionMissingEpisodes(sub *SubscribeRecord, vp VersionProgress) []int {
	if sub == nil || sub.Type == domain.MediaTypeMovie {
		return nil
	}
	expected := expectedEpisodeRange(sub)
	if len(expected) == 0 {
		return nil
	}
	compSet := make(map[int]struct{}, len(vp.CompletedEpisodes))
	for _, ep := range vp.CompletedEpisodes {
		if ep > 0 {
			compSet[ep] = struct{}{}
		}
	}
	var missing []int
	for _, ep := range expected {
		if ep <= 0 {
			continue
		}
		if _, ok := compSet[ep]; !ok {
			missing = append(missing, ep)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return missing
}

func resolveVersionRuleForProgress(sub *SubscribeRecord, versionID string) (rule VersionRule, matched bool, bestEnabled bool) {
	if sub == nil {
		return VersionRule{}, false, false
	}
	vid := strings.TrimSpace(versionID)
	if vid != "" && len(sub.VersionRules) > 0 {
		for idx, r := range sub.VersionRules {
			if r.ResolvedID(idx) == vid {
				if !r.IsEnabled() {
					return r, true, false
				}
				return r, true, r.IsBestVersionEnabled() || r.HoldForBest || sub.BestVersion || sub.HoldForBestVersion
			}
		}
		return VersionRule{}, false, false
	}
	return VersionRule{}, false, sub.BestVersion || sub.HoldForBestVersion
}

// EvaluateVersionBestVersionStatus 统一计算多版本订阅下单个版本的只读缺集与洗版达标摘要。
func (c *SubscribeChain) EvaluateVersionBestVersionStatus(
	ctx context.Context,
	sub *SubscribeRecord,
	versionID string,
) VersionBestVersionStatus {
	if sub == nil {
		return VersionBestVersionStatus{}
	}
	vid := strings.TrimSpace(versionID)
	if vid == "" || sub.VersionProgress == nil {
		return VersionBestVersionStatus{}
	}
	vp, exists := sub.VersionProgress[vid]
	if !exists {
		return VersionBestVersionStatus{}
	}
	if c == nil {
		return EvaluateVersionBestVersionStatusFallback(sub, vid)
	}
	out := VersionBestVersionStatus{
		MissingEpisodes: computeVersionMissingEpisodes(sub, vp),
	}
	rule, matchedRule, bestEnabled := resolveVersionRuleForProgress(sub, vid)
	if !bestEnabled {
		return out
	}
	// 无对应启用 VersionRule 时（例如历史残留 VersionProgress），回退至版本局部持久化评估避免串读订阅级字段。
	if !matchedRule {
		return EvaluateVersionBestVersionStatusFallback(sub, vid)
	}

	prof := ""
	if fgs := rule.resolvedFilterGroups(); len(fgs) > 0 {
		prof = fgs[0]
	} else if len(sub.FilterGroups) > 0 {
		prof = sub.FilterGroups[0]
	}
	delta := rule.UpgradeMinDelta
	if delta <= 0 {
		delta = sub.UpgradeMinDelta
	}

	if sub.Type == domain.MediaTypeMovie {
		if !vp.Completed && len(vp.CompletedEpisodes) == 0 {
			return out
		}
		completed := vp.CompletedEpisodes
		if len(completed) == 0 {
			completed = []int{0}
		}
		out.BestVersionSatisfied = isExplicitBestVersionSatisfiedEpisode(sub, vid, 0) ||
			c.isTopTierReachedForScope(ctx, sub, vid, prof, completed, delta)
		return out
	}

	candSet := make(map[int]struct{})
	for _, ep := range vp.CompletedEpisodes {
		if ep > 0 {
			candSet[ep] = struct{}{}
		}
	}
	for k, p := range vp.EpisodePriority {
		if p <= 0 {
			continue
		}
		if ep, err := strconv.Atoi(strings.TrimSpace(k)); err == nil && ep > 0 {
			candSet[ep] = struct{}{}
		}
	}
	for _, ep := range extractExplicitBestVersionSatisfiedEpisodesForVersion(sub, vid) {
		if ep > 0 {
			candSet[ep] = struct{}{}
		}
	}
	if len(candSet) > 0 {
		cands := make([]int, 0, len(candSet))
		for ep := range candSet {
			cands = append(cands, ep)
		}
		sort.Ints(cands)
		for _, ep := range cands {
			if c.isSingleEpisodeBestVersionSatisfied(ctx, sub, vid, ep) {
				out.BestVersionSatisfiedEpisodes = append(out.BestVersionSatisfiedEpisodes, ep)
			}
		}
	}

	expected := expectedEpisodeRange(sub)
	allCollected := len(expected) > 0 && len(out.MissingEpisodes) == 0 && (vp.Completed || len(vp.CompletedEpisodes) > 0)
	if allCollected {
		completed := vp.CompletedEpisodes
		if len(completed) == 0 {
			completed = expected
		}
		if c.isTopTierReachedForScope(ctx, sub, vid, prof, completed, delta) {
			out.BestVersionSatisfied = true
		} else if len(out.BestVersionSatisfiedEpisodes) >= len(expected) {
			satSet := make(map[int]struct{}, len(out.BestVersionSatisfiedEpisodes))
			for _, ep := range out.BestVersionSatisfiedEpisodes {
				satSet[ep] = struct{}{}
			}
			allSat := true
			for _, ep := range expected {
				if _, ok := satSet[ep]; !ok {
					allSat = false
					break
				}
			}
			out.BestVersionSatisfied = allSat
		}
	}
	return out
}

// EvaluateVersionBestVersionStatusFallback 在未装配 SubscribeChain 或无匹配规则时提供基于版本持久化状态的轻量只读评估。
func EvaluateVersionBestVersionStatusFallback(sub *SubscribeRecord, versionID string) VersionBestVersionStatus {
	if sub == nil {
		return VersionBestVersionStatus{}
	}
	vid := strings.TrimSpace(versionID)
	if vid == "" || sub.VersionProgress == nil {
		return VersionBestVersionStatus{}
	}
	vp, exists := sub.VersionProgress[vid]
	if !exists {
		return VersionBestVersionStatus{}
	}
	out := VersionBestVersionStatus{
		MissingEpisodes: computeVersionMissingEpisodes(sub, vp),
	}
	_, _, bestEnabled := resolveVersionRuleForProgress(sub, vid)
	if !bestEnabled {
		return out
	}
	defaultTop := domain.EncodePriority(1, 0, maxEncodableL3Score)
	if sub.Type == domain.MediaTypeMovie {
		if !vp.Completed && len(vp.CompletedEpisodes) == 0 {
			return out
		}
		out.BestVersionSatisfied = isTopTierReached(sub) ||
			isExplicitBestVersionSatisfiedEpisode(sub, vid, 0) ||
			vp.CurrentPriority >= defaultTop ||
			vp.EpisodePriority["0"] >= defaultTop
		return out
	}

	satSet := make(map[int]struct{})
	if isTopTierReached(sub) {
		for _, ep := range vp.CompletedEpisodes {
			if ep > 0 {
				satSet[ep] = struct{}{}
			}
		}
	}
	for _, ep := range extractExplicitBestVersionSatisfiedEpisodesForVersion(sub, vid) {
		if ep > 0 {
			if vp.EpisodePriority[strconv.Itoa(ep)] > 0 || isTopTierReached(sub) {
				satSet[ep] = struct{}{}
			}
		}
	}
	for k, p := range vp.EpisodePriority {
		if p < defaultTop {
			continue
		}
		if ep, err := strconv.Atoi(strings.TrimSpace(k)); err == nil && ep > 0 {
			satSet[ep] = struct{}{}
		}
	}
	if len(satSet) > 0 {
		out.BestVersionSatisfiedEpisodes = make([]int, 0, len(satSet))
		for ep := range satSet {
			out.BestVersionSatisfiedEpisodes = append(out.BestVersionSatisfiedEpisodes, ep)
		}
		sort.Ints(out.BestVersionSatisfiedEpisodes)
	}

	expected := expectedEpisodeRange(sub)
	allCollected := len(expected) > 0 && len(out.MissingEpisodes) == 0 && (vp.Completed || len(vp.CompletedEpisodes) > 0)
	if allCollected {
		if isTopTierReached(sub) {
			out.BestVersionSatisfied = true
		} else {
			allSat := true
			for _, ep := range expected {
				if _, ok := satSet[ep]; !ok {
					allSat = false
					break
				}
			}
			out.BestVersionSatisfied = allSat
		}
	}
	return out
}

func validateControlledEpisodesInput(sub *SubscribeRecord, rawEpisodes []int, allowEmpty bool) ([]int, error) {
	if sub == nil {
		return nil, fmt.Errorf("%w: 订阅无效", ErrInvalidSubscribeParam)
	}
	if sub.Type == domain.MediaTypeMovie {
		for _, ep := range rawEpisodes {
			if ep != 0 {
				return nil, fmt.Errorf("%w: 电影订阅的 episodes 仅支持留空或 [0]，收到 %d", ErrInvalidSubscribeParam, ep)
			}
		}
		return []int{0}, nil
	}
	if len(rawEpisodes) == 0 {
		if allowEmpty {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: 电视剧订阅必须提供非空的 episodes 正整数集号列表", ErrInvalidSubscribeParam)
	}
	seen := make(map[int]struct{}, len(rawEpisodes))
	clean := make([]int, 0, len(rawEpisodes))
	for _, ep := range rawEpisodes {
		if ep <= 0 || ep > MaxBackfillEpisodeNumber {
			return nil, fmt.Errorf("%w: 集号 %d 超出合法范围 (1-%d)", ErrInvalidSubscribeParam, ep, MaxBackfillEpisodeNumber)
		}
		if sub.TotalEpisode > 0 && ep > sub.TotalEpisode {
			return nil, fmt.Errorf("%w: 集号 %d 超出订阅总集数 (%d)", ErrInvalidSubscribeParam, ep, sub.TotalEpisode)
		}
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}
		clean = append(clean, ep)
	}
	sort.Ints(clean)
	return clean, nil
}

func (c *SubscribeChain) applyTopTierPriorityForEpisodesLocked(sub *SubscribeRecord, versionID string, episodes []int) {
	if sub == nil || len(episodes) == 0 {
		return
	}
	enabled := enabledIndexedVersionRules(sub)
	if sub.EpisodePriority == nil {
		sub.EpisodePriority = make(map[string]int, len(episodes))
	}

	if len(enabled) > 0 {
		byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub)
		if byVer == nil {
			byVer = make(map[string][]int)
		}
		if versionID != "" {
			topEnc := c.resolveTopTierEncodedPriority(sub, versionID)
			if sub.VersionProgress == nil {
				sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
			}
			vp := sub.VersionProgress[versionID]
			if vp.EpisodePriority == nil {
				vp.EpisodePriority = make(map[string]int, len(episodes))
			}
			for _, ep := range episodes {
				epKey := strconv.Itoa(ep)
				vp.EpisodePriority[epKey] = topEnc
				if sub.EpisodePriority[epKey] < topEnc {
					sub.EpisodePriority[epKey] = topEnc
				}
			}
			if sub.Type == domain.MediaTypeMovie || len(episodes) >= max(len(vp.CompletedEpisodes), 1) {
				vp.CurrentPriority = topEnc
			}
			sub.VersionProgress[versionID] = vp
			if sub.Type == domain.MediaTypeMovie {
				sub.CurrentPriority = topEnc
			}
			// 多版本场景严格只写目标 versionID 的显式达标集，绝不写入订阅级全局键以免污染其他版本
			byVer[versionID] = append(byVer[versionID], episodes...)
			setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
			return
		}

		// 多版本全版本标记：分别写入各开启洗版的启用版本，仍按版本隔离维护
		topEnc := c.resolveTopTierEncodedPriority(sub, "")
		for _, ep := range episodes {
			sub.EpisodePriority[strconv.Itoa(ep)] = topEnc
		}
		if sub.Type == domain.MediaTypeMovie {
			sub.CurrentPriority = topEnc
		}
		if sub.VersionProgress == nil {
			sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
		}
		for _, ir := range enabled {
			if !ir.Rule.IsBestVersionEnabled() && !ir.Rule.HoldForBest && !sub.BestVersion && !sub.HoldForBestVersion {
				continue
			}
			vid := ir.Rule.ResolvedID(ir.Index)
			vTop := c.resolveTopTierEncodedPriority(sub, vid)
			vp := sub.VersionProgress[vid]
			if vp.EpisodePriority == nil {
				vp.EpisodePriority = make(map[string]int, len(episodes))
			}
			for _, ep := range episodes {
				vp.EpisodePriority[strconv.Itoa(ep)] = vTop
			}
			if sub.Type == domain.MediaTypeMovie {
				vp.CurrentPriority = vTop
			}
			sub.VersionProgress[vid] = vp
			byVer[vid] = append(byVer[vid], episodes...)
		}
		setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
		setExplicitBestVersionSatisfiedEpisodes(sub, nil)
		return
	}

	// 单版本订阅：写入订阅级优先级与订阅级显式达标键
	topEnc := c.resolveTopTierEncodedPriority(sub, "")
	for _, ep := range episodes {
		epKey := strconv.Itoa(ep)
		sub.EpisodePriority[epKey] = topEnc
	}
	if sub.Type == domain.MediaTypeMovie {
		sub.CurrentPriority = topEnc
	}
	mergedExplicit := append(extractExplicitBestVersionSatisfiedEpisodes(sub), episodes...)
	setExplicitBestVersionSatisfiedEpisodes(sub, mergedExplicit)
}

func (c *SubscribeChain) applyCompletedEpisodesLocked(sub *SubscribeRecord, versionID string, episodes []int) {
	if sub == nil || len(episodes) == 0 {
		return
	}
	if sub.Type == domain.MediaTypeMovie {
		if enabled := enabledIndexedVersionRules(sub); len(enabled) > 0 {
			if sub.VersionProgress == nil {
				sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
			}
			for _, ir := range enabled {
				vid := ir.Rule.ResolvedID(ir.Index)
				if versionID != "" && vid != versionID {
					continue
				}
				vp := sub.VersionProgress[vid]
				vp.CompletedEpisodes = []int{0}
				vp.Completed = true
				vp.LackEpisode = 0
				sub.VersionProgress[vid] = vp
			}
			reconcileMultiVersionAggregate(sub, "0")
			if len(sub.CompletedEpisodes) > 0 {
				sub.LackEpisode = 0
			} else {
				sub.LackEpisode = 1
			}
			return
		}
		if !containsInt(sub.CompletedEpisodes, 0) {
			sub.CompletedEpisodes = []int{0}
		}
		sub.LackEpisode = 0
		return
	}

	if enabled := enabledIndexedVersionRules(sub); len(enabled) > 0 {
		if sub.VersionProgress == nil {
			sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
		}
		for _, ir := range enabled {
			vid := ir.Rule.ResolvedID(ir.Index)
			if versionID != "" && vid != versionID {
				continue
			}
			vp := sub.VersionProgress[vid]
			vp.CompletedEpisodes = normalizePositiveEpisodes(append(append([]int(nil), vp.CompletedEpisodes...), episodes...), sub.TotalEpisode)
			sub.VersionProgress[vid] = vp
		}
		if versionID == "" {
			sub.CompletedEpisodes = normalizePositiveEpisodes(append(append([]int(nil), sub.CompletedEpisodes...), episodes...), sub.TotalEpisode)
		}
	} else {
		sub.CompletedEpisodes = normalizePositiveEpisodes(append(append([]int(nil), sub.CompletedEpisodes...), episodes...), sub.TotalEpisode)
	}
	c.reconcileTVProgressLocked(sub)
}

// BackfillSubscribeEpisodes 由宿主持锁执行受控的已入库集数回填并统一重算缺集与完成状态。
func (c *SubscribeChain) BackfillSubscribeEpisodes(
	ctx context.Context,
	subID int64,
	opts SubscribeBackfillOptions,
) (*SubscribeRecord, error) {
	if c == nil || c.deps.Repo == nil {
		return nil, fmt.Errorf("订阅链或订阅仓储未初始化")
	}
	if subID <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", ErrInvalidSubscribeParam)
	}

	unlock, lerr := c.AcquireSubscribeLock(ctx, subID)
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()

	sub, err := c.getSubscribeLite(ctx, subID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, ErrSubscribeNotFound
	}
	initSnap := cloneSubscribeUserSnapshot(sub)

	vid, verr := validateVersionIDForSubscribe(sub, opts.VersionID)
	if verr != nil {
		return nil, verr
	}
	episodes, eerr := validateControlledEpisodesInput(sub, opts.Episodes, sub.Type == domain.MediaTypeMovie)
	if eerr != nil {
		return nil, eerr
	}

	c.applyCompletedEpisodesLocked(sub, vid, episodes)
	if opts.MarkBestSatisfied && isVersionBestVersionEnabled(sub, vid) {
		c.applyTopTierPriorityForEpisodesLocked(sub, vid, episodes)
	}
	sub.LastUpdate = time.Now().Format("2006-01-02 15:04:05")
	sat, satEps := c.EvaluateBestVersionStatus(ctx, sub)
	sub.BestVersionSatisfied = sat
	sub.BestVersionSatisfiedEpisodes = satEps

	if err := c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap); err != nil {
		return nil, err
	}
	c.InvalidateRSSSeenForSubscribe(subID)
	return sub, nil
}

func removeEpisodesFromSlice(existing []int, removeSet map[int]bool) ([]int, []int) {
	if len(existing) == 0 || len(removeSet) == 0 {
		return existing, nil
	}
	seenKept := make(map[int]struct{}, len(existing))
	seenRemoved := make(map[int]struct{})
	var kept []int
	var removed []int
	for _, ep := range existing {
		if removeSet[ep] {
			if _, dup := seenRemoved[ep]; !dup {
				seenRemoved[ep] = struct{}{}
				removed = append(removed, ep)
			}
			continue
		}
		if _, dup := seenKept[ep]; dup {
			continue
		}
		seenKept[ep] = struct{}{}
		kept = append(kept, ep)
	}
	sort.Ints(kept)
	sort.Ints(removed)
	if len(kept) == 0 {
		kept = nil
	}
	if len(removed) == 0 {
		removed = nil
	}
	return kept, removed
}

func (c *SubscribeChain) rollbackCompletedEpisodesLocked(sub *SubscribeRecord, versionID string, episodes []int) (bool, []int) {
	if sub == nil || len(episodes) == 0 {
		return false, nil
	}
	epSet := intSliceToSet(episodes)
	enabled := enabledIndexedVersionRules(sub)
	removedSet := make(map[int]struct{})
	addRemoved := func(eps []int) {
		for _, ep := range eps {
			removedSet[ep] = struct{}{}
		}
	}
	changed := false

	if sub.Type == domain.MediaTypeMovie {
		if len(enabled) > 0 {
			if versionID != "" {
				vp := sub.VersionProgress[versionID]
				verChanged := false
				if containsInt(vp.CompletedEpisodes, 0) || vp.Completed {
					if containsInt(vp.CompletedEpisodes, 0) {
						removedSet[0] = struct{}{}
					}
					vp.CompletedEpisodes = nil
					vp.Completed = false
					vp.LackEpisode = 1
					verChanged = true
				}
				if _, hasPri := vp.EpisodePriority["0"]; hasPri {
					delete(vp.EpisodePriority, "0")
					if len(vp.EpisodePriority) == 0 {
						vp.EpisodePriority = nil
					}
					verChanged = true
				}
				if vp.CurrentPriority != 0 {
					vp.CurrentPriority = 0
					verChanged = true
				}
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					if keptEx, remEx := removeEpisodesFromSlice(byVer[versionID], epSet); len(remEx) > 0 {
						if len(keptEx) == 0 {
							delete(byVer, versionID)
						} else {
							byVer[versionID] = keptEx
						}
						setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
						verChanged = true
					}
				}
				// 单启用版本规则或仅存历史孤立顶层 [0] 时同步清理顶层残留，
				// 防止回退后顶层残留过期 [0] 或后续 RecomputeSubscribeProgress 倒灌回目标版本。
				if len(enabled) == 1 {
					if containsInt(sub.CompletedEpisodes, 0) {
						sub.CompletedEpisodes = nil
						removedSet[0] = struct{}{}
						verChanged = true
					}
					if _, hasPri := sub.EpisodePriority["0"]; hasPri {
						delete(sub.EpisodePriority, "0")
						if len(sub.EpisodePriority) == 0 {
							sub.EpisodePriority = nil
						}
						verChanged = true
					}
					if sub.CurrentPriority != 0 {
						sub.CurrentPriority = 0
						verChanged = true
					}
					if existingEx := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingEx) > 0 {
						if keptEx, remEx := removeEpisodesFromSlice(existingEx, epSet); len(remEx) > 0 {
							setExplicitBestVersionSatisfiedEpisodes(sub, keptEx)
							verChanged = true
						}
					}
				} else if containsInt(sub.CompletedEpisodes, 0) {
					modeAny := strings.EqualFold(strings.TrimSpace(sub.VersionMode), "any")
					if modeAny {
						anyVerDone := false
						for _, ir := range enabled {
							if containsInt(sub.VersionProgress[ir.Rule.ResolvedID(ir.Index)].CompletedEpisodes, 0) {
								anyVerDone = true
								break
							}
						}
						if !anyVerDone {
							if idx, rule, ok := firstEnabledVersionRuleForAnyMode(sub); ok && rule.ResolvedID(idx) == versionID {
								sub.CompletedEpisodes = nil
								removedSet[0] = struct{}{}
								verChanged = true
							}
						}
					} else if !containsInt(vp.CompletedEpisodes, 0) {
						// all 模式下目标版本未完成时，顶层不得残留过期的 [0]
						sub.CompletedEpisodes = nil
						removedSet[0] = struct{}{}
						verChanged = true
					}
				}
				if verChanged {
					if vp.State == SubscribeStateHold {
						vp.State = SubscribeStateRunning
					}
					if sub.VersionProgress == nil {
						sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
					}
					sub.VersionProgress[versionID] = vp
					changed = true
					// 先清除旧顶层完成态，再按 version_mode（any/all）从各启用版本聚合重算，保证顶层自洽且无倒灌
					sub.CompletedEpisodes = nil
					if sub.Note != nil {
						delete(sub.Note, "top_tier_reached")
					}
					reconcileMultiVersionAggregate(sub, "0")
					if len(sub.CompletedEpisodes) > 0 {
						sub.LackEpisode = 0
					} else {
						sub.LackEpisode = 1
						if sub.Note != nil {
							delete(sub.Note, "main_completed_at")
						}
						if existingEx := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingEx) > 0 {
							if keptEx, remEx := removeEpisodesFromSlice(existingEx, epSet); len(remEx) > 0 {
								setExplicitBestVersionSatisfiedEpisodes(sub, keptEx)
							}
						}
					}
					recomputeAggregatePrioritiesFromVersions(sub)
				}
			} else {
				for _, ir := range enabled {
					vid := ir.Rule.ResolvedID(ir.Index)
					vp := sub.VersionProgress[vid]
					verChanged := false
					if containsInt(vp.CompletedEpisodes, 0) {
						vp.CompletedEpisodes = nil
						vp.Completed = false
						vp.LackEpisode = 1
						removedSet[0] = struct{}{}
						verChanged = true
					}
					if _, hasPri := vp.EpisodePriority["0"]; hasPri {
						delete(vp.EpisodePriority, "0")
						if len(vp.EpisodePriority) == 0 {
							vp.EpisodePriority = nil
						}
						verChanged = true
					}
					if vp.CurrentPriority != 0 {
						vp.CurrentPriority = 0
						verChanged = true
					}
					if verChanged {
						if vp.State == SubscribeStateHold {
							vp.State = SubscribeStateRunning
						}
						if sub.VersionProgress == nil {
							sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
						}
						sub.VersionProgress[vid] = vp
						changed = true
					}
				}
				if containsInt(sub.CompletedEpisodes, 0) {
					sub.CompletedEpisodes = nil
					removedSet[0] = struct{}{}
					changed = true
				}
				if _, hasPri := sub.EpisodePriority["0"]; hasPri {
					delete(sub.EpisodePriority, "0")
					if len(sub.EpisodePriority) == 0 {
						sub.EpisodePriority = nil
					}
					changed = true
				}
				if sub.CurrentPriority != 0 {
					sub.CurrentPriority = 0
					changed = true
				}
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					byVerChanged := false
					for k, existing := range byVer {
						if keptEx, remEx := removeEpisodesFromSlice(existing, epSet); len(remEx) > 0 {
							if len(keptEx) == 0 {
								delete(byVer, k)
							} else {
								byVer[k] = keptEx
							}
							byVerChanged = true
						}
					}
					if byVerChanged {
						setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
						changed = true
					}
				}
				if existingEx := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingEx) > 0 {
					if keptEx, remEx := removeEpisodesFromSlice(existingEx, epSet); len(remEx) > 0 {
						setExplicitBestVersionSatisfiedEpisodes(sub, keptEx)
						changed = true
					}
				}
				if changed {
					if sub.Note != nil {
						delete(sub.Note, "top_tier_reached")
						delete(sub.Note, "main_completed_at")
					}
					reconcileMultiVersionAggregate(sub, "0")
					sub.LackEpisode = 1
					recomputeAggregatePrioritiesFromVersions(sub)
				}
			}
		} else {
			if containsInt(sub.CompletedEpisodes, 0) {
				sub.CompletedEpisodes = nil
				removedSet[0] = struct{}{}
				changed = true
			}
			if _, hasPri := sub.EpisodePriority["0"]; hasPri {
				delete(sub.EpisodePriority, "0")
				if len(sub.EpisodePriority) == 0 {
					sub.EpisodePriority = nil
				}
				changed = true
			}
			if sub.CurrentPriority != 0 {
				sub.CurrentPriority = 0
				changed = true
			}
			if existingEx := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingEx) > 0 {
				if keptEx, remEx := removeEpisodesFromSlice(existingEx, epSet); len(remEx) > 0 {
					setExplicitBestVersionSatisfiedEpisodes(sub, keptEx)
					changed = true
				}
			}
			if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
				byVerChanged := false
				for k, existing := range byVer {
					if keptEx, remEx := removeEpisodesFromSlice(existing, epSet); len(remEx) > 0 {
						if len(keptEx) == 0 {
							delete(byVer, k)
						} else {
							byVer[k] = keptEx
						}
						byVerChanged = true
					}
				}
				if byVerChanged {
					setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
					changed = true
				}
			}
			if changed {
				if sub.Note != nil {
					delete(sub.Note, "top_tier_reached")
					delete(sub.Note, "main_completed_at")
				}
				sub.LackEpisode = 1
				sub.MissingEpisodes = nil
			}
		}
	} else {
		// 电视剧分集回退
		if len(enabled) > 0 {
			if versionID != "" {
				vp := sub.VersionProgress[versionID]
				verChanged := false
				if kept, rem := removeEpisodesFromSlice(vp.CompletedEpisodes, epSet); len(rem) > 0 {
					vp.CompletedEpisodes = kept
					addRemoved(rem)
					verChanged = true
				}
				if len(enabled) == 1 {
					if keptTop, remTop := removeEpisodesFromSlice(sub.CompletedEpisodes, epSet); len(remTop) > 0 {
						sub.CompletedEpisodes = keptTop
						addRemoved(remTop)
						verChanged = true
					}
				}
				for _, ep := range episodes {
					epKey := strconv.Itoa(ep)
					if _, hasPri := vp.EpisodePriority[epKey]; hasPri {
						delete(vp.EpisodePriority, epKey)
						verChanged = true
					}
				}
				if len(vp.EpisodePriority) == 0 {
					vp.EpisodePriority = nil
				}
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					if keptEx, remEx := removeEpisodesFromSlice(byVer[versionID], epSet); len(remEx) > 0 {
						if len(keptEx) == 0 {
							delete(byVer, versionID)
						} else {
							byVer[versionID] = keptEx
						}
						setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
						verChanged = true
					}
				}
				if verChanged {
					vp.CurrentPriority = 0
					if sub.VersionProgress == nil {
						sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
					}
					sub.VersionProgress[versionID] = vp
					// 防止 reconcileTVProgressLocked 在 any/单规则模式下用旧顶层 CompletedEpisodes 倒灌回已回退集
					sub.CompletedEpisodes, _ = removeEpisodesFromSlice(sub.CompletedEpisodes, epSet)
					if sub.Note != nil {
						delete(sub.Note, "top_tier_reached")
					}
					recomputeAggregatePrioritiesFromVersions(sub)
					c.reconcileTVProgressLocked(sub)
					changed = true
				}
			} else {
				for _, ir := range enabled {
					vid := ir.Rule.ResolvedID(ir.Index)
					vp := sub.VersionProgress[vid]
					verChanged := false
					if kept, rem := removeEpisodesFromSlice(vp.CompletedEpisodes, epSet); len(rem) > 0 {
						vp.CompletedEpisodes = kept
						addRemoved(rem)
						verChanged = true
					}
					for _, ep := range episodes {
						epKey := strconv.Itoa(ep)
						if _, hasPri := vp.EpisodePriority[epKey]; hasPri {
							delete(vp.EpisodePriority, epKey)
							verChanged = true
						}
					}
					if len(vp.EpisodePriority) == 0 {
						vp.EpisodePriority = nil
					}
					if verChanged {
						vp.CurrentPriority = 0
						if sub.VersionProgress == nil {
							sub.VersionProgress = make(map[string]VersionProgress, len(enabled))
						}
						sub.VersionProgress[vid] = vp
						changed = true
					}
				}
				if keptTop, remTop := removeEpisodesFromSlice(sub.CompletedEpisodes, epSet); len(remTop) > 0 {
					sub.CompletedEpisodes = keptTop
					addRemoved(remTop)
					changed = true
				}
				for _, ep := range episodes {
					epKey := strconv.Itoa(ep)
					if _, hasPri := sub.EpisodePriority[epKey]; hasPri {
						delete(sub.EpisodePriority, epKey)
						changed = true
					}
				}
				if len(sub.EpisodePriority) == 0 {
					sub.EpisodePriority = nil
				}
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					byVerChanged := false
					for k, existing := range byVer {
						if keptEx, remEx := removeEpisodesFromSlice(existing, epSet); len(remEx) > 0 {
							if len(keptEx) == 0 {
								delete(byVer, k)
							} else {
								byVer[k] = keptEx
							}
							if sub.VersionProgress != nil {
								if vp, exists := sub.VersionProgress[k]; exists && vp.CurrentPriority != 0 {
									vp.CurrentPriority = 0
									sub.VersionProgress[k] = vp
								}
							}
							byVerChanged = true
						}
					}
					if byVerChanged {
						setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
						changed = true
					}
				}
				if existingEx := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingEx) > 0 {
					if keptEx, remEx := removeEpisodesFromSlice(existingEx, epSet); len(remEx) > 0 {
						setExplicitBestVersionSatisfiedEpisodes(sub, keptEx)
						changed = true
					}
				}
				if changed {
					sub.CurrentPriority = 0
					if sub.Note != nil {
						delete(sub.Note, "top_tier_reached")
					}
					recomputeAggregatePrioritiesFromVersions(sub)
					c.reconcileTVProgressLocked(sub)
				}
			}
		} else {
			if kept, rem := removeEpisodesFromSlice(sub.CompletedEpisodes, epSet); len(rem) > 0 {
				sub.CompletedEpisodes = kept
				addRemoved(rem)
				changed = true
			}
			for _, ep := range episodes {
				epKey := strconv.Itoa(ep)
				if _, hasPri := sub.EpisodePriority[epKey]; hasPri {
					delete(sub.EpisodePriority, epKey)
					changed = true
				}
			}
			if len(sub.EpisodePriority) == 0 {
				sub.EpisodePriority = nil
			}
			if existingEx := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingEx) > 0 {
				if keptEx, remEx := removeEpisodesFromSlice(existingEx, epSet); len(remEx) > 0 {
					setExplicitBestVersionSatisfiedEpisodes(sub, keptEx)
					changed = true
				}
			}
			if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
				byVerChanged := false
				for k, existing := range byVer {
					if keptEx, remEx := removeEpisodesFromSlice(existing, epSet); len(remEx) > 0 {
						if len(keptEx) == 0 {
							delete(byVer, k)
						} else {
							byVer[k] = keptEx
						}
						byVerChanged = true
					}
				}
				if byVerChanged {
					setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
					changed = true
				}
			}
			if changed {
				sub.CurrentPriority = 0
				if sub.Note != nil {
					delete(sub.Note, "top_tier_reached")
				}
				c.reconcileTVProgressLocked(sub)
			}
		}
	}

	if len(removedSet) == 0 {
		return changed, nil
	}
	removedEpisodes := make([]int, 0, len(removedSet))
	for ep := range removedSet {
		removedEpisodes = append(removedEpisodes, ep)
	}
	sort.Ints(removedEpisodes)
	return changed, removedEpisodes
}

// RollbackSubscribeEpisodes 由宿主持锁执行受控已完成集数回退：
// 移除指定已完成集号、同步清理受影响集洗版态、必要时切出 Hold、重算缺集与进度、失效 RSS seen 并锁外广播 subscribe.modified。
// 重复回退已不在已完成列表且无洗版残留的集号时幂等返回 Changed=false。
func (c *SubscribeChain) RollbackSubscribeEpisodes(
	ctx context.Context,
	subID int64,
	opts SubscribeRollbackOptions,
) (*SubscribeRollbackResult, error) {
	if c == nil || c.deps.Repo == nil {
		return nil, fmt.Errorf("订阅链或订阅仓储未初始化")
	}
	if subID <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", ErrInvalidSubscribeParam)
	}

	unlock, lerr := c.AcquireSubscribeLock(ctx, subID)
	if lerr != nil {
		return nil, lerr
	}
	unlocked := false
	releaseLock := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLock()

	sub, err := c.getSubscribeLite(ctx, subID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, ErrSubscribeNotFound
	}
	initSnap := cloneSubscribeUserSnapshot(sub)

	vid, verr := validateVersionIDForSubscribe(sub, opts.VersionID)
	if verr != nil {
		return nil, verr
	}
	episodes, eerr := validateControlledEpisodesInput(sub, opts.Episodes, sub.Type == domain.MediaTypeMovie)
	if eerr != nil {
		return nil, eerr
	}

	changed, removedEpisodes := c.rollbackCompletedEpisodesLocked(sub, vid, episodes)
	if changed {
		if sub.LackEpisode > 0 || (sub.Type == domain.MediaTypeMovie && len(sub.CompletedEpisodes) == 0) {
			ClearBestVersionTimer(sub)
		}
		if sub.State == SubscribeStateHold {
			allCollected, wantHold, _, topTierReached := c.evaluateCollectionCompletion(ctx, sub)
			if !allCollected || !wantHold || topTierReached || sub.BestVersion {
				sub.State = SubscribeStateRunning
			}
		}
		nowFn := time.Now
		if c.deps.NowFunc != nil {
			nowFn = c.deps.NowFunc
		}
		sub.LastUpdate = nowFn().Format("2006-01-02 15:04:05")

		// 在落盘前重算 BestVersionSatisfied*，确保仓储持久化状态与接口返回值完全一致
		sat, satEps := c.EvaluateBestVersionStatus(ctx, sub)
		sub.BestVersionSatisfied = sat
		sub.BestVersionSatisfiedEpisodes = satEps

		if err := c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap); err != nil {
			return nil, err
		}
		c.InvalidateRSSSeenForSubscribe(subID)
	} else {
		sat, satEps := c.EvaluateBestVersionStatus(ctx, sub)
		sub.BestVersionSatisfied = sat
		sub.BestVersionSatisfiedEpisodes = satEps
	}

	var eventSub *SubscribeRecord
	if changed && c.deps.Events != nil {
		eventSub = cloneSubscribeRecordShallow(sub)
	}
	releaseLock()
	if eventSub != nil {
		c.deps.Events.Publish(ctx, domain.EventSubscribeModified, eventSub)
	}

	return &SubscribeRollbackResult{
		Subscribe:       sub,
		Changed:         changed,
		RemovedEpisodes: removedEpisodes,
	}, nil
}

// MutateSubscribeBestVersion 由宿主持锁执行高层受控洗版达标（mark_satisfied）或优先级回滚（rollback）。
func (c *SubscribeChain) MutateSubscribeBestVersion(
	ctx context.Context,
	subID int64,
	opts SubscribeBestVersionMutationOptions,
) (*SubscribeBestVersionMutationResult, error) {
	if c == nil || c.deps.Repo == nil {
		return nil, fmt.Errorf("订阅链或订阅仓储未初始化")
	}
	if subID <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", ErrInvalidSubscribeParam)
	}
	action := strings.ToLower(strings.TrimSpace(opts.Action))
	if action != BestVersionActionMarkSatisfied && action != BestVersionActionRollback {
		return nil, fmt.Errorf("%w: action 仅支持 %s 或 %s", ErrInvalidSubscribeParam, BestVersionActionMarkSatisfied, BestVersionActionRollback)
	}

	unlock, lerr := c.AcquireSubscribeLock(ctx, subID)
	if lerr != nil {
		return nil, lerr
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	sub, err := c.getSubscribeLite(ctx, subID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, ErrSubscribeNotFound
	}
	initSnap := cloneSubscribeUserSnapshot(sub)

	vid, verr := validateVersionIDForSubscribe(sub, opts.VersionID)
	if verr != nil {
		return nil, verr
	}
	episodes, eerr := validateControlledEpisodesInput(sub, opts.Episodes, true)
	if eerr != nil {
		return nil, eerr
	}

	switch action {
	case BestVersionActionMarkSatisfied:
		if !isVersionBestVersionEnabled(sub, vid) {
			return nil, fmt.Errorf("%w: 该订阅未启用洗版模式，无法执行 mark_satisfied", ErrInvalidSubscribeParam)
		}
		targetEps := episodes
		wholeSub := false
		if sub.Type == domain.MediaTypeMovie {
			targetEps = []int{0}
			wholeSub = vid == ""
		} else if len(targetEps) == 0 {
			wholeSub = vid == ""
			expected := expectedEpisodeRange(sub)
			merged := append(append([]int(nil), expected...), sub.CompletedEpisodes...)
			targetEps = normalizePositiveEpisodes(merged, sub.TotalEpisode)
			if len(targetEps) == 0 {
				return nil, fmt.Errorf("%w: 电视剧订阅尚无总集数或已完成集，请先传入 episodes 或刷新进度", ErrInvalidSubscribeParam)
			}
		}

		c.applyCompletedEpisodesLocked(sub, vid, targetEps)
		c.applyTopTierPriorityForEpisodesLocked(sub, vid, targetEps)

		if sub.Type == domain.MediaTypeTV {
			// 若所有应追集均已达顶档则同步更新 CurrentPriority，方便日志与状态自洽
			if expected := expectedEpisodeRange(sub); len(expected) > 0 && sub.LackEpisode == 0 {
				allDone := true
				for _, ep := range expected {
					if !c.isSingleEpisodeBestVersionSatisfied(ctx, sub, vid, ep) {
						allDone = false
						break
					}
				}
				if allDone && wholeSub {
					sub.CurrentPriority = c.resolveTopTierEncodedPriority(sub, "")
					if sub.Note == nil {
						sub.Note = make(map[string]any)
					}
					sub.Note["top_tier_reached"] = true
				}
			}
		} else if wholeSub {
			if sub.Note == nil {
				sub.Note = make(map[string]any)
			}
			sub.Note["top_tier_reached"] = true
		}

		// 洗版达标标记不沿用超时归档原因，保持普通洗版完成归档语义
		if sub.ArchiveReason == ArchiveReasonBestVersionTimeout {
			sub.ArchiveReason = ""
		}
		if sub.Note != nil {
			if rawReason, ok := sub.Note[NoteKeyArchiveReason].(string); ok && strings.TrimSpace(rawReason) == ArchiveReasonBestVersionTimeout {
				delete(sub.Note, NoteKeyArchiveReason)
			}
		}

		nowFn := time.Now
		if c.deps.NowFunc != nil {
			nowFn = c.deps.NowFunc
		}
		sub.LastUpdate = nowFn().Format("2006-01-02 15:04:05")
		sat, satEps := c.EvaluateBestVersionStatus(ctx, sub)
		sub.BestVersionSatisfied = sat
		sub.BestVersionSatisfiedEpisodes = satEps

		if opts.ArchiveIfComplete && sat {
			pendingSave := true
			if c.deps.CompletionCheckHook != nil {
				// 释放 SubLock 派发 subscribe.completion_check 前先持久化本次洗版变更，
				// 确保钩子查询可见最新状态，且即便钩子否决归档也不会丢失本次 mutation。
				if err := c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap); err != nil {
					return nil, err
				}
				initSnap = cloneSubscribeUserSnapshot(sub)
				pendingSave = false
			}
			archOut, aerr := c.archiveSubscribeWithCompletionCheckLocked(
				ctx, subID, sub, initSnap, pendingSave, "best_version_mutation", "", true, &unlock,
			)
			if aerr != nil {
				return nil, aerr
			}
			if archOut.SubMissing {
				c.ReleaseLeasesBySubscribeID(subID)
				c.InvalidateRSSSeenForSubscribe(subID)
				return nil, ErrSubscribeNotFound
			}
			if archOut.Archived {
				archivedSub := archOut.ArchivedSub
				if archivedSub == nil {
					archivedSub = sub
				}
				archSat, archSatEps := c.EvaluateBestVersionStatus(ctx, archivedSub)
				archivedSub.BestVersionSatisfied = archSat
				archivedSub.BestVersionSatisfiedEpisodes = archSatEps
				return &SubscribeBestVersionMutationResult{
					Subscribe: archivedSub,
					Archived:  true,
				}, nil
			}
			latestSub := archOut.LatestSub
			if latestSub == nil {
				latestSub = sub
			}
			latestSat, latestSatEps := c.EvaluateBestVersionStatus(ctx, latestSub)
			latestSub.BestVersionSatisfied = latestSat
			latestSub.BestVersionSatisfiedEpisodes = latestSatEps
			c.InvalidateRSSSeenForSubscribe(subID)
			return &SubscribeBestVersionMutationResult{
				Subscribe: latestSub,
				Archived:  false,
			}, nil
		}

		if err := c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap); err != nil {
			return nil, err
		}
		c.InvalidateRSSSeenForSubscribe(subID)
		return &SubscribeBestVersionMutationResult{
			Subscribe: sub,
			Archived:  false,
		}, nil

	case BestVersionActionRollback:
		if sub.Note != nil {
			delete(sub.Note, "top_tier_reached")
		}
		clearAll := sub.Type == domain.MediaTypeMovie || len(episodes) == 0
		if clearAll {
			if vid != "" && len(sub.VersionRules) > 0 {
				if sub.VersionProgress != nil {
					if vp, ok := sub.VersionProgress[vid]; ok {
						vp.EpisodePriority = nil
						vp.CurrentPriority = 0
						if vp.State == SubscribeStateHold && sub.BestVersion {
							vp.State = SubscribeStateRunning
						}
						sub.VersionProgress[vid] = vp
					}
				}
				recomputeAggregatePrioritiesFromVersions(sub)
				// 仅清除目标 versionID 的显式达标标记，绝不误伤其他版本
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					delete(byVer, vid)
					setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
				}
			} else {
				sub.EpisodePriority = nil
				sub.CurrentPriority = 0
				if sub.VersionProgress != nil {
					for k, vp := range sub.VersionProgress {
						vp.EpisodePriority = nil
						vp.CurrentPriority = 0
						if vp.State == SubscribeStateHold && sub.BestVersion {
							vp.State = SubscribeStateRunning
						}
						sub.VersionProgress[k] = vp
					}
				}
				setExplicitBestVersionSatisfiedEpisodes(sub, nil)
				setExplicitBestVersionSatisfiedEpisodesByVersion(sub, nil)
			}
		} else {
			epSet := intSliceToSet(episodes)
			if vid != "" && len(sub.VersionRules) > 0 {
				if sub.VersionProgress != nil {
					if vp, ok := sub.VersionProgress[vid]; ok {
						for _, ep := range episodes {
							delete(vp.EpisodePriority, strconv.Itoa(ep))
						}
						if len(vp.EpisodePriority) == 0 {
							vp.EpisodePriority = nil
						}
						vp.CurrentPriority = 0
						sub.VersionProgress[vid] = vp
					}
				}
				recomputeAggregatePrioritiesFromVersions(sub)
				// 仅从目标 versionID 的显式达标标记中移除目标集，绝不误伤其他版本
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					if existing := byVer[vid]; len(existing) > 0 {
						remain := make([]int, 0, len(existing))
						for _, ep := range existing {
							if !epSet[ep] {
								remain = append(remain, ep)
							}
						}
						if len(remain) == 0 {
							delete(byVer, vid)
						} else {
							byVer[vid] = remain
						}
						setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
					}
				}
			} else {
				for _, ep := range episodes {
					delete(sub.EpisodePriority, strconv.Itoa(ep))
				}
				if len(sub.EpisodePriority) == 0 {
					sub.EpisodePriority = nil
				}
				sub.CurrentPriority = 0
				if sub.VersionProgress != nil {
					for k, vp := range sub.VersionProgress {
						for _, ep := range episodes {
							delete(vp.EpisodePriority, strconv.Itoa(ep))
						}
						if len(vp.EpisodePriority) == 0 {
							vp.EpisodePriority = nil
						}
						vp.CurrentPriority = 0
						sub.VersionProgress[k] = vp
					}
				}
				if byVer := extractExplicitBestVersionSatisfiedEpisodesByVersion(sub); byVer != nil {
					for k, existing := range byVer {
						remain := make([]int, 0, len(existing))
						for _, ep := range existing {
							if !epSet[ep] {
								remain = append(remain, ep)
							}
						}
						if len(remain) == 0 {
							delete(byVer, k)
						} else {
							byVer[k] = remain
						}
					}
					setExplicitBestVersionSatisfiedEpisodesByVersion(sub, byVer)
				}
				if existingExplicit := extractExplicitBestVersionSatisfiedEpisodes(sub); len(existingExplicit) > 0 {
					remain := make([]int, 0, len(existingExplicit))
					for _, ep := range existingExplicit {
						if !epSet[ep] {
							remain = append(remain, ep)
						}
					}
					setExplicitBestVersionSatisfiedEpisodes(sub, remain)
				}
			}
		}

		// 若处于 Hold 待机态且开启了常驻洗版，切回 Running 以便立即重新参与洗版；
		// 统一交由 rebaseAndSaveStateOnlyLocked 落盘：当状态从 H 切出时会自动走 rebaseAndSaveWithSnapshotLocked，
		// 基于最新完整记录合并并发用户编辑字段与全部历史 DecisionSummary.Rounds 并安全清除 HoldMode。
		if sub.State == SubscribeStateHold && sub.BestVersion {
			sub.State = SubscribeStateRunning
		}
		sub.LastUpdate = time.Now().Format("2006-01-02 15:04:05")
		sat, satEps := c.EvaluateBestVersionStatus(ctx, sub)
		sub.BestVersionSatisfied = sat
		sub.BestVersionSatisfiedEpisodes = satEps

		if err := c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap); err != nil {
			return nil, err
		}
		if clearAll && vid == "" {
			c.ReleaseLeasesBySubscribeID(subID)
		}
		c.InvalidateRSSSeenForSubscribe(subID)
		return &SubscribeBestVersionMutationResult{
			Subscribe: sub,
			Archived:  false,
		}, nil
	}

	return nil, fmt.Errorf("%w: 不支持的洗版操作 %s", ErrInvalidSubscribeParam, action)
}

func recomputeAggregatePrioritiesFromVersions(sub *SubscribeRecord) {
	if sub == nil {
		return
	}
	agg := make(map[string]int)
	for _, vp := range sub.VersionProgress {
		for k, p := range vp.EpisodePriority {
			if p > agg[k] {
				agg[k] = p
			}
		}
	}
	if len(agg) == 0 {
		sub.EpisodePriority = nil
	} else {
		sub.EpisodePriority = agg
	}
	sub.CurrentPriority = 0
}
