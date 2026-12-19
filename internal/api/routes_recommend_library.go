package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

const (
	defaultLibraryRecommendCacheTTL    = 5 * time.Minute
	maxLibraryRecommendCacheBuckets    = 64
	defaultLibraryRecommendPageCount   = 20
	maxLibraryRecommendPageCount       = 50
	maxLibraryRecommendBackdropEnrich  = 20
)

// LibraryRecommendSource 对外暴露的安全本地媒体库推荐源描述（严禁包含宿主机物理路径）。
type LibraryRecommendSource struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	MediaType     string `json:"media_type,omitempty"`
	MediaCategory string `json:"media_category,omitempty"`
	Storage       string `json:"storage"`
}

// LibraryRecommendItem 与在线 DiscoverItem / 前端 DashboardRecommendItem 兼容的本地媒体库推荐条目。
type LibraryRecommendItem struct {
	Source            string           `json:"source"`
	Type              domain.MediaType `json:"type"`
	Title             string           `json:"title"`
	OriginalTitle     string           `json:"original_title,omitempty"`
	Year              string           `json:"year,omitempty"`
	TMDBID            int              `json:"tmdb_id,omitempty"`
	IMDBID            string           `json:"imdb_id,omitempty"`
	TVDBID            string           `json:"tvdb_id,omitempty"`
	DoubanID          string           `json:"douban_id,omitempty"`
	BangumiID         int              `json:"bangumi_id,omitempty"`
	AniListID         int              `json:"anilist_id,omitempty"`
	MediaID           string           `json:"media_id,omitempty"`
	MediaIDPrefix     string           `json:"mediaid_prefix,omitempty"`
	Category          string           `json:"category,omitempty"`
	PosterPath        string           `json:"poster_path,omitempty"`
	BackdropPath      string           `json:"backdrop_path,omitempty"`
	Overview          string           `json:"overview,omitempty"`
	VoteAverage       float64          `json:"vote_average,omitempty"`
	FromLibrary       bool             `json:"from_library"`
	LibraryID         string           `json:"library_id,omitempty"`
	LibraryName       string           `json:"library_name,omitempty"`
	LibraryStorage    string           `json:"library_storage,omitempty"`
	MediaServerItemID string           `json:"mediaserver_item_id,omitempty"`
	AddedAt           string           `json:"added_at,omitempty"`

	// 仅限服务端内部用于构造受控图片代理回落 URL，严禁序列化输出。
	mediaServerName           string   `json:"-"`
	mediaServerBackdropTags   []string `json:"-"`
	mediaServerHasBackdropKey bool     `json:"-"`
	mediaServerPrimaryTag     string   `json:"-"`
}

// configuredLibrarySource 仅在服务端内存使用的白名单目录配置（LibraryPath 绝不对外序列化）。
type configuredLibrarySource struct {
	ID            string
	Name          string
	MediaType     domain.MediaType
	MediaCategory string
	Storage       string
	LibraryPath   string
}

type libraryRecommendCacheEntry struct {
	items     []LibraryRecommendItem
	expiresAt time.Time
}

func (s *Server) invalidateLibraryRecommendCache() {
	if s == nil {
		return
	}
	s.libRecommendMu.Lock()
	s.libRecommendCache = nil
	s.libRecommendMu.Unlock()
}

func (s *Server) libraryRecommendTTL() time.Duration {
	if s != nil && s.libRecommendTTL > 0 {
		return s.libRecommendTTL
	}
	return defaultLibraryRecommendCacheTTL
}

// normalizeLibraryStorage 将 Directories 与 transferhistory 中的存储标识归一化为标准 slug。
func normalizeLibraryStorage(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "local", "本地":
		return "local"
	case "115", "u115", "115网盘":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "移动云盘":
		return "u139"
	default:
		return s
	}
}

// normalizeLibraryPath 严格规范化绝对路径，拒绝空字节、相对路径与任意 ".." 路径穿越段。
func normalizeLibraryPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", false
	}
	unified := strings.ReplaceAll(trimmed, `\`, "/")
	for _, seg := range strings.Split(unified, "/") {
		if seg == ".." {
			return "", false
		}
	}
	isPOSIXAbs := strings.HasPrefix(unified, "/")
	isWinDriveAbs := len(unified) >= 3 &&
		((unified[0] >= 'a' && unified[0] <= 'z') || (unified[0] >= 'A' && unified[0] <= 'Z')) &&
		unified[1] == ':' && unified[2] == '/'
	if !isPOSIXAbs && !isWinDriveAbs {
		return "", false
	}
	cleaned := path.Clean(unified)
	if cleaned == "." || cleaned == "" {
		return "", false
	}
	if len(cleaned) > 1 && strings.HasSuffix(cleaned, "/") {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned, true
}

func buildSafeLibrarySourceID(storage, normPath string) string {
	sum := sha256.Sum256([]byte(storage + "\x00" + normPath))
	return "lib-" + hex.EncodeToString(sum[:6])
}

func isDirectoryEntryEnabled(item map[string]any) bool {
	raw, exists := item["enabled"]
	if !exists || raw == nil {
		return true
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		low := strings.ToLower(strings.TrimSpace(v))
		return low != "false" && low != "0"
	case float64:
		return v != 0
	case int:
		return v != 0
	default:
		return true
	}
}

func mapStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	raw, ok := m[key]
	if !ok || raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(raw))
}

// loadConfiguredLibrarySources 从系统配置 Directories 提取启用的白名单媒体库目录（按配置顺序去重）。
func (s *Server) loadConfiguredLibrarySources(ctx context.Context) []configuredLibrarySource {
	if s == nil || s.deps.DB == nil {
		return nil
	}
	rawDirs := s.loadConfigMapSlice(ctx, "Directories")
	if len(rawDirs) == 0 {
		return nil
	}

	out := make([]configuredLibrarySource, 0, len(rawDirs))
	idxByKey := make(map[string]int, len(rawDirs))

	for _, item := range rawDirs {
		if !isDirectoryEntryEnabled(item) {
			continue
		}
		normPath, ok := normalizeLibraryPath(mapStringField(item, "library_path"))
		if !ok {
			continue
		}
		rawLibStorage := mapStringField(item, "library_storage")
		if rawLibStorage == "" {
			rawLibStorage = mapStringField(item, "storage")
		}
		storage := normalizeLibraryStorage(rawLibStorage)

		name := mapStringField(item, "name")
		if name == "" {
			base := path.Base(normPath)
			if base != "" && base != "/" && base != "." {
				name = base
			} else {
				name = "媒体库"
			}
		}

		dedupKey := storage + "\x00" + normPath
		if prevIdx, exists := idxByKey[dedupKey]; exists {
			if out[prevIdx].Name == "" && name != "" {
				out[prevIdx].Name = name
			}
			continue
		}

		mtype := domain.NormalizeMediaType(mapStringField(item, "media_type"))
		idxByKey[dedupKey] = len(out)
		out = append(out, configuredLibrarySource{
			ID:            buildSafeLibrarySourceID(storage, normPath),
			Name:          name,
			MediaType:     mtype,
			MediaCategory: mapStringField(item, "media_category"),
			Storage:       storage,
			LibraryPath:   normPath,
		})
	}
	return out
}

func (c configuredLibrarySource) toPublic() LibraryRecommendSource {
	var mt string
	if c.MediaType == domain.MediaTypeMovie || c.MediaType == domain.MediaTypeTV {
		mt = string(c.MediaType)
	}
	return LibraryRecommendSource{
		ID:            c.ID,
		Name:          c.Name,
		MediaType:     mt,
		MediaCategory: c.MediaCategory,
		Storage:       c.Storage,
	}
}

// handleRecommendLibrarySources 返回仪表板「我的媒体库」可选白名单源列表（严禁暴露底层物理路径）。
func (s *Server) handleRecommendLibrarySources(w http.ResponseWriter, r *http.Request) {
	dirs := s.loadConfiguredLibrarySources(r.Context())
	out := make([]LibraryRecommendSource, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, d.toPublic())
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRecommendLibrary 提供零扫盘的本地媒体库推荐接口，支持按目录白名单筛选、最近入库与随机漫游。
func (s *Server) handleRecommendLibrary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	qv := r.URL.Query()

	allDirs := s.loadConfiguredLibrarySources(ctx)

	rawPath := strings.TrimSpace(qv.Get("path"))
	rawLibrary := strings.TrimSpace(qv.Get("library"))

	// 1. 严格校验 path 参数（兼容入口：仅放行精确命中 Directories.library_path 白名单的规范化路径）
	var pathMatchedIDs map[string]struct{}
	if rawPath != "" {
		normPath, ok := normalizeLibraryPath(rawPath)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "无效的媒体库路径参数")
			return
		}
		pathMatchedIDs = make(map[string]struct{})
		for _, d := range allDirs {
			if d.LibraryPath == normPath {
				pathMatchedIDs[d.ID] = struct{}{}
			}
		}
		if len(pathMatchedIDs) == 0 {
			writeDetailError(w, http.StatusBadRequest, "请求的媒体库路径未在已配置目录白名单中")
			return
		}
	}

	// 2. 校验并解析 library 参数（支持单个或逗号分隔多个源 ID 或目录名；拒绝路径穿越/分隔符注入）
	var libraryMatchedIDs map[string]struct{}
	libraryExplicitlyFiltered := false
	if rawLibrary != "" {
		tokens := strings.Split(rawLibrary, ",")
		libraryMatchedIDs = make(map[string]struct{})
		hasAll := false
		for _, rawTok := range tokens {
			tok := strings.TrimSpace(rawTok)
			if tok == "" {
				continue
			}
			if strings.Contains(tok, "..") || strings.ContainsAny(tok, "/\\\x00") {
				writeDetailError(w, http.StatusBadRequest, "无效的媒体库标识参数")
				return
			}
			if strings.EqualFold(tok, "all") {
				hasAll = true
				continue
			}
			libraryExplicitlyFiltered = true
			for _, d := range allDirs {
				if d.ID == tok || strings.EqualFold(d.Name, tok) {
					libraryMatchedIDs[d.ID] = struct{}{}
				}
			}
		}
		if hasAll {
			libraryExplicitlyFiltered = false
			libraryMatchedIDs = nil
		}
	}

	if len(allDirs) == 0 {
		writeJSON(w, http.StatusOK, []LibraryRecommendItem{})
		return
	}

	// 3. 计算最终选中的白名单目录集合
	selectedIDs := make(map[string]struct{}, len(allDirs))
	for _, d := range allDirs {
		if pathMatchedIDs != nil {
			if _, ok := pathMatchedIDs[d.ID]; !ok {
				continue
			}
		}
		if libraryExplicitlyFiltered {
			if _, ok := libraryMatchedIDs[d.ID]; !ok {
				continue
			}
		}
		selectedIDs[d.ID] = struct{}{}
	}
	if len(selectedIDs) == 0 {
		writeJSON(w, http.StatusOK, []LibraryRecommendItem{})
		return
	}

	// 4. 解析排序与分页参数
	order := normalizeLibraryRecommendOrder(qv.Get("order"))
	count := parseIntQuery(r, "count", 0)
	if count <= 0 {
		count = parseIntQuery(r, "limit", defaultLibraryRecommendPageCount)
	}
	if count <= 0 {
		count = defaultLibraryRecommendPageCount
	}
	if count > maxLibraryRecommendPageCount {
		count = maxLibraryRecommendPageCount
	}
	page := parseIntQuery(r, "page", 1)
	if page < 1 {
		page = 1
	}

	// 5. 查缓存或执行零扫盘数据库聚合
	pool, err := s.getOrBuildLibraryRecommendPool(ctx, allDirs, selectedIDs)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询本地媒体库推荐失败")
		return
	}
	if len(pool) == 0 {
		writeJSON(w, http.StatusOK, []LibraryRecommendItem{})
		return
	}

	if order == "random" {
		shuffled := make([]LibraryRecommendItem, len(pool))
		copy(shuffled, pool)
		rand.Shuffle(len(shuffled), func(i, j int) {
			shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
		})
		if len(shuffled) > count {
			shuffled = shuffled[:count]
		}
		if shouldEnrichLibraryBackdrops(qv.Get("with_backdrop")) {
			s.enrichLibraryRecommendBackdrops(ctx, shuffled)
		}
		writeJSON(w, http.StatusOK, shuffled)
		return
	}

	start := (page - 1) * count
	if start >= len(pool) {
		writeJSON(w, http.StatusOK, []LibraryRecommendItem{})
		return
	}
	end := start + count
	if end > len(pool) {
		end = len(pool)
	}
	out := make([]LibraryRecommendItem, end-start)
	copy(out, pool[start:end])
	if shouldEnrichLibraryBackdrops(qv.Get("with_backdrop")) {
		s.enrichLibraryRecommendBackdrops(ctx, out)
	}
	writeJSON(w, http.StatusOK, out)
}

func shouldEnrichLibraryBackdrops(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func (s *Server) enrichLibraryRecommendBackdrops(ctx context.Context, items []LibraryRecommendItem) {
	if s == nil || len(items) == 0 {
		return
	}
	if s.deps.Metadata != nil {
		targets := make([]metadata.HeroBackdropTarget, len(items))
		for i, it := range items {
			targets[i] = metadata.HeroBackdropTarget{
				Type:          it.Type,
				Title:         it.Title,
				OriginalTitle: it.OriginalTitle,
				Year:          it.Year,
				TMDBID:        it.TMDBID,
				BackdropPath:  it.BackdropPath,
				PosterPath:    it.PosterPath,
				Overview:      it.Overview,
				VoteAverage:   it.VoteAverage,
			}
		}
		maxEnrich := len(items)
		if maxEnrich > maxLibraryRecommendBackdropEnrich {
			maxEnrich = maxLibraryRecommendBackdropEnrich
		}
		s.deps.Metadata.EnrichHeroBackdrops(ctx, targets, maxEnrich)
		for i := range items {
			if strings.TrimSpace(items[i].BackdropPath) == "" && strings.TrimSpace(targets[i].BackdropPath) != "" {
				items[i].BackdropPath = targets[i].BackdropPath
			}
			if strings.TrimSpace(items[i].PosterPath) == "" && strings.TrimSpace(targets[i].PosterPath) != "" {
				items[i].PosterPath = targets[i].PosterPath
			}
			if strings.TrimSpace(items[i].Overview) == "" && strings.TrimSpace(targets[i].Overview) != "" {
				items[i].Overview = targets[i].Overview
			}
			if items[i].VoteAverage <= 0 && targets[i].VoteAverage > 0 {
				items[i].VoteAverage = targets[i].VoteAverage
			}
		}
	}

	// TMDB 未命中、无 TMDBID、网络失败或未配置 TMDB Key 时，安全回落至后端受控媒体服务器图片代理端点
	for i := range items {
		s.applyMediaServerImageFallback(&items[i])
	}
}

func (s *Server) applyMediaServerImageFallback(item *LibraryRecommendItem) {
	if s == nil || item == nil || s.deps.MediaServer == nil {
		return
	}
	needBackdrop := strings.TrimSpace(item.BackdropPath) == ""
	needPoster := strings.TrimSpace(item.PosterPath) == ""
	if !needBackdrop && !needPoster {
		return
	}
	rawItemID := strings.TrimSpace(item.MediaServerItemID)
	if rawItemID == "" {
		return
	}
	cli := s.resolveMediaServerImageClient(item.mediaServerName)
	if cli == nil {
		return
	}
	effectiveID := rawItemID
	if _, isPlex := cli.(*mediaserver.PlexClient); isPlex {
		effectiveID = mediaserver.PlexRatingKey(rawItemID)
	}
	safeID, err := mediaserver.SanitizeItemID(effectiveID)
	if err != nil {
		return
	}
	serverName := strings.TrimSpace(cli.Config().Name)
	if serverName == "" {
		return
	}
	if needBackdrop {
		if len(item.mediaServerBackdropTags) > 0 {
			item.BackdropPath = buildSafeMediaServerImageProxyURL(safeID, "Backdrop", 1280, serverName, item.mediaServerBackdropTags[0])
		} else if !item.mediaServerHasBackdropKey {
			// 存量未重新同步的 mediaserveritem 记录：不带 tag 回落探测 Backdrop/0，若上游返回 404 则由前端自动降级到海报/占位
			item.BackdropPath = buildSafeMediaServerImageProxyURL(safeID, "Backdrop", 1280, serverName, "")
		}
	}
	if needPoster {
		item.PosterPath = buildSafeMediaServerImageProxyURL(safeID, "Primary", 500, serverName, item.mediaServerPrimaryTag)
	}
}

func buildSafeMediaServerImageProxyURL(safeEscapedItemID, imgType string, maxWidth int, serverName, rawTag string) string {
	q := url.Values{}
	q.Set("type", imgType)
	q.Set("maxWidth", strconv.Itoa(maxWidth))
	q.Set("server", serverName)
	if tag, err := mediaserver.SanitizeImageTag(rawTag); err == nil && tag != "" {
		q.Set("tag", tag)
	}
	return "/api/v1/mediaserver/image/" + safeEscapedItemID + "?" + q.Encode()
}

func normalizeLibraryRecommendOrder(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "random":
		return "random"
	case "", "recent", "added":
		return "recent"
	default:
		return "recent"
	}
}

func buildLibraryRecommendCacheKey(allDirs []configuredLibrarySource, selectedIDs map[string]struct{}) string {
	allParts := make([]string, 0, len(allDirs))
	for _, d := range allDirs {
		allParts = append(allParts, d.ID+":"+d.Name+":"+string(d.MediaType))
	}
	selParts := make([]string, 0, len(selectedIDs))
	for id := range selectedIDs {
		selParts = append(selParts, id)
	}
	sort.Strings(selParts)
	sum := sha256.Sum256([]byte(strings.Join(allParts, "|") + "##" + strings.Join(selParts, ",")))
	return hex.EncodeToString(sum[:16])
}

func (s *Server) getOrBuildLibraryRecommendPool(
	ctx context.Context,
	allDirs []configuredLibrarySource,
	selectedIDs map[string]struct{},
) ([]LibraryRecommendItem, error) {
	if s.deps.DB == nil {
		return []LibraryRecommendItem{}, nil
	}
	cacheKey := buildLibraryRecommendCacheKey(allDirs, selectedIDs)
	now := time.Now()

	s.libRecommendMu.RLock()
	if s.libRecommendCache != nil {
		if entry, ok := s.libRecommendCache[cacheKey]; ok && now.Before(entry.expiresAt) {
			items := entry.items
			s.libRecommendMu.RUnlock()
			return items, nil
		}
	}
	s.libRecommendMu.RUnlock()

	transfers, err := s.deps.DB.ListSuccessfulTransferLibraryCandidates(ctx, 0)
	if err != nil {
		return nil, err
	}
	msItems, err := s.deps.DB.ListMediaServerLibraryCandidates(ctx, 0)
	if err != nil {
		return nil, err
	}

	pool := aggregateLibraryRecommendItems(allDirs, selectedIDs, transfers, msItems)

	s.libRecommendMu.Lock()
	if s.libRecommendCache == nil {
		s.libRecommendCache = make(map[string]libraryRecommendCacheEntry)
	}
	if len(s.libRecommendCache) >= maxLibraryRecommendCacheBuckets {
		for k, v := range s.libRecommendCache {
			if !now.Before(v.expiresAt) {
				delete(s.libRecommendCache, k)
			}
		}
		if len(s.libRecommendCache) >= maxLibraryRecommendCacheBuckets {
			s.libRecommendCache = make(map[string]libraryRecommendCacheEntry)
		}
	}
	s.libRecommendCache[cacheKey] = libraryRecommendCacheEntry{
		items:     pool,
		expiresAt: now.Add(s.libraryRecommendTTL()),
	}
	s.libRecommendMu.Unlock()

	return pool, nil
}

// matchLibraryDirectoryByPath 按最长前缀优先将目标路径归属至已配置白名单目录（支持按存储隔离）。
func matchLibraryDirectoryByPath(allDirs []configuredLibrarySource, storage, rawItemPath string, matchStorage bool) (configuredLibrarySource, bool) {
	normItem, ok := normalizeLibraryPath(rawItemPath)
	if !ok {
		return configuredLibrarySource{}, false
	}
	normStorage := normalizeLibraryStorage(storage)

	var best configuredLibrarySource
	bestLen := -1
	for _, d := range allDirs {
		if matchStorage && d.Storage != normStorage {
			continue
		}
		if !isPathWithinLibraryRoot(normItem, d.LibraryPath) {
			continue
		}
		if len(d.LibraryPath) > bestLen {
			best = d
			bestLen = len(d.LibraryPath)
		}
	}
	return best, bestLen >= 0
}

func isPathWithinLibraryRoot(normItemPath, normRoot string) bool {
	if normRoot == "/" {
		return strings.HasPrefix(normItemPath, "/")
	}
	if normItemPath == normRoot {
		return true
	}
	return strings.HasPrefix(normItemPath, normRoot+"/")
}

func matchLibraryDirectoryByName(allDirs []configuredLibrarySource, rawLibraryName string) (configuredLibrarySource, bool) {
	target := strings.TrimSpace(rawLibraryName)
	if target == "" {
		return configuredLibrarySource{}, false
	}
	for _, d := range allDirs {
		if strings.EqualFold(d.Name, target) {
			return d, true
		}
	}
	return configuredLibrarySource{}, false
}

type parsedMediaServerNote struct {
	PosterPath           string
	BackdropPath         string
	Overview             string
	VoteAverage          float64
	PrimaryImageTag      string
	BackdropImageTags    []string
	HasBackdropImageTags bool
}

func extractMediaServerNoteMeta(rawNote string) parsedMediaServerNote {
	trimmed := strings.TrimSpace(rawNote)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return parsedMediaServerNote{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil || m == nil {
		return parsedMediaServerNote{}
	}
	var out parsedMediaServerNote
	for _, k := range []string{"poster_path", "poster", "image"} {
		if v := mapStringField(m, k); v != "" {
			out.PosterPath = v
			break
		}
	}
	for _, k := range []string{"backdrop_path", "backdrop"} {
		if v := mapStringField(m, k); v != "" {
			out.BackdropPath = v
			break
		}
	}
	for _, k := range []string{"overview", "Overview", "description", "summary"} {
		if v := mapStringField(m, k); v != "" {
			out.Overview = metadata.SanitizePlainTextOverview(v)
			break
		}
	}
	for _, k := range []string{"vote_average", "community_rating", "CommunityRating"} {
		rawVote, ok := m[k]
		if !ok || rawVote == nil {
			continue
		}
		switch v := rawVote.(type) {
		case float64:
			if v > 0 {
				out.VoteAverage = v
			}
		case string:
			if fv, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && fv > 0 {
				out.VoteAverage = fv
			}
		}
		if out.VoteAverage > 0 {
			break
		}
	}
	for _, k := range []string{"primary_image_tag", "PrimaryImageTag"} {
		if v := mapStringField(m, k); v != "" {
			if clean, err := mediaserver.SanitizeImageTag(v); err == nil && clean != "" {
				out.PrimaryImageTag = clean
				break
			}
		}
	}
	if out.PrimaryImageTag == "" {
		for _, k := range []string{"image_tags", "ImageTags"} {
			if rawMap, ok := m[k].(map[string]any); ok && rawMap != nil {
				for _, pk := range []string{"Primary", "primary"} {
					if v := mapStringField(rawMap, pk); v != "" {
						if clean, err := mediaserver.SanitizeImageTag(v); err == nil && clean != "" {
							out.PrimaryImageTag = clean
							break
						}
					}
				}
			}
			if out.PrimaryImageTag != "" {
				break
			}
		}
	}
	for _, k := range []string{"backdrop_image_tags", "BackdropImageTags"} {
		rawTags, exists := m[k]
		if !exists || rawTags == nil {
			continue
		}
		arr, ok := rawTags.([]any)
		if !ok {
			continue
		}
		out.HasBackdropImageTags = true
		tags := make([]string, 0, len(arr))
		for _, elem := range arr {
			s, ok := elem.(string)
			if !ok {
				continue
			}
			if clean, err := mediaserver.SanitizeImageTag(s); err == nil && clean != "" {
				tags = append(tags, clean)
			}
		}
		out.BackdropImageTags = tags
		break
	}
	return out
}

func normalizeWorkTitleKey(title string) string {
	var b strings.Builder
	b.Grow(len(title))
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func normalizeWorkYear(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 4 {
		prefix := trimmed[:4]
		if _, err := strconv.Atoi(prefix); err == nil {
			return prefix
		}
	}
	return ""
}

func normalizeWorkTypeKey(mt domain.MediaType) string {
	switch mt {
	case domain.MediaTypeMovie:
		return "movie"
	case domain.MediaTypeTV:
		return "tv"
	default:
		return "unknown"
	}
}

func resolveCandidateMediaType(rawType string, dirType domain.MediaType) domain.MediaType {
	mt := domain.NormalizeMediaType(rawType)
	if mt != domain.MediaTypeUnknown {
		return mt
	}
	if dirType == domain.MediaTypeMovie || dirType == domain.MediaTypeTV {
		return dirType
	}
	return domain.MediaTypeMovie
}

// aggregateLibraryRecommendItems 融合 transferhistory 与 mediaserveritem，按最长前缀白名单归属与作品级去重输出。
func aggregateLibraryRecommendItems(
	allDirs []configuredLibrarySource,
	selectedIDs map[string]struct{},
	transfers []db.TransferLibraryCandidate,
	msItems []db.MediaServerLibraryCandidate,
) []LibraryRecommendItem {
	type workEntry struct {
		item     LibraryRecommendItem
		titleKey string
	}

	entries := make([]*workEntry, 0, len(transfers)/2+len(msItems))
	byTMDB := make(map[string]*workEntry)
	byTitle := make(map[string]*workEntry)

	upsertWork := func(cand LibraryRecommendItem) {
		cand.Title = strings.TrimSpace(cand.Title)
		if cand.Title == "" {
			return
		}
		cand.Year = normalizeWorkYear(cand.Year)
		cand.Overview = metadata.SanitizePlainTextOverview(cand.Overview)
		typeKey := normalizeWorkTypeKey(cand.Type)
		normTitle := normalizeWorkTitleKey(cand.Title)
		titleKey := ""
		if normTitle != "" {
			titleKey = typeKey + ":" + normTitle + ":" + cand.Year
		}
		tmdbKey := ""
		if cand.TMDBID > 0 {
			tmdbKey = fmt.Sprintf("%s:%d", typeKey, cand.TMDBID)
		}

		var target *workEntry
		if tmdbKey != "" {
			target = byTMDB[tmdbKey]
		}
		if target == nil && titleKey != "" {
			if existing := byTitle[titleKey]; existing != nil {
				// 仅当已有条目无 TMDBID 或 TMDBID 相同才按片名+年份合并，避免不同作品碰撞
				if existing.item.TMDBID == 0 || cand.TMDBID == 0 || existing.item.TMDBID == cand.TMDBID {
					target = existing
				}
			}
		}

		if target == nil {
			w := &workEntry{
				item:     cand,
				titleKey: titleKey,
			}
			entries = append(entries, w)
			if tmdbKey != "" {
				byTMDB[tmdbKey] = w
			}
			if titleKey != "" {
				byTitle[titleKey] = w
			}
			return
		}

		mergeLibraryRecommendItem(&target.item, cand)
		if tmdbKey != "" && byTMDB[tmdbKey] == nil {
			byTMDB[tmdbKey] = target
		}
		if titleKey != "" && byTitle[titleKey] == nil {
			byTitle[titleKey] = target
		}
	}

	// 1. transferhistory（按 date DESC, id DESC 输入）
	for _, tr := range transfers {
		dir, ok := matchLibraryDirectoryByPath(allDirs, tr.DestStorage, tr.Dest, true)
		if !ok {
			continue
		}
		if _, allowed := selectedIDs[dir.ID]; !allowed {
			continue
		}
		mt := resolveCandidateMediaType(tr.Type, dir.MediaType)
		item := LibraryRecommendItem{
			Source:         "library",
			Type:           mt,
			Title:          tr.Title,
			Year:           tr.Year,
			TMDBID:         tr.TMDBID,
			IMDBID:         tr.IMDBID,
			DoubanID:       tr.DoubanID,
			BangumiID:      tr.BangumiID,
			AniListID:      tr.AniListID,
			Category:       tr.Category,
			PosterPath:     tr.Image,
			FromLibrary:    true,
			LibraryID:      dir.ID,
			LibraryName:    dir.Name,
			LibraryStorage: dir.Storage,
			AddedAt:        tr.Date,
		}
		if tr.TVDBID > 0 {
			item.TVDBID = strconv.Itoa(tr.TVDBID)
		}
		fillLibraryItemMediaIdentity(&item, tr.MediaSource, tr.MediaID)
		upsertWork(item)
	}

	// 2. mediaserveritem（补充未走本机整理的存量入库作品、原始片名与媒体服务器 ID）
	for _, ms := range msItems {
		dir, ok := matchLibraryDirectoryByPath(allDirs, "", ms.Path, false)
		if !ok {
			dir, ok = matchLibraryDirectoryByName(allDirs, ms.Library)
		}
		if !ok {
			continue
		}
		if _, allowed := selectedIDs[dir.ID]; !allowed {
			continue
		}
		mt := resolveCandidateMediaType(ms.ItemType, dir.MediaType)
		noteMeta := extractMediaServerNoteMeta(ms.Note)
		item := LibraryRecommendItem{
			Source:                    "library",
			Type:                      mt,
			Title:                     ms.Title,
			OriginalTitle:             ms.OriginalTitle,
			Year:                      ms.Year,
			TMDBID:                    ms.TMDBID,
			IMDBID:                    ms.IMDBID,
			TVDBID:                    ms.TVDBID,
			PosterPath:                noteMeta.PosterPath,
			BackdropPath:              noteMeta.BackdropPath,
			Overview:                  noteMeta.Overview,
			VoteAverage:               noteMeta.VoteAverage,
			FromLibrary:               true,
			LibraryID:                 dir.ID,
			LibraryName:               dir.Name,
			LibraryStorage:            dir.Storage,
			MediaServerItemID:         ms.ItemID,
			AddedAt:                   ms.LstModDate,
			mediaServerName:           ms.Server,
			mediaServerBackdropTags:   noteMeta.BackdropImageTags,
			mediaServerHasBackdropKey: noteMeta.HasBackdropImageTags,
			mediaServerPrimaryTag:     noteMeta.PrimaryImageTag,
		}
		fillLibraryItemMediaIdentity(&item, "", "")
		upsertWork(item)
	}

	out := make([]LibraryRecommendItem, 0, len(entries))
	for _, w := range entries {
		fillLibraryItemMediaIdentity(&w.item, w.item.MediaIDPrefix, w.item.MediaID)
		out = append(out, w.item)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].AddedAt != out[j].AddedAt {
			return out[i].AddedAt > out[j].AddedAt
		}
		return out[i].Title < out[j].Title
	})
	return out
}

func fillLibraryItemMediaIdentity(item *LibraryRecommendItem, mediaSource, mediaID string) {
	if item == nil {
		return
	}
	if item.TMDBID > 0 {
		item.MediaIDPrefix = "tmdb"
		item.MediaID = strconv.Itoa(item.TMDBID)
		return
	}
	if item.DoubanID != "" {
		item.MediaIDPrefix = "douban"
		item.MediaID = item.DoubanID
		return
	}
	if item.BangumiID > 0 {
		item.MediaIDPrefix = "bangumi"
		item.MediaID = strconv.Itoa(item.BangumiID)
		return
	}
	if item.AniListID > 0 {
		item.MediaIDPrefix = "anilist"
		item.MediaID = strconv.Itoa(item.AniListID)
		return
	}
	ms := strings.ToLower(strings.TrimSpace(mediaSource))
	mid := strings.TrimSpace(mediaID)
	if ms != "" && mid != "" && ms != "library" {
		item.MediaIDPrefix = ms
		item.MediaID = mid
	}
}

func mergeLibraryRecommendItem(dst *LibraryRecommendItem, incoming LibraryRecommendItem) {
	if dst == nil {
		return
	}
	// 保留更晚的入库时间（并同步最新库归属）
	if incoming.AddedAt != "" && (dst.AddedAt == "" || incoming.AddedAt > dst.AddedAt) {
		dst.AddedAt = incoming.AddedAt
		if incoming.LibraryID != "" {
			dst.LibraryID = incoming.LibraryID
			dst.LibraryName = incoming.LibraryName
			dst.LibraryStorage = incoming.LibraryStorage
		}
	}
	if dst.TMDBID <= 0 && incoming.TMDBID > 0 {
		dst.TMDBID = incoming.TMDBID
	}
	if dst.IMDBID == "" && incoming.IMDBID != "" {
		dst.IMDBID = incoming.IMDBID
	}
	if dst.TVDBID == "" && incoming.TVDBID != "" {
		dst.TVDBID = incoming.TVDBID
	}
	if dst.DoubanID == "" && incoming.DoubanID != "" {
		dst.DoubanID = incoming.DoubanID
	}
	if dst.BangumiID <= 0 && incoming.BangumiID > 0 {
		dst.BangumiID = incoming.BangumiID
	}
	if dst.AniListID <= 0 && incoming.AniListID > 0 {
		dst.AniListID = incoming.AniListID
	}
	if dst.OriginalTitle == "" && incoming.OriginalTitle != "" {
		dst.OriginalTitle = incoming.OriginalTitle
	}
	if dst.Year == "" && incoming.Year != "" {
		dst.Year = incoming.Year
	}
	if dst.Category == "" && incoming.Category != "" {
		dst.Category = incoming.Category
	}
	if strings.TrimSpace(dst.PosterPath) == "" && strings.TrimSpace(incoming.PosterPath) != "" {
		dst.PosterPath = incoming.PosterPath
	}
	if strings.TrimSpace(dst.BackdropPath) == "" && strings.TrimSpace(incoming.BackdropPath) != "" {
		dst.BackdropPath = incoming.BackdropPath
	}
	if strings.TrimSpace(dst.Overview) == "" && strings.TrimSpace(incoming.Overview) != "" {
		dst.Overview = incoming.Overview
	}
	if dst.VoteAverage <= 0 && incoming.VoteAverage > 0 {
		dst.VoteAverage = incoming.VoteAverage
	}
	if dst.MediaServerItemID == "" && incoming.MediaServerItemID != "" {
		dst.MediaServerItemID = incoming.MediaServerItemID
		if dst.mediaServerName == "" && incoming.mediaServerName != "" {
			dst.mediaServerName = incoming.mediaServerName
		}
	}
	if dst.mediaServerName == "" && incoming.mediaServerName != "" {
		dst.mediaServerName = incoming.mediaServerName
	}
	if len(dst.mediaServerBackdropTags) == 0 && len(incoming.mediaServerBackdropTags) > 0 {
		dst.mediaServerBackdropTags = incoming.mediaServerBackdropTags
		dst.mediaServerHasBackdropKey = true
	} else if !dst.mediaServerHasBackdropKey && incoming.mediaServerHasBackdropKey {
		dst.mediaServerHasBackdropKey = true
	}
	if dst.mediaServerPrimaryTag == "" && incoming.mediaServerPrimaryTag != "" {
		dst.mediaServerPrimaryTag = incoming.mediaServerPrimaryTag
	}
}
