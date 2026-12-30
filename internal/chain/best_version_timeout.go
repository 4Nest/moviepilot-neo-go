package chain

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// ArchiveReasonBestVersionTimeout 标识订阅因洗版超过有效时限未发生更高版本升级而被自动归档。
	ArchiveReasonBestVersionTimeout = "best_version_timeout"

	// 洗版时限计时运行态持久化键（存入 subscribe.note JSON 对象，受 422 写保护）。
	NoteKeyBestVersionStartedAt      = "best_version_started_at"
	NoteKeyBestVersionLastUpgradeAt  = "best_version_last_upgrade_at"
	NoteKeyBestVersionElapsedSeconds = "best_version_elapsed_seconds"
	NoteKeyBestVersionPausedAt       = "best_version_paused_at"
	NoteKeyArchiveReason             = "archive_reason"
)

// CloneIntPtr 深拷贝可空整型指针，用于三态配置隔离。
func CloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// SameIntPtr 比较两个可空整型指针是否表示相同的三态值。
func SameIntPtr(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func isPausedLikeSubscribeState(state string) bool {
	st := strings.ToUpper(strings.TrimSpace(state))
	return st == SubscribeStatePaused || st == SubscribeStatePending
}

func isBestVersionMonitoringEnabled(sub *SubscribeRecord) bool {
	if sub == nil {
		return false
	}
	return sub.BestVersion || sub.HoldForBestVersion || hasEnabledBestVersionRule(sub)
}

// DefaultConfigBestVersionTimeoutDays 从默认订阅配置（DefaultMovieSubscribeConfig / DefaultTvSubscribeConfig）
// 解析洗版时限（天）。未设置、为 null 或 0 时返回 0（不限）。
func DefaultConfigBestVersionTimeoutDays(cfg map[string]any) (int, bool) {
	if cfg == nil {
		return 0, false
	}
	raw, exists := cfg["best_version_timeout_days"]
	if !exists || raw == nil {
		return 0, false
	}
	switch x := raw.(type) {
	case int:
		if x < 0 {
			return 0, false
		}
		return x, true
	case int64:
		if x < 0 || x > math.MaxInt32 {
			return 0, false
		}
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x < 0 || x > math.MaxInt32 {
			return 0, false
		}
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		if err != nil || n < 0 || n > math.MaxInt32 {
			return 0, false
		}
		return int(n), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// ResolveEffectiveBestVersionTimeoutDays 按三态语义解析单订阅的最终洗版时限（天）：
//   - 单订阅显式 0：覆盖全局默认，表示本订阅不限时（返回 0）；
//   - 单订阅显式正数 N：使用本订阅自定义天数 N；
//   - 单订阅 nil（留空）：沿用对应媒体类型的全局默认配置（默认 0 不限）。
func ResolveEffectiveBestVersionTimeoutDays(sub *SubscribeRecord, defaultCfg map[string]any) int {
	if sub == nil {
		return 0
	}
	if sub.BestVersionTimeoutDays != nil {
		if *sub.BestVersionTimeoutDays <= 0 {
			return 0
		}
		return *sub.BestVersionTimeoutDays
	}
	if days, ok := DefaultConfigBestVersionTimeoutDays(defaultCfg); ok && days > 0 {
		return days
	}
	return 0
}

func (c *SubscribeChain) resolveEffectiveBestVersionTimeoutDays(ctx context.Context, sub *SubscribeRecord) int {
	if sub == nil {
		return 0
	}
	if sub.BestVersionTimeoutDays != nil {
		return ResolveEffectiveBestVersionTimeoutDays(sub, nil)
	}
	return ResolveEffectiveBestVersionTimeoutDays(sub, c.resolveDefaultSubscribeConfig(ctx, sub.Type))
}

func parseNoteRFC3339(note map[string]any, key string) (time.Time, bool) {
	if note == nil {
		return time.Time{}, false
	}
	raw, ok := note[key].(string)
	if !ok {
		return time.Time{}, false
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func parseNoteNonNegativeInt64(note map[string]any, key string) int64 {
	if note == nil {
		return 0
	}
	raw, exists := note[key]
	if !exists || raw == nil {
		return 0
	}
	switch x := raw.(type) {
	case int64:
		if x > 0 {
			return x
		}
	case int:
		if x > 0 {
			return int64(x)
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x > 0 {
			return int64(x)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil && n > 0 {
			return n
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// EnsureBestVersionTimerStarted 在尚未启动计时锚点时安全写入起算时间，绝不覆盖已有计时或破坏 note 中其它字段。
func EnsureBestVersionTimerStarted(sub *SubscribeRecord, now time.Time) bool {
	if sub == nil || !isBestVersionMonitoringEnabled(sub) {
		return false
	}
	if _, hasStart := parseNoteRFC3339(sub.Note, NoteKeyBestVersionStartedAt); hasStart {
		return false
	}
	if _, hasPaused := parseNoteRFC3339(sub.Note, NoteKeyBestVersionPausedAt); hasPaused {
		return false
	}
	if parseNoteNonNegativeInt64(sub.Note, NoteKeyBestVersionElapsedSeconds) > 0 {
		return false
	}
	if sub.Note == nil {
		sub.Note = make(map[string]any)
	}
	ts := now.UTC().Format(time.RFC3339)
	sub.Note[NoteKeyBestVersionStartedAt] = ts
	sub.Note[NoteKeyBestVersionElapsedSeconds] = int64(0)
	if isPausedLikeSubscribeState(sub.State) {
		sub.Note[NoteKeyBestVersionPausedAt] = ts
	} else {
		delete(sub.Note, NoteKeyBestVersionPausedAt)
	}
	return true
}

// RefreshBestVersionTimerOnUpgrade 在洗版监控期间发生更高版本有效洗版升级入库时，
// 重置计时起点并清零历史已累计活跃计时，避免活跃升级中的订阅被误归档。
func RefreshBestVersionTimerOnUpgrade(sub *SubscribeRecord, now time.Time) bool {
	if sub == nil || !isBestVersionMonitoringEnabled(sub) {
		return false
	}
	if sub.Note == nil {
		sub.Note = make(map[string]any)
	}
	ts := now.UTC().Format(time.RFC3339)
	sub.Note[NoteKeyBestVersionStartedAt] = ts
	sub.Note[NoteKeyBestVersionLastUpgradeAt] = ts
	sub.Note[NoteKeyBestVersionElapsedSeconds] = int64(0)
	if isPausedLikeSubscribeState(sub.State) {
		sub.Note[NoteKeyBestVersionPausedAt] = ts
	} else {
		delete(sub.Note, NoteKeyBestVersionPausedAt)
	}
	return true
}

// FreezeBestVersionTimer 将活跃中的洗版计时器冻结，累计当前活跃段秒数并持久化暂停时间戳。
func FreezeBestVersionTimer(sub *SubscribeRecord, now time.Time) bool {
	if sub == nil || sub.Note == nil {
		return false
	}
	if _, alreadyPaused := parseNoteRFC3339(sub.Note, NoteKeyBestVersionPausedAt); alreadyPaused {
		return false
	}
	startedAt, hasStart := parseNoteRFC3339(sub.Note, NoteKeyBestVersionStartedAt)
	elapsedSec := parseNoteNonNegativeInt64(sub.Note, NoteKeyBestVersionElapsedSeconds)
	if !hasStart && elapsedSec == 0 {
		return false
	}
	nowUTC := now.UTC()
	if hasStart && nowUTC.After(startedAt) {
		elapsedSec += int64(nowUTC.Sub(startedAt) / time.Second)
	}
	sub.Note[NoteKeyBestVersionElapsedSeconds] = elapsedSec
	sub.Note[NoteKeyBestVersionPausedAt] = nowUTC.Format(time.RFC3339)
	return true
}

// ResumeBestVersionTimer 从暂停冻结态恢复洗版计时，保留已累计秒数并以当前时刻开启新的活跃计时段。
func ResumeBestVersionTimer(sub *SubscribeRecord, now time.Time) bool {
	if sub == nil || sub.Note == nil {
		return false
	}
	if _, hasPaused := parseNoteRFC3339(sub.Note, NoteKeyBestVersionPausedAt); !hasPaused {
		return false
	}
	delete(sub.Note, NoteKeyBestVersionPausedAt)
	sub.Note[NoteKeyBestVersionStartedAt] = now.UTC().Format(time.RFC3339)
	return true
}

// ClearBestVersionTimer 在剧集新增缺集、总集数扩展或重置进度时清理过期的洗版超时计时锚点。
func ClearBestVersionTimer(sub *SubscribeRecord) bool {
	if sub == nil || sub.Note == nil {
		return false
	}
	changed := false
	for _, k := range []string{
		NoteKeyBestVersionStartedAt,
		NoteKeyBestVersionElapsedSeconds,
		NoteKeyBestVersionPausedAt,
	} {
		if _, exists := sub.Note[k]; exists {
			delete(sub.Note, k)
			changed = true
		}
	}
	return changed
}

// SyncBestVersionTimerOnStateChange 在订阅切换暂停/恢复状态时自动冻结或恢复洗版计时器。
func SyncBestVersionTimerOnStateChange(sub *SubscribeRecord, prevState, newState string, now time.Time) bool {
	if sub == nil {
		return false
	}
	wasPaused := isPausedLikeSubscribeState(prevState)
	nowPaused := isPausedLikeSubscribeState(newState)
	if !wasPaused && nowPaused {
		return FreezeBestVersionTimer(sub, now)
	}
	if wasPaused && !nowPaused {
		return ResumeBestVersionTimer(sub, now)
	}
	return false
}

// ComputeBestVersionElapsed 计算当前订阅已累计的活跃洗版流逝时长（不包含暂停冻结期间）。
func ComputeBestVersionElapsed(sub *SubscribeRecord, now time.Time) (elapsed time.Duration, started bool, paused bool) {
	if sub == nil || sub.Note == nil {
		return 0, false, false
	}
	elapsedSec := parseNoteNonNegativeInt64(sub.Note, NoteKeyBestVersionElapsedSeconds)
	startedAt, hasStart := parseNoteRFC3339(sub.Note, NoteKeyBestVersionStartedAt)
	_, hasPaused := parseNoteRFC3339(sub.Note, NoteKeyBestVersionPausedAt)

	if !hasStart && !hasPaused && elapsedSec == 0 {
		return 0, false, false
	}
	if hasPaused || isPausedLikeSubscribeState(sub.State) {
		return time.Duration(elapsedSec) * time.Second, true, true
	}
	total := time.Duration(elapsedSec) * time.Second
	if hasStart {
		nowUTC := now.UTC()
		if nowUTC.After(startedAt) {
			total += nowUTC.Sub(startedAt)
		}
	}
	return total, true, false
}

// isTVSeasonConfirmedEndedForTimeout 判定订阅是否满足洗版超时起算/触发的完结条件：
//   - 电影：总返回 true（调用方另行校验已首次入库完成）；
//   - 剧集：必须满足总集数已确认（>0）、无缺集（lack_episode==0）且已有入库集，
//     且目标季确认完结（手动锁定总集数，或 TMDB/插件核验确认完结/过往季，或已处于完结洗版待机态 H）。
func isTVSeasonConfirmedEndedForTimeout(sub *SubscribeRecord, refreshRes tvSeasonRefreshResult, ranRefresh bool) bool {
	if sub == nil {
		return false
	}
	if sub.Type == domain.MediaTypeMovie {
		return true
	}
	if sub.TotalEpisode <= 0 || sub.LackEpisode > 0 || len(sub.CompletedEpisodes) == 0 {
		return false
	}
	if isManualTotalEpisode(sub) {
		return true
	}
	if ranRefresh {
		if refreshRes.FetchFailed || refreshRes.BlockCompletion {
			return false
		}
		return refreshRes.SeasonConfirmedEnded
	}
	// 未配置远程元数据刷新器时，仅信任已经确认完结转入洗版待机态（H）的剧集订阅，避免对连载中剧集误计时
	return sub.State == SubscribeStateHold
}

func (c *SubscribeChain) hasActiveLeaseForSubscribe(subID int64, now time.Time) bool {
	if c == nil || subID <= 0 {
		return false
	}
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	for k, l := range c.leases {
		if l == nil || now.After(l.ExpiresAt) {
			delete(c.leases, k)
			continue
		}
		if k.SubscribeID == subID {
			return true
		}
	}
	return false
}

func (c *SubscribeChain) collectInFlightDownloadSubscribeIDs(ctx context.Context, activeSubs []*SubscribeRecord) (map[int64]bool, bool) {
	protected := make(map[int64]bool)
	if c == nil || c.deps.Dispatcher == nil {
		return protected, false
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	downloads, err := c.deps.Dispatcher.ListActiveDownloads(listCtx)
	cancel()
	if err != nil {
		if c.deps.Logger != nil {
			c.deps.Logger.WarnContext(ctx, "洗版超时巡检查询活跃下载任务失败，保守跳过本轮超时归档", "error", err.Error())
		}
		return nil, true
	}
	if len(downloads) == 0 {
		return protected, false
	}

	// 仅把未完成的活跃下载视为在途保护（排除已完成保种或暂停任务）
	activeHashes := make([]string, 0, len(downloads))
	seenHash := make(map[string]struct{}, len(downloads))
	for _, dl := range downloads {
		if dl.IsPaused || isPausedDownloadState(dl.State) || dl.Progress >= 0.9999 {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(dl.DownloadHash))
		if h == "" {
			continue
		}
		if _, dup := seenHash[h]; dup {
			continue
		}
		seenHash[h] = struct{}{}
		activeHashes = append(activeHashes, h)
	}
	if len(activeHashes) == 0 {
		return protected, false
	}

	// 1. 通过内存租约 hash 关联订阅 ID
	c.leaseMu.Lock()
	for _, l := range c.leases {
		if l == nil {
			continue
		}
		h := strings.ToLower(strings.TrimSpace(l.DownloadHash))
		if _, ok := seenHash[h]; ok && l.Key.SubscribeID > 0 {
			protected[l.Key.SubscribeID] = true
		}
	}
	c.leaseMu.Unlock()

	// 2. 通过 downloadhistory 归属线索兜底匹配（防重启后租约尚未重建或跨通道下载）
	if store, ok := c.deps.Repo.(SubscribeLeaseStore); ok && store != nil {
		hints, herr := store.ListDownloadHistoryHintsByHashes(ctx, activeHashes)
		if herr == nil && len(hints) > 0 {
			for _, hint := range hints {
				if hint.SubscribeID > 0 {
					protected[hint.SubscribeID] = true
					continue
				}
				if hint.TMDBID <= 0 {
					continue
				}
				for _, sub := range activeSubs {
					if sub == nil || sub.TMDBID != hint.TMDBID {
						continue
					}
					if hint.Type != "" && hint.Type != domain.MediaTypeUnknown && sub.Type != hint.Type {
						continue
					}
					if sub.Type == domain.MediaTypeMovie {
						protected[sub.ID] = true
						continue
					}
					hintSeason := parseFirstIntFromCSV(hint.Seasons)
					subSeason := EffectiveSubscribeSeason(sub)
					if hintSeason <= 0 || hintSeason == subSeason {
						protected[sub.ID] = true
					}
				}
			}
		}
	}

	return protected, false
}

func parseFirstIntFromCSV(raw string) int {
	for _, part := range strings.Split(strings.TrimSpace(raw), ",") {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(strings.ToUpper(p), "S")
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// ArchiveTimedOutBestVersionSubscribes 在 subscribe_refresh 周期检查链路中评估开启洗版的活跃订阅：
// 1. 电影首次入库完成起算；剧集仅在目标季确认完结且全部目标集已入库后起算（连载中/缺集/未确认总集数严禁起算或触发）；
// 2. 跳过默认 0、单订阅显式 0、未开洗版及暂停/待定订阅；
// 3. 存在进行中下载或在途洗版租约时不得触发超时归档；
// 4. 达到顶档时沿用立即归档语义；超时触发时复用 ArchiveSubscribe 移入订阅历史并记录 archive_reason 与发布完成事件。
func (c *SubscribeChain) ArchiveTimedOutBestVersionSubscribes(ctx context.Context) int {
	if c == nil || c.deps.Repo == nil {
		return 0
	}
	if _, hasScope := ctx.Value(tvRefreshScopeKey{}).(*tvRefreshRoundCache); !hasScope {
		ctx = WithTVRefreshRoundCache(ctx)
	}
	subs, err := c.listActiveSubscribesLite(ctx)
	if err != nil || len(subs) == 0 {
		return 0
	}

	// 预筛候选：仅存在至少一条开启洗版且有效时限 > 0 的活跃订阅时，才执行下载器与远程元数据检查（默认 0 时零额外开销）
	candidates := make([]*SubscribeRecord, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || isPausedLikeSubscribeState(sub.State) || !isBestVersionMonitoringEnabled(sub) {
			continue
		}
		if c.resolveEffectiveBestVersionTimeoutDays(ctx, sub) <= 0 {
			continue
		}
		candidates = append(candidates, sub)
	}
	if len(candidates) == 0 {
		return 0
	}

	inFlightByDownload, dlCheckFailed := c.collectInFlightDownloadSubscribeIDs(ctx, candidates)
	if dlCheckFailed {
		return 0
	}

	archivedCount := 0
	for _, ref := range candidates {
		if ctx.Err() != nil {
			break
		}
		// 粗筛：剧集未集齐或电影未入库，直接跳过远程请求（若残留旧锚点则清理）
		if ref.Type == domain.MediaTypeMovie && len(ref.CompletedEpisodes) == 0 {
			continue
		}
		if ref.Type == domain.MediaTypeTV && (ref.TotalEpisode <= 0 || ref.LackEpisode > 0 || len(ref.CompletedEpisodes) == 0) {
			if ref.Note != nil {
				if _, hasStart := parseNoteRFC3339(ref.Note, NoteKeyBestVersionStartedAt); hasStart {
					if unlock, lerr := c.deps.SubLock.Acquire(ctx, ref.ID); lerr == nil {
						if latest, gerr := c.getSubscribeLite(ctx, ref.ID); gerr == nil && latest != nil &&
							(latest.TotalEpisode <= 0 || latest.LackEpisode > 0 || len(latest.CompletedEpisodes) == 0) {
							initSnap := cloneSubscribeUserSnapshot(latest)
							if ClearBestVersionTimer(latest) {
								_ = c.rebaseAndSaveStateOnlyLocked(ctx, latest, initSnap)
							}
						}
						unlock()
					}
				}
			}
			continue
		}

		// 剧集完结确认（锁外调用，避免在 SubLock 内发起网络请求）
		var refreshRes tvSeasonRefreshResult
		ranRefresh := false
		if ref.Type == domain.MediaTypeTV && c.shouldRefreshBeforeCompletion(ref) {
			refreshRes = c.fetchTVSeasonRefresh(ctx, ref)
			ranRefresh = true
		}

		unlock, lerr := c.deps.SubLock.Acquire(ctx, ref.ID)
		if lerr != nil {
			continue
		}
		sub, gerr := c.getSubscribeLite(ctx, ref.ID)
		if gerr != nil || sub == nil {
			unlock()
			continue
		}
		if isPausedLikeSubscribeState(sub.State) || !isBestVersionMonitoringEnabled(sub) {
			unlock()
			continue
		}
		effectiveDays := c.resolveEffectiveBestVersionTimeoutDays(ctx, sub)
		if effectiveDays <= 0 {
			unlock()
			continue
		}
		initSnap := cloneSubscribeUserSnapshot(sub)
		stateChanged := false

		if ranRefresh {
			if c.applyTVSeasonRefreshLocked(ctx, sub, refreshRes) {
				stateChanged = true
			}
		}

		allCollected, wantHold, wantKeepBest, topTierReached := c.evaluateCollectionCompletion(ctx, sub)
		if !allCollected {
			if ClearBestVersionTimer(sub) {
				stateChanged = true
			}
			if stateChanged {
				_ = c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
			}
			unlock()
			continue
		}
		if !wantHold && !wantKeepBest {
			if stateChanged {
				_ = c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
			}
			unlock()
			continue
		}

		// 剧集必须确认目标季已完结且全集已入库才允许起算或触发超时
		if sub.Type == domain.MediaTypeTV && !isTVSeasonConfirmedEndedForTimeout(sub, refreshRes, ranRefresh) {
			if stateChanged {
				_ = c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
			}
			unlock()
			continue
		}

		now := c.deps.NowFunc().UTC()

		// 若已达顶档则沿用现有立即归档逻辑（不标记为超时）
		if topTierReached {
			if deferArchive, deferReason := c.shouldDeferArchiveForVariants(sub, now); !deferArchive {
				archOut, aerr := c.archiveSubscribeWithCompletionCheckLocked(
					ctx, ref.ID, sub, initSnap, stateChanged, "best_version_top_tier", refreshRes.SeriesStatus, true, &unlock,
				)
				if aerr == nil && archOut.Archived {
					c.InvalidateRSSSeenForSubscribe(ref.ID)
					archivedCount++
				}
			} else {
				if deferReason == "grace_started" {
					stateChanged = true
				}
				if stateChanged {
					_ = c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
				}
			}
			if unlock != nil {
				unlock()
			}
			continue
		}

		// 若订阅活跃但 note 中残留暂停标记（例如外部直接改状态），先自动解冻续算
		if ResumeBestVersionTimer(sub, now) {
			stateChanged = true
		}

		// 首次满足完成+完结条件但尚未落锚点（如存量已入库订阅刚开启洗版时限）：从此轮开始计时
		if EnsureBestVersionTimerStarted(sub, now) {
			stateChanged = true
		}

		// 在途保护：存在进行中下载或在途洗版租约时，严禁触发超时归档
		if c.hasActiveLeaseForSubscribe(sub.ID, now) || inFlightByDownload[sub.ID] {
			if stateChanged {
				_ = c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
			}
			if c.deps.Logger != nil {
				c.deps.Logger.DebugContext(ctx, "订阅存在在途下载或洗版租约，跳过洗版超时归档",
					"sub_id", sub.ID,
					"name", sub.Name,
					"type", string(sub.Type),
					"season", sub.Season,
				)
			}
			unlock()
			continue
		}

		elapsed, started, paused := ComputeBestVersionElapsed(sub, now)
		limit := time.Duration(effectiveDays) * 24 * time.Hour
		if !started || paused || elapsed < limit {
			if stateChanged {
				_ = c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap)
			}
			unlock()
			continue
		}

		// 满足洗版超时条件：标记归档原因并复用 ArchiveSubscribe 移入订阅历史、发布完成事件
		sub.ArchiveReason = ArchiveReasonBestVersionTimeout
		if sub.Note == nil {
			sub.Note = make(map[string]any)
		}
		sub.Note[NoteKeyArchiveReason] = ArchiveReasonBestVersionTimeout

		archOut, aerr := c.archiveSubscribeWithCompletionCheckLocked(
			ctx, ref.ID, sub, initSnap, stateChanged, ArchiveReasonBestVersionTimeout, refreshRes.SeriesStatus, false, &unlock,
		)
		if aerr != nil {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(ctx, "洗版超时自动归档写库失败，保留活跃状态待重试",
					"sub_id", sub.ID,
					"name", sub.Name,
					"type", string(sub.Type),
					"season", sub.Season,
					"timeout_days", effectiveDays,
					"error", aerr.Error(),
				)
			}
		} else if archOut.Archived {
			c.InvalidateRSSSeenForSubscribe(ref.ID)
			archivedCount++
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, "订阅洗版超过有效时限未发生升级，已自动归档",
					"sub_id", archOut.ArchivedSub.ID,
					"name", archOut.ArchivedSub.Name,
					"type", string(archOut.ArchivedSub.Type),
					"season", archOut.ArchivedSub.Season,
					"reason", ArchiveReasonBestVersionTimeout,
					"timeout_days", effectiveDays,
					"elapsed_hours", int(elapsed.Hours()),
				)
			}
		}
		if unlock != nil {
			unlock()
		}
	}

	return archivedCount
}
