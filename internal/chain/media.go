// Package chain 实现 MoviePilot-Neo-Go L3 业务编排层（media / site / search / dashboard / transfer / subscribe）。
// 本包仅通过 L0 domain 窄接口、L1 keylock 及 L2 能力引擎编排业务，严禁导入同层兄弟包 workflow / scheduler。
package chain

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// EpisodeAirDate 描述单集播出日历信息（来自 TMDB / Bangumi / TVDB）。
type EpisodeAirDate struct {
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	Name          string `json:"name,omitempty"`
	AirDate       string `json:"air_date,omitempty"` // YYYY-MM-DD
}

// EpisodeGroupSummary 表示 TMDB 剧集组摘要（用于番剧添加订阅时的智能提示防拆季）。
type EpisodeGroupSummary struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Type         int    `json:"type"`
	EpisodeCount int    `json:"episode_count"`
	GroupCount   int    `json:"group_count"`
}

// EpisodeGroupHint 向前端订阅表单返回番剧多剧集组智能提示。
type EpisodeGroupHint struct {
	ShouldHint bool                  `json:"should_hint"`
	Message    string                `json:"message,omitempty"`
	Groups     []EpisodeGroupSummary `json:"groups,omitempty"`
}

// MetadataGateway 定义 MediaChain 依赖的元数据刮削窄接口（由 L4 注入 internal/metadata 实现）。
type MetadataGateway interface {
	SearchMedia(ctx context.Context, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error)
	RecognizeMedia(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error)
	GetMediaDetail(ctx context.Context, source string, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error)
	GetEpisodeAirDates(ctx context.Context, tmdbID int, bangumiID int, season int, episodeGroup string) ([]EpisodeAirDate, error)
	GetEpisodeGroups(ctx context.Context, tmdbID int) ([]EpisodeGroupSummary, error)
	Discover(ctx context.Context, provider string, category string, params map[string]string) ([]domain.MediaInfo, error)
}

// MediaDetailRefresher 为 MetadataGateway 的可选扩展接口，支持在订阅完结判定前绕过本地缓存强制刷新最新元数据。
type MediaDetailRefresher interface {
	RefreshMediaDetail(ctx context.Context, source string, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error)
}

// MetadataProviderChecker 为 MetadataGateway 的可选扩展接口，用于判断底层是否至少装配了一个可用元数据来源。
type MetadataProviderChecker interface {
	HasMetadataProvider() bool
}

// MediaDetailSeasonGetter 为 MetadataGateway 的可选扩展接口，支持在获取详情与非 TMDB 投影匹配时透传剧集季号（Season）。
type MediaDetailSeasonGetter interface {
	GetMediaDetailWithSeason(ctx context.Context, source string, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error)
}

// MediaChain 编排影视识别、刮削、多剧集组检测与发现榜单聚合。
type MediaChain struct {
	recognizer  domain.MediaRecognizer
	metadata    MetadataGateway
	categorizer func(*domain.MediaInfo) string
}

// NewMediaChain 创建 MediaChain 实例。
func NewMediaChain(recognizer domain.MediaRecognizer, metadata MetadataGateway) *MediaChain {
	return &MediaChain{
		recognizer: recognizer,
		metadata:   metadata,
	}
}

// SetCategorizer 装配二级分类器（在 Recognize / GetDetail 后自动补齐 MediaInfo.Category）。
func (c *MediaChain) SetCategorizer(fn func(*domain.MediaInfo) string) {
	if c != nil {
		c.categorizer = fn
	}
}

// HasMetadata 返回 MediaChain 是否已装配可用的元数据网关。
func (c *MediaChain) HasMetadata() bool {
	if c == nil || c.metadata == nil {
		return false
	}
	if checker, ok := c.metadata.(MetadataProviderChecker); ok {
		return checker.HasMetadataProvider()
	}
	return true
}

// Recognize 根据文件名/种子主副标题执行 NeoLex v2 识别并联动元数据刮削。
func (c *MediaChain) Recognize(ctx context.Context, title, subtitle string, dirChain []string, isFile bool) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	if c.recognizer == nil {
		return nil, nil, fmt.Errorf("未装配 MediaRecognizer")
	}
	parsed, err := c.recognizer.Parse(ctx, title, subtitle, dirChain, isFile)
	if err != nil {
		return nil, nil, err
	}
	if c.metadata == nil {
		return parsed, nil, nil
	}
	info, err := c.metadata.RecognizeMedia(ctx, parsed)
	if err != nil {
		return parsed, nil, err
	}
	if info != nil && info.Category == "" && c.categorizer != nil {
		info.Category = c.categorizer(info)
	}
	return parsed, info, nil
}

// RecognizeMedia 直接根据已解析媒体元数据执行跨源识别刮削（不依赖词法解析器）。
func (c *MediaChain) RecognizeMedia(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if c == nil || c.metadata == nil || parsed == nil {
		return nil, nil
	}
	info, err := c.metadata.RecognizeMedia(ctx, parsed)
	if err != nil {
		return nil, err
	}
	if info != nil && info.Category == "" && c.categorizer != nil {
		info.Category = c.categorizer(info)
	}
	return info, nil
}

// Search 跨源搜索影视词条。
func (c *MediaChain) Search(ctx context.Context, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
	if c.metadata == nil {
		return nil, fmt.Errorf("未装配 MetadataGateway")
	}
	return c.metadata.SearchMedia(ctx, strings.TrimSpace(keyword), mtype, page)
}

// Discover 聚合 TMDB/豆瓣/Bangumi 多榜单发现页数据。
func (c *MediaChain) Discover(ctx context.Context, provider, category string, params map[string]string) ([]domain.MediaInfo, error) {
	if c.metadata == nil {
		return nil, fmt.Errorf("未装配 MetadataGateway")
	}
	return c.metadata.Discover(ctx, provider, category, params)
}

// BuildEpisodeGroupHint 检测到番剧/动画且 TMDB 含多个剧集组时给出前端微点提示与总集数对照。
func (c *MediaChain) BuildEpisodeGroupHint(ctx context.Context, media *domain.MediaInfo) EpisodeGroupHint {
	if media == nil || media.Type != domain.MediaTypeTV || media.TMDBID <= 0 || c.metadata == nil {
		return EpisodeGroupHint{}
	}
	groups, err := c.metadata.GetEpisodeGroups(ctx, media.TMDBID)
	if err != nil || len(groups) == 0 {
		return EpisodeGroupHint{}
	}
	isAnime := strings.EqualFold(media.OriginalLanguage, "ja") ||
		strings.Contains(media.Category, "动漫") ||
		strings.Contains(media.Category, "动画")
	for _, g := range media.Genres {
		if strings.Contains(g, "动画") || strings.EqualFold(g, "animation") {
			isAnime = true
			break
		}
	}
	if !isAnime && len(groups) < 2 {
		return EpisodeGroupHint{}
	}
	return EpisodeGroupHint{
		ShouldHint: true,
		Message:    fmt.Sprintf("检测到 %d 个 TMDB 剧集组，番剧按播出拆季时建议核对总集数选择对应剧集组", len(groups)),
		Groups:     groups,
	}
}

// GetDetail 按指定数据源与 ID 获取影视详情（供新建订阅自动补全海报/年份/总集数等基础字段）。
func (c *MediaChain) GetDetail(ctx context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return c.GetDetailWithSeason(ctx, source, mediaID, mtype, 0)
}

// GetDetailWithSeason 按指定数据源、ID 与可选剧集季号获取影视详情（season <= 0 时等价于 GetDetail）。
func (c *MediaChain) GetDetailWithSeason(ctx context.Context, source, mediaID string, mtype domain.MediaType, season int) (*domain.MediaInfo, error) {
	normSource := strings.ToLower(strings.TrimSpace(source))
	if c.metadata == nil {
		if normSource == metadata.SourceIMDB || normSource == "imdb_id" {
			return nil, fmt.Errorf("%w: 元数据网关未初始化", metadata.ErrMetadataProviderUnavailable)
		}
		return nil, nil
	}
	var (
		info *domain.MediaInfo
		err  error
	)
	if season > 0 {
		if sg, ok := c.metadata.(MediaDetailSeasonGetter); ok {
			info, err = sg.GetMediaDetailWithSeason(ctx, normSource, strings.TrimSpace(mediaID), mtype, season)
		} else {
			info, err = c.metadata.GetMediaDetail(ctx, normSource, strings.TrimSpace(mediaID), mtype)
		}
	} else {
		info, err = c.metadata.GetMediaDetail(ctx, normSource, strings.TrimSpace(mediaID), mtype)
	}
	if err == nil && info != nil && info.Category == "" && c.categorizer != nil {
		info.Category = c.categorizer(info)
	}
	return info, err
}

// RefreshDetail 绕过本地缓存强制拉取最新影视详情（供订阅完结/归档判定前核验最新季集数与连载状态）。
func (c *MediaChain) RefreshDetail(ctx context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	normSource := strings.ToLower(strings.TrimSpace(source))
	if c.metadata == nil {
		if normSource == metadata.SourceIMDB || normSource == "imdb_id" {
			return nil, fmt.Errorf("%w: 元数据网关未初始化", metadata.ErrMetadataProviderUnavailable)
		}
		return nil, nil
	}
	var (
		info *domain.MediaInfo
		err  error
	)
	if refresher, ok := c.metadata.(MediaDetailRefresher); ok {
		info, err = refresher.RefreshMediaDetail(ctx, normSource, strings.TrimSpace(mediaID), mtype)
	} else {
		info, err = c.metadata.GetMediaDetail(ctx, normSource, strings.TrimSpace(mediaID), mtype)
	}
	if err == nil && info != nil && info.Category == "" && c.categorizer != nil {
		info.Category = c.categorizer(info)
	}
	return info, err
}

// GetEpisodeAirDates 获取单集播出日历供订阅日历调度器使用。
func (c *MediaChain) GetEpisodeAirDates(ctx context.Context, tmdbID, bangumiID, season int, episodeGroup string) ([]EpisodeAirDate, error) {
	if c.metadata == nil {
		return nil, nil
	}
	return c.metadata.GetEpisodeAirDates(ctx, tmdbID, bangumiID, season, episodeGroup)
}

// EnrichRenameContextWithEpisodeMeta 按需查询当季分集日历（底层带 3h LRU 缓存与 singleflight），
// 为引用了 episode_title / episode_date / season_year 的重命名模板补齐单集标题与播出日期。
func EnrichRenameContextWithEpisodeMeta(
	ctx context.Context,
	mediaChain *MediaChain,
	tpl string,
	ctxMap map[string]any,
	parsed *domain.ParsedMedia,
	media *domain.MediaInfo,
) {
	if mediaChain == nil || media == nil || ctxMap == nil || !metainfo.TemplateNeedsEpisodeMeta(tpl) {
		return
	}
	if media.TMDBID <= 0 && media.BangumiID <= 0 {
		return
	}
	season, isTV := metainfo.ResolveRenameTargetSeason(parsed, media)
	if !isTV {
		return
	}
	epGroup := strings.TrimSpace(media.EpisodeGroup)
	if epGroup == "" && parsed != nil {
		epGroup = strings.TrimSpace(parsed.EpisodeGroup)
	}
	epCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	eps, err := mediaChain.GetEpisodeAirDates(epCtx, media.TMDBID, media.BangumiID, season, epGroup)
	if err != nil || len(eps) == 0 {
		return
	}
	metaList := make([]metainfo.RenameEpisodeMeta, 0, len(eps))
	for _, ep := range eps {
		metaList = append(metaList, metainfo.RenameEpisodeMeta{
			Season:  ep.SeasonNumber,
			Episode: ep.EpisodeNumber,
			Name:    ep.Name,
			AirDate: ep.AirDate,
		})
	}
	metainfo.ApplyEpisodeMetaToRenameContext(ctxMap, parsed, media, metaList)
}
