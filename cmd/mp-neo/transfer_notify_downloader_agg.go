package main

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

const (
	defaultDownloaderPendingCacheTTL         = 3 * time.Second
	defaultDownloaderPendingQueryTimeout     = 2500 * time.Millisecond
	defaultDownloaderPendingMaxConcurrency   = 8
	defaultDownloaderPendingStalledGraceSec  = int64(2 * 60) // 新加种子 2 分钟内短暂 stalledDL 给予起跑宽限
	defaultDownloaderPendingRecentAddMaxSec  = int64(6 * 3600)
	defaultDownloaderPendingRecentDoneMaxSec = int64(20 * 60)

	defaultDownloadAddedNotifyDebounce = 2500 * time.Millisecond
	defaultDownloadAddedNotifyMaxWait  = 30 * time.Second
)

// downloaderPendingEntry 表示下载器中一个处于活跃下载或近期已完成待整理的受管种子归属快照。
type downloaderPendingEntry struct {
	Hash        string
	InfoHashV1  string
	InfoHashV2  string
	Name        string
	TMDBID      int
	Title       string
	NormTitle   string
	Season      int
	IsTV        bool
	IsCompleted bool
}

// downloaderInstanceSnapshot 保存单个下载器实例最近一次成功拉取的受管种子快照。
// 仅在实例查询成功（含成功返回空列表）时更新 fetchedAt，失败或超时绝不覆写为已确认空快照。
type downloaderInstanceSnapshot struct {
	entries   []downloaderPendingEntry
	fetchedAt time.Time
}

type downloaderInstanceFetchResult struct {
	name    string
	entries []downloaderPendingEntry
	err     error
}

// downloaderPendingGroupChecker 通过短 TTL 按实例快照感知下载器中是否仍有同作品同季的活跃下载或刚完成待整理种子，
// 防止订阅/搜索一口气推送多颗单集种子错峰下载完成时逐集刷屏发通知，同时严格过滤死种/暂停/错误/老种子防卡死。
type downloaderPendingGroupChecker struct {
	dlMgr          *downloader.MultiManager
	db             *db.DB
	recognizer     domain.MediaRecognizer
	cacheTTL       time.Duration
	queryTimeout   time.Duration
	maxConcurrency int
	nowFn          func() time.Time

	mu              sync.Mutex
	snapshots       map[string]downloaderInstanceSnapshot
	failCounts      map[string]int
	failUntil       map[string]time.Time
	inFlight        chan struct{}
	inFlightTargets map[string]struct{}
}

const (
	downloaderPendingFailBackoffThreshold = 4
	downloaderPendingFailBackoffStep1     = 5 * time.Second
	downloaderPendingFailBackoffStep2     = 15 * time.Second
	downloaderPendingFailBackoffMax       = 30 * time.Second
)

func newDownloaderPendingGroupChecker(
	dlMgr *downloader.MultiManager,
	database *db.DB,
	recognizer domain.MediaRecognizer,
) *downloaderPendingGroupChecker {
	if dlMgr == nil {
		return nil
	}
	return &downloaderPendingGroupChecker{
		dlMgr:          dlMgr,
		db:             database,
		recognizer:     recognizer,
		cacheTTL:       defaultDownloaderPendingCacheTTL,
		queryTimeout:   defaultDownloaderPendingQueryTimeout,
		maxConcurrency: defaultDownloaderPendingMaxConcurrency,
		nowFn:          time.Now,
		snapshots:      make(map[string]downloaderInstanceSnapshot),
		failCounts:     make(map[string]int),
		failUntil:      make(map[string]time.Time),
	}
}

func (c *downloaderPendingGroupChecker) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

// HasPending 判断下载器中是否存在与 (tmdbID, title, season) 同作品同季的活跃下载或待整理种子
// （自动排除 completedHashes 中本批次刚刚完成整理的种子，避免因标签写入或缓存延迟导致“自己等自己”）。
func (c *downloaderPendingGroupChecker) HasPending(
	tmdbID int,
	title string,
	season int,
	completedHashes map[string]struct{},
) bool {
	if c == nil || c.dlMgr == nil {
		return false
	}
	return c.hasPending(context.Background(), tmdbID, title, season, completedHashes)
}

func (c *downloaderPendingGroupChecker) hasPending(
	ctx context.Context,
	tmdbID int,
	title string,
	season int,
	completedHashes map[string]struct{},
) bool {
	ttl := c.cacheTTL
	if ttl <= 0 {
		ttl = defaultDownloaderPendingCacheTTL
	}
	tried := make(map[string]struct{})

	for {
		names := c.dlMgr.ListNames()
		if len(names) == 0 {
			return false
		}

		c.mu.Lock()
		now := c.now()
		var freshEntries []downloaderPendingEntry
		var staleNames []string
		for _, name := range names {
			if snap, ok := c.snapshots[name]; ok && !snap.fetchedAt.IsZero() {
				if age := now.Sub(snap.fetchedAt); age >= 0 && age < ttl {
					if len(snap.entries) > 0 {
						freshEntries = append(freshEntries, snap.entries...)
					}
					continue
				}
			}
			// 连续失败达到退避阈值且仍在冷却期内：跳过故障实例，避免多条入库通知 1:1 轰炸不可达下载器
			if until, ok := c.failUntil[name]; ok && now.Before(until) {
				continue
			}
			staleNames = append(staleNames, name)
		}

		// 若未过期的健康实例快照已命中同组活跃任务，直接短路返回，
		// 避免因个别慢/失败实例触发重复同步等待或覆盖健康结果。
		if len(freshEntries) > 0 && matchDownloaderPendingGroup(freshEntries, tmdbID, title, season, completedHashes) {
			c.mu.Unlock()
			return true
		}

		var targets []string
		for _, name := range staleNames {
			if _, done := tried[name]; !done {
				targets = append(targets, name)
			}
		}
		if len(targets) == 0 {
			c.mu.Unlock()
			return false
		}

		if c.inFlight != nil {
			waitCh := c.inFlight
			covered := make([]string, 0, len(c.inFlightTargets))
			for name := range c.inFlightTargets {
				covered = append(covered, name)
			}
			c.mu.Unlock()
			select {
			case <-waitCh:
				for _, name := range covered {
					tried[name] = struct{}{}
				}
				continue
			case <-ctx.Done():
				return false
			}
		}

		doneCh := make(chan struct{})
		targetSet := make(map[string]struct{}, len(targets))
		for _, name := range targets {
			targetSet[name] = struct{}{}
			tried[name] = struct{}{}
		}
		c.inFlight = doneCh
		c.inFlightTargets = targetSet
		c.mu.Unlock()

		results := c.fetchInstancesSafe(ctx, targets, doneCh)

		latestNames := c.dlMgr.ListNames()
		latestSet := make(map[string]struct{}, len(latestNames))
		for _, name := range latestNames {
			latestSet[name] = struct{}{}
		}

		c.mu.Lock()
		if c.snapshots == nil {
			c.snapshots = make(map[string]downloaderInstanceSnapshot, len(latestNames))
		}
		for existing := range c.snapshots {
			if _, ok := latestSet[existing]; !ok {
				delete(c.snapshots, existing)
			}
		}
		for existing := range c.failCounts {
			if _, ok := latestSet[existing]; !ok {
				delete(c.failCounts, existing)
				delete(c.failUntil, existing)
			}
		}
		if c.failCounts == nil {
			c.failCounts = make(map[string]int)
		}
		if c.failUntil == nil {
			c.failUntil = make(map[string]time.Time)
		}
		doneAt := c.now()
		for _, res := range results {
			if res.err != nil {
				// 查询失败或超时不覆写该实例快照，也不刷新 fetchedAt；
				// 偶发 1-2 次失败允许立即探测恢复，连续失败 >= 3 次进入 5s -> 15s -> 30s 阶梯退避防风暴。
				if _, ok := latestSet[res.name]; ok {
					c.failCounts[res.name]++
					if cnt := c.failCounts[res.name]; cnt >= downloaderPendingFailBackoffThreshold {
						backoff := downloaderPendingFailBackoffStep1
						switch {
						case cnt >= downloaderPendingFailBackoffThreshold+2:
							backoff = downloaderPendingFailBackoffMax
						case cnt == downloaderPendingFailBackoffThreshold+1:
							backoff = downloaderPendingFailBackoffStep2
						}
						c.failUntil[res.name] = doneAt.Add(backoff)
					}
				}
				continue
			}
			if _, ok := latestSet[res.name]; !ok {
				continue
			}
			delete(c.failCounts, res.name)
			delete(c.failUntil, res.name)
			c.snapshots[res.name] = downloaderInstanceSnapshot{
				entries:   res.entries,
				fetchedAt: doneAt,
			}
		}

		var validEntries []downloaderPendingEntry
		for _, name := range latestNames {
			if snap, ok := c.snapshots[name]; ok && !snap.fetchedAt.IsZero() {
				if age := doneAt.Sub(snap.fetchedAt); age >= 0 && age < ttl && len(snap.entries) > 0 {
					validEntries = append(validEntries, snap.entries...)
				}
			}
		}
		if c.inFlight == doneCh {
			c.inFlight = nil
			c.inFlightTargets = nil
			close(doneCh)
		}
		c.mu.Unlock()

		return matchDownloaderPendingGroup(validEntries, tmdbID, title, season, completedHashes)
	}
}

func (c *downloaderPendingGroupChecker) fetchInstancesSafe(
	ctx context.Context,
	names []string,
	doneCh chan struct{},
) []downloaderInstanceFetchResult {
	defer func() {
		if r := recover(); r != nil {
			c.mu.Lock()
			if c.inFlight == doneCh {
				c.inFlight = nil
				c.inFlightTargets = nil
				close(doneCh)
			}
			c.mu.Unlock()
			panic(r)
		}
	}()
	return c.fetchInstances(ctx, names)
}

func (c *downloaderPendingGroupChecker) fetchInstances(ctx context.Context, names []string) []downloaderInstanceFetchResult {
	if c.dlMgr == nil || len(names) == 0 {
		return nil
	}

	timeout := c.queryTimeout
	if timeout <= 0 {
		timeout = defaultDownloaderPendingQueryTimeout
	}
	maxConc := c.maxConcurrency
	if maxConc <= 0 {
		maxConc = defaultDownloaderPendingMaxConcurrency
	}
	if maxConc > len(names) {
		maxConc = len(names)
	}

	listCtx, listCancel := context.WithTimeout(ctx, timeout)
	defer listCancel()

	reqTags := c.dlMgr.RequiredTags()

	type rawInstanceResult struct {
		name  string
		items []downloader.TorrentItem
		err   error
	}
	rawResults := make([]rawInstanceResult, len(names))
	sem := make(chan struct{}, maxConc)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(idx int, instName string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-listCtx.Done():
				rawResults[idx] = rawInstanceResult{name: instName, err: listCtx.Err()}
				return
			}
			defer func() { <-sem }()

			items, err := c.dlMgr.ListTorrents(listCtx, instName, downloader.ListFilter{
				Tags:                reqTags,
				ExcludeTransferTags: true,
			})
			rawResults[idx] = rawInstanceResult{
				name:  instName,
				items: items,
				err:   err,
			}
		}(i, name)
	}
	wg.Wait()

	nowUnix := c.now().Unix()
	candidatesByIdx := make([][]downloader.TorrentItem, len(rawResults))
	hashes := make([]string, 0, 32)
	hashSeen := make(map[string]struct{}, 32)
	addHash := func(h string) {
		lh := strings.ToLower(strings.TrimSpace(h))
		if lh == "" {
			return
		}
		if _, ok := hashSeen[lh]; ok {
			return
		}
		hashSeen[lh] = struct{}{}
		hashes = append(hashes, lh)
	}

	totalCandidates := 0
	for i, raw := range rawResults {
		if raw.err != nil {
			continue
		}
		for _, it := range raw.items {
			if !isCandidatePendingTorrent(it, nowUnix) {
				continue
			}
			candidatesByIdx[i] = append(candidatesByIdx[i], it)
			totalCandidates++
			addHash(it.Hash)
			addHash(it.InfoHashV1)
			addHash(it.InfoHashV2)
		}
	}

	var histMap map[string]db.DownloadHistoryRow
	var enrichCtx context.Context
	if totalCandidates > 0 && ((c.db != nil && len(hashes) > 0) || c.recognizer != nil) {
		// 使用独立于下载器网络查询的上下文做本地 DB/识别富集，
		// 防止慢下载器耗尽 listCtx 后连带取消健康实例的元数据富集。
		var enrichCancel context.CancelFunc
		enrichCtx, enrichCancel = context.WithTimeout(ctx, timeout)
		defer enrichCancel()
		if c.db != nil && len(hashes) > 0 {
			if m, err := c.db.GetDownloadHistoryByHashes(enrichCtx, hashes); err == nil {
				histMap = m
			}
		}
	}

	results := make([]downloaderInstanceFetchResult, len(rawResults))
	for i, raw := range rawResults {
		if raw.err != nil {
			results[i] = downloaderInstanceFetchResult{
				name: raw.name,
				err:  raw.err,
			}
			continue
		}
		cands := candidatesByIdx[i]
		if len(cands) == 0 {
			results[i] = downloaderInstanceFetchResult{
				name: raw.name,
			}
			continue
		}
		entries := make([]downloaderPendingEntry, 0, len(cands))
		for _, it := range cands {
			entries = append(entries, c.buildPendingEntry(enrichCtx, it, histMap))
		}
		results[i] = downloaderInstanceFetchResult{
			name:    raw.name,
			entries: entries,
		}
	}
	return results
}

func (c *downloaderPendingGroupChecker) buildPendingEntry(
	ctx context.Context,
	it downloader.TorrentItem,
	histMap map[string]db.DownloadHistoryRow,
) downloaderPendingEntry {
	entry := downloaderPendingEntry{
		Hash:        strings.ToLower(strings.TrimSpace(it.Hash)),
		InfoHashV1:  strings.ToLower(strings.TrimSpace(it.InfoHashV1)),
		InfoHashV2:  strings.ToLower(strings.TrimSpace(it.InfoHashV2)),
		Name:        strings.TrimSpace(it.Name),
		IsCompleted: it.IsCompleted || it.Progress >= 100,
	}
	var row *db.DownloadHistoryRow
	if len(histMap) > 0 {
		for _, h := range []string{entry.Hash, entry.InfoHashV1, entry.InfoHashV2} {
			if h == "" {
				continue
			}
			if r, ok := histMap[h]; ok {
				rc := r
				row = &rc
				break
			}
		}
	}
	if row != nil {
		entry.TMDBID = row.TMDBID
		entry.Title = strings.TrimSpace(row.Title)
		entry.Season = parseSeasonNumberText(row.Seasons)
		rowType := strings.ToLower(strings.TrimSpace(row.Type))
		entry.IsTV = entry.Season > 0 || strings.Contains(rowType, "电视") || strings.Contains(rowType, "剧") || rowType == "tv" || strings.TrimSpace(row.Episodes) != ""
	} else if c.recognizer != nil && entry.Name != "" {
		if parsed, err := c.recognizer.Parse(ctx, entry.Name, "", nil, false); err == nil && parsed != nil {
			entry.Title = strings.TrimSpace(firstNonEmptyPendingTitle(parsed.CNName, parsed.ENName, parsed.Title))
			if parsed.BeginSeason != nil && *parsed.BeginSeason > 0 {
				entry.Season = *parsed.BeginSeason
			}
			entry.IsTV = parsed.Type == domain.MediaTypeTV || entry.Season > 0 || parsed.BeginEpisode != nil
		}
	}
	if entry.Title == "" {
		entry.Title = entry.Name
	}
	entry.NormTitle = normalizeNotifyMatchTitle(entry.Title)
	return entry
}

// isCandidatePendingTorrent 判断种子是否属于「活跃下载中」或「近期刚完成待整理」，严格过滤死种/暂停/错误/已整理老种。
func isCandidatePendingTorrent(it downloader.TorrentItem, nowUnix int64) bool {
	if downloader.HasTransferredTag(it.Tags) {
		return false
	}
	if strings.TrimSpace(it.ErrorString) != "" {
		return false
	}
	rawLower := strings.ToLower(strings.TrimSpace(it.RawState))
	switch rawLower {
	case "error", "missingfiles", "unknown":
		return false
	}

	// 1. 已完成但尚未贴「已整理」标签：仅纳入近期完成或近期入队的待整理种子，避免历史遗留老种拖死通知
	if it.IsCompleted || it.Progress >= 100 {
		if it.CompletionOn > 0 {
			return nowUnix-it.CompletionOn <= defaultDownloaderPendingRecentDoneMaxSec
		}
		if it.AddedOn > 0 {
			return nowUnix-it.AddedOn <= defaultDownloaderPendingRecentAddMaxSec
		}
		return true
	}

	// 2. 未完成种子：暂停态直接忽略
	if it.IsPaused || strings.EqualFold(strings.TrimSpace(it.State), "paused") {
		return false
	}

	// 真正正在传输数据且未停滞 -> 活跃下载
	if it.DownloadSpeed > 0 && !it.IsStalled {
		return true
	}

	// 停滞（stalledDL）且 0 速度：仅在刚添加 <= 2 分钟起跑宽限期内视为活跃，超时即判死种忽略
	if it.IsStalled || strings.EqualFold(strings.TrimSpace(it.State), "stalled") || rawLower == "stalleddl" {
		return it.AddedOn > 0 && nowUnix-it.AddedOn <= defaultDownloaderPendingStalledGraceSec
	}

	// 排队下载 / 校验 / 元数据拉取 / 磁盘分配（多集种子并发受下载器槽位限制时常见）：限定为近期添加的种子
	switch rawLower {
	case "queueddl", "queued", "checkingdl", "checking", "checkingresumedata", "metadl", "forcedmetadl", "allocating", "downloading", "forceddl", "":
		if it.AddedOn > 0 && nowUnix-it.AddedOn > defaultDownloaderPendingRecentAddMaxSec {
			return false
		}
		return true
	default:
		return false
	}
}

func matchDownloaderPendingGroup(
	entries []downloaderPendingEntry,
	tmdbID int,
	title string,
	season int,
	completedHashes map[string]struct{},
) bool {
	normTitle := normalizeNotifyMatchTitle(title)
	for _, e := range entries {
		// 跳过本批次已经完成入库的同 hash 种子（防止标签写入延迟或 3s 快照缓存导致自己等自己）
		if e.IsCompleted && entryMatchesAnyHash(e, completedHashes) {
			continue
		}

		// 1. TMDBID 精确匹配
		if tmdbID > 0 && e.TMDBID > 0 {
			if e.TMDBID != tmdbID {
				continue
			}
			if season > 0 && e.Season > 0 && e.Season != season {
				continue
			}
			return true
		}

		// 2. 规范化标题匹配（兼容无 TMDBID 或手动直接拖进下载器、未写入 downloadhistory 的种子）
		if normTitle == "" || e.NormTitle == "" {
			continue
		}
		if e.NormTitle != normTitle {
			continue
		}
		if season > 0 && e.Season > 0 && e.Season != season {
			continue
		}
		return true
	}
	return false
}

func entryMatchesAnyHash(e downloaderPendingEntry, set map[string]struct{}) bool {
	if len(set) == 0 {
		return false
	}
	for _, h := range []string{e.Hash, e.InfoHashV1, e.InfoHashV2} {
		if h == "" {
			continue
		}
		if _, ok := set[h]; ok {
			return true
		}
	}
	return false
}

var seasonNumberRe = regexp.MustCompile(`(?i)(?:S|Season\s*|第\s*)0*(\d{1,3})`)

func parseSeasonNumberText(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	if m := seasonNumberRe.FindStringSubmatch(s); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func firstNonEmptyPendingTitle(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func normalizeNotifyMatchTitle(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ==================== 开始下载通知短窗聚合（根治订阅一次推多集逐集刷屏） ====================

// aggregatedDownloadAddedBatch 表示同一作品同季、同用户在短窗口内连续推送的「开始下载」通知批次。
type aggregatedDownloadAddedBatch struct {
	Key            string
	FirstAt        time.Time
	Count          int
	FirstMap       map[string]any
	Season         int
	EpisodeSet     map[int]struct{}
	TotalBytes     int64
	HasAllBytes    bool
	SiteOrder      []string
	SiteSeen       map[string]struct{}
	Description    string
	WebSource      string
	ResourceTerm   string
	ResourceEffect string
	VolumeFactor   string
	Variant        string
	HasHitAndRun   bool
	HitAndRunVal   any
	LabelOrder     []string
	LabelSeen      map[string]struct{}
	Timer          *time.Timer
	TimerGen       uint64
}

func (b *aggregatedDownloadAddedBatch) sortedEpisodes() []int {
	if len(b.EpisodeSet) == 0 {
		return nil
	}
	out := make([]int, 0, len(b.EpisodeSet))
	for ep := range b.EpisodeSet {
		if ep > 0 {
			out = append(out, ep)
		}
	}
	sort.Ints(out)
	return out
}

// downloadAddedNotifyAggregator 将短时间内同作品同季的连续下载推送（如订阅命中 21 集单集种子）合并成 1 条汇总通知，
// 单条推送则 100% 保持原样字段与模板渲染零变化。
type downloadAddedNotifyAggregator struct {
	mu           sync.Mutex
	batches      map[string]*aggregatedDownloadAddedBatch
	closed       bool
	idleDebounce time.Duration
	maxWait      time.Duration
	emitFn       func(ctx context.Context, merged map[string]any, count int)
}

func newDownloadAddedNotifyAggregator(
	idleDebounce, maxWait time.Duration,
	emitFn func(ctx context.Context, merged map[string]any, count int),
) *downloadAddedNotifyAggregator {
	if idleDebounce <= 0 {
		idleDebounce = defaultDownloadAddedNotifyDebounce
	}
	if maxWait <= 0 {
		maxWait = defaultDownloadAddedNotifyMaxWait
	}
	return &downloadAddedNotifyAggregator{
		batches:      make(map[string]*aggregatedDownloadAddedBatch),
		idleDebounce: idleDebounce,
		maxWait:      maxWait,
		emitFn:       emitFn,
	}
}

func buildDownloadAddedGroupKey(m map[string]any) (string, int) {
	user := strings.ToLower(strings.TrimSpace(firstMapString(m, "username")))
	tmdbID := mapIntValue(m, "tmdbid", "tmdb_id")
	season := mapIntValue(m, "season")
	if season <= 0 {
		season = parseSeasonNumberText(firstMapString(m, "season_fmt", "season_episode"))
	}
	mediaType := strings.ToLower(strings.TrimSpace(firstMapString(m, "type")))
	hasEp := strings.TrimSpace(firstMapString(m, "download_episodes", "season_episode")) != ""
	isTV := season > 0 || hasEp || strings.Contains(mediaType, "电视") || strings.Contains(mediaType, "剧") || mediaType == "tv"

	title := normalizeNotifyMatchTitle(firstMapString(m, "title_year", "title", "torrent_title"))
	if isTV {
		if tmdbID > 0 {
			return fmt.Sprintf("dl:u:%s:tv:tmdb:%d:s%d", user, tmdbID, season), season
		}
		if title != "" {
			return fmt.Sprintf("dl:u:%s:tv:title:%s:s%d", user, title, season), season
		}
	} else {
		if tmdbID > 0 {
			return fmt.Sprintf("dl:u:%s:movie:tmdb:%d", user, tmdbID), 0
		}
		if title != "" {
			return fmt.Sprintf("dl:u:%s:movie:title:%s", user, title), 0
		}
	}
	return fmt.Sprintf("dl:u:%s:raw:%s", user, strings.ToLower(strings.TrimSpace(firstMapString(m, "torrent_title", "original_name")))), season
}

func (a *downloadAddedNotifyAggregator) Add(payload map[string]any) {
	if a == nil || a.emitFn == nil || len(payload) == 0 {
		return
	}
	copied := make(map[string]any, len(payload))
	for k, v := range payload {
		copied[k] = v
	}

	key, season := buildDownloadAddedGroupKey(copied)
	eps := parseEpisodesFromDownloadPayload(copied)
	sizeBytes, okBytes := parseHumanOrRawSizeBytes(copied["size_bytes"], copied["size"])
	siteName := strings.TrimSpace(firstMapString(copied, "site_name"))
	descText := strings.TrimSpace(firstMapString(copied, "description"))
	webSource := strings.TrimSpace(firstMapString(copied, "webSource"))
	resTerm := strings.TrimSpace(firstMapString(copied, "resource_term"))
	resEffect := strings.TrimSpace(firstMapString(copied, "resource_effect"))
	volFactor := strings.TrimSpace(firstMapString(copied, "volume_factor"))
	variant := strings.TrimSpace(firstMapString(copied, "variant"))
	hrTruthy := isDownloadHitAndRunTruthy(copied["hit_and_run"])
	labels := parseDownloadLabels(copied["labels"])
	now := time.Now()

	var flushBatch *aggregatedDownloadAddedBatch

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	b, exists := a.batches[key]
	if !exists {
		b = &aggregatedDownloadAddedBatch{
			Key:         key,
			FirstAt:     now,
			FirstMap:    copied,
			Season:      season,
			EpisodeSet:  make(map[int]struct{}),
			HasAllBytes: true,
			SiteSeen:    make(map[string]struct{}),
			LabelSeen:   make(map[string]struct{}),
		}
		a.batches[key] = b
	}
	if b.Season <= 0 && season > 0 {
		b.Season = season
	}
	for _, ep := range eps {
		if ep > 0 {
			b.EpisodeSet[ep] = struct{}{}
		}
	}
	if okBytes && sizeBytes > 0 {
		b.TotalBytes += sizeBytes
	} else {
		b.HasAllBytes = false
	}
	if siteName != "" {
		if _, dup := b.SiteSeen[siteName]; !dup {
			b.SiteSeen[siteName] = struct{}{}
			b.SiteOrder = append(b.SiteOrder, siteName)
		}
	}
	if b.Description == "" && descText != "" {
		b.Description = descText
	}
	if b.WebSource == "" && webSource != "" {
		b.WebSource = webSource
	}
	if b.ResourceTerm == "" && resTerm != "" {
		b.ResourceTerm = resTerm
	}
	if b.ResourceEffect == "" && resEffect != "" {
		b.ResourceEffect = resEffect
	}
	if b.VolumeFactor == "" && volFactor != "" {
		b.VolumeFactor = volFactor
	}
	if b.Variant == "" && variant != "" {
		b.Variant = variant
	}
	if hrTruthy {
		b.HasHitAndRun = true
		rawHR := copied["hit_and_run"]
		if s, ok := rawHR.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				if _, alreadyStr := b.HitAndRunVal.(string); !alreadyStr {
					b.HitAndRunVal = trimmed
				}
			}
		} else if b.HitAndRunVal == nil {
			b.HitAndRunVal = true
		}
	}
	for _, lbl := range labels {
		low := strings.ToLower(lbl)
		if _, dup := b.LabelSeen[low]; !dup {
			b.LabelSeen[low] = struct{}{}
			b.LabelOrder = append(b.LabelOrder, lbl)
		}
	}
	b.Count++
	b.TimerGen++
	gen := b.TimerGen
	if b.Timer != nil {
		b.Timer.Stop()
		b.Timer = nil
	}
	if now.Sub(b.FirstAt) >= a.maxWait {
		delete(a.batches, key)
		flushBatch = b
	} else {
		batchRef := b
		b.Timer = time.AfterFunc(a.idleDebounce, func() {
			a.onTimer(key, batchRef, gen)
		})
	}
	a.mu.Unlock()

	if flushBatch != nil {
		a.emitBatch(flushBatch)
	}
}

func (a *downloadAddedNotifyAggregator) onTimer(key string, batchRef *aggregatedDownloadAddedBatch, gen uint64) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	b, ok := a.batches[key]
	if !ok || b != batchRef || b.TimerGen != gen {
		a.mu.Unlock()
		return
	}
	delete(a.batches, key)
	b.TimerGen++
	b.Timer = nil
	a.mu.Unlock()

	a.emitBatch(b)
}

func (a *downloadAddedNotifyAggregator) emitBatch(b *aggregatedDownloadAddedBatch) {
	if b == nil || a.emitFn == nil {
		return
	}
	merged := buildMergedDownloadAddedPayload(b)
	a.emitFn(context.Background(), merged, b.Count)
}

// CloseAndFlush 在停机或解除绑定时立即发送所有待汇总的开始下载通知。
func (a *downloadAddedNotifyAggregator) CloseAndFlush() {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	pending := make([]*aggregatedDownloadAddedBatch, 0, len(a.batches))
	for k, b := range a.batches {
		b.TimerGen++
		if b.Timer != nil {
			b.Timer.Stop()
			b.Timer = nil
		}
		pending = append(pending, b)
		delete(a.batches, k)
	}
	a.mu.Unlock()

	for _, b := range pending {
		a.emitBatch(b)
	}
}

func buildMergedDownloadAddedPayload(b *aggregatedDownloadAddedBatch) map[string]any {
	out := make(map[string]any, len(b.FirstMap)+6)
	for k, v := range b.FirstMap {
		out[k] = v
	}
	if b.Count <= 1 {
		return out
	}

	eps := b.sortedEpisodes()
	if len(eps) > 0 {
		// 结构化字段必须无损保留全部实际下载集号分段，严禁将稀疏集号折叠为虚假连续区间
		epExact := chain.FormatEpisodesRange(eps)
		out["download_episodes"] = epExact
		if b.Season > 0 {
			out["season_fmt"] = fmt.Sprintf("S%02d", b.Season)
			out["season_episode"] = fmt.Sprintf("S%02d%s", b.Season, epExact)
		} else {
			out["season_episode"] = epExact
		}
	}
	if b.HasAllBytes && b.TotalBytes > 0 {
		sz := formatHumanBytes(b.TotalBytes)
		if sz != "-" {
			out["size"] = sz
			out["total_size"] = sz
		}
		out["size_bytes"] = b.TotalBytes
	} else {
		delete(out, "size")
		delete(out, "total_size")
		delete(out, "size_bytes")
	}
	if len(b.SiteOrder) > 0 {
		out["site_name"] = strings.Join(b.SiteOrder, " / ")
	}
	if b.WebSource != "" {
		out["webSource"] = b.WebSource
	}
	if b.ResourceTerm != "" {
		out["resource_term"] = b.ResourceTerm
	}
	if b.ResourceEffect != "" {
		out["resource_effect"] = b.ResourceEffect
	}
	if b.VolumeFactor != "" {
		out["volume_factor"] = b.VolumeFactor
	}
	if b.Variant != "" {
		out["variant"] = b.Variant
	}
	if b.HasHitAndRun {
		if b.HitAndRunVal != nil {
			out["hit_and_run"] = b.HitAndRunVal
		} else {
			out["hit_and_run"] = true
		}
	}
	if len(b.LabelOrder) > 0 {
		out["labels"] = strings.Join(b.LabelOrder, ", ")
	}
	firstTor := strings.TrimSpace(firstMapString(b.FirstMap, "torrent_title", "original_name"))
	if firstTor != "" {
		summaryTor := fmt.Sprintf("%s 等共 %d 个种子", firstTor, b.Count)
		out["torrent_title"] = summaryTor
		out["original_name"] = summaryTor
	} else {
		out["torrent_title"] = fmt.Sprintf("共 %d 个种子", b.Count)
	}
	out["file_count"] = b.Count
	out["count"] = b.Count
	out["torrent_count"] = b.Count
	// 多条合并时单条详情字段（做种数/发布时间/单条链接）不再具代表性，避免误导
	delete(out, "seeders")
	delete(out, "pubdate")
	delete(out, "freedate")
	delete(out, "page_url")
	delete(out, "link")
	// 原样保留批次中首个非空净化副标题文本，不套外层描述壳子；全部为空时保持为空
	out["description"] = b.Description
	return out
}

func mapIntValue(m map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case int:
			if t > 0 {
				return t
			}
		case int64:
			if t > 0 {
				return int(t)
			}
		case float64:
			if t > 0 {
				return int(t)
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

var downloadEpisodeTokenRe = regexp.MustCompile(`(?i)E0*(\d{1,4})(?:\s*[-–~]\s*E?0*(\d{1,4}))?`)

func parseEpisodesFromDownloadPayload(m map[string]any) []int {
	raw := strings.TrimSpace(firstMapString(m, "download_episodes"))
	if raw == "" {
		raw = strings.TrimSpace(firstMapString(m, "season_episode"))
	}
	if raw == "" {
		return nil
	}
	matches := downloadEpisodeTokenRe.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(matches)*2)
	var out []int
	for _, sub := range matches {
		start, err1 := strconv.Atoi(sub[1])
		if err1 != nil || start <= 0 {
			continue
		}
		end := start
		if len(sub) >= 3 && sub[2] != "" {
			if e, err2 := strconv.Atoi(sub[2]); err2 == nil && e >= start && e-start <= 500 {
				end = e
			}
		}
		for ep := start; ep <= end; ep++ {
			if _, ok := seen[ep]; !ok {
				seen[ep] = struct{}{}
				out = append(out, ep)
			}
		}
	}
	sort.Ints(out)
	return out
}

var humanSizeRe = regexp.MustCompile(`(?i)^\s*([0-9]+(?:\.[0-9]+)?)\s*([KMGT]?i?B)\s*$`)

func isDownloadHitAndRunTruthy(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return false
		}
		switch strings.ToLower(s) {
		case "false", "0", "no", "off", "否", "-":
			return false
		default:
			return true
		}
	case int:
		return x > 0
	case int64:
		return x > 0
	case float64:
		return x > 0
	default:
		return false
	}
}

func parseDownloadLabels(v any) []string {
	if v == nil {
		return nil
	}
	var rawParts []string
	switch x := v.(type) {
	case string:
		rawParts = strings.FieldsFunc(x, func(r rune) bool {
			return r == ',' || r == '，' || r == '、' || r == ';' || r == '；'
		})
	case []string:
		rawParts = x
	case []any:
		rawParts = make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				rawParts = append(rawParts, s)
			}
		}
	default:
		return nil
	}
	out := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseHumanOrRawSizeBytes(rawBytes any, sizeText any) (int64, bool) {
	switch v := rawBytes.(type) {
	case int64:
		if v > 0 {
			return v, true
		}
	case int:
		if v > 0 {
			return int64(v), true
		}
	case int32:
		if v > 0 {
			return int64(v), true
		}
	case uint64:
		if v > 0 && v <= math.MaxInt64 {
			return int64(v), true
		}
	case uint:
		if v > 0 {
			return int64(v), true
		}
	case float64:
		if v > 0 {
			return int64(v), true
		}
	}
	s, _ := sizeText.(string)
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	m := humanSizeRe.FindStringSubmatch(s)
	if len(m) != 3 {
		return 0, false
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || val <= 0 {
		return 0, false
	}
	unit := strings.ToUpper(m[2])
	var mul float64
	switch unit {
	case "B":
		mul = 1
	case "KB", "KIB":
		mul = 1024
	case "MB", "MIB":
		mul = 1024 * 1024
	case "GB", "GIB":
		mul = 1024 * 1024 * 1024
	case "TB", "TIB":
		mul = 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	return int64(math.Round(val * mul)), true
}
