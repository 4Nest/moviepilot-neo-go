package chain

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

var (
	// ErrResourceSubmitCancelled 表示下载提交被 resource.submit 同步钩子拦截取消。
	ErrResourceSubmitCancelled = errors.New("下载提交被插件拦截")
	// ErrResourceDownloadCancelled 表示下载触发被 resource.download 同步钩子拦截取消。
	ErrResourceDownloadCancelled = errors.New("下载触发被插件拦截")
	// ErrTransferIntercepted 表示媒体整理被 transfer.intercept 同步钩子拦截取消。
	ErrTransferIntercepted = errors.New("媒体整理被插件拦截")
)

type pluginHookCancelError struct {
	sentinel error
	source   string
	reason   string
}

func (e *pluginHookCancelError) Error() string {
	if e == nil {
		return ""
	}
	src := strings.TrimSpace(e.source)
	reason := strings.TrimSpace(e.reason)
	switch {
	case src != "" && reason != "":
		return fmt.Sprintf("%s (%s): %s", e.sentinel.Error(), src, reason)
	case reason != "":
		return fmt.Sprintf("%s: %s", e.sentinel.Error(), reason)
	case src != "":
		return fmt.Sprintf("%s (%s)", e.sentinel.Error(), src)
	default:
		return e.sentinel.Error()
	}
}

func (e *pluginHookCancelError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.sentinel
}

func newPluginHookCancelError(sentinel error, source, reason string) error {
	return &pluginHookCancelError{
		sentinel: sentinel,
		source:   strings.TrimSpace(source),
		reason:   strings.TrimSpace(reason),
	}
}

type dispatcherResourceHooksAware interface {
	handlesResourceSubmitHooks() bool
}

// SetCompletionCheckHook 动态绑定 subscribe.completion_check 同步链式钩子执行器。
func (c *SubscribeChain) SetCompletionCheckHook(h domain.SubscribeCompletionCheckHookInvoker) {
	if c == nil {
		return
	}
	c.deps.CompletionCheckHook = h
}

// SetEpisodesRefreshHook 动态绑定 subscribe.episodes_refresh 同步链式钩子执行器。
func (c *SubscribeChain) SetEpisodesRefreshHook(h domain.SubscribeEpisodesRefreshHookInvoker) {
	if c == nil {
		return
	}
	c.deps.EpisodesRefreshHook = h
}

// SetResourceSelectionHook 动态绑定 resource.selection 同步链式钩子执行器。
func (c *SubscribeChain) SetResourceSelectionHook(h domain.ResourceSelectionHookInvoker) {
	if c == nil {
		return
	}
	c.deps.ResourceSelectionHook = h
}

// SetResourceSubmitHook 动态绑定 resource.submit 同步链式钩子执行器。
func (c *SubscribeChain) SetResourceSubmitHook(h domain.ResourceSubmitHookInvoker) {
	if c == nil {
		return
	}
	c.deps.ResourceSubmitHook = h
}

// SetResourceDownloadHook 动态绑定 resource.download 同步链式钩子执行器。
func (c *SubscribeChain) SetResourceDownloadHook(h domain.ResourceDownloadHookInvoker) {
	if c == nil {
		return
	}
	c.deps.ResourceDownloadHook = h
}

func buildSubscribeHookSnapshot(sub *SubscribeRecord) domain.SubscribeHookSnapshot {
	if sub == nil {
		return domain.SubscribeHookSnapshot{}
	}
	snap := domain.SubscribeHookSnapshot{
		SubscribeID:         sub.ID,
		Name:                SanitizeEvidenceText(sub.Name),
		Year:                strings.TrimSpace(sub.Year),
		Type:                string(sub.Type),
		TMDBID:              sub.TMDBID,
		DoubanID:            strings.TrimSpace(sub.DoubanID),
		BangumiID:           sub.BangumiID,
		IMDBID:              strings.TrimSpace(sub.IMDBID),
		MediaSource:         strings.TrimSpace(sub.MediaSource),
		MediaID:             strings.TrimSpace(sub.MediaID),
		EpisodeGroup:        normalizeSubscribeEpisodeGroup(sub.EpisodeGroup),
		State:               strings.TrimSpace(sub.State),
		ManualTotalEpisode:  isManualTotalEpisode(sub),
		SavePath:            strings.TrimSpace(sub.SavePath),
		Downloader:          strings.TrimSpace(sub.Downloader),
		TargetStorage:       strings.TrimSpace(sub.TargetStorage),
		UpgradeMinDelta:     sub.UpgradeMinDelta,
		SkipLibraryCheck:    sub.SkipLibraryCheck,
		BestVersion:            sub.BestVersion,
		BestVersionFull:        sub.BestVersionFull,
		BestVersionTimeoutDays: CloneIntPtr(sub.BestVersionTimeoutDays),
		HoldForBestVersion:     sub.HoldForBestVersion,
		ReplaceOldOnUpgrade: sub.ReplaceOldOnUpgrade,
		MediaCategory:       strings.TrimSpace(sub.MediaCategory),
		IncludeVariants:     sub.IncludeVariants,
		IncludeVariantTypes: append([]string(nil), sub.IncludeVariantTypes...),
		VersionMode:         strings.TrimSpace(sub.VersionMode),
		Username:            strings.TrimSpace(sub.Username),
		Date:                strings.TrimSpace(sub.Date),
		LastUpdate:          strings.TrimSpace(sub.LastUpdate),
	}
	snap.Season = EffectiveSubscribeSeasonPtr(sub)
	if sub.TotalEpisode > 0 {
		t := sub.TotalEpisode
		snap.TotalEpisode = &t
	}
	if sub.StartEpisode > 0 {
		se := sub.StartEpisode
		snap.StartEpisode = &se
	}
	le := sub.LackEpisode
	snap.LackEpisode = &le
	return snap
}

func buildCompletionCheckInput(
	ctx context.Context,
	c *SubscribeChain,
	sub *SubscribeRecord,
	trigger string,
	seriesStatus string,
	allCollected bool,
	topTierReached bool,
) domain.SubscribeCompletionCheckInput {
	snap := buildSubscribeHookSnapshot(sub)
	missing := getEffectiveMissingEpisodes(sub)
	completed := append([]int(nil), sub.CompletedEpisodes...)
	sort.Ints(completed)
	bestSat := sub.BestVersionSatisfied
	if c != nil && (sub.BestVersion || sub.HoldForBestVersion || hasEnabledBestVersionRule(sub)) {
		bestSat, _ = c.EvaluateBestVersionStatus(ctx, sub)
	}
	var seasonPtr *int
	if sub.Type == domain.MediaTypeTV {
		s := sub.Season
		seasonPtr = &s
	}
	return domain.SubscribeCompletionCheckInput{
		Subscribe: snap,
		MediaInfo: &domain.SubscribeCompletionMediaSummary{
			TMDBID:       sub.TMDBID,
			IMDBID:       strings.TrimSpace(sub.IMDBID),
			DoubanID:     strings.TrimSpace(sub.DoubanID),
			BangumiID:    sub.BangumiID,
			Title:        SanitizeEvidenceText(sub.Name),
			Year:         strings.TrimSpace(sub.Year),
			MediaType:    string(sub.Type),
			Season:       seasonPtr,
			SeriesStatus: strings.TrimSpace(seriesStatus),
		},
		Trigger:              strings.TrimSpace(trigger),
		TotalEpisode:         sub.TotalEpisode,
		StartEpisode:         sub.StartEpisode,
		LackEpisode:          sub.LackEpisode,
		CompletedEpisodes:    completed,
		MissingEpisodes:      missing,
		BestVersion:          sub.BestVersion || sub.HoldForBestVersion || hasEnabledBestVersionRule(sub),
		BestVersionSatisfied: bestSat,
		TopTierReached:       topTierReached,
		AllCollected:         allCollected,
	}
}

// saveSubscribeDirectStateChangeLocked 在已持有 SubLock 且 sub 刚从仓储读取的最新副本上直接持久化插件触发的状态变更（如 P/S），
// 避免 applyUserSnapshotRebase 将 P/S 间切换或新置状态回滚为旧值。
func (c *SubscribeChain) saveSubscribeDirectStateChangeLocked(ctx context.Context, sub *SubscribeRecord, prevState string) error {
	if c == nil || c.deps.Repo == nil || sub == nil {
		return nil
	}
	cleanEmptyMissingSeasonKeys(sub)
	now := c.deps.NowFunc()
	SyncBestVersionTimerOnStateChange(sub, prevState, sub.State, now.UTC())
	sub.LastUpdate = now.Format("2006-01-02 15:04:05")
	if (prevState == SubscribeStateHold) != (sub.State == SubscribeStateHold) {
		if sub.State != SubscribeStateHold && sub.DecisionSummary != nil {
			sub.DecisionSummary.HoldMode = false
		}
		if full, err := c.deps.Repo.GetSubscribe(ctx, sub.ID); err == nil && full != nil {
			full.State = sub.State
			SyncBestVersionTimerOnStateChange(full, prevState, full.State, now.UTC())
			full.LastUpdate = sub.LastUpdate
			if full.State != SubscribeStateHold && full.DecisionSummary != nil {
				full.DecisionSummary.HoldMode = false
			}
			return c.deps.Repo.SaveSubscribe(ctx, full)
		}
		return c.deps.Repo.SaveSubscribe(ctx, sub)
	}
	if saver, ok := any(c.deps.Repo).(saveSubscribeWithoutDecisionRepo); ok {
		return saver.SaveSubscribeWithoutDecision(ctx, sub)
	}
	return c.deps.Repo.SaveSubscribe(ctx, sub)
}

type completionArchiveOutcome struct {
	Archived    bool
	Vetoed      bool
	StateSaved  bool
	SubMissing  bool
	VetoSource  string
	VetoReason  string
	NextState   string
	LatestSub   *SubscribeRecord
	ModifiedSub *SubscribeRecord
	ArchivedSub *SubscribeRecord
}

// archiveSubscribeWithCompletionCheckLocked 统一协调「锁外调用 subscribe.completion_check → 持锁二次核验 → 否决置态或安全归档」。
// 调用方进入时必须持有 *unlockPtr（对应 subID 的 SubLock）；函数可能释放并重新获取 *unlockPtr。
// 为彻底杜绝事件监听器重入 SubLock 死锁，EventSubscribeComplete / EventSubscribeModified 均在函数内部或调用方释放锁后安全发布：
// 本函数在返回前若完成归档或完成状态切换并结束，会自动释放 *unlockPtr 并发布事件，同时将 *unlockPtr 置为 nil，调用方按 nil 判断即可。
func (c *SubscribeChain) archiveSubscribeWithCompletionCheckLocked(
	ctx context.Context,
	subID int64,
	sub *SubscribeRecord,
	initSnap subscribeUserSnapshot,
	pendingSave bool,
	trigger string,
	seriesStatus string,
	topTierReached bool,
	unlockPtr *func(),
) (completionArchiveOutcome, error) {
	out := completionArchiveOutcome{LatestSub: sub}
	releaseLock := func() {
		if unlockPtr != nil && *unlockPtr != nil {
			fn := *unlockPtr
			*unlockPtr = nil
			fn()
		}
	}

	target := sub
	if c.deps.CompletionCheckHook != nil {
		// 先落盘已有进度，释放 SubLock 后在完全无锁态调用插件钩子（防插件反向调用 /host/v1/subscribes/* 自死锁）
		if pendingSave {
			if serr := c.rebaseAndSaveStateOnlyLocked(ctx, sub, initSnap); serr == nil {
				out.StateSaved = true
			}
			pendingSave = false
		}
		checkIn := buildCompletionCheckInput(ctx, c, sub, trigger, seriesStatus, true, topTierReached)
		releaseLock()

		decision := c.deps.CompletionCheckHook.InvokeSubscribeCompletionCheck(ctx, checkIn)

		unlockReacq, lerr := c.AcquireSubscribeLock(ctx, subID)
		if lerr != nil {
			return out, lerr
		}
		if unlockPtr != nil {
			*unlockPtr = unlockReacq
		}
		latest, gerr := c.getSubscribeLite(ctx, subID)
		if gerr != nil {
			return out, gerr
		}
		if latest == nil {
			out.SubMissing = true
			return out, nil
		}
		target = latest
		out.LatestSub = latest
		initSnap = cloneSubscribeUserSnapshot(latest)

		if decision.Cancel {
			out.Vetoed = true
			out.VetoSource = decision.Source
			out.VetoReason = decision.Reason
			nextState, ok := domain.NormalizeCompletionCheckNextState(decision.NextState)
			if !ok {
				nextState = ""
			}
			out.NextState = nextState
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, "插件否决订阅完成归档，保留活跃订阅",
					"sub_id", latest.ID,
					"name", latest.Name,
					"type", string(latest.Type),
					"season", latest.Season,
					"trigger", trigger,
					"source", decision.Source,
					"reason", decision.Reason,
					"next_state", nextState,
				)
			}
			if nextState != "" && latest.State != nextState {
				prevState := latest.State
				latest.State = nextState
				if serr := c.saveSubscribeDirectStateChangeLocked(ctx, latest, prevState); serr != nil {
					if c.deps.Logger != nil {
						c.deps.Logger.WarnContext(ctx, "插件否决订阅完成归档后更新状态失败",
							"sub_id", latest.ID,
							"next_state", nextState,
							"error", serr.Error(),
						)
					}
				} else {
					out.StateSaved = true
					out.ModifiedSub = latest
				}
			}
			var modifiedEventSub *SubscribeRecord
			if out.ModifiedSub != nil && c.deps.Events != nil {
				modifiedEventSub = cloneSubscribeRecordShallow(out.ModifiedSub)
			}
			releaseLock()
			if modifiedEventSub != nil {
				c.deps.Events.Publish(ctx, domain.EventSubscribeModified, modifiedEventSub)
			}
			return out, nil
		}

		// 放行前持锁二次核验：若插件在回调期间经 HostClient 暂停/待定或扩集，则尊重最新状态中止归档
		if latest.State == SubscribeStatePaused || latest.State == SubscribeStatePending {
			out.Vetoed = true
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, "完成检查回调期间订阅已变更为暂停或待定态，中止归档",
					"sub_id", latest.ID,
					"name", latest.Name,
					"state", latest.State,
					"trigger", trigger,
				)
			}
			return out, nil
		}
		reCollected, reWantHold, reWantKeepBest, reTopTier := c.evaluateCollectionCompletion(ctx, latest)
		if trigger == ArchiveReasonBestVersionTimeout {
			effDays := c.resolveEffectiveBestVersionTimeoutDays(ctx, latest)
			now := c.deps.NowFunc().UTC()
			elapsed, started, paused := ComputeBestVersionElapsed(latest, now)
			stillTimedOut := effDays > 0 && started && !paused && elapsed >= time.Duration(effDays)*24*time.Hour && !c.hasActiveLeaseForSubscribe(latest.ID, now)
			if !reCollected || (!reWantHold && !reWantKeepBest) || (!reTopTier && !stillTimedOut) {
				out.Vetoed = true
				if c.deps.Logger != nil {
					c.deps.Logger.InfoContext(ctx, "完成检查回调期间洗版超时状态已变化，中止超时归档",
						"sub_id", latest.ID,
						"name", latest.Name,
						"lack_episode", latest.LackEpisode,
						"total_episode", latest.TotalEpisode,
						"trigger", trigger,
					)
				}
				return out, nil
			}
			if !reTopTier {
				latest.ArchiveReason = ArchiveReasonBestVersionTimeout
				if latest.Note == nil {
					latest.Note = make(map[string]any)
				}
				latest.Note[NoteKeyArchiveReason] = ArchiveReasonBestVersionTimeout
			}
		} else if !reCollected || (reWantHold && !reTopTier) || (reWantKeepBest && !reTopTier) {
			out.Vetoed = true
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, "完成检查回调期间订阅状态已变更且不再满足归档条件，中止归档",
					"sub_id", latest.ID,
					"name", latest.Name,
					"lack_episode", latest.LackEpisode,
					"total_episode", latest.TotalEpisode,
					"trigger", trigger,
				)
			}
			return out, nil
		}
	}

	if aerr := c.deps.Repo.ArchiveSubscribe(ctx, target); aerr != nil {
		if errors.Is(aerr, ErrSubscribeNotFound) {
			out.SubMissing = true
			return out, nil
		}
		if pendingSave {
			_ = c.rebaseAndSaveStateOnlyLocked(ctx, target, initSnap)
		}
		return out, aerr
	}
	out.Archived = true
	out.ArchivedSub = target
	c.ReleaseLeasesBySubscribeID(subID)
	c.InvalidateRSSSeenForSubscribe(subID)
	var completeEventSub *SubscribeRecord
	if c.deps.Events != nil {
		completeEventSub = cloneSubscribeRecordShallow(target)
	}
	releaseLock()
	if completeEventSub != nil {
		c.deps.Events.Publish(ctx, domain.EventSubscribeComplete, completeEventSub)
	}
	return out, nil
}

// applyResourceSelectionHook 在最终推送下载前调用 resource.selection 同步钩子执行候选准入过滤与重排。
// 宿主严格仅接受原始候选 ID 的子集与重排，绝不允许插件伪造候选或篡改下载链接。
func (c *SubscribeChain) applyResourceSelectionHook(
	ctx context.Context,
	sub *SubscribeRecord,
	trigger string,
	vp effectiveVersionPlan,
	targetEpisodes []int,
	selected []evaluatedCand,
	round *DecisionRoundSummary,
	recordCandOutcome func(idx int, outcome string),
) []evaluatedCand {
	if c == nil || c.deps.ResourceSelectionHook == nil || len(selected) == 0 {
		return selected
	}

	subSnap := buildSubscribeHookSnapshot(sub)
	candByID := make(map[string]evaluatedCand, len(selected))
	hookCands := make([]domain.ResourceSelectionCandidate, 0, len(selected))
	for i, sel := range selected {
		cid := strings.TrimSpace(sel.candidateID)
		if cid == "" {
			cid = fmt.Sprintf("cand-%d-%d", sel.candIdx, i)
			selected[i].candidateID = cid
			sel.candidateID = cid
		}
		if _, dup := candByID[cid]; dup {
			cid = fmt.Sprintf("%s#%d", cid, i)
			selected[i].candidateID = cid
			sel.candidateID = cid
		}
		candByID[cid] = sel

		tor := sel.item.Torrent
		cleanTitle := SanitizeEvidenceText(tor.Title)
		cleanDesc := SanitizeEvidenceText(indexer.CleanTorrentDescriptionForDisplay(tor.Description, tor.Title, ""))
		beginS, endS, sList := extractSeasonRangeFromParsed(sel.parsed)
		tierName := ""
		l3Score := 0
		encodedPriority := 0
		if sel.decision != nil {
			tierName = sel.decision.TierName
			l3Score = sel.decision.L3Score
			encodedPriority = sel.decision.EncodedPriority
		}
		hookCands = append(hookCands, domain.ResourceSelectionCandidate{
			CandidateID:     cid,
			Title:           cleanTitle,
			Description:     cleanDesc,
			SiteName:        SanitizeEvidenceText(tor.SiteName),
			InfoHash:        extractCandidateInfoHash(tor),
			Episodes:        append([]int(nil), sel.episodes...),
			BeginSeason:     beginS,
			EndSeason:       endS,
			SeasonList:      sList,
			TotalEpisode:    extractMarkedTotalEpisode(tor.Title, tor.Description, sel.parsed),
			Size:            tor.Size,
			Seeders:         tor.Seeders,
			IsSeasonPack:    sel.isSeasonPack,
			ContentVariant:  sel.variant,
			VersionID:       vp.VersionID,
			TierName:        tierName,
			L3Score:         l3Score,
			EncodedPriority: encodedPriority,
			IsUpgrade:       sel.isUpgrade,
			PubDate:         indexer.NormalizeRSSPubDate(tor.PubDate),
		})
	}

	res := c.deps.ResourceSelectionHook.InvokeResourceSelection(ctx, domain.ResourceSelectionHookInput{
		Subscribe:      &subSnap,
		Trigger:        trigger,
		VersionID:      vp.VersionID,
		TargetEpisodes: append([]int(nil), targetEpisodes...),
		Candidates:     hookCands,
	})
	if !res.Modified {
		return selected
	}

	keptSet := make(map[string]struct{}, len(res.SelectedIDs))
	nextSelected := make([]evaluatedCand, 0, len(res.SelectedIDs))
	for _, rawID := range res.SelectedIDs {
		id := strings.TrimSpace(rawID)
		orig, ok := candByID[id]
		if !ok {
			continue
		}
		if _, dup := keptSet[id]; dup {
			continue
		}
		keptSet[id] = struct{}{}
		nextSelected = append(nextSelected, orig)
	}

	for _, orig := range selected {
		if _, kept := keptSet[orig.candidateID]; kept {
			continue
		}
		rej := res.Rejected[orig.candidateID]
		reason := strings.TrimSpace(rej.Reason)
		if reason == "" {
			reason = "被插件候选筛选规则过滤"
		}
		if src := strings.TrimSpace(rej.Source); src != "" {
			reason = fmt.Sprintf("插件过滤 (%s): %s", src, reason)
		}
		rec := buildCandidateDecisionRecord(
			orig.candidateID, vp, orig.item.Torrent, orig.episodes, orig.isSeasonPack,
			"rejected_plugin", reason, orig.decision, orig.existingEncoded,
		)
		rec.ContentVariant = orig.variant
		recordCandOutcome(orig.candIdx, rec.Outcome)
		round.Candidates = append(round.Candidates, rec)
		if c.deps.Logger != nil {
			c.deps.Logger.InfoContext(ctx, "resource.selection 插件过滤候选资源",
				"sub_id", sub.ID,
				"name", sub.Name,
				"candidate_id", orig.candidateID,
				"title", orig.item.Torrent.Title,
				"source", rej.Source,
				"reason", rej.Reason,
			)
		}
	}

	return nextSelected
}

func buildResourceSubmitInput(
	sub *SubscribeRecord,
	tor domain.TorrentInfo,
	dlName string,
	savePath string,
	infoHash string,
	versionID string,
	meta *SubscribeDispatchMeta,
) domain.ResourceSubmitHookInput {
	in := domain.ResourceSubmitHookInput{
		Downloader:  strings.TrimSpace(dlName),
		InfoHash:    strings.ToLower(strings.TrimSpace(infoHash)),
		Title:       SanitizeEvidenceText(tor.Title),
		Description: SanitizeEvidenceText(indexer.CleanTorrentDescriptionForDisplay(tor.Description, tor.Title, "")),
		SiteName:    SanitizeEvidenceText(tor.SiteName),
		SavePath:    strings.TrimSpace(savePath),
		Size:        tor.Size,
		VersionID:   strings.TrimSpace(versionID),
	}
	if sub != nil {
		in.SubscribeID = sub.ID
		in.MediaType = string(sub.Type)
		in.TMDBID = sub.TMDBID
		in.Year = strings.TrimSpace(sub.Year)
		in.BestVersion = sub.BestVersion || sub.HoldForBestVersion
		if sub.Type == domain.MediaTypeTV {
			s := sub.Season
			in.Season = &s
		}
	}
	if meta != nil {
		if len(meta.Episodes) > 0 {
			in.Episodes = append([]int(nil), meta.Episodes...)
		}
		in.ContentVariant = string(meta.ContentVariant)
		in.BestVersion = meta.BestVersion
		in.IsSeasonPack = meta.IsSeasonPack
		in.EncodedPriority = meta.EncodedPriority
		if in.VersionID == "" {
			in.VersionID = strings.TrimSpace(meta.VersionID)
		}
	}
	return in
}

func buildResourceDownloadInput(
	sub *SubscribeRecord,
	tor domain.TorrentInfo,
	dlName string,
	savePath string,
	infoHash string,
	versionID string,
	meta *SubscribeDispatchMeta,
) domain.ResourceDownloadHookInput {
	cleanHash := strings.ToLower(strings.TrimSpace(infoHash))
	in := domain.ResourceDownloadHookInput{
		HasHash:     cleanHash != "",
		InfoHash:    cleanHash,
		Downloader:  strings.TrimSpace(dlName),
		SavePath:    strings.TrimSpace(savePath),
		Title:       SanitizeEvidenceText(tor.Title),
		Description: SanitizeEvidenceText(indexer.CleanTorrentDescriptionForDisplay(tor.Description, tor.Title, "")),
		SiteName:    SanitizeEvidenceText(tor.SiteName),
		Size:        tor.Size,
		VersionID:   strings.TrimSpace(versionID),
	}
	if sub != nil {
		in.SubscribeID = sub.ID
		in.MediaType = string(sub.Type)
		in.TMDBID = sub.TMDBID
		in.BestVersion = sub.BestVersion || sub.HoldForBestVersion
		if sub.Type == domain.MediaTypeTV {
			s := sub.Season
			in.Season = &s
		}
	}
	if meta != nil {
		if len(meta.Episodes) > 0 {
			in.Episodes = append([]int(nil), meta.Episodes...)
		}
		in.BestVersion = meta.BestVersion
		in.EncodedPriority = meta.EncodedPriority
		in.IsUpgrade = meta.IsUpgrade
		in.IsSeasonPack = meta.IsSeasonPack
		if in.VersionID == "" {
			in.VersionID = strings.TrimSpace(meta.VersionID)
		}
	}
	return in
}

// markSubscribePendingFromDownloadHook 在无锁钩子返回 mark_pending=true 后，安全持 SubLock 将订阅置为 P 并广播 subscribe.modified。
func (c *SubscribeChain) markSubscribePendingFromDownloadHook(ctx context.Context, subID int64, source, reason string) {
	if c == nil || c.deps.Repo == nil || subID <= 0 {
		return
	}
	unlock, err := c.deps.SubLock.Acquire(ctx, subID)
	if err != nil {
		return
	}
	latest, gerr := c.getSubscribeLite(ctx, subID)
	if gerr != nil || latest == nil || latest.State == SubscribeStatePending {
		unlock()
		return
	}
	prevState := latest.State
	latest.State = SubscribeStatePending
	saveErr := c.saveSubscribeDirectStateChangeLocked(ctx, latest, prevState)
	unlock()
	if saveErr != nil {
		if c.deps.Logger != nil {
			c.deps.Logger.WarnContext(ctx, "resource.download 提示置待定态写库失败",
				"sub_id", subID, "source", source, "reason", reason, "error", saveErr.Error())
		}
		return
	}
	if c.deps.Events != nil {
		c.deps.Events.Publish(ctx, domain.EventSubscribeModified, latest)
	}
	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, "resource.download 提示已将订阅安全置为待定态",
			"sub_id", subID, "name", latest.Name, "source", source, "reason", reason)
	}
}

func formatEpisodesRefreshLeaseMeta(now time.Time, res tvSeasonRefreshResult) map[string]any {
	meta := make(map[string]any, 4)
	if res.PluginSource != "" {
		meta["episodes_refresh_source"] = res.PluginSource
	}
	if res.PluginReason != "" {
		meta["episodes_refresh_reason"] = res.PluginReason
	}
	if res.PluginLeaseHours >= domain.MinEpisodesRefreshLeaseHours && res.PluginLeaseHours <= domain.MaxEpisodesRefreshLeaseHours {
		meta["episodes_refresh_lease_hours"] = res.PluginLeaseHours
		meta["episodes_refresh_lease_until"] = now.UTC().Add(time.Duration(res.PluginLeaseHours) * time.Hour).Format(time.RFC3339)
	}
	return meta
}

func hasEffectiveTVRefreshResult(sub *SubscribeRecord, res tvSeasonRefreshResult) bool {
	if sub == nil || sub.Type != domain.MediaTypeTV || isManualTotalEpisode(sub) {
		return false
	}
	if res.PluginOverride && res.PluginTotalEpisode >= 1 && res.PluginTotalEpisode <= MaxBackfillEpisodeNumber && res.PluginTotalEpisode != sub.TotalEpisode {
		return true
	}
	return !res.FetchFailed && res.RemoteTotal > sub.TotalEpisode && res.RemoteTotal <= 2000
}
