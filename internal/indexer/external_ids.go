package indexer

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	reTMDBURL           = regexp.MustCompile(`(?i)https?://(?:www\.)?themoviedb\.org/(movie|tv)/(\d+)`)
	reTMDBPrefixed      = regexp.MustCompile(`(?i)\btmdb\s*[:/]\s*(movie|tv)\s*[:/]\s*(\d+)\b`)
	reTMDBShortTypePair = regexp.MustCompile(`(?i)^(movie|tv)\s*[:/]\s*(\d+)$`)
	rePurePositiveInt   = regexp.MustCompile(`^\d{1,10}$`)
	reIMDbURL           = regexp.MustCompile(`(?i)imdb\.com/title/(tt\d+)`)
	reExtMetaLinkHint   = regexp.MustCompile(`(?i)(?:themoviedb\.org/|douban\.com/subject/|imdb\.com/title/|bgm\.tv/subject/|bangumi\.tv/subject/)`)
	reExtMetaTokenSplit = regexp.MustCompile(`[\s·•|/\\,，、:：;；()（）\[\]【】]+`)
	reExtMetaRatingVal  = regexp.MustCompile(`^(?:\d+(?:\.\d+)?|--)(?:/10)?$`)
)

// NormalizeTMDBMediaType 将站点原始类型文本归一化为 domain.MediaTypeMovie / domain.MediaTypeTV。
func NormalizeTMDBMediaType(raw string) domain.MediaType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie", "movies", "film", "电影":
		return domain.MediaTypeMovie
	case "tv", "tvseries", "tvshow", "series", "show", "anime", "电视剧", "剧集", "动漫", "综艺":
		return domain.MediaTypeTV
	default:
		return ""
	}
}

// ExtractTMDBFromText 从任意 HTML/文本中提取 TMDB 链接或标准 tmdb:(movie|tv):id 标识。
func ExtractTMDBFromText(raw string) (int, domain.MediaType) {
	if raw == "" {
		return 0, ""
	}
	if m := reTMDBURL.FindStringSubmatch(raw); len(m) >= 3 {
		if id, err := strconv.Atoi(m[2]); err == nil && id > 0 {
			return id, NormalizeTMDBMediaType(m[1])
		}
	}
	if m := reTMDBPrefixed.FindStringSubmatch(raw); len(m) >= 3 {
		if id, err := strconv.Atoi(m[2]); err == nil && id > 0 {
			return id, NormalizeTMDBMediaType(m[1])
		}
	}
	return 0, ""
}

// ParseTMDBValue 解析单值字段（兼容完整 URL、tmdb:tv:123、movie/74997 与纯数字 74997）。
func ParseTMDBValue(val string) (int, domain.MediaType) {
	s := strings.TrimSpace(val)
	if s == "" {
		return 0, ""
	}
	if id, mt := ExtractTMDBFromText(s); id > 0 {
		return id, mt
	}
	if m := reTMDBShortTypePair.FindStringSubmatch(s); len(m) >= 3 {
		if id, err := strconv.Atoi(m[2]); err == nil && id > 0 {
			return id, NormalizeTMDBMediaType(m[1])
		}
	}
	if rePurePositiveInt.MatchString(s) {
		if id, err := strconv.Atoi(s); err == nil && id > 0 {
			return id, ""
		}
	}
	return 0, ""
}

// ExtractIMDbFromText 从 HTML/文本中提取 IMDb 链接中的 tt 编号。
func ExtractIMDbFromText(raw string) string {
	if raw == "" {
		return ""
	}
	if m := reIMDbURL.FindStringSubmatch(raw); len(m) >= 2 {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	return ""
}

// ApplyTorrentTMDB 将提取到的 TMDB ID 与媒体类型合入 TorrentInfo（已有同 ID 时补全缺失类型，避免覆盖已有强值）。
func ApplyTorrentTMDB(cur *domain.TorrentInfo, id int, mtype domain.MediaType) {
	if cur == nil || id <= 0 {
		return
	}
	if cur.TMDBID <= 0 {
		cur.TMDBID = id
		if mtype != "" {
			cur.TMDBMediaType = mtype
		}
		return
	}
	if cur.TMDBID == id && cur.TMDBMediaType == "" && mtype != "" {
		cur.TMDBMediaType = mtype
	}
}

// ApplyTorrentExternalIDsFromText 从原始 HTML/描述文本中提取 TMDB / IMDb 外部标识并写入 TorrentInfo。
func ApplyTorrentExternalIDsFromText(cur *domain.TorrentInfo, raw string) {
	if cur == nil || raw == "" {
		return
	}
	if id, mt := ExtractTMDBFromText(raw); id > 0 {
		ApplyTorrentTMDB(cur, id, mt)
	}
	if cur.IMDBID == "" {
		if imdb := ExtractIMDbFromText(raw); imdb != "" {
			cur.IMDBID = imdb
		}
	}
}

// isPureExternalLinkDescription 判断 RSS 原始 <description> 是否仅为外链评分/跳转标签行
// （例如 Audiences 的 `<p><a href="https://www.themoviedb.org/movie/74997">TMDB</a> · <a href="...">豆瓣</a></p>`），
// 避免剥离 HTML 后残留无意义的 "TMDB · 豆瓣" 污染副标题与卡片展示。
func isPureExternalLinkDescription(rawHTML string) bool {
	if rawHTML == "" || !strings.Contains(rawHTML, "<") || !reExtMetaLinkHint.MatchString(rawHTML) {
		return false
	}
	plain := strings.TrimSpace(stripRSSHTML(rawHTML))
	if plain == "" {
		return true
	}
	tokens := reExtMetaTokenSplit.Split(plain, -1)
	matchedKeyword := false
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		low := strings.ToLower(tok)
		switch low {
		case "tmdb", "imdb", "douban", "豆瓣", "bangumi", "bgm", "评分", "链接":
			matchedKeyword = true
		default:
			if reExtMetaRatingVal.MatchString(low) {
				continue
			}
			return false
		}
	}
	return matchedKeyword
}

// extractSemanticTMDBFromNode 从种子行 HTML 节点内扫描 themoviedb.org/(movie|tv)/<id> 链接。
func extractSemanticTMDBFromNode(row *html.Node) (int, domain.MediaType) {
	if row == nil {
		return 0, ""
	}
	for _, a := range queryAllCSS(row, `a[href*="themoviedb.org/"]`) {
		if id, mt := ExtractTMDBFromText(getAttr(a, "href")); id > 0 {
			return id, mt
		}
	}
	return 0, ""
}

// extractSemanticIMDbFromNode 从种子行 HTML 节点内扫描 imdb.com/title/tt<id> 链接。
func extractSemanticIMDbFromNode(row *html.Node) string {
	if row == nil {
		return ""
	}
	for _, a := range queryAllCSS(row, `a[href*="imdb.com/title/tt"]`) {
		if im := reIMDbTT.FindString(getAttr(a, "href")); im != "" {
			return strings.ToLower(im)
		}
	}
	return ""
}

// ResolveCandidateTMDB 统一解析候选种子的权威 TMDB 身份（优先站点直接提供的 TorrentInfo.TMDBID，其次词法显式 ExplicitTMDBID）。
func ResolveCandidateTMDB(tor domain.TorrentInfo, parsed *domain.ParsedMedia) (int, domain.MediaType) {
	if tor.TMDBID > 0 {
		return tor.TMDBID, NormalizeTMDBMediaType(string(tor.TMDBMediaType))
	}
	if parsed != nil && parsed.ExplicitTMDBID != nil && *parsed.ExplicitTMDBID > 0 {
		mt := parsed.ExplicitType
		if mt == "" && (parsed.Type == domain.MediaTypeMovie || parsed.Type == domain.MediaTypeTV) {
			mt = parsed.Type
		}
		return *parsed.ExplicitTMDBID, mt
	}
	return 0, ""
}

// MatchTorrentTMDB 使用 TMDB ID + 媒体类型执行双向强锚定裁决：
//   - decided=false：任一方缺失 TMDBID，交由调用方回退到 IMDb / 片名 / 二次识别链路；
//   - decided=true, matched=true：确认为同一 TMDB 作品（调用方对剧集仍须执行季/集校验与规则过滤）；
//   - decided=true, matched=false：明确属于另一部作品或跨电影/剧集类型冲突，一票否决防错下。
func MatchTorrentTMDB(tor domain.TorrentInfo, parsed *domain.ParsedMedia, targetTMDBID int, targetType domain.MediaType) (matched bool, decided bool, reason string) {
	if targetTMDBID <= 0 {
		return false, false, ""
	}
	candID, candType := ResolveCandidateTMDB(tor, parsed)
	if candID <= 0 {
		return false, false, ""
	}
	normTargetType := NormalizeTMDBMediaType(string(targetType))

	if candID != targetTMDBID {
		if candType != "" && normTargetType != "" {
			return false, true, fmt.Sprintf("候选 TMDB (%s#%d) 与目标 (%s#%d) 不符", candType, candID, normTargetType, targetTMDBID)
		}
		return false, true, fmt.Sprintf("候选 TMDB#%d 与目标 TMDB#%d 不符", candID, targetTMDBID)
	}

	// ID 相同：TMDB 电影与剧集 ID 空间彼此独立，必须校验类型不冲突
	if candType != "" && normTargetType != "" {
		if candType != normTargetType {
			return false, true, fmt.Sprintf("候选 TMDB 类型 (%s#%d) 与目标类型 (%s#%d) 冲突", candType, candID, normTargetType, targetTMDBID)
		}
		return true, true, ""
	}

	// 候选仅有纯数字 TMDBID（无显式 movie/tv 标注）时，使用种子分类与词法类型做跨类型撞号防护
	if normTargetType == domain.MediaTypeMovie {
		if IsSeriesTorrentForMovie(tor, parsed) {
			return false, true, fmt.Sprintf("候选 TMDB#%d 具剧集/番剧特征，与电影目标类型冲突", candID)
		}
	} else if normTargetType == domain.MediaTypeTV {
		if parsed != nil && parsed.Type == domain.MediaTypeMovie {
			return false, true, fmt.Sprintf("候选 TMDB#%d 解析为电影，与剧集目标类型冲突", candID)
		}
	}
	return true, true, ""
}
