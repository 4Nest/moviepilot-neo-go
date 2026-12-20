package metadata

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ScrapingPolicy 描述单类刮削资产的落盘策略。
type ScrapingPolicy string

const (
	ScrapingPolicySkip        ScrapingPolicy = "skip"
	ScrapingPolicyMissingOnly ScrapingPolicy = "missingOnly"
	ScrapingPolicyOverwrite   ScrapingPolicy = "overwrite"
)

// ScrapingSwitches 对齐前端系统设置「ScrapingSwitchs」全部 13 项刮削三态策略。
type ScrapingSwitches struct {
	MovieNFO      ScrapingPolicy `json:"movie_nfo"`
	MoviePoster   ScrapingPolicy `json:"movie_poster"`
	MovieBackdrop ScrapingPolicy `json:"movie_backdrop"`
	MovieLogo     ScrapingPolicy `json:"movie_logo"`
	MovieDisc     ScrapingPolicy `json:"movie_disc"`
	MovieThumb    ScrapingPolicy `json:"movie_thumb"`

	TVNFO        ScrapingPolicy `json:"tv_nfo"`
	TVPoster     ScrapingPolicy `json:"tv_poster"`
	TVBackdrop   ScrapingPolicy `json:"tv_backdrop"`
	TVLogo       ScrapingPolicy `json:"tv_logo"`
	SeasonPoster ScrapingPolicy `json:"season_poster"`
	EpisodeNFO   ScrapingPolicy `json:"episode_nfo"`
	EpisodeThumb ScrapingPolicy `json:"episode_thumb"`
}

// DefaultScrapingSwitches 返回默认刮削三态（全部 missingOnly，与前端设置默认值完全一致）。
func DefaultScrapingSwitches() ScrapingSwitches {
	return ScrapingSwitches{
		MovieNFO:      ScrapingPolicyMissingOnly,
		MoviePoster:   ScrapingPolicyMissingOnly,
		MovieBackdrop: ScrapingPolicyMissingOnly,
		MovieLogo:     ScrapingPolicyMissingOnly,
		MovieDisc:     ScrapingPolicyMissingOnly,
		MovieThumb:    ScrapingPolicyMissingOnly,
		TVNFO:         ScrapingPolicyMissingOnly,
		TVPoster:      ScrapingPolicyMissingOnly,
		TVBackdrop:    ScrapingPolicyMissingOnly,
		TVLogo:        ScrapingPolicyMissingOnly,
		SeasonPoster:  ScrapingPolicyMissingOnly,
		EpisodeNFO:    ScrapingPolicyMissingOnly,
		EpisodeThumb:  ScrapingPolicyMissingOnly,
	}
}

// ParseScrapingPolicy 归一解析刮削三态枚举，兼容 missingOnly/missing_only/skip/never/overwrite/always 及布尔值。
func ParseScrapingPolicy(raw any) ScrapingPolicy {
	if raw == nil {
		return ScrapingPolicyMissingOnly
	}
	switch v := raw.(type) {
	case bool:
		if v {
			return ScrapingPolicyMissingOnly
		}
		return ScrapingPolicySkip
	case ScrapingPolicy:
		raw = string(v)
	}
	s := strings.ToLower(strings.TrimSpace(fmt.Sprint(raw)))
	switch s {
	case "skip", "never", "none", "off", "false", "0":
		return ScrapingPolicySkip
	case "overwrite", "always", "force", "all":
		return ScrapingPolicyOverwrite
	case "", "missingonly", "missing_only", "missing", "missing-only", "true", "1":
		return ScrapingPolicyMissingOnly
	default:
		return ScrapingPolicyMissingOnly
	}
}

// ParseScrapingSwitches 将 systemconfig 中存储的 ScrapingSwitchs（map / JSON 字符串 / bytes）解析为强类型策略。
func ParseScrapingSwitches(raw any) ScrapingSwitches {
	sw := DefaultScrapingSwitches()
	if raw == nil {
		return sw
	}
	var m map[string]any
	switch v := raw.(type) {
	case map[string]any:
		m = v
	case map[string]string:
		m = make(map[string]any, len(v))
		for k, val := range v {
			m[k] = val
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			_ = json.Unmarshal([]byte(trimmed), &m)
		}
	case []byte:
		if len(bytes.TrimSpace(v)) > 0 {
			_ = json.Unmarshal(v, &m)
		}
	default:
		if b, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(b, &m)
		}
	}
	if len(m) == 0 {
		return sw
	}
	apply := func(key string, dst *ScrapingPolicy) {
		if val, ok := m[key]; ok && val != nil {
			*dst = ParseScrapingPolicy(val)
		}
	}
	apply("movie_nfo", &sw.MovieNFO)
	apply("movie_poster", &sw.MoviePoster)
	apply("movie_backdrop", &sw.MovieBackdrop)
	apply("movie_logo", &sw.MovieLogo)
	apply("movie_disc", &sw.MovieDisc)
	apply("movie_thumb", &sw.MovieThumb)
	apply("tv_nfo", &sw.TVNFO)
	apply("tv_poster", &sw.TVPoster)
	apply("tv_backdrop", &sw.TVBackdrop)
	apply("tv_logo", &sw.TVLogo)
	apply("season_poster", &sw.SeasonPoster)
	apply("episode_nfo", &sw.EpisodeNFO)
	apply("episode_thumb", &sw.EpisodeThumb)
	return sw
}

// LocalScraperDeps 定义本地 NFO 与海报/单集剧照落盘刮削器依赖。
type LocalScraperDeps struct {
	Aggregator       *Aggregator
	TMDB             *TMDBClient
	HTTPClient       *http.Client
	HTTPClientGetter func(context.Context) *http.Client
	Logger           *slog.Logger
}

// LocalScraper 负责在整理入库或手动刮削后，按 ScrapingSwitchs 原子写入 Kodi/Emby 兼容 NFO 及封面图片。
type LocalScraper struct {
	deps LocalScraperDeps
}

// NewLocalScraper 创建本地元数据/图片落盘刮削器。
func NewLocalScraper(deps LocalScraperDeps) *LocalScraper {
	return &LocalScraper{deps: deps}
}

// LocalScrapeRequest 描述单个已落盘媒体文件（或 BDMV 目录）的刮削请求。
type LocalScrapeRequest struct {
	DestPath     string
	Media        *domain.MediaInfo
	Parsed       *domain.ParsedMedia
	Season       int
	HasSeason    bool
	Episodes     []int
	EpisodeGroup string
	Switches     ScrapingSwitches
	Logger       *slog.Logger
}

// LocalScrapeReport 汇总本次刮削生成、跳过及告警详情。
type LocalScrapeReport struct {
	WrittenFiles []string
	SkippedFiles []string
	Warnings     []string
}

type scrapeNFOUniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type scrapeNFOMovie struct {
	XMLName       xml.Name            `xml:"movie"`
	Title         string              `xml:"title"`
	OriginalTitle string              `xml:"originaltitle,omitempty"`
	Year          string              `xml:"year,omitempty"`
	TMDBID        int                 `xml:"tmdbid,omitempty"`
	IMDBID        string              `xml:"imdbid,omitempty"`
	UniqueIDs     []scrapeNFOUniqueID `xml:"uniqueid,omitempty"`
	Plot          string              `xml:"plot,omitempty"`
	Rating        float64             `xml:"rating,omitempty"`
	Premiered     string              `xml:"premiered,omitempty"`
	Runtime       int                 `xml:"runtime,omitempty"`
	Genres        []string            `xml:"genre,omitempty"`
}

type scrapeNFOTVShow struct {
	XMLName       xml.Name            `xml:"tvshow"`
	Title         string              `xml:"title"`
	OriginalTitle string              `xml:"originaltitle,omitempty"`
	Year          string              `xml:"year,omitempty"`
	TMDBID        int                 `xml:"tmdbid,omitempty"`
	IMDBID        string              `xml:"imdbid,omitempty"`
	TVDBID        string              `xml:"tvdbid,omitempty"`
	UniqueIDs     []scrapeNFOUniqueID `xml:"uniqueid,omitempty"`
	Plot          string              `xml:"plot,omitempty"`
	Rating        float64             `xml:"rating,omitempty"`
	Premiered     string              `xml:"premiered,omitempty"`
	Genres        []string            `xml:"genre,omitempty"`
}

type scrapeNFOEpisode struct {
	XMLName   xml.Name            `xml:"episodedetails"`
	Title     string              `xml:"title"`
	ShowTitle string              `xml:"showtitle,omitempty"`
	Season    int                 `xml:"season"`
	Episode   int                 `xml:"episode"`
	Year      string              `xml:"year,omitempty"`
	TMDBID    int                 `xml:"tmdbid,omitempty"`
	IMDBID    string              `xml:"imdbid,omitempty"`
	UniqueIDs []scrapeNFOUniqueID `xml:"uniqueid,omitempty"`
	Plot      string              `xml:"plot,omitempty"`
	Rating    float64             `xml:"rating,omitempty"`
	Aired     string              `xml:"aired,omitempty"`
	Runtime   int                 `xml:"runtime,omitempty"`
}

var (
	reSeasonFolder = regexp.MustCompile(`(?i)^(season\s*\d+|specials|第\s*\d+\s*季)$`)
	reFallbackSE   = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,4})`)
	reFallbackEp   = regexp.MustCompile(`(?i)(?:^|[\s._\-\[])(?:EP?|第)(\d{1,4})(?:[\s._\-\]集]|$)`)
)

// ScrapeLocalMedia 对已落盘的本地视频、STRM 或原盘目录执行 NFO 与封面图片刮削。
// 剧集场景下即使剧集根目录已存在旧 tvshow.nfo / poster.jpg，仍会独立检查并补齐当前新入库单集的 .nfo 与 -thumb.jpg。
func (s *LocalScraper) ScrapeLocalMedia(ctx context.Context, req LocalScrapeRequest) (*LocalScrapeReport, error) {
	report := &LocalScrapeReport{}
	if s == nil {
		return report, nil
	}
	logger := req.Logger
	if logger == nil {
		logger = s.deps.Logger
	}
	cleanDest := filepath.Clean(strings.TrimSpace(req.DestPath))
	if cleanDest == "" || cleanDest == "." || !filepath.IsAbs(cleanDest) {
		return report, errors.New("本地刮削目标路径无效")
	}
	st, err := os.Stat(cleanDest)
	if err != nil {
		return report, fmt.Errorf("本地刮削目标不存在: %w", err)
	}
	isDir := st.IsDir()

	if req.Media == nil {
		return report, errors.New("缺少媒体元数据，无法执行本地刮削")
	}
	mediaCopy := *req.Media
	media := &mediaCopy
	sw := req.Switches
	if sw.EpisodeNFO == "" && sw.MovieNFO == "" && sw.TVNFO == "" {
		sw = DefaultScrapingSwitches()
	}

	mtype := domain.NormalizeMediaType(string(media.Type))
	if mtype == domain.MediaTypeUnknown && req.Parsed != nil {
		mtype = req.Parsed.Type
	}
	if mtype == domain.MediaTypeUnknown {
		mtype = domain.MediaTypeMovie
	}
	media.Type = mtype

	recordWarn := func(msg string, attrs ...any) {
		report.Warnings = append(report.Warnings, msg)
		if logger != nil {
			logger.WarnContext(ctx, msg, attrs...)
		}
	}

	// 若现有 MediaInfo 缺少详情/海报字段但具备 TMDBID，先尝试补齐一次详情（单集/剧集/电影通用）
	if media.TMDBID > 0 && (strings.TrimSpace(media.Overview) == "" || strings.TrimSpace(media.PosterPath) == "" || strings.TrimSpace(media.BackdropPath) == "") {
		if enriched := s.enrichMediaDetail(ctx, media); enriched != nil {
			mergeMediaInfoForScrape(media, enriched)
		}
	}

	if media.Type == domain.MediaTypeTV {
		s.scrapeTVTarget(ctx, cleanDest, isDir, media, req, sw, report, recordWarn)
	} else {
		s.scrapeMovieTarget(ctx, cleanDest, isDir, media, sw, report, recordWarn)
	}

	if logger != nil && (len(report.WrittenFiles) > 0 || len(report.Warnings) > 0) {
		if len(report.Warnings) > 0 {
			logger.WarnContext(ctx, fmt.Sprintf("整理刮削完成（写入 %d 个文件，跳过 %d 个，警告 %d 条）：%s",
				len(report.WrittenFiles), len(report.SkippedFiles), len(report.Warnings), filepath.Base(cleanDest)),
				"dest", cleanDest,
				"tmdb_id", media.TMDBID,
				"written", len(report.WrittenFiles),
				"skipped", len(report.SkippedFiles),
				"warnings", strings.Join(report.Warnings, "; "),
			)
		} else {
			logger.InfoContext(ctx, fmt.Sprintf("整理刮削完成（写入 %d 个文件）：%s",
				len(report.WrittenFiles), filepath.Base(cleanDest)),
				"dest", cleanDest,
				"tmdb_id", media.TMDBID,
				"written_files", strings.Join(report.WrittenFiles, ", "),
			)
		}
	}
	return report, nil
}

func (s *LocalScraper) scrapeTVTarget(
	ctx context.Context,
	cleanDest string,
	isDir bool,
	media *domain.MediaInfo,
	req LocalScrapeRequest,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	recordWarn func(string, ...any),
) {
	destDir := cleanDest
	if !isDir {
		destDir = filepath.Dir(cleanDest)
	}
	tvShowDir := resolveTVShowRootDir(destDir)
	season, episode := resolveSeasonEpisodeForScrape(cleanDest, req)

	// 1. 剧集根目录资产（tvshow.nfo / poster.jpg / fanart.jpg）：严格独立判定，绝不因 tvshow.nfo 已存在而跳过单集刮削
	tvNFOPath := filepath.Join(tvShowDir, "tvshow.nfo")
	if shouldWriteScrapeAsset(tvNFOPath, sw.TVNFO) {
		if xmlBytes, err := marshalScrapeNFOXML(scrapeNFOTVShow{
			Title:         media.Title,
			OriginalTitle: media.OriginalTitle,
			Year:          media.Year,
			TMDBID:        media.TMDBID,
			IMDBID:        media.IMDBID,
			TVDBID:        media.TVDBID,
			UniqueIDs:     buildScrapeNFOUniqueIDs(media),
			Plot:          media.Overview,
			Rating:        media.VoteAverage,
			Premiered:     media.ReleaseDate,
			Genres:        media.Genres,
		}); err != nil {
			recordWarn("生成 tvshow.nfo 失败: "+err.Error(), "path", tvNFOPath, "tmdb_id", media.TMDBID)
		} else if err := atomicWriteScrapeFile(tvNFOPath, xmlBytes, 0o644); err != nil {
			recordWarn("写入 tvshow.nfo 失败: "+err.Error(), "path", tvNFOPath, "tmdb_id", media.TMDBID)
		} else {
			report.WrittenFiles = append(report.WrittenFiles, tvNFOPath)
		}
	} else {
		report.SkippedFiles = append(report.SkippedFiles, tvNFOPath)
	}

	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "poster.jpg"), media.PosterPath, sw.TVPoster, "剧集海报", report, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "fanart.jpg"), media.BackdropPath, sw.TVBackdrop, "剧集背景图", report, recordWarn)

	// 2. 计算季级与单集级目标路径，仅在确有缺失/需覆写资产时拉取 TMDB 分季详情
	seasonPosterPath := ""
	if season >= 0 {
		seasonPosterPath = filepath.Join(tvShowDir, formatSeasonPosterFilename(season))
	}
	needSeasonPoster := seasonPosterPath != "" && shouldWriteScrapeAsset(seasonPosterPath, sw.SeasonPoster)

	stemPath := ""
	epNFOPath := ""
	epThumbPath := ""
	needEpNFO := false
	needEpThumb := false
	if !isDir && episode > 0 {
		stemPath = stripFileExt(cleanDest)
		epNFOPath = stemPath + ".nfo"
		epThumbPath = stemPath + "-thumb.jpg"
		needEpNFO = shouldWriteScrapeAsset(epNFOPath, sw.EpisodeNFO)
		needEpThumb = shouldWriteScrapeAsset(epThumbPath, sw.EpisodeThumb)
		if !needEpNFO {
			report.SkippedFiles = append(report.SkippedFiles, epNFOPath)
		}
		if !needEpThumb {
			report.SkippedFiles = append(report.SkippedFiles, epThumbPath)
		}
	} else if !isDir && episode <= 0 && (sw.EpisodeNFO != ScrapingPolicySkip || sw.EpisodeThumb != ScrapingPolicySkip) {
		recordWarn("单集刮削跳过：未能从整理上下文或文件名解析出有效集号", "dest", cleanDest, "tmdb_id", media.TMDBID, "season", season)
	}

	var (
		seasonCal *SeasonAirCalendar
		epInfo    *EpisodeAirInfo
	)
	if (needSeasonPoster || needEpNFO || needEpThumb) && media.TMDBID > 0 {
		var fetchErr error
		seasonCal, epInfo, fetchErr = s.fetchSeasonAndEpisodeInfo(ctx, media.TMDBID, season, episode, req.EpisodeGroup)
		if fetchErr != nil {
			recordWarn(fmt.Sprintf("拉取 TMDB 分集元数据失败（TMDB=%d S%02dE%02d）: %v", media.TMDBID, season, episode, fetchErr),
				"tmdb_id", media.TMDBID, "season", season, "episode", episode, "dest", cleanDest, "error", fetchErr.Error())
		}
	}

	// 3. 季海报
	if needSeasonPoster && seasonCal != nil && strings.TrimSpace(seasonCal.PosterPath) != "" {
		s.maybeDownloadAsset(ctx, seasonPosterPath, seasonCal.PosterPath, sw.SeasonPoster, "季海报", report, recordWarn)
	} else if seasonPosterPath != "" && !needSeasonPoster {
		report.SkippedFiles = append(report.SkippedFiles, seasonPosterPath)
	}

	// 4. 单集 NFO（<video_stem>.nfo）
	if needEpNFO {
		epTitle := fmt.Sprintf("第 %d 集", episode)
		epPlot := media.Overview
		epAired := media.ReleaseDate
		epRating := media.VoteAverage
		epRuntime := 0
		if epInfo != nil {
			if strings.TrimSpace(epInfo.Name) != "" {
				epTitle = strings.TrimSpace(epInfo.Name)
			}
			if strings.TrimSpace(epInfo.Overview) != "" {
				epPlot = strings.TrimSpace(epInfo.Overview)
			}
			if strings.TrimSpace(epInfo.AirDate) != "" {
				epAired = strings.TrimSpace(epInfo.AirDate)
			}
			if epInfo.VoteAverage > 0 {
				epRating = epInfo.VoteAverage
			}
			if epInfo.Runtime > 0 {
				epRuntime = epInfo.Runtime
			}
		}
		epXML, err := marshalScrapeNFOXML(scrapeNFOEpisode{
			Title:     epTitle,
			ShowTitle: media.Title,
			Season:    season,
			Episode:   episode,
			Year:      media.Year,
			TMDBID:    media.TMDBID,
			IMDBID:    media.IMDBID,
			UniqueIDs: buildScrapeNFOUniqueIDs(media),
			Plot:      epPlot,
			Rating:    epRating,
			Aired:     epAired,
			Runtime:   epRuntime,
		})
		if err != nil {
			recordWarn("生成单集 NFO 失败: "+err.Error(), "path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", episode)
		} else if err := atomicWriteScrapeFile(epNFOPath, epXML, 0o644); err != nil {
			recordWarn("写入单集 NFO 失败: "+err.Error(), "path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", episode)
		} else {
			report.WrittenFiles = append(report.WrittenFiles, epNFOPath)
		}
	}

	// 5. 单集缩略图封面（<video_stem>-thumb.jpg）
	if needEpThumb {
		stillURL := ""
		if epInfo != nil {
			stillURL = strings.TrimSpace(epInfo.StillPath)
		}
		if stillURL == "" {
			recordWarn(fmt.Sprintf("单集暂无 TMDB 剧照（still_path 为空），未生成单集封面（TMDB=%d S%02dE%02d）", media.TMDBID, season, episode),
				"path", epThumbPath, "tmdb_id", media.TMDBID, "season", season, "episode", episode)
		} else {
			s.maybeDownloadAsset(ctx, epThumbPath, stillURL, sw.EpisodeThumb, "单集封面", report, recordWarn)
		}
	}
}

func (s *LocalScraper) scrapeMovieTarget(
	ctx context.Context,
	cleanDest string,
	isDir bool,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	recordWarn func(string, ...any),
) {
	movieDir := cleanDest
	nfoPath := filepath.Join(cleanDest, "movie.nfo")
	if !isDir {
		movieDir = filepath.Dir(cleanDest)
		nfoPath = stripFileExt(cleanDest) + ".nfo"
	}

	if shouldWriteScrapeAsset(nfoPath, sw.MovieNFO) {
		movieXML, err := marshalScrapeNFOXML(scrapeNFOMovie{
			Title:         media.Title,
			OriginalTitle: media.OriginalTitle,
			Year:          media.Year,
			TMDBID:        media.TMDBID,
			IMDBID:        media.IMDBID,
			UniqueIDs:     buildScrapeNFOUniqueIDs(media),
			Plot:          media.Overview,
			Rating:        media.VoteAverage,
			Premiered:     media.ReleaseDate,
			Runtime:       media.Runtime,
			Genres:        media.Genres,
		})
		if err != nil {
			recordWarn("生成电影 NFO 失败: "+err.Error(), "path", nfoPath, "tmdb_id", media.TMDBID)
		} else if err := atomicWriteScrapeFile(nfoPath, movieXML, 0o644); err != nil {
			recordWarn("写入电影 NFO 失败: "+err.Error(), "path", nfoPath, "tmdb_id", media.TMDBID)
		} else {
			report.WrittenFiles = append(report.WrittenFiles, nfoPath)
		}
	} else {
		report.SkippedFiles = append(report.SkippedFiles, nfoPath)
	}

	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "poster.jpg"), media.PosterPath, sw.MoviePoster, "电影海报", report, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "fanart.jpg"), media.BackdropPath, sw.MovieBackdrop, "电影背景图", report, recordWarn)
}

func (s *LocalScraper) maybeDownloadAsset(
	ctx context.Context,
	dstPath, imgURL string,
	policy ScrapingPolicy,
	label string,
	report *LocalScrapeReport,
	recordWarn func(string, ...any),
) {
	if !shouldWriteScrapeAsset(dstPath, policy) {
		report.SkippedFiles = append(report.SkippedFiles, dstPath)
		return
	}
	u := strings.TrimSpace(imgURL)
	if u == "" || (!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://")) {
		return
	}
	if err := s.downloadImageAtomic(ctx, u, dstPath); err != nil {
		recordWarn(fmt.Sprintf("下载%s失败: %v", label, err), "path", dstPath, "url", u, "error", err.Error())
		return
	}
	report.WrittenFiles = append(report.WrittenFiles, dstPath)
}

func (s *LocalScraper) enrichMediaDetail(ctx context.Context, media *domain.MediaInfo) *domain.MediaInfo {
	if media == nil || media.TMDBID <= 0 {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if s.deps.TMDB != nil {
		if det, err := s.deps.TMDB.GetDetail(qCtx, media.Type, media.TMDBID, 0, ""); err == nil && det != nil {
			cp := det.Media
			return &cp
		}
	}
	if s.deps.Aggregator != nil {
		if res, err := s.deps.Aggregator.Scrape(qCtx, ScrapeQuery{
			TMDBID:    media.TMDBID,
			MediaType: media.Type,
		}); err == nil && res != nil && res.Media != nil {
			return res.Media
		}
	}
	return nil
}

func mergeMediaInfoForScrape(dst, src *domain.MediaInfo) {
	if dst == nil || src == nil {
		return
	}
	if strings.TrimSpace(dst.Title) == "" {
		dst.Title = src.Title
	}
	if strings.TrimSpace(dst.OriginalTitle) == "" {
		dst.OriginalTitle = src.OriginalTitle
	}
	if strings.TrimSpace(dst.Year) == "" {
		dst.Year = src.Year
	}
	if strings.TrimSpace(dst.Overview) == "" {
		dst.Overview = src.Overview
	}
	if strings.TrimSpace(dst.PosterPath) == "" {
		dst.PosterPath = src.PosterPath
	}
	if strings.TrimSpace(dst.BackdropPath) == "" {
		dst.BackdropPath = src.BackdropPath
	}
	if strings.TrimSpace(dst.IMDBID) == "" {
		dst.IMDBID = src.IMDBID
	}
	if strings.TrimSpace(dst.TVDBID) == "" {
		dst.TVDBID = src.TVDBID
	}
	if strings.TrimSpace(dst.ReleaseDate) == "" {
		dst.ReleaseDate = src.ReleaseDate
	}
	if dst.VoteAverage == 0 {
		dst.VoteAverage = src.VoteAverage
	}
	if dst.Runtime == 0 {
		dst.Runtime = src.Runtime
	}
	if len(dst.Genres) == 0 && len(src.Genres) > 0 {
		dst.Genres = append([]string(nil), src.Genres...)
	}
}

func (s *LocalScraper) fetchSeasonAndEpisodeInfo(
	ctx context.Context,
	tmdbID, season, episode int,
	episodeGroup string,
) (*SeasonAirCalendar, *EpisodeAirInfo, error) {
	qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var (
		seasonCal *SeasonAirCalendar
		epInfo    *EpisodeAirInfo
		lastErr   error
	)

	if s.deps.TMDB != nil {
		if strings.TrimSpace(episodeGroup) != "" {
			if groupEps, err := s.deps.TMDB.GetEpisodeGroupCalendar(qCtx, episodeGroup); err == nil {
				for i := range groupEps {
					if groupEps[i].Season == season && groupEps[i].Episode == episode {
						cp := groupEps[i]
						epInfo = &cp
						break
					}
				}
			} else {
				lastErr = err
			}
		}
		if sc, err := s.deps.TMDB.GetSeasonCalendar(qCtx, tmdbID, season); err == nil && sc != nil {
			seasonCal = sc
			if epInfo == nil && episode > 0 {
				for i := range sc.Episodes {
					if sc.Episodes[i].Episode == episode {
						cp := sc.Episodes[i]
						epInfo = &cp
						break
					}
				}
			}
		} else if err != nil {
			lastErr = err
		}
	}

	if (seasonCal == nil || (episode > 0 && epInfo == nil)) && s.deps.Aggregator != nil {
		res, err := s.deps.Aggregator.Scrape(qCtx, ScrapeQuery{
			TMDBID:          tmdbID,
			MediaType:       domain.MediaTypeTV,
			Season:          season,
			Episode:         episode,
			EpisodeGroup:    strings.TrimSpace(episodeGroup),
			IncludeCalendar: true,
		})
		if err != nil {
			lastErr = err
		} else if res != nil {
			if seasonCal == nil {
				for i := range res.Seasons {
					if res.Seasons[i].Season == season {
						cp := res.Seasons[i]
						seasonCal = &cp
						break
					}
				}
			}
			if epInfo == nil && episode > 0 {
				for i := range res.Calendar {
					if res.Calendar[i].Season == season && res.Calendar[i].Episode == episode {
						cp := res.Calendar[i]
						epInfo = &cp
						break
					}
				}
				if epInfo == nil && seasonCal != nil {
					for i := range seasonCal.Episodes {
						if seasonCal.Episodes[i].Episode == episode {
							cp := seasonCal.Episodes[i]
							epInfo = &cp
							break
						}
					}
				}
			}
		}
	}

	if seasonCal == nil && epInfo == nil && lastErr != nil {
		return nil, nil, lastErr
	}
	return seasonCal, epInfo, nil
}

func (s *LocalScraper) downloadImageAtomic(ctx context.Context, imgURL, dstPath string) error {
	dlCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var cli *http.Client
	if s.deps.HTTPClientGetter != nil {
		cli = s.deps.HTTPClientGetter(dlCtx)
	}
	if cli == nil {
		cli = s.deps.HTTPClient
	}
	if cli == nil {
		cli = &http.Client{Timeout: 12 * time.Second}
	}

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, imgURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MoviePilot-Neo-Go/1.0)")
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 15<<20))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("图片内容为空")
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if ct != "" && !strings.HasPrefix(ct, "image/") && !strings.HasPrefix(ct, "application/octet-stream") {
		return fmt.Errorf("非有效图片类型: %s", ct)
	}
	return atomicWriteScrapeFile(dstPath, data, 0o644)
}

func shouldWriteScrapeAsset(targetPath string, policy ScrapingPolicy) bool {
	if strings.TrimSpace(targetPath) == "" {
		return false
	}
	switch ParseScrapingPolicy(policy) {
	case ScrapingPolicySkip:
		return false
	case ScrapingPolicyOverwrite:
		return true
	default: // ScrapingPolicyMissingOnly
		st, err := os.Stat(targetPath)
		if err != nil {
			return os.IsNotExist(err)
		}
		return st.Size() == 0
	}
}

func resolveTVShowRootDir(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == "/" {
		return clean
	}
	base := strings.TrimSpace(filepath.Base(clean))
	if reSeasonFolder.MatchString(base) {
		parent := filepath.Dir(clean)
		if parent != "" && parent != "." && parent != "/" && parent != clean {
			return parent
		}
	}
	return clean
}

func resolveSeasonEpisodeForScrape(destPath string, req LocalScrapeRequest) (season int, episode int) {
	season = -1
	if req.HasSeason || req.Season > 0 {
		season = req.Season
	} else if req.Parsed != nil && req.Parsed.BeginSeason != nil && *req.Parsed.BeginSeason >= 0 {
		season = *req.Parsed.BeginSeason
	} else if req.Media != nil && req.Media.Season != nil && *req.Media.Season >= 0 {
		season = *req.Media.Season
	}

	if len(req.Episodes) > 0 && req.Episodes[0] > 0 {
		episode = req.Episodes[0]
	} else if req.Parsed != nil && req.Parsed.BeginEpisode != nil && *req.Parsed.BeginEpisode > 0 {
		episode = *req.Parsed.BeginEpisode
	}

	base := filepath.Base(destPath)
	if m := reFallbackSE.FindStringSubmatch(base); len(m) == 3 {
		if season < 0 {
			if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
				season = sn
			}
		}
		if episode <= 0 {
			if ep, err := strconv.Atoi(m[2]); err == nil && ep > 0 {
				episode = ep
			}
		}
	}
	if episode <= 0 {
		if m := reFallbackEp.FindStringSubmatch(base); len(m) == 2 {
			if ep, err := strconv.Atoi(m[1]); err == nil && ep > 0 {
				episode = ep
			}
		}
	}
	if season < 0 {
		season = 1
	}
	return season, episode
}

func formatSeasonPosterFilename(season int) string {
	if season == 0 {
		return "season-specials-poster.jpg"
	}
	if season < 10 {
		return fmt.Sprintf("season0%d-poster.jpg", season)
	}
	return fmt.Sprintf("season%d-poster.jpg", season)
}

func stripFileExt(p string) string {
	ext := filepath.Ext(p)
	if ext == "" {
		return p
	}
	return strings.TrimSuffix(p, ext)
}

func buildScrapeNFOUniqueIDs(m *domain.MediaInfo) []scrapeNFOUniqueID {
	var ids []scrapeNFOUniqueID
	if m == nil {
		return ids
	}
	if m.TMDBID > 0 {
		ids = append(ids, scrapeNFOUniqueID{Type: "tmdb", Default: true, Value: strconv.Itoa(m.TMDBID)})
	}
	if strings.TrimSpace(m.IMDBID) != "" {
		ids = append(ids, scrapeNFOUniqueID{Type: "imdb", Default: len(ids) == 0, Value: strings.TrimSpace(m.IMDBID)})
	}
	if strings.TrimSpace(m.TVDBID) != "" {
		ids = append(ids, scrapeNFOUniqueID{Type: "tvdb", Value: strings.TrimSpace(m.TVDBID)})
	}
	return ids
}

func marshalScrapeNFOXML(v any) ([]byte, error) {
	body, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	buf.Write(body)
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func atomicWriteScrapeFile(targetPath string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmpPath := filepath.Join(dir, "."+filepath.Base(targetPath)+".tmp."+hex.EncodeToString(rb[:]))
	if err := os.WriteFile(tmpPath, content, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
