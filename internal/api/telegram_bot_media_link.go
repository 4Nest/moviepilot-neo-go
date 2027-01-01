package api

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type parsedMediaRefKind string

const (
	mediaRefNone           parsedMediaRefKind = ""
	mediaRefSupported      parsedMediaRefKind = "supported"
	mediaRefUnsupportedURL parsedMediaRefKind = "unsupported_url"
)

type parsedMediaRef struct {
	Kind        parsedMediaRefKind
	Source      string
	DisplayID   string
	RawToken    string
	Query       metadata.ScrapeQuery
	HintSeason  int
	HintEpisode int
}

const tgUnsupportedMediaURLHint = "支持直接发送 TMDB / IMDb / 豆瓣链接或文本 ID 进行精准识别，例如：\n" +
	"• https://www.themoviedb.org/movie/693134\n" +
	"• https://www.themoviedb.org/tv/95559/season/2\n" +
	"• https://www.imdb.com/title/tt0133093/\n" +
	"• https://movie.douban.com/subject/1292052/\n" +
	"• tmdb:693134 / tt0133093"

var (
	reNonHTTPMediaScheme   = regexp.MustCompile(`(?i)^(?:javascript|file|data|vbscript|ftp|ftps|mailto|blob|about):`)
	reSchemeWithSlashes    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
	reBareHostWithPath     = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*\.[a-z]{2,24}(?::\d{1,5})?/[^\s]*$`)
	reMediaDigitsOnly      = regexp.MustCompile(`^\d+$`)
	reMediaLeadingPositive = regexp.MustCompile(`^([1-9]\d*)(?:-|$)`)
)

// parseTextMediaIdentifier 解析显式文本媒体 ID（tmdb: / themoviedb: / douban: / bangumi: / anilist: / tt<digits>），
// 不依赖 *Server，供 Web 搜索与 Telegram Bot 共享复用。
func parseTextMediaIdentifier(raw string) (parsedMediaRef, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedMediaRef{}, false
	}
	low := strings.ToLower(trimmed)

	switch {
	case strings.HasPrefix(low, "themoviedb:"):
		idStr := strings.TrimSpace(trimmed[len("themoviedb:"):])
		if id, ok := parseStrictPositiveInt(idStr); ok {
			return parsedMediaRef{
				Kind:      mediaRefSupported,
				Source:    metadata.SourceTMDB,
				DisplayID: fmt.Sprintf("TMDB#%d", id),
				RawToken:  trimmed,
				Query:     metadata.ScrapeQuery{TMDBID: id},
			}, true
		}
	case strings.HasPrefix(low, "tmdb:"):
		idStr := strings.TrimSpace(trimmed[len("tmdb:"):])
		if id, ok := parseStrictPositiveInt(idStr); ok {
			return parsedMediaRef{
				Kind:      mediaRefSupported,
				Source:    metadata.SourceTMDB,
				DisplayID: fmt.Sprintf("TMDB#%d", id),
				RawToken:  trimmed,
				Query:     metadata.ScrapeQuery{TMDBID: id},
			}, true
		}
	case strings.HasPrefix(low, "douban:"):
		idStr := strings.TrimSpace(trimmed[len("douban:"):])
		if reMediaDigitsOnly.MatchString(idStr) {
			if did := metadata.ExtractDoubanID(idStr); did != "" {
				return parsedMediaRef{
					Kind:      mediaRefSupported,
					Source:    metadata.SourceDouban,
					DisplayID: "豆瓣#" + did,
					RawToken:  trimmed,
					Query:     metadata.ScrapeQuery{DoubanID: did},
				}, true
			}
		}
	case strings.HasPrefix(low, "bangumi:"):
		idStr := strings.TrimSpace(trimmed[len("bangumi:"):])
		if id, ok := parseStrictPositiveInt(idStr); ok {
			return parsedMediaRef{
				Kind:      mediaRefSupported,
				Source:    metadata.SourceBangumi,
				DisplayID: fmt.Sprintf("Bangumi#%d", id),
				RawToken:  trimmed,
				Query:     metadata.ScrapeQuery{BangumiID: id},
			}, true
		}
	case strings.HasPrefix(low, "anilist:"):
		idStr := strings.TrimSpace(trimmed[len("anilist:"):])
		if id, ok := parseStrictPositiveInt(idStr); ok {
			return parsedMediaRef{
				Kind:      mediaRefSupported,
				Source:    metadata.SourceAniList,
				DisplayID: fmt.Sprintf("AniList#%d", id),
				RawToken:  trimmed,
				Query:     metadata.ScrapeQuery{AniListID: id},
			}, true
		}
	case len(low) >= 7 && strings.HasPrefix(low, "tt"):
		if norm, err := metadata.NormalizeIMDBID(trimmed); err == nil {
			return parsedMediaRef{
				Kind:      mediaRefSupported,
				Source:    metadata.SourceIMDB,
				DisplayID: "IMDb " + norm,
				RawToken:  trimmed,
				Query:     metadata.ScrapeQuery{IMDBID: norm},
			}, true
		}
	}
	return parsedMediaRef{}, false
}

// parseTelegramMediaLinkOrID 统一解析 Telegram 消息中的 TMDB / IMDb / 豆瓣链接与文本 ID。
// 安全约束：仅接受 http/https 且命中严格域名白名单的 URL；绝不发起任何外部 HTTP 请求；
// 非支持的普通网页链接、伪装域名或非 http(s) scheme 统一标记为 mediaRefUnsupportedURL，阻止其落入片名关键词搜索。
func parseTelegramMediaLinkOrID(raw string) parsedMediaRef {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedMediaRef{}
	}
	if ref, ok := parseTextMediaIdentifier(trimmed); ok {
		return ref
	}

	sawUnsupportedURL := false
	for _, field := range strings.Fields(trimmed) {
		tok := trimURLTokenPunctuation(field)
		if tok == "" {
			continue
		}
		if ref, isURL := parseMediaURLToken(tok); isURL {
			if ref.Kind == mediaRefSupported {
				return ref
			}
			sawUnsupportedURL = true
			continue
		}
		// 兼容文本中包含明确文本 ID 且与其他词分开的情况仅在单 token 场景生效，避免普通片名误伤
	}

	if sawUnsupportedURL {
		return parsedMediaRef{Kind: mediaRefUnsupportedURL}
	}
	return parsedMediaRef{}
}

func trimURLTokenPunctuation(tok string) string {
	s := strings.TrimSpace(tok)
	s = strings.TrimLeftFunc(s, func(r rune) bool {
		switch r {
		case '<', '(', '[', '{', '"', '\'', '（', '【', '《', '「', '『':
			return true
		default:
			return unicode.IsSpace(r)
		}
	})
	s = strings.TrimRightFunc(s, func(r rune) bool {
		switch r {
		case '.', ',', ';', '!', '?', ')', ']', '}', '>', '"', '\'', '。', '，', '；', '！', '？', '）', '】', '》', '」', '』':
			return true
		default:
			return unicode.IsSpace(r)
		}
	})
	return s
}

func parseStrictPositiveInt(raw string) (int, bool) {
	if !reMediaDigitsOnly.MatchString(raw) {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func parseLeadingPositiveInt(seg string) (int, bool) {
	m := reMediaLeadingPositive.FindStringSubmatch(strings.TrimSpace(seg))
	if len(m) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func isAllowedMediaHost(host, baseDomain string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	d := strings.ToLower(strings.TrimSpace(baseDomain))
	if h == "" || d == "" {
		return false
	}
	return h == d || strings.HasSuffix(h, "."+d)
}

func splitNonEmptyPathSegments(p string) []string {
	rawSegs := strings.Split(strings.TrimSpace(p), "/")
	out := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if s := strings.TrimSpace(seg); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// parseMediaURLToken 解析单个疑似 URL token：
// - 返回 isURL=false 表示该 token 不是 URL（普通文字）
// - 返回 isURL=true 且 Kind=mediaRefSupported 表示命中白名单支持的媒体链接
// - 返回 isURL=true 且 Kind=mediaRefUnsupportedURL 表示非支持 URL / 伪装域名 / 非 http(s) scheme
func parseMediaURLToken(tok string) (parsedMediaRef, bool) {
	if tok == "" {
		return parsedMediaRef{}, false
	}

	// 1. 显式危险或非 http(s) scheme（如 javascript:、file:、data:、ftp:// 等）直接拦截
	if reNonHTTPMediaScheme.MatchString(tok) {
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}
	hasSchemeSlashes := reSchemeWithSlashes.MatchString(tok)
	if !hasSchemeSlashes {
		// 无 scheme 但形如域名+路径（如 themoviedb.org.evil.example/movie/1 或 example.com/foo），同样拦截，避免进入片名搜索
		if reBareHostWithPath.MatchString(tok) {
			return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
		}
		return parsedMediaRef{}, false
	}

	u, err := url.Parse(tok)
	if err != nil || u == nil {
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}
	// 拒绝含 userinfo（防 https://www.themoviedb.org@evil.example/... 混淆）或空主机名
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || u.User != nil {
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}

	segs := splitNonEmptyPathSegments(u.Path)

	// 2. TMDB 白名单：themoviedb.org / *.themoviedb.org
	if isAllowedMediaHost(host, "themoviedb.org") {
		if ref, ok := parseTMDBPathSegments(segs, tok); ok {
			return ref, true
		}
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}

	// 3. IMDb 白名单：imdb.com / *.imdb.com
	if isAllowedMediaHost(host, "imdb.com") {
		if ref, ok := parseIMDbPathSegments(segs, tok); ok {
			return ref, true
		}
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}

	// 4. 豆瓣白名单：douban.com / *.douban.com（排除图书/音乐子域）
	if isAllowedMediaHost(host, "douban.com") && host != "book.douban.com" && host != "music.douban.com" {
		if ref, ok := parseDoubanPathSegments(segs, u.String(), tok); ok {
			return ref, true
		}
		return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
	}

	// 其他任意 http(s) 网页链接或伪装域名：不抓取、不搜关键词
	return parsedMediaRef{Kind: mediaRefUnsupportedURL, RawToken: tok}, true
}

func parseTMDBPathSegments(segs []string, rawTok string) (parsedMediaRef, bool) {
	if len(segs) < 2 {
		return parsedMediaRef{}, false
	}
	kind := strings.ToLower(segs[0])
	var mtype domain.MediaType
	switch kind {
	case "movie":
		mtype = domain.MediaTypeMovie
	case "tv":
		mtype = domain.MediaTypeTV
	default:
		return parsedMediaRef{}, false
	}
	tmdbID, ok := parseLeadingPositiveInt(segs[1])
	if !ok {
		return parsedMediaRef{}, false
	}

	hintSeason := 0
	hintEpisode := 0
	if mtype == domain.MediaTypeTV && len(segs) >= 4 && strings.EqualFold(segs[2], "season") {
		if sNum, sOK := parseStrictPositiveInt(segs[3]); sOK {
			hintSeason = sNum
			if len(segs) >= 6 && strings.EqualFold(segs[4], "episode") {
				if eNum, eOK := parseStrictPositiveInt(segs[5]); eOK {
					hintEpisode = eNum
				}
			}
		}
	}

	return parsedMediaRef{
		Kind:        mediaRefSupported,
		Source:      metadata.SourceTMDB,
		DisplayID:   fmt.Sprintf("TMDB#%d", tmdbID),
		RawToken:    rawTok,
		HintSeason:  hintSeason,
		HintEpisode: hintEpisode,
		Query: metadata.ScrapeQuery{
			TMDBID:    tmdbID,
			MediaType: mtype,
			Season:    hintSeason,
			Episode:   hintEpisode,
		},
	}, true
}

func parseIMDbPathSegments(segs []string, rawTok string) (parsedMediaRef, bool) {
	for i := 0; i+1 < len(segs); i++ {
		if !strings.EqualFold(segs[i], "title") {
			continue
		}
		norm, err := metadata.NormalizeIMDBID(segs[i+1])
		if err != nil {
			return parsedMediaRef{}, false
		}
		return parsedMediaRef{
			Kind:      mediaRefSupported,
			Source:    metadata.SourceIMDB,
			DisplayID: "IMDb " + norm,
			RawToken:  rawTok,
			Query: metadata.ScrapeQuery{
				IMDBID: norm,
			},
		}, true
	}
	return parsedMediaRef{}, false
}

func parseDoubanPathSegments(segs []string, cleanURL, rawTok string) (parsedMediaRef, bool) {
	hasSubject := false
	for i := 0; i+1 < len(segs); i++ {
		if strings.EqualFold(segs[i], "book") || strings.EqualFold(segs[i], "music") {
			return parsedMediaRef{}, false
		}
		if strings.EqualFold(segs[i], "subject") || strings.EqualFold(segs[i], "subjectie") {
			if !reMediaDigitsOnly.MatchString(segs[i+1]) {
				return parsedMediaRef{}, false
			}
			hasSubject = true
			break
		}
	}
	if !hasSubject {
		return parsedMediaRef{}, false
	}
	did := metadata.ExtractDoubanID(cleanURL)
	if did == "" || !reMediaDigitsOnly.MatchString(did) {
		return parsedMediaRef{}, false
	}
	return parsedMediaRef{
		Kind:      mediaRefSupported,
		Source:    metadata.SourceDouban,
		DisplayID: "豆瓣#" + did,
		RawToken:  rawTok,
		Query: metadata.ScrapeQuery{
			DoubanID: did,
		},
	}, true
}

// extractRemainingMediaRefFromIngestText 在包含磁力/ed2k/115 入库链接的混合消息中，
// 剔除入库链接后检查是否同时携带了受支持的 TMDB / IMDb / 豆瓣链接，避免混发时被 OnIngestLink 提前 return 静默丢弃。
func extractRemainingMediaRefFromIngestText(rawText string, links []notify.IngestLink) (tgActionIntent, bool, parsedMediaRef, bool) {
	rem := strings.TrimSpace(rawText)
	if rem == "" || len(links) == 0 {
		return "", false, parsedMediaRef{}, false
	}
	for _, lk := range links {
		if lk.RawURL != "" {
			rem = strings.ReplaceAll(rem, lk.RawURL, " ")
		}
	}
	rem = strings.TrimSpace(rem)
	if rem == "" {
		return "", false, parsedMediaRef{}, false
	}
	action, query, bestVersion, _ := parseTelegramNaturalActionWithSep(rem)
	intent := tgIntentFromNaturalAction(action)
	if query == "" {
		query = rem
	}
	ref := parseTelegramMediaLinkOrID(query)
	if ref.Kind != mediaRefSupported {
		return "", false, parsedMediaRef{}, false
	}
	return intent, bestVersion, ref, true
}

func isMediaLinkNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, metadata.ErrNoMetadataResult) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "404") || strings.Contains(low, "not found") || strings.Contains(low, "未找到")
}

func (rt *tgBotRuntime) handleMediaLinkOrID(ctx context.Context, chatID, rawQuery string, ref parsedMediaRef, opts tgSearchOptions) error {
	if ref.Kind == mediaRefUnsupportedURL {
		return rt.reply(ctx, chatID, "🔗 暂不支持该链接格式", tgUnsupportedMediaURLHint, nil)
	}
	if ref.Kind != mediaRefSupported {
		return nil
	}

	intent := opts.intent
	if intent == "" {
		if opts.bestVersion {
			intent = tgIntentResubscribe
		} else {
			intent = tgIntentBare
		}
	}
	if opts.bestVersion && intent != tgIntentResubscribe {
		intent = tgIntentResubscribe
	}

	searchCtx := metadata.WithSearchMode(ctx)
	scrapeQ := ref.Query
	scrapeQ.SearchMode = true
	scrapeQ.Lightweight = true

	var media *domain.MediaInfo
	var scrapeErr error
	if rt.deps.Metadata != nil {
		res, err := rt.deps.Metadata.Scrape(searchCtx, scrapeQ)
		if err != nil {
			scrapeErr = err
		} else if res != nil && res.Media != nil {
			cp := *res.Media
			media = &cp
		}
	} else if rt.deps.MediaChain != nil && scrapeQ.TMDBID > 0 {
		mtype := scrapeQ.MediaType
		if mtype == "" || mtype == domain.MediaTypeUnknown {
			mtype = domain.MediaTypeMovie
		}
		detail, err := rt.deps.MediaChain.GetDetail(searchCtx, "tmdb", strconv.Itoa(scrapeQ.TMDBID), mtype)
		if err != nil {
			scrapeErr = err
		} else if detail != nil {
			cp := *detail
			media = &cp
		}
	} else {
		return rt.reply(ctx, chatID, "🔍 影视识别", "元数据刮削引擎未就绪，请先检查 TMDB / 豆瓣配置。", nil)
	}

	if scrapeErr != nil || media == nil {
		if media == nil && (scrapeErr == nil || isMediaLinkNotFoundError(scrapeErr)) {
			return rt.reply(ctx, chatID, "🔍 未找到对应影片",
				fmt.Sprintf("未找到该链接/ID 对应的影片（%s），请检查链接或 ID 是否正确。", ref.DisplayID), nil)
		}
		return rt.reply(ctx, chatID, "🔍 链接识别失败",
			fmt.Sprintf("识别该链接/ID 对应的影片失败（%s）：%s", ref.DisplayID, scrapeErr.Error()), nil)
	}

	if (media.Type == "" || media.Type == domain.MediaTypeUnknown) &&
		ref.Query.MediaType != "" && ref.Query.MediaType != domain.MediaTypeUnknown {
		media.Type = ref.Query.MediaType
	}

	displayItems := []domain.MediaInfo{*media}
	if displayItems[0].TMDBID <= 0 {
		rt.enrichSearchItemsTMDBID(ctx, displayItems)
	}
	if displayItems[0].TMDBID <= 0 {
		title := strings.TrimSpace(displayItems[0].Title)
		if title == "" {
			title = ref.DisplayID
		}
		yearPart := ""
		if y := strings.TrimSpace(displayItems[0].Year); y != "" {
			yearPart = " (" + y + ")"
		}
		return rt.reply(ctx, chatID, "⚠️ 无法补齐 TMDB 映射",
			fmt.Sprintf("已通过 %s 识别到《%s》%s，但未能匹配到有效的 TMDB ID，无法生成订阅或下载操作卡片。请检查 TMDB 配置或直接发送 TMDB 链接。",
				ref.DisplayID, title, yearPart), nil)
	}

	hintSeason := ref.HintSeason
	hintEpisode := ref.HintEpisode
	if displayItems[0].Type != domain.MediaTypeTV {
		hintSeason = 0
		hintEpisode = 0
	} else if hintSeason == 0 && ref.RawToken != "" {
		// 若链接本身未带 /season/，仅当用户在同一句附带文本中显式写了 第N季 / S02 / Season 2 时采纳
		extraText := strings.TrimSpace(strings.ReplaceAll(rawQuery, ref.RawToken, " "))
		if extraText != "" && reTelegramExplicitSeason.MatchString(extraText) {
			extraHints := rt.parseSearchQueryHints(ctx, extraText)
			if extraHints.hintSeason > 0 {
				hintSeason = extraHints.hintSeason
			}
		}
	}

	displayLabel := ref.DisplayID
	if displayLabel == "" {
		displayLabel = strings.TrimSpace(displayItems[0].Title)
	}
	sess := rt.createInteractSession(opts.userID, opts.username, chatID, intent, displayLabel, hintSeason, displayItems)
	if hintEpisode > 0 {
		rt.sessionMu.Lock()
		sess.hintEpisode = hintEpisode
		rt.sessionMu.Unlock()
	}
	view := rt.buildMediaSearchView(sess)
	msgID, sendErr := rt.replyViewWithID(ctx, chatID, view)
	if sendErr != nil {
		return sendErr
	}
	if msgID != "" {
		rt.bindSessionMessageID(sess.token, msgID)
	}
	return nil
}
