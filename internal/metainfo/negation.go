package metainfo

import (
	"regexp"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// NegationResult 记录 Stage 3 否定作用域与说明长尾隔离的输出。
type NegationResult struct {
	Negated          domain.NegatedFeatures
	CleanSubtitle    string // 截断简介与演职员长尾且剥离否定短语后的安全副标题（用于片名/季集）
	TagSubtitle      string // 保留导演/主演/类型后方技术标签、仅截断剧情/简介/备注与否定短语的副标题（用于字幕/音轨/DV 标签）
	IsHTMLSubtitle   bool   // 副标题是否为 DMHY/Nyaa HTML 富文本详情正文（严禁回填季集与片名）
	HasPositiveDIY   bool   // 副标题中存在未被否定的明确 DIY
	BlockedSeasonEpi bool   // 副标题是否存在「不含第X季/集」等季集否定
}

var (
	// 截断剧情简介、演职员表、招人广告等长尾（用于片名与季集隔离）
	reDescInfoCutoff = regexp.MustCompile(
		`(?i)(?:剧情简介|劇情簡介|类型|類型|类别|類別|主演|演员|演員|导演|導演|编剧|編劇|简介|簡介|剧情|劇情|备注|備註|豆瓣|上映|首播|官组招人|官組招人|转发求种|轉發求種|招募)\s*[:：]?`,
	)
	// 仅截断纯剧情简介/备注/招人长尾（用于标签扫描，保留导演/主演/类型后的 [日语/简繁中字]、中字杜比视界、UBWEB官方中字合集；
	// 注意独立「剧情」必须后接冒号，避免把 `类别：剧情 喜剧 中字连载` 中的类型词“剧情”误截断！）
	reTagInfoCutoff = regexp.MustCompile(
		`(?i)(?:剧情简介|劇情簡介|简介|簡介|备注|備註|官组招人|官組招人|转发求种|轉發求種|招募)\s*[:：]?|(?:剧情|劇情)\s*[:：]`,
	)
	// 结构化元数据字段（类型/类别/主演/导演/编剧）：其后可能跟随 `/` 分隔的独立结构化季集声明（如 `类型: 动画 / 古装 / 第1季 完结 全24集`），
	// 可按斜杠安全抢救纯季集片段，绝不放行自由叙述的「剧情简介/简介/备注/豆瓣」内容，也绝不污染中文片名！
	reStructuredMetaCutoff = regexp.MustCompile(
		`^(?:类型|類型|类别|類別|主演|演员|演員|导演|導演|编剧|編劇)\s*[:：]?`,
	)
	reStructuredTailSeasonEp = regexp.MustCompile(
		`(?i)^(?:` +
			`(?:第\s*[0-9一二三四五六七八九十百零两兩〇]+(?:\s*[-~～–—至]\s*第?\s*[0-9一二三四五六七八九十百零两兩〇]+)?\s*[季期]\s*)?` +
			`(?:(?:完结|完結|全集|合集|已完结|已完結|更新完毕|更新完畢)\s*)*` +
			`(?:(?:全|共)\s*[0-9一二三四五六七八九十百零两兩〇]+\s*[集话話期幕]|[0-9一二三四五六七八九十百零两兩〇]+\s*[集话話]\s*全)` +
			`|` +
			`(?:第\s*[0-9一二三四五六七八九十百零两兩〇]+(?:\s*[-~～–—至]\s*第?\s*[0-9一二三四五六七八九十百零两兩〇]+)?\s*[季集话話期幕](?:\s*(?:完结|完結|全集|合集|更新完毕|更新完畢))?)+` +
			`|` +
			`(?:S\d{1,2}\s*)?(?:EP?\d{1,4}(?:\s*[-~～–—]\s*EP?\d{1,4})?)` +
			`)$`,
	)
	reDescNoiseSegment = regexp.MustCompile(
		`(?i)预计|預計|计划|計劃|每周|每週|将于|將於|下周|下週|预告|預告|另见|另見|另附|附赠|附贈|前情|回顾|回顧|播出进度|更新至|更新到|招人|招募`,
	)
	reDescStarNote = regexp.MustCompile(`\*[^*]+\*`)

	// 中文与英文否定窗口：匹配「非/无/無/不含/不包含/不包括/没有/沒有/未带/未含/未收录/未附/缺/禁/禁止/无需/no/not/non + 目标特征词」
	// 双重否定短语（如 "并非无DV" / "不是没有中字" / "非无字幕"），实为正向声明，扫描否定前须先掩码防正则拆出内层 "无/没有" 误杀正向特征
	reDoubleNegationClause = regexp.MustCompile(
		`(?i)(?:并非|並非|不是|非)\s*(?:不包含|不包括|不含|没有|沒有|未带|未帶|未含|未收录|未收錄|未附|无|無|缺)` +
			`[\s:：/._\-]{0,3}` +
			`(?:DIY|原盘DIY|原盤DIY|国语|國語|国配|國配|粤语|粵語|粤配|粵配|特效字幕|特效|中字|中文|中文字幕|简繁字幕|簡繁字幕|简繁|簡繁|字幕|字|` +
			`杜比视界|杜比視界|杜比全景声|杜比全景聲|杜比|Dolby[\s.\-]*Vision|Dolby[\s.\-]*Atmos|DoVi|DV|HDR10\+|HDR10|HDR[\s._\-]*Vivid|菁彩HDR|HDR|HLG|Atmos|REMUX|TrueHD|FLAC|DTS[\s.\-]*HD(?:\s*MA)?)`,
	)
	reNegationClause = regexp.MustCompile(
		`(?i)(?:并非|並非|不是|不包含|不包括|不含|没有|沒有|未带|未帶|未含|未收录|未收錄|未附|未内封|未內封|未内嵌|未內嵌|未配|无需|無需|禁止|禁|无|無|非|缺|\bno\b|\bnot\b|\bnon[- ]?)` +
			`[\s:：/._\-]{0,3}` +
			`(DIY|原盘DIY|原盤DIY|国语|國語|国配|國配|粤语|粵語|粤配|粵配|特效字幕|特效|中字|中文|中文字幕|简繁字幕|簡繁字幕|简繁|簡繁|字幕|字|` +
			`杜比视界|杜比視界|杜比全景声|杜比全景聲|杜比|Dolby[\s.\-]*Vision|Dolby[\s.\-]*Atmos|DoVi|DV|HDR10\+|HDR10|HDR[\s._\-]*Vivid|菁彩HDR|HDR|HLG|Atmos|REMUX|TrueHD|FLAC|DTS[\s.\-]*HD(?:\s*MA)?)`,
	)
	reRawNoSubClause = regexp.MustCompile(`(?:纯|純)?生肉`)

	// 否定季集保护（如 "不包含 第二季" / "不包括第二季" / "不含 第2集"）
	reNegatedSeasonEp = regexp.MustCompile(
		`(?:不包含|不包括|不含|非|无|無)\s*第?\s*[0-9一二三四五六七八九十百零两兩〇]+\s*(?:[-~～–—至]\s*第?\s*[0-9一二三四五六七八九十百零两兩〇]+\s*)?[季集话話期幕]`,
	)

	// 独立正向 DIY 检测（排除否定前缀）
	reDIYToken  = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])DIY(?:$|[^A-Za-z0-9])`)
	reDIYNegPre = regexp.MustCompile(`(?i)(?:并非|並非|不是|非|没有|沒有|无|無|未|无需|無需|不含|不包含|不包括|禁止|\bno|\bnot|\bnon[- ]?)\s*$`)
)

var negationFastCheckAC = newACAutomaton(buildHintPatterns([]string{
	"非", "无", "無", "不含", "不包", "没有", "沒有", "未带", "未帶", "未含", "未收", "未附", "未内", "未內", "未配",
	"无需", "無需", "禁止", "禁", "缺", "并非", "並非", "不是", "生肉",
	"diy", "no", "not", "non",
}), true)

// hasNegTargetPrefixAt 检查 text[j:] 是否以真实的英文否定目标词开头（diy/dolby/dovi/dv/dts/hdr/hlg/atmos/remux/truehd/flac）
// 或非 ASCII 中文字符，彻底排除日语助词 "Sousou no Frieren" / 英文片名 "no Hero" / "no Time" / "no Dark" 等触发巨型正则！
func hasNegTargetPrefixAt(text string, j int) bool {
	if j >= len(text) {
		return false
	}
	b0 := text[j]
	if b0 >= 0x80 {
		return true
	}
	if b0 >= 'A' && b0 <= 'Z' {
		b0 += 'a' - 'A'
	}
	rem := len(text) - j
	if rem < 2 {
		return false
	}
	b1 := text[j+1]
	if b1 >= 'A' && b1 <= 'Z' {
		b1 += 'a' - 'A'
	}
	switch b0 {
	case 'd':
		// diy / dolby / dovi / dv / dts
		switch b1 {
		case 'v':
			return rem == 2 || !isASCIIAlphaNum(text[j+2])
		case 'i':
			return rem >= 3 && (text[j+2] == 'y' || text[j+2] == 'Y')
		case 'o':
			return rem >= 4 && ((text[j+2] == 'v' || text[j+2] == 'V') || (text[j+2] == 'l' || text[j+2] == 'L'))
		case 't':
			return rem >= 3 && (text[j+2] == 's' || text[j+2] == 'S')
		}
		return false
	case 'h':
		// hdr / hlg
		return rem >= 3 && ((b1 == 'd' && (text[j+2] == 'r' || text[j+2] == 'R')) || (b1 == 'l' && (text[j+2] == 'g' || text[j+2] == 'G')))
	case 'a':
		// atmos
		return rem >= 5 && b1 == 't' && (text[j+2] == 'm' || text[j+2] == 'M')
	case 'r':
		// remux
		return rem >= 5 && b1 == 'e' && (text[j+2] == 'm' || text[j+2] == 'M')
	case 't':
		// truehd
		return rem >= 6 && b1 == 'r' && (text[j+2] == 'u' || text[j+2] == 'U')
	case 'f':
		// flac
		return rem >= 4 && b1 == 'l' && (text[j+2] == 'a' || text[j+2] == 'A')
	default:
		return false
	}
}

// hasAdjacentNegTrigger 极速 O(N) DFA 预检是否存在真实可否定搭配：
// 1) 任意中文否定词（如 无/非/不含/并非/没有），且排除高频无关固定词（禁转/无损/无水印/无删减/无职/非常/非凡）后紧跟可否定目标或季集；
// 2) 英文词边界 \bno\b / \bnot\b / \bnon 且紧随 0~4 字节分隔符后即为精确目标词前缀或中文字符，
// 彻底排除日语助词 "Sousou no Frieren" + 后续 "[简繁字幕]" 跨句误触发正则！
func hasAdjacentNegTrigger(text string, allowDIY bool) bool {
	if text == "" {
		return false
	}
	found := false
	negationFastCheckAC.Walk(text, func(start, end, _ int) bool {
		b0 := text[start]
		if b0 >= 0x80 {
			// 跳过高频无关 PT/片名固定组合，避免触发正则回溯：禁转/禁轉、无损/無損、无水印/無水印、无删减/無刪減、无职/無職、非常、非凡
			if end-start == 3 && end+3 <= len(text) {
				if b0 == 0xE7 && text[start+1] == 0xA6 && text[start+2] == 0x81 { // 禁
					if text[end] == 0xE8 && text[end+1] == 0xBD && (text[end+2] == 0xAC || text[end+2] == 0x89) { // 转/轉
						return true
					}
				} else if (b0 == 0xE6 && text[start+1] == 0x97 && text[start+2] == 0xA0) || // 无
					(b0 == 0xE7 && text[start+1] == 0x84 && text[start+2] == 0xA1) { // 無
					tail := text[end:]
					if strings.HasPrefix(tail, "损") || strings.HasPrefix(tail, "損") ||
						strings.HasPrefix(tail, "水") || strings.HasPrefix(tail, "删") || strings.HasPrefix(tail, "刪") ||
						strings.HasPrefix(tail, "职") || strings.HasPrefix(tail, "職") || strings.HasPrefix(tail, "间") || strings.HasPrefix(tail, "間") {
						return true
					}
				} else if b0 == 0xE9 && text[start+1] == 0x9D && text[start+2] == 0x9E { // 非
					tail := text[end:]
					if strings.HasPrefix(tail, "常") || strings.HasPrefix(tail, "凡") || strings.HasPrefix(tail, "自") || strings.HasPrefix(tail, "法") {
						return true
					}
				}
			}
			found = true
			return false
		}
		if (b0 == 'd' || b0 == 'D') && end-start == 3 {
			if allowDIY && hasASCIIWordBoundary(text, start, end) {
				found = true
				return false
			}
			return true
		}
		// no / not / non：要求左词边界，且紧跟 <=4 个空白/标点后必须是精确目标词前缀或 UTF-8 中文
		if start > 0 && isASCIIAlphaNum(text[start-1]) {
			return true
		}
		if end-start == 4 || text[start+1] == 'o' || text[start+1] == 'O' {
			// "non" 允许无分隔连写（如 "nonDIY"），"no"/"not" 需非字母数字右边界
			isNon := end-start == 3 && (text[start+2] == 'n' || text[start+2] == 'N')
			if !isNon && end < len(text) && isASCIIAlphaNum(text[end]) {
				return true
			}
			lim := end + 4
			if lim > len(text) {
				lim = len(text)
			}
			j := end
			for j < lim {
				c := text[j]
				if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == ':' || c == '/' || c == '.' || c == '_' || c == '-' {
					j++
					continue
				}
				if c == 0xEF && j+2 < len(text) && text[j+1] == 0xBC && text[j+2] == 0x9A { // 中文冒号 '：'
					j += 3
					continue
				}
				break
			}
			if hasNegTargetPrefixAt(text, j) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

var negationTargetAC = newACAutomaton(buildHintPatterns([]string{
	"diy", "国语", "國語", "国配", "國配", "粤语", "粵語", "粤配", "粵配", "特效", "中字", "中文", "简繁", "簡繁", "简体", "簡體", "繁体", "繁體", "字幕", "字", "生肉",
	"杜比", "dolby", "dovi", "dv", "hdr", "hlg", "vivid", "菁彩", "atmos", "remux", "truehd", "flac", "dts",
	"季", "集", "话", "話", "期", "幕",
}), true)

// AnalyzeNegationAndDescription 执行 Stage 3 否定作用域与说明长尾隔离。
// 可同时传入主标题与副标题，将明确否定的特征收集进 NegatedFeatures，并输出安全隔离后的副标题文本。
func AnalyzeNegationAndDescription(title, subtitle string) NegationResult {
	var res NegationResult

	// 快速识别 DMHY/Nyaa RSS 的 HTML 详情页正文：严禁把 HTML 富文本正文送入片名/季集/变体提取！
	if subtitle != "" && looksLikeHTMLSubtitle(subtitle) {
		res.IsHTMLSubtitle = true
		if hasAdjacentNegTrigger(title, false) && negationTargetAC.ContainsAny(title) {
			scanNegationInto(title, &res.Negated)
		}
		return res
	}

	// 快速短路：绝大多数普通标题+空副标题不含否定触发词或不含可否定目标词，双 DFA 交集 O(N) 一次跳过全部正则
	cleanSub := ""
	tagSub := ""
	if subtitle != "" {
		cleanSub, tagSub = isolateSubtitleHeaderAndTags(subtitle)
	}
	titleHasNeg := hasAdjacentNegTrigger(title, false) && negationTargetAC.ContainsAny(title)
	subHasNeg := tagSub != "" && hasAdjacentNegTrigger(tagSub, true) && negationTargetAC.ContainsAny(tagSub)
	if !titleHasNeg && !subHasNeg {
		res.CleanSubtitle = cleanSub
		res.TagSubtitle = tagSub
		return res
	}

	// 1. 从主标题和副标题提取结构化否定特征
	if titleHasNeg {
		scanNegationInto(title, &res.Negated)
	}
	if subHasNeg {
		// 先检查正向 DIY（只要存在任意一处未被否定前缀修饰的 DIY，如 "非DIY原盘对照；本版DIY国语音轨"，就判定为正向 DIY）
		for _, loc := range reDIYToken.FindAllStringIndex(tagSub, -1) {
			diyStart := loc[0]
			for diyStart < loc[1] && !isASCIIAlphaNum(tagSub[diyStart]) {
				diyStart++
			}
			prefix := tagSub[:diyStart]
			if !reDIYNegPre.MatchString(prefix) {
				res.HasPositiveDIY = true
				break
			}
		}
		subClauseMatched := scanNegationInto(tagSub, &res.Negated)
		if res.HasPositiveDIY {
			// 正向声明覆盖对照性否定
			res.Negated.NoDIY = false
		}
		if cleanSub != "" && (strings.Contains(cleanSub, "季") || strings.Contains(cleanSub, "集") || strings.Contains(cleanSub, "话") || strings.Contains(cleanSub, "話") || strings.Contains(cleanSub, "期") || strings.Contains(cleanSub, "幕")) && reNegatedSeasonEp.MatchString(cleanSub) {
			res.BlockedSeasonEpi = true
			cleanSub = reNegatedSeasonEp.ReplaceAllString(cleanSub, " ")
		}
		if subClauseMatched {
			if cleanSub == tagSub {
				replaced := strings.TrimSpace(reNegationClause.ReplaceAllString(tagSub, " "))
				cleanSub = replaced
				tagSub = replaced
			} else {
				if cleanSub != "" {
					cleanSub = strings.TrimSpace(reNegationClause.ReplaceAllString(cleanSub, " "))
				}
				tagSub = strings.TrimSpace(reNegationClause.ReplaceAllString(tagSub, " "))
			}
		}
	}
	res.CleanSubtitle = cleanSub
	res.TagSubtitle = tagSub
	return res
}

func maskDoubleNegation(text string) string {
	if text == "" {
		return text
	}
	if !strings.Contains(text, "非") && !strings.Contains(text, "不是") {
		return text
	}
	return reDoubleNegationClause.ReplaceAllString(text, " ")
}

func scanNegationInto(text string, neg *domain.NegatedFeatures) bool {
	if text == "" {
		return false
	}
	text = maskDoubleNegation(text)
	clauseMatched := false
	if matches := reNegationClause.FindAllStringSubmatchIndex(text, -1); len(matches) > 0 {
		clauseMatched = true
		for _, m := range matches {
			if len(m) < 4 {
				continue
			}
			full := strings.TrimSpace(text[m[0]:m[1]])
			target := strings.ToLower(strings.TrimSpace(text[m[2]:m[3]]))
			neg.RawTerms = appendUnique(neg.RawTerms, full)
			switch {
			case strings.Contains(target, "diy"):
				neg.NoDIY = true
			case strings.Contains(target, "国语") || strings.Contains(target, "國語") || strings.Contains(target, "国配") || strings.Contains(target, "國配"):
				neg.NoMandarin = true
			case strings.Contains(target, "粤语") || strings.Contains(target, "粵語") || strings.Contains(target, "粤配") || strings.Contains(target, "粵配"):
				neg.NoCantonese = true
			case strings.Contains(target, "特效"):
				neg.NoEffectSub = true
			case strings.Contains(target, "中字") || strings.Contains(target, "中文") || strings.Contains(target, "简繁") || strings.Contains(target, "簡繁") || strings.Contains(target, "字幕"):
				neg.NoChineseSub = true
			case target == "字":
				if strings.HasPrefix(full, "无") || strings.HasPrefix(full, "無") || strings.HasPrefix(full, "没有") || strings.HasPrefix(full, "沒有") || strings.HasPrefix(full, "缺") || strings.HasPrefix(full, "不含") {
					neg.NoChineseSub = true
				}
			case strings.Contains(target, "全景声") || strings.Contains(target, "全景聲") || target == "atmos" || strings.Contains(target, "atmos"):
				neg.NoAtmos = true
			case strings.Contains(target, "杜比") || target == "dv" || target == "dovi" || strings.Contains(target, "vision"):
				neg.NoDV = true
			case strings.HasPrefix(target, "hdr") || target == "hlg" || strings.Contains(target, "vivid") || strings.Contains(target, "菁彩"):
				neg.NoHDR = true
			case target == "remux":
				neg.NoRemux = true
			}
		}
	}
	if strings.Contains(text, "生肉") {
		for _, loc := range reRawNoSubClause.FindAllStringIndex(text, -1) {
			if loc[0] >= 3 && (strings.HasSuffix(text[:loc[0]], "非") || strings.HasSuffix(text[:loc[0]], "不是")) {
				continue
			}
			tail := text[loc[1]:]
			if loc[1]-loc[0] == 6 && (strings.HasPrefix(tail, "压制") || strings.HasPrefix(tail, "壓制") ||
				strings.HasPrefix(tail, "片源") || strings.HasPrefix(tail, "转制") ||
				strings.HasPrefix(tail, "轉製") || strings.HasPrefix(tail, "自压") || strings.HasPrefix(tail, "自壓")) {
				continue
			}
			neg.RawTerms = appendUnique(neg.RawTerms, text[loc[0]:loc[1]])
			neg.NoChineseSub = true
		}
	}
	if (clauseMatched || strings.Contains(text, "简体") || strings.Contains(text, "簡體") || strings.Contains(text, "繁体") || strings.Contains(text, "繁體")) &&
		(strings.ContainsAny(text, "/,&") || strings.Contains(text, "、") || strings.Contains(text, "，") || strings.Contains(text, "与") || strings.Contains(text, "和")) {
		scanChainedNegation(text, neg)
	}
	return clauseMatched
}

// looksLikeHTMLSubtitle 极速零分配判断副标题是否为 RSS HTML 富文本正文（如 DMHY/Nyaa 详情 HTML）。
func looksLikeHTMLSubtitle(s string) bool {
	if strings.IndexByte(s, '<') < 0 {
		return false
	}
	// 仅扫前 512 字节即可 100% 识别 HTML 富文本，避免超长文本开销
	scan := s
	if len(scan) > 512 {
		scan = scan[:512]
	}
	return containsFoldASCII(scan, "<p") ||
		containsFoldASCII(scan, "<div") ||
		containsFoldASCII(scan, "<span") ||
		containsFoldASCII(scan, "<a ") ||
		containsFoldASCII(scan, "<img") ||
		containsFoldASCII(scan, "<br") ||
		containsFoldASCII(scan, "<hr") ||
		containsFoldASCII(scan, "<strong") ||
		containsFoldASCII(scan, "<table")
}

const chainedNegTokenAlt = `(?:` +
	`[国國粤粵][语語配]|简繁字幕|簡繁字幕|简繁|簡繁|简体|簡體|繁体|繁體|中文|中字|字幕|特效字幕|特效|DIY|` +
	`Dolby[\s.\-]*Vision|Dolby[\s.\-]*Atmos|杜比[视視]界|杜比全景[声聲]|杜比|DoVi|DV|` +
	`HDR10\+|HDR10|HDR[\s._\-]*Vivid|菁彩HDR|HDR|HLG|Atmos|REMUX|TrueHD|FLAC|DTS[\s.\-]*HD(?:\s*MA)?` +
	`)`

var (
	reChainedNegSlash = regexp.MustCompile(
		`(?i)(?:并非|並非|不是|不包含|不包括|不含|没有|沒有|未带|未帶|未含|未收录|未收錄|未附|无需|無需|禁止|禁|无|無|非|缺)\s*` +
			chainedNegTokenAlt + `(?:\s*[/、,，&与和]\s*` + chainedNegTokenAlt + `)+`,
	)
	reChainedNegToken = regexp.MustCompile(`(?i)` + chainedNegTokenAlt)
)

func scanChainedNegation(text string, neg *domain.NegatedFeatures) {
	for _, clause := range reChainedNegSlash.FindAllString(text, -1) {
		for _, tok := range reChainedNegToken.FindAllString(clause, -1) {
			low := strings.ToLower(tok)
			switch {
			case strings.Contains(low, "diy"):
				neg.NoDIY = true
			case strings.Contains(low, "国") || strings.Contains(low, "國"):
				neg.NoMandarin = true
			case strings.Contains(low, "粤") || strings.Contains(low, "粵"):
				neg.NoCantonese = true
			case strings.Contains(low, "特效"):
				neg.NoEffectSub = true
			case strings.Contains(low, "中字") || strings.Contains(low, "中文") || strings.Contains(low, "简") || strings.Contains(low, "簡") || strings.Contains(low, "繁") || strings.Contains(low, "字幕"):
				neg.NoChineseSub = true
			case strings.Contains(low, "全景声") || strings.Contains(low, "全景聲") || strings.Contains(low, "atmos"):
				neg.NoAtmos = true
			case strings.Contains(low, "杜比") || low == "dv" || low == "dovi" || strings.Contains(low, "vision"):
				neg.NoDV = true
			case strings.HasPrefix(low, "hdr") || low == "hlg" || strings.Contains(low, "vivid") || strings.Contains(low, "菁彩"):
				neg.NoHDR = true
			case low == "remux":
				neg.NoRemux = true
			}
		}
	}
}

var (
	descInfoCutoffAC = newACAutomaton(buildHintPatterns([]string{
		"剧情", "劇情", "类型", "類型", "类别", "類別", "主演", "演员", "演員", "导演", "導演",
		"编剧", "編劇", "简介", "簡介", "备注", "備註", "豆瓣", "上映", "首播",
		"官组招人", "官組招人", "转发求种", "轉發求種", "招募",
	}), false)
	tagInfoCutoffAC = newACAutomaton(buildHintPatterns([]string{
		"剧情", "劇情", "简介", "簡介", "备注", "備註",
		"官组招人", "官組招人", "转发求种", "轉發求種", "招募",
	}), false)
	descNoiseAC = newACAutomaton(buildHintPatterns([]string{
		"预计", "預計", "计划", "計劃", "每周", "每週", "将于", "將於", "下周", "下週",
		"预告", "預告", "另见", "另見", "另附", "附赠", "附贈", "前情", "回顾", "回顧",
		"播出进度", "更新至", "更新到", "招人", "招募",
	}), false)
)

// isolateSubtitleHeaderAndTags 返回两份隔离文本：
// - cleanSub：严格截断 类型/导演/主演/简介/备注 与噪声段（保护片名/季集零污染）；
// - tagSub：保留 导演/主演/类型 段落中的尾部字幕/音轨/杜比标签，仅截断 剧情/简介/备注/招人 长尾。
func isolateSubtitleHeaderAndTags(subtitle string) (cleanSub string, tagSub string) {
	sub := strings.TrimSpace(subtitle)
	if sub == "" {
		return "", ""
	}
	hasCutoff := descInfoCutoffAC.ContainsAny(sub)
	hasNoise := descNoiseAC.ContainsAny(sub)
	// 快速短路：绝大多数短副标题既不含 `|`/`｜`/`\n` 也不含说明长尾/噪声，零切片分配直接返回
	if !hasCutoff && !hasNoise && !strings.ContainsAny(sub, "|\n\r") && !strings.Contains(sub, "｜") {
		return sub, sub
	}
	hasTagCutoff := hasCutoff && tagInfoCutoffAC.ContainsAny(sub)
	if !strings.ContainsAny(sub, "|\n\r") && !strings.Contains(sub, "｜") {
		// 单段含截断或噪声：零 sections/kept 切片分配直出
		cSec, tSec, rescued := isolateSubtitleSection(sub, hasCutoff, hasTagCutoff, hasNoise)
		if rescued != "" {
			if cSec != "" {
				cSec = cSec + " | " + rescued
			} else {
				cSec = rescued
			}
		}
		return cSec, tSec
	}
	sections := splitSubtitleSections(sub)
	var keptClean []string
	var keptTag []string
	for _, sec := range sections {
		sec = strings.TrimSpace(sec)
		if sec == "" {
			continue
		}
		cSec, tSec, rescued := isolateSubtitleSection(sec, hasCutoff, hasTagCutoff, hasNoise)
		if tSec != "" {
			keptTag = append(keptTag, tSec)
		}
		if cSec != "" {
			keptClean = append(keptClean, cSec)
		}
		if rescued != "" {
			keptClean = append(keptClean, rescued)
		}
	}
	return strings.Join(keptClean, " | "), strings.Join(keptTag, " | ")
}

func isolateSubtitleSection(sec string, hasCutoff, hasTagCutoff, hasNoise bool) (cSec, tSec, rescued string) {
	// tagSub 分支：仅在 剧情/简介/备注/招人 处截断，保留 导演/主演/类型 后附带的标签
	tSec = sec
	if hasTagCutoff {
		if loc := reTagInfoCutoff.FindStringIndex(tSec); loc != nil {
			tSec = strings.TrimSpace(tSec[:loc[0]])
		}
	}
	if tSec != "" && hasNoise && strings.IndexByte(tSec, '/') < 0 && !strings.Contains(tSec, "[") && !strings.Contains(tSec, "中字") && !strings.Contains(tSec, "字幕") && !strings.Contains(tSec, "简繁") && !strings.Contains(tSec, "杜比") && descNoiseAC.ContainsAny(tSec) {
		tSec = ""
	}

	// cleanSub 分支：遇到类型/类别/主演/导演/简介/豆瓣等说明前缀，先在前缀处截断保护片名零污染
	cSec = sec
	var rescuedTail []string
	if hasCutoff {
		if loc := reDescInfoCutoff.FindStringIndex(cSec); loc != nil {
			matchedHead := cSec[loc[0]:loc[1]]
			tail := cSec[loc[1]:]
			cSec = strings.TrimSpace(cSec[:loc[0]])
			if reStructuredMetaCutoff.MatchString(matchedHead) && tail != "" {
				if tloc := reTagInfoCutoff.FindStringIndex(tail); tloc != nil {
					tail = tail[:tloc[0]]
				}
				for _, seg := range strings.Split(tail, "/") {
					seg = strings.TrimSpace(strings.Trim(seg, "[]【】()（）* "))
					if seg == "" || len([]rune(seg)) > 40 {
						continue
					}
					if descNoiseAC.ContainsAny(seg) || reNegatedSeasonEp.MatchString(seg) {
						continue
					}
					if reStructuredTailSeasonEp.MatchString(seg) {
						rescuedTail = append(rescuedTail, seg)
					}
				}
			}
		}
	}
	if cSec != "" && hasNoise && strings.IndexByte(cSec, '/') < 0 && descNoiseAC.ContainsAny(cSec) {
		cSec = ""
	}
	if len(rescuedTail) > 0 {
		rescued = strings.Join(rescuedTail, " / ")
	}
	return cSec, tSec, rescued
}

func splitSubtitleSections(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == '|' || r == '｜' || r == '\n' || r == '\r'
	})
}

func appendUnique(slice []string, item string) []string {
	for _, x := range slice {
		if x == item {
			return slice
		}
	}
	return append(slice, item)
}
