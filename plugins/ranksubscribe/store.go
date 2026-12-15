package main

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	kvKeyHistory      = "rs_history_v1"
	kvKeyLedger       = "rs_ledger_v1"
	kvKeyBlacklist    = "rs_blacklist_v1"
	kvKeyOwnership    = "rs_ownership_v1"
	kvKeyRunStatus    = "rs_run_status_v1"
	kvKeyNetflixCache = "rs_netflix_cache_v1"
)

// 历史记录状态枚举（对齐 ASA 状态机）。
const (
	StatusSubscribed      = "subscribed"      // 已订阅
	StatusLibraryExists   = "library_exists"  // 媒体库已存在
	StatusSubscribeExists = "subscribe_exists" // 订阅已存在
	StatusBlacklisted     = "blacklisted"     // 黑名单忽略
	StatusFiltered        = "filtered"        // 被规则过滤
	StatusUnrecognized    = "unrecognized"    // 未识别或季号不明确
	StatusError           = "error"           // 异常失败
)

// HistoryRecord 记录单条榜单处理结果（持久化于展示历史，可修剪）。
type HistoryRecord struct {
	Unique       string  `json:"unique"` // 规范化媒体身份键
	SourceID     string  `json:"source_id"`
	RuleID       string  `json:"rule_id,omitempty"`
	RuleName     string  `json:"rule_name,omitempty"`
	Title        string  `json:"title"`
	Year         string  `json:"year,omitempty"`
	MediaType    string  `json:"media_type"` // 电影 | 电视剧
	Season       *int    `json:"season,omitempty"`
	EpisodeGroup string  `json:"episode_group,omitempty"`
	TMDBID       int     `json:"tmdb_id,omitempty"`
	DoubanID     string  `json:"douban_id,omitempty"`
	BangumiID    int     `json:"bangumi_id,omitempty"`
	Poster       string  `json:"poster,omitempty"`
	Vote         float64 `json:"vote,omitempty"`
	Rank         int     `json:"rank,omitempty"`
	SubscribeID  int64   `json:"subscribe_id,omitempty"`
	Status       string  `json:"status"`
	Reason       string  `json:"reason,omitempty"`
	UpdatedAt    string  `json:"updated_at"`
}

// LedgerEntry 是独立成功账本条目（修剪展示历史不删账本，防重复订阅）。
type LedgerEntry struct {
	Unique      string `json:"unique"`
	SourceID    string `json:"source_id"`
	RuleName    string `json:"rule_name,omitempty"`
	Title       string `json:"title"`
	MediaType   string `json:"media_type"`
	Season      *int   `json:"season,omitempty"`
	TMDBID      int    `json:"tmdb_id,omitempty"`
	DoubanID    string `json:"douban_id,omitempty"`
	BangumiID   int    `json:"bangumi_id,omitempty"`
	SubscribeID int64  `json:"subscribe_id,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// BlacklistRule 描述电影/整剧/指定季忽略规则。
type BlacklistRule struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Year      string `json:"year,omitempty"`
	MediaType string `json:"media_type"` // 电影 | 电视剧
	Scope     string `json:"scope"`      // all | season
	Season    *int   `json:"season,omitempty"`
	TMDBID    int    `json:"tmdb_id,omitempty"`
	DoubanID  string `json:"douban_id,omitempty"`
	BangumiID int    `json:"bangumi_id,omitempty"`
	Note      string `json:"note,omitempty"`
	CreatedAt string `json:"created_at"`
}

// OwnershipRecord 记录本插件创建的订阅归属与首次命中的榜单来源。
type OwnershipRecord struct {
	SubscribeID int64  `json:"subscribe_id"`
	Unique      string `json:"unique"`
	SourceID    string `json:"source_id"`
	RuleName    string `json:"rule_name,omitempty"`
	Title       string `json:"title"`
	MediaType   string `json:"media_type"`
	Season      *int   `json:"season,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// SourceRunSummary 记录单个来源最近一次运行结果与实时进度。
type SourceRunSummary struct {
	SourceID        string `json:"source_id"`
	Running         bool   `json:"running"`
	Processed       int    `json:"processed"`
	Total           int    `json:"total"`
	Subscribed      int    `json:"subscribed"`
	Skipped         int    `json:"skipped"`
	Filtered        int    `json:"filtered"`
	Failed          int    `json:"failed"`
	RateLimited     bool   `json:"rate_limited,omitempty"`
	LastRunAt       string `json:"last_run_at,omitempty"`
	LastMessage     string `json:"last_message,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	DurationSeconds int    `json:"duration_seconds,omitempty"`
}

// RankStore 封装插件所有持久化状态，通过宿主 /host/v1/kv/* 分桶原子读写。
type RankStore struct {
	mu        sync.RWMutex
	host      *pluginsdk.HostClient
	history   map[string]HistoryRecord   // unique -> HistoryRecord
	ledger    map[string]LedgerEntry     // unique -> LedgerEntry
	blacklist map[string]BlacklistRule   // rule.ID -> BlacklistRule
	ownership map[int64]OwnershipRecord  // subscribe_id -> OwnershipRecord
	runStatus map[string]SourceRunSummary
	loaded    bool
}

func NewRankStore() *RankStore {
	return &RankStore{
		history:   make(map[string]HistoryRecord),
		ledger:    make(map[string]LedgerEntry),
		blacklist: make(map[string]BlacklistRule),
		ownership: make(map[int64]OwnershipRecord),
		runStatus: make(map[string]SourceRunSummary),
	}
}

func (s *RankStore) BindHost(ctx context.Context, host *pluginsdk.HostClient) {
	s.mu.Lock()
	s.host = host
	s.mu.Unlock()
	if host != nil {
		s.LoadAll(ctx)
	}
}

func (s *RankStore) LoadAll(ctx context.Context) {
	s.mu.RLock()
	host := s.host
	s.mu.RUnlock()
	if host == nil {
		return
	}

	var hist []HistoryRecord
	if loadKVJSON(ctx, host, kvKeyHistory, &hist) {
		m := make(map[string]HistoryRecord, len(hist))
		for _, r := range hist {
			if r.Unique != "" {
				m[r.Unique] = r
			}
		}
		s.mu.Lock()
		s.history = m
		s.mu.Unlock()
	}

	var ledg []LedgerEntry
	if loadKVJSON(ctx, host, kvKeyLedger, &ledg) {
		m := make(map[string]LedgerEntry, len(ledg))
		for _, r := range ledg {
			if r.Unique != "" {
				m[r.Unique] = r
			}
		}
		s.mu.Lock()
		s.ledger = m
		s.mu.Unlock()
	}

	var bl []BlacklistRule
	if loadKVJSON(ctx, host, kvKeyBlacklist, &bl) {
		m := make(map[string]BlacklistRule, len(bl))
		for _, r := range bl {
			if r.ID != "" {
				m[r.ID] = r
			}
		}
		s.mu.Lock()
		s.blacklist = m
		s.mu.Unlock()
	}

	var own []OwnershipRecord
	if loadKVJSON(ctx, host, kvKeyOwnership, &own) {
		m := make(map[int64]OwnershipRecord, len(own))
		for _, r := range own {
			if r.SubscribeID > 0 {
				m[r.SubscribeID] = r
			}
		}
		s.mu.Lock()
		s.ownership = m
		s.mu.Unlock()
	}

	var rs map[string]SourceRunSummary
	if loadKVJSON(ctx, host, kvKeyRunStatus, &rs) && rs != nil {
		for k, v := range rs {
			v.Running = false // 重启后清零运行中标记
			rs[k] = v
		}
		s.mu.Lock()
		s.runStatus = rs
		s.mu.Unlock()
	}

	s.mu.Lock()
	s.loaded = true
	s.mu.Unlock()
}

func loadKVJSON(ctx context.Context, host *pluginsdk.HostClient, key string, dst any) bool {
	if host == nil {
		return false
	}
	found, err := host.KVGet(ctx, key, dst)
	return err == nil && found
}

func saveKVJSON(ctx context.Context, host *pluginsdk.HostClient, key string, val any) {
	if host == nil {
		return
	}
	_ = host.KVSet(ctx, key, val)
}

// BuildMediaUniqueKey 构造稳定的跨运行媒体身份去重键。
func BuildMediaUniqueKey(mediaType string, tmdbID int, doubanID string, bangumiID int, title, year string, season *int) string {
	mt := "tv"
	if mediaType == "电影" || strings.EqualFold(mediaType, "movie") {
		mt = "movie"
	}
	var base string
	switch {
	case tmdbID > 0:
		base = fmt.Sprintf("%s:tmdb:%d", mt, tmdbID)
	case strings.TrimSpace(doubanID) != "":
		base = fmt.Sprintf("%s:douban:%s", mt, strings.TrimSpace(doubanID))
	case bangumiID > 0:
		base = fmt.Sprintf("%s:bangumi:%d", mt, bangumiID)
	default:
		base = fmt.Sprintf("%s:name:%s:%s", mt, strings.ToLower(strings.TrimSpace(title)), strings.TrimSpace(year))
	}
	if mt == "tv" && season != nil && *season >= 0 {
		return fmt.Sprintf("%s:s%02d", base, *season)
	}
	return base
}

func (s *RankStore) HasLedger(unique string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.ledger[unique]
	return ok
}

func (s *RankStore) PutHistory(ctx context.Context, rec HistoryRecord, retention int) {
	s.mu.Lock()
	// 已有成功历史事实不被黑名单/过滤覆盖改写
	if old, ok := s.history[rec.Unique]; ok && old.Status == StatusSubscribed && rec.Status != StatusSubscribed {
		s.mu.Unlock()
		return
	}
	if rec.UpdatedAt == "" {
		rec.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	s.history[rec.Unique] = rec
	if retention > 0 && len(s.history) > retention {
		all := make([]HistoryRecord, 0, len(s.history))
		for _, v := range s.history {
			all = append(all, v)
		}
		sort.Slice(all, func(i, j int) bool {
			return all[i].UpdatedAt > all[j].UpdatedAt
		})
		trimmed := make(map[string]HistoryRecord, retention)
		for i := 0; i < retention && i < len(all); i++ {
			trimmed[all[i].Unique] = all[i]
		}
		s.history = trimmed
	}
	snapshot := make([]HistoryRecord, 0, len(s.history))
	for _, v := range s.history {
		snapshot = append(snapshot, v)
	}
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyHistory, snapshot)
}

func (s *RankStore) PutLedgerAndOwnership(ctx context.Context, led LedgerEntry, own *OwnershipRecord) {
	s.mu.Lock()
	if led.CreatedAt == "" {
		led.CreatedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	s.ledger[led.Unique] = led
	ledSnap := make([]LedgerEntry, 0, len(s.ledger))
	for _, v := range s.ledger {
		ledSnap = append(ledSnap, v)
	}
	var ownSnap []OwnershipRecord
	if own != nil && own.SubscribeID > 0 {
		if own.CreatedAt == "" {
			own.CreatedAt = led.CreatedAt
		}
		s.ownership[own.SubscribeID] = *own
		ownSnap = make([]OwnershipRecord, 0, len(s.ownership))
		for _, v := range s.ownership {
			ownSnap = append(ownSnap, v)
		}
	}
	host := s.host
	s.mu.Unlock()

	saveKVJSON(ctx, host, kvKeyLedger, ledSnap)
	if ownSnap != nil {
		saveKVJSON(ctx, host, kvKeyOwnership, ownSnap)
	}
}

func (s *RankStore) ListHistory() []HistoryRecord {
	s.mu.RLock()
	out := make([]HistoryRecord, 0, len(s.history))
	for _, v := range s.history {
		out = append(out, v)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].Unique < out[j].Unique
	})
	return out
}

func (s *RankStore) GetHistory(unique string) (HistoryRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.history[unique]
	return r, ok
}

// DeleteHistory 删除指定展示历史并同步解除对应成功账本（允许重新订阅）。
func (s *RankStore) DeleteHistory(ctx context.Context, uniques []string) int {
	s.mu.Lock()
	deleted := 0
	for _, u := range uniques {
		if _, ok := s.history[u]; ok {
			delete(s.history, u)
			deleted++
		}
		delete(s.ledger, u)
	}
	histSnap := make([]HistoryRecord, 0, len(s.history))
	for _, v := range s.history {
		histSnap = append(histSnap, v)
	}
	ledSnap := make([]LedgerEntry, 0, len(s.ledger))
	for _, v := range s.ledger {
		ledSnap = append(ledSnap, v)
	}
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyHistory, histSnap)
	saveKVJSON(ctx, host, kvKeyLedger, ledSnap)
	return deleted
}

// ClearHistoryByStatus 清理指定状态的历史（例如仅清未识别/异常历史，不动成功账本与黑名单）。
func (s *RankStore) ClearHistoryByStatus(ctx context.Context, statuses map[string]bool) int {
	s.mu.Lock()
	deleted := 0
	for u, rec := range s.history {
		if statuses[rec.Status] {
			delete(s.history, u)
			deleted++
		}
	}
	histSnap := make([]HistoryRecord, 0, len(s.history))
	for _, v := range s.history {
		histSnap = append(histSnap, v)
	}
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyHistory, histSnap)
	return deleted
}

// ClearAllHistoryAndLedger 清空全部历史与成功账本（严格保留黑名单规则）。
func (s *RankStore) ClearAllHistoryAndLedger(ctx context.Context) {
	s.mu.Lock()
	s.history = make(map[string]HistoryRecord)
	s.ledger = make(map[string]LedgerEntry)
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyHistory, []HistoryRecord{})
	saveKVJSON(ctx, host, kvKeyLedger, []LedgerEntry{})
}

func (s *RankStore) AddBlacklist(ctx context.Context, rule BlacklistRule) BlacklistRule {
	s.mu.Lock()
	if strings.TrimSpace(rule.ID) == "" {
		rule.ID = fmt.Sprintf("bl-%d", time.Now().UnixNano())
	}
	if rule.Scope == "" {
		rule.Scope = "all"
	}
	if rule.MediaType == "movie" {
		rule.MediaType = "电影"
	} else if rule.MediaType == "tv" {
		rule.MediaType = "电视剧"
	}
	if rule.CreatedAt == "" {
		rule.CreatedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	// 幂等去重：同身份+同范围替换更新
	for id, existing := range s.blacklist {
		if isSameBlacklistTarget(existing, rule) {
			rule.ID = id
			break
		}
	}
	s.blacklist[rule.ID] = rule
	snap := make([]BlacklistRule, 0, len(s.blacklist))
	for _, v := range s.blacklist {
		snap = append(snap, v)
	}
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyBlacklist, snap)
	return rule
}

func isSameBlacklistTarget(a, b BlacklistRule) bool {
	if a.MediaType != b.MediaType || a.Scope != b.Scope {
		return false
	}
	if a.Scope == "season" {
		sa, sb := -1, -1
		if a.Season != nil {
			sa = *a.Season
		}
		if b.Season != nil {
			sb = *b.Season
		}
		if sa != sb {
			return false
		}
	}
	if a.TMDBID > 0 && b.TMDBID > 0 {
		return a.TMDBID == b.TMDBID
	}
	if a.DoubanID != "" && b.DoubanID != "" {
		return a.DoubanID == b.DoubanID
	}
	if a.BangumiID > 0 && b.BangumiID > 0 {
		return a.BangumiID == b.BangumiID
	}
	return strings.EqualFold(strings.TrimSpace(a.Title), strings.TrimSpace(b.Title)) && strings.TrimSpace(a.Year) == strings.TrimSpace(b.Year)
}

func (s *RankStore) DeleteBlacklist(ctx context.Context, ids []string) int {
	s.mu.Lock()
	deleted := 0
	for _, id := range ids {
		if _, ok := s.blacklist[id]; ok {
			delete(s.blacklist, id)
			deleted++
		}
	}
	snap := make([]BlacklistRule, 0, len(s.blacklist))
	for _, v := range s.blacklist {
		snap = append(snap, v)
	}
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyBlacklist, snap)
	return deleted
}

func (s *RankStore) ListBlacklist() []BlacklistRule {
	s.mu.RLock()
	out := make([]BlacklistRule, 0, len(s.blacklist))
	for _, v := range s.blacklist {
		out = append(out, v)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

// MatchBlacklist 校验候选作品是否命中黑名单（支持电影身份、剧集整剧与指定季匹配）。
func (s *RankStore) MatchBlacklist(mediaType string, tmdbID int, doubanID string, bangumiID int, title, year string, season *int) (BlacklistRule, bool) {
	normType := mediaType
	if strings.EqualFold(mediaType, "movie") {
		normType = "电影"
	} else if strings.EqualFold(mediaType, "tv") {
		normType = "电视剧"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.blacklist {
		if r.MediaType != "" && normType != "" && r.MediaType != normType {
			continue
		}
		idMatched := false
		switch {
		case r.TMDBID > 0 && tmdbID > 0 && r.TMDBID == tmdbID:
			idMatched = true
		case r.DoubanID != "" && doubanID != "" && r.DoubanID == doubanID:
			idMatched = true
		case r.BangumiID > 0 && bangumiID > 0 && r.BangumiID == bangumiID:
			idMatched = true
		case r.TMDBID == 0 && r.DoubanID == "" && r.BangumiID == 0:
			// 名称精确匹配（不做模糊包含防误伤）
			if strings.EqualFold(strings.TrimSpace(r.Title), strings.TrimSpace(title)) {
				if strings.TrimSpace(r.Year) == "" || strings.TrimSpace(year) == "" || strings.TrimSpace(r.Year) == strings.TrimSpace(year) {
					idMatched = true
				}
			}
		}
		if !idMatched {
			continue
		}
		if normType == "电影" || r.Scope != "season" {
			return r, true
		}
		if r.Season != nil && season != nil && *r.Season == *season {
			return r, true
		}
	}
	return BlacklistRule{}, false
}

func (s *RankStore) GetOwnership(subID int64) (OwnershipRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.ownership[subID]
	return r, ok
}

func (s *RankStore) DeleteOwnership(ctx context.Context, subIDs []int64) {
	s.mu.Lock()
	changed := false
	for _, id := range subIDs {
		if _, ok := s.ownership[id]; ok {
			delete(s.ownership, id)
			changed = true
		}
	}
	if !changed {
		s.mu.Unlock()
		return
	}
	snap := make([]OwnershipRecord, 0, len(s.ownership))
	for _, v := range s.ownership {
		snap = append(snap, v)
	}
	host := s.host
	s.mu.Unlock()
	saveKVJSON(ctx, host, kvKeyOwnership, snap)
}

func (s *RankStore) UpdateRunStatus(ctx context.Context, st SourceRunSummary, persist bool) {
	s.mu.Lock()
	s.runStatus[st.SourceID] = st
	snap := make(map[string]SourceRunSummary, len(s.runStatus))
	for k, v := range s.runStatus {
		snap[k] = v
	}
	host := s.host
	s.mu.Unlock()
	if persist {
		saveKVJSON(ctx, host, kvKeyRunStatus, snap)
	}
}

func (s *RankStore) GetAllRunStatus() map[string]SourceRunSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]SourceRunSummary, len(s.runStatus))
	for k, v := range s.runStatus {
		out[k] = v
	}
	return out
}

func (s *RankStore) Stats() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	byStatus := map[string]int{}
	for _, r := range s.history {
		byStatus[r.Status]++
	}
	return map[string]any{
		"history_total":   len(s.history),
		"ledger_total":    len(s.ledger),
		"blacklist_total": len(s.blacklist),
		"by_status":       byStatus,
	}
}

func (s *RankStore) LoadNetflixCache(ctx context.Context) (string, map[string][]RankMediaItem) {
	s.mu.RLock()
	host := s.host
	s.mu.RUnlock()
	var cached struct {
		WeekKey string                     `json:"week_key"`
		Data    map[string][]RankMediaItem `json:"data"`
	}
	if !loadKVJSON(ctx, host, kvKeyNetflixCache, &cached) {
		return "", nil
	}
	return cached.WeekKey, cached.Data
}

func (s *RankStore) SaveNetflixCache(ctx context.Context, weekKey string, data map[string][]RankMediaItem) {
	s.mu.RLock()
	host := s.host
	s.mu.RUnlock()
	saveKVJSON(ctx, host, kvKeyNetflixCache, map[string]any{
		"week_key": weekKey,
		"data":     data,
	})
}

func parseYearInt(y string) int {
	y = strings.TrimSpace(y)
	if len(y) >= 4 {
		if n, err := strconv.Atoi(y[:4]); err == nil && n >= 1900 && n <= 2100 {
			return n
		}
	}
	return 0
}
