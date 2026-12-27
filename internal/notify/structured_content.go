package notify

import (
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// 结构化通知内容宿主安全硬上限（防止超长报文、滥用链接或资源耗尽）。
const (
	StructuredMaxFields          = 32
	StructuredMaxBlocks          = 12
	StructuredMaxLinks           = 10
	StructuredMaxBlockLines      = 30
	StructuredMaxBlockChars      = 1500
	StructuredMaxTitleRunes      = 256
	StructuredMaxSubtitleRunes   = 512
	StructuredMaxFieldLabelRunes = 64
	StructuredMaxFieldValueRunes = 512
	StructuredMaxLinkLabelRunes  = 128
	StructuredMaxLinkURLRunes    = 2048
	StructuredMaxFooterRunes     = 256
	StructuredMaxPlainTextRunes  = 6000
)

// RenderedNotificationContent 表示结构化通知经安全清洗截断后的多渠道渲染结果。
type RenderedNotificationContent struct {
	Sanitized     *domain.NotificationContent
	Title         string
	PlainText     string
	RichHTML      string
	Markdown      string
	WebhookJSON   map[string]any
	FirstSafeLink string
	OmitImage     bool
}

func truncateStructuredRunes(s string, maxRunes int, withEllipsis bool) string {
	trimmed := strings.TrimSpace(s)
	if maxRunes <= 0 || trimmed == "" {
		return trimmed
	}
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	rs := []rune(trimmed)
	if withEllipsis && maxRunes > 1 {
		return string(rs[:maxRunes-1]) + "…"
	}
	return string(rs[:maxRunes])
}

// IsSafeStructuredLinkURL 严格校验链接仅允许 http:// 或 https://，拒绝 javascript:/data:/file: 等危险协议。
func IsSafeStructuredLinkURL(raw string) bool {
	cleaned := strings.TrimSpace(reCtrlCharsStrip.ReplaceAllString(raw, ""))
	if cleaned == "" || utf8.RuneCountInString(cleaned) > StructuredMaxLinkURLRunes {
		return false
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

func normalizeImagePolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "omit":
		return "omit"
	case "prefer":
		return "prefer"
	default:
		return "auto"
	}
}

// SanitizeNotificationContent 对插件或业务传入的结构化通知内容执行链接白名单校验、图片策略规范化与安全硬上限截断。
func SanitizeNotificationContent(in *domain.NotificationContent) *domain.NotificationContent {
	if in == nil {
		return nil
	}
	out := &domain.NotificationContent{
		Title:       truncateStructuredRunes(in.Title, StructuredMaxTitleRunes, true),
		Subtitle:    truncateStructuredRunes(in.Subtitle, StructuredMaxSubtitleRunes, true),
		Summary:     truncateStructuredRunes(in.Summary, StructuredMaxSubtitleRunes, true),
		Footer:      truncateStructuredRunes(in.Footer, StructuredMaxFooterRunes, true),
		ImagePolicy: normalizeImagePolicy(in.ImagePolicy),
	}

	if len(in.Fields) > 0 {
		limit := len(in.Fields)
		if limit > StructuredMaxFields {
			limit = StructuredMaxFields
		}
		fields := make([]domain.NotificationField, 0, limit)
		for i := 0; i < limit; i++ {
			f := in.Fields[i]
			label := truncateStructuredRunes(f.Label, StructuredMaxFieldLabelRunes, true)
			val := truncateStructuredRunes(f.Value, StructuredMaxFieldValueRunes, true)
			if label == "" && val == "" {
				continue
			}
			fields = append(fields, domain.NotificationField{
				Label:  label,
				Value:  val,
				Short:  f.Short,
				Inline: f.Inline,
			})
		}
		if len(fields) > 0 {
			out.Fields = fields
		}
	}

	if len(in.Blocks) > 0 {
		limit := len(in.Blocks)
		if limit > StructuredMaxBlocks {
			limit = StructuredMaxBlocks
		}
		blocks := make([]domain.NotificationBlock, 0, limit)
		for i := 0; i < limit; i++ {
			blk := in.Blocks[i]
			blkTitle := truncateStructuredRunes(blk.Title, StructuredMaxTitleRunes, true)
			maxLines := StructuredMaxBlockLines
			if blk.MaxLines > 0 && blk.MaxLines < maxLines {
				maxLines = blk.MaxLines
			}
			maxChars := StructuredMaxBlockChars
			if blk.MaxChars > 0 && blk.MaxChars < maxChars {
				maxChars = blk.MaxChars
			}

			var textLines []string
			if t := strings.TrimSpace(strings.ReplaceAll(blk.Text, "\r\n", "\n")); t != "" {
				for _, ln := range strings.Split(t, "\n") {
					if s := strings.TrimSpace(ln); s != "" {
						textLines = append(textLines, s)
					}
				}
			}
			var explicitLines []string
			for _, ln := range blk.Lines {
				for _, sub := range strings.Split(strings.ReplaceAll(ln, "\r\n", "\n"), "\n") {
					if s := strings.TrimSpace(sub); s != "" {
						explicitLines = append(explicitLines, s)
					}
				}
			}

			var rawLines []string
			switch {
			case len(textLines) > 0 && len(explicitLines) > 0 && slices.Equal(textLines, explicitLines):
				// 已由前一次 SanitizeNotificationContent 回填到 Text 与 Lines，保持幂等仅保留一份
				rawLines = textLines
			case len(textLines) > 0 && len(explicitLines) > 0:
				rawLines = make([]string, 0, len(textLines)+len(explicitLines))
				rawLines = append(rawLines, textLines...)
				rawLines = append(rawLines, explicitLines...)
			case len(textLines) > 0:
				rawLines = textLines
			default:
				rawLines = explicitLines
			}

			alreadyTruncated := len(rawLines) == maxLines+1 && rawLines[maxLines] == "…"
			truncatedLines := false
			if !alreadyTruncated && len(rawLines) > maxLines {
				rawLines = rawLines[:maxLines]
				truncatedLines = true
			}
			joined := strings.Join(rawLines, "\n")
			if truncatedLines {
				joined += "\n…"
			}
			if utf8.RuneCountInString(joined) > maxChars {
				joined = truncateStructuredRunes(joined, maxChars, true)
			}
			if blkTitle == "" && joined == "" {
				continue
			}
			finalLines := strings.Split(joined, "\n")
			blocks = append(blocks, domain.NotificationBlock{
				Title:     blkTitle,
				Text:      joined,
				Lines:     finalLines,
				Collapsed: blk.Collapsed,
				MaxLines:  maxLines,
				MaxChars:  maxChars,
			})
		}
		if len(blocks) > 0 {
			out.Blocks = blocks
		}
	}

	if len(in.Links) > 0 {
		links := make([]domain.NotificationLink, 0, min(len(in.Links), StructuredMaxLinks))
		for _, lk := range in.Links {
			if len(links) >= StructuredMaxLinks {
				break
			}
			rawURL := strings.TrimSpace(reCtrlCharsStrip.ReplaceAllString(lk.URL, ""))
			if !IsSafeStructuredLinkURL(rawURL) {
				continue
			}
			label := truncateStructuredRunes(lk.Label, StructuredMaxLinkLabelRunes, true)
			if label == "" {
				label = "查看链接"
			}
			links = append(links, domain.NotificationLink{
				Label: label,
				URL:   rawURL,
			})
		}
		if len(links) > 0 {
			out.Links = links
		}
	}

	return out
}

// RenderNotificationPlainText 将结构化通知无损回退为清晰规整的纯文本（返回 title 与 body）。
func RenderNotificationPlainText(in *domain.NotificationContent) (title string, text string) {
	return renderNotificationPlainTextSanitized(SanitizeNotificationContent(in))
}

func renderNotificationPlainTextSanitized(c *domain.NotificationContent) (title string, text string) {
	if c == nil {
		return "", ""
	}
	title = c.Title
	var sections []string

	if c.Subtitle != "" {
		sections = append(sections, c.Subtitle)
	}
	if c.Summary != "" && c.Summary != c.Subtitle {
		sections = append(sections, c.Summary)
	}
	if len(c.Fields) > 0 {
		lines := make([]string, 0, len(c.Fields))
		for _, f := range c.Fields {
			switch {
			case f.Label != "" && f.Value != "":
				lines = append(lines, f.Label+"："+f.Value)
			case f.Label != "":
				lines = append(lines, f.Label)
			default:
				lines = append(lines, f.Value)
			}
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	for _, blk := range c.Blocks {
		header := blk.Title
		if blk.Collapsed && header != "" {
			header = "▸ " + header
		}
		switch {
		case header != "" && blk.Text != "":
			sections = append(sections, header+"\n"+blk.Text)
		case header != "":
			sections = append(sections, header)
		case blk.Text != "":
			sections = append(sections, blk.Text)
		}
	}
	if len(c.Links) > 0 {
		lines := make([]string, 0, len(c.Links))
		for _, lk := range c.Links {
			lines = append(lines, lk.Label+"："+lk.URL)
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	if c.Footer != "" {
		sections = append(sections, c.Footer)
	}
	text = truncateStructuredRunes(strings.Join(sections, "\n\n"), StructuredMaxPlainTextRunes, true)
	return title, text
}

// RenderNotificationRichHTML 将结构化通知渲染为符合 Neo 规范的 Telegram Rich HTML 卡片：
// - 无衬线标题 <p><b>...</b></p>（绝不使用 <h1>-<h6>）；
// - 短字段自动成对排布为 4 列紧凑表 <table bordered striped compact>，长字段跨列 colspan="3"；
// - collapsed=true 的诊断块渲染为 <details><summary>...</summary><p>...</p></details>（经降级器可安全降级，绝不输出 <blockquote>）；
// - 全部用户文本严格 HTML 转义，链接严格仅放行 http/https。
func RenderNotificationRichHTML(in *domain.NotificationContent) string {
	return renderNotificationRichHTMLSanitized(SanitizeNotificationContent(in))
}

func renderNotificationRichHTMLSanitized(c *domain.NotificationContent) string {
	if c == nil {
		return ""
	}
	var blocks []string

	if c.Title != "" {
		blocks = append(blocks, "<p><b>"+html.EscapeString(c.Title)+"</b></p>")
	}
	if c.Subtitle != "" {
		blocks = append(blocks, "<p><i>"+strings.ReplaceAll(html.EscapeString(c.Subtitle), "\n", "<br>")+"</i></p>")
	}
	if c.Summary != "" && c.Summary != c.Subtitle {
		blocks = append(blocks, "<p>"+strings.ReplaceAll(html.EscapeString(c.Summary), "\n", "<br>")+"</p>")
	}

	if len(c.Fields) > 0 {
		blocks = append(blocks, renderStructuredFieldsRichHTML(c.Fields))
	}

	for _, blk := range c.Blocks {
		bodyHTML := strings.ReplaceAll(html.EscapeString(blk.Text), "\n", "<br>")
		if blk.Collapsed {
			summary := blk.Title
			if summary == "" {
				summary = "展开诊断明细"
			}
			blocks = append(blocks, fmt.Sprintf("<details><summary>%s</summary><p>%s</p></details>",
				html.EscapeString(summary), bodyHTML))
			continue
		}
		if blk.Title != "" && bodyHTML != "" {
			blocks = append(blocks, fmt.Sprintf("<p><b>%s</b><br>%s</p>", html.EscapeString(blk.Title), bodyHTML))
		} else if blk.Title != "" {
			blocks = append(blocks, fmt.Sprintf("<p><b>%s</b></p>", html.EscapeString(blk.Title)))
		} else if bodyHTML != "" {
			blocks = append(blocks, fmt.Sprintf("<p>%s</p>", bodyHTML))
		}
	}

	if len(c.Links) > 0 {
		linkParts := make([]string, 0, len(c.Links))
		for _, lk := range c.Links {
			linkParts = append(linkParts, fmt.Sprintf(`<a href="%s">%s</a>`,
				html.EscapeString(lk.URL), html.EscapeString(lk.Label)))
		}
		blocks = append(blocks, "<hr/>\n<p>"+strings.Join(linkParts, " · ")+"</p>")
	}

	if c.Footer != "" {
		blocks = append(blocks, "<footer><sub>"+html.EscapeString(c.Footer)+"</sub></footer>")
	}

	if len(blocks) == 0 {
		return ""
	}
	return SanitizeForbiddenRichTags(strings.Join(blocks, "\n"))
}

func renderStructuredFieldsRichHTML(fields []domain.NotificationField) string {
	var shortFields, wideFields []domain.NotificationField
	for _, f := range fields {
		isShort := (f.Short || f.Inline) && utf8.RuneCountInString(f.Label) <= 10 && utf8.RuneCountInString(f.Value) <= 24
		if isShort {
			shortFields = append(shortFields, f)
		} else {
			wideFields = append(wideFields, f)
		}
	}

	var sb strings.Builder
	useFourCol := len(fields) >= 4 && len(shortFields) >= 2
	if useFourCol {
		sb.WriteString("<table bordered striped compact>\n")
		pairEnd := (len(shortFields) / 2) * 2
		for i := 0; i < pairEnd; i += 2 {
			a, b := shortFields[i], shortFields[i+1]
			sb.WriteString("<tr><td>")
			sb.WriteString(html.EscapeString(a.Label))
			sb.WriteString("</td><td><b>")
			sb.WriteString(html.EscapeString(a.Value))
			sb.WriteString("</b></td><td>")
			sb.WriteString(html.EscapeString(b.Label))
			sb.WriteString("</td><td><b>")
			sb.WriteString(html.EscapeString(b.Value))
			sb.WriteString("</b></td></tr>\n")
		}
		for _, w := range wideFields {
			sb.WriteString(`<tr><td>`)
			sb.WriteString(html.EscapeString(w.Label))
			sb.WriteString(`</td><td colspan="3">`)
			sb.WriteString(strings.ReplaceAll(html.EscapeString(w.Value), "\n", "<br>"))
			sb.WriteString("</td></tr>\n")
		}
		if pairEnd < len(shortFields) {
			rem := shortFields[len(shortFields)-1]
			sb.WriteString(`<tr><td>`)
			sb.WriteString(html.EscapeString(rem.Label))
			sb.WriteString(`</td><td colspan="3"><b>`)
			sb.WriteString(html.EscapeString(rem.Value))
			sb.WriteString("</b></td></tr>\n")
		}
		sb.WriteString("</table>")
		return sb.String()
	}

	sb.WriteString("<table bordered striped compact>\n")
	for _, f := range fields {
		sb.WriteString("<tr><td>")
		sb.WriteString(html.EscapeString(f.Label))
		sb.WriteString("</td><td>")
		sb.WriteString(strings.ReplaceAll(html.EscapeString(f.Value), "\n", "<br>"))
		sb.WriteString("</td></tr>\n")
	}
	sb.WriteString("</table>")
	return sb.String()
}

var mdEscapeReplacer = strings.NewReplacer(
	`\`, `\\`,
	`*`, `\*`,
	`_`, `\_`,
	"`", "\\`",
	`[`, `\[`,
	`]`, `\]`,
)

func escapeMarkdownText(s string) string {
	return mdEscapeReplacer.Replace(s)
}

// RenderNotificationMarkdown 将结构化通知渲染为安全转义的富 Markdown（适用于企业微信 Markdown / PushPlus Markdown 等渠道）。
func RenderNotificationMarkdown(in *domain.NotificationContent) string {
	return renderNotificationMarkdownSanitized(SanitizeNotificationContent(in))
}

func renderNotificationMarkdownSanitized(c *domain.NotificationContent) string {
	if c == nil {
		return ""
	}
	var sections []string

	if c.Subtitle != "" {
		sections = append(sections, "> "+escapeMarkdownText(c.Subtitle))
	}
	if c.Summary != "" && c.Summary != c.Subtitle {
		sections = append(sections, escapeMarkdownText(c.Summary))
	}
	if len(c.Fields) > 0 {
		lines := make([]string, 0, len(c.Fields))
		for _, f := range c.Fields {
			switch {
			case f.Label != "" && f.Value != "":
				lines = append(lines, fmt.Sprintf("- **%s**：%s", escapeMarkdownText(f.Label), escapeMarkdownText(f.Value)))
			case f.Label != "":
				lines = append(lines, fmt.Sprintf("- **%s**", escapeMarkdownText(f.Label)))
			default:
				lines = append(lines, "- "+escapeMarkdownText(f.Value))
			}
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	for _, blk := range c.Blocks {
		var parts []string
		if blk.Title != "" {
			prefix := "**" + escapeMarkdownText(blk.Title) + "**"
			if blk.Collapsed {
				prefix = "▸ " + prefix
			}
			parts = append(parts, prefix)
		}
		if blk.Text != "" {
			if blk.Collapsed {
				rawLines := strings.Split(blk.Text, "\n")
				quoted := make([]string, 0, len(rawLines))
				for _, ln := range rawLines {
					quoted = append(quoted, "> "+escapeMarkdownText(ln))
				}
				parts = append(parts, strings.Join(quoted, "\n"))
			} else {
				parts = append(parts, escapeMarkdownText(blk.Text))
			}
		}
		if len(parts) > 0 {
			sections = append(sections, strings.Join(parts, "\n"))
		}
	}
	if len(c.Links) > 0 {
		linkItems := make([]string, 0, len(c.Links))
		for _, lk := range c.Links {
			linkItems = append(linkItems, fmt.Sprintf("[%s](%s)", escapeMarkdownText(lk.Label), lk.URL))
		}
		sections = append(sections, strings.Join(linkItems, " · "))
	}
	if c.Footer != "" {
		sections = append(sections, "*"+escapeMarkdownText(c.Footer)+"*")
	}
	return strings.TrimSpace(strings.Join(sections, "\n\n"))
}

// RenderNotificationWebhookJSON 返回供 Webhook 渠道消费的脱敏结构化 JSON 对象。
func RenderNotificationWebhookJSON(in *domain.NotificationContent) map[string]any {
	return renderNotificationWebhookJSONSanitized(SanitizeNotificationContent(in))
}

func renderNotificationWebhookJSONSanitized(c *domain.NotificationContent) map[string]any {
	if c == nil {
		return nil
	}
	out := map[string]any{
		"image_policy": c.ImagePolicy,
	}
	if c.Title != "" {
		out["title"] = c.Title
	}
	if c.Subtitle != "" {
		out["subtitle"] = c.Subtitle
	}
	if c.Summary != "" {
		out["summary"] = c.Summary
	}
	if len(c.Fields) > 0 {
		fields := make([]map[string]any, 0, len(c.Fields))
		for _, f := range c.Fields {
			fields = append(fields, map[string]any{
				"label":  f.Label,
				"value":  f.Value,
				"short":  f.Short || f.Inline,
				"inline": f.Inline || f.Short,
			})
		}
		out["fields"] = fields
	}
	if len(c.Blocks) > 0 {
		blocks := make([]map[string]any, 0, len(c.Blocks))
		for _, b := range c.Blocks {
			blocks = append(blocks, map[string]any{
				"title":     b.Title,
				"text":      b.Text,
				"lines":     b.Lines,
				"collapsed": b.Collapsed,
			})
		}
		out["blocks"] = blocks
	}
	if len(c.Links) > 0 {
		links := make([]map[string]any, 0, len(c.Links))
		for _, lk := range c.Links {
			links = append(links, map[string]any{
				"label": lk.Label,
				"url":   lk.URL,
			})
		}
		out["links"] = links
	}
	if c.Footer != "" {
		out["footer"] = c.Footer
	}
	return out
}

// RenderNotificationContent 一次性产出清洗后的结构化通知对象及各渠道渲染视图。
func RenderNotificationContent(in *domain.NotificationContent) *RenderedNotificationContent {
	sanitized := SanitizeNotificationContent(in)
	if sanitized == nil {
		return nil
	}
	title, plainText := renderNotificationPlainTextSanitized(sanitized)
	firstLink := ""
	if len(sanitized.Links) > 0 {
		firstLink = sanitized.Links[0].URL
	}
	return &RenderedNotificationContent{
		Sanitized:     sanitized,
		Title:         title,
		PlainText:     plainText,
		RichHTML:      renderNotificationRichHTMLSanitized(sanitized),
		Markdown:      renderNotificationMarkdownSanitized(sanitized),
		WebhookJSON:   renderNotificationWebhookJSONSanitized(sanitized),
		FirstSafeLink: firstLink,
		OmitImage:     sanitized.ImagePolicy == "omit",
	}
}

// applyStructuredContentToMessage 在各渠道发送前统一把 msg.Content 的安全回退值、链接与图片策略融合到 msg 副本。
func applyStructuredContentToMessage(msg domain.NotificationMessage) (domain.NotificationMessage, *RenderedNotificationContent) {
	if msg.Content == nil {
		return msg, nil
	}
	rendered := RenderNotificationContent(msg.Content)
	if rendered == nil {
		return msg, nil
	}
	out := msg
	out.Content = rendered.Sanitized
	if strings.TrimSpace(out.Title) == "" && rendered.Title != "" {
		out.Title = rendered.Title
	}
	if strings.TrimSpace(out.Text) == "" && rendered.PlainText != "" {
		out.Text = rendered.PlainText
	}
	if strings.TrimSpace(out.Link) == "" && rendered.FirstSafeLink != "" {
		out.Link = rendered.FirstSafeLink
	}
	if rendered.OmitImage {
		out.Image = ""
		out.ImageData = nil
		out.ImageName = ""
	}
	return out, rendered
}
