package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"html"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type tgActionIntent string

const (
	tgIntentBare        tgActionIntent = "bare"
	tgIntentSearch      tgActionIntent = "search"
	tgIntentSubscribe   tgActionIntent = "subscribe"
	tgIntentResubscribe tgActionIntent = "resubscribe"
	tgIntentDownload    tgActionIntent = "download"
)

type tgInteractStage string

const (
	tgStageMedia   tgInteractStage = "media"
	tgStageSeason  tgInteractStage = "season"
	tgStageTorrent tgInteractStage = "torrent"
	tgStageDir     tgInteractStage = "dir"
)

const (
	tgInteractSessionTTL           = 10 * time.Minute
	tgInteractSessionMaxEntries    = 256
	tgInteractTorrentPageSize      = 5
	tgInteractDefaultSearchTimeout = 75 * time.Second
	tgInteractMaxUserSearches      = 1
)

type tgDownloadDirOption struct {
	Label string
	Path  string
}

type tgDownloadTargetsSnapshot struct {
	downloaderOptions []string
	dirOptions        []tgDownloadDirOption
	autoDLHint        string
	autoDirHint       string
}

type tgInteractSession struct {
	token      string
	userID     int64
	username   string
	chatID     string
	messageID  string
	version    uint64
	intent     tgActionIntent
	chosenMode tgActionIntent
	query       string
	hintSeason  int
	hintEpisode int
	stage       tgInteractStage
	createdAt  time.Time
	expiresAt  time.Time

	mediaItems       []domain.MediaInfo
	selectedMediaIdx int
	selectedMedia    *domain.MediaInfo

	regularSeasons  []int
	hasSpecial      bool
	hasChosenSeason bool
	selectedSeason  int

	torrents       []indexer.SearchResultItem
	torrentPage    int
	selectedTorIdx int
	searching      bool
	submitting     bool

	downloaderOptions []string
	selectedDLIdx     int // -1 表示自动/默认（优先站点绑定或系统默认）
	dirOptions        []tgDownloadDirOption
	selectedDirIdx    int // -1 表示自动匹配目录规则/下载器默认
	autoDLHint        string
	autoDirHint       string
}

func tgIntentFromNaturalAction(action string) tgActionIntent {
	switch strings.TrimSpace(action) {
	case "订阅":
		return tgIntentSubscribe
	case "洗版":
		return tgIntentResubscribe
	case "下载":
		return tgIntentDownload
	case "搜索":
		return tgIntentSearch
	default:
		return tgIntentBare
	}
}

func (rt *tgBotRuntime) interactSearchTimeout() time.Duration {
	if rt.searchTimeout > 0 {
		return rt.searchTimeout
	}
	return tgInteractDefaultSearchTimeout
}

func generateInteractToken(existing map[string]*tgInteractSession, seq uint64) string {
	var buf [4]byte
	for attempt := 0; attempt < 8; attempt++ {
		if _, err := rand.Read(buf[:]); err == nil {
			tok := hex.EncodeToString(buf[:])
			if _, dup := existing[tok]; !dup {
				return tok
			}
		}
	}
	return "s" + strconv.FormatUint(seq, 36)
}

func (rt *tgBotRuntime) pruneExpiredSessionsLocked(now time.Time) {
	for tok, sess := range rt.sessions {
		if sess == nil || now.After(sess.expiresAt) {
			delete(rt.sessions, tok)
			if sess != nil && rt.userActiveToken[sess.userID] == tok {
				delete(rt.userActiveToken, sess.userID)
			}
		}
	}
}

func (rt *tgBotRuntime) createInteractSession(
	userID int64,
	username string,
	chatID string,
	intent tgActionIntent,
	query string,
	hintSeason int,
	items []domain.MediaInfo,
) *tgInteractSession {
	now := rt.now()
	rt.sessionMu.Lock()
	defer rt.sessionMu.Unlock()
	if rt.sessions == nil {
		rt.sessions = make(map[string]*tgInteractSession)
	}
	if rt.userLatestVer == nil {
		rt.userLatestVer = make(map[int64]uint64)
	}
	if rt.userActiveToken == nil {
		rt.userActiveToken = make(map[int64]string)
	}
	rt.pruneExpiredSessionsLocked(now)

	// 容量淘汰：超出上限时优先淘汰最早过期的会话
	for len(rt.sessions) >= tgInteractSessionMaxEntries {
		var oldestTok string
		var oldestExp time.Time
		for tok, s := range rt.sessions {
			if oldestTok == "" || s.expiresAt.Before(oldestExp) {
				oldestTok = tok
				oldestExp = s.expiresAt
			}
		}
		if oldestTok == "" {
			break
		}
		evicted := rt.sessions[oldestTok]
		delete(rt.sessions, oldestTok)
		if evicted != nil && rt.userActiveToken[evicted.userID] == oldestTok {
			delete(rt.userActiveToken, evicted.userID)
		}
	}

	rt.sessionSeq++
	ver := rt.sessionSeq
	tok := generateInteractToken(rt.sessions, ver)
	copiedItems := make([]domain.MediaInfo, len(items))
	copy(copiedItems, items)

	chosen := tgActionIntent("")
	if intent == tgIntentSubscribe || intent == tgIntentResubscribe || intent == tgIntentDownload {
		chosen = intent
	}
	sess := &tgInteractSession{
		token:            tok,
		userID:           userID,
		username:         strings.TrimSpace(username),
		chatID:           strings.TrimSpace(chatID),
		version:          ver,
		intent:           intent,
		chosenMode:       chosen,
		query:            strings.TrimSpace(query),
		hintSeason:       hintSeason,
		stage:            tgStageMedia,
		createdAt:        now,
		expiresAt:        now.Add(tgInteractSessionTTL),
		mediaItems:       copiedItems,
		selectedMediaIdx: -1,
		selectedTorIdx:   -1,
		selectedDLIdx:    -1,
		selectedDirIdx:   -1,
	}
	rt.sessions[tok] = sess
	if userID != 0 {
		rt.userLatestVer[userID] = ver
		rt.userActiveToken[userID] = tok
	}
	return sess
}

func (rt *tgBotRuntime) bindSessionMessageID(token, msgID string) {
	if strings.TrimSpace(token) == "" || strings.TrimSpace(msgID) == "" {
		return
	}
	rt.sessionMu.Lock()
	if sess, ok := rt.sessions[token]; ok && sess != nil {
		sess.messageID = strings.TrimSpace(msgID)
	}
	rt.sessionMu.Unlock()
}

func (rt *tgBotRuntime) cancelUserSessions(userID int64) bool {
	rt.sessionMu.Lock()
	defer rt.sessionMu.Unlock()
	if rt.userLatestVer == nil {
		rt.userLatestVer = make(map[int64]uint64)
	}
	hadActive := false
	for tok, sess := range rt.sessions {
		if sess != nil && sess.userID == userID {
			delete(rt.sessions, tok)
			hadActive = true
		}
	}
	if rt.userActiveToken != nil {
		delete(rt.userActiveToken, userID)
	}
	// 递增用户最新版本，令已发出的全部旧交互卡片按钮立即失效
	if userID != 0 {
		rt.sessionSeq++
		rt.userLatestVer[userID] = rt.sessionSeq
	}
	return hadActive
}

func (rt *tgBotRuntime) deleteSessionLocked(token string, bumpUserVer bool) {
	sess, ok := rt.sessions[token]
	if !ok {
		return
	}
	delete(rt.sessions, token)
	if sess != nil {
		if rt.userActiveToken[sess.userID] == token {
			delete(rt.userActiveToken, sess.userID)
		}
		if bumpUserVer && sess.userID != 0 {
			rt.sessionSeq++
			rt.userLatestVer[sess.userID] = rt.sessionSeq
		}
	}
}

func (rt *tgBotRuntime) isSessionCurrentLocked(token string, userID int64, ver uint64) (*tgInteractSession, bool) {
	now := rt.now()
	rt.pruneExpiredSessionsLocked(now)
	cur, ok := rt.sessions[token]
	if !ok || cur == nil || cur.version != ver {
		return nil, false
	}
	if userID != 0 && rt.userLatestVer[userID] != ver {
		return nil, false
	}
	return cur, true
}

func (rt *tgBotRuntime) handleCancelSessionText(ctx context.Context, chatID string, userID int64) error {
	had := rt.cancelUserSessions(userID)
	if had {
		return rt.reply(ctx, chatID, "✅ 已结束交互", "已取消并清理当前交互会话，旧卡片按钮已失效。", nil)
	}
	return rt.reply(ctx, chatID, "ℹ️ 交互状态", "当前没有进行中的交互会话。", nil)
}

func (rt *tgBotRuntime) buildMediaSearchView(sess *tgInteractSession) tgBotView {
	if sess == nil {
		return tgBotView{Title: "影视搜索结果", Text: "会话不可用。"}
	}
	displayQuery := sess.query
	limit := len(sess.mediaItems)

	cardTitle := "影视搜索结果"
	leadLine := fmt.Sprintf("关键词「%s」匹配前 %d 条结果，请选择「订阅」或「下载」：", displayQuery, limit)
	richHeader := fmt.Sprintf("<p><b>影视搜索</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(displayQuery))
	switch sess.intent {
	case tgIntentSubscribe:
		cardTitle = "影视搜索结果（订阅）"
		leadLine = fmt.Sprintf("关键词「%s」匹配前 %d 条结果，点击下方按钮选择订阅条目：", displayQuery, limit)
		richHeader = fmt.Sprintf("<p><b>新增订阅 · 影视搜索</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(displayQuery))
	case tgIntentResubscribe:
		cardTitle = "影视搜索结果（洗版订阅）"
		leadLine = fmt.Sprintf("关键词「%s」匹配前 %d 条结果，点击下方按钮选择洗版订阅条目：", displayQuery, limit)
		richHeader = fmt.Sprintf("<p><b>洗版订阅 · 影视搜索</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(displayQuery))
	case tgIntentDownload:
		cardTitle = "影视搜索结果（一次性下载）"
		leadLine = fmt.Sprintf("关键词「%s」匹配前 %d 条结果，点击下方按钮选片搜种（不创建订阅）：", displayQuery, limit)
		richHeader = fmt.Sprintf("<p><b>一次性下载 · 影视搜索</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(displayQuery))
	}

	lines := []string{leadLine, ""}
	var rich strings.Builder
	rich.WriteString(richHeader)

	var buttons [][]domain.ActionButton
	var singleActionRow []domain.ActionButton

	for i, m := range sess.mediaItems {
		typeTag := "电影"
		tmdbPath := "movie"
		if m.Type == domain.MediaTypeTV {
			typeTag = "剧集"
			tmdbPath = "tv"
			if sess.hintSeason > 0 {
				if sess.hintEpisode > 0 {
					typeTag = fmt.Sprintf("剧集 S%02dE%02d", sess.hintSeason, sess.hintEpisode)
				} else {
					typeTag = fmt.Sprintf("剧集 S%02d", sess.hintSeason)
				}
			}
		}
		yearPart := ""
		if strings.TrimSpace(m.Year) != "" {
			yearPart = " (" + strings.TrimSpace(m.Year) + ")"
		}
		votePart := ""
		richVote := "-"
		if m.VoteAverage > 0 {
			votePart = fmt.Sprintf(" · 评分 %.1f", m.VoteAverage)
			richVote = fmt.Sprintf("<b>%.1f</b>", m.VoteAverage)
		}
		idPart := ""
		titleHTML := "<b>" + html.EscapeString(truncateRunes(m.Title, 18)) + "</b>" + html.EscapeString(yearPart)
		if m.TMDBID > 0 {
			idPart = fmt.Sprintf(" · TMDB#%d", m.TMDBID)
			titleHTML = fmt.Sprintf(`<a href="https://www.themoviedb.org/%s/%d"><b>%s</b></a>%s`,
				tmdbPath, m.TMDBID, html.EscapeString(truncateRunes(m.Title, 18)), html.EscapeString(yearPart))
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s\n   %s%s%s", i+1, m.Title, yearPart, typeTag, votePart, idPart))
		rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td>%s</td><td><code>%s</code></td><td>%s</td></tr>\n",
			i+1, titleHTML, html.EscapeString(typeTag), richVote))

		seasonSuffix := ""
		downloadSuffix := ""
		if m.Type == domain.MediaTypeTV && sess.hintSeason > 0 {
			seasonSuffix = fmt.Sprintf(" S%02d", sess.hintSeason)
			downloadSuffix = seasonSuffix
			if sess.hintEpisode > 0 {
				downloadSuffix = fmt.Sprintf(" S%02dE%02d", sess.hintSeason, sess.hintEpisode)
			}
		}

		switch sess.intent {
		case tgIntentSubscribe:
			if m.TMDBID > 0 {
				singleActionRow = append(singleActionRow, domain.ActionButton{
					Text:         fmt.Sprintf("订阅 %d%s", i+1, seasonSuffix),
					CallbackData: fmt.Sprintf("tg_act:%s:m:%d:s", sess.token, i),
				})
			}
		case tgIntentResubscribe:
			if m.TMDBID > 0 {
				singleActionRow = append(singleActionRow, domain.ActionButton{
					Text:         fmt.Sprintf("洗版 %d%s", i+1, seasonSuffix),
					CallbackData: fmt.Sprintf("tg_act:%s:m:%d:r", sess.token, i),
				})
			}
		case tgIntentDownload:
			if m.TMDBID > 0 || strings.TrimSpace(m.Title) != "" {
				singleActionRow = append(singleActionRow, domain.ActionButton{
					Text:         fmt.Sprintf("下载 %d%s", i+1, downloadSuffix),
					CallbackData: fmt.Sprintf("tg_act:%s:m:%d:d", sess.token, i),
				})
			}
		default:
			// 搜索 / 裸片名：中性卡片，每项提供明确的 [订阅] 与 [下载] 双入口
			var pairRow []domain.ActionButton
			if m.TMDBID > 0 {
				pairRow = append(pairRow, domain.ActionButton{
					Text:         fmt.Sprintf("%d. 订阅%s", i+1, seasonSuffix),
					CallbackData: fmt.Sprintf("tg_act:%s:m:%d:s", sess.token, i),
				})
			}
			if m.TMDBID > 0 || strings.TrimSpace(m.Title) != "" {
				pairRow = append(pairRow, domain.ActionButton{
					Text:         fmt.Sprintf("%d. 下载%s", i+1, downloadSuffix),
					CallbackData: fmt.Sprintf("tg_act:%s:m:%d:d", sess.token, i),
				})
			}
			if len(pairRow) > 0 {
				buttons = append(buttons, pairRow)
			}
		}
	}
	rich.WriteString("</table>")

	if len(singleActionRow) > 0 {
		// 每行最多 3 枚按钮，兼顾移动端可读性
		for i := 0; i < len(singleActionRow); i += 3 {
			end := i + 3
			if end > len(singleActionRow) {
				end = len(singleActionRow)
			}
			buttons = append(buttons, singleActionRow[i:end])
		}
	}
	buttons = append(buttons, []domain.ActionButton{
		{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", sess.token)},
	})

	return tgBotView{
		Title:    cardTitle,
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  buttons,
	}
}

// fetchTVDetailAndSeasons 复用 Metadata.Scrape / MediaChain.GetDetail 获取剧集详情、正片季列表（>=1 升序）及是否存在 S00 特别篇。
func (rt *tgBotRuntime) fetchTVDetailAndSeasons(ctx context.Context, base domain.MediaInfo) (*domain.MediaInfo, []int, bool) {
	detail := &base
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var fetched *domain.MediaInfo
	if rt.deps.Metadata != nil && base.TMDBID > 0 {
		if res, err := rt.deps.Metadata.Scrape(dctx, metadata.ScrapeQuery{
			TMDBID:    base.TMDBID,
			MediaType: domain.MediaTypeTV,
		}); err == nil && res != nil && res.Media != nil {
			fetched = res.Media
		}
	}
	if fetched == nil && rt.deps.MediaChain != nil && base.TMDBID > 0 {
		if d, err := rt.deps.MediaChain.GetDetail(dctx, "tmdb", strconv.Itoa(base.TMDBID), domain.MediaTypeTV); err == nil && d != nil {
			fetched = d
		}
	}
	if fetched != nil {
		merged := *fetched
		if strings.TrimSpace(merged.Title) == "" {
			merged.Title = base.Title
		}
		if strings.TrimSpace(merged.Year) == "" {
			merged.Year = base.Year
		}
		if merged.TMDBID <= 0 {
			merged.TMDBID = base.TMDBID
		}
		if merged.Type == "" || merged.Type == domain.MediaTypeUnknown {
			merged.Type = domain.MediaTypeTV
		}
		detail = &merged
	}

	seasonSet := make(map[int]struct{})
	hasSpecial := false
	for sNum := range detail.Seasons {
		if sNum == 0 {
			hasSpecial = true
		} else if sNum > 0 {
			seasonSet[sNum] = struct{}{}
		}
	}
	if len(seasonSet) == 0 && detail.NumberOfSeasons > 0 {
		for s := 1; s <= detail.NumberOfSeasons; s++ {
			seasonSet[s] = struct{}{}
		}
	}
	if len(seasonSet) == 0 {
		seasonSet[1] = struct{}{}
	}
	regular := make([]int, 0, len(seasonSet))
	for s := range seasonSet {
		regular = append(regular, s)
	}
	sort.Ints(regular)
	return detail, regular, hasSpecial
}

func (rt *tgBotRuntime) buildSeasonPickerView(sess *tgInteractSession) tgBotView {
	media := sess.selectedMedia
	title := sess.query
	yearPart := ""
	if media != nil {
		if strings.TrimSpace(media.Title) != "" {
			title = media.Title
		}
		if strings.TrimSpace(media.Year) != "" {
			yearPart = " (" + strings.TrimSpace(media.Year) + ")"
		}
	}
	modeLabel := "订阅"
	switch sess.chosenMode {
	case tgIntentResubscribe:
		modeLabel = "洗版订阅"
	case tgIntentDownload:
		modeLabel = "一次性下载"
	}

	cardTitle := fmt.Sprintf("选择季数 · %s", modeLabel)
	kvRows := [][2]string{
		{"剧集", "<b>" + html.EscapeString(title+yearPart) + "</b>"},
		{"模式", "<code>" + html.EscapeString(modeLabel) + "</code>"},
		{"正片季数", fmt.Sprintf("共 <b>%d</b> 季", len(sess.regularSeasons))},
	}
	if media != nil && media.TMDBID > 0 {
		kvRows = append(kvRows, [2]string{"TMDB", fmt.Sprintf(`<a href="https://www.themoviedb.org/tv/%d">#%d</a>`, media.TMDBID, media.TMDBID)})
	}
	tip := "请选择目标季号："
	if sess.chosenMode == tgIntentDownload {
		tip = "请选择要搜索站点资源的季号（一次性下载，不建订阅）："
	}
	plainLines := []string{
		fmt.Sprintf("剧集：%s%s", title, yearPart),
		fmt.Sprintf("模式：%s · 正片共 %d 季", modeLabel, len(sess.regularSeasons)),
		tip,
	}
	if sess.hasSpecial {
		plainLines = append(plainLines, "注：S00 特别篇已单独列出。")
	}

	var buttons [][]domain.ActionButton
	// 正片季（>=1）：每行最多 4 枚
	seasonLimit := len(sess.regularSeasons)
	if seasonLimit > 24 {
		seasonLimit = 24
	}
	for i := 0; i < seasonLimit; i += 4 {
		end := i + 4
		if end > seasonLimit {
			end = seasonLimit
		}
		row := make([]domain.ActionButton, 0, end-i)
		for _, s := range sess.regularSeasons[i:end] {
			row = append(row, domain.ActionButton{
				Text:         fmt.Sprintf("S%02d", s),
				CallbackData: fmt.Sprintf("tg_act:%s:s:%d", sess.token, s),
			})
		}
		buttons = append(buttons, row)
	}
	// S00 特别篇单独一行标注展示，绝不与正片季混在一起
	if sess.hasSpecial {
		buttons = append(buttons, []domain.ActionButton{
			{
				Text:         "S00 特别篇",
				CallbackData: fmt.Sprintf("tg_act:%s:s:0", sess.token),
			},
		})
	}
	// 订阅 / 洗版模式提供明确的「全部季」按钮（逐季创建单季 SubscribeRecord）
	if (sess.chosenMode == tgIntentSubscribe || sess.chosenMode == tgIntentResubscribe) && len(sess.regularSeasons) > 0 {
		buttons = append(buttons, []domain.ActionButton{
			{
				Text:         fmt.Sprintf("全部季（共 %d 季）", len(sess.regularSeasons)),
				CallbackData: fmt.Sprintf("tg_act:%s:sa", sess.token),
				Style:        "primary",
			},
		})
	}
	buttons = append(buttons, []domain.ActionButton{
		{Text: "‹ 返回搜索", CallbackData: fmt.Sprintf("tg_act:%s:bm", sess.token)},
		{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", sess.token)},
	})

	paragraphs := []string{html.EscapeString(tip)}
	if sess.hasSpecial {
		paragraphs = append(paragraphs, "<i>S00 特别篇已单独列出，不计入「全部季」。</i>")
	}
	return tgBotView{
		Title:    cardTitle,
		Text:     strings.Join(plainLines, "\n"),
		RichHTML: buildSimpleRichCard(cardTitle, kvRows, paragraphs, ""),
		Buttons:  buttons,
	}
}

func (rt *tgBotRuntime) resolveSubscribeUsername(from *notify.TelegramUser) string {
	username := strings.TrimSpace(rt.deps.Superuser)
	if username == "" {
		username = "admin"
	}
	if from != nil && strings.TrimSpace(from.Username) != "" {
		username = strings.TrimSpace(from.Username)
	}
	return username
}

func (rt *tgBotRuntime) enrichMediaDetailForSubscribe(ctx context.Context, m domain.MediaInfo) domain.MediaInfo {
	if m.TMDBID <= 0 || rt.deps.Metadata == nil {
		return m
	}
	if strings.TrimSpace(m.Overview) != "" && strings.TrimSpace(m.PosterPath) != "" {
		return m
	}
	dctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if scraped, err := rt.deps.Metadata.Scrape(dctx, metadata.ScrapeQuery{
		TMDBID:    m.TMDBID,
		MediaType: m.Type,
	}); err == nil && scraped != nil && scraped.Media != nil {
		d := scraped.Media
		if strings.TrimSpace(d.Title) != "" {
			m.Title = d.Title
		}
		if strings.TrimSpace(d.Year) != "" {
			m.Year = d.Year
		}
		if strings.TrimSpace(d.PosterPath) != "" {
			m.PosterPath = d.PosterPath
		}
		if strings.TrimSpace(d.BackdropPath) != "" {
			m.BackdropPath = d.BackdropPath
		}
		if strings.TrimSpace(d.Overview) != "" {
			m.Overview = d.Overview
		}
		if d.VoteAverage > 0 {
			m.VoteAverage = d.VoteAverage
		}
		if strings.TrimSpace(d.IMDBID) != "" {
			m.IMDBID = d.IMDBID
		}
	}
	return m
}

func (rt *tgBotRuntime) executeSingleSubscribe(
	ctx context.Context,
	sess *tgInteractSession,
	media domain.MediaInfo,
	season int,
	explicitSpecial bool,
	bestVersion bool,
	from *notify.TelegramUser,
) (*notify.CallbackResponse, error) {
	if rt.deps.SubscribeChain == nil {
		return &notify.CallbackResponse{ToastText: "订阅引擎未就绪", ShowAlert: true}, nil
	}
	if media.TMDBID <= 0 {
		return &notify.CallbackResponse{ToastText: "缺少有效的 TMDB ID，无法创建订阅", ShowAlert: true}, nil
	}

	var (
		token       string
		userID      int64
		ver         uint64
		hasSession  bool
		keepSession = true
	)
	if sess != nil {
		rt.sessionMu.Lock()
		token = sess.token
		userID = sess.userID
		ver = sess.version
		cur, ok := rt.isSessionCurrentLocked(token, userID, ver)
		if !ok {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
		}
		if cur.submitting {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "正在提交中，请稍候", ShowAlert: true}, nil
		}
		cur.submitting = true
		hasSession = true
		rt.sessionMu.Unlock()
		defer func() {
			if !hasSession || !keepSession {
				return
			}
			rt.sessionMu.Lock()
			if cur, ok := rt.sessions[token]; ok && cur != nil && cur.version == ver {
				cur.submitting = false
			}
			rt.sessionMu.Unlock()
		}()
	}

	detail := rt.enrichMediaDetailForSubscribe(ctx, media)
	rec := &chain.SubscribeRecord{
		Name:        detail.Title,
		Year:        detail.Year,
		Type:        detail.Type,
		TMDBID:      detail.TMDBID,
		IMDBID:      detail.IMDBID,
		Season:      season,
		BestVersion: bestVersion,
		Poster:      detail.PosterPath,
		Backdrop:    detail.BackdropPath,
		Description: detail.Overview,
		Vote:        detail.VoteAverage,
		State:       "N",
		Username:    rt.resolveSubscribeUsername(from),
	}
	if detail.Type == domain.MediaTypeTV && season == 0 && explicitSpecial {
		rec.Note = map[string]any{"explicit_season_zero": true}
	}
	subID, err := rt.deps.SubscribeChain.AddSubscribe(ctx, rec, rt.isAdmin(from), true)
	if err != nil {
		return &notify.CallbackResponse{ToastText: "添加订阅失败: " + truncateRunes(err.Error(), 60), ShowAlert: true}, nil
	}

	seasonDesc := ""
	if detail.Type == domain.MediaTypeTV {
		seasonDesc = fmt.Sprintf(" S%02d", season)
	}
	cleanTitle := html.UnescapeString(detail.Title)
	cardTitle := "订阅添加成功"
	modePart := ""
	typeCell := fmt.Sprintf("<code>%s</code> · <code>TMDB #%d</code>", html.EscapeString(string(detail.Type)), detail.TMDBID)
	toastText := fmt.Sprintf("已添加订阅：%s%s (#%d)", truncateRunes(detail.Title, 16), seasonDesc, subID)
	if bestVersion {
		cardTitle = "订阅添加成功（洗版）"
		modePart = " · 洗版"
		typeCell = fmt.Sprintf("<code>%s · 洗版</code> · <code>TMDB #%d</code>", html.EscapeString(string(detail.Type)), detail.TMDBID)
		toastText = fmt.Sprintf("已添加洗版订阅：%s%s (#%d)", truncateRunes(detail.Title, 14), seasonDesc, subID)
	}
	plain := fmt.Sprintf("片名：%s%s\n类型：%s%s · TMDB #%d\n订阅编号：#%d\n\n已加入订阅队列并触发首次搜索。", cleanTitle, seasonDesc, detail.Type, modePart, detail.TMDBID, subID)
	rich := buildSimpleRichCard(
		cardTitle,
		[][2]string{
			{"片名", "<b>" + html.EscapeString(cleanTitle+seasonDesc) + "</b>"},
			{"类型", typeCell},
			{"订阅编号", fmt.Sprintf("<code>#%d</code>", subID)},
		},
		[]string{"已加入订阅队列并触发首次搜索。"},
		"",
	)
	btnRow := []domain.ActionButton{
		{Text: "查看订阅", CallbackData: "tg_nav:sub"},
	}
	if detail.Type == domain.MediaTypeTV && hasSession {
		// 剧集保留「更换季」入口（尤其在显式带季号直达创建后便于改订其他季），defer 自动复位 submitting=false
		btnRow = append(btnRow, domain.ActionButton{
			Text:         "更换季",
			CallbackData: fmt.Sprintf("tg_act:%s:cs", token),
		})
	} else if hasSession {
		// 电影单次订阅成功后清理会话
		keepSession = false
		rt.sessionMu.Lock()
		rt.deleteSessionLocked(token, true)
		rt.sessionMu.Unlock()
	}
	return &notify.CallbackResponse{
		ToastText:       toastText,
		UpdateCard:      true,
		UpdatedTitle:    cardTitle,
		UpdatedText:     plain,
		UpdatedRichHTML: rich,
		Buttons:         [][]domain.ActionButton{btnRow},
	}, nil
}

func (rt *tgBotRuntime) executeAllSeasonsSubscribe(
	ctx context.Context,
	sess *tgInteractSession,
	from *notify.TelegramUser,
) (*notify.CallbackResponse, error) {
	if rt.deps.SubscribeChain == nil {
		return &notify.CallbackResponse{ToastText: "订阅引擎未就绪", ShowAlert: true}, nil
	}
	if sess == nil {
		return &notify.CallbackResponse{ToastText: "剧集信息缺失，请重新搜索", ShowAlert: true}, nil
	}
	rt.sessionMu.Lock()
	token := sess.token
	userID := sess.userID
	ver := sess.version
	cur, ok := rt.isSessionCurrentLocked(token, userID, ver)
	if !ok {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
	}
	if cur.submitting {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "正在提交中，请稍候", ShowAlert: true}, nil
	}
	if cur.selectedMedia == nil || cur.selectedMedia.TMDBID <= 0 {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "剧集信息缺失，请重新搜索", ShowAlert: true}, nil
	}
	if cur.chosenMode != tgIntentSubscribe && cur.chosenMode != tgIntentResubscribe {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "仅订阅或洗版模式支持全部季订阅", ShowAlert: true}, nil
	}
	cur.submitting = true
	bestVersion := cur.chosenMode == tgIntentResubscribe
	baseMedia := *cur.selectedMedia
	regularSeasons := append([]int(nil), cur.regularSeasons...)
	rt.sessionMu.Unlock()

	deleted := false
	defer func() {
		if deleted {
			return
		}
		rt.sessionMu.Lock()
		if cur, ok := rt.sessions[token]; ok && cur != nil && cur.version == ver {
			cur.submitting = false
		}
		rt.sessionMu.Unlock()
	}()

	detail := rt.enrichMediaDetailForSubscribe(ctx, baseMedia)
	username := rt.resolveSubscribeUsername(from)
	isAdmin := rt.isAdmin(from)

	var (
		addedSeasons   []string
		skippedSeasons []string
		failedDetails  []string
	)
	for _, seasonNum := range regularSeasons {
		if seasonNum < 1 {
			continue
		}
		rec := &chain.SubscribeRecord{
			Name:        detail.Title,
			Year:        detail.Year,
			Type:        domain.MediaTypeTV,
			TMDBID:      detail.TMDBID,
			IMDBID:      detail.IMDBID,
			Season:      seasonNum,
			BestVersion: bestVersion,
			Poster:      detail.PosterPath,
			Backdrop:    detail.BackdropPath,
			Description: detail.Overview,
			Vote:        detail.VoteAverage,
			State:       "N",
			Username:    username,
		}
		subID, err := rt.deps.SubscribeChain.AddSubscribe(ctx, rec, isAdmin, true)
		if err == nil {
			addedSeasons = append(addedSeasons, fmt.Sprintf("S%02d(#%d)", seasonNum, subID))
			continue
		}
		if strings.Contains(err.Error(), "已存在订阅") {
			skippedSeasons = append(skippedSeasons, fmt.Sprintf("S%02d", seasonNum))
			continue
		}
		failedDetails = append(failedDetails, fmt.Sprintf("S%02d: %s", seasonNum, truncateRunes(err.Error(), 36)))
	}

	addedCnt := len(addedSeasons)
	skippedCnt := len(skippedSeasons)
	failedCnt := len(failedDetails)

	cardTitle := "全部季订阅完成"
	if bestVersion {
		cardTitle = "全部季洗版订阅完成"
	}
	summaryLine := fmt.Sprintf("新增 %d 条 / 已存在跳过 %d 条 / 失败 %d 条", addedCnt, skippedCnt, failedCnt)
	cleanTitle := html.UnescapeString(detail.Title)

	lines := []string{
		fmt.Sprintf("剧集：%s · TMDB #%d", cleanTitle, detail.TMDBID),
		"汇总：" + summaryLine,
	}
	var paragraphs []string
	if addedCnt > 0 {
		s := "新增：" + strings.Join(addedSeasons, "、")
		lines = append(lines, s)
		paragraphs = append(paragraphs, html.EscapeString(s))
	}
	if skippedCnt > 0 {
		s := "已存在跳过：" + strings.Join(skippedSeasons, "、")
		lines = append(lines, s)
		paragraphs = append(paragraphs, html.EscapeString(s))
	}
	if failedCnt > 0 {
		s := "失败：" + strings.Join(failedDetails, "；")
		lines = append(lines, s)
		paragraphs = append(paragraphs, html.EscapeString(s))
	}
	kvRows := [][2]string{
		{"剧集", "<b>" + html.EscapeString(cleanTitle) + "</b>"},
		{"汇总", "<code>" + html.EscapeString(summaryLine) + "</code>"},
	}
	rich := buildSimpleRichCard(cardTitle, kvRows, paragraphs, "")

	deleted = true
	rt.sessionMu.Lock()
	rt.deleteSessionLocked(token, true)
	rt.sessionMu.Unlock()

	return &notify.CallbackResponse{
		ToastText:       summaryLine,
		ShowAlert:       failedCnt > 0 && addedCnt == 0,
		UpdateCard:      true,
		UpdatedTitle:    cardTitle,
		UpdatedText:     strings.Join(lines, "\n"),
		UpdatedRichHTML: rich,
		Buttons: [][]domain.ActionButton{
			{{Text: "查看订阅", CallbackData: "tg_nav:sub"}},
		},
	}, nil
}

func (rt *tgBotRuntime) buildSiteSearchParams(ctx context.Context, media *domain.MediaInfo, hasSeason bool, season int, episode int) chain.SearchChainParams {
	var siteIDs []int64
	if defSites := loadDefaultIndexerSiteIDsFromDB(ctx, rt.deps.DB); len(defSites) > 0 {
		if rt.deps.SiteChain == nil || rt.deps.SiteChain.HasAnyActiveSite(ctx, defSites) {
			siteIDs = defSites
		}
	}

	var mtype domain.MediaType
	var mediaCat string
	var epGroup string
	var kws []string
	var targetMedia *domain.MediaInfo
	if media != nil {
		cp := *media
		targetMedia = &cp
		mtype = cp.Type
		mediaCat = strings.TrimSpace(cp.Category)
		if mediaCat == "" && rt.deps.CategoryMatcher != nil {
			mediaCat = strings.TrimSpace(rt.deps.CategoryMatcher.MatchMediaInfo(&cp))
			cp.Category = mediaCat
		}
		epGroup = strings.TrimSpace(cp.EpisodeGroup)
		if strings.TrimSpace(cp.Title) != "" {
			kws = append(kws, strings.TrimSpace(cp.Title))
		}
	}

	var seasonPtr *int
	var episodePtr *int
	if mtype == domain.MediaTypeTV && hasSeason && season >= 0 {
		s := season
		seasonPtr = &s
		if episode > 0 {
			ep := episode
			episodePtr = &ep
		}
	}

	var remapHook domain.EpisodeRemapHookInvoker
	if rt.deps.PluginMgr != nil {
		remapHook = rt.deps.PluginMgr
	}

	return chain.SearchChainParams{
		Keywords:         kws,
		Media:            targetMedia,
		MediaType:        mtype,
		MediaCategory:    mediaCat,
		Season:           seasonPtr,
		Episode:          episodePtr,
		SiteIDs:          siteIDs,
		DisableFilter:    false,
		EpisodeGroup:     epGroup,
		EpisodeRemapHook: remapHook,
	}
}

func (rt *tgBotRuntime) startAsyncTorrentSearch(
	ctx context.Context,
	sess *tgInteractSession,
	cb *notify.TelegramCallbackQuery,
) (*notify.CallbackResponse, error) {
	if rt.deps.SearchChain == nil {
		return &notify.CallbackResponse{ToastText: "站点搜索引擎未就绪，请先检查站点配置", ShowAlert: true}, nil
	}

	rt.sessionMu.Lock()
	if sess == nil {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "交互会话已失效", ShowAlert: true}, nil
	}
	var mediaCopy *domain.MediaInfo
	if sess.selectedMedia != nil {
		cp := *sess.selectedMedia
		mediaCopy = &cp
	}
	hasChosenSeason := sess.hasChosenSeason
	selectedSeason := sess.selectedSeason
	selectedEpisode := 0
	if sess.hintEpisode > 0 && hasChosenSeason && selectedSeason == sess.hintSeason {
		selectedEpisode = sess.hintEpisode
	}
	userID := sess.userID
	token := sess.token
	ver := sess.version
	chatID := sess.chatID
	msgID := sess.messageID
	rt.sessionMu.Unlock()

	// 对齐 Server.buildSearchParams -> resolveSearchMedia：若媒体详情尚未补全 IMDBID / EnTitle / Category，短超时补刮一次元数据
	if mediaCopy != nil && mediaCopy.TMDBID > 0 && rt.deps.Metadata != nil &&
		(strings.TrimSpace(mediaCopy.IMDBID) == "" || strings.TrimSpace(mediaCopy.OriginalTitle) == "") {
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if scraped, err := rt.deps.Metadata.Scrape(dctx, metadata.ScrapeQuery{
			TMDBID:      mediaCopy.TMDBID,
			MediaType:   mediaCopy.Type,
			Title:       mediaCopy.Title,
			Year:        mediaCopy.Year,
			Lightweight: true,
		}); err == nil && scraped != nil && scraped.Media != nil {
			merged := *scraped.Media
			if strings.TrimSpace(merged.Title) == "" {
				merged.Title = mediaCopy.Title
			}
			if strings.TrimSpace(merged.Year) == "" {
				merged.Year = mediaCopy.Year
			}
			if merged.TMDBID <= 0 {
				merged.TMDBID = mediaCopy.TMDBID
			}
			if merged.Type == "" || merged.Type == domain.MediaTypeUnknown {
				merged.Type = mediaCopy.Type
			}
			mediaCopy = &merged
			rt.sessionMu.Lock()
			if cur, ok := rt.isSessionCurrentLocked(token, userID, ver); ok {
				cp2 := merged
				cur.selectedMedia = &cp2
			}
			rt.sessionMu.Unlock()
		}
		cancel()
	}

	params := rt.buildSiteSearchParams(ctx, mediaCopy, hasChosenSeason, selectedSeason, selectedEpisode)
	if blocked, _, msg := checkSiteAuthBlockedForSearch(ctx, rt.deps.SiteChain, rt.deps.SiteAuth, params.SiteIDs); blocked {
		return &notify.CallbackResponse{ToastText: truncateRunes(msg, 120), ShowAlert: true}, nil
	}

	if cb != nil && cb.Message != nil {
		chatID = strconv.FormatInt(cb.Message.Chat.ID, 10)
		msgID = strconv.FormatInt(cb.Message.MessageID, 10)
	}

	// 单用户并发搜种上限保护，并在解锁元数据/站点 I/O 后重新校验会话有效性，防止用户取消/新搜后触发幽灵搜种
	rt.sessionMu.Lock()
	cur, ok := rt.isSessionCurrentLocked(token, userID, ver)
	if !ok {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
	}
	if rt.userSearching == nil {
		rt.userSearching = make(map[int64]int)
	}
	if rt.userSearching[userID] >= tgInteractMaxUserSearches {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "已有站点搜种任务正在进行，请稍候完成后再试", ShowAlert: true}, nil
	}
	rt.userSearching[userID]++
	cur.searching = true
	cur.stage = tgStageTorrent
	cur.torrents = nil
	cur.torrentPage = 1
	cur.selectedTorIdx = -1
	cur.chatID = chatID
	if msgID != "" {
		cur.messageID = msgID
	}
	cur.expiresAt = rt.now().Add(tgInteractSessionTTL)
	mediaLabel := formatSessionMediaLabel(cur)
	rt.sessionMu.Unlock()

	timeout := rt.interactSearchTimeout()
	go func() {
		defer func() {
			rt.sessionMu.Lock()
			if rt.userSearching[userID] > 0 {
				rt.userSearching[userID]--
			}
			if cur, ok := rt.sessions[token]; ok && cur != nil {
				cur.searching = false
			}
			rt.sessionMu.Unlock()
		}()

		sctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		items, err := rt.deps.SearchChain.SearchStream(sctx, params, nil)

		rt.sessionMu.Lock()
		cur, exists := rt.sessions[token]
		now := rt.now()
		stale := !exists || cur == nil || now.After(cur.expiresAt) || (userID != 0 && rt.userLatestVer[userID] != ver)
		if stale {
			rt.sessionMu.Unlock()
			return
		}
		cur.searching = false
		cur.expiresAt = now.Add(tgInteractSessionTTL)
		var view tgBotView
		if err != nil {
			view = rt.buildTorrentSearchErrorView(cur, err)
		} else {
			cur.torrents = filterTorrentsForHintEpisode(filterValidTelegramTorrents(items), selectedEpisode)
			cur.stage = tgStageTorrent
			cur.torrentPage = 1
			view = rt.buildTorrentListView(cur)
		}
		editChatID := cur.chatID
		editMsgID := cur.messageID
		rt.sessionMu.Unlock()

		rt.editCardAsync(editChatID, editMsgID, view)
	}()

	waitTitle := "⏳ 正在搜索站点资源…"
	waitText := fmt.Sprintf("正在为「%s」聚合检索已启用站点资源，请稍候（最长约 %d 秒）…", mediaLabel, int(timeout.Seconds()))
	waitView := tgBotView{
		Title: waitTitle,
		Text:  waitText,
		RichHTML: buildSimpleRichCard(
			waitTitle,
			[][2]string{
				{"目标", "<b>" + html.EscapeString(mediaLabel) + "</b>"},
				{"状态", "正在聚合检索站点资源…"},
			},
			[]string{"完成后将自动刷新本卡片展示候选种子。"},
			"",
		),
		Buttons: [][]domain.ActionButton{
			{{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", token)}},
		},
	}
	return waitView.toCallbackResponse("正在搜索站点资源…"), nil
}

func (rt *tgBotRuntime) editCardAsync(chatID, msgID string, view tgBotView) {
	cli := rt.client()
	if cli == nil || strings.TrimSpace(chatID) == "" {
		return
	}
	ectx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if strings.TrimSpace(msgID) != "" {
		if err := cli.Edit(ectx, domain.NotificationMessage{
			Channel:   cli.Name(),
			UserID:    chatID,
			MessageID: msgID,
			Title:     view.Title,
			Text:      view.Text,
			RichHTML:  view.RichHTML,
			Buttons:   view.Buttons,
		}); err == nil {
			return
		}
	}
	_, _ = cli.Send(ectx, domain.NotificationMessage{
		Channel:  cli.Name(),
		UserID:   chatID,
		Title:    view.Title,
		Text:     view.Text,
		RichHTML: view.RichHTML,
		Buttons:  view.Buttons,
	})
}

func filterValidTelegramTorrents(items []indexer.SearchResultItem) []indexer.SearchResultItem {
	out := make([]indexer.SearchResultItem, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.Torrent.Enclosure) == "" {
			continue
		}
		if it.Decision != nil && !it.Decision.Passed {
			continue
		}
		out = append(out, it)
	}
	return out
}

func torrentCoversEpisode(item indexer.SearchResultItem, ep int) (direct bool, pack bool) {
	if ep <= 0 || item.Parsed == nil {
		return false, false
	}
	p := item.Parsed
	if len(p.EpisodeList) > 0 {
		for _, e := range p.EpisodeList {
			if e == ep {
				return true, false
			}
		}
		return false, false
	}
	if p.BeginEpisode != nil {
		end := *p.BeginEpisode
		if p.EndEpisode != nil && *p.EndEpisode >= end {
			end = *p.EndEpisode
		}
		return ep >= *p.BeginEpisode && ep <= end, false
	}
	if p.BeginSeason != nil {
		return false, true
	}
	return false, false
}

func filterTorrentsForHintEpisode(items []indexer.SearchResultItem, ep int) []indexer.SearchResultItem {
	if ep <= 0 || len(items) == 0 {
		return items
	}
	var directHits, packHits []indexer.SearchResultItem
	for _, it := range items {
		direct, pack := torrentCoversEpisode(it, ep)
		if direct {
			directHits = append(directHits, it)
		} else if pack {
			packHits = append(packHits, it)
		}
	}
	if len(directHits) == 0 && len(packHits) == 0 {
		return items
	}
	out := make([]indexer.SearchResultItem, 0, len(directHits)+len(packHits))
	out = append(out, directHits...)
	out = append(out, packHits...)
	return out
}

func formatSessionMediaLabel(sess *tgInteractSession) string {
	if sess == nil {
		return ""
	}
	title := sess.query
	year := ""
	isTV := false
	if sess.selectedMedia != nil {
		if strings.TrimSpace(sess.selectedMedia.Title) != "" {
			title = strings.TrimSpace(sess.selectedMedia.Title)
		}
		year = strings.TrimSpace(sess.selectedMedia.Year)
		isTV = sess.selectedMedia.Type == domain.MediaTypeTV
	}
	var sb strings.Builder
	sb.WriteString(title)
	if year != "" {
		sb.WriteString(" (")
		sb.WriteString(year)
		sb.WriteString(")")
	}
	if isTV && sess.hasChosenSeason {
		if sess.chosenMode == tgIntentDownload && sess.hintEpisode > 0 && sess.selectedSeason == sess.hintSeason {
			sb.WriteString(fmt.Sprintf(" S%02dE%02d", sess.selectedSeason, sess.hintEpisode))
		} else {
			sb.WriteString(fmt.Sprintf(" S%02d", sess.selectedSeason))
		}
	}
	return sb.String()
}

func isSeasonPackTorrent(item indexer.SearchResultItem, mediaType domain.MediaType) bool {
	if mediaType != domain.MediaTypeTV {
		return false
	}
	if item.Parsed != nil {
		hasEpisode := item.Parsed.BeginEpisode != nil || len(item.Parsed.EpisodeList) > 0
		if !hasEpisode && (item.Parsed.BeginSeason != nil || item.Parsed.TotalSeason > 0) {
			return true
		}
	}
	combined := strings.ToLower(item.Torrent.Title + " " + item.Torrent.Description)
	for _, kw := range []string{"complete", "全集", "全季", "合集", "season pack"} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func formatTorrentSpecShort(item indexer.SearchResultItem) string {
	if item.Parsed != nil {
		if spec := strings.TrimSpace(domain.FormatResourceTerm(item.Parsed)); spec != "" {
			return truncateRunes(spec, 24)
		}
	}
	return "-"
}

func (rt *tgBotRuntime) buildTorrentSearchErrorView(sess *tgInteractSession, err error) tgBotView {
	label := formatSessionMediaLabel(sess)
	msg := fmt.Sprintf("搜索「%s」站点资源失败：%s", label, err.Error())
	var navRow []domain.ActionButton
	if sess.selectedMedia != nil && sess.selectedMedia.Type == domain.MediaTypeTV {
		navRow = append(navRow, domain.ActionButton{Text: "更换季", CallbackData: fmt.Sprintf("tg_act:%s:cs", sess.token)})
	}
	navRow = append(navRow,
		domain.ActionButton{Text: "‹ 返回搜索", CallbackData: fmt.Sprintf("tg_act:%s:bm", sess.token)},
		domain.ActionButton{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", sess.token)},
	)
	return tgBotView{
		Title:    "⚠️ 站点搜种失败",
		Text:     msg,
		RichHTML: buildSimpleRichCard("⚠️ 站点搜种失败", [][2]string{{"目标", html.EscapeString(label)}}, []string{html.EscapeString(err.Error())}, ""),
		Buttons:  [][]domain.ActionButton{navRow},
	}
}

func (rt *tgBotRuntime) buildTorrentListView(sess *tgInteractSession) tgBotView {
	label := formatSessionMediaLabel(sess)
	total := len(sess.torrents)
	isTV := sess.selectedMedia != nil && sess.selectedMedia.Type == domain.MediaTypeTV

	if total == 0 {
		msg := fmt.Sprintf("未在已启用站点找到「%s」的可用种子资源。", label)
		var navRow []domain.ActionButton
		if isTV {
			navRow = append(navRow, domain.ActionButton{Text: "更换季", CallbackData: fmt.Sprintf("tg_act:%s:cs", sess.token)})
		}
		navRow = append(navRow,
			domain.ActionButton{Text: "‹ 返回搜索", CallbackData: fmt.Sprintf("tg_act:%s:bm", sess.token)},
			domain.ActionButton{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", sess.token)},
		)
		return tgBotView{
			Title:    "未找到可用种子",
			Text:     msg,
			RichHTML: buildSimpleRichCard("未找到可用种子", [][2]string{{"目标", html.EscapeString(label)}}, []string{html.EscapeString(msg)}, ""),
			Buttons:  [][]domain.ActionButton{navRow},
		}
	}

	totalPages := (total + tgInteractTorrentPageSize - 1) / tgInteractTorrentPageSize
	page := sess.torrentPage
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	sess.torrentPage = page

	start := (page - 1) * tgInteractTorrentPageSize
	end := start + tgInteractTorrentPageSize
	if end > total {
		end = total
	}

	mediaType := domain.MediaTypeUnknown
	if sess.selectedMedia != nil {
		mediaType = sess.selectedMedia.Type
	}

	lines := []string{
		fmt.Sprintf("目标：%s（共 %d 个种子 · 第 %d/%d 页）", label, total, page, totalPages),
		"点击序号选择种子进入下载确认（一次性下载，不创建订阅）：",
		"",
	}
	var rich strings.Builder
	rich.WriteString(fmt.Sprintf("<p><b>选择种子</b> · %s（%d 条 · %d/%d 页）</p>\n<table bordered striped compact>\n",
		html.EscapeString(label), total, page, totalPages))

	pickRow := make([]domain.ActionButton, 0, end-start)
	for i := start; i < end; i++ {
		item := sess.torrents[i]
		tor := item.Torrent
		seq := i + 1
		site := strings.TrimSpace(tor.SiteName)
		if site == "" {
			site = "未知站点"
		}
		spec := formatTorrentSpecShort(item)
		sizeStr := formatBytesHuman(tor.Size)
		seederStr := fmt.Sprintf("↑%d", tor.Seeders)
		packTag := ""
		if isSeasonPackTorrent(item, mediaType) {
			packTag = " [整季]"
		}
		promoTag := ""
		if fl := strings.TrimSpace(tor.Freeleech); fl != "" && !strings.EqualFold(fl, "普通") && fl != "1" {
			promoTag = " · " + fl
		}
		// 严格不输出任何 enclosure/magnet/passkey
		lines = append(lines, fmt.Sprintf("%d. %s%s\n   [%s] %s · %s · %s%s",
			seq,
			truncateRunes(tor.Title, 44),
			packTag,
			site,
			spec,
			sizeStr,
			seederStr,
			promoTag,
		))
		richTitle := html.EscapeString(truncateRunes(tor.Title, 24))
		if packTag != "" {
			richTitle += " <b>[整季]</b>"
		}
		metaCell := fmt.Sprintf("%s · %s · %s", html.EscapeString(site), html.EscapeString(spec), html.EscapeString(sizeStr))
		rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td>%s</td><td><code>%s</code></td><td><code>%s</code></td></tr>\n",
			seq, richTitle, metaCell, html.EscapeString(seederStr)))

		pickRow = append(pickRow, domain.ActionButton{
			Text:         strconv.Itoa(seq),
			CallbackData: fmt.Sprintf("tg_act:%s:t:%d", sess.token, i),
		})
	}
	rich.WriteString("</table>")

	var buttons [][]domain.ActionButton
	buttons = append(buttons, pickRow)

	if totalPages > 1 {
		var pageRow []domain.ActionButton
		if page > 1 {
			pageRow = append(pageRow, domain.ActionButton{
				Text:         "‹ 上一页",
				CallbackData: fmt.Sprintf("tg_act:%s:tp:%d", sess.token, page-1),
			})
		}
		if page < totalPages {
			pageRow = append(pageRow, domain.ActionButton{
				Text:         "下一页 ›",
				CallbackData: fmt.Sprintf("tg_act:%s:tp:%d", sess.token, page+1),
			})
		}
		if len(pageRow) > 0 {
			buttons = append(buttons, pageRow)
		}
	}

	var navRow []domain.ActionButton
	if isTV {
		navRow = append(navRow, domain.ActionButton{
			Text:         "更换季",
			CallbackData: fmt.Sprintf("tg_act:%s:cs", sess.token),
		})
	}
	navRow = append(navRow,
		domain.ActionButton{Text: "‹ 返回搜索", CallbackData: fmt.Sprintf("tg_act:%s:bm", sess.token)},
		domain.ActionButton{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", sess.token)},
	)
	buttons = append(buttons, navRow)

	return tgBotView{
		Title:    fmt.Sprintf("选择下载种子（%d）", total),
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  buttons,
	}
}

func (rt *tgBotRuntime) computeTelegramDownloadTargets(ctx context.Context, selectedMedia *domain.MediaInfo, item indexer.SearchResultItem) tgDownloadTargetsSnapshot {
	var dlNames []string
	autoDL := "系统默认"
	if rt.deps.Downloader != nil {
		dlNames = rt.deps.Downloader.ListNames()
		sort.Strings(dlNames)
		siteDL := strings.TrimSpace(item.Torrent.SiteDownloader)
		if resolved, _, err := rt.deps.Downloader.ResolveTargetStrict("", siteDL, item.Torrent.SitePublic); err == nil && resolved != "" {
			autoDL = resolved
		} else if def := rt.deps.Downloader.DefaultName(); def != "" {
			autoDL = def
		}
	}

	var dirOpts []tgDownloadDirOption
	seenPath := make(map[string]struct{})
	if rt.deps.DB != nil {
		rules := loadDirectoriesConfig(ctx, rt.deps.DB)
		for _, raw := range rules {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if en, exists := m["enabled"]; exists {
				if b, isB := en.(bool); isB && !b {
					continue
				}
			}
			monitorType, _ := m["monitor_type"].(string)
			if !domain.IsDownloaderMonitorType(monitorType) {
				continue
			}
			dlPath, _ := m["download_path"].(string)
			if strings.TrimSpace(dlPath) == "" {
				dlPath, _ = m["dir_src_path"].(string)
			}
			dlPath = strings.TrimSpace(dlPath)
			if dlPath == "" {
				continue
			}
			cleanPath := stripLocalStoragePrefix(dlPath)
			if _, dup := seenPath[cleanPath]; dup {
				continue
			}
			seenPath[cleanPath] = struct{}{}
			label, _ := m["name"].(string)
			label = strings.TrimSpace(label)
			if label == "" {
				label = filepath.Base(cleanPath)
			}
			if label == "" || label == "." || label == "/" {
				label = cleanPath
			}
			dirOpts = append(dirOpts, tgDownloadDirOption{
				Label: truncateRunes(label, 14),
				Path:  cleanPath,
			})
			if len(dirOpts) >= 8 {
				break
			}
		}
	}
	autoDir := "下载器默认"
	if rt.deps.DB != nil && selectedMedia != nil {
		mCat := strings.TrimSpace(selectedMedia.Category)
		if mCat == "" && rt.deps.CategoryMatcher != nil {
			mCat = strings.TrimSpace(rt.deps.CategoryMatcher.MatchMediaInfo(selectedMedia))
		}
		if resolvedDir := stripLocalStoragePrefix(resolveDownloadPathFromDirectories(ctx, rt.deps.DB, string(selectedMedia.Type), mCat)); resolvedDir != "" {
			autoDir = resolvedDir
		}
	}
	return tgDownloadTargetsSnapshot{
		downloaderOptions: dlNames,
		dirOptions:        dirOpts,
		autoDLHint:        autoDL,
		autoDirHint:       autoDir,
	}
}

func (rt *tgBotRuntime) buildDownloadConfirmView(sess *tgInteractSession) tgBotView {
	if sess == nil || sess.selectedTorIdx < 0 || sess.selectedTorIdx >= len(sess.torrents) {
		return tgBotView{Title: "确认下载", Text: "种子选项不可用，请重新选择。"}
	}
	item := sess.torrents[sess.selectedTorIdx]
	tor := item.Torrent
	label := formatSessionMediaLabel(sess)
	site := strings.TrimSpace(tor.SiteName)
	if site == "" {
		site = "未知站点"
	}
	spec := formatTorrentSpecShort(item)
	sizeStr := formatBytesHuman(tor.Size)

	dlDisplay := fmt.Sprintf("自动（%s）", sess.autoDLHint)
	if sess.selectedDLIdx >= 0 && sess.selectedDLIdx < len(sess.downloaderOptions) {
		dlDisplay = sess.downloaderOptions[sess.selectedDLIdx]
	}
	dirDisplay := fmt.Sprintf("自动（%s）", sess.autoDirHint)
	if sess.selectedDirIdx >= 0 && sess.selectedDirIdx < len(sess.dirOptions) {
		opt := sess.dirOptions[sess.selectedDirIdx]
		dirDisplay = fmt.Sprintf("%s (%s)", opt.Label, opt.Path)
	}

	cardTitle := "确认一次性下载"
	lines := []string{
		fmt.Sprintf("影视：%s", label),
		fmt.Sprintf("种子：%s", truncateRunes(tor.Title, 64)),
		fmt.Sprintf("信息：[%s] %s · %s · ↑%d", site, spec, sizeStr, tor.Seeders),
		fmt.Sprintf("下载器：%s", dlDisplay),
		fmt.Sprintf("保存目录：%s", dirDisplay),
		"",
		"确认后将直接推送至下载器（不会创建订阅）。",
	}
	kvRows := [][2]string{
		{"影视", "<b>" + html.EscapeString(label) + "</b>"},
		{"站点", "<code>" + html.EscapeString(site) + "</code>"},
		{"规格", "<code>" + html.EscapeString(spec) + "</code>"},
		{"体积", fmt.Sprintf("<code>%s</code> · <code>↑%d</code>", html.EscapeString(sizeStr), tor.Seeders)},
		{"下载器", "<b>" + html.EscapeString(dlDisplay) + "</b>"},
		{"目录", "<code>" + html.EscapeString(dirDisplay) + "</code>"},
	}
	rich := buildSimpleRichCard(
		cardTitle,
		kvRows,
		[]string{
			"<b>" + html.EscapeString(truncateRunes(tor.Title, 64)) + "</b>",
			"<i>确认后直接推送至下载器，不会自动创建订阅。</i>",
		},
		"",
	)

	var buttons [][]domain.ActionButton
	buttons = append(buttons, []domain.ActionButton{
		{Text: "✅ 确认下载", CallbackData: fmt.Sprintf("tg_act:%s:go", sess.token), Style: "primary"},
	})

	if len(sess.downloaderOptions) > 0 {
		dlBtns := make([]domain.ActionButton, 0, 1+len(sess.downloaderOptions))
		autoLabel := "下载器: 自动"
		if sess.selectedDLIdx == -1 {
			autoLabel = "✓ " + autoLabel
		}
		dlBtns = append(dlBtns, domain.ActionButton{
			Text:         autoLabel,
			CallbackData: fmt.Sprintf("tg_act:%s:dl:-1", sess.token),
		})
		for idx, name := range sess.downloaderOptions {
			btnText := truncateRunes(name, 14)
			if sess.selectedDLIdx == idx {
				btnText = "✓ " + btnText
			}
			dlBtns = append(dlBtns, domain.ActionButton{
				Text:         btnText,
				CallbackData: fmt.Sprintf("tg_act:%s:dl:%d", sess.token, idx),
			})
		}
		for i := 0; i < len(dlBtns); i += 3 {
			end := i + 3
			if end > len(dlBtns) {
				end = len(dlBtns)
			}
			buttons = append(buttons, dlBtns[i:end])
		}
	}

	if len(sess.dirOptions) > 0 {
		dirBtns := make([]domain.ActionButton, 0, 1+len(sess.dirOptions))
		autoDirLabel := "目录: 自动"
		if sess.selectedDirIdx == -1 {
			autoDirLabel = "✓ " + autoDirLabel
		}
		dirBtns = append(dirBtns, domain.ActionButton{
			Text:         autoDirLabel,
			CallbackData: fmt.Sprintf("tg_act:%s:dir:-1", sess.token),
		})
		for idx, opt := range sess.dirOptions {
			btnText := opt.Label
			if sess.selectedDirIdx == idx {
				btnText = "✓ " + btnText
			}
			dirBtns = append(dirBtns, domain.ActionButton{
				Text:         btnText,
				CallbackData: fmt.Sprintf("tg_act:%s:dir:%d", sess.token, idx),
			})
		}
		for i := 0; i < len(dirBtns); i += 3 {
			end := i + 3
			if end > len(dirBtns) {
				end = len(dirBtns)
			}
			buttons = append(buttons, dirBtns[i:end])
		}
	}

	buttons = append(buttons, []domain.ActionButton{
		{Text: "‹ 返回种子", CallbackData: fmt.Sprintf("tg_act:%s:bt", sess.token)},
		{Text: "取消", CallbackData: fmt.Sprintf("tg_act:%s:x", sess.token)},
	})

	return tgBotView{
		Title:    cardTitle,
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich,
		Buttons:  buttons,
	}
}

func (rt *tgBotRuntime) executeTelegramDownload(
	ctx context.Context,
	sess *tgInteractSession,
	from *notify.TelegramUser,
) (*notify.CallbackResponse, error) {
	if rt.deps.SubmitDownload == nil {
		return &notify.CallbackResponse{ToastText: "下载提交服务未就绪", ShowAlert: true}, nil
	}
	if sess == nil {
		return &notify.CallbackResponse{ToastText: "种子选项无效或已失效", ShowAlert: true}, nil
	}
	rt.sessionMu.Lock()
	token := sess.token
	userID := sess.userID
	ver := sess.version
	cur, ok := rt.isSessionCurrentLocked(token, userID, ver)
	if !ok {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
	}
	if cur.submitting {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "正在提交中，请稍候", ShowAlert: true}, nil
	}
	if cur.selectedTorIdx < 0 || cur.selectedTorIdx >= len(cur.torrents) {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "种子选项无效或已失效", ShowAlert: true}, nil
	}
	if cur.selectedDLIdx < -1 || cur.selectedDLIdx >= len(cur.downloaderOptions) {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "下载器索引越界，已拒绝", ShowAlert: true}, nil
	}
	if cur.selectedDirIdx < -1 || cur.selectedDirIdx >= len(cur.dirOptions) {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "下载目录索引越界，已拒绝", ShowAlert: true}, nil
	}
	cur.submitting = true

	item := cur.torrents[cur.selectedTorIdx]
	dlName := ""
	if cur.selectedDLIdx >= 0 {
		dlName = cur.downloaderOptions[cur.selectedDLIdx]
	}
	savePath := ""
	if cur.selectedDirIdx >= 0 {
		savePath = cur.dirOptions[cur.selectedDirIdx].Path
	}
	var media *domain.MediaInfo
	if cur.selectedMedia != nil {
		cp := *cur.selectedMedia
		media = &cp
	} else if item.Media != nil {
		cp := *item.Media
		media = &cp
	}
	selectedSeason := cur.selectedSeason
	hasChosenSeason := cur.hasChosenSeason
	autoDLHint := cur.autoDLHint
	autoDirHint := cur.autoDirHint
	label := formatSessionMediaLabel(cur)
	rt.sessionMu.Unlock()

	deleted := false
	defer func() {
		if deleted {
			return
		}
		rt.sessionMu.Lock()
		if cur, ok := rt.sessions[token]; ok && cur != nil && cur.version == ver {
			cur.submitting = false
		}
		rt.sessionMu.Unlock()
	}()

	res, err := rt.deps.SubmitDownload(ctx, TelegramDownloadSubmitRequest{
		Torrent:    item.Torrent,
		Media:      media,
		Season:     selectedSeason,
		HasSeason:  hasChosenSeason,
		Downloader: dlName,
		SavePath:   savePath,
		Username:   rt.resolveSubscribeUsername(from),
	})
	if err != nil {
		return &notify.CallbackResponse{ToastText: "提交下载失败: " + truncateRunes(err.Error(), 60), ShowAlert: true}, nil
	}

	resolvedDL := dlName
	resolvedPath := savePath
	resolvedHash := ""
	if res != nil {
		if strings.TrimSpace(res.Downloader) != "" {
			resolvedDL = strings.TrimSpace(res.Downloader)
		}
		if strings.TrimSpace(res.SavePath) != "" {
			resolvedPath = strings.TrimSpace(res.SavePath)
		}
		resolvedHash = strings.TrimSpace(res.Hash)
	}
	if resolvedDL == "" {
		resolvedDL = autoDLHint
	}
	if resolvedPath == "" {
		resolvedPath = autoDirHint
	}

	cardTitle := "✅ 已提交下载任务"
	lines := []string{
		fmt.Sprintf("影视：%s", label),
		fmt.Sprintf("种子：%s", truncateRunes(item.Torrent.Title, 64)),
		fmt.Sprintf("下载器：%s", resolvedDL),
		fmt.Sprintf("保存目录：%s", resolvedPath),
		"",
		"已推送至下载器（一次性下载，未创建订阅）。",
	}
	kvRows := [][2]string{
		{"影视", "<b>" + html.EscapeString(label) + "</b>"},
		{"下载器", "<b>" + html.EscapeString(resolvedDL) + "</b>"},
		{"目录", "<code>" + html.EscapeString(resolvedPath) + "</code>"},
	}
	if resolvedHash != "" {
		shortHash := resolvedHash
		if len(shortHash) > 12 {
			shortHash = shortHash[:12]
		}
		kvRows = append(kvRows, [2]string{"Hash", "<code>" + html.EscapeString(shortHash) + "</code>"})
	}
	rich := buildSimpleRichCard(
		cardTitle,
		kvRows,
		[]string{
			html.EscapeString(truncateRunes(item.Torrent.Title, 64)),
			"<i>一次性下载已提交，未创建订阅。</i>",
		},
		"",
	)

	deleted = true
	rt.sessionMu.Lock()
	rt.deleteSessionLocked(token, true)
	rt.sessionMu.Unlock()

	return &notify.CallbackResponse{
		ToastText:       fmt.Sprintf("已提交下载到 %s", resolvedDL),
		UpdateCard:      true,
		UpdatedTitle:    cardTitle,
		UpdatedText:     strings.Join(lines, "\n"),
		UpdatedRichHTML: rich,
		Buttons: [][]domain.ActionButton{
			{{Text: "查看下载队列", CallbackData: "tg_nav:dl"}},
		},
	}, nil
}

func (rt *tgBotRuntime) handleInteractCallback(ctx context.Context, cb *notify.TelegramCallbackQuery, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	// 1. 每次按钮回调均重新校验管理员权限
	if !rt.isAdmin(from) {
		return &notify.CallbackResponse{ToastText: "仅管理员可执行此操作", ShowAlert: true}, nil
	}
	parts := strings.Split(data, ":")
	if len(parts) < 3 {
		return &notify.CallbackResponse{ToastText: "无效的交互指令", ShowAlert: true}, nil
	}
	token := strings.TrimSpace(parts[1])
	op := strings.TrimSpace(parts[2])

	now := rt.now()
	rt.sessionMu.Lock()
	rt.pruneExpiredSessionsLocked(now)
	sess, ok := rt.sessions[token]
	if !ok || sess == nil {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "交互会话已过期或已关闭，请重新发送关键词", ShowAlert: true}, nil
	}
	// 2. 校验会话发起人匹配，禁止他人代点
	if from == nil || (sess.userID != 0 && from.ID != sess.userID) {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "仅会话发起人可操作此卡片", ShowAlert: true}, nil
	}
	// 3. 校验会话聊天匹配
	if cb != nil && cb.Message != nil && sess.chatID != "" {
		cbChatID := strconv.FormatInt(cb.Message.Chat.ID, 10)
		if cbChatID != sess.chatID {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "交互会话与当前聊天不匹配", ShowAlert: true}, nil
		}
	}
	// 4. 校验卡片版本号，拒绝旧卡片误触
	if sess.userID != 0 && rt.userLatestVer[sess.userID] != sess.version {
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
	}
	// 延长活跃会话有效期并快照身份版本号供后续解锁 I/O 后重检
	sess.expiresAt = now.Add(tgInteractSessionTTL)
	sessUserID := sess.userID
	sessVer := sess.version
	rt.sessionMu.Unlock()

	switch op {
	case "x":
		rt.sessionMu.Lock()
		rt.deleteSessionLocked(token, true)
		rt.sessionMu.Unlock()
		return &notify.CallbackResponse{
			ToastText:       "已取消本次交互",
			UpdateCard:      true,
			UpdatedTitle:    "已取消操作",
			UpdatedText:     "本次交互已取消。",
			UpdatedRichHTML: buildSimpleRichCard("已取消操作", nil, []string{"本次交互已取消。"}, ""),
		}, nil

	case "bm":
		rt.sessionMu.Lock()
		sess.stage = tgStageMedia
		view := rt.buildMediaSearchView(sess)
		rt.sessionMu.Unlock()
		return view.toCallbackResponse("已返回搜索结果"), nil

	case "m":
		if len(parts) < 5 {
			return &notify.CallbackResponse{ToastText: "无效的媒体选择参数", ShowAlert: true}, nil
		}
		idx, err := strconv.Atoi(parts[3])
		var mode tgActionIntent
		switch parts[4] {
		case "s":
			mode = tgIntentSubscribe
		case "r":
			mode = tgIntentResubscribe
		case "d":
			mode = tgIntentDownload
		default:
			return &notify.CallbackResponse{ToastText: "未知交互动作", ShowAlert: true}, nil
		}

		rt.sessionMu.Lock()
		if err != nil || idx < 0 || idx >= len(sess.mediaItems) {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "媒体索引越界或已失效", ShowAlert: true}, nil
		}
		chosenMedia := sess.mediaItems[idx]
		sess.chosenMode = mode
		sess.selectedMediaIdx = idx
		mediaCopy := chosenMedia
		sess.selectedMedia = &mediaCopy
		sess.hasChosenSeason = false
		sess.selectedSeason = 0
		hintSeason := sess.hintSeason
		rt.sessionMu.Unlock()

		// 电影路径
		if chosenMedia.Type != domain.MediaTypeTV {
			if mode == tgIntentDownload {
				return rt.startAsyncTorrentSearch(ctx, sess, cb)
			}
			return rt.executeSingleSubscribe(ctx, sess, chosenMedia, 0, false, mode == tgIntentResubscribe, from)
		}

		// 剧集路径：显式带季号时直达目标季（保留更换季入口），未带季号时先进入选季键盘
		if hintSeason > 0 {
			rt.sessionMu.Lock()
			sess.hasChosenSeason = true
			sess.selectedSeason = hintSeason
			rt.sessionMu.Unlock()
			if mode == tgIntentDownload {
				return rt.startAsyncTorrentSearch(ctx, sess, cb)
			}
			return rt.executeSingleSubscribe(ctx, sess, chosenMedia, hintSeason, false, mode == tgIntentResubscribe, from)
		}

		detail, regularSeasons, hasSpecial := rt.fetchTVDetailAndSeasons(ctx, chosenMedia)
		rt.sessionMu.Lock()
		cur, ok := rt.isSessionCurrentLocked(token, sessUserID, sessVer)
		if !ok {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
		}
		cur.selectedMedia = detail
		cur.regularSeasons = regularSeasons
		cur.hasSpecial = hasSpecial
		cur.stage = tgStageSeason
		view := rt.buildSeasonPickerView(cur)
		rt.sessionMu.Unlock()
		return view.toCallbackResponse("请选择季号"), nil

	case "cs":
		// 更换季：重新拉取并打开选季键盘
		rt.sessionMu.Lock()
		if sess.selectedMedia == nil || sess.selectedMedia.Type != domain.MediaTypeTV {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "仅剧集支持更换季号", ShowAlert: true}, nil
		}
		base := *sess.selectedMedia
		rt.sessionMu.Unlock()

		detail, regularSeasons, hasSpecial := rt.fetchTVDetailAndSeasons(ctx, base)
		rt.sessionMu.Lock()
		cur, ok := rt.isSessionCurrentLocked(token, sessUserID, sessVer)
		if !ok {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
		}
		cur.selectedMedia = detail
		cur.regularSeasons = regularSeasons
		cur.hasSpecial = hasSpecial
		cur.stage = tgStageSeason
		view := rt.buildSeasonPickerView(cur)
		rt.sessionMu.Unlock()
		return view.toCallbackResponse("请选择目标季号"), nil

	case "s":
		if len(parts) < 4 {
			return &notify.CallbackResponse{ToastText: "无效的季号参数", ShowAlert: true}, nil
		}
		seasonNum, err := strconv.Atoi(parts[3])
		if err != nil || seasonNum < 0 {
			return &notify.CallbackResponse{ToastText: "无效的季号", ShowAlert: true}, nil
		}
		rt.sessionMu.Lock()
		if sess.selectedMedia == nil || sess.selectedMedia.Type != domain.MediaTypeTV {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "剧集上下文已失效，请重新搜索", ShowAlert: true}, nil
		}
		validSeason := false
		if seasonNum == 0 {
			validSeason = sess.hasSpecial
		} else {
			for _, s := range sess.regularSeasons {
				if s == seasonNum {
					validSeason = true
					break
				}
			}
		}
		if !validSeason {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "所选季号不在有效列表中", ShowAlert: true}, nil
		}
		sess.hasChosenSeason = true
		sess.selectedSeason = seasonNum
		mode := sess.chosenMode
		mediaCopy := *sess.selectedMedia
		rt.sessionMu.Unlock()

		if mode == tgIntentDownload {
			return rt.startAsyncTorrentSearch(ctx, sess, cb)
		}
		return rt.executeSingleSubscribe(ctx, sess, mediaCopy, seasonNum, seasonNum == 0, mode == tgIntentResubscribe, from)

	case "sa":
		return rt.executeAllSeasonsSubscribe(ctx, sess, from)

	case "tp":
		if len(parts) < 4 {
			return &notify.CallbackResponse{ToastText: "无效的分页参数", ShowAlert: true}, nil
		}
		page, err := strconv.Atoi(parts[3])
		if err != nil || page < 1 {
			return &notify.CallbackResponse{ToastText: "无效的页码", ShowAlert: true}, nil
		}
		rt.sessionMu.Lock()
		if len(sess.torrents) == 0 {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "当前无种子候选", ShowAlert: true}, nil
		}
		sess.stage = tgStageTorrent
		sess.torrentPage = page
		view := rt.buildTorrentListView(sess)
		actualPage := sess.torrentPage
		rt.sessionMu.Unlock()
		return view.toCallbackResponse(fmt.Sprintf("第 %d 页", actualPage)), nil

	case "t":
		if len(parts) < 4 {
			return &notify.CallbackResponse{ToastText: "无效的种子序号", ShowAlert: true}, nil
		}
		torIdx, err := strconv.Atoi(parts[3])
		rt.sessionMu.Lock()
		if err != nil || torIdx < 0 || torIdx >= len(sess.torrents) {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "种子索引越界或已过期", ShowAlert: true}, nil
		}
		item := sess.torrents[torIdx]
		var mediaCopy *domain.MediaInfo
		if sess.selectedMedia != nil {
			cp := *sess.selectedMedia
			mediaCopy = &cp
		}
		rt.sessionMu.Unlock()

		// 解锁执行 DB 目录规则与下载器配置查询，避免持锁阻塞其他会话
		targets := rt.computeTelegramDownloadTargets(ctx, mediaCopy, item)

		rt.sessionMu.Lock()
		cur, ok := rt.isSessionCurrentLocked(token, sessUserID, sessVer)
		if !ok {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "该操作卡片已过期（已发起新搜索或已退出），请使用最新卡片", ShowAlert: true}, nil
		}
		if torIdx < 0 || torIdx >= len(cur.torrents) {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "种子索引越界或已过期", ShowAlert: true}, nil
		}
		cur.selectedTorIdx = torIdx
		cur.stage = tgStageDir
		cur.downloaderOptions = targets.downloaderOptions
		cur.selectedDLIdx = -1
		cur.dirOptions = targets.dirOptions
		cur.selectedDirIdx = -1
		cur.autoDLHint = targets.autoDLHint
		cur.autoDirHint = targets.autoDirHint
		view := rt.buildDownloadConfirmView(cur)
		rt.sessionMu.Unlock()
		return view.toCallbackResponse("请确认下载器与保存目录"), nil

	case "bt":
		rt.sessionMu.Lock()
		sess.stage = tgStageTorrent
		view := rt.buildTorrentListView(sess)
		rt.sessionMu.Unlock()
		return view.toCallbackResponse("已返回种子列表"), nil

	case "dl":
		if len(parts) < 4 {
			return &notify.CallbackResponse{ToastText: "无效的下载器参数", ShowAlert: true}, nil
		}
		dlIdx, err := strconv.Atoi(parts[3])
		rt.sessionMu.Lock()
		if err != nil || dlIdx < -1 || dlIdx >= len(sess.downloaderOptions) {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "无效的下载器索引", ShowAlert: true}, nil
		}
		sess.selectedDLIdx = dlIdx
		view := rt.buildDownloadConfirmView(sess)
		dlToast := "已切换为自动下载器"
		if dlIdx >= 0 {
			dlToast = "已选择下载器：" + sess.downloaderOptions[dlIdx]
		}
		rt.sessionMu.Unlock()
		return view.toCallbackResponse(dlToast), nil

	case "dir":
		if len(parts) < 4 {
			return &notify.CallbackResponse{ToastText: "无效的目录参数", ShowAlert: true}, nil
		}
		dirIdx, err := strconv.Atoi(parts[3])
		rt.sessionMu.Lock()
		if err != nil || dirIdx < -1 || dirIdx >= len(sess.dirOptions) {
			rt.sessionMu.Unlock()
			return &notify.CallbackResponse{ToastText: "无效的下载目录索引", ShowAlert: true}, nil
		}
		sess.selectedDirIdx = dirIdx
		view := rt.buildDownloadConfirmView(sess)
		dirToast := "已切换为自动目录"
		if dirIdx >= 0 {
			dirToast = "已选择目录：" + sess.dirOptions[dirIdx].Label
		}
		rt.sessionMu.Unlock()
		return view.toCallbackResponse(dirToast), nil

	case "go":
		return rt.executeTelegramDownload(ctx, sess, from)

	default:
		return &notify.CallbackResponse{ToastText: "未知交互指令", ShowAlert: true}, nil
	}
}
