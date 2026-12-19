package metadata

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	heroBackdropCacheMax          = 2048
	heroBackdropPosTTL            = 6 * time.Hour
	heroBackdropNegTTL            = 30 * time.Minute
	heroBackdropDefaultMaxEnrich  = 8
	heroBackdropMaxConcurrency    = 6
	heroBackdropDefaultTotalLimit = 3 * time.Second
)

var (
	reHeroTrailingParen   = regexp.MustCompile(`[\s]*[（(][^）()]{1,24}[）)]\s*$`)
	reHeroTrailingSeason  = regexp.MustCompile(`(?i)[\s\-:：]*(?:第\s*[0-9一二三四五六七八九十百]+\s*[季部期]|season\s*\d+|part\s*\d+|cour\s*\d+|\bS\d{1,2}\b)\s*$`)
	reHeroTrailingEdition = regexp.MustCompile(`(?i)[\s\-:：]*(?:中配版?|国语版?|粤语版?|日语版?|原声版?|无删减版?|未删减版?|导演剪辑版?|重制版?|TV版?|剧场版)\s*$`)
)

// HeroBackdropTarget 描述仪表板推荐横幅待补全横版剧照的统一条目。
type HeroBackdropTarget struct {
	Type          domain.MediaType
	Title         string
	OriginalTitle string
	Year          string
	TMDBID        int
	BackdropPath  string
	PosterPath    string
	Overview      string
	VoteAverage   float64
}

type heroBackdropCacheEntry struct {
	BackdropPath string
	PosterPath   string
	Overview     string
	VoteAverage  float64
	Found        bool
}

// EnrichDiscoverBackdrops 返回浅拷贝切片，并为其中前 maxEnrich 个缺失横版剧照的条目按 TMDB 缓存并发补全 backdrop_path。
// 绝不原地修改调用方共享缓存切片，也不覆盖原来源标题、主海报与外部 ID。
func (a *Aggregator) EnrichDiscoverBackdrops(ctx context.Context, items []DiscoverItem, maxEnrich int) []DiscoverItem {
	if len(items) == 0 {
		return items
	}
	out := make([]DiscoverItem, len(items))
	copy(out, items)
	if !a.HasTMDB() {
		return out
	}

	targets := make([]HeroBackdropTarget, len(out))
	for i, it := range out {
		targets[i] = HeroBackdropTarget{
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
	a.EnrichHeroBackdrops(ctx, targets, maxEnrich)
	for i := range out {
		if strings.TrimSpace(out[i].BackdropPath) == "" && strings.TrimSpace(targets[i].BackdropPath) != "" {
			out[i].BackdropPath = targets[i].BackdropPath
		}
		if strings.TrimSpace(out[i].PosterPath) == "" && strings.TrimSpace(targets[i].PosterPath) != "" {
			out[i].PosterPath = targets[i].PosterPath
		}
		if strings.TrimSpace(out[i].Overview) == "" && strings.TrimSpace(targets[i].Overview) != "" {
			out[i].Overview = targets[i].Overview
		}
		if out[i].VoteAverage <= 0 && targets[i].VoteAverage > 0 {
			out[i].VoteAverage = targets[i].VoteAverage
		}
	}
	return out
}

// EnrichHeroBackdrops 为切片中缺失横版剧照的前 maxEnrich 个条目并发补全 TMDB backdrop_path（以及缺失的简介/评分/海报）。
// 内置 6h 正缓存 / 30m 负缓存、singleflight 防击穿、并发上限与总超时保护，超时或未命中时静默降级不报错。
func (a *Aggregator) EnrichHeroBackdrops(ctx context.Context, targets []HeroBackdropTarget, maxEnrich int) {
	if !a.HasTMDB() || len(targets) == 0 {
		return
	}
	if maxEnrich <= 0 {
		maxEnrich = heroBackdropDefaultMaxEnrich
	}

	needIdxs := make([]int, 0, min(len(targets), maxEnrich))
	for i := range targets {
		if len(needIdxs) >= maxEnrich {
			break
		}
		if strings.TrimSpace(targets[i].BackdropPath) != "" {
			continue
		}
		if targets[i].TMDBID <= 0 && strings.TrimSpace(targets[i].Title) == "" && strings.TrimSpace(targets[i].OriginalTitle) == "" {
			continue
		}
		needIdxs = append(needIdxs, i)
	}
	if len(needIdxs) == 0 {
		return
	}

	enrichCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > heroBackdropDefaultTotalLimit {
		enrichCtx, cancel = context.WithTimeout(ctx, heroBackdropDefaultTotalLimit)
		defer cancel()
	}

	sem := make(chan struct{}, heroBackdropMaxConcurrency)
	var wg sync.WaitGroup
	for _, idx := range needIdxs {
		if enrichCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-enrichCtx.Done():
				return
			}
			entry := a.lookupHeroBackdrop(enrichCtx, targets[i])
			if !entry.Found {
				return
			}
			if strings.TrimSpace(targets[i].BackdropPath) == "" && entry.BackdropPath != "" {
				targets[i].BackdropPath = entry.BackdropPath
			}
			if strings.TrimSpace(targets[i].PosterPath) == "" && entry.PosterPath != "" {
				targets[i].PosterPath = entry.PosterPath
			}
			if strings.TrimSpace(targets[i].Overview) == "" && entry.Overview != "" {
				targets[i].Overview = entry.Overview
			}
			if targets[i].VoteAverage <= 0 && entry.VoteAverage > 0 {
				targets[i].VoteAverage = entry.VoteAverage
			}
		}(idx)
	}
	wg.Wait()
}

func (a *Aggregator) lookupHeroBackdrop(ctx context.Context, target HeroBackdropTarget) heroBackdropCacheEntry {
	if !a.HasTMDB() {
		return heroBackdropCacheEntry{}
	}
	// 1. 已有精确 TMDBID：直接复用 GetDetailLite（自带 6h LRU + singleflight）
	if target.TMDBID > 0 {
		mt := target.Type
		if mt != domain.MediaTypeMovie && mt != domain.MediaTypeTV {
			mt = domain.MediaTypeMovie
		}
		detail, err := a.tmdb.GetDetailLite(ctx, mt, target.TMDBID, 0, "")
		if err != nil || detail == nil {
			return heroBackdropCacheEntry{}
		}
		backdrop := strings.TrimSpace(detail.Media.BackdropPath)
		poster := strings.TrimSpace(detail.Media.PosterPath)
		overview := SanitizePlainTextOverview(detail.Media.Overview)
		return heroBackdropCacheEntry{
			BackdropPath: backdrop,
			PosterPath:   poster,
			Overview:     overview,
			VoteAverage:  detail.Media.VoteAverage,
			Found:        backdrop != "" || poster != "" || overview != "" || detail.Media.VoteAverage > 0,
		}
	}

	// 2. 无 TMDBID（豆瓣 / Bangumi / B站 / 腾讯 / 芒果 / 缺 banner 的 AniList）：走缓存 + 严格标题/年份校验
	kind := tmdbKind(target.Type)
	if target.Type != domain.MediaTypeMovie && target.Type != domain.MediaTypeTV {
		kind = "multi"
	}
	year4 := extractYear4(target.Year)
	cleanTitle := cleanHeroSearchTitle(target.Title)
	cleanOrig := cleanHeroSearchTitle(target.OriginalTitle)
	if cleanTitle == "" && cleanOrig == "" {
		return heroBackdropCacheEntry{}
	}

	cacheKey := fmt.Sprintf("%s|%s|%s|%s", kind, normalizeHeroTitleKey(cleanTitle), normalizeHeroTitleKey(cleanOrig), year4)
	if a.backdropCache != nil {
		if cached, ok := a.backdropCache.get(cacheKey); ok {
			return cached
		}
	}

	fetch := func(callCtx context.Context) (heroBackdropCacheEntry, error) {
		res, transientErr := a.searchTMDBHeroBackdrop(callCtx, target.Type, cleanTitle, cleanOrig, year4)
		if !transientErr && a.backdropCache != nil {
			ttl := heroBackdropNegTTL
			if res.Found && res.BackdropPath != "" {
				ttl = heroBackdropPosTTL
			}
			a.backdropCache.set(cacheKey, res, ttl)
		}
		return res, nil
	}

	if a.backdropSF != nil {
		res, _ := a.backdropSF.Do(ctx, cacheKey, fetch)
		return res
	}
	res, _ := fetch(ctx)
	return res
}

// searchTMDBHeroBackdrop 通过轻量 TMDB Search 查找高置信横版剧照；第二个返回值指示是否发生网络/超时瞬态异常（瞬态异常不写负缓存）。
func (a *Aggregator) searchTMDBHeroBackdrop(
	ctx context.Context,
	mtype domain.MediaType,
	cleanTitle string,
	cleanOrig string,
	year4 string,
) (heroBackdropCacheEntry, bool) {
	type queryAttempt struct {
		q    string
		year string
	}
	attempts := make([]queryAttempt, 0, 4)
	seen := make(map[string]struct{}, 4)
	addAttempt := func(q, yr string) {
		q = strings.TrimSpace(q)
		yr = strings.TrimSpace(yr)
		if q == "" {
			return
		}
		key := q + "\x00" + yr
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		attempts = append(attempts, queryAttempt{q: q, year: yr})
	}

	if cleanTitle != "" {
		if year4 != "" {
			addAttempt(cleanTitle, year4)
		}
		// 剧集续季常见标注为当季年份，但 TMDB 首播年为第一季年份，需自动降级无年份检索
		if mtype != domain.MediaTypeMovie || year4 == "" {
			addAttempt(cleanTitle, "")
		}
	}
	if cleanOrig != "" && normalizeHeroTitleKey(cleanOrig) != normalizeHeroTitleKey(cleanTitle) {
		if year4 != "" {
			addAttempt(cleanOrig, year4)
		}
		if mtype != domain.MediaTypeMovie || year4 == "" {
			addAttempt(cleanOrig, "")
		}
	}

	var hadTransientErr bool
	for _, att := range attempts {
		if ctx.Err() != nil {
			return heroBackdropCacheEntry{}, true
		}
		cands, err := a.tmdb.Search(ctx, att.q, mtype, att.year, 1)
		if err != nil {
			hadTransientErr = true
			continue
		}
		if best, ok := pickBestHeroBackdropCandidate(cands, mtype, cleanTitle, cleanOrig, year4); ok {
			return heroBackdropCacheEntry{
				BackdropPath: strings.TrimSpace(best.BackdropPath),
				PosterPath:   strings.TrimSpace(best.PosterPath),
				Overview:     SanitizePlainTextOverview(best.Overview),
				VoteAverage:  best.VoteAverage,
				Found:        true,
			}, false
		}
	}
	return heroBackdropCacheEntry{}, hadTransientErr
}

// pickBestHeroBackdropCandidate 在 TMDB 搜索结果中严格挑选带横版剧照的高置信匹配项，宁缺毋滥，杜绝张冠李戴。
func pickBestHeroBackdropCandidate(
	cands []DiscoverItem,
	wantType domain.MediaType,
	cleanTitle string,
	cleanOrig string,
	wantYear string,
) (DiscoverItem, bool) {
	wantKeys := make([]string, 0, 2)
	if k := normalizeHeroTitleKey(cleanTitle); k != "" {
		wantKeys = append(wantKeys, k)
	}
	if k := normalizeHeroTitleKey(cleanOrig); k != "" {
		dup := false
		for _, ex := range wantKeys {
			if ex == k {
				dup = true
				break
			}
		}
		if !dup {
			wantKeys = append(wantKeys, k)
		}
	}
	if len(wantKeys) == 0 {
		return DiscoverItem{}, false
	}

	wantYearInt, _ := strconv.Atoi(wantYear)
	var best DiscoverItem
	bestScore := -1

	for _, c := range cands {
		if strings.TrimSpace(c.BackdropPath) == "" {
			continue
		}
		if (wantType == domain.MediaTypeMovie || wantType == domain.MediaTypeTV) &&
			(c.Type == domain.MediaTypeMovie || c.Type == domain.MediaTypeTV) &&
			c.Type != wantType {
			continue
		}

		candKeys := make([]string, 0, 3)
		for _, raw := range []string{c.Title, c.OriginalTitle, c.EnTitle} {
			if k := normalizeHeroTitleKey(cleanHeroSearchTitle(raw)); k != "" {
				candKeys = append(candKeys, k)
			}
		}
		if len(candKeys) == 0 {
			continue
		}

		titleScore := 0
		for _, wk := range wantKeys {
			for _, ck := range candKeys {
				if wk == ck {
					if titleScore < 100 {
						titleScore = 100
					}
					continue
				}
				// 仅当两方均 >= 4 个字符（或 >= 2 个汉字）且一端包含另一端时允许作为次优匹配，防止短词撞车
				if isLongEnoughForSubstringMatch(wk) && isLongEnoughForSubstringMatch(ck) &&
					(strings.Contains(ck, wk) || strings.Contains(wk, ck)) {
					if titleScore < 65 {
						titleScore = 65
					}
				}
			}
		}
		if titleScore == 0 {
			continue
		}

		candYearInt, _ := strconv.Atoi(extractYear4(c.Year))
		yearScore := 0
		if wantYearInt > 0 && candYearInt > 0 {
			diff := wantYearInt - candYearInt
			if diff < 0 {
				diff = -diff
			}
			switch {
			case diff == 0:
				yearScore = 30
			case diff == 1:
				yearScore = 20
			case wantType == domain.MediaTypeTV && candYearInt < wantYearInt && wantYearInt-candYearInt <= 15:
				// 续季番剧/长青剧集在榜单标当季年份，TMDB 首播年更早属正常现象
				yearScore = 10
			case wantType == domain.MediaTypeMovie && diff >= 2:
				// 同名翻拍/异年老电影直接否决，防止错配
				continue
			default:
				if titleScore < 100 {
					continue
				}
			}
		} else if titleScore < 100 {
			// 缺少可交叉核验的年份时，只接受归一化标题精确相等
			continue
		}

		total := titleScore + yearScore
		if c.VoteCount >= 50 {
			total += 5
		}
		if total > bestScore {
			bestScore = total
			best = c
		}
	}

	return best, bestScore > 0
}

func cleanHeroSearchTitle(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for i := 0; i < 3; i++ {
		next := strings.TrimSpace(reHeroTrailingParen.ReplaceAllString(s, ""))
		next = strings.TrimSpace(reHeroTrailingSeason.ReplaceAllString(next, ""))
		next = strings.TrimSpace(reHeroTrailingEdition.ReplaceAllString(next, ""))
		if next == "" || next == s {
			break
		}
		s = next
	}
	return strings.TrimSpace(s)
}

func normalizeHeroTitleKey(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isLongEnoughForSubstringMatch(norm string) bool {
	runeCount := 0
	cjkCount := 0
	for _, r := range norm {
		runeCount++
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
			cjkCount++
		}
	}
	if cjkCount >= 2 {
		return true
	}
	return runeCount >= 5
}

func extractYear4(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 4 {
		prefix := s[:4]
		if n, err := strconv.Atoi(prefix); err == nil && n >= 1900 && n <= 2200 {
			return prefix
		}
	}
	if m := reFourDigitYear.FindString(s); m != "" {
		return m
	}
	return ""
}
