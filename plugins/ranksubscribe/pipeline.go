package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// RunPipelineOptions 控制单源管线运行模式。
type RunPipelineOptions struct {
	DryRun bool // 演习试跑：仅执行抓取、识别与四重查重（含媒体库实时核验），绝不创建订阅、不写历史/账本、不发通知
}

// DryRunEntry 记录演习试跑中每条候选的核验结果预览。
type DryRunEntry struct {
	Title         string `json:"title"`
	Year          string `json:"year,omitempty"`
	MediaType     string `json:"media_type"`
	Season        *int   `json:"season,omitempty"`
	RuleName      string `json:"rule_name,omitempty"`
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	LibrarySource string `json:"library_source,omitempty"`
}

// RunSourceResult 描述单个数据源一次完整执行的统计结果。
type RunSourceResult struct {
	Summary         SourceRunSummary `json:"summary"`
	SubscribedItems []string         `json:"subscribed_items,omitempty"`
	DryRun          bool             `json:"dry_run,omitempty"`
	AbortedReason   string           `json:"aborted_reason,omitempty"`
	PreviewItems    []DryRunEntry    `json:"preview_items,omitempty"`
}

type candidateOutcome struct {
	Titles             []string
	Status             string
	SubscribeID        int64
	AbortReason        string // 当媒体库不可用且强制核验开启时触发整轮熔断中止
	PreviewEntries     []DryRunEntry
	HitBudgetLimit     bool
}

// RunSourcePipeline 执行单个数据源的完整「抓取 -> 筛选 -> 识别/季号校验 -> 四重去重 -> 两级规则覆写 -> 订阅 -> 记历史 -> 汇总通知」管线。
func RunSourcePipeline(ctx context.Context, host *pluginsdk.HostClient, store *RankStore, cfg Config, sourceID string, testHTTP *http.Client) (*RunSourceResult, error) {
	return RunSourcePipelineWithOptions(ctx, host, store, cfg, sourceID, testHTTP, RunPipelineOptions{})
}

// RunSourcePipelineWithOptions 支持正式执行与演习试跑（DryRun）两种模式。
func RunSourcePipelineWithOptions(ctx context.Context, host *pluginsdk.HostClient, store *RankStore, cfg Config, sourceID string, testHTTP *http.Client, opts RunPipelineOptions) (*RunSourceResult, error) {
	sc, ok := cfg.Sources[sourceID]
	if !ok {
		return nil, fmt.Errorf("未知数据源: %s", sourceID)
	}
	started := time.Now()
	summary := SourceRunSummary{
		SourceID:  sourceID,
		Running:   true,
		LastRunAt: started.Format("2006-01-02 15:04:05"),
	}
	if !opts.DryRun {
		store.UpdateRunStatus(ctx, summary, false)
	}

	fc := &FetchContext{
		Host:       host,
		Store:      store,
		SourceCfg:  sc,
		HTTPClient: testHTTP,
		SkipSleep:  testHTTP != nil || opts.DryRun,
	}

	// 1. 收集当前来源下全部启用的有效规则条目
	type queuedCandidate struct {
		rule RankRule
		item RankMediaItem
	}
	var queue []queuedCandidate
	var fetchErrors []string
	rateLimited := false

	activeIdx := 0
	for _, rule := range sc.Rules {
		if !rule.Enabled || rule.Limit <= 0 {
			continue
		}
		if sourceID == SourceDouban && activeIdx > 0 {
			if serr := maybeDoubanSleep(ctx, fc); serr != nil {
				return nil, serr
			}
		}
		activeIdx++

		items, err := FetchRuleItems(ctx, fc, sourceID, rule)
		if err != nil {
			if errors.Is(err, ErrSourceRateLimited) {
				rateLimited = true
				fetchErrors = append(fetchErrors, fmt.Sprintf("[%s] %v", rule.Name, err))
				if sc.StopOnRateLimit {
					pluginsdk.LogWarn("检测到数据源触发风控限流，按策略立即中止本轮剩余抓取", map[string]any{
						"source_id": sourceID,
						"rule":      rule.Name,
						"error":     err.Error(),
					})
					break
				}
				continue
			}
			fetchErrors = append(fetchErrors, fmt.Sprintf("[%s] %v", rule.Name, err))
			continue
		}
		for _, it := range items {
			queue = append(queue, queuedCandidate{rule: rule, item: it})
		}
	}

	summary.Total = len(queue)
	summary.RateLimited = rateLimited
	if !opts.DryRun {
		store.UpdateRunStatus(ctx, summary, false)
	}

	var subscribedTitles []string
	var previewEntries []DryRunEntry
	abortedReason := ""
	budgetLimited := false
	maxBudget := cfg.Global.MaxSubscribePerRun
	remainingBudget := -1 // -1 表示不限
	if maxBudget > 0 {
		remainingBudget = maxBudget
	}

	for _, qc := range queue {
		if ctx.Err() != nil {
			break
		}
		summary.Processed++
		if !opts.DryRun && summary.Processed%5 == 0 {
			store.UpdateRunStatus(ctx, summary, false)
		}

		out := processSingleCandidateDetailed(ctx, host, store, cfg, sc, qc.rule, qc.item, false, opts.DryRun, &remainingBudget)
		if opts.DryRun && len(out.PreviewEntries) > 0 {
			previewEntries = append(previewEntries, out.PreviewEntries...)
		}
		if out.HitBudgetLimit {
			budgetLimited = true
		}
		switch out.Status {
		case StatusSubscribed:
			summary.Subscribed += len(out.Titles)
			subscribedTitles = append(subscribedTitles, out.Titles...)
		case StatusFiltered:
			summary.Filtered++
		case StatusLibraryExists, StatusSubscribeExists, StatusBlacklisted:
			summary.Skipped++
		default:
			summary.Failed++
		}
		if out.AbortReason != "" {
			abortedReason = out.AbortReason
			fetchErrors = append(fetchErrors, out.AbortReason)
			pluginsdk.LogWarn("媒体库核验未通过，已熔断中止本轮自动订阅以防误下", map[string]any{
				"source_id": sourceID,
				"reason":    out.AbortReason,
			})
			break
		}
	}

	summary.Running = false
	summary.DurationSeconds = int(time.Since(started).Seconds())
	if len(fetchErrors) > 0 {
		summary.LastError = strings.Join(fetchErrors, "; ")
	}
	if opts.DryRun {
		summary.LastMessage = fmt.Sprintf("核验试跑 %d 项：预计新增 %d、跳过 %d、过滤 %d、未识别/拦截 %d",
			summary.Processed, summary.Subscribed, summary.Skipped, summary.Filtered, summary.Failed)
	} else {
		summary.LastMessage = fmt.Sprintf("处理 %d 项：新增订阅 %d、跳过 %d、过滤 %d、未识别/异常 %d",
			summary.Processed, summary.Subscribed, summary.Skipped, summary.Filtered, summary.Failed)
	}
	if budgetLimited && maxBudget > 0 {
		summary.LastMessage += fmt.Sprintf("（已触发单次新增上限 %d 保护）", maxBudget)
	}
	if abortedReason != "" {
		summary.LastMessage += "（媒体库不可用已熔断中止）"
	} else if rateLimited {
		summary.LastMessage += "（触发限流已提前中止）"
	}

	if !opts.DryRun {
		store.UpdateRunStatus(ctx, summary, true)
		// 按每源独立通知开关发送单条汇总卡片（仅当新增订阅或发生抓取异常时发送，避免空跑噪音）
		if sc.Notify && host != nil && (summary.Subscribed > 0 || len(fetchErrors) > 0) {
			sendSourceSummaryNotification(ctx, host, sourceID, summary, subscribedTitles)
		}
	}

	return &RunSourceResult{
		Summary:         summary,
		SubscribedItems: subscribedTitles,
		DryRun:          opts.DryRun,
		AbortedReason:   abortedReason,
		PreviewItems:    previewEntries,
	}, nil
}

// TestSourceConnectivity 连通性测试：只抓取每个启用规则前 3 条样例，绝不创建订阅、绝不写历史或发通知。
func TestSourceConnectivity(ctx context.Context, host *pluginsdk.HostClient, store *RankStore, sc SourceConfig, sourceID string, testHTTP *http.Client) (map[string]any, error) {
	fc := &FetchContext{
		Host:       host,
		Store:      store,
		SourceCfg:  sc,
		HTTPClient: testHTTP,
		SkipSleep:  true,
	}
	var samples []RankMediaItem
	var ruleErrors []string
	testedRules := 0
	for _, r := range sc.Rules {
		if !r.Enabled || r.Limit <= 0 {
			continue
		}
		testedRules++
		copyRule := r
		if copyRule.Limit > 3 {
			copyRule.Limit = 3
		}
		items, err := FetchRuleItems(ctx, fc, sourceID, copyRule)
		if err != nil {
			ruleErrors = append(ruleErrors, fmt.Sprintf("[%s] %v", r.Name, err))
			continue
		}
		samples = append(samples, items...)
		if len(samples) >= 6 {
			break
		}
	}
	if testedRules == 0 {
		return map[string]any{
			"ok":      false,
			"message": "该来源暂无启用的规则卡片，请先启用至少一条规则再测试",
			"samples": []RankMediaItem{},
		}, nil
	}
	if len(samples) == 0 && len(ruleErrors) > 0 {
		return map[string]any{
			"ok":      false,
			"message": "抓取失败：" + strings.Join(ruleErrors, "；"),
			"samples": []RankMediaItem{},
		}, nil
	}
	if len(samples) == 0 {
		return map[string]any{
			"ok":      true,
			"message": "已连通但当前规则未取到任何条目",
			"samples": []RankMediaItem{},
		}, nil
	}
	firstTitle := samples[0].Title
	msg := fmt.Sprintf("连通正常，取到 %d 条示例（如《%s》）", len(samples), firstTitle)
	if len(ruleErrors) > 0 {
		msg += "；部分规则异常：" + strings.Join(ruleErrors, "；")
	}
	return map[string]any{
		"ok":      true,
		"message": msg,
		"samples": samples,
	}, nil
}

// processSingleCandidate 处理单条榜单候选（支持自动运行与手动补充编辑/重识别）。
func processSingleCandidate(
	ctx context.Context,
	host *pluginsdk.HostClient,
	store *RankStore,
	cfg Config,
	sc SourceConfig,
	rule RankRule,
	item RankMediaItem,
	manualForce bool,
) ([]string, string, int64) {
	unlimited := -1
	out := processSingleCandidateDetailed(ctx, host, store, cfg, sc, rule, item, manualForce, false, &unlimited)
	return out.Titles, out.Status, out.SubscribeID
}

func processSingleCandidateDetailed(
	ctx context.Context,
	host *pluginsdk.HostClient,
	store *RankStore,
	cfg Config,
	sc SourceConfig,
	rule RankRule,
	item RankMediaItem,
	manualForce bool,
	dryRun bool,
	remainingBudget *int,
) candidateOutcome {
	retention := cfg.Global.HistoryRetention
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	out := candidateOutcome{}

	recordHistory := func(rec HistoryRecord) {
		if !dryRun {
			store.PutHistory(ctx, rec, retention)
		}
	}
	addPreview := func(title, year, mediaType string, season *int, status, reason, libSource string) {
		if dryRun {
			out.PreviewEntries = append(out.PreviewEntries, DryRunEntry{
				Title:         title,
				Year:          year,
				MediaType:     mediaType,
				Season:        season,
				RuleName:      rule.Name,
				Status:        status,
				Reason:        reason,
				LibrarySource: libSource,
			})
		}
	}

	// Step 1: 基础规则过滤（自动模式执行；手动补充编辑绕过榜单推荐筛选）
	if !manualForce {
		if reason := checkRuleFilter(rule, item); reason != "" {
			u := BuildMediaUniqueKey(item.MediaType, item.TMDBID, item.DoubanID, item.BangumiID, item.Title, item.Year, item.Season)
			mt := normalizeCNMediaType(item.MediaType)
			recordHistory(HistoryRecord{
				Unique:    u,
				SourceID:  item.SourceID,
				RuleID:    rule.ID,
				RuleName:  rule.Name,
				Title:     item.Title,
				Year:      item.Year,
				MediaType: mt,
				Season:    item.Season,
				TMDBID:    item.TMDBID,
				DoubanID:  item.DoubanID,
				BangumiID: item.BangumiID,
				Poster:    item.Poster,
				Vote:      item.Vote,
				Rank:      item.Rank,
				Status:    StatusFiltered,
				Reason:    reason,
				UpdatedAt: nowStr,
			})
			addPreview(item.Title, item.Year, mt, item.Season, StatusFiltered, reason, "")
			out.Status = StatusFiltered
			return out
		}
	}

	// Step 2: 通过宿主元数据能力桥识别并补齐权威 TMDB / 季信息
	cand, err := resolveMediaCandidate(ctx, host, item)
	if err != nil || cand == nil || (cand.TMDBID == 0 && cand.DoubanID == "" && cand.BangumiID == 0) {
		reason := "未能识别有效媒体身份"
		if err != nil {
			reason = "识别异常: " + err.Error()
		}
		u := BuildMediaUniqueKey(item.MediaType, item.TMDBID, item.DoubanID, item.BangumiID, item.Title, item.Year, item.Season)
		mt := normalizeCNMediaType(item.MediaType)
		recordHistory(HistoryRecord{
			Unique:    u,
			SourceID:  item.SourceID,
			RuleID:    rule.ID,
			RuleName:  rule.Name,
			Title:     item.Title,
			Year:      item.Year,
			MediaType: mt,
			Season:    item.Season,
			TMDBID:    item.TMDBID,
			DoubanID:  item.DoubanID,
			BangumiID: item.BangumiID,
			Poster:    item.Poster,
			Vote:      item.Vote,
			Rank:      item.Rank,
			Status:    StatusUnrecognized,
			Reason:    reason,
			UpdatedAt: nowStr,
		})
		addPreview(item.Title, item.Year, mt, item.Season, StatusUnrecognized, reason, "")
		out.Status = StatusUnrecognized
		return out
	}

	// 识别后二次复核年份/评分/媒体类型过滤（解决榜单本身无年份/评分的情况）
	mediaType := normalizeCNMediaType(firstNonEmpty(cand.Type, item.MediaType))
	finalYear := firstNonEmpty(cand.Year, item.Year)
	finalVote := item.Vote
	if finalVote <= 0 && cand.Vote > 0 {
		finalVote = cand.Vote
	}
	if !manualForce {
		postItem := item
		postItem.MediaType = mediaType
		postItem.Year = finalYear
		postItem.Vote = finalVote
		if reason := checkRuleFilter(rule, postItem); reason != "" {
			u := BuildMediaUniqueKey(mediaType, cand.TMDBID, cand.DoubanID, cand.BangumiID, cand.Title, finalYear, item.Season)
			recordHistory(HistoryRecord{
				Unique:    u,
				SourceID:  item.SourceID,
				RuleID:    rule.ID,
				RuleName:  rule.Name,
				Title:     cand.Title,
				Year:      finalYear,
				MediaType: mediaType,
				Season:    item.Season,
				TMDBID:    cand.TMDBID,
				DoubanID:  cand.DoubanID,
				BangumiID: cand.BangumiID,
				Poster:    firstNonEmpty(cand.Poster, item.Poster),
				Vote:      finalVote,
				Rank:      item.Rank,
				Status:    StatusFiltered,
				Reason:    reason,
				UpdatedAt: nowStr,
			})
			addPreview(cand.Title, finalYear, mediaType, item.Season, StatusFiltered, reason, "")
			out.Status = StatusFiltered
			return out
		}
	}

	// Step 3: 确定目标订阅季列表（严格季号校验 vs DoubanRankPlus「订阅剧集全季度」）
	targetSeasons, unresolvedReason := resolveTargetSeasons(mediaType, item, cand, rule.AllSeasons, manualForce)
	if unresolvedReason != "" {
		u := BuildMediaUniqueKey(mediaType, cand.TMDBID, cand.DoubanID, cand.BangumiID, cand.Title, finalYear, nil)
		recordHistory(HistoryRecord{
			Unique:    u,
			SourceID:  item.SourceID,
			RuleID:    rule.ID,
			RuleName:  rule.Name,
			Title:     cand.Title,
			Year:      finalYear,
			MediaType: mediaType,
			TMDBID:    cand.TMDBID,
			DoubanID:  cand.DoubanID,
			BangumiID: cand.BangumiID,
			Poster:    firstNonEmpty(cand.Poster, item.Poster),
			Vote:      finalVote,
			Rank:      item.Rank,
			Status:    StatusUnrecognized,
			Reason:    unresolvedReason,
			UpdatedAt: nowStr,
		})
		addPreview(cand.Title, finalYear, mediaType, nil, StatusUnrecognized, unresolvedReason, "")
		out.Status = StatusUnrecognized
		return out
	}

	// Step 4: 逐目标季（电影为 nil 单项）执行四重查重 + 防爆订预算 + 两级订阅规则覆写 + 提交订阅
	var createdTitles []string
	var lastStatus string
	var lastSubID int64

	policy, hasPolicy := ResolveEffectivePolicy(sc, rule, mediaType)
	for _, sPtr := range targetSeasons {
		u := BuildMediaUniqueKey(mediaType, cand.TMDBID, cand.DoubanID, cand.BangumiID, cand.Title, finalYear, sPtr)
		displayName := cand.Title
		if mediaType == "电视剧" && sPtr != nil {
			displayName = fmt.Sprintf("%s S%02d", cand.Title, *sPtr)
		}

		// 查重 1：黑名单（手动与自动均强拦截）
		if bl, hit := store.MatchBlacklist(mediaType, cand.TMDBID, cand.DoubanID, cand.BangumiID, cand.Title, finalYear, sPtr); hit {
			reason := "命中黑名单规则: " + bl.Title
			recordHistory(HistoryRecord{
				Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
				Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
				TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
				Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
				Status: StatusBlacklisted, Reason: reason, UpdatedAt: nowStr,
			})
			addPreview(cand.Title, finalYear, mediaType, sPtr, StatusBlacklisted, reason, "")
			lastStatus = StatusBlacklisted
			continue
		}

		// 查重 2：独立成功账本（仅自动模式短路；手动补充编辑放行）
		if !manualForce && store.HasLedger(u) {
			reason := "历史成功账本已记录订阅"
			recordHistory(HistoryRecord{
				Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
				Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
				TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
				Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
				Status: StatusSubscribeExists, Reason: reason, UpdatedAt: nowStr,
			})
			addPreview(cand.Title, finalYear, mediaType, sPtr, StatusSubscribeExists, reason, "")
			lastStatus = StatusSubscribeExists
			continue
		}

		// 查重 3：宿主活动订阅检查
		if host != nil {
			existsReq := pluginsdk.SubscribeExistsRequest{
				Type:     mediaType,
				DoubanID: cand.DoubanID,
				Season:   sPtr,
			}
			if cand.TMDBID > 0 {
				id := cand.TMDBID
				existsReq.TMDBID = &id
			}
			if cand.BangumiID > 0 {
				bid := cand.BangumiID
				existsReq.BangumiID = &bid
			}
			if exists, eerr := host.UserHasSubscribe(ctx, existsReq); eerr == nil && exists {
				reason := "宿主已存在活动订阅"
				recordHistory(HistoryRecord{
					Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
					Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
					TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
					Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
					Status: StatusSubscribeExists, Reason: reason, UpdatedAt: nowStr,
				})
				addPreview(cand.Title, finalYear, mediaType, sPtr, StatusSubscribeExists, reason, "")
				lastStatus = StatusSubscribeExists
				continue
			}
		}

		// 查重 4：强制媒体库入库核验（Fail-Closed，严禁在无媒体库记录时盲拉几十个新订阅）
		allowExistLib := cfg.Global.ExistLibraryOK || (hasPolicy && policy.SkipLibraryCheck)
		libSource := ""
		if !allowExistLib && host != nil {
			totEp := 0
			if mediaType == "电视剧" && sPtr != nil && cand.Seasons != nil {
				totEp = len(cand.Seasons[*sPtr])
			}
			libRes, lerr := host.CheckMediaLibraryExists(ctx, pluginsdk.MediaLibraryExistsRequest{
				Type:         mediaType,
				Title:        cand.Title,
				Year:         finalYear,
				TMDBID:       cand.TMDBID,
				IMDBID:       cand.IMDBID,
				DoubanID:     cand.DoubanID,
				BangumiID:    cand.BangumiID,
				Season:       sPtr,
				TotalEpisode: totEp,
			})
			if lerr != nil || libRes == nil {
				if cfg.Global.RequireLibraryCheck && !manualForce {
					msg := "媒体库核验调用失败，已拦截以防盲目订阅"
					if lerr != nil {
						msg = "媒体库核验失败（已拦截防误订）: " + lerr.Error()
					}
					recordHistory(HistoryRecord{
						Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
						Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
						TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
						Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
						Status: StatusError, Reason: msg, UpdatedAt: nowStr,
					})
					addPreview(cand.Title, finalYear, mediaType, sPtr, StatusError, msg, "unavailable")
					out.Status = StatusError
					out.AbortReason = msg
					return out
				}
			} else {
				libSource = libRes.LibrarySource
				// 核验器明确反馈媒体库不可用（无在线媒体服且本地快照表为空）：Fail-Closed 熔断中止
				if !libRes.Verified && cfg.Global.RequireLibraryCheck && !manualForce {
					msg := strings.TrimSpace(libRes.Reason)
					if msg == "" {
						msg = "未连接可用媒体服务器且本地媒体库快照为空，已拦截以防盲目订阅"
					}
					recordHistory(HistoryRecord{
						Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
						Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
						TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
						Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
						Status: StatusError, Reason: msg, UpdatedAt: nowStr,
					})
					addPreview(cand.Title, finalYear, mediaType, sPtr, StatusError, msg, "unavailable")
					out.Status = StatusError
					out.AbortReason = msg
					return out
				}
				// 判断是否应跳过：
				// 1) 电影只要存在即跳过；
				// 2) 剧集完整存在即跳过；
				// 3) 剧集已有任意入库集且开启 SkipPartialLibrary（默认开）或 TMDB 总集数未知（totEp==0），均跳过防重复订阅！
				shouldSkipLib := false
				libReason := strings.TrimSpace(libRes.Reason)
				if mediaType == "电影" && libRes.Exists {
					shouldSkipLib = true
					if libReason == "" {
						libReason = "电影已在媒体库中"
					}
				} else if libRes.Complete {
					shouldSkipLib = true
					if libReason == "" {
						libReason = "媒体库已完整存在"
					}
				} else if libRes.Exists && (cfg.Global.SkipPartialLibrary || totEp <= 0) {
					shouldSkipLib = true
					if libReason == "" {
						libReason = fmt.Sprintf("媒体库已入库 %d 集（防重复订阅已跳过）", len(libRes.ExistingEpisodes))
					} else {
						libReason += "（防重复订阅已跳过）"
					}
				}
				if shouldSkipLib {
					recordHistory(HistoryRecord{
						Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
						Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
						TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
						Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
						Status: StatusLibraryExists, Reason: libReason, UpdatedAt: nowStr,
					})
					addPreview(cand.Title, finalYear, mediaType, sPtr, StatusLibraryExists, libReason, libSource)
					lastStatus = StatusLibraryExists
					continue
				}
			}
		}

		// 防爆订预算控制：单次运行新增订阅达到上限后，暂停继续下单
		if !manualForce && remainingBudget != nil && *remainingBudget == 0 {
			reason := fmt.Sprintf("已达单次运行新增上限（%d），本轮剩余候选暂停下单以防爆订", cfg.Global.MaxSubscribePerRun)
			recordHistory(HistoryRecord{
				Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
				Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
				TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
				Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
				Status: StatusFiltered, Reason: reason, UpdatedAt: nowStr,
			})
			addPreview(cand.Title, finalYear, mediaType, sPtr, StatusFiltered, reason, libSource)
			out.HitBudgetLimit = true
			lastStatus = StatusFiltered
			continue
		}

		if dryRun {
			if remainingBudget != nil && *remainingBudget > 0 {
				*remainingBudget = *remainingBudget - 1
			}
			previewReason := "通过媒体库与查重核验，将新建订阅"
			if allowExistLib {
				previewReason = "已配置允许媒体库已存在仍订阅，将新建订阅"
			}
			addPreview(cand.Title, finalYear, mediaType, sPtr, StatusSubscribed, previewReason, libSource)
			createdTitles = append(createdTitles, displayName)
			lastStatus = StatusSubscribed
			continue
		}

		// Step 5: 构造 AddSubscribeRequest（应用两级整块订阅策略覆盖）
		addReq := pluginsdk.AddSubscribeRequest{
			Title:         cand.Title,
			Year:          finalYear,
			Type:          mediaType,
			IMDBID:        cand.IMDBID,
			DoubanID:      cand.DoubanID,
			Poster:        firstNonEmpty(cand.Poster, item.Poster),
			Backdrop:      cand.Backdrop,
			Description:   cand.Overview,
			Season:        sPtr,
			Username:      cfg.Global.Username,
			ExistOK:       allowExistLib,
			SkipIntercept: true,
		}
		if cand.TMDBID > 0 {
			id := cand.TMDBID
			addReq.TMDBID = &id
		}
		if cand.BangumiID > 0 {
			bid := cand.BangumiID
			addReq.BangumiID = &bid
		}
		if finalVote > 0 {
			v := finalVote
			addReq.Vote = &v
		}
		if mediaType == "电视剧" && sPtr != nil && cand.Seasons != nil && len(cand.Seasons[*sPtr]) > 0 {
			tot := len(cand.Seasons[*sPtr])
			addReq.TotalEpisode = &tot
		}
		if hasPolicy {
			addReq.Sites = append([]int64(nil), policy.Sites...)
			addReq.FilterGroups = append([]string(nil), policy.FilterGroups...)
			addReq.Downloader = policy.Downloader
			addReq.TargetStorage = policy.TargetStorage
			addReq.SavePath = policy.SavePath
			addReq.Quality = policy.Quality
			addReq.Resolution = policy.Resolution
			addReq.Effect = policy.Effect
			addReq.ReleaseGroup = policy.ReleaseGroup
			addReq.Include = policy.Include
			addReq.Exclude = policy.Exclude
			addReq.CustomWords = policy.CustomWords
			if policy.BestVersion {
				addReq.BestVersion = 1
			}
			addReq.BestVersionFull = policy.BestVersionFull
			addReq.HoldForBestVersion = policy.HoldForBestVersion
			addReq.ReplaceOldOnUpgrade = policy.ReplaceOldOnUpgrade
			addReq.SearchIMDBID = policy.SearchIMDBID
			addReq.SkipLibraryCheck = policy.SkipLibraryCheck
			addReq.UserNote = policy.UserNote
		}
		if strings.TrimSpace(item.OverrideSavePath) != "" && strings.TrimSpace(addReq.SavePath) == "" {
			addReq.SavePath = strings.TrimSpace(item.OverrideSavePath)
		}
		if addReq.UserNote == "" {
			addReq.UserNote = fmt.Sprintf("来源：%s / %s", SourceDisplayName(item.SourceID), rule.Name)
		}

		if host == nil {
			lastStatus = StatusError
			continue
		}
		addResp, aerr := host.AddSubscribe(ctx, addReq)
		if aerr != nil || addResp == nil || !addResp.Success {
			msg := "提交订阅失败"
			if aerr != nil {
				msg = aerr.Error()
			} else if addResp != nil && addResp.Message != "" {
				msg = addResp.Message
			}
			recordHistory(HistoryRecord{
				Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
				Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
				TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
				Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
				Status: StatusError, Reason: msg, UpdatedAt: nowStr,
			})
			lastStatus = StatusError
			continue
		}

		if remainingBudget != nil && *remainingBudget > 0 {
			*remainingBudget = *remainingBudget - 1
		}

		// 成功入账：历史 + 独立成功账本 + 归属来源
		recordHistory(HistoryRecord{
			Unique: u, SourceID: item.SourceID, RuleID: rule.ID, RuleName: rule.Name,
			Title: cand.Title, Year: finalYear, MediaType: mediaType, Season: sPtr,
			TMDBID: cand.TMDBID, DoubanID: cand.DoubanID, BangumiID: cand.BangumiID,
			Poster: firstNonEmpty(cand.Poster, item.Poster), Vote: finalVote, Rank: item.Rank,
			SubscribeID: addResp.SubscribeID, Status: StatusSubscribed, Reason: "自动订阅成功", UpdatedAt: nowStr,
		})
		store.PutLedgerAndOwnership(ctx, LedgerEntry{
			Unique: u, SourceID: item.SourceID, RuleName: rule.Name, Title: cand.Title,
			MediaType: mediaType, Season: sPtr, TMDBID: cand.TMDBID, DoubanID: cand.DoubanID,
			BangumiID: cand.BangumiID, SubscribeID: addResp.SubscribeID, CreatedAt: nowStr,
		}, &OwnershipRecord{
			SubscribeID: addResp.SubscribeID, Unique: u, SourceID: item.SourceID,
			RuleName: rule.Name, Title: cand.Title, MediaType: mediaType, Season: sPtr, CreatedAt: nowStr,
		})
		createdTitles = append(createdTitles, displayName)
		lastSubID = addResp.SubscribeID
		lastStatus = StatusSubscribed
	}

	if len(createdTitles) > 0 {
		out.Titles = createdTitles
		out.Status = StatusSubscribed
		out.SubscribeID = lastSubID
		return out
	}
	out.Status = lastStatus
	out.SubscribeID = lastSubID
	return out
}

func checkRuleFilter(rule RankRule, item RankMediaItem) string {
	wantType := strings.ToLower(strings.TrimSpace(rule.MediaType))
	itemType := normalizeCNMediaType(item.MediaType)
	if wantType == "movie" && itemType != "" && itemType != "电影" {
		return "仅订阅电影，已过滤剧集"
	}
	if wantType == "tv" && itemType != "" && itemType != "电视剧" {
		return "仅订阅电视剧，已过滤电影"
	}
	if rule.MinVote > 0 && item.Vote > 0 && item.Vote < rule.MinVote {
		return fmt.Sprintf("评分 %.1f 低于阈值 %.1f", item.Vote, rule.MinVote)
	}
	if rule.MinYear > 0 {
		if y := parseYearInt(item.Year); y > 0 && y < rule.MinYear {
			return fmt.Sprintf("年份 %d 早于阈值 %d", y, rule.MinYear)
		}
	}
	return ""
}

func resolveMediaCandidate(ctx context.Context, host *pluginsdk.HostClient, item RankMediaItem) (*pluginsdk.MediaCandidate, error) {
	if host == nil {
		return nil, errors.New("宿主能力桥未就绪")
	}
	// 1. 若有外部权威 ID（TMDB / Douban / Bangumi），优先按 ID 精确获取详情
	if item.TMDBID > 0 || item.DoubanID != "" || item.BangumiID > 0 {
		res, err := host.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
			TMDBID:    item.TMDBID,
			DoubanID:  item.DoubanID,
			BangumiID: item.BangumiID,
			Type:      normalizeCNMediaType(item.MediaType),
			Year:      item.Year,
		})
		if err == nil && res != nil && len(res.Items) > 0 {
			c := res.Items[0]
			enrichCandidateWithTMDBSeasons(ctx, host, &c)
			return &c, nil
		}
	}
	// 2. 按片名 + 年份检索宿主聚合元数据
	kw := strings.TrimSpace(item.Title)
	if kw == "" {
		kw = strings.TrimSpace(item.OriginalTitle)
	}
	res, err := host.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
		Keyword: kw,
		Type:    normalizeCNMediaType(item.MediaType),
		Year:    item.Year,
		Limit:   5,
	})
	if err != nil {
		return nil, err
	}
	if res == nil || len(res.Items) == 0 {
		// 退回英文/原名再试一次
		if orig := strings.TrimSpace(item.OriginalTitle); orig != "" && orig != kw {
			res, err = host.SearchMedia(ctx, pluginsdk.MediaSearchRequest{
				Keyword: orig,
				Type:    normalizeCNMediaType(item.MediaType),
				Year:    item.Year,
				Limit:   5,
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if res == nil || len(res.Items) == 0 {
		return nil, nil
	}
	best := pickBestCandidate(res.Items, item)
	enrichCandidateWithTMDBSeasons(ctx, host, &best)
	return &best, nil
}

func pickBestCandidate(items []pluginsdk.MediaCandidate, item RankMediaItem) pluginsdk.MediaCandidate {
	wantType := normalizeCNMediaType(item.MediaType)
	wantYear := parseYearInt(item.Year)
	bestIdx := 0
	bestScore := -1
	for i, c := range items {
		score := 0
		if wantType != "" && normalizeCNMediaType(c.Type) == wantType {
			score += 30
		}
		if strings.EqualFold(strings.TrimSpace(c.Title), strings.TrimSpace(item.Title)) ||
			strings.EqualFold(strings.TrimSpace(c.OriginalTitle), strings.TrimSpace(item.Title)) {
			score += 40
		}
		if wantYear > 0 {
			cy := parseYearInt(c.Year)
			if cy == wantYear {
				score += 30
			} else if cy > 0 && absInt(cy-wantYear) <= 1 {
				score += 15
			}
		}
		if c.TMDBID > 0 {
			score += 10
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	return items[bestIdx]
}

func enrichCandidateWithTMDBSeasons(ctx context.Context, host *pluginsdk.HostClient, cand *pluginsdk.MediaCandidate) {
	if host == nil || cand == nil || cand.TMDBID <= 0 || normalizeCNMediaType(cand.Type) != "电视剧" || len(cand.Seasons) > 0 {
		return
	}
	meta, err := host.GetTMDBMetadata(ctx, "tv", cand.TMDBID, "")
	if err != nil || meta == nil || len(meta.Seasons) == 0 {
		return
	}
	cand.Seasons = make(map[int][]int, len(meta.Seasons))
	for _, s := range meta.Seasons {
		sn, _ := toIntAny(s["season_number"])
		if epsRaw, ok := s["episodes"].([]any); ok {
			var eps []int
			for _, e := range epsRaw {
				if n, ok := toIntAny(e); ok {
					eps = append(eps, n)
				}
			}
			cand.Seasons[sn] = eps
		}
	}
}

// resolveTargetSeasons 执行严格季号防误判与可选全季扩展策略：
// - 电影：返回 [nil]；
// - 剧集明确带季号（含 S00）：返回该季；
// - 剧集未带季号：
//   * 若开启 allSeasons：返回 TMDB 全部正片季（>=1），无季信息回退第 1 季；
//   * 若 TMDB 明确仅有 1 季（单季剧）：安全判定为第 1 季；
//   * 若 TMDB 有多季（>=2 季）且未明确季号：返回未识别原因，绝不静默误订第一季！
func resolveTargetSeasons(mediaType string, item RankMediaItem, cand *pluginsdk.MediaCandidate, allSeasons bool, manualForce bool) ([]*int, string) {
	if mediaType == "电影" {
		return []*int{nil}, ""
	}
	if item.Season != nil && *item.Season >= 0 && (item.ExplicitSeason || manualForce) {
		s := *item.Season
		return []*int{&s}, ""
	}
	var regularSeasons []int
	if cand != nil {
		for sn := range cand.Seasons {
			if sn > 0 {
				regularSeasons = append(regularSeasons, sn)
			}
		}
	}
	sort.Ints(regularSeasons)
	if allSeasons {
		if len(regularSeasons) == 0 {
			s1 := 1
			return []*int{&s1}, ""
		}
		out := make([]*int, 0, len(regularSeasons))
		for _, sn := range regularSeasons {
			v := sn
			out = append(out, &v)
		}
		return out, ""
	}
	if len(regularSeasons) >= 2 {
		return nil, fmt.Sprintf("多季剧集（共 %d 季）未明确目标季号，已拦截防误订第一季；可在历史中补充编辑季号或在规则中开启「订阅剧集全季度」", len(regularSeasons))
	}
	s1 := 1
	if len(regularSeasons) == 1 {
		s1 = regularSeasons[0]
	}
	return []*int{&s1}, ""
}

func sendSourceSummaryNotification(ctx context.Context, host *pluginsdk.HostClient, sourceID string, summary SourceRunSummary, titles []string) {
	var lines []string
	lines = append(lines, fmt.Sprintf("来源：%s", SourceDisplayName(sourceID)))
	lines = append(lines, summary.LastMessage)
	if len(titles) > 0 {
		show := titles
		if len(show) > 10 {
			show = show[:10]
		}
		lines = append(lines, "新增订阅："+strings.Join(show, "、"))
		if len(titles) > 10 {
			lines = append(lines, fmt.Sprintf("...等共 %d 项", len(titles)))
		}
	}
	if summary.LastError != "" {
		lines = append(lines, "异常摘要："+summary.LastError)
	}
	_, _ = host.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
		MType: "订阅",
		Title: fmt.Sprintf("榜单自动订阅汇总 · %s", SourceDisplayName(sourceID)),
		Text:  strings.Join(lines, "\n"),
	})
}

func normalizeCNMediaType(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "movie", "movies", "电影":
		return "电影"
	case "tv", "show", "anime", "电视剧":
		return "电视剧"
	default:
		return ""
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func toIntAny(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}
