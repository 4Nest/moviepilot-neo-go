package chain

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// ErrLibraryQueryFailed 表示在显式要求严格校验（RaiseOnQueryFailure=true）时，
// 媒体库查询发生网络故障/超时/错误，绝不可静默伪装成缺集。
var ErrLibraryQueryFailed = errors.New("媒体库查询失败")

const (
	maxCandidateEvidencePerSub = 80
	maxCandidateEvidenceSubs   = 500
	candidateEvidenceTTL       = 24 * time.Hour
)

// SubscribeMissingQuery 描述主程序只读订阅缺集口径查询入参。
type SubscribeMissingQuery struct {
	SubscribeID                 int64
	Type                        domain.MediaType
	Title                       string
	Year                        string
	TMDBID                      int
	IMDBID                      string
	DoubanID                    string
	BangumiID                   int
	Season                      *int
	TotalEpisode                *int
	StartEpisode                *int
	CompletedEpisodes           []int
	BestVersion                 *bool
	BestVersionFull             *bool
	HoldForBestVersion          *bool
	BestVersionAcceptDownloaded bool
	ManualTotalEpisode          *bool
	TotalsAreEpisodeNumbers     bool
	RaiseOnQueryFailure         bool
}

// SubscribeMissingResult 返回主程序统一计算的订阅缺集、已入库/已下载集、洗版达标与媒体库查询健康状态。
type SubscribeMissingResult struct {
	SubscribeID                  int64
	Type                         domain.MediaType
	Season                       int
	EffectiveTotalEpisode        int
	StartEpisode                 int
	ManualTotalEpisode           bool
	ExpectedEpisodes             []int
	LibraryEpisodes              []int
	DownloadedEpisodes           []int
	ExistingEpisodes             []int
	MissingEpisodes              []int
	LackEpisode                  int
	MovieExists                  bool
	Complete                     bool
	BestVersion                  bool
	BestVersionSatisfied         bool
	BestVersionSatisfiedEpisodes []int
	BestVersionPendingEpisodes   []int
	QueryFailed                  bool
	QueryError                   string
	LibrarySource                string
}

// SubscribeCandidateEvidence 描述与指定订阅相关的严格脱敏站点候选证据摘要。
// 结构体本身不包含 Enclosure / PageURL / SiteDomain / Cookie / Passkey / Token 等敏感字段。
type SubscribeCandidateEvidence struct {
	Title           string
	Description     string
	SiteName        string
	Episodes        []int
	BeginSeason     *int
	EndSeason       *int
	SeasonList      []int
	TotalEpisode    int
	IsSeasonPack    bool
	IsCompletedHint bool
	MatchSource     string
	ResourceSource  string
	Size            int64
	Seeders         int
	PubDate         string
	Outcome         string
	Reason          string
	VersionID       string
	ContentVariant  string
	RecordedAt      time.Time
}

var (
	reCompletedTitleHint = regexp.MustCompile(`(?i)(全\s*\d+\s*[集话話]|全集|完结|完結|complete(?:\s+series|\s+season)?|full\s+season|fin(?:al)?\b)`)
	reMarkedTotalEpCN    = regexp.MustCompile(`全\s*(\d{1,4})\s*[集话話]`)
	reEvidenceSecretKV   = regexp.MustCompile(`(?i)\b(passkey|authkey|rsskey|api_?key|access_?token|token|sign|signature|secret|cookie|password|pwd|credential)\s*([=:])\s*([^\s&;,"'<>()\[\]{}]+)`)
	reEvidencePrivateURL = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	reEvidencePrivateIP  = regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[0-1])\.\d{1,3}\.\d{1,3}|127\.\d{1,3}\.\d{1,3}\.\d{1,3})\b`)
)

// SanitizeEvidenceText 脱敏候选证据中的文本字段，剔除凭据键值对、原始 URL 与内网 IP 地址。
func SanitizeEvidenceText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reEvidencePrivateURL.ReplaceAllString(s, "[redacted-url]")
	s = reEvidenceSecretKV.ReplaceAllString(s, "$1$2******")
	s = reEvidencePrivateIP.ReplaceAllString(s, "[redacted-ip]")
	return s
}

func cloneSubscribeRecordShallow(src *SubscribeRecord) *SubscribeRecord {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.CompletedEpisodes) > 0 {
		cp.CompletedEpisodes = append([]int(nil), src.CompletedEpisodes...)
	}
	if len(src.BestVersionSatisfiedEpisodes) > 0 {
		cp.BestVersionSatisfiedEpisodes = append([]int(nil), src.BestVersionSatisfiedEpisodes...)
	}
	if len(src.MissingEpisodes) > 0 {
		cp.MissingEpisodes = make(map[string][]int, len(src.MissingEpisodes))
		for k, v := range src.MissingEpisodes {
			cp.MissingEpisodes[k] = append([]int(nil), v...)
		}
	}
	if len(src.Sites) > 0 {
		cp.Sites = append([]int64(nil), src.Sites...)
	}
	if len(src.FilterGroups) > 0 {
		cp.FilterGroups = append([]string(nil), src.FilterGroups...)
	}
	if len(src.EpisodePriority) > 0 {
		cp.EpisodePriority = make(map[string]int, len(src.EpisodePriority))
		for k, v := range src.EpisodePriority {
			cp.EpisodePriority[k] = v
		}
	}
	if len(src.VersionProgress) > 0 {
		cp.VersionProgress = make(map[string]VersionProgress, len(src.VersionProgress))
		for k, vp := range src.VersionProgress {
			vpCopy := vp
			if len(vp.CompletedEpisodes) > 0 {
				vpCopy.CompletedEpisodes = append([]int(nil), vp.CompletedEpisodes...)
			}
			if len(vp.EpisodePriority) > 0 {
				vpCopy.EpisodePriority = make(map[string]int, len(vp.EpisodePriority))
				for ek, ev := range vp.EpisodePriority {
					vpCopy.EpisodePriority[ek] = ev
				}
			}
			cp.VersionProgress[k] = vpCopy
		}
	}
	if len(src.Note) > 0 {
		cp.Note = make(map[string]any, len(src.Note))
		for k, v := range src.Note {
			cp.Note[k] = v
		}
	}
	return &cp
}

func extractDownloadedEpisodesFromSub(sub *SubscribeRecord) []int {
	if sub == nil {
		return nil
	}
	seen := make(map[int]struct{})
	add := func(ep int) {
		if sub.Type == domain.MediaTypeMovie {
			if ep >= 0 {
				seen[0] = struct{}{}
			}
			return
		}
		if ep <= 0 || ep > MaxBackfillEpisodeNumber {
			return
		}
		seen[ep] = struct{}{}
	}
	for _, ep := range sub.CompletedEpisodes {
		add(ep)
	}
	if sub.Note != nil {
		for _, k := range []string{"completed_episodes", "downloaded_episodes"} {
			if raw, ok := sub.Note[k]; ok {
				for _, ep := range parseEpisodeListFromAny(raw) {
					add(ep)
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for ep := range seen {
		out = append(out, ep)
	}
	sort.Ints(out)
	return out
}

// ResolveSubscribeMissing 按主程序统一口径计算指定订阅或显式媒体/季的缺集与洗版达标状态（纯只读，绝不写库）。
// 严格区分「媒体库查询失败」与「未找到/缺集」；当 RaiseOnQueryFailure=true 且媒体库查询失败时返回 ErrLibraryQueryFailed。
func (c *SubscribeChain) ResolveSubscribeMissing(
	ctx context.Context,
	query SubscribeMissingQuery,
	extraTransferFetcher SubscribeTransferPresenceFetcher,
) (*SubscribeMissingResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var evalSub *SubscribeRecord
	if query.SubscribeID > 0 {
		if c == nil || c.deps.Repo == nil {
			return nil, ErrSubscribeNotFound
		}
		loaded, err := c.getSubscribeLite(ctx, query.SubscribeID)
		if err != nil {
			return nil, err
		}
		if loaded == nil {
			return nil, ErrSubscribeNotFound
		}
		evalSub = cloneSubscribeRecordShallow(loaded)
	} else {
		mtype := domain.NormalizeMediaType(string(query.Type))
		if mtype == domain.MediaTypeUnknown {
			if query.Season != nil || (query.TotalEpisode != nil && *query.TotalEpisode > 0) {
				mtype = domain.MediaTypeTV
			} else {
				mtype = domain.MediaTypeMovie
			}
		}
		if query.TMDBID <= 0 && strings.TrimSpace(query.IMDBID) == "" && strings.TrimSpace(query.DoubanID) == "" && query.BangumiID <= 0 && strings.TrimSpace(query.Title) == "" {
			return nil, fmt.Errorf("%w: 必须提供 subscribe_id 或有效媒体标识（tmdb_id / imdb_id / douban_id / title）", ErrInvalidSubscribeParam)
		}
		evalSub = &SubscribeRecord{
			Name:      strings.TrimSpace(query.Title),
			Year:      strings.TrimSpace(query.Year),
			Type:      mtype,
			TMDBID:    query.TMDBID,
			IMDBID:    strings.TrimSpace(query.IMDBID),
			DoubanID:  strings.TrimSpace(query.DoubanID),
			BangumiID: query.BangumiID,
			State:     SubscribeStateRunning,
		}
		if mtype == domain.MediaTypeTV {
			evalSub.Season = 1
		}
	}

	// 应用显式查询覆盖参数（仅影响本次只读计算副本，不回写存储）
	if query.Type != "" {
		if nt := domain.NormalizeMediaType(string(query.Type)); nt != domain.MediaTypeUnknown {
			evalSub.Type = nt
		}
	}
	if strings.TrimSpace(query.Title) != "" && evalSub.Name == "" {
		evalSub.Name = strings.TrimSpace(query.Title)
	}
	if strings.TrimSpace(query.Year) != "" && evalSub.Year == "" {
		evalSub.Year = strings.TrimSpace(query.Year)
	}
	if query.TMDBID > 0 && evalSub.TMDBID <= 0 {
		evalSub.TMDBID = query.TMDBID
	}
	if strings.TrimSpace(query.IMDBID) != "" && evalSub.IMDBID == "" {
		evalSub.IMDBID = strings.TrimSpace(query.IMDBID)
	}
	if strings.TrimSpace(query.DoubanID) != "" && evalSub.DoubanID == "" {
		evalSub.DoubanID = strings.TrimSpace(query.DoubanID)
	}
	if query.BangumiID > 0 && evalSub.BangumiID <= 0 {
		evalSub.BangumiID = query.BangumiID
	}
	if query.Season != nil {
		evalSub.Season = *query.Season
		if evalSub.Type == domain.MediaTypeTV && *query.Season == 0 {
			if evalSub.Note == nil {
				evalSub.Note = map[string]any{}
			}
			evalSub.Note["explicit_season_zero"] = true
		}
	}
	if query.TotalEpisode != nil {
		if *query.TotalEpisode < 0 {
			return nil, fmt.Errorf("%w: total_episode 不能为负数", ErrInvalidSubscribeParam)
		}
		evalSub.TotalEpisode = *query.TotalEpisode
	}
	if query.StartEpisode != nil {
		if *query.StartEpisode < 0 {
			return nil, fmt.Errorf("%w: start_episode 不能为负数", ErrInvalidSubscribeParam)
		}
		evalSub.StartEpisode = *query.StartEpisode
	}
	if query.ManualTotalEpisode != nil {
		evalSub.ManualTotalEpisode = *query.ManualTotalEpisode
		if evalSub.Note == nil {
			evalSub.Note = map[string]any{}
		}
		if *query.ManualTotalEpisode {
			evalSub.Note["manual_total_episode"] = true
		} else {
			delete(evalSub.Note, "manual_total_episode")
		}
	}
	if query.BestVersion != nil {
		evalSub.BestVersion = *query.BestVersion
	}
	if query.BestVersionFull != nil {
		evalSub.BestVersionFull = *query.BestVersionFull
	}
	if query.HoldForBestVersion != nil {
		evalSub.HoldForBestVersion = *query.HoldForBestVersion
	}
	if len(query.CompletedEpisodes) > 0 {
		merged := append([]int(nil), evalSub.CompletedEpisodes...)
		merged = append(merged, query.CompletedEpisodes...)
		evalSub.CompletedEpisodes = normalizeEpisodeList(merged)
	}

	manualTotal := isManualTotalEpisode(evalSub)

	// 1. 解析电视剧有效总集数与季号
	season := 0
	startEp := 0
	effectiveTotal := 0
	var expectedEps []int
	if evalSub.Type == domain.MediaTypeTV {
		season = evalSub.Season
		if season < 0 || (season == 0 && !isExplicitSpecialSeason(evalSub)) {
			season = 1
			evalSub.Season = 1
		}
		if !manualTotal && evalSub.TotalEpisode <= 0 && c != nil {
			if resolved := c.ResolveSeasonEpisodeCount(ctx, evalSub); resolved > 0 && resolved <= 2000 {
				evalSub.TotalEpisode = resolved
			}
		}
		startEp = evalSub.StartEpisode
		if startEp <= 0 {
			startEp = 1
		}
		if evalSub.TotalEpisode > 0 {
			maxEp := evalSub.TotalEpisode
			if startEp > 1 && !query.TotalsAreEpisodeNumbers && evalSub.TotalEpisode < startEp {
				// 兼容「从 start_episode 起追 total_episode 集」口径
				maxEp = startEp + evalSub.TotalEpisode - 1
			}
			if maxEp >= startEp {
				effectiveTotal = maxEp
				expectedEps = make([]int, 0, maxEp-startEp+1)
				for ep := startEp; ep <= maxEp; ep++ {
					expectedEps = append(expectedEps, ep)
				}
			}
		} else {
			expectedEps = expectedEpisodeRange(evalSub)
			if len(expectedEps) > 0 {
				effectiveTotal = expectedEps[len(expectedEps)-1]
			}
		}
	}

	// 2. 实时媒体库查询（严格区分查询失败与未找到/缺集）
	var (
		presence      LibraryPresence
		queryFailed   bool
		queryErrMsg   string
		librarySource = "unavailable"
	)
	if evalSub.SkipLibraryCheck {
		librarySource = "skipped"
	} else if c != nil && c.deps.LibraryChecker != nil {
		lctx, cancel := context.WithTimeout(WithFreshLibraryCheck(ctx), 12*time.Second)
		p, lerr := c.deps.LibraryChecker.CheckLibraryPresence(lctx, evalSub)
		cancel()
		if lerr != nil {
			queryFailed = true
			queryErrMsg = SanitizeEvidenceText(lerr.Error())
			librarySource = "failed"
		} else {
			presence = p
			if p.QueryFailed {
				queryFailed = true
				queryErrMsg = SanitizeEvidenceText(p.QueryError)
				if queryErrMsg == "" && len(p.FailedServers) > 0 {
					queryErrMsg = "媒体服务器查询失败: " + strings.Join(p.FailedServers, ", ")
				}
				if queryErrMsg == "" {
					queryErrMsg = "媒体库查询失败"
				}
				librarySource = "failed"
			} else if p.LibrarySource != "" {
				librarySource = p.LibrarySource
			} else if p.LiveQueried {
				librarySource = "mediaserver_live"
			} else {
				librarySource = "mediaserver_cache"
			}
		}
	}

	if queryFailed && query.RaiseOnQueryFailure {
		return nil, fmt.Errorf("%w: %s", ErrLibraryQueryFailed, queryErrMsg)
	}

	if !evalSub.SkipLibraryCheck && !queryFailed && extraTransferFetcher != nil {
		if extra, ok := extraTransferFetcher(ctx, evalSub, presence); ok {
			presence = mergeLibraryPresence(presence, extra)
			if librarySource == "unavailable" {
				librarySource = "transfer_history"
			}
		}
	}

	// 3. 合并已入库与已下载集，并复用 PR #411 EvaluateBestVersionStatus 判定洗版达标
	downloadedEps := extractDownloadedEpisodesFromSub(evalSub)
	bestEnabled := isAnyBestVersionEnabled(evalSub)

	res := &SubscribeMissingResult{
		SubscribeID:           evalSub.ID,
		Type:                  evalSub.Type,
		Season:                season,
		EffectiveTotalEpisode: effectiveTotal,
		StartEpisode:          startEp,
		ManualTotalEpisode:    manualTotal,
		ExpectedEpisodes:      expectedEps,
		DownloadedEpisodes:    downloadedEps,
		BestVersion:           bestEnabled,
		QueryFailed:           queryFailed,
		QueryError:            queryErrMsg,
		LibrarySource:         librarySource,
	}

	if evalSub.Type == domain.MediaTypeMovie {
		movieInLib := presence.MovieExists
		movieDownloaded := len(downloadedEps) > 0
		movieExists := movieInLib || movieDownloaded
		if movieExists && len(evalSub.CompletedEpisodes) == 0 {
			evalSub.CompletedEpisodes = []int{0}
		}
		var bestSat bool
		if c != nil {
			bestSat, _ = c.EvaluateBestVersionStatus(ctx, evalSub)
		} else {
			bestSat, _ = EvaluateBestVersionStatusFallback(evalSub)
		}
		res.MovieExists = movieExists
		res.BestVersionSatisfied = bestSat
		if movieInLib {
			res.LibraryEpisodes = []int{0}
		}
		if movieExists {
			res.ExistingEpisodes = []int{0}
		}
		if queryFailed {
			res.Complete = false
			if !movieExists {
				res.LackEpisode = 1
			}
			return res, nil
		}
		if !movieExists {
			res.LackEpisode = 1
			res.Complete = false
			return res, nil
		}
		if bestEnabled && !query.BestVersionAcceptDownloaded && !bestSat {
			res.BestVersionPendingEpisodes = []int{0}
			res.LackEpisode = 1
			res.Complete = false
			return res, nil
		}
		res.LackEpisode = 0
		res.Complete = true
		return res, nil
	}

	// 电视剧口径
	libEps := normalizePositiveEpisodes(presence.SeasonEpisodes[season], 0)
	res.LibraryEpisodes = libEps

	existingSet := make(map[int]struct{}, len(libEps)+len(downloadedEps))
	for _, ep := range libEps {
		existingSet[ep] = struct{}{}
	}
	for _, ep := range downloadedEps {
		if ep > 0 {
			existingSet[ep] = struct{}{}
		}
	}
	existingEps := make([]int, 0, len(existingSet))
	for ep := range existingSet {
		existingEps = append(existingEps, ep)
	}
	sort.Ints(existingEps)
	res.ExistingEpisodes = existingEps

	// 同步副本 CompletedEpisodes 以便 EvaluateBestVersionStatus 基于完整进度评估
	if len(existingEps) > 0 {
		evalSub.CompletedEpisodes = append([]int(nil), existingEps...)
	}
	var (
		bestSat    bool
		bestSatEps []int
	)
	if c != nil {
		bestSat, bestSatEps = c.EvaluateBestVersionStatus(ctx, evalSub)
	} else {
		bestSat, bestSatEps = EvaluateBestVersionStatusFallback(evalSub)
	}
	res.BestVersionSatisfied = bestSat
	res.BestVersionSatisfiedEpisodes = bestSatEps

	satSet := make(map[int]struct{}, len(bestSatEps))
	for _, ep := range bestSatEps {
		if ep > 0 {
			satSet[ep] = struct{}{}
		}
	}

	var (
		missingEps []int
		pendingEps []int
	)
	for _, ep := range expectedEps {
		_, covered := existingSet[ep]
		if !covered {
			missingEps = append(missingEps, ep)
			continue
		}
		if bestEnabled {
			if _, okSat := satSet[ep]; !okSat {
				pendingEps = append(pendingEps, ep)
				if !query.BestVersionAcceptDownloaded {
					missingEps = append(missingEps, ep)
				}
			}
		}
	}
	sort.Ints(missingEps)
	sort.Ints(pendingEps)

	res.BestVersionPendingEpisodes = pendingEps
	res.MissingEpisodes = missingEps
	res.LackEpisode = len(missingEps)
	if queryFailed {
		res.Complete = false
	} else if len(expectedEps) > 0 && len(missingEps) == 0 {
		if !bestEnabled || query.BestVersionAcceptDownloaded || bestSat || len(pendingEps) == 0 {
			res.Complete = true
		}
	}
	return res, nil
}

// ---------------- #11：站点候选证据只读缓存与聚合 ----------------

func detectCompletedHint(title, desc string) bool {
	if reCompletedTitleHint.MatchString(title) {
		return true
	}
	if desc != "" && reCompletedTitleHint.MatchString(desc) {
		return true
	}
	return false
}

func extractMarkedTotalEpisode(title, desc string, parsed *domain.ParsedMedia) int {
	if parsed != nil && parsed.TotalEpisode > 0 {
		return parsed.TotalEpisode
	}
	for _, text := range []string{title, desc} {
		if m := reMarkedTotalEpCN.FindStringSubmatch(text); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= MaxBackfillEpisodeNumber {
				return n
			}
		}
	}
	return 0
}

func extractSeasonRangeFromParsed(parsed *domain.ParsedMedia) (beginSeason, endSeason *int, seasonList []int) {
	if parsed == nil {
		return nil, nil, nil
	}
	if parsed.BeginSeason != nil {
		b := *parsed.BeginSeason
		beginSeason = &b
		if parsed.EndSeason != nil && *parsed.EndSeason >= b {
			e := *parsed.EndSeason
			endSeason = &e
			for s := b; s <= e && len(seasonList) < 100; s++ {
				seasonList = append(seasonList, s)
			}
		} else {
			e := b
			endSeason = &e
			seasonList = []int{b}
		}
	}
	if len(parsed.RemappedSeasonEpisodes) > 0 {
		sSet := make(map[int]struct{}, len(seasonList)+len(parsed.RemappedSeasonEpisodes))
		for _, s := range seasonList {
			sSet[s] = struct{}{}
		}
		for s := range parsed.RemappedSeasonEpisodes {
			sSet[s] = struct{}{}
		}
		seasonList = seasonList[:0]
		for s := range sSet {
			seasonList = append(seasonList, s)
		}
		sort.Ints(seasonList)
		if len(seasonList) > 0 {
			b := seasonList[0]
			e := seasonList[len(seasonList)-1]
			beginSeason = &b
			endSeason = &e
		}
	}
	return beginSeason, endSeason, seasonList
}

func extractEpisodesFromParsed(parsed *domain.ParsedMedia) []int {
	if parsed == nil {
		return nil
	}
	if len(parsed.EpisodeList) > 0 {
		return normalizePositiveEpisodes(parsed.EpisodeList, MaxBackfillEpisodeNumber)
	}
	if parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 {
		start := *parsed.BeginEpisode
		end := start
		if parsed.EndEpisode != nil && *parsed.EndEpisode >= start {
			end = *parsed.EndEpisode
		}
		if end-start > MaxBackfillEpisodeNumber {
			end = start + MaxBackfillEpisodeNumber
		}
		out := make([]int, 0, end-start+1)
		for ep := start; ep <= end; ep++ {
			out = append(out, ep)
		}
		return out
	}
	return nil
}

func inferMatchSource(trigger string, tor domain.TorrentInfo) string {
	t := strings.ToLower(strings.TrimSpace(trigger))
	switch t {
	case "rss":
		if tor.TMDBID <= 0 && strings.TrimSpace(tor.IMDBID) == "" {
			return "rss_title_fallback"
		}
		return "rss"
	case "spider":
		return "spider"
	case "manual", "force", "schedule", "immediate", "new_sub":
		if tor.TMDBID <= 0 && strings.TrimSpace(tor.IMDBID) == "" {
			return "title_fallback"
		}
		return "search"
	default:
		if t != "" {
			return t
		}
		return "decision_cache"
	}
}

func (c *SubscribeChain) clearCandidateEvidenceForSubscribe(subID int64) {
	if c == nil || subID <= 0 {
		return
	}
	c.evidenceMu.Lock()
	delete(c.candidateEvidenceBySub, subID)
	c.evidenceMu.Unlock()
}

// RecordSubscribeCandidateEvidence 记录一条严格脱敏后的订阅候选证据（供内部或单测直接写入）。
func (c *SubscribeChain) RecordSubscribeCandidateEvidence(subID int64, item SubscribeCandidateEvidence) {
	if c == nil || subID <= 0 {
		return
	}
	clean := sanitizeSubscribeCandidateEvidence(item)
	if clean.Title == "" {
		return
	}
	if clean.RecordedAt.IsZero() {
		clean.RecordedAt = c.deps.NowFunc()
	}

	c.evidenceMu.Lock()
	defer c.evidenceMu.Unlock()
	if c.candidateEvidenceBySub == nil {
		c.candidateEvidenceBySub = make(map[int64][]SubscribeCandidateEvidence)
	}
	if _, exists := c.candidateEvidenceBySub[subID]; !exists && len(c.candidateEvidenceBySub) >= maxCandidateEvidenceSubs {
		// 淘汰最老的订阅槽位
		var oldestID int64
		var oldestAt time.Time
		for sid, list := range c.candidateEvidenceBySub {
			var t time.Time
			if len(list) > 0 {
				t = list[len(list)-1].RecordedAt
			}
			if oldestID == 0 || t.Before(oldestAt) {
				oldestID = sid
				oldestAt = t
			}
		}
		if oldestID != 0 {
			delete(c.candidateEvidenceBySub, oldestID)
		}
	}
	list := c.candidateEvidenceBySub[subID]
	list = append(list, clean)
	if len(list) > maxCandidateEvidencePerSub {
		list = append([]SubscribeCandidateEvidence(nil), list[len(list)-maxCandidateEvidencePerSub:]...)
	}
	c.candidateEvidenceBySub[subID] = list
}

type candidateEvidenceInput struct {
	torrent domain.TorrentInfo
	parsed  *domain.ParsedMedia
}

func (c *SubscribeChain) recordCandidateEvidenceFromRound(subID int64, trigger string, preCands []candidateEvidenceInput, round *DecisionRoundSummary) {
	if c == nil || subID <= 0 || len(preCands) == 0 {
		return
	}
	now := c.deps.NowFunc()

	// 按 (SiteName, Title) 索引本轮决策结果，便于给每个候选补上 outcome/reason/episodes/season_pack
	type decMeta struct {
		outcome        string
		reason         string
		versionID      string
		contentVariant string
		episodes       []int
		isSeasonPack   bool
	}
	decByKey := make(map[string]decMeta)
	if round != nil {
		for _, rc := range round.Candidates {
			k := strings.ToLower(strings.TrimSpace(rc.SiteName)) + "|" + strings.ToLower(strings.TrimSpace(rc.Title))
			decByKey[k] = decMeta{
				outcome:        rc.Outcome,
				reason:         rc.Reason,
				versionID:      rc.VersionID,
				contentVariant: rc.ContentVariant,
				episodes:       rc.Episodes,
				isSeasonPack:   rc.IsSeasonPack,
			}
		}
	}

	for _, pc := range preCands {
		tor := pc.torrent
		cleanTitle := strings.TrimSpace(tor.Title)
		if cleanTitle == "" {
			continue
		}
		cleanDesc := indexer.CleanTorrentDescriptionForDisplay(tor.Description, cleanTitle, "")
		beginS, endS, sList := extractSeasonRangeFromParsed(pc.parsed)
		eps := extractEpisodesFromParsed(pc.parsed)
		k := strings.ToLower(strings.TrimSpace(tor.SiteName)) + "|" + strings.ToLower(cleanTitle)
		dm := decByKey[k]
		if len(eps) == 0 && len(dm.episodes) > 0 {
			eps = normalizePositiveEpisodes(dm.episodes, MaxBackfillEpisodeNumber)
		}
		isPack := dm.isSeasonPack || (len(eps) == 0 && beginS != nil && detectCompletedHint(cleanTitle, cleanDesc))
		contentVariant := dm.contentVariant
		if contentVariant == "" && pc.parsed != nil {
			contentVariant = string(pc.parsed.ContentVariant)
		}
		c.RecordSubscribeCandidateEvidence(subID, SubscribeCandidateEvidence{
			Title:           cleanTitle,
			Description:     cleanDesc,
			SiteName:        strings.TrimSpace(tor.SiteName),
			Episodes:        eps,
			BeginSeason:     beginS,
			EndSeason:       endS,
			SeasonList:      sList,
			TotalEpisode:    extractMarkedTotalEpisode(cleanTitle, cleanDesc, pc.parsed),
			IsSeasonPack:    isPack,
			IsCompletedHint: detectCompletedHint(cleanTitle, cleanDesc),
			MatchSource:     inferMatchSource(trigger, tor),
			ResourceSource:  strings.ToLower(strings.TrimSpace(trigger)),
			Size:            tor.Size,
			Seeders:         tor.Seeders,
			PubDate:         indexer.NormalizeRSSPubDate(tor.PubDate),
			Outcome:         dm.outcome,
			Reason:          dm.reason,
			VersionID:       dm.versionID,
			ContentVariant:  contentVariant,
			RecordedAt:      now,
		})
	}
}

func sanitizeSubscribeCandidateEvidence(in SubscribeCandidateEvidence) SubscribeCandidateEvidence {
	out := SubscribeCandidateEvidence{
		Title:           SanitizeEvidenceText(in.Title),
		Description:     SanitizeEvidenceText(in.Description),
		SiteName:        SanitizeEvidenceText(in.SiteName),
		TotalEpisode:    in.TotalEpisode,
		IsSeasonPack:    in.IsSeasonPack,
		IsCompletedHint: in.IsCompletedHint,
		MatchSource:     strings.TrimSpace(in.MatchSource),
		ResourceSource:  strings.TrimSpace(in.ResourceSource),
		Size:            in.Size,
		Seeders:         in.Seeders,
		PubDate:         strings.TrimSpace(in.PubDate),
		Outcome:         strings.TrimSpace(in.Outcome),
		Reason:          SanitizeEvidenceText(in.Reason),
		VersionID:       strings.TrimSpace(in.VersionID),
		ContentVariant:  strings.TrimSpace(in.ContentVariant),
		RecordedAt:      in.RecordedAt,
	}
	if len(in.Episodes) > 0 {
		out.Episodes = normalizePositiveEpisodes(in.Episodes, MaxBackfillEpisodeNumber)
	}
	if in.BeginSeason != nil {
		v := *in.BeginSeason
		out.BeginSeason = &v
	}
	if in.EndSeason != nil {
		v := *in.EndSeason
		out.EndSeason = &v
	}
	if len(in.SeasonList) > 0 {
		out.SeasonList = append([]int(nil), in.SeasonList...)
		sort.Ints(out.SeasonList)
	}
	return out
}

func candidateEvidenceFingerprint(ev SubscribeCandidateEvidence) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(strings.TrimSpace(ev.SiteName)))
	b.WriteByte('|')
	b.WriteString(strings.ToLower(strings.TrimSpace(ev.Title)))
	b.WriteByte('|')
	for i, ep := range ev.Episodes {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(ep))
	}
	return b.String()
}

// ListSubscribeCandidateEvidence 聚合内存 RSS/搜索候选证据缓存与持久化决策历史，
// 返回严格脱敏的只读站点候选证据列表（零内部 Context、cookie、passkey、enclosure 或内网地址）。
func (c *SubscribeChain) ListSubscribeCandidateEvidence(ctx context.Context, subID int64) ([]SubscribeCandidateEvidence, error) {
	if subID <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", ErrInvalidSubscribeParam)
	}
	if c == nil || c.deps.Repo == nil {
		return nil, ErrSubscribeNotFound
	}
	sub, err := c.deps.Repo.GetSubscribe(ctx, subID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, ErrSubscribeNotFound
	}

	now := c.deps.NowFunc()
	cutoff := now.Add(-candidateEvidenceTTL)
	seen := make(map[string]struct{})
	out := make([]SubscribeCandidateEvidence, 0, 32)

	// 1. 优先读取内存中最新鲜的 RSS / 搜索候选证据（包含最完整的解析季范围与发布时间）
	c.evidenceMu.RLock()
	cached := append([]SubscribeCandidateEvidence(nil), c.candidateEvidenceBySub[subID]...)
	c.evidenceMu.RUnlock()
	for i := len(cached) - 1; i >= 0; i-- {
		ev := cached[i]
		if !ev.RecordedAt.IsZero() && ev.RecordedAt.Before(cutoff) {
			continue
		}
		clean := sanitizeSubscribeCandidateEvidence(ev)
		if clean.Title == "" {
			continue
		}
		fp := candidateEvidenceFingerprint(clean)
		if _, dup := seen[fp]; dup {
			continue
		}
		seen[fp] = struct{}{}
		out = append(out, clean)
	}

	// 2. 融合持久化 DecisionSummary 中的历史候选（服务重启或缓存过期时的可靠兜底）
	if sub.DecisionSummary != nil {
		for rIdx := len(sub.DecisionSummary.Rounds) - 1; rIdx >= 0; rIdx-- {
			round := sub.DecisionSummary.Rounds[rIdx]
			resSource := strings.ToLower(strings.TrimSpace(round.Trigger))
			if resSource == "" {
				resSource = "decision_cache"
			}
			for _, cand := range round.Candidates {
				title := strings.TrimSpace(cand.Title)
				if title == "" {
					continue
				}
				var parsed *domain.ParsedMedia
				if c.deps.Recognizer != nil {
					parsed, _ = c.deps.Recognizer.Parse(ctx, title, cand.Description, nil, false)
				}
				beginS, endS, sList := extractSeasonRangeFromParsed(parsed)
				eps := normalizePositiveEpisodes(cand.Episodes, MaxBackfillEpisodeNumber)
				if len(eps) == 0 {
					eps = extractEpisodesFromParsed(parsed)
				}
				pubStr := ""
				if !round.Timestamp.IsZero() {
					pubStr = round.Timestamp.UTC().Format(time.RFC3339)
				}
				ev := sanitizeSubscribeCandidateEvidence(SubscribeCandidateEvidence{
					Title:           title,
					Description:     cand.Description,
					SiteName:        cand.SiteName,
					Episodes:        eps,
					BeginSeason:     beginS,
					EndSeason:       endS,
					SeasonList:      sList,
					TotalEpisode:    extractMarkedTotalEpisode(title, cand.Description, parsed),
					IsSeasonPack:    cand.IsSeasonPack,
					IsCompletedHint: detectCompletedHint(title, cand.Description),
					MatchSource:     "decision_cache",
					ResourceSource:  resSource,
					Size:            cand.Size,
					Seeders:         cand.Seeders,
					PubDate:         pubStr,
					Outcome:         cand.Outcome,
					Reason:          cand.Reason,
					VersionID:       cand.VersionID,
					ContentVariant:  cand.ContentVariant,
					RecordedAt:      round.Timestamp,
				})
				if ev.Title == "" {
					continue
				}
				fp := candidateEvidenceFingerprint(ev)
				if _, dup := seen[fp]; dup {
					continue
				}
				seen[fp] = struct{}{}
				out = append(out, ev)
				if len(out) >= maxCandidateEvidencePerSub {
					break
				}
			}
			if len(out) >= maxCandidateEvidencePerSub {
				break
			}
		}
	}

	return out, nil
}
