package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// BindPluginAPIServer 在 API Server 构造完成后延迟绑定整理历史删除守卫、最近搜索只读缓存与受控本地刮削执行器。
func BindPluginAPIServer(caps pluginhost.Capabilities, srv *Server) {
	if srv == nil {
		return
	}
	if tfAdapter, ok := caps.TransferHistory.(*pluginTransferHistoryAdapter); ok && tfAdapter != nil {
		tfAdapter.mu.Lock()
		tfAdapter.srv = srv
		tfAdapter.mu.Unlock()
	}
	if lsAdapter, ok := caps.LastSearch.(*pluginLastSearchAdapter); ok && lsAdapter != nil {
		lsAdapter.mu.Lock()
		lsAdapter.srv = srv
		lsAdapter.mu.Unlock()
	}
	if scrapeAdapter, ok := caps.MediaScrape.(*pluginMediaScrapeAdapter); ok && scrapeAdapter != nil {
		scrapeAdapter.mu.Lock()
		scrapeAdapter.srv = srv
		scrapeAdapter.mu.Unlock()
	}
}

type pluginMediaScrapeAdapter struct {
	mu  sync.RWMutex
	srv *Server
}

var _ pluginhost.MediaScrapeGateway = (*pluginMediaScrapeAdapter)(nil)

func (a *pluginMediaScrapeAdapter) ScrapeLocalMedia(ctx context.Context, execReq pluginhost.LocalMediaScrapeExecRequest) (*pluginsdk.LocalMediaScrapeResponse, error) {
	a.mu.RLock()
	srv := a.srv
	a.mu.RUnlock()
	if srv == nil {
		return nil, pluginhost.ErrMediaScrapeUnavailable
	}
	mode, err := metadata.ParseScrapeOverrideMode(execReq.Request.Mode)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", pluginhost.ErrMediaScrapeBadRequest, err.Error())
	}
	outcome, err := srv.executeLocalMediaScrape(ctx, localMediaScrapeInput{
		Path:         execReq.Request.Path,
		Type:         execReq.Request.Type,
		TypeName:     execReq.Request.TypeName,
		MediaSource:  execReq.Request.MediaSource,
		MediaID:      execReq.Request.MediaID,
		TMDBID:       execReq.Request.TMDBID,
		DoubanID:     execReq.Request.DoubanID,
		BangumiID:    execReq.Request.BangumiID,
		EpisodeGroup: execReq.Request.EpisodeGroup,
		Title:        execReq.Request.Title,
		Year:         execReq.Request.Year,
		Season:       execReq.Request.Season,
		Episode:      execReq.Request.Episode,
		Mode:         mode,
		AllowedRoots: execReq.AllowedRoots,
	})
	if err != nil {
		return nil, err
	}
	if outcome.InvalidParam {
		return nil, fmt.Errorf("%w: %s", pluginhost.ErrMediaScrapeBadRequest, outcome.Message)
	}
	resp := &pluginsdk.LocalMediaScrapeResponse{
		Success:              outcome.Success,
		Message:              outcome.Message,
		Path:                 outcome.Path,
		Mode:                 string(outcome.Mode),
		NFOPath:              outcome.NFOPath,
		NFOFiles:             outcome.NFOFiles,
		WrittenFiles:         outcome.WrittenFiles,
		SkippedFiles:         outcome.SkippedFiles,
		Warnings:             outcome.Warnings,
		Errors:               outcome.Errors,
		PosterPath:           outcome.PosterPath,
		PosterDownloaded:     outcome.PosterDownloaded,
		PosterError:          outcome.PosterError,
		MediaServerRefreshed: outcome.MediaServerRefreshed,
		RefreshedPaths:       outcome.RefreshedPaths,
	}
	if outcome.Media != nil {
		resp.Media = &pluginsdk.LocalMediaScrapeMediaSummary{
			Title:         outcome.Media.Title,
			OriginalTitle: outcome.Media.OriginalTitle,
			Year:          outcome.Media.Year,
			Type:          string(outcome.Media.Type),
			TMDBID:        outcome.Media.TMDBID,
			IMDBID:        outcome.Media.IMDBID,
			TVDBID:        outcome.Media.TVDBID,
			DoubanID:      outcome.Media.DoubanID,
			BangumiID:     outcome.Media.BangumiID,
		}
	}
	return resp, nil
}

// ---------------- #8 / #9 / #11：pluginSubscribeAdapter Phase 2 扩展 ----------------

var (
	_ pluginhost.SubscribeMissingResolver          = (*pluginSubscribeAdapter)(nil)
	_ pluginhost.SubscribeCRUDGateway              = (*pluginSubscribeAdapter)(nil)
	_ pluginhost.SubscribeHistoryPageReader        = (*pluginSubscribeAdapter)(nil)
	_ pluginhost.SubscribeCandidateEvidenceGateway = (*pluginSubscribeAdapter)(nil)
)

func (a *pluginSubscribeAdapter) ResolveSubscribeMissing(
	ctx context.Context,
	req pluginsdk.ResolveSubscribeMissingRequest,
) (*pluginsdk.ResolveSubscribeMissingResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	res, err := sc.ResolveSubscribeMissing(ctx, chain.SubscribeMissingQuery{
		SubscribeID:                 req.SubscribeID,
		Type:                        domain.NormalizeMediaType(req.Type),
		Title:                       req.Title,
		Year:                        req.Year,
		TMDBID:                      req.TMDBID,
		IMDBID:                      req.IMDBID,
		DoubanID:                    req.DoubanID,
		BangumiID:                   req.BangumiID,
		Season:                      req.Season,
		TotalEpisode:                req.TotalEpisode,
		StartEpisode:                req.StartEpisode,
		CompletedEpisodes:           req.CompletedEpisodes,
		BestVersion:                 req.BestVersion,
		BestVersionFull:             req.BestVersionFull,
		HoldForBestVersion:          req.HoldForBestVersion,
		BestVersionAcceptDownloaded: req.BestVersionAcceptDownloaded,
		ManualTotalEpisode:          req.ManualTotalEpisode,
		TotalsAreEpisodeNumbers:     req.TotalsAreEpisodeNumbers,
		RaiseOnQueryFailure:         req.RaiseOnQueryFailure,
	}, a.buildTransferPresenceFetcher())
	if err != nil {
		if errors.Is(err, chain.ErrLibraryQueryFailed) {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrLibraryQueryFailed, err.Error())
		}
		return nil, mapSubscribeMutationError(err)
	}
	return &pluginsdk.ResolveSubscribeMissingResponse{
		SubscribeID:                  res.SubscribeID,
		Type:                         string(res.Type),
		Season:                       res.Season,
		EffectiveTotalEpisode:        res.EffectiveTotalEpisode,
		StartEpisode:                 res.StartEpisode,
		ManualTotalEpisode:           res.ManualTotalEpisode,
		ExpectedEpisodes:             res.ExpectedEpisodes,
		LibraryEpisodes:              res.LibraryEpisodes,
		DownloadedEpisodes:           res.DownloadedEpisodes,
		ExistingEpisodes:             res.ExistingEpisodes,
		MissingEpisodes:              res.MissingEpisodes,
		LackEpisode:                  res.LackEpisode,
		MovieExists:                  res.MovieExists,
		Complete:                     res.Complete,
		BestVersion:                  res.BestVersion,
		BestVersionSatisfied:         res.BestVersionSatisfied,
		BestVersionSatisfiedEpisodes: res.BestVersionSatisfiedEpisodes,
		BestVersionPendingEpisodes:   res.BestVersionPendingEpisodes,
		QueryFailed:                  res.QueryFailed,
		QueryError:                   res.QueryError,
		LibrarySource:                res.LibrarySource,
	}, nil
}

func (a *pluginSubscribeAdapter) GetSubscribe(ctx context.Context, id int64) (*pluginsdk.SubscribeItem, error) {
	if a.repo == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	if id <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", pluginhost.ErrSubscribeBadRequest)
	}
	sub, err := a.repo.GetSubscribeLite(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, pluginhost.ErrSubscribeNotFound
	}
	item := a.toPluginSubscribeItem(ctx, sub)
	return &item, nil
}

func (a *pluginSubscribeAdapter) CreateSubscribe(
	ctx context.Context,
	pluginID string,
	req pluginsdk.CreateSubscribeRequest,
) (*pluginsdk.CreateSubscribeResponse, error) {
	if _, _, _, _, verr := validateAndNormalizePluginSubscribeV1015Config(
		req.UpgradeMinDelta,
		req.VersionMode,
		req.IncludeVariantTypes,
		req.MediaCategory,
	); verr != nil {
		return nil, mapSubscribeMutationError(verr)
	}
	if req.BestVersionTimeoutDays != nil && *req.BestVersionTimeoutDays < 0 {
		return nil, fmt.Errorf("%w: 洗版时限 (best_version_timeout_days) 不能为负数", pluginhost.ErrSubscribeBadRequest)
	}
	addRes, err := a.AddSubscribe(ctx, req)
	if err != nil {
		return nil, mapSubscribeMutationError(err)
	}
	out := &pluginsdk.CreateSubscribeResponse{
		Success:     addRes.Success,
		SubscribeID: addRes.SubscribeID,
		Message:     addRes.Message,
	}
	if addRes.SubscribeID > 0 && a.repo != nil {
		if sub, gerr := a.repo.GetSubscribeLite(ctx, addRes.SubscribeID); gerr == nil && sub != nil {
			item := a.toPluginSubscribeItem(ctx, sub)
			out.Subscribe = &item
		}
	}
	if a.logs != nil {
		a.logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "插件受控创建订阅",
			"plugin_id", pluginID,
			"subscribe_id", out.SubscribeID,
			"title", req.Title,
			"success", out.Success,
		)
	}
	return out, nil
}

func (a *pluginSubscribeAdapter) UpdateSubscribe(
	ctx context.Context,
	pluginID string,
	id int64,
	req pluginsdk.UpdateSubscribeRequest,
) (*pluginsdk.UpdateSubscribeResponse, error) {
	if a.repo == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	if id <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", pluginhost.ErrSubscribeBadRequest)
	}

	// 前置校验：save_path 路径安全边界、媒体类型与状态枚举
	var validatedSavePath *string
	if req.SavePath != nil {
		cleanPath, perr := validatePluginSubscribeSavePath(ctx, a.db, *req.SavePath)
		if perr != nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrSubscribeBadRequest, perr.Error())
		}
		validatedSavePath = &cleanPath
	}
	if req.Type != nil {
		rawType := strings.TrimSpace(*req.Type)
		normType := domain.NormalizeMediaType(rawType)
		if rawType == "" || (normType != domain.MediaTypeMovie && normType != domain.MediaTypeTV) {
			return nil, fmt.Errorf("%w: 订阅媒体类型无效（仅支持 电影/movie 或 电视剧/tv）", pluginhost.ErrSubscribeBadRequest)
		}
	}
	if req.State != nil {
		rawState := strings.TrimSpace(*req.State)
		if rawState != "" && !chain.IsValidSubscribeState(rawState) {
			return nil, fmt.Errorf("%w: 订阅状态无效: %s", pluginhost.ErrSubscribeBadRequest, rawState)
		}
	}
	if req.TMDBID != nil && *req.TMDBID < 0 {
		return nil, fmt.Errorf("%w: tmdbid 不能为负数", pluginhost.ErrSubscribeBadRequest)
	}
	if req.TotalEpisode != nil && *req.TotalEpisode < 0 {
		return nil, fmt.Errorf("%w: total_episode 不能为负数", pluginhost.ErrSubscribeBadRequest)
	}
	if req.StartEpisode != nil && *req.StartEpisode < 0 {
		return nil, fmt.Errorf("%w: start_episode 不能为负数", pluginhost.ErrSubscribeBadRequest)
	}
	if req.UpgradeMinDelta != nil && *req.UpgradeMinDelta < 0 {
		return nil, fmt.Errorf("%w: 升级最小分差 (upgrade_min_delta) 不能为负数", pluginhost.ErrSubscribeBadRequest)
	}
	if req.BestVersionTimeoutDays != nil && *req.BestVersionTimeoutDays < 0 {
		return nil, fmt.Errorf("%w: 洗版时限 (best_version_timeout_days) 不能为负数", pluginhost.ErrSubscribeBadRequest)
	}
	var normalizedVersionMode *string
	if req.VersionMode != nil {
		normMode, merr := chain.ValidateVersionMode(*req.VersionMode)
		if merr != nil {
			return nil, mapSubscribeMutationError(merr)
		}
		normalizedVersionMode = &normMode
	}
	var normalizedVariantTypes []string
	if len(req.IncludeVariantTypes) > 0 {
		normVariants, verr := chain.ValidateIncludeVariantTypes(req.IncludeVariantTypes)
		if verr != nil {
			return nil, mapSubscribeMutationError(verr)
		}
		normalizedVariantTypes = normVariants
	}
	var validatedMediaCategory *string
	if req.MediaCategory != nil {
		cleanCat, cerr := validatePluginSubscribeMediaCategory(*req.MediaCategory)
		if cerr != nil {
			return nil, mapSubscribeMutationError(cerr)
		}
		validatedMediaCategory = &cleanCat
	}

	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()

	unlock := func() {}
	if sc != nil {
		u, lerr := sc.AcquireSubscribeLock(ctx, id)
		if lerr != nil {
			return nil, lerr
		}
		unlock = u
	}

	existing, err := a.repo.GetSubscribeLite(ctx, id)
	if err != nil {
		unlock()
		return nil, err
	}
	if existing == nil {
		unlock()
		return nil, pluginhost.ErrSubscribeNotFound
	}

	// 严格仅合并白名单配置字段，严禁覆盖 Username 及 PR #411 保护的所有运行态字段
	merged := *existing
	if existing.Note != nil {
		merged.Note = make(map[string]any, len(existing.Note))
		for k, v := range existing.Note {
			merged.Note[k] = v
		}
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		merged.Name = strings.TrimSpace(*req.Name)
	}
	if req.Year != nil {
		merged.Year = strings.TrimSpace(*req.Year)
	}
	if req.Type != nil && strings.TrimSpace(*req.Type) != "" {
		merged.Type = domain.NormalizeMediaType(*req.Type)
	}
	if req.Keyword != nil {
		merged.Keyword = strings.TrimSpace(*req.Keyword)
	}
	if req.TMDBID != nil {
		merged.TMDBID = *req.TMDBID
	}
	if req.IMDBID != nil {
		merged.IMDBID = strings.TrimSpace(*req.IMDBID)
	}
	if req.DoubanID != nil {
		merged.DoubanID = strings.TrimSpace(*req.DoubanID)
	}
	if req.BangumiID != nil {
		merged.BangumiID = *req.BangumiID
	}
	if req.Season != nil {
		merged.Season = *req.Season
		if merged.Type == domain.MediaTypeTV {
			if merged.Note == nil {
				merged.Note = map[string]any{}
			}
			if *req.Season == 0 {
				merged.Note["explicit_season_zero"] = true
			} else {
				delete(merged.Note, "explicit_season_zero")
			}
		}
	}
	if req.Poster != nil {
		merged.Poster = strings.TrimSpace(*req.Poster)
	}
	if req.Backdrop != nil {
		merged.Backdrop = strings.TrimSpace(*req.Backdrop)
	}
	if req.Description != nil {
		merged.Description = strings.TrimSpace(*req.Description)
	}
	if req.Vote != nil {
		merged.Vote = *req.Vote
	}
	if req.TotalEpisode != nil {
		merged.TotalEpisode = *req.TotalEpisode
	}
	if req.StartEpisode != nil {
		merged.StartEpisode = *req.StartEpisode
	}
	if req.ManualTotalEpisode != nil {
		merged.ManualTotalEpisode = *req.ManualTotalEpisode
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if *req.ManualTotalEpisode {
			merged.Note["manual_total_episode"] = true
		} else {
			delete(merged.Note, "manual_total_episode")
		}
	}
	if validatedSavePath != nil {
		merged.SavePath = *validatedSavePath
	}
	if req.Downloader != nil {
		merged.Downloader = strings.TrimSpace(*req.Downloader)
	}
	if req.TargetStorage != nil {
		merged.TargetStorage = strings.TrimSpace(*req.TargetStorage)
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if merged.TargetStorage != "" {
			merged.Note["target_storage"] = merged.TargetStorage
		} else {
			delete(merged.Note, "target_storage")
		}
	}
	if req.BestVersion != nil {
		merged.BestVersion = *req.BestVersion
	}
	if req.BestVersionFull != nil {
		merged.BestVersionFull = *req.BestVersionFull
	}
	if req.BestVersionTimeoutDaysSet || req.BestVersionTimeoutDays != nil {
		merged.BestVersionTimeoutDays = chain.CloneIntPtr(req.BestVersionTimeoutDays)
	}
	if req.HoldForBestVersion != nil {
		merged.HoldForBestVersion = *req.HoldForBestVersion
	}
	if req.ReplaceOldOnUpgrade != nil {
		merged.ReplaceOldOnUpgrade = *req.ReplaceOldOnUpgrade
	}
	if req.UpgradeMinDelta != nil {
		merged.UpgradeMinDelta = *req.UpgradeMinDelta
	}
	if req.Filter != nil {
		merged.Filter = strings.TrimSpace(*req.Filter)
	}
	if req.FilterGroupsSet {
		merged.FilterGroups = append([]string(nil), req.FilterGroups...)
	} else if req.Filter != nil {
		f := strings.TrimSpace(*req.Filter)
		if f == "" {
			merged.FilterGroups = nil
		} else {
			merged.FilterGroups = []string{f}
		}
	}
	if req.Include != nil {
		merged.Include = strings.TrimSpace(*req.Include)
	}
	if req.Exclude != nil {
		merged.Exclude = strings.TrimSpace(*req.Exclude)
	}
	if req.Quality != nil {
		merged.Quality = strings.TrimSpace(*req.Quality)
	}
	if req.Resolution != nil {
		merged.Resolution = strings.TrimSpace(*req.Resolution)
	}
	if req.Effect != nil {
		merged.Effect = strings.TrimSpace(*req.Effect)
	}
	if req.ReleaseGroup != nil {
		merged.ReleaseGroup = strings.TrimSpace(*req.ReleaseGroup)
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if merged.ReleaseGroup != "" {
			merged.Note["release_group"] = merged.ReleaseGroup
		} else {
			delete(merged.Note, "release_group")
		}
	}
	if req.EpisodeOffset != nil {
		merged.EpisodeOffset = strings.TrimSpace(*req.EpisodeOffset)
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if merged.EpisodeOffset != "" {
			merged.Note["episode_offset"] = merged.EpisodeOffset
		} else {
			delete(merged.Note, "episode_offset")
		}
	}
	if req.CustomWords != nil {
		merged.CustomWords = strings.TrimSpace(*req.CustomWords)
	}
	if req.SitesSet {
		merged.Sites = append([]int64(nil), req.Sites...)
	}
	if req.EpisodeGroup != nil {
		g := strings.TrimSpace(*req.EpisodeGroup)
		merged.EpisodeGroup = &g
	}
	if req.State != nil && strings.TrimSpace(*req.State) != "" {
		merged.State = chain.NormalizeSubscribeState(*req.State)
	}
	if req.SkipLibraryCheck != nil {
		merged.SkipLibraryCheck = *req.SkipLibraryCheck
	}
	if req.SearchIMDBID != nil {
		merged.SearchIMDBID = *req.SearchIMDBID
	}
	if validatedMediaCategory != nil {
		merged.MediaCategory = *validatedMediaCategory
	}
	if req.IncludeVariants != nil {
		merged.IncludeVariants = *req.IncludeVariants
	}
	if len(normalizedVariantTypes) > 0 {
		merged.IncludeVariantTypes = append([]string(nil), normalizedVariantTypes...)
	}
	if normalizedVersionMode != nil {
		merged.VersionMode = *normalizedVersionMode
	}
	if req.UserNote != nil {
		merged.UserNote = strings.TrimSpace(*req.UserNote)
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if merged.UserNote != "" {
			merged.Note["user_note"] = merged.UserNote
		} else {
			delete(merged.Note, "user_note")
		}
	}

	chain.SyncBestVersionTimerOnStateChange(&merged, existing.State, merged.State, time.Now().UTC())
	if err := a.repo.SaveSubscribeWithoutDecision(ctx, &merged); err != nil {
		unlock()
		return nil, err
	}
	if sc != nil {
		sc.InvalidateRSSSeenForSubscribe(id)
	}
	unlock()

	if a.bus != nil {
		a.bus.Publish(ctx, domain.EventSubscribeModified, map[string]any{
			"subscribe_id":   merged.ID,
			"subscribe_info": &merged,
			"source":         "plugin:" + pluginID,
		})
	}
	if a.logs != nil {
		a.logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "插件受控更新订阅配置完成",
			"plugin_id", pluginID,
			"sub_id", merged.ID,
			"name", merged.Name,
			"state", merged.State,
		)
	}
	item := a.toPluginSubscribeItem(ctx, &merged)
	return &pluginsdk.UpdateSubscribeResponse{
		Success:   true,
		Message:   "订阅配置已更新",
		Subscribe: &item,
	}, nil
}

func (a *pluginSubscribeAdapter) ForceSearchSubscribe(
	ctx context.Context,
	pluginID string,
	id int64,
) (*pluginsdk.ForceSearchSubscribeResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil || a.repo == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	if id <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", pluginhost.ErrSubscribeBadRequest)
	}
	sub, err := a.repo.GetSubscribeLite(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, pluginhost.ErrSubscribeNotFound
	}

	if enqRes, enqErr := sc.EnqueueSubscribeSearch(id, "force", func(subID int64, round *chain.DecisionRoundSummary, serr error) {
		if a.logs == nil {
			return
		}
		if serr != nil {
			a.logs.Logger(domain.ScopeSubscribe).Warn("插件触发的强制订阅搜索失败",
				"plugin_id", pluginID,
				"sub_id", subID,
				"error", serr.Error(),
			)
			return
		}
		selected := 0
		if round != nil {
			selected = round.SelectedCount
		}
		a.logs.Logger(domain.ScopeSubscribe).Info("插件触发的强制订阅搜索完成",
			"plugin_id", pluginID,
			"sub_id", subID,
			"selected", selected,
		)
	}); enqErr == nil {
		return &pluginsdk.ForceSearchSubscribeResponse{
			Success:     true,
			SubscribeID: id,
			Status:      enqRes.Status,
			Message:     "已将订阅强制搜索加入后台执行队列",
		}, nil
	} else {
		// 后台 Worker 池未启动（如单测或轻量模式）时回退同步执行，避免静默丢弃
		if _, serr := sc.ExecuteSubscribeSearch(ctx, id, "force", nil); serr != nil {
			return nil, mapSubscribeMutationError(serr)
		}
		return &pluginsdk.ForceSearchSubscribeResponse{
			Success:     true,
			SubscribeID: id,
			Status:      "completed",
			Message:     "订阅强制搜索已执行完成",
		}, nil
	}
}

func (a *pluginSubscribeAdapter) GetSubscribeDecisions(ctx context.Context, id int64) (*pluginsdk.SubscribeDecisionsResponse, error) {
	if a.repo == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	if id <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", pluginhost.ErrSubscribeBadRequest)
	}
	sub, err := a.repo.GetSubscribe(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, pluginhost.ErrSubscribeNotFound
	}
	sanitized := chain.SanitizeDecisionHistory(sub.DecisionSummary)
	out := &pluginsdk.SubscribeDecisionsResponse{
		SubscribeID: id,
		Rounds:      []pluginsdk.SubscribeDecisionRound{},
	}
	if sanitized == nil {
		return out, nil
	}
	out.HoldMode = sanitized.HoldMode
	out.Rounds = make([]pluginsdk.SubscribeDecisionRound, 0, len(sanitized.Rounds))
	for _, r := range sanitized.Rounds {
		ts := ""
		if !r.Timestamp.IsZero() {
			ts = r.Timestamp.UTC().Format(time.RFC3339)
		}
		cands := make([]pluginsdk.SubscribeDecisionCandidate, 0, len(r.Candidates))
		for _, c := range r.Candidates {
			cands = append(cands, pluginsdk.SubscribeDecisionCandidate{
				CandidateID:     c.CandidateID,
				VersionID:       c.VersionID,
				ContentVariant:  c.ContentVariant,
				Title:           c.Title,
				Description:     c.Description,
				SiteName:        c.SiteName,
				InfoHash:        c.InfoHash,
				Size:            c.Size,
				Seeders:         c.Seeders,
				Episodes:        append([]int(nil), c.Episodes...),
				IsSeasonPack:    c.IsSeasonPack,
				Outcome:         c.Outcome,
				Reason:          c.Reason,
				TierName:        c.TierName,
				L3Score:         c.L3Score,
				EncodedPriority: c.EncodedPriority,
				ExistingScore:   c.ExistingScore,
			})
		}
		out.Rounds = append(out.Rounds, pluginsdk.SubscribeDecisionRound{
			RoundID:            r.RoundID,
			Trigger:            r.Trigger,
			Timestamp:          ts,
			TotalFound:         r.TotalFound,
			SelectedCount:      r.SelectedCount,
			RejectedL1Count:    r.RejectedL1Count,
			RejectedBlacklist:  r.RejectedBlacklist,
			CoveredInFlight:    r.CoveredInFlight,
			CoveredExisting:    r.CoveredExisting,
			DeltaInsufficient:  r.DeltaInsufficient,
			FoldedBySeasonPack: r.FoldedBySeasonPack,
			SeasonPackUsed:     r.SeasonPackUsed,
			SkipReason:         r.SkipReason,
			Candidates:         cands,
		})
	}
	return out, nil
}

func (a *pluginSubscribeAdapter) ListSubscribeHistoryPage(
	ctx context.Context,
	req pluginsdk.ListSubscribeHistoryRequest,
) (*pluginsdk.SubscribeHistoryPage, error) {
	page := req.Page
	if page < 1 {
		page = 1
	}
	count := req.Count
	if count <= 0 {
		count = 30
	}
	if count > 500 {
		count = 500
	}
	if a.db == nil {
		return &pluginsdk.SubscribeHistoryPage{
			Items: []pluginsdk.SubscribeHistoryItem{},
			Page:  page,
			Count: count,
		}, nil
	}

	var (
		whereClauses []string
		args         []any
	)
	if rawType := strings.TrimSpace(req.Type); rawType != "" {
		norm := domain.NormalizeMediaType(rawType)
		switch norm {
		case domain.MediaTypeMovie:
			whereClauses = append(whereClauses, "type IN (?, ?)")
			args = append(args, string(domain.MediaTypeMovie), "movie")
		case domain.MediaTypeTV:
			whereClauses = append(whereClauses, "type IN (?, ?)")
			args = append(args, string(domain.MediaTypeTV), "tv")
		default:
			whereClauses = append(whereClauses, "type = ?")
			args = append(args, rawType)
		}
	}
	whereSQL := ""
	if len(whereClauses) > 0 {
		whereSQL = " WHERE " + strings.Join(whereClauses, " AND ")
	}

	var total int
	if err := a.db.QueryRow(ctx, "SELECT COUNT(*) FROM subscribehistory"+whereSQL, args...).Scan(&total); err != nil {
		return nil, err
	}
	offset := (page - 1) * count
	if offset < 0 || offset >= total {
		return &pluginsdk.SubscribeHistoryPage{
			Items:   []pluginsdk.SubscribeHistoryItem{},
			Total:   total,
			Page:    page,
			Count:   count,
			HasMore: false,
		}, nil
	}

	queryArgs := append(append([]any(nil), args...), count, offset)
	rows, err := a.db.Query(
		ctx,
		`SELECT id, COALESCE(name,''), COALESCE(year,''), COALESCE(type,''), COALESCE(tmdbid,0), COALESCE(season,0),
		 COALESCE(poster,''), COALESCE(backdrop,''), COALESCE(date,''), COALESCE(username,''), COALESCE(episode_group,''), COALESCE(total_episode,0),
		 best_version_timeout_days, COALESCE(archive_reason,'')
		 FROM subscribehistory`+whereSQL+` ORDER BY id DESC LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]pluginsdk.SubscribeHistoryItem, 0, min(count, total-offset))
	for rows.Next() {
		var (
			it         pluginsdk.SubscribeHistoryItem
			timeoutRaw sql.NullInt64
		)
		if err := rows.Scan(
			&it.ID, &it.Name, &it.Year, &it.Type, &it.TMDBID, &it.Season,
			&it.Poster, &it.Backdrop, &it.Date, &it.Username, &it.EpisodeGroup, &it.TotalEpisode,
			&timeoutRaw, &it.ArchiveReason,
		); err != nil {
			return nil, err
		}
		if timeoutRaw.Valid {
			v := int(timeoutRaw.Int64)
			it.BestVersionTimeoutDays = &v
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &pluginsdk.SubscribeHistoryPage{
		Items:   items,
		Total:   total,
		Page:    page,
		Count:   count,
		HasMore: offset+len(items) < total,
	}, nil
}

func sanitizeConfigMapForPlugin(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		if strings.Contains(lk, "cookie") || strings.Contains(lk, "passkey") ||
			strings.Contains(lk, "token") || strings.Contains(lk, "secret") ||
			strings.Contains(lk, "password") || strings.Contains(lk, "apikey") || strings.Contains(lk, "api_key") {
			continue
		}
		if subMap, ok := v.(map[string]any); ok {
			out[k] = sanitizeConfigMapForPlugin(subMap)
		} else {
			out[k] = v
		}
	}
	return out
}

func (a *pluginSubscribeAdapter) GetDefaultTVSubscribeConfig(ctx context.Context) (*pluginsdk.DefaultTVSubscribeConfigResponse, error) {
	if a.db == nil {
		return &pluginsdk.DefaultTVSubscribeConfigResponse{Found: false, Config: map[string]any{}}, nil
	}
	raw, ok, err := a.db.GetConfig(ctx, "DefaultTvSubscribeConfig")
	if err != nil {
		return nil, err
	}
	if !ok || raw == nil {
		return &pluginsdk.DefaultTVSubscribeConfigResponse{Found: false, Config: map[string]any{}}, nil
	}
	cfgMap, isMap := raw.(map[string]any)
	if !isMap {
		b, mErr := json.Marshal(raw)
		if mErr == nil {
			_ = json.Unmarshal(b, &cfgMap)
		}
	}
	if cfgMap == nil {
		return &pluginsdk.DefaultTVSubscribeConfigResponse{Found: false, Config: map[string]any{}}, nil
	}
	return &pluginsdk.DefaultTVSubscribeConfigResponse{
		Found:  true,
		Config: sanitizeConfigMapForPlugin(cfgMap),
	}, nil
}

func (a *pluginSubscribeAdapter) ListSubscribeCandidateEvidence(
	ctx context.Context,
	subscribeID int64,
) (*pluginsdk.SubscribeCandidateEvidenceResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	list, err := sc.ListSubscribeCandidateEvidence(ctx, subscribeID)
	if err != nil {
		return nil, mapSubscribeMutationError(err)
	}
	items := make([]pluginsdk.SubscribeCandidateEvidenceItem, 0, len(list))
	for _, ev := range list {
		items = append(items, pluginsdk.SubscribeCandidateEvidenceItem{
			Title:           ev.Title,
			Description:     ev.Description,
			SiteName:        ev.SiteName,
			Episodes:        append([]int(nil), ev.Episodes...),
			BeginSeason:     ev.BeginSeason,
			EndSeason:       ev.EndSeason,
			SeasonList:      append([]int(nil), ev.SeasonList...),
			TotalEpisode:    ev.TotalEpisode,
			IsSeasonPack:    ev.IsSeasonPack,
			IsCompletedHint: ev.IsCompletedHint,
			MatchSource:     ev.MatchSource,
			ResourceSource:  ev.ResourceSource,
			Size:            ev.Size,
			Seeders:         ev.Seeders,
			PubDate:         ev.PubDate,
			Outcome:         ev.Outcome,
			Reason:          ev.Reason,
			VersionID:       ev.VersionID,
			ContentVariant:  ev.ContentVariant,
		})
	}
	return &pluginsdk.SubscribeCandidateEvidenceResponse{
		SubscribeID: subscribeID,
		Items:       items,
		Total:       len(items),
	}, nil
}

// ---------------- #9：下载历史只读脱敏适配器（SQLite & PG17 双引擎安全） ----------------

var _ pluginhost.DownloadHistoryGateway = (*pluginDownloadContextAdapter)(nil)

func (a *pluginDownloadContextAdapter) ListDownloadHistory(
	ctx context.Context,
	req pluginsdk.ListDownloadHistoryRequest,
) (*pluginsdk.DownloadHistoryPage, error) {
	page := req.Page
	if page < 1 {
		page = 1
	}
	count := req.Count
	if count <= 0 {
		count = 30
	}
	if count > 200 {
		count = 200
	}
	if a.db == nil {
		return &pluginsdk.DownloadHistoryPage{
			Items: []pluginsdk.DownloadHistoryItem{},
			Page:  page,
			Count: count,
		}, nil
	}

	var (
		where []string
		args  []any
	)
	if req.SubscribeID > 0 {
		where = append(where, "subscribe_id = ?")
		args = append(args, req.SubscribeID)
	}
	if h := strings.ToLower(strings.TrimSpace(req.DownloadHash)); h != "" {
		where = append(where, "LOWER(COALESCE(download_hash,'')) = ?")
		args = append(args, h)
	}
	if rawType := strings.TrimSpace(req.Type); rawType != "" {
		norm := domain.NormalizeMediaType(rawType)
		switch norm {
		case domain.MediaTypeMovie:
			where = append(where, "type IN (?, ?)")
			args = append(args, string(domain.MediaTypeMovie), "movie")
		case domain.MediaTypeTV:
			where = append(where, "type IN (?, ?)")
			args = append(args, string(domain.MediaTypeTV), "tv")
		default:
			where = append(where, "type = ?")
			args = append(args, rawType)
		}
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := a.db.QueryRow(ctx, "SELECT COUNT(*) FROM downloadhistory"+whereSQL, args...).Scan(&total); err != nil {
		return nil, err
	}
	offset := (page - 1) * count
	if offset < 0 || offset >= total {
		return &pluginsdk.DownloadHistoryPage{
			Items:   []pluginsdk.DownloadHistoryItem{},
			Total:   total,
			Page:    page,
			Count:   count,
			HasMore: false,
		}, nil
	}

	queryArgs := append(append([]any(nil), args...), count, offset)
	// 注意：PostgreSQL 17 存量库中 downloadhistory.note 可能为 JSON 类型，显式 CAST(note AS TEXT) 后再 COALESCE，
	// 确保 SQLite TEXT 与 PG17 JSON/TEXT 双引擎均无隐式类型转换报错（避免 SQLSTATE 22P02）。
	rows, err := a.db.Query(
		ctx,
		`SELECT id, COALESCE(type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0),
		 COALESCE(media_source,''), COALESCE(media_id,''), COALESCE(doubanid,''), COALESCE(bangumiid,0), COALESCE(anilistid,0), COALESCE(imdbid,''),
		 COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(episode_group,''), COALESCE(downloader,''), COALESCE(download_hash,''),
		 COALESCE(torrent_name,''), COALESCE(torrent_description,''), COALESCE(torrent_site,''),
		 COALESCE(username,''), COALESCE(channel,''), COALESCE(date,''), subscribe_id, COALESCE(version_rule_id,''),
		 COALESCE(CAST(note AS TEXT),'')
		 FROM downloadhistory`+whereSQL+` ORDER BY date DESC, id DESC LIMIT ? OFFSET ?`,
		queryArgs...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]pluginsdk.DownloadHistoryItem, 0, min(count, total-offset))
	for rows.Next() {
		var it pluginsdk.DownloadHistoryItem
		var subID sql.NullInt64
		var rawMediaSource, rawMediaID, rawDoubanID, rawIMDBID string
		var rawBangumiID, rawAniListID int
		var rawNote string
		if err := rows.Scan(
			&it.ID, &it.Type, &it.Title, &it.Year, &it.TMDBID,
			&rawMediaSource, &rawMediaID, &rawDoubanID, &rawBangumiID, &rawAniListID, &rawIMDBID,
			&it.Seasons, &it.Episodes, &it.EpisodeGroup, &it.Downloader, &it.DownloadHash,
			&it.TorrentName, &it.TorrentDescription, &it.TorrentSite,
			&it.Username, &it.Channel, &it.Date, &subID, &it.VersionRuleID,
			&rawNote,
		); err != nil {
			return nil, err
		}
		if subID.Valid {
			v := subID.Int64
			it.SubscribeID = &v
		}
		it.MediaSource, it.MediaID = pluginhost.ResolvePluginMediaIdentity(
			rawMediaSource, rawMediaID, it.TMDBID, rawDoubanID, rawBangumiID, rawAniListID, rawIMDBID,
		)
		it.TorrentName = pluginhost.SanitizeDownloadContextText(it.TorrentName)
		it.TorrentDescription = pluginhost.SanitizeDownloadContextText(it.TorrentDescription)
		it.TorrentSite = pluginhost.SanitizeDownloadContextText(it.TorrentSite)
		it.Note = pluginhost.ParseAndSanitizeDownloadHistoryNote(rawNote)
		it.EpisodeGroup = pluginhost.ResolveDownloadHistoryEpisodeGroup(it.EpisodeGroup, it.Note)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &pluginsdk.DownloadHistoryPage{
		Items:   items,
		Total:   total,
		Page:    page,
		Count:   count,
		HasMore: offset+len(items) < total,
	}, nil
}

// ---------------- #9 & #10：整理历史过滤查询与受控联动删除 ----------------

var (
	_ pluginhost.TransferHistoryFilterGateway = (*pluginTransferHistoryAdapter)(nil)
	_ pluginhost.TransferHistoryDeleter       = (*pluginTransferHistoryAdapter)(nil)
	_ pluginhost.TransferHistoryDeleteGuard   = (*pluginTransferHistoryAdapter)(nil)
)

// GuardsTransferHistoryDelete 声明插件桥整理历史删除已落实安全删除守卫契约
// （delete_src=true 不隐式删种 + 显式 delete_strm 控制，对应 transfer.history_delete_guard.v1）。
func (a *pluginTransferHistoryAdapter) GuardsTransferHistoryDelete() bool { return true }

func parsePositiveStrictInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || strconv.Itoa(n) != s {
		return 0, false
	}
	return n, true
}

func escapeSQLLike(raw string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(raw)
}

// appendTransferHistoryIdentitySupersetClause 构造与 ResolvePluginMediaIdentity 投影语义严格构成超集（零漏召回）的 SQL 候选预筛条件，
// 保持 SQLite 与 PostgreSQL 17 强类型兼容；随后由 Go 侧调用 ResolvePluginMediaIdentity 执行精确投影过滤与分页计数。
func appendTransferHistoryIdentitySupersetClause(where *[]string, args *[]any, wantSource, wantID string) {
	orParts := []string{
		"TRIM(COALESCE(t.media_id, '')) = ?",
		"TRIM(COALESCE(t.media_id, '')) LIKE ? ESCAPE '!'",
	}
	orArgs := []any{
		wantID,
		"%:" + escapeSQLLike(wantID),
	}
	switch wantSource {
	case "tmdb":
		if n, ok := parsePositiveStrictInt(wantID); ok {
			orParts = append(orParts, "t.tmdbid = ?")
			orArgs = append(orArgs, n)
		}
	case "douban":
		orParts = append(orParts, "TRIM(COALESCE(t.doubanid, '')) = ?")
		orArgs = append(orArgs, wantID)
	case "bangumi":
		if n, ok := parsePositiveStrictInt(wantID); ok {
			orParts = append(orParts, "t.bangumiid = ?")
			orArgs = append(orArgs, n)
		}
	case "anilist":
		if n, ok := parsePositiveStrictInt(wantID); ok {
			orParts = append(orParts, "t.anilistid = ?")
			orArgs = append(orArgs, n)
		}
	case "imdb":
		orParts = append(orParts, "TRIM(COALESCE(t.imdbid, '')) = ?")
		orArgs = append(orArgs, wantID)
	}
	*where = append(*where, "("+strings.Join(orParts, " OR ")+")")
	*args = append(*args, orArgs...)
}

func appendTransferHistoryTypeClause(where *[]string, args *[]any, rawType string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(rawType))
	if trimmed == "" {
		return true
	}
	switch trimmed {
	case "movie", "电影", "film", "films":
		*where = append(*where, "LOWER(TRIM(COALESCE(t.type, ''))) IN (?, ?, ?, ?)")
		*args = append(*args, string(domain.MediaTypeMovie), "movie", "film", "films")
		return true
	case "tv", "电视剧", "series", "show", "anime", "动漫":
		*where = append(*where, "LOWER(TRIM(COALESCE(t.type, ''))) IN (?, ?, ?, ?, ?, ?)")
		*args = append(*args, string(domain.MediaTypeTV), "tv", "series", "show", "anime", "动漫")
		return true
	default:
		return false
	}
}

const transferHistorySelectColumnsSQL = `SELECT
		t.id,
		COALESCE(t.src, ''),
		COALESCE(t.src_storage, ''),
		COALESCE(t.dest, ''),
		COALESCE(t.dest_storage, ''),
		t.dest_fileitem,
		COALESCE(t.mode, ''),
		COALESCE(t.type, ''),
		COALESCE(t.title, ''),
		COALESCE(t.year, ''),
		COALESCE(t.tmdbid, 0),
		COALESCE(t.imdbid, ''),
		COALESCE(t.doubanid, ''),
		COALESCE(t.bangumiid, 0),
		COALESCE(t.anilistid, 0),
		COALESCE(t.media_source, ''),
		COALESCE(t.media_id, ''),
		COALESCE(t.seasons, ''),
		COALESCE(t.episodes, ''),
		COALESCE(t.episode_group, ''),
		t.status,
		COALESCE(t.errmsg, ''),
		COALESCE(t.date, ''),
		COALESCE(t.download_hash, '')
	FROM transferhistory t`

func (a *pluginTransferHistoryAdapter) scanTransferHistoryRows(
	ctx context.Context,
	rows *sql.Rows,
	sinceID int64,
	capHint int,
) ([]pluginsdk.TransferHistoryEntry, int64, error) {
	items := make([]pluginsdk.TransferHistoryEntry, 0, max(capHint, 0))
	keys := make([]db.TransferHistoryStrmKey, 0, max(capHint, 0))
	lastID := sinceID
	for rows.Next() {
		var it pluginsdk.TransferHistoryEntry
		var destItemRaw sql.NullString
		var statusBool sql.NullBool
		var rawDoubanID, rawMediaSource, rawMediaID, rawEpisodeGroup string
		var rawBangumiID, rawAniListID int
		if err := rows.Scan(
			&it.ID,
			&it.SrcPath,
			&it.SrcStorage,
			&it.DestPath,
			&it.DestStorage,
			&destItemRaw,
			&it.Mode,
			&it.Type,
			&it.Title,
			&it.Year,
			&it.TMDBID,
			&it.IMDBID,
			&rawDoubanID,
			&rawBangumiID,
			&rawAniListID,
			&rawMediaSource,
			&rawMediaID,
			&it.Season,
			&it.Episode,
			&rawEpisodeGroup,
			&statusBool,
			&it.ErrMsg,
			&it.Date,
			&it.DownloadHash,
		); err != nil {
			_ = rows.Close()
			return nil, sinceID, err
		}
		it.MediaSource, it.MediaID = pluginhost.ResolvePluginMediaIdentity(
			rawMediaSource, rawMediaID, it.TMDBID, rawDoubanID, rawBangumiID, rawAniListID, it.IMDBID,
		)
		it.EpisodeGroup = pluginhost.SanitizePluginEpisodeGroup(rawEpisodeGroup)
		it.Status = statusBool.Valid && statusBool.Bool
		if it.ID > lastID {
			lastID = it.ID
		}
		keys = append(keys, db.TransferHistoryStrmKey{
			ID:           it.ID,
			Status:       it.Status,
			Dest:         it.DestPath,
			DestStorage:  it.DestStorage,
			DestFileItem: destItemRaw.String,
			Src:          it.SrcPath,
		})
		items = append(items, it)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, sinceID, rowsErr
	}
	if len(keys) > 0 {
		matchedStrms, merr := a.db.BatchFindMatchedStrmByTransferHistory(ctx, keys)
		if merr != nil {
			return nil, sinceID, merr
		}
		for i := range items {
			if rec := matchedStrms[items[i].ID]; rec != nil {
				items[i].StrmPath = rec.StrmPath
				items[i].CloudPath = rec.CloudPath
				items[i].CloudUploaded = rec.CloudUploaded
			}
		}
	}
	return items, lastID, nil
}

func (a *pluginTransferHistoryAdapter) ListTransferHistoryFiltered(
	ctx context.Context,
	req pluginsdk.ListTransferHistoryRequest,
) (*pluginsdk.TransferHistoryPage, error) {
	page := req.Page
	if page < 1 {
		page = 1
	}
	count := req.Count
	if count <= 0 {
		count = req.Limit
	}
	if count <= 0 {
		count = 50
	}
	if count > 200 {
		count = 200
	}
	emptyPage := func(total int) *pluginsdk.TransferHistoryPage {
		return &pluginsdk.TransferHistoryPage{
			Items:   []pluginsdk.TransferHistoryEntry{},
			LastID:  req.SinceID,
			Total:   total,
			Page:    page,
			Count:   count,
			HasMore: false,
		}
	}
	if a.db == nil {
		return emptyPage(0), nil
	}

	var (
		hasIdentityFilter bool
		wantSource        string
		wantID            string
	)
	if strings.TrimSpace(req.MediaSource) != "" || strings.TrimSpace(req.MediaID) != "" {
		if strings.TrimSpace(req.MediaSource) == "" || strings.TrimSpace(req.MediaID) == "" {
			return emptyPage(0), nil
		}
		wantSource, wantID = pluginhost.ResolvePluginMediaIdentity(req.MediaSource, req.MediaID, 0, "", 0, 0, "")
		if wantSource == "" || wantID == "" {
			return emptyPage(0), nil
		}
		hasIdentityFilter = true
	}

	var (
		where []string
		args  []any
	)
	if req.SinceID > 0 {
		where = append(where, "t.id > ?")
		args = append(args, req.SinceID)
	}
	if req.SubscribeID > 0 {
		// 兼容 SQLite & PG17：通过 downloadhistory.subscribe_id 与 download_hash 安全关联
		where = append(where, `EXISTS (
			SELECT 1 FROM downloadhistory d
			WHERE d.subscribe_id = ?
			  AND COALESCE(d.download_hash, '') <> ''
			  AND LOWER(COALESCE(d.download_hash, '')) = LOWER(COALESCE(t.download_hash, ''))
		)`)
		args = append(args, req.SubscribeID)
	}
	if h := strings.ToLower(strings.TrimSpace(req.DownloadHash)); h != "" {
		where = append(where, "LOWER(COALESCE(t.download_hash, '')) = ?")
		args = append(args, h)
	}
	if req.Status != nil {
		where = append(where, "t.status = ?")
		args = append(args, *req.Status)
	}
	if title := strings.TrimSpace(req.Title); title != "" {
		where = append(where, "LOWER(COALESCE(t.title, '')) LIKE ?")
		args = append(args, "%"+strings.ToLower(title)+"%")
	}
	if req.TMDBID > 0 {
		tmdbStr := strconv.Itoa(req.TMDBID)
		where = append(where, `(
			t.tmdbid = ?
			OR (LOWER(TRIM(COALESCE(t.media_source, ''))) IN ('tmdb', 'themoviedb') AND (TRIM(COALESCE(t.media_id, '')) = ? OR LOWER(TRIM(COALESCE(t.media_id, ''))) IN (?, ?)))
			OR (TRIM(COALESCE(t.media_source, '')) = '' AND LOWER(TRIM(COALESCE(t.media_id, ''))) IN (?, ?))
		)`)
		args = append(args, req.TMDBID, tmdbStr, "tmdb:"+tmdbStr, "themoviedb:"+tmdbStr, "tmdb:"+tmdbStr, "themoviedb:"+tmdbStr)
	}
	if !appendTransferHistoryTypeClause(&where, &args, req.Type) {
		return emptyPage(0), nil
	}
	if hasIdentityFilter {
		appendTransferHistoryIdentitySupersetClause(&where, &args, wantSource, wantID)
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	offset := (page - 1) * count

	if hasIdentityFilter {
		// 第一阶段：流式扫描轻量身份列，严格按 ResolvePluginMediaIdentity 投影比对，
		// 仅保留当前页最多 count（<=200）个匹配 ID，确保分页 total / has_more 精确且内存 O(count) 有界。
		candidateSQL := `SELECT
			t.id,
			COALESCE(t.tmdbid, 0),
			COALESCE(t.imdbid, ''),
			COALESCE(t.doubanid, ''),
			COALESCE(t.bangumiid, 0),
			COALESCE(t.anilistid, 0),
			COALESCE(t.media_source, ''),
			COALESCE(t.media_id, '')
		FROM transferhistory t` + whereSQL + ` ORDER BY t.id DESC`

		candRows, err := a.db.Query(ctx, candidateSQL, args...)
		if err != nil {
			return nil, err
		}
		matchedIDs := make([]int64, 0, count)
		total := 0
		for candRows.Next() {
			var (
				rowID                           int64
				rowTMDBID, rowBangumi, rowAni   int
				rowIMDB, rowDouban, rowMS, rowM string
			)
			if err := candRows.Scan(&rowID, &rowTMDBID, &rowIMDB, &rowDouban, &rowBangumi, &rowAni, &rowMS, &rowM); err != nil {
				_ = candRows.Close()
				return nil, err
			}
			projSource, projID := pluginhost.ResolvePluginMediaIdentity(
				rowMS, rowM, rowTMDBID, rowDouban, rowBangumi, rowAni, rowIMDB,
			)
			if projSource != wantSource || projID != wantID {
				continue
			}
			if total >= offset && len(matchedIDs) < count {
				matchedIDs = append(matchedIDs, rowID)
			}
			total++
		}
		candErr := candRows.Err()
		_ = candRows.Close()
		if candErr != nil {
			return nil, candErr
		}
		if len(matchedIDs) == 0 {
			return emptyPage(total), nil
		}

		// 第二阶段：按主键 ID 精确拉取当前页完整记录并补齐 STRM 信息。
		placeholders := make([]string, len(matchedIDs))
		idArgs := make([]any, len(matchedIDs))
		for i, id := range matchedIDs {
			placeholders[i] = "?"
			idArgs[i] = id
		}
		pageSQL := transferHistorySelectColumnsSQL +
			" WHERE t.id IN (" + strings.Join(placeholders, ",") + ") ORDER BY t.id DESC"
		rows, err := a.db.Query(ctx, pageSQL, idArgs...)
		if err != nil {
			return nil, err
		}
		items, lastID, err := a.scanTransferHistoryRows(ctx, rows, req.SinceID, len(matchedIDs))
		if err != nil {
			return nil, err
		}
		return &pluginsdk.TransferHistoryPage{
			Items:   items,
			LastID:  lastID,
			Total:   total,
			Page:    page,
			Count:   count,
			HasMore: offset+len(items) < total,
		}, nil
	}

	var total int
	if err := a.db.QueryRow(ctx, "SELECT COUNT(*) FROM transferhistory t"+whereSQL, args...).Scan(&total); err != nil {
		return nil, err
	}
	if offset < 0 || offset >= total {
		return emptyPage(total), nil
	}

	queryArgs := append(append([]any(nil), args...), count, offset)
	querySQL := transferHistorySelectColumnsSQL + whereSQL + ` ORDER BY t.id DESC LIMIT ? OFFSET ?`

	rows, err := a.db.Query(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, err
	}
	items, lastID, err := a.scanTransferHistoryRows(ctx, rows, req.SinceID, min(count, total-offset))
	if err != nil {
		return nil, err
	}
	return &pluginsdk.TransferHistoryPage{
		Items:   items,
		LastID:  lastID,
		Total:   total,
		Page:    page,
		Count:   count,
		HasMore: offset+len(items) < total,
	}, nil
}

func (a *pluginTransferHistoryAdapter) DeleteTransferHistory(
	ctx context.Context,
	_ string,
	req pluginsdk.DeleteTransferHistoryRequest,
) (*pluginsdk.DeleteTransferHistoryResponse, error) {
	a.mu.RLock()
	srv := a.srv
	a.mu.RUnlock()
	if srv != nil {
		return srv.DeleteTransferHistoryForPlugin(ctx, req)
	}
	if a.db == nil {
		return nil, errors.New("整理历史删除服务未初始化")
	}
	// 无绑定 Server 的轻量场景仅允许纯删历史记录，需要删源/目标/STRM 文件时 fail-closed 拒绝
	if req.DeleteSrc || req.DeleteDest || req.DeleteSTRM {
		return nil, errors.New("整理记录联动删文件服务未绑定")
	}
	deleted, err := a.db.DeleteTransferHistoryChecked(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !deleted {
		return nil, pluginhost.ErrTransferNotFound
	}
	return &pluginsdk.DeleteTransferHistoryResponse{
		Success:       true,
		ID:            req.ID,
		RecordDeleted: true,
		Message:       "整理历史已删除",
	}, nil
}

// DeleteTransferHistoryForPlugin 复用宿主整理记录与源/目标/关联 STRM 安全删除守卫，
// 供插件能力桥 /host/v1/transfer/history/delete 受控调用：
// 1) delete_src=true 严禁隐式联动删除下载器种子（删种统一走带 added_on 的 DeleteTorrent）；
// 2) delete_strm 独立控制是否按权威 strm_record 删除关联 .strm 文件与记录（默认 false 仅解绑 transfer_id）。
func (s *Server) DeleteTransferHistoryForPlugin(ctx context.Context, req pluginsdk.DeleteTransferHistoryRequest) (*pluginsdk.DeleteTransferHistoryResponse, error) {
	if s == nil || s.deps.DB == nil {
		return nil, errors.New("整理历史删除服务未初始化")
	}
	outcome, status, err := s.deleteTransferHistoryCore(ctx, req.ID, transferHistoryDeleteOptions{
		DeleteSrc:                req.DeleteSrc,
		DeleteDest:               req.DeleteDest,
		DeleteSTRM:               req.DeleteSTRM,
		AllowLinkedTorrentDelete: false,
		DeleteSTRMExplicit:       true,
	})
	if err != nil {
		if status == http.StatusNotFound {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrTransferNotFound, err.Error())
		}
		return nil, err
	}
	if len(outcome.FileErrs) > 0 {
		return &pluginsdk.DeleteTransferHistoryResponse{
			Success:         false,
			ID:              outcome.ID,
			RecordDeleted:   outcome.RecordDeleted,
			SrcDeleted:      outcome.SrcDeleted,
			DestDeleted:     outcome.DestDeleted,
			StrmDeleted:     outcome.StrmDeleted,
			TorrentsDeleted: outcome.TorrentsDeleted,
			EventEmitted:    outcome.EventEmitted,
			Warnings:        outcome.Warnings,
			Message:         strings.Join(outcome.FileErrs, "；"),
		}, nil
	}
	return &pluginsdk.DeleteTransferHistoryResponse{
		Success:         true,
		ID:              outcome.ID,
		RecordDeleted:   outcome.RecordDeleted,
		SrcDeleted:      outcome.SrcDeleted,
		DestDeleted:     outcome.DestDeleted,
		StrmDeleted:     outcome.StrmDeleted,
		TorrentsDeleted: outcome.TorrentsDeleted,
		EventEmitted:    outcome.EventEmitted,
		Warnings:        outcome.Warnings,
		Message:         "整理历史已删除",
	}, nil
}

// ---------------- #10：受控存储文件/目录删除适配器（local / u115 / u139） ----------------

var _ pluginhost.StorageDeleteGateway = (*pluginStorageAdapter)(nil)

func isCloud139Slug(storage string) bool {
	s := strings.ToLower(strings.TrimSpace(storage))
	return s == "u139" || s == "139" || s == "cloud139"
}

func isCloudGuangyaSlug(storage string) bool {
	return NormalizeCloudStorageSlug(storage) == "guangya"
}

func isCloudGDriveSlug(storage string) bool {
	return NormalizeCloudStorageSlug(storage) == "gdrive"
}

func (a *pluginStorageAdapter) DeleteFile(ctx context.Context, storage, cleanPath string) (*pluginsdk.StorageDeleteResponse, error) {
	s := strings.ToLower(strings.TrimSpace(storage))
	if s == "" || s == "local" {
		info, err := os.Lstat(cleanPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, cleanPath)
			}
			return nil, err
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: 目标不是普通文件", pluginhost.ErrStoragePolicyDenied)
		}
		if err := os.Remove(cleanPath); err != nil {
			return nil, err
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "local",
			Path:    cleanPath,
			Message: "已安全删除本地文件",
		}, nil
	}

	if isCloud115Slug(s) {
		if a.cloud115 == nil {
			return nil, errors.New("115 网盘客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloud115.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if item.IsDir {
			return nil, fmt.Errorf("%w: 目标为 115 目录，请使用目录删除接口", pluginhost.ErrStoragePolicyDenied)
		}
		if err := a.cloud115.Delete(ctx, *item); err != nil {
			return nil, err
		}
		if a.db != nil && item.FileID != "" {
			_ = a.db.DeleteCloudFileCacheIfPathMatches(ctx, "u115", item.FileID, p)
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "u115",
			Path:    p,
			Message: "已安全删除 115 云端文件",
		}, nil
	}

	if isCloud139Slug(s) {
		if a.cloud139 == nil {
			return nil, errors.New("移动云盘客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloud139.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if item.IsDir {
			return nil, fmt.Errorf("%w: 目标为移动云盘目录，请使用目录删除接口", pluginhost.ErrStoragePolicyDenied)
		}
		if err := a.cloud139.Trash(ctx, []string{item.FileID}, false); err != nil {
			return nil, err
		}
		if a.db != nil && item.FileID != "" {
			_ = a.db.DeleteCloudFileCacheIfPathMatches(ctx, "u139", item.FileID, p)
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "u139",
			Path:    p,
			Message: "已安全删除移动云盘文件",
		}, nil
	}

	if isCloudGuangyaSlug(s) {
		if a.cloudGuangya == nil {
			return nil, errors.New("光鸭云盘客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloudGuangya.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if item.IsDir {
			return nil, fmt.Errorf("%w: 目标为光鸭云盘目录，请使用目录删除接口", pluginhost.ErrStoragePolicyDenied)
		}
		if err := a.cloudGuangya.Delete(ctx, []string{item.FileID}); err != nil {
			return nil, err
		}
		if a.db != nil && item.FileID != "" {
			_ = a.db.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", item.FileID, p)
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "guangya",
			Path:    p,
			Message: "已安全删除光鸭云盘文件",
		}, nil
	}

	if isCloudGDriveSlug(s) {
		if a.cloudGDrive == nil {
			return nil, errors.New("Google Drive 客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloudGDrive.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if item.IsDir {
			return nil, fmt.Errorf("%w: 目标为 Google Drive 目录，请使用目录删除接口", pluginhost.ErrStoragePolicyDenied)
		}
		if err := a.cloudGDrive.Trash(ctx, []string{item.FileID}); err != nil {
			return nil, err
		}
		if a.db != nil && item.FileID != "" {
			_ = a.db.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", item.FileID, p)
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "gdrive",
			Path:    p,
			Message: "已安全移入 Google Drive 回收站",
		}, nil
	}

	return nil, fmt.Errorf("不支持的存储类型: %s", storage)
}

func (a *pluginStorageAdapter) DeleteDirectory(ctx context.Context, storage, cleanPath string, recursive bool) (*pluginsdk.StorageDeleteResponse, error) {
	s := strings.ToLower(strings.TrimSpace(storage))
	if s == "" || s == "local" {
		info, err := os.Lstat(cleanPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, cleanPath)
			}
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: 目标不是普通目录", pluginhost.ErrStoragePolicyDenied)
		}
		var rmErr error
		if recursive {
			rmErr = os.RemoveAll(cleanPath)
		} else {
			rmErr = os.Remove(cleanPath)
		}
		if rmErr != nil {
			return nil, rmErr
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "local",
			Path:    cleanPath,
			Message: "已安全删除本地目录",
		}, nil
	}

	if isCloud115Slug(s) {
		if a.cloud115 == nil {
			return nil, errors.New("115 网盘客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloud115.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if !item.IsDir {
			return nil, fmt.Errorf("%w: 目标不是 115 目录", pluginhost.ErrStoragePolicyDenied)
		}
		if !recursive {
			children, lerr := a.cloud115.ListDir(ctx, domain.QoSP2Backfill, item.FileID, p)
			if lerr != nil {
				return nil, lerr
			}
			if len(children) > 0 {
				return nil, fmt.Errorf("%w: 115 目录非空，必须显式设置 recursive=true 与 confirm_token", pluginhost.ErrStoragePolicyDenied)
			}
		}
		if err := a.cloud115.Delete(ctx, *item); err != nil {
			return nil, err
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "u115",
			Path:    p,
			Message: "已安全删除 115 云端目录",
		}, nil
	}

	if isCloud139Slug(s) {
		if a.cloud139 == nil {
			return nil, errors.New("移动云盘客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloud139.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if !item.IsDir {
			return nil, fmt.Errorf("%w: 目标不是移动云盘目录", pluginhost.ErrStoragePolicyDenied)
		}
		if !recursive {
			children, lerr := a.cloud139.ListDir(ctx, item.FileID, p)
			if lerr != nil {
				return nil, lerr
			}
			if len(children) > 0 {
				return nil, fmt.Errorf("%w: 移动云盘目录非空，必须显式设置 recursive=true 与 confirm_token", pluginhost.ErrStoragePolicyDenied)
			}
		}
		if err := a.cloud139.Trash(ctx, []string{item.FileID}, true); err != nil {
			return nil, err
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "u139",
			Path:    p,
			Message: "已安全删除移动云盘目录",
		}, nil
	}

	if isCloudGuangyaSlug(s) {
		if a.cloudGuangya == nil {
			return nil, errors.New("光鸭云盘客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloudGuangya.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if !item.IsDir {
			return nil, fmt.Errorf("%w: 目标不是光鸭云盘目录", pluginhost.ErrStoragePolicyDenied)
		}
		if !recursive {
			children, lerr := a.cloudGuangya.ListDir(ctx, item.FileID, p)
			if lerr != nil {
				return nil, lerr
			}
			if len(children) > 0 {
				return nil, fmt.Errorf("%w: 光鸭云盘目录非空，必须显式设置 recursive=true 与 confirm_token", pluginhost.ErrStoragePolicyDenied)
			}
		}
		if err := a.cloudGuangya.Delete(ctx, []string{item.FileID}); err != nil {
			return nil, err
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "guangya",
			Path:    p,
			Message: "已安全删除光鸭云盘目录",
		}, nil
	}

	if isCloudGDriveSlug(s) {
		if a.cloudGDrive == nil {
			return nil, errors.New("Google Drive 客户端未配置")
		}
		p := path.Clean("/" + strings.TrimSpace(cleanPath))
		item, err := a.cloudGDrive.GetItemStrict(ctx, p)
		if err != nil {
			return nil, err
		}
		if item == nil {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrStorageNotFound, p)
		}
		if !item.IsDir {
			return nil, fmt.Errorf("%w: 目标不是 Google Drive 目录", pluginhost.ErrStoragePolicyDenied)
		}
		if !recursive {
			children, lerr := a.cloudGDrive.ListDir(ctx, item.FileID, p)
			if lerr != nil {
				return nil, lerr
			}
			if len(children) > 0 {
				return nil, fmt.Errorf("%w: Google Drive 目录非空，必须显式设置 recursive=true 与 confirm_token", pluginhost.ErrStoragePolicyDenied)
			}
		}
		if err := a.cloudGDrive.Trash(ctx, []string{item.FileID}); err != nil {
			return nil, err
		}
		return &pluginsdk.StorageDeleteResponse{
			Success: true,
			Deleted: true,
			Storage: "gdrive",
			Path:    p,
			Message: "已安全移入 Google Drive 回收站",
		}, nil
	}

	return nil, fmt.Errorf("不支持的存储类型: %s", storage)
}

// ---------------- #9：最近搜索结果严格脱敏只读适配器 ----------------

type pluginLastSearchAdapter struct {
	mu  sync.RWMutex
	srv *Server
}

var _ pluginhost.LastSearchGateway = (*pluginLastSearchAdapter)(nil)

func (a *pluginLastSearchAdapter) GetLastSearchResults(_ context.Context) (*pluginsdk.LastSearchResultsResponse, error) {
	a.mu.RLock()
	srv := a.srv
	a.mu.RUnlock()
	if srv == nil {
		return &pluginsdk.LastSearchResultsResponse{Items: []pluginsdk.LastSearchResultItem{}, Total: 0}, nil
	}
	rawItems := srv.SnapshotLastSearchForPlugin()
	out := make([]pluginsdk.LastSearchResultItem, 0, len(rawItems))
	for _, it := range rawItems {
		tor := it.Torrent
		// 严格白名单投影：彻底剥离 Enclosure、PageURL、SiteDomain 与一切 passkey/cookie/鉴权下载链
		row := pluginsdk.LastSearchResultItem{
			SiteName:       chain.SanitizeEvidenceText(tor.SiteName),
			Title:          chain.SanitizeEvidenceText(tor.Title),
			Description:    chain.SanitizeEvidenceText(tor.Description),
			Size:           tor.Size,
			Seeders:        tor.Seeders,
			Peers:          tor.Peers,
			Grabs:          tor.Grabs,
			PubDate:        strings.TrimSpace(tor.PubDate),
			DownloadFactor: tor.DownloadVolumeFactor,
			UploadFactor:   tor.UploadVolumeFactor,
			HitAndRun:      tor.HitAndRun,
			Labels:         append([]string(nil), tor.Labels...),
		}
		if it.Media != nil {
			row.MediaType = string(it.Media.Type)
			row.MediaTitle = chain.SanitizeEvidenceText(it.Media.Title)
			row.Year = strings.TrimSpace(it.Media.Year)
			row.TMDBID = it.Media.TMDBID
		}
		if it.Parsed != nil {
			if row.MediaType == "" && it.Parsed.Type != domain.MediaTypeUnknown {
				row.MediaType = string(it.Parsed.Type)
			}
			if row.Year == "" {
				row.Year = strings.TrimSpace(it.Parsed.Year)
			}
			if it.Parsed.BeginSeason != nil {
				s := *it.Parsed.BeginSeason
				row.Season = &s
				endS := s
				if it.Parsed.EndSeason != nil && *it.Parsed.EndSeason >= s {
					endS = *it.Parsed.EndSeason
				}
				for cur := s; cur <= endS && len(row.SeasonList) < 100; cur++ {
					row.SeasonList = append(row.SeasonList, cur)
				}
			}
			if len(it.Parsed.EpisodeList) > 0 {
				eps := append([]int(nil), it.Parsed.EpisodeList...)
				sort.Ints(eps)
				row.Episodes = eps
			} else if it.Parsed.BeginEpisode != nil && *it.Parsed.BeginEpisode > 0 {
				b := *it.Parsed.BeginEpisode
				e := b
				if it.Parsed.EndEpisode != nil && *it.Parsed.EndEpisode >= b {
					e = *it.Parsed.EndEpisode
				}
				for cur := b; cur <= e && len(row.Episodes) < 500; cur++ {
					row.Episodes = append(row.Episodes, cur)
				}
			}
			row.TotalEpisode = it.Parsed.TotalEpisode
			row.IsSeasonPack = len(row.Episodes) == 0 && row.Season != nil
			row.Resolution = strings.TrimSpace(it.Parsed.ResourcePix)
			row.VideoCodec = strings.TrimSpace(it.Parsed.VideoEncode)
			row.Effect = strings.TrimSpace(it.Parsed.ResourceEffect)
			row.ReleaseGroup = strings.TrimSpace(it.Parsed.ResourceTeam)
		}
		out = append(out, row)
	}
	return &pluginsdk.LastSearchResultsResponse{
		Items: out,
		Total: len(out),
	}, nil
}
