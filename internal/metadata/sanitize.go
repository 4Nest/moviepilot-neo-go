package metadata

import (
	"html"
	"regexp"
	"strings"
)

var (
	reHTMLScript  = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	reHTMLStyle   = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	// 块级/换行标签替换为空格，防止相邻段落或句尾单词粘连。
	reHTMLBlockTag = regexp.MustCompile(`(?i)</?(?:br|p|div|li|ul|ol|blockquote|hr|h[1-6]|tr|section|article|header|footer|pre)(?:\s+[a-zA-Z_:@][a-zA-Z0-9_.:-]*(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'=<>` + "`" + `]+))?)*\s*/?>`)
	// 其余合法 HTML 标签替换为空串，避免在标点符号前凭空引入多余空格，同时不对 `1 < 2`、`a<b && c>d` 或 `<普通非标签文本>` 产生误伤。
	reHTMLInlineTag = regexp.MustCompile(`</?[a-zA-Z][a-zA-Z0-9:-]*(?:\s+[a-zA-Z_:@][a-zA-Z0-9_.:-]*(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'=<>` + "`" + `]+))?)*\s*/?>`)
)

func stripHTMLTagsToPlain(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	s = reHTMLScript.ReplaceAllString(s, " ")
	s = reHTMLStyle.ReplaceAllString(s, " ")
	s = reHTMLComment.ReplaceAllString(s, " ")
	s = reHTMLBlockTag.ReplaceAllString(s, " ")
	s = reHTMLInlineTag.ReplaceAllString(s, "")
	return s
}

// SanitizePlainTextOverview 将外部元数据简介/描述中的原始 HTML 标签、二次实体编码标签与 HTML 实体清洗为干净纯文本，
// 保留 `1 < 2`、`<普通非标签文本>` 等非标签内容，并折叠多余空白符。
func SanitizePlainTextOverview(raw string) string {
	if raw == "" {
		return ""
	}
	s := raw
	if strings.Contains(s, "<") {
		s = stripHTMLTagsToPlain(s)
	}
	if strings.Contains(s, "&") {
		s = html.UnescapeString(s)
		// 防止上游返回 `&lt;i&gt;...&lt;/i&gt;` / `&lt;br&gt;` 等二次实体编码标签在解码后残留。
		if strings.Contains(s, "<") {
			s = stripHTMLTagsToPlain(s)
		}
	}
	// strings.Fields 按任意 Unicode 空白符（含空格、\r、\n、\t、\u00a0、\u3000）拆分并折叠为单个空格。
	return strings.Join(strings.Fields(s), " ")
}

func sanitizeDiscoverItemsInPlace(items []DiscoverItem) {
	for i := range items {
		if items[i].Overview != "" {
			items[i].Overview = SanitizePlainTextOverview(items[i].Overview)
		}
	}
}

func sanitizeEpisodeAirInfosInPlace(eps []EpisodeAirInfo) {
	for i := range eps {
		if eps[i].Overview != "" {
			eps[i].Overview = SanitizePlainTextOverview(eps[i].Overview)
		}
	}
}

func sanitizeScrapeResult(res *ScrapeResult) {
	if res == nil {
		return
	}
	if res.Media != nil && res.Media.Overview != "" {
		res.Media.Overview = SanitizePlainTextOverview(res.Media.Overview)
	}
	sanitizeEpisodeAirInfosInPlace(res.Calendar)
	for i := range res.Seasons {
		if res.Seasons[i].Overview != "" {
			res.Seasons[i].Overview = SanitizePlainTextOverview(res.Seasons[i].Overview)
		}
		sanitizeEpisodeAirInfosInPlace(res.Seasons[i].Episodes)
	}
}
