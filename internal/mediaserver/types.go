// Package mediaserver 实现 Emby 4.10 / Jellyfin / Plex 媒体服务器客户端、
// Emby 30s 路径防抖批量局部刷新、Plex 最长前缀匹配精准局部刷新与
// Emby Webhook 删片二次确认（写入 emby_delete_confirm，支持 GET 未编码 +/& 兼容与 POST JSON）。
// 本包位于 L2，仅依赖 L0 internal/domain 窄接口，严禁导入其他 L2 兄弟包。
package mediaserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	ServerTypeEmby     = "emby"
	ServerTypeJellyfin = "jellyfin"
	ServerTypePlex     = "plex"
	ServerTypeUgreen   = "ugreen"

	DefaultRefreshDebounce = 3 * time.Second
	MinRefreshDebounceSec  = 1
	MaxRefreshDebounceSec  = 300

	// 媒体库素材代理与主封面上传安全上限（Issue #591）。
	MaxItemImageBytes           int64 = 8 << 20  // 8 MiB
	MaxLibraryPrimaryImageBytes int64 = 20 << 20 // 20 MiB
	DefaultLibraryItemsLimit          = 50
	MaxLibraryItemsPageLimit          = 200
	MaxImageWidth                     = 4096
)

var (
	ErrServerNotFound       = errors.New("mediaserver: 未找到指定的媒体服务器实例")
	ErrUnsupportedServer    = errors.New("mediaserver: 不支持的媒体服务器类型")
	ErrInvalidItemID        = errors.New("mediaserver: 非法的媒体条目 ID")
	ErrInvalidQueryParam    = errors.New("mediaserver: 非法的查询参数")
	ErrImageTooLarge        = errors.New("mediaserver: 图片体积超过安全上限")
	ErrUnsupportedImageType = errors.New("mediaserver: 不支持的图片类型")
	ErrDeleteNotPending     = errors.New("mediaserver: 该删片确认记录已处理或不存在")
)

// UpstreamStatusError 表示媒体服务器上游返回非 2xx HTTP 状态码。
// 仅携带服务器类型、操作名与整数状态码，严禁包含响应体、服务器地址或鉴权凭据。
type UpstreamStatusError struct {
	ServerType string
	Operation  string
	StatusCode int
	Err        error
}

func (e *UpstreamStatusError) Error() string {
	if e == nil {
		return ""
	}
	serverType := strings.TrimSpace(e.ServerType)
	op := strings.TrimSpace(e.Operation)
	switch {
	case serverType != "" && op != "":
		return fmt.Sprintf("%s %s HTTP %d", serverType, op, e.StatusCode)
	case op != "":
		return fmt.Sprintf("%s HTTP %d", op, e.StatusCode)
	case serverType != "":
		return fmt.Sprintf("%s HTTP %d", serverType, e.StatusCode)
	default:
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
}

func (e *UpstreamStatusError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// PathMapping 定义本地路径前缀与媒体服务器容器内路径前缀的映射规则。
type PathMapping struct {
	LocalPrefix  string `json:"local_prefix"`
	RemotePrefix string `json:"remote_prefix"`
}

// ServerConfig 定义单个媒体服务器实例配置（严禁将 APIKey/Token/Password 打印至日志）。
type ServerConfig struct {
	Name            string        `json:"name"`
	Type            string        `json:"type"` // emby | jellyfin | plex | ugreen
	Host            string        `json:"host"`
	PlayHost        string        `json:"play_host,omitempty"`
	APIKey          string        `json:"-"` // Emby/Jellyfin API Key 或 Plex Token
	Username        string        `json:"username,omitempty"`
	Password        string        `json:"-"` // 绿联影视登录密码（严禁明文外泄至日志/接口）
	Mode            string        `json:"mode,omitempty"`      // 绿联连接模式：auto | internal | media_service
	ScanMode        string        `json:"scan_mode,omitempty"` // 绿联扫描模式：1/new_and_modified | 2/supplement_missing | 3/full_override
	VerifySSL       *bool         `json:"verify_ssl,omitempty"`
	SyncLibraries   []string      `json:"sync_libraries,omitempty"`
	PathMappings    []PathMapping `json:"path_mappings,omitempty"`
	Enabled        bool          `json:"enabled"`
	// StrmOnly 为 true 时仅参与 STRM 生成/巡检与 Neo-Warp 302，不参与下载整理链路中的媒体库判重、快照同步、自动刷新与删片处理。
	StrmOnly       bool          `json:"strm_only,omitempty"`
	RequestTimeout time.Duration `json:"-"` // 内部 HTTP 客户端超时（如连通探活 8s / 单测覆盖，不经 DB JSON 持久化）
}

// Library 描述媒体服务器的单个媒体库。
type Library struct {
	Server         string   `json:"server"`
	ServerType     string   `json:"server_type"`
	ServerID       string   `json:"server_id,omitempty"`
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Type           string   `json:"type"` // 电影 | 电视剧 | 未知
	CollectionType string   `json:"collection_type,omitempty"`
	RawType        string   `json:"raw_type,omitempty"`
	Paths          []string `json:"paths,omitempty"`
	ItemCount      int      `json:"item_count,omitempty"`
	Link           string   `json:"link,omitempty"`
}

// LibraryItemsQuery 描述按媒体库分页查询条目素材的参数。
type LibraryItemsQuery struct {
	StartIndex       int
	Limit            int
	IncludeItemTypes []string
	SortBy           string
}

// LibraryItemSummary 描述媒体库内单条目的脱敏图片素材摘要（不含任何物理路径）。
type LibraryItemSummary struct {
	ID            string
	Name          string
	HasPrimary    bool
	PrimaryTag    string
	BackdropCount int
	BackdropTag   string
}

// LibraryItemsResult 描述按媒体库分页查询条目素材的返回结果。
type LibraryItemsResult struct {
	LibraryID string
	Total     int
	SortBy    string
	Items     []LibraryItemSummary
}

// MediaItem 描述同步入本地 mediaserveritem 表的媒体条目（TVDBID 严格为 string 兼容 VARCHAR）。
type MediaItem struct {
	Server            string            `json:"server"`
	LibraryID         string            `json:"library"`
	ItemID            string            `json:"item_id"`
	ItemType          string            `json:"item_type"`
	Title             string            `json:"title"`
	OriginalTitle     string            `json:"original_title,omitempty"`
	Year              string            `json:"year,omitempty"`
	TMDBID            int               `json:"tmdbid,omitempty"`
	IMDBID            string            `json:"imdbid,omitempty"`
	TVDBID            string            `json:"tvdbid,omitempty"`
	Path              string            `json:"path,omitempty"`
	SeasonInfo        map[int][]int     `json:"seasoninfo,omitempty"`
	Overview          string            `json:"overview,omitempty"`
	VoteAverage       float64           `json:"vote_average,omitempty"`
	PrimaryImageTag   string            `json:"primary_image_tag,omitempty"`
	BackdropImageTags []string          `json:"backdrop_image_tags,omitempty"`
	HasBackdropTags   bool              `json:"-"` // 上游显式返回 BackdropImageTags 字段（含空数组）时为 true
	SyncFingerprint   string            `json:"-"` // 仅用于增量全库同步比对，不落库序列化
	ProviderIDs       map[string]string `json:"-"` // 媒体服原始 ProviderIds 快照（供外部 ID 精确匹配、防串台校验与离线 ext_ids 归档）
}

// ExternalMediaID 表示一个归一化的外部媒体身份（如 douban/bangumi/anilist/tvdb/tmdb/imdb）。
type ExternalMediaID struct {
	Source string
	ID     string
}

// MediaPresenceQuery 描述媒体服务器实时查重的完整参数（向后兼容 TMDB/IMDb/标题年份，并支持通用外部 Provider 身份）。
type MediaPresenceQuery struct {
	Type       domain.MediaType
	TMDBID     int
	IMDBID     string
	ExternalID ExternalMediaID
	Title      string
	Year       string
}

// MediaPresence 描述单部作品在实时媒体服务器中的存在性快照。
type MediaPresence struct {
	QueriedAny     bool          // 至少成功查询了一个媒体服务器实例
	MovieExists    bool          // 电影已存在
	SeasonEpisodes map[int][]int // 剧集各季已存在集号（季号 -> 升序去重集号）
	MatchedItems   []MediaItem   // 本次实时命中的媒体条目（供回写 mediaserveritem 保持本地缓存鲜活）
	FailedServers  []string      // 本次实时查询失败/离线的媒体服务器实例名称（升序去重，供上层按实例回退本地快照）
}

// Statistic 描述媒体服务器统计数。
type Statistic struct {
	MovieCount   int `json:"movie_count"`
	TVCount      int `json:"tv_count"`
	EpisodeCount int `json:"episode_count"`
	UserCount    int `json:"user_count"`
}

// WebhookEvent 描述解析后的 Emby / Jellyfin / Plex Webhook 统一事件。
type WebhookEvent struct {
	Channel    string         `json:"channel"` // emby | jellyfin | plex
	ServerName string         `json:"server_name,omitempty"`
	Event      string         `json:"event"`
	ItemID     string         `json:"item_id,omitempty"`
	ItemName   string         `json:"item_name,omitempty"`
	ItemType   string         `json:"item_type,omitempty"` // MOV | TV | AUD
	MediaType  string         `json:"media_type,omitempty"`
	ItemPath   string         `json:"item_path,omitempty"`
	TMDBID     string         `json:"tmdb_id,omitempty"`
	SeriesID   string         `json:"series_id,omitempty"`
	SeasonID   string         `json:"season_id,omitempty"`
	EpisodeID  string         `json:"episode_id,omitempty"`
	UserName   string         `json:"user_name,omitempty"`
	Client     string         `json:"client,omitempty"`
	DeviceName string         `json:"device_name,omitempty"`
	IP         string         `json:"ip,omitempty"`
	Percentage float64        `json:"percentage,omitempty"`
	Raw        map[string]any `json:"raw,omitempty"`
}

// PersistFailedErrorPrefix 标记“删片已成功但终态 executed 落库失败”的持久化保护前缀（BUG-242）。
const PersistFailedErrorPrefix = "[persist_failed]"

// DeleteConfirmRecord 对应数据库 emby_delete_confirm 表。
type DeleteConfirmRecord struct {
	ID          int64      `json:"id"`
	ServerName  string     `json:"server_name"`
	ItemID      string     `json:"item_id"`
	ItemName    string     `json:"item_name"`
	ItemPath    string     `json:"item_path"`
	CloudPath   string     `json:"cloud_path,omitempty"`
	StrmPath    string     `json:"strm_path,omitempty"`
	EventRaw    string     `json:"event_raw,omitempty"`
	Status      string     `json:"status"` // pending | executing | executed | rejected
	TGMsgID     string     `json:"tg_msg_id,omitempty"`
	ExecutingAt *time.Time `json:"executing_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// DeleteConfirmStore 窄存储接口：由 L4 装配 internal/db 的 emby_delete_confirm 表操作。
type DeleteConfirmStore interface {
	Create(ctx context.Context, rec *DeleteConfirmRecord) (int64, error)
	GetByID(ctx context.Context, id int64) (*DeleteConfirmRecord, error)
	ListPending(ctx context.Context) ([]DeleteConfirmRecord, error)
	UpdateStatus(ctx context.Context, id int64, status string, tgMsgID string) error
}

// DeleteConfirmErrorStore 可选扩展接口：支持持久化记录最近一次同步删除失败摘要或 [persist_failed] 保护标记。
type DeleteConfirmErrorStore interface {
	UpdateLastError(ctx context.Context, id int64, lastError string) error
}

// DeleteConfirmClaimer 可选扩展接口：支持原子 CAS 将 pending 记录占位为 executing/rejected，杜绝并发重复审批。
type DeleteConfirmClaimer interface {
	ClaimPending(ctx context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error)
}

// DeleteConfirmRecoveryStore 可选扩展接口：支持启动期全量自愈与运行期超期僵尸 executing 记录复位回 pending。
type DeleteConfirmRecoveryStore interface {
	ResetAllExecuting(ctx context.Context) (int64, error)
	ResetStaleExecuting(ctx context.Context, olderThan time.Time, excludeIDs []int64) (int64, error)
}

// MemoryDeleteConfirmStore 是线程安全的内存 DeleteConfirmStore，供单测或无 DB 场景使用。
type MemoryDeleteConfirmStore struct {
	mu      sync.RWMutex
	nextID  int64
	records map[int64]*DeleteConfirmRecord
}

func NewMemoryDeleteConfirmStore() *MemoryDeleteConfirmStore {
	return &MemoryDeleteConfirmStore{records: make(map[int64]*DeleteConfirmRecord)}
}

func (s *MemoryDeleteConfirmStore) Create(_ context.Context, rec *DeleteConfirmRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	cp := *rec
	cp.ID = s.nextID
	if cp.Status == "" {
		cp.Status = "pending"
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now()
	}
	s.records[cp.ID] = &cp
	rec.ID = cp.ID
	return cp.ID, nil
}

func (s *MemoryDeleteConfirmStore) GetByID(_ context.Context, id int64) (*DeleteConfirmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.records[id]
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryDeleteConfirmStore) ListPending(_ context.Context) ([]DeleteConfirmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []DeleteConfirmRecord
	for _, r := range s.records {
		if r.Status == "pending" {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (s *MemoryDeleteConfirmStore) ClaimPending(_ context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	if r == nil || r.Status != "pending" {
		return nil, ErrDeleteNotPending
	}
	r.Status = toStatus
	if toStatus == "executing" {
		now := time.Now().UTC()
		r.ExecutingAt = &now
		r.LastError = ""
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryDeleteConfirmStore) UpdateStatus(_ context.Context, id int64, status, tgMsgID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	if r == nil {
		return ErrDeleteNotPending
	}
	if (status == "executing" || status == "rejected") && r.Status != "pending" {
		return ErrDeleteNotPending
	}
	if status != "" {
		r.Status = status
		if status == "executing" {
			now := time.Now().UTC()
			r.ExecutingAt = &now
			r.LastError = ""
		} else if status == "executed" || status == "rejected" {
			r.LastError = ""
		}
	}
	if tgMsgID != "" {
		r.TGMsgID = tgMsgID
	}
	return nil
}

func (s *MemoryDeleteConfirmStore) UpdateLastError(_ context.Context, id int64, lastError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	if r == nil {
		return nil
	}
	r.LastError = strings.TrimSpace(lastError)
	return nil
}

func (s *MemoryDeleteConfirmStore) ResetAllExecuting(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, r := range s.records {
		if r.Status == "executing" && !strings.HasPrefix(strings.TrimSpace(r.LastError), PersistFailedErrorPrefix) {
			r.Status = "pending"
			count++
		}
	}
	return count, nil
}

func (s *MemoryDeleteConfirmStore) ResetStaleExecuting(_ context.Context, olderThan time.Time, excludeIDs []int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exclude := make(map[int64]bool, len(excludeIDs))
	for _, id := range excludeIDs {
		exclude[id] = true
	}
	cutoff := olderThan.UTC()
	var count int64
	for _, r := range s.records {
		if r.Status != "executing" || exclude[r.ID] {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(r.LastError), PersistFailedErrorPrefix) {
			continue
		}
		refTime := r.CreatedAt
		if r.ExecutingAt != nil && !r.ExecutingAt.IsZero() {
			refTime = *r.ExecutingAt
		}
		if !cutoff.IsZero() && !refTime.IsZero() && !refTime.UTC().Before(cutoff) {
			continue
		}
		r.Status = "pending"
		count++
	}
	return count, nil
}

// ServerClient 定义单实例媒体服务器统一内部接口。
type ServerClient interface {
	Config() ServerConfig
	TestConnection(ctx context.Context) error
	GetLibraries(ctx context.Context) ([]Library, error)
	GetItemMeta(ctx context.Context, itemID string) (*domain.MediaServerItemMeta, error)
	GetNextEpisodes(ctx context.Context, itemID string, count int) ([]domain.MediaServerItemMeta, error)
	ListUsers(ctx context.Context) ([]domain.MediaServerUser, error)
	RefreshByPaths(ctx context.Context, paths []string) error
	RefreshRoot(ctx context.Context) error
}

// MediaLibraryRefresher 定义媒体服务器按媒体库 ID 精准刷新单个媒体库的能力。
type MediaLibraryRefresher interface {
	RefreshLibrary(ctx context.Context, libraryID string) error
}

// MediaPresenceFinder 定义媒体服务器实时查重能力（Emby / Jellyfin / Plex 统一实现）。
type MediaPresenceFinder interface {
	FindMediaPresence(ctx context.Context, mtype domain.MediaType, tmdbID int, imdbID, title, year string) (MediaPresence, error)
}

// MediaPresenceQueryFinder 可选扩展接口：支持携带通用外部身份（douban/bangumi/anilist/tvdb 等）实时探测媒体库存在状态。
type MediaPresenceQueryFinder interface {
	FindMediaPresenceWithQuery(ctx context.Context, q MediaPresenceQuery) (MediaPresence, error)
}

// MediaLibrarySyncer 定义媒体服务器全库条目与剧集季集拉取能力（Emby / Jellyfin / Plex 统一实现）。
type MediaLibrarySyncer interface {
	ListAllMediaItemsWithSeasons(ctx context.Context) ([]MediaItem, error)
}

// MediaSeriesSnapshot 描述本地已缓存的剧集季集与变更指纹快照，供增量同步跳过未变化剧集的 Episodes 请求。
type MediaSeriesSnapshot struct {
	Fingerprint string
	SeasonInfo  map[int][]int
}

// IncrementalMediaLibrarySyncer 支持基于已知快照增量同步全库条目，未变化剧集直接复用本地 SeasonInfo。
type IncrementalMediaLibrarySyncer interface {
	ListAllMediaItemsIncremental(ctx context.Context, knownSeries map[string]MediaSeriesSnapshot, forceFullReconcile bool) ([]MediaItem, error)
}

// MediaStatisticProvider 定义媒体服务器轻量实时统计拉取能力（Emby / Jellyfin 等实现）。
type MediaStatisticProvider interface {
	GetStatistic(ctx context.Context) (Statistic, error)
}

var (
	safeItemIDRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	safeImageTagRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	ErrInvalidImageTag = errors.New("mediaserver: 非法的图片标签")
)

// SanitizeItemID 校验单段媒体服条目 ID，阻断路径穿越与查询参数注入。
func SanitizeItemID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") || !safeItemIDRe.MatchString(s) {
		return "", ErrInvalidItemID
	}
	return url.PathEscape(s), nil
}

// SanitizeLibraryID 校验单段媒体库 ID，拒绝控制字符、路径穿越（..）与路径分隔符/查询/片段/百分号注入，并对路径段做单次 PathEscape。
func SanitizeLibraryID(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalidItemID
		}
	}
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", ErrInvalidItemID
	}
	if strings.ContainsAny(s, `/\?#%`) {
		return "", ErrInvalidItemID
	}
	return url.PathEscape(s), nil
}

// SanitizeImageTag 校验媒体服图片 tag 参数，阻断路径穿越与查询参数注入；空串视为未传 tag。
func SanitizeImageTag(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") || !safeImageTagRe.MatchString(s) {
		return "", ErrInvalidImageTag
	}
	return s, nil
}

const (
	maxMediaItemNoteOverviewRunes = 500
	maxMediaItemNoteBackdropTags  = 2
)

// BuildMediaItemNoteJSON 将 MediaItem 的轻量元数据（裁剪后简介、评分、图片标签与剧集同步指纹）序列化为紧凑 JSON，
// 供 mediaserveritem.note 持久化，兼顾查询体验、重启增量基线重建与低存储膨胀；无任何有效字段时返回空串。
func BuildMediaItemNoteJSON(item MediaItem) string {
	note := make(map[string]any, 5)
	if ov := trimMediaItemOverview(item.Overview, maxMediaItemNoteOverviewRunes); ov != "" {
		note["overview"] = ov
	}
	if item.VoteAverage > 0 {
		note["vote_average"] = item.VoteAverage
	}
	if tag, err := SanitizeImageTag(item.PrimaryImageTag); err == nil && tag != "" {
		note["primary_image_tag"] = tag
	}
	if item.HasBackdropTags || len(item.BackdropImageTags) > 0 {
		cleanTags := make([]string, 0, min(len(item.BackdropImageTags), maxMediaItemNoteBackdropTags))
		for _, rawTag := range item.BackdropImageTags {
			if len(cleanTags) >= maxMediaItemNoteBackdropTags {
				break
			}
			if tag, err := SanitizeImageTag(rawTag); err == nil && tag != "" {
				cleanTags = append(cleanTags, tag)
			}
		}
		if len(cleanTags) > 0 || item.HasBackdropTags {
			note["backdrop_image_tags"] = cleanTags
		}
	}
	if isSeriesMediaItemType(item.ItemType) {
		if fp := strings.TrimSpace(item.SyncFingerprint); fp != "" {
			note["sync_fp"] = fp
		}
	}
	if extIDs := extractKnownExternalProviderIDs(item.ProviderIDs); len(extIDs) > 0 {
		note["ext_ids"] = extIDs
	}
	if len(note) == 0 {
		return ""
	}
	raw, err := json.Marshal(note)
	if err != nil {
		return ""
	}
	return string(raw)
}

func isSeriesMediaItemType(itemType string) bool {
	t := strings.TrimSpace(itemType)
	return strings.EqualFold(t, "Series") || t == string(domain.MediaTypeTV) || strings.EqualFold(t, "TV") || strings.EqualFold(t, "show")
}

func trimMediaItemOverview(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.Join(strings.Fields(trimmed), " ")
	if maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

var sensitiveQueryKeys = map[string]bool{
	"api_key": true, "apikey": true, "x-plex-token": true, "x-emby-token": true,
	"accesstoken": true, "access_token": true, "token": true,
}

// StripURLCredentials 剥离媒体服务器 URL 中的凭据（含 Basic Auth userinfo 与敏感查询参数），严禁外泄至日志或前端。
func StripURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	userChanged := false
	if u.User != nil {
		u.User = nil
		userChanged = true
	}
	queryChanged := false
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if sensitiveQueryKeys[strings.ToLower(k)] {
				q.Del(k)
				queryChanged = true
			}
		}
		if queryChanged {
			u.RawQuery = q.Encode()
		}
	}
	if !userChanged && !queryChanged {
		return raw
	}
	return u.String()
}

func normalizedMediaServerPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func sameMediaServerOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		normalizedMediaServerPort(a) == normalizedMediaServerPort(b)
}

// mediaServerCheckRedirect 保护媒体服务器 HTTP 客户端重定向链路：
// 1. 限制最大跳转次数（最多 5 跳）；
// 2. 同源重定向（scheme + hostname + 规范化端口完全一致）正常放行；
// 3. 跨源重定向强制剥离全部自定义与标准认证头（X-Emby-Token / X-Plex-Token / X-Emby-Authorization / X-Ugreen-Token / Authorization / Cookie 等），严禁凭据跨源外泄。
func mediaServerCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("mediaserver: stopped after 5 redirects")
	}
	if len(via) == 0 || req == nil || req.URL == nil {
		return nil
	}
	prev := via[len(via)-1]
	origin := via[0]
	if prev == nil || origin == nil || !sameMediaServerOrigin(origin.URL, req.URL) || !sameMediaServerOrigin(prev.URL, req.URL) {
		for _, hdr := range []string{
			"Authorization",
			"Proxy-Authorization",
			"Cookie",
			"X-Emby-Token",
			"X-Emby-Authorization",
			"X-Plex-Token",
			"X-Ugreen-Token",
			"X-Ugreen-Security-Code",
		} {
			req.Header.Del(hdr)
		}
	}
	return nil
}

func standardizeBaseURL(host string) string {
	h := strings.TrimSpace(host)
	if h == "" {
		return ""
	}
	if !strings.HasPrefix(h, "http://") && !strings.HasPrefix(h, "https://") {
		h = "http://" + h
	}
	return strings.TrimRight(h, "/")
}

// MapLocalPathToServer 按最长前缀匹配将本机路径转换为指定媒体服务器容器内可见路径。
// 未命中任何映射规则或 mappings 为空时，原样返回 localPath。
func MapLocalPathToServer(localPath string, mappings []PathMapping) string {
	trimmed := strings.TrimSpace(localPath)
	if trimmed == "" || len(mappings) == 0 {
		return localPath
	}
	normTarget := normalizeMappingPath(trimmed)
	var (
		bestLocal  string
		bestRemote string
	)
	for _, mp := range mappings {
		lp := normalizeMappingPath(mp.LocalPrefix)
		rp := normalizeMappingPath(mp.RemotePrefix)
		if lp == "" || rp == "" {
			continue
		}
		matched := false
		if lp == "/" {
			matched = strings.HasPrefix(normTarget, "/")
		} else if normTarget == lp || strings.HasPrefix(normTarget, lp+"/") {
			matched = true
		}
		if matched && len(lp) > len(bestLocal) {
			bestLocal = lp
			bestRemote = rp
		}
	}
	if bestLocal == "" {
		return localPath
	}
	if normTarget == bestLocal {
		return bestRemote
	}
	var suffix string
	if bestLocal == "/" {
		suffix = strings.TrimPrefix(normTarget, "/")
	} else {
		suffix = strings.TrimPrefix(normTarget, bestLocal+"/")
	}
	if bestRemote == "/" {
		return "/" + suffix
	}
	return bestRemote + "/" + suffix
}

func normalizeMappingPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned != "/" {
		cleaned = strings.TrimSuffix(cleaned, "/")
	}
	return cleaned
}

// IsSyncAllLibraries 判断 SyncLibraries 配置是否等价于「不限制分库（同步全部）」：
// 空列表或包含通配符 "all" / "*"（大小写不敏感）时返回 true。
func IsSyncAllLibraries(syncLibraries []string) bool {
	if len(syncLibraries) == 0 {
		return true
	}
	hasValid := false
	for _, raw := range syncLibraries {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if strings.EqualFold(t, "all") || t == "*" {
			return true
		}
		hasValid = true
	}
	return !hasValid
}

func isSyncAllLibraries(syncLibraries []string) bool {
	return IsSyncAllLibraries(syncLibraries)
}

// isVirtualLibraryCollectionType 判断 Emby/Jellyfin /Users/{userId}/Views 条目的 CollectionType
// 是否属于非物理媒体库的虚拟视图（播放列表、直播电视、文件夹视图等）。
func isVirtualLibraryCollectionType(collectionType string) bool {
	switch strings.ToLower(strings.TrimSpace(collectionType)) {
	case "playlists", "livetv", "folders":
		return true
	default:
		return false
	}
}

// normalizeFolderID 统一规范化媒体库 ID / Emby Guid（去空白、小写、去连字符）以兼容带/不带连字符 UUID。
func normalizeFolderID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	return strings.ReplaceAll(s, "-", "")
}

// MatchesSyncLibraries 判断单个媒体库是否命中指定的 sync_libraries 过滤配置（兼容按库 ID 或库名大小写无关匹配）。
func MatchesSyncLibraries(lib Library, syncLibraries []string) bool {
	if IsSyncAllLibraries(syncLibraries) {
		return true
	}
	libID := strings.TrimSpace(lib.ID)
	normLibID := normalizeFolderID(libID)
	libName := strings.TrimSpace(lib.Name)
	for _, raw := range syncLibraries {
		want := strings.TrimSpace(raw)
		if want == "" {
			continue
		}
		if libID != "" && (strings.EqualFold(libID, want) || (normLibID != "" && normLibID == normalizeFolderID(want))) {
			return true
		}
		if libName != "" && strings.EqualFold(libName, want) {
			return true
		}
	}
	return false
}

// FilterLibrariesBySyncConfig 按 sync_libraries 过滤媒体库列表；未配置或包含 "all"/"*" 时原样返回全部。
func FilterLibrariesBySyncConfig(libs []Library, syncLibraries []string) []Library {
	if len(libs) == 0 || IsSyncAllLibraries(syncLibraries) {
		return libs
	}
	out := make([]Library, 0, len(libs))
	for _, lib := range libs {
		if MatchesSyncLibraries(lib, syncLibraries) {
			out = append(out, lib)
		}
	}
	return out
}

// lookupProviderID 大小写不敏感地从 ProviderIds 映射中提取外部 ID（如 Tmdb/Imdb/Tvdb）。
func lookupProviderID(ids map[string]string, want string) string {
	if len(ids) == 0 || want == "" {
		return ""
	}
	if v, ok := ids[want]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	for k, v := range ids {
		if strings.EqualFold(strings.TrimSpace(k), want) {
			if tv := strings.TrimSpace(v); tv != "" {
				return tv
			}
		}
	}
	return ""
}

// NormalizeExternalMediaSource 规范化外部媒体来源名称（如 themoviedb->tmdb、bgm->bangumi、douban_id->douban）。
func NormalizeExternalMediaSource(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || strings.Contains(s, "://") || strings.Contains(s, "..") {
		return ""
	}
	switch s {
	case "tmdb", "themoviedb", "tmdbid", "tmdb_id":
		return "tmdb"
	case "imdb", "imdbid", "imdb_id":
		return "imdb"
	case "tvdb", "thetvdb", "tvdbid", "tvdb_id":
		return "tvdb"
	case "douban", "doubanid", "douban_id":
		return "douban"
	case "bangumi", "bangumiid", "bangumi_id", "bgm", "bgmid", "bgm_id":
		return "bangumi"
	case "anilist", "anilistid", "anilist_id":
		return "anilist"
	}
	if len(s) > 64 || s[0] == '.' || s[len(s)-1] == '.' {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !ok {
			return ""
		}
	}
	return s
}

func sanitizeExternalMediaIDValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 || strings.Contains(s, "://") || strings.ContainsAny(s, " \t\r\n/?#&=") {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return ""
		}
	}
	return s
}

func normalizeExternalMediaID(ext ExternalMediaID) (string, string) {
	source := NormalizeExternalMediaSource(ext.Source)
	id := sanitizeExternalMediaIDValue(ext.ID)
	if idx := strings.IndexByte(id, ':'); idx > 0 {
		if prefix := NormalizeExternalMediaSource(id[:idx]); prefix != "" {
			if source == "" {
				source = prefix
			}
			if source == prefix {
				id = sanitizeExternalMediaIDValue(id[idx+1:])
			}
		}
	}
	if source == "" || id == "" {
		return "", ""
	}
	return source, id
}

func providerIDAliasKeys(normSource string) []string {
	switch normSource {
	case "douban":
		return []string{"Douban", "DoubanId", "Douban_Id"}
	case "bangumi":
		return []string{"Bangumi", "BangumiId", "Bangumi_Id", "Bgm", "BgmId", "Bgm_Id"}
	case "anilist":
		return []string{"AniList", "AniListId", "AniList_Id"}
	case "tvdb":
		return []string{"Tvdb", "TheTvdb", "TvdbId", "Tvdb_Id"}
	case "tmdb":
		return []string{"Tmdb", "TheMovieDb", "TmdbId", "Tmdb_Id"}
	case "imdb":
		return []string{"Imdb", "ImdbId", "Imdb_Id"}
	default:
		if normSource == "" {
			return nil
		}
		return []string{normSource}
	}
}

// lookupExternalProviderID 大小写不敏感且兼容常见别名键名地从 ProviderIds 提取指定规范来源的外部 ID。
func lookupExternalProviderID(ids map[string]string, normSource string) string {
	if len(ids) == 0 || normSource == "" {
		return ""
	}
	for _, key := range providerIDAliasKeys(normSource) {
		if v := lookupProviderID(ids, key); v != "" {
			if idx := strings.IndexByte(v, ':'); idx > 0 {
				if prefix := NormalizeExternalMediaSource(v[:idx]); prefix == normSource {
					v = strings.TrimSpace(v[idx+1:])
				}
			}
			if v != "" {
				return v
			}
		}
	}
	return ""
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		tk := strings.TrimSpace(k)
		tv := strings.TrimSpace(v)
		if tk != "" && tv != "" {
			out[tk] = tv
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractKnownExternalProviderIDs(ids map[string]string) map[string]string {
	if len(ids) == 0 {
		return nil
	}
	var out map[string]string
	for _, src := range []string{"douban", "bangumi", "anilist"} {
		if v := sanitizeExternalMediaIDValue(lookupExternalProviderID(ids, src)); v != "" {
			if out == nil {
				out = make(map[string]string, 3)
			}
			out[src] = v
		}
	}
	return out
}

func mediaItemHasAnyExternalIdentity(it MediaItem) bool {
	if it.TMDBID > 0 || strings.TrimSpace(it.IMDBID) != "" || strings.TrimSpace(it.TVDBID) != "" {
		return true
	}
	for _, v := range it.ProviderIDs {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func mediaItemMatchesExternalID(it MediaItem, normSource, normID string) bool {
	if normSource == "" || normID == "" {
		return false
	}
	switch normSource {
	case "tmdb":
		if it.TMDBID > 0 && strconv.Itoa(it.TMDBID) == normID {
			return true
		}
	case "imdb":
		if strings.TrimSpace(it.IMDBID) != "" && strings.EqualFold(strings.TrimSpace(it.IMDBID), normID) {
			return true
		}
	case "tvdb":
		if strings.TrimSpace(it.TVDBID) != "" && strings.EqualFold(strings.TrimSpace(it.TVDBID), normID) {
			return true
		}
	}
	if got := lookupExternalProviderID(it.ProviderIDs, normSource); got != "" {
		return strings.EqualFold(got, normID)
	}
	return false
}

// mediaItemHasConflictingIdentity 在标题模糊兜底阶段执行防串台判定：
//  1. 显式 TMDB / IMDb 身份冲突时直接拒绝；
//  2. 显式通用外部身份（如 douban/bangumi/anilist/tvdb）同源冲突时直接拒绝；
//  3. 当请求仅携带非 TMDB/IMDb 外部身份（tmdbID <= 0 且 imdbID == ""）且未精确命中该外部 ID 时，
//     拒绝任何已刮削出权威外部身份（TMDB/IMDb/TVDB 或其他 ProviderIds）的候选条目，防止同名异作品串台。
func mediaItemHasConflictingIdentity(it MediaItem, tmdbID int, imdbID, extSource, extID string) bool {
	if tmdbID > 0 && it.TMDBID > 0 && it.TMDBID != tmdbID {
		return true
	}
	wantIMDB := strings.TrimSpace(imdbID)
	if wantIMDB != "" && strings.TrimSpace(it.IMDBID) != "" && !strings.EqualFold(strings.TrimSpace(it.IMDBID), wantIMDB) {
		return true
	}
	if extSource != "" && extID != "" {
		if mediaItemMatchesExternalID(it, extSource, extID) {
			return false
		}
		if got := lookupExternalProviderID(it.ProviderIDs, extSource); got != "" && !strings.EqualFold(got, extID) {
			return true
		}
		if extSource == "tvdb" && strings.TrimSpace(it.TVDBID) != "" && !strings.EqualFold(strings.TrimSpace(it.TVDBID), extID) {
			return true
		}
		if tmdbID <= 0 && wantIMDB == "" && mediaItemHasAnyExternalIdentity(it) {
			return true
		}
	}
	return false
}

// lookupProviderIDAny 大小写不敏感地从 map[string]any（如 Webhook JSON）提取外部 ID。
func lookupProviderIDAny(ids map[string]any, want string) string {
	if len(ids) == 0 || want == "" {
		return ""
	}
	if v, ok := ids[want]; ok && v != nil {
		if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
			return s
		}
	}
	for k, v := range ids {
		if strings.EqualFold(strings.TrimSpace(k), want) && v != nil {
			if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
				return s
			}
		}
	}
	return ""
}

// NormalizeLibraryCollectionType 将上游 Emby/Jellyfin 的 CollectionType 归一为标准枚举，
// 未识别或空值统一归为 mixed。
func NormalizeLibraryCollectionType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movies", "tvshows", "boxsets", "music", "musicvideos", "homevideos", "playlists", "mixed":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "mixed"
	}
}

var allowedLibraryIncludeTypes = map[string]string{
	"movie":      "Movie",
	"series":     "Series",
	"boxset":     "BoxSet",
	"musicalbum": "MusicAlbum",
	"musicvideo": "MusicVideo",
	"video":      "Video",
	"playlist":   "Playlist",
}

// NormalizeLibraryIncludeTypes 校验并规范化媒体库条目查询的 include_types 白名单；
// 传入为空时默认返回 ["Movie", "Series"]，遇到未知类型立即 Fail-Closed 返回 ErrInvalidQueryParam。
func NormalizeLibraryIncludeTypes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{"Movie", "Series"}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, tok := range strings.Split(entry, ",") {
			s := strings.TrimSpace(tok)
			if s == "" {
				continue
			}
			canon, ok := allowedLibraryIncludeTypes[strings.ToLower(s)]
			if !ok {
				return nil, fmt.Errorf("%w: 不支持的 include_types 项", ErrInvalidQueryParam)
			}
			if _, dup := seen[canon]; dup {
				continue
			}
			seen[canon] = struct{}{}
			out = append(out, canon)
		}
	}
	if len(out) == 0 {
		return []string{"Movie", "Series"}, nil
	}
	return out, nil
}

// NormalizeLibrarySortBy 将媒体库条目排序参数归一为白名单枚举（Random|DateCreated|PremiereDate）；
// 未提供或不支持的排序值返回空串（调用方应显式忽略并在响应 sort_by 中标注实际采用值）。
func NormalizeLibrarySortBy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "random":
		return "Random"
	case "datecreated":
		return "DateCreated"
	case "premieredate":
		return "PremiereDate"
	default:
		return ""
	}
}

// NormalizeRasterImageMIME 解析并校验允许的位图图片 MIME 白名单（image/jpeg|image/png|image/webp|image/gif）。
// 严格拒绝 SVG、HTML、XML 及任何非白名单类型。
func NormalizeRasterImageMIME(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return strings.ToLower(strings.TrimSpace(mediaType)), true
	default:
		return "", false
	}
}

// DetectRasterImageMIME 通过真实文件头魔数识别安全位图图片格式（JPEG / PNG / GIF / WebP）。
// 拒绝 SVG、HTML、文本、空数据与未知二进制格式。
func DetectRasterImageMIME(data []byte) (string, bool) {
	if len(data) < 3 {
		return "", false
	}
	// JPEG: FF D8 FF
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg", true
	}
	// PNG: 89 50 4E 47 0D 0A 1A 0A
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}) {
		return "image/png", true
	}
	// GIF: GIF87a / GIF89a
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "image/gif", true
	}
	// WebP: RIFF....WEBP
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	return "", false
}

// ValidateRasterImage 同时校验真实字节魔数与声明的 Content-Type（requireDeclared 为 true 时不允许空声明），
// 确保实际内容为安全位图图片（JPEG/PNG/WebP/GIF）且与声明 MIME 严格一致。
func ValidateRasterImage(data []byte, declaredContentType string, requireDeclared bool) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("%w: 图片内容为空", ErrUnsupportedImageType)
	}
	detected, ok := DetectRasterImageMIME(data)
	if !ok {
		return "", fmt.Errorf("%w: 仅支持 JPEG/PNG/WebP/GIF 位图格式", ErrUnsupportedImageType)
	}
	decl := strings.TrimSpace(declaredContentType)
	if decl == "" {
		if requireDeclared {
			return "", fmt.Errorf("%w: 缺少 Content-Type", ErrUnsupportedImageType)
		}
		return detected, nil
	}
	normDecl, validDecl := NormalizeRasterImageMIME(decl)
	if !validDecl {
		return "", fmt.Errorf("%w: 不允许的 Content-Type", ErrUnsupportedImageType)
	}
	if normDecl != detected {
		return "", fmt.Errorf("%w: 声明的 Content-Type 与图片内容魔数不匹配", ErrUnsupportedImageType)
	}
	return detected, nil
}
