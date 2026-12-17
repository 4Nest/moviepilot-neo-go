package metainfo

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	reDirDiscSubDir         = regexp.MustCompile(`(?i)^(?:CD|Disc|Disk|DVD|Part|Pt|Vol\.?)[\s._\-]*(?:\d+|[A-C]|I{1,3})$`)
	reDirEpOrPack           = regexp.MustCompile(`(?i)^(?:全\s*\d+\s*[集话話期]|第\s*\d+(?:\s*[-~～—至]\s*\d+)?\s*[集话話期季]|\d{1,4}\s*[-~～—至]\s*\d{1,4}(?:\s*(?:Fin|END|完结|完結|全集|合集))?)$`)
	reDirExplicitIDResidual = regexp.MustCompile(`(?i)^(?:tmdbid|tmdb|imdbid|imdb|tvdbid|tvdb|doubanid|douban|bangumiid|bangumi|bgmid|bgm|anilistid|anilist)[-:=_]?\d+$`)
)

// extractWorkDirReleaseGroup 从紧邻文件的作品级父目录提取字幕组/压制组。
// 仅跳过纯结构子目录（Season NN / BDMV / STREAM / VIDEO_TS / Disc 1 等）后检查唯一一层作品目录，
// 绝不跨过无组名作品目录继续向上攀爬，防止顶层分类目录（如 [Anime] / [电影]）污染结果。
func extractWorkDirReleaseGroup(dirChain []string, matcher *releaseGroupMatcher) ReleaseGroupResult {
	for i := len(dirChain) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(dirChain[i])
		if seg == "" || isStructuralSubDir(seg) {
			continue
		}

		// 仅检查这一层作品级父目录，处理完立即返回
		stripped := seg
		if hasExplicitAnchorDelimiter(seg) {
			stripped, _ = ExtractExplicitAnchor(seg)
		}
		stripped = strings.TrimSpace(stripped)
		if stripped == "" {
			return ReleaseGroupResult{}
		}

		if matcher != nil && strings.ContainsAny(stripped, "-@[【￡") {
			if res := matcher.Match(stripped); res.Team != "" {
				return res
			}
		}

		if strings.ContainsAny(stripped, "[【") {
			tags := extractTopBracketTags(stripped)
			for j := len(tags) - 1; j >= 0; j-- {
				tag := strings.TrimSpace(tags[j])
				if !isNonGroupDirBracketTag(tag) {
					return ReleaseGroupResult{Team: tag, Source: tag}
				}
			}
		}
		return ReleaseGroupResult{}
	}
	return ReleaseGroupResult{}
}

func isStructuralSubDir(seg string) bool {
	if strings.EqualFold(seg, "BDMV") || strings.EqualFold(seg, "STREAM") ||
		strings.EqualFold(seg, "VIDEO_TS") || strings.EqualFold(seg, "CERTIFICATE") {
		return true
	}
	if _, ok := parseSeasonDirFast(seg); ok {
		return true
	}
	switch strings.ToLower(seg) {
	case "sp", "special", "extras", "extra", "bonus", "ova", "oad", "menu", "ncop", "nced":
		return true
	}
	return reDirDiscSubDir.MatchString(seg)
}

func extractTopBracketTags(s string) []string {
	var tags []string
	i := 0
	for i < len(s) {
		var closeSym string
		var openLen int
		if s[i] == '[' {
			openLen = 1
			closeSym = "]"
		} else if strings.HasPrefix(s[i:], "【") {
			openLen = len("【")
			closeSym = "】"
		} else {
			i++
			continue
		}
		endRel := strings.Index(s[i+openLen:], closeSym)
		if endRel < 0 {
			break
		}
		tags = append(tags, s[i+openLen:i+openLen+endRel])
		i = i + openLen + endRel + len(closeSym)
	}
	return tags
}

func isNonGroupDirBracketTag(tag string) bool {
	if tag == "" || utf8.RuneCountInString(tag) > 24 {
		return true
	}
	if isAllASCIIDigits(tag) || isHex8Fast(tag) || isFileSizeFast(tag) || isYYMMDD6Fast(tag) {
		return true
	}
	if reDirExplicitIDResidual.MatchString(tag) || reDirEpOrPack.MatchString(tag) {
		return true
	}
	if _, ok := parseSeasonDirFast(tag); ok {
		return true
	}
	var dummyEp dialectEvidence
	if parseAnimeBracketEpisode(tag, &dummyEp) {
		return true
	}
	if reBracketYearMonthCN.MatchString(tag) || rePureMovieTagBracket.MatchString(tag) || reTVPackSignal.MatchString(tag) {
		return true
	}
	if reAnimePromoBracket.MatchString(tag) || isNonTitleMetaBracket(tag) || reDescLabelOnly.MatchString(tag) || isTJUPTRegionOrMetaBracket(tag) {
		return true
	}
	if isDirMediaCategoryOrPackWord(strings.ToLower(tag)) {
		return true
	}
	return isCompoundTechOrLangTag(tag)
}

func isCompoundTechOrLangTag(tag string) bool {
	tokens := strings.FieldsFunc(tag, func(r rune) bool {
		switch r {
		case ' ', '\t', '.', '_', '/', '+', '&', '-', '、', ',':
			return true
		}
		return false
	})
	if len(tokens) == 0 {
		return true
	}
	for _, tok := range tokens {
		if !isSingleDirTechOrLangToken(tok) {
			return false
		}
	}
	return true
}

func isSingleDirTechOrLangToken(tok string) bool {
	if tok == "" || isAllASCIIDigits(tok) {
		return true
	}
	if reAtEncoderTech.MatchString(tok) || reAnimePromoBracket.MatchString(tok) ||
		isNonTitleMetaBracket(tok) || reDescLabelOnly.MatchString(tok) || reDirEpOrPack.MatchString(tok) {
		return true
	}
	if isDirMediaCategoryOrPackWord(strings.ToLower(tok)) {
		return true
	}
	matchedExact := false
	fastTechAC.Walk(tok, func(start, end, _ int) bool {
		if start == 0 && end == len(tok) {
			matchedExact = true
			return false
		}
		return true
	})
	return matchedExact
}

func isDirMediaCategoryOrPackWord(low string) bool {
	switch low {
	case "anime", "movie", "movies", "tv", "tv series", "series", "animation", "animations",
		"cartoon", "drama", "documentary", "show", "variety",
		"fin", "complete", "end", "ova", "oad", "oav", "sp", "special", "specials",
		"extra", "extras", "bonus", "bd", "uhd", "remux",
		"hdr", "hdr10", "hdr10+", "hdr10p", "hdrvivid", "dovi", "dv", "hlg", "sdr",
		"chs", "cht", "sc", "tc", "gb", "big5", "jpsc", "jptc", "jpn", "eng", "sub", "subs", "raw", "raws",
		"番剧", "番劇", "动画", "動畫", "动漫", "動漫", "电影", "電影", "剧集", "劇集",
		"完结", "完結", "合集", "全集", "连载", "連載", "国创", "國創", "日漫", "美漫",
		"韩剧", "韓劇", "日剧", "日劇", "美剧", "美劇", "纪录片", "紀錄片", "综艺", "綜藝",
		"新番", "特典", "剧场版", "劇場版", "内封", "內封", "外挂", "外掛",
		"简繁", "簡繁", "简日", "簡日", "繁日", "双语", "雙語",
		"简日双语", "簡日雙語", "繁日双语", "繁日雙語", "中字", "国语", "國語", "粤语", "粵語":
		return true
	}
	return false
}
