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
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ScrapingPolicy 描述单类刮削资产的落盘策略。
type ScrapingPolicy string

const (
	ScrapingPolicySkip        ScrapingPolicy = "skip"
	ScrapingPolicyMissingOnly ScrapingPolicy = "missingOnly"
	ScrapingPolicyOverwrite   ScrapingPolicy = "overwrite"
)

// ScrapingSwitches 对齐前端系统设置「ScrapingSwitchs」全部 12 项刮削三态策略。
type ScrapingSwitches struct {
	MovieNFO      ScrapingPolicy `json:"movie_nfo"`
	MoviePoster   ScrapingPolicy `json:"movie_poster"`
	MovieBackdrop ScrapingPolicy `json:"movie_backdrop"`
	MovieLogo     ScrapingPolicy `json:"movie_logo"`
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

// normalizeScrapingSwitches 仅对空字段补齐默认 missingOnly，严禁覆盖调用方已显式指定的单项策略。
func normalizeScrapingSwitches(sw ScrapingSwitches) ScrapingSwitches {
	if sw == (ScrapingSwitches{}) {
		return DefaultScrapingSwitches()
	}
	fill := func(p ScrapingPolicy) ScrapingPolicy {
		if strings.TrimSpace(string(p)) == "" {
			return ScrapingPolicyMissingOnly
		}
		return ParseScrapingPolicy(p)
	}
	return ScrapingSwitches{
		MovieNFO:      fill(sw.MovieNFO),
		MoviePoster:   fill(sw.MoviePoster),
		MovieBackdrop: fill(sw.MovieBackdrop),
		MovieLogo:     fill(sw.MovieLogo),
		MovieThumb:    fill(sw.MovieThumb),
		TVNFO:         fill(sw.TVNFO),
		TVPoster:      fill(sw.TVPoster),
		TVBackdrop:    fill(sw.TVBackdrop),
		TVLogo:        fill(sw.TVLogo),
		SeasonPoster:  fill(sw.SeasonPoster),
		EpisodeNFO:    fill(sw.EpisodeNFO),
		EpisodeThumb:  fill(sw.EpisodeThumb),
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

// WithoutOverwrite 返回将所有 overwrite 策略降级为 missingOnly 的副本（skip 保持 skip），
// 用于覆盖跳过场景下仅补齐缺失 NFO/图片而不覆写既有文件。
func (sw ScrapingSwitches) WithoutOverwrite() ScrapingSwitches {
	downgrade := func(p ScrapingPolicy) ScrapingPolicy {
		if ParseScrapingPolicy(p) == ScrapingPolicyOverwrite {
			return ScrapingPolicyMissingOnly
		}
		return p
	}
	return ScrapingSwitches{
		MovieNFO:      downgrade(sw.MovieNFO),
		MoviePoster:   downgrade(sw.MoviePoster),
		MovieBackdrop: downgrade(sw.MovieBackdrop),
		MovieLogo:     downgrade(sw.MovieLogo),
		MovieThumb:    downgrade(sw.MovieThumb),
		TVNFO:         downgrade(sw.TVNFO),
		TVPoster:      downgrade(sw.TVPoster),
		TVBackdrop:    downgrade(sw.TVBackdrop),
		TVLogo:        downgrade(sw.TVLogo),
		SeasonPoster:  downgrade(sw.SeasonPoster),
		EpisodeNFO:    downgrade(sw.EpisodeNFO),
		EpisodeThumb:  downgrade(sw.EpisodeThumb),
	}
}

// ScrapeOverrideMode 描述单次本地刮削请求的覆盖模式（仅对当次请求生效，绝不修改全局 ScrapingSwitchs）。
type ScrapeOverrideMode string

const (
	ScrapeOverrideModeDefault     ScrapeOverrideMode = ""             // 沿用宿主系统 ScrapingSwitchs 策略
	ScrapeOverrideModeMissingOnly ScrapeOverrideMode = "missing_only" // 仅补齐缺失 NFO/图片（将 overwrite 降级为 missingOnly，保留 skip）
	ScrapeOverrideModeForceAll    ScrapeOverrideMode = "force_all"    // 强制覆盖已有 NFO/图片（将 missingOnly 升级为 overwrite，保留 skip）
)

// ParseScrapeOverrideMode 校验并归一化请求级覆盖模式；未知非空值返回错误。
func ParseScrapeOverrideMode(raw string) (ScrapeOverrideMode, error) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "":
		return ScrapeOverrideModeDefault, nil
	case string(ScrapeOverrideModeMissingOnly):
		return ScrapeOverrideModeMissingOnly, nil
	case string(ScrapeOverrideModeForceAll):
		return ScrapeOverrideModeForceAll, nil
	default:
		return "", fmt.Errorf("无效的刮削覆盖模式 mode=%q（仅支持空值、missing_only 或 force_all）", trimmed)
	}
}

// WithOverwrite 返回将所有 missingOnly 策略升级为 overwrite 的副本（skip 保持 skip），
// 用于请求级 force_all 覆盖已有 NFO/图片而不越权开启管理员已显式关闭的资产项。
func (sw ScrapingSwitches) WithOverwrite() ScrapingSwitches {
	norm := normalizeScrapingSwitches(sw)
	upgrade := func(p ScrapingPolicy) ScrapingPolicy {
		if ParseScrapingPolicy(p) == ScrapingPolicySkip {
			return ScrapingPolicySkip
		}
		return ScrapingPolicyOverwrite
	}
	return ScrapingSwitches{
		MovieNFO:      upgrade(norm.MovieNFO),
		MoviePoster:   upgrade(norm.MoviePoster),
		MovieBackdrop: upgrade(norm.MovieBackdrop),
		MovieLogo:     upgrade(norm.MovieLogo),
		MovieThumb:    upgrade(norm.MovieThumb),
		TVNFO:         upgrade(norm.TVNFO),
		TVPoster:      upgrade(norm.TVPoster),
		TVBackdrop:    upgrade(norm.TVBackdrop),
		TVLogo:        upgrade(norm.TVLogo),
		SeasonPoster:  upgrade(norm.SeasonPoster),
		EpisodeNFO:    upgrade(norm.EpisodeNFO),
		EpisodeThumb:  upgrade(norm.EpisodeThumb),
	}
}

// ApplyOverrideMode 按请求级覆盖模式返回当次请求生效的刮削开关副本（绝不修改原值与全局配置）。
func (sw ScrapingSwitches) ApplyOverrideMode(mode ScrapeOverrideMode) ScrapingSwitches {
	switch mode {
	case ScrapeOverrideModeMissingOnly:
		return normalizeScrapingSwitches(sw).WithoutOverwrite()
	case ScrapeOverrideModeForceAll:
		return sw.WithOverwrite()
	default:
		return sw
	}
}

// ErrScrapeImageSSRFBlocked 表示刮削图片下载地址或重定向目标被 SSRF 安全策略拦截。
var ErrScrapeImageSSRFBlocked = errors.New("刮削图片下载目标被 SSRF 安全策略拦截")

var (
	localScraperLookupMu     sync.RWMutex
	localScraperLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
)

// SetLocalScraperLookupIPAddrForTest 允许单元测试注入自定义 DNS 解析器（用于验证拨号层 DNS Rebinding 拦截），返回恢复函数。
func SetLocalScraperLookupIPAddrForTest(fn func(ctx context.Context, host string) ([]net.IPAddr, error)) func() {
	localScraperLookupMu.Lock()
	prev := localScraperLookupIPAddr
	if fn != nil {
		localScraperLookupIPAddr = fn
	} else {
		localScraperLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	}
	localScraperLookupMu.Unlock()
	return func() {
		localScraperLookupMu.Lock()
		localScraperLookupIPAddr = prev
		localScraperLookupMu.Unlock()
	}
}

func lookupScrapeImageIPAddrs(ctx context.Context, host string) ([]net.IPAddr, error) {
	localScraperLookupMu.RLock()
	fn := localScraperLookupIPAddr
	localScraperLookupMu.RUnlock()
	return fn(ctx, host)
}

// LocalScraperDeps 定义本地 NFO 与海报/单集剧照落盘刮削器依赖。
type LocalScraperDeps struct {
	Aggregator            *Aggregator
	TMDB                  *TMDBClient
	HTTPClient            *http.Client
	HTTPClientGetter      func(context.Context) *http.Client
	Logger                *slog.Logger
	AllowPrivateImageURLs bool // 仅用于本地 httptest 单元测试放行回环 mock 图片服务，生产环境严禁开启
}

// LocalScraper 负责在整理入库或手动刮削后，按 ScrapingSwitchs 原子写入 Kodi/Emby 兼容 NFO 及封面图片。
type LocalScraper struct {
	deps LocalScraperDeps
}

// NewLocalScraper 创建本地元数据/图片落盘刮削器。
func NewLocalScraper(deps LocalScraperDeps) *LocalScraper {
	return &LocalScraper{deps: deps}
}

// LocalScrapeRequest 描述单个已落盘媒体文件、剧集/季目录或 BDMV 目录的刮削请求。
type LocalScrapeRequest struct {
	DestPath             string
	ShowRootDir          string   // 可选：调用方显式确定的剧集根目录（校验不越界且非受保护根目录后优先采信）
	ProtectedRoots       []string // 可选：受保护目录边界（媒体库根、下载根、STRM 根、一级类型与二级分类目录），禁止向上提升至此边界或之上
	AllowedRoots         []string // 可选：受控根目录白名单（非空时，目标与递归扫描子项真实路径须位于白名单内且非敏感路径）
	Media                *domain.MediaInfo
	Parsed               *domain.ParsedMedia
	Season               int
	HasSeason            bool
	Episodes             []int
	EpisodeGroup         string
	Switches             ScrapingSwitches
	Logger               *slog.Logger
	EpisodeParser        func(ctx context.Context, filePath string) (season int, hasSeason bool, episodes []int) // 可选：递归目录刮削时对单个视频文件的季/集解析回调
	SensitivePathChecker func(path string) bool                                                                 // 可选：自定义敏感路径检查（叠加默认系统敏感路径守卫）
}

// LocalScrapedTarget 记录本次刮削实际处理过的媒体目标（视频文件、BDMV 目录或兜底目录），供上层发布事件与刷新媒体服务器。
type LocalScrapedTarget struct {
	Path      string
	Season    int
	HasSeason bool
	Episodes  []int
}

// LocalScrapeReport 汇总本次刮削生成、跳过、处理目标及告警详情。
type LocalScrapeReport struct {
	WrittenFiles   []string
	SkippedFiles   []string
	Warnings       []string
	ScrapedTargets []LocalScrapedTarget
}

type scrapeNFOUniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type scrapeNFOActor struct {
	Name  string `xml:"name"`
	Role  string `xml:"role,omitempty"`
	Thumb string `xml:"thumb,omitempty"`
	Order int    `xml:"order,omitempty"`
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
	MPAA          string              `xml:"mpaa,omitempty"`
	Rating        float64             `xml:"rating,omitempty"`
	Premiered     string              `xml:"premiered,omitempty"`
	Runtime       int                 `xml:"runtime,omitempty"`
	Genres        []string            `xml:"genre,omitempty"`
	Countries     []string            `xml:"country,omitempty"`
	Directors     []string            `xml:"director,omitempty"`
	Actors        []scrapeNFOActor    `xml:"actor,omitempty"`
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
	MPAA          string              `xml:"mpaa,omitempty"`
	Rating        float64             `xml:"rating,omitempty"`
	Premiered     string              `xml:"premiered,omitempty"`
	Genres        []string            `xml:"genre,omitempty"`
	Countries     []string            `xml:"country,omitempty"`
	Directors     []string            `xml:"director,omitempty"`
	Actors        []scrapeNFOActor    `xml:"actor,omitempty"`
}

type scrapeNFOSeason struct {
	XMLName      xml.Name `xml:"season"`
	Title        string   `xml:"title,omitempty"`
	SeasonNumber int      `xml:"seasonnumber"`
	Plot         string   `xml:"plot,omitempty"`
	Premiered    string   `xml:"premiered,omitempty"`
	Year         string   `xml:"year,omitempty"`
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

// SeasonFolderMatchKind 描述单季目录名识别级别。
type SeasonFolderMatchKind int

const (
	SeasonFolderNone       SeasonFolderMatchKind = iota
	SeasonFolderStandard                         // Tier 1: 纯结构季目录（Season 01 / S06 / Specials / 第 6 季 等）
	SeasonFolderWithSuffix                       // Tier 2: 带发布信息的单季目录（S06.480p.WEB-DL... / Season.06.1080p... / 第6季.480p...）
)

var (
	reSeasonEpisodeGuard     = regexp.MustCompile(`(?i)^(?:S\d{1,2}|Season[\s._\-]*\d{1,4})[\s._\-]*(?:E|EP)\d`)
	reSeasonMultiRangeGuard  = regexp.MustCompile(`(?i)^(?:(?:S\d{1,2}|Season[\s._\-]*\d{1,4})\s*[-~～—至]\s*(?:S?\d{1,2}|Season[\s._\-]*\d{1,4})|第\s*\d{1,4}\s*[-~～—至]\s*\d{1,4}\s*季)(?:$|[\s._\-\[\(（【])`)
	reSeasonTrailingYear     = regexp.MustCompile(`\s*[\(\[（【](?:19|20|21)\d{2}[\)\]）】]\s*$`)
	reSeasonTier1Specials    = regexp.MustCompile(`(?i)^(?:specials|sps|sp)$`)
	reSeasonTier1Season      = regexp.MustCompile(`(?i)^season[\s._\-]*(\d{1,4})$`)
	reSeasonTier1ShortS      = regexp.MustCompile(`(?i)^s(\d{1,2})$`)
	reSeasonTier1CN          = regexp.MustCompile(`^第\s*(\d{1,4})\s*季$`)
	reSeasonTier2Season      = regexp.MustCompile(`(?i)^season[\s._\-]*(\d{1,4})[\s._\-\[\(（【]+.+$`)
	reSeasonTier2ShortS      = regexp.MustCompile(`(?i)^s(\d{1,2})[\s._\-\[\(（【]+.+$`)
	reSeasonTier2CN          = regexp.MustCompile(`^第\s*(\d{1,4})\s*季[\s._\-\[\(（【]+.+$`)
	reSeasonTier2Specials    = regexp.MustCompile(`(?i)^(?:specials|sps)[\s._\-\[\(（【]+.+$`)
	reDirExplicitTMDBTag     = regexp.MustCompile(`(?i)(?:\{|\[|\b)(?:tmdbid|tmdb)[-=:](\d+)(?:\}|\]|\b)`)
	reShowDirTrailingMetaTag = regexp.MustCompile(`(?i)(?:\s*(?:[\(\[（【](?:18|19|20|21)\d{2}[\)\]）】]|\{(?:tmdb|tmdbid|imdb|imdbid|tvdb|tvdbid|douban|doubanid|bangumi|bangumiid|anilist|anilistid|edition)[-=:][^}]+\}|\[(?:tmdb|tmdbid|imdb|imdbid|tvdb|tvdbid|douban|doubanid|bangumi|bangumiid|anilist|anilistid|edition)[-=:][^\]]+\]))+$`)
	reFallbackSEMulti        = regexp.MustCompile(`(?i)S(\d{1,2})[\s._\-]*((?:E\d{1,4})(?:(?:\s*[-~]\s*E?\d{1,4}(?:$|[^A-Za-z0-9]))|(?:[\s._\-]*E\d{1,4})+)*)`)
	reFallbackSEEpRange      = regexp.MustCompile(`(?i)E(\d{1,4})\s*[-~]\s*E?(\d{1,4})`)
	reFallbackSEEpToken      = regexp.MustCompile(`(?i)E(\d{1,4})`)
	reFallbackSERange        = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,4})(?:\s*[-~]\s*E?(\d{1,4})|E(\d{1,4}))`)
	reFallbackSE             = regexp.MustCompile(`(?i)S(\d{1,2})[\s._\-]*E(\d{1,4})`)
	reFallbackEp             = regexp.MustCompile(`(?i)(?:^|[\s._\-\[])(?:EP?|第)(\d{1,4})(?:\s*[-~]\s*(?:EP?|第)?(\d{1,4}))?(?:[\s._\-\]集]|$)`)
)

// scrapeVideoFileExts 定义本地目录递归刮削支持的视频与 STRM 文件扩展名（小写）。
var scrapeVideoFileExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".wmv": true,
	".flv": true, ".webm": true, ".ts": true, ".m2ts": true, ".iso": true,
	".rmvb": true, ".m4v": true, ".mpg": true, ".mpeg": true, ".strm": true,
}

// ignoredScrapeDirNames 列出目录递归刮削时自动忽略的系统、缩略图、回收站与元数据伴生子目录名（小写）。
var ignoredScrapeDirNames = map[string]bool{
	"@eadir":                    true,
	"#recycle":                  true,
	"$recycle.bin":              true,
	"system volume information": true,
	"extrafanart":               true,
	"extrathumbs":               true,
	"trailers":                  true,
	"theme-music":               true,
	"backdrops":                 true,
	"bdmv":                      true,
	"certificate":               true,
}

// genericContainerDirNames 列出不应凭兄弟目录或弱结构证据自动提升为剧集根的常见公共/分类目录名。
var genericContainerDirNames = map[string]bool{
	"workspace": true, "work": true, "downloads": true, "download": true, "dl": true,
	"media": true, "library": true, "libraries": true, "movies": true, "movie": true,
	"tv": true, "tvshows": true, "tv_shows": true, "shows": true, "show": true, "series": true,
	"anime": true, "animes": true, "animation": true, "cartoon": true, "cartoons": true,
	"temp": true, "tmp": true, "video": true, "videos": true, "incoming": true,
	"complete": true, "completed": true, "finished": true, "torrents": true, "torrent": true,
	"pt": true, "bt": true, "raw": true, "inbox": true, "share": true, "shared": true,
	"data": true, "public": true, "storage": true, "strm": true, "unsorted": true,
	"下载": true, "待整理": true, "临时": true, "缓存": true, "媒体库": true, "影音": true,
	"电影": true, "电视剧": true, "剧集": true, "动漫": true, "动画": true, "番剧": true, "动漫番剧": true,
	"日番": true, "国漫": true, "欧美剧": true, "日韩剧": true, "国产剧": true, "美剧": true, "日剧": true, "韩剧": true,
	"纪录片": true, "综艺": true, "儿童": true, "其他": true, "未分类": true,
}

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
	isSensitive := func(p string) bool {
		if domain.IsBlockedSensitivePath(p, domain.PathGuardOptions{}) {
			return true
		}
		if req.SensitivePathChecker != nil && req.SensitivePathChecker(p) {
			return true
		}
		return false
	}
	if isSensitive(cleanDest) {
		return report, errors.New("禁止刮削受保护敏感路径")
	}
	st, err := os.Stat(cleanDest)
	if err != nil {
		return report, fmt.Errorf("本地刮削目标不存在: %w", err)
	}
	if len(req.AllowedRoots) > 0 {
		realDest, evalErr := filepath.EvalSymlinks(cleanDest)
		if evalErr != nil {
			return report, fmt.Errorf("解析本地刮削目标真实路径失败: %w", evalErr)
		}
		realDest = filepath.Clean(realDest)
		if isSensitive(realDest) || !isScrapePathWithinAnyRoot(realDest, req.AllowedRoots) {
			return report, errors.New("禁止刮削受控根目录外或符号链接逃逸路径")
		}
		cleanDest = realDest
	}
	isDir := st.IsDir()

	if req.Media == nil {
		return report, errors.New("缺少媒体元数据，无法执行本地刮削")
	}
	mediaCopy := cloneMediaInfo(*req.Media)
	media := &mediaCopy
	sw := normalizeScrapingSwitches(req.Switches)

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

	// 整理识别默认走 Lightweight: true 会剥离 credits/certification/images；
	// 当本次刮削需要 NFO 或 Logo/Thumb 且缺少完整详情数据时，主动补拉完整 TMDB 详情（命中 detailCache 零 API 风暴）。
	if needsFullDetailForScrape(media, sw) {
		if enriched := s.enrichMediaDetail(ctx, media); enriched != nil {
			mergeMediaInfoForScrape(media, enriched)
		}
	}

	if media.Type == domain.MediaTypeTV {
		s.scrapeTVTarget(ctx, cleanDest, isDir, media, req, sw, isSensitive, report, logger, recordWarn)
	} else {
		s.scrapeMovieTarget(ctx, cleanDest, isDir, media, sw, report, logger, recordWarn)
		report.ScrapedTargets = append(report.ScrapedTargets, LocalScrapedTarget{Path: cleanDest})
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
	isSensitive func(string) bool,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	// 电视剧目录目标（非 BDMV 原盘）：递归枚举受控目录内的单集与多集视频文件，
	// 单次请求内剧集根资产仅写/下载 1 次，各涉及季的季级资产各自仅写/下载 1 次，再逐文件写单集/多集 NFO 与缩略图。
	if isDir && !isLocalBlurayDirForScrape(cleanDest) {
		s.scrapeTVDirectoryTarget(ctx, cleanDest, media, req, sw, isSensitive, report, logger, recordWarn)
		return
	}

	destDir := cleanDest
	if !isDir {
		destDir = filepath.Dir(cleanDest)
	}
	tvShowDir := resolveTVShowRootDirForRequest(destDir, req, media)
	seasonDir := resolveTVSeasonDirDeep(destDir, tvShowDir)
	season, episodes := resolveSeasonEpisodesForScrape(cleanDest, req)
	primaryEpisode := -1
	if len(episodes) > 0 {
		primaryEpisode = episodes[0]
	}

	// 1. 剧集根目录资产（tvshow.nfo / poster.jpg / fanart.jpg / clearlogo.png）：严格独立判定，绝不因 tvshow.nfo 已存在而跳过单集刮削
	s.writeTVShowRootAssets(ctx, tvShowDir, media, sw, report, logger, recordWarn)

	// 2. 计算季级与单集级目标路径，仅在确有缺失/需覆写资产时拉取 TMDB 分季详情
	seasonPosterPath := ""
	if season >= 0 {
		seasonPosterPath = filepath.Join(tvShowDir, formatSeasonPosterFilename(season))
	}
	needSeasonPoster := seasonPosterPath != "" && shouldWriteScrapeAsset(seasonPosterPath, sw.SeasonPoster)

	seasonNFOPath := ""
	needSeasonNFO := false
	if seasonDir != "" && season >= 0 {
		seasonNFOPath = filepath.Join(seasonDir, "season.nfo")
		needSeasonNFO = shouldWriteScrapeAsset(seasonNFOPath, sw.TVNFO)
	}

	needEpNFO := false
	needEpThumb := false
	if !isDir && len(episodes) > 0 {
		stemPath := stripFileExt(cleanDest)
		needEpNFO = shouldWriteScrapeAsset(stemPath+".nfo", sw.EpisodeNFO)
		needEpThumb = shouldWriteScrapeAsset(stemPath+"-thumb.jpg", sw.EpisodeThumb)
	} else if !isDir && len(episodes) == 0 && (ParseScrapingPolicy(sw.EpisodeNFO) != ScrapingPolicySkip || ParseScrapingPolicy(sw.EpisodeThumb) != ScrapingPolicySkip) {
		recordWarn("单集刮削跳过：未能从整理上下文或文件名解析出有效集号", "dest", cleanDest, "tmdb_id", media.TMDBID, "season", season)
	}

	var (
		seasonCal *SeasonAirCalendar
		epInfoMap map[int]*EpisodeAirInfo
		fetchErr  error
	)
	if (needSeasonPoster || needSeasonNFO || needEpNFO || needEpThumb) && media.TMDBID > 0 {
		seasonCal, epInfoMap, fetchErr = s.fetchSeasonAndEpisodesInfo(ctx, media.TMDBID, season, episodes, req.EpisodeGroup)
		if fetchErr != nil {
			epLabel := fmt.Sprintf("S%02d", season)
			if primaryEpisode >= 0 {
				epLabel = fmt.Sprintf("S%02dE%02d", season, primaryEpisode)
			}
			recordWarn(fmt.Sprintf("拉取 TMDB 分集元数据失败（TMDB=%d %s）: %v", media.TMDBID, epLabel, fetchErr),
				"tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode, "dest", cleanDest, "error", fetchErr.Error())
		}
	}

	// 3. 季海报 & 季 NFO
	s.writeTVSeasonPosterAsset(ctx, tvShowDir, season, seasonCal, media, sw, report, logger, recordWarn)
	if seasonDir != "" && season >= 0 {
		s.writeTVSeasonNFOAsset(seasonDir, season, seasonCal, fetchErr, media, sw, report, recordWarn)
	}

	// 4. 单集 / 多集 NFO 与缩略图封面
	if !isDir && len(episodes) > 0 {
		s.writeTVEpisodeAssets(ctx, cleanDest, season, episodes, seasonCal, epInfoMap, fetchErr, media, sw, report, logger, recordWarn)
	}
	report.ScrapedTargets = append(report.ScrapedTargets, LocalScrapedTarget{
		Path:      cleanDest,
		Season:    season,
		HasSeason: season >= 0,
		Episodes:  append([]int(nil), episodes...),
	})
}

type tvDirScrapedItem struct {
	path      string
	isBluray  bool
	season    int
	episodes  []int
	seasonDir string
}

func (s *LocalScraper) scrapeTVDirectoryTarget(
	ctx context.Context,
	cleanDest string,
	media *domain.MediaInfo,
	req LocalScrapeRequest,
	sw ScrapingSwitches,
	isSensitive func(string) bool,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	videoFiles, blurayDirs, scanWarns := collectTVDirectoryVideoTargets(cleanDest, req.AllowedRoots, isSensitive)
	for _, w := range scanWarns {
		recordWarn(w, "dest", cleanDest, "tmdb_id", media.TMDBID)
	}

	// 推导剧集根目录：
	// 若目标目录本身不是季目录且透入下级子目录发现视频/原盘，且调用方未显式覆盖 ShowRootDir，则锁定当前目录为剧集根目录。
	dirReq := req
	if strings.TrimSpace(dirReq.ShowRootDir) == "" {
		if _, selfSeasonKind := ParseSeasonFolderName(filepath.Base(cleanDest)); selfSeasonKind == SeasonFolderNone {
			for _, p := range videoFiles {
				if filepath.Dir(p) != cleanDest {
					dirReq.ShowRootDir = cleanDest
					break
				}
			}
			if dirReq.ShowRootDir == "" {
				for _, p := range blurayDirs {
					if p != cleanDest {
						dirReq.ShowRootDir = cleanDest
						break
					}
				}
			}
		}
	}
	tvShowDir := resolveTVShowRootDirForRequest(cleanDest, dirReq, media)

	// 1. 剧集根目录资产（单次目录刮削请求严格仅执行 1 次，即使在 force_all 下也绝不随集数放大）
	s.writeTVShowRootAssets(ctx, tvShowDir, media, sw, report, logger, recordWarn)

	// 2. 空目录向后兼容：未发现任何视频或原盘子目录时，按当前目录自身季号写季海报与 season.nfo（仅 1 次）
	if len(videoFiles) == 0 && len(blurayDirs) == 0 {
		seasonDir := resolveTVSeasonDirDeep(cleanDest, tvShowDir)
		season, _ := resolveSeasonEpisodesForScrape(cleanDest, req)
		seasonPosterPath := ""
		if season >= 0 {
			seasonPosterPath = filepath.Join(tvShowDir, formatSeasonPosterFilename(season))
		}
		needSeasonPoster := seasonPosterPath != "" && shouldWriteScrapeAsset(seasonPosterPath, sw.SeasonPoster)
		needSeasonNFO := seasonDir != "" && season >= 0 && shouldWriteScrapeAsset(filepath.Join(seasonDir, "season.nfo"), sw.TVNFO)
		var (
			seasonCal *SeasonAirCalendar
			fetchErr  error
		)
		if (needSeasonPoster || needSeasonNFO) && media.TMDBID > 0 {
			seasonCal, _, fetchErr = s.fetchSeasonAndEpisodesInfo(ctx, media.TMDBID, season, nil, req.EpisodeGroup)
			if fetchErr != nil {
				recordWarn(fmt.Sprintf("拉取 TMDB 分季元数据失败（TMDB=%d S%02d）: %v", media.TMDBID, season, fetchErr),
					"tmdb_id", media.TMDBID, "season", season, "dest", cleanDest, "error", fetchErr.Error())
			}
		}
		s.writeTVSeasonPosterAsset(ctx, tvShowDir, season, seasonCal, media, sw, report, logger, recordWarn)
		if seasonDir != "" && season >= 0 {
			s.writeTVSeasonNFOAsset(seasonDir, season, seasonCal, fetchErr, media, sw, report, recordWarn)
		}
		report.ScrapedTargets = append(report.ScrapedTargets, LocalScrapedTarget{
			Path:      cleanDest,
			Season:    season,
			HasSeason: season >= 0,
		})
		return
	}

	// 3. 对递归发现的每个视频文件与原盘目录独立解析季号与集号列表，并按季归组
	type seasonBucket struct {
		season     int
		items      []tvDirScrapedItem
		seasonDirs []string
		dirSeen    map[string]struct{}
		epSet      map[int]struct{}
	}
	buckets := make(map[int]*seasonBucket)
	var seasonOrder []int
	getBucket := func(season int) *seasonBucket {
		b, ok := buckets[season]
		if !ok {
			b = &seasonBucket{
				season:  season,
				dirSeen: make(map[string]struct{}),
				epSet:   make(map[int]struct{}),
			}
			buckets[season] = b
			seasonOrder = append(seasonOrder, season)
		}
		return b
	}

	resolveItem := func(itemPath string, isBluray bool) tvDirScrapedItem {
		season := -1
		var episodes []int

		if req.HasSeason {
			season = req.Season
		}

		// 若外部注入了 EpisodeParser（如 API 层 Recognizer），优先用于单文件解析
		if !isBluray && req.EpisodeParser != nil {
			pSeason, pHasSeason, pEps := req.EpisodeParser(ctx, itemPath)
			if !req.HasSeason && pHasSeason && pSeason >= 0 {
				season = pSeason
			}
			if len(pEps) > 0 {
				episodes = dedupeSortedNonNegInts(pEps)
			}
		}

		// 结合文件名正则补齐季号与完整多集列表（避免识别器对多集文件 S01E01-E02 / S01E01E02 仅吐出首集）
		if !isBluray {
			fSeason, fHasSeason, fEps := parseSeasonEpisodesFromFilename(filepath.Base(itemPath))
			if !req.HasSeason && season < 0 && fHasSeason && fSeason >= 0 {
				season = fSeason
			}
			if len(fEps) > 0 && (len(episodes) == 0 || (len(fEps) > len(episodes) && containsAllInts(fEps, episodes))) {
				episodes = fEps
			}
		}

		// 仍未确定季号时从所在季目录向上追溯，最后兜底第 1 季
		if season < 0 {
			if dirSeason, ok := extractSeasonFromAncestorDirsBounded(itemPath, tvShowDir); ok {
				season = dirSeason
			} else if dirSeason, ok := extractSeasonFromAncestorDirs(itemPath); ok {
				season = dirSeason
			} else {
				season = 1
			}
		}

		seasonDirBase := itemPath
		if !isBluray {
			seasonDirBase = filepath.Dir(itemPath)
		}
		itemSeasonDir := resolveTVSeasonDirDeep(seasonDirBase, tvShowDir)
		return tvDirScrapedItem{
			path:      itemPath,
			isBluray:  isBluray,
			season:    season,
			episodes:  episodes,
			seasonDir: itemSeasonDir,
		}
	}

	for _, vf := range videoFiles {
		item := resolveItem(vf, false)
		b := getBucket(item.season)
		b.items = append(b.items, item)
		if item.seasonDir != "" {
			if _, dup := b.dirSeen[item.seasonDir]; !dup {
				b.dirSeen[item.seasonDir] = struct{}{}
				b.seasonDirs = append(b.seasonDirs, item.seasonDir)
			}
		}
		for _, ep := range item.episodes {
			b.epSet[ep] = struct{}{}
		}
	}
	for _, bd := range blurayDirs {
		item := resolveItem(bd, true)
		b := getBucket(item.season)
		b.items = append(b.items, item)
		if item.seasonDir != "" {
			if _, dup := b.dirSeen[item.seasonDir]; !dup {
				b.dirSeen[item.seasonDir] = struct{}{}
				b.seasonDirs = append(b.seasonDirs, item.seasonDir)
			}
		}
	}

	sort.Ints(seasonOrder)

	// 若携带 episode_group，整个目录请求最多拉取 1 次剧集组日历并按季复用
	var (
		epGroupFetched bool
		epGroupCals    []EpisodeAirInfo
		epGroupErr     error
	)
	trimmedGroup := strings.TrimSpace(req.EpisodeGroup)
	getEpisodeGroupOnce := func() ([]EpisodeAirInfo, error) {
		if epGroupFetched || trimmedGroup == "" || s.deps.TMDB == nil {
			return epGroupCals, epGroupErr
		}
		epGroupFetched = true
		qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		epGroupCals, epGroupErr = s.deps.TMDB.GetEpisodeGroupCalendar(qCtx, trimmedGroup)
		return epGroupCals, epGroupErr
	}

	// 4. 逐季处理：每季资产（季海报、季 NFO）与 TMDB 分季请求各自严格仅处理 1 次
	for _, season := range seasonOrder {
		b := buckets[season]
		allEps := make([]int, 0, len(b.epSet))
		for ep := range b.epSet {
			allEps = append(allEps, ep)
		}
		sort.Ints(allEps)

		seasonPosterPath := ""
		if season >= 0 {
			seasonPosterPath = filepath.Join(tvShowDir, formatSeasonPosterFilename(season))
		}
		needSeasonPoster := seasonPosterPath != "" && shouldWriteScrapeAsset(seasonPosterPath, sw.SeasonPoster)

		needAnySeasonNFO := false
		for _, sd := range b.seasonDirs {
			if shouldWriteScrapeAsset(filepath.Join(sd, "season.nfo"), sw.TVNFO) {
				needAnySeasonNFO = true
				break
			}
		}

		needAnyEpAsset := false
		for _, item := range b.items {
			if item.isBluray || len(item.episodes) == 0 {
				continue
			}
			stem := stripFileExt(item.path)
			if shouldWriteScrapeAsset(stem+".nfo", sw.EpisodeNFO) || shouldWriteScrapeAsset(stem+"-thumb.jpg", sw.EpisodeThumb) {
				needAnyEpAsset = true
				break
			}
		}

		var (
			seasonCal *SeasonAirCalendar
			epInfoMap map[int]*EpisodeAirInfo
			fetchErr  error
		)
		if (needSeasonPoster || needAnySeasonNFO || needAnyEpAsset) && media.TMDBID > 0 {
			var preGroup []EpisodeAirInfo
			var preGroupErr error
			if trimmedGroup != "" {
				preGroup, preGroupErr = getEpisodeGroupOnce()
			}
			seasonCal, epInfoMap, fetchErr = s.fetchSeasonAndEpisodesInfoWithGroup(ctx, media.TMDBID, season, allEps, trimmedGroup, preGroup, preGroupErr)
			if fetchErr != nil {
				recordWarn(fmt.Sprintf("拉取 TMDB 分季元数据失败（TMDB=%d S%02d）: %v", media.TMDBID, season, fetchErr),
					"tmdb_id", media.TMDBID, "season", season, "dest", cleanDest, "error", fetchErr.Error())
			}
		}

		// 4a. 季海报（该季严格仅执行 1 次）
		s.writeTVSeasonPosterAsset(ctx, tvShowDir, season, seasonCal, media, sw, report, logger, recordWarn)

		// 4b. 季 NFO（该季每个季目录严格仅执行 1 次）
		sort.Strings(b.seasonDirs)
		for _, sd := range b.seasonDirs {
			s.writeTVSeasonNFOAsset(sd, season, seasonCal, fetchErr, media, sw, report, recordWarn)
		}

		// 4c. 逐视频文件写入单集/多集 NFO 与缩略图
		for _, item := range b.items {
			if !item.isBluray {
				if len(item.episodes) == 0 {
					if ParseScrapingPolicy(sw.EpisodeNFO) != ScrapingPolicySkip || ParseScrapingPolicy(sw.EpisodeThumb) != ScrapingPolicySkip {
						recordWarn("单集刮削跳过：未能从整理上下文或文件名解析出有效集号",
							"dest", item.path, "tmdb_id", media.TMDBID, "season", item.season)
					}
				} else {
					s.writeTVEpisodeAssets(ctx, item.path, item.season, item.episodes, seasonCal, epInfoMap, fetchErr, media, sw, report, logger, recordWarn)
				}
			}
			report.ScrapedTargets = append(report.ScrapedTargets, LocalScrapedTarget{
				Path:      item.path,
				Season:    item.season,
				HasSeason: item.season >= 0,
				Episodes:  append([]int(nil), item.episodes...),
			})
		}
	}
}

func (s *LocalScraper) writeTVShowRootAssets(
	ctx context.Context,
	tvShowDir string,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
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
			MPAA:          mediaExtraString(media, "certification"),
			Rating:        media.VoteAverage,
			Premiered:     media.ReleaseDate,
			Genres:        media.Genres,
			Countries:     cleanStringSlice(media.OriginCountry),
			Directors:     extractScrapeNFODirectors(media),
			Actors:        extractScrapeNFOActors(media),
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

	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "poster.jpg"), media.PosterPath, sw.TVPoster, "剧集海报", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "fanart.jpg"), media.BackdropPath, sw.TVBackdrop, "剧集背景图", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "clearlogo.png"), mediaExtraString(media, "logo_path"), sw.TVLogo, "剧集 Logo", report, logger, recordWarn)
}

func (s *LocalScraper) writeTVSeasonPosterAsset(
	ctx context.Context,
	tvShowDir string,
	season int,
	seasonCal *SeasonAirCalendar,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	if season < 0 {
		return
	}
	seasonPosterPath := filepath.Join(tvShowDir, formatSeasonPosterFilename(season))
	if !shouldWriteScrapeAsset(seasonPosterPath, sw.SeasonPoster) {
		report.SkippedFiles = append(report.SkippedFiles, seasonPosterPath)
		return
	}
	if seasonCal != nil && strings.TrimSpace(seasonCal.PosterPath) != "" {
		s.maybeDownloadAsset(ctx, seasonPosterPath, seasonCal.PosterPath, sw.SeasonPoster, "季海报", report, logger, recordWarn)
		return
	}
	report.SkippedFiles = append(report.SkippedFiles, seasonPosterPath)
	if logger != nil {
		logger.DebugContext(ctx, fmt.Sprintf("跳过季海报：TMDB 未返回第 %d 季海报地址", season),
			"path", seasonPosterPath, "tmdb_id", media.TMDBID, "season", season)
	}
}

func (s *LocalScraper) writeTVSeasonNFOAsset(
	seasonDir string,
	season int,
	seasonCal *SeasonAirCalendar,
	fetchErr error,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	recordWarn func(string, ...any),
) {
	if seasonDir == "" || season < 0 {
		return
	}
	seasonNFOPath := filepath.Join(seasonDir, "season.nfo")
	if !shouldWriteScrapeAsset(seasonNFOPath, sw.TVNFO) {
		report.SkippedFiles = append(report.SkippedFiles, seasonNFOPath)
		return
	}
	// 当 TMDB 分季元数据拉取因网络/超时失败且无可用季数据时，跳过落盘避免在 missingOnly 策略下永久锁死无法补刮。
	if seasonCal == nil && fetchErr != nil {
		report.SkippedFiles = append(report.SkippedFiles, seasonNFOPath)
		recordWarn(fmt.Sprintf("跳过写入 season.nfo：TMDB 第 %d 季元数据拉取失败，避免写入占位 NFO 锁死补刮", season),
			"path", seasonNFOPath, "tmdb_id", media.TMDBID, "season", season, "error", fetchErr.Error())
		return
	}
	seasonTitle := fmt.Sprintf("第 %d 季", season)
	if season == 0 {
		seasonTitle = "Specials"
	}
	seasonPlot := ""
	seasonPremiered := ""
	if seasonCal != nil {
		if t := strings.TrimSpace(seasonCal.Name); t != "" {
			seasonTitle = t
		}
		seasonPlot = strings.TrimSpace(seasonCal.Overview)
		seasonPremiered = strings.TrimSpace(seasonCal.AirDate)
	}
	seasonXML, err := marshalScrapeNFOXML(scrapeNFOSeason{
		Title:        seasonTitle,
		SeasonNumber: season,
		Plot:         seasonPlot,
		Premiered:    seasonPremiered,
		Year:         extractYearStr(seasonPremiered),
	})
	if err != nil {
		recordWarn("生成 season.nfo 失败: "+err.Error(), "path", seasonNFOPath, "tmdb_id", media.TMDBID, "season", season)
	} else if err := atomicWriteScrapeFile(seasonNFOPath, seasonXML, 0o644); err != nil {
		recordWarn("写入 season.nfo 失败: "+err.Error(), "path", seasonNFOPath, "tmdb_id", media.TMDBID, "season", season)
	} else {
		report.WrittenFiles = append(report.WrittenFiles, seasonNFOPath)
	}
}

func (s *LocalScraper) writeTVEpisodeAssets(
	ctx context.Context,
	videoPath string,
	season int,
	episodes []int,
	seasonCal *SeasonAirCalendar,
	epInfoMap map[int]*EpisodeAirInfo,
	fetchErr error,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	if len(episodes) == 0 {
		return
	}
	primaryEpisode := episodes[0]
	stemPath := stripFileExt(videoPath)
	epNFOPath := stemPath + ".nfo"
	epThumbPath := stemPath + "-thumb.jpg"

	// 单集 / 多集 NFO（<video_stem>.nfo）
	// 严禁把剧集级 TMDBID/IMDBID/UniqueIDs 填入单集节点，仅在具备单集自身 TMDB ID 时写入；
	// <year> 优先取单集播出年份（air_date[:4]），避免跨年多季剧错写剧集首播年；
	// 当 TMDB 分集拉取失败导致目标集号元数据缺失时跳过落盘，避免写入占位残缺 NFO 永久锁死 missingOnly 补刮。
	if shouldWriteScrapeAsset(epNFOPath, sw.EpisodeNFO) {
		missingFetchedEp := false
		if fetchErr != nil {
			for _, epNum := range episodes {
				if epInfoMap[epNum] == nil {
					missingFetchedEp = true
					break
				}
			}
		}
		if missingFetchedEp {
			report.SkippedFiles = append(report.SkippedFiles, epNFOPath)
			recordWarn(fmt.Sprintf("跳过写入单集 NFO：TMDB S%02dE%02d 元数据拉取失败，避免写入占位残缺 NFO 锁死补刮", season, primaryEpisode),
				"path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode, "error", fetchErr.Error())
		} else {
			epNodes := make([]scrapeNFOEpisode, 0, len(episodes))
			seasonYear := ""
			if seasonCal != nil {
				seasonYear = extractYearStr(seasonCal.AirDate)
			}
			fallbackShowYear := strings.TrimSpace(media.Year)
			if fallbackShowYear == "" {
				fallbackShowYear = extractYearStr(media.ReleaseDate)
			}
			for _, epNum := range episodes {
				epTitle := fmt.Sprintf("第 %d 集", epNum)
				epPlot := media.Overview
				epAired := ""
				epYear := ""
				epRating := media.VoteAverage
				epRuntime := 0
				epTMDBID := 0
				var epUniqueIDs []scrapeNFOUniqueID
				if epInfo := epInfoMap[epNum]; epInfo != nil {
					if strings.TrimSpace(epInfo.Name) != "" {
						epTitle = strings.TrimSpace(epInfo.Name)
					}
					if strings.TrimSpace(epInfo.Overview) != "" {
						epPlot = strings.TrimSpace(epInfo.Overview)
					}
					if strings.TrimSpace(epInfo.AirDate) != "" {
						epAired = strings.TrimSpace(epInfo.AirDate)
						epYear = extractYearStr(epAired)
					}
					if epInfo.VoteAverage > 0 {
						epRating = epInfo.VoteAverage
					}
					if epInfo.Runtime > 0 {
						epRuntime = epInfo.Runtime
					}
					if epInfo.TMDBID > 0 {
						epTMDBID = epInfo.TMDBID
						epUniqueIDs = []scrapeNFOUniqueID{{Type: "tmdb", Default: true, Value: strconv.Itoa(epInfo.TMDBID)}}
					}
				}
				if epYear == "" {
					if seasonYear != "" {
						epYear = seasonYear
					} else {
						epYear = fallbackShowYear
					}
				}
				epNodes = append(epNodes, scrapeNFOEpisode{
					Title:     epTitle,
					ShowTitle: media.Title,
					Season:    season,
					Episode:   epNum,
					Year:      epYear,
					TMDBID:    epTMDBID,
					UniqueIDs: epUniqueIDs,
					Plot:      epPlot,
					Rating:    epRating,
					Aired:     epAired,
					Runtime:   epRuntime,
				})
			}
			epXML, err := marshalScrapeMultiEpisodeNFOXML(epNodes)
			if err != nil {
				recordWarn("生成单集 NFO 失败: "+err.Error(), "path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode)
			} else if err := atomicWriteScrapeFile(epNFOPath, epXML, 0o644); err != nil {
				recordWarn("写入单集 NFO 失败: "+err.Error(), "path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode)
			} else {
				report.WrittenFiles = append(report.WrittenFiles, epNFOPath)
			}
		}
	} else {
		report.SkippedFiles = append(report.SkippedFiles, epNFOPath)
	}

	// 单集缩略图封面（<video_stem>-thumb.jpg）
	if shouldWriteScrapeAsset(epThumbPath, sw.EpisodeThumb) {
		stillURL := ""
		for _, epNum := range episodes {
			if epInfo := epInfoMap[epNum]; epInfo != nil && strings.TrimSpace(epInfo.StillPath) != "" {
				stillURL = strings.TrimSpace(epInfo.StillPath)
				break
			}
		}
		if stillURL == "" {
			recordWarn(fmt.Sprintf("单集暂无 TMDB 剧照（still_path 为空），未生成单集封面（TMDB=%d S%02dE%02d）", media.TMDBID, season, primaryEpisode),
				"path", epThumbPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode)
		} else {
			s.maybeDownloadAsset(ctx, epThumbPath, stillURL, sw.EpisodeThumb, "单集封面", report, logger, recordWarn)
		}
	} else {
		report.SkippedFiles = append(report.SkippedFiles, epThumbPath)
	}
}

func (s *LocalScraper) scrapeMovieTarget(
	ctx context.Context,
	cleanDest string,
	isDir bool,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	logger *slog.Logger,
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
			MPAA:          mediaExtraString(media, "certification"),
			Rating:        media.VoteAverage,
			Premiered:     media.ReleaseDate,
			Runtime:       media.Runtime,
			Genres:        media.Genres,
			Countries:     cleanStringSlice(media.OriginCountry),
			Directors:     extractScrapeNFODirectors(media),
			Actors:        extractScrapeNFOActors(media),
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

	thumbURL := firstNonEmpty(mediaExtraString(media, "thumb_path"), media.BackdropPath)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "poster.jpg"), media.PosterPath, sw.MoviePoster, "电影海报", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "fanart.jpg"), media.BackdropPath, sw.MovieBackdrop, "电影背景图", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "clearlogo.png"), mediaExtraString(media, "logo_path"), sw.MovieLogo, "电影 Logo", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "landscape.jpg"), thumbURL, sw.MovieThumb, "电影横版图", report, logger, recordWarn)
}

func (s *LocalScraper) maybeDownloadAsset(
	ctx context.Context,
	dstPath, imgURL string,
	policy ScrapingPolicy,
	label string,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	if !shouldWriteScrapeAsset(dstPath, policy) {
		report.SkippedFiles = append(report.SkippedFiles, dstPath)
		return
	}
	u := strings.TrimSpace(imgURL)
	if u == "" {
		report.SkippedFiles = append(report.SkippedFiles, dstPath)
		if logger != nil {
			logger.DebugContext(ctx, fmt.Sprintf("跳过%s：元数据未提供图片地址", label), "path", dstPath, "asset", label)
		}
		return
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		recordWarn(fmt.Sprintf("跳过%s：图片地址协议无效（%s）", label, u), "path", dstPath, "url", u)
		return
	}
	if err := s.downloadImageAtomic(ctx, u, dstPath); err != nil {
		recordWarn(fmt.Sprintf("下载%s失败: %v", label, err), "path", dstPath, "url", u, "error", err.Error())
		return
	}
	report.WrittenFiles = append(report.WrittenFiles, dstPath)
}

func needsFullDetailForScrape(media *domain.MediaInfo, sw ScrapingSwitches) bool {
	if media == nil || media.TMDBID <= 0 {
		return false
	}
	if strings.TrimSpace(media.Overview) == "" || strings.TrimSpace(media.PosterPath) == "" || strings.TrimSpace(media.BackdropPath) == "" {
		return true
	}
	if mediaExtraBool(media, "detail_enriched") {
		return false
	}
	if media.Type == domain.MediaTypeTV {
		wantNFO := ParseScrapingPolicy(sw.TVNFO) != ScrapingPolicySkip
		wantLogo := ParseScrapingPolicy(sw.TVLogo) != ScrapingPolicySkip
		if wantNFO && !hasRichNFOExtra(media) {
			return true
		}
		if wantLogo && mediaExtraString(media, "logo_path") == "" {
			return true
		}
		return false
	}
	wantNFO := ParseScrapingPolicy(sw.MovieNFO) != ScrapingPolicySkip
	wantLogo := ParseScrapingPolicy(sw.MovieLogo) != ScrapingPolicySkip
	wantThumb := ParseScrapingPolicy(sw.MovieThumb) != ScrapingPolicySkip
	if wantNFO && !hasRichNFOExtra(media) {
		return true
	}
	if wantLogo && mediaExtraString(media, "logo_path") == "" {
		return true
	}
	if wantThumb && mediaExtraString(media, "thumb_path") == "" {
		return true
	}
	return false
}

func hasRichNFOExtra(media *domain.MediaInfo) bool {
	if media == nil || len(media.Extra) == 0 {
		return false
	}
	if mediaExtraString(media, "certification") != "" {
		return true
	}
	if len(extractScrapeNFODirectors(media)) > 0 {
		return true
	}
	if len(extractScrapeNFOActors(media)) > 0 {
		return true
	}
	return false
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
	if len(dst.OriginCountry) == 0 && len(src.OriginCountry) > 0 {
		dst.OriginCountry = append([]string(nil), src.OriginCountry...)
	}
	if len(src.Extra) > 0 {
		if dst.Extra == nil {
			dst.Extra = make(map[string]any, len(src.Extra))
		}
		for k, v := range src.Extra {
			existing, exists := dst.Extra[k]
			if !exists || isEmptyExtraValue(existing) {
				dst.Extra[k] = cloneExtraValue(v)
			}
		}
	}
}

func (s *LocalScraper) fetchSeasonAndEpisodesInfo(
	ctx context.Context,
	tmdbID, season int,
	episodes []int,
	episodeGroup string,
) (*SeasonAirCalendar, map[int]*EpisodeAirInfo, error) {
	return s.fetchSeasonAndEpisodesInfoWithGroup(ctx, tmdbID, season, episodes, episodeGroup, nil, nil)
}

func (s *LocalScraper) fetchSeasonAndEpisodesInfoWithGroup(
	ctx context.Context,
	tmdbID, season int,
	episodes []int,
	episodeGroup string,
	preFetchedGroup []EpisodeAirInfo,
	preFetchedGroupErr error,
) (*SeasonAirCalendar, map[int]*EpisodeAirInfo, error) {
	qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var (
		seasonCal *SeasonAirCalendar
		epMap     = make(map[int]*EpisodeAirInfo, len(episodes))
		lastErr   error
	)
	wantEp := make(map[int]bool, len(episodes))
	for _, ep := range episodes {
		if ep >= 0 {
			wantEp[ep] = true
		}
	}
	allWantedMatched := func() bool {
		for ep := range wantEp {
			if epMap[ep] == nil {
				return false
			}
		}
		return true
	}

	if s.deps.TMDB != nil {
		if strings.TrimSpace(episodeGroup) != "" {
			groupEps := preFetchedGroup
			gErr := preFetchedGroupErr
			if groupEps == nil && gErr == nil {
				groupEps, gErr = s.deps.TMDB.GetEpisodeGroupCalendar(qCtx, episodeGroup)
			}
			if gErr == nil {
				for i := range groupEps {
					if groupEps[i].Season == season && wantEp[groupEps[i].Episode] {
						cp := groupEps[i]
						epMap[cp.Episode] = &cp
					}
				}
			} else {
				lastErr = gErr
			}
		}
		if sc, err := s.deps.TMDB.GetSeasonCalendar(qCtx, tmdbID, season); err == nil && sc != nil {
			seasonCal = sc
			for i := range sc.Episodes {
				epNum := sc.Episodes[i].Episode
				if wantEp[epNum] && epMap[epNum] == nil {
					cp := sc.Episodes[i]
					epMap[epNum] = &cp
				}
			}
		} else if err != nil {
			lastErr = err
		}
	}

	if (seasonCal == nil || (len(wantEp) > 0 && !allWantedMatched())) && s.deps.Aggregator != nil {
		firstEp := 0
		if len(episodes) > 0 {
			firstEp = episodes[0]
		}
		res, err := s.deps.Aggregator.Scrape(qCtx, ScrapeQuery{
			TMDBID:          tmdbID,
			MediaType:       domain.MediaTypeTV,
			Season:          season,
			Episode:         firstEp,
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
			for i := range res.Calendar {
				if res.Calendar[i].Season == season && wantEp[res.Calendar[i].Episode] && epMap[res.Calendar[i].Episode] == nil {
					cp := res.Calendar[i]
					epMap[cp.Episode] = &cp
				}
			}
			if seasonCal != nil {
				for i := range seasonCal.Episodes {
					epNum := seasonCal.Episodes[i].Episode
					if wantEp[epNum] && epMap[epNum] == nil {
						cp := seasonCal.Episodes[i]
						epMap[epNum] = &cp
					}
				}
			}
		}
	}

	if lastErr != nil && (seasonCal == nil || (len(wantEp) > 0 && !allWantedMatched())) {
		return seasonCal, epMap, lastErr
	}
	return seasonCal, epMap, nil
}

func isAlwaysBlockedScrapeIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast()
}

func isAlwaysBlockedScrapeHost(lowHost string) bool {
	switch lowHost {
	case "", "metadata.google.internal", "metadata.goog", "metadata", "instance-data":
		return true
	}
	if addr, err := netip.ParseAddr(lowHost); err == nil {
		return isAlwaysBlockedScrapeIP(net.IP(addr.Unmap().AsSlice()))
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		return isAlwaysBlockedScrapeIP(ip)
	}
	return domain.IsNonCanonicalNumericIPv4Host(lowHost)
}

func scrapeTransportHasActiveProxy(tr *http.Transport, targetURL *url.URL) bool {
	if tr == nil || tr.Proxy == nil {
		return false
	}
	probeU := targetURL
	if probeU == nil {
		probeU, _ = url.Parse("https://proxy-probe.example.invalid/")
	}
	probeReq := &http.Request{Method: http.MethodGet, URL: probeU}
	proxyURL, err := tr.Proxy(probeReq)
	// 若配置了有效代理 URL，或代理函数返回 fail-closed 错误（如非法 PROXY_HOST），均保留原代理 Transport，绝不静默降级直连
	return proxyURL != nil || err != nil
}

func scrapeClientUsesProxyOrCustomRT(base *http.Client, targetURL *url.URL) (usesProxy bool, customRT bool) {
	if base == nil || base.Transport == nil {
		return false, false
	}
	tr, ok := base.Transport.(*http.Transport)
	if !ok {
		return false, true
	}
	return scrapeTransportHasActiveProxy(tr, targetURL), false
}

func normalizedScrapeURLOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	port := strings.TrimSpace(u.Port())
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else if scheme == "http" {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func validateScrapeImageURL(ctx context.Context, rawURL string, baseClient *http.Client, allowPrivate bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: 图片地址为空", ErrScrapeImageSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil {
		return nil, fmt.Errorf("%w: 无效图片地址", ErrScrapeImageSSRFBlocked)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: 仅允许 http/https 协议", ErrScrapeImageSSRFBlocked)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: 禁止图片地址内嵌凭据", ErrScrapeImageSSRFBlocked)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: 图片地址缺少主机名", ErrScrapeImageSSRFBlocked)
	}
	if allowPrivate {
		return u, nil
	}

	lowHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if isAlwaysBlockedScrapeHost(lowHost) {
		return nil, fmt.Errorf("%w: 拒绝访问云元数据、链路本地、未指定或非规范数字 IP 地址", ErrScrapeImageSSRFBlocked)
	}
	if lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
		strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
		return nil, fmt.Errorf("%w: 拒绝访问本机或内网保留域名 %q", ErrScrapeImageSSRFBlocked, host)
	}
	if addr, perr := netip.ParseAddr(lowHost); perr == nil {
		ip := net.IP(addr.Unmap().AsSlice())
		if isAlwaysBlockedScrapeIP(ip) || domain.IsBlockedExternalIP(ctx, ip) {
			return nil, fmt.Errorf("%w: 拒绝访问回环或内网受限 IP %s", ErrScrapeImageSSRFBlocked, ip.String())
		}
		return u, nil
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		if isAlwaysBlockedScrapeIP(ip) || domain.IsBlockedExternalIP(ctx, ip) {
			return nil, fmt.Errorf("%w: 拒绝访问回环或内网受限 IP %s", ErrScrapeImageSSRFBlocked, ip.String())
		}
		return u, nil
	}

	usesProxy, customRT := scrapeClientUsesProxyOrCustomRT(baseClient, u)
	// 走显式代理（或自定义测试 RoundTripper）时，字面回环/私网/云元数据 IP、localhost 与非规范数字 IP 已在上方拦截；
	// 外网域名交由远端代理解析，跳过本地 DNS 预检以避免容器本地 DNS 污染 / ::1 / FakeIP 误拦合法海报下载。
	if customRT || usesProxy {
		return u, nil
	}
	ips, lerr := lookupScrapeImageIPAddrs(ctx, lowHost)
	if lerr != nil || len(ips) == 0 {
		return nil, fmt.Errorf("%w: 图片域名 %q 解析失败", ErrScrapeImageSSRFBlocked, host)
	}
	for _, item := range ips {
		if isAlwaysBlockedScrapeIP(item.IP) || domain.IsBlockedExternalIP(ctx, item.IP) {
			return nil, fmt.Errorf("%w: 图片域名 %q 解析包含受限内网或回环地址", ErrScrapeImageSSRFBlocked, host)
		}
	}
	return u, nil
}

func cloneScrapeImageHTTPClient(base *http.Client, targetURL *url.URL, allowPrivate bool) (*http.Client, func()) {
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("%w: 图片下载重定向次数超过上限", ErrScrapeImageSSRFBlocked)
		}
		if req == nil || req.URL == nil {
			return fmt.Errorf("%w: 图片下载重定向目标为空", ErrScrapeImageSSRFBlocked)
		}
		scheme := strings.ToLower(strings.TrimSpace(req.URL.Scheme))
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("%w: 不支持的重定向协议 %q", ErrScrapeImageSSRFBlocked, scheme)
		}
		if req.URL.User != nil {
			return fmt.Errorf("%w: 禁止重定向目标内嵌凭据", ErrScrapeImageSSRFBlocked)
		}
		for _, prev := range via {
			if prev != nil && prev.URL != nil && strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
				return fmt.Errorf("%w: 禁止从 HTTPS 降级重定向至 HTTP", ErrScrapeImageSSRFBlocked)
			}
		}
		if !allowPrivate {
			if _, err := validateScrapeImageURL(req.Context(), req.URL.String(), base, false); err != nil {
				return err
			}
		}
		// 跨源重定向自动剥离敏感认证与 Cookie 请求头，防止凭据外泄
		if len(via) > 0 && via[len(via)-1] != nil && via[len(via)-1].URL != nil {
			if normalizedScrapeURLOrigin(via[len(via)-1].URL) != normalizedScrapeURLOrigin(req.URL) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("X-Api-Key")
				req.Header.Del("X-Auth-Token")
			}
		}
		return nil
	}

	cli := &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: checkRedirect,
	}
	if base != nil && base.Timeout > 0 {
		cli.Timeout = base.Timeout
	}

	if allowPrivate {
		if base != nil && base.Transport != nil {
			cli.Transport = base.Transport
		}
		return cli, func() {}
	}

	// 自定义 RoundTripper（如测试 stub）保留原样，依赖前置校验与 CheckRedirect 守卫
	if base != nil && base.Transport != nil {
		if _, ok := base.Transport.(*http.Transport); !ok {
			cli.Transport = base.Transport
			return cli, func() {}
		}
	}

	var srcTr *http.Transport
	if base != nil && base.Transport != nil {
		srcTr = base.Transport.(*http.Transport)
		// 仅当调用方显式传入 Transport 且针对目标确实激活代理（或代理返回 fail-closed 错误）时保留代理 Transport；
		// 当 base == nil / base.Transport == nil 或 ProxyFromEnvironment 无代理环境变量时，绝不因 DefaultTransport.Proxy 跳过拨号层守卫。
		if scrapeTransportHasActiveProxy(srcTr, targetURL) {
			cli.Transport = srcTr
			return cli, func() {}
		}
	} else {
		srcTr = http.DefaultTransport.(*http.Transport)
	}

	// 直连模式：克隆 Transport、显式禁用环境代理并注入拨号层 IP 复检与固定（彻底抵御非规范 IP 与 DNS Rebinding TOCTOU）
	tr := srcTr.Clone()
	tr.Proxy = nil
	baseDial := tr.DialContext
	if baseDial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		baseDial = d.DialContext
	}
	tr.DialContext = func(dctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
		if isAlwaysBlockedScrapeHost(lowHost) {
			return nil, fmt.Errorf("%w: 拨号层拒绝访问云元数据、链路本地、未指定或非规范数字 IP 地址", ErrScrapeImageSSRFBlocked)
		}
		if lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
			strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
			return nil, fmt.Errorf("%w: 拨号层拒绝访问本机或内网保留域名", ErrScrapeImageSSRFBlocked)
		}
		if parsedAddr, perr := netip.ParseAddr(lowHost); perr == nil {
			ip := net.IP(parsedAddr.Unmap().AsSlice())
			if isAlwaysBlockedScrapeIP(ip) || domain.IsBlockedExternalIP(dctx, ip) {
				return nil, fmt.Errorf("%w: 拨号层拒绝访问受限地址 %s", ErrScrapeImageSSRFBlocked, ip.String())
			}
			return baseDial(dctx, network, net.JoinHostPort(ip.String(), port))
		}
		if ip := net.ParseIP(lowHost); ip != nil {
			if isAlwaysBlockedScrapeIP(ip) || domain.IsBlockedExternalIP(dctx, ip) {
				return nil, fmt.Errorf("%w: 拨号层拒绝访问受限地址 %s", ErrScrapeImageSSRFBlocked, ip.String())
			}
			return baseDial(dctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, lerr := lookupScrapeImageIPAddrs(dctx, lowHost)
		if lerr != nil {
			return nil, fmt.Errorf("%w: 拨号层域名解析失败", ErrScrapeImageSSRFBlocked)
		}
		var safeIP net.IP
		for _, item := range ips {
			if isAlwaysBlockedScrapeIP(item.IP) || domain.IsBlockedExternalIP(dctx, item.IP) {
				return nil, fmt.Errorf("%w: 拨号层检测到域名解析包含受限内网或回环地址", ErrScrapeImageSSRFBlocked)
			}
			if safeIP == nil {
				safeIP = item.IP
			}
		}
		if safeIP == nil {
			return nil, fmt.Errorf("%w: 拨号层未解析到可用公网 IP", ErrScrapeImageSSRFBlocked)
		}
		return baseDial(dctx, network, net.JoinHostPort(safeIP.String(), port))
	}
	cli.Transport = tr
	return cli, tr.CloseIdleConnections
}

func (s *LocalScraper) downloadImageAtomic(ctx context.Context, imgURL, dstPath string) error {
	dlCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var baseCli *http.Client
	if s.deps.HTTPClientGetter != nil {
		baseCli = s.deps.HTTPClientGetter(dlCtx)
	}
	if baseCli == nil {
		baseCli = s.deps.HTTPClient
	}

	parsedURL, err := validateScrapeImageURL(dlCtx, imgURL, baseCli, s.deps.AllowPrivateImageURLs)
	if err != nil {
		return err
	}

	cli, closeIdle := cloneScrapeImageHTTPClient(baseCli, parsedURL, s.deps.AllowPrivateImageURLs)
	defer closeIdle()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, parsedURL.String(), nil)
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
	const maxImageBytes = int64(15 << 20)
	if resp.ContentLength > maxImageBytes {
		return fmt.Errorf("图片体积超过 %d MiB 限制", maxImageBytes>>20)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxImageBytes {
		return fmt.Errorf("图片体积超过 %d MiB 限制", maxImageBytes>>20)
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

// ParseSeasonFolderName 识别单季目录名并返回季号及匹配级别（Tier 1 纯结构季目录 / Tier 2 带发布信息单季目录）。
// 严格排除单集目录（如 S06E01 / S06.E01）与多季合集区间（如 S01-S06 / S01~S06 / 第1-6季）。
func ParseSeasonFolderName(name string) (int, SeasonFolderMatchKind) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return 0, SeasonFolderNone
	}
	if reSeasonEpisodeGuard.MatchString(trimmed) || reSeasonMultiRangeGuard.MatchString(trimmed) {
		return 0, SeasonFolderNone
	}

	// Tier 1：纯结构季目录（允许尾部附带标准年份括号，如 Season 06 (2002) / S06 (2002)）
	tier1Core := strings.TrimSpace(reSeasonTrailingYear.ReplaceAllString(trimmed, ""))
	if tier1Core == "" {
		tier1Core = trimmed
	}
	if reSeasonTier1Specials.MatchString(tier1Core) {
		return 0, SeasonFolderStandard
	}
	for _, re := range []*regexp.Regexp{reSeasonTier1Season, reSeasonTier1ShortS, reSeasonTier1CN} {
		if m := re.FindStringSubmatch(tier1Core); len(m) == 2 {
			if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
				return sn, SeasonFolderStandard
			}
		}
	}

	// Tier 2：以单季标记起头并带分隔符和发布信息的季目录（如 S06.480p.WEB-DL... / Season.06.1080p... / 第6季.480p...）
	if reSeasonTier2Specials.MatchString(trimmed) {
		return 0, SeasonFolderWithSuffix
	}
	for _, re := range []*regexp.Regexp{reSeasonTier2Season, reSeasonTier2ShortS, reSeasonTier2CN} {
		if m := re.FindStringSubmatch(trimmed); len(m) == 2 {
			if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
				return sn, SeasonFolderWithSuffix
			}
		}
	}
	return 0, SeasonFolderNone
}

func resolveTVShowRootDir(dir string) string {
	return resolveTVShowRootDirForRequest(dir, LocalScrapeRequest{}, nil)
}

func resolveTVShowRootDirForRequest(dir string, req LocalScrapeRequest, media *domain.MediaInfo) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == "/" {
		return clean
	}

	// 1. 优先采信调用方显式确认的剧集根目录（须为 clean 自身或最多上溯两层的合法父目录，且不命中禁区）
	if explicitShow := strings.TrimSpace(req.ShowRootDir); explicitShow != "" {
		cleanShow := filepath.Clean(explicitShow)
		if filepath.IsAbs(cleanShow) && isValidExplicitShowRootDir(cleanShow, clean, req.ProtectedRoots) {
			return cleanShow
		}
	}

	// 2. 直接子目录为季目录：<Show>/<SeasonDir>
	base := strings.TrimSpace(filepath.Base(clean))
	if _, kind := ParseSeasonFolderName(base); kind != SeasonFolderNone {
		parent := filepath.Dir(clean)
		if canPromoteToTVShowDir(parent, clean, kind, media, req.ProtectedRoots) {
			return parent
		}
		return clean
	}

	// 3. 穿透剧集 BDMV 两层结构：<Show>/<SeasonDir>/<DiscFolder> 准确回溯至 <Show> 根目录
	parent := filepath.Dir(clean)
	if parent != "" && parent != "." && parent != "/" && parent != clean {
		if _, parentKind := ParseSeasonFolderName(filepath.Base(parent)); parentKind != SeasonFolderNone {
			grandParent := filepath.Dir(parent)
			if canPromoteToTVShowDir(grandParent, parent, parentKind, media, req.ProtectedRoots) {
				return grandParent
			}
		}
	}
	return clean
}

func isValidExplicitShowRootDir(cleanShow, cleanDestDir string, protectedRoots []string) bool {
	if cleanShow == "" || cleanShow == "." || cleanShow == "/" {
		return false
	}
	if cleanShow == cleanDestDir {
		return true
	}
	if isBlockedTVShowPromotionCandidate(cleanShow, protectedRoots) {
		return false
	}
	rel, err := filepath.Rel(cleanShow, cleanDestDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	segs := strings.Split(filepath.ToSlash(rel), "/")
	return len(segs) >= 1 && len(segs) <= 2
}

func splitAbsPathSegments(clean string) []string {
	trimmed := strings.Trim(filepath.ToSlash(clean), "/")
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" && p != "." {
			out = append(out, p)
		}
	}
	return out
}

func isBlockedTVShowPromotionCandidate(candidate string, protectedRoots []string) bool {
	clean := filepath.Clean(strings.TrimSpace(candidate))
	if clean == "" || clean == "." || clean == "/" || !filepath.IsAbs(clean) {
		return true
	}
	// 禁止提升到一级顶层挂载目录（如 /media、/downloads、/workspace、/tmp）
	if len(splitAbsPathSegments(clean)) < 2 {
		return true
	}
	// 禁止提升到系统敏感路径
	if domain.IsBlockedSensitivePath(clean, domain.PathGuardOptions{}) {
		return true
	}
	// 禁止提升到任意受保护根边界（媒体库根、下载根、STRM 根、一级类型目录、二级分类目录）或其祖先目录
	if len(protectedRoots) > 0 {
		candVariants := domain.NormalizePathVariants(clean)
		for _, root := range protectedRoots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			for _, rv := range domain.NormalizePathVariants(root) {
				for _, cv := range candVariants {
					if domain.PathSameOrUnder(rv, cv) {
						return true
					}
				}
			}
		}
	}
	return false
}

func canPromoteToTVShowDir(candidate, seasonDir string, kind SeasonFolderMatchKind, media *domain.MediaInfo, protectedRoots []string) bool {
	cleanCand := filepath.Clean(strings.TrimSpace(candidate))
	cleanSeason := filepath.Clean(strings.TrimSpace(seasonDir))
	if cleanCand == "" || cleanCand == "." || cleanCand == "/" || cleanCand == cleanSeason {
		return false
	}
	// 硬禁区门控（Tier 1 与 Tier 2 共同遵守）
	if isBlockedTVShowPromotionCandidate(cleanCand, protectedRoots) {
		return false
	}
	if kind == SeasonFolderStandard {
		return true
	}
	if kind != SeasonFolderWithSuffix {
		return false
	}

	// Tier 2 带发布后缀季目录必须具备父目录剧集正证据，防止扁平单季目录污染公共父目录
	parentBase := strings.TrimSpace(filepath.Base(cleanCand))
	// 证据 A：父目录名（去年代/ID 标签后）与当前已识别剧集强匹配或显式 TMDB ID 一致
	if matched, explicitConflict := parentNameMatchesShowMedia(parentBase, media); explicitConflict {
		return false
	} else if matched {
		return true
	}

	// 证据 B：非公共通用目录名，且存在不冲突的 tvshow.nfo 或其他兄弟季目录
	if isGenericContainerDirName(parentBase) {
		return false
	}
	if hasCompatibleTVShowNFO(cleanCand, media) {
		return true
	}
	return hasSiblingSeasonDir(cleanCand, cleanSeason)
}

func isGenericContainerDirName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return true
	}
	return genericContainerDirNames[low]
}

func normalizeShowTitleForMatch(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isASCIIAlphaNumOnly(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func parentNameMatchesShowMedia(parentBase string, media *domain.MediaInfo) (matched bool, explicitConflict bool) {
	if media == nil || strings.TrimSpace(parentBase) == "" {
		return false, false
	}
	if m := reDirExplicitTMDBTag.FindStringSubmatch(parentBase); len(m) == 2 && media.TMDBID > 0 {
		if dirTMDB, err := strconv.Atoi(m[1]); err == nil && dirTMDB > 0 {
			if dirTMDB == media.TMDBID {
				return true, false
			}
			return false, true
		}
	}

	stripped := strings.TrimSpace(reShowDirTrailingMetaTag.ReplaceAllString(strings.TrimSpace(parentBase), ""))
	if stripped == "" {
		return false, false
	}
	normParent := normalizeShowTitleForMatch(stripped)
	if normParent == "" {
		return false, false
	}

	candidates := []string{media.Title, media.OriginalTitle}
	for _, rawTitle := range candidates {
		t := strings.TrimSpace(reShowDirTrailingMetaTag.ReplaceAllString(strings.TrimSpace(rawTitle), ""))
		normTitle := normalizeShowTitleForMatch(t)
		if normTitle == "" {
			continue
		}
		if normParent == normTitle {
			return true, false
		}
		if isGenericContainerDirName(parentBase) {
			continue
		}
		titleRunes := len([]rune(normTitle))
		parentRunes := len([]rune(normParent))
		minTitleLen := 2
		if isASCIIAlphaNumOnly(normTitle) {
			minTitleLen = 3
		}
		minParentLen := 2
		if isASCIIAlphaNumOnly(normParent) {
			minParentLen = 3
		}
		if titleRunes >= minTitleLen && strings.Contains(normParent, normTitle) {
			return true, false
		}
		if parentRunes >= minParentLen && strings.Contains(normTitle, normParent) {
			return true, false
		}
	}
	return false, false
}

func hasCompatibleTVShowNFO(dir string, media *domain.MediaInfo) bool {
	nfoPath := filepath.Join(dir, "tvshow.nfo")
	st, err := os.Stat(nfoPath)
	if err != nil || st.IsDir() || st.Size() == 0 {
		return false
	}
	f, err := os.Open(nfoPath)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 32*1024))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return false
	}
	var parsed struct {
		XMLName   xml.Name            `xml:"tvshow"`
		TMDBID    int                 `xml:"tmdbid"`
		UniqueIDs []scrapeNFOUniqueID `xml:"uniqueid"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return false
	}
	nfoTMDB := parsed.TMDBID
	if nfoTMDB <= 0 {
		for _, uid := range parsed.UniqueIDs {
			if strings.EqualFold(strings.TrimSpace(uid.Type), "tmdb") {
				if id, aerr := strconv.Atoi(strings.TrimSpace(uid.Value)); aerr == nil && id > 0 {
					nfoTMDB = id
					break
				}
			}
		}
	}
	if nfoTMDB > 0 && media != nil && media.TMDBID > 0 && nfoTMDB != media.TMDBID {
		return false
	}
	return true
}

func hasSiblingSeasonDir(parentDir, currentSeasonDir string) bool {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return false
	}
	curBase := filepath.Base(currentSeasonDir)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.EqualFold(name, curBase) {
			continue
		}
		if _, kind := ParseSeasonFolderName(name); kind != SeasonFolderNone {
			return true
		}
	}
	return false
}

func resolveTVSeasonDir(destDir, tvShowDir string) string {
	return resolveTVSeasonDirDeep(destDir, tvShowDir)
}

// resolveTVSeasonDirDeep 从 destDir 向上在 tvShowDir 之下查找最近的季目录（支持 Season XX/ep.mkv 与多层嵌套目录）。
func resolveTVSeasonDirDeep(destDir, tvShowDir string) string {
	clean := filepath.Clean(strings.TrimSpace(destDir))
	cleanShow := filepath.Clean(strings.TrimSpace(tvShowDir))
	if clean == "" || clean == "." || clean == "/" || clean == cleanShow {
		return ""
	}
	cur := clean
	for depth := 0; depth < 8; depth++ {
		if cur == "" || cur == "." || cur == "/" || cur == cleanShow {
			break
		}
		if _, kind := ParseSeasonFolderName(filepath.Base(cur)); kind != SeasonFolderNone {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func extractSeasonFromAncestorDirsBounded(destPath, stopAtDir string) (int, bool) {
	cur := filepath.Clean(strings.TrimSpace(destPath))
	cleanStop := filepath.Clean(strings.TrimSpace(stopAtDir))
	if cur == "" || cur == "." || cur == "/" {
		return 0, false
	}
	for depth := 0; depth < 8; depth++ {
		if cur == "" || cur == "." || cur == "/" || cur == cleanStop {
			break
		}
		if sn, ok := parseSeasonNumFromFolderName(filepath.Base(cur)); ok {
			return sn, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return 0, false
}

func isLocalBlurayDirForScrape(dirPath string) bool {
	target := strings.TrimSpace(dirPath)
	if target == "" {
		return false
	}
	st, err := os.Stat(target)
	if err != nil || !st.IsDir() {
		return false
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return false
	}
	bdmvDir := ""
	for _, ent := range entries {
		if ent.IsDir() && strings.EqualFold(ent.Name(), "BDMV") {
			bdmvDir = filepath.Join(target, ent.Name())
			break
		}
	}
	if bdmvDir == "" {
		return false
	}
	subEntries, err := os.ReadDir(bdmvDir)
	if err != nil {
		return false
	}
	for _, ent := range subEntries {
		name := ent.Name()
		if ent.IsDir() && (strings.EqualFold(name, "STREAM") || strings.EqualFold(name, "PLAYLIST") || strings.EqualFold(name, "CLIPINF")) {
			return true
		}
		if !ent.IsDir() && (strings.EqualFold(name, "index.bdmv") || strings.EqualFold(name, "MovieObject.bdmv")) {
			return true
		}
	}
	return false
}

func isIgnoredScrapeDirName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" || strings.HasPrefix(low, ".") {
		return true
	}
	return ignoredScrapeDirNames[low]
}

func normalizeScrapePathKey(p string) string {
	return strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
}

func isScrapePathWithinRoot(target, root string) bool {
	cleanTarget := filepath.Clean(strings.TrimSpace(target))
	cleanRoot := filepath.Clean(strings.TrimSpace(root))
	if cleanTarget == "" || cleanRoot == "" || cleanRoot == "." || cleanRoot == "/" || !filepath.IsAbs(cleanRoot) {
		return false
	}
	if realRoot, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		cleanRoot = filepath.Clean(realRoot)
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

func isScrapePathWithinAnyRoot(target string, roots []string) bool {
	if len(roots) == 0 {
		return true
	}
	for _, root := range roots {
		if isScrapePathWithinRoot(target, root) {
			return true
		}
	}
	return false
}

// collectTVDirectoryVideoTargets 在既有敏感路径拦截、受控根白名单与符号链接防逃逸/防循环护栏内，
// 递归枚举电视剧目录（剧集根目录或季目录）下的所有视频/STRM 文件与蓝光 BDMV 子目录。
func collectTVDirectoryVideoTargets(
	rootDir string,
	allowedRoots []string,
	isSensitive func(string) bool,
) (videoFiles []string, blurayDirs []string, warnings []string) {
	const (
		maxDepth = 16
		maxFiles = 10000
	)
	realRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		return nil, nil, []string{fmt.Sprintf("解析刮削目录真实路径失败: %v", err)}
	}
	realRoot = filepath.Clean(realRoot)
	if (isSensitive != nil && isSensitive(realRoot)) || (len(allowedRoots) > 0 && !isScrapePathWithinAnyRoot(realRoot, allowedRoots)) {
		return nil, nil, []string{"跳过受保护或受控根目录外路径: " + filepath.Base(rootDir)}
	}

	visitedDirs := map[string]struct{}{
		normalizeScrapePathKey(realRoot): {},
	}
	limitWarned := false

	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > maxDepth {
			warnings = append(warnings, "跳过超过最大递归深度的目录: "+filepath.Base(dir))
			return
		}
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			warnings = append(warnings, fmt.Sprintf("读取目录 %s 失败: %v", filepath.Base(dir), rerr))
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			full := filepath.Join(dir, name)
			isSymlink := entry.Type()&os.ModeSymlink != 0

			if isSymlink {
				realPath, evalErr := filepath.EvalSymlinks(full)
				if evalErr != nil {
					warnings = append(warnings, "跳过无效或悬空符号链接路径: "+name)
					continue
				}
				realPath = filepath.Clean(realPath)
				if (isSensitive != nil && isSensitive(realPath)) ||
					!isScrapePathWithinRoot(realPath, realRoot) ||
					(len(allowedRoots) > 0 && !isScrapePathWithinAnyRoot(realPath, allowedRoots)) {
					warnings = append(warnings, "跳过越界或符号链接逃逸路径: "+name)
					continue
				}
				st, serr := os.Stat(realPath)
				if serr != nil {
					warnings = append(warnings, "跳过无法访问的符号链接路径: "+name)
					continue
				}
				if st.IsDir() {
					if isIgnoredScrapeDirName(name) {
						continue
					}
					if isLocalBlurayDirForScrape(full) {
						blurayDirs = append(blurayDirs, full)
						continue
					}
					dirKey := normalizeScrapePathKey(realPath)
					if _, seen := visitedDirs[dirKey]; seen {
						warnings = append(warnings, "跳过循环符号链接目录: "+name)
						continue
					}
					visitedDirs[dirKey] = struct{}{}
					walk(full, depth+1)
					continue
				}
				if st.Mode().IsRegular() && scrapeVideoFileExts[strings.ToLower(filepath.Ext(name))] {
					if len(videoFiles) >= maxFiles {
						if !limitWarned {
							limitWarned = true
							warnings = append(warnings, fmt.Sprintf("目录递归视频文件数达到上限 %d，后续文件已截断", maxFiles))
						}
						return
					}
					videoFiles = append(videoFiles, full)
				}
				continue
			}

			if isSensitive != nil && isSensitive(full) {
				warnings = append(warnings, "跳过受保护敏感路径: "+name)
				continue
			}

			if entry.IsDir() {
				if isIgnoredScrapeDirName(name) {
					continue
				}
				if isLocalBlurayDirForScrape(full) {
					blurayDirs = append(blurayDirs, full)
					continue
				}
				dirKey := normalizeScrapePathKey(full)
				if realSub, evalErr := filepath.EvalSymlinks(full); evalErr == nil {
					realSub = filepath.Clean(realSub)
					if (isSensitive != nil && isSensitive(realSub)) ||
						!isScrapePathWithinRoot(realSub, realRoot) ||
						(len(allowedRoots) > 0 && !isScrapePathWithinAnyRoot(realSub, allowedRoots)) {
						warnings = append(warnings, "跳过越界或符号链接逃逸路径: "+name)
						continue
					}
					dirKey = normalizeScrapePathKey(realSub)
				}
				if _, seen := visitedDirs[dirKey]; seen {
					continue
				}
				visitedDirs[dirKey] = struct{}{}
				walk(full, depth+1)
				continue
			}

			if entry.Type().IsRegular() && scrapeVideoFileExts[strings.ToLower(filepath.Ext(name))] {
				if len(videoFiles) >= maxFiles {
					if !limitWarned {
						limitWarned = true
						warnings = append(warnings, fmt.Sprintf("目录递归视频文件数达到上限 %d，后续文件已截断", maxFiles))
					}
					return
				}
				videoFiles = append(videoFiles, full)
			}
		}
	}

	walk(rootDir, 0)
	sort.Strings(videoFiles)
	sort.Strings(blurayDirs)
	return videoFiles, blurayDirs, warnings
}

func dedupeSortedNonNegInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(in))
	out := make([]int, 0, len(in))
	for _, v := range in {
		if v < 0 {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func containsAllInts(superset, subset []int) bool {
	if len(subset) == 0 {
		return true
	}
	set := make(map[int]struct{}, len(superset))
	for _, v := range superset {
		set[v] = struct{}{}
	}
	for _, v := range subset {
		if _, ok := set[v]; !ok {
			return false
		}
	}
	return true
}

// parseSeasonEpisodesFromFilename 从视频文件名解析季号与单集/多集集号列表
// （支持 S01E01、S01E01-E02、S01E01-02、S01E01E02、S01E01E02E03、S01.E01、EP01-EP02、第01集 等）。
func parseSeasonEpisodesFromFilename(base string) (season int, hasSeason bool, episodes []int) {
	season = -1
	addEp := func(ep int) {
		if ep < 0 {
			return
		}
		for _, exist := range episodes {
			if exist == ep {
				return
			}
		}
		episodes = append(episodes, ep)
	}

	if m := reFallbackSEMulti.FindStringSubmatch(base); len(m) == 3 {
		if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
			season = sn
			hasSeason = true
		}
		epSegment := m[2]
		if rm := reFallbackSEEpRange.FindStringSubmatch(epSegment); len(rm) == 3 {
			startEp, err1 := strconv.Atoi(rm[1])
			endEp, err2 := strconv.Atoi(rm[2])
			if err1 == nil && err2 == nil && startEp >= 0 && endEp >= startEp && endEp-startEp <= 20 {
				for e := startEp; e <= endEp; e++ {
					addEp(e)
				}
			} else if err1 == nil && startEp >= 0 {
				addEp(startEp)
			}
		}
		for _, tm := range reFallbackSEEpToken.FindAllStringSubmatch(epSegment, -1) {
			if len(tm) == 2 {
				if ep, err := strconv.Atoi(tm[1]); err == nil && ep >= 0 {
					addEp(ep)
				}
			}
		}
	}
	if len(episodes) == 0 {
		if m := reFallbackSERange.FindStringSubmatch(base); len(m) == 5 {
			if !hasSeason {
				if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
					season = sn
					hasSeason = true
				}
			}
			startEp, err1 := strconv.Atoi(m[2])
			endStr := m[3]
			if endStr == "" {
				endStr = m[4]
			}
			endEp, err2 := strconv.Atoi(endStr)
			if err1 == nil && err2 == nil && startEp >= 0 && endEp >= startEp && endEp-startEp <= 20 {
				for e := startEp; e <= endEp; e++ {
					addEp(e)
				}
			}
		}
	}
	if len(episodes) == 0 {
		if m := reFallbackSE.FindStringSubmatch(base); len(m) == 3 {
			if !hasSeason {
				if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
					season = sn
					hasSeason = true
				}
			}
			if ep, err := strconv.Atoi(m[2]); err == nil && ep >= 0 {
				addEp(ep)
			}
		}
	}
	if len(episodes) == 0 {
		if m := reFallbackEp.FindStringSubmatch(base); len(m) == 3 {
			startEp, err1 := strconv.Atoi(m[1])
			if err1 == nil && startEp >= 0 {
				if m[2] != "" {
					if endEp, err2 := strconv.Atoi(m[2]); err2 == nil && endEp >= startEp && endEp-startEp <= 20 {
						for e := startEp; e <= endEp; e++ {
							addEp(e)
						}
					} else {
						addEp(startEp)
					}
				} else {
					addEp(startEp)
				}
			}
		}
	}
	sort.Ints(episodes)
	return season, hasSeason, episodes
}

func parseSeasonNumFromFolderName(name string) (int, bool) {
	sn, kind := ParseSeasonFolderName(name)
	return sn, kind != SeasonFolderNone
}

func extractSeasonFromAncestorDirs(destPath string) (int, bool) {
	cur := filepath.Clean(strings.TrimSpace(destPath))
	if cur == "" || cur == "." || cur == "/" {
		return 0, false
	}
	// 最多向上检查自身、父目录、祖父目录（覆盖 Season XX 目录、Season XX/ep.mkv 与 Season XX/<DiscFolder>）
	for i := 0; i < 3; i++ {
		if sn, ok := parseSeasonNumFromFolderName(filepath.Base(cur)); ok {
			return sn, true
		}
		parent := filepath.Dir(cur)
		if parent == "" || parent == "." || parent == "/" || parent == cur {
			break
		}
		cur = parent
	}
	return 0, false
}

func resolveSeasonEpisodeForScrape(destPath string, req LocalScrapeRequest) (season int, episode int) {
	season, eps := resolveSeasonEpisodesForScrape(destPath, req)
	if len(eps) > 0 {
		return season, eps[0]
	}
	return season, -1
}

func resolveSeasonEpisodesForScrape(destPath string, req LocalScrapeRequest) (season int, episodes []int) {
	season = -1
	if req.HasSeason || req.Season > 0 {
		season = req.Season
	} else if req.Parsed != nil && req.Parsed.BeginSeason != nil && *req.Parsed.BeginSeason >= 0 {
		season = *req.Parsed.BeginSeason
	} else if req.Media != nil && req.Media.Season != nil && *req.Media.Season >= 0 {
		season = *req.Media.Season
	}

	addEp := func(ep int) {
		if ep < 0 {
			return
		}
		for _, exist := range episodes {
			if exist == ep {
				return
			}
		}
		episodes = append(episodes, ep)
	}
	for _, ep := range req.Episodes {
		addEp(ep)
	}
	if len(episodes) == 0 && req.Parsed != nil {
		if len(req.Parsed.EpisodeList) > 0 {
			for _, ep := range req.Parsed.EpisodeList {
				addEp(ep)
			}
		} else if req.Parsed.BeginEpisode != nil && *req.Parsed.BeginEpisode >= 0 {
			startEp := *req.Parsed.BeginEpisode
			endEp := startEp
			if req.Parsed.EndEpisode != nil && *req.Parsed.EndEpisode > startEp && *req.Parsed.EndEpisode-startEp <= 20 {
				endEp = *req.Parsed.EndEpisode
			}
			for e := startEp; e <= endEp; e++ {
				addEp(e)
			}
		}
	}

	fSeason, fHasSeason, fEps := parseSeasonEpisodesFromFilename(filepath.Base(destPath))
	if season < 0 && fHasSeason {
		season = fSeason
	}
	if len(episodes) == 0 && len(fEps) > 0 {
		for _, ep := range fEps {
			addEp(ep)
		}
	}
	if season < 0 {
		if dirSeason, ok := extractSeasonFromAncestorDirs(destPath); ok {
			season = dirSeason
		} else {
			season = 1
		}
	}
	sort.Ints(episodes)
	return season, episodes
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

// marshalScrapeMultiEpisodeNFOXML 生成遵循 Kodi / Emby / Jellyfin 官方多集 NFO 规范的文档：
// 单份文件仅输出一个 `<?xml ...?>` 头部声明，随后按集顺序连续写入 `<episodedetails>...</episodedetails>` 节点。
// 注意：Kodi/Emby/Jellyfin 明确要求多集单文件对应同 stem `<video_stem>.nfo` 且无非标准外层容器（外层包裹如 `<episodes>`
// 会导致媒体服无法识别多集元数据），因此此处严禁包裹非标准根元素或重复输出 XML 声明；回读须使用流式解析器
// `parseScrapeMultiEpisodeNFOXML`（而非单对象 `xml.Unmarshal`）。
func marshalScrapeMultiEpisodeNFOXML(nodes []scrapeNFOEpisode) ([]byte, error) {
	if len(nodes) == 0 {
		return nil, errors.New("单集 NFO 列表为空")
	}
	if len(nodes) == 1 {
		return marshalScrapeNFOXML(nodes[0])
	}
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	for _, node := range nodes {
		body, err := xml.MarshalIndent(node, "", "  ")
		if err != nil {
			return nil, err
		}
		buf.Write(body)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// parseScrapeMultiEpisodeNFOXML 流式解析单集或多集 Kodi/Emby/Jellyfin 兼容 NFO 文档，
// 完整还原所有连续 `<episodedetails>` 节点，杜绝单对象 `xml.Unmarshal` 静默丢弃第 2..N 集元数据；
// 同时严格拒绝重复 `<?xml ...?>` 声明、非 `<episodedetails>` 顶层元素及损坏 XML。
func parseScrapeMultiEpisodeNFOXML(data []byte) ([]scrapeNFOEpisode, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var (
		out      []scrapeNFOEpisode
		xmlDecls int
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("解析单集 NFO XML 失败: %w", err)
		}
		switch t := tok.(type) {
		case xml.ProcInst:
			if strings.EqualFold(t.Target, "xml") {
				xmlDecls++
				if xmlDecls > 1 {
					return nil, errors.New("单集 NFO 包含重复 XML 声明")
				}
			}
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return nil, fmt.Errorf("单集 NFO 顶层包含非法文本内容: %q", string(bytes.TrimSpace(t)))
			}
		case xml.Comment:
			continue
		case xml.StartElement:
			if t.Name.Local != "episodedetails" {
				return nil, fmt.Errorf("单集 NFO 顶层元素必须为 episodedetails，实际为 <%s>", t.Name.Local)
			}
			var ep scrapeNFOEpisode
			if err := dec.DecodeElement(&ep, &t); err != nil {
				return nil, fmt.Errorf("解码 episodedetails 节点失败: %w", err)
			}
			out = append(out, ep)
		default:
			return nil, fmt.Errorf("单集 NFO 包含未预期的顶层 XML 标记: %T", tok)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("单集 NFO 未包含任何 episodedetails 节点")
	}
	return out, nil
}

func mediaExtraString(m *domain.MediaInfo, key string) string {
	if m == nil || len(m.Extra) == 0 {
		return ""
	}
	raw, ok := m.Extra[key]
	if !ok || raw == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if s == "" || s == "<nil>" {
		return ""
	}
	return s
}

func mediaExtraBool(m *domain.MediaInfo, key string) bool {
	if m == nil || len(m.Extra) == 0 {
		return false
	}
	raw, ok := m.Extra[key]
	if !ok || raw == nil {
		return false
	}
	if b, ok := raw.(bool); ok {
		return b
	}
	return strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw)), "true")
}

func cleanStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func extractScrapeNFODirectors(m *domain.MediaInfo) []string {
	if m == nil || len(m.Extra) == 0 {
		return nil
	}
	raw, ok := m.Extra["directors"]
	if !ok || raw == nil {
		return nil
	}
	var out []string
	switch v := raw.(type) {
	case []string:
		out = cleanStringSlice(v)
	case []any:
		tmp := make([]string, 0, len(v))
		for _, it := range v {
			if it != nil {
				tmp = append(tmp, fmt.Sprint(it))
			}
		}
		out = cleanStringSlice(tmp)
	}
	return out
}

func extractScrapeNFOActors(m *domain.MediaInfo) []scrapeNFOActor {
	if m == nil || len(m.Extra) == 0 {
		return nil
	}
	var out []scrapeNFOActor
	if raw, ok := m.Extra["actors"]; ok && raw != nil {
		switch v := raw.(type) {
		case []TMDBActor:
			for _, a := range v {
				name := strings.TrimSpace(a.Name)
				if name == "" {
					continue
				}
				out = append(out, scrapeNFOActor{
					Name:  name,
					Role:  strings.TrimSpace(a.Character),
					Thumb: strings.TrimSpace(a.ProfilePath),
					Order: a.Order,
				})
			}
		case []map[string]any:
			for _, item := range v {
				name := strings.TrimSpace(fmt.Sprint(item["name"]))
				if name == "" || name == "<nil>" {
					continue
				}
				role := strings.TrimSpace(fmt.Sprint(item["character"]))
				if role == "<nil>" {
					role = ""
				}
				thumb := strings.TrimSpace(fmt.Sprint(item["profile_path"]))
				if thumb == "<nil>" {
					thumb = ""
				}
				out = append(out, scrapeNFOActor{Name: name, Role: role, Thumb: thumb})
			}
		case []any:
			for _, elem := range v {
				item, isMap := elem.(map[string]any)
				if !isMap {
					continue
				}
				name := strings.TrimSpace(fmt.Sprint(item["name"]))
				if name == "" || name == "<nil>" {
					continue
				}
				role := strings.TrimSpace(fmt.Sprint(item["character"]))
				if role == "<nil>" {
					role = ""
				}
				thumb := strings.TrimSpace(fmt.Sprint(item["profile_path"]))
				if thumb == "<nil>" {
					thumb = ""
				}
				out = append(out, scrapeNFOActor{Name: name, Role: role, Thumb: thumb})
			}
		}
	}
	if len(out) == 0 {
		if rawCast, ok := m.Extra["cast"]; ok && rawCast != nil {
			switch v := rawCast.(type) {
			case []string:
				for _, name := range cleanStringSlice(v) {
					out = append(out, scrapeNFOActor{Name: name})
				}
			case []any:
				for _, it := range v {
					if it == nil {
						continue
					}
					if name := strings.TrimSpace(fmt.Sprint(it)); name != "" && name != "<nil>" {
						out = append(out, scrapeNFOActor{Name: name})
					}
				}
			}
		}
	}
	return out
}

func atomicWriteScrapeFile(targetPath string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rb [8]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, ".mp-tmp-"+hex.EncodeToString(rb[:]))
	if err := os.WriteFile(tmpPath, content, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
