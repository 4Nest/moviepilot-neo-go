package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

var (
	variantRulesSyncMu  sync.Mutex
	lastVariantRulesKey string
	reEpisodeTailAnchor = regexp.MustCompile(`(?i)(?:^|[\s.\-_\[【(（])S\d{1,4}[\s._\-]?EP?\d{1,4}(?:[\s._\-]*E?\d{1,4})*`)
)

// detectEpisodeTailVariant 仅截取文件名中 SxxExx 锚点及其后尾段再交给 ContentVariantMatcher 判定，
// 找不到季集锚点直接返回空串，彻底避免剧名自带「纯享/加更/Pure」等词汇误伤正片查重；
// 保留 SxxExx 锚点前缀以确保 P1b/P1c/P2 位置敏感规则（如 [自定义Label]）正常生效。
func detectEpisodeTailVariant(matcher *metainfo.ContentVariantMatcher, rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return ""
	}
	base := trimmed
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	stem := base
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		switch strings.ToLower(base[dot:]) {
		case ".mkv", ".mp4", ".ts", ".m2ts", ".avi", ".mov", ".wmv", ".flv", ".webm", ".strm", ".iso", ".rmvb":
			stem = base[:dot]
		}
	}
	seLoc := reEpisodeTailAnchor.FindStringIndex(stem)
	if seLoc == nil || seLoc[1] >= len(stem) {
		return ""
	}
	if nextCh := stem[seLoc[1]]; nextCh >= '0' && nextCh <= '9' {
		return ""
	}
	scoped := strings.TrimLeft(stem[seLoc[0]:], " .-_[]()【】（）")
	if scoped == "" {
		return ""
	}
	if matcher == nil {
		matcher = metainfo.GetContentVariantMatcher(nil)
	}
	return normalizeTransferVariant(matcher.Match(scoped))
}

func syncMediaServerVariantPathMatcher(ctx context.Context, database *db.DB) {
	rules := loadContentVariantRulesFromDB(ctx, database)
	normKey := strings.Join(rules, "\n")
	if normKey == "" {
		normKey = "\x00__default__"
	}
	variantRulesSyncMu.Lock()
	defer variantRulesSyncMu.Unlock()
	if normKey == lastVariantRulesKey {
		return
	}
	matcher := metainfo.GetContentVariantMatcher(rules)
	mediaserver.SetEpisodeVariantPathMatcher(func(filePath string) bool {
		return detectEpisodeTailVariant(matcher, filePath) != ""
	})
	lastVariantRulesKey = normKey
}

const (
	defaultLivePresenceCacheTTL = 90 * time.Second
	maxLivePresenceCacheEntries = 512
)

type livePresenceCacheEntry struct {
	presence  mediaserver.MediaPresence
	expiresAt time.Time
}

type livePresenceFlight struct {
	done     chan struct{}
	presence mediaserver.MediaPresence
}

// dbAndMediaServerLibraryChecker 组合实时媒体服务器（Emby/Jellyfin/Plex）、本地 mediaserveritem 快照与近期成功整理记录，
// 为 SubscribeChain 提供高准确度媒体库查重，并通过短 TTL 缓存与 singleflight 避免批量补搜/RSS 反复击穿媒体服。
type dbAndMediaServerLibraryChecker struct {
	database *db.DB
	msMgr    *mediaserver.Manager
	logger   interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	}
	cacheTTL time.Duration // <=0 默认 90s

	liveMu      sync.RWMutex
	liveCache   map[string]livePresenceCacheEntry
	liveKeyGen  map[string]uint64
	liveGen     uint64
	flightMu    sync.Mutex
	liveFlights map[string]*livePresenceFlight
}

// InvalidatePresenceCache 在入库、全量媒体库同步或媒体服配置变更时清空实时查重短缓存与在途去重表，并推进代际号防止在途旧请求回写脏缓存或复活已清理快照。
func (c *dbAndMediaServerLibraryChecker) InvalidatePresenceCache() {
	if c == nil {
		return
	}
	if c.msMgr != nil {
		c.msMgr.InvalidatePresenceCache()
	}
	// 严格按 flightMu -> liveMu 顺序加锁，保证失效操作对在途请求与缓存原子可见
	c.flightMu.Lock()
	clear(c.liveFlights)
	c.liveMu.Lock()
	c.liveGen++
	clear(c.liveCache)
	clear(c.liveKeyGen)
	c.liveMu.Unlock()
	c.flightMu.Unlock()
}

func cloneLiveMediaPresence(src mediaserver.MediaPresence) mediaserver.MediaPresence {
	cp := mediaserver.MediaPresence{
		QueriedAny:     src.QueriedAny,
		MovieExists:    src.MovieExists,
		SeasonEpisodes: make(map[int][]int, len(src.SeasonEpisodes)),
	}
	for s, eps := range src.SeasonEpisodes {
		if len(eps) > 0 {
			cp.SeasonEpisodes[s] = append([]int(nil), eps...)
		}
	}
	if len(src.FailedServers) > 0 {
		cp.FailedServers = append([]string(nil), src.FailedServers...)
	}
	return cp
}

func livePresenceCacheKey(sub *chain.SubscribeRecord) string {
	return fmt.Sprintf("%s|%d|%s|%s|%s",
		sub.Type,
		sub.TMDBID,
		strings.ToLower(strings.TrimSpace(sub.IMDBID)),
		strings.ToLower(strings.TrimSpace(sub.Name)),
		strings.TrimSpace(sub.Year),
	)
}

func (c *dbAndMediaServerLibraryChecker) queryLiveMediaPresenceCached(ctx context.Context, sub *chain.SubscribeRecord) mediaserver.MediaPresence {
	if c == nil || c.msMgr == nil || sub == nil {
		return mediaserver.MediaPresence{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ttl := c.cacheTTL
	if ttl <= 0 {
		ttl = defaultLivePresenceCacheTTL
	}
	// 提前按值拷贝只读查询参数，避免调用方取消后并发修改 sub 结构体引发数据竞态
	subType := sub.Type
	tmdbID := sub.TMDBID
	imdbID := sub.IMDBID
	subName := sub.Name
	subYear := sub.Year
	key := livePresenceCacheKey(sub)
	now := time.Now()
	fresh := chain.IsFreshLibraryCheck(ctx)

	if !fresh {
		c.liveMu.RLock()
		if ent, ok := c.liveCache[key]; ok && now.Before(ent.expiresAt) {
			cp := cloneLiveMediaPresence(ent.presence)
			c.liveMu.RUnlock()
			return cp
		}
		c.liveMu.RUnlock()
	}

	c.flightMu.Lock()
	var (
		startGen    uint64
		startKeyGen uint64
	)
	if fresh {
		c.liveMu.Lock()
		if c.liveKeyGen == nil {
			c.liveKeyGen = make(map[string]uint64)
		}
		if len(c.liveKeyGen) >= maxLivePresenceCacheEntries*2 {
			clear(c.liveKeyGen)
		}
		c.liveKeyGen[key]++
		startGen = c.liveGen
		startKeyGen = c.liveKeyGen[key]
		delete(c.liveCache, key)
		c.liveMu.Unlock()
	} else {
		c.liveMu.RLock()
		if ent, ok := c.liveCache[key]; ok && time.Now().Before(ent.expiresAt) {
			cp := cloneLiveMediaPresence(ent.presence)
			c.liveMu.RUnlock()
			c.flightMu.Unlock()
			return cp
		}
		startGen = c.liveGen
		startKeyGen = c.liveKeyGen[key]
		c.liveMu.RUnlock()
	}
	if c.liveFlights == nil {
		c.liveFlights = make(map[string]*livePresenceFlight)
	}
	if !fresh {
		if fl, ok := c.liveFlights[key]; ok {
			c.flightMu.Unlock()
			select {
			case <-fl.done:
				return cloneLiveMediaPresence(fl.presence)
			case <-ctx.Done():
				return mediaserver.MediaPresence{}
			}
		}
	}
	fl := &livePresenceFlight{done: make(chan struct{})}
	c.liveFlights[key] = fl
	c.flightMu.Unlock()

	flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	if fresh {
		flightCtx = mediaserver.WithFreshPresenceCheck(flightCtx)
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fl.presence = mediaserver.MediaPresence{}
				if c.logger != nil {
					c.logger.WarnContext(flightCtx, "实时媒体库查重协程发生异常", "key", key, "panic", fmt.Sprint(r))
				}
			}
			c.flightMu.Lock()
			if c.liveFlights[key] == fl {
				delete(c.liveFlights, key)
			}
			c.flightMu.Unlock()
			close(fl.done)
			cancel()
		}()
		live := c.msMgr.FindMediaPresence(flightCtx, subType, tmdbID, imdbID, subName, subYear)
		fl.presence = live
		if !live.QueriedAny {
			return
		}
		// 仅在全局与单键代际号均仍新鲜时回写 mediaserveritem 与短缓存，防止较早启动的旧请求在新鲜核验/全量清理后倒灌脏快照
		if c.database != nil && len(live.MatchedItems) > 0 {
			c.liveMu.RLock()
			stillFresh := c.liveGen == startGen && c.liveKeyGen[key] == startKeyGen
			c.liveMu.RUnlock()
			if stillFresh {
				rows := convertMediaItemsToDBRows(live.MatchedItems)
				_ = c.database.UpsertMediaServerItems(flightCtx, rows)
			}
		}
		cachedVal := cloneLiveMediaPresence(live)
		c.liveMu.Lock()
		if c.liveGen == startGen && c.liveKeyGen[key] == startKeyGen {
			if c.liveCache == nil {
				c.liveCache = make(map[string]livePresenceCacheEntry)
			}
			if len(c.liveCache) >= maxLivePresenceCacheEntries {
				cutoff := time.Now()
				for k, v := range c.liveCache {
					if cutoff.After(v.expiresAt) {
						delete(c.liveCache, k)
					}
				}
				if len(c.liveCache) >= maxLivePresenceCacheEntries {
					clear(c.liveCache)
				}
			}
			c.liveCache[key] = livePresenceCacheEntry{
				presence:  cachedVal,
				expiresAt: time.Now().Add(ttl),
			}
		}
		c.liveMu.Unlock()
	}()

	select {
	case <-fl.done:
		return cloneLiveMediaPresence(fl.presence)
	case <-ctx.Done():
		return mediaserver.MediaPresence{}
	}
}

type localSnapshotOnlyCtxKey struct{}

// withLocalLibrarySnapshotOnly 通知 LibraryChecker 优先使用刚刚全量同步完成的本地 mediaserveritem 快照，避免逐订阅重敲 Emby HTTP。
func withLocalLibrarySnapshotOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, localSnapshotOnlyCtxKey{}, true)
}

func isLocalLibrarySnapshotOnly(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(localSnapshotOnlyCtxKey{}).(bool)
	return v
}

func (c *dbAndMediaServerLibraryChecker) CheckLibraryPresence(ctx context.Context, sub *chain.SubscribeRecord) (chain.LibraryPresence, error) {
	out := chain.LibraryPresence{
		SeasonEpisodes: make(map[int][]int),
	}
	if c == nil || sub == nil {
		return out, nil
	}
	syncMediaServerVariantPathMatcher(ctx, c.database)

	// 1. 优先实时查询已启用的媒体服务器（Emby/Jellyfin/Plex/绿联），精准反映最新入库与删片结果；
	//    若调用方刚刚全量同步完 mediaserveritem（如 JobSubscribeTMDB），则直接命中本地新鲜快照省去 N 次实时 HTTP；
	//    若调用方显式要求新鲜核验（如手动重算进度），强制绕过短缓存穿透查询实时媒体服务器。
	fresh := chain.IsFreshLibraryCheck(ctx)
	liveQueried := false
	hasConfiguredLiveMS := false
	var failedServers []string
	localOnly := !fresh && isLocalLibrarySnapshotOnly(ctx) && c.database != nil
	if !localOnly && c.msMgr != nil {
		hasConfiguredLiveMS = len(c.msMgr.ListAutomationClients()) > 0
		live := c.queryLiveMediaPresenceCached(ctx, sub)
		failedServers = live.FailedServers
		if live.QueriedAny {
			liveQueried = true
			out.LiveQueried = true
			out.LibrarySource = "mediaserver_live"
			if live.MovieExists {
				out.MovieExists = true
			}
			mergeSeasonMapInto(out.SeasonEpisodes, live.SeasonEpisodes)
		} else if hasConfiguredLiveMS {
			out.QueryFailed = true
			out.FailedServers = append([]string(nil), failedServers...)
			if len(failedServers) > 0 {
				out.QueryError = "实时媒体服务器查询失败: " + strings.Join(failedServers, ", ")
			} else {
				out.QueryError = "实时媒体服务器查询失败或不可达"
			}
		}
	}

	// 2. 若未配置实时媒体服务器、全部实时查询不可达或刚同步过全库，查询本地 mediaserveritem 全量快照；
	//    若多媒体服场景仅部分实例离线，则仅对离线实例范围回退本地快照，既避免误判漏剧重下，也不污染在线实例的删片结果。
	if c.database != nil {
		if !liveQueried {
			if dbPres, err := c.database.QueryMediaServerPresence(ctx, sub.Type, sub.TMDBID, sub.IMDBID, sub.Name, sub.Year); err == nil {
				if out.LibrarySource == "" {
					out.LibrarySource = "mediaserver_cache"
				}
				if dbPres.MovieExists {
					out.MovieExists = true
				}
				mergeSeasonMapInto(out.SeasonEpisodes, dbPres.SeasonEpisodes)
			} else {
				out.QueryFailed = true
				if out.QueryError == "" {
					out.QueryError = "本地媒体库快照查询失败: " + err.Error()
				}
			}
		} else if len(failedServers) > 0 {
			out.FailedServers = append([]string(nil), failedServers...)
			if !out.MovieExists && len(out.SeasonEpisodes) == 0 {
				out.QueryFailed = true
				out.QueryError = "部分媒体服务器查询失败: " + strings.Join(failedServers, ", ")
			}
			if dbPres, err := c.database.QueryMediaServerPresence(ctx, sub.Type, sub.TMDBID, sub.IMDBID, sub.Name, sub.Year, failedServers...); err == nil {
				if dbPres.MovieExists {
					out.MovieExists = true
				}
				mergeSeasonMapInto(out.SeasonEpisodes, dbPres.SeasonEpisodes)
			}
		}
	}
	if out.LibrarySource == "" {
		if out.QueryFailed {
			out.LibrarySource = "failed"
		} else {
			out.LibrarySource = "unavailable"
		}
	}

	// 3. 叠加近期刚成功整理入库的缓冲窗口（防止刚上传/生成 STRM 尚未被 Emby 扫入库就被下轮 RSS/补搜重复下单）；
	//    手动新鲜核验（fresh）时跳过未校验磁盘的近期窗口，避免 2h/48h 内刚删除的云盘或本地文件在「清空→重算」时被复活。
	if !fresh && c.database != nil && sub.TMDBID > 0 {
		window := 48 * time.Hour
		if liveQueried || localOnly {
			window = 2 * time.Hour
		}
		if tfPres, err := c.database.QueryRecentTransferPresence(ctx, sub.Type, sub.TMDBID, time.Now().Add(-window)); err == nil {
			if tfPres.MovieExists {
				out.MovieExists = true
			}
			mergeSeasonMapInto(out.SeasonEpisodes, tfPres.SeasonEpisodes)
		}
	}

	return out, nil
}

const (
	defaultFullReconcileInterval = 6 * time.Hour
	// skipPeriodicFullReconcile 表示增量优先模式：只要存在有效本地基线就不因周期到期触发全量重拉，
	// 仅在冷启动无基线时自动走全量（用于启动与入库事件驱动同步，周期全量校对交由定时任务执行）。
	skipPeriodicFullReconcile time.Duration = -1

	// defaultMediaServerPerServerSyncTimeout 单台媒体服务器独立同步超时上限（覆盖大库 30 万+ 集全量同步且避免单台卡死连坐其他服）。
	defaultMediaServerPerServerSyncTimeout = 45 * time.Minute
	// defaultMediaServerSyncConcurrency 多台媒体服务器并发同步上限（兼顾吞吐与数据库连接/远端负载）。
	defaultMediaServerSyncConcurrency = 3
	// maxMediaServerSnapshotSyncTimeout 后台快照同步单轮外层总超时上限（与 scheduler.DefaultJobTimeout 对齐）。
	maxMediaServerSnapshotSyncTimeout = 2 * time.Hour

	// mediaServerSyncStateConfigKey 存储每台媒体服务器最近一次全量校对时间戳的极简 JSON（仅 ~100B，已纳入 runtimeStateConfigKeys 隔离）。
	mediaServerSyncStateConfigKey = "MediaServerSyncState"
)

type mediaServerSyncOptions struct {
	reconcileInterval  time.Duration // >0: 定期全量校对周期；<0: 仅无基线时全量；0: 默认 6h
	forceFullReconcile bool
	perServerTimeout   time.Duration // <=0 使用 defaultMediaServerPerServerSyncTimeout
	maxConcurrency     int           // <=0 使用 defaultMediaServerSyncConcurrency
}

func calcMediaServerSyncTimeout(serverCount int, perServerTimeout time.Duration, maxConcurrency int) time.Duration {
	if perServerTimeout <= 0 {
		perServerTimeout = defaultMediaServerPerServerSyncTimeout
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultMediaServerSyncConcurrency
	}
	if serverCount <= 0 {
		return perServerTimeout
	}
	rounds := (serverCount + maxConcurrency - 1) / maxConcurrency
	total := time.Duration(rounds) * perServerTimeout
	if total < perServerTimeout {
		total = perServerTimeout
	}
	if total > maxMediaServerSnapshotSyncTimeout {
		total = maxMediaServerSnapshotSyncTimeout
	}
	return total
}

type msFullSyncFlightKey struct {
	msMgr    *mediaserver.Manager
	database *db.DB
}

type msFullSyncFlight struct {
	done   chan struct{}
	synced int
}

type msServerSyncStateKey struct {
	database *db.DB
	server   string
}

type msServerSyncState struct {
	lastFullReconcileAt time.Time
	fingerprints        map[string]string
}

// msFullSyncMu 串行化全量媒体库快照同步与陈旧条目清理，防止定时任务与事件触发并发交叉误删新入库条目。
var (
	msFullSyncMu         sync.Mutex
	msFullSyncFlightMu   sync.Mutex
	msFullSyncFlights    = make(map[msFullSyncFlightKey]*msFullSyncFlight)
	msSyncStateMu        sync.Mutex
	msSyncStates         = make(map[msServerSyncStateKey]*msServerSyncState)
	msSyncStatePersistMu sync.Mutex
)

// syncAllMediaServersToDB 全量/增量同步已启用 Emby/Jellyfin/Plex/绿联 媒体服务器的电影与剧集季集快照至 mediaserveritem，
// 并发触发时自动单飞合并为单次执行，并在单服拉取完整无误时精准清理已删片/移出同步库/已停用服务器的陈旧快照（超时或失败绝不误删）。
func syncAllMediaServersToDB(
	ctx context.Context,
	msMgr *mediaserver.Manager,
	database *db.DB,
	sysLog interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	},
) int {
	return syncAllMediaServersToDBWithConfig(ctx, msMgr, database, sysLog, mediaServerSyncOptions{
		reconcileInterval: defaultFullReconcileInterval,
	})
}

func syncAllMediaServersToDBWithOptions(
	ctx context.Context,
	msMgr *mediaserver.Manager,
	database *db.DB,
	sysLog interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	},
	reconcileInterval time.Duration,
	forceFullReconcile bool,
) int {
	return syncAllMediaServersToDBWithConfig(ctx, msMgr, database, sysLog, mediaServerSyncOptions{
		reconcileInterval:  reconcileInterval,
		forceFullReconcile: forceFullReconcile,
	})
}

func syncAllMediaServersToDBWithConfig(
	ctx context.Context,
	msMgr *mediaserver.Manager,
	database *db.DB,
	sysLog interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	},
	opts mediaServerSyncOptions,
) int {
	if msMgr == nil || database == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0
	}
	key := msFullSyncFlightKey{msMgr: msMgr, database: database}
	msFullSyncFlightMu.Lock()
	if fl, ok := msFullSyncFlights[key]; ok {
		msFullSyncFlightMu.Unlock()
		select {
		case <-fl.done:
			return fl.synced
		case <-ctx.Done():
			return 0
		}
	}
	fl := &msFullSyncFlight{done: make(chan struct{})}
	msFullSyncFlights[key] = fl
	msFullSyncFlightMu.Unlock()

	defer func() {
		msFullSyncFlightMu.Lock()
		if msFullSyncFlights[key] == fl {
			delete(msFullSyncFlights, key)
		}
		msFullSyncFlightMu.Unlock()
		close(fl.done)
	}()

	fl.synced = doSyncAllMediaServersToDBWithConfig(ctx, msMgr, database, sysLog, opts)
	return fl.synced
}

func loadPersistedServerReconcileMap(ctx context.Context, database *db.DB) map[string]string {
	out := make(map[string]string)
	if database == nil {
		return out
	}
	raw, ok, err := database.GetConfigRaw(ctx, mediaServerSyncStateConfigKey)
	if err != nil || !ok {
		return out
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return out
	}
	_ = json.Unmarshal([]byte(trimmed), &out)
	if out == nil {
		return make(map[string]string)
	}
	return out
}

func loadPersistedServerReconcileTime(ctx context.Context, database *db.DB, srvName string) time.Time {
	if database == nil || strings.TrimSpace(srvName) == "" {
		return time.Time{}
	}
	m := loadPersistedServerReconcileMap(ctx, database)
	rawTS := strings.TrimSpace(m[strings.TrimSpace(srvName)])
	if rawTS == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339Nano, rawTS); err == nil {
		return ts
	}
	if ts, err := time.Parse(time.RFC3339, rawTS); err == nil {
		return ts
	}
	return time.Time{}
}

func persistServerReconcileTime(ctx context.Context, database *db.DB, srvName string, ts time.Time) {
	srv := strings.TrimSpace(srvName)
	if database == nil || srv == "" || ts.IsZero() {
		return
	}
	if ctx == nil || ctx.Err() != nil {
		return
	}
	msSyncStatePersistMu.Lock()
	defer msSyncStatePersistMu.Unlock()
	m := loadPersistedServerReconcileMap(ctx, database)
	m[srv] = ts.UTC().Format(time.RFC3339)
	_ = database.SetConfig(ctx, mediaServerSyncStateConfigKey, m)
}

func deletePersistedServerReconcileTime(ctx context.Context, database *db.DB, srvName string) {
	srv := strings.TrimSpace(srvName)
	if database == nil || srv == "" {
		return
	}
	if ctx == nil || ctx.Err() != nil {
		return
	}
	msSyncStatePersistMu.Lock()
	defer msSyncStatePersistMu.Unlock()
	m := loadPersistedServerReconcileMap(ctx, database)
	if _, exists := m[srv]; !exists {
		return
	}
	delete(m, srv)
	if len(m) == 0 {
		_ = database.DeleteConfig(ctx, mediaServerSyncStateConfigKey)
		return
	}
	_ = database.SetConfig(ctx, mediaServerSyncStateConfigKey, m)
}

func pruneServerSyncStates(ctx context.Context, database *db.DB, activeServers []string) {
	if database == nil {
		return
	}
	activeSet := make(map[string]struct{}, len(activeServers))
	for _, s := range activeServers {
		if clean := strings.TrimSpace(s); clean != "" {
			activeSet[clean] = struct{}{}
		}
	}
	msSyncStateMu.Lock()
	for k := range msSyncStates {
		if k.database != database {
			continue
		}
		if _, ok := activeSet[k.server]; !ok {
			delete(msSyncStates, k)
		}
	}
	msSyncStateMu.Unlock()

	if ctx == nil || ctx.Err() != nil {
		return
	}
	msSyncStatePersistMu.Lock()
	defer msSyncStatePersistMu.Unlock()
	m := loadPersistedServerReconcileMap(ctx, database)
	if len(m) == 0 {
		return
	}
	changed := false
	for srv := range m {
		if _, ok := activeSet[srv]; !ok {
			delete(m, srv)
			changed = true
		}
	}
	if !changed {
		return
	}
	if len(m) == 0 {
		_ = database.DeleteConfig(ctx, mediaServerSyncStateConfigKey)
		return
	}
	_ = database.SetConfig(ctx, mediaServerSyncStateConfigKey, m)
}

func clearAllServerSyncStates(ctx context.Context, database *db.DB) {
	if database == nil {
		return
	}
	msSyncStateMu.Lock()
	for k := range msSyncStates {
		if k.database == database {
			delete(msSyncStates, k)
		}
	}
	msSyncStateMu.Unlock()

	if ctx == nil || ctx.Err() != nil {
		return
	}
	msSyncStatePersistMu.Lock()
	defer msSyncStatePersistMu.Unlock()
	_ = database.DeleteConfig(ctx, mediaServerSyncStateConfigKey)
}

func getServerSyncSnapshot(ctx context.Context, database *db.DB, srvName string, reconcileInterval time.Duration, forceFull bool) (map[string]mediaserver.MediaSeriesSnapshot, bool) {
	if forceFull {
		return nil, true
	}
	skipPeriodic := reconcileInterval < 0
	if reconcileInterval == 0 {
		reconcileInterval = defaultFullReconcileInterval
	}
	srv := strings.TrimSpace(srvName)
	key := msServerSyncStateKey{database: database, server: srv}

	msSyncStateMu.Lock()
	st := msSyncStates[key]
	if st != nil && len(st.fingerprints) > 0 {
		lastFullAt := st.lastFullReconcileAt
		if !skipPeriodic && (lastFullAt.IsZero() || time.Since(lastFullAt) >= reconcileInterval) {
			msSyncStateMu.Unlock()
			return nil, true
		}
		fps := make(map[string]string, len(st.fingerprints))
		for k, v := range st.fingerprints {
			fps[k] = v
		}
		msSyncStateMu.Unlock()

		dbSeasons, err := database.QueryMediaServerSeriesSeasons(ctx, srv)
		if err != nil || len(dbSeasons) == 0 {
			return nil, true
		}
		known := make(map[string]mediaserver.MediaSeriesSnapshot, len(fps))
		for itemID, fp := range fps {
			if eps := dbSeasons[itemID]; len(eps) > 0 && fp != "" {
				known[itemID] = mediaserver.MediaSeriesSnapshot{
					Fingerprint: fp,
					SeasonInfo:  eps,
				}
			}
		}
		if len(known) == 0 {
			return nil, true
		}
		return known, false
	}
	msSyncStateMu.Unlock()

	// 内存基线为空（如进程重启后首次同步）：从本地 mediaserveritem 重建剧集指纹与季集快照，避免重启退化全量拉取。
	dbSnapshots, err := database.QueryMediaServerSeriesSnapshots(ctx, srv)
	if err != nil || len(dbSnapshots) == 0 {
		return nil, true
	}
	known := make(map[string]mediaserver.MediaSeriesSnapshot, len(dbSnapshots))
	rebuiltFPs := make(map[string]string, len(dbSnapshots))
	for itemID, snap := range dbSnapshots {
		if len(snap.SeasonInfo) > 0 && snap.SyncFingerprint != "" {
			known[itemID] = mediaserver.MediaSeriesSnapshot{
				Fingerprint: snap.SyncFingerprint,
				SeasonInfo:  snap.SeasonInfo,
			}
			rebuiltFPs[itemID] = snap.SyncFingerprint
		}
	}
	if len(known) == 0 {
		return nil, true
	}

	lastFullAt := loadPersistedServerReconcileTime(ctx, database, srv)
	msSyncStateMu.Lock()
	if cur := msSyncStates[key]; cur == nil || len(cur.fingerprints) == 0 {
		msSyncStates[key] = &msServerSyncState{
			lastFullReconcileAt: lastFullAt,
			fingerprints:        rebuiltFPs,
		}
	}
	msSyncStateMu.Unlock()

	if !skipPeriodic && (lastFullAt.IsZero() || time.Since(lastFullAt) >= reconcileInterval) {
		return nil, true
	}
	return known, false
}

func saveServerSyncState(ctx context.Context, database *db.DB, srvName string, items []mediaserver.MediaItem, reconciledFull bool) {
	srv := strings.TrimSpace(srvName)
	fps := make(map[string]string)
	for _, it := range items {
		if it.SyncFingerprint != "" && strings.TrimSpace(it.ItemID) != "" {
			fps[strings.TrimSpace(it.ItemID)] = it.SyncFingerprint
		}
	}
	now := time.Now()
	key := msServerSyncStateKey{database: database, server: srv}
	msSyncStateMu.Lock()
	st := msSyncStates[key]
	if st == nil {
		st = &msServerSyncState{}
		msSyncStates[key] = st
	}
	st.fingerprints = fps
	if reconciledFull {
		st.lastFullReconcileAt = now
	}
	msSyncStateMu.Unlock()

	if reconciledFull {
		persistServerReconcileTime(ctx, database, srv, now)
	}
}

func clearServerSyncState(ctx context.Context, database *db.DB, srvName string) {
	srv := strings.TrimSpace(srvName)
	if database == nil || srv == "" {
		return
	}
	key := msServerSyncStateKey{database: database, server: srv}
	msSyncStateMu.Lock()
	delete(msSyncStates, key)
	msSyncStateMu.Unlock()
	deletePersistedServerReconcileTime(ctx, database, srv)
}

func isMediaServerClientActive(msMgr *mediaserver.Manager, cli mediaserver.ServerClient) bool {
	if msMgr == nil || cli == nil {
		return false
	}
	rawName := cli.Config().Name
	if rawName != "" {
		cur, err := msMgr.GetClient(rawName)
		return err == nil && cur == cli
	}
	for _, c := range msMgr.ListClients() {
		if c == cli {
			return true
		}
	}
	return false
}

func doSyncAllMediaServersToDB(
	ctx context.Context,
	msMgr *mediaserver.Manager,
	database *db.DB,
	sysLog interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	},
	reconcileInterval time.Duration,
	forceFullReconcile bool,
) int {
	return doSyncAllMediaServersToDBWithConfig(ctx, msMgr, database, sysLog, mediaServerSyncOptions{
		reconcileInterval:  reconcileInterval,
		forceFullReconcile: forceFullReconcile,
	})
}

func doSyncAllMediaServersToDBWithConfig(
	ctx context.Context,
	msMgr *mediaserver.Manager,
	database *db.DB,
	sysLog interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	},
	opts mediaServerSyncOptions,
) int {
	if msMgr == nil || database == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return 0
	}
	msFullSyncMu.Lock()
	defer msFullSyncMu.Unlock()
	syncMediaServerVariantPathMatcher(ctx, database)

	clients := msMgr.ListAutomationClients()
	type syncTarget struct {
		cli     mediaserver.ServerClient
		syncer  mediaserver.MediaLibrarySyncer
		srvName string
	}
	targets := make([]syncTarget, 0, len(clients))
	for _, cli := range clients {
		syncer, ok := cli.(mediaserver.MediaLibrarySyncer)
		if !ok {
			continue
		}
		targets = append(targets, syncTarget{
			cli:     cli,
			syncer:  syncer,
			srvName: strings.TrimSpace(cli.Config().Name),
		})
	}
	if len(targets) == 0 {
		return 0
	}

	perServerTimeout := opts.perServerTimeout
	if perServerTimeout <= 0 {
		perServerTimeout = defaultMediaServerPerServerSyncTimeout
	}
	maxConcurrency := opts.maxConcurrency
	if maxConcurrency <= 0 {
		maxConcurrency = defaultMediaServerSyncConcurrency
	}
	if len(targets) < maxConcurrency {
		maxConcurrency = len(targets)
	}

	var (
		dbWriteMu         sync.Mutex
		totalSynced       int
		totalPruned       int64
		syncedServers     int
		failedServers     int
		removedDuringSync bool
		wg                sync.WaitGroup
		sem               = make(chan struct{}, maxConcurrency)
	)

	syncOne := func(target syncTarget) {
		// 为每台服务器派生独立超时子上下文：单台超时/慢响应仅取消自身，不连坐其他服；父 ctx 关闭时仍能优雅取消。
		srvCtx, srvCancel := context.WithTimeout(ctx, perServerTimeout)
		defer srvCancel()

		var (
			items          []mediaserver.MediaItem
			err            error
			isIncremental  bool
			reconciledFull bool
		)
		if incSyncer, hasInc := target.cli.(mediaserver.IncrementalMediaLibrarySyncer); hasInc {
			isIncremental = true
			known, forceFull := getServerSyncSnapshot(srvCtx, database, target.srvName, opts.reconcileInterval, opts.forceFullReconcile)
			reconciledFull = forceFull
			items, err = incSyncer.ListAllMediaItemsIncremental(srvCtx, known, forceFull)
		} else {
			items, err = target.syncer.ListAllMediaItemsWithSeasons(srvCtx)
		}
		if err != nil {
			// 上游报错/超时严格 Fail-Closed：保留既有快照不做清空或裁剪
			dbWriteMu.Lock()
			failedServers++
			dbWriteMu.Unlock()
			if sysLog != nil {
				sysLog.WarnContext(ctx, "同步媒体服务器条目失败", "server", target.srvName, "error", err.Error())
			}
			return
		}

		// 串行化各台服务器落库与裁剪阶段，避免 SQLite 写锁竞争同时保持网络拉取阶段高并发。
		dbWriteMu.Lock()
		defer dbWriteMu.Unlock()

		if ctx.Err() != nil {
			failedServers++
			return
		}
		// 落库前二次核验实例是否仍注册且未被热更新替换/停用，防止在途同步复活已注销服务器快照
		if !isMediaServerClientActive(msMgr, target.cli) {
			removedDuringSync = true
			clearServerSyncState(ctx, database, target.srvName)
			return
		}
		if len(items) == 0 {
			// 请求 200 成功且明确返回空库：清空该服增量指纹与陈旧快照行
			syncedServers++
			if isIncremental {
				saveServerSyncState(ctx, database, target.srvName, nil, true)
			}
			if pruned, perr := database.PruneMediaServerItemsForServer(ctx, target.srvName, nil); perr != nil {
				if sysLog != nil {
					sysLog.WarnContext(ctx, "清理空媒体服务器残留快照失败", "server", target.srvName, "error", perr.Error())
				}
			} else {
				totalPruned += pruned
			}
			return
		}
		rows := convertMediaItemsToDBRows(items)
		if uerr := database.UpsertMediaServerItems(ctx, rows); uerr != nil {
			failedServers++
			if sysLog != nil {
				sysLog.WarnContext(ctx, "写入 mediaserveritem 失败", "server", target.srvName, "error", uerr.Error())
			}
			return
		}
		syncedServers++
		if isIncremental {
			saveServerSyncState(ctx, database, target.srvName, items, reconciledFull)
		}
		totalSynced += len(rows)

		keepIDs := make([]string, 0, len(rows))
		for _, r := range rows {
			if id := strings.TrimSpace(r.ItemID); id != "" {
				keepIDs = append(keepIDs, id)
			}
		}
		if pruned, perr := database.PruneMediaServerItemsForServer(ctx, target.srvName, keepIDs); perr != nil {
			if sysLog != nil {
				sysLog.WarnContext(ctx, "清理已删除媒体服务器条目快照失败", "server", target.srvName, "error", perr.Error())
			}
		} else {
			totalPruned += pruned
		}
	}

	if maxConcurrency == 1 || len(targets) == 1 {
		for _, target := range targets {
			if ctx.Err() != nil {
				break
			}
			syncOne(target)
		}
	} else {
		for _, target := range targets {
			t := target
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
				syncOne(t)
			}()
		}
		wg.Wait()
	}

	// 清理停用服前重新读取当前活跃服务器列表，防止长耗时同步期间新添加的服务器被陈旧快照误删；
	// 若全部媒体服务器已在同步期间被删除/停用（activeServers 为空），则执行整表清空防止在途回写残留幽灵快照。
	if syncedServers > 0 || removedDuringSync {
		msMgr.InvalidatePresenceCache()
		latestClients := msMgr.ListAutomationClients()
		activeServers := make([]string, 0, len(latestClients))
		for _, cli := range latestClients {
			if cli == nil {
				continue
			}
			if name := strings.TrimSpace(cli.Config().Name); name != "" {
				activeServers = append(activeServers, name)
			}
		}
		if len(activeServers) > 0 {
			pruneServerSyncStates(ctx, database, activeServers)
			if prunedSrv, perr := database.PruneRemovedMediaServers(ctx, activeServers); perr != nil {
				if sysLog != nil {
					sysLog.WarnContext(ctx, "清理停用媒体服务器残留快照失败", "error", perr.Error())
				}
			} else {
				totalPruned += prunedSrv
			}
		} else {
			clearAllServerSyncStates(ctx, database)
			if cleared, cerr := database.ClearMediaServerItems(ctx); cerr != nil {
				if sysLog != nil {
					sysLog.WarnContext(ctx, "清空已停用全部媒体服务器残留快照失败", "error", cerr.Error())
				}
			} else {
				totalPruned += cleared
			}
		}
	}
	if (totalSynced > 0 || totalPruned > 0) && sysLog != nil {
		sysLog.InfoContext(ctx, "媒体服务器全库条目同步完成",
			"synced_servers", syncedServers,
			"failed_servers", failedServers,
			"synced_items", totalSynced,
			"pruned_items", totalPruned,
		)
	}
	return totalSynced
}

func convertMediaItemsToDBRows(items []mediaserver.MediaItem) []db.MediaServerItemRow {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	rows := make([]db.MediaServerItemRow, 0, len(items))
	for _, it := range items {
		rows = append(rows, db.MediaServerItemRow{
			Server:        it.Server,
			Library:       it.LibraryID,
			ItemID:        it.ItemID,
			ItemType:      it.ItemType,
			Title:         it.Title,
			OriginalTitle: it.OriginalTitle,
			Year:          it.Year,
			TMDBID:        it.TMDBID,
			IMDBID:        it.IMDBID,
			TVDBID:        it.TVDBID,
			Path:          it.Path,
			SeasonInfo:    it.SeasonInfo,
			Note:          mediaserver.BuildMediaItemNoteJSON(it),
			LstModDate:    nowStr,
		})
	}
	return rows
}

func mergeSeasonMapInto(dst, src map[int][]int) {
	if dst == nil || len(src) == 0 {
		return
	}
	for s, eps := range src {
		if len(eps) == 0 {
			continue
		}
		set := make(map[int]struct{}, len(dst[s])+len(eps))
		for _, e := range dst[s] {
			if e > 0 {
				set[e] = struct{}{}
			}
		}
		for _, e := range eps {
			if e > 0 {
				set[e] = struct{}{}
			}
		}
		merged := make([]int, 0, len(set))
		for e := range set {
			merged = append(merged, e)
		}
		sort.Ints(merged)
		dst[s] = merged
	}
}
