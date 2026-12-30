package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

var (
	_ domain.SubscribeCompletionCheckHookInvoker = (*Manager)(nil)
	_ domain.SubscribeEpisodesRefreshHookInvoker = (*Manager)(nil)
	_ domain.ResourceSelectionHookInvoker        = (*Manager)(nil)
	_ domain.ResourceSubmitHookInvoker           = (*Manager)(nil)
	_ domain.ResourceDownloadHookInvoker         = (*Manager)(nil)
	_ domain.TransferInterceptHookInvoker        = (*Manager)(nil)
)

func (m *Manager) effectiveSyncHookTimeout() time.Duration {
	if m != nil && m.cfg.SyncHookTimeout > 0 {
		return m.cfg.SyncHookTimeout
	}
	return DefaultSyncHookTimeout
}

func (m *Manager) effectiveResetHookTimeout() time.Duration {
	if m != nil && m.cfg.PluginDataResetHookTimeout > 0 {
		return m.cfg.PluginDataResetHookTimeout
	}
	return DefaultPluginDataResetHookTimeout
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func toSDKSubscribeHookSnapshot(in domain.SubscribeHookSnapshot) pluginsdk.SubscribeLifecycleEventData {
	return pluginsdk.SubscribeLifecycleEventData{
		SubscribeID:            in.SubscribeID,
		Name:                   sanitizePluginReadText(in.Name),
		Year:                   strings.TrimSpace(in.Year),
		Type:                   strings.TrimSpace(in.Type),
		TMDBID:                 in.TMDBID,
		DoubanID:               strings.TrimSpace(in.DoubanID),
		BangumiID:              in.BangumiID,
		IMDBID:                 strings.TrimSpace(in.IMDBID),
		MediaSource:            strings.TrimSpace(in.MediaSource),
		MediaID:                strings.TrimSpace(in.MediaID),
		Season:                 cloneIntPtr(in.Season),
		EpisodeGroup:           strings.TrimSpace(in.EpisodeGroup),
		State:                  strings.TrimSpace(in.State),
		TotalEpisode:           cloneIntPtr(in.TotalEpisode),
		StartEpisode:           cloneIntPtr(in.StartEpisode),
		LackEpisode:            cloneIntPtr(in.LackEpisode),
		ManualTotalEpisode:     in.ManualTotalEpisode,
		SavePath:               sanitizePluginSavePath(in.SavePath),
		Downloader:             strings.TrimSpace(in.Downloader),
		TargetStorage:          strings.TrimSpace(in.TargetStorage),
		UpgradeMinDelta:        anyToNonNegativeInt(in.UpgradeMinDelta),
		SkipLibraryCheck:       in.SkipLibraryCheck,
		BestVersion:            in.BestVersion,
		BestVersionFull:        in.BestVersionFull,
		BestVersionTimeoutDays: cloneIntPtr(in.BestVersionTimeoutDays),
		HoldForBestVersion:     in.HoldForBestVersion,
		ReplaceOldOnUpgrade:    in.ReplaceOldOnUpgrade,
		MediaCategory:          strings.TrimSpace(in.MediaCategory),
		IncludeVariants:        in.IncludeVariants,
		IncludeVariantTypes:    sanitizeSubscribeVariantTypes(in.IncludeVariantTypes),
		VersionMode:            sanitizeSubscribeVersionMode(in.VersionMode),
		Username:               strings.TrimSpace(in.Username),
		Source:                 strings.TrimSpace(in.Source),
		Date:                   strings.TrimSpace(in.Date),
		LastUpdate:             strings.TrimSpace(in.LastUpdate),
	}
}

func (m *Manager) logSyncHookCallError(pid, hookName, endpoint string, hCtx context.Context, err error, extra map[string]any) {
	fields := make(map[string]any, len(extra)+3)
	for k, v := range extra {
		fields[k] = v
	}
	fields["hook"] = hookName
	fields["error"] = sanitizeBridgeErrorText(err.Error())

	var httpErr *pluginHTTPStatusError
	if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
		fields["status_code"] = httpErr.StatusCode
		m.logHost("WARN", "plugin:"+pid, "插件未实现 "+endpoint+" 端点，已 fail-open 跳过该插件", fields)
		return
	}
	timedOut := errors.Is(err, context.DeadlineExceeded) || (hCtx != nil && errors.Is(hCtx.Err(), context.DeadlineExceeded))
	fields["timed_out"] = timedOut
	m.logHost("WARN", "plugin:"+pid, hookName+" 同步钩子超时或异常，已 fail-open 跳过该插件", fields)
}

// InvokeSubscribeCompletionCheck 实现 domain.SubscribeCompletionCheckHookInvoker：
// - 按 manifest.Order 升序、同序按 manifest.ID 字典序串行调用声明了 subscribe.completion_check 的运行中插件；
// - 首个返回 cancel=true 的插件立即否决完成并短路返回；
// - 严格按白名单（"" / "P" / "S"）校验 next_state；
// - 插件超时、报错或返回非法 JSON 一律记录 WARN 并 fail-open 跳过。
func (m *Manager) InvokeSubscribeCompletionCheck(ctx context.Context, in domain.SubscribeCompletionCheckInput) domain.SubscribeCompletionCheckResult {
	if m == nil {
		return domain.SubscribeCompletionCheckResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookSubscribeCompletionCheck)
	if len(targets) == 0 {
		return domain.SubscribeCompletionCheckResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req := pluginsdk.SubscribeCompletionCheckRequest{
		Subscribe:            toSDKSubscribeHookSnapshot(in.Subscribe),
		Trigger:              strings.TrimSpace(in.Trigger),
		TotalEpisode:         in.TotalEpisode,
		StartEpisode:         in.StartEpisode,
		LackEpisode:          in.LackEpisode,
		CompletedEpisodes:    append([]int(nil), in.CompletedEpisodes...),
		MissingEpisodes:      append([]int(nil), in.MissingEpisodes...),
		BestVersion:          in.BestVersion,
		BestVersionSatisfied: in.BestVersionSatisfied,
		TopTierReached:       in.TopTierReached,
		AllCollected:         in.AllCollected,
	}
	if in.MediaInfo != nil {
		mi := &pluginsdk.SubscribeCompletionMediaSummary{
			TMDBID:       in.MediaInfo.TMDBID,
			IMDBID:       strings.TrimSpace(in.MediaInfo.IMDBID),
			DoubanID:     strings.TrimSpace(in.MediaInfo.DoubanID),
			BangumiID:    in.MediaInfo.BangumiID,
			Title:        sanitizePluginReadText(in.MediaInfo.Title),
			Year:         strings.TrimSpace(in.MediaInfo.Year),
			MediaType:    strings.TrimSpace(in.MediaInfo.MediaType),
			SeriesStatus: strings.TrimSpace(in.MediaInfo.SeriesStatus),
		}
		if in.MediaInfo.Season != nil {
			v := *in.MediaInfo.Season
			mi.Season = &v
		}
		req.MediaInfo = mi
	}

	timeout := m.effectiveSyncHookTimeout()
	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp pluginsdk.SubscribeCompletionCheckResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/subscribe-completion-check", req, &resp)
		cancel()
		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookSubscribeCompletionCheck, "/_internal/hook/subscribe-completion-check", hCtx, err, map[string]any{
				"subscribe_id": in.Subscribe.SubscribeID,
				"trigger":      in.Trigger,
			})
			continue
		}
		if resp.Cancel {
			src := strings.TrimSpace(resp.Source)
			if src == "" {
				src = pid
			}
			nextState, ok := domain.NormalizeCompletionCheckNextState(resp.NextState)
			if !ok {
				m.logHost("WARN", "plugin:"+pid, "subscribe.completion_check 返回非法 next_state，已忽略状态切换仅保留否决决策", map[string]any{
					"subscribe_id": in.Subscribe.SubscribeID,
					"next_state":   resp.NextState,
				})
				nextState = ""
			}
			return domain.SubscribeCompletionCheckResult{
				Cancel:    true,
				Source:    src,
				Reason:    sanitizePluginReadText(resp.Reason),
				NextState: nextState,
			}
		}
	}
	return domain.SubscribeCompletionCheckResult{}
}

// InvokeSubscribeEpisodesRefresh 实现 domain.SubscribeEpisodesRefreshHookInvoker：
// - 多插件按优先级串行执行，后一插件可见前序已接受的 total_episode / source / reason；
// - 严格校验覆写值范围（1 <= total_episode <= MaxSyncHookEpisodesTotal），非法值拒绝并记 WARN；
// - lease_hours 仅允许 1–168h 范围。
func (m *Manager) InvokeSubscribeEpisodesRefresh(ctx context.Context, in domain.SubscribeEpisodesRefreshInput) domain.SubscribeEpisodesRefreshResult {
	if m == nil {
		return domain.SubscribeEpisodesRefreshResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookSubscribeEpisodesRefresh)
	if len(targets) == 0 {
		return domain.SubscribeEpisodesRefreshResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	subSnap := toSDKSubscribeHookSnapshot(in.Subscribe)
	curTotal := in.TotalEpisode
	result := domain.SubscribeEpisodesRefreshResult{}
	timeout := m.effectiveSyncHookTimeout()

	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		req := pluginsdk.SubscribeEpisodesRefreshRequest{
			Subscribe:            subSnap,
			Trigger:              strings.TrimSpace(in.Trigger),
			TotalEpisode:         curTotal,
			ResolvedTotalEpisode: in.ResolvedTotalEpisode,
			ManualTotalEpisode:   in.ManualTotalEpisode,
			SeriesStatus:         strings.TrimSpace(in.SeriesStatus),
			Source:               result.Source,
			Reason:               result.Reason,
		}

		hCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp pluginsdk.SubscribeEpisodesRefreshResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/subscribe-episodes-refresh", req, &resp)
		cancel()
		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookSubscribeEpisodesRefresh, "/_internal/hook/subscribe-episodes-refresh", hCtx, err, map[string]any{
				"subscribe_id": in.Subscribe.SubscribeID,
				"trigger":      in.Trigger,
			})
			continue
		}

		if !resp.Override && resp.TotalEpisode == nil {
			continue
		}
		if resp.TotalEpisode == nil {
			m.logHost("WARN", "plugin:"+pid, "subscribe.episodes_refresh 声明 override=true 但未提供 total_episode，已忽略", map[string]any{
				"subscribe_id": in.Subscribe.SubscribeID,
			})
			continue
		}
		proposed := *resp.TotalEpisode
		// 未显式声明 Override 且仅原样回显当前 total_episode 时视作未覆写
		if !resp.Override && proposed == curTotal {
			continue
		}
		if proposed < 1 || proposed > domain.MaxSyncHookEpisodesTotal {
			m.logHost("WARN", "plugin:"+pid, "subscribe.episodes_refresh 返回越界 total_episode，已拒绝", map[string]any{
				"subscribe_id":  in.Subscribe.SubscribeID,
				"total_episode": proposed,
				"max_allowed":   domain.MaxSyncHookEpisodesTotal,
			})
			continue
		}

		src := strings.TrimSpace(resp.Source)
		if src == "" {
			src = pid
		}
		curTotal = proposed
		v := proposed
		subSnap.TotalEpisode = &v
		result.Override = true
		result.TotalEpisode = proposed
		result.Source = src
		result.Reason = sanitizePluginReadText(resp.Reason)
		if lh := domain.NormalizeEpisodesRefreshLeaseHours(resp.LeaseHours); lh > 0 {
			result.LeaseHours = lh
		}
	}

	return result
}

func toSDKResourceSelectionCandidate(c domain.ResourceSelectionCandidate) pluginsdk.ResourceSelectionCandidate {
	out := pluginsdk.ResourceSelectionCandidate{
		CandidateID:     strings.TrimSpace(c.CandidateID),
		Title:           sanitizePluginReadText(c.Title),
		Description:     sanitizePluginReadText(c.Description),
		SiteName:        sanitizePluginReadText(c.SiteName),
		InfoHash:        sanitizePureInfoHash(c.InfoHash),
		Episodes:        append([]int(nil), c.Episodes...),
		SeasonList:      append([]int(nil), c.SeasonList...),
		TotalEpisode:    c.TotalEpisode,
		Size:            c.Size,
		Seeders:         c.Seeders,
		IsSeasonPack:    c.IsSeasonPack,
		ContentVariant:  strings.TrimSpace(c.ContentVariant),
		VersionID:       strings.TrimSpace(c.VersionID),
		TierName:        strings.TrimSpace(c.TierName),
		L3Score:         c.L3Score,
		EncodedPriority: c.EncodedPriority,
		IsUpgrade:       c.IsUpgrade,
		PubDate:         strings.TrimSpace(c.PubDate),
	}
	if c.BeginSeason != nil {
		v := *c.BeginSeason
		out.BeginSeason = &v
	}
	if c.EndSeason != nil {
		v := *c.EndSeason
		out.EndSeason = &v
	}
	return out
}

func sanitizePureInfoHash(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" {
		return ""
	}
	if len(h) != 40 && len(h) != 64 {
		return ""
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return h
}

// InvokeResourceSelection 实现 domain.ResourceSelectionHookInvoker：
// - 多插件按优先级串行执行，后一插件仅收到当前仍存活且按最新顺序排列的脱敏候选列表；
// - 宿主严格只接受原候选 ID 的过滤与重排，任何伪造/未知/重复 ID 一律拦截丢弃并记 WARN；
// - 彻底剥离 Enclosure / PageURL / Cookie / Passkey / SiteDomain 与内网 IP。
func (m *Manager) InvokeResourceSelection(ctx context.Context, in domain.ResourceSelectionHookInput) domain.ResourceSelectionHookResult {
	if len(in.Candidates) == 0 {
		return domain.ResourceSelectionHookResult{}
	}
	origOrder := make([]string, 0, len(in.Candidates))
	candByID := make(map[string]pluginsdk.ResourceSelectionCandidate, len(in.Candidates))
	for _, c := range in.Candidates {
		id := strings.TrimSpace(c.CandidateID)
		if id == "" {
			continue
		}
		if _, dup := candByID[id]; dup {
			continue
		}
		origOrder = append(origOrder, id)
		candByID[id] = toSDKResourceSelectionCandidate(c)
	}
	if m == nil || len(origOrder) == 0 {
		return domain.ResourceSelectionHookResult{SelectedIDs: origOrder}
	}
	targets := m.runningHookPlugins(pluginsdk.HookResourceSelection)
	if len(targets) == 0 {
		return domain.ResourceSelectionHookResult{SelectedIDs: origOrder}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var subSnap *pluginsdk.SubscribeLifecycleEventData
	if in.Subscribe != nil {
		s := toSDKSubscribeHookSnapshot(*in.Subscribe)
		subSnap = &s
	}

	activeOrder := append([]string(nil), origOrder...)
	rejected := make(map[string]domain.ResourceSelectionRejection)
	modified := false
	timeout := m.effectiveSyncHookTimeout()

	for _, mp := range targets {
		if ctx.Err() != nil || len(activeOrder) == 0 {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		curCands := make([]pluginsdk.ResourceSelectionCandidate, 0, len(activeOrder))
		activeSet := make(map[string]struct{}, len(activeOrder))
		for _, id := range activeOrder {
			activeSet[id] = struct{}{}
			curCands = append(curCands, candByID[id])
		}

		req := pluginsdk.ResourceSelectionRequest{
			Subscribe:      subSnap,
			Trigger:        strings.TrimSpace(in.Trigger),
			VersionID:      strings.TrimSpace(in.VersionID),
			TargetEpisodes: append([]int(nil), in.TargetEpisodes...),
			Candidates:     curCands,
		}

		hCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp pluginsdk.ResourceSelectionResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/resource-selection", req, &resp)
		cancel()
		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookResourceSelection, "/_internal/hook/resource-selection", hCtx, err, map[string]any{
				"candidate_count": len(curCands),
				"trigger":         in.Trigger,
			})
			continue
		}

		src := strings.TrimSpace(resp.Source)
		if src == "" {
			src = pid
		}
		pluginReject := make(map[string]string)
		for rawID, rawReason := range resp.RejectIDs {
			id := strings.TrimSpace(rawID)
			if _, ok := activeSet[id]; !ok {
				if id != "" {
					m.logHost("WARN", "plugin:"+pid, "resource.selection reject_ids 包含未知候选 ID，已忽略", map[string]any{"candidate_id": id})
				}
				continue
			}
			pluginReject[id] = sanitizePluginReadText(rawReason)
		}
		for _, item := range resp.RejectList {
			id := strings.TrimSpace(item.CandidateID)
			if _, ok := activeSet[id]; !ok {
				if id != "" {
					m.logHost("WARN", "plugin:"+pid, "resource.selection reject_list 包含未知候选 ID，已忽略", map[string]any{"candidate_id": id})
				}
				continue
			}
			if _, exists := pluginReject[id]; !exists || strings.TrimSpace(item.Reason) != "" {
				pluginReject[id] = sanitizePluginReadText(item.Reason)
			}
		}

		var nextOrder []string
		if resp.SelectedIDs != nil {
			seenSel := make(map[string]struct{}, len(resp.SelectedIDs))
			for _, rawID := range resp.SelectedIDs {
				id := strings.TrimSpace(rawID)
				if id == "" {
					continue
				}
				if _, ok := activeSet[id]; !ok {
					m.logHost("WARN", "plugin:"+pid, "resource.selection 返回伪造或未知 candidate_id，已严格拦截丢弃", map[string]any{"candidate_id": id})
					continue
				}
				if _, rej := pluginReject[id]; rej {
					continue
				}
				if _, dup := seenSel[id]; dup {
					continue
				}
				seenSel[id] = struct{}{}
				nextOrder = append(nextOrder, id)
			}
			defaultReason := sanitizePluginReadText(resp.Reason)
			if defaultReason == "" {
				defaultReason = "未入选插件候选筛选列表"
			}
			for _, id := range activeOrder {
				if _, kept := seenSel[id]; kept {
					continue
				}
				reason := pluginReject[id]
				if reason == "" {
					reason = defaultReason
				}
				rejected[id] = domain.ResourceSelectionRejection{
					Source: src,
					Reason: reason,
				}
			}
			if !stringSliceEqual(activeOrder, nextOrder) {
				modified = true
			}
			activeOrder = nextOrder
		} else if len(pluginReject) > 0 {
			nextOrder = make([]string, 0, len(activeOrder))
			for _, id := range activeOrder {
				if reason, rej := pluginReject[id]; rej {
					if reason == "" {
						reason = sanitizePluginReadText(resp.Reason)
					}
					if reason == "" {
						reason = "被插件筛选规则拒绝"
					}
					rejected[id] = domain.ResourceSelectionRejection{
						Source: src,
						Reason: reason,
					}
					continue
				}
				nextOrder = append(nextOrder, id)
			}
			if !stringSliceEqual(activeOrder, nextOrder) {
				modified = true
			}
			activeOrder = nextOrder
		}
	}

	return domain.ResourceSelectionHookResult{
		SelectedIDs: activeOrder,
		Rejected:    rejected,
		Modified:    modified,
	}
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// InvokeResourceSubmit 实现 domain.ResourceSubmitHookInvoker：
// - 在向下载器提交单个种子之前按优先级串行调用；
// - 首个返回 cancel=true 的插件立即短路取消本次提交；
// - 仅传递脱敏字段，严禁含原始 .torrent 字节、Cookie、Passkey 或私有下载链。
func (m *Manager) InvokeResourceSubmit(ctx context.Context, in domain.ResourceSubmitHookInput) domain.ResourceSubmitHookResult {
	if m == nil {
		return domain.ResourceSubmitHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookResourceSubmit)
	if len(targets) == 0 {
		return domain.ResourceSubmitHookResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req := pluginsdk.ResourceSubmitRequest{
		SubscribeID:     in.SubscribeID,
		Downloader:      strings.TrimSpace(in.Downloader),
		InfoHash:        sanitizePureInfoHash(in.InfoHash),
		Title:           sanitizePluginReadText(in.Title),
		Description:     sanitizePluginReadText(in.Description),
		SiteName:        sanitizePluginReadText(in.SiteName),
		MediaType:       strings.TrimSpace(in.MediaType),
		TMDBID:          in.TMDBID,
		Year:            strings.TrimSpace(in.Year),
		Episodes:        append([]int(nil), in.Episodes...),
		SavePath:        sanitizePluginSavePath(in.SavePath),
		Size:            in.Size,
		VersionID:       strings.TrimSpace(in.VersionID),
		ContentVariant:  strings.TrimSpace(in.ContentVariant),
		BestVersion:     in.BestVersion,
		IsSeasonPack:    in.IsSeasonPack,
		EncodedPriority: in.EncodedPriority,
	}
	if in.Season != nil {
		v := *in.Season
		req.Season = &v
	}

	timeout := m.effectiveSyncHookTimeout()
	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp pluginsdk.ResourceSubmitResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/resource-submit", req, &resp)
		cancel()
		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookResourceSubmit, "/_internal/hook/resource-submit", hCtx, err, map[string]any{
				"subscribe_id": in.SubscribeID,
				"downloader":   in.Downloader,
			})
			continue
		}
		if resp.Cancel {
			src := strings.TrimSpace(resp.Source)
			if src == "" {
				src = pid
			}
			return domain.ResourceSubmitHookResult{
				Cancel: true,
				Source: src,
				Reason: sanitizePluginReadText(resp.Reason),
			}
		}
	}
	return domain.ResourceSubmitHookResult{}
}

// InvokeResourceDownload 实现 domain.ResourceDownloadHookInvoker：
// - 在通过 resource.submit 之后、正式触发下载提交前按优先级串行调用；
// - 首个返回 cancel=true 的插件立即短路取消本次下载；
// - 若某插件返回 mark_pending=true，安全透传该提示供主程序评估。
func (m *Manager) InvokeResourceDownload(ctx context.Context, in domain.ResourceDownloadHookInput) domain.ResourceDownloadHookResult {
	if m == nil {
		return domain.ResourceDownloadHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookResourceDownload)
	if len(targets) == 0 {
		return domain.ResourceDownloadHookResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cleanHash := sanitizePureInfoHash(in.InfoHash)
	req := pluginsdk.ResourceDownloadRequest{
		HasHash:         in.HasHash || cleanHash != "",
		InfoHash:        cleanHash,
		SubscribeID:     in.SubscribeID,
		Downloader:      strings.TrimSpace(in.Downloader),
		SavePath:        sanitizePluginSavePath(in.SavePath),
		Title:           sanitizePluginReadText(in.Title),
		Description:     sanitizePluginReadText(in.Description),
		SiteName:        sanitizePluginReadText(in.SiteName),
		MediaType:       strings.TrimSpace(in.MediaType),
		TMDBID:          in.TMDBID,
		Episodes:        append([]int(nil), in.Episodes...),
		Size:            in.Size,
		VersionID:       strings.TrimSpace(in.VersionID),
		BestVersion:     in.BestVersion,
		EncodedPriority: in.EncodedPriority,
		IsUpgrade:       in.IsUpgrade,
		IsSeasonPack:    in.IsSeasonPack,
	}
	if in.Season != nil {
		v := *in.Season
		req.Season = &v
	}

	var result domain.ResourceDownloadHookResult
	timeout := m.effectiveSyncHookTimeout()
	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp pluginsdk.ResourceDownloadResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/resource-download", req, &resp)
		cancel()
		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookResourceDownload, "/_internal/hook/resource-download", hCtx, err, map[string]any{
				"subscribe_id": in.SubscribeID,
				"downloader":   in.Downloader,
			})
			continue
		}
		src := strings.TrimSpace(resp.Source)
		if src == "" {
			src = pid
		}
		if resp.Cancel {
			return domain.ResourceDownloadHookResult{
				Cancel: true,
				Source: src,
				Reason: sanitizePluginReadText(resp.Reason),
			}
		}
		if resp.MarkPending {
			result.MarkPending = true
			if result.Source == "" {
				result.Source = src
			}
			if r := sanitizePluginReadText(resp.Reason); r != "" {
				result.Reason = r
			}
		}
	}
	return result
}

// InvokeTransferIntercept 实现 domain.TransferInterceptHookInvoker：
// - 在执行实际本地/云盘/STRM 转移前按优先级串行调用（调用方须在无锁态执行，允许插件通过 HostClient 清理旧目标）；
// - 首个返回 cancel=true 的插件立即短路拦截本次整理；
// - 任何超时或异常均记录 WARN 并 fail-open 放行。
func (m *Manager) InvokeTransferIntercept(ctx context.Context, in domain.TransferInterceptHookInput) domain.TransferInterceptHookResult {
	if m == nil {
		return domain.TransferInterceptHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookTransferIntercept)
	if len(targets) == 0 {
		return domain.TransferInterceptHookResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req := pluginsdk.TransferInterceptRequest{
		Src:           strings.TrimSpace(in.Src),
		Dest:          strings.TrimSpace(in.Dest),
		SrcStorage:    strings.TrimSpace(in.SrcStorage),
		DestStorage:   strings.TrimSpace(in.DestStorage),
		Mode:          strings.TrimSpace(in.Mode),
		MediaType:     strings.TrimSpace(in.MediaType),
		TMDBID:        in.TMDBID,
		Title:         sanitizePluginReadText(in.Title),
		Year:          strings.TrimSpace(in.Year),
		Episodes:      append([]int(nil), in.Episodes...),
		DownloadHash:  sanitizePureInfoHash(in.DownloadHash),
		SubscribeID:   in.SubscribeID,
		FileSize:      in.FileSize,
		VersionID:     strings.TrimSpace(in.VersionID),
		OverwriteMode: strings.TrimSpace(in.OverwriteMode),
	}
	if in.Season != nil {
		v := *in.Season
		req.Season = &v
	}

	timeout := m.effectiveSyncHookTimeout()
	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, timeout)
		var resp pluginsdk.TransferInterceptResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/transfer-intercept", req, &resp)
		cancel()
		if err != nil {
			m.logSyncHookCallError(pid, pluginsdk.HookTransferIntercept, "/_internal/hook/transfer-intercept", hCtx, err, map[string]any{
				"src":  in.Src,
				"dest": in.Dest,
				"mode": in.Mode,
			})
			continue
		}
		if resp.Cancel {
			src := strings.TrimSpace(resp.Source)
			if src == "" {
				src = pid
			}
			return domain.TransferInterceptHookResult{
				Cancel: true,
				Source: src,
				Reason: sanitizePluginReadText(resp.Reason),
			}
		}
	}
	return domain.TransferInterceptHookResult{}
}

// invokePluginDataResetLocked 在清空单个插件配置与 KV 数据前，以严格短超时（默认 5s）向该目标插件自身发送
// plugin.data.reset 前置同步回调；无论返回成功、报错或超时均记录日志并继续清空流程（绝不阻断管理员重置）。
func (m *Manager) invokePluginDataResetLocked(ctx context.Context, mp *managedPlugin, resetScope, reason string) {
	if m == nil || mp == nil {
		return
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	enabled := mp.enabled
	manifest := mp.manifest
	mp.mu.RUnlock()

	if rt == nil || state != StateRunning || !enabled || !manifest.HasHook(pluginsdk.HookPluginDataReset) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req := pluginsdk.PluginDataResetRequest{
		PluginID:         manifest.ID,
		StorageNamespace: manifest.StorageNamespace,
		ResetScope:       strings.TrimSpace(resetScope),
		Reason:           strings.TrimSpace(reason),
	}
	timeout := m.effectiveResetHookTimeout()
	hCtx, cancel := context.WithTimeout(ctx, timeout)
	var resp pluginsdk.PluginDataResetResponse
	err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/plugin-data-reset", req, &resp)
	cancel()
	if err != nil {
		m.logSyncHookCallError(manifest.ID, pluginsdk.HookPluginDataReset, "/_internal/hook/plugin-data-reset", hCtx, err, map[string]any{
			"reset_scope": req.ResetScope,
		})
		return
	}
	m.logHost("INFO", "plugin:"+manifest.ID, "已完成 plugin.data.reset 前置同步回调，继续清空插件数据", map[string]any{
		"reset_scope":    req.ResetScope,
		"ok":             resp.OK,
		"restored_count": resp.RestoredCount,
		"message":        sanitizePluginReadText(resp.Message),
	})
}
