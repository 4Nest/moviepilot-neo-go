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
	defaultDownloaderPendingStalledGraceSec  = int64(2 * 60)  // 新加种子 2 分钟内短暂 stalledDL 给予起跑宽限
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

// downloaderPendingGroupChecker 通过短 TTL 快照感知下载器中是否仍有同作品同季的活跃下载或刚完成待整理种子，
// 防止订阅/搜索一口气推送多颗单集种子错峰下载完成时逐集刷屏发通知，同时严格过滤死种/暂停/错误/老种子防卡死。
type downloaderPendingGroupChecker struct {
	dlMgr      *downloader.MultiManager
	db         *db.DB
	recognizer domain.MediaRecognizer
	cacheTTL   time.Duration
	nowFn      func() time.Time

	mu        sync.Mutex
	fetchedAt time.Time
	entries   []downloaderPendingEntry
	inFlight  chan struct{}
}

func newDownloaderPendingGroupChecker(
	dlMgr *downloader.MultiManager,
	database *db.DB,
	recognizer domain.MediaRecognizer,
) *downloaderPendingGroupChecker {
	if dlMgr == nil {
		return nil
	}
	return &downloaderPendingGroupChecker{
		dlMgr:      dlMgr,
		db:         database,
		recognizer: recognizer,
		cacheTTL:   defaultDownloaderPendingCacheTTL,
		nowFn:      time.Now,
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
	entries := c.snapshotEntries(context.Background())
	if len(entries) == 0 {
		return false
	}
	return matchDownloaderPendingGroup(entries, tmdbID, title, season, completedHashes)
}

func (c *downloaderPendingGroupChecker) snapshotEntries(ctx context.Context) []downloaderPendingEntry {
	ttl := c.cacheTTL
	if ttl <= 0 {
		ttl = defaultDownloaderPendingCacheTTL
	}
	for {
		c.mu.Lock()
		now := c.now()
		if !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < ttl {
			snap := c.entries
			c.mu.Unlock()
			return snap
		}
		if c.inFlight != nil {
			waitCh := c.inFlight
			c.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		doneCh := make(chan struct{})
		c.inFlight = doneCh
		c.mu.Unlock()

		entries := c.fetchFreshEntries(ctx)

		c.mu.Lock()
		c.entries = entries
		c.fetchedAt = c.now()
		c.inFlight = nil
		close(doneCh)
		c.mu.Unlock()
		return entries
	}
}

func (c *downloaderPendingGroupChecker) fetchFreshEntries(ctx context.Context) []downloaderPendingEntry {
	if c.dlMgr == nil {
		return nil
	}
	names := c.dlMgr.ListNames()
	if len(names) == 0 {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, defaultDownloaderPendingQueryTimeout)
	defer cancel()

	reqTags := c.dlMgr.RequiredTags()
	nowUnix := c.now().Unix()
	candidates := make([]downloader.TorrentItem, 0, 16)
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

	for _, name := range names {
		items, err := c.dlMgr.ListTorrents(qCtx, name, downloader.ListFilter{
			Tags:                reqTags,
			ExcludeTransferTags: true,
		})
		if err != nil {
			// 下载器临时不可达时 fail-open，不阻断入库通知投递
			continue
		}
		for _, it := range items {
			if !isCandidatePendingTorrent(it, nowUnix) {
				continue
			}
			candidates = append(candidates, it)
			addHash(it.Hash)
			addHash(it.InfoHashV1)
			addHash(it.InfoHashV2)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	var histMap map[string]db.DownloadHistoryRow
	if c.db != nil && len(hashes) > 0 {
		if m, err := c.db.GetDownloadHistoryByHashes(qCtx, hashes); err == nil {
			histMap = m
		}
	}

	out := make([]downloaderPendingEntry, 0, len(candidates))
	for _, it := range candidates {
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
			if parsed, err := c.recognizer.Parse(qCtx, entry.Name, "", nil, false); err == nil && parsed != nil {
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
		out = append(out, entry)
	}
	return out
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
	Key         string
	FirstAt     time.Time
	Count       int
	FirstMap    map[string]any
	Season      int
	EpisodeSet  map[int]struct{}
	TotalBytes  int64
	HasAllBytes bool
	SiteOrder   []string
	SiteSeen    map[string]struct{}
	Timer       *time.Timer
	TimerGen    uint64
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
		epRange := chain.FormatEpisodesRange(eps)
		out["download_episodes"] = epRange
		if b.Season > 0 {
			out["season_fmt"] = fmt.Sprintf("S%02d", b.Season)
			out["season_episode"] = formatCompactSeasonEpisode(b.Season, eps)
		} else {
			out["season_episode"] = epRange
		}
	}
	if b.TotalBytes > 0 {
		sz := formatHumanBytes(b.TotalBytes)
		if sz != "-" {
			out["size"] = sz
			out["total_size"] = sz
		}
	}
	if len(b.SiteOrder) > 0 {
		out["site_name"] = strings.Join(b.SiteOrder, " / ")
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
	if b.Count > 1 {
		if firstDesc := strings.TrimSpace(firstMapString(b.FirstMap, "description")); firstDesc != "" {
			out["description"] = fmt.Sprintf("已批量推送 %d 个下载任务（首个：%s）", b.Count, firstDesc)
		} else {
			out["description"] = fmt.Sprintf("已批量推送 %d 个下载任务", b.Count)
		}
	}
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
