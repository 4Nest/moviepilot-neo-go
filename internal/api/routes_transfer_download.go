package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

// downloadAddLockEntry 与 sharedDownloadAddLocker 为 (downloader, hash) 维度提供进程内并发互斥锁，
// 防止 Web API (handleAddDownload) 与 MCP (mcpDownloadAdapter.Add) 对同一种子并发双提交时
// 双写 downloadhistory 与重复广播 EventDownloadAdded。
type downloadAddLockEntry struct {
	mu   sync.Mutex
	refs int
}

type downloadAddKeyLocker struct {
	mu      sync.Mutex
	entries map[string]*downloadAddLockEntry
}

var sharedDownloadAddLocker = &downloadAddKeyLocker{
	entries: make(map[string]*downloadAddLockEntry),
}

func normalizeDownloadAddLockKeys(downloaderName string, hashes []string) []string {
	dl := strings.ToLower(strings.TrimSpace(downloaderName))
	seen := make(map[string]struct{}, len(hashes))
	keys := make([]string, 0, len(hashes))
	for _, raw := range hashes {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		k := dl + "\x00" + h
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// LockAll 按字典序获取一组 (downloader, hash) 的并发互斥锁，返回幂等释放函数与已锁定键集合。
func (l *downloadAddKeyLocker) LockAll(downloaderName string, hashes ...string) (func(), map[string]struct{}) {
	keys := normalizeDownloadAddLockKeys(downloaderName, hashes)
	if len(keys) == 0 {
		return func() {}, nil
	}
	entries := make([]*downloadAddLockEntry, len(keys))
	l.mu.Lock()
	for i, k := range keys {
		e, ok := l.entries[k]
		if !ok {
			e = &downloadAddLockEntry{}
			l.entries[k] = e
		}
		e.refs++
		entries[i] = e
	}
	l.mu.Unlock()

	for _, e := range entries {
		e.mu.Lock()
	}
	lockedSet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		lockedSet[k] = struct{}{}
	}
	var once sync.Once
	unlock := func() {
		once.Do(func() {
			for i := len(entries) - 1; i >= 0; i-- {
				entries[i].mu.Unlock()
			}
			l.mu.Lock()
			for i, k := range keys {
				e := entries[i]
				e.refs--
				if e.refs <= 0 && l.entries[k] == e {
					delete(l.entries, k)
				}
			}
			l.mu.Unlock()
		})
	}
	return unlock, lockedSet
}

// hasExistingDownloadHistoryLocked 必须在持有 (downloader, hash) 锁期间调用，
// 统一查重同 hash 的 downloadhistory（不再仅限 AlreadyExists==true 分支），避免并发双写历史与双发通知。
func hasExistingDownloadHistoryLocked(
	ctx context.Context,
	database *db.DB,
	dlName string,
	alreadyExists bool,
	hashes ...string,
) bool {
	if database == nil {
		return false
	}
	var uniq []string
	seen := make(map[string]struct{}, len(hashes))
	for _, raw := range hashes {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		uniq = append(uniq, h)
	}
	if len(uniq) == 0 {
		return false
	}
	existingHist, err := database.GetDownloadHistoryByHashes(ctx, uniq)
	if err != nil || len(existingHist) == 0 {
		return false
	}
	normDL := strings.ToLower(strings.TrimSpace(dlName))
	for _, h := range uniq {
		row, found := existingHist[h]
		if !found {
			continue
		}
		if alreadyExists {
			return true
		}
		rowDL := strings.ToLower(strings.TrimSpace(row.Downloader))
		if rowDL == "" || normDL == "" || rowDL == normDL {
			return true
		}
	}
	return false
}

func (s *Server) registerTransferAndDownloadRoutes() {
	// /api/v1/download/*
	s.mux.HandleFunc("GET /api/v1/download", s.RequireAdmin(s.handleListDownloads))
	s.mux.HandleFunc("GET /api/v1/download/{$}", s.RequireAdmin(s.handleListDownloads))
	s.mux.HandleFunc("POST /api/v1/download", s.RequireAdmin(s.handleAddDownload))
	s.mux.HandleFunc("POST /api/v1/download/{$}", s.RequireAdmin(s.handleAddDownload))
	s.mux.HandleFunc("POST /api/v1/download/add", s.RequireAdmin(s.handleAddDownload))
	s.mux.HandleFunc("GET /api/v1/download/clients", s.RequireAdmin(s.handleDownloadClients))
	s.mux.HandleFunc("GET /api/v1/download/paths", s.RequireAdmin(s.handleDownloadPaths))
	s.mux.HandleFunc("GET /api/v1/download/test", s.RequireAdmin(s.handleTestDownloadClient))
	s.mux.HandleFunc("GET /api/v1/download/start/{hash}", s.RequireAdmin(s.handleStartDownload))
	s.mux.HandleFunc("GET /api/v1/download/stop/{hash}", s.RequireAdmin(s.handleStopDownload))
	s.mux.HandleFunc("DELETE /api/v1/download/{hash}", s.RequireAdmin(s.handleDeleteDownload))

	// /api/v1/transfer/*
	s.mux.HandleFunc("POST /api/v1/transfer/manual", s.RequireAdmin(s.handleManualTransfer))
	s.mux.HandleFunc("GET /api/v1/transfer/queue", s.RequireAdmin(s.handleTransferQueue))
	s.mux.HandleFunc("POST /api/v1/transfer/queue/force-upload", s.RequireAdmin(s.handleTransferQueueForceUpload))
	s.mux.HandleFunc("POST /api/v1/transfer/queue/cancel", s.RequireAdmin(s.handleTransferQueueCancel))
	// 同时兼容老 MP 下载完成回调 GET /api/v1/transfer/now?token=<API_TOKEN> 与现代前端 POST 触发
	s.mux.HandleFunc("GET /api/v1/transfer/now", s.RequireAdmin(s.handleTransferNow))
	s.mux.HandleFunc("POST /api/v1/transfer/now", s.RequireAdmin(s.handleTransferNow))
	s.mux.HandleFunc("GET /api/v1/transfer/name", s.RequireAdmin(s.handleTransferNamePreview))
	s.mux.HandleFunc("POST /api/v1/transfer/name", s.RequireAdmin(s.handleTransferNamePreview))

	// /api/v1/cloud115/upload-policy（115 秒传与上传策略配置）
	s.mux.HandleFunc("GET /api/v1/cloud115/upload-policy", s.RequireAdmin(s.handleGetCloud115UploadPolicy))
	s.mux.HandleFunc("PUT /api/v1/cloud115/upload-policy", s.RequireAdmin(s.handleSaveCloud115UploadPolicy))
	s.mux.HandleFunc("POST /api/v1/cloud115/upload-policy", s.RequireAdmin(s.handleSaveCloud115UploadPolicy))

	// /api/v1/history/*
	s.mux.HandleFunc("GET /api/v1/history/transfer", s.RequireAdmin(s.handleHistoryTransferList))
	s.mux.HandleFunc("DELETE /api/v1/history/transfer", s.RequireAdmin(s.handleHistoryTransferDelete))
	s.mux.HandleFunc("DELETE /api/v1/history/empty/transfer", s.RequireAdmin(s.handleHistoryTransferEmpty))
	s.mux.HandleFunc("GET /api/v1/history/download", s.RequireAdmin(s.handleHistoryDownloadList))
	s.mux.HandleFunc("DELETE /api/v1/history/download", s.RequireAdmin(s.handleHistoryDownloadDelete))

	// /api/v1/storage/*
	s.mux.HandleFunc("POST /api/v1/storage/list", s.RequireAdmin(s.handleStorageList))
	s.mux.HandleFunc("POST /api/v1/storage/mkdir", s.RequireAdmin(s.handleStorageMkdir))
	s.mux.HandleFunc("POST /api/v1/storage/delete", s.RequireAdmin(s.handleStorageDelete))
	s.mux.HandleFunc("POST /api/v1/storage/rename", s.RequireAdmin(s.handleStorageRename))
	s.mux.HandleFunc("POST /api/v1/storage/move", s.RequireAdmin(s.handleStorageMove))
	s.mux.HandleFunc("GET /api/v1/storage/usage/{name}", s.RequireAdmin(s.handleStorageUsage))

	// /api/v1/mediaserver/*
	s.mux.HandleFunc("GET /api/v1/mediaserver/exists", s.RequireUser(s.handleMediaServerExists))
	s.mux.HandleFunc("POST /api/v1/mediaserver/exists_batch", s.RequireUser(s.handleMediaServerExistsBatch))
	s.mux.HandleFunc("GET /api/v1/mediaserver/play/{itemid}", s.RequireUser(s.handleMediaServerPlayURL))
	s.mux.HandleFunc("GET /api/v1/mediaserver/latest", s.RequireUser(s.handleMediaServerLatest))
	s.mux.HandleFunc("GET /api/v1/mediaserver/playing", s.RequireUser(s.handleMediaServerPlaying))
	s.mux.HandleFunc("GET /api/v1/mediaserver/library", s.RequireUser(s.handleMediaServerLibrary))
	s.mux.HandleFunc("GET /api/v1/mediaserver/image/{item_id}", s.RequireResourceUser(s.handleMediaServerImageProxy))
	s.mux.HandleFunc("POST /api/v1/mediaserver/refresh", s.RequireAdmin(s.handleMediaServerRefresh))
}

// ==================== /api/v1/download/* ====================

type downloadMediaOverlay struct {
	TMDBID        int
	Type          string
	Title         string
	Year          string
	Season        string
	Episode       string
	SeasonEpisode string
	Poster        string
	Backdrop      string
	SiteName      string
}

type downloadPosterCacheEntry struct {
	poster   string
	backdrop string
	found    bool // true 表示上游正常返回（即使海报为空也已查过）；false 表示上游失败/退避负缓存
}

type downloadRecogCacheEntry struct {
	overlay *downloadMediaOverlay
	found   bool // true 表示识别命中有效结果；false 表示失败或无结果退避负缓存
}

const (
	downloadOverlayHitTTL         = 30 * time.Minute
	downloadOverlayNegTTL         = 5 * time.Minute
	downloadOverlayBackfillMaxCon = 4
	downloadOverlayBackfillMaxQ   = 64
	downloadOverlayFallbackCap    = 512
)

func (s *Server) initDownloadBackfill() {
	s.dlBackfillInitOnce.Do(func() {
		s.dlBackfillSem = make(chan struct{}, downloadOverlayBackfillMaxCon)
		s.dlBackfillDone = make(chan struct{})
		s.dlBackfillQueued = make(map[string]struct{})
	})
}

// CloseDownloadBackfill 停止并等待下载列表后台海报/识别回填协程退出，防止测试或关闭阶段竞态。
func (s *Server) CloseDownloadBackfill() {
	_ = s.CloseDownloadBackfillContext(context.Background())
}

// CloseDownloadBackfillContext 停止接收新的下载列表后台回填任务，立即取消在途回填并等待其退出，
// 同时尊重调用方停机超时上下文 ctx（幂等，可安全重复调用）。
func (s *Server) CloseDownloadBackfillContext(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.initDownloadBackfill()
	s.dlBackfillMu.Lock()
	s.dlBackfillClosed.Store(true)
	s.dlBackfillMu.Unlock()
	s.dlBackfillCloseOnce.Do(func() {
		close(s.dlBackfillDone)
	})

	done := make(chan struct{})
	go func() {
		s.dlBackfillWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) initBackgroundTransfers() {
	s.bgTransferInitOnce.Do(func() {
		s.bgTransferCtx, s.bgTransferCancel = context.WithCancel(context.Background())
		s.bgTransferDrainCh = make(chan struct{})
	})
}

// SetBackgroundTransferGraceTimeout 设置后台批量整理停机宽限等待上限（零值按 ctx 剩余预算自动切分）。
func (s *Server) SetBackgroundTransferGraceTimeout(d time.Duration) {
	if s == nil {
		return
	}
	s.bgTransferMu.Lock()
	s.bgTransferGrace = d
	s.bgTransferMu.Unlock()
}

func (s *Server) tryBeginBackgroundTransfer() (context.Context, <-chan struct{}, bool) {
	s.initBackgroundTransfers()
	s.bgTransferMu.Lock()
	if s.bgTransferClosed {
		s.bgTransferMu.Unlock()
		return nil, nil, false
	}
	s.bgTransferWG.Add(1)
	ctx := s.bgTransferCtx
	drainCh := s.bgTransferDrainCh
	s.bgTransferMu.Unlock()
	return ctx, drainCh, true
}

func computeAPIShutdownGrace(ctx context.Context, limit time.Duration, fallback time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0
		}
		grace := rem * 60 / 100
		if grace <= 0 {
			grace = rem / 2
		}
		if limit > 0 && grace > limit {
			grace = limit
		}
		return grace
	}
	if limit > 0 {
		return limit
	}
	return fallback
}

// CloseBackgroundTransfers 停止接收新的 background=true 后台批量整理任务，
// 在宽限窗口内等待在途批次的当前整理项安全落盘并跳过未开始排队项，宽限超时后强制取消并等待收尾退出。
func (s *Server) CloseBackgroundTransfers(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.initBackgroundTransfers()

	s.bgTransferMu.Lock()
	if !s.bgTransferClosed {
		s.bgTransferClosed = true
		close(s.bgTransferDrainCh)
	}
	graceLimit := s.bgTransferGrace
	s.bgTransferMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.bgTransferWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.bgTransferCancel()
		return nil
	default:
	}

	grace := computeAPIShutdownGrace(ctx, graceLimit, 2*time.Second)
	if grace > 0 {
		timer := time.NewTimer(grace)
		select {
		case <-done:
			timer.Stop()
			s.bgTransferCancel()
			return nil
		case <-ctx.Done():
			timer.Stop()
			s.bgTransferCancel()
			return ctx.Err()
		case <-timer.C:
		}
	}

	s.bgTransferCancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) getDownloadOverlayCache(key string) (any, bool) {
	if s.deps.Cache != nil {
		return s.deps.Cache.Get(key)
	}
	now := time.Now()
	s.dlFallbackCacheMu.RLock()
	item, ok := s.dlFallbackCache[key]
	s.dlFallbackCacheMu.RUnlock()
	if !ok {
		return nil, false
	}
	if now.After(item.expiresAt) {
		s.dlFallbackCacheMu.Lock()
		if cur, exists := s.dlFallbackCache[key]; exists && now.After(cur.expiresAt) {
			delete(s.dlFallbackCache, key)
		}
		s.dlFallbackCacheMu.Unlock()
		return nil, false
	}
	return item.val, true
}

func (s *Server) setDownloadOverlayCache(key string, val any, ttl time.Duration) {
	if s.deps.Cache != nil {
		s.deps.Cache.Set(key, val, ttl)
		return
	}
	now := time.Now()
	s.dlFallbackCacheMu.Lock()
	if s.dlFallbackCache == nil {
		s.dlFallbackCache = make(map[string]dlFallbackCacheItem)
	}
	if len(s.dlFallbackCache) >= downloadOverlayFallbackCap {
		for k, it := range s.dlFallbackCache {
			if now.After(it.expiresAt) {
				delete(s.dlFallbackCache, k)
			}
		}
		if len(s.dlFallbackCache) >= downloadOverlayFallbackCap {
			clear(s.dlFallbackCache)
		}
	}
	s.dlFallbackCache[key] = dlFallbackCacheItem{
		val:       val,
		expiresAt: now.Add(ttl),
	}
	s.dlFallbackCacheMu.Unlock()
}

func downloadPosterCacheKey(mediaType string, tmdbID int) string {
	normType := string(domain.NormalizeMediaType(mediaType))
	if normType == "" {
		normType = strings.TrimSpace(mediaType)
	}
	return fmt.Sprintf("dl_poster:%s:%d", normType, tmdbID)
}

func (s *Server) enqueueDownloadBackfill(taskKey string, fn func(ctx context.Context)) {
	if s.dlBackfillClosed.Load() || taskKey == "" || fn == nil {
		return
	}
	s.initDownloadBackfill()

	s.dlBackfillMu.Lock()
	if s.dlBackfillClosed.Load() {
		s.dlBackfillMu.Unlock()
		return
	}
	if _, exists := s.dlBackfillQueued[taskKey]; exists {
		s.dlBackfillMu.Unlock()
		return
	}
	if len(s.dlBackfillQueued) >= downloadOverlayBackfillMaxQ {
		s.dlBackfillMu.Unlock()
		return
	}
	s.dlBackfillQueued[taskKey] = struct{}{}
	s.dlBackfillWG.Add(1)
	s.dlBackfillMu.Unlock()

	go func() {
		defer s.dlBackfillWG.Done()
		defer func() {
			s.dlBackfillMu.Lock()
			delete(s.dlBackfillQueued, taskKey)
			s.dlBackfillMu.Unlock()
		}()
		defer func() {
			_ = recover()
		}()

		select {
		case s.dlBackfillSem <- struct{}{}:
			defer func() { <-s.dlBackfillSem }()
		case <-s.dlBackfillDone:
			return
		}
		if s.dlBackfillClosed.Load() {
			return
		}

		bgCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		doneCh := make(chan struct{})
		defer close(doneCh)
		go func() {
			select {
			case <-s.dlBackfillDone:
				cancel()
			case <-doneCh:
			}
		}()

		fn(bgCtx)
	}()
}

func (s *Server) fetchDownloadPoster(ctx context.Context, h db.DownloadHistoryRow) (string, string) {
	if s.deps.Metadata == nil || h.TMDBID <= 0 {
		return "", ""
	}
	cacheKey := downloadPosterCacheKey(h.Type, h.TMDBID)
	if cached, hit := s.getDownloadOverlayCache(cacheKey); hit {
		if entry, ok := cached.(downloadPosterCacheEntry); ok {
			return entry.poster, entry.backdrop
		}
	}

	val, _, _ := s.dlPosterGroup.Do(cacheKey, func() (any, error) {
		if cached, hit := s.getDownloadOverlayCache(cacheKey); hit {
			if entry, ok := cached.(downloadPosterCacheEntry); ok {
				return entry, nil
			}
		}

		qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
			TMDBID:    h.TMDBID,
			MediaType: domain.NormalizeMediaType(h.Type),
		})
		cancel()

		if err == nil && res != nil && res.Media != nil {
			poster := strings.TrimSpace(res.Media.PosterPath)
			backdrop := strings.TrimSpace(res.Media.BackdropPath)
			if backdrop == "" {
				backdrop = poster
			}
			if poster == "" && backdrop != "" {
				poster = backdrop
			}
			entry := downloadPosterCacheEntry{
				poster:   poster,
				backdrop: backdrop,
				found:    true,
			}
			s.setDownloadOverlayCache(cacheKey, entry, downloadOverlayHitTTL)
			if poster != "" && s.deps.DB != nil && h.ID > 0 {
				_ = s.deps.DB.UpdateDownloadHistoryImages(ctx, h.ID, backdrop, poster)
			}
			return entry, nil
		}

		entry := downloadPosterCacheEntry{found: false}
		s.setDownloadOverlayCache(cacheKey, entry, downloadOverlayNegTTL)
		return entry, nil
	})

	if entry, ok := val.(downloadPosterCacheEntry); ok {
		return entry.poster, entry.backdrop
	}
	return "", ""
}

func (s *Server) resolveDownloadHistorySeasonEpisodes(ctx context.Context, dlName, normHash, torrentName string, h db.DownloadHistoryRow) (string, string) {
	seasonStr := strings.TrimSpace(h.Seasons)
	epStr := strings.TrimSpace(h.Episodes)
	isTV := domain.NormalizeMediaType(h.Type) == domain.MediaTypeTV || seasonStr != ""
	if !isTV || epStr != "" {
		return seasonStr, epStr
	}

	// 回退 1：从存量历史的种子名+副标题重新词法解析集号（修复历史订阅漏落盘 episodes）
	candTitle := strings.TrimSpace(h.TorrentName)
	if candTitle == "" {
		candTitle = strings.TrimSpace(torrentName)
	}
	if candTitle != "" && s.deps.Recognizer != nil {
		if pm, perr := s.deps.Recognizer.Parse(ctx, candTitle, h.TorrentDescription, nil, false); perr == nil && pm != nil {
			pS, pE := formatParsedSeasonEpisodes(pm)
			if seasonStr == "" && pS != "" {
				seasonStr = pS
			}
			if pE != "" {
				epStr = pE
			}
		}
	}
	// 回退 2：对裸季号（如 `S01`）活跃下载任务，查询下载器内选中的视频文件清单实时推导精确集号（带 5 分钟缓存）
	if epStr == "" && dlName != "" && normHash != "" {
		fS, fE := s.inferSeasonEpisodesFromDownloaderFiles(ctx, dlName, normHash, seasonStr)
		if seasonStr == "" && fS != "" {
			seasonStr = fS
		}
		if fE != "" {
			epStr = fE
		}
	}
	// 补全成功后回写 downloadhistory，后续刷新零额外开销
	if epStr != "" && s.deps.DB != nil && h.ID > 0 {
		_ = s.deps.DB.UpdateDownloadHistorySeasonEpisodes(ctx, h.ID, seasonStr, epStr)
	}
	return seasonStr, epStr
}

func (s *Server) buildDownloadHistoryOverlay(ctx context.Context, dlName, normHash, torrentName string, h db.DownloadHistoryRow, asyncPoster bool) *downloadMediaOverlay {
	poster := strings.TrimSpace(h.Poster)
	backdrop := strings.TrimSpace(h.Image)
	if poster == "" && backdrop != "" {
		poster = backdrop
	}
	// 存量历史记录若缺海报且有 TMDBID，先查内存缓存（含负缓存退避），未命中时按同步/异步模式回源补齐
	if poster == "" && h.TMDBID > 0 && s.deps.Metadata != nil {
		cacheKey := downloadPosterCacheKey(h.Type, h.TMDBID)
		if cached, hit := s.getDownloadOverlayCache(cacheKey); hit {
			if entry, ok := cached.(downloadPosterCacheEntry); ok {
				poster = entry.poster
				backdrop = entry.backdrop
				if poster == "" && backdrop != "" {
					poster = backdrop
				}
			}
		} else if asyncPoster {
			hCopy := h
			s.enqueueDownloadBackfill(cacheKey, func(bgCtx context.Context) {
				_, _ = s.fetchDownloadPoster(bgCtx, hCopy)
			})
		} else {
			poster, backdrop = s.fetchDownloadPoster(ctx, h)
		}
	}

	seasonStr, epStr := s.resolveDownloadHistorySeasonEpisodes(ctx, dlName, normHash, torrentName, h)
	se := strings.TrimSpace(seasonStr + " " + epStr)
	return &downloadMediaOverlay{
		TMDBID:        h.TMDBID,
		Type:          h.Type,
		Title:         h.Title,
		Year:          h.Year,
		Season:        seasonStr,
		Episode:       epStr,
		SeasonEpisode: se,
		Poster:        poster,
		Backdrop:      backdrop,
		SiteName:      h.TorrentSite,
	}
}

func (s *Server) fetchDownloadRecog(ctx context.Context, dlName, normHash, torrentName string) *downloadMediaOverlay {
	if strings.TrimSpace(torrentName) == "" {
		return nil
	}
	cacheKey := "dl_recog:" + normHash
	if normHash != "" {
		if cached, hit := s.getDownloadOverlayCache(cacheKey); hit {
			if entry, ok := cached.(downloadRecogCacheEntry); ok {
				return entry.overlay
			}
		}
	}

	flightKey := cacheKey
	if normHash == "" {
		flightKey = "dl_recog_name:" + strings.TrimSpace(torrentName)
	}
	val, _, _ := s.dlRecogGroup.Do(flightKey, func() (any, error) {
		if normHash != "" {
			if cached, hit := s.getDownloadOverlayCache(cacheKey); hit {
				if entry, ok := cached.(downloadRecogCacheEntry); ok {
					return entry, nil
				}
			}
		}

		var parsed *domain.ParsedMedia
		var media *domain.MediaInfo
		if s.deps.MediaChain != nil {
			qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			parsed, media, _ = s.deps.MediaChain.Recognize(qCtx, torrentName, "", nil, false)
			cancel()
		} else if s.deps.Recognizer != nil {
			parsed, _ = s.deps.Recognizer.Parse(ctx, torrentName, "", nil, false)
		}
		seasonStr, epStr := formatParsedSeasonEpisodes(parsed)
		var ov *downloadMediaOverlay
		if media != nil && strings.TrimSpace(media.Title) != "" {
			if media.Type == domain.MediaTypeTV && epStr == "" && dlName != "" && normHash != "" {
				if fS, fE := s.inferSeasonEpisodesFromDownloaderFiles(ctx, dlName, normHash, seasonStr); fE != "" {
					if seasonStr == "" && fS != "" {
						seasonStr = fS
					}
					epStr = fE
				}
			}
			ov = &downloadMediaOverlay{
				TMDBID:        media.TMDBID,
				Type:          string(media.Type),
				Title:         media.Title,
				Year:          media.Year,
				Season:        seasonStr,
				Episode:       epStr,
				SeasonEpisode: strings.TrimSpace(seasonStr + " " + epStr),
				Poster:        strings.TrimSpace(media.PosterPath),
				Backdrop:      strings.TrimSpace(media.BackdropPath),
			}
		} else if parsed != nil && strings.TrimSpace(parsed.Title) != "" {
			if parsed.Type == domain.MediaTypeTV && epStr == "" && dlName != "" && normHash != "" {
				if fS, fE := s.inferSeasonEpisodesFromDownloaderFiles(ctx, dlName, normHash, seasonStr); fE != "" {
					if seasonStr == "" && fS != "" {
						seasonStr = fS
					}
					epStr = fE
				}
			}
			ov = &downloadMediaOverlay{
				Type:          string(parsed.Type),
				Title:         parsed.Title,
				Year:          parsed.Year,
				Season:        seasonStr,
				Episode:       epStr,
				SeasonEpisode: strings.TrimSpace(seasonStr + " " + epStr),
			}
		}

		entry := downloadRecogCacheEntry{
			overlay: ov,
			found:   ov != nil,
		}
		if normHash != "" {
			ttl := downloadOverlayHitTTL
			if !entry.found {
				ttl = downloadOverlayNegTTL
			}
			s.setDownloadOverlayCache(cacheKey, entry, ttl)
		}
		return entry, nil
	})

	if entry, ok := val.(downloadRecogCacheEntry); ok {
		return entry.overlay
	}
	return nil
}

func (s *Server) buildLocalDownloadRecogOverlay(ctx context.Context, torrentName string) *downloadMediaOverlay {
	if s.deps.Recognizer == nil || strings.TrimSpace(torrentName) == "" {
		return nil
	}
	parsed, err := s.deps.Recognizer.Parse(ctx, torrentName, "", nil, false)
	if err != nil || parsed == nil || strings.TrimSpace(parsed.Title) == "" {
		return nil
	}
	seasonStr, epStr := formatParsedSeasonEpisodes(parsed)
	return &downloadMediaOverlay{
		Type:          string(parsed.Type),
		Title:         parsed.Title,
		Year:          parsed.Year,
		Season:        seasonStr,
		Episode:       epStr,
		SeasonEpisode: strings.TrimSpace(seasonStr + " " + epStr),
	}
}

func (s *Server) resolveDownloadMediaOverlayWithMode(ctx context.Context, dlName, hash, torrentName string, histMap map[string]db.DownloadHistoryRow, asyncRemote bool) *downloadMediaOverlay {
	normHash := strings.ToLower(strings.TrimSpace(hash))

	// 1. 优先复用 downloadhistory 真实记录（1:1 对齐老 Neo _attach_download_history）
	if h, ok := histMap[normHash]; ok {
		return s.buildDownloadHistoryOverlay(ctx, dlName, normHash, torrentName, h, asyncRemote)
	}

	// 2. 不在 downloadhistory（如用户手动加入下载器的外部任务）：按 hash 缓存 30 分钟即时识别媒体与海报
	cacheKey := "dl_recog:" + normHash
	if normHash != "" {
		if cached, hit := s.getDownloadOverlayCache(cacheKey); hit {
			if entry, ok := cached.(downloadRecogCacheEntry); ok {
				ov := entry.overlay
				if !entry.found || ov == nil {
					return nil
				}
				if domain.NormalizeMediaType(ov.Type) == domain.MediaTypeTV && ov.Episode == "" && dlName != "" {
					if fS, fE := s.inferSeasonEpisodesFromDownloaderFiles(ctx, dlName, normHash, ov.Season); fE != "" {
						cp := *ov
						if cp.Season == "" && fS != "" {
							cp.Season = fS
						}
						cp.Episode = fE
						cp.SeasonEpisode = strings.TrimSpace(cp.Season + " " + cp.Episode)
						s.setDownloadOverlayCache(cacheKey, downloadRecogCacheEntry{overlay: &cp, found: true}, downloadOverlayHitTTL)
						return &cp
					}
				}
				return ov
			}
		}
	}
	if strings.TrimSpace(torrentName) == "" {
		return nil
	}
	if asyncRemote && s.deps.MediaChain != nil && normHash != "" {
		s.enqueueDownloadBackfill(cacheKey, func(bgCtx context.Context) {
			_ = s.fetchDownloadRecog(bgCtx, dlName, normHash, torrentName)
		})
		return s.buildLocalDownloadRecogOverlay(ctx, torrentName)
	}
	return s.fetchDownloadRecog(ctx, dlName, normHash, torrentName)
}

func (s *Server) resolveDownloadMediaOverlay(ctx context.Context, dlName, hash, torrentName string, histMap map[string]db.DownloadHistoryRow) *downloadMediaOverlay {
	return s.resolveDownloadMediaOverlayWithMode(ctx, dlName, hash, torrentName, histMap, false)
}

func (s *Server) resolveDownloadMediaOverlayForList(ctx context.Context, dlName, hash, torrentName string, histMap map[string]db.DownloadHistoryRow) *downloadMediaOverlay {
	return s.resolveDownloadMediaOverlayWithMode(ctx, dlName, hash, torrentName, histMap, true)
}

var downloadOverlayVideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".ts": true, ".m2ts": true, ".avi": true,
	".mov": true, ".wmv": true, ".flv": true, ".webm": true, ".rmvb": true, ".m4v": true,
}

func formatParsedSeasonEpisodes(pm *domain.ParsedMedia) (string, string) {
	if pm == nil {
		return "", ""
	}
	seasonStr := ""
	if pm.BeginSeason != nil && *pm.BeginSeason > 0 {
		seasonStr = fmt.Sprintf("S%02d", *pm.BeginSeason)
	}
	var eps []int
	if len(pm.EpisodeList) > 0 {
		eps = pm.EpisodeList
	} else if pm.BeginEpisode != nil && *pm.BeginEpisode > 0 {
		b := *pm.BeginEpisode
		e := b
		if pm.EndEpisode != nil && *pm.EndEpisode >= b && *pm.EndEpisode-b <= 500 {
			e = *pm.EndEpisode
		}
		eps = make([]int, 0, e-b+1)
		for i := b; i <= e; i++ {
			eps = append(eps, i)
		}
	} else if pm.TotalEpisode > 0 && pm.TotalEpisode <= 500 {
		eps = make([]int, 0, pm.TotalEpisode)
		for i := 1; i <= pm.TotalEpisode; i++ {
			eps = append(eps, i)
		}
	}
	return seasonStr, chain.FormatEpisodesRange(eps)
}

func (s *Server) inferSeasonEpisodesFromDownloaderFiles(ctx context.Context, dlName, hash, knownSeason string) (string, string) {
	if s.deps.Downloader == nil || s.deps.Recognizer == nil || dlName == "" || hash == "" {
		return "", ""
	}
	cacheKey := "dl_files_se:" + dlName + ":" + strings.ToLower(strings.TrimSpace(hash))
	if s.deps.Cache != nil {
		if cached, hit := s.deps.Cache.Get(cacheKey); hit {
			if pair, ok := cached.([2]string); ok {
				return pair[0], pair[1]
			}
		}
	}
	drv, err := s.deps.Downloader.Get(dlName)
	if err != nil || drv == nil {
		return "", ""
	}
	qCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	files, ferr := drv.GetTorrentFiles(qCtx, hash)
	cancel()
	if ferr != nil || len(files) == 0 {
		if s.deps.Cache != nil {
			s.deps.Cache.Set(cacheKey, [2]string{"", ""}, 2*time.Minute)
		}
		return "", ""
	}

	var wantedVideos []downloader.TorrentFile
	var allVideos []downloader.TorrentFile
	for _, f := range files {
		ext := strings.ToLower(path.Ext(f.Name))
		if !downloadOverlayVideoExts[ext] {
			continue
		}
		low := strings.ToLower(f.Name)
		if strings.Contains(low, "/sample/") || strings.HasPrefix(strings.ToLower(path.Base(f.Name)), "sample") {
			continue
		}
		allVideos = append(allVideos, f)
		if f.Wanted {
			wantedVideos = append(wantedVideos, f)
		}
	}
	scanList := wantedVideos
	if len(scanList) == 0 {
		scanList = allVideos
	}
	if len(scanList) == 0 {
		if s.deps.Cache != nil {
			s.deps.Cache.Set(cacheKey, [2]string{"", ""}, 5*time.Minute)
		}
		return "", ""
	}

	wantSeasonNum := 0
	if ks := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(knownSeason)), "S"); ks != "" {
		wantSeasonNum, _ = strconv.Atoi(ks)
	}
	detectedSeasons := make(map[int]struct{})
	var eps []int
	for _, f := range scanList {
		pm, perr := s.deps.Recognizer.Parse(ctx, f.Name, "", nil, true)
		if perr != nil || pm == nil {
			continue
		}
		if pm.BeginSeason != nil && *pm.BeginSeason > 0 {
			if wantSeasonNum > 0 && *pm.BeginSeason != wantSeasonNum {
				continue
			}
			detectedSeasons[*pm.BeginSeason] = struct{}{}
		}
		if len(pm.EpisodeList) > 0 {
			eps = append(eps, pm.EpisodeList...)
		} else if pm.BeginEpisode != nil && *pm.BeginEpisode > 0 {
			b := *pm.BeginEpisode
			e := b
			if pm.EndEpisode != nil && *pm.EndEpisode >= b && *pm.EndEpisode-b <= 200 {
				e = *pm.EndEpisode
			}
			for i := b; i <= e; i++ {
				eps = append(eps, i)
			}
		}
	}
	outSeason := ""
	if len(detectedSeasons) == 1 {
		for sn := range detectedSeasons {
			outSeason = fmt.Sprintf("S%02d", sn)
		}
	}
	outEp := chain.FormatEpisodesRange(eps)
	if s.deps.Cache != nil {
		s.deps.Cache.Set(cacheKey, [2]string{outSeason, outEp}, 5*time.Minute)
	}
	return outSeason, outEp
}

type downloadInstanceError struct {
	Downloader string `json:"downloader"`
	Code       string `json:"code"`
	Message    string `json:"message"`
}

func truncateDownloadErrRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func classifyDownloadListError(dlName string, err error) downloadInstanceError {
	name := strings.TrimSpace(dlName)
	if name == "" {
		name = "默认下载器"
	}
	detail := truncateDownloadErrRunes(err.Error(), 240)
	switch {
	case errors.Is(err, downloader.ErrDownloaderNotFound):
		return downloadInstanceError{
			Downloader: name,
			Code:       "not_found",
			Message:    fmt.Sprintf("下载器「%s」不存在或未启用", name),
		}
	case errors.Is(err, downloader.ErrResponseTooLarge):
		return downloadInstanceError{
			Downloader: name,
			Code:       "response_too_large",
			Message:    fmt.Sprintf("下载器「%s」返回任务列表超过大小上限：%s", name, detail),
		}
	case errors.Is(err, downloader.ErrResponseDecode):
		return downloadInstanceError{
			Downloader: name,
			Code:       "decode_failed",
			Message:    fmt.Sprintf("下载器「%s」返回任务列表解析失败：%s", name, detail),
		}
	case errors.Is(err, context.DeadlineExceeded):
		return downloadInstanceError{
			Downloader: name,
			Code:       "timeout",
			Message:    fmt.Sprintf("下载器「%s」查询任务列表超时", name),
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return downloadInstanceError{
			Downloader: name,
			Code:       "timeout",
			Message:    fmt.Sprintf("下载器「%s」连接超时：%s", name, detail),
		}
	}
	var dErr *downloader.DriverError
	if errors.As(err, &dErr) {
		low := strings.ToLower(dErr.Message)
		switch {
		case dErr.StatusCode == http.StatusUnauthorized || dErr.StatusCode == http.StatusForbidden ||
			strings.Contains(low, "登录失败") || strings.Contains(low, "认证失败"):
			return downloadInstanceError{
				Downloader: name,
				Code:       "auth_failed",
				Message:    fmt.Sprintf("下载器「%s」认证失败：%s", name, detail),
			}
		case strings.Contains(low, "timeout") || strings.Contains(low, "deadline"):
			return downloadInstanceError{
				Downloader: name,
				Code:       "timeout",
				Message:    fmt.Sprintf("下载器「%s」请求超时：%s", name, detail),
			}
		case strings.Contains(low, "连接失败") || strings.Contains(low, "connection refused") || strings.Contains(low, "no such host"):
			return downloadInstanceError{
				Downloader: name,
				Code:       "connect_failed",
				Message:    fmt.Sprintf("下载器「%s」连接失败：%s", name, detail),
			}
		default:
			return downloadInstanceError{
				Downloader: name,
				Code:       "driver_error",
				Message:    fmt.Sprintf("下载器「%s」查询失败：%s", name, detail),
			}
		}
	}
	low := strings.ToLower(detail)
	if strings.Contains(low, "connection refused") || strings.Contains(low, "connect") || strings.Contains(low, "eof") {
		return downloadInstanceError{
			Downloader: name,
			Code:       "connect_failed",
			Message:    fmt.Sprintf("下载器「%s」网络异常：%s", name, detail),
		}
	}
	return downloadInstanceError{
		Downloader: name,
		Code:       "request_error",
		Message:    fmt.Sprintf("下载器「%s」查询失败：%s", name, detail),
	}
}

// encodeASCIISafeHeaderJSON 将结构体编码为纯 ASCII 合法 JSON（非 ASCII 字符转义为 \uXXXX），
// 确保满足 RFC 7230 HTTP 响应头字符集约束且前后端可直接 JSON.parse / json.Unmarshal。
func encodeASCIISafeHeaderJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw) + 32)
	for _, r := range string(raw) {
		switch {
		case r == '\r' || r == '\n':
			b.WriteByte(' ')
		case r >= 0x20 && r <= 0x7e:
			b.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			// 非 BMP 字符按 UTF-16 代理对编码，保持标准 JSON 兼容
			r1, r2 := encodeSurrogatePair(r)
			fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
		}
	}
	return b.String()
}

func encodeSurrogatePair(r rune) (rune, rune) {
	r -= 0x10000
	return 0xd800 + ((r >> 10) & 0x3ff), 0xdc00 + (r & 0x3ff)
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	if s.deps.Downloader == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	statusQuery := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	includeAllTags := parseBoolParam(r.URL.Query().Get("include_all_tags"))
	excludeTransferred := parseBoolParam(r.URL.Query().Get("exclude_transferred")) || statusQuery == "active"
	names := s.deps.Downloader.ListNames()
	if name != "" {
		names = []string{name}
	}
	type dlEntry struct {
		dlName string
		item   downloader.TorrentItem
	}
	entries := make([]dlEntry, 0)
	hashes := make([]string, 0)
	completedCandidateHashes := make([]string, 0)
	instanceErrors := make([]downloadInstanceError, 0)
	for _, n := range names {
		// 对齐老 Neo GET /api/v1/download/（DownloadChain.downloading）：
		// 默认仅返回带 TORRENT_TAG 的未完成任务（不混入其他系统如 nesutomediasys 的外部任务）；
		// ?status=active（或 ?exclude_transferred=true）返回未完成任务 + 已下完但尚未整理完成的待整理任务；
		// 显式传 ?include_all_tags=true 可查看下载器全部任务，?status=all|seeding|completed|paused 可筛选状态。
		var listFilter downloader.ListFilter
		if !includeAllTags {
			listFilter.Tags = s.deps.Downloader.RequiredTags()
		}
		if statusQuery != "" && statusQuery != "all" && statusQuery != "active" {
			listFilter.Status = statusQuery
		}
		items, err := s.deps.Downloader.ListTorrents(r.Context(), n, listFilter)
		if err != nil {
			instanceErrors = append(instanceErrors, classifyDownloadListError(n, err))
			continue
		}
		for _, t := range items {
			stLower := strings.ToLower(strings.TrimSpace(t.State))
			isDone := t.IsCompleted || t.Progress >= 100 || stLower == "seeding" || stLower == "completed"
			if statusQuery == "" || statusQuery == "downloading" {
				if isDone {
					continue
				}
			}
			if excludeTransferred && isDone {
				// 已打上「已整理」标签的保种任务直接隐藏，不污染下载管理
				if downloader.HasTransferredTag(t.Tags) {
					continue
				}
				if normHash := downloader.NormalizeHash(t.Hash); normHash != "" {
					completedCandidateHashes = append(completedCandidateHashes, normHash)
				}
			}
			entries = append(entries, dlEntry{dlName: n, item: t})
			if strings.TrimSpace(t.Hash) != "" {
				hashes = append(hashes, t.Hash)
			}
		}
	}

	// 单实例失败或全部目标实例均失败：不再静默返回 HTTP 200 []，返回明确错误与实例原因
	if len(names) > 0 && len(instanceErrors) == len(names) {
		msgs := make([]string, 0, len(instanceErrors))
		allTimeout := true
		for _, ie := range instanceErrors {
			msgs = append(msgs, ie.Message)
			if ie.Code != "timeout" {
				allTimeout = false
			}
		}
		statusCode := http.StatusBadGateway
		if len(instanceErrors) == 1 && instanceErrors[0].Code == "not_found" {
			statusCode = http.StatusNotFound
		} else if allTimeout {
			statusCode = http.StatusGatewayTimeout
		}
		summary := strings.Join(msgs, "；")
		writeJSON(w, statusCode, map[string]any{
			"success": false,
			"message": summary,
			"detail":  summary,
			"errors":  instanceErrors,
		})
		return
	}

	// 多实例部分失败：保留健康实例任务列表并保持数组 JSON 结构向后兼容，通过响应头透出缺失实例与原因
	if len(instanceErrors) > 0 {
		w.Header().Set("X-Download-Partial", "true")
		if encoded := encodeASCIISafeHeaderJSON(instanceErrors); encoded != "" {
			w.Header().Set("X-Download-Errors", encoded)
		}
	}

	// 双重兜底：对已完成但未打「已整理」标签的任务，通过 transferhistory 索引批量核查，已成功整理入库的同样隐藏
	if excludeTransferred && s.deps.DB != nil && len(completedCandidateHashes) > 0 {
		if states, err := s.deps.DB.BatchGetTransferHashStates(r.Context(), completedCandidateHashes); err == nil && len(states) > 0 {
			filtered := make([]dlEntry, 0, len(entries))
			filteredHashes := make([]string, 0, len(hashes))
			for _, e := range entries {
				t := e.item
				stLower := strings.ToLower(strings.TrimSpace(t.State))
				isDone := t.IsCompleted || t.Progress >= 100 || stLower == "seeding" || stLower == "completed"
				if isDone {
					if st, ok := states[downloader.NormalizeHash(t.Hash)]; ok && st.Succeeded {
						continue
					}
				}
				filtered = append(filtered, e)
				if strings.TrimSpace(t.Hash) != "" {
					filteredHashes = append(filteredHashes, t.Hash)
				}
			}
			entries = filtered
			hashes = filteredHashes
		}
	}

	// 统一确定性排序：AddedOn 降序 → Downloader 升序 → Hash 升序，
	// 消除多实例聚合与不同下载器输出顺序差异，确保轮询列表稳定并维持前端结构共享。
	sort.SliceStable(entries, func(i, j int) bool {
		ai, aj := entries[i].item.AddedOn, entries[j].item.AddedOn
		if ai != aj {
			return ai > aj
		}
		if entries[i].dlName != entries[j].dlName {
			return entries[i].dlName < entries[j].dlName
		}
		hi := downloader.NormalizeHash(entries[i].item.Hash)
		hj := downloader.NormalizeHash(entries[j].item.Hash)
		if hi != hj {
			return hi < hj
		}
		if entries[i].item.Hash != entries[j].item.Hash {
			return entries[i].item.Hash < entries[j].item.Hash
		}
		return entries[i].item.Name < entries[j].item.Name
	})

	histMap := make(map[string]db.DownloadHistoryRow)
	if s.deps.DB != nil && len(hashes) > 0 {
		if m, err := s.deps.DB.GetDownloadHistoryByHashes(r.Context(), hashes); err == nil && m != nil {
			histMap = m
		}
	}

	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		t := e.item
		leftTime := ""
		if t.Progress < 100 && t.DownloadSpeed > 0 && t.Size > 0 {
			remBytes := float64(t.Size) * (100.0 - t.Progress) / 100.0
			if remBytes > 0 {
				etaSec := int64(remBytes / float64(t.DownloadSpeed))
				leftTime = formatETASeconds(etaSec)
			}
		}
		row := map[string]any{
			"downloader":   e.dlName,
			"hash":         t.Hash,
			"title":        t.Name,
			"name":         t.Name,
			"size":         t.Size,
			"progress":     t.Progress,
			"state":        t.State,
			"dlspeed":      t.DownloadSpeed,
			"upspeed":      t.UploadSpeed,
			"added_on":     t.AddedOn,
			"left_time":    leftTime,
			"tags":         t.Tags,
			"category":     t.Category,
			"save_path":    t.SavePath,
			"content_path": t.ContentPath,
			"ratio":        t.Ratio,
		}
		if ov := s.resolveDownloadMediaOverlayForList(r.Context(), e.dlName, t.Hash, t.Name, histMap); ov != nil {
			mediaMap := map[string]any{
				"tmdbid":    ov.TMDBID,
				"type":      ov.Type,
				"title":     ov.Title,
				"year":      ov.Year,
				"season":    ov.Season,
				"episode":   ov.Episode,
				"poster":    ov.Poster,
				"image":     ov.Poster,
				"backdrop":  ov.Backdrop,
				"site_name": ov.SiteName,
			}
			row["media"] = mediaMap
			if ov.Year != "" {
				row["year"] = ov.Year
			}
			if ov.SeasonEpisode != "" {
				row["season_episode"] = ov.SeasonEpisode
			}
			if ov.SiteName != "" {
				row["site_name"] = ov.SiteName
			}
			if ov.Poster != "" {
				row["poster"] = ov.Poster
				row["image"] = ov.Poster
			}
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDownloadClients(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Downloader == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	names := s.deps.Downloader.ListNames()
	defaultName := strings.TrimSpace(s.deps.Downloader.DefaultName())
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		if drv, err := s.deps.Downloader.Get(n); err == nil && drv != nil {
			isDefault := defaultName != "" && n == defaultName
			item := map[string]any{
				"name":    n,
				"type":    drv.Type(),
				"default": isDefault,
			}
			if isDefault {
				out = append([]map[string]any{item}, out...)
			} else {
				out = append(out, item)
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func stripLocalStoragePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 6 && strings.EqualFold(s[:6], "local:") {
		return strings.TrimSpace(s[6:])
	}
	return s
}

func (s *Server) handleDownloadPaths(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	raw, ok, err := s.deps.DB.GetConfig(r.Context(), "Directories")
	if err != nil || !ok || raw == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	arr, ok := raw.([]any)
	if !ok {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	type dirItem struct {
		Name          string `json:"name"`
		Storage       string `json:"storage"`
		DownloadPath  string `json:"download_path"`
		SavePath      string `json:"save_path"`
		Priority      int    `json:"priority"`
		MediaType     string `json:"media_type,omitempty"`
		MediaCategory string `json:"media_category,omitempty"`
	}
	out := make([]dirItem, 0, len(arr))
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		strVal := func(k string) string {
			v, _ := m[k].(string)
			return strings.TrimSpace(v)
		}
		dlPath := strVal("download_path")
		if dlPath == "" {
			dlPath = strVal("dir_src_path")
		}
		if dlPath == "" {
			continue
		}
		storage := strVal("storage")
		if storage == "" {
			storage = "local"
		}
		prio := 0
		switch pv := m["priority"].(type) {
		case float64:
			prio = int(pv)
		case int:
			prio = pv
		}
		out = append(out, dirItem{
			Name:          strVal("name"),
			Storage:       storage,
			DownloadPath:  dlPath,
			SavePath:      dlPath,
			Priority:      prio,
			MediaType:     strVal("media_type"),
			MediaCategory: strVal("media_category"),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority < out[j].Priority
	})
	writeJSON(w, http.StatusOK, out)
}

type flexJSONBool bool

func (b *flexJSONBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*b = false
		return nil
	}
	var bv bool
	if err := json.Unmarshal(trimmed, &bv); err == nil {
		*b = flexJSONBool(bv)
		return nil
	}
	var nv float64
	if err := json.Unmarshal(trimmed, &nv); err == nil {
		*b = flexJSONBool(nv != 0)
		return nil
	}
	var sv string
	if err := json.Unmarshal(trimmed, &sv); err == nil {
		low := strings.ToLower(strings.TrimSpace(sv))
		*b = flexJSONBool(low == "1" || low == "true" || low == "yes" || low == "on")
		return nil
	}
	*b = false
	return nil
}

type flexJSONString string

func (s *flexJSONString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	var sv string
	if err := json.Unmarshal(trimmed, &sv); err == nil {
		*s = flexJSONString(sv)
		return nil
	}
	var nv float64
	if err := json.Unmarshal(trimmed, &nv); err == nil {
		if nv == float64(int64(nv)) {
			*s = flexJSONString(strconv.FormatInt(int64(nv), 10))
		} else {
			*s = flexJSONString(strconv.FormatFloat(nv, 'f', -1, 64))
		}
		return nil
	}
	// 兼容 MoviePilot V2/V3 外部调用原样透传 MediaInfo（如 seasons 为 {"1":[1,2]} 对象或数组）
	*s = ""
	return nil
}

type flexJSONInt int

func (n *flexJSONInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*n = 0
		return nil
	}
	var iv int
	if err := json.Unmarshal(trimmed, &iv); err == nil {
		*n = flexJSONInt(iv)
		return nil
	}
	var fv float64
	if err := json.Unmarshal(trimmed, &fv); err == nil {
		*n = flexJSONInt(int(fv))
		return nil
	}
	var sv string
	if err := json.Unmarshal(trimmed, &sv); err == nil {
		sv = strings.TrimSpace(sv)
		if sv == "" {
			*n = 0
			return nil
		}
		if parsed, err := strconv.Atoi(sv); err == nil {
			*n = flexJSONInt(parsed)
			return nil
		}
		if fv2, err := strconv.ParseFloat(sv, 64); err == nil {
			*n = flexJSONInt(int(fv2))
			return nil
		}
	}
	*n = 0
	return nil
}

type flexJSONInt64 int64

func (n *flexJSONInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*n = 0
		return nil
	}
	var iv int64
	if err := json.Unmarshal(trimmed, &iv); err == nil {
		*n = flexJSONInt64(iv)
		return nil
	}
	var fv float64
	if err := json.Unmarshal(trimmed, &fv); err == nil {
		*n = flexJSONInt64(int64(fv))
		return nil
	}
	var sv string
	if err := json.Unmarshal(trimmed, &sv); err == nil {
		sv = strings.TrimSpace(sv)
		if sv == "" {
			*n = 0
			return nil
		}
		if parsed, err := strconv.ParseInt(sv, 10, 64); err == nil {
			*n = flexJSONInt64(parsed)
			return nil
		}
		if fv2, err := strconv.ParseFloat(sv, 64); err == nil {
			*n = flexJSONInt64(int64(fv2))
			return nil
		}
	}
	*n = 0
	return nil
}

type flexJSONFloat64 float64

func (f *flexJSONFloat64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	var fv float64
	if err := json.Unmarshal(trimmed, &fv); err == nil {
		*f = flexJSONFloat64(fv)
		return nil
	}
	var sv string
	if err := json.Unmarshal(trimmed, &sv); err == nil {
		sv = strings.TrimSpace(sv)
		if sv == "" {
			*f = 0
			return nil
		}
		if parsed, err := strconv.ParseFloat(sv, 64); err == nil {
			*f = flexJSONFloat64(parsed)
			return nil
		}
	}
	*f = 0
	return nil
}

type flexJSONStringSlice []string

func (ss *flexJSONStringSlice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*ss = nil
		return nil
	}
	var arr []string
	if err := json.Unmarshal(trimmed, &arr); err == nil {
		*ss = arr
		return nil
	}
	var anyArr []any
	if err := json.Unmarshal(trimmed, &anyArr); err == nil {
		out := make([]string, 0, len(anyArr))
		for _, item := range anyArr {
			if item == nil {
				continue
			}
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		*ss = out
		return nil
	}
	var sv string
	if err := json.Unmarshal(trimmed, &sv); err == nil {
		var out []string
		for _, part := range strings.FieldsFunc(sv, func(r rune) bool { return r == ',' || r == '，' }) {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		*ss = out
		return nil
	}
	*ss = nil
	return nil
}

// isMaskedSecretValue 仅精确识别系统规范脱敏占位符（纯星号占位符 "******" 或 config.MaskSecretValue 产出的
// 固定 10 字节 "XX******YY" 形态），避免误将含连续星号的合法新凭据静默当作脱敏值丢弃。
func isMaskedSecretValue(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if s == "******" {
		return true
	}
	if len(s) >= 4 && strings.Trim(s, "*") == "" {
		return true
	}
	if len(s) == 10 && s[2:8] == "******" && s[0] != '*' && s[1] != '*' && s[8] != '*' && s[9] != '*' {
		return true
	}
	return false
}

func normalizeMediaTypeLabel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie", "电影":
		return string(domain.MediaTypeMovie)
	case "tv", "series", "电视剧":
		return string(domain.MediaTypeTV)
	default:
		return strings.TrimSpace(raw)
	}
}

// inferKnownMediaTypeFromHint 仅从明确可识别的媒体类型/站点分类提示中推导标准中文媒体类型（电影/电视剧），
// 无法确定时返回空字符串，避免误判或将未知标签透传给目录解析。
func inferKnownMediaTypeFromHint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	switch domain.NormalizeMediaType(trimmed) {
	case domain.MediaTypeMovie:
		return string(domain.MediaTypeMovie)
	case domain.MediaTypeTV:
		return string(domain.MediaTypeTV)
	}
	switch strings.ToLower(trimmed) {
	case "movie", "movies", "film", "films":
		return string(domain.MediaTypeMovie)
	case "tv", "tvshow", "tvshows", "series", "anime":
		return string(domain.MediaTypeTV)
	default:
		return ""
	}
}

func loadDirectoriesConfig(ctx context.Context, database *db.DB) []any {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	return arr
}

func resolveDownloadPathFromDirectories(ctx context.Context, database *db.DB, mediaType, mediaCategory string) string {
	arr := loadDirectoriesConfig(ctx, database)
	if len(arr) == 0 {
		return ""
	}
	return domain.ResolveDownloadDirFromRules(arr, domain.MediaType(strings.TrimSpace(mediaType)), mediaCategory)
}

func formatETASeconds(sec int64) string {
	if sec <= 0 {
		return ""
	}
	if sec >= 86400*7 {
		return "∞"
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if d > 0 {
		return fmt.Sprintf("%dd %dh", d, h)
	}
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

// handleTestDownloadClient 真实检测指定下载器实例连通性与认证状态（彻底替代假测活）。
func (s *Server) handleTestDownloadClient(w http.ResponseWriter, r *http.Request) {
	if s.deps.Downloader == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "下载器管理器未初始化"})
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = s.deps.Downloader.DefaultName()
	}
	if name == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未配置可用下载器"})
		return
	}
	drv, err := s.deps.Downloader.Get(name)
	if err != nil || drv == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未找到下载器实例: " + name})
		return
	}
	testCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	ver, err := drv.Ping(testCtx)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "连接下载器失败: " + err.Error()})
		return
	}
	msg := name + " 连接与认证正常"
	if strings.TrimSpace(ver) != "" {
		msg += " (" + strings.TrimSpace(ver) + ")"
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: map[string]any{"version": ver}})
}

func decodeTorrentBase64Payload(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if idx := strings.Index(s, ";base64,"); idx > 0 && strings.HasPrefix(strings.ToLower(s), "data:") {
		s = s[idx+8:]
	}
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return nil, errors.New("torrent_content Base64 解码失败")
}

type downloadTorrentInPayload struct {
	Title          flexJSONString      `json:"title"`
	Description    flexJSONString      `json:"description"`
	Enclosure      flexJSONString      `json:"enclosure"`
	PageURL        flexJSONString      `json:"page_url"`
	Site           any                 `json:"site"`
	SiteName       flexJSONString      `json:"site_name"`
	SiteCookie     flexJSONString      `json:"site_cookie"`
	SiteUA         flexJSONString      `json:"site_ua"`
	SiteProxy      flexJSONBool        `json:"site_proxy"`
	SitePublic     flexJSONBool        `json:"site_public"`
	SiteDownloader flexJSONString      `json:"site_downloader"`
	Size           flexJSONFloat64     `json:"size"`
	Seeders        flexJSONInt         `json:"seeders"`
	VolumeFactor   flexJSONString      `json:"volume_factor"`
	HitAndRun      flexJSONBool        `json:"hit_and_run"`
	Labels         flexJSONStringSlice `json:"labels"`
	PubDate        flexJSONString      `json:"pubdate"`
	FreeDate       flexJSONString      `json:"freedate"`
	Category       flexJSONString      `json:"category"`
	TorrentContent flexJSONString      `json:"torrent_content"`
}

func cloneIntSlicePreserveEmptyAPI(src []int) []int {
	if src == nil {
		return nil
	}
	cp := make([]int, len(src))
	copy(cp, src)
	return cp
}

type downloadMediaInPayload struct {
	Title        flexJSONString `json:"title"`
	Year         flexJSONString `json:"year"`
	Type         flexJSONString `json:"type"`
	Category     flexJSONString `json:"category"`
	TMDBID       flexJSONInt    `json:"tmdbid"`
	TMDBIDAlt    flexJSONInt    `json:"tmdb_id"`
	DoubanID     flexJSONString `json:"doubanid"`
	DoubanIDAlt  flexJSONString `json:"douban_id"`
	BangumiID    flexJSONInt    `json:"bangumiid"`
	BangumiIDAlt flexJSONInt    `json:"bangumi_id"`
	AniListID    flexJSONInt    `json:"anilistid"`
	AniListIDAlt flexJSONInt    `json:"anilist_id"`
	IMDBID       flexJSONString `json:"imdbid"`
	IMDBIDAlt    flexJSONString `json:"imdb_id"`
	MediaSource  flexJSONString `json:"media_source"`
	MediaID      flexJSONString `json:"media_id"`
	GenreIDs     []flexJSONInt  `json:"genre_ids"`
	Season       *flexJSONInt   `json:"season"`
	Seasons      flexJSONString `json:"seasons"`
	Episodes     flexJSONString `json:"episodes"`
	PosterPath   flexJSONString `json:"poster_path"`
	BackdropPath flexJSONString `json:"backdrop_path"`
	Poster       flexJSONString `json:"poster"`
	Image        flexJSONString `json:"image"`
}

type downloadAddRequest struct {
	Downloader     flexJSONString            `json:"downloader"`
	Enclosure      flexJSONString            `json:"enclosure"`
	URL            flexJSONString            `json:"url"`
	Magnet         flexJSONString            `json:"magnet"`
	TorrentContent flexJSONString            `json:"torrent_content"`
	FileName       flexJSONString            `json:"filename"`
	SavePath       flexJSONString            `json:"save_path"`
	Category       flexJSONString            `json:"category"`
	Tags           flexJSONStringSlice       `json:"tags"`
	Labels         flexJSONStringSlice       `json:"labels"`
	TName          flexJSONString            `json:"tname"`
	Title          flexJSONString            `json:"title"`
	Username       flexJSONString            `json:"username"`
	SubscribeID    flexJSONInt64             `json:"subscribe_id"`
	SubID          flexJSONInt64             `json:"sub_id"`
	TorrentIn      *downloadTorrentInPayload `json:"torrent_in"`
	MediaIn        *downloadMediaInPayload   `json:"media_in"`
}

type apiExistingTorrentCheck struct {
	Found        bool
	ForeignOwned bool
	MatchedHash  string
	Existing     downloader.TorrentItem
	Ownership    downloader.ExistingTorrentOwnershipResult
	Err          error
}

func firstNonEmptyAPI(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func normalizeDownloadMediaLookupSource(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "tmdb", "themoviedb", "tmdb_id":
		return metadata.SourceTMDB
	case "douban", "douban_id":
		return metadata.SourceDouban
	case "bangumi", "bangumi_id":
		return metadata.SourceBangumi
	case "anilist", "anilist_id":
		return metadata.SourceAniList
	case "imdb", "imdb_id":
		return metadata.SourceIMDB
	case "tvdb", "tvdb_id":
		return metadata.SourceTVDB
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// resolveDownloadMediaLookup 统一按优先级解析 Web/MCP 下载请求携带的媒体身份，
// 用于复用宿主元数据查询回填标题、类型、分类与海报。
func resolveDownloadMediaLookup(mediaSource, mediaID string, tmdbID int, doubanID string, bangumiID, anilistID int, imdbID string) (string, string) {
	src := normalizeDownloadMediaLookupSource(mediaSource)
	id := strings.TrimSpace(mediaID)
	doubanID = strings.TrimSpace(doubanID)
	imdbID = strings.TrimSpace(imdbID)

	if src == "" && id != "" {
		if pSrc, pID, ok := strings.Cut(id, ":"); ok {
			pSrc = normalizeDownloadMediaLookupSource(pSrc)
			pID = strings.TrimSpace(pID)
			if pSrc != "" && pID != "" {
				src = pSrc
				id = pID
			}
		}
	}
	if src != "" {
		if id != "" {
			return src, id
		}
		switch src {
		case metadata.SourceTMDB:
			if tmdbID > 0 {
				return metadata.SourceTMDB, strconv.Itoa(tmdbID)
			}
		case metadata.SourceDouban:
			if doubanID != "" {
				return metadata.SourceDouban, doubanID
			}
		case metadata.SourceBangumi:
			if bangumiID > 0 {
				return metadata.SourceBangumi, strconv.Itoa(bangumiID)
			}
		case metadata.SourceAniList:
			if anilistID > 0 {
				return metadata.SourceAniList, strconv.Itoa(anilistID)
			}
		case metadata.SourceIMDB:
			if imdbID != "" {
				return metadata.SourceIMDB, imdbID
			}
		}
	}
	if tmdbID > 0 {
		return metadata.SourceTMDB, strconv.Itoa(tmdbID)
	}
	if doubanID != "" {
		return metadata.SourceDouban, doubanID
	}
	if bangumiID > 0 {
		return metadata.SourceBangumi, strconv.Itoa(bangumiID)
	}
	if anilistID > 0 {
		return metadata.SourceAniList, strconv.Itoa(anilistID)
	}
	if imdbID != "" {
		return metadata.SourceIMDB, imdbID
	}
	return "", ""
}

func buildDownloadMetadataScrapeQuery(source, id string, mtype domain.MediaType) (metadata.ScrapeQuery, bool) {
	q := metadata.ScrapeQuery{
		MediaType:   mtype,
		Lightweight: true,
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return q, false
	}
	switch normalizeDownloadMediaLookupSource(source) {
	case metadata.SourceTMDB:
		n, err := strconv.Atoi(id)
		if err != nil || n <= 0 {
			return q, false
		}
		q.TMDBID = n
		return q, true
	case metadata.SourceDouban:
		q.DoubanID = id
		return q, true
	case metadata.SourceBangumi:
		n, err := strconv.Atoi(id)
		if err != nil || n <= 0 {
			return q, false
		}
		q.BangumiID = n
		return q, true
	case metadata.SourceAniList:
		n, err := strconv.Atoi(id)
		if err != nil || n <= 0 {
			return q, false
		}
		q.AniListID = n
		return q, true
	case metadata.SourceIMDB:
		q.IMDBID = id
		return q, true
	case metadata.SourceTVDB:
		q.TVDBID = id
		return q, true
	default:
		return q, false
	}
}

func extractParsedCleanTitle(pm *domain.ParsedMedia) string {
	if pm == nil {
		return ""
	}
	return firstNonEmptyAPI(pm.Title, pm.CNName, pm.ENName, pm.JPName)
}

// resolveDownloadFallbackTitle 在无真实元数据标题时统一优先取宿主 metainfo 解析器提取出的干净片名，
// 仅在解析出的片名仍为空时回退为原始种子资源名 torrentName。
func resolveDownloadFallbackTitle(
	ctx context.Context,
	recognizer domain.MediaRecognizer,
	parsed *domain.ParsedMedia,
	torrentName, torrentDesc string,
) (string, *domain.ParsedMedia) {
	cleanTorrentName := strings.TrimSpace(torrentName)
	if parsed == nil && cleanTorrentName != "" {
		if recognizer != nil {
			if pm, err := recognizer.Parse(ctx, cleanTorrentName, torrentDesc, nil, false); err == nil && pm != nil {
				parsed = pm
			}
		} else {
			parsed = metainfo.ParseTitle(cleanTorrentName, torrentDesc)
		}
	}
	if cleanTitle := extractParsedCleanTitle(parsed); cleanTitle != "" {
		return cleanTitle, parsed
	}
	return cleanTorrentName, parsed
}

func checkExistingTorrentOwnershipForAPI(
	ctx context.Context,
	dlMgr *downloader.MultiManager,
	drv downloader.Downloader,
	database *db.DB,
	dlName string,
	opts downloader.AddOptions,
	rawHashes []string,
	fallbackFullScan bool,
) apiExistingTorrentCheck {
	if dlMgr == nil || drv == nil {
		return apiExistingTorrentCheck{Err: errors.New("下载器未初始化")}
	}
	cands := downloader.ExpandTorrentHashCandidates(rawHashes)
	if len(cands) == 0 {
		return apiExistingTorrentCheck{Err: errors.New("缺少可核验归属的种子哈希")}
	}
	matchedItem, matchedHash, found, err := downloader.FindExistingTorrentByHashes(ctx, drv, cands, fallbackFullScan)
	if err != nil {
		return apiExistingTorrentCheck{Err: err}
	}
	if !found {
		return apiExistingTorrentCheck{}
	}
	knownInHistory := false
	if database != nil {
		histHashes := downloader.ExpandTorrentHashCandidates(append([]string{matchedHash}, cands...))
		if len(histHashes) > 0 {
			if existingHist, herr := database.GetDownloadHistoryByHashes(ctx, histHashes); herr == nil && len(existingHist) > 0 {
				knownInHistory = true
			}
		}
	}
	ownership := dlMgr.CheckExistingTorrentOwnershipForInstance(dlName, matchedItem, opts.Tags, opts.SavePath, knownInHistory)
	return apiExistingTorrentCheck{
		Found:        true,
		ForeignOwned: !ownership.Owned,
		MatchedHash:  matchedHash,
		Existing:     matchedItem,
		Ownership:    ownership,
	}
}

func (s *Server) handleAddDownload(w http.ResponseWriter, r *http.Request) {
	if s.deps.Downloader == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "下载器未初始化"})
		return
	}
	type torrentInPayload = downloadTorrentInPayload
	type mediaInPayload = downloadMediaInPayload
	var req downloadAddRequest

	var uploadedTorrentBytes []byte
	var uploadedFileName string

	const maxDownloadAddMultipartBytes int64 = 20 << 20 // 略大于 16MB 种子内容上限以容表单元数据，防无上限落盘 DoS
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if r.ContentLength > maxDownloadAddMultipartBytes {
			writeDetailError(w, http.StatusRequestEntityTooLarge, "上传表单体积超过上限（最大 20MB）")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxDownloadAddMultipartBytes)
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		if err := r.ParseMultipartForm(maxDownloadAddMultipartBytes); err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(r.Context(), "手动推送下载上传表单体积超限", "limit_bytes", maxDownloadAddMultipartBytes)
				}
				writeDetailError(w, http.StatusRequestEntityTooLarge, "上传表单体积超过上限（最大 20MB）")
				return
			}
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(r.Context(), "手动推送下载解析上传表单失败", "error", err.Error())
			}
			writeDetailError(w, http.StatusBadRequest, "解析上传表单失败: "+err.Error())
			return
		}
		req.Downloader = flexJSONString(strings.TrimSpace(r.FormValue("downloader")))
		req.Enclosure = flexJSONString(strings.TrimSpace(r.FormValue("enclosure")))
		req.URL = flexJSONString(strings.TrimSpace(r.FormValue("url")))
		req.Magnet = flexJSONString(strings.TrimSpace(r.FormValue("magnet")))
		req.TorrentContent = flexJSONString(strings.TrimSpace(r.FormValue("torrent_content")))
		req.FileName = flexJSONString(strings.TrimSpace(r.FormValue("filename")))
		req.SavePath = flexJSONString(strings.TrimSpace(r.FormValue("save_path")))
		req.Category = flexJSONString(strings.TrimSpace(r.FormValue("category")))
		if rawLabels := strings.TrimSpace(r.FormValue("labels")); rawLabels != "" {
			for _, p := range strings.FieldsFunc(rawLabels, func(r rune) bool { return r == ',' || r == '，' }) {
				if tp := strings.TrimSpace(p); tp != "" {
					req.Labels = append(req.Labels, tp)
				}
			}
		}
		req.TName = flexJSONString(strings.TrimSpace(r.FormValue("tname")))
		req.Title = flexJSONString(strings.TrimSpace(r.FormValue("title")))
		req.Username = flexJSONString(strings.TrimSpace(r.FormValue("username")))
		if rawSubID := firstNonEmptyAPI(r.FormValue("subscribe_id"), r.FormValue("sub_id")); rawSubID != "" {
			if parsedSubID, err := strconv.ParseInt(rawSubID, 10, 64); err == nil && parsedSubID > 0 {
				req.SubscribeID = flexJSONInt64(parsedSubID)
			}
		}
		if rawTags := strings.TrimSpace(r.FormValue("tags")); rawTags != "" {
			if err := json.Unmarshal([]byte(rawTags), &req.Tags); err != nil {
				for _, p := range strings.Split(rawTags, ",") {
					if tp := strings.TrimSpace(p); tp != "" {
						req.Tags = append(req.Tags, tp)
					}
				}
			}
		}
		if rawTIn := strings.TrimSpace(r.FormValue("torrent_in")); rawTIn != "" {
			var tin torrentInPayload
			if json.Unmarshal([]byte(rawTIn), &tin) == nil {
				req.TorrentIn = &tin
			}
		}
		if rawMIn := strings.TrimSpace(r.FormValue("media_in")); rawMIn != "" {
			var min mediaInPayload
			if json.Unmarshal([]byte(rawMIn), &min) == nil {
				req.MediaIn = &min
			}
		}
		for _, field := range []string{"file", "torrent", "torrents"} {
			f, hdr, ferr := r.FormFile(field)
			if ferr == nil && f != nil {
				data, rerr := io.ReadAll(io.LimitReader(f, 16<<20))
				_ = f.Close()
				if rerr != nil {
					if s.deps.Logs != nil {
						s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(r.Context(), "手动推送下载读取上传种子文件失败", "field", field, "error", rerr.Error())
					}
					writeDetailError(w, http.StatusBadRequest, "读取上传种子文件失败: "+rerr.Error())
					return
				}
				uploadedTorrentBytes = data
				if hdr != nil && strings.TrimSpace(hdr.Filename) != "" {
					uploadedFileName = strings.TrimSpace(hdr.Filename)
				}
				break
			}
		}
	} else {
		if err := decodeJSONBody(r, &req); err != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(r.Context(), "手动推送下载请求参数解析失败", "error", err.Error())
			}
			writeDetailError(w, http.StatusBadRequest, "下载参数无效: "+err.Error())
			return
		}
	}

	res := s.submitAddDownload(r.Context(), req, uploadedTorrentBytes, uploadedFileName, "Web")
	if res.DetailErr {
		writeDetailError(w, res.HTTPStatus, res.Message)
		return
	}
	status := res.HTTPStatus
	if status == 0 {
		status = http.StatusOK
	}
	writeJSON(w, status, APIResponse{
		Success: res.Success,
		Message: res.Message,
		Data:    res.Data,
	})
}

// TelegramDownloadSubmitRequest 描述 Telegram Bot 一次性下载提交入参（全部源自服务端缓存与受校验配置）。
type TelegramDownloadSubmitRequest struct {
	Torrent    domain.TorrentInfo
	Media      *domain.MediaInfo
	Season     int
	HasSeason  bool
	Downloader string
	SavePath   string
	Username   string
}

// TelegramDownloadSubmitResult 返回一次性下载提交后的归一化回执。
type TelegramDownloadSubmitResult struct {
	Downloader string
	Hash       string
	Name       string
	SavePath   string
	Message    string
}

type addDownloadResult struct {
	HTTPStatus int
	DetailErr  bool
	Success    bool
	Message    string
	Downloader string
	Hash       string
	Name       string
	SavePath   string
	Data       map[string]any
}

// SubmitTelegramDownload 复用与 Web HTTP 完全一致的内部下载提交链路（无回环 HTTP），
// 完整保留 ResolveTargetStrict、站点绑定下载器、PT Cookie/UA 预拉 .torrent、目录/分类解析与下载历史落库。
func (s *Server) SubmitTelegramDownload(ctx context.Context, tgReq TelegramDownloadSubmitRequest) (*TelegramDownloadSubmitResult, error) {
	if s == nil {
		return nil, errors.New("下载服务未就绪")
	}
	tor := tgReq.Torrent
	tin := &downloadTorrentInPayload{
		Title:          flexJSONString(tor.Title),
		Description:    flexJSONString(tor.Description),
		Enclosure:      flexJSONString(tor.Enclosure),
		PageURL:        flexJSONString(tor.PageURL),
		SiteName:       flexJSONString(tor.SiteName),
		SiteCookie:     flexJSONString(tor.SiteCookie),
		SiteUA:         flexJSONString(tor.SiteUA),
		SiteProxy:      flexJSONBool(tor.SiteProxy),
		SitePublic:     flexJSONBool(tor.SitePublic),
		SiteDownloader: flexJSONString(tor.SiteDownloader),
		Size:           flexJSONFloat64(tor.Size),
		Seeders:        flexJSONInt(tor.Seeders),
		VolumeFactor:   flexJSONString(tor.Freeleech),
		HitAndRun:      flexJSONBool(tor.HitAndRun),
		Labels:         flexJSONStringSlice(append([]string(nil), tor.Labels...)),
		PubDate:        flexJSONString(tor.PubDate),
		FreeDate:       flexJSONString(tor.FreeDate),
		Category:       flexJSONString(tor.Category),
	}
	if tor.SiteID > 0 {
		tin.Site = tor.SiteID
	}

	var min *downloadMediaInPayload
	if m := tgReq.Media; m != nil {
		min = &downloadMediaInPayload{
			Title:        flexJSONString(m.Title),
			Year:         flexJSONString(m.Year),
			Type:         flexJSONString(string(m.Type)),
			Category:     flexJSONString(m.Category),
			TMDBID:       flexJSONInt(m.TMDBID),
			DoubanID:     flexJSONString(m.DoubanID),
			BangumiID:    flexJSONInt(m.BangumiID),
			IMDBID:       flexJSONString(m.IMDBID),
			MediaSource:  flexJSONString(m.Source),
			PosterPath:   flexJSONString(m.PosterPath),
			BackdropPath: flexJSONString(m.BackdropPath),
		}
		if len(m.GenreIDs) > 0 {
			gids := make([]flexJSONInt, 0, len(m.GenreIDs))
			for _, g := range m.GenreIDs {
				gids = append(gids, flexJSONInt(g))
			}
			min.GenreIDs = gids
		}
		if m.Type == domain.MediaTypeTV && tgReq.HasSeason && tgReq.Season >= 0 {
			sv := flexJSONInt(tgReq.Season)
			min.Season = &sv
			min.Seasons = flexJSONString(fmt.Sprintf("S%02d", tgReq.Season))
		}
	}

	req := downloadAddRequest{
		Downloader: flexJSONString(strings.TrimSpace(tgReq.Downloader)),
		Enclosure:  flexJSONString(strings.TrimSpace(tor.Enclosure)),
		SavePath:   flexJSONString(strings.TrimSpace(tgReq.SavePath)),
		TName:      flexJSONString(strings.TrimSpace(tor.Title)),
		Username:   flexJSONString(strings.TrimSpace(tgReq.Username)),
		TorrentIn:  tin,
		MediaIn:    min,
	}
	res := s.submitAddDownload(ctx, req, nil, "", "Telegram")
	if !res.Success {
		msg := strings.TrimSpace(res.Message)
		if msg == "" {
			msg = "提交下载任务失败"
		}
		return nil, errors.New(msg)
	}
	return &TelegramDownloadSubmitResult{
		Downloader: res.Downloader,
		Hash:       res.Hash,
		Name:       res.Name,
		SavePath:   res.SavePath,
		Message:    res.Message,
	}, nil
}

func (s *Server) submitAddDownload(ctx context.Context, req downloadAddRequest, uploadedTorrentBytes []byte, uploadedFileName string, channel string) addDownloadResult {
	if s.deps.Downloader == nil {
		return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: "下载器未初始化"}
	}
	if strings.TrimSpace(channel) == "" {
		channel = "Web"
	}

	// 支持 JSON torrent_content（或 torrent_in.torrent_content）Base64 编码上传 .torrent
	if len(uploadedTorrentBytes) == 0 {
		rawB64 := strings.TrimSpace(string(req.TorrentContent))
		if rawB64 == "" && req.TorrentIn != nil {
			rawB64 = strings.TrimSpace(string(req.TorrentIn.TorrentContent))
		}
		if rawB64 != "" {
			decoded, derr := decodeTorrentBase64Payload(rawB64)
			if derr != nil || len(decoded) == 0 {
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载 torrent_content 解码失败")
				}
				return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: "torrent_content 解码失败，请提供有效的 Base64 .torrent 内容"}
			}
			uploadedTorrentBytes = decoded
		}
	}

	if len(uploadedTorrentBytes) > 0 {
		trimmed := bytes.TrimSpace(uploadedTorrentBytes)
		if len(trimmed) == 0 || trimmed[0] != 'd' {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载上传内容非有效 Bencode 种子文件", "bytes", len(uploadedTorrentBytes))
			}
			return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: "上传的内容不是有效的 .torrent 文件"}
		}
	}

	// 1. 统一解包种子链接（兼容旧版嵌套 torrent_in、扁平字段与直接上传 .torrent 字节）
	uri := strings.TrimSpace(string(req.Enclosure))
	if uri == "" {
		uri = strings.TrimSpace(string(req.URL))
	}
	if uri == "" {
		uri = strings.TrimSpace(string(req.Magnet))
	}
	if uri == "" && req.TorrentIn != nil {
		uri = strings.TrimSpace(string(req.TorrentIn.Enclosure))
	}
	if uri == "" && len(uploadedTorrentBytes) == 0 {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载缺少种子链接或种子文件")
		}
		return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: "缺少种子链接、磁力链接或 .torrent 文件"}
	}

	// 2. 匹配站点信息（供站点专属下载器回退、PT Cookie/UA 预拉 .torrent 字节与下载历史记录）
	var siteIDRaw any
	var siteNameHint string
	var pageURLHint string
	if req.TorrentIn != nil {
		siteIDRaw = req.TorrentIn.Site
		siteNameHint = string(req.TorrentIn.SiteName)
		pageURLHint = string(req.TorrentIn.PageURL)
	}
	siteRow := s.matchSiteForDownload(ctx, uri, pageURLHint, siteIDRaw, siteNameHint)

	// 3. 解析目标下载器：显式指定 > 站点绑定下载器 > 公开 BT 站 bt_default (+bt_save_path) > 系统默认(default=true) > 首个可用
	siteDownloader := ""
	sitePublic := false
	if siteRow != nil {
		siteDownloader = strings.TrimSpace(siteRow.Downloader)
		sitePublic = siteRow.Public != 0
	}
	if req.TorrentIn != nil {
		if siteDownloader == "" {
			siteDownloader = strings.TrimSpace(string(req.TorrentIn.SiteDownloader))
		}
		if req.TorrentIn.SitePublic {
			sitePublic = true
		}
	}
	explicitDL := strings.TrimSpace(string(req.Downloader))
	dlName, btSavePath, resolveErr := s.deps.Downloader.ResolveTargetStrict(explicitDL, siteDownloader, sitePublic)
	if resolveErr != nil {
		if explicitDL != "" {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载指定的下载器不存在",
					"requested_downloader", explicitDL)
			}
			return addDownloadResult{HTTPStatus: http.StatusBadRequest, DetailErr: true, Success: false, Message: fmt.Sprintf("指定的下载器不存在: %s", explicitDL)}
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载未找到可用下载器实例",
				"requested_downloader", explicitDL)
		}
		return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: "未找到可用下载器实例"}
	}
	drv, err := s.deps.Downloader.Get(dlName)
	if err != nil || drv == nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载未找到可用下载器实例",
				"requested_downloader", explicitDL, "resolved_downloader", dlName)
		}
		return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: "未找到可用下载器实例"}
	}

	// 3.5 前置提取种子与媒体上下文并在解析保存路径前补全媒体类型与二级分类（避免 mType 为空时跨类型误选下载目录，且与落库复用同一次识别结果）
	torrentName := strings.TrimSpace(string(req.TName))
	torrentDesc := ""
	torrentSite := ""
	torrentCat := ""
	if req.TorrentIn != nil {
		if torrentName == "" {
			torrentName = strings.TrimSpace(string(req.TorrentIn.Title))
		}
		torrentDesc = strings.TrimSpace(string(req.TorrentIn.Description))
		torrentSite = strings.TrimSpace(string(req.TorrentIn.SiteName))
		torrentCat = strings.TrimSpace(string(req.TorrentIn.Category))
	}
	if torrentSite == "" && siteRow != nil {
		torrentSite = siteRow.Name
	}
	if torrentName == "" {
		torrentName = strings.TrimSpace(string(req.Title))
	}
	if torrentName == "" {
		fn := strings.TrimSpace(uploadedFileName)
		if fn == "" {
			fn = strings.TrimSpace(string(req.FileName))
		}
		if fn != "" {
			torrentName = strings.TrimSuffix(filepath.Base(fn), filepath.Ext(fn))
		}
	}

	mediaTitle := ""
	hasRealMediaTitle := false
	mediaYear := ""
	mType := ""
	mCat := ""
	tmdbID := 0
	doubanID := ""
	bangumiID := 0
	anilistID := 0
	imdbID := ""
	mediaSource := ""
	mediaID := ""
	var genreIDs []int
	seasons := ""
	episodes := ""
	posterURL := ""
	backdropURL := ""
	if req.MediaIn != nil {
		if strings.TrimSpace(string(req.MediaIn.Title)) != "" {
			mediaTitle = strings.TrimSpace(string(req.MediaIn.Title))
			hasRealMediaTitle = true
		}
		mediaYear = strings.TrimSpace(string(req.MediaIn.Year))
		if rawType := strings.TrimSpace(string(req.MediaIn.Type)); rawType != "" {
			if norm := inferKnownMediaTypeFromHint(rawType); norm != "" {
				mType = norm
			} else if lbl := normalizeMediaTypeLabel(rawType); lbl != "" && lbl != string(domain.MediaTypeUnknown) && !strings.EqualFold(lbl, "unknown") {
				mType = lbl
			}
		}
		mCat = strings.TrimSpace(string(req.MediaIn.Category))
		tmdbID = int(req.MediaIn.TMDBID)
		if tmdbID <= 0 {
			tmdbID = int(req.MediaIn.TMDBIDAlt)
		}
		doubanID = firstNonEmptyAPI(string(req.MediaIn.DoubanID), string(req.MediaIn.DoubanIDAlt))
		bangumiID = int(req.MediaIn.BangumiID)
		if bangumiID <= 0 {
			bangumiID = int(req.MediaIn.BangumiIDAlt)
		}
		anilistID = int(req.MediaIn.AniListID)
		if anilistID <= 0 {
			anilistID = int(req.MediaIn.AniListIDAlt)
		}
		imdbID = firstNonEmptyAPI(string(req.MediaIn.IMDBID), string(req.MediaIn.IMDBIDAlt))
		mediaSource = strings.TrimSpace(string(req.MediaIn.MediaSource))
		mediaID = strings.TrimSpace(string(req.MediaIn.MediaID))
		if req.MediaIn.GenreIDs != nil {
			if len(req.MediaIn.GenreIDs) == 0 {
				genreIDs = []int{}
			} else {
				filtered := make([]int, 0, len(req.MediaIn.GenreIDs))
				for _, g := range req.MediaIn.GenreIDs {
					if int(g) > 0 {
						filtered = append(filtered, int(g))
					}
				}
				if len(filtered) > 0 {
					genreIDs = filtered
				}
			}
		}
		seasons = strings.TrimSpace(string(req.MediaIn.Seasons))
		if seasons == "" && req.MediaIn.Season != nil && int(*req.MediaIn.Season) > 0 {
			seasons = fmt.Sprintf("S%02d", int(*req.MediaIn.Season))
		}
		episodes = strings.TrimSpace(string(req.MediaIn.Episodes))
		posterURL = strings.TrimSpace(string(req.MediaIn.PosterPath))
		if posterURL == "" {
			posterURL = strings.TrimSpace(string(req.MediaIn.Poster))
		}
		backdropURL = strings.TrimSpace(string(req.MediaIn.BackdropPath))
		if backdropURL == "" {
			backdropURL = strings.TrimSpace(string(req.MediaIn.Image))
		}
		if backdropURL == "" {
			backdropURL = posterURL
		}
	}
	var parsedTorrent *domain.ParsedMedia
	parsedTorrentAttempted := false
	if (mType == "" || seasons == "" || episodes == "") && s.deps.Recognizer != nil && torrentName != "" {
		parsedTorrentAttempted = true
		if pm, perr := s.deps.Recognizer.Parse(ctx, torrentName, torrentDesc, nil, false); perr == nil && pm != nil {
			parsedTorrent = pm
			if mType == "" && pm.Type != "" && pm.Type != domain.MediaTypeUnknown {
				mType = string(pm.Type)
			}
			if domain.NormalizeMediaType(mType) == domain.MediaTypeTV || seasons != "" {
				pS, pE := formatParsedSeasonEpisodes(pm)
				if seasons == "" && pS != "" {
					seasons = pS
				}
				if episodes == "" && pE != "" {
					episodes = pE
				}
			}
		}
	}
	if mType == "" && seasons != "" {
		mType = string(domain.MediaTypeTV)
	}
	if mType == "" && mCat != "" {
		mType = inferKnownMediaTypeFromHint(mCat)
	}

	tags := append([]string(nil), req.Tags...)
	for _, part := range req.Labels {
		if p := strings.TrimSpace(part); p != "" {
			tags = append(tags, p)
		}
	}
	// 自动合并系统 TORRENT_TAG（默认 MOVIEPILOT），确保手动添加的任务也能被自动整理与下载管理正确识别
	tags = s.deps.Downloader.MergeTorrentTags(tags)
	rawSavePath := strings.TrimSpace(string(req.SavePath))
	savePath := ""
	if rawSavePath != "" {
		if _, spErr := validateSafeSavePathForDeps(s.deps, rawSavePath); spErr != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载保存路径未通过安全校验",
					"downloader", dlName, "save_path", rawSavePath, "error", spErr.Error())
			}
			return addDownloadResult{HTTPStatus: http.StatusBadRequest, DetailErr: true, Success: false, Message: spErr.Error()}
		}
		savePath = stripLocalStoragePrefix(rawSavePath)
	}
	if savePath == "" && btSavePath != "" {
		savePath = stripLocalStoragePrefix(btSavePath)
	}
	lookupSource, lookupID := resolveDownloadMediaLookup(mediaSource, mediaID, tmdbID, doubanID, bangumiID, anilistID, imdbID)
	detailAttempted := false
	applyMediaDetail := func(detail *domain.MediaInfo) {
		if detail == nil {
			return
		}
		if !hasRealMediaTitle && strings.TrimSpace(detail.Title) != "" {
			mediaTitle = strings.TrimSpace(detail.Title)
			hasRealMediaTitle = true
		}
		if mediaYear == "" && strings.TrimSpace(detail.Year) != "" {
			mediaYear = strings.TrimSpace(detail.Year)
		}
		if mType == "" && detail.Type != "" && detail.Type != domain.MediaTypeUnknown {
			mType = string(detail.Type)
		}
		if mCat == "" {
			mCat = strings.TrimSpace(detail.Category)
			if mCat == "" && s.deps.CategoryMatcher != nil {
				mCat = strings.TrimSpace(s.deps.CategoryMatcher.MatchMediaInfo(detail))
			}
		}
		if (genreIDs == nil && detail.GenreIDs != nil) || (len(genreIDs) == 0 && len(detail.GenreIDs) > 0) {
			genreIDs = cloneIntSlicePreserveEmptyAPI(detail.GenreIDs)
		}
		if tmdbID <= 0 && detail.TMDBID > 0 {
			tmdbID = detail.TMDBID
		}
		if doubanID == "" && strings.TrimSpace(detail.DoubanID) != "" {
			doubanID = strings.TrimSpace(detail.DoubanID)
		}
		if bangumiID <= 0 && detail.BangumiID > 0 {
			bangumiID = detail.BangumiID
		}
		if imdbID == "" && strings.TrimSpace(detail.IMDBID) != "" {
			imdbID = strings.TrimSpace(detail.IMDBID)
		}
		if posterURL == "" && strings.TrimSpace(detail.PosterPath) != "" {
			posterURL = strings.TrimSpace(detail.PosterPath)
		}
		if backdropURL == "" && strings.TrimSpace(detail.BackdropPath) != "" {
			backdropURL = strings.TrimSpace(detail.BackdropPath)
		}
		if backdropURL == "" {
			backdropURL = posterURL
		}
		if parsedTorrent != nil && domain.NormalizeMediaType(mType) == domain.MediaTypeTV && (seasons == "" || episodes == "") {
			pS, pE := formatParsedSeasonEpisodes(parsedTorrent)
			if seasons == "" && pS != "" {
				seasons = pS
			}
			if episodes == "" && pE != "" {
				episodes = pE
			}
		}
	}
	fetchMediaDetailOnce := func() {
		if detailAttempted || lookupSource == "" || lookupID == "" {
			return
		}
		detailAttempted = true
		var detail *domain.MediaInfo
		if s.deps.MediaChain != nil {
			dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			d, derr := s.deps.MediaChain.GetDetail(dctx, lookupSource, lookupID, domain.NormalizeMediaType(mType))
			cancel()
			if derr == nil && d != nil {
				detail = d
			}
		} else if s.deps.Metadata != nil {
			if q, ok := buildDownloadMetadataScrapeQuery(lookupSource, lookupID, domain.NormalizeMediaType(mType)); ok {
				dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				mRes, merr := s.deps.Metadata.Scrape(dctx, q)
				cancel()
				if merr == nil && mRes != nil && mRes.Media != nil {
					detail = mRes.Media
				}
			}
		}
		applyMediaDetail(detail)
	}
	// 对齐 MCP：当请求携带媒体身份但 MediaIn.Title 为空时，复用单次元数据查询回填标题、类型、分类与海报。
	if !hasRealMediaTitle && lookupSource != "" && lookupID != "" {
		fetchMediaDetailOnce()
	}

	if s.deps.DB != nil {
		enrichMediaForDownloadDir := func(needType, needCat bool) {
			if ((needType && mType == "") || (needCat && mCat == "")) && lookupSource != "" && lookupID != "" {
				fetchMediaDetailOnce()
			}
			if mCat == "" && torrentCat != "" {
				mCat = torrentCat
			}
			if mType == "" && mCat != "" {
				mType = inferKnownMediaTypeFromHint(mCat)
			}
		}

		if savePath == "" {
			enrichMediaForDownloadDir(true, true)
			savePath = stripLocalStoragePrefix(resolveDownloadPathFromDirectories(ctx, s.deps.DB, mType, mCat))
		} else if dirRules := loadDirectoriesConfig(ctx, s.deps.DB); len(dirRules) > 0 {
			// 显式指定 save_path 时，仅当精确匹配开启了子目录开关的目录规则根目录时，才按需补全分类并拼接子目录；
			// 普通自定义路径或已含子目录的路径零额外 TMDB 请求、原样透传。
			needType, needCat := domain.InspectExplicitDownloadRootSubdirNeeds(dirRules, savePath, domain.MediaType(strings.TrimSpace(mType)))
			if needType || needCat {
				enrichMediaForDownloadDir(needType, needCat)
				savePath = stripLocalStoragePrefix(domain.ResolveExplicitDownloadDirFromRules(dirRules, savePath, domain.MediaType(strings.TrimSpace(mType)), mCat))
			}
		}
	}
	opts := downloader.AddOptions{
		SavePath: savePath,
		Category: strings.TrimSpace(string(req.Category)),
		Tags:     tags,
	}

	// 4. 优先使用直接上传/Base64 解码的 .torrent 字节，否则按 magnet / HTTP(S) 预拉处理
	if len(uploadedTorrentBytes) > 0 {
		opts.TorrentBytes = uploadedTorrentBytes
		fileName := strings.TrimSpace(uploadedFileName)
		if fileName == "" {
			fileName = strings.TrimSpace(string(req.FileName))
		}
		if fileName == "" {
			fileName = strings.TrimSpace(string(req.TName))
		}
		if fileName == "" {
			fileName = strings.TrimSpace(string(req.Title))
		}
		if fileName == "" && req.TorrentIn != nil {
			fileName = strings.TrimSpace(string(req.TorrentIn.Title))
		}
		if fileName == "" {
			fileName = "upload.torrent"
		}
		if !strings.HasSuffix(strings.ToLower(fileName), ".torrent") {
			fileName += ".torrent"
		}
		opts.FileName = fileName
		if strings.TrimSpace(string(req.TName)) == "" {
			req.TName = flexJSONString(strings.TrimSuffix(filepath.Base(fileName), filepath.Ext(fileName)))
		}
	} else if strings.HasPrefix(strings.ToLower(uri), "magnet:") {
		opts.Magnet = uri
	} else {
		cookie := ""
		apiKey := ""
		ua := ""
		referer := ""
		useProxy := false
		siteName := ""
		allowedSiteDomain := ""
		allowedSiteURL := ""
		hasSiteCtx := siteRow != nil || req.TorrentIn != nil
		isPublicSite := false
		if siteRow != nil {
			// 同站凭据隔离：绑定了数据库站点时，HTTP(S) 链接主机必须归属该站点配置域名/地址，严禁跨站外泄站点 Cookie 或 x-api-key
			if (strings.HasPrefix(strings.ToLower(uri), "http://") || strings.HasPrefix(strings.ToLower(uri), "https://")) &&
				!indexer.TorrentURLMatchesSite(ctx, uri, siteRow.Domain, siteRow.URL) {
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载链接与指定站点域名不匹配，已拒绝发送站点凭据",
						"downloader", dlName, "site", siteRow.Name, "site_id", siteRow.ID, "reason", "site_domain_mismatch")
				}
				return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: indexer.ErrTorrentSiteMismatch.Error()}
			}
			cookie = siteRow.Cookie
			apiKey = strings.TrimSpace(siteRow.APIKey)
			if apiKey == "" {
				apiKey = strings.TrimSpace(siteRow.Token)
			}
			ua = siteRow.UA
			referer = siteRow.URL
			useProxy = siteRow.Proxy > 0
			siteName = siteRow.Name
			isPublicSite = siteRow.Public != 0
			allowedSiteDomain = strings.TrimSpace(siteRow.Domain)
			allowedSiteURL = strings.TrimSpace(siteRow.URL)
		}
		if req.TorrentIn != nil {
			if cookie == "" && strings.TrimSpace(string(req.TorrentIn.SiteCookie)) != "" && !isMaskedSecretValue(string(req.TorrentIn.SiteCookie)) {
				cookie = strings.TrimSpace(string(req.TorrentIn.SiteCookie))
			}
			if ua == "" && strings.TrimSpace(string(req.TorrentIn.SiteUA)) != "" {
				ua = strings.TrimSpace(string(req.TorrentIn.SiteUA))
			}
			if referer == "" && strings.TrimSpace(string(req.TorrentIn.PageURL)) != "" {
				referer = strings.TrimSpace(string(req.TorrentIn.PageURL))
			}
			if !useProxy && bool(req.TorrentIn.SiteProxy) {
				useProxy = true
			}
			if siteName == "" {
				siteName = strings.TrimSpace(string(req.TorrentIn.SiteName))
			}
			if siteRow == nil && bool(req.TorrentIn.SitePublic) {
				isPublicSite = true
			}
		}
		torrentBytes, magnetRedirect, fetchErr := s.fetchTorrentBytes(ctx, uri, cookie, apiKey, ua, referer, useProxy, siteName, allowedSiteDomain, allowedSiteURL)
		if fetchErr != nil {
			// 仅无认证公开直链允许回退交由下载器直拉；私有站、API Key/Cookie 认证、genDlToken 换票接口或非法种子内容必须直接报错
			if indexer.ShouldBlockDirectURLFallback(indexer.FallbackBlockCheck{
				URL:        uri,
				Cookie:     cookie,
				APIKey:     apiKey,
				HasSite:    hasSiteCtx,
				SitePublic: isPublicSite,
				FetchErr:   fetchErr,
			}) {
				if s.deps.Logs != nil {
					logTitle := strings.TrimSpace(string(req.TName))
					if logTitle == "" && req.TorrentIn != nil {
						logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
					}
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载前预拉取种子失败",
						"downloader", dlName, "site", siteName, "title", logTitle, "reason", "fetch_torrent_failed", "error", fetchErr.Error())
				}
				return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: fetchErr.Error()}
			}
			opts.URL = uri
		} else if magnetRedirect != "" {
			opts.Magnet = magnetRedirect
		} else if len(torrentBytes) > 0 {
			opts.TorrentBytes = torrentBytes
			fileName := strings.TrimSpace(string(req.TName))
			if fileName == "" && req.TorrentIn != nil {
				fileName = strings.TrimSpace(string(req.TorrentIn.Title))
			}
			if fileName == "" {
				fileName = "moviepilot.torrent"
			}
			if !strings.HasSuffix(strings.ToLower(fileName), ".torrent") {
				fileName += ".torrent"
			}
			opts.FileName = fileName
		} else {
			opts.URL = uri
		}
	}

	submittedRemoteURLOnly := len(opts.TorrentBytes) == 0 && strings.TrimSpace(opts.Magnet) == "" && strings.TrimSpace(opts.URL) != ""
	preHashes, _ := downloader.ExtractInfoHashes(opts.TorrentBytes, firstNonEmptyAPI(opts.Magnet, opts.URL))
	preHashCandidates := preHashes.Candidates()
	unlockDownloadAdd, lockedDownloadKeys := sharedDownloadAddLocker.LockAll(dlName, preHashCandidates...)
	defer func() {
		if unlockDownloadAdd != nil {
			unlockDownloadAdd()
		}
	}()

	preVerifiedOwned := false
	if len(preHashCandidates) > 0 {
		preCheck := checkExistingTorrentOwnershipForAPI(ctx, s.deps.Downloader, drv, s.deps.DB, dlName, opts, preHashCandidates, false)
		if preCheck.Found {
			if preCheck.ForeignOwned {
				msg := "下载器中已存在相同任务但归属/保存路径不属于当前实例，已拒绝接管以免串扰原任务"
				if s.deps.Logs != nil {
					logTitle := strings.TrimSpace(string(req.TName))
					if logTitle == "" && req.TorrentIn != nil {
						logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
					}
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载命中外部实例同 hash 任务，已拒绝接管且未修改原任务标签",
						"downloader", dlName,
						"title", logTitle,
						"hash", preCheck.MatchedHash,
						"existing_save_path", preCheck.Existing.SavePath,
						"existing_tags", strings.Join(preCheck.Existing.Tags, ","),
						"expected_save_path", opts.SavePath,
						"reason", preCheck.Ownership.Reason,
					)
				}
				return addDownloadResult{
					HTTPStatus: http.StatusConflict,
					Success:    false,
					Message:    msg,
					Data: map[string]any{
						"downloader":    dlName,
						"hash":          preCheck.MatchedHash,
						"foreign_owned": true,
						"reason":        preCheck.Ownership.Reason,
					},
				}
			}
			preVerifiedOwned = true
		}
	}

	startAt := time.Now()
	res, err := drv.AddTorrent(ctx, opts)
	if err != nil {
		if s.deps.Logs != nil {
			logTitle := strings.TrimSpace(string(req.TName))
			if logTitle == "" && req.TorrentIn != nil {
				logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
			}
			s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送种子到下载器失败",
				"downloader", dlName, "title", logTitle, "save_path", savePath, "error", err.Error())
		}
		return addDownloadResult{HTTPStatus: http.StatusOK, Success: false, Message: err.Error()}
	}
	resHash := ""
	resAlreadyExists := false
	resUnconfirmed := false
	if res != nil {
		resHash = strings.TrimSpace(res.Hash)
		resAlreadyExists = res.AlreadyExists
		resUnconfirmed = res.Unconfirmed
	}
	if (submittedRemoteURLOnly && resHash == "" && !resAlreadyExists) || (resUnconfirmed && resHash == "" && !resAlreadyExists) {
		msg := fmt.Sprintf("链接已提交给 %s，但未确认下载任务创建（目标链接可能无法访问或不是有效的 .torrent 文件）", dlName)
		if s.deps.Logs != nil {
			logTitle := strings.TrimSpace(string(req.TName))
			if logTitle == "" && req.TorrentIn != nil {
				logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
			}
			logSite := ""
			if req.TorrentIn != nil && strings.TrimSpace(string(req.TorrentIn.SiteName)) != "" {
				logSite = strings.TrimSpace(string(req.TorrentIn.SiteName))
			} else if siteRow != nil {
				logSite = siteRow.Name
			}
			s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "下载链接已提交但未确认下载器创建任务，跳过历史落库与开始下载通知",
				"downloader", dlName,
				"site", logSite,
				"title", logTitle,
				"reason", "download_task_unconfirmed",
				"span_ms", time.Since(startAt).Milliseconds(),
			)
		}
		return addDownloadResult{
			HTTPStatus: http.StatusOK,
			Success:    false,
			Message:    msg,
			Data: map[string]any{
				"downloader":  dlName,
				"unconfirmed": true,
			},
		}
	}
	if resAlreadyExists {
		if !preVerifiedOwned {
			var postHashes []string
			if resHash != "" {
				postHashes = append(postHashes, resHash)
			}
			postHashes = append(postHashes, preHashCandidates...)
			postCheck := checkExistingTorrentOwnershipForAPI(ctx, s.deps.Downloader, drv, s.deps.DB, dlName, opts, postHashes, true)
			if postCheck.Err != nil || !postCheck.Found {
				verifyReason := "下载器未返回该已存在任务的详细信息，无法核验归属"
				if postCheck.Err != nil {
					verifyReason = postCheck.Err.Error()
				}
				msg := "下载器中已存在相同任务但归属核验失败，已拒绝接管以免串扰外部任务"
				if s.deps.Logs != nil {
					logTitle := strings.TrimSpace(string(req.TName))
					if logTitle == "" && req.TorrentIn != nil {
						logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
					}
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载返回已存在任务但 Post-Add 归属校验失败，已 Fail-Closed 拒绝修改标签与落库",
						"downloader", dlName,
						"title", logTitle,
						"hash", resHash,
						"reason", verifyReason,
					)
				}
				return addDownloadResult{
					HTTPStatus: http.StatusConflict,
					Success:    false,
					Message:    msg,
					Data: map[string]any{
						"downloader":           dlName,
						"hash":                 resHash,
						"ownership_unverified": true,
						"reason":               verifyReason,
					},
				}
			}
			if postCheck.ForeignOwned {
				msg := "下载器中已存在相同任务但归属/保存路径不属于当前实例，已拒绝接管以免串扰原任务"
				if s.deps.Logs != nil {
					logTitle := strings.TrimSpace(string(req.TName))
					if logTitle == "" && req.TorrentIn != nil {
						logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
					}
					s.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "手动推送下载返回已存在外部实例同 hash 任务，已拒绝修改标签与落库",
						"downloader", dlName,
						"title", logTitle,
						"hash", postCheck.MatchedHash,
						"existing_save_path", postCheck.Existing.SavePath,
						"existing_tags", strings.Join(postCheck.Existing.Tags, ","),
						"expected_save_path", opts.SavePath,
						"reason", postCheck.Ownership.Reason,
					)
				}
				return addDownloadResult{
					HTTPStatus: http.StatusConflict,
					Success:    false,
					Message:    msg,
					Data: map[string]any{
						"downloader":    dlName,
						"hash":          postCheck.MatchedHash,
						"foreign_owned": true,
						"reason":        postCheck.Ownership.Reason,
					},
				}
			}
		}
		if resHash != "" {
			if len(opts.Tags) > 0 {
				_ = drv.SetTorrentTags(ctx, []string{resHash}, opts.Tags, true)
			}
			if strings.TrimSpace(opts.Category) != "" {
				_ = drv.SetTorrentCategory(ctx, []string{resHash}, opts.Category)
			}
			// 已有种子重新下单时移除旧「已整理」标签，使自动整理巡检可重新接管入库
			_ = downloader.RemoveTorrentTags(ctx, drv, []string{resHash}, []string{downloader.TransferredTag})
		}
	}

	// 5. 推送成功后写入存量 downloadhistory 表，确保「下载历史」与后续整理联动闭环
	if s.deps.DB != nil {
		if torrentName == "" && res != nil {
			torrentName = strings.TrimSpace(res.Name)
		}
		// 仅当前置未拿到 torrentName（如裸链接仅在下载器返回后得知 res.Name）时，补充执行一次词法识别
		if !parsedTorrentAttempted && (seasons == "" || episodes == "" || mType == "" || !hasRealMediaTitle) && s.deps.Recognizer != nil && torrentName != "" {
			parsedTorrentAttempted = true
			if pm, perr := s.deps.Recognizer.Parse(ctx, torrentName, torrentDesc, nil, false); perr == nil && pm != nil {
				parsedTorrent = pm
				if mType == "" && pm.Type != "" && pm.Type != domain.MediaTypeUnknown {
					mType = string(pm.Type)
				}
				if domain.NormalizeMediaType(mType) == domain.MediaTypeTV || seasons != "" {
					pS, pE := formatParsedSeasonEpisodes(pm)
					if seasons == "" && pS != "" {
						seasons = pS
					}
					if episodes == "" && pE != "" {
						episodes = pE
					}
				}
			}
		}
		if mType == "" && torrentCat != "" {
			mType = inferKnownMediaTypeFromHint(torrentCat)
		}
		mediaType := string(domain.MediaTypeUnknown)
		if mType != "" {
			if norm := domain.NormalizeMediaType(mType); norm != domain.MediaTypeUnknown {
				mediaType = string(norm)
			} else {
				mediaType = mType
			}
		}
		if posterURL == "" && !detailAttempted && tmdbID > 0 && s.deps.Metadata != nil {
			qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			if mRes, merr := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
				TMDBID:    tmdbID,
				MediaType: domain.NormalizeMediaType(mediaType),
			}); merr == nil && mRes != nil && mRes.Media != nil {
				applyMediaDetail(mRes.Media)
			}
			cancel()
		}
		if !hasRealMediaTitle {
			mediaTitle, parsedTorrent = resolveDownloadFallbackTitle(ctx, s.deps.Recognizer, parsedTorrent, torrentName, torrentDesc)
			if mediaYear == "" && parsedTorrent != nil && strings.TrimSpace(parsedTorrent.Year) != "" {
				mediaYear = strings.TrimSpace(parsedTorrent.Year)
			}
		}
		titleIsFallback := !hasRealMediaTitle && mediaTitle != ""
		if backdropURL == "" {
			backdropURL = posterURL
		}
		username := strings.TrimSpace(string(req.Username))
		if username == "" {
			if p, ok := PrincipalFromContext(ctx); ok && p != nil && p.User != nil {
				username = p.User.Name
			}
		}
		hash := ""
		if res != nil {
			hash = strings.TrimSpace(res.Hash)
		}
		if hash == "" {
			hash = strings.ToLower(strings.TrimSpace(preHashes.Primary()))
		}
		subscribeID := int64(req.SubscribeID)
		if subscribeID <= 0 {
			subscribeID = int64(req.SubID)
		}
		if subscribeID < 0 {
			subscribeID = 0
		}
		// 若添加前未提取到 hash（例如裸 URL）或下载器返回了未加锁的规范 hash，补持 (downloader, hash) 互斥锁再查重落库。
		if hash != "" {
			resLockKey := strings.ToLower(strings.TrimSpace(dlName)) + "\x00" + strings.ToLower(hash)
			if _, alreadyLocked := lockedDownloadKeys[resLockKey]; !alreadyLocked {
				if unlockDownloadAdd != nil {
					unlockDownloadAdd()
				}
				unlockDownloadAdd, lockedDownloadKeys = sharedDownloadAddLocker.LockAll(dlName, hash)
			}
		}
		histSavePath := stripLocalStoragePrefix(opts.SavePath)
		if histSavePath == "" {
			histSavePath = "/"
		}
		histCheckHashes := make([]string, 0, 1+len(preHashCandidates))
		if hash != "" {
			histCheckHashes = append(histCheckHashes, hash)
		}
		histCheckHashes = append(histCheckHashes, preHashCandidates...)
		skipHistInsert := hasExistingDownloadHistoryLocked(ctx, s.deps.DB, dlName, resAlreadyExists, histCheckHashes...)
		if !skipHistInsert {
			histRow := &db.DownloadHistoryRow{
				Path:               histSavePath,
				Type:               mediaType,
				Title:              mediaTitle,
				Year:               mediaYear,
				TMDBID:             tmdbID,
				IMDBID:             imdbID,
				DoubanID:           doubanID,
				BangumiID:          bangumiID,
				AniListID:          anilistID,
				MediaSource:        mediaSource,
				MediaID:            mediaID,
				Seasons:            seasons,
				Episodes:           episodes,
				Image:              backdropURL,
				Poster:             posterURL,
				Downloader:         dlName,
				DownloadHash:       hash,
				TorrentName:        torrentName,
				TorrentDescription: torrentDesc,
				TorrentSite:        torrentSite,
				Username:           username,
				Channel:            channel,
			}
			if subscribeID > 0 {
				subIDCopy := subscribeID
				histRow.SubscribeID = &subIDCopy
			}
			_, _ = s.deps.DB.InsertDownloadHistory(ctx, histRow)
		}
		if s.deps.Bus != nil && !resAlreadyExists && !skipHistInsert {
			titleYear := mediaTitle
			if mediaYear != "" && !strings.Contains(titleYear, mediaYear) {
				titleYear = fmt.Sprintf("%s (%s)", mediaTitle, mediaYear)
			}
			seasonEp := strings.TrimSpace(seasons + episodes)
			sizeText := ""
			var sizeBytes int64
			pageURL := ""
			seeders := 0
			volFactor := ""
			hrText := ""
			labelsText := ""
			pubDate := ""
			freeDate := ""
			if req.TorrentIn != nil {
				pageURL = strings.TrimSpace(string(req.TorrentIn.PageURL))
				seeders = int(req.TorrentIn.Seeders)
				volFactor = strings.TrimSpace(string(req.TorrentIn.VolumeFactor))
				if req.TorrentIn.HitAndRun {
					hrText = "是"
				}
				labelsText = strings.Join(req.TorrentIn.Labels, ", ")
				pubDate = strings.TrimSpace(string(req.TorrentIn.PubDate))
				freeDate = strings.TrimSpace(string(req.TorrentIn.FreeDate))
				sizeBytes = int64(req.TorrentIn.Size)
				sizeText = indexer.FormatTorrentSizeForDisplay(sizeBytes)
			}
			resTerm := ""
			resEffect := ""
			webSource := ""
			if s.deps.Recognizer != nil && torrentName != "" {
				if parsed, perr := s.deps.Recognizer.Parse(ctx, torrentName, "", nil, true); perr == nil && parsed != nil {
					resTerm = domain.FormatResourceTerm(parsed)
					resEffect = strings.TrimSpace(parsed.ResourceEffect)
					webSource = strings.TrimSpace(parsed.WebSource)
				}
			}
			dlCategory := mCat
			if dlCategory == "" && req.MediaIn != nil {
				dlCategory = strings.TrimSpace(string(req.MediaIn.Category))
			}
			if dlCategory == "" && req.TorrentIn != nil {
				dlCategory = strings.TrimSpace(string(req.TorrentIn.Category))
			}
			dlPayload := map[string]any{
				"download_hash":     hash,
				"downloader":        strings.TrimSpace(dlName),
				"save_path":         stripLocalStoragePrefix(opts.SavePath),
				"title":             mediaTitle,
				"title_year":        titleYear,
				"type":              mediaType,
				"category":          dlCategory,
				"season_fmt":        seasons,
				"season_episode":    seasonEp,
				"download_episodes": episodes,
				"site_name":         torrentSite,
				"webSource":         webSource,
				"resource_term":     resTerm,
				"resource_effect":   resEffect,
				"size":              sizeText,
				"original_name":     torrentName,
				"torrent_title":     torrentName,
				"page_url":          pageURL,
				"description":       indexer.CleanTorrentDescriptionForDisplay(torrentDesc, torrentName, mediaTitle),
				"seeders":           seeders,
				"volume_factor":     volFactor,
				"hit_and_run":       hrText,
				"labels":            labelsText,
				"pubdate":           indexer.NormalizeRSSPubDate(pubDate),
				"freedate":          indexer.NormalizeRSSPubDate(freeDate),
				"image":             backdropURL,
				"username":          username,
			}
			if sizeBytes > 0 {
				dlPayload["size_bytes"] = sizeBytes
			}
			if subscribeID > 0 {
				dlPayload["subscribe_id"] = subscribeID
			}
			if tmdbID > 0 {
				dlPayload["tmdbid"] = tmdbID
			}
			if genreIDs != nil {
				dlPayload["genre_ids"] = genreIDs
			}
			if doubanID != "" {
				dlPayload["doubanid"] = doubanID
			}
			if bangumiID > 0 {
				dlPayload["bangumiid"] = bangumiID
			}
			if anilistID > 0 {
				dlPayload["anilistid"] = anilistID
			}
			if imdbID != "" {
				dlPayload["imdbid"] = imdbID
			}
			if mediaSource != "" {
				dlPayload["media_source"] = mediaSource
			}
			if mediaID != "" {
				dlPayload["media_id"] = mediaID
			}
			if titleIsFallback {
				dlPayload["title_is_fallback"] = true
			}
			s.deps.Bus.Publish(ctx, domain.EventDownloadAdded, dlPayload)
		}
	}

	resName := ""
	if res != nil {
		resName = res.Name
	}
	if s.deps.Logs != nil {
		logSite := ""
		if req.TorrentIn != nil && strings.TrimSpace(string(req.TorrentIn.SiteName)) != "" {
			logSite = strings.TrimSpace(string(req.TorrentIn.SiteName))
		} else if siteRow != nil {
			logSite = siteRow.Name
		}
		logTitle := strings.TrimSpace(string(req.TName))
		if logTitle == "" {
			logTitle = strings.TrimSpace(string(req.Title))
		}
		if logTitle == "" && req.TorrentIn != nil {
			logTitle = strings.TrimSpace(string(req.TorrentIn.Title))
		}
		if logTitle == "" && res != nil {
			logTitle = strings.TrimSpace(res.Name)
		}
		s.deps.Logs.Logger(domain.ScopeDownload).InfoContext(ctx, fmt.Sprintf("已推送下载任务至 %s", dlName),
			"downloader", dlName,
			"site", logSite,
			"title", logTitle,
			"hash", resHash,
			"save_path", opts.SavePath,
			"category", opts.Category,
			"tags", strings.Join(opts.Tags, ","),
			"span_ms", time.Since(startAt).Milliseconds(),
		)
	}
	return addDownloadResult{
		HTTPStatus: http.StatusOK,
		Success:    true,
		Message:    "已推送下载任务到 " + dlName,
		Downloader: dlName,
		Hash:       resHash,
		Name:       resName,
		SavePath:   stripLocalStoragePrefix(opts.SavePath),
		Data: map[string]any{
			"downloader": dlName,
			"hash":       resHash,
			"name":       resName,
		},
	}
}

var errTorrentNotBencodeHTML = indexer.ErrTorrentNotBencodeHTML

func hostMatchesSiteDomain(host, siteDom string) bool {
	if host == "" || siteDom == "" {
		return false
	}
	if host == siteDom || strings.HasSuffix(host, "."+siteDom) || strings.HasSuffix(siteDom, "."+host) {
		return true
	}
	// 兼容 API 域名（如 api.m-team.cc）与站点表存的兄弟子域（如 kp.m-team.cc / next.m-team.cc）同根匹配
	if parent, ok := strings.CutPrefix(host, "api."); ok && isRegistrableBaseDomain(parent) {
		return siteDom == parent || strings.HasSuffix(siteDom, "."+parent)
	}
	return false
}

func isRegistrableBaseDomain(dom string) bool {
	if !strings.Contains(dom, ".") {
		return false
	}
	switch dom {
	case "co.uk", "org.uk", "ac.uk", "gov.uk",
		"com.cn", "net.cn", "org.cn", "gov.cn", "edu.cn",
		"com.hk", "com.tw", "com.au", "co.jp", "ne.jp", "or.jp":
		return false
	}
	return true
}

func (s *Server) matchSiteForDownload(ctx context.Context, uri, pageURL string, siteIDRaw any, siteNameHint string) *db.SiteRow {
	return matchSiteForDownloadWithDB(ctx, s.deps.DB, uri, pageURL, siteIDRaw, siteNameHint)
}

func matchSiteForDownloadWithDB(ctx context.Context, database *db.DB, uri, pageURL string, siteIDRaw any, siteNameHint string) *db.SiteRow {
	if database == nil {
		return nil
	}
	sites, err := database.ListSites(ctx)
	if err != nil || len(sites) == 0 {
		return nil
	}
	var wantID int64
	switch v := siteIDRaw.(type) {
	case float64:
		wantID = int64(v)
	case int:
		wantID = int64(v)
	case int64:
		wantID = v
	case json.Number:
		if n, err := v.Int64(); err == nil {
			wantID = n
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			wantID = n
		}
	}
	wantName := strings.TrimSpace(siteNameHint)
	candidateHosts := make([]string, 0, 2)
	for _, rawURL := range []string{uri, pageURL} {
		if pu, perr := url.Parse(strings.TrimSpace(rawURL)); perr == nil && pu != nil && pu.Hostname() != "" {
			h := strings.ToLower(strings.TrimPrefix(pu.Hostname(), "www."))
			if h != "" {
				candidateHosts = append(candidateHosts, h)
			}
		}
	}
	if wantID > 0 {
		for i := range sites {
			if sites[i].ID == wantID {
				cp := sites[i]
				return &cp
			}
		}
	}
	if wantName != "" {
		for i := range sites {
			if strings.EqualFold(sites[i].Name, wantName) {
				cp := sites[i]
				return &cp
			}
		}
	}
	if len(candidateHosts) > 0 {
		for i := range sites {
			st := sites[i]
			dom := indexer.NormalizeDomain(st.Domain)
			urlDom := indexer.NormalizeDomain(st.URL)
			for _, host := range candidateHosts {
				if hostMatchesSiteDomain(host, dom) || hostMatchesSiteDomain(host, urlDom) {
					cp := st
					return &cp
				}
			}
		}
	}
	return nil
}

func (s *Server) fetchTorrentBytes(ctx context.Context, uri, cookie, apiKey, ua, referer string, useProxy bool, siteName, allowedSiteDomain, allowedSiteURL string) ([]byte, string, error) {
	httpCli := &http.Client{
		Timeout:   25 * time.Second,
		Transport: s.sharedHTTPTransport(ctx, useProxy),
	}
	res, err := fetchTorrentWithSiteClient(ctx, httpCli, indexer.TorrentFetchOptions{
		URL:               uri,
		Cookie:            cookie,
		APIKey:            apiKey,
		UA:                ua,
		Referer:           referer,
		SiteName:          siteName,
		AllowedSiteDomain: allowedSiteDomain,
		AllowedSiteURL:    allowedSiteURL,
	})
	if err != nil {
		return nil, "", err
	}
	return res.TorrentBytes, res.Magnet, nil
}

func (s *Server) handleStartDownload(w http.ResponseWriter, r *http.Request) {
	s.controlDownload(w, r, "start")
}

func (s *Server) handleStopDownload(w http.ResponseWriter, r *http.Request) {
	s.controlDownload(w, r, "stop")
}

func (s *Server) handleDeleteDownload(w http.ResponseWriter, r *http.Request) {
	s.controlDownload(w, r, "delete")
}

func (s *Server) controlDownload(w http.ResponseWriter, r *http.Request, action string) {
	if s.deps.Downloader == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "下载器未初始化"})
		return
	}
	hash := strings.TrimSpace(r.PathValue("hash"))
	if hash == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少下载任务 hash")
		return
	}
	dlName := strings.TrimSpace(r.URL.Query().Get("name"))
	names := s.deps.Downloader.ListNames()
	if dlName != "" {
		if _, err := s.deps.Downloader.Get(dlName); err != nil {
			writeDetailError(w, http.StatusNotFound, "下载器实例不存在")
			return
		}
		names = []string{dlName}
	}
	deleteFiles := r.URL.Query().Get("delete_files") == "true" || r.URL.Query().Get("delete_files") == "1"

	availableDrivers := 0
	foundHash := false
	var lastOpErr error
	for _, n := range names {
		drv, err := s.deps.Downloader.Get(n)
		if err != nil || drv == nil {
			continue
		}
		availableDrivers++
		matchedItem, targetHash, found, lerr := findTorrentInDriver(r.Context(), drv, hash)
		if lerr != nil {
			lastOpErr = lerr
			continue
		}
		if !found {
			continue
		}
		foundHash = true
		switch action {
		case "start":
			err = drv.StartTorrents(r.Context(), []string{targetHash})
		case "stop":
			err = drv.StopTorrents(r.Context(), []string{targetHash})
		case "delete":
			_, err = drv.RemoveTorrents(r.Context(), []string{targetHash}, deleteFiles)
			if err == nil {
				releaseSubscribeLeasesForTorrent(s.deps.SubscribeChain, hash, targetHash, matchedItem)
			}
		}
		if err == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: true})
			return
		}
		lastOpErr = err
	}
	if !foundHash {
		if availableDrivers == 0 && lastOpErr == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "没有可用的下载器实例"})
			return
		}
		if !foundHash && lastOpErr == nil {
			writeDetailError(w, http.StatusNotFound, "下载任务不存在")
			return
		}
	}
	errMsg := "操作下载任务失败"
	if lastOpErr != nil {
		errMsg = lastOpErr.Error()
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: errMsg})
}

// ==================== /api/v1/transfer/* ====================

type manualTransferRequest struct {
	Path                  string                   `json:"path"`
	Src                   string                   `json:"src"`
	SrcStorage            string                   `json:"src_storage"`
	FileItems             []manualTransferFileItem `json:"fileitems"`
	TargetPath            string                   `json:"target_path"`
	TargetStorage         string                   `json:"target_storage"`
	DestRoot              string                   `json:"dest_root"`
	TransferType          string                   `json:"transfer_type"`
	EpisodeOffset         string                   `json:"episode_offset"`
	EpisodeFormat         string                   `json:"episode_format,omitempty"`
	EpisodeGroup          string                   `json:"episode_group"`
	EpisodePart           string                   `json:"episode_part"`
	CustomWords           string                   `json:"custom_words"`
	Subtitle              string                   `json:"subtitle"`
	MediaType             string                   `json:"type_name"`
	MediaSource           string                   `json:"media_source,omitempty"`
	MediaID               string                   `json:"media_id,omitempty"`
	TMDBID                int                      `json:"tmdbid"`
	DoubanID              string                   `json:"doubanid"`
	BangumiID             int                      `json:"bangumiid"`
	AniListID             int                      `json:"anilistid,omitempty"`
	SubscribeID           int64                    `json:"subscribe_id"`
	Season                *int                     `json:"season"`
	Episodes              []int                    `json:"episodes"`
	Part                  string                   `json:"part"`
	MinFileSize           flexJSONFloat64          `json:"min_filesize,omitempty"`
	Scrape                *bool                    `json:"scrape,omitempty"`
	GenerateStrm          *bool                    `json:"generate_strm,omitempty"`
	FromHistory           bool                     `json:"from_history,omitempty"`
	DownloadHash          string                   `json:"download_hash"`
	LibraryTypeFolder     *bool                    `json:"library_type_folder"`
	LibraryCategoryFolder *bool                    `json:"library_category_folder"`
	NonRapidStrategy      string                   `json:"non_rapid_strategy"`
	OverwriteMode         string                   `json:"overwrite_mode"`
	LogID                 int64                    `json:"logid"`
	LogIDs                []int64                  `json:"logids"`
	Reorganize            bool                     `json:"reorganize"`
	CleanupOldDest        *bool                    `json:"cleanup_old_dest"`
	Background            bool                     `json:"background"`
	DryRun                bool                     `json:"dry_run"`
}

func (s *Server) handleManualTransfer(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type manualFileItem = manualTransferFileItem
	var req manualTransferRequest
	if err := decodeJSONBody(r, &req); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeTransfer).WarnContext(r.Context(), "手动整理请求参数解析失败", "error", err.Error())
		}
		writeDetailError(w, http.StatusBadRequest, "手动整理参数无效: "+err.Error())
		return
	}

	// BUG-206：与 transfer/name 预览统一季号边界 [0, 100]，越界一律返回 400
	if req.Season != nil && (*req.Season < 0 || *req.Season > 100) {
		writeDetailError(w, http.StatusBadRequest, "季号必须在 0 到 100 之间")
		return
	}
	// BUG-067：严格校验整理模式枚举，禁止非法值静默降级为 copy；
	// H10-R30-05：历史失败记录曾写入伪模式 "organize"，重整理入口将其规范化为空由目录策略推导真实模式，其余非法值仍严格返回 400。
	var (
		parsedReqMode    chain.TransferMode
		hasParsedReqMode bool
	)
	if rawTT := strings.TrimSpace(req.TransferType); rawTT != "" {
		if strings.EqualFold(rawTT, "organize") {
			req.TransferType = ""
		} else if pm, ok := chain.ParseTransferMode(rawTT); !ok {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的整理模式: %s", rawTT))
			return
		} else {
			parsedReqMode = pm
			hasParsedReqMode = true
		}
	}
	// BUG-209：校验手动整理透传的非秒传策略枚举
	if rawNRS := strings.TrimSpace(req.NonRapidStrategy); rawNRS != "" {
		if _, ok := domain.ParseNonRapidStrategy(rawNRS); !ok {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的非秒传上传策略: %s", rawNRS))
			return
		}
	}
	if rawOV := strings.ToLower(strings.TrimSpace(req.OverwriteMode)); rawOV != "" {
		switch rawOV {
		case "never", "size", "latest", "always":
		default:
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的覆盖模式: %s", strings.TrimSpace(req.OverwriteMode)))
			return
		}
	}
	// 对齐非 TMDB 媒体源绑定契约（media_source / media_id -> tmdbid / doubanid / bangumiid / anilistid）
	resolvedTMDB, resolvedDouban, resolvedBangumi, resolvedAniList, extIDErr := resolveManualExternalMediaIDs(
		req.MediaSource, req.MediaID, req.TMDBID, req.DoubanID, req.BangumiID, req.AniListID,
	)
	if extIDErr != nil {
		writeDetailError(w, http.StatusBadRequest, extIDErr.Error())
		return
	}
	req.TMDBID = resolvedTMDB
	req.DoubanID = resolvedDouban
	req.BangumiID = resolvedBangumi
	req.AniListID = resolvedAniList
	// BUG-066：严格校验目标存储白名单，未知存储一律返回 400，禁止回退本地写入并污染历史
	explicitTargetStorage, okTargetStorage := s.resolveAllowedStorageSlug(ctx, req.TargetStorage, true)
	if !okTargetStorage {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的目标存储类型: %s", strings.TrimSpace(req.TargetStorage)))
		return
	}
	// GY-01：显式 target_storage=local 不得搭配任意云盘上传/秒传/云内移动模式，前置 400 Fail-Closed
	if hasParsedReqMode && chain.IsCloudTransferMode(parsedReqMode) && explicitTargetStorage == "local" {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("云盘整理模式（%s）不支持本地目标存储（local）", parsedReqMode))
		return
	}
	if _, okSrcStorage := s.resolveAllowedStorageSlug(ctx, req.SrcStorage, true); !okSrcStorage {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的源存储类型: %s", strings.TrimSpace(req.SrcStorage)))
		return
	}

	// 兼容单文件 path/src 与多选批量 fileitems
	items := make([]manualFileItem, 0, max(1, len(req.FileItems)))
	if len(req.FileItems) > 0 {
		for _, it := range req.FileItems {
			if strings.TrimSpace(it.Path) != "" {
				if strings.TrimSpace(it.Storage) == "" {
					it.Storage = strings.TrimSpace(req.SrcStorage)
				}
				items = append(items, it)
			}
		}
	}
	if len(items) == 0 {
		srcPath := strings.TrimSpace(req.Path)
		if srcPath == "" {
			srcPath = strings.TrimSpace(req.Src)
		}
		if srcPath != "" {
			items = append(items, manualFileItem{Storage: strings.TrimSpace(req.SrcStorage), Path: srcPath})
		}
	}
	if len(items) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "缺少源文件路径"})
		return
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken && explicitTargetStorage == "local" {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "manual_transfer",
			Storage:    "local",
			Total:      len(items),
			Failed:     len(items),
			TargetPath: firstNonEmptyString(req.DestRoot, req.TargetPath),
			Warn:       true,
			Reason:     "api_token_local_forbidden",
		})
		writeDetailError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139/guangya/gdrive），禁止通过手动整理对本地存储执行读写或移动操作")
		return
	}

	isReorgReqPre := req.Reorganize || req.LogID > 0 || len(req.LogIDs) > 0
	for i := range items {
		stName, okSt := s.resolveAllowedStorageSlug(ctx, items[i].Storage, true)
		if !okSt {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的源存储类型: %s", strings.TrimSpace(items[i].Storage)))
			return
		}
		items[i].Storage = stName
		if stName == "" || stName == "local" {
			if isAPIToken {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "manual_transfer",
					Storage:    "local",
					Total:      len(items),
					Failed:     len(items),
					TargetPath: items[i].Path,
					Warn:       true,
					Reason:     "api_token_local_forbidden",
				})
				writeDetailError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139/guangya/gdrive），禁止通过手动整理对本地存储执行读写或移动操作")
				return
			}
			// 非 dry_run 且非重新整理（无 2A 旧历史接管）时直接强制源文件真实存在；
			// dry_run 或重新整理场景同样前置拦截相对路径、.. 路径穿越及 /config、/etc 等全部敏感目录。
			mustExistNow := !req.DryRun && !isReorgReqPre
			cleanSrc, status, msg := s.validateManualLocalPath(items[i].Path, mustExistNow, false)
			if status != 0 {
				writeDetailError(w, status, "非法的源文件路径: "+msg)
				return
			}
			items[i].Path = cleanSrc
		} else {
			if domain.HasDotDotSegment(items[i].Path) {
				writeDetailError(w, http.StatusForbidden, "非法的源文件路径: 禁止路径穿越")
				return
			}
			if explicitTargetStorage == "local" {
				writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("云盘存储（%s）暂不支持直接整理到本地存储", stName))
				return
			}
			if IsSupportedCloudStorage(explicitTargetStorage) && NormalizeCloudStorageSlug(explicitTargetStorage) != NormalizeCloudStorageSlug(stName) {
				writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("暂不支持跨云盘整理（%s -> %s）", stName, explicitTargetStorage))
				return
			}
			if hasParsedReqMode && chain.IsCloudTransferMode(parsedReqMode) && parsedReqMode != chain.TransferModeCloud115Move {
				writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("云盘上传/秒传模式（%s）仅支持本地源存储（local），不支持云盘源存储（%s）", parsedReqMode, stName))
				return
			}
		}
	}

	// 若用户选中本地 BDMV 原盘（根目录 / BDMV / STREAM / 00001.m2ts 任一层），统一归位为整盘根目录并去重；
	// 普通本地目录与云盘（u115 / u139）目录均复用共享的原盘/除杂护栏递归展开正片视频，严禁把文件夹当单文件重命名成 .mkv。
	hintType := domain.NormalizeMediaType(req.MediaType)
	expanded := make([]manualFileItem, 0, len(items))
	seenBlurayRoots := make(map[string]bool)
	preloadedU115Dirs := make(map[string][]cloud115.FileItem)
	preloadedU139Dirs := make(map[string][]cloud139.FileItem)
	preloadedGuangyaDirs := make(map[string][]cloudguangya.FileItem)
	preloadedGDriveDirs := make(map[string][]cloudgdrive.FileItem)
	dirExpanded := false
	skippedCloudBlurays := 0
	excludedByWords := 0
	var excludeMatcher *chain.TransferExcludeMatcher
	getExcludeMatcher := func() *chain.TransferExcludeMatcher {
		if excludeMatcher == nil {
			excludeMatcher = chain.LoadTransferExcludeMatcher(ctx, s.deps.DB)
		}
		return excludeMatcher
	}
	for _, it := range items {
		stName := strings.ToLower(strings.TrimSpace(it.Storage))
		if stName == "" || stName == "local" {
			if bdRoot, ok := chain.ResolveBlurayRootDir(it.Path); ok {
				cleanRoot := filepath.Clean(bdRoot)
				if !seenBlurayRoots[cleanRoot] {
					seenBlurayRoots[cleanRoot] = true
					expanded = append(expanded, manualFileItem{
						Storage:    it.Storage,
						Path:       cleanRoot,
						Name:       filepath.Base(cleanRoot),
						SearchRoot: filepath.Dir(cleanRoot),
					})
				}
				continue
			}
			if info, statErr := os.Stat(it.Path); statErr == nil && info.IsDir() {
				dirExpanded = true
				foundPaths := chain.CollectLocalVideoFilesForMedia(it.Path, hintType)
				matcher := getExcludeMatcher()
				for _, p := range foundPaths {
					cleanP := filepath.Clean(p)
					if matched, _ := matcher.Match(cleanP, it.Path); matched {
						excludedByWords++
						continue
					}
					if chain.IsLocalBlurayDir(cleanP) {
						if seenBlurayRoots[cleanP] {
							continue
						}
						seenBlurayRoots[cleanP] = true
					}
					expanded = append(expanded, manualFileItem{
						Storage:    it.Storage,
						Path:       cleanP,
						Name:       filepath.Base(cleanP),
						SearchRoot: it.Path,
					})
				}
				continue
			}
			it.SearchRoot = filepath.Dir(it.Path)
			expanded = append(expanded, it)
			continue
		}

		// 云端存储（115 / 移动云盘等）：区分文件夹与文件，文件夹递归展开正片视频并预热目录缓存
		cloudRes, cloudErr := s.expandCloudManualTransferItem(ctx, stName, it)
		if cloudErr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: cloudErr.Error()})
			return
		}
		if cloudRes != nil && cloudRes.Expanded {
			dirExpanded = true
			skippedCloudBlurays += cloudRes.SkippedBlurays
			excludedByWords += cloudRes.ExcludedByWords
			for k, v := range cloudRes.PreloadedU115 {
				preloadedU115Dirs[k] = v
			}
			for k, v := range cloudRes.PreloadedU139 {
				preloadedU139Dirs[k] = v
			}
			for k, v := range cloudRes.PreloadedGuangya {
				preloadedGuangyaDirs[k] = v
			}
			for k, v := range cloudRes.PreloadedGDrive {
				preloadedGDriveDirs[k] = v
			}
			expanded = append(expanded, cloudRes.Items...)
			continue
		}
		expanded = append(expanded, it)
	}
	items = expanded
	if len(items) == 0 && dirExpanded {
		msg := "目录内未发现可整理的正片视频文件"
		if excludedByWords > 0 && skippedCloudBlurays == 0 {
			msg = fmt.Sprintf("目录内 %d 个视频文件均命中整理屏蔽词，已跳过", excludedByWords)
		} else if skippedCloudBlurays > 0 {
			msg = "目录内仅检测到云端蓝光原盘（BDMV），暂不支持拆散单文件整理"
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: msg})
		return
	}

	// 按最小文件体积阈值（MB）统一过滤，保证 dry_run 预览与实盘执行一致。
	minFileSizeMB := float64(req.MinFileSize)
	filteredByMinSize := 0
	if minFileSizeMB > 0 {
		minBytes := int64(minFileSizeMB * 1024 * 1024)
		kept := make([]manualFileItem, 0, len(items))
		for _, it := range items {
			sz, known := s.resolveManualItemFileSize(ctx, it, preloadedU115Dirs, preloadedU139Dirs, preloadedGuangyaDirs, preloadedGDriveDirs)
			if known && sz < minBytes {
				filteredByMinSize++
				continue
			}
			kept = append(kept, it)
		}
		items = kept
		if len(items) == 0 && filteredByMinSize > 0 {
			msg := fmt.Sprintf("全部 %d 个文件小于最小文件体积阈值（%g MB），已跳过", filteredByMinSize, minFileSizeMB)
			if req.DryRun {
				writeJSON(w, http.StatusOK, APIResponse{
					Success: true,
					Message: msg,
					Data: map[string]any{
						"items":                    []map[string]any{},
						"filtered_by_min_filesize": filteredByMinSize,
					},
				})
				return
			}
			writeJSON(w, http.StatusOK, APIResponse{
				Success: false,
				Message: msg,
				Data: map[string]any{
					"filtered_by_min_filesize": filteredByMinSize,
				},
			})
			return
		}
	}

	blurayTotal := 0
	for _, it := range items {
		stName := strings.ToLower(strings.TrimSpace(it.Storage))
		if (stName == "" || stName == "local") && chain.IsLocalBlurayDir(it.Path) {
			blurayTotal++
		}
	}

	explicitDestRoot := strings.TrimSpace(req.DestRoot)
	explicitRelTarget := strings.TrimSpace(req.TargetPath)
	// 若前端把绝对目标根目录传在 target_path（例如 "/media" 或与 dest_root 相同），视为 destRoot 而非相对文件名，保留 RenderRenamePath 自动重命名
	if strings.HasPrefix(explicitRelTarget, "/") {
		if explicitDestRoot == "" {
			explicitDestRoot = explicitRelTarget
		}
		explicitRelTarget = ""
	} else if explicitRelTarget != "" && explicitRelTarget == explicitDestRoot {
		explicitRelTarget = ""
	}
	if explicitRelTarget != "" && domain.HasDotDotSegment(explicitRelTarget) {
		writeDetailError(w, http.StatusForbidden, "非法的目标路径: 禁止路径穿越")
		return
	}
	if explicitDestRoot != "" {
		if domain.HasDotDotSegment(explicitDestRoot) {
			writeDetailError(w, http.StatusForbidden, "非法的目标目录: 禁止路径穿越")
			return
		}
		if !IsSupportedCloudStorage(explicitTargetStorage) {
			cleanDestRoot, status, msg := s.validateManualLocalPath(explicitDestRoot, false, true)
			if status != 0 {
				writeDetailError(w, status, "非法的目标目录: "+msg)
				return
			}
			explicitDestRoot = cleanDestRoot
		} else if !strings.HasPrefix(explicitDestRoot, "/") {
			writeDetailError(w, http.StatusBadRequest, "云端目标目录必须以 / 开头")
			return
		}
	}

	isReorgReq := req.Reorganize || req.LogID > 0 || len(req.LogIDs) > 0
	cleanupOldDest := isReorgReq
	if req.CleanupOldDest != nil {
		cleanupOldDest = *req.CleanupOldDest
	}

	// 汇总待替换的旧整理历史 ID（单条 logid 与批量 logids 均兼容）
	oldLogIDs := make([]int64, 0, len(req.LogIDs)+1)
	seenOldLog := make(map[int64]bool)
	if req.LogID > 0 {
		seenOldLog[req.LogID] = true
		oldLogIDs = append(oldLogIDs, req.LogID)
	}
	for _, lid := range req.LogIDs {
		if lid > 0 && !seenOldLog[lid] {
			seenOldLog[lid] = true
			oldLogIDs = append(oldLogIDs, lid)
		}
	}

	// 若未目录展开且前端按条传入等长 logids，按索引精准绑定旧历史 ID，避免单项被取消/失败时误删其他旧记录
	perItemOldLogID := !dirExpanded && len(req.LogIDs) == len(items) && len(items) > 1

	// 整理前先快照全部关联旧历史的目标信息（先新后旧防丢片，也供目标存储回退与 2A 源文件缺失接管使用）
	oldSnapByID := make(map[int64]*transferHistoryDestSnapshot, len(oldLogIDs))
	for _, lid := range oldLogIDs {
		if snap, err := s.loadTransferHistoryDestSnapshot(ctx, lid); err == nil && snap != nil {
			oldSnapByID[lid] = snap
		}
	}
	resolveItemOldLogIDsAndSnaps := func(idx int, srcPath string) ([]int64, []*transferHistoryDestSnapshot) {
		var ids []int64
		if perItemOldLogID && req.LogIDs[idx] > 0 {
			ids = []int64{req.LogIDs[idx]}
		} else if len(items) == 1 && len(oldLogIDs) > 0 {
			ids = oldLogIDs
		} else if len(oldLogIDs) > 0 {
			cleanSrc := filepath.Clean(strings.TrimSpace(srcPath))
			for _, lid := range oldLogIDs {
				if snap := oldSnapByID[lid]; snap != nil && strings.TrimSpace(snap.Src) != "" {
					if filepath.Clean(strings.TrimSpace(snap.Src)) == cleanSrc {
						ids = append(ids, lid)
					}
				}
			}
		}
		snaps := make([]*transferHistoryDestSnapshot, 0, len(ids))
		for _, lid := range ids {
			if snap := oldSnapByID[lid]; snap != nil {
				snaps = append(snaps, snap)
			}
		}
		return ids, snaps
	}

	explicitExternalID := req.TMDBID > 0 || strings.TrimSpace(req.DoubanID) != "" || req.BangumiID > 0 || req.AniListID > 0
	episodeGroup := strings.TrimSpace(req.EpisodeGroup)
	episodeFormat := strings.TrimSpace(req.EpisodeFormat)
	partHintReq := strings.TrimSpace(req.Part)
	if partHintReq == "" {
		partHintReq = strings.TrimSpace(req.EpisodePart)
	}

	type manualResolveResult struct {
		rawTarget         string
		destStorage       string
		destRoot          string
		sourceRoot        string
		transferType      string
		scraping          bool
		skipStrm          bool
		episodeGroup      string
		effectiveSeason   *int
		effectiveEpisodes []int
		parsed            *domain.ParsedMedia
		media             *domain.MediaInfo
		isBlurayDir       bool
		recognized        bool
		metaErr           error
	}

	reqSubtitle := strings.TrimSpace(req.Subtitle)
	reqCustomWords := parseTemporaryCustomWords(req.CustomWords)
	var subExtraCustomWords []string
	if len(reqCustomWords) == 0 && req.SubscribeID > 0 && s.deps.SubscribeRepo != nil {
		if subRec, serr := s.deps.SubscribeRepo.GetSubscribe(ctx, req.SubscribeID); serr == nil && subRec != nil {
			subExtraCustomWords = parseTemporaryCustomWords(subRec.CustomWords)
		}
	}

	resolveRelPath := func(runCtx context.Context, srcPath string, srcStorage string, primarySnap *transferHistoryDestSnapshot) manualResolveResult {
		isBlurayDir := chain.IsLocalBlurayDir(srcPath)
		dirChain := extractDirChain(srcPath)
		baseName := filepath.Base(srcPath)
		var parsed *domain.ParsedMedia
		var media *domain.MediaInfo
		var metaErr error

		parseManual := func(pCtx context.Context) *domain.ParsedMedia {
			if len(reqCustomWords) > 0 {
				return s.parseWithTemporaryCustomWords(pCtx, baseName, reqSubtitle, dirChain, !isBlurayDir, reqCustomWords)
			}
			if len(subExtraCustomWords) > 0 && s.deps.Recognizer != nil {
				if extFull, ok := s.deps.Recognizer.(domain.ExtraWordsFullRecognizer); ok {
					p, _ := extFull.ParseWithExtraFull(pCtx, baseName, reqSubtitle, dirChain, !isBlurayDir, nil, subExtraCustomWords)
					return p
				}
			}
			if s.deps.Recognizer != nil {
				p, _ := s.deps.Recognizer.Parse(pCtx, baseName, reqSubtitle, dirChain, !isBlurayDir)
				return p
			}
			return nil
		}

		// 若开启「从历史记录读取 (from_history)」且未显式指定外部 ID，先按源路径查最近整理历史补全媒体标识/类型/季集；
		// 无历史记录时平滑回退常规识别流程。
		var histRec *db.TransferHistoryView
		if req.FromHistory && !explicitExternalID && s.deps.DB != nil {
			if rec, herr := s.deps.DB.FindLatestTransferHistoryBySrc(runCtx, srcPath, srcStorage); herr == nil && rec != nil {
				histRec = rec
			}
		}

		itemSeason := req.Season
		var itemEpisodes []int
		if len(req.Episodes) > 0 {
			itemEpisodes = append([]int(nil), req.Episodes...)
		}
		itemEpisodeGroup := episodeGroup
		itemMediaTypeHint := req.MediaType
		if histRec != nil {
			if itemSeason == nil {
				if sn, ok := parseSingleSeasonNumber(histRec.Seasons); ok {
					sVal := sn
					itemSeason = &sVal
				}
			}
			if len(itemEpisodes) == 0 {
				if eps := parseEpisodeListFromText(histRec.Episodes); len(eps) > 0 {
					itemEpisodes = eps
				}
			}
			if itemEpisodeGroup == "" && strings.TrimSpace(histRec.EpisodeGroup) != "" {
				itemEpisodeGroup = strings.TrimSpace(histRec.EpisodeGroup)
			}
			if strings.TrimSpace(itemMediaTypeHint) == "" && strings.TrimSpace(histRec.Type) != "" {
				itemMediaTypeHint = strings.TrimSpace(histRec.Type)
			}
		}
		// 显式「集数格式」(如 [{ep}]) 在未显式指定 episodes 时从源文件名定位提取集号
		formatMatchedEps := false
		if len(req.Episodes) == 0 && episodeFormat != "" {
			if fmtEps, ok := extractEpisodesByManualFormat(baseName, episodeFormat); ok && len(fmtEps) > 0 {
				itemEpisodes = fmtEps
				formatMatchedEps = true
			}
		}

		// 1. 优先通过 MediaChain 完整识别（L1 词法 + L2 TMDB 中文元数据 + 二级分类）；
		//    若调用方显式指定了 tmdbid/doubanid/bangumiid/anilistid，则精准刮削对应词条；
		//    若开启 from_history 且命中历史媒体标识，则按历史标识补全元数据；
		//    若携带 custom_words / subscribe_id 词表或 subtitle，确保与 /transfer/name 预览语义完全一致。
		if explicitExternalID {
			parsed = parseManual(runCtx)
			if s.deps.Metadata != nil {
				hintType := domain.NormalizeMediaType(itemMediaTypeHint)
				if hintType == domain.MediaTypeUnknown && parsed != nil {
					hintType = parsed.Type
				}
				scrapeSeason := 0
				if itemSeason != nil && *itemSeason > 0 {
					scrapeSeason = *itemSeason
				}
				qCtx, cancel := context.WithTimeout(runCtx, 20*time.Second)
				res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
					TMDBID:        req.TMDBID,
					DoubanID:      strings.TrimSpace(req.DoubanID),
					BangumiID:     req.BangumiID,
					AniListID:     req.AniListID,
					MediaType:     hintType,
					Season:        scrapeSeason,
					EpisodeGroup:  itemEpisodeGroup,
					RecognizeMode: true,
				})
				cancel()
				if err != nil {
					metaErr = err
				} else if res != nil && res.Media != nil {
					media = res.Media
					if media.Category == "" && s.deps.CategoryMatcher != nil {
						media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
					}
				}
			}
		} else if histRec != nil && (histRec.TMDBID > 0 || strings.TrimSpace(histRec.IMDBID) != "") {
			parsed = parseManual(runCtx)
			hintType := domain.NormalizeMediaType(itemMediaTypeHint)
			if hintType == domain.MediaTypeUnknown && parsed != nil {
				hintType = parsed.Type
			}
			if s.deps.Metadata != nil {
				scrapeSeason := 0
				if itemSeason != nil && *itemSeason > 0 {
					scrapeSeason = *itemSeason
				}
				qCtx, cancel := context.WithTimeout(runCtx, 20*time.Second)
				res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
					TMDBID:        histRec.TMDBID,
					IMDBID:        strings.TrimSpace(histRec.IMDBID),
					MediaType:     hintType,
					Season:        scrapeSeason,
					EpisodeGroup:  itemEpisodeGroup,
					RecognizeMode: true,
				})
				cancel()
				if err != nil {
					metaErr = err
				} else if res != nil && res.Media != nil {
					media = res.Media
					if media.Category == "" && s.deps.CategoryMatcher != nil {
						media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
					}
				}
			}
			if media == nil {
				media = buildMediaInfoFromTransferHistory(histRec, hintType)
				if media != nil && media.Category == "" && s.deps.CategoryMatcher != nil {
					media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
				}
			}
		} else if len(reqCustomWords) > 0 || len(subExtraCustomWords) > 0 {
			parsed = parseManual(runCtx)
			if s.deps.MediaChain != nil && parsed != nil {
				qCtx, cancel := context.WithTimeout(runCtx, 20*time.Second)
				media, metaErr = s.deps.MediaChain.RecognizeMedia(qCtx, parsed)
				cancel()
			}
		} else if s.deps.MediaChain != nil {
			qCtx, cancel := context.WithTimeout(runCtx, 20*time.Second)
			parsed, media, metaErr = s.deps.MediaChain.Recognize(qCtx, baseName, reqSubtitle, dirChain, !isBlurayDir)
			cancel()
		} else if s.deps.Recognizer != nil {
			parsed, _ = s.deps.Recognizer.Parse(runCtx, baseName, reqSubtitle, dirChain, !isBlurayDir)
		}

		// 在合成兜底 MediaInfo 前检查是否真正命中有效外部元数据 ID
		recognized := hasValidManualMetadata(media)

		explicitMediaType := domain.NormalizeMediaType(itemMediaTypeHint)
		mType := explicitMediaType
		if mType == domain.MediaTypeUnknown && media != nil && media.Type != domain.MediaTypeUnknown {
			mType = media.Type
		}
		if mType == domain.MediaTypeUnknown && formatMatchedEps {
			mType = domain.MediaTypeTV
		}
		if mType == domain.MediaTypeUnknown && parsed != nil {
			mType = parsed.Type
		}
		if mType == domain.MediaTypeUnknown {
			mType = domain.MediaTypeMovie
		}
		if explicitMediaType != domain.MediaTypeUnknown && parsed != nil {
			pCopy := *parsed
			pCopy.Type = explicitMediaType
			parsed = &pCopy
		} else if formatMatchedEps && parsed != nil && parsed.Type != domain.MediaTypeTV && explicitMediaType == domain.MediaTypeUnknown {
			pCopy := *parsed
			pCopy.Type = domain.MediaTypeTV
			parsed = &pCopy
		}
		if media == nil {
			title := baseName
			year := ""
			tmdbID := req.TMDBID
			if parsed != nil {
				if strings.TrimSpace(parsed.Title) != "" {
					title = strings.TrimSpace(parsed.Title)
				}
				year = strings.TrimSpace(parsed.Year)
				if tmdbID <= 0 && parsed.ExplicitTMDBID != nil {
					tmdbID = *parsed.ExplicitTMDBID
				}
			}
			var extra map[string]any
			if req.AniListID > 0 {
				extra = map[string]any{"anilist_id": req.AniListID}
			}
			media = &domain.MediaInfo{
				Title:     title,
				Year:      year,
				Type:      mType,
				TMDBID:    tmdbID,
				DoubanID:  strings.TrimSpace(req.DoubanID),
				BangumiID: req.BangumiID,
				Extra:     extra,
			}
		} else {
			// BUG-154：显式强制类型覆写时同步更新 media.Type 并清空旧分类以便按新类型重算二级分类
			if explicitMediaType != domain.MediaTypeUnknown && media.Type != explicitMediaType {
				mCopy := *media
				mCopy.Type = explicitMediaType
				mCopy.Category = ""
				media = &mCopy
			} else if media.Type == "" || media.Type == domain.MediaTypeUnknown {
				mCopy := *media
				mCopy.Type = mType
				media = &mCopy
			}
			if strings.TrimSpace(media.Title) == "" && parsed != nil {
				media.Title = strings.TrimSpace(parsed.Title)
			}
			if strings.TrimSpace(media.Year) == "" && parsed != nil {
				media.Year = strings.TrimSpace(parsed.Year)
			}
		}
		if itemSeason != nil && *itemSeason >= 0 {
			sn := *itemSeason
			media.Season = &sn
		}
		if media.Category == "" && s.deps.CategoryMatcher != nil {
			media.Category = strings.TrimSpace(s.deps.CategoryMatcher.MatchMediaInfo(media))
		}

		// 先执行 episode.remap 插件季集修正（传入完整 MediaInfo 与原始季集），再叠加用户手动显式覆写，确保预览=实盘=DB
		if parsed != nil {
			parsed, _ = chain.ApplyTransferEpisodeRemap(
				runCtx,
				s.episodeRemapHooks(),
				srcPath,
				reqSubtitle,
				parsed,
				media,
				req.SubscribeID,
				itemSeason,
				itemEpisodeGroup,
			)
		}
		parsed = applyManualOverridesToParsed(parsed, itemSeason, itemEpisodes, req.EpisodeOffset, partHintReq, itemEpisodeGroup)

		// 逐项解析目标存储、根目录与目录默认整理方式：显式 target_storage → Directories 目录规则 → 旧历史 dest_storage → local
		itemDestStorage, itemDestRoot, itemDirTransferType := s.resolveManualItemTransferPolicyForStorage(
			runCtx, srcPath, srcStorage, mType, media.Category, explicitTargetStorage, explicitDestRoot, primarySnap,
		)
		itemSourceRoot, itemScraping := s.resolveManualItemDirectoryExtrasForStorage(runCtx, srcPath, srcStorage, mType, media.Category, itemDestStorage, itemDestRoot)
		if req.Scrape != nil {
			itemScraping = *req.Scrape
		}
		itemGenerateStrm := s.resolveManualItemGenerateStrmForStorage(runCtx, srcPath, srcStorage, mType, media.Category, itemDestStorage, itemDestRoot)
		if req.GenerateStrm != nil {
			itemGenerateStrm = *req.GenerateStrm
		}
		if !IsCloudSuiteEnabled(runCtx, s.deps.DB) {
			itemGenerateStrm = false
		}

		rawTarget := ""
		if len(items) == 1 && explicitRelTarget != "" {
			rawTarget = explicitRelTarget
		}
		if rawTarget == "" && parsed != nil {
			ext := metainfo.ExtractSafeMediaExt(srcPath)
			if ext == "" {
				ext = ".mkv"
			}
			tpl := s.loadConfiguredRenameFormat(runCtx, mType)
			ctxMap := metainfo.BuildRenameContext(parsed, media, ext)
			chain.EnrichRenameContextWithEpisodeMeta(runCtx, s.deps.MediaChain, tpl, ctxMap, parsed, media)
			usedTpl := tpl
			rendered, rerr := metainfo.RenderRenamePath(tpl, ctxMap, "")
			if rerr != nil || strings.TrimSpace(rendered) == "" {
				fallbackTpl := metainfo.MovieLibraryFormat
				if mType == domain.MediaTypeTV {
					fallbackTpl = metainfo.TVLibraryFormat
				}
				if fallbackTpl != tpl {
					usedTpl = fallbackTpl
					rendered, rerr = metainfo.RenderRenamePath(fallbackTpl, ctxMap, "")
				}
			}
			if rerr == nil && strings.TrimSpace(rendered) != "" {
				hookStage := "execute"
				if req.DryRun {
					hookStage = "dry_run"
				}
				rendered = metainfo.ApplyTransferRenameHook(runCtx, s.transferRenameHooks(), usedTpl, ctxMap, media, rendered, "", metainfo.RenameContextOptions{
					DryRun: req.DryRun,
					Stage:  hookStage,
				})
				useTypeDir, useCatDir := s.resolveDirectoryFolderFlagsForItem(
					runCtx, srcPath, srcStorage, mType, media.Category, itemDestStorage, itemDestRoot, req.LibraryTypeFolder, req.LibraryCategoryFolder,
				)
				rawTarget = applyFolderPrefixesForRoot(itemDestRoot, rendered, mType, media.Category, useTypeDir, useCatDir)
			}
		}
		if rawTarget == "" {
			rawTarget = baseName
		}
		if isBlurayDir && !(len(items) == 1 && explicitRelTarget != "") {
			if renderedRel, rerr := domain.NewMediaRelPath(rawTarget); rerr == nil {
				partHint := partHintReq
				if partHint == "" && parsed != nil {
					partHint = strings.TrimSpace(parsed.Part)
				}
				if bdRel, berr := chain.BuildBlurayTargetRelPath(renderedRel, mType, partHint, blurayTotal, srcPath); berr == nil {
					rawTarget = bdRel.String()
				}
			}
		}
		return manualResolveResult{
			rawTarget:         rawTarget,
			destStorage:       itemDestStorage,
			destRoot:          itemDestRoot,
			sourceRoot:        itemSourceRoot,
			transferType:      itemDirTransferType,
			scraping:          itemScraping,
			skipStrm:          !itemGenerateStrm,
			episodeGroup:      itemEpisodeGroup,
			effectiveSeason:   itemSeason,
			effectiveEpisodes: itemEpisodes,
			parsed:            parsed,
			media:             media,
			isBlurayDir:       isBlurayDir,
			recognized:        recognized,
			metaErr:           metaErr,
		}
	}

	// GY-01：当请求显式指定云盘整理模式但未指定 target_storage（空默认推导为 local 且无云盘目录策略命中）时，
	// 前置返回 HTTP 400 Fail-Closed，禁止进入 TransferChain 或写入错误 transferhistory。
	if hasParsedReqMode && chain.IsCloudTransferMode(parsedReqMode) && explicitTargetStorage == "" {
		reqHintType := domain.NormalizeMediaType(req.MediaType)
		for idx, it := range items {
			_, itemSnaps := resolveItemOldLogIDsAndSnaps(idx, it.Path)
			var primarySnap *transferHistoryDestSnapshot
			if len(itemSnaps) > 0 {
				primarySnap = itemSnaps[0]
			}
			itemSrcStorage := normalizeManualStorageSlug(it.Storage)
			if itemSrcStorage == "" {
				itemSrcStorage = "local"
			}
			destSt, _, _ := s.resolveManualItemTransferPolicyForStorage(
				ctx, it.Path, itemSrcStorage, reqHintType, "", explicitTargetStorage, explicitDestRoot, primarySnap,
			)
			if !IsSupportedCloudStorage(destSt) {
				writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("云盘整理模式（%s）要求云盘目标存储，不支持本地目标存储（%s）", parsedReqMode, firstNonEmptyString(destSt, "local")))
				return
			}
		}
	}

	if req.DryRun {
		previewItems := make([]map[string]any, 0, len(items))
		usedPreviewTargets := make(map[string]int, len(items))
		for idx, it := range items {
			_, itemSnaps := resolveItemOldLogIDsAndSnaps(idx, it.Path)
			var primarySnap *transferHistoryDestSnapshot
			if len(itemSnaps) > 0 {
				primarySnap = itemSnaps[0]
			}
			srcStorage := normalizeManualStorageSlug(it.Storage)
			if srcStorage == "" {
				srcStorage = "local"
			}
			resolved := resolveRelPath(ctx, it.Path, srcStorage, primarySnap)
			if (resolved.destStorage == "" || resolved.destStorage == "local") && strings.TrimSpace(resolved.destRoot) != "" {
				cleanDR, drStatus, drMsg := s.validateManualLocalPath(resolved.destRoot, false, true)
				if drStatus != 0 {
					writeDetailError(w, drStatus, "非法的目标目录: "+drMsg)
					return
				}
				resolved.destRoot = cleanDR
			}
			rawTarget := resolved.rawTarget
			if resolved.isBlurayDir {
				rawTarget = dedupManualBlurayRelPath(rawTarget, usedPreviewTargets)
			}
			fullTarget := rawTarget
			if resolved.destRoot != "" {
				fullTarget = strings.TrimRight(resolved.destRoot, "/") + "/" + strings.TrimLeft(rawTarget, "/")
			}
			previewItems = append(previewItems, map[string]any{
				"src":            it.Path,
				"source":         it.Path,
				"target_path":    rawTarget,
				"target":         fullTarget,
				"target_storage": resolved.destStorage,
				"dest_root":      resolved.destRoot,
				"is_bluray_dir":  resolved.isBlurayDir,
				"parsed":         resolved.parsed,
			})
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Data:    map[string]any{"items": previewItems},
		})
		return
	}

	if s.deps.TransferChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "整理链未初始化"})
		return
	}

	// 注入统一 trace_id，便于在「实时日志 -> 整理入库 / 链路」中串联整次手动整理流程
	ctx, traceID := logging.EnsureTraceID(ctx)
	manualStart := time.Now()
	var transferLog = s.transferLogger()
	if transferLog != nil {
		actionLabel := "手动整理"
		if isReorgReq {
			actionLabel = "重新整理"
		}
		logDestStorage := explicitTargetStorage
		if logDestStorage == "" {
			logDestStorage = "auto"
		}
		transferLog.InfoContext(ctx, fmt.Sprintf("收到%s任务（共 %d 项，目标存储 %s）", actionLabel, len(items), logDestStorage),
			"count", len(items),
			"target_storage", logDestStorage,
			"dest_root", explicitDestRoot,
			"transfer_type", req.TransferType,
			"reorganize", isReorgReq,
			"cleanup_old_dest", cleanupOldDest,
		)
	}

	baseOverwriteMode := strings.ToLower(strings.TrimSpace(req.OverwriteMode))
	if baseOverwriteMode == "" && req.Reorganize {
		baseOverwriteMode = "always"
	}

	type manualBatchSummary struct {
		outcomes           []*chain.TransferOutcome
		failedMsgs         []string
		rapidCount         int
		queuedWaitingCount int
		queuedUploadCount  int
		cancelledCount     int
	}

	// BUG-103：读取 STRM 运行时自定义中转前缀，确保手动整理链与 STRM 生成器共享中转目录判定
	strmRuntimeCfg := s.currentStrmRuntimeConfig(r)
	manualStagingPrefixes := append([]string(nil), strmRuntimeCfg.StagingPrefixes...)

	executeBatch := func(runCtx context.Context, drainCh <-chan struct{}, queueKeys []string, itemCtxs []context.Context, itemCancels []context.CancelFunc) manualBatchSummary {
		usedManualCompanions := make(map[string]bool, len(items)*2)
		usedManualBlurayTargets := make(map[string]int, len(items))
		cloudDirItemsCache := make(map[string][]cloud115.FileItem, len(preloadedU115Dirs))
		for k, v := range preloadedU115Dirs {
			cloudDirItemsCache[k] = v
		}
		cloud139DirItemsCache := make(map[string][]cloud139.FileItem, len(preloadedU139Dirs))
		for k, v := range preloadedU139Dirs {
			cloud139DirItemsCache[k] = v
		}
		cloudGuangyaDirItemsCache := make(map[string][]cloudguangya.FileItem, len(preloadedGuangyaDirs))
		for k, v := range preloadedGuangyaDirs {
			cloudGuangyaDirItemsCache[k] = v
		}
		cloudGDriveDirItemsCache := make(map[string][]cloudgdrive.FileItem, len(preloadedGDriveDirs))
		for k, v := range preloadedGDriveDirs {
			cloudGDriveDirItemsCache[k] = v
		}
		loadCloudDirItems := func(cloudFilePath string) []cloud115.FileItem {
			if s.deps.Cloud115 == nil || strings.TrimSpace(cloudFilePath) == "" {
				return nil
			}
			normFile := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudFilePath), "/"))
			normDir := path.Dir(normFile)
			if normDir == "." || normDir == "" {
				normDir = "/"
			}
			if cached, ok := cloudDirItemsCache[normDir]; ok {
				return cached
			}
			var dirID string
			if normDir == "/" {
				dirID = "0"
			} else if dirItem, err := s.deps.Cloud115.GetItemStrict(runCtx, normDir); err == nil && dirItem != nil {
				dirID = strings.TrimSpace(dirItem.FileID)
			}
			if dirID == "" {
				cloudDirItemsCache[normDir] = nil
				return nil
			}
			list, err := s.deps.Cloud115.ListDir(runCtx, domain.QoSP1Transfer, dirID, normDir)
			if err != nil {
				cloudDirItemsCache[normDir] = nil
				return nil
			}
			cloudDirItemsCache[normDir] = list
			return list
		}
		loadCloud139DirItems := func(cloudFilePath string) []cloud139.FileItem {
			if s.deps.Cloud139 == nil || strings.TrimSpace(cloudFilePath) == "" {
				return nil
			}
			normFile := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudFilePath), "/"))
			normDir := path.Dir(normFile)
			if normDir == "." || normDir == "" {
				normDir = "/"
			}
			if cached, ok := cloud139DirItemsCache[normDir]; ok {
				return cached
			}
			dirID := ""
			if normDir != "/" {
				if dirItem, err := s.deps.Cloud139.GetItemStrict(runCtx, normDir); err == nil && dirItem != nil {
					dirID = strings.TrimSpace(dirItem.FileID)
				} else {
					cloud139DirItemsCache[normDir] = nil
					return nil
				}
			}
			list, err := s.deps.Cloud139.ListDir(runCtx, dirID, normDir)
			if err != nil {
				cloud139DirItemsCache[normDir] = nil
				return nil
			}
			cloud139DirItemsCache[normDir] = list
			return list
		}
		loadCloudGuangyaDirItems := func(cloudFilePath string) []cloudguangya.FileItem {
			if s.deps.CloudGuangya == nil || strings.TrimSpace(cloudFilePath) == "" {
				return nil
			}
			normFile := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudFilePath), "/"))
			normDir := path.Dir(normFile)
			if normDir == "." || normDir == "" {
				normDir = "/"
			}
			if cached, ok := cloudGuangyaDirItemsCache[normDir]; ok {
				return cached
			}
			dirID := ""
			if normDir == "/" {
				dirID = strings.TrimSpace(s.deps.CloudGuangya.SnapshotCredential().RootID)
			} else if dirItem, err := s.deps.CloudGuangya.GetItemStrict(runCtx, normDir); err == nil && dirItem != nil {
				dirID = strings.TrimSpace(dirItem.FileID)
			} else {
				cloudGuangyaDirItemsCache[normDir] = nil
				return nil
			}
			list, err := s.deps.CloudGuangya.ListDir(runCtx, dirID, normDir)
			if err != nil {
				cloudGuangyaDirItemsCache[normDir] = nil
				return nil
			}
			cloudGuangyaDirItemsCache[normDir] = list
			return list
		}
		loadCloudGDriveDirItems := func(cloudFilePath string) []cloudgdrive.FileItem {
			if s.deps.CloudGDrive == nil || strings.TrimSpace(cloudFilePath) == "" {
				return nil
			}
			normFile := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudFilePath), "/"))
			normDir := path.Dir(normFile)
			if normDir == "." || normDir == "" {
				normDir = "/"
			}
			if cached, ok := cloudGDriveDirItemsCache[normDir]; ok {
				return cached
			}
			dirID := ""
			if normDir == "/" {
				dirID = s.deps.CloudGDrive.SnapshotCredential().EffectiveRootID()
			} else if dirItem, err := s.deps.CloudGDrive.GetItemStrict(runCtx, normDir); err == nil && dirItem != nil {
				dirID = strings.TrimSpace(dirItem.FileID)
			} else {
				cloudGDriveDirItemsCache[normDir] = nil
				return nil
			}
			list, err := s.deps.CloudGDrive.ListDir(runCtx, dirID, normDir)
			if err != nil {
				cloudGDriveDirItemsCache[normDir] = nil
				return nil
			}
			cloudGDriveDirItemsCache[normDir] = list
			return list
		}
		outcomes := make([]*chain.TransferOutcome, 0, len(items))
		newTransferIDs := make(map[int64]bool, len(items))
		handledOldLogIDs := make([]int64, 0, len(oldLogIDs))
		var movedCandidates []chain.MovedSrcCandidate
		var failedMsgs []string
		cancelledCount := 0
		if len(items) > 1 && s.deps.TransferChain != nil {
			endBatch := s.deps.TransferChain.BeginBatchScope()
			defer endBatch()
		}
		defer func() {
			for i, qk := range queueKeys {
				if qk != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qk)
				}
				if i < len(itemCancels) && itemCancels[i] != nil {
					itemCancels[i]()
				}
			}
		}()

		for idx, it := range items {
			var qKey string
			if idx < len(queueKeys) {
				qKey = queueKeys[idx]
			}
			itemCtx := runCtx
			if idx < len(itemCtxs) && itemCtxs[idx] != nil {
				itemCtx = itemCtxs[idx]
			}
			// 若服务已进入优雅停机排空期，不再启动尚未开始的后续排队项（当前已进入执行中的项会在宽限期内安全落盘）
			if drainCh != nil {
				select {
				case <-drainCh:
					cancelledCount++
					if qKey != "" && s.deps.TransferChain != nil {
						s.deps.TransferChain.RemovePendingTask(qKey)
					}
					if transferLog != nil {
						transferLog.InfoContext(runCtx, fmt.Sprintf("服务正在停机，已跳过尚未开始的后台整理项：%s", filepath.Base(it.Path)),
							"src", it.Path)
					}
					continue
				default:
				}
			}
			// 若该排队项在等待期间已被用户从队列取消，或服务停机，立即清理占位并跳过
			if itemCtx.Err() != nil {
				cancelledCount++
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				if transferLog != nil {
					transferLog.InfoContext(runCtx, fmt.Sprintf("已跳过已取消的整理队列项：%s", filepath.Base(it.Path)),
						"src", it.Path)
				}
				continue
			}
			if qKey != "" && s.deps.TransferChain != nil {
				s.deps.TransferChain.UpdatePendingTask(qKey, func(t *chain.ActiveTransferTask) {
					t.State = "running"
					t.StageLabel = "识别元数据"
				})
			}

			itemReplaceLogIDs, itemOldSnaps := resolveItemOldLogIDsAndSnaps(idx, it.Path)
			var primarySnap *transferHistoryDestSnapshot
			if len(itemOldSnaps) > 0 {
				primarySnap = itemOldSnaps[0]
			}

			srcStorage := normalizeManualStorageSlug(it.Storage)
			if srcStorage == "" {
				srcStorage = "local"
			}
			resolved := resolveRelPath(itemCtx, it.Path, srcStorage, primarySnap)
			if itemCtx.Err() != nil {
				cancelledCount++
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				continue
			}
			itemDestStorage := resolved.destStorage
			itemDestRoot := resolved.destRoot
			itemOverwriteMode := baseOverwriteMode
			if itemOverwriteMode == "" {
				itemOverwriteMode = s.resolveDirectoryOverwriteMode(itemCtx, itemDestStorage, itemDestRoot)
			}
			rawTarget := resolved.rawTarget
			parsed := resolved.parsed
			media := resolved.media
			isBlurayDir := resolved.isBlurayDir
			effectiveSrcPath := it.Path
			effectiveSearchRoot := it.SearchRoot
			rawMode := strings.ToLower(strings.TrimSpace(req.TransferType))
			if rawMode == "" {
				rawMode = strings.ToLower(strings.TrimSpace(resolved.transferType))
			}
			if isAPIToken && (srcStorage == "local" || itemDestStorage == "" || itemDestStorage == "local") {
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "manual_transfer",
					Storage:    "local",
					Total:      1,
					Failed:     1,
					TargetPath: effectiveSrcPath,
					Warn:       true,
					Reason:     "api_token_local_forbidden",
				})
				failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": 出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139/guangya），禁止对本地存储执行整理操作")
				continue
			}
			if IsSupportedCloudStorage(srcStorage) {
				if !IsSupportedCloudStorage(itemDestStorage) {
					if qKey != "" && s.deps.TransferChain != nil {
						s.deps.TransferChain.RemovePendingTask(qKey)
					}
					failedMsgs = append(failedMsgs, fmt.Sprintf("%s: 云盘存储（%s）暂不支持直接整理到本地存储", filepath.Base(effectiveSrcPath), srcStorage))
					continue
				}
				if NormalizeCloudStorageSlug(itemDestStorage) != NormalizeCloudStorageSlug(srcStorage) {
					if qKey != "" && s.deps.TransferChain != nil {
						s.deps.TransferChain.RemovePendingTask(qKey)
					}
					failedMsgs = append(failedMsgs, fmt.Sprintf("%s: 暂不支持跨云盘整理（%s -> %s）", filepath.Base(effectiveSrcPath), srcStorage, itemDestStorage))
					continue
				}
			}
			if parsedItemMode, okMode := chain.ParseTransferMode(rawMode); okMode && chain.IsCloudTransferMode(parsedItemMode) && !IsSupportedCloudStorage(itemDestStorage) {
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				failedMsgs = append(failedMsgs, fmt.Sprintf("%s: 云盘整理模式（%s）不支持本地目标存储（%s）", filepath.Base(effectiveSrcPath), parsedItemMode, firstNonEmptyString(itemDestStorage, "local")))
				continue
			}
			mode := resolveManualTransferMode(srcStorage, itemDestStorage, rawMode)
			deleteSource := rawMode == "move" && srcStorage == "local" && IsSupportedCloudStorage(itemDestStorage)
			remoteFileID := strings.TrimSpace(it.FileID)
			fileSize := it.Size
			adoptedLocalOldDest := false

			// 2A 源文件缺失兜底接管（多云 115 / 移动云盘 与本地对称支持）：
			// 当原本地下载文件已不存在但旧历史目标文件仍在时，自动接管旧目标完成改名/迁移，防止重新整理直接报文件不存在。
			if srcStorage == "local" && primarySnap != nil {
				if _, srcStatErr := os.Stat(effectiveSrcPath); os.IsNotExist(srcStatErr) {
					oldDestStor := normalizeManualStorageSlug(primarySnap.DestStorage)
					oldIsCloud := IsSupportedCloudStorage(oldDestStor) || strings.TrimSpace(primarySnap.CloudPath) != ""
					if oldIsCloud && IsSupportedCloudStorage(itemDestStorage) && (oldDestStor == "" || oldDestStor == itemDestStorage) {
						oldCloud := strings.TrimSpace(primarySnap.CloudPath)
						if oldCloud == "" {
							oldCloud = strings.TrimSpace(primarySnap.Dest)
						}
						oldFID := strings.TrimSpace(primarySnap.RemoteFileID)
						cloudExists := false
						if itemDestStorage == "u139" {
							if s.deps.Cloud139 != nil && oldCloud != "" {
								if cItem, cerr := s.deps.Cloud139.GetItemStrict(itemCtx, oldCloud); cerr == nil && cItem != nil {
									cloudExists = true
									if oldFID == "" {
										oldFID = strings.TrimSpace(cItem.FileID)
									}
									if fileSize <= 0 && cItem.Size > 0 {
										fileSize = cItem.Size
									}
								}
							} else if oldFID != "" && oldCloud != "" {
								cloudExists = true
							}
						} else if itemDestStorage == "guangya" {
							if s.deps.CloudGuangya != nil && oldCloud != "" {
								if cItem, cerr := s.deps.CloudGuangya.GetItemStrict(itemCtx, oldCloud); cerr == nil && cItem != nil {
									cloudExists = true
									if oldFID == "" {
										oldFID = strings.TrimSpace(cItem.FileID)
									}
									if fileSize <= 0 && cItem.Size > 0 {
										fileSize = cItem.Size
									}
								}
							} else if oldFID != "" && oldCloud != "" {
								cloudExists = true
							}
						} else if itemDestStorage == "gdrive" {
							if s.deps.CloudGDrive != nil && oldCloud != "" {
								if cItem, cerr := s.deps.CloudGDrive.GetItemStrict(itemCtx, oldCloud); cerr == nil && cItem != nil {
									cloudExists = true
									if oldFID == "" {
										oldFID = strings.TrimSpace(cItem.FileID)
									}
									if fileSize <= 0 && cItem.Size > 0 {
										fileSize = cItem.Size
									}
								}
							} else if oldFID != "" && oldCloud != "" {
								cloudExists = true
							}
						} else if s.deps.Cloud115 != nil && oldCloud != "" {
							if cItem, cerr := s.deps.Cloud115.GetItemStrict(itemCtx, oldCloud); cerr == nil && cItem != nil {
								cloudExists = true
								if oldFID == "" {
									oldFID = strings.TrimSpace(cItem.FileID)
								}
								if fileSize <= 0 && cItem.Size > 0 {
									fileSize = cItem.Size
								}
							}
						} else if oldFID != "" && oldCloud != "" {
							cloudExists = true
						}
						if cloudExists && oldCloud != "" {
							srcStorage = itemDestStorage
							effectiveSrcPath = oldCloud
							remoteFileID = oldFID
							mode = chain.TransferModeCloud115Move
							isBlurayDir = false
							if transferLog != nil {
								transferLog.InfoContext(runCtx, fmt.Sprintf("重新整理源文件已不存在，自动降级为 %s 云端改名移动：%s", itemDestStorage, oldCloud),
									"orig_src", it.Path, "old_cloud_path", oldCloud, "old_file_id", oldFID)
							}
						}
					} else if !oldIsCloud && strings.TrimSpace(primarySnap.Dest) != "" {
						oldLocalDest := strings.TrimSpace(primarySnap.Dest)
						if oldFi, oldStatErr := os.Stat(oldLocalDest); oldStatErr == nil {
							effectiveSrcPath = oldLocalDest
							effectiveSearchRoot = filepath.Dir(oldLocalDest)
							isBlurayDir = chain.IsLocalBlurayDir(oldLocalDest)
							if !oldFi.IsDir() && fileSize <= 0 {
								fileSize = oldFi.Size()
							}
							if itemDestStorage == "local" {
								mode = chain.TransferModeLocalMove
							} else if IsSupportedCloudStorage(itemDestStorage) {
								adoptedLocalOldDest = true
								mode = resolveManualTransferMode("local", itemDestStorage, rawMode)
							}
							if transferLog != nil {
								transferLog.InfoContext(runCtx, fmt.Sprintf("重新整理源文件已不存在，自动接管旧本地目标：%s（模式 %s）", oldLocalDest, string(mode)),
									"orig_src", it.Path, "old_local_dest", oldLocalDest, "target_storage", itemDestStorage)
							}
						}
					}
				}
			}

			// 二次校验最终本地源路径（拦截 2A 未命中时缺失文件或指向受保护目录的旧历史快照）
			if srcStorage == "local" {
				cleanEffSrc, sStatus, sMsg := s.validateManualLocalPath(effectiveSrcPath, true, false)
				if sStatus != 0 {
					if qKey != "" && s.deps.TransferChain != nil {
						s.deps.TransferChain.RemovePendingTask(qKey)
					}
					failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": 源路径校验失败（"+sMsg+"）")
					continue
				}
				effectiveSrcPath = cleanEffSrc
			}
			// 校验解析出的本地目标根目录（拦截 Directories 或默认回退落入 /config 等受保护目录）
			if itemDestStorage == "" || itemDestStorage == "local" {
				cleanItemDest, dStatus, dMsg := s.validateManualLocalPath(itemDestRoot, false, true)
				if dStatus != 0 {
					if qKey != "" && s.deps.TransferChain != nil {
						s.deps.TransferChain.RemovePendingTask(qKey)
					}
					failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": 目标目录校验失败（"+dMsg+"）")
					continue
				}
				itemDestRoot = cleanItemDest
			}

			season := 0
			hasSeason := false
			if resolved.effectiveSeason != nil && *resolved.effectiveSeason >= 0 {
				season = *resolved.effectiveSeason
				hasSeason = true
			} else if parsed != nil && parsed.BeginSeason != nil && *parsed.BeginSeason >= 0 {
				season = *parsed.BeginSeason
				hasSeason = true
			} else if media != nil && media.Type == domain.MediaTypeTV && !isBlurayDir {
				// 绝对集番剧等缺省季号的剧集在重命名模板中默认归入 Season 01，同步写入 S01
				season = 1
				hasSeason = true
			}
			var episodes []int
			if parsed != nil {
				if len(parsed.EpisodeList) > 0 {
					episodes = append([]int(nil), parsed.EpisodeList...)
				} else if parsed.BeginEpisode != nil {
					start := *parsed.BeginEpisode
					end := start
					if parsed.EndEpisode != nil && *parsed.EndEpisode >= start {
						end = *parsed.EndEpisode
					}
					for ep := start; ep <= end; ep++ {
						episodes = append(episodes, ep)
					}
				}
			} else if len(resolved.effectiveEpisodes) > 0 {
				episodes = append([]int(nil), resolved.effectiveEpisodes...)
			}
			itemEpisodeGroup := resolved.episodeGroup
			var cloudDirItems []cloud115.FileItem
			var cloud139DirItems []cloud139.FileItem
			var cloudGuangyaDirItems []cloudguangya.FileItem
			var cloudGDriveDirItems []cloudgdrive.FileItem
			cloudSrcIsDir := false
			cloudSrcVerifyErr := ""
			if srcStorage == "local" {
				if isBlurayDir {
					fileSize = chain.CalcBlurayDirSize(effectiveSrcPath)
				} else if fi, serr := os.Stat(effectiveSrcPath); serr == nil && !fi.IsDir() {
					fileSize = fi.Size()
				}
			} else if srcStorage == "u115" && s.deps.Cloud115 != nil && strings.TrimSpace(effectiveSrcPath) != "" {
				cloudDirItems = loadCloudDirItems(effectiveSrcPath)
				metas := make([]cloudManualSrcMeta, 0, len(cloudDirItems))
				for _, ci := range cloudDirItems {
					metas = append(metas, cloudManualSrcMeta{
						FileID: ci.FileID,
						Name:   ci.Name,
						Path:   ci.Path,
						Size:   ci.Size,
						IsDir:  ci.IsDir,
					})
				}
				remoteFileID, fileSize, cloudSrcIsDir, cloudSrcVerifyErr = verifyAndResolveCloudManualSrcItem(
					"115 云盘",
					effectiveSrcPath,
					remoteFileID,
					fileSize,
					metas,
					func() (*cloudManualSrcMeta, error) {
						item, ierr := s.deps.Cloud115.GetItemStrict(itemCtx, effectiveSrcPath)
						if ierr != nil || item == nil {
							return nil, ierr
						}
						return &cloudManualSrcMeta{
							FileID: item.FileID,
							Name:   item.Name,
							Path:   item.Path,
							Size:   item.Size,
							IsDir:  item.IsDir,
						}, nil
					},
				)
			} else if srcStorage == "u139" && s.deps.Cloud139 != nil && strings.TrimSpace(effectiveSrcPath) != "" {
				// BUG-097：u139→u139 手动整理仅传路径时，同样严格反查 FileID、size 与同目录伴生文件列表
				cloud139DirItems = loadCloud139DirItems(effectiveSrcPath)
				metas := make([]cloudManualSrcMeta, 0, len(cloud139DirItems))
				for _, ci := range cloud139DirItems {
					metas = append(metas, cloudManualSrcMeta{
						FileID: ci.FileID,
						Name:   ci.Name,
						Path:   ci.Path,
						Size:   ci.Size,
						IsDir:  ci.IsDir,
					})
				}
				remoteFileID, fileSize, cloudSrcIsDir, cloudSrcVerifyErr = verifyAndResolveCloudManualSrcItem(
					"移动云盘",
					effectiveSrcPath,
					remoteFileID,
					fileSize,
					metas,
					func() (*cloudManualSrcMeta, error) {
						item, ierr := s.deps.Cloud139.GetItemStrict(itemCtx, effectiveSrcPath)
						if ierr != nil || item == nil {
							return nil, ierr
						}
						return &cloudManualSrcMeta{
							FileID: item.FileID,
							Name:   item.Name,
							Path:   item.Path,
							Size:   item.Size,
							IsDir:  item.IsDir,
						}, nil
					},
				)
			} else if srcStorage == "guangya" && s.deps.CloudGuangya != nil && strings.TrimSpace(effectiveSrcPath) != "" {
				cloudGuangyaDirItems = loadCloudGuangyaDirItems(effectiveSrcPath)
				metas := make([]cloudManualSrcMeta, 0, len(cloudGuangyaDirItems))
				for _, ci := range cloudGuangyaDirItems {
					metas = append(metas, cloudManualSrcMeta{
						FileID: ci.FileID,
						Name:   ci.Name,
						Path:   ci.Path,
						Size:   ci.Size,
						IsDir:  ci.IsDir,
					})
				}
				remoteFileID, fileSize, cloudSrcIsDir, cloudSrcVerifyErr = verifyAndResolveCloudManualSrcItem(
					"光鸭云盘",
					effectiveSrcPath,
					remoteFileID,
					fileSize,
					metas,
					func() (*cloudManualSrcMeta, error) {
						item, ierr := s.deps.CloudGuangya.GetItemStrict(itemCtx, effectiveSrcPath)
						if ierr != nil || item == nil {
							return nil, ierr
						}
						return &cloudManualSrcMeta{
							FileID: item.FileID,
							Name:   item.Name,
							Path:   item.Path,
							Size:   item.Size,
							IsDir:  item.IsDir,
						}, nil
					},
				)
			} else if srcStorage == "gdrive" && s.deps.CloudGDrive != nil && strings.TrimSpace(effectiveSrcPath) != "" {
				cloudGDriveDirItems = loadCloudGDriveDirItems(effectiveSrcPath)
				metas := make([]cloudManualSrcMeta, 0, len(cloudGDriveDirItems))
				for _, ci := range cloudGDriveDirItems {
					metas = append(metas, cloudManualSrcMeta{
						FileID: ci.FileID,
						Name:   ci.Name,
						Path:   ci.Path,
						Size:   ci.Size,
						IsDir:  ci.IsDir,
					})
				}
				remoteFileID, fileSize, cloudSrcIsDir, cloudSrcVerifyErr = verifyAndResolveCloudManualSrcItem(
					"Google Drive",
					effectiveSrcPath,
					remoteFileID,
					fileSize,
					metas,
					func() (*cloudManualSrcMeta, error) {
						item, ierr := s.deps.CloudGDrive.GetItemStrict(itemCtx, effectiveSrcPath)
						if ierr != nil || item == nil {
							return nil, ierr
						}
						return &cloudManualSrcMeta{
							FileID: item.FileID,
							Name:   item.Name,
							Path:   item.Path,
							Size:   item.Size,
							IsDir:  item.IsDir,
						}, nil
					},
				)
			}
			// 硬护栏：严禁使用与 path 归属不一致的云端 fileid 误改名/移动无关云文件（Fail-Closed）
			if cloudSrcVerifyErr != "" {
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				if transferLog != nil {
					transferLog.WarnContext(runCtx, fmt.Sprintf("手动整理已拦截：%s（%s）", filepath.Base(effectiveSrcPath), cloudSrcVerifyErr),
						"src", effectiveSrcPath, "src_storage", srcStorage, "remote_file_id", remoteFileID, "error", cloudSrcVerifyErr)
				}
				failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": "+cloudSrcVerifyErr)
				continue
			}
			// 硬护栏：严禁对云端文件夹执行单文件云端改名/移动（防止把整个剧集目录重命名成 .mkv 并写入假 STRM）
			if cloudSrcIsDir {
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": 源路径是云端文件夹，已阻止按单文件整理重命名")
				continue
			}
			// 硬护栏：实际执行整理且未命中任何有效外部元数据 ID（且未由调用方显式指定外部 ID）时，
			// 严禁静默降级用裸文件名上传 115 或写入媒体库/STRM，拦截为整理失败并写入 status=0 历史。
			if !resolved.recognized && !explicitExternalID {
				reason := "元数据识别失败或超时，已阻止未识别文件名入库"
				if resolved.metaErr != nil {
					reason = fmt.Sprintf("元数据识别失败或超时，已阻止未识别文件名入库（%v）", resolved.metaErr)
				}
				taskStorageSlug := NormalizeCloudStorageSlug(itemDestStorage)
				if !IsSupportedCloudStorage(taskStorageSlug) {
					taskStorageSlug = "u115"
				}
				blockedTask := chain.TransferTask{
					Mode:            mode,
					SrcStorage:      srcStorage,
					SrcPath:         effectiveSrcPath,
					SrcRemoteFileID: remoteFileID,
					DestStorage:     itemDestStorage,
					DestRoot:        itemDestRoot,
					StorageSlug:     taskStorageSlug,
					Parsed:          parsed,
					Media:           media,
					SubscribeID:     req.SubscribeID,
					Season:          season,
					HasSeason:       hasSeason,
					Episodes:        episodes,
					EpisodeGroup:    itemEpisodeGroup,
					FileSize:        fileSize,
					DownloadHash:    strings.ToLower(strings.TrimSpace(req.DownloadHash)),
					Manual:          true,
					SkipBlacklist:   true,
					// 拦截失败绝不替换/删除原成功历史记录，保留旧目标快照供后续重新整理
					ReplaceLogIDs: nil,
				}
				tid := s.deps.TransferChain.RecordBlockedFailure(itemCtx, blockedTask, reason)
				if tid == 0 && s.deps.DB != nil {
					if histID, herr := recordBlockedTransferHistoryFallback(itemCtx, s.deps.DB, blockedTask, reason); herr == nil {
						tid = histID
					}
				}
				if tid > 0 {
					newTransferIDs[tid] = true
				}
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				if transferLog != nil {
					transferLog.ErrorContext(runCtx, fmt.Sprintf("手动整理已拦截：%s（%s）", filepath.Base(effectiveSrcPath), reason),
						"src", effectiveSrcPath, "src_storage", srcStorage, "dest_storage", itemDestStorage, "transfer_id", tid, "error", reason)
				}
				failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": "+reason)
				continue
			}

			if isBlurayDir {
				rawTarget = dedupManualBlurayRelPath(rawTarget, usedManualBlurayTargets)
			}
			relPath, err := domain.NewMediaRelPath(rawTarget)
			if err != nil {
				if qKey != "" && s.deps.TransferChain != nil {
					s.deps.TransferChain.RemovePendingTask(qKey)
				}
				if s.deps.TransferChain != nil {
					taskStorageSlug := NormalizeCloudStorageSlug(itemDestStorage)
					if !IsSupportedCloudStorage(taskStorageSlug) {
						taskStorageSlug = "u115"
					}
					s.deps.TransferChain.RecordBlockedFailure(itemCtx, chain.TransferTask{
						Mode:            mode,
						SrcStorage:      srcStorage,
						SrcPath:         effectiveSrcPath,
						SrcRemoteFileID: remoteFileID,
						DestStorage:     itemDestStorage,
						DestRoot:        itemDestRoot,
						StorageSlug:     taskStorageSlug,
						Parsed:          parsed,
						Media:           media,
						SubscribeID:     req.SubscribeID,
						Season:          season,
						HasSeason:       hasSeason,
						Episodes:        episodes,
						EpisodeGroup:    itemEpisodeGroup,
						FileSize:        fileSize,
						DownloadHash:    strings.ToLower(strings.TrimSpace(req.DownloadHash)),
						Manual:          true,
						SkipBlacklist:   true,
					}, "目标路径校验失败："+err.Error())
				}
				failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": "+err.Error())
				if transferLog != nil {
					transferLog.ErrorContext(runCtx, fmt.Sprintf("手动整理路径校验失败：%s（%s）", filepath.Base(effectiveSrcPath), err.Error()),
						"src", effectiveSrcPath, "raw_target", rawTarget, "error", err.Error())
				}
				continue
			}
			if itemDestStorage == "" || itemDestStorage == "local" {
				finalLocalTarget := filepath.Join(itemDestRoot, filepath.FromSlash(relPath.String()))
				if _, fStatus, fMsg := s.validateManualLocalPath(finalLocalTarget, false, true); fStatus != 0 {
					if qKey != "" && s.deps.TransferChain != nil {
						s.deps.TransferChain.RemovePendingTask(qKey)
					}
					failedMsgs = append(failedMsgs, filepath.Base(effectiveSrcPath)+": 目标文件路径校验失败（"+fMsg+"）")
					continue
				}
			}
			var strategyOverride domain.NonRapidStrategy
			if strings.TrimSpace(req.NonRapidStrategy) != "" {
				strategyOverride = domain.NormalizeNonRapidStrategy(req.NonRapidStrategy)
			}
			var companions []chain.CompanionFile
			if srcStorage == "local" && !isBlurayDir {
				companions = chain.CollectLocalCompanionFiles(effectiveSrcPath, effectiveSearchRoot, relPath.Base(), usedManualCompanions)
			} else if srcStorage == "u115" && !isBlurayDir && len(cloudDirItems) > 0 {
				cloudEntries := make([]chain.CloudCompanionEntry, 0, len(cloudDirItems))
				for _, ci := range cloudDirItems {
					cloudEntries = append(cloudEntries, chain.CloudCompanionEntry{
						Name:         ci.Name,
						Path:         ci.Path,
						RemoteFileID: ci.FileID,
						Size:         ci.Size,
						IsDir:        ci.IsDir,
					})
				}
				companions = chain.CollectCloudCompanionFiles(effectiveSrcPath, relPath.Base(), cloudEntries, usedManualCompanions)
			} else if srcStorage == "u139" && !isBlurayDir && len(cloud139DirItems) > 0 {
				cloudEntries := make([]chain.CloudCompanionEntry, 0, len(cloud139DirItems))
				for _, ci := range cloud139DirItems {
					cloudEntries = append(cloudEntries, chain.CloudCompanionEntry{
						Name:         ci.Name,
						Path:         ci.Path,
						RemoteFileID: ci.FileID,
						Size:         ci.Size,
						IsDir:        ci.IsDir,
					})
				}
				companions = chain.CollectCloudCompanionFiles(effectiveSrcPath, relPath.Base(), cloudEntries, usedManualCompanions)
			} else if srcStorage == "guangya" && !isBlurayDir && len(cloudGuangyaDirItems) > 0 {
				cloudEntries := make([]chain.CloudCompanionEntry, 0, len(cloudGuangyaDirItems))
				for _, ci := range cloudGuangyaDirItems {
					cloudEntries = append(cloudEntries, chain.CloudCompanionEntry{
						Name:         ci.Name,
						Path:         ci.Path,
						RemoteFileID: ci.FileID,
						Size:         ci.Size,
						IsDir:        ci.IsDir,
					})
				}
				companions = chain.CollectCloudCompanionFiles(effectiveSrcPath, relPath.Base(), cloudEntries, usedManualCompanions)
			} else if srcStorage == "gdrive" && !isBlurayDir && len(cloudGDriveDirItems) > 0 {
				cloudEntries := make([]chain.CloudCompanionEntry, 0, len(cloudGDriveDirItems))
				for _, ci := range cloudGDriveDirItems {
					cloudEntries = append(cloudEntries, chain.CloudCompanionEntry{
						Name:         ci.Name,
						Path:         ci.Path,
						RemoteFileID: ci.FileID,
						Size:         ci.Size,
						IsDir:        ci.IsDir,
					})
				}
				companions = chain.CollectCloudCompanionFiles(effectiveSrcPath, relPath.Base(), cloudEntries, usedManualCompanions)
			}

			var replaceOldTargets []chain.ReplacedTargetSnapshot
			if cleanupOldDest && len(itemOldSnaps) > 0 {
				replaceOldTargets = make([]chain.ReplacedTargetSnapshot, 0, len(itemOldSnaps))
				for sIdx, snap := range itemOldSnaps {
					replaceOldTargets = append(replaceOldTargets, chain.ReplacedTargetSnapshot{
						LogID:        snap.LogID,
						Dest:         snap.Dest,
						DestStorage:  snap.DestStorage,
						RemoteFileID: snap.RemoteFileID,
						CloudPath:    snap.CloudPath,
						StrmPath:     snap.StrmPath,
						AdoptedAsSrc: adoptedLocalOldDest && sIdx == 0,
					})
				}
			}

			// 交由 TransferChain.Execute 接管实时队列展示前先移除占位 key，避免整理列表出现重复两行
			if qKey != "" && s.deps.TransferChain != nil {
				s.deps.TransferChain.RemovePendingTask(qKey)
			}
			asyncUpload := !isBlurayDir && isManualCloudUploadOrRapidMode(mode)
			execStorageSlug := NormalizeCloudStorageSlug(itemDestStorage)
			if !IsSupportedCloudStorage(execStorageSlug) {
				execStorageSlug = ""
			}
			execSourceRoot := ""
			if !adoptedLocalOldDest {
				if srcStorage == "local" {
					execSourceRoot = strings.TrimSpace(resolved.sourceRoot)
					if execSourceRoot == "" || !pathStrictlyUnderRoot(effectiveSrcPath, execSourceRoot) {
						execSourceRoot = s.resolveSafeFallbackManualSourceRoot(effectiveSrcPath, effectiveSearchRoot, isBlurayDir)
					}
				} else if IsSupportedCloudStorage(srcStorage) {
					if cr := strings.TrimSpace(resolved.sourceRoot); cr != "" {
						normRoot := path.Clean("/" + strings.TrimLeft(cr, "/"))
						normSrc := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(effectiveSrcPath), "/"))
						if normRoot != "/" && normSrc != normRoot && strings.HasPrefix(normSrc, normRoot+"/") {
							execSourceRoot = normRoot
						}
					}
				}
			}
			execDeleteSource := deleteSource && !adoptedLocalOldDest
			manualDownloadHash := strings.ToLower(strings.TrimSpace(req.DownloadHash))
			if manualDownloadHash == "" {
				for _, snap := range itemOldSnaps {
					if snap != nil && strings.TrimSpace(snap.DownloadHash) != "" {
						manualDownloadHash = strings.ToLower(strings.TrimSpace(snap.DownloadHash))
						break
					}
				}
			}
			manualLocalRoot := ""
			if s.deps.TransferChain != nil {
				manualLocalRoot = s.deps.TransferChain.Projector().LocalRoot
			}
			var manualOnAsyncComplete func(context.Context, *chain.TransferOutcome, error)
			if asyncUpload && execDeleteSource && srcStorage == "local" && s.deps.Downloader != nil {
				srcCopy := effectiveSrcPath
				srcRootCopy := execSourceRoot
				hashCopy := manualDownloadHash
				boundTypeCopy := domain.MediaTypeUnknown
				if media != nil {
					boundTypeCopy = media.Type
				}
				localRootCopy := manualLocalRoot
				moveDeps := chain.MoveCleanupDeps{
					Downloader:     s.deps.Downloader,
					SubscribeChain: s.deps.SubscribeChain,
					ExcludeMatcher: chain.LoadTransferExcludeMatcher(runCtx, s.deps.DB),
					Logger:         transferLog,
				}
				manualOnAsyncComplete = func(cbCtx context.Context, asyncOut *chain.TransferOutcome, asyncErr error) {
					if asyncErr == nil && asyncOut != nil && asyncOut.Status && !asyncOut.Skipped {
						chain.AutoDeleteMovedTorrentsBySrcPaths(cbCtx, moveDeps, []chain.MovedSrcCandidate{
							{
								SrcPath:      srcCopy,
								CloudSuccess: true,
								SourceRoot:   srcRootCopy,
								DownloadHash: hashCopy,
								BoundType:    boundTypeCopy,
							},
						}, localRootCopy, true)
					}
				}
			}
			execTask := chain.TransferTask{
				Mode:                     mode,
				DeleteSource:             execDeleteSource,
				SourceRoot:               execSourceRoot,
				Scraping:                 resolved.scraping,
				SkipStrm:                 resolved.skipStrm,
				Manual:                   true,
				SkipBlacklist:            true,
				OverwriteMode:            itemOverwriteMode,
				CompanionFiles:           companions,
				StagingPrefixes:          manualStagingPrefixes,
				SrcStorage:               srcStorage,
				SrcPath:                  effectiveSrcPath,
				SrcRemoteFileID:          remoteFileID,
				DestStorage:              itemDestStorage,
				DestRoot:                 itemDestRoot,
				StorageSlug:              execStorageSlug,
				MediaRelPath:             relPath,
				Parsed:                   parsed,
				Media:                    media,
				SubscribeID:              req.SubscribeID,
				Season:                   season,
				HasSeason:                hasSeason,
				Episodes:                 episodes,
				EpisodeGroup:             itemEpisodeGroup,
				FileSize:                 fileSize,
				DownloadHash:             manualDownloadHash,
				NonRapidStrategyOverride: strategyOverride,
				AsyncUpload:              asyncUpload,
				ReplaceLogIDs:            itemReplaceLogIDs,
				ReplaceOldTargets:        replaceOldTargets,
				OnAsyncComplete:          manualOnAsyncComplete,
			}
			if obs, ok := itemCtx.Value(manualTransferTaskObserverKey{}).(func(chain.TransferTask)); ok && obs != nil {
				obs(execTask)
			}
			outcome, err := s.deps.TransferChain.Execute(itemCtx, execTask)
			if err != nil {
				failedMsgs = append(failedMsgs, filepath.Base(it.Path)+": "+err.Error())
				continue
			}
			// 仅当本次整理真正成功（或进入异步上传队列）时，才记录并清理被替换的旧历史记录；失败绝不误删旧历史
			if outcome != nil && outcome.Status && outcome.TransferID > 0 {
				newTransferIDs[outcome.TransferID] = true
				handledOldLogIDs = append(handledOldLogIDs, itemReplaceLogIDs...)
			}
			if outcome != nil && outcome.Status && !outcome.Skipped && !outcome.Queued && srcStorage == "local" && !adoptedLocalOldDest && s.deps.Downloader != nil {
				actualMove := execDeleteSource ||
					(mode == chain.TransferModeLocalMove && (outcome.ActualMode == "" || outcome.ActualMode == chain.TransferModeLocalMove))
				if actualMove {
					destStor := strings.ToLower(strings.TrimSpace(outcome.DestStorage))
					isCloudOut := IsSupportedCloudStorage(destStor) || outcome.CloudUploaded || strings.TrimSpace(outcome.CloudPath) != ""
					destLocal := ""
					if !isCloudOut {
						destLocal = strings.TrimSpace(outcome.DestPath)
					}
					boundType := domain.MediaTypeUnknown
					if media != nil {
						boundType = media.Type
					}
					movedCandidates = append(movedCandidates, chain.MovedSrcCandidate{
						SrcPath:       effectiveSrcPath,
						DestLocalPath: destLocal,
						CloudSuccess:  isCloudOut,
						SourceRoot:    execSourceRoot,
						DownloadHash:  manualDownloadHash,
						BoundType:     boundType,
					})
				}
			}
			outcomes = append(outcomes, outcome)
		}

		// 手动 move 整理全部落盘后，复用 Fail-Closed 与辅种保护安全清理对应已完成下载任务，
		// 存在同路径辅种或删种失败时自动回退补贴「已整理」标签并释放订阅租约。
		if len(movedCandidates) > 0 && s.deps.Downloader != nil {
			manualLocalRoot := ""
			if s.deps.TransferChain != nil {
				manualLocalRoot = s.deps.TransferChain.Projector().LocalRoot
			}
			cleanupCtx := context.WithoutCancel(runCtx)
			chain.AutoDeleteMovedTorrentsBySrcPaths(cleanupCtx, chain.MoveCleanupDeps{
				Downloader:     s.deps.Downloader,
				SubscribeChain: s.deps.SubscribeChain,
				ExcludeMatcher: chain.LoadTransferExcludeMatcher(cleanupCtx, s.deps.DB),
				Logger:         transferLog,
			}, movedCandidates, manualLocalRoot, true)
		} else if len(movedCandidates) > 0 && s.deps.SubscribeChain != nil {
			// 无下载器实例但显式携带 download_hash 完成手动 move 时，安全释放对应订阅租约
			releasedHashes := make(map[string]struct{}, len(movedCandidates))
			for _, cand := range movedCandidates {
				nh := downloader.NormalizeHash(cand.DownloadHash)
				if nh == "" {
					continue
				}
				if _, dup := releasedHashes[nh]; dup {
					continue
				}
				releasedHashes[nh] = struct{}{}
				s.deps.SubscribeChain.ReleaseLeasesByHash(nh)
			}
		}

		// 重新整理收尾：仅清理已真正成功替换的旧历史记录（与底层按 src 去重双保险），绝不删除失败项的原历史
		if len(handledOldLogIDs) > 0 && s.deps.DB != nil && len(newTransferIDs) > 0 {
			seenDel := make(map[int64]bool, len(handledOldLogIDs))
			for _, oldID := range handledOldLogIDs {
				if oldID > 0 && !seenDel[oldID] && !newTransferIDs[oldID] {
					seenDel[oldID] = true
					_ = s.deps.DB.DeleteTransferHistory(runCtx, oldID)
				}
			}
		}

		summary := manualBatchSummary{
			outcomes:       outcomes,
			failedMsgs:     failedMsgs,
			cancelledCount: cancelledCount,
		}
		for _, oc := range outcomes {
			if oc == nil {
				continue
			}
			if oc.Rapid {
				summary.rapidCount++
			}
			if oc.Queued {
				if oc.QueueState == "waiting_rapid" {
					summary.queuedWaitingCount++
				} else {
					summary.queuedUploadCount++
				}
			}
		}

		if transferLog != nil {
			if len(outcomes) == 0 && cancelledCount == len(items) {
				transferLog.InfoContext(runCtx, fmt.Sprintf("后台整理队列任务已全部取消（共 %d 项）", len(items)),
					"total", len(items), "cancelled", cancelledCount, "span_ms", time.Since(manualStart).Milliseconds())
			} else if len(outcomes) == 0 {
				transferLog.ErrorContext(runCtx, fmt.Sprintf("手动整理全部失败（共 %d 项）：%s", len(items), strings.Join(failedMsgs, "; ")),
					"total", len(items), "failed", len(failedMsgs), "span_ms", time.Since(manualStart).Milliseconds())
			} else if len(failedMsgs) > 0 {
				transferLog.WarnContext(runCtx, fmt.Sprintf("手动整理部分完成：成功 %d / 失败 %d", len(outcomes), len(failedMsgs)),
					"total", len(items), "succeeded", len(outcomes), "failed", len(failedMsgs), "span_ms", time.Since(manualStart).Milliseconds())
			} else if summary.queuedWaitingCount > 0 || summary.queuedUploadCount > 0 {
				transferLog.InfoContext(runCtx, fmt.Sprintf("手动整理已受理：秒传 %d，延迟等待秒传 %d，后台上传 %d", summary.rapidCount, summary.queuedWaitingCount, summary.queuedUploadCount),
					"total", len(items), "rapid", summary.rapidCount, "waiting_rapid", summary.queuedWaitingCount, "uploading", summary.queuedUploadCount, "span_ms", time.Since(manualStart).Milliseconds())
			} else {
				transferLog.InfoContext(runCtx, fmt.Sprintf("手动整理任务完成（共 %d 项全部成功，其中秒传 %d 项）", len(outcomes), summary.rapidCount),
					"total", len(items), "succeeded", len(outcomes), "rapid", summary.rapidCount, "span_ms", time.Since(manualStart).Milliseconds())
			}
		}
		return summary
	}

	// 后台队列模式：立即将所有待整理项注册到活跃整理列表（支持整理页/顶栏实时进度与单项取消），随后异步顺序执行并纳入停机追踪
	if req.Background {
		if s.deps.TransferChain != nil && s.deps.TransferChain.IsClosing() {
			writeJSON(w, http.StatusServiceUnavailable, APIResponse{
				Success: false,
				Message: "服务正在停机，暂不接受新的后台整理任务",
			})
			return
		}
		baseBgCtx, bgDrainCh, ok := s.tryBeginBackgroundTransfer()
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, APIResponse{
				Success: false,
				Message: "服务正在停机，暂不接受新的后台整理任务",
			})
			return
		}
		batchCtx, batchCancel := context.WithCancel(baseBgCtx)
		stopChainCancel := func() bool { return false }
		if s.deps.TransferChain != nil {
			if chainBgCtx := s.deps.TransferChain.BackgroundContext(); chainBgCtx != nil {
				stopChainCancel = context.AfterFunc(chainBgCtx, batchCancel)
			}
		}
		started := false
		defer func() {
			if !started {
				stopChainCancel()
				batchCancel()
				s.bgTransferWG.Done()
			}
		}()

		bgCtx := logging.WithTraceID(batchCtx, traceID)
		queueKeys := make([]string, len(items))
		itemCtxs := make([]context.Context, len(items))
		itemCancels := make([]context.CancelFunc, len(items))
		startedBase := time.Now()
		rawMode := strings.ToLower(strings.TrimSpace(req.TransferType))

		for i, it := range items {
			srcStorage := strings.ToLower(strings.TrimSpace(it.Storage))
			if srcStorage == "" {
				srcStorage = "local"
			}
			qKey := fmt.Sprintf("manual:%s:%04d", traceID, i)
			itemCtx, itemCancel := context.WithCancel(bgCtx)
			queueKeys[i] = qKey
			itemCtxs[i] = itemCtx
			itemCancels[i] = itemCancel

			title := strings.TrimSpace(it.Name)
			if title == "" {
				title = filepath.Base(it.Path)
			}
			totalBytes := it.Size
			if totalBytes <= 0 && srcStorage == "local" {
				if fi, serr := os.Stat(it.Path); serr == nil && !fi.IsDir() {
					totalBytes = fi.Size()
				}
			}
			_, itemSnaps := resolveItemOldLogIDsAndSnaps(i, it.Path)
			var primarySnap *transferHistoryDestSnapshot
			if len(itemSnaps) > 0 {
				primarySnap = itemSnaps[0]
			}
			hintDestStorage, _, hintDirTransferType := s.resolveManualItemTransferPolicyForStorage(
				ctx, it.Path, srcStorage, domain.NormalizeMediaType(req.MediaType), "", explicitTargetStorage, explicitDestRoot, primarySnap,
			)
			itemRawMode := rawMode
			if itemRawMode == "" {
				itemRawMode = strings.ToLower(strings.TrimSpace(hintDirTransferType))
			}
			mode := resolveManualTransferMode(srcStorage, hintDestStorage, itemRawMode)
			s.deps.TransferChain.EnqueuePendingTask(qKey, chain.ActiveTransferTask{
				Key:         qKey,
				Title:       title,
				Src:         it.Path,
				Mode:        string(mode),
				State:       "queued",
				StageLabel:  "等待整理",
				TotalBytes:  totalBytes,
				CanCancel:   true,
				StartedAt:   startedBase.Add(time.Duration(i) * time.Millisecond).Format("2006-01-02 15:04:05.000"),
				MediaType:   strings.TrimSpace(req.MediaType),
				SrcStorage:  srcStorage,
				DestStorage: hintDestStorage,
			}, itemCancel)
		}

		started = true
		go func() {
			defer s.bgTransferWG.Done()
			defer stopChainCancel()
			defer batchCancel()
			_ = executeBatch(bgCtx, bgDrainCh, queueKeys, itemCtxs, itemCancels)
		}()

		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: fmt.Sprintf("已添加 %d 项到整理列表，正在后台顺序整理", len(items)),
			Data: map[string]any{
				"background": true,
				"queued":     len(items),
				"trace_id":   traceID,
			},
		})
		return
	}

	summary := executeBatch(ctx, nil, nil, nil, nil)
	outcomes := summary.outcomes
	failedMsgs := summary.failedMsgs
	rapidCount := summary.rapidCount
	queuedWaitingCount := summary.queuedWaitingCount
	queuedUploadCount := summary.queuedUploadCount

	if len(outcomes) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: strings.Join(failedMsgs, "; "), Data: map[string]any{"trace_id": traceID}})
		return
	}
	cloudLabel := func(slug string) string {
		switch NormalizeCloudStorageSlug(slug) {
		case "u139":
			return "移动云盘"
		case "guangya":
			return "光鸭云盘"
		case "gdrive":
			return "Google Drive"
		case "u115":
			return "115 "
		default:
			return "云盘"
		}
	}
	batchCloudLabel := func() string {
		seen := ""
		for _, oc := range outcomes {
			if oc == nil {
				continue
			}
			s := NormalizeCloudStorageSlug(oc.DestStorage)
			if !IsSupportedCloudStorage(s) {
				continue
			}
			if seen == "" {
				seen = s
			} else if seen != s {
				return "云盘"
			}
		}
		if seen == "" {
			seen = NormalizeCloudStorageSlug(explicitTargetStorage)
		}
		return cloudLabel(seen)
	}
	msg := "整理执行完成"
	switch {
	case len(failedMsgs) > 0:
		msg = fmt.Sprintf("已完成 %d/%d 项（失败：%s）", len(outcomes), len(items), strings.Join(failedMsgs, "; "))
	case len(outcomes) == 1 && outcomes[0].Queued && outcomes[0].QueueState == "waiting_rapid":
		lbl := strings.TrimSpace(cloudLabel(outcomes[0].DestStorage))
		msg = fmt.Sprintf("未命中%s秒传，已进入延迟秒传等待队列", lbl)
	case len(outcomes) == 1 && outcomes[0].Queued:
		lbl := strings.TrimSpace(cloudLabel(outcomes[0].DestStorage))
		msg = fmt.Sprintf("未命中%s秒传，已转入后台分片上传（可在进度条查看实时速度）", lbl)
	case len(outcomes) == 1 && outcomes[0].Rapid:
		msg = fmt.Sprintf("%s秒传完成", cloudLabel(outcomes[0].DestStorage))
	case queuedWaitingCount > 0 || queuedUploadCount > 0:
		msg = fmt.Sprintf("已受理 %d 项（%s秒传 %d，延迟秒传 %d，后台上传 %d）", len(outcomes), batchCloudLabel(), rapidCount, queuedWaitingCount, queuedUploadCount)
	case rapidCount == len(outcomes) && rapidCount > 0:
		msg = fmt.Sprintf("全部 %d 项%s秒传完成", rapidCount, batchCloudLabel())
	}
	var data any = outcomes
	if len(items) == 1 {
		data = outcomes[0]
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: data})
}

func (s *Server) handleTransferQueue(w http.ResponseWriter, _ *http.Request) {
	if s.deps.TransferChain == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	tasks := s.deps.TransferChain.ActiveTasks()
	if tasks == nil {
		tasks = []chain.ActiveTransferTask{}
	}
	writeJSON(w, http.StatusOK, tasks)
}

type transferQueueTaskKeyRequest struct {
	Key string `json:"key"`
}

func (s *Server) handleTransferQueueForceUpload(w http.ResponseWriter, r *http.Request) {
	var body transferQueueTaskKeyRequest
	if err := decodeJSONBody(r, &body); err != nil || strings.TrimSpace(body.Key) == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少任务标识 key")
		return
	}
	if s.deps.TransferChain == nil || !s.deps.TransferChain.ForceUploadNow(strings.TrimSpace(body.Key)) {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "任务不存在或已进入上传阶段"})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已触发立即上传至云盘"})
}

func (s *Server) handleTransferQueueCancel(w http.ResponseWriter, r *http.Request) {
	var body transferQueueTaskKeyRequest
	if err := decodeJSONBody(r, &body); err != nil || strings.TrimSpace(body.Key) == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少任务标识 key")
		return
	}
	if s.deps.TransferChain == nil || !s.deps.TransferChain.CancelTask(strings.TrimSpace(body.Key)) {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "任务已结束或无法取消"})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已发送取消指令（已传分片保留续传）"})
}

// Cloud115UploadPolicyConfigKey 是 systemconfig 中持久化 115 秒传与上传策略的键名。
const Cloud115UploadPolicyConfigKey = "Cloud115UploadPolicy"

// LoadCloud115UploadPolicy 从数据库加载 115 秒传与上传策略（未配置时返回安全默认值）。
func LoadCloud115UploadPolicy(ctx context.Context, database *db.DB) domain.Cloud115UploadPolicy {
	pol := domain.DefaultCloud115UploadPolicy()
	if database == nil {
		return pol
	}
	raw, ok, err := database.GetConfig(ctx, Cloud115UploadPolicyConfigKey)
	if err != nil || !ok || raw == nil {
		return pol
	}
	b, merr := json.Marshal(raw)
	if merr != nil {
		return pol
	}
	if err := json.Unmarshal(b, &pol); err != nil {
		return domain.DefaultCloud115UploadPolicy()
	}
	return pol.Normalized()
}

func (s *Server) handleGetCloud115UploadPolicy(w http.ResponseWriter, r *http.Request) {
	pol := LoadCloud115UploadPolicy(r.Context(), s.deps.DB)
	if s.deps.TransferChain != nil {
		pol = s.deps.TransferChain.UploadPolicy()
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    pol,
	})
}

func (s *Server) handleSaveCloud115UploadPolicy(w http.ResponseWriter, r *http.Request) {
	pol := LoadCloud115UploadPolicy(r.Context(), s.deps.DB)
	if err := decodeJSONBody(r, &pol); err != nil {
		writeDetailError(w, http.StatusBadRequest, "115 上传策略参数格式无效")
		return
	}
	// BUG-209：严格校验 non_rapid_strategy 合法枚举，未知值返回 400，禁止静默改为 direct
	if rawStrat := strings.TrimSpace(string(pol.NonRapidStrategy)); rawStrat != "" {
		parsedStrat, ok := domain.ParseNonRapidStrategy(rawStrat)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的非秒传上传策略: %s（仅支持 direct / delay_then_upload / rapid_only）", rawStrat))
			return
		}
		pol.NonRapidStrategy = parsedStrat
	}
	pol = pol.Normalized()
	if s.deps.DB != nil {
		if err := s.deps.DB.SetConfig(r.Context(), Cloud115UploadPolicyConfigKey, pol); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "保存 115 上传策略失败")
			return
		}
	}
	if s.deps.TransferChain != nil {
		s.deps.TransferChain.SetUploadPolicy(pol)
	}
	if transferLog := s.transferLogger(); transferLog != nil {
		transferLog.InfoContext(r.Context(), fmt.Sprintf("已更新 115 秒传与上传策略（非秒传方案：%s，并发：%d）", pol.NonRapidStrategy, pol.MaxUploadTasks),
			"non_rapid_strategy", string(pol.NonRapidStrategy),
			"delay_upload_seconds", pol.DelayUploadSeconds,
			"instant_check_interval", pol.InstantCheckInterval,
			"instant_check_count", pol.InstantCheckCount,
			"small_file_threshold_mb", pol.SmallFileThresholdMB,
			"pre_upload_local_strm", pol.PreUploadLocalStrm,
			"max_upload_tasks", pol.MaxUploadTasks,
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "115 秒传与上传策略已保存并生效",
		Data:    pol,
	})
}

func (s *Server) handleTransferNow(w http.ResponseWriter, r *http.Request) {
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeTransfer).Info("收到立即整理触发请求", "method", r.Method)
	}
	if s.deps.Scheduler != nil {
		_ = s.deps.Scheduler.TriggerAsync(scheduler.JobTransfer)
		_ = s.deps.Scheduler.TriggerAsync(scheduler.JobDirectoryMonitor)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已触发立即整理"})
}

func (s *Server) loadConfiguredRenameFormat(ctx context.Context, mType domain.MediaType) string {
	key := "MOVIE_RENAME_FORMAT"
	if mType == domain.MediaTypeTV {
		key = "TV_RENAME_FORMAT"
	}
	if s.deps.DB != nil {
		for _, dbKey := range []string{"Env:" + key, key} {
			if v, ok, _ := s.deps.DB.GetConfig(ctx, dbKey); ok {
				if str, isStr := v.(string); isStr && strings.TrimSpace(str) != "" {
					return strings.TrimSpace(str)
				}
			}
		}
	}
	if s.deps.Config != nil {
		if str := strings.TrimSpace(s.deps.Config.GetString(ctx, key, "")); str != "" {
			return str
		}
	}
	if mType == domain.MediaTypeTV {
		return metainfo.TVLibraryFormat
	}
	return metainfo.MovieLibraryFormat
}

func (s *Server) resolveDirectoryFolderFlags(ctx context.Context, destStorage, destRoot string, reqType, reqCat *bool) (useTypeFolder bool, useCategoryFolder bool) {
	useTypeFolder = false
	useCategoryFolder = true
	if s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(ctx, "Directories"); ok {
			if arr, ok := raw.([]any); ok {
				normDest := strings.TrimRight(strings.TrimSpace(destRoot), "/")
				normDestStor := normalizeManualStorageSlug(destStorage)
				var matched map[string]any
				var firstFallback map[string]any
				for _, item := range arr {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if normDestStor != "" && directoryRuleDestStorage(m) != normDestStor {
						continue
					}
					if firstFallback == nil {
						firstFallback = m
					}
					lp := strings.TrimRight(strings.TrimSpace(fmt.Sprint(m["library_path"])), "/")
					if lp == "<nil>" {
						lp = ""
					}
					if normDest != "" && lp == normDest {
						matched = m
						break
					}
				}
				if matched == nil {
					matched = firstFallback
				}
				if matched != nil {
					if v, exists := matched["library_type_folder"]; exists {
						if b, isB := v.(bool); isB {
							useTypeFolder = b
						}
					}
					if v, exists := matched["library_category_folder"]; exists {
						if b, isB := v.(bool); isB {
							useCategoryFolder = b
						}
					}
				}
			}
		}
	}
	if reqType != nil {
		useTypeFolder = *reqType
	}
	if reqCat != nil {
		useCategoryFolder = *reqCat
	}
	return useTypeFolder, useCategoryFolder
}

func (s *Server) resolveDirectoryOverwriteMode(ctx context.Context, destStorage, destRoot string) string {
	if s.deps.DB == nil {
		return ""
	}
	normDest := strings.TrimRight(strings.TrimSpace(destRoot), "/")
	if normDest == "" {
		return ""
	}
	normDestStor := normalizeManualStorageSlug(destStorage)
	if normDestStor == "" {
		normDestStor = "local"
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return ""
	}
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		if directoryRuleDestStorage(m) != normDestStor {
			continue
		}
		ov := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["overwrite_mode"])))
		if ov == "<nil>" || ov == "" {
			continue
		}
		for _, k := range []string{"library_path", "dir_dest_path"} {
			lp := strings.TrimRight(strings.TrimSpace(fmt.Sprint(m[k])), "/")
			if lp != "" && lp != "<nil>" && lp == normDest {
				return ov
			}
		}
	}
	// 自定义 dest_root 未命中同存储目录规则 library_path 时返回空，交由整理链默认策略处理，严禁跨存储借用或借用全表无关首条规则的 overwrite_mode。
	return ""
}

func applyFolderPrefixes(rendered string, mType domain.MediaType, category string, useTypeFolder, useCategoryFolder bool) string {
	return applyFolderPrefixesForRoot("", rendered, mType, category, useTypeFolder, useCategoryFolder)
}

func applyFolderPrefixesForRoot(destRoot, rendered string, mType domain.MediaType, category string, useTypeFolder, useCategoryFolder bool) string {
	var prefixes []string
	if useTypeFolder {
		if mType == domain.MediaTypeTV {
			prefixes = append(prefixes, "电视剧")
		} else {
			prefixes = append(prefixes, "电影")
		}
	}
	if useCategoryFolder && strings.TrimSpace(category) != "" {
		if segs, ok := domain.SplitCategoryPath(category); ok {
			prefixes = append(prefixes, segs...)
		}
	}
	return domain.AssembleLibraryRelPath(destRoot, prefixes, rendered)
}

func (s *Server) handleTransferNamePreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qVals := r.URL.Query()
	var postParams map[string]string
	if r.Method == http.MethodPost && r.Body != nil {
		var bodyMap map[string]any
		if err := decodeJSONBody(r, &bodyMap); err != nil && !errors.Is(err, io.EOF) {
			writeDetailError(w, http.StatusBadRequest, "命名预览参数无效: "+err.Error())
			return
		}
		if len(bodyMap) > 0 {
			postParams = make(map[string]string, len(bodyMap))
			for k, v := range bodyMap {
				if v == nil {
					continue
				}
				switch tv := v.(type) {
				case string:
					postParams[k] = tv
				case bool:
					if tv {
						postParams[k] = "true"
					} else {
						postParams[k] = "false"
					}
				case float64:
					if tv == float64(int64(tv)) {
						postParams[k] = strconv.FormatInt(int64(tv), 10)
					} else {
						postParams[k] = strconv.FormatFloat(tv, 'f', -1, 64)
					}
				case []any:
					lines := make([]string, 0, len(tv))
					for _, item := range tv {
						if sItem, ok := item.(string); ok {
							lines = append(lines, sItem)
						}
					}
					postParams[k] = strings.Join(lines, "\n")
				}
			}
		}
	}
	getParam := func(key string) string {
		if postParams != nil {
			if v, ok := postParams[key]; ok {
				return v
			}
		}
		return qVals.Get(key)
	}
	getIntParam := func(key string, def int) int {
		raw := strings.TrimSpace(getParam(key))
		if raw == "" {
			return def
		}
		if n, err := strconv.Atoi(raw); err == nil {
			return n
		}
		return def
	}

	filename := strings.TrimSpace(getParam("filename"))
	rawPathQuery := strings.TrimSpace(getParam("path"))
	// 优先保留完整 path（含父目录上下文：字幕组/季号/年份/显式锚点），仅在未传 path 时回退裸 filename
	if rawPathQuery != "" {
		filename = rawPathQuery
	}
	subtitle := strings.TrimSpace(getParam("subtitle"))
	customFmt := strings.TrimSpace(getParam("format"))
	fileType := strings.TrimSpace(getParam("filetype"))
	rawIsDir := strings.TrimSpace(getParam("is_dir"))
	rawEntryType := strings.ToLower(strings.TrimSpace(getParam("entry_type")))
	isDir := strings.EqualFold(rawIsDir, "true") || rawIsDir == "1" || rawEntryType == "dir" || rawEntryType == "directory"
	expandDir := parseBoolParam(getParam("expand_dir"))
	expandedFromDir := false
	sampleSource := ""
	destRoot := strings.TrimSpace(getParam("dest_root"))
	targetStorQuery, okTargetStor := s.resolveAllowedStorageSlug(ctx, getParam("target_storage"), true)
	if !okTargetStor {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的目标存储类型: %s", strings.TrimSpace(getParam("target_storage"))))
		return
	}
	srcStorQuery, okSrcStor := s.resolveAllowedStorageSlug(ctx, getParam("src_storage"), true)
	if !okSrcStor {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的源存储类型: %s", strings.TrimSpace(getParam("src_storage"))))
		return
	}
	// BUG-206：与 manual 整理统一校验季号边界 0..100，越界或非法整数返回 400
	var reqSeason *int
	if rawSeason := strings.TrimSpace(getParam("season")); rawSeason != "" {
		sn, serr := strconv.Atoi(rawSeason)
		if serr != nil || sn < 0 || sn > 100 {
			writeDetailError(w, http.StatusBadRequest, "季号必须在 0 到 100 之间")
			return
		}
		reqSeason = &sn
	}

	if domain.HasDotDotSegment(filename) || domain.HasDotDotSegment(rawPathQuery) {
		writeDetailError(w, http.StatusForbidden, "非法路径：禁止路径穿越")
		return
	}
	if strings.HasPrefix(filename, "/") && !IsSupportedCloudStorage(srcStorQuery) {
		if cleanLocal, status, msg := s.validateManualLocalPath(filename, false, false); status != 0 {
			writeDetailError(w, status, "非法的源文件路径: "+msg)
			return
		} else if fi, serr := os.Stat(cleanLocal); serr == nil && fi.IsDir() && !chain.IsLocalBlurayDir(cleanLocal) {
			if expandDir {
				// 手动整理弹窗选中普通容器大目录（如「国产剧」「Tv」）时，抽样目录内首个真实正片视频做预览，
				// 避免将容器目录名错当成单部电影识别并错误覆写「按类型/二级分类目录」开关。
				if samplePath := chain.FindFirstLocalVideoFileForMedia(cleanLocal, domain.NormalizeMediaType(fileType)); samplePath != "" {
					filename = samplePath
					sampleSource = samplePath
					expandedFromDir = true
					isDir = false
				} else {
					isDir = true
				}
			} else if !isDir && rawIsDir == "" && rawEntryType == "" {
				// 调用方未显式传 is_dir 且本地路径确为普通目录（非 BDMV 原盘）时，自动按目录预览避免误拼 .mkv
				isDir = true
			}
		}
	}
	if destRoot != "" {
		if domain.HasDotDotSegment(destRoot) {
			writeDetailError(w, http.StatusForbidden, "非法的目标目录：禁止路径穿越")
			return
		}
		if !IsSupportedCloudStorage(targetStorQuery) {
			cleanDest, status, msg := s.validateManualLocalPath(destRoot, false, true)
			if status != 0 {
				writeDetailError(w, status, "非法的目标目录: "+msg)
				return
			}
			destRoot = cleanDest
		} else if !strings.HasPrefix(destRoot, "/") {
			writeDetailError(w, http.StatusBadRequest, "云端目标目录必须以 / 开头")
			return
		}
	}
	episodeOffset := strings.TrimSpace(getParam("episode_offset"))
	episodeFormat := strings.TrimSpace(getParam("episode_format"))
	episodeGroup := strings.TrimSpace(getParam("episode_group"))
	partHint := strings.TrimSpace(getParam("part"))
	if partHint == "" {
		partHint = strings.TrimSpace(getParam("episode_part"))
	}
	tmdbID, doubanID, bangumiID, aniListID, extIDErr := resolveManualExternalMediaIDs(
		getParam("media_source"),
		getParam("media_id"),
		getIntParam("tmdbid", 0),
		getParam("doubanid"),
		getIntParam("bangumiid", 0),
		getIntParam("anilistid", 0),
	)
	if extIDErr != nil {
		writeDetailError(w, http.StatusBadRequest, extIDErr.Error())
		return
	}
	explicitExternalID := tmdbID > 0 || doubanID != "" || bangumiID > 0 || aniListID > 0
	fromHistory := parseBoolParam(getParam("from_history"))
	var reqTypeDir, reqCatDir *bool
	if raw := strings.ToLower(strings.TrimSpace(getParam("library_type_folder"))); raw == "true" || raw == "1" {
		b := true
		reqTypeDir = &b
	} else if raw == "false" || raw == "0" {
		b := false
		reqTypeDir = &b
	}
	if raw := strings.ToLower(strings.TrimSpace(getParam("library_category_folder"))); raw == "true" || raw == "1" {
		b := true
		reqCatDir = &b
	} else if raw == "false" || raw == "0" {
		b := false
		reqCatDir = &b
	}

	var parsed *domain.ParsedMedia
	var media *domain.MediaInfo
	var histRec *db.TransferHistoryView
	isBlurayPreview := false
	blurayRootForPreview := ""
	parseTarget := filename
	if filename != "" {
		if bdRoot, ok := chain.ResolveBlurayRootDir(filename); ok {
			isBlurayPreview = true
			blurayRootForPreview = bdRoot
			parseTarget = bdRoot
		} else {
			upperSlash := strings.ToUpper(strings.ReplaceAll(filename, `\`, "/"))
			if strings.Contains(upperSlash, "/BDMV/") || strings.HasSuffix(upperSlash, "/BDMV") {
				isBlurayPreview = true
				idx := strings.Index(upperSlash, "/BDMV")
				if idx > 0 {
					blurayRootForPreview = strings.TrimRight(filename[:idx], `/\`)
					if blurayRootForPreview != "" {
						parseTarget = blurayRootForPreview
					}
				}
			}
		}
		// 严格区分真实文件路径与含多语斜杠（如 "[VCB-Studio] 中文 / Romaji / 日文 ..." 或 "22/7"）的种子标题，
		// 防止 filepath.Base 误将多语标题斜杠当作目录分隔符而截丢行首字幕组与前段片名。
		treatAsPath := rawPathQuery != "" || isBlurayPreview || metainfo.LooksLikeFilePath(parseTarget)
		isFile := !isDir && !isBlurayPreview && (metainfo.ExtractSafeMediaExt(parseTarget) != "" || treatAsPath)
		if rawIsFile := strings.ToLower(strings.TrimSpace(getParam("isfile"))); !isDir && !isBlurayPreview {
			if rawIsFile == "true" || rawIsFile == "1" {
				isFile = true
			} else if rawIsFile == "false" || rawIsFile == "0" {
				isFile = false
			}
		}
		var dirChain []string
		baseInput := parseTarget
		if treatAsPath {
			dirChain = extractDirChain(parseTarget)
			normTarget := strings.ReplaceAll(parseTarget, `\`, "/")
			if strings.Contains(normTarget, "/") {
				baseInput = filepath.Base(normTarget)
			}
		}
		if fromHistory && !explicitExternalID && s.deps.DB != nil {
			if rec, herr := s.deps.DB.FindLatestTransferHistoryBySrc(ctx, filename, srcStorQuery); herr == nil && rec != nil {
				histRec = rec
				if reqSeason == nil {
					if sn, ok := parseSingleSeasonNumber(histRec.Seasons); ok {
						sVal := sn
						reqSeason = &sVal
					}
				}
				if episodeGroup == "" && strings.TrimSpace(histRec.EpisodeGroup) != "" {
					episodeGroup = strings.TrimSpace(histRec.EpisodeGroup)
				}
				if fileType == "" && strings.TrimSpace(histRec.Type) != "" {
					fileType = strings.TrimSpace(histRec.Type)
				}
			}
		}
		customWords := parseTemporaryCustomWords(getParam("custom_words"))
		if len(customWords) > 0 {
			parsed = s.parseWithTemporaryCustomWords(ctx, baseInput, subtitle, dirChain, isFile, customWords)
			if explicitExternalID && s.deps.Metadata != nil {
				hintType := domain.NormalizeMediaType(fileType)
				if hintType == domain.MediaTypeUnknown && parsed != nil {
					hintType = parsed.Type
				}
				qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
					TMDBID:        tmdbID,
					DoubanID:      doubanID,
					BangumiID:     bangumiID,
					AniListID:     aniListID,
					MediaType:     hintType,
					EpisodeGroup:  episodeGroup,
					RecognizeMode: true,
				})
				cancel()
				if err == nil && res != nil && res.Media != nil {
					media = res.Media
					if media.Category == "" && s.deps.CategoryMatcher != nil {
						media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
					}
				}
			} else if histRec != nil && (histRec.TMDBID > 0 || strings.TrimSpace(histRec.IMDBID) != "") {
				hintType := domain.NormalizeMediaType(fileType)
				if hintType == domain.MediaTypeUnknown && parsed != nil {
					hintType = parsed.Type
				}
				if s.deps.Metadata != nil {
					qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
					res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
						TMDBID:        histRec.TMDBID,
						IMDBID:        strings.TrimSpace(histRec.IMDBID),
						MediaType:     hintType,
						EpisodeGroup:  episodeGroup,
						RecognizeMode: true,
					})
					cancel()
					if err == nil && res != nil && res.Media != nil {
						media = res.Media
						if media.Category == "" && s.deps.CategoryMatcher != nil {
							media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
						}
					}
				}
				if media == nil {
					media = buildMediaInfoFromTransferHistory(histRec, hintType)
				}
			} else if s.deps.MediaChain != nil && parsed != nil {
				qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				media, _ = s.deps.MediaChain.RecognizeMedia(qCtx, parsed)
				cancel()
			}
		} else if explicitExternalID {
			if s.deps.Recognizer != nil {
				parsed, _ = s.deps.Recognizer.Parse(ctx, baseInput, subtitle, dirChain, isFile)
			}
			if s.deps.Metadata != nil {
				hintType := domain.NormalizeMediaType(fileType)
				if hintType == domain.MediaTypeUnknown && parsed != nil {
					hintType = parsed.Type
				}
				qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
					TMDBID:        tmdbID,
					DoubanID:      doubanID,
					BangumiID:     bangumiID,
					AniListID:     aniListID,
					MediaType:     hintType,
					EpisodeGroup:  episodeGroup,
					RecognizeMode: true,
				})
				cancel()
				if err == nil && res != nil && res.Media != nil {
					media = res.Media
					if media.Category == "" && s.deps.CategoryMatcher != nil {
						media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
					}
				}
			}
		} else if histRec != nil && (histRec.TMDBID > 0 || strings.TrimSpace(histRec.IMDBID) != "") {
			if s.deps.Recognizer != nil {
				parsed, _ = s.deps.Recognizer.Parse(ctx, baseInput, subtitle, dirChain, isFile)
			}
			hintType := domain.NormalizeMediaType(fileType)
			if hintType == domain.MediaTypeUnknown && parsed != nil {
				hintType = parsed.Type
			}
			if s.deps.Metadata != nil {
				qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
					TMDBID:        histRec.TMDBID,
					IMDBID:        strings.TrimSpace(histRec.IMDBID),
					MediaType:     hintType,
					EpisodeGroup:  episodeGroup,
					RecognizeMode: true,
				})
				cancel()
				if err == nil && res != nil && res.Media != nil {
					media = res.Media
					if media.Category == "" && s.deps.CategoryMatcher != nil {
						media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
					}
				}
			}
			if media == nil {
				media = buildMediaInfoFromTransferHistory(histRec, hintType)
			}
		} else if s.deps.MediaChain != nil {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			parsed, media, _ = s.deps.MediaChain.Recognize(qCtx, baseInput, subtitle, dirChain, isFile)
			cancel()
		} else if s.deps.Recognizer != nil {
			parsed, _ = s.deps.Recognizer.Parse(ctx, baseInput, subtitle, dirChain, isFile)
		}
		if histRec != nil && parsed != nil && len(strings.TrimSpace(r.URL.Query().Get("episodes"))) == 0 && len(strings.TrimSpace(r.URL.Query().Get("episode"))) == 0 && episodeFormat == "" {
			if eps := parseEpisodeListFromText(histRec.Episodes); len(eps) > 0 {
				pCopy := *parsed
				pCopy.EpisodeList = eps
				firstEp := eps[0]
				pCopy.BeginEpisode = &firstEp
				if len(eps) > 1 {
					lastEp := eps[len(eps)-1]
					pCopy.EndEpisode = &lastEp
				} else {
					pCopy.EndEpisode = nil
				}
				pCopy.TotalEpisode = len(eps)
				parsed = &pCopy
			}
		}
	}

	rendered := ""
	category := ""
	var renderErr string
	resolvedUseTypeDir := false
	resolvedUseCatDir := true
	resolvedGenerateStrm := true
	resolvedDestRoot := destRoot
	resolvedDestStorage := ""
	if parsed != nil {
		// 支持前端手动整理实时预览覆写季号、指定集数、集数偏移、Part 与剧集组，与实际执行共用同一覆写逻辑
		var reqEpisodes []int
		if rawEps := strings.TrimSpace(r.URL.Query().Get("episodes")); rawEps != "" {
			for _, seg := range strings.Split(rawEps, ",") {
				seg = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(seg), "E"), "e")
				if ep, err := strconv.Atoi(seg); err == nil && ep >= 0 {
					reqEpisodes = append(reqEpisodes, ep)
				}
			}
		} else if rawEp := strings.TrimSpace(r.URL.Query().Get("episode")); rawEp != "" {
			trimmedEp := strings.TrimPrefix(strings.TrimPrefix(rawEp, "E"), "e")
			if ep, err := strconv.Atoi(trimmedEp); err == nil && ep >= 0 {
				reqEpisodes = append(reqEpisodes, ep)
			}
		}
		previewFormatMatched := false
		if len(reqEpisodes) == 0 && episodeFormat != "" {
			if fmtEps, ok := extractEpisodesByManualFormat(filepath.Base(filename), episodeFormat); ok && len(fmtEps) > 0 {
				reqEpisodes = fmtEps
				previewFormatMatched = true
			}
		}

		ext := ""
		if !isDir {
			ext = metainfo.ExtractSafeMediaExt(filename)
			if ext == "" {
				ext = ".mkv"
			}
		}
		explicitPreviewType := domain.NormalizeMediaType(fileType)
		mType := parsed.Type
		if media != nil && media.Type != "" && media.Type != domain.MediaTypeUnknown {
			mType = media.Type
		}
		if explicitPreviewType != domain.MediaTypeUnknown {
			mType = explicitPreviewType
			pCopy := *parsed
			pCopy.Type = explicitPreviewType
			parsed = &pCopy
		} else if previewFormatMatched && mType != domain.MediaTypeTV {
			mType = domain.MediaTypeTV
			pCopy := *parsed
			pCopy.Type = domain.MediaTypeTV
			parsed = &pCopy
		}
		if mType == "" || mType == domain.MediaTypeUnknown {
			mType = domain.MediaTypeMovie
		}
		if media == nil {
			media = &domain.MediaInfo{
				Title: parsed.Title,
				Year:  parsed.Year,
				Type:  mType,
			}
		} else if explicitPreviewType != domain.MediaTypeUnknown && media.Type != explicitPreviewType {
			// BUG-154：显式强制类型覆写时同步更新 media.Type 并按新类型重算二级分类
			mCopy := *media
			mCopy.Type = explicitPreviewType
			mCopy.Category = ""
			media = &mCopy
		}
		if media.Category == "" && s.deps.CategoryMatcher != nil {
			media.Category = strings.TrimSpace(s.deps.CategoryMatcher.MatchMediaInfo(media))
		}
		if reqSeason != nil && *reqSeason >= 0 {
			sn := *reqSeason
			media.Season = &sn
		}
		category = strings.TrimSpace(media.Category)

		// 先经 episode.remap 插件修正季集，再叠加用户显式手动预览覆写，保证预览与实际整理结果一致
		parsed, _ = chain.ApplyTransferEpisodeRemap(ctx, s.episodeRemapHooks(), filename, subtitle, parsed, media, 0, reqSeason, episodeGroup)
		parsed = applyManualOverridesToParsed(parsed, reqSeason, reqEpisodes, episodeOffset, partHint, episodeGroup)

		// BUG-205 & 预览/执行同源一致性：预览与 manual 共用完全相同的 resolveManualItemTransferPolicyForStorage
		// （包含 srcStorage 隔离、跨存储目录规则 + 云盘 STRM 映射解析及 from_history 旧目标存储兜底）
		var previewOldSnap *transferHistoryDestSnapshot
		if histRec != nil {
			previewOldSnap = &transferHistoryDestSnapshot{
				LogID:       histRec.ID,
				Src:         histRec.Src,
				Dest:        histRec.Dest,
				DestStorage: histRec.DestStorage,
			}
		}
		resolvedDestStorage, resolvedDestRoot, _ = s.resolveManualItemTransferPolicyForStorage(
			ctx, filename, srcStorQuery, mType, category, targetStorQuery, destRoot, previewOldSnap,
		)
		resolvedGenerateStrm = s.resolveManualItemGenerateStrmForStorage(
			ctx, filename, srcStorQuery, mType, category, resolvedDestStorage, resolvedDestRoot,
		)

		tpl := customFmt
		if tpl == "" {
			tpl = s.loadConfiguredRenameFormat(ctx, mType)
		}
		ctxMap := metainfo.BuildRenameContext(parsed, media, ext)
		chain.EnrichRenameContextWithEpisodeMeta(ctx, s.deps.MediaChain, tpl, ctxMap, parsed, media)
		if out, err := metainfo.RenderRenamePath(tpl, ctxMap, ""); err != nil {
			renderErr = err.Error()
		} else {
			out = metainfo.ApplyTransferRenameHook(ctx, s.transferRenameHooks(), tpl, ctxMap, media, out, "", metainfo.RenameContextOptions{
				DryRun: true,
				Stage:  "preview",
			})
			useTypeDir, useCatDir := s.resolveDirectoryFolderFlagsForItem(ctx, filename, srcStorQuery, mType, category, resolvedDestStorage, resolvedDestRoot, reqTypeDir, reqCatDir)
			resolvedUseTypeDir = useTypeDir
			resolvedUseCatDir = useCatDir
			if isDir {
				// 文件夹原地重命名预览：只取标准媒体目录名首段且不附加任何视频文件扩展名或库分类前缀
				normOut := strings.Trim(strings.ReplaceAll(out, `\`, "/"), "/")
				dirName := normOut
				if idx := strings.Index(normOut, "/"); idx > 0 {
					dirName = strings.TrimSpace(normOut[:idx])
				}
				if badExt := metainfo.ExtractSafeMediaExt(dirName); badExt != "" {
					dirName = strings.TrimSpace(strings.TrimSuffix(dirName, badExt))
				}
				rendered = dirName
			} else {
				rendered = applyFolderPrefixesForRoot(resolvedDestRoot, out, mType, category, useTypeDir, useCatDir)
				if isBlurayPreview {
					if renderedRel, rerr := domain.NewMediaRelPath(rendered); rerr == nil {
						if bdRel, berr := chain.BuildBlurayTargetRelPath(renderedRel, mType, parsed.Part, 1, blurayRootForPreview); berr == nil {
							rendered = bdRel.String()
						}
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: renderErr == "",
		Message: renderErr,
		Data: map[string]any{
			"filename":                filename,
			"name":                    rendered,
			"category":                category,
			"dest_root":               resolvedDestRoot,
			"dest_storage":            resolvedDestStorage,
			"library_type_folder":     resolvedUseTypeDir,
			"library_category_folder": resolvedUseCatDir,
			"generate_strm":           resolvedGenerateStrm,
			"is_bluray_dir":           isBlurayPreview,
			"is_dir":                  isDir,
			"expanded_from_dir":       expandedFromDir,
			"sample_source":           sampleSource,
			"parsed":                  parsed,
			"media":                   media,
		},
	})
}

func dedupManualBlurayRelPath(rawTarget string, used map[string]int) string {
	key := strings.ToLower(strings.TrimSpace(rawTarget))
	if used[key] == 0 {
		used[key] = 1
		return rawTarget
	}
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s/Disc %d", strings.TrimRight(rawTarget, "/"), n)
		ck := strings.ToLower(cand)
		if used[ck] == 0 {
			used[ck] = 1
			return cand
		}
	}
	return rawTarget
}

func (s *Server) resolveDefaultLocalLibraryRoot(ctx context.Context) string {
	if s.deps.DB == nil {
		return ""
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return ""
	}
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		lp := strings.TrimSpace(fmt.Sprint(m["library_path"]))
		if lp == "" || lp == "<nil>" {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["library_storage"])))
		if st == "" || st == "<nil>" || st == "local" {
			return lp
		}
	}
	return ""
}

// ==================== /api/v1/history/* ====================

// parseServerDateToUnixMilli 将服务端时间字符串（无时区 "2006-01-02 15:04:05" 或带时区 RFC3339）
// 按服务端本地时区 (time.Local) 解析为绝对毫秒时间戳（UnixMilli），消除跨时区浏览器显示偏移（BUG-270）。
func parseServerDateToUnixMilli(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	for _, tzLayout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700",
	} {
		if t, err := time.Parse(tzLayout, s); err == nil {
			return t.UnixMilli()
		}
	}
	for _, localLayout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(localLayout, s, time.Local); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

type transferHistoryAPIItem struct {
	db.TransferHistoryView
	DateTS       int64 `json:"date_ts,omitempty"`
	GenerateStrm *bool `json:"generate_strm,omitempty"`
}

type downloadHistoryAPIItem struct {
	db.DownloadHistoryRow
	DateTS int64 `json:"date_ts,omitempty"`
}

func (s *Server) handleHistoryTransferList(w http.ResponseWriter, r *http.Request) {
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 30)
	var statusFilter *bool
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		b, ok := parseStrictBoolParam(raw)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("非法的 status 布尔参数: %s", raw))
			return
		}
		statusFilter = &b
	}
	ctx := r.Context()
	list, total, err := s.deps.DB.ListTransferHistory(ctx, title, statusFilter, page, count)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询整理历史失败")
		return
	}
	cloudSuiteEnabled := IsCloudSuiteEnabled(ctx, s.deps.DB)
	var directories []any
	if cloudSuiteEnabled && len(list) > 0 && s.deps.DB != nil {
		if rawDirs, exists, derr := s.deps.DB.GetConfig(ctx, "Directories"); derr == nil && exists && rawDirs != nil {
			if arr, ok := rawDirs.([]any); ok {
				directories = arr
			}
		}
	}
	items := make([]transferHistoryAPIItem, len(list))
	for i, row := range list {
		genStrm := deriveHistoryItemGenerateStrm(row, cloudSuiteEnabled, directories)
		items[i] = transferHistoryAPIItem{
			TransferHistoryView: row,
			DateTS:              parseServerDateToUnixMilli(row.Date),
			GenerateStrm:        &genStrm,
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"list":  items,
			"total": total,
		},
	})
}

func parseBoolParam(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return low == "true" || low == "1" || low == "yes"
}

// parseStrictBoolParam 大小写不敏感严格解析布尔查询参数，非法值返回 ok=false（BUG-167）。
func parseStrictBoolParam(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true, true
	case "false", "0", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// resolveAllowedStorageSlug 校验并规范化存储标识（仅允许 local / u115 / u139 或已配置映射到上述类型的存储，未知返回 false）。
func (s *Server) resolveAllowedStorageSlug(ctx context.Context, raw string, allowEmpty bool) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "auto") {
		if allowEmpty {
			return "", true
		}
		return "local", true
	}
	norm := normalizeManualStorageSlug(trimmed)
	if norm == "local" || IsSupportedCloudStorage(norm) {
		return norm, true
	}
	if cfgType, exists := s.lookupConfiguredStorageType(ctx, trimmed); exists {
		cfgNorm := normalizeManualStorageSlug(cfgType)
		if cfgNorm == "local" || IsSupportedCloudStorage(cfgNorm) {
			return cfgNorm, true
		}
	}
	return "", false
}

// resolveCloud139ItemMeta 为移动云盘文件/目录重命名或删除解析真实 FileID 与 IsDir，避免带 fileid 操作目录误走文件接口（BUG-096）。
func (s *Server) resolveCloud139ItemMeta(ctx context.Context, rawFID, rawPath, rawType string) (fid string, isDir bool) {
	fid = strings.TrimSpace(rawFID)
	typeHintDir := strings.EqualFold(strings.TrimSpace(rawType), "dir") || strings.EqualFold(strings.TrimSpace(rawType), "folder")
	if strings.TrimSpace(rawPath) != "" && s.deps.Cloud139 != nil {
		if item, err := s.deps.Cloud139.GetItemStrict(ctx, cleanCloudDisplayPath(rawPath)); err == nil && item != nil {
			if fid == "" {
				fid = strings.TrimSpace(item.FileID)
			}
			if fid == "" || strings.TrimSpace(item.FileID) == fid {
				return fid, item.IsDir
			}
		}
	}
	if fid != "" {
		if s.deps.DB != nil {
			if cached, err := s.deps.DB.GetCloudFileCacheByID(ctx, "u139", fid); err == nil && cached != nil {
				return fid, cached.IsDir
			}
		}
		if s.deps.Cloud139 != nil {
			if cached, ok := s.deps.Cloud139.LookupCachedItemByID(fid); ok && cached != nil {
				return fid, cached.IsDir
			}
			if probedDir, known := s.deps.Cloud139.ProbeIsDirByID(ctx, fid); known {
				return fid, probedDir
			}
		}
	}
	return fid, typeHintDir
}

func isSuperuserRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	p, ok := PrincipalFromContext(r.Context())
	return ok && p.IsAdmin()
}

func isInternalOrPrivateURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return true
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
	}
	return false
}

func stripServerIDFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if strings.EqualFold(k, "serverId") || strings.EqualFold(k, "server_id") {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}
	if u.Fragment != "" {
		// Emby/Jellyfin Web 链接常在 fragment 中携带 #!/item?id=...&serverId=...
		if qIdx := strings.IndexByte(u.Fragment, '?'); qIdx >= 0 {
			fragPrefix := u.Fragment[:qIdx]
			if fq, ferr := url.ParseQuery(u.Fragment[qIdx+1:]); ferr == nil {
				for k := range fq {
					if strings.EqualFold(k, "serverId") || strings.EqualFold(k, "server_id") {
						fq.Del(k)
					}
				}
				encoded := fq.Encode()
				if encoded != "" {
					u.Fragment = fragPrefix + "?" + encoded
				} else {
					u.Fragment = fragPrefix
				}
			}
		}
	}
	return u.String()
}

// sanitizeMediaServerLinkForUser 按调用方角色脱敏媒体服务器播放/管理链接（BUG-211）：
// 始终剥离 URL Basic Auth userinfo 与凭据查询参数；管理员保留完整地址；普通用户仅在配置了公网 play_host 且链接非内网地址时保留，并剥离 serverId 参数。
func sanitizeMediaServerLinkForUser(cli mediaserver.ServerClient, rawLink string, isAdmin bool) string {
	link := mediaserver.StripURLCredentials(strings.TrimSpace(rawLink))
	if link == "" {
		return ""
	}
	if isAdmin {
		return link
	}
	if cli == nil || strings.TrimSpace(cli.Config().PlayHost) == "" {
		return ""
	}
	if isInternalOrPrivateURL(link) {
		return ""
	}
	return stripServerIDFromURL(link)
}

func (s *Server) listConfiguredTransferRoots() ([]string, map[string][]string) {
	byKey := make(map[string][]string)
	if s.deps.DB == nil {
		return nil, byKey
	}
	raw, ok, _ := s.deps.DB.GetConfig(context.Background(), "Directories")
	if !ok {
		return nil, byKey
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, byKey
	}
	var allRoots []string
	seenAll := make(map[string]struct{})
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, k := range []string{"library_path", "download_path", "path"} {
			p := strings.TrimSpace(fmt.Sprint(m[k]))
			if p == "" || p == "<nil>" {
				continue
			}
			cleanP := filepath.Clean(p)
			if !filepath.IsAbs(cleanP) || cleanP == "/" || cleanP == "." {
				continue
			}
			byKey[k] = append(byKey[k], cleanP)
			if _, dup := seenAll[cleanP]; !dup {
				seenAll[cleanP] = struct{}{}
				allRoots = append(allRoots, cleanP)
			}
		}
	}
	return allRoots, byKey
}

func pathMatchesAnyConfiguredRoot(candidate string, roots []string) bool {
	if len(roots) == 0 {
		return false
	}
	candVariants := domain.NormalizePathVariants(candidate)
	if len(candVariants) == 0 {
		return false
	}
	for _, root := range roots {
		for _, rv := range domain.NormalizePathVariants(root) {
			rNorm := strings.ToLower(filepath.ToSlash(filepath.Clean(rv)))
			for _, cv := range candVariants {
				if strings.ToLower(filepath.ToSlash(filepath.Clean(cv))) == rNorm {
					return true
				}
			}
		}
	}
	return false
}

func pathStrictlyUnderRoot(candidate, root string) bool {
	candVariants := domain.NormalizePathVariants(candidate)
	rootVariants := domain.NormalizePathVariants(root)
	if len(candVariants) == 0 || len(rootVariants) == 0 {
		return false
	}
	under := false
	for _, cv := range candVariants {
		cNorm := strings.ToLower(filepath.ToSlash(filepath.Clean(cv)))
		for _, rv := range rootVariants {
			rNorm := strings.ToLower(filepath.ToSlash(filepath.Clean(rv)))
			if cNorm == rNorm {
				return false
			}
			if domain.PathSameOrUnder(cNorm, rNorm) {
				under = true
			}
		}
	}
	return under
}

func (s *Server) safeDeleteLocalTransferPath(rawPath string) (deleted bool, warn string) {
	deleted, _, warn = s.safeDeleteLocalTransferPathWithMeta(rawPath)
	return deleted, warn
}

func (s *Server) safeDeleteLocalTransferPathWithMeta(rawPath string) (deleted bool, wasDir bool, warn string) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return false, false, ""
	}
	if hasDotDotSegment(trimmed) {
		return false, false, "拒绝删除含路径穿越的路径: " + trimmed
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
		return false, false, "拒绝删除非法或根目录路径: " + trimmed
	}
	if s.isBlockedSensitivePath(clean) {
		return false, false, "拒绝删除系统敏感路径: " + clean
	}
	// 防止误删一级顶层目录（例如 /tmp, /Users, /media, /downloads）
	slashParts := strings.Split(strings.Trim(filepath.ToSlash(clean), "/"), "/")
	if len(slashParts) < 2 {
		return false, false, "拒绝删除顶层目录: " + clean
	}
	// 防止误删已配置的下载/媒体库根目录本身（只允许删除根目录下的子文件或子原盘目录）
	allRoots, _ := s.listConfiguredTransferRoots()
	if pathMatchesAnyConfiguredRoot(clean, allRoots) {
		return false, false, "拒绝删除已配置的存储根目录: " + clean
	}
	// 防父目录符号链接逃逸到敏感路径或受保护存储根目录
	if resolvedParent, perr := filepath.EvalSymlinks(filepath.Dir(clean)); perr == nil {
		resolvedClean := filepath.Join(resolvedParent, filepath.Base(clean))
		if s.isBlockedSensitivePath(resolvedClean) {
			return false, false, "拒绝删除系统敏感路径: " + clean
		}
		if pathMatchesAnyConfiguredRoot(resolvedClean, allRoots) {
			return false, false, "拒绝删除已配置的存储根目录: " + clean
		}
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return false, false, ""
		}
		return false, false, "检查路径失败: " + err.Error()
	}
	if info.IsDir() {
		if s.isProtectedOrAncestorPath(clean) {
			return false, true, "拒绝删除受保护目录或其父目录: " + clean
		}
		if err := os.RemoveAll(clean); err != nil {
			return false, true, "删除目录失败: " + err.Error()
		}
		return true, true, ""
	}
	if err := os.Remove(clean); err != nil {
		return false, false, "删除文件失败: " + err.Error()
	}
	return true, false, ""
}

// cleanupLocalSiblingMediaSidecars 在单个本地媒体文件被安全删除后，同步清理同目录严格同 stem 的伴生文件
// （includeScrapeAssets=true 时同时包含 .nfo/-thumb.*/-mediainfo.json 等刮削伴生）。
func (s *Server) cleanupLocalSiblingMediaSidecars(primaryPath string, includeScrapeAssets bool) (int, []string) {
	companions := chain.FindSiblingMediaSidecars(primaryPath, includeScrapeAssets)
	if len(companions) == 0 {
		return 0, nil
	}
	removed := 0
	var warns []string
	for _, compPath := range companions {
		ok, warn := s.safeDeleteLocalTransferPath(compPath)
		if ok {
			removed++
		} else if warn != "" {
			warns = append(warns, warn)
		}
	}
	return removed, warns
}

// cleanupStrmSiblingMediaSidecars 在删整理历史勾选 delete_dest=true 删除 .strm 后，
// 严格在允许的 STRM 根目录边界内清理同 stem 字幕、音轨与刮削伴生文件（不影响 SafeDeleteOrphanStrm 死链审计）。
func (s *Server) cleanupStrmSiblingMediaSidecars(strmPath string, allowedStrmRoots []string) int {
	if len(allowedStrmRoots) == 0 {
		return 0
	}
	sidecars := chain.FindSiblingMediaSidecars(strmPath, true)
	if len(sidecars) == 0 {
		return 0
	}
	removed := 0
	for _, sc := range sidecars {
		validPath, err := domain.ValidatePathStrictlyUnderRoots(sc, allowedStrmRoots...)
		if err != nil {
			continue
		}
		fi, lerr := os.Lstat(validPath)
		if lerr != nil || fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if rerr := os.Remove(validPath); rerr == nil {
			removed++
		}
	}
	return removed
}

func (s *Server) collectAllowedLibraryAndStrmRoots(ctx context.Context, includeStrm bool) []string {
	_, byKey := s.listConfiguredTransferRoots()
	var roots []string
	seen := make(map[string]struct{}, 8)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || hasDotDotSegment(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		roots = append(roots, clean)
	}
	for _, k := range []string{"library_path", "path"} {
		for _, r := range byKey[k] {
			if !s.isBlockedSensitivePath(r) {
				add(r)
			}
		}
	}
	if includeStrm {
		add(s.deps.DefaultStrmRoot)
		if s.deps.StrmWriter != nil {
			add(s.deps.StrmWriter.Projector().StrmRoot)
		}
		if s.deps.DB != nil {
			rtCfg := LoadStrmRuntimeConfig(ctx, s.deps.DB, s.deps.DefaultStrmRoot, s.deps.DefaultRedirectBaseURL)
			add(rtCfg.StrmOutputDir)
			for _, mp := range rtCfg.EffectiveMappings {
				if mp.Enabled {
					add(mp.StrmDir)
				}
			}
		}
	}
	return roots
}

// collectProtectedLibraryAndStrmRoots 在基础媒体库/STRM 根目录之上，追加受保护的一级类型目录
// （如「电影」「电视剧」）与二级分类目录边界（来自 CategoryMatcher 与 Directories 规则），
// 确保 CleanupOrphanLibraryParents 回收空影片目录时绝不误删共享分类目录或媒体库根。
func (s *Server) collectProtectedLibraryAndStrmRoots(ctx context.Context, includeStrm bool, targetPaths ...string) []string {
	baseRoots := s.collectAllowedLibraryAndStrmRoots(ctx, includeStrm)
	if len(baseRoots) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(baseRoots)*8)
	out := make([]string, 0, len(baseRoots)*8)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || hasDotDotSegment(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	for _, r := range baseRoots {
		add(r)
	}

	typeDirs := []string{"电影", "电视剧", "动漫", "纪录片", "综艺", "Movies", "Movie", "TV", "Shows", "Series", "Anime"}
	typeSeen := make(map[string]struct{}, len(typeDirs)+4)
	for _, td := range typeDirs {
		typeSeen[strings.ToLower(td)] = struct{}{}
	}

	catSeen := make(map[string]struct{}, 16)
	var catDirs []string
	addCat := func(name string) {
		prefixes, ok := domain.CategoryPathPrefixes(name)
		if !ok {
			return
		}
		for _, p := range prefixes {
			key := strings.ToLower(p)
			if _, dup := catSeen[key]; dup {
				continue
			}
			catSeen[key] = struct{}{}
			catDirs = append(catDirs, p)
		}
	}
	if s.deps.CategoryMatcher != nil {
		cfg := s.deps.CategoryMatcher.Config()
		for _, r := range cfg.Movie {
			addCat(r.Name)
		}
		for _, r := range cfg.TV {
			addCat(r.Name)
		}
	}

	// 读取 Directories 配置中的显式类型/分类名与 library_type_folder / library_category_folder 开关
	type dirFolderPolicy struct {
		root        string
		typeFolder  bool
		catFolder   bool
		hasExplicit bool
	}
	var dirPolicies []dirFolderPolicy
	if s.deps.DB != nil {
		if raw, ok, err := s.deps.DB.GetConfig(ctx, "Directories"); err == nil && ok && raw != nil {
			if arr, ok := raw.([]any); ok {
				for _, it := range arr {
					m, ok := it.(map[string]any)
					if !ok {
						continue
					}
					if mt := strings.TrimSpace(flexAnyToStr(m["media_type"])); mt != "" && !strings.ContainsAny(mt, `/\`) {
						if _, dup := typeSeen[strings.ToLower(mt)]; !dup {
							typeSeen[strings.ToLower(mt)] = struct{}{}
							typeDirs = append(typeDirs, mt)
						}
					}
					if mc := strings.TrimSpace(flexAnyToStr(m["media_category"])); mc != "" {
						addCat(mc)
					}
					libPath := strings.TrimSpace(flexAnyToStr(m["library_path"]))
					if libPath == "" {
						libPath = strings.TrimSpace(flexAnyToStr(m["dir_dest_path"]))
					}
					if libPath != "" && filepath.IsAbs(filepath.Clean(libPath)) {
						cleanLib := filepath.Clean(libPath)
						tf := true
						cf := false
						hasExp := false
						if v, exists := m["library_type_folder"]; exists {
							if b, okB := coerceFlexBool(v); okB {
								tf = b
								hasExp = true
							}
						}
						if v, exists := m["library_category_folder"]; exists {
							if b, okB := coerceFlexBool(v); okB {
								cf = b
								hasExp = true
							}
						}
						dirPolicies = append(dirPolicies, dirFolderPolicy{
							root:        cleanLib,
							typeFolder:  tf,
							catFolder:   cf,
							hasExplicit: hasExp,
						})
					}
				}
			}
		}
	}

	// 为所有媒体库/STRM 基础根追加一级类型目录与二级分类目录边界（含多级分类的各级中间目录与末级目录）
	for _, root := range baseRoots {
		for _, td := range typeDirs {
			typePath := filepath.Join(root, td)
			add(typePath)
			for _, cd := range catDirs {
				add(filepath.Join(typePath, filepath.FromSlash(cd)))
			}
		}
		for _, cd := range catDirs {
			add(filepath.Join(root, filepath.FromSlash(cd)))
		}
	}

	// 针对具体目标路径结合 Directories 的 library_category_folder 开关补充自定义分类边界
	// （避免用户自定义分类名未登记在 CategoryMatcher 时被清空最后一部影片后误删，同时绝不误保护剧集目录本身）
	isSeasonDirName := func(seg string) bool {
		low := strings.ToLower(strings.TrimSpace(seg))
		return strings.HasPrefix(low, "season ") || strings.HasPrefix(low, "season_") ||
			strings.HasPrefix(low, "season") && len(low) > len("season") && low[len("season")] >= '0' && low[len("season")] <= '9' ||
			low == "specials" || low == "sps"
	}
	for _, tp := range targetPaths {
		trimmed := strings.TrimSpace(tp)
		if trimmed == "" || hasDotDotSegment(trimmed) {
			continue
		}
		cleanTarget := filepath.Clean(trimmed)
		if !filepath.IsAbs(cleanTarget) {
			continue
		}
		targetDir := filepath.Dir(cleanTarget)
		// 选择最长匹配的 Directories 规则，推算应受保护的自定义分类目录层级
		bestIdx := -1
		bestLen := -1
		for idx, pol := range dirPolicies {
			if pathStrictlyUnderRoot(targetDir, pol.root) && len(pol.root) > bestLen {
				bestIdx = idx
				bestLen = len(pol.root)
			}
		}
		if bestIdx < 0 {
			continue
		}
		pol := dirPolicies[bestIdx]
		if !pol.catFolder {
			continue
		}
		rel, rerr := filepath.Rel(pol.root, targetDir)
		if rerr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		segs := strings.Split(filepath.ToSlash(rel), "/")
		if pol.typeFolder {
			// 仅当第 0 层确认为一级类型目录且后面至少包含「分类目录 + 影片目录」两层时，保护第 1 层自定义二级分类目录
			if len(segs) >= 3 {
				if _, okType := typeSeen[strings.ToLower(segs[0])]; okType && !isSeasonDirName(segs[1]) && !isSeasonDirName(segs[2]) {
					add(filepath.Join(pol.root, segs[0]))
					add(filepath.Join(pol.root, segs[0], segs[1]))
				} else if okType && len(segs) >= 4 && !isSeasonDirName(segs[1]) {
					// 剧集结构：<root>/<类型>/<自定义分类>/<剧集>/<Season 1>
					add(filepath.Join(pol.root, segs[0]))
					add(filepath.Join(pol.root, segs[0], segs[1]))
				}
			}
		} else {
			// 未开启类型目录但显式开启二级分类目录：<root>/<自定义分类>/<影片>/...（排除 <root>/<剧集>/<Season 1>）
			if len(segs) >= 2 && !isSeasonDirName(segs[0]) && !isSeasonDirName(segs[1]) {
				add(filepath.Join(pol.root, segs[0]))
			}
		}
	}

	return out
}

// cleanupOrphanLocalLibraryParents 在媒体库侧删除正片/原盘/.strm 后，沿父目录链安全回收孤立刮削元数据与空目录，
// 并严格保护媒体库根、一级类型目录与二级分类目录边界。
func (s *Server) cleanupOrphanLocalLibraryParents(ctx context.Context, dir string, includeStrm bool, targetPaths ...string) []string {
	allowedRoots := s.collectProtectedLibraryAndStrmRoots(ctx, includeStrm, targetPaths...)
	if len(allowedRoots) == 0 {
		return nil
	}
	return chain.CleanupOrphanLibraryParents(dir, allowedRoots)
}

// cleanupCloudSiblingSubtitles 删除云端主视频后，同步清理云端同目录下严格同主干（stem）的外挂伴生字幕/音轨文件，
// 严禁误删相邻集或其他视频文件的伴生，并同步失效对应云端缓存节点。
func (s *Server) cleanupCloudSiblingSubtitles(ctx context.Context, storage, targetCloudPath, primaryFileID string) int {
	if !IsSupportedCloudStorage(storage) {
		return 0
	}
	cleanCloud := cleanCloudDisplayPath(targetCloudPath)
	if cleanCloud == "" || cleanCloud == "/" {
		return 0
	}
	parentDir := cleanCloudDisplayPath(path.Dir(cleanCloud))
	base := path.Base(cleanCloud)
	ext := path.Ext(base)
	if base == "" || base == "/" || ext == "" || !chain.IsSupportedLocalVideoExt(ext) {
		return 0
	}
	primaryStem := strings.TrimSuffix(base, ext)
	if primaryStem == "" {
		return 0
	}

	type cloudSibling struct {
		fileID string
		name   string
		path   string
		isDir  bool
	}
	var entries []cloudSibling
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	switch storage {
	case "u115":
		if s.deps.Cloud115 == nil {
			return 0
		}
		parentCID := ""
		if s.deps.DB != nil {
			if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(listCtx, "u115", parentDir); cerr == nil && cached != nil {
				parentCID = strings.TrimSpace(cached.RemoteFileID)
			}
		}
		if parentCID == "" {
			if pItem, gerr := s.deps.Cloud115.GetItem(listCtx, parentDir); gerr == nil && pItem != nil {
				parentCID = strings.TrimSpace(pItem.FileID)
			}
		}
		items, err := s.deps.Cloud115.ListDir(listCtx, domain.QoSP0Realtime, parentCID, parentDir)
		if err != nil {
			return 0
		}
		for _, it := range items {
			name := strings.TrimSpace(it.Name)
			if name == "" && it.Path != "" {
				name = path.Base(cleanCloudDisplayPath(it.Path))
			}
			fullPath := cleanCloudDisplayPath(it.Path)
			if fullPath == "/" && name != "" {
				fullPath = cleanCloudDisplayPath(path.Join(parentDir, name))
			}
			entries = append(entries, cloudSibling{
				fileID: strings.TrimSpace(it.FileID),
				name:   name,
				path:   fullPath,
				isDir:  it.IsDir,
			})
		}
	case "u139":
		if s.deps.Cloud139 == nil {
			return 0
		}
		parentID := ""
		if s.deps.DB != nil {
			if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(listCtx, "u139", parentDir); cerr == nil && cached != nil {
				parentID = strings.TrimSpace(cached.RemoteFileID)
			}
		}
		if parentID == "" {
			if pItem, gerr := s.deps.Cloud139.GetItemStrict(listCtx, parentDir); gerr == nil && pItem != nil {
				parentID = strings.TrimSpace(pItem.FileID)
			}
		}
		items, err := s.deps.Cloud139.ListDir(listCtx, parentID, parentDir)
		if err != nil {
			return 0
		}
		for _, it := range items {
			name := strings.TrimSpace(it.Name)
			if name == "" && it.Path != "" {
				name = path.Base(cleanCloudDisplayPath(it.Path))
			}
			fullPath := cleanCloudDisplayPath(it.Path)
			if fullPath == "/" && name != "" {
				fullPath = cleanCloudDisplayPath(path.Join(parentDir, name))
			}
			entries = append(entries, cloudSibling{
				fileID: strings.TrimSpace(it.FileID),
				name:   name,
				path:   fullPath,
				isDir:  it.IsDir,
			})
		}
	case "guangya":
		if s.deps.CloudGuangya == nil {
			return 0
		}
		parentID := ""
		if s.deps.DB != nil {
			if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(listCtx, "guangya", parentDir); cerr == nil && cached != nil {
				parentID = strings.TrimSpace(cached.RemoteFileID)
			}
		}
		if parentID == "" {
			if pItem, gerr := s.deps.CloudGuangya.GetItemStrict(listCtx, parentDir); gerr == nil && pItem != nil {
				parentID = strings.TrimSpace(pItem.FileID)
			}
		}
		items, err := s.deps.CloudGuangya.ListDir(listCtx, parentID, parentDir)
		if err != nil {
			return 0
		}
		for _, it := range items {
			name := strings.TrimSpace(it.Name)
			if name == "" && it.Path != "" {
				name = path.Base(cleanCloudDisplayPath(it.Path))
			}
			fullPath := cleanCloudDisplayPath(it.Path)
			if fullPath == "/" && name != "" {
				fullPath = cleanCloudDisplayPath(path.Join(parentDir, name))
			}
			entries = append(entries, cloudSibling{
				fileID: strings.TrimSpace(it.FileID),
				name:   name,
				path:   fullPath,
				isDir:  it.IsDir,
			})
		}
	case "gdrive":
		if s.deps.CloudGDrive == nil {
			return 0
		}
		parentID := ""
		if parentDir == "/" {
			parentID = s.deps.CloudGDrive.SnapshotCredential().EffectiveRootID()
		} else {
			if s.deps.DB != nil {
				if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(listCtx, "gdrive", parentDir); cerr == nil && cached != nil {
					parentID = strings.TrimSpace(cached.RemoteFileID)
				}
			}
			if parentID == "" {
				if pItem, gerr := s.deps.CloudGDrive.GetItemStrict(listCtx, parentDir); gerr == nil && pItem != nil {
					parentID = strings.TrimSpace(pItem.FileID)
				}
			}
		}
		items, err := s.deps.CloudGDrive.ListDir(listCtx, parentID, parentDir)
		if err != nil {
			return 0
		}
		for _, it := range items {
			name := strings.TrimSpace(it.Name)
			if name == "" && it.Path != "" {
				name = path.Base(cleanCloudDisplayPath(it.Path))
			}
			fullPath := cleanCloudDisplayPath(it.Path)
			if fullPath == "/" && name != "" {
				fullPath = cleanCloudDisplayPath(path.Join(parentDir, name))
			}
			entries = append(entries, cloudSibling{
				fileID: strings.TrimSpace(it.FileID),
				name:   name,
				path:   fullPath,
				isDir:  it.IsDir,
			})
		}
	}
	if len(entries) == 0 {
		return 0
	}

	// 收集同目录其他存活视频主文件的 stem，防止当前 stem 是更长视频名的前缀时误删对方伴生
	var otherPrimaryStems []string
	seenOther := make(map[string]struct{}, 4)
	for _, ent := range entries {
		if ent.isDir || ent.name == "" || strings.HasPrefix(ent.name, ".") {
			continue
		}
		if (primaryFileID != "" && ent.fileID == primaryFileID) || strings.EqualFold(ent.name, base) {
			continue
		}
		eExt := path.Ext(ent.name)
		if chain.IsSupportedLocalVideoExt(eExt) || strings.EqualFold(eExt, ".strm") {
			st := strings.TrimSuffix(ent.name, eExt)
			lowSt := strings.ToLower(st)
			if st != "" && !strings.EqualFold(st, primaryStem) {
				if _, dup := seenOther[lowSt]; !dup {
					seenOther[lowSt] = struct{}{}
					otherPrimaryStems = append(otherPrimaryStems, st)
				}
			}
		}
	}

	var matched []cloudSibling
	for _, ent := range entries {
		if ent.isDir || ent.fileID == "" || ent.name == "" || strings.HasPrefix(ent.name, ".") {
			continue
		}
		if (primaryFileID != "" && ent.fileID == primaryFileID) || strings.EqualFold(ent.name, base) {
			continue
		}
		eExt := path.Ext(ent.name)
		if chain.IsSupportedLocalVideoExt(eExt) || strings.EqualFold(eExt, ".strm") {
			continue
		}
		if !chain.IsSupportedLocalCompanionExt(eExt) {
			continue
		}
		if len(ent.name) <= len(primaryStem) || !strings.EqualFold(ent.name[:len(primaryStem)], primaryStem) {
			continue
		}
		// 严格点分隔（如 Show.S01E01.zh.ass / Show.S01E01.srt），绝不误删相邻集或其他前缀文件
		if ent.name[len(primaryStem)] != '.' {
			continue
		}
		belongsToOther := false
		for _, otherStem := range otherPrimaryStems {
			if len(otherStem) > len(primaryStem) && len(ent.name) > len(otherStem) &&
				strings.EqualFold(ent.name[:len(otherStem)], otherStem) &&
				(ent.name[len(otherStem)] == '.' || ent.name[len(otherStem)] == '-') {
				belongsToOther = true
				break
			}
		}
		if belongsToOther {
			continue
		}
		matched = append(matched, ent)
	}
	if len(matched) == 0 {
		return 0
	}

	ids := make([]string, 0, len(matched))
	for _, m := range matched {
		ids = append(ids, m.fileID)
	}
	var (
		doneIDs []string
		delErr  error
	)
	switch storage {
	case "u115":
		if len(ids) == 1 {
			delErr = s.deps.Cloud115.Delete(ctx, cloud115.FileItem{FileID: matched[0].fileID, Path: matched[0].path})
			if delErr == nil {
				doneIDs = []string{matched[0].fileID}
			}
		} else {
			doneIDs, delErr = s.deps.Cloud115.DeleteIDsWithResult(ctx, ids)
		}
	case "u139":
		doneIDs, delErr = s.deps.Cloud139.TrashWithResult(ctx, ids, false)
	case "guangya":
		delErr = s.deps.CloudGuangya.Delete(ctx, ids)
		if delErr == nil {
			doneIDs = append([]string{}, ids...)
		}
	case "gdrive":
		delErr = s.deps.CloudGDrive.Trash(ctx, ids)
		if delErr == nil {
			doneIDs = append([]string{}, ids...)
		}
	}
	doneSet := make(map[string]struct{}, len(doneIDs))
	for _, id := range doneIDs {
		doneSet[id] = struct{}{}
	}
	deletedCount := 0
	for _, m := range matched {
		if _, ok := doneSet[m.fileID]; ok || delErr == nil {
			s.invalidateCloudCacheForNode(ctx, storage, m.fileID, m.path, "")
			deletedCount++
		}
	}
	if delErr != nil {
		if transferLog := s.transferLogger(); transferLog != nil {
			transferLog.WarnContext(ctx, "清理云端同主干伴生字幕失败",
				"storage", storage, "cloud_path", cleanCloud, "count", len(ids), "deleted", deletedCount, "error", delErr.Error())
		}
	}
	return deletedCount
}

func (s *Server) collectAllowedSourceRoots(extraRoots ...string) []string {
	_, byKey := s.listConfiguredTransferRoots()
	var roots []string
	seen := make(map[string]struct{}, 8)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || hasDotDotSegment(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		if s.isBlockedSensitivePath(clean) {
			return
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		roots = append(roots, clean)
	}
	for _, k := range []string{"download_path", "path"} {
		for _, r := range byKey[k] {
			add(r)
		}
	}
	for _, r := range extraRoots {
		add(r)
	}
	return roots
}

// cleanupHarmlessSourceDirParentsWithGuard 在源下载侧执行带跨下载器活跃种子守卫的安全清理与空目录回收；
// retryForAsyncRemove=true 时对下载器异步删文件窗口做最多 2 次、每次 150ms 的极短有界重试。
func (s *Server) cleanupHarmlessSourceDirParentsWithGuard(
	ctx context.Context,
	dirs []string,
	extraRoots []string,
	retryForAsyncRemove bool,
) {
	sourceRoots := s.collectAllowedSourceRoots(extraRoots...)
	if len(sourceRoots) == 0 || len(dirs) == 0 {
		return
	}
	allConfigRoots, _ := s.listConfiguredTransferRoots()
	cleanDirs := make([]string, 0, len(dirs))
	seenDir := make(map[string]struct{}, len(dirs))
	for _, raw := range dirs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || hasDotDotSegment(trimmed) {
			continue
		}
		c := filepath.Clean(trimmed)
		if !filepath.IsAbs(c) || c == "/" || c == "." {
			continue
		}
		if _, dup := seenDir[c]; dup {
			continue
		}
		seenDir[c] = struct{}{}
		cleanDirs = append(cleanDirs, c)
	}
	if len(cleanDirs) == 0 {
		return
	}
	sort.Slice(cleanDirs, func(i, j int) bool {
		return len(cleanDirs[i]) > len(cleanDirs[j])
	})

	runPass := func() {
		dlGuard, dlScanFailed := chain.NewActiveTorrentDirGuardWithStatus(ctx, s.deps.Downloader)
		rootProtectGuard := func(dir string) bool {
			return s.isBlockedSensitivePath(dir) || pathMatchesAnyConfiguredRoot(dir, allConfigRoots)
		}
		combinedGuard := func(dir string) bool {
			if rootProtectGuard(dir) {
				return true
			}
			if dlGuard != nil && dlGuard(dir) {
				return true
			}
			return false
		}
		for _, d := range cleanDirs {
			chain.CleanupHarmlessSourceDirParents(d, sourceRoots, combinedGuard)
		}
		// 若下载器离线导致查询失败（非确认活跃占用），在严守不删任何非空文件的前提下，降级回收 0 文件纯空目录
		if dlScanFailed != nil && dlScanFailed() {
			for _, d := range cleanDirs {
				chain.CleanupStrictlyEmptyDirParents(d, sourceRoots, rootProtectGuard)
			}
		}
	}

	runPass()
	if !retryForAsyncRemove {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		hasRemainingTarget := false
		for _, d := range cleanDirs {
			if _, vErr := domain.ValidatePathStrictlyUnderRoots(d, sourceRoots...); vErr != nil {
				continue
			}
			if st, serr := os.Lstat(d); serr == nil && st.IsDir() {
				hasRemainingTarget = true
				break
			}
		}
		if !hasRemainingTarget {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
		runPass()
	}
}

// deleteLinkedDownloaderTorrentsForSrc 在「删除整理记录 + 同时删除源文件」时联动清理下载器中已无残余正片视频的对应种子（支持主种与同路径辅种），
// 兼容 BEP-52 Hybrid/v2、排除不建子目录布局误匹配，并对下载目录本地不可访问执行 Fail-Closed 保护。
// 返回：已删除种子数、硬失败错误列表（应阻断删 DB）、安全跳过告警列表（不阻断删 DB 但透出原因）。
func (s *Server) deleteLinkedDownloaderTorrentsForSrc(
	ctx context.Context,
	transferID int64,
	srcPath string,
	downloadHash string,
) (int, []string, []string) {
	if s.deps.Downloader == nil {
		return 0, nil, nil
	}
	names := s.deps.Downloader.ListNames()
	if len(names) == 0 {
		return 0, nil, nil
	}
	cleanSrc := ""
	if trimmed := strings.TrimSpace(srcPath); trimmed != "" {
		cleanSrc = filepath.Clean(trimmed)
	}
	wantHash := downloader.NormalizeHash(downloadHash)
	if cleanSrc == "" && wantHash == "" {
		return 0, nil, nil
	}

	transferLog := s.transferLogger()
	totalRemoved := 0
	var errMsgs []string
	var skipWarns []string
	_, rootsByKey := s.listConfiguredTransferRoots()
	baseDownloadBoundaries := make([]string, 0, len(rootsByKey["download_path"])+len(rootsByKey["path"]))
	baseDownloadBoundaries = append(baseDownloadBoundaries, rootsByKey["download_path"]...)
	baseDownloadBoundaries = append(baseDownloadBoundaries, rootsByKey["path"]...)

	for _, dlName := range names {
		drv, err := s.deps.Downloader.Get(dlName)
		if err != nil || drv == nil {
			continue
		}
		torrents, lerr := s.deps.Downloader.ListTorrents(ctx, dlName, downloader.ListFilter{})
		if lerr != nil || len(torrents) == 0 {
			continue
		}
		trustedBoundaries := append([]string(nil), baseDownloadBoundaries...)
		if dlCfg, ok := s.deps.Downloader.GetConfig(dlName); ok && strings.TrimSpace(dlCfg.DownloadRoot) != "" {
			trustedBoundaries = append(trustedBoundaries, filepath.Clean(strings.TrimSpace(dlCfg.DownloadRoot)))
		}

		// 若本实例命中 wantHash 主种（兼容 BEP-52 Hybrid/v2），记录其专属落盘锚点以识别同路径辅种
		var anchorPaths []string
		if wantHash != "" {
			for _, tor := range torrents {
				if _, ok := downloader.MatchTorrentByHash(tor, wantHash); ok {
					anchorPaths = collectTorrentAnchorPaths(tor)
					break
				}
			}
		}

		var hashesToRemove []string
		var torrentDirsToCleanup []string
		var torrentSaveRoots []string
		seenHash := make(map[string]bool)
		for _, tor := range torrents {
			targetHash := strings.ToLower(strings.TrimSpace(tor.Hash))
			hashMatch := false
			if wantHash != "" {
				if matchedHash, ok := downloader.MatchTorrentByHash(tor, wantHash); ok {
					hashMatch = true
					if matchedHash != "" {
						targetHash = matchedHash
					}
				}
			}
			if targetHash == "" || seenHash[targetHash] {
				continue
			}

			var cachedFiles []downloader.TorrentFile
			filesLoaded := false
			var filesErr error
			loadFiles := func() ([]downloader.TorrentFile, error) {
				if !filesLoaded {
					filesLoaded = true
					cachedFiles, filesErr = drv.GetTorrentFiles(ctx, targetHash)
				}
				return cachedFiles, filesErr
			}

			pathMatch, exactSingle := torrentOwnsSrcPath(tor, cleanSrc)
			if !pathMatch && cleanSrc != "" && torrentUsesFlatSaveLayout(tor, cleanSrc) {
				// 不建子目录布局（content_path == save_path）：必须通过 GetTorrentFiles 精确校验文件路径命中 cleanSrc
				if files, ferr := loadFiles(); ferr == nil && len(files) > 0 {
					if exactMatch, isSingle := torrentFilesOwnSrcPath(tor, files, cleanSrc); exactMatch {
						pathMatch = true
						exactSingle = isSingle
					}
				}
			}
			anchorMatch := !hashMatch && !pathMatch && len(anchorPaths) > 0 && torrentSharesAnchorPath(tor, anchorPaths)
			if !hashMatch && !pathMatch && !anchorMatch {
				continue
			}
			hasOther, skipReason := torrentHasOtherRemainingFilesWithLoader(ctx, dlName, tor, cleanSrc, exactSingle, trustedBoundaries, loadFiles)
			if hasOther {
				if strings.TrimSpace(skipReason) != "" {
					skipWarns = append(skipWarns, skipReason)
				}
				if transferLog != nil {
					transferLog.InfoContext(ctx, skipReason,
						"transfer_id", transferID, "downloader", dlName, "hash", targetHash, "name", tor.Name)
				}
				continue
			}
			seenHash[targetHash] = true
			hashesToRemove = append(hashesToRemove, targetHash)
			// 仅记录明确的种子专属目录（已排除 save_path 本身）及其对应保存根目录边界
			saveRoots, _ := collectTorrentSaveRootSet(tor)
			for _, sr := range saveRoots {
				torrentSaveRoots = append(torrentSaveRoots, sr)
				if mapped := strings.TrimSpace(s.deps.Downloader.MapToLocal(dlName, sr)); mapped != "" {
					torrentSaveRoots = append(torrentSaveRoots, mapped)
				}
			}
			if !exactSingle {
				for _, root := range collectTorrentAnchorPaths(tor) {
					if cleanSrc == "" || strings.HasPrefix(filepath.ToSlash(cleanSrc), strings.TrimRight(root, "/")+"/") || filepath.ToSlash(cleanSrc) == strings.TrimRight(root, "/") {
						torrentDirsToCleanup = append(torrentDirsToCleanup, filepath.FromSlash(root))
					}
				}
			}
		}

		if len(hashesToRemove) == 0 {
			continue
		}
		if _, rerr := drv.RemoveTorrents(ctx, hashesToRemove, true); rerr != nil {
			errMsgs = append(errMsgs, fmt.Sprintf("联动删除下载器[%s]种子失败: %v", dlName, rerr))
			continue
		}
		totalRemoved += len(hashesToRemove)
		if len(torrentDirsToCleanup) > 0 {
			extraRoots := append(append([]string(nil), trustedBoundaries...), torrentSaveRoots...)
			s.cleanupHarmlessSourceDirParentsWithGuard(ctx, torrentDirsToCleanup, extraRoots, true)
		}
		if transferLog != nil {
			transferLog.InfoContext(ctx, fmt.Sprintf("已联动删除下载器[%s]中 %d 个关联种子", dlName, len(hashesToRemove)),
				"transfer_id", transferID, "downloader", dlName, "hashes", strings.Join(hashesToRemove, ","))
		}
	}
	return totalRemoved, errMsgs, skipWarns
}

func collectTorrentSaveRootSet(tor downloader.TorrentItem) (list []string, slashSet map[string]struct{}) {
	slashSet = make(map[string]struct{}, 2)
	for _, sp := range []string{tor.MappedSavePath, tor.SavePath} {
		sp = strings.TrimSpace(sp)
		if sp == "" {
			continue
		}
		c := filepath.Clean(sp)
		if c == "" || c == "." || c == "/" {
			continue
		}
		sl := strings.TrimRight(filepath.ToSlash(c), "/")
		if _, exists := slashSet[sl]; exists {
			continue
		}
		slashSet[sl] = struct{}{}
		list = append(list, c)
	}
	return list, slashSet
}

func collectTorrentAnchorPaths(tor downloader.TorrentItem) []string {
	_, saveSlashSet := collectTorrentSaveRootSet(tor)
	raw := make([]string, 0, 4)
	if cp := strings.TrimSpace(tor.MappedContentPath); cp != "" {
		raw = append(raw, cp)
	}
	if cp := strings.TrimSpace(tor.ContentPath); cp != "" {
		raw = append(raw, cp)
	}
	// 仅在缺失 content_path 时用 save_path + name 兜底；若 content_path == save_path（不建子目录布局），绝不把 save_path 当专属目录前缀
	if len(raw) == 0 && strings.TrimSpace(tor.Name) != "" {
		if sp := strings.TrimSpace(tor.MappedSavePath); sp != "" {
			raw = append(raw, filepath.Join(sp, tor.Name))
		}
		if sp := strings.TrimSpace(tor.SavePath); sp != "" {
			raw = append(raw, filepath.Join(sp, tor.Name))
		}
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		c := strings.TrimRight(filepath.ToSlash(filepath.Clean(p)), "/")
		if c == "" || c == "/" || c == "." || seen[c] {
			continue
		}
		// 严格排除等于 save_path 的扁平根目录，防止 Don't create subfolder 布局误匹配同目录下其他无关种子
		if _, isSaveRoot := saveSlashSet[c]; isSaveRoot {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

func torrentUsesFlatSaveLayout(tor downloader.TorrentItem, cleanSrc string) bool {
	if cleanSrc == "" {
		return false
	}
	_, saveSlashSet := collectTorrentSaveRootSet(tor)
	if len(saveSlashSet) == 0 {
		return false
	}
	srcSlash := strings.TrimRight(filepath.ToSlash(filepath.Clean(cleanSrc)), "/")
	underSave := false
	for sp := range saveSlashSet {
		if strings.HasPrefix(srcSlash, sp+"/") {
			underSave = true
			break
		}
	}
	if !underSave {
		return false
	}
	for _, cp := range []string{tor.MappedContentPath, tor.ContentPath} {
		if trimmed := strings.TrimSpace(cp); trimmed != "" {
			c := strings.TrimRight(filepath.ToSlash(filepath.Clean(trimmed)), "/")
			if _, isSave := saveSlashSet[c]; isSave {
				return true
			}
		}
	}
	return false
}

func torrentFilesOwnSrcPath(tor downloader.TorrentItem, files []downloader.TorrentFile, cleanSrc string) (matched bool, exactSingle bool) {
	if cleanSrc == "" || len(files) == 0 {
		return false, false
	}
	saveRoots, _ := collectTorrentSaveRootSet(tor)
	srcSlash := filepath.ToSlash(filepath.Clean(cleanSrc))
	for _, f := range files {
		fname := strings.TrimSpace(f.Name)
		if fname == "" {
			continue
		}
		for _, root := range saveRoots {
			cand := filepath.ToSlash(filepath.Clean(filepath.Join(root, fname)))
			if cand == srcSlash {
				return true, len(files) == 1
			}
		}
	}
	return false, false
}

func torrentSharesAnchorPath(tor downloader.TorrentItem, anchors []string) bool {
	if len(anchors) == 0 {
		return false
	}
	torAnchors := collectTorrentAnchorPaths(tor)
	for _, a := range torAnchors {
		for _, want := range anchors {
			if a == want {
				return true
			}
		}
	}
	return false
}

func torrentOwnsSrcPath(tor downloader.TorrentItem, cleanSrc string) (matched bool, exactSingleFile bool) {
	if cleanSrc == "" {
		return false, false
	}
	srcSlash := strings.TrimRight(filepath.ToSlash(filepath.Clean(cleanSrc)), "/")
	for _, root := range collectTorrentAnchorPaths(tor) {
		if root == srcSlash {
			return true, true
		}
		if strings.HasPrefix(srcSlash, strings.TrimRight(root, "/")+"/") {
			return true, false
		}
	}
	return false, false
}

func torrentHasOtherRemainingFiles(
	ctx context.Context,
	drv downloader.Downloader,
	tor downloader.TorrentItem,
	cleanSrc string,
	exactSingleFile bool,
) bool {
	hasOther, _ := torrentHasOtherRemainingFilesWithLoader(ctx, tor.Downloader, tor, cleanSrc, exactSingleFile, nil, func() ([]downloader.TorrentFile, error) {
		return drv.GetTorrentFiles(ctx, tor.Hash)
	})
	return hasOther
}

func torrentHasOtherRemainingFilesWithLoader(
	ctx context.Context,
	dlName string,
	tor downloader.TorrentItem,
	cleanSrc string,
	exactSingleFile bool,
	trustedBoundaries []string,
	loadFiles func() ([]downloader.TorrentFile, error),
) (bool, string) {
	_ = ctx
	srcSlash := ""
	if cleanSrc != "" {
		srcSlash = filepath.ToSlash(filepath.Clean(cleanSrc))
	}
	saveRoots, _ := collectTorrentSaveRootSet(tor)
	accessibleRoots := make([]string, 0, len(saveRoots))
	for _, root := range saveRoots {
		if st, err := os.Stat(root); err == nil && st.IsDir() {
			accessibleRoots = append(accessibleRoots, root)
		}
	}
	dlLabel := strings.TrimSpace(dlName)
	if dlLabel == "" {
		dlLabel = "下载器"
	}
	torLabel := strings.TrimSpace(tor.Name)
	if torLabel == "" {
		torLabel = strings.TrimSpace(tor.Hash)
	}
	// Fail-Closed：若种子保存目录在本地均不可访问（如路径映射缺失），严禁按 ENOENT 误判可删，防止误删整季包；
	// 但若 save_path 严格位于真实挂载的受信任下载根之下且已被清空（如子目录型 save_path / BDMV 整盘移动后已被回收），则安全放行。
	if len(accessibleRoots) == 0 {
		if chain.IsSaveRootCleanedUnderTrustedBoundary(saveRoots, trustedBoundaries) {
			return false, ""
		}
		return true, fmt.Sprintf("下载器[%s]种子「%s」保存目录在本地不可访问，为防误删已保留做种任务", dlLabel, torLabel)
	}

	files, err := loadFiles()
	if err == nil && len(files) > 0 {
		if len(files) == 1 {
			onlyName := strings.TrimSpace(files[0].Name)
			if onlyName == "" || chain.IsIgnorableTorrentRemnantFile(onlyName) {
				return false, ""
			}
			for _, root := range accessibleRoots {
				cand := filepath.Clean(filepath.Join(root, onlyName))
				if srcSlash != "" && filepath.ToSlash(cand) == srcSlash {
					return false, ""
				}
				if _, serr := os.Lstat(cand); serr == nil {
					return true, fmt.Sprintf("下载器[%s]种子「%s」对应视频文件仍在磁盘上，已保留做种任务", dlLabel, torLabel)
				}
			}
			return false, ""
		}
		// 多文件种子：仅当磁盘上除 cleanSrc 外仍残留其他正片视频/原盘文件时才阻断删种；无害杂项（.nfo/.txt/.jpg/Sample 等）允许随删种一并清理
		for _, f := range files {
			fname := strings.TrimSpace(f.Name)
			if fname == "" || chain.IsIgnorableTorrentRemnantFile(fname) {
				continue
			}
			for _, root := range accessibleRoots {
				cand := filepath.Clean(filepath.Join(root, fname))
				if srcSlash != "" && filepath.ToSlash(cand) == srcSlash {
					continue
				}
				if _, serr := os.Lstat(cand); serr == nil {
					return true, fmt.Sprintf("下载器[%s]种子「%s」仍含其他未删除正片文件（%s），已保留做种任务", dlLabel, torLabel, filepath.Base(fname))
				}
			}
		}
		return false, ""
	}

	// GetTorrentFiles 不可用时的保守兜底（同样要求 saveRoots 本地可访问）
	if exactSingleFile {
		if cleanSrc != "" {
			if _, serr := os.Lstat(cleanSrc); serr == nil {
				return true, fmt.Sprintf("下载器[%s]种子「%s」源文件仍在磁盘上，已保留做种任务", dlLabel, torLabel)
			}
		}
		return false, ""
	}
	for _, root := range collectTorrentAnchorPaths(tor) {
		localRoot := filepath.FromSlash(root)
		info, serr := os.Lstat(localRoot)
		if serr != nil {
			if os.IsNotExist(serr) {
				return false, ""
			}
			continue
		}
		if !info.IsDir() {
			if filepath.ToSlash(filepath.Clean(localRoot)) == srcSlash {
				return false, ""
			}
			if chain.IsIgnorableTorrentRemnantFile(localRoot) {
				return false, ""
			}
			return true, fmt.Sprintf("下载器[%s]种子「%s」仍含其他未删除视频文件，已保留做种任务", dlLabel, torLabel)
		}
		remVideos := chain.CollectLocalVideoFilesForMedia(localRoot, domain.MediaTypeUnknown)
		for _, rv := range remVideos {
			if srcSlash != "" && filepath.ToSlash(filepath.Clean(rv)) == srcSlash {
				continue
			}
			return true, fmt.Sprintf("下载器[%s]种子「%s」仍含其他未删除正片文件（%s），已保留做种任务", dlLabel, torLabel, filepath.Base(rv))
		}
		return false, ""
	}
	return true, fmt.Sprintf("下载器[%s]种子「%s」无法确认磁盘文件状态，已保守保留做种任务", dlLabel, torLabel)
}

func (s *Server) cleanupEmptyTorrentDir(dirPath string, extraRoots ...string) {
	s.cleanupHarmlessSourceDirParentsWithGuard(context.Background(), []string{dirPath}, extraRoots, false)
}

func extractFileIDFromJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) != nil {
		return ""
	}
	for _, k := range []string{"fileid", "file_id", "remote_file_id"} {
		if v := strings.TrimSpace(flexAnyToStr(m[k])); v != "" {
			return v
		}
	}
	return ""
}

func extractPickCodeFromJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) != nil {
		return ""
	}
	for _, k := range []string{"pickcode", "pick_code"} {
		if v := strings.TrimSpace(flexAnyToStr(m[k])); v != "" {
			return v
		}
	}
	return ""
}

type historyTransferDeleteRequest struct {
	ID            int64 `json:"id,omitempty"`
	LogID         int64 `json:"logid,omitempty"`
	DeleteSrc     any   `json:"deletesrc,omitempty"`
	DeleteSrcAlt  any   `json:"delete_src,omitempty"`
	DeleteDest    any   `json:"deletedest,omitempty"`
	DeleteDestAlt any   `json:"delete_dest,omitempty"`
}

func isHistoryCloudNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, cloud115.ErrNotFound) || errors.Is(err, cloud139.ErrNotFound) || errors.Is(err, cloudguangya.ErrNotFound) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "code=430004") ||
		strings.Contains(low, "code=50003") ||
		strings.Contains(low, "code=990009") ||
		strings.Contains(low, "不存在") ||
		strings.Contains(low, "not found")
}

func normalizeHistoryCloudPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return path.Clean("/" + strings.TrimLeft(strings.ReplaceAll(trimmed, `\`, "/"), "/"))
}

// checkHistoryCloudDeleteProtected 对历史联动删除的云端目标/源路径与 file_id 执行统一受保护根目录校验（Fail-Closed）。
func (s *Server) checkHistoryCloudDeleteProtected(
	ctx context.Context,
	storageSlug, rawCloudPath, knownFID, actualFID, actualPath string,
) (reason string, auditReason string, blocked bool) {
	if hasCloudPathParentTraversal(rawCloudPath) || hasCloudPathParentTraversal(actualPath) {
		return "云盘路径包含非法路径穿越片段（..），已保护跳过云端删除", "invalid_cloud_path", true
	}
	normRaw := normalizeHistoryCloudPath(rawCloudPath)
	normActual := normalizeHistoryCloudPath(actualPath)
	if normRaw == "/" || normActual == "/" {
		return "禁止删除云盘根目录，已保护跳过云端删除", "protected_cloud_root", true
	}
	trimmedKnown := strings.TrimSpace(knownFID)
	trimmedActual := strings.TrimSpace(actualFID)
	if (trimmedKnown != "" && s.isCloudRootID(storageSlug, trimmedKnown)) ||
		(trimmedActual != "" && s.isCloudRootID(storageSlug, trimmedActual)) {
		return "禁止删除云盘根目录，已保护跳过云端删除", "protected_cloud_root", true
	}

	protectedRoots := s.collectProtectedStorageRoots(ctx, storageSlug)
	if normRaw != "" {
		if blockedRoot, hit := matchProtectedCloudRoot(normRaw, protectedRoots); hit {
			return fmt.Sprintf("禁止删除受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s），已保护跳过云端删除", blockedRoot), "protected_configured_root", true
		}
	}
	if normActual != "" && normActual != normRaw {
		if blockedRoot, hit := matchProtectedCloudRoot(normActual, protectedRoots); hit {
			return fmt.Sprintf("禁止删除受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s），已保护跳过云端删除", blockedRoot), "protected_configured_root", true
		}
	}
	if len(protectedRoots) > 0 && (trimmedKnown != "" || trimmedActual != "") {
		protectedIDs, unresolvedProtected := s.collectProtectedCloudRootIDs(ctx, storageSlug, protectedRoots)
		for _, checkID := range []string{trimmedActual, trimmedKnown} {
			if checkID == "" {
				continue
			}
			if blockedPath, hit := protectedIDs[checkID]; hit {
				return fmt.Sprintf("禁止删除受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s），已保护跳过云端删除", blockedPath), "protected_configured_root", true
			}
		}
		if len(unresolvedProtected) > 0 && normActual == "" {
			return fmt.Sprintf("无法核验受保护云盘目录（%s）且缺少服务端权威路径，已保护跳过云端删除", unresolvedProtected[0]), "protected_root_unresolved_fail_closed", true
		}
	}
	return "", "", false
}

// checkHistoryCloudSharedFileIDProtected 检查待删除云端 file_id 是否仍被目标正片或其他有效 STRM 记录共享引用。
func (s *Server) checkHistoryCloudSharedFileIDProtected(
	ctx context.Context,
	storageSlug, fid, targetCloudPath, ignoreStrmPath string,
	selfDestStorage, selfDestCloudPath, selfDestFID string,
	protectSelfDest bool,
) (reason string, activeStrmPath string, activeCloudPath string, blocked bool) {
	trimmedFID := strings.TrimSpace(fid)
	if trimmedFID == "" {
		return "", "", "", false
	}
	normTarget := normalizeHistoryCloudPath(targetCloudPath)

	if protectSelfDest && selfDestStorage == storageSlug {
		normDest := normalizeHistoryCloudPath(selfDestCloudPath)
		if strings.TrimSpace(selfDestFID) == trimmedFID && normDest != "" && (normTarget == "" || normDest != normTarget) {
			return "云端源文件 ID 与目标库正片共享同一远程文件，已保护跳过云端删除", "", selfDestCloudPath, true
		}
	}

	if s.deps.DB == nil {
		return "", "", "", false
	}
	sharedRecs, serr := s.deps.DB.ListStrmsByRemoteFileID(ctx, storageSlug, trimmedFID)
	if serr != nil || len(sharedRecs) == 0 {
		return "", "", "", false
	}
	for _, other := range sharedRecs {
		if strings.TrimSpace(other.ShareCode) != "" {
			continue
		}
		otherStrm := filepath.Clean(strings.TrimSpace(other.StrmPath))
		if otherStrm == "" || otherStrm == "." || (ignoreStrmPath != "" && otherStrm == ignoreStrmPath) {
			continue
		}
		otherCloud := normalizeHistoryCloudPath(other.CloudPath)
		_, stErr := os.Stat(otherStrm)
		if (normTarget != "" && otherCloud != "" && otherCloud != normTarget) || stErr == nil {
			return "云端文件仍被其他有效 STRM 路径引用，已保护跳过云端删除", otherStrm, other.CloudPath, true
		}
	}
	return "", "", "", false
}

type transferHistoryDeleteOutcome struct {
	ID              int64
	RecordDeleted   bool
	SrcDeleted      bool
	DestDeleted     bool
	StrmDeleted     bool
	TorrentsDeleted int
	EventEmitted    bool
	Warnings        []string
	FileErrs        []string
}

type transferHistoryDeleteOptions struct {
	DeleteSrc                bool
	DeleteDest               bool
	DeleteSTRM               bool
	AllowLinkedTorrentDelete bool // Web 端为 true（保留既有联动删种）；插件桥强制 false（严禁隐式删种）
	DeleteSTRMExplicit       bool // true 表示由 DeleteSTRM 显式独立控制关联 STRM 删除（插件桥）；false 表示 Web 端既有 deleteDest 联动语义
}

// deleteAssociatedStrmTarget 在受控根目录与 PathGuard/符号链接守卫下安全删除单条权威关联 .strm 文件并同步清理 strm_record。
// 当 strictRootGuard=true（插件桥显式 delete_strm=true）时，强制要求目标为 .strm 文件、非符号链接且严格位于宿主已配置受控根目录内。
func (s *Server) deleteAssociatedStrmTarget(ctx context.Context, id int64, rawStrmPath string, strictRootGuard bool) (bool, string) {
	trimmed := strings.TrimSpace(rawStrmPath)
	if trimmed == "" {
		return false, ""
	}
	transferLog := s.transferLogger()
	if hasDotDotSegment(trimmed) {
		return false, fmt.Sprintf("拒绝删除含路径穿越的 STRM 路径: %s", filepath.Base(trimmed))
	}
	cleanStrm := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleanStrm) || cleanStrm == "/" || cleanStrm == "." {
		return false, "拒绝删除非法 STRM 路径"
	}
	baseName := filepath.Base(cleanStrm)

	if strictRootGuard {
		if !strings.HasSuffix(strings.ToLower(cleanStrm), ".strm") {
			return false, fmt.Sprintf("拒绝删除非 .strm 文件: %s", baseName)
		}
		if s.isBlockedSensitivePath(cleanStrm) {
			return false, fmt.Sprintf("拒绝删除系统敏感路径下的 STRM 文件: %s", baseName)
		}
		allowedRoots := s.collectAllowedLibraryAndStrmRoots(ctx, true)
		if len(allowedRoots) == 0 {
			return false, fmt.Sprintf("未配置受控 STRM 根目录，已拒绝删除关联 STRM: %s", baseName)
		}
		validPath, rerr := domain.ValidatePathStrictlyUnderRoots(cleanStrm, allowedRoots...)
		if rerr != nil {
			return false, fmt.Sprintf("关联 STRM 路径越界或发生符号链接逃逸，已拒绝删除: %s", baseName)
		}
		cleanStrm = validPath
		if resolvedParent, perr := filepath.EvalSymlinks(filepath.Dir(cleanStrm)); perr == nil {
			if s.isBlockedSensitivePath(filepath.Join(resolvedParent, filepath.Base(cleanStrm))) {
				return false, fmt.Sprintf("关联 STRM 父目录指向系统敏感路径，已拒绝删除: %s", baseName)
			}
		}
		if fi, lerr := os.Lstat(cleanStrm); lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return false, fmt.Sprintf("拒绝删除符号链接 STRM 文件: %s", baseName)
			}
			if fi.IsDir() {
				return false, fmt.Sprintf("关联 STRM 路径为目录，已拒绝删除: %s", baseName)
			}
		} else if !os.IsNotExist(lerr) {
			return false, fmt.Sprintf("检查关联 STRM 文件状态失败(%s): %v", baseName, lerr)
		}
	}

	strmCleanupOK := false
	strmDeleted := false
	if s.deps.StrmWriter != nil {
		if serr := s.deps.StrmWriter.SafeDeleteStrm(ctx, cleanStrm); serr != nil {
			return false, fmt.Sprintf("清理本地 STRM 失败(%s): %s", baseName, serr.Error())
		}
		if s.deps.DB != nil {
			if derr := s.deps.DB.DeleteStrmByPath(ctx, cleanStrm); derr != nil {
				return false, fmt.Sprintf("清理关联 STRM 数据库记录失败(%s): %s", baseName, derr.Error())
			}
		}
		strmDeleted = true
		strmCleanupOK = true
		if transferLog != nil {
			transferLog.InfoContext(ctx, fmt.Sprintf("已清理本地 STRM 文件：%s", baseName), "transfer_id", id, "storage", "local")
		}
	} else {
		if s.deps.WebhookProc != nil && s.deps.WebhookProc.SelfDeleteSuppressor != nil {
			s.deps.WebhookProc.SelfDeleteSuppressor.Record(cleanStrm)
		}
		ok, warn := s.safeDeleteLocalTransferPath(cleanStrm)
		if warn != "" {
			return false, warn
		}
		if s.deps.DB != nil {
			if derr := s.deps.DB.DeleteStrmByPath(ctx, cleanStrm); derr != nil {
				return false, fmt.Sprintf("清理关联 STRM 数据库记录失败(%s): %s", baseName, derr.Error())
			}
		}
		strmCleanupOK = true
		if ok {
			strmDeleted = true
			if transferLog != nil {
				transferLog.InfoContext(ctx, fmt.Sprintf("已删除本地 STRM 文件：%s", baseName), "transfer_id", id, "storage", "local")
			}
			if s.deps.MediaServer != nil {
				_ = s.deps.MediaServer.ScheduleDeleteRefresh(ctx, "", cleanStrm, domain.MediaTypeUnknown)
			}
		} else if strictRootGuard {
			// 磁盘 .strm 已不存在但权威 strm_record 已同步清理，记为已清理 STRM 关联
			strmDeleted = true
		}
	}

	if strmCleanupOK {
		baseStrmRoots := s.collectAllowedLibraryAndStrmRoots(ctx, true)
		if removedStrmSidecars := s.cleanupStrmSiblingMediaSidecars(cleanStrm, baseStrmRoots); removedStrmSidecars > 0 {
			strmDeleted = true
		}
		protectedStrmRoots := s.collectProtectedLibraryAndStrmRoots(ctx, true, cleanStrm)
		chain.CleanupOrphanLibraryParents(filepath.Dir(cleanStrm), protectedStrmRoots)
	}
	return strmDeleted, ""
}

func (s *Server) deleteTransferHistoryCore(ctx context.Context, id int64, opts transferHistoryDeleteOptions) (*transferHistoryDeleteOutcome, int, error) {
	if id <= 0 {
		return nil, http.StatusBadRequest, errors.New("缺少整理历史 ID")
	}

	deleteSrc := opts.DeleteSrc
	deleteDest := opts.DeleteDest
	deleteSTRM := opts.DeleteSTRM
	willDeleteSTRM := (!opts.DeleteSTRMExplicit && deleteDest) || (opts.DeleteSTRMExplicit && deleteSTRM)

	transferLog := s.transferLogger()
	var (
		srcDeleted         bool
		destDeleted        bool
		strmDeleted        bool
		torrentsDeleted    int
		eventEmitted       bool
		warnings           []string
		fileErrs           []string
		deletedSrcPath     string
		deletedSrcFileItem string
		deletedDestPath    string
		deletedDestStor    string
		deletedHash        string
	)
	recordFileWarn := func(msg string, attrs ...any) {
		if msg == "" {
			return
		}
		warnings = append(warnings, msg)
		fileErrs = append(fileErrs, msg)
		if transferLog != nil {
			transferLog.WarnContext(ctx, msg, attrs...)
		}
	}

	// 删除数据库记录前先查出源/目标路径及关联 115 云端 / STRM 信息，按需安全删除物理与云端文件
	if (deleteSrc || deleteDest || deleteSTRM) && s.deps.DB != nil {
		snap, rowErr := s.loadTransferHistoryDestSnapshot(ctx, id)
		if rowErr != nil && !errors.Is(rowErr, sql.ErrNoRows) {
			if transferLog != nil {
				transferLog.WarnContext(ctx, fmt.Sprintf("删除整理历史记录 #%d 失败：查询文件路径失败", id),
					"transfer_id", id,
					"error", rowErr.Error(),
				)
			}
			return nil, http.StatusInternalServerError, fmt.Errorf("查询整理记录文件路径失败: %w", rowErr)
		} else if rowErr == nil && snap != nil {
			deletedSrcPath = strings.TrimSpace(snap.Src)
			deletedSrcFileItem = snap.SrcFileItem
			deletedDestPath = strings.TrimSpace(snap.Dest)
			deletedHash = strings.TrimSpace(snap.DownloadHash)
			src := snap.Src
			srcFileItem := snap.SrcFileItem
			dest := snap.Dest
			remoteFileID := snap.RemoteFileID
			cloudPath := snap.CloudPath
			strmPath := snap.StrmPath
			srcStor := normalizeManualStorageSlug(snap.SrcStorage)
			destStor := normalizeManualStorageSlug(snap.DestStorage)
			deletedDestStor = destStor
			cleanCurStrm := ""
			if strings.TrimSpace(strmPath) != "" {
				cleanCurStrm = filepath.Clean(strings.TrimSpace(strmPath))
			}
			selfDestCloudPath := strings.TrimSpace(cloudPath)
			if selfDestCloudPath == "" {
				selfDestCloudPath = strings.TrimSpace(dest)
			}
			selfDestFID := strings.TrimSpace(remoteFileID)
			if selfDestFID == "" {
				selfDestFID = strings.TrimSpace(extractFileIDFromJSON(snap.DestFileItem))
			}
			selfDestCloudSlug := NormalizeCloudStorageSlug(destStor)
			if selfDestCloudSlug == "" && strings.TrimSpace(cloudPath) != "" {
				selfDestCloudSlug = "u115"
			}

			if deleteSrc && (strings.TrimSpace(src) != "" || strings.TrimSpace(snap.DownloadHash) != "") {
				if IsSupportedCloudStorage(srcStor) && strings.TrimSpace(src) != "" {
					rawSrcCloud := strings.TrimSpace(src)
					normSrcCloud := normalizeHistoryCloudPath(rawSrcCloud)
					knownSrcFID := strings.TrimSpace(extractFileIDFromJSON(srcFileItem))
					if knownSrcFID == "" && s.deps.DB != nil {
						if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(ctx, srcStor, rawSrcCloud); cerr == nil && cached != nil {
							knownSrcFID = strings.TrimSpace(cached.RemoteFileID)
						}
					}
					ignoreStrmForSrc := ""
					if willDeleteSTRM {
						ignoreStrmForSrc = cleanCurStrm
					}
					skipSrcCloudDelete := false
					if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, srcStor, rawSrcCloud, knownSrcFID, "", ""); blocked {
						skipSrcCloudDelete = true
						recordFileWarn(reason,
							"transfer_id", id, "storage", srcStor, "target", "src",
							"cloud_path", rawSrcCloud, "remote_file_id", knownSrcFID, "reason", auditReason)
					} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
						ctx, srcStor, knownSrcFID, rawSrcCloud, ignoreStrmForSrc,
						selfDestCloudSlug, selfDestCloudPath, selfDestFID, !deleteDest,
					); blocked {
						skipSrcCloudDelete = true
						recordFileWarn(reason,
							"transfer_id", id, "storage", srcStor, "target", "src",
							"remote_file_id", knownSrcFID, "src_cloud_path", rawSrcCloud,
							"active_strm_path", activeStrm, "active_cloud_path", activeCloud,
							"reason", "shared_remote_file_id_protected")
					}

					if !skipSrcCloudDelete {
						if normSrcCloud == "" {
							recordFileWarn("缺少源云端路径，出于安全考虑已拒绝仅凭 file_id 删除云端源文件",
								"transfer_id", id, "storage", srcStor, "target", "src", "remote_file_id", knownSrcFID)
						} else if srcStor == "u139" {
							if s.deps.Cloud139 == nil {
								recordFileWarn("移动云盘客户端未初始化，未删除云端源文件", "transfer_id", id, "storage", "u139")
							} else {
								cItem, gerr := s.deps.Cloud139.GetItemStrict(ctx, rawSrcCloud)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										if knownSrcFID != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", knownSrcFID, rawSrcCloud)
										}
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("移动云盘源路径已不存在，跳过云端源删除：%s", filepath.Base(rawSrcCloud)),
												"transfer_id", id, "storage", "u139", "cloud_path", rawSrcCloud)
										}
									} else {
										recordFileWarn("校验移动云盘源路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "u139", "file", filepath.Base(rawSrcCloud), "error", gerr.Error())
									}
								} else if cItem == nil {
									if knownSrcFID != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", knownSrcFID, rawSrcCloud)
									}
									if transferLog != nil {
										transferLog.InfoContext(ctx, fmt.Sprintf("移动云盘源路径已不存在，跳过云端源删除：%s", filepath.Base(rawSrcCloud)),
											"transfer_id", id, "storage", "u139", "cloud_path", rawSrcCloud)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normSrcCloud {
									recordFileWarn("移动云盘源文件当前实际路径与历史源路径不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "u139", "expected_path", normSrcCloud, "actual_path", actualPath)
								} else if knownSrcFID != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != knownSrcFID {
									recordFileWarn("移动云盘源路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "u139", "expected_fid", knownSrcFID, "actual_fid", cItem.FileID, "cloud_path", rawSrcCloud)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = knownSrcFID
									}
									if delID == "" {
										recordFileWarn("未定位到移动云盘源文件 ID，未删除", "transfer_id", id, "storage", "u139", "file", filepath.Base(rawSrcCloud))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "u139", rawSrcCloud, knownSrcFID, delID, cItem.Path); blocked {
										recordFileWarn(reason,
											"transfer_id", id, "storage", "u139", "target", "src",
											"cloud_path", rawSrcCloud, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "u139", delID, rawSrcCloud, ignoreStrmForSrc,
										selfDestCloudSlug, selfDestCloudPath, selfDestFID, !deleteDest,
									); blocked {
										recordFileWarn(reason,
											"transfer_id", id, "storage", "u139", "target", "src",
											"remote_file_id", delID, "src_cloud_path", rawSrcCloud,
											"active_strm_path", activeStrm, "active_cloud_path", activeCloud,
											"reason", "shared_remote_file_id_protected")
									} else if err := s.deps.Cloud139.Trash(ctx, []string{delID}, cItem.IsDir); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("删除移动云盘源文件失败: "+err.Error(), "transfer_id", id, "storage", "u139", "file", filepath.Base(rawSrcCloud), "error", err.Error())
									} else {
										srcDeleted = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", delID, rawSrcCloud)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已删除移动云盘源文件：%s", filepath.Base(rawSrcCloud)), "transfer_id", id, "storage", "u139")
										}
									}
								}
							}
						} else if srcStor == "guangya" {
							if s.deps.CloudGuangya == nil {
								recordFileWarn("光鸭云盘客户端未初始化，未删除云端源文件", "transfer_id", id, "storage", "guangya")
							} else {
								cItem, gerr := s.deps.CloudGuangya.GetItemStrict(ctx, rawSrcCloud)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										if knownSrcFID != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", knownSrcFID, rawSrcCloud)
										}
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("光鸭云盘源路径已不存在，跳过云端源删除：%s", filepath.Base(rawSrcCloud)),
												"transfer_id", id, "storage", "guangya", "cloud_path", rawSrcCloud)
										}
									} else {
										recordFileWarn("校验光鸭云盘源路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "guangya", "file", filepath.Base(rawSrcCloud), "error", gerr.Error())
									}
								} else if cItem == nil {
									if knownSrcFID != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", knownSrcFID, rawSrcCloud)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normSrcCloud {
									recordFileWarn("光鸭云盘源文件当前实际路径与历史源路径不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "guangya", "expected_path", normSrcCloud, "actual_path", actualPath)
								} else if knownSrcFID != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != knownSrcFID {
									recordFileWarn("光鸭云盘源路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "guangya", "expected_fid", knownSrcFID, "actual_fid", cItem.FileID, "cloud_path", rawSrcCloud)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = knownSrcFID
									}
									if delID == "" {
										recordFileWarn("未定位到光鸭云盘源文件 ID，未删除", "transfer_id", id, "storage", "guangya", "file", filepath.Base(rawSrcCloud))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "guangya", rawSrcCloud, knownSrcFID, delID, cItem.Path); blocked {
										recordFileWarn(reason,
											"transfer_id", id, "storage", "guangya", "target", "src",
											"cloud_path", rawSrcCloud, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "guangya", delID, rawSrcCloud, ignoreStrmForSrc,
										selfDestCloudSlug, selfDestCloudPath, selfDestFID, !deleteDest,
									); blocked {
										recordFileWarn(reason,
											"transfer_id", id, "storage", "guangya", "target", "src",
											"remote_file_id", delID, "src_cloud_path", rawSrcCloud,
											"active_strm_path", activeStrm, "active_cloud_path", activeCloud,
											"reason", "shared_remote_file_id_protected")
									} else if err := s.deps.CloudGuangya.Delete(ctx, []string{delID}); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("删除光鸭云盘源文件失败: "+err.Error(), "transfer_id", id, "storage", "guangya", "file", filepath.Base(rawSrcCloud), "error", err.Error())
									} else {
										srcDeleted = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", delID, rawSrcCloud)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已删除光鸭云盘源文件：%s", filepath.Base(rawSrcCloud)), "transfer_id", id, "storage", "guangya")
										}
									}
								}
							}
						} else if srcStor == "gdrive" {
							if s.deps.CloudGDrive == nil {
								recordFileWarn("Google Drive 客户端未初始化，未删除云端源文件", "transfer_id", id, "storage", "gdrive")
							} else {
								cItem, gerr := s.deps.CloudGDrive.GetItemStrict(ctx, rawSrcCloud)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										if knownSrcFID != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", knownSrcFID, rawSrcCloud)
										}
									} else {
										recordFileWarn("校验 Google Drive 源路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "gdrive", "file", filepath.Base(rawSrcCloud), "error", gerr.Error())
									}
								} else if cItem == nil {
									if knownSrcFID != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", knownSrcFID, rawSrcCloud)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normSrcCloud {
									recordFileWarn("Google Drive 源文件当前实际路径与历史源路径不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "gdrive", "expected_path", normSrcCloud, "actual_path", actualPath)
								} else if knownSrcFID != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != knownSrcFID {
									recordFileWarn("Google Drive 源路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "gdrive", "expected_fid", knownSrcFID, "actual_fid", cItem.FileID, "cloud_path", rawSrcCloud)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = knownSrcFID
									}
									if delID == "" {
										recordFileWarn("未定位到 Google Drive 源文件 ID，未删除", "transfer_id", id, "storage", "gdrive", "file", filepath.Base(rawSrcCloud))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "gdrive", rawSrcCloud, knownSrcFID, delID, cItem.Path); blocked {
										recordFileWarn(reason, "transfer_id", id, "storage", "gdrive", "target", "src", "cloud_path", rawSrcCloud, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "gdrive", delID, rawSrcCloud, ignoreStrmForSrc,
										selfDestCloudSlug, selfDestCloudPath, selfDestFID, !deleteDest,
									); blocked {
										recordFileWarn(reason, "transfer_id", id, "storage", "gdrive", "target", "src", "remote_file_id", delID, "active_strm_path", activeStrm, "active_cloud_path", activeCloud)
									} else if err := s.deps.CloudGDrive.Trash(ctx, []string{delID}); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("移入 Google Drive 回收站源文件失败: "+err.Error(), "transfer_id", id, "storage", "gdrive", "file", filepath.Base(rawSrcCloud), "error", err.Error())
									} else {
										srcDeleted = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", delID, rawSrcCloud)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已将 Google Drive 源文件移入回收站：%s", filepath.Base(rawSrcCloud)), "transfer_id", id, "storage", "gdrive")
										}
									}
								}
							}
						} else {
							if s.deps.Cloud115 == nil {
								recordFileWarn("115 客户端未初始化，未删除云端源文件", "transfer_id", id, "storage", "u115")
							} else {
								cItem, gerr := s.deps.Cloud115.GetItemStrict(ctx, rawSrcCloud)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										if knownSrcFID != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", knownSrcFID, rawSrcCloud)
										}
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("115 源路径已不存在，跳过云端源删除：%s", filepath.Base(rawSrcCloud)),
												"transfer_id", id, "storage", "u115", "cloud_path", rawSrcCloud)
										}
									} else {
										recordFileWarn("校验 115 源路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "u115", "file", filepath.Base(rawSrcCloud), "error", gerr.Error())
									}
								} else if cItem == nil {
									if knownSrcFID != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", knownSrcFID, rawSrcCloud)
									}
									if transferLog != nil {
										transferLog.InfoContext(ctx, fmt.Sprintf("115 源路径已不存在，跳过云端源删除：%s", filepath.Base(rawSrcCloud)),
											"transfer_id", id, "storage", "u115", "cloud_path", rawSrcCloud)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normSrcCloud {
									recordFileWarn("115 源文件当前实际路径与历史源路径不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "u115", "expected_path", normSrcCloud, "actual_path", actualPath)
								} else if knownSrcFID != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != knownSrcFID {
									recordFileWarn("115 源路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "u115", "expected_fid", knownSrcFID, "actual_fid", cItem.FileID, "cloud_path", rawSrcCloud)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = knownSrcFID
									}
									if delID == "" {
										recordFileWarn("未定位到 115 源文件 ID，未删除", "transfer_id", id, "storage", "u115", "file", filepath.Base(rawSrcCloud))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "u115", rawSrcCloud, knownSrcFID, delID, cItem.Path); blocked {
										recordFileWarn(reason,
											"transfer_id", id, "storage", "u115", "target", "src",
											"cloud_path", rawSrcCloud, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "u115", delID, rawSrcCloud, ignoreStrmForSrc,
										selfDestCloudSlug, selfDestCloudPath, selfDestFID, !deleteDest,
									); blocked {
										recordFileWarn(reason,
											"transfer_id", id, "storage", "u115", "target", "src",
											"remote_file_id", delID, "src_cloud_path", rawSrcCloud,
											"active_strm_path", activeStrm, "active_cloud_path", activeCloud,
											"reason", "shared_remote_file_id_protected")
									} else if err := s.deps.Cloud115.Delete(ctx, *cItem); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("删除 115 源文件失败: "+err.Error(), "transfer_id", id, "storage", "u115", "file", filepath.Base(rawSrcCloud), "error", err.Error())
									} else {
										srcDeleted = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", delID, rawSrcCloud)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已删除 115 源文件：%s", filepath.Base(rawSrcCloud)), "transfer_id", id, "storage", "u115")
										}
									}
								}
							}
						}
					}
				} else {
					var (
						ok     bool
						wasDir bool
						warn   string
					)
					trimmedSrc := strings.TrimSpace(src)
					if trimmedSrc != "" {
						ok, wasDir, warn = s.safeDeleteLocalTransferPathWithMeta(trimmedSrc)
					}
					srcDeleted = ok
					srcCompanionsRemoved := 0
					if warn != "" {
						recordFileWarn(warn, "transfer_id", id, "storage", "local", "target", "src", "file", filepath.Base(trimmedSrc))
					} else {
						if trimmedSrc != "" && !wasDir {
							removedComps, compWarns := s.cleanupLocalSiblingMediaSidecars(trimmedSrc, false)
							srcCompanionsRemoved = removedComps
							for _, cw := range compWarns {
								if strings.TrimSpace(cw) != "" {
									recordFileWarn(cw, "transfer_id", id, "storage", "local", "target", "src_companion", "file", filepath.Base(trimmedSrc))
								}
							}
						}
						if ok {
							if transferLog != nil {
								transferLog.InfoContext(ctx, fmt.Sprintf("已删除本地源文件：%s", filepath.Base(trimmedSrc)),
									"transfer_id", id, "storage", "local", "removed_companions", srcCompanionsRemoved)
							}
						} else if trimmedSrc != "" && transferLog != nil {
							transferLog.InfoContext(ctx, fmt.Sprintf("本地源文件已不存在，跳过删除：%s", filepath.Base(trimmedSrc)),
								"transfer_id", id, "storage", "local", "removed_companions", srcCompanionsRemoved)
						}
						// 本地源文件已删除、已不存在或仅带 download_hash（且未触发路径保护告警）时，
						// 仅在允许联动删种（Web 端既有语义）时联动清理关联下载器种子；插件桥严禁隐式删种。
						if opts.AllowLinkedTorrentDelete {
							removedTorrents, dlErrs, dlSkipWarns := s.deleteLinkedDownloaderTorrentsForSrc(ctx, id, trimmedSrc, snap.DownloadHash)
							torrentsDeleted += removedTorrents
							for _, de := range dlErrs {
								if strings.TrimSpace(de) != "" {
									recordFileWarn(de, "transfer_id", id, "target", "src_torrent", "file", filepath.Base(trimmedSrc))
								}
							}
							for _, sw := range dlSkipWarns {
								if strings.TrimSpace(sw) != "" {
									warnings = append(warnings, sw)
								}
							}
						}
						if trimmedSrc != "" {
							s.cleanupHarmlessSourceDirParentsWithGuard(ctx, []string{filepath.Dir(filepath.Clean(trimmedSrc))}, nil, false)
						}
					}
				}
				// D2-03：实际删除源文件或关联种子后，精准清理 downloadfiles 孤儿记录并发布 DownloadFileDeleted 事件
				if srcDeleted || torrentsDeleted > 0 {
					var removedDLFiles int64
					if s.deps.DB != nil {
						if n, derr := s.deps.DB.DeleteDownloadFilesBySrcOrHash(ctx, strings.TrimSpace(src), strings.TrimSpace(snap.DownloadHash), torrentsDeleted > 0); derr == nil {
							removedDLFiles = n
						} else if transferLog != nil {
							transferLog.WarnContext(ctx, "清理关联 downloadfiles 失败",
								"transfer_id", id, "hash", snap.DownloadHash, "error", derr.Error())
						}
					}
					if s.deps.Bus != nil {
						evPayload := map[string]any{
							"src":              strings.TrimSpace(src),
							"file_path":        strings.TrimSpace(src),
							"storage":          srcStor,
							"hash":             strings.TrimSpace(snap.DownloadHash),
							"download_hash":    strings.TrimSpace(snap.DownloadHash),
							"transfer_id":      id,
							"torrents_deleted": torrentsDeleted,
							"removed_files":    removedDLFiles,
							"reason":           "transfer_history_delete",
						}
						if trimmedDest := strings.TrimSpace(dest); trimmedDest != "" {
							evPayload["dest"] = trimmedDest
						}
						s.deps.Bus.Publish(ctx, domain.EventDownloadFileDeleted, evPayload)
						eventEmitted = true
					}
				}
			}

			destProtectedBlocked := false
			if deleteDest {
				if IsSupportedCloudStorage(destStor) || cloudPath != "" {
					targetCloudPath := strings.TrimSpace(cloudPath)
					if targetCloudPath == "" {
						targetCloudPath = strings.TrimSpace(dest)
					}
					fid := strings.TrimSpace(remoteFileID)
					normTargetCloud := normalizeHistoryCloudPath(targetCloudPath)
					storageSlug := NormalizeCloudStorageSlug(destStor)
					if storageSlug == "" {
						storageSlug = "u115"
					}

					// 防线 0：受保护云盘根目录与边界目录校验（Fail-Closed）
					// 防线 1 (Issue #182/#184 V-2)：DB 共享 remote_file_id 引用硬护栏，防止按旧历史记录误删已迁新路径的有效云端文件
					skipCloudDelete := false
					destCloudConfirmedGone := false
					if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, storageSlug, targetCloudPath, fid, "", ""); blocked {
						skipCloudDelete = true
						destProtectedBlocked = true
						recordFileWarn(reason,
							"transfer_id", id, "storage", storageSlug, "target", "dest",
							"target_cloud_path", targetCloudPath, "remote_file_id", fid, "reason", auditReason)
					} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
						ctx, storageSlug, fid, targetCloudPath, cleanCurStrm, "", "", "", false,
					); blocked {
						skipCloudDelete = true
						destProtectedBlocked = true
						recordFileWarn(reason,
							"transfer_id", id, "storage", storageSlug, "remote_file_id", fid,
							"target_cloud_path", targetCloudPath, "active_strm_path", activeStrm,
							"active_cloud_path", activeCloud, "reason", "shared_remote_file_id_protected")
					}

					if !skipCloudDelete {
						if normTargetCloud == "" {
							recordFileWarn("缺少目标云端路径，出于安全考虑已拒绝仅凭 file_id 删除云端文件",
								"transfer_id", id, "storage", storageSlug, "remote_file_id", fid)
						} else if storageSlug == "u139" {
							if s.deps.Cloud139 != nil {
								cItem, gerr := s.deps.Cloud139.GetItemStrict(ctx, targetCloudPath)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										destCloudConfirmedGone = true
										if fid != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", fid, targetCloudPath)
										}
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("移动云盘旧路径已不存在，跳过云端删除：%s", filepath.Base(targetCloudPath)),
												"transfer_id", id, "storage", "u139", "cloud_path", targetCloudPath)
										}
									} else {
										recordFileWarn("校验移动云盘目标路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "u139", "file", filepath.Base(targetCloudPath), "error", gerr.Error())
									}
								} else if cItem == nil {
									destCloudConfirmedGone = true
									if fid != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", fid, targetCloudPath)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normTargetCloud {
									destProtectedBlocked = true
									recordFileWarn("移动云盘目标文件当前实际路径与历史记录不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "u139", "expected_path", normTargetCloud, "actual_path", actualPath)
								} else if fid != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != fid {
									destProtectedBlocked = true
									recordFileWarn("移动云盘目标路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "u139", "expected_fid", fid, "actual_fid", cItem.FileID, "cloud_path", targetCloudPath)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = fid
									}
									if delID == "" {
										recordFileWarn("未定位到移动云盘目标文件 ID，未删除", "transfer_id", id, "storage", "u139", "file", filepath.Base(targetCloudPath))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "u139", targetCloudPath, fid, delID, cItem.Path); blocked {
										destProtectedBlocked = true
										recordFileWarn(reason,
											"transfer_id", id, "storage", "u139", "target", "dest",
											"target_cloud_path", targetCloudPath, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "u139", delID, targetCloudPath, cleanCurStrm, "", "", "", false,
									); blocked {
										destProtectedBlocked = true
										recordFileWarn(reason,
											"transfer_id", id, "storage", "u139", "remote_file_id", delID,
											"target_cloud_path", targetCloudPath, "active_strm_path", activeStrm,
											"active_cloud_path", activeCloud, "reason", "shared_remote_file_id_protected")
									} else if err := s.deps.Cloud139.Trash(ctx, []string{delID}, cItem.IsDir); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("删除移动云盘目标文件失败: "+err.Error(), "transfer_id", id, "storage", "u139", "file", filepath.Base(targetCloudPath), "error", err.Error())
									} else {
										destDeleted = true
										destCloudConfirmedGone = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", delID, targetCloudPath)
										cloudSubsRemoved := s.cleanupCloudSiblingSubtitles(ctx, "u139", targetCloudPath, delID)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已删除移动云盘目标文件：%s", filepath.Base(targetCloudPath)),
												"transfer_id", id, "storage", "u139", "removed_cloud_subtitles", cloudSubsRemoved)
										}
									}
								}
							} else {
								recordFileWarn("移动云盘客户端未初始化，未删除云端目标文件", "transfer_id", id, "storage", "u139")
							}
						} else if storageSlug == "guangya" {
							if s.deps.CloudGuangya != nil {
								cItem, gerr := s.deps.CloudGuangya.GetItemStrict(ctx, targetCloudPath)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										destCloudConfirmedGone = true
										if fid != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", fid, targetCloudPath)
										}
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("光鸭云盘旧路径已不存在，跳过云端删除：%s", filepath.Base(targetCloudPath)),
												"transfer_id", id, "storage", "guangya", "cloud_path", targetCloudPath)
										}
									} else {
										recordFileWarn("校验光鸭云盘目标路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "guangya", "file", filepath.Base(targetCloudPath), "error", gerr.Error())
									}
								} else if cItem == nil {
									destCloudConfirmedGone = true
									if fid != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", fid, targetCloudPath)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normTargetCloud {
									destProtectedBlocked = true
									recordFileWarn("光鸭云盘目标文件当前实际路径与历史记录不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "guangya", "expected_path", normTargetCloud, "actual_path", actualPath)
								} else if fid != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != fid {
									destProtectedBlocked = true
									recordFileWarn("光鸭云盘目标路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "guangya", "expected_fid", fid, "actual_fid", cItem.FileID, "cloud_path", targetCloudPath)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = fid
									}
									if delID == "" {
										recordFileWarn("未定位到光鸭云盘目标文件 ID，未删除", "transfer_id", id, "storage", "guangya", "file", filepath.Base(targetCloudPath))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "guangya", targetCloudPath, fid, delID, cItem.Path); blocked {
										destProtectedBlocked = true
										recordFileWarn(reason,
											"transfer_id", id, "storage", "guangya", "target", "dest",
											"target_cloud_path", targetCloudPath, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "guangya", delID, targetCloudPath, cleanCurStrm, "", "", "", false,
									); blocked {
										destProtectedBlocked = true
										recordFileWarn(reason,
											"transfer_id", id, "storage", "guangya", "target", "dest",
											"remote_file_id", delID, "target_cloud_path", targetCloudPath,
											"active_strm_path", activeStrm, "active_cloud_path", activeCloud,
											"reason", "shared_remote_file_id_protected")
									} else if err := s.deps.CloudGuangya.Delete(ctx, []string{delID}); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("删除光鸭云盘目标文件失败: "+err.Error(), "transfer_id", id, "storage", "guangya", "file", filepath.Base(targetCloudPath), "error", err.Error())
									} else {
										destDeleted = true
										destCloudConfirmedGone = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "guangya", delID, targetCloudPath)
										cloudSubsRemoved := s.cleanupCloudSiblingSubtitles(ctx, "guangya", targetCloudPath, delID)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已删除光鸭云盘目标文件：%s", filepath.Base(targetCloudPath)),
												"transfer_id", id, "storage", "guangya", "removed_cloud_subtitles", cloudSubsRemoved)
										}
									}
								}
							} else {
								recordFileWarn("光鸭云盘客户端未初始化，未删除云端目标文件", "transfer_id", id, "storage", "guangya")
							}
						} else if storageSlug == "gdrive" {
							if s.deps.CloudGDrive != nil {
								cItem, gerr := s.deps.CloudGDrive.GetItemStrict(ctx, targetCloudPath)
								if gerr != nil {
									if isHistoryCloudNotFound(gerr) {
										destCloudConfirmedGone = true
										if fid != "" {
											_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", fid, targetCloudPath)
										}
									} else {
										recordFileWarn("校验 Google Drive 目标路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
											"transfer_id", id, "storage", "gdrive", "file", filepath.Base(targetCloudPath), "error", gerr.Error())
									}
								} else if cItem == nil {
									destCloudConfirmedGone = true
									if fid != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", fid, targetCloudPath)
									}
								} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normTargetCloud {
									destProtectedBlocked = true
									recordFileWarn("Google Drive 目标文件当前实际路径与历史记录不符，已保护跳过云端删除",
										"transfer_id", id, "storage", "gdrive", "expected_path", normTargetCloud, "actual_path", actualPath)
								} else if fid != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != fid {
									destProtectedBlocked = true
									recordFileWarn("Google Drive 目标路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
										"transfer_id", id, "storage", "gdrive", "expected_fid", fid, "actual_fid", cItem.FileID, "cloud_path", targetCloudPath)
								} else {
									delID := strings.TrimSpace(cItem.FileID)
									if delID == "" {
										delID = fid
									}
									if delID == "" {
										recordFileWarn("未定位到 Google Drive 目标文件 ID，未删除", "transfer_id", id, "storage", "gdrive", "file", filepath.Base(targetCloudPath))
									} else if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "gdrive", targetCloudPath, fid, delID, cItem.Path); blocked {
										destProtectedBlocked = true
										recordFileWarn(reason, "transfer_id", id, "storage", "gdrive", "target", "dest", "target_cloud_path", targetCloudPath, "remote_file_id", delID, "reason", auditReason)
									} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
										ctx, "gdrive", delID, targetCloudPath, cleanCurStrm, "", "", "", false,
									); blocked {
										destProtectedBlocked = true
										recordFileWarn(reason, "transfer_id", id, "storage", "gdrive", "target", "dest", "remote_file_id", delID, "active_strm_path", activeStrm, "active_cloud_path", activeCloud)
									} else if err := s.deps.CloudGDrive.Trash(ctx, []string{delID}); err != nil && !isHistoryCloudNotFound(err) {
										recordFileWarn("移入 Google Drive 回收站目标文件失败: "+err.Error(), "transfer_id", id, "storage", "gdrive", "file", filepath.Base(targetCloudPath), "error", err.Error())
									} else {
										destDeleted = true
										destCloudConfirmedGone = true
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "gdrive", delID, targetCloudPath)
										cloudSubsRemoved := s.cleanupCloudSiblingSubtitles(ctx, "gdrive", targetCloudPath, delID)
										if transferLog != nil {
											transferLog.InfoContext(ctx, fmt.Sprintf("已将 Google Drive 目标文件移入回收站：%s", filepath.Base(targetCloudPath)),
												"transfer_id", id, "storage", "gdrive", "removed_cloud_subtitles", cloudSubsRemoved)
										}
									}
								}
							} else {
								recordFileWarn("Google Drive 客户端未初始化，未删除云端目标文件", "transfer_id", id, "storage", "gdrive")
							}
						} else if s.deps.Cloud115 != nil {
							cItem, gerr := s.deps.Cloud115.GetItemStrict(ctx, targetCloudPath)
							if gerr != nil {
								if isHistoryCloudNotFound(gerr) {
									destCloudConfirmedGone = true
									if fid != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", fid, targetCloudPath)
									}
									if transferLog != nil {
										transferLog.InfoContext(ctx, fmt.Sprintf("115 旧路径已不存在，跳过云端删除：%s", filepath.Base(targetCloudPath)),
											"transfer_id", id, "storage", "u115", "cloud_path", targetCloudPath)
									}
								} else {
									recordFileWarn("校验 115 目标路径失败（Fail-Closed 已中止云端删除）: "+gerr.Error(),
										"transfer_id", id, "storage", "u115", "file", filepath.Base(targetCloudPath), "error", gerr.Error())
								}
							} else if cItem == nil {
								destCloudConfirmedGone = true
								if fid != "" {
									_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", fid, targetCloudPath)
								}
							} else if actualPath := strings.TrimSpace(cItem.Path); actualPath != "" && normalizeHistoryCloudPath(actualPath) != normTargetCloud {
								destProtectedBlocked = true
								recordFileWarn("115 目标文件当前实际路径与历史记录不符，已保护跳过云端删除",
									"transfer_id", id, "storage", "u115", "expected_path", normTargetCloud, "actual_path", actualPath)
							} else if fid != "" && strings.TrimSpace(cItem.FileID) != "" && strings.TrimSpace(cItem.FileID) != fid {
								destProtectedBlocked = true
								recordFileWarn("115 目标路径下文件 ID 与历史记录不符（可能已被替换），已保护跳过云端删除",
									"transfer_id", id, "storage", "u115", "expected_fid", fid, "actual_fid", cItem.FileID, "cloud_path", targetCloudPath)
							} else {
								delID := strings.TrimSpace(cItem.FileID)
								if delID == "" {
									delID = fid
								}
								if reason, auditReason, blocked := s.checkHistoryCloudDeleteProtected(ctx, "u115", targetCloudPath, fid, delID, cItem.Path); blocked {
									destProtectedBlocked = true
									recordFileWarn(reason,
										"transfer_id", id, "storage", "u115", "target", "dest",
										"target_cloud_path", targetCloudPath, "remote_file_id", delID, "reason", auditReason)
								} else if reason, activeStrm, activeCloud, blocked := s.checkHistoryCloudSharedFileIDProtected(
									ctx, "u115", delID, targetCloudPath, cleanCurStrm, "", "", "", false,
								); blocked {
									destProtectedBlocked = true
									recordFileWarn(reason,
										"transfer_id", id, "storage", "u115", "remote_file_id", delID,
										"target_cloud_path", targetCloudPath, "active_strm_path", activeStrm,
										"active_cloud_path", activeCloud, "reason", "shared_remote_file_id_protected")
								} else if err := s.deps.Cloud115.Delete(ctx, *cItem); err != nil && !isHistoryCloudNotFound(err) {
									recordFileWarn("删除 115 目标文件失败: "+err.Error(), "transfer_id", id, "storage", "u115", "file", filepath.Base(targetCloudPath), "error", err.Error())
								} else {
									destDeleted = true
									destCloudConfirmedGone = true
									if delID != "" {
										_ = s.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", delID, targetCloudPath)
									}
									cloudSubsRemoved := s.cleanupCloudSiblingSubtitles(ctx, "u115", targetCloudPath, delID)
									if transferLog != nil {
										transferLog.InfoContext(ctx, fmt.Sprintf("已删除 115 目标文件：%s", filepath.Base(targetCloudPath)),
											"transfer_id", id, "storage", "u115", "removed_cloud_subtitles", cloudSubsRemoved)
									}
								}
							}
						} else {
							recordFileWarn("115 客户端未初始化，未删除云端目标文件", "transfer_id", id, "storage", "u115")
						}
					}

					if !opts.DeleteSTRMExplicit && !destProtectedBlocked && destCloudConfirmedGone && strings.TrimSpace(strmPath) != "" {
						sd, swarn := s.deleteAssociatedStrmTarget(ctx, id, strmPath, false)
						if swarn != "" {
							recordFileWarn(swarn, "transfer_id", id, "storage", "local", "target", "strm", "file", filepath.Base(strings.TrimSpace(strmPath)))
						} else if sd {
							destDeleted = true
							strmDeleted = true
						}
					}
				} else if strings.TrimSpace(dest) != "" {
					trimmedDest := strings.TrimSpace(dest)
					ok, wasDir, warn := s.safeDeleteLocalTransferPathWithMeta(trimmedDest)
					destDeleted = ok
					if warn != "" {
						recordFileWarn(warn, "transfer_id", id, "storage", "local", "target", "dest", "file", filepath.Base(trimmedDest))
					} else {
						destCompanionsRemoved := 0
						if !wasDir {
							removedComps, compWarns := s.cleanupLocalSiblingMediaSidecars(trimmedDest, true)
							destCompanionsRemoved = removedComps
							for _, cw := range compWarns {
								if strings.TrimSpace(cw) != "" {
									recordFileWarn(cw, "transfer_id", id, "target", "dest_companion", "file", filepath.Base(trimmedDest))
								}
							}
						}
						s.cleanupOrphanLocalLibraryParents(ctx, filepath.Dir(filepath.Clean(trimmedDest)), false, trimmedDest)
						if ok {
							if transferLog != nil {
								transferLog.InfoContext(ctx, fmt.Sprintf("已删除本地媒体库文件：%s", filepath.Base(trimmedDest)),
									"transfer_id", id, "storage", "local", "removed_companions", destCompanionsRemoved)
							}
						} else if transferLog != nil {
							transferLog.InfoContext(ctx, fmt.Sprintf("本地媒体库文件已不存在，跳过删除：%s", filepath.Base(trimmedDest)),
								"transfer_id", id, "storage", "local", "removed_companions", destCompanionsRemoved)
						}
						if (ok || destCompanionsRemoved > 0) && s.deps.MediaServer != nil {
							_ = s.deps.MediaServer.ScheduleDeleteRefresh(ctx, "", trimmedDest, domain.MediaTypeUnknown)
						}
					}
				}
			}

			// 插件桥显式 delete_strm=true：仅基于宿主权威 strm_record 关联（严禁凭目标路径拼接猜测）执行受控根目录与符号链接守卫清理。
			if opts.DeleteSTRMExplicit && deleteSTRM && !destProtectedBlocked {
				targetStrms := snap.StrmPaths
				if len(targetStrms) == 0 && strings.TrimSpace(strmPath) != "" {
					targetStrms = []string{strings.TrimSpace(strmPath)}
				}
				for _, sp := range targetStrms {
					sd, swarn := s.deleteAssociatedStrmTarget(ctx, id, sp, true)
					if swarn != "" {
						recordFileWarn(swarn, "transfer_id", id, "storage", "local", "target", "strm", "file", filepath.Base(strings.TrimSpace(sp)))
					} else if sd {
						strmDeleted = true
					}
				}
			}
		}
	}

	if len(fileErrs) > 0 {
		return &transferHistoryDeleteOutcome{
			ID:              id,
			RecordDeleted:   false,
			SrcDeleted:      srcDeleted,
			DestDeleted:     destDeleted,
			StrmDeleted:     strmDeleted,
			TorrentsDeleted: torrentsDeleted,
			EventEmitted:    eventEmitted,
			Warnings:        warnings,
			FileErrs:        fileErrs,
		}, http.StatusOK, nil
	}

	// 仅删历史记录时（未触发 snap 查询），删除前轻量补查 src 与 src_fileitem 以便删库成功后联动清理本地/115 目录监控已处理指纹
	if deletedSrcPath == "" && deletedSrcFileItem == "" && s.deps.DirectoryMonitorState != nil && s.deps.DB != nil {
		var rawSrc, rawSrcItem string
		if qErr := s.deps.DB.QueryRow(ctx, `SELECT COALESCE(src, ''), COALESCE(src_fileitem, '') FROM transferhistory WHERE id = ? LIMIT 1`, id).Scan(&rawSrc, &rawSrcItem); qErr == nil {
			deletedSrcPath = strings.TrimSpace(rawSrc)
			deletedSrcFileItem = rawSrcItem
		}
	}

	deleted, err := s.deps.DB.DeleteTransferHistoryChecked(ctx, id)
	if err != nil {
		return nil, http.StatusInternalServerError, errors.New("删除整理历史失败")
	}
	if !deleted {
		return nil, http.StatusNotFound, errors.New("整理历史记录不存在")
	}
	if destDeleted && !eventEmitted && s.deps.Bus != nil {
		evPayload := map[string]any{
			"src":              deletedSrcPath,
			"dest":             deletedDestPath,
			"file_path":        firstNonEmptyStr(deletedDestPath, deletedSrcPath),
			"storage":          firstNonEmptyStr(deletedDestStor, "local"),
			"hash":             deletedHash,
			"download_hash":    deletedHash,
			"transfer_id":      id,
			"torrents_deleted": torrentsDeleted,
			"reason":           "transfer_history_delete",
		}
		s.deps.Bus.Publish(ctx, domain.EventDownloadFileDeleted, evPayload)
		eventEmitted = true
	}
	if s.deps.DirectoryMonitorState != nil {
		srcFID := extractFileIDFromJSON(deletedSrcFileItem)
		srcPC := extractPickCodeFromJSON(deletedSrcFileItem)
		var paths, fids, pcs []string
		if deletedSrcPath != "" {
			paths = []string{deletedSrcPath}
		}
		if srcFID != "" {
			fids = []string{srcFID}
		}
		if srcPC != "" {
			pcs = []string{srcPC}
		}
		if len(paths) > 0 || len(fids) > 0 || len(pcs) > 0 {
			var ferr error
			if hintForgetter, ok := s.deps.DirectoryMonitorState.(DirectoryMonitorHintForgetter); ok {
				ferr = hintForgetter.ForgetProcessedHints(ctx, paths, fids, pcs)
			} else if len(paths) > 0 {
				ferr = s.deps.DirectoryMonitorState.ForgetProcessedPaths(ctx, paths)
			}
			if ferr != nil && transferLog != nil {
				transferLog.WarnContext(ctx, "清理目录监控已处理指纹失败",
					"transfer_id", id,
					"file", filepath.Base(deletedSrcPath),
					"error", ferr.Error(),
				)
			}
		}
	}
	if transferLog != nil {
		transferLog.InfoContext(ctx, fmt.Sprintf("已删除整理历史记录 #%d", id),
			"transfer_id", id,
			"delete_src", deleteSrc,
			"delete_dest", deleteDest,
			"delete_strm", deleteSTRM,
			"skip_linked_torrents", !opts.AllowLinkedTorrentDelete,
			"src_deleted", srcDeleted,
			"dest_deleted", destDeleted,
			"strm_deleted", strmDeleted,
			"torrents_deleted", torrentsDeleted,
			"warnings", warnings,
		)
	}
	return &transferHistoryDeleteOutcome{
		ID:              id,
		RecordDeleted:   true,
		SrcDeleted:      srcDeleted,
		DestDeleted:     destDeleted,
		StrmDeleted:     strmDeleted,
		TorrentsDeleted: torrentsDeleted,
		EventEmitted:    eventEmitted,
		Warnings:        warnings,
	}, http.StatusOK, nil
}

func (s *Server) handleHistoryTransferDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := parseInt64Query(r, "id", 0)
	q := r.URL.Query()
	deleteSrc := parseBoolParam(q.Get("deletesrc")) || parseBoolParam(q.Get("delete_src")) || parseBoolParam(q.Get("deleteSrc"))
	deleteDest := parseBoolParam(q.Get("deletedest")) || parseBoolParam(q.Get("delete_dest")) || parseBoolParam(q.Get("deleteDest"))

	if r.Body != nil {
		var body historyTransferDeleteRequest
		if decodeJSONBody(r, &body) == nil {
			if id <= 0 && body.ID > 0 {
				id = body.ID
			}
			if id <= 0 && body.LogID > 0 {
				id = body.LogID
			}
			for _, v := range []any{body.DeleteSrc, body.DeleteSrcAlt} {
				if !deleteSrc && v != nil {
					if b, ok := coerceFlexBool(v); ok && b {
						deleteSrc = true
					}
				}
			}
			for _, v := range []any{body.DeleteDest, body.DeleteDestAlt} {
				if !deleteDest && v != nil {
					if b, ok := coerceFlexBool(v); ok && b {
						deleteDest = true
					}
				}
			}
		}
	}
	outcome, status, err := s.deleteTransferHistoryCore(ctx, id, transferHistoryDeleteOptions{
		DeleteSrc:                deleteSrc,
		DeleteDest:               deleteDest,
		DeleteSTRM:               false,
		AllowLinkedTorrentDelete: true,
		DeleteSTRMExplicit:       false,
	})
	if err != nil {
		writeDetailError(w, status, err.Error())
		return
	}
	if len(outcome.FileErrs) > 0 {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: strings.Join(outcome.FileErrs, "；"),
			Data: map[string]any{
				"id":           outcome.ID,
				"src_deleted":  outcome.SrcDeleted,
				"dest_deleted": outcome.DestDeleted,
				"warnings":     outcome.Warnings,
			},
		})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "整理历史已删除",
		Data: map[string]any{
			"id":               outcome.ID,
			"src_deleted":      outcome.SrcDeleted,
			"dest_deleted":     outcome.DestDeleted,
			"torrents_deleted": outcome.TorrentsDeleted,
			"warnings":         outcome.Warnings,
		},
	})
}

func (s *Server) handleHistoryTransferEmpty(w http.ResponseWriter, r *http.Request) {
	deleted, err := s.deps.DB.ClearTransferHistory(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "清空整理历史失败")
		return
	}
	transferLog := s.transferLogger()
	if s.deps.DirectoryMonitorState != nil {
		if ferr := s.deps.DirectoryMonitorState.ClearProcessedState(r.Context()); ferr != nil && transferLog != nil {
			transferLog.WarnContext(r.Context(), "清空目录监控已处理指纹失败", "error", ferr.Error())
		}
	}
	if transferLog != nil {
		transferLog.InfoContext(r.Context(), fmt.Sprintf("已清空全部整理历史记录（共 %d 条）", deleted), "deleted", deleted)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已清空全部整理历史记录",
		Data: map[string]any{
			"deleted": deleted,
		},
	})
}

func (s *Server) transferLogger() interface {
	InfoContext(ctx context.Context, msg string, args ...any)
	WarnContext(ctx context.Context, msg string, args ...any)
	ErrorContext(ctx context.Context, msg string, args ...any)
} {
	if s.deps.Logs == nil {
		return nil
	}
	return s.deps.Logs.Logger(domain.ScopeTransfer)
}

func (s *Server) handleHistoryDownloadList(w http.ResponseWriter, r *http.Request) {
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 30)
	list, err := s.deps.DB.ListDownloadHistory(r.Context(), page, count)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询下载历史失败")
		return
	}
	items := make([]downloadHistoryAPIItem, len(list))
	for i, row := range list {
		items[i] = downloadHistoryAPIItem{
			DownloadHistoryRow: row,
			DateTS:             parseServerDateToUnixMilli(row.Date),
		}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleHistoryDownloadDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := parseInt64Query(r, "id", 0)
	if id <= 0 && r.Body != nil {
		var body struct {
			ID int64 `json:"id"`
		}
		if decodeJSONBody(r, &body) == nil && body.ID > 0 {
			id = body.ID
		}
	}
	if id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "缺少下载历史 ID")
		return
	}
	outcome, err := s.deps.DB.DeleteDownloadHistoryWithOrphanCleanup(ctx, id)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "删除下载历史失败")
		return
	}
	if !outcome.Deleted {
		writeDetailError(w, http.StatusNotFound, "下载历史记录不存在")
		return
	}
	if s.deps.Bus != nil && (outcome.RemovedOrphanFiles > 0 || outcome.DownloadHash != "") {
		s.deps.Bus.Publish(ctx, domain.EventDownloadFileDeleted, map[string]any{
			"download_history_id": id,
			"hash":                outcome.DownloadHash,
			"download_hash":       outcome.DownloadHash,
			"downloader":          outcome.Downloader,
			"path":                outcome.Path,
			"file_path":           outcome.Path,
			"src":                 outcome.Path,
			"removed_files":       outcome.RemovedOrphanFiles,
			"reason":              "download_history_delete",
		})
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"id":                     id,
			"removed_download_files": outcome.RemovedOrphanFiles,
		},
	})
}

// ==================== /api/v1/storage/* ====================

func cleanCloudDisplayPath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" || s == "/" || s == "0" {
		return "/"
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return "/"
	}
	return s
}

func (s *Server) lookupCloud115CachedNode(ctx context.Context, rawPath string) *db.CloudFileCacheRecord {
	if s.deps.DB == nil {
		return nil
	}
	clean := cleanCloudDisplayPath(rawPath)
	for _, candidate := range []string{clean, clean + "/"} {
		if cached, err := s.deps.DB.GetCloudFileCacheByPath(ctx, "u115", candidate); err == nil && cached != nil && cached.RemoteFileID != "" {
			return cached
		}
	}
	return nil
}

type storageListRequest struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
	FileID  string `json:"fileid,omitempty"`
}

type localStorageListItem struct {
	Storage       string `json:"storage"`
	Type          string `json:"type"`
	Name          string `json:"name"`
	Path          string `json:"path"`
	Basename      string `json:"basename"`
	Extension     string `json:"extension"`
	Size          int64  `json:"size"`
	ModifyTime    int64  `json:"modify_time"`
	IsSymlink     bool   `json:"is_symlink,omitempty"`
	BrokenSymlink bool   `json:"broken_symlink,omitempty"`
}

func (s *Server) flushCloudFileCacheBatch(ctx context.Context, storage string, recs []db.CloudFileCacheRecord) {
	if s == nil || s.deps.DB == nil || len(recs) == 0 || ctx.Err() != nil {
		return
	}
	if err := s.deps.DB.UpsertCloudFileCacheBatch(ctx, recs); err != nil {
		if s.deps.Logs != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "批量回写云盘目录缓存失败",
				"storage", storage, "count", len(recs), "error", err.Error())
		}
	}
}

func (s *Server) handleStorageList(w http.ResponseWriter, r *http.Request) {
	var req storageListRequest
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeDetailError(w, http.StatusBadRequest, "参数无效")
		return
	}
	storage, okStorage := s.resolveAllowedStorageSlug(r.Context(), req.Storage, false)
	if !okStorage {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", strings.TrimSpace(req.Storage)))
		return
	}

	if storage == "u139" {
		ctx := r.Context()
		fid := strings.TrimSpace(req.FileID)
		displayPath, parentPathResolved := resolveCloud139ListParentPath(ctx, s.deps.DB, s.deps.Cloud139, req.Path, fid)
		if s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
			listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			remoteItems, err := s.deps.Cloud139.ListDir(listCtx, fid, displayPath)
			cancel()
			if err == nil {
				items := make([]map[string]any, 0, len(remoteItems))
				var cacheRecs []db.CloudFileCacheRecord
				if s.deps.DB != nil && len(remoteItems) > 0 {
					cacheRecs = make([]db.CloudFileCacheRecord, 0, len(remoteItems))
				}
				now := time.Now().UTC()
				for _, it := range remoteItems {
					kind := "file"
					if it.IsDir {
						kind = "dir"
					}
					name := strings.TrimSpace(it.Name)
					itemPath := ""
					hasValidPath := parentPathResolved || strings.TrimSpace(it.Path) != ""
					if hasValidPath {
						itemPath = cleanCloudDisplayPath(it.Path)
						if name == "" {
							name = filepath.Base(itemPath)
						}
					}
					ext := strings.TrimPrefix(strings.TrimSpace(it.Extension), ".")
					if !it.IsDir && ext == "" {
						ext = strings.TrimPrefix(filepath.Ext(name), ".")
					}
					if hasValidPath && itemPath != "" && itemPath != "/" && s.deps.DB != nil {
						if fileID := strings.TrimSpace(it.FileID); fileID != "" {
							cacheRecs = append(cacheRecs, db.CloudFileCacheRecord{
								StorageSlug:  "u139",
								RemoteFileID: fileID,
								ParentCID:    it.ParentID,
								CloudPath:    itemPath,
								SHA1:         strings.TrimSpace(it.SHA256),
								FileSize:     it.Size,
								IsDir:        it.IsDir,
								UpdatedAt:    now,
							})
						}
					}
					items = append(items, map[string]any{
						"storage":     "u139",
						"type":        kind,
						"path":        itemPath,
						"name":        name,
						"basename":    name,
						"extension":   ext,
						"fileid":      it.FileID,
						"size":        it.Size,
						"modify_time": it.ModifyTime,
					})
				}
				s.flushCloudFileCacheBatch(ctx, "u139", cacheRecs)
				writeJSON(w, http.StatusOK, items)
				return
			}
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "实时读取移动云盘目录失败",
					"path", displayPath, "fileid", fid, "error", err.Error())
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取移动云盘目录失败: " + err.Error(), Data: []any{}})
			return
		}
		writeJSON(w, http.StatusOK, []any{})
		return
	}

	if storage == "guangya" {
		ctx := r.Context()
		fid := strings.TrimSpace(req.FileID)
		displayPath, parentPathResolved := resolveCloudGuangyaListParentPath(ctx, s.deps.DB, s.deps.CloudGuangya, req.Path, fid)
		if s.deps.CloudGuangya != nil && s.deps.CloudGuangya.HasAuth() {
			listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if fid == "" && displayPath != "" && displayPath != "/" {
				if dirItem, rerr := s.deps.CloudGuangya.GetItemStrict(listCtx, displayPath); rerr != nil {
					cancel()
					if s.deps.Logs != nil {
						s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "解析光鸭云盘目录失败",
							"path", displayPath, "error", rerr.Error())
					}
					writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取光鸭云盘目录失败: " + rerr.Error(), Data: []any{}})
					return
				} else if dirItem != nil {
					if !dirItem.IsDir {
						cancel()
						writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取光鸭云盘目录失败: 目标不是文件夹", Data: []any{}})
						return
					}
					fid = strings.TrimSpace(dirItem.FileID)
				}
			}
			remoteItems, err := s.deps.CloudGuangya.ListDir(listCtx, fid, displayPath)
			cancel()
			if err == nil {
				items := make([]map[string]any, 0, len(remoteItems))
				var cacheRecs []db.CloudFileCacheRecord
				if s.deps.DB != nil && len(remoteItems) > 0 {
					cacheRecs = make([]db.CloudFileCacheRecord, 0, len(remoteItems))
				}
				now := time.Now().UTC()
				for _, it := range remoteItems {
					kind := "file"
					if it.IsDir {
						kind = "dir"
					}
					name := strings.TrimSpace(it.Name)
					itemPath := ""
					// 严禁在父目录路径未可靠解析时把 ListDir 拼凑的根路径写入 cloud_file_cache 或返回给前端
					if parentPathResolved {
						if strings.TrimSpace(it.Path) != "" {
							itemPath = cleanCloudDisplayPath(it.Path)
						} else if name != "" {
							if displayPath == "/" {
								itemPath = "/" + name
							} else {
								itemPath = cleanCloudDisplayPath(displayPath + "/" + name)
							}
						}
						if name == "" && itemPath != "" {
							name = filepath.Base(itemPath)
						}
					} else if name == "" && strings.TrimSpace(it.Path) != "" {
						name = filepath.Base(cleanCloudDisplayPath(it.Path))
					}
					ext := ""
					if !it.IsDir {
						ext = strings.TrimPrefix(filepath.Ext(name), ".")
					}
					var modTS int64
					if !it.ModifiedAt.IsZero() {
						modTS = it.ModifiedAt.Unix()
					}
					if parentPathResolved && itemPath != "" && itemPath != "/" && s.deps.DB != nil {
						if fileID := strings.TrimSpace(it.FileID); fileID != "" {
							cacheRecs = append(cacheRecs, db.CloudFileCacheRecord{
								StorageSlug:  "guangya",
								RemoteFileID: fileID,
								ParentCID:    it.ParentID,
								CloudPath:    itemPath,
								FileSize:     it.Size,
								IsDir:        it.IsDir,
								UpdatedAt:    now,
							})
						}
					}
					items = append(items, map[string]any{
						"storage":     "guangya",
						"type":        kind,
						"path":        itemPath,
						"name":        name,
						"basename":    name,
						"extension":   ext,
						"fileid":      it.FileID,
						"size":        it.Size,
						"modify_time": modTS,
					})
				}
				s.flushCloudFileCacheBatch(ctx, "guangya", cacheRecs)
				writeJSON(w, http.StatusOK, items)
				return
			}
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "实时读取光鸭云盘目录失败",
					"path", displayPath, "fileid", fid, "error", err.Error())
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取光鸭云盘目录失败: " + err.Error(), Data: []any{}})
			return
		}
		writeJSON(w, http.StatusOK, []any{})
		return
	}

	if storage == "gdrive" {
		ctx := r.Context()
		fid := strings.TrimSpace(req.FileID)
		displayPath, parentPathResolved := resolveCloudGDriveListParentPath(ctx, s.deps.DB, s.deps.CloudGDrive, req.Path, fid)
		if s.deps.CloudGDrive != nil && s.deps.CloudGDrive.HasAuth() {
			listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			if fid == "" && displayPath != "" && displayPath != "/" {
				if dirItem, rerr := s.deps.CloudGDrive.GetItemStrict(listCtx, displayPath); rerr != nil {
					cancel()
					if s.deps.Logs != nil {
						s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "解析 Google Drive 目录失败",
							"path", displayPath, "error", rerr.Error())
					}
					writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取 Google Drive 目录失败: " + rerr.Error(), Data: []any{}})
					return
				} else if dirItem != nil {
					if !dirItem.IsDir {
						cancel()
						writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取 Google Drive 目录失败: 目标不是文件夹", Data: []any{}})
						return
					}
					fid = strings.TrimSpace(dirItem.FileID)
				}
			}
			remoteItems, err := s.deps.CloudGDrive.ListDir(listCtx, fid, displayPath)
			cancel()
			if err == nil {
				items := make([]map[string]any, 0, len(remoteItems))
				var cacheRecs []db.CloudFileCacheRecord
				if s.deps.DB != nil && len(remoteItems) > 0 {
					cacheRecs = make([]db.CloudFileCacheRecord, 0, len(remoteItems))
				}
				now := time.Now().UTC()
				for _, it := range remoteItems {
					kind := "file"
					if it.IsDir {
						kind = "dir"
					}
					name := strings.TrimSpace(it.Name)
					itemPath := ""
					if parentPathResolved {
						if strings.TrimSpace(it.Path) != "" {
							itemPath = cleanCloudDisplayPath(it.Path)
						} else if name != "" {
							if displayPath == "/" {
								itemPath = "/" + name
							} else {
								itemPath = cleanCloudDisplayPath(displayPath + "/" + name)
							}
						}
						if name == "" && itemPath != "" {
							name = filepath.Base(itemPath)
						}
					} else if name == "" && strings.TrimSpace(it.Path) != "" {
						name = filepath.Base(cleanCloudDisplayPath(it.Path))
					}
					ext := ""
					if !it.IsDir {
						ext = strings.TrimPrefix(filepath.Ext(name), ".")
					}
					var modTS int64
					if !it.ModifiedAt.IsZero() {
						modTS = it.ModifiedAt.Unix()
					}
					if parentPathResolved && itemPath != "" && itemPath != "/" && s.deps.DB != nil {
						if fileID := strings.TrimSpace(it.FileID); fileID != "" {
							cacheRecs = append(cacheRecs, db.CloudFileCacheRecord{
								StorageSlug:  "gdrive",
								RemoteFileID: fileID,
								ParentCID:    it.ParentID,
								CloudPath:    itemPath,
								FileSize:     it.Size,
								IsDir:        it.IsDir,
								UpdatedAt:    now,
							})
						}
					}
					row := map[string]any{
						"storage":     "gdrive",
						"type":        kind,
						"path":        itemPath,
						"name":        name,
						"basename":    name,
						"extension":   ext,
						"fileid":      it.FileID,
						"size":        it.Size,
						"modify_time": modTS,
					}
					if it.IsShortcut {
						row["is_shortcut"] = true
						row["shortcut_id"] = it.ShortcutID
					}
					items = append(items, row)
				}
				s.flushCloudFileCacheBatch(ctx, "gdrive", cacheRecs)
				writeJSON(w, http.StatusOK, items)
				return
			}
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "实时读取 Google Drive 目录失败",
					"path", displayPath, "fileid", fid, "error", err.Error())
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取 Google Drive 目录失败: " + err.Error(), Data: []any{}})
			return
		}
		writeJSON(w, http.StatusOK, []any{})
		return
	}

	if storage == "u115" {
		ctx := r.Context()
		rawTrimPath := strings.TrimSpace(req.Path)
		displayPath := cleanCloudDisplayPath(req.Path)
		cid := strings.TrimSpace(req.FileID)
		if cid != "" {
			if _, err := strconv.ParseInt(cid, 10, 64); err != nil {
				cid = ""
			}
		}
		if cid == "" {
			if rawTrimPath == "" || rawTrimPath == "/" || rawTrimPath == "0" {
				cid = "0"
			} else if _, err := strconv.ParseInt(rawTrimPath, 10, 64); err == nil {
				cid = rawTrimPath
			} else if cached := s.lookupCloud115CachedNode(ctx, displayPath); cached != nil {
				cid = cached.RemoteFileID
			} else if s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) {
				pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, gErr := s.deps.Cloud115.GetItem(pCtx, displayPath)
				cancel()
				if gErr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
					cid = strings.TrimSpace(item.FileID)
				}
			}
		}

		// BUG-095：按 fileid 列 115 目录且未提供真实非根父路径时，先从本地缓存或云端 GetInfoByID 还原真实父路径；
		// 若无法还原真实父路径，严禁将错误拼成根路径 "/<child>" 写入 cloud_file_cache。
		parentPathResolved := cid == "0" || (rawTrimPath != "" && rawTrimPath != "/" && rawTrimPath != cid)
		if !parentPathResolved && cid != "" && cid != "0" {
			if s.deps.DB != nil {
				if pNode, cerr := s.deps.DB.GetCloudFileCacheByID(ctx, "u115", cid); cerr == nil && pNode != nil {
					if cp := cleanCloudDisplayPath(pNode.CloudPath); cp != "" && cp != "/" {
						displayPath = cp
						parentPathResolved = true
					}
				}
			}
			if !parentPathResolved && s.deps.Cloud115 != nil && s.deps.Cloud115.TreeStore() != nil {
				if tNode, terr := s.deps.Cloud115.TreeStore().GetByFileID(ctx, "u115", cid); terr == nil && tNode != nil {
					if cp := cleanCloudDisplayPath(tNode.CloudPath); cp != "" && cp != "/" {
						displayPath = cp
						parentPathResolved = true
					}
				}
			}
			if !parentPathResolved && s.deps.Cloud115 != nil && s.deps.Cloud115.HasOpenAPIChannel() {
				infoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				info, ierr := s.deps.Cloud115.GetInfoByID(infoCtx, domain.QoSP0Realtime, cid)
				cancel()
				if ierr == nil && info != nil {
					var segs []string
					for _, anc := range info.Paths {
						if anc.Name != "" && anc.FileID.String() != "0" {
							segs = append(segs, anc.Name)
						}
					}
					if strings.TrimSpace(info.FileName) != "" {
						segs = append(segs, strings.TrimSpace(info.FileName))
					}
					if len(segs) > 0 {
						displayPath = cleanCloudDisplayPath("/" + strings.Join(segs, "/"))
						parentPathResolved = true
						if s.deps.DB != nil {
							_ = s.deps.DB.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
								StorageSlug:  "u115",
								RemoteFileID: cid,
								CloudPath:    displayPath,
								IsDir:        true,
								UpdatedAt:    time.Now(),
							})
						}
					}
				}
			}
		}

		// 115 OpenAPI 或多端 Cookie 已授权时，直接实时拉取目录列表并回写本地 cloud_file_cache 缓存
		if s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) && cid != "" {
			listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			remoteItems, err := s.deps.Cloud115.ListDirLimited(listCtx, domain.QoSP0Realtime, cid, displayPath, 2000)
			cancel()
			if err == nil {
				items := make([]map[string]any, 0, len(remoteItems))
				var cacheRecs []db.CloudFileCacheRecord
				if parentPathResolved && s.deps.DB != nil && len(remoteItems) > 0 {
					cacheRecs = make([]db.CloudFileCacheRecord, 0, len(remoteItems))
				}
				now := time.Now().UTC()
				for _, it := range remoteItems {
					kind := "file"
					if it.IsDir {
						kind = "dir"
					}
					name := strings.TrimSpace(it.Name)
					itemPath := ""
					if parentPathResolved {
						itemPath = cleanCloudDisplayPath(it.Path)
						if name == "" {
							name = filepath.Base(itemPath)
						}
					} else if name == "" {
						name = filepath.Base(cleanCloudDisplayPath(it.Path))
					}
					ext := strings.TrimPrefix(strings.TrimSpace(it.Extension), ".")
					if !it.IsDir && ext == "" {
						ext = strings.TrimPrefix(filepath.Ext(name), ".")
					}
					if parentPathResolved && itemPath != "" && itemPath != "/" && s.deps.DB != nil {
						if fileID := strings.TrimSpace(it.FileID); fileID != "" {
							cacheRecs = append(cacheRecs, db.CloudFileCacheRecord{
								StorageSlug:  "u115",
								RemoteFileID: fileID,
								ParentCID:    cid,
								PickCode:     strings.TrimSpace(it.PickCode),
								CloudPath:    itemPath,
								SHA1:         strings.TrimSpace(it.SHA1),
								FileSize:     it.Size,
								IsDir:        it.IsDir,
								UpdatedAt:    now,
							})
						}
					}
					items = append(items, map[string]any{
						"storage":     "u115",
						"type":        kind,
						"path":        itemPath,
						"name":        name,
						"basename":    name,
						"extension":   ext,
						"fileid":      it.FileID,
						"pickcode":    it.PickCode,
						"size":        it.Size,
						"modify_time": it.ModifyTime,
					})
				}
				s.flushCloudFileCacheBatch(ctx, "u115", cacheRecs)
				writeJSON(w, http.StatusOK, items)
				return
			}
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeCloud115).WarnContext(ctx, "实时读取 115 目录失败，尝试回退本地缓存",
					"path", displayPath, "cid", cid, "error", err.Error())
			}
			// 远端异常时，若本地缓存有数据则降级返回缓存，否则返回可读错误
			if s.deps.DB != nil {
				if nodes, cErr := s.deps.DB.ListCloudFileCacheChildren(ctx, "u115", cid); cErr == nil && len(nodes) > 0 {
					items := make([]map[string]any, 0, len(nodes))
					for _, n := range nodes {
						kind := "file"
						if n.IsDir {
							kind = "dir"
						}
						itemPath := cleanCloudDisplayPath(n.CloudPath)
						name := filepath.Base(itemPath)
						items = append(items, map[string]any{
							"storage":     "u115",
							"type":        kind,
							"path":        itemPath,
							"name":        name,
							"basename":    name,
							"extension":   strings.TrimPrefix(filepath.Ext(name), "."),
							"fileid":      n.RemoteFileID,
							"pickcode":    n.PickCode,
							"size":        n.FileSize,
							"modify_time": n.UpdatedAt.Unix(),
						})
					}
					writeJSON(w, http.StatusOK, items)
					return
				}
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "读取 115 网盘目录失败: " + err.Error(), Data: []any{}})
			return
		}

		// 未配置 OpenAPI 或离线测试模式：回退读取本地 cloud_file_cache 缓存
		parent := cid
		if parent == "" {
			parent = displayPath
		}
		if s.deps.DB == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		nodes, err := s.deps.DB.ListCloudFileCacheChildren(ctx, "u115", parent)
		if err != nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		items := make([]map[string]any, 0, len(nodes))
		for _, n := range nodes {
			kind := "file"
			if n.IsDir {
				kind = "dir"
			}
			itemPath := cleanCloudDisplayPath(n.CloudPath)
			name := filepath.Base(itemPath)
			items = append(items, map[string]any{
				"storage":     "u115",
				"type":        kind,
				"path":        itemPath,
				"name":        name,
				"basename":    name,
				"extension":   strings.TrimPrefix(filepath.Ext(name), "."),
				"fileid":      n.RemoteFileID,
				"pickcode":    n.PickCode,
				"size":        n.FileSize,
				"modify_time": n.UpdatedAt.Unix(),
			})
		}
		writeJSON(w, http.StatusOK, items)
		return
	}

	// 单次请求内预编译保护路径与符号链接解析上下文，避免逐项重复解析配置目录与父目录祖先段
	pathGuard := domain.CompilePathGuard(s.localPathGuardOptions(true, false))
	target, status, msg := pathGuard.ValidateSafeLocalPath(req.Path)
	if status != 0 {
		writeDetailError(w, status, msg)
		return
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	sep := string(os.PathSeparator)
	targetPrefix := target
	if targetPrefix != sep && !strings.HasSuffix(targetPrefix, sep) {
		targetPrefix += sep
	}
	dirGuard := pathGuard.NewLocalDirPathGuard(target)
	out := make([]localStorageListItem, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		entryPath := targetPrefix + name
		isSymlink := e.Type()&os.ModeSymlink != 0
		var info os.FileInfo
		kind := "file"
		brokenSymlink := false
		if isSymlink {
			// BUG-179：对软链接使用受控目标解析读取真实大小、类型与修改时间，目标失效或越界时优雅回退
			if st, ok := dirGuard.InspectSymlinkEntry(entryPath); ok {
				info = st
				if st.IsDir() {
					kind = "dir"
				}
			} else {
				brokenSymlink = true
				info, _ = e.Info()
			}
		} else {
			info, _ = e.Info()
			if e.IsDir() {
				kind = "dir"
			}
		}
		var sz int64
		var mtime int64
		if info != nil {
			sz = info.Size()
			mtime = info.ModTime().Unix()
		}
		out = append(out, localStorageListItem{
			Storage:       "local",
			Type:          kind,
			Name:          name,
			Path:          entryPath,
			Basename:      name,
			Extension:     strings.TrimPrefix(filepath.Ext(name), "."),
			Size:          sz,
			ModifyTime:    mtime,
			IsSymlink:     isSymlink,
			BrokenSymlink: isSymlink && brokenSymlink,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) validateSafeLocalStoragePath(rawPath string, allowRootList bool, mustExist bool) (string, int, string) {
	return domain.ValidateSafeLocalPath(rawPath, s.localPathGuardOptions(allowRootList, mustExist))
}

func evalNearestExistingSymlinks(clean string) (string, error) {
	return domain.EvalNearestExistingSymlinks(clean)
}

// manualTransferPathGuardOptions 构造手动整理与重命名预览专用的本地路径护栏：
// 生产环境与完整装配环境（BuildApp 恒注入 DefaultStrmRoot）严格整目录封禁 ConfigDir、DBSQLitePath 与全部系统敏感路径；
// 仅在裸 api.NewServer 单测将 t.TempDir() 同时设为 ConfigDir 的独立临时夹具中豁免已知测试媒体子目录。
func (s *Server) manualTransferPathGuardOptions(mustExist bool) domain.PathGuardOptions {
	opts := s.localPathGuardOptions(false, mustExist)
	if s != nil && strings.TrimSpace(s.deps.DefaultStrmRoot) == "" && len(opts.ProtectedDirs) > 0 {
		cfgDir := filepath.Clean(strings.TrimSpace(opts.ProtectedDirs[0]))
		sysTmp := filepath.Clean(os.TempDir())
		if cfgDir != "" && !strings.EqualFold(filepath.ToSlash(cfgDir), "/config") &&
			!strings.EqualFold(filepath.Base(cfgDir), "config") &&
			domain.PathSameOrUnder(cfgDir, sysTmp) {
			for _, sub := range []string{"downloads", "Raw", "library", "default_lib", "custom_lib"} {
				opts.AllowedSubtrees = append(opts.AllowedSubtrees, filepath.Join(cfgDir, sub))
			}
		}
	}
	return opts
}

func (s *Server) validateManualLocalPath(rawPath string, mustExist bool, checkAncestor bool) (string, int, string) {
	opts := s.manualTransferPathGuardOptions(mustExist)
	clean, status, msg := domain.ValidateSafeLocalPath(rawPath, opts)
	if status != domain.PathStatusOK {
		return "", status, msg
	}
	if checkAncestor && domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", http.StatusForbidden, "禁止将受保护的系统或配置目录及其上级目录作为整理目标"
	}
	return clean, 0, ""
}

func isValidSingleEntryName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '\x00') {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return true
}

type storageMkdirRequest struct {
	Storage string  `json:"storage"`
	Path    string  `json:"path"`
	Name    *string `json:"name,omitempty"`
}

func (s *Server) handleStorageMkdir(w http.ResponseWriter, r *http.Request) {
	var req storageMkdirRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "参数无效")
		return
	}
	storage, okStorage := s.resolveAllowedStorageSlug(r.Context(), req.Storage, false)
	if !okStorage {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", strings.TrimSpace(req.Storage)))
		return
	}
	rawPath := strings.TrimSpace(req.Path)
	rawName := ""
	if req.Name != nil {
		rawName = strings.TrimSpace(*req.Name)
		if rawName == "" {
			writeDetailError(w, http.StatusBadRequest, "目录名称不能为空")
			return
		}
	}
	if rawName == "" && (rawPath == "" || rawPath == "/") {
		writeDetailError(w, http.StatusBadRequest, "目录名称不能为空")
		return
	}
	if hasDotDotSegment(rawPath) || hasDotDotSegment(rawName) {
		writeDetailError(w, http.StatusForbidden, "非法路径：禁止路径穿越")
		return
	}
	target := rawPath
	if rawName != "" {
		if !isValidSingleEntryName(rawName) {
			writeDetailError(w, http.StatusForbidden, "非法目录名")
			return
		}
		target = filepath.Join(rawPath, rawName)
	}
	if storage == "u139" {
		if target == "" {
			writeDetailError(w, http.StatusBadRequest, "非法目录路径")
			return
		}
		if s.deps.Cloud139 == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "移动云盘客户端未初始化"})
			return
		}
		if _, err := s.deps.Cloud139.EnsureFolder(r.Context(), target); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "移动云盘目录创建成功"})
		return
	}
	if storage == "guangya" {
		if target == "" {
			writeDetailError(w, http.StatusBadRequest, "非法目录路径")
			return
		}
		if s.deps.CloudGuangya == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "光鸭云盘客户端未初始化"})
			return
		}
		if _, err := s.deps.CloudGuangya.EnsureFolder(r.Context(), target); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "光鸭云盘目录创建成功"})
		return
	}
	if storage == "gdrive" {
		if target == "" {
			writeDetailError(w, http.StatusBadRequest, "非法目录路径")
			return
		}
		if s.deps.CloudGDrive == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "Google Drive 客户端未初始化"})
			return
		}
		if _, err := s.deps.CloudGDrive.EnsureFolder(r.Context(), target); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "Google Drive 目录创建成功"})
		return
	}
	if storage == "u115" {
		if target == "" {
			writeDetailError(w, http.StatusBadRequest, "非法目录路径")
			return
		}
		if s.deps.Cloud115 == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
			return
		}
		if _, err := s.deps.Cloud115.EnsureFolder(r.Context(), target); err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "115 目录创建成功"})
		return
	}
	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken && storage == "local" {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "mkdir",
			Storage:    storage,
			Total:      1,
			Failed:     1,
			TargetPath: target,
			Warn:       true,
			Reason:     "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139/guangya/gdrive），禁止对本地存储执行创建目录操作")
		return
	}
	safeTarget, status, msg := s.validateSafeLocalStoragePath(target, false, false)
	if status != 0 {
		writeDetailError(w, status, msg)
		return
	}
	if rawName == "" {
		if _, err := os.Stat(safeTarget); err == nil {
			writeDetailError(w, http.StatusBadRequest, "目录名称不能为空")
			return
		}
	}
	if err := os.MkdirAll(safeTarget, 0o755); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleStorageDelete(w http.ResponseWriter, r *http.Request) {
	s.handleStorageDeleteOps(w, r)
}

// internalMemoryResponseWriter 轻量内存 http.ResponseWriter，供服务端内部复用 HTTP 业务编排入口（零依赖 httptest）。
type internalMemoryResponseWriter struct {
	header http.Header
	code   int
	buf    bytes.Buffer
}

func (w *internalMemoryResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *internalMemoryResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.buf.Write(p)
}

func (w *internalMemoryResponseWriter) WriteHeader(statusCode int) {
	if w.code == 0 {
		w.code = statusCode
	}
}

// RetryTransferHistoryByID 按整理历史主键重新触发单条整理（复用 handleTransferManual 完整路径守卫、识别、上传与旧失败记录清理逻辑）。
func (s *Server) RetryTransferHistoryByID(ctx context.Context, historyID int64) (string, error) {
	if s == nil || s.deps.DB == nil {
		return "", errors.New("服务未就绪")
	}
	if historyID <= 0 {
		return "", errors.New("无效的整理历史 ID")
	}
	rec, err := s.deps.DB.GetTransferHistoryByID(ctx, historyID)
	if err != nil {
		return "", fmt.Errorf("查询整理历史失败: %w", err)
	}
	if rec == nil {
		return "", fmt.Errorf("未找到整理历史 #%d", historyID)
	}
	if rec.Status {
		return fmt.Sprintf("#%d（%s）已整理成功，无需重试", rec.ID, strings.TrimSpace(rec.Title)), nil
	}
	if strings.TrimSpace(rec.Src) == "" {
		return "", fmt.Errorf("整理历史 #%d 缺少源文件路径", historyID)
	}

	retryMode := strings.TrimSpace(rec.Mode)
	if strings.EqualFold(retryMode, "organize") {
		if IsSupportedCloudStorage(rec.SrcStorage) && IsSupportedCloudStorage(rec.DestStorage) {
			retryMode = string(chain.TransferModeCloud115Move)
		} else {
			retryMode = ""
		}
	}

	payload := map[string]any{
		"src":            rec.Src,
		"src_storage":    rec.SrcStorage,
		"target_storage": rec.DestStorage,
		"transfer_type":  retryMode,
		"type_name":      rec.Type,
		"tmdbid":         rec.TMDBID,
		"download_hash":  rec.DownloadHash,
		"logid":          rec.ID,
		"reorganize":    true,
		"background":    true,
	}
	if sn, ok := parseSingleSeasonNumber(rec.Seasons); ok {
		payload["season"] = sn
	}
	if eps := parseEpisodeListFromText(rec.Episodes); len(eps) > 0 {
		payload["episodes"] = eps
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/transfer/manual", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	rw := &internalMemoryResponseWriter{}
	s.handleManualTransfer(rw, req)

	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	_ = json.Unmarshal(rw.buf.Bytes(), &resp)
	if rw.code >= 400 || !resp.Success {
		errMsg := strings.TrimSpace(resp.Message)
		if errMsg == "" {
			errMsg = strings.TrimSpace(resp.Detail)
		}
		if errMsg == "" {
			errMsg = fmt.Sprintf("触发重试失败 (HTTP %d)", rw.code)
		}
		return "", errors.New(errMsg)
	}
	label := strings.TrimSpace(rec.Title)
	if label == "" {
		label = filepath.Base(rec.Src)
	}
	return fmt.Sprintf("已重新入队整理 #%d（%s）", rec.ID, label), nil
}

func parseSingleSeasonNumber(raw string) (int, bool) {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(strings.ToUpper(raw), "SEASON"), "S"))
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 100 {
		return 0, false
	}
	return n, true
}

func parseEpisodeListFromText(raw string) []int {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return nil
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	})
	var out []int
	for _, p := range parts {
		p = strings.TrimPrefix(strings.TrimSpace(p), "E")
		if dash := strings.IndexByte(p, '-'); dash > 0 {
			a, err1 := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(p[:dash]), "E"))
			b, err2 := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(p[dash+1:]), "E"))
			if err1 == nil && err2 == nil && a > 0 && b >= a && b-a <= 200 {
				for ep := a; ep <= b; ep++ {
					out = append(out, ep)
				}
			}
			continue
		}
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

func (s *Server) handleStorageRename(w http.ResponseWriter, r *http.Request) {
	s.handleStorageRenameOps(w, r)
}

func (s *Server) lookupConfiguredStorageType(ctx context.Context, rawName string) (string, bool) {
	if s == nil || s.deps.DB == nil || strings.TrimSpace(rawName) == "" {
		return "", false
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "Storages")
	if err != nil || !ok || raw == nil {
		return "", false
	}
	arr, isArr := raw.([]any)
	if !isArr {
		return "", false
	}
	for _, item := range arr {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		stName := strings.TrimSpace(fmt.Sprint(m["name"]))
		stType := strings.TrimSpace(fmt.Sprint(m["type"]))
		if strings.EqualFold(stName, rawName) || strings.EqualFold(stType, rawName) {
			if stType != "" && stType != "<nil>" {
				return strings.ToLower(stType), true
			}
			return strings.ToLower(rawName), true
		}
	}
	return "", false
}

func (s *Server) handleStorageUsage(w http.ResponseWriter, r *http.Request) {
	rawName := strings.TrimSpace(r.PathValue("name"))
	lowRaw := strings.ToLower(rawName)
	var name string
	switch lowRaw {
	case "", "local":
		name = "local"
	case "u115", "115":
		name = "u115"
	case "u139", "139", "139yun", "cloud139", "mobile139":
		name = "u139"
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		name = "guangya"
	case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
		name = "gdrive"
	default:
		cfgType, exists := s.lookupConfiguredStorageType(r.Context(), rawName)
		if !exists {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"detail":     "存储实例不存在",
				"configured": false,
			})
			return
		}
		switch cfgType {
		case "local":
			name = "local"
		case "u115", "115":
			name = "u115"
		case "u139", "139", "139yun", "cloud139", "mobile139":
			name = "u139"
		case "guangya", "guangyapan", "uguangya", "gyp", "gy":
			name = "guangya"
		case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
			name = "gdrive"
		default:
			writeJSON(w, http.StatusOK, map[string]any{"total": 0, "available": 0, "used": 0, "configured": true})
			return
		}
	}
	if name == "gdrive" {
		if s.deps.CloudGDrive != nil && s.deps.CloudGDrive.HasAuth() {
			uCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			info, err := s.deps.CloudGDrive.QuotaCached(uCtx)
			cancel()
			if err == nil && info != nil {
				snap := s.deps.CloudGDrive.SnapshotCredential()
				email := info.UserEmail
				if email == "" {
					email = snap.UserEmail
				}
				uname := info.UserDisplayName
				if uname == "" {
					uname = snap.UserDisplayName
				}
				totalFmt := "无限制"
				remainFmt := "无限制"
				if !info.Unlimited && info.TotalBytes > 0 {
					totalFmt = formatGuangyaBytes(info.TotalBytes)
					remainFmt = formatGuangyaBytes(info.FreeBytes)
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"configured":        true,
					"total":             info.TotalBytes,
					"available":         info.FreeBytes,
					"used":              info.UsedBytes,
					"unlimited":         info.Unlimited,
					"total_format":      totalFmt,
					"used_format":       formatGuangyaBytes(info.UsedBytes),
					"remain_format":     remainFmt,
					"user_name":         uname,
					"user_email_masked": cloudgdrive.MaskEmail(email),
					"auth_mode":         snap.NormalizedAuthMode(),
					"drive_name":        snap.DriveName,
					"updated_at":        snap.UpdatedAt,
				})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"total": 0, "available": 0, "used": 0, "configured": false})
		return
	}
	if name == "guangya" {
		if s.deps.CloudGuangya != nil && s.deps.CloudGuangya.HasAuth() {
			uCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			info, err := s.deps.CloudGuangya.Quota(uCtx)
			cancel()
			if err == nil && info != nil {
				snap := s.deps.CloudGuangya.SnapshotCredential()
				uid := info.UserID
				if uid == "" {
					uid = snap.UserID
				}
				uname := info.UserName
				if uname == "" {
					uname = snap.UserName
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"configured":     true,
					"total":          info.TotalBytes,
					"available":      info.FreeBytes,
					"used":           info.UsedBytes,
					"total_format":   formatGuangyaBytes(info.TotalBytes),
					"used_format":    formatGuangyaBytes(info.UsedBytes),
					"remain_format":  formatGuangyaBytes(info.FreeBytes),
					"user_name":      uname,
					"user_id_masked": cloudguangya.MaskUserID(uid),
					"updated_at":     snap.UpdatedAt,
				})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"total": 0, "available": 0, "used": 0, "configured": false})
		return
	}
	if name == "u139" {
		if s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
			uCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			info, err := s.deps.Cloud139.Quota(uCtx)
			cancel()
			if err == nil && info != nil {
				writeJSON(w, http.StatusOK, map[string]any{
					"configured":      true,
					"total":           info.Total,
					"available":       info.Available,
					"used":            info.Used,
					"total_format":    info.TotalFormat,
					"used_format":     info.UsedFormat,
					"remain_format":   info.RemainFormat,
					"user_name":       info.PhoneMasked,
					"phone_masked":    info.PhoneMasked,
					"mode":            string(info.Mode),
					"api_host":        info.APIHost,
					"expires_at":      info.ExpiresAt,
					"expires_in_days": info.ExpiresInDays,
				})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"total": 0, "available": 0, "used": 0, "configured": false})
		return
	}
	if name == "u115" {
		if s.deps.Cloud115 != nil {
			hasOpenAPI := s.deps.Cloud115.HasOpenAPIChannel()
			hasCookie := s.deps.Cloud115.HasCookieChannel()
			cookieAuth := s.deps.Cloud115.CookieAuthStatus()
			cookieExpired := hasCookie && cookieAuth.Expired
			hasHealthyCookie := s.deps.Cloud115.HasHealthyCookieChannel()
			activeCh := s.deps.Cloud115.ActiveChannelLabel()
			if hasOpenAPI {
				uCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
				info, err := s.deps.Cloud115.AccountInfo(uCtx)
				cancel()
				if err == nil && info != nil {
					writeJSON(w, http.StatusOK, map[string]any{
						"configured":        true,
						"total":             info.Total,
						"available":         info.Available,
						"used":              info.Used,
						"total_format":      info.TotalFormat,
						"used_format":       info.UsedFormat,
						"remain_format":     info.RemainFormat,
						"user_id":           info.UserID,
						"user_name":         info.UserName,
						"avatar":            info.Avatar,
						"vip_level":         info.VIPLevel,
						"vip_expire":        info.VIPExpire,
						"active_channel":    activeCh,
						"has_openapi":       hasOpenAPI,
						"has_cookie":        hasCookie,
						"cookie_healthy":    hasHealthyCookie,
						"cookie_ready":      hasHealthyCookie,
						"cookie_expired":    cookieExpired,
						"cookie_auth_error": cookieAuth.Error,
					})
					return
				}
			}
			if hasCookie {
				writeJSON(w, http.StatusOK, map[string]any{
					"configured":        true,
					"total":             0,
					"available":         0,
					"used":              0,
					"active_channel":    activeCh,
					"has_openapi":       false,
					"has_cookie":        true,
					"cookie_healthy":    hasHealthyCookie,
					"cookie_ready":      hasHealthyCookie,
					"cookie_expired":    cookieExpired,
					"cookie_auth_error": cookieAuth.Error,
				})
				return
			}
		}
		// 严禁把宿主机本地根磁盘容量伪装成 115 云盘容量
		writeJSON(w, http.StatusOK, map[string]any{"total": 0, "available": 0, "used": 0, "configured": false})
		return
	}
	total, used, avail := s.resolveLocalStorageUsage(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"total": total, "available": avail, "used": used, "configured": true})
}

func (s *Server) resolveMediaServerClientForPlay(server string) mediaserver.ServerClient {
	if s.deps.MediaServer == nil {
		return nil
	}
	if cli, cerr := s.deps.MediaServer.GetClient(server); cerr == nil && cli != nil {
		return cli
	}
	var first mediaserver.ServerClient
	for _, candidate := range s.deps.MediaServer.ListNames() {
		c, err2 := s.deps.MediaServer.GetClient(candidate)
		if err2 != nil || c == nil {
			continue
		}
		if server == "" || strings.EqualFold(c.Config().Type, server) {
			return c
		}
		if first == nil {
			first = c
		}
	}
	return first
}

func (s *Server) resolveMediaServerPlayURL(server, itemID string) (playURL string, serverType string) {
	if s.deps.MediaServer == nil || strings.TrimSpace(itemID) == "" {
		return "", ""
	}
	cli := s.resolveMediaServerClientForPlay(server)
	if cli != nil {
		serverType = cli.Config().Type
		switch c := cli.(type) {
		case *mediaserver.EmbyJellyfinClient:
			playURL = c.BuildPlayURL(itemID)
		case *mediaserver.UgreenClient:
			playURL = c.BuildPlayURL(itemID)
		}
	}
	return playURL, serverType
}

func (s *Server) handleMediaServerPlayURL(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	itemID := strings.TrimSpace(r.PathValue("itemid"))
	server := strings.TrimSpace(r.URL.Query().Get("server"))
	if itemID == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少媒体条目 ID")
		return
	}
	if _, err := mediaserver.SanitizeItemID(itemID); err != nil {
		writeDetailError(w, http.StatusBadRequest, "非法的媒体条目 ID")
		return
	}
	if strings.HasPrefix(itemID, "-") {
		writeDetailError(w, http.StatusNotFound, "媒体条目不存在")
		return
	}

	verified := false
	resolvedServer := server
	if s.deps.DB != nil {
		var dbServer string
		var qErr error
		if server != "" {
			qErr = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,'') FROM mediaserveritem WHERE item_id = ? AND LOWER(COALESCE(server,'')) = LOWER(?) LIMIT 1`, itemID, server).Scan(&dbServer)
		} else {
			qErr = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,'') FROM mediaserveritem WHERE item_id = ? LIMIT 1`, itemID).Scan(&dbServer)
		}
		if qErr == nil {
			verified = true
			if resolvedServer == "" && dbServer != "" {
				resolvedServer = dbServer
			}
		}
	}

	if !verified && s.deps.MediaServer != nil {
		var candidates []mediaserver.ServerClient
		if resolvedServer != "" {
			if cli, cerr := s.deps.MediaServer.GetClient(resolvedServer); cerr == nil && cli != nil {
				candidates = append(candidates, cli)
			}
		}
		if len(candidates) == 0 {
			for _, n := range s.deps.MediaServer.ListNames() {
				c, err2 := s.deps.MediaServer.GetClient(n)
				if err2 != nil || c == nil {
					continue
				}
				if resolvedServer == "" || strings.EqualFold(c.Config().Type, resolvedServer) {
					candidates = append(candidates, c)
				}
			}
		}
		for _, cli := range candidates {
			if ej, ok := cli.(*mediaserver.EmbyJellyfinClient); ok {
				if okExists, _ := ej.ItemExists(ctx, itemID); okExists {
					verified = true
					resolvedServer = cli.Config().Name
					break
				}
				continue
			}
			if meta, gErr := cli.GetItemMeta(ctx, itemID); gErr == nil && meta != nil && strings.TrimSpace(meta.ItemID) != "" {
				verified = true
				resolvedServer = cli.Config().Name
				break
			}
		}
	}

	if !verified {
		writeDetailError(w, http.StatusNotFound, "媒体条目不存在")
		return
	}

	playURL, serverType := s.resolveMediaServerPlayURL(resolvedServer, itemID)
	cliForPlay := s.resolveMediaServerClientForPlay(resolvedServer)
	if playURL == "" {
		if plexCli := s.resolvePlexClientByName(resolvedServer); plexCli != nil {
			playURL = plexCli.BuildPlayURL(ctx, itemID)
			serverType = plexCli.Config().Type
			cliForPlay = plexCli
		}
	}
	if playURL == "" {
		writeDetailError(w, http.StatusNotFound, "未找到可用的媒体服务器播放地址")
		return
	}
	isAdmin := isSuperuserRequest(r)
	safePlayURL := sanitizeMediaServerLinkForUser(cliForPlay, playURL, isAdmin)
	data := map[string]any{
		"server_type": serverType,
	}
	if safePlayURL != "" {
		data["url"] = safePlayURL
		data["play_url"] = safePlayURL
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    data,
	})
}

func (s *Server) resolvePlexClientByName(server string) *mediaserver.PlexClient {
	if s.deps.MediaServer == nil {
		return nil
	}
	if cli, err := s.deps.MediaServer.GetClient(server); err == nil && cli != nil {
		if p, ok := cli.(*mediaserver.PlexClient); ok {
			return p
		}
	}
	for _, n := range s.deps.MediaServer.ListNames() {
		if c, err := s.deps.MediaServer.GetClient(n); err == nil && c != nil {
			if p, ok := c.(*mediaserver.PlexClient); ok {
				if server == "" || strings.EqualFold(c.Config().Type, server) {
					return p
				}
			}
		}
	}
	return nil
}

func (s *Server) upsertLiveMediaServerItems(ctx context.Context, items []mediaserver.MediaItem) {
	if s == nil || s.deps.DB == nil || len(items) == 0 {
		return
	}
	rows := make([]db.MediaServerItemRow, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.ItemID) == "" {
			continue
		}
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
		})
	}
	if len(rows) > 0 {
		_ = s.deps.DB.UpsertMediaServerItems(ctx, rows)
		if s.deps.MediaServer != nil {
			s.deps.MediaServer.InvalidatePresenceCache()
		}
	}
}

// ==================== /api/v1/mediaserver/* ====================

type mediaExistsQuery struct {
	TMDBID    int
	IMDBID    string
	Title     string
	Year      string
	MediaType domain.MediaType
	ItemTypes []string
}

type mediaExistsHit struct {
	Server string
	ItemID string
	Path   string
	Found  bool
}

type localMediaServerSnapshotRow struct {
	Server   string
	ItemID   string
	ItemType string
	Title    string
	Year     string
	TMDBID   int
	Path     string
}

func normalizeMediaExistsQuery(tmdbID int, imdbID, title, year, rawMType, rawType string) mediaExistsQuery {
	mtype := domain.NormalizeMediaType(rawMType)
	if mtype == domain.MediaTypeUnknown {
		mtype = domain.NormalizeMediaType(rawType)
	}
	var itemTypes []string
	switch mtype {
	case domain.MediaTypeMovie:
		itemTypes = []string{"Movie", "电影"}
	case domain.MediaTypeTV:
		itemTypes = []string{"Series", "电视剧"}
	}
	if tmdbID < 0 {
		tmdbID = 0
	}
	return mediaExistsQuery{
		TMDBID:    tmdbID,
		IMDBID:    strings.TrimSpace(imdbID),
		Title:     strings.TrimSpace(title),
		Year:      strings.TrimSpace(year),
		MediaType: mtype,
		ItemTypes: itemTypes,
	}
}

func (q mediaExistsQuery) dedupKey() string {
	return fmt.Sprintf("%s|%d|%s|%s|%s",
		q.MediaType,
		q.TMDBID,
		strings.ToLower(q.IMDBID),
		strings.ToLower(q.Title),
		q.Year,
	)
}

func matchesMediaItemType(itemType string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	t := strings.TrimSpace(itemType)
	for _, a := range allowed {
		if t == a {
			return true
		}
	}
	return false
}

func (s *Server) lookupLocalMediaServerExists(ctx context.Context, q mediaExistsQuery) mediaExistsHit {
	if s == nil || s.deps.DB == nil || (q.TMDBID <= 0 && q.Title == "") {
		return mediaExistsHit{}
	}
	var server, itemID, itemPath string
	var err error
	if q.TMDBID > 0 {
		if len(q.ItemTypes) == 2 {
			// 调用方显式指定媒体类型时严格隔离 item_type，禁止回退宽泛查询导致同 TMDB ID 电影/剧集串台
			err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE tmdbid = ? AND item_type IN (?, ?) LIMIT 1`, q.TMDBID, q.ItemTypes[0], q.ItemTypes[1]).Scan(&server, &itemID, &itemPath)
		} else {
			err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE tmdbid = ? LIMIT 1`, q.TMDBID).Scan(&server, &itemID, &itemPath)
		}
		if err == nil && itemID != "" {
			return mediaExistsHit{Server: server, ItemID: itemID, Path: itemPath, Found: true}
		}
		// 若本地快照存在尚未刮削 TMDBID（tmdbid=0/NULL）的同片名同年份条目，直接命中本地避免无谓回源
		if q.Title != "" {
			if len(q.ItemTypes) == 2 {
				if q.Year != "" {
					err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE COALESCE(tmdbid,0) = 0 AND title = ? AND year = ? AND item_type IN (?, ?) LIMIT 1`, q.Title, q.Year, q.ItemTypes[0], q.ItemTypes[1]).Scan(&server, &itemID, &itemPath)
				} else {
					err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE COALESCE(tmdbid,0) = 0 AND title = ? AND item_type IN (?, ?) LIMIT 1`, q.Title, q.ItemTypes[0], q.ItemTypes[1]).Scan(&server, &itemID, &itemPath)
				}
			} else {
				if q.Year != "" {
					err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE COALESCE(tmdbid,0) = 0 AND title = ? AND year = ? LIMIT 1`, q.Title, q.Year).Scan(&server, &itemID, &itemPath)
				} else {
					err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE COALESCE(tmdbid,0) = 0 AND title = ? LIMIT 1`, q.Title).Scan(&server, &itemID, &itemPath)
				}
			}
			if err == nil && itemID != "" {
				return mediaExistsHit{Server: server, ItemID: itemID, Path: itemPath, Found: true}
			}
		}
		return mediaExistsHit{}
	}
	// BUG-146：当调用方显式指定 year 且未命中时，严禁退化为仅按 title 模糊匹配导致同名异年影片误报已入库
	if len(q.ItemTypes) == 2 {
		if q.Year != "" {
			err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? AND year = ? AND item_type IN (?, ?) LIMIT 1`, q.Title, q.Year, q.ItemTypes[0], q.ItemTypes[1]).Scan(&server, &itemID, &itemPath)
		} else {
			err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? AND item_type IN (?, ?) LIMIT 1`, q.Title, q.ItemTypes[0], q.ItemTypes[1]).Scan(&server, &itemID, &itemPath)
		}
	} else {
		if q.Year != "" {
			err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? AND year = ? LIMIT 1`, q.Title, q.Year).Scan(&server, &itemID, &itemPath)
		} else {
			err = s.deps.DB.QueryRow(ctx, `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(path,'') FROM mediaserveritem WHERE title = ? LIMIT 1`, q.Title).Scan(&server, &itemID, &itemPath)
		}
	}
	if err == nil && itemID != "" {
		return mediaExistsHit{Server: server, ItemID: itemID, Path: itemPath, Found: true}
	}
	return mediaExistsHit{}
}

func (s *Server) lookupLocalMediaServerExistsBatch(ctx context.Context, queries map[string]mediaExistsQuery) map[string]mediaExistsHit {
	hits := make(map[string]mediaExistsHit, len(queries))
	if s == nil || s.deps.DB == nil || len(queries) == 0 {
		return hits
	}

	tmdbSeen := make(map[int]struct{})
	tmdbIDs := make([]int, 0, len(queries))
	for _, q := range queries {
		if q.TMDBID > 0 {
			if _, ok := tmdbSeen[q.TMDBID]; !ok {
				tmdbSeen[q.TMDBID] = struct{}{}
				tmdbIDs = append(tmdbIDs, q.TMDBID)
			}
		}
	}

	byTMDB := make(map[int][]localMediaServerSnapshotRow, len(tmdbIDs))
	if len(tmdbIDs) > 0 {
		placeholders := make([]string, len(tmdbIDs))
		args := make([]any, len(tmdbIDs))
		for i, id := range tmdbIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		if rows, err := s.deps.DB.Query(ctx,
			`SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(item_type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0), COALESCE(path,'') FROM mediaserveritem WHERE tmdbid IN (`+strings.Join(placeholders, ",")+`)`,
			args...,
		); err == nil {
			for rows.Next() {
				var row localMediaServerSnapshotRow
				if rows.Scan(&row.Server, &row.ItemID, &row.ItemType, &row.Title, &row.Year, &row.TMDBID, &row.Path) == nil && row.ItemID != "" {
					byTMDB[row.TMDBID] = append(byTMDB[row.TMDBID], row)
				}
			}
			_ = rows.Close()
		}
	}

	// 先匹配 TMDB ID；未命中且携带 title 的条目再收集批量按 title 查询
	titleSeen := make(map[string]struct{})
	titles := make([]string, 0)
	for key, q := range queries {
		if q.TMDBID > 0 {
			matched := false
			for _, row := range byTMDB[q.TMDBID] {
				if matchesMediaItemType(row.ItemType, q.ItemTypes) {
					hits[key] = mediaExistsHit{Server: row.Server, ItemID: row.ItemID, Path: row.Path, Found: true}
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}
		if q.Title != "" {
			if _, ok := titleSeen[q.Title]; !ok {
				titleSeen[q.Title] = struct{}{}
				titles = append(titles, q.Title)
			}
		}
	}

	if len(titles) == 0 {
		return hits
	}
	byTitle := make(map[string][]localMediaServerSnapshotRow, len(titles))
	placeholders := make([]string, len(titles))
	args := make([]any, len(titles))
	for i, t := range titles {
		placeholders[i] = "?"
		args[i] = t
	}
	if rows, err := s.deps.DB.Query(ctx,
		`SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(item_type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0), COALESCE(path,'') FROM mediaserveritem WHERE title IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	); err == nil {
		for rows.Next() {
			var row localMediaServerSnapshotRow
			if rows.Scan(&row.Server, &row.ItemID, &row.ItemType, &row.Title, &row.Year, &row.TMDBID, &row.Path) == nil && row.ItemID != "" {
				byTitle[row.Title] = append(byTitle[row.Title], row)
			}
		}
		_ = rows.Close()
	}

	for key, q := range queries {
		if hits[key].Found || q.Title == "" {
			continue
		}
		for _, row := range byTitle[q.Title] {
			// 带 TMDBID 的查询仅允许匹配本地无 TMDBID 的未刮削条目，防止同名异片串台
			if q.TMDBID > 0 && row.TMDBID > 0 {
				continue
			}
			if !matchesMediaItemType(row.ItemType, q.ItemTypes) {
				continue
			}
			if q.Year != "" && strings.TrimSpace(row.Year) != q.Year {
				continue
			}
			hits[key] = mediaExistsHit{Server: row.Server, ItemID: row.ItemID, Path: row.Path, Found: true}
			break
		}
	}
	return hits
}

func (s *Server) probeMediaServerExistsLive(ctx context.Context, q mediaExistsQuery) mediaExistsHit {
	if s == nil || s.deps.MediaServer == nil || (q.TMDBID <= 0 && q.Title == "") {
		return mediaExistsHit{}
	}
	var probeTypes []domain.MediaType
	if q.MediaType == domain.MediaTypeMovie || q.MediaType == domain.MediaTypeTV {
		probeTypes = []domain.MediaType{q.MediaType}
	} else {
		probeTypes = []domain.MediaType{domain.MediaTypeMovie, domain.MediaTypeTV}
	}
	for _, pt := range probeTypes {
		probeTitle := q.Title
		probeYear := q.Year
		probeIMDB := q.IMDBID
		pres := s.deps.MediaServer.FindMediaPresence(ctx, pt, q.TMDBID, probeIMDB, probeTitle, probeYear)
		if len(pres.MatchedItems) == 0 && q.TMDBID > 0 && probeTitle == "" && s.deps.Metadata != nil {
			if res, derr := s.deps.Metadata.Scrape(ctx, metadata.ScrapeQuery{TMDBID: q.TMDBID, MediaType: pt}); derr == nil && res != nil && res.Media != nil && strings.TrimSpace(res.Media.Title) != "" {
				probeTitle = strings.TrimSpace(res.Media.Title)
				if probeYear == "" {
					probeYear = strings.TrimSpace(res.Media.Year)
				}
				if probeIMDB == "" {
					probeIMDB = strings.TrimSpace(res.Media.IMDBID)
				}
				pres = s.deps.MediaServer.FindMediaPresence(ctx, pt, q.TMDBID, probeIMDB, probeTitle, probeYear)
			}
		}
		if len(pres.MatchedItems) > 0 {
			var matched []mediaserver.MediaItem
			for _, cand := range pres.MatchedItems {
				if q.Year != "" && strings.TrimSpace(cand.Year) != q.Year {
					continue
				}
				matched = append(matched, cand)
			}
			if len(matched) > 0 {
				s.upsertLiveMediaServerItems(ctx, matched)
				hit := matched[0]
				return mediaExistsHit{
					Server: hit.Server,
					ItemID: hit.ItemID,
					Path:   hit.Path,
					Found:  true,
				}
			}
		}
	}
	return mediaExistsHit{}
}

func (s *Server) formatMediaServerExistsItem(hit mediaExistsHit, isAdmin bool) map[string]any {
	if !hit.Found || hit.ItemID == "" {
		return nil
	}
	playURL, serverType := s.resolveMediaServerPlayURL(hit.Server, hit.ItemID)
	safePlayURL := sanitizeMediaServerLinkForUser(s.resolveMediaServerClientForPlay(hit.Server), playURL, isAdmin)
	itemObj := map[string]any{
		"id":          hit.ItemID,
		"server":      hit.Server,
		"server_type": serverType,
	}
	if isAdmin {
		itemObj["path"] = hit.Path
	}
	if safePlayURL != "" {
		itemObj["play_url"] = safePlayURL
		itemObj["link"] = safePlayURL
	}
	return itemObj
}

func (s *Server) handleMediaServerExists(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := normalizeMediaExistsQuery(
		parseIntQuery(r, "tmdbid", 0),
		r.URL.Query().Get("imdbid"),
		r.URL.Query().Get("title"),
		r.URL.Query().Get("year"),
		r.URL.Query().Get("mtype"),
		r.URL.Query().Get("type"),
	)

	hit := s.lookupLocalMediaServerExists(ctx, q)
	if !hit.Found {
		// 本地快照尚未命中时实时回源各在线媒体服务器查重（底层自动合并跨请求在途查询并短时缓存明确未收录结果），命中后立即回填 mediaserveritem 快照
		hit = s.probeMediaServerExistsLive(ctx, q)
		if !hit.Found {
			writeJSON(w, http.StatusOK, map[string]any{"item": nil})
			return
		}
	}
	isAdmin := isSuperuserRequest(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"item": s.formatMediaServerExistsItem(hit, isAdmin),
	})
}

const (
	maxMediaServerExistsBatchItems = 100
	mediaServerExistsBatchWorkers  = 4
)

func (s *Server) handleMediaServerExistsBatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Items []struct {
			Key    string `json:"key"`
			TMDBID int    `json:"tmdbid"`
			IMDBID string `json:"imdbid"`
			Title  string `json:"title"`
			Year   string `json:"year"`
			MType  string `json:"mtype"`
			Type   string `json:"type"`
		} `json:"items"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "批量查重参数无效")
		return
	}
	if len(req.Items) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		return
	}
	if len(req.Items) > maxMediaServerExistsBatchItems {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("单次批量查重最多支持 %d 条", maxMediaServerExistsBatchItems))
		return
	}

	// 1. 规范化并按媒体身份批内去重
	itemDedupKeys := make([]string, len(req.Items))
	uniqueQueries := make(map[string]mediaExistsQuery, len(req.Items))
	for i, it := range req.Items {
		q := normalizeMediaExistsQuery(it.TMDBID, it.IMDBID, it.Title, it.Year, it.MType, it.Type)
		if q.TMDBID <= 0 && q.Title == "" {
			continue
		}
		dk := q.dedupKey()
		itemDedupKeys[i] = dk
		if _, exists := uniqueQueries[dk]; !exists {
			uniqueQueries[dk] = q
		}
	}

	// 2. 先批量查询本地 mediaserveritem 快照，命中的直接返回零回源
	hits := s.lookupLocalMediaServerExistsBatch(ctx, uniqueQueries)

	// 3. 仅对本地未命中的去重条目，按有界并发触发实时回源（底层自动跨请求 Singleflight + 明确未收录负缓存）
	if s.deps.MediaServer != nil {
		var missedKeys []string
		for dk := range uniqueQueries {
			if !hits[dk].Found {
				missedKeys = append(missedKeys, dk)
			}
		}
		if len(missedKeys) > 0 {
			workers := mediaServerExistsBatchWorkers
			if len(missedKeys) < workers {
				workers = len(missedKeys)
			}
			ch := make(chan string, len(missedKeys))
			for _, dk := range missedKeys {
				ch <- dk
			}
			close(ch)
			var (
				mu sync.Mutex
				wg sync.WaitGroup
			)
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for dk := range ch {
						if ctx.Err() != nil {
							return
						}
						h := s.probeMediaServerExistsLive(ctx, uniqueQueries[dk])
						if h.Found {
							mu.Lock()
							hits[dk] = h
							mu.Unlock()
						}
					}
				}()
			}
			wg.Wait()
		}
	}

	// 4. 严格按当前请求用户角色独立渲染并脱敏返回（确保普通用户绝不泄露 path 或内网 play_url/serverId）
	isAdmin := isSuperuserRequest(r)
	out := make([]map[string]any, len(req.Items))
	for i, it := range req.Items {
		var itemObj map[string]any
		if dk := itemDedupKeys[i]; dk != "" {
			itemObj = s.formatMediaServerExistsItem(hits[dk], isAdmin)
		}
		out[i] = map[string]any{
			"key":  strings.TrimSpace(it.Key),
			"item": itemObj,
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": out,
	})
}

func (s *Server) formatMediaServerLatestCard(ctx context.Context, srv, id, tp, title, year string, tmdbid int, isAdmin bool) map[string]any {
	item := map[string]any{
		"server": srv, "id": id, "type": tp, "title": title, "year": year, "tmdbid": tmdbid,
	}
	if id != "" {
		imgID := id
		if key := mediaserver.PlexRatingKey(id); key != "" {
			imgID = key
		}
		imgURL := "/api/v1/mediaserver/image/" + url.PathEscape(imgID) + "?type=Primary&maxWidth=360"
		if srv != "" {
			imgURL += "&server=" + url.QueryEscape(srv)
		}
		item["image"] = imgURL
		item["poster"] = imgURL
		if s.deps.MediaServer != nil && srv != "" {
			if cli, cerr := s.deps.MediaServer.GetClient(srv); cerr == nil && cli != nil {
				item["server_type"] = cli.Config().Type
				rawLink := ""
				switch c := cli.(type) {
				case *mediaserver.EmbyJellyfinClient:
					rawLink = c.BuildPlayURL(id)
				case *mediaserver.PlexClient:
					rawLink = c.BuildPlayURL(ctx, id)
				case *mediaserver.UgreenClient:
					rawLink = c.BuildPlayURL(id)
				}
				if safeLink := sanitizeMediaServerLinkForUser(cli, rawLink, isAdmin); safeLink != "" {
					item["link"] = safeLink
				}
			}
		}
	}
	return item
}

func (s *Server) handleMediaServerLatest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	isAdmin := isSuperuserRequest(r)
	out := make([]map[string]any, 0)
	if s.deps.DB != nil {
		if rows, err := s.deps.DB.Query(ctx,
			`SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(item_type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0)
			 FROM mediaserveritem ORDER BY id DESC LIMIT 20`); err == nil {
			for rows.Next() {
				var srv, id, tp, title, year string
				var tmdbid int
				if rows.Scan(&srv, &id, &tp, &title, &year, &tmdbid) == nil {
					out = append(out, s.formatMediaServerLatestCard(ctx, srv, id, tp, title, year, tmdbid, isAdmin))
				}
			}
			_ = rows.Close()
		}
	}
	// 当本地 mediaserveritem 快照为空且有在线媒体服务器客户端时，实时拉取最新条目并顺手回填快照
	if len(out) == 0 && s.deps.MediaServer != nil {
		var liveFetched []mediaserver.MediaItem
		for _, n := range s.deps.MediaServer.ListNames() {
			cli, err := s.deps.MediaServer.GetClient(n)
			if err != nil || cli == nil {
				continue
			}
			if ej, ok := cli.(*mediaserver.EmbyJellyfinClient); ok {
				if items, lerr := ej.GetLatestItems(ctx, 20); lerr == nil && len(items) > 0 {
					liveFetched = append(liveFetched, items...)
				}
			} else if ug, ok := cli.(*mediaserver.UgreenClient); ok {
				if items, lerr := ug.GetLatestItems(ctx, 20); lerr == nil && len(items) > 0 {
					liveFetched = append(liveFetched, items...)
				}
			} else if px, ok := cli.(*mediaserver.PlexClient); ok {
				if items, lerr := px.GetLatestItems(ctx, 20); lerr == nil && len(items) > 0 {
					liveFetched = append(liveFetched, items...)
				}
			} else if syncer, ok := cli.(mediaserver.MediaLibrarySyncer); ok {
				if items, lerr := syncer.ListAllMediaItemsWithSeasons(ctx); lerr == nil && len(items) > 0 {
					if len(items) > 20 {
						items = items[:20]
					}
					liveFetched = append(liveFetched, items...)
				}
			}
			if len(liveFetched) >= 20 {
				break
			}
		}
		if len(liveFetched) > 0 {
			s.upsertLiveMediaServerItems(ctx, liveFetched)
			if len(liveFetched) > 20 {
				liveFetched = liveFetched[:20]
			}
			for _, it := range liveFetched {
				out = append(out, s.formatMediaServerLatestCard(ctx, it.Server, it.ItemID, it.ItemType, it.Title, it.Year, it.TMDBID, isAdmin))
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMediaServerPlaying(w http.ResponseWriter, r *http.Request) {
	if s.deps.MediaServer == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	server := strings.TrimSpace(r.URL.Query().Get("server"))
	names := []string{}
	if server != "" {
		names = append(names, server)
	} else {
		names = s.deps.MediaServer.ListNames()
	}
	out := make([]map[string]any, 0)
	for _, n := range names {
		cli, err := s.deps.MediaServer.GetClient(n)
		if err != nil || cli == nil {
			continue
		}
		var items []mediaserver.PlayingItem
		var perr error
		switch c := cli.(type) {
		case *mediaserver.EmbyJellyfinClient:
			items, perr = c.GetPlayingItems(r.Context(), 12)
		case *mediaserver.UgreenClient:
			items, perr = c.GetPlayingItems(r.Context(), 12)
		default:
			continue
		}
		if perr != nil {
			continue
		}
		isAdmin := isSuperuserRequest(r)
		for _, it := range items {
			imgID := it.ImageID
			if imgID == "" {
				imgID = it.ID
			}
			posterURL := "/api/v1/mediaserver/image/" + url.PathEscape(imgID) + "?type=Primary&maxWidth=360&server=" + url.QueryEscape(n)
			backdropURL := "/api/v1/mediaserver/image/" + url.PathEscape(imgID) + "?type=Backdrop&maxWidth=640&server=" + url.QueryEscape(n)
			row := map[string]any{
				"server":         n,
				"id":             it.ID,
				"type":           it.Type,
				"title":          it.Title,
				"name":           it.Title,
				"subtitle":       it.Subtitle,
				"year":           it.Year,
				"tmdbid":         it.TMDBID,
				"season":         it.Season,
				"episode":        it.Episode,
				"user_name":      it.UserName,
				"percent":        it.Percent,
				"progress":       it.Percent,
				"image":          posterURL,
				"poster":         posterURL,
				"backdrop_image": backdropURL,
				"is_live_play":   it.IsLivePlay,
			}
			if safeLink := sanitizeMediaServerLinkForUser(cli, it.PlayURL, isAdmin); safeLink != "" {
				row["link"] = safeLink
			}
			out = append(out, row)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func extractStringSliceAny(v any) []string {
	switch arr := v.(type) {
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(arr))
		for _, it := range arr {
			if s, ok := it.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func (s *Server) handleMediaServerLibrary(w http.ResponseWriter, r *http.Request) {
	if s.deps.MediaServer == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	isAdmin := isSuperuserRequest(r)
	rawIncludeAll := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("include_all")))
	// 仅管理员可通过 ?include_all=true 拉取未经 sync_libraries 裁剪的完整可用媒体库（供设置弹窗勾选/恢复已取消的库）
	includeAll := isAdmin && (rawIncludeAll == "true" || rawIncludeAll == "1")

	server := strings.TrimSpace(r.URL.Query().Get("server"))
	names := []string{}
	dbSyncLibsByServer := make(map[string][]string)
	if s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(r.Context(), "MediaServers"); ok {
			if arr, ok := raw.([]any); ok {
				for _, it := range arr {
					if m, ok := it.(map[string]any); ok {
						n, _ := m["name"].(string)
						if n == "" {
							continue
						}
						if server == "" {
							names = append(names, n)
						}
						var sl []string
						if cfgMap, ok := m["config"].(map[string]any); ok && cfgMap != nil {
							sl = extractStringSliceAny(cfgMap["sync_libraries"])
						}
						if len(sl) == 0 {
							sl = extractStringSliceAny(m["sync_libraries"])
						}
						if len(sl) > 0 {
							dbSyncLibsByServer[strings.ToLower(strings.TrimSpace(n))] = sl
						}
					}
				}
			}
		}
	}
	if server != "" {
		names = append(names, server)
	}
	// 从已同步的 mediaserveritem 聚合各媒体库条目数量，用于仪表盘媒体库右上角角标
	countsByServerLib := make(map[string]int)
	if s.deps.DB != nil {
		if cntRows, cerr := s.deps.DB.Query(r.Context(),
			`SELECT COALESCE(server,''), COALESCE(library,''), COUNT(*) FROM mediaserveritem GROUP BY server, library`); cerr == nil {
			defer cntRows.Close()
			for cntRows.Next() {
				var srvName, libKey string
				var cnt int
				if cntRows.Scan(&srvName, &libKey, &cnt) == nil && libKey != "" {
					countsByServerLib[srvName+"\x00"+libKey] = cnt
				}
			}
		}
	}

	out := make([]map[string]any, 0)
	for _, n := range names {
		cli, err := s.deps.MediaServer.GetClient(n)
		if err != nil || cli == nil {
			continue
		}
		libs, err := cli.GetLibraries(r.Context())
		if err != nil {
			continue
		}
		if !includeAll {
			syncLibs := cli.Config().SyncLibraries
			if len(syncLibs) == 0 {
				syncLibs = dbSyncLibsByServer[strings.ToLower(strings.TrimSpace(n))]
			}
			libs = mediaserver.FilterLibrariesBySyncConfig(libs, syncLibs)
		}
		for _, lib := range libs {
			item := map[string]any{
				"server":      n,
				"server_type": lib.ServerType,
				"id":          lib.ID,
				"name":        lib.Name,
				"type":        lib.Type,
			}
			// BUG-211：普通用户脱敏移除内部物理 path、server_id 与内网/无外网 play_host 的 link；管理员保留完整字段
			if isAdmin {
				item["path"] = lib.Paths
				if lib.ServerID != "" {
					item["server_id"] = lib.ServerID
				}
			}
			if safeLink := sanitizeMediaServerLinkForUser(cli, lib.Link, isAdmin); safeLink != "" {
				item["link"] = safeLink
			}
			itemCount := lib.ItemCount
			if itemCount <= 0 {
				if cnt, ok := countsByServerLib[n+"\x00"+lib.ID]; ok {
					itemCount = cnt
				} else if cnt, ok := countsByServerLib[n+"\x00"+lib.Name]; ok {
					itemCount = cnt
				}
			}
			if itemCount > 0 {
				item["item_count"] = itemCount
			}
			if lib.ID != "" {
				imgURL := "/api/v1/mediaserver/image/" + url.PathEscape(lib.ID) + "?type=Primary&maxWidth=480&server=" + url.QueryEscape(n)
				if strings.EqualFold(lib.ServerType, mediaserver.ServerTypePlex) {
					imgURL += "&library=1"
				}
				item["image"] = imgURL
			}
			out = append(out, item)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// resolveMediaServerImageClient 按严格白名单解析图片代理目标客户端：
// - serverName 为空时回退首个已配置媒体服务器（兼容历史未传 server 参数的调用）；
// - serverName 非空时仅允许精确匹配已配置实例名或已配置实例的类型名（emby/jellyfin/plex/ugreen），
//   未命中一律返回 nil，严禁回退至无关实例或接受任意 URL。
func (s *Server) resolveMediaServerImageClient(serverName string) mediaserver.ServerClient {
	if s == nil || s.deps.MediaServer == nil {
		return nil
	}
	trimmed := strings.TrimSpace(serverName)
	if trimmed == "" {
		for _, candidate := range s.deps.MediaServer.ListNames() {
			if c, err := s.deps.MediaServer.GetClient(candidate); err == nil && c != nil {
				return c
			}
		}
		return nil
	}
	if cli, err := s.deps.MediaServer.GetClient(trimmed); err == nil && cli != nil {
		return cli
	}
	for _, candidate := range s.deps.MediaServer.ListNames() {
		c, cerr := s.deps.MediaServer.GetClient(candidate)
		if cerr != nil || c == nil {
			continue
		}
		if strings.EqualFold(c.Config().Type, trimmed) {
			return c
		}
	}
	return nil
}

func validateSafeProxyImageContentType(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "", false
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !strings.HasPrefix(mediaType, "image/") || mediaType == "image/svg+xml" {
		return "", false
	}
	return mediaType, true
}

func writeSafeProxyImageHeaders(w http.ResponseWriter, safeContentType string) {
	w.Header().Set("Content-Type", safeContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=86400")
}

func (s *Server) handleMediaServerImageProxy(w http.ResponseWriter, r *http.Request) {
	if s.deps.MediaServer == nil {
		http.NotFound(w, r)
		return
	}
	rawItemID := strings.TrimSpace(r.PathValue("item_id"))
	safeItemID, err := mediaserver.SanitizeItemID(rawItemID)
	if err != nil {
		http.Error(w, "invalid item_id", http.StatusBadRequest)
		return
	}
	rawImgType := strings.TrimSpace(r.URL.Query().Get("type"))
	imgType := rawImgType
	if imgType == "" {
		imgType = "Primary"
	}
	switch imgType {
	case "Primary", "Backdrop", "Thumb", "Banner", "Logo":
	default:
		http.Error(w, "invalid image type", http.StatusBadRequest)
		return
	}
	safeTag, err := mediaserver.SanitizeImageTag(r.URL.Query().Get("tag"))
	if err != nil {
		http.Error(w, "invalid image tag", http.StatusBadRequest)
		return
	}
	maxWidth := parseIntQuery(r, "maxWidth", 400)
	if maxWidth < 80 || maxWidth > 1920 {
		maxWidth = 400
	}

	serverName := strings.TrimSpace(r.URL.Query().Get("server"))
	cli := s.resolveMediaServerImageClient(serverName)
	if cli == nil {
		http.NotFound(w, r)
		return
	}
	proxyCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	if plexCli, ok := cli.(*mediaserver.PlexClient); ok {
		body, ct, ferr := plexCli.FetchImage(proxyCtx, rawItemID, imgType, maxWidth, r.URL.Query().Get("library") == "1")
		if ferr != nil {
			http.NotFound(w, r)
			return
		}
		defer body.Close()
		safeCT, validCT := validateSafeProxyImageContentType(ct)
		if !validCT {
			http.Error(w, "upstream non-image response", http.StatusBadGateway)
			return
		}
		writeSafeProxyImageHeaders(w, safeCT)
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, io.LimitReader(body, 8<<20))
		return
	}
	if ugCli, ok := cli.(*mediaserver.UgreenClient); ok {
		body, ct, statusCode, ferr := ugCli.FetchImage(proxyCtx, rawItemID, imgType, maxWidth)
		if ferr != nil || statusCode != http.StatusOK {
			http.NotFound(w, r)
			return
		}
		safeCT, validCT := validateSafeProxyImageContentType(ct)
		if !validCT {
			http.Error(w, "upstream non-image response", http.StatusBadGateway)
			return
		}
		writeSafeProxyImageHeaders(w, safeCT)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	if ejCli, ok := cli.(*mediaserver.EmbyJellyfinClient); ok {
		body, ct, statusCode, ferr := ejCli.FetchImageWithTag(proxyCtx, rawItemID, imgType, safeTag, maxWidth)
		if ferr != nil || statusCode != http.StatusOK {
			if statusCode == http.StatusBadGateway {
				http.Error(w, "upstream non-image response", http.StatusBadGateway)
				return
			}
			http.NotFound(w, r)
			return
		}
		safeCT, validCT := validateSafeProxyImageContentType(ct)
		if !validCT {
			http.Error(w, "upstream non-image response", http.StatusBadGateway)
			return
		}
		writeSafeProxyImageHeaders(w, safeCT)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	cfg := cli.Config()
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.Host), "/")
	if baseURL == "" {
		http.NotFound(w, r)
		return
	}
	apiPrefix := "/emby"
	if strings.EqualFold(cfg.Type, mediaserver.ServerTypeJellyfin) {
		apiPrefix = ""
	} else if len(baseURL) >= len(apiPrefix) && strings.EqualFold(baseURL[len(baseURL)-len(apiPrefix):], apiPrefix) {
		baseURL = strings.TrimRight(baseURL[:len(baseURL)-len(apiPrefix)], "/")
	}
	imgRelPath := "/Items/" + safeItemID + "/Images/" + imgType
	if imgType == "Backdrop" {
		imgRelPath += "/0"
	}
	q := url.Values{}
	q.Set("maxWidth", strconv.Itoa(maxWidth))
	q.Set("quality", "88")
	if safeTag != "" {
		q.Set("tag", safeTag)
	}
	upstream := baseURL + apiPrefix + imgRelPath + "?" + q.Encode()
	req, err := http.NewRequestWithContext(proxyCtx, http.MethodGet, upstream, nil)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if cfg.APIKey != "" {
		req.Header.Set("X-Emby-Token", cfg.APIKey)
	}
	httpCli := &http.Client{Timeout: 8 * time.Second}
	resp, err := httpCli.Do(req)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.NotFound(w, r)
		return
	}
	safeCT, validCT := validateSafeProxyImageContentType(resp.Header.Get("Content-Type"))
	if !validCT {
		http.Error(w, "upstream non-image response", http.StatusBadGateway)
		return
	}
	writeSafeProxyImageHeaders(w, safeCT)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
}

func (s *Server) handleMediaServerRefresh(w http.ResponseWriter, r *http.Request) {
	if s.deps.MediaServer == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "媒体服管理器未初始化"})
		return
	}
	var req struct {
		Name   string  `json:"name"`
		Server string  `json:"server"`
		Path   *string `json:"path"`
		Type   string  `json:"type"`
		All    bool    `json:"all"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "刷新参数无效")
		return
	}
	reqName := strings.TrimSpace(req.Name)
	reqServer := strings.TrimSpace(req.Server)
	reqPath := ""
	if req.Path != nil {
		reqPath = strings.TrimSpace(*req.Path)
		if reqPath == "" {
			writeDetailError(w, http.StatusBadRequest, "缺少有效的刷新路径 path（全库刷新请勿传空 path）")
			return
		}
	}

	// 兼容前端 SettingsPage {name: ms.name} 全库刷新按钮、server 别名及显式 {all: true} 全库刷新（BUG-147）
	if reqPath == "" {
		targetName := reqName
		if targetName == "" {
			targetName = reqServer
		}
		if targetName == "" && !req.All {
			writeDetailError(w, http.StatusBadRequest, "缺少有效的刷新路径 path（全库刷新请指定 name/server 或 all=true）")
			return
		}
		if targetName != "" {
			cli, err := s.deps.MediaServer.GetClient(targetName)
			if err != nil || cli == nil {
				writeDetailError(w, http.StatusNotFound, "媒体服务器实例不存在")
				return
			}
			if err := cli.RefreshRoot(r.Context()); err != nil {
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
				return
			}
			s.deps.MediaServer.InvalidatePresenceCache()
			writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已触发媒体服务器全库刷新"})
			return
		}
		clients := s.deps.MediaServer.ListClients()
		if len(clients) == 0 {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "没有已启用的媒体服务器实例"})
			return
		}
		var firstErr error
		for _, cli := range clients {
			if err := cli.RefreshRoot(r.Context()); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: firstErr.Error()})
			return
		}
		s.deps.MediaServer.InvalidatePresenceCache()
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已触发全部媒体服务器全库刷新"})
		return
	}

	targetServer := reqServer
	if targetServer == "" {
		targetServer = reqName
	}
	if targetServer != "" {
		if cli, err := s.deps.MediaServer.GetClient(targetServer); err != nil || cli == nil {
			writeDetailError(w, http.StatusNotFound, "媒体服务器实例不存在")
			return
		}
	}
	if err := s.deps.MediaServer.ScheduleRefresh(r.Context(), targetServer, reqPath, domain.NormalizeMediaType(req.Type)); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已加入媒体服防抖局部刷新队列"})
}

func hasValidManualMetadata(media *domain.MediaInfo) bool {
	return media.HasValidExternalMetadata()
}

// resolveManualExternalMediaIDs 统一将前端传入的 media_source / media_id 映射到 tmdbid / doubanid / bangumiid / anilistid，
// 兼容显式分字段传参与统一 media_source+media_id 传参，并对非法数值 ID 或未知数据源返回明确错误。
func resolveManualExternalMediaIDs(
	rawSource, rawMediaID string,
	tmdbID int,
	doubanID string,
	bangumiID int,
	aniListID int,
) (int, string, int, int, error) {
	doubanID = strings.TrimSpace(doubanID)
	mediaSource := strings.ToLower(strings.TrimSpace(rawSource))
	mediaID := strings.TrimSpace(rawMediaID)
	if mediaID == "" {
		return tmdbID, doubanID, bangumiID, aniListID, nil
	}
	switch mediaSource {
	case "douban":
		if doubanID == "" {
			doubanID = mediaID
		}
	case "bangumi":
		bid, err := strconv.Atoi(mediaID)
		if err != nil || bid <= 0 {
			return 0, "", 0, 0, fmt.Errorf("指定的 Bangumi ID %q 无效", mediaID)
		}
		if bangumiID <= 0 {
			bangumiID = bid
		}
	case "anilist":
		aid, err := strconv.Atoi(mediaID)
		if err != nil || aid <= 0 {
			return 0, "", 0, 0, fmt.Errorf("指定的 AniList ID %q 无效", mediaID)
		}
		if aniListID <= 0 {
			aniListID = aid
		}
	case "", "tmdb", "themoviedb":
		tid, err := strconv.Atoi(mediaID)
		if err != nil || tid <= 0 {
			return 0, "", 0, 0, fmt.Errorf("指定的 TMDB ID %q 无效", mediaID)
		}
		if tmdbID <= 0 {
			tmdbID = tid
		}
	default:
		return 0, "", 0, 0, fmt.Errorf("不支持的识别数据源: %s", strings.TrimSpace(rawSource))
	}
	return tmdbID, doubanID, bangumiID, aniListID, nil
}

var reManualEpisodeFormatToken = regexp.MustCompile(`(?i)\{(ep|t\d*)\}`)

// extractEpisodesByManualFormat 使用 MoviePilot 标准集数定位模板（如 "[{ep}]"、"EP{ep}"、"第{ep}集"、"{t1}[{ep}]"）
// 从源文件名安全提取集号（支持单集与连集范围如 [07-08]）。所有非占位字符均转义为字面量，经 RE2 线性匹配零 ReDoS 风险。
func extractEpisodesByManualFormat(filename, rawFormat string) ([]int, bool) {
	fmtStr := strings.TrimSpace(rawFormat)
	if fmtStr == "" || len(fmtStr) > 256 || !strings.Contains(strings.ToLower(fmtStr), "{ep}") {
		return nil, false
	}
	locs := reManualEpisodeFormatToken.FindAllStringSubmatchIndex(fmtStr, -1)
	if len(locs) == 0 {
		return nil, false
	}
	var pattern strings.Builder
	pattern.WriteString("(?i)")
	last := 0
	hasEpGroup := false
	for _, loc := range locs {
		if loc[0] > last {
			pattern.WriteString(regexp.QuoteMeta(fmtStr[last:loc[0]]))
		}
		tok := strings.ToLower(fmtStr[loc[2]:loc[3]])
		if tok == "ep" {
			if !hasEpGroup {
				pattern.WriteString(`(?P<ep>\d{1,4})(?:\s*[-~～]\s*(?P<ep_end>\d{1,4}))?`)
				hasEpGroup = true
			} else {
				pattern.WriteString(`\d{1,4}`)
			}
		} else {
			pattern.WriteString(`.*?`)
		}
		last = loc[1]
	}
	if last < len(fmtStr) {
		pattern.WriteString(regexp.QuoteMeta(fmtStr[last:]))
	}
	if !hasEpGroup {
		return nil, false
	}
	re, err := regexp.Compile(pattern.String())
	if err != nil {
		return nil, false
	}
	base := strings.TrimSpace(filepath.Base(strings.ReplaceAll(filename, `\`, "/")))
	if base == "" {
		return nil, false
	}
	candidates := []string{base}
	if ext := metainfo.ExtractSafeMediaExt(base); ext != "" && len(base) > len(ext) {
		candidates = []string{base[:len(base)-len(ext)], base}
	}
	epIdx := re.SubexpIndex("ep")
	epEndIdx := re.SubexpIndex("ep_end")
	if epIdx < 0 {
		return nil, false
	}
	for _, cand := range candidates {
		m := re.FindStringSubmatch(cand)
		if len(m) <= epIdx || m[epIdx] == "" {
			continue
		}
		startEp, err := strconv.Atoi(m[epIdx])
		if err != nil || startEp < 0 || startEp > 99999 {
			continue
		}
		endEp := startEp
		if epEndIdx >= 0 && len(m) > epEndIdx && m[epEndIdx] != "" {
			if parsedEnd, err2 := strconv.Atoi(m[epEndIdx]); err2 == nil && parsedEnd >= startEp && parsedEnd-startEp <= 200 {
				endEp = parsedEnd
			}
		}
		eps := make([]int, 0, endEp-startEp+1)
		for ep := startEp; ep <= endEp; ep++ {
			eps = append(eps, ep)
		}
		return eps, true
	}
	return nil, false
}

func buildMediaInfoFromTransferHistory(rec *db.TransferHistoryView, hintType domain.MediaType) *domain.MediaInfo {
	if rec == nil {
		return nil
	}
	mType := domain.NormalizeMediaType(rec.Type)
	if mType == domain.MediaTypeUnknown {
		mType = hintType
	}
	if mType == domain.MediaTypeUnknown {
		mType = domain.MediaTypeMovie
	}
	return &domain.MediaInfo{
		Type:         mType,
		Title:        strings.TrimSpace(rec.Title),
		Year:         strings.TrimSpace(rec.Year),
		TMDBID:       rec.TMDBID,
		IMDBID:       strings.TrimSpace(rec.IMDBID),
		Category:     strings.TrimSpace(rec.Category),
		PosterPath:   strings.TrimSpace(rec.Image),
		EpisodeGroup: strings.TrimSpace(rec.EpisodeGroup),
	}
}

func (s *Server) resolveManualItemFileSize(
	ctx context.Context,
	it manualTransferFileItem,
	preloadedU115 map[string][]cloud115.FileItem,
	preloadedU139 map[string][]cloud139.FileItem,
	preloadedGuangya map[string][]cloudguangya.FileItem,
	preloadedGDrive map[string][]cloudgdrive.FileItem,
) (int64, bool) {
	stName := normalizeManualStorageSlug(it.Storage)
	if stName == "" || stName == "local" {
		if chain.IsLocalBlurayDir(it.Path) {
			return chain.CalcBlurayDirSize(it.Path), true
		}
		if fi, err := os.Stat(it.Path); err == nil && !fi.IsDir() {
			return fi.Size(), true
		}
		if it.Size > 0 {
			return it.Size, true
		}
		return 0, false
	}
	if it.Size > 0 {
		return it.Size, true
	}
	normPath := cleanCloudDisplayPath(it.Path)
	normDir := path.Dir(normPath)
	base := path.Base(normPath)
	if stName == "u115" {
		for _, ci := range preloadedU115[normDir] {
			if !ci.IsDir && (strings.EqualFold(ci.Name, base) || (it.FileID != "" && ci.FileID == it.FileID)) {
				return ci.Size, true
			}
		}
		if s.deps.Cloud115 != nil {
			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ci, err := s.deps.Cloud115.GetItemStrict(qCtx, normPath)
			cancel()
			if err == nil && ci != nil && !ci.IsDir {
				return ci.Size, true
			}
		}
	} else if stName == "u139" {
		for _, ci := range preloadedU139[normDir] {
			if !ci.IsDir && (strings.EqualFold(ci.Name, base) || (it.FileID != "" && ci.FileID == it.FileID)) {
				return ci.Size, true
			}
		}
		if s.deps.Cloud139 != nil {
			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ci, err := s.deps.Cloud139.GetItemStrict(qCtx, normPath)
			cancel()
			if err == nil && ci != nil && !ci.IsDir {
				return ci.Size, true
			}
		}
	} else if stName == "guangya" {
		for _, ci := range preloadedGuangya[normDir] {
			if !ci.IsDir && (strings.EqualFold(ci.Name, base) || (it.FileID != "" && ci.FileID == it.FileID)) {
				return ci.Size, true
			}
		}
		if s.deps.CloudGuangya != nil {
			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ci, err := s.deps.CloudGuangya.GetItemStrict(qCtx, normPath)
			cancel()
			if err == nil && ci != nil && !ci.IsDir {
				return ci.Size, true
			}
		}
	} else if stName == "gdrive" {
		for _, ci := range preloadedGDrive[normDir] {
			if !ci.IsDir && (strings.EqualFold(ci.Name, base) || (it.FileID != "" && ci.FileID == it.FileID)) {
				return ci.Size, true
			}
		}
		if s.deps.CloudGDrive != nil {
			qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ci, err := s.deps.CloudGDrive.GetItemStrict(qCtx, normPath)
			cancel()
			if err == nil && ci != nil && !ci.IsDir {
				return ci.Size, true
			}
		}
	}
	return 0, false
}

func applyManualOverridesToParsed(parsed *domain.ParsedMedia, reqSeason *int, reqEpisodes []int, episodeOffset, partHint, episodeGroup string) *domain.ParsedMedia {
	if parsed == nil {
		return nil
	}
	p := *parsed
	if reqSeason != nil && *reqSeason >= 0 {
		sn := *reqSeason
		p.BeginSeason = &sn
		p.EndSeason = nil
		p.TotalSeason = 1
	}
	if len(reqEpisodes) > 0 {
		eps := make([]int, 0, len(reqEpisodes))
		for _, e := range reqEpisodes {
			if e >= 0 {
				eps = append(eps, e)
			}
		}
		if len(eps) > 0 {
			p.EpisodeList = eps
			firstEp := eps[0]
			p.BeginEpisode = &firstEp
			if len(eps) > 1 {
				lastEp := eps[len(eps)-1]
				p.EndEpisode = &lastEp
			} else {
				p.EndEpisode = nil
			}
			p.TotalEpisode = len(eps)
		}
	}
	if offsetExpr := strings.TrimSpace(episodeOffset); offsetExpr != "" {
		if len(p.EpisodeList) > 0 {
			shifted := make([]int, 0, len(p.EpisodeList))
			allOK := true
			for _, ep := range p.EpisodeList {
				mapped, ok := chain.EvalManualEpisodeOffset(offsetExpr, ep)
				if !ok {
					allOK = false
					break
				}
				if mapped >= 0 {
					shifted = append(shifted, mapped)
				}
			}
			if allOK && len(shifted) > 0 {
				p.EpisodeList = shifted
				firstEp := shifted[0]
				p.BeginEpisode = &firstEp
				if len(shifted) > 1 {
					lastEp := shifted[len(shifted)-1]
					p.EndEpisode = &lastEp
				} else {
					p.EndEpisode = nil
				}
				p.TotalEpisode = len(shifted)
			}
		} else if p.BeginEpisode != nil {
			if mapped, ok := chain.EvalManualEpisodeOffset(offsetExpr, *p.BeginEpisode); ok && mapped >= 0 {
				p.BeginEpisode = &mapped
				if p.EndEpisode != nil {
					if mappedEnd, ok2 := chain.EvalManualEpisodeOffset(offsetExpr, *p.EndEpisode); ok2 && mappedEnd >= mapped {
						p.EndEpisode = &mappedEnd
						p.TotalEpisode = mappedEnd - mapped + 1
					}
				}
			}
		}
	}
	if pt := strings.TrimSpace(partHint); pt != "" {
		p.Part = pt
	}
	if eg := strings.TrimSpace(episodeGroup); eg != "" {
		p.EpisodeGroup = eg
	}
	if se := metainfo.FormatSeasonEpisode(&p); se != "" {
		p.SeasonEpisode = se
	}
	return &p
}

func resolveManualTransferMode(srcStorage, destStorage, rawMode string) chain.TransferMode {
	if IsSupportedCloudStorage(destStorage) {
		normDest := NormalizeCloudStorageSlug(destStorage)
		if IsSupportedCloudStorage(srcStorage) && NormalizeCloudStorageSlug(srcStorage) == normDest {
			return chain.TransferModeCloud115Move
		}
		if normDest == "u139" {
			if rawMode == "rapid_139" || rawMode == "rapid_115" {
				return chain.TransferModeLocalRapid139
			}
			return chain.TransferModeLocalUpload139
		}
		if normDest == "guangya" {
			if rawMode == "rapid_guangya" || rawMode == "rapid_115" || rawMode == "rapid_139" {
				return chain.TransferModeLocalRapidGuangya
			}
			return chain.TransferModeLocalUploadGuangya
		}
		if normDest == "gdrive" {
			return chain.TransferModeLocalUploadGDrive
		}
		if rawMode == "rapid_115" {
			return chain.TransferModeLocalRapid115
		}
		return chain.TransferModeLocalUpload115
	}
	switch rawMode {
	case "move":
		return chain.TransferModeLocalMove
	case "softlink", "symlink":
		return chain.TransferModeLocalSoftlink
	case "link", "hardlink":
		return chain.TransferModeLocalLink
	case "upload_115":
		return chain.TransferModeLocalUpload115
	case "rapid_115":
		return chain.TransferModeLocalRapid115
	case "upload_139":
		return chain.TransferModeLocalUpload139
	case "rapid_139":
		return chain.TransferModeLocalRapid139
	case "upload_guangya":
		return chain.TransferModeLocalUploadGuangya
	case "rapid_guangya":
		return chain.TransferModeLocalRapidGuangya
	case "upload_gdrive":
		return chain.TransferModeLocalUploadGDrive
	case "cloud_rename_move":
		return chain.TransferModeCloud115Move
	default:
		return chain.TransferModeLocalCopy
	}
}

func recordBlockedTransferHistoryFallback(ctx context.Context, database *db.DB, task chain.TransferTask, reason string) (int64, error) {
	if database == nil {
		return 0, nil
	}
	destStorage := strings.TrimSpace(task.DestStorage)
	if destStorage == "" {
		destStorage = "local"
	}
	store := chain.NewDBTransferHistoryStore(database)
	rec := chain.BuildTransferHistoryRecord(task, "", destStorage, false, reason)
	return store.InsertTransferHistory(ctx, rec)
}

// transferHistoryDestSnapshot 统一承载单条整理历史及其关联 115 / STRM 的目标快照，供删除与重新整理先新后旧清理共用。
type transferHistoryDestSnapshot struct {
	LogID        int64
	Src          string
	SrcStorage   string
	SrcFileItem  string
	Dest         string
	DestStorage  string
	DestFileItem string
	DownloadHash string
	RemoteFileID string
	CloudPath    string
	StrmPath     string
	StrmPaths    []string
}

func normalizeManualStorageSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "auto", "<nil>":
		return ""
	case "local", "本地":
		return "local"
	case "115", "u115":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return "u139"
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return "guangya"
	case "gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘":
		return "gdrive"
	default:
		return s
	}
}

// loadTransferHistoryDestSnapshot 联合 transferhistory、strm_record 与 cloud_file_cache 查出旧记录的完整目标快照。
// 严格通过路径/文件一致性校验关联 strm_record，防止历史 ID 复用导致删除/重新整理误触其他作品的云端或 STRM 文件。
func (s *Server) loadTransferHistoryDestSnapshot(ctx context.Context, logID int64) (*transferHistoryDestSnapshot, error) {
	if s.deps.DB == nil || logID <= 0 {
		return nil, sql.ErrNoRows
	}
	snap := &transferHistoryDestSnapshot{LogID: logID}
	var statusBool sql.NullBool
	// PostgreSQL 中 src_fileitem / dest_fileitem 为 json 类型，必须显式 CAST AS TEXT 后再 COALESCE，避免 SQLSTATE 22P02
	err := s.deps.DB.QueryRow(ctx, `
		SELECT COALESCE(t.src,''), COALESCE(t.src_storage,'local'), COALESCE(CAST(t.src_fileitem AS TEXT),''),
		       COALESCE(t.dest,''), COALESCE(t.dest_storage,'local'), COALESCE(CAST(t.dest_fileitem AS TEXT),''),
		       COALESCE(t.download_hash,''), t.status
		FROM transferhistory t
		WHERE t.id = ? LIMIT 1`, logID).Scan(
		&snap.Src, &snap.SrcStorage, &snap.SrcFileItem,
		&snap.Dest, &snap.DestStorage, &snap.DestFileItem,
		&snap.DownloadHash, &statusBool,
	)
	if err != nil {
		return nil, err
	}
	strmKey := db.TransferHistoryStrmKey{
		ID:           logID,
		Status:       statusBool.Valid && statusBool.Bool,
		Dest:         snap.Dest,
		DestStorage:  snap.DestStorage,
		DestFileItem: snap.DestFileItem,
		Src:          snap.Src,
	}
	seenStrmPaths := make(map[string]struct{}, 2)
	addStrmPath := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		norm := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
		if _, dup := seenStrmPaths[norm]; dup {
			return
		}
		seenStrmPaths[norm] = struct{}{}
		snap.StrmPaths = append(snap.StrmPaths, p)
	}
	if matchedList, merr := s.deps.DB.ListMatchedStrmsForTransferHistory(ctx, strmKey); merr == nil && len(matchedList) > 0 {
		if best := db.PickBestTransferHistoryStrm(strmKey, matchedList); best != nil {
			snap.RemoteFileID = strings.TrimSpace(best.RemoteFileID)
			snap.CloudPath = strings.TrimSpace(best.CloudPath)
			snap.StrmPath = strings.TrimSpace(best.StrmPath)
			addStrmPath(best.StrmPath)
		}
		for _, rec := range matchedList {
			if rec != nil {
				addStrmPath(rec.StrmPath)
			}
		}
	}
	destStor := normalizeManualStorageSlug(snap.DestStorage)
	if IsSupportedCloudStorage(destStor) || strings.TrimSpace(snap.CloudPath) != "" {
		targetCloudPath := strings.TrimSpace(snap.CloudPath)
		if targetCloudPath == "" {
			targetCloudPath = strings.TrimSpace(snap.Dest)
		}
		fid := strings.TrimSpace(snap.RemoteFileID)
		if fid == "" {
			fid = extractFileIDFromJSON(snap.DestFileItem)
		}
		// 若 transfer_id 未直接关联到 strm_record（如历史迁移或 LifeEvent 建档），按 cloud_path + 归一化 storage_slug 兜底反查 strm_record，
		// 并经 ScoreTransferHistoryStrmMatch 校验，严禁跨云串号。
		if (strings.TrimSpace(snap.StrmPath) == "" || fid == "") && targetCloudPath != "" {
			var (
				rows  *sql.Rows
				fbErr error
			)
			if IsSupportedCloudStorage(destStor) {
				aliases := cloudStorageSlugAliases(destStor)
				placeholders := make([]string, len(aliases))
				args := make([]any, 0, len(aliases)+1)
				args = append(args, targetCloudPath)
				for i, al := range aliases {
					placeholders[i] = "?"
					args = append(args, al)
				}
				q := `SELECT id, COALESCE(strm_path,''), COALESCE(media_rel_path,''), COALESCE(storage_slug,''), COALESCE(remote_file_id,''), COALESCE(cloud_path,''), cloud_uploaded
				      FROM strm_record
				      WHERE cloud_path = ? AND LOWER(TRIM(storage_slug)) IN (` + strings.Join(placeholders, ",") + `)
				      ORDER BY id DESC LIMIT 20`
				rows, fbErr = s.deps.DB.Query(ctx, q, args...)
			} else {
				q := `SELECT id, COALESCE(strm_path,''), COALESCE(media_rel_path,''), COALESCE(storage_slug,''), COALESCE(remote_file_id,''), COALESCE(cloud_path,''), cloud_uploaded
				      FROM strm_record
				      WHERE cloud_path = ?
				      ORDER BY id DESC LIMIT 20`
				rows, fbErr = s.deps.DB.Query(ctx, q, targetCloudPath)
			}
			if fbErr == nil && rows != nil {
				var cands []*domain.StrmRecord
				for rows.Next() {
					var rec domain.StrmRecord
					if serr := rows.Scan(&rec.ID, &rec.StrmPath, &rec.MediaRelPath, &rec.StorageSlug, &rec.RemoteFileID, &rec.CloudPath, &rec.CloudUploaded); serr != nil {
						continue
					}
					if IsSupportedCloudStorage(destStor) && NormalizeCloudStorageSlug(rec.StorageSlug) != destStor {
						continue
					}
					// 若历史记录已携带明确 remote_file_id，禁止绑定同路径下不同 file_id 的无关记录
					if fid != "" && strings.TrimSpace(rec.RemoteFileID) != "" && strings.TrimSpace(rec.RemoteFileID) != fid {
						continue
					}
					if db.ScoreTransferHistoryStrmMatch(strmKey, &rec) <= 0 {
						continue
					}
					recCopy := rec
					cands = append(cands, &recCopy)
				}
				_ = rows.Close()
				if best := db.PickBestTransferHistoryStrm(strmKey, cands); best != nil {
					if fid == "" {
						fid = strings.TrimSpace(best.RemoteFileID)
					}
					if strings.TrimSpace(snap.StrmPath) == "" {
						snap.StrmPath = strings.TrimSpace(best.StrmPath)
					}
					addStrmPath(best.StrmPath)
				}
			}
		}
		if fid == "" && targetCloudPath != "" {
			cacheSlug := destStor
			if !IsSupportedCloudStorage(cacheSlug) {
				cacheSlug = "u115"
			}
			if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(ctx, cacheSlug, targetCloudPath); cerr == nil && cached != nil {
				fid = strings.TrimSpace(cached.RemoteFileID)
			}
		}
		snap.RemoteFileID = fid
		if strings.TrimSpace(snap.CloudPath) == "" && targetCloudPath != "" {
			snap.CloudPath = targetCloudPath
		}
	}
	return snap, nil
}

// resolveManualItemDestStorageAndRoot 按优先级解析单条手动/重新整理的目标存储与根目录：
// 1. 请求显式 target_storage；
// 2. Directories 目录规则匹配（按 download_path 最长前缀 + media_type + media_category）；
// 3. 重新整理旧历史记录的 dest_storage；
// 4. 兜底 local。
func (s *Server) resolveManualItemDestStorageAndRoot(
	ctx context.Context,
	srcPath string,
	mediaType domain.MediaType,
	mediaCategory string,
	explicitTargetStorage, explicitDestRoot string,
	oldSnap *transferHistoryDestSnapshot,
) (destStorage string, destRoot string) {
	destStorage, destRoot, _ = s.resolveManualItemTransferPolicy(
		ctx, srcPath, mediaType, mediaCategory, explicitTargetStorage, explicitDestRoot, oldSnap,
	)
	return destStorage, destRoot
}

func (s *Server) resolveManualItemTransferPolicy(
	ctx context.Context,
	srcPath string,
	mediaType domain.MediaType,
	mediaCategory string,
	explicitTargetStorage, explicitDestRoot string,
	oldSnap *transferHistoryDestSnapshot,
) (destStorage string, destRoot string, dirTransferType string) {
	return s.resolveManualItemTransferPolicyForStorage(
		ctx, srcPath, "", mediaType, mediaCategory, explicitTargetStorage, explicitDestRoot, oldSnap,
	)
}

func (s *Server) resolveManualItemTransferPolicyForStorage(
	ctx context.Context,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	explicitTargetStorage, explicitDestRoot string,
	oldSnap *transferHistoryDestSnapshot,
) (destStorage string, destRoot string, dirTransferType string) {
	destStorage = normalizeManualStorageSlug(explicitTargetStorage)
	destRoot = strings.TrimSpace(explicitDestRoot)

	ruleStorage, ruleRoot, ruleTransferType, matched := s.matchDirectoryRuleWithTransferTypeForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, destStorage)
	if matched {
		if destStorage == "" && ruleStorage != "" {
			destStorage = ruleStorage
		}
		if destRoot == "" && ruleRoot != "" && (destStorage == "" || destStorage == ruleStorage) {
			destRoot = ruleRoot
		}
		if ruleTransferType != "" && (destStorage == "" || ruleStorage == "" || destStorage == ruleStorage) {
			dirTransferType = ruleTransferType
		}
	}

	if destStorage == "" && oldSnap != nil {
		if oldStor := normalizeManualStorageSlug(oldSnap.DestStorage); oldStor != "" {
			destStorage = oldStor
		} else if strings.TrimSpace(oldSnap.CloudPath) != "" {
			destStorage = "u115"
		}
	}

	if destStorage == "" {
		destStorage = "local"
	}
	if destRoot == "" && destStorage == "local" {
		destRoot = s.resolveDefaultLocalLibraryRoot(ctx)
	}
	// 当目标为云盘存储且未显式指定目标目录、同存储 Directories 规则也未给出 library_path 时，
	// 结合跨存储目录规则（如本地电影/电视剧规则）与该云盘启用 STRM 同步映射以顺序无关方式推导精确云盘根目录，
	// 避免留空跌回全局 Projector.CloudRoot（同步目录第一条）导致预览与执行不一致或跨媒体库错放。
	if destRoot == "" && IsSupportedCloudStorage(destStorage) && s.deps.DB != nil {
		_, crossRoot, _, _ := s.matchDirectoryRuleWithTransferTypeForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, "")
		rtCfg := LoadStrmRuntimeConfig(ctx, s.deps.DB, s.deps.DefaultStrmRoot, s.deps.DefaultRedirectBaseURL)
		if resolved := ResolveCloudDestRootFromMappings(destStorage, rtCfg.EffectiveMappings, crossRoot, mediaType, mediaCategory); resolved != "" {
			destRoot = resolved
		}
	}
	return destStorage, destRoot, dirTransferType
}

// resolveManualItemDirectoryExtras 解析手动/重新整理对应的本地来源下载根目录（供 move 空目录安全回收）与目录刮削开关。
func (s *Server) resolveManualItemDirectoryExtras(
	ctx context.Context,
	srcPath string,
	mediaType domain.MediaType,
	mediaCategory string,
	destRoot string,
) (sourceRoot string, scraping bool) {
	return s.resolveManualItemDirectoryExtrasForStorage(ctx, srcPath, "", mediaType, mediaCategory, "", destRoot)
}

func (s *Server) resolveManualItemDirectoryExtrasForStorage(
	ctx context.Context,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	destStorage string,
	destRoot string,
) (sourceRoot string, scraping bool) {
	// 与自动整理默认策略保持一致：未命中已配置 Directories 规则时默认开启刮削，仅在命中规则显式配置 scraping=false 时关闭。
	scraping = true
	chosen := s.matchDirectoryRuleEntryForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, destStorage, destRoot)
	if chosen != nil {
		for _, k := range []string{"download_path", "dir_src_path"} {
			if v, ok := chosen[k]; ok && v != nil {
				sv := strings.TrimSpace(fmt.Sprint(v))
				if sv != "" && sv != "<nil>" {
					// 仅当规则声明的 download_path 真正包含当前源路径时才采纳为 sourceRoot，
					// 防止按 media_type 兜底命中的常规规则（如 /media/downloads）旁路非配置目录的安全兜底回收。
					if strings.TrimSpace(srcPath) == "" || pathStrictlyUnderRoot(srcPath, sv) {
						sourceRoot = sv
						break
					}
				}
			}
		}
		if raw, ok := chosen["scraping"]; ok && raw != nil {
			if b, okBool := coerceFlexBool(raw); okBool {
				scraping = b
			}
		}
	}
	if sourceRoot == "" && strings.TrimSpace(srcPath) != "" && (srcStorage == "" || normalizeManualStorageSlug(srcStorage) == "local") {
		cleanSrc := filepath.Clean(strings.TrimSpace(srcPath))
		_, byKey := s.listConfiguredTransferRoots()
		for _, k := range []string{"download_path", "path"} {
			for _, root := range byKey[k] {
				if pathStrictlyUnderRoot(cleanSrc, root) {
					if len(filepath.ToSlash(root)) > len(filepath.ToSlash(sourceRoot)) {
						sourceRoot = root
					}
				}
			}
		}
	}
	return sourceRoot, scraping
}

// resolveManualItemGenerateStrmForStorage 解析手动/重新整理命中目录规则的联动 STRM 开关（全局 CloudSuiteEnabled=false 时恒返回 false，否则默认 true，仅目录显式配置 generate_strm=false 时返回 false）。
func (s *Server) resolveManualItemGenerateStrmForStorage(
	ctx context.Context,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	destStorage string,
	destRoot string,
) bool {
	if !IsCloudSuiteEnabled(ctx, s.deps.DB) {
		return false
	}
	chosen := s.matchDirectoryRuleEntryForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, destStorage, destRoot)
	if chosen != nil {
		if raw, ok := chosen["generate_strm"]; ok && raw != nil {
			if b, okBool := coerceFlexBool(raw); okBool {
				return b
			}
		}
	}
	return true
}

// deriveHistoryItemGenerateStrm 在不修改 transferhistory 表结构的前提下，结合全局开关与内存目录规则列表
// 推导单条历史记录是否启用联动 STRM（只读展示语义，零 N+1 查询）。
func deriveHistoryItemGenerateStrm(
	row db.TransferHistoryView,
	cloudSuiteEnabled bool,
	directories []any,
) bool {
	if !cloudSuiteEnabled {
		return false
	}
	if strings.TrimSpace(row.StrmPath) != "" {
		return true
	}
	if len(directories) == 0 {
		return true
	}
	destCandidate := strings.TrimSpace(row.CloudPath)
	if destCandidate == "" {
		destCandidate = strings.TrimSpace(row.Dest)
	}
	chosen := matchDirectoryRuleEntryForHistoryFromList(
		directories,
		row.Src,
		row.SrcStorage,
		domain.NormalizeMediaType(row.Type),
		row.Category,
		row.DestStorage,
		destCandidate,
	)
	if chosen != nil {
		if raw, ok := chosen["generate_strm"]; ok && raw != nil {
			if b, okBool := coerceFlexBool(raw); okBool {
				return b
			}
		}
	}
	return true
}

// matchDirectoryRuleEntryForHistoryFromList 在内存中按单条历史记录的目标路径（前缀匹配 library_path）
// 与源路径（前缀匹配 download_path）推导命中的目录规则，不额外访问数据库。
func matchDirectoryRuleEntryForHistoryFromList(
	directories []any,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	destStorage string,
	destPath string,
) map[string]any {
	if len(directories) == 0 {
		return nil
	}
	normSlashPath := func(raw string) string {
		s := strings.TrimSpace(raw)
		if s == "" {
			return ""
		}
		s = strings.ReplaceAll(s, "\\", "/")
		for strings.Contains(s, "//") {
			s = strings.ReplaceAll(s, "//", "/")
		}
		if len(s) > 1 {
			s = strings.TrimRight(s, "/")
		}
		return s
	}
	pathHasPrefixDir := func(fullPath, dirPrefix string) bool {
		if fullPath == "" || dirPrefix == "" {
			return false
		}
		if dirPrefix == "/" {
			return strings.HasPrefix(fullPath, "/")
		}
		return fullPath == dirPrefix || strings.HasPrefix(fullPath, dirPrefix+"/")
	}
	strField := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, has := m[k]; has && v != nil {
				sv := strings.TrimSpace(fmt.Sprint(v))
				if sv != "" && sv != "<nil>" {
					return sv
				}
			}
		}
		return ""
	}
	intPriority := func(v any) int {
		switch x := v.(type) {
		case int:
			return x
		case int64:
			return int(x)
		case float64:
			return int(x)
		case string:
			n, _ := strconv.Atoi(strings.TrimSpace(x))
			return n
		}
		return 0
	}

	normSrc := normSlashPath(srcPath)
	normDest := normSlashPath(destPath)
	normSrcStor := normalizeManualStorageSlug(srcStorage)
	normDestStor := normalizeManualStorageSlug(destStorage)

	var (
		bestDestEntry     map[string]any
		bestDestLen       = -1
		bestDestSpec      = -1
		bestDestUnmatched = 0
		bestDestPrio      = 0

		bestSrcEntry     map[string]any
		bestSrcLen       = -1
		bestSrcSpec      = -1
		bestSrcUnmatched = 0
		bestSrcPrio      = 0

		genericFallback  map[string]any
		genericSpec      = -1
		genericUnmatched = 0
		genericPrio      = 0
	)

	for _, item := range directories {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		if en, has := m["enabled"]; has {
			if b, okB := coerceFlexBool(en); okB && !b {
				continue
			}
		}
		if !domain.IsDirectoryRuleEnabledForTransfer(strField(m, "monitor_type")) {
			continue
		}
		if normDestStor != "" && directoryRuleDestStorage(m) != normDestStor {
			continue
		}
		mediaOK, specScore, unmatched := domain.MatchDirectoryRuleMedia(m, mediaType, mediaCategory)
		if !mediaOK {
			continue
		}
		prio := intPriority(m["priority"])

		lp := normSlashPath(strField(m, "library_path", "dir_dest_path"))
		dl := normSlashPath(strField(m, "download_path", "dir_src_path"))

		if normDest != "" && lp != "" && pathHasPrefixDir(normDest, lp) {
			lpLen := len(lp)
			if lpLen > bestDestLen ||
				(lpLen == bestDestLen && domain.IsBetterDirectoryRuleCandidate(bestDestEntry != nil, specScore, unmatched, prio, bestDestSpec, bestDestUnmatched, bestDestPrio)) {
				bestDestLen = lpLen
				bestDestSpec = specScore
				bestDestUnmatched = unmatched
				bestDestPrio = prio
				bestDestEntry = m
			}
		}
		if normSrc != "" && dl != "" && (normSrcStor == "" || directoryRuleSrcStorage(m) == normSrcStor) && pathHasPrefixDir(normSrc, dl) {
			dlLen := len(dl)
			if dlLen > bestSrcLen ||
				(dlLen == bestSrcLen && domain.IsBetterDirectoryRuleCandidate(bestSrcEntry != nil, specScore, unmatched, prio, bestSrcSpec, bestSrcUnmatched, bestSrcPrio)) {
				bestSrcLen = dlLen
				bestSrcSpec = specScore
				bestSrcUnmatched = unmatched
				bestSrcPrio = prio
				bestSrcEntry = m
			}
		}
		if lp == "" && dl == "" {
			if domain.IsBetterDirectoryRuleCandidate(genericFallback != nil, specScore, unmatched, prio, genericSpec, genericUnmatched, genericPrio) {
				genericSpec = specScore
				genericUnmatched = unmatched
				genericPrio = prio
				genericFallback = m
			}
		}
	}
	if bestDestEntry != nil {
		return bestDestEntry
	}
	if bestSrcEntry != nil {
		return bestSrcEntry
	}
	return genericFallback
}

// resolveSafeFallbackManualSourceRoot 为不在已配置 Directories.download_path 内的手动 move 整理推导受限父目录清理边界（stopRoot）。
// 四重安全红线（D1-02(b)）：
// 1. 严禁触碰系统目录（/etc, /usr, /bin, /sbin, /lib, /boot, /dev, /proc, /sys, /root, /System, /Library, /Applications, /var/lib 等）；
// 2. 最小深度保护：允许被回收的目录必须 >= 3 层路径段（其 stopRoot 至少 2 层），绝不删除 /downloads 或 /mnt/downloads 等顶层挂载根/共享目录；
// 3. 严禁将已配置的媒体库根、下载根、STRM 根、ConfigDir、LogDir 或其祖先目录纳入可回收范围；
// 4. 仅允许单级（单文件父目录）或用户显式选中的安全子目录回收，绝不向上无界穿透。
func (s *Server) resolveSafeFallbackManualSourceRoot(srcPath, searchRoot string, isBlurayDir bool) string {
	protected := make([]string, 0, 12)
	addProtected := func(raw string) {
		c := filepath.Clean(strings.TrimSpace(raw))
		if c == "" || c == "." || c == "/" || !filepath.IsAbs(c) {
			return
		}
		protected = append(protected, c)
	}
	allCfgRoots, _ := s.listConfiguredTransferRoots()
	for _, r := range allCfgRoots {
		addProtected(r)
	}
	if s.deps.TransferChain != nil {
		proj := s.deps.TransferChain.Projector()
		addProtected(proj.LocalRoot)
		addProtected(proj.StrmRoot)
	}
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil {
		boot := s.deps.Config.Bootstrap
		addProtected(boot.ConfigDir)
		addProtected(boot.LogDir)
	}
	if s.deps.Downloader != nil {
		for _, dlName := range s.deps.Downloader.ListNames() {
			if cfg, ok := s.deps.Downloader.GetConfig(dlName); ok {
				addProtected(cfg.DownloadRoot)
			}
		}
	}
	return ResolveSafeFallbackManualSourceRoot(srcPath, searchRoot, isBlurayDir, protected)
}

// ResolveSafeFallbackManualSourceRoot 纯函数版安全边界推导（供单测与手动 move 复用）。
func ResolveSafeFallbackManualSourceRoot(srcPath, searchRoot string, isBlurayDir bool, protectedRoots []string) string {
	cleanSrc := filepath.Clean(strings.TrimSpace(srcPath))
	if cleanSrc == "" || cleanSrc == "." || cleanSrc == "/" || !filepath.IsAbs(cleanSrc) || domain.HasDotDotSegment(cleanSrc) {
		return ""
	}
	srcParent := filepath.Dir(cleanSrc)
	anchor := filepath.Clean(strings.TrimSpace(searchRoot))
	if anchor == "" || anchor == "." || !filepath.IsAbs(anchor) || domain.HasDotDotSegment(anchor) {
		anchor = srcParent
	}

	// BDMV 单盘直接选盘移动时，原盘目录本身已移走，直接父目录是容器目录，绝不越界删除容器目录；
	// 仅当用户显式选中更上层包裹目录（dirExpanded）时才允许回收该包裹目录。
	if isBlurayDir && strings.EqualFold(filepath.ToSlash(anchor), filepath.ToSlash(srcParent)) {
		return ""
	}

	isProtectedOrAncestor := func(candidate string) bool {
		candSlash := strings.TrimRight(strings.ToLower(filepath.ToSlash(filepath.Clean(candidate))), "/")
		if candSlash == "" || candSlash == "/" {
			return true
		}
		for _, p := range protectedRoots {
			cp := filepath.Clean(strings.TrimSpace(p))
			if cp == "" || cp == "." || cp == "/" || !filepath.IsAbs(cp) {
				continue
			}
			pSlash := strings.TrimRight(strings.ToLower(filepath.ToSlash(cp)), "/")
			// candidate 等于受保护目录，或者是受保护目录的祖先，均禁止清理
			if candSlash == pSlash || strings.HasPrefix(pSlash, candSlash+"/") {
				return true
			}
		}
		return false
	}

	isDisallowedSystemDir := func(candidate string) bool {
		sl := strings.TrimRight(strings.ToLower(filepath.ToSlash(filepath.Clean(candidate))), "/")
		if sl == "" || sl == "/" {
			return true
		}
		disallowed := []string{
			"/etc", "/private/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64",
			"/boot", "/dev", "/proc", "/sys", "/root",
			"/system", "/library", "/applications",
			"/var/log", "/var/lib", "/var/run", "/var/db", "/var/spool", "/var/cache",
			"/private/var/log", "/private/var/lib", "/private/var/run", "/private/var/db", "/private/var/spool", "/private/var/cache",
		}
		for _, bad := range disallowed {
			if sl == bad || strings.HasPrefix(sl, bad+"/") {
				return true
			}
		}
		return false
	}

	pathDepth := func(p string) int {
		trimmed := strings.Trim(filepath.ToSlash(filepath.Clean(p)), "/")
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "/"))
	}

	// 若 anchor 属于受保护目录、系统目录、或深度 < 3（如 /downloads、/mnt/downloads 等顶层挂载根/共享目录）：
	// 当 src 位于 anchor 的更深子目录（目录展开场景，如选中 /mnt/downloads 整理其下 MovieA/MovieA.mkv）时，
	// 仅允许以 anchor 本身作为 stopRoot 回收子目录 MovieA，绝对保护 anchor 本身不被删。
	if isDisallowedSystemDir(anchor) {
		return ""
	}
	anchorDepth := pathDepth(anchor)
	if anchorDepth < 3 || isProtectedOrAncestor(anchor) {
		if pathStrictlyUnderRoot(srcParent, anchor) && anchorDepth >= 2 && !isDisallowedSystemDir(srcParent) && !isProtectedOrAncestor(srcParent) {
			return anchor
		}
		return ""
	}

	parentStop := filepath.Dir(anchor)
	if parentStop == anchor || pathDepth(parentStop) < 2 || isDisallowedSystemDir(parentStop) {
		return ""
	}
	return parentStop
}

// resolveDirectoryFolderFlagsForItem 结合具体源路径、源存储、媒体类型、二级分类与目标存储/根目录，
// 精准解析该条目对应的「按类型目录 / 按二级分类目录」开关，避免空 destRoot 或跨存储同路径误借用规则造成套娃路径。
func (s *Server) resolveDirectoryFolderFlagsForItem(
	ctx context.Context,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	destStorage string,
	destRoot string,
	reqType, reqCat *bool,
) (useTypeFolder bool, useCategoryFolder bool) {
	if reqType != nil && reqCat != nil {
		return *reqType, *reqCat
	}
	chosen := s.matchDirectoryRuleEntryForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, destStorage, destRoot)
	// 当目标为云盘存储且未在 Directories 中配置同目标存储专属规则时，
	// 与 resolveManualItemTransferPolicyForStorage 保持同源一致：放宽 destStorage="" 跨存储回退匹配源目录/媒体规则，
	// 继承其 library_type_folder / library_category_folder 开关，避免跨云手动/重新整理丢失一级类型目录。
	if chosen == nil && IsSupportedCloudStorage(normalizeManualStorageSlug(destStorage)) {
		chosen = s.matchDirectoryRuleEntryForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, "", destRoot)
	}
	if chosen != nil {
		useTypeFolder = false
		useCategoryFolder = true
		if v, exists := chosen["library_type_folder"]; exists {
			if b, isB := v.(bool); isB {
				useTypeFolder = b
			}
		}
		if v, exists := chosen["library_category_folder"]; exists {
			if b, isB := v.(bool); isB {
				useCategoryFolder = b
			}
		}
		if reqType != nil {
			useTypeFolder = *reqType
		}
		if reqCat != nil {
			useCategoryFolder = *reqCat
		}
		return useTypeFolder, useCategoryFolder
	}
	return s.resolveDirectoryFolderFlags(ctx, destStorage, destRoot, reqType, reqCat)
}

func (s *Server) matchDirectoryRuleForManual(
	ctx context.Context,
	srcPath string,
	mediaType domain.MediaType,
	mediaCategory string,
) (storage string, root string, ok bool) {
	st, lp, _, matched := s.matchDirectoryRuleWithTransferTypeForManual(ctx, srcPath, mediaType, mediaCategory)
	return st, lp, matched
}

func (s *Server) matchDirectoryRuleWithTransferTypeForManual(
	ctx context.Context,
	srcPath string,
	mediaType domain.MediaType,
	mediaCategory string,
) (storage string, root string, transferType string, ok bool) {
	return s.matchDirectoryRuleWithTransferTypeForManualWithStorage(ctx, srcPath, "", mediaType, mediaCategory, "")
}

func (s *Server) matchDirectoryRuleWithTransferTypeForManualWithStorage(
	ctx context.Context,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	destStorage string,
) (storage string, root string, transferType string, ok bool) {
	chosen := s.matchDirectoryRuleEntryForManualWithStorage(ctx, srcPath, srcStorage, mediaType, mediaCategory, destStorage, "")
	if chosen == nil {
		return "", "", "", false
	}
	strField := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, has := m[k]; has && v != nil {
				sv := strings.TrimSpace(fmt.Sprint(v))
				if sv != "" && sv != "<nil>" {
					return sv
				}
			}
		}
		return ""
	}
	st := normalizeManualStorageSlug(strField(chosen, "library_storage", "dir_dest_storage"))
	lp := strField(chosen, "library_path", "dir_dest_path")
	tt := strings.ToLower(strField(chosen, "transfer_type", "dir_transfer_type"))
	return st, lp, tt, st != "" || lp != "" || tt != ""
}

func (s *Server) matchDirectoryRuleEntryForManual(
	ctx context.Context,
	srcPath string,
	mediaType domain.MediaType,
	mediaCategory string,
	destRoot string,
) map[string]any {
	return s.matchDirectoryRuleEntryForManualWithStorage(ctx, srcPath, "", mediaType, mediaCategory, "", destRoot)
}

func (s *Server) matchDirectoryRuleEntryForManualWithStorage(
	ctx context.Context,
	srcPath string,
	srcStorage string,
	mediaType domain.MediaType,
	mediaCategory string,
	destStorage string,
	destRoot string,
) map[string]any {
	if s.deps.DB == nil {
		return nil
	}
	raw, exists, err := s.deps.DB.GetConfig(ctx, "Directories")
	if err != nil || !exists || raw == nil {
		return nil
	}
	arr, isArr := raw.([]any)
	if !isArr || len(arr) == 0 {
		return nil
	}
	cleanSrc := filepath.Clean(strings.TrimSpace(srcPath))
	normDest := strings.TrimRight(strings.TrimSpace(destRoot), "/")
	normSrcStor := normalizeManualStorageSlug(srcStorage)
	normDestStor := normalizeManualStorageSlug(destStorage)

	strField := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, has := m[k]; has && v != nil {
				sv := strings.TrimSpace(fmt.Sprint(v))
				if sv != "" && sv != "<nil>" {
					return sv
				}
			}
		}
		return ""
	}
	intPriority := func(v any) int {
		switch x := v.(type) {
		case int:
			return x
		case int64:
			return int(x)
		case float64:
			return int(x)
		case string:
			n, _ := strconv.Atoi(strings.TrimSpace(x))
			return n
		}
		return 0
	}

	var (
		exactDestEntry     map[string]any
		exactDestSpec      = -1
		exactDestUnmatched = 0
		exactDestPrio      = 0

		bestEntry     map[string]any
		bestLen       = -1
		bestSpec      = -1
		bestUnmatched = 0
		bestPrio      = 0

		mediaFallback     map[string]any
		fallbackSpec      = -1
		fallbackUnmatched = 0
		fallbackPrio      = 0

		genericFallback  map[string]any
		genericSpec      = -1
		genericUnmatched = 0
		genericPrio      = 0
	)
	for _, item := range arr {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		if en, has := m["enabled"]; has {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		if !domain.IsDirectoryRuleEnabledForTransfer(strField(m, "monitor_type")) {
			continue
		}
		if normDestStor != "" && directoryRuleDestStorage(m) != normDestStor {
			continue
		}
		mediaOK, specScore, unmatched := domain.MatchDirectoryRuleMedia(m, mediaType, mediaCategory)
		if !mediaOK {
			continue
		}
		prio := intPriority(m["priority"])

		if normDest != "" {
			lp := strings.TrimRight(strField(m, "library_path", "dir_dest_path"), "/")
			if lp != "" && lp == normDest {
				if domain.IsBetterDirectoryRuleCandidate(exactDestEntry != nil, specScore, unmatched, prio, exactDestSpec, exactDestUnmatched, exactDestPrio) {
					exactDestSpec = specScore
					exactDestUnmatched = unmatched
					exactDestPrio = prio
					exactDestEntry = m
				}
			}
		}

		dlPath := strField(m, "download_path", "dir_src_path")
		if dlPath == "" {
			if domain.IsBetterDirectoryRuleCandidate(genericFallback != nil, specScore, unmatched, prio, genericSpec, genericUnmatched, genericPrio) {
				genericSpec = specScore
				genericUnmatched = unmatched
				genericPrio = prio
				genericFallback = m
			}
		} else if cleanSrc != "" && cleanSrc != "." && (normSrcStor == "" || directoryRuleSrcStorage(m) == normSrcStor) {
			cleanDL := filepath.Clean(dlPath)
			if cleanSrc == cleanDL || strings.HasPrefix(cleanSrc, cleanDL+string(filepath.Separator)) {
				dlLen := len(cleanDL)
				if dlLen > bestLen ||
					(dlLen == bestLen && domain.IsBetterDirectoryRuleCandidate(bestEntry != nil, specScore, unmatched, prio, bestSpec, bestUnmatched, bestPrio)) {
					bestLen = dlLen
					bestSpec = specScore
					bestUnmatched = unmatched
					bestPrio = prio
					bestEntry = m
				}
				continue
			}
		}
		// 若未命中 download_path，则当规则明确匹配了媒体类型/二级分类时作为次优候选
		if specScore > 0 && domain.IsBetterDirectoryRuleCandidate(mediaFallback != nil, specScore, unmatched, prio, fallbackSpec, fallbackUnmatched, fallbackPrio) {
			fallbackSpec = specScore
			fallbackUnmatched = unmatched
			fallbackPrio = prio
			mediaFallback = m
		}
	}
	if exactDestEntry != nil {
		return exactDestEntry
	}
	if bestEntry != nil {
		return bestEntry
	}
	if mediaFallback != nil {
		return mediaFallback
	}
	return genericFallback
}

type manualTransferTaskObserverKey struct{}

func isManualCloudUploadOrRapidMode(mode chain.TransferMode) bool {
	switch mode {
	case chain.TransferModeLocalUpload115, chain.TransferModeLocalRapid115,
		chain.TransferModeLocalUpload139, chain.TransferModeLocalRapid139,
		chain.TransferModeLocalUploadGuangya, chain.TransferModeLocalRapidGuangya,
		chain.TransferModeLocalUploadGDrive:
		return true
	default:
		return false
	}
}

func cloudStorageSlugAliases(normSlug string) []string {
	switch NormalizeCloudStorageSlug(normSlug) {
	case "u115":
		return []string{"u115", "115"}
	case "u139":
		return []string{"u139", "139", "139yun", "cloud139", "mobile139"}
	case "guangya":
		return []string{"guangya", "guangyapan", "uguangya", "gyp", "gy"}
	case "gdrive":
		return []string{"gdrive", "googledrive", "google_drive", "google-drive", "google drive", "gd", "cloudgdrive", "谷歌云盘"}
	default:
		s := strings.ToLower(strings.TrimSpace(normSlug))
		if s == "" {
			return nil
		}
		return []string{s}
	}
}

func directoryRuleDestStorage(m map[string]any) string {
	for _, k := range []string{"library_storage", "dir_dest_storage"} {
		if v, has := m[k]; has && v != nil {
			if st := normalizeManualStorageSlug(fmt.Sprint(v)); st != "" {
				return st
			}
		}
	}
	return "local"
}

func directoryRuleSrcStorage(m map[string]any) string {
	for _, k := range []string{"storage", "dir_src_storage"} {
		if v, has := m[k]; has && v != nil {
			if st := normalizeManualStorageSlug(fmt.Sprint(v)); st != "" {
				return st
			}
		}
	}
	return "local"
}

type cloudManualSrcMeta struct {
	FileID string
	Name   string
	Path   string
	Size   int64
	IsDir  bool
}

// verifyAndResolveCloudManualSrcItem 在云盘手动整理前补齐并交叉校验源文件 fileid 与 effectiveSrcPath 的归属一致性。
// 若调用方显式携带了非空 remoteFileID，则必须经目录权威列表或 GetItemStrict 确认该 fileid 确实归属 effectiveSrcPath，
// 任何缺失、不匹配或校验失败均 Fail-Closed 返回明确错误，防止误改名/移动无关云端文件。
func verifyAndResolveCloudManualSrcItem(
	storageLabel string,
	effectiveSrcPath string,
	remoteFileID string,
	fileSize int64,
	dirItems []cloudManualSrcMeta,
	strictLookup func() (*cloudManualSrcMeta, error),
) (resolvedFID string, resolvedSize int64, isDir bool, verifyErr string) {
	resolvedFID = strings.TrimSpace(remoteFileID)
	resolvedSize = fileSize
	normSrcPath := normalizeHistoryCloudPath(effectiveSrcPath)
	targetBase := path.Base(normSrcPath)

	if resolvedFID != "" {
		var exactMatch *cloudManualSrcMeta
		for i := range dirItems {
			ci := &dirItems[i]
			if !strings.EqualFold(ci.Name, targetBase) || strings.TrimSpace(ci.FileID) != resolvedFID {
				continue
			}
			if ap := strings.TrimSpace(ci.Path); ap != "" && normalizeHistoryCloudPath(ap) != normSrcPath {
				continue
			}
			exactMatch = ci
			break
		}
		if exactMatch != nil {
			if exactMatch.IsDir {
				return resolvedFID, resolvedSize, true, ""
			}
			if resolvedSize <= 0 && exactMatch.Size > 0 {
				resolvedSize = exactMatch.Size
			}
			return resolvedFID, resolvedSize, false, ""
		}

		// 目录列表中未证实 (path, fileid) 一致：必须经 GetItemStrict 权威交叉校验，失败即 Fail-Closed 拒绝。
		if strictLookup == nil {
			return resolvedFID, resolvedSize, false, fmt.Sprintf("%s源路径校验器不可用，无法确认文件 ID(%s) 与路径(%s) 归属一致，已拒绝整理", storageLabel, resolvedFID, effectiveSrcPath)
		}
		strictItem, err := strictLookup()
		if err != nil || strictItem == nil {
			if err != nil {
				return resolvedFID, resolvedSize, false, fmt.Sprintf("%s源路径校验失败，无法确认文件 ID(%s) 与路径(%s) 归属一致（%v），已拒绝整理", storageLabel, resolvedFID, effectiveSrcPath, err)
			}
			return resolvedFID, resolvedSize, false, fmt.Sprintf("%s源路径不存在，无法确认文件 ID(%s) 与路径(%s) 归属一致，已拒绝整理", storageLabel, resolvedFID, effectiveSrcPath)
		}
		if strictItem.IsDir {
			return resolvedFID, resolvedSize, true, ""
		}
		actualFID := strings.TrimSpace(strictItem.FileID)
		if actualFID == "" || actualFID != resolvedFID {
			return resolvedFID, resolvedSize, false, fmt.Sprintf("%s源文件 ID(%s) 与路径(%s) 实际文件 ID(%s) 不一致，已拒绝整理以防误操作无关文件", storageLabel, resolvedFID, effectiveSrcPath, actualFID)
		}
		if ap := strings.TrimSpace(strictItem.Path); ap != "" && normalizeHistoryCloudPath(ap) != normSrcPath {
			return resolvedFID, resolvedSize, false, fmt.Sprintf("%s源文件实际路径(%s) 与请求路径(%s) 不一致，已拒绝整理", storageLabel, ap, effectiveSrcPath)
		}
		if resolvedSize <= 0 && strictItem.Size > 0 {
			resolvedSize = strictItem.Size
		}
		return resolvedFID, resolvedSize, false, ""
	}

	for _, ci := range dirItems {
		if strings.EqualFold(ci.Name, targetBase) {
			if ci.IsDir {
				return resolvedFID, resolvedSize, true, ""
			}
			if resolvedFID == "" && strings.TrimSpace(ci.FileID) != "" {
				resolvedFID = strings.TrimSpace(ci.FileID)
			}
			if resolvedSize <= 0 && ci.Size > 0 {
				resolvedSize = ci.Size
			}
			break
		}
	}
	if (resolvedFID == "" || resolvedSize <= 0) && strictLookup != nil {
		if item, ierr := strictLookup(); ierr == nil && item != nil {
			if item.IsDir {
				return resolvedFID, resolvedSize, true, ""
			}
			if resolvedSize <= 0 && item.Size > 0 {
				resolvedSize = item.Size
			}
			if resolvedFID == "" && strings.TrimSpace(item.FileID) != "" {
				resolvedFID = strings.TrimSpace(item.FileID)
			}
		}
	}
	return resolvedFID, resolvedSize, false, ""
}

// unused strconv guard
var _ = strconv.Itoa
