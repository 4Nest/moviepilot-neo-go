package pluginhost

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	noticeContentMaxFieldScan = 128
	noticeContentMaxBlockScan = 64
	noticeContentMaxLinkScan  = 128
	noticeButtonMaxRowScan    = 32
	noticeButtonMaxItemScan   = 32
)

func stripAllControlChars(raw string) string {
	if raw == "" {
		return ""
	}
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw))
}

func containsNoticeSecretKeyword(s string) bool {
	if s == "" {
		return false
	}
	if reSensitiveKVInText.MatchString(s) || reURLUserInfoInText.MatchString(s) {
		return true
	}
	lower := strings.ToLower(s)
	for _, secretKey := range []string{
		"passkey=", "authkey=", "rsskey=", "token=", "cookie=",
		"apikey=", "api_key=", "secret=", "password=", "authorization=",
	} {
		if strings.Contains(lower, secretKey) {
			return true
		}
	}
	return false
}

// sanitizeNoticeType 清洗 notice.message 中的 notice_type 标识：去除控制字符、拦截凭据片段并截断至 128 runes。
func sanitizeNoticeType(raw string) string {
	s := stripAllControlChars(raw)
	if s == "" || containsNoticeSecretKeyword(s) {
		return ""
	}
	return truncateRunes(s, maxNoticeTypeRunes)
}

func truncateNoticeRunesEllipsis(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if maxRunes <= 0 || trimmed == "" {
		return trimmed
	}
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	rs := []rune(trimmed)
	if maxRunes > 1 {
		return string(rs[:maxRunes-1]) + "…"
	}
	return string(rs[:maxRunes])
}

func sanitizeNoticeSingleLineText(raw string, maxRunes int) string {
	s := stripControlChars(raw)
	if s == "" {
		return ""
	}
	s = SanitizeDownloadContextText(s)
	return truncateNoticeRunesEllipsis(s, maxRunes)
}

func sanitizeNoticeMultiLineText(raw string, maxRunes int) string {
	if raw == "" {
		return ""
	}
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	b.Grow(len(norm))
	for _, r := range norm {
		if r == '\n' {
			b.WriteByte('\n')
			continue
		}
		if r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := SanitizeDownloadContextText(b.String())
	return truncateNoticeRunesEllipsis(cleaned, maxRunes)
}

// sanitizeSafeNoticeURL 严格校验通知事件外链：仅允许无 userinfo 与无敏感凭据参数的 http/https URL，并做长度上限限制。
func sanitizeSafeNoticeURL(raw string) string {
	cleaned := stripAllControlChars(raw)
	if cleaned == "" || utf8.RuneCountInString(cleaned) > noticeContentMaxLinkURLRunes {
		return ""
	}
	if reURLUserInfoInText.MatchString(cleaned) || reSensitiveKVInText.MatchString(cleaned) {
		return ""
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Hostname()) == "" {
		return ""
	}
	if u.User != nil {
		return ""
	}
	for qk := range u.Query() {
		if isSensitiveEventPayloadKey(qk) || strings.EqualFold(qk, "sign") || strings.EqualFold(qk, "signature") {
			return ""
		}
	}
	return cleaned
}

func sanitizeNoticeButtonStyle(raw string) string {
	switch strings.ToLower(stripAllControlChars(raw)) {
	case "primary":
		return "primary"
	case "success":
		return "success"
	case "danger":
		return "danger"
	default:
		return ""
	}
}

func normalizeNoticeImagePolicyRaw(raw string) string {
	switch strings.ToLower(stripAllControlChars(raw)) {
	case pluginsdk.NotificationImagePolicyOmit:
		return pluginsdk.NotificationImagePolicyOmit
	case pluginsdk.NotificationImagePolicyPrefer:
		return pluginsdk.NotificationImagePolicyPrefer
	case pluginsdk.NotificationImagePolicyAuto:
		return pluginsdk.NotificationImagePolicyAuto
	default:
		return ""
	}
}

// sanitizeNoticeContent 对 notice.message 中的结构化 content 执行受控白名单清洗、上限截断、URL 协议白名单校验与敏感凭据脱敏。
// 兼容 *domain.NotificationContent / domain.NotificationContent / *pluginsdk.NotificationContent / pluginsdk.NotificationContent / map[string]any 等输入形态；
// 清洗后无有效内容时返回 nil（在事件载荷中省略）。
func sanitizeNoticeContent(v any) *pluginsdk.NotificationContent {
	raw, ok := extractNoticeContentRaw(v)
	if !ok || raw == nil {
		return nil
	}
	return sanitizeExtractedNoticeContent(raw)
}

func extractNoticeContentRaw(v any) (*pluginsdk.NotificationContent, bool) {
	if v == nil {
		return nil, false
	}
	switch x := v.(type) {
	case *domain.NotificationContent:
		if x == nil {
			return nil, false
		}
		return domainContentToRawSDK(x), true
	case domain.NotificationContent:
		return domainContentToRawSDK(&x), true
	case *pluginsdk.NotificationContent:
		if x == nil {
			return nil, false
		}
		return x, true
	case pluginsdk.NotificationContent:
		cp := x
		return &cp, true
	case map[string]any:
		if len(x) == 0 {
			return nil, false
		}
		return mapToRawSDKContent(x), true
	default:
		rawBytes, err := json.Marshal(v)
		if err != nil || len(rawBytes) == 0 {
			return nil, false
		}
		dec := json.NewDecoder(bytes.NewReader(rawBytes))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil || len(m) == 0 {
			return nil, false
		}
		return mapToRawSDKContent(m), true
	}
}

func domainContentToRawSDK(in *domain.NotificationContent) *pluginsdk.NotificationContent {
	if in == nil {
		return nil
	}
	out := &pluginsdk.NotificationContent{
		Title:       in.Title,
		Subtitle:    in.Subtitle,
		Summary:     in.Summary,
		Footer:      in.Footer,
		ImagePolicy: in.ImagePolicy,
	}
	if len(in.Fields) > 0 {
		limit := min(len(in.Fields), noticeContentMaxFieldScan)
		out.Fields = make([]pluginsdk.NotificationField, 0, limit)
		for i := 0; i < limit; i++ {
			f := in.Fields[i]
			out.Fields = append(out.Fields, pluginsdk.NotificationField{
				Label:  f.Label,
				Value:  f.Value,
				Short:  f.Short,
				Inline: f.Inline,
			})
		}
	}
	if len(in.Blocks) > 0 {
		limit := min(len(in.Blocks), noticeContentMaxBlockScan)
		out.Blocks = make([]pluginsdk.NotificationBlock, 0, limit)
		for i := 0; i < limit; i++ {
			b := in.Blocks[i]
			out.Blocks = append(out.Blocks, pluginsdk.NotificationBlock{
				Title:     b.Title,
				Text:      b.Text,
				Lines:     append([]string(nil), b.Lines...),
				Collapsed: b.Collapsed,
				MaxLines:  b.MaxLines,
				MaxChars:  b.MaxChars,
			})
		}
	}
	if len(in.Links) > 0 {
		limit := min(len(in.Links), noticeContentMaxLinkScan)
		out.Links = make([]pluginsdk.NotificationLink, 0, limit)
		for i := 0; i < limit; i++ {
			lk := in.Links[i]
			out.Links = append(out.Links, pluginsdk.NotificationLink{
				Label: lk.Label,
				URL:   lk.URL,
			})
		}
	}
	return out
}

func mapToRawSDKContent(m map[string]any) *pluginsdk.NotificationContent {
	out := &pluginsdk.NotificationContent{
		Title:       anyToString(m["title"]),
		Subtitle:    anyToString(m["subtitle"]),
		Summary:     anyToString(m["summary"]),
		Footer:      anyToString(m["footer"]),
		ImagePolicy: anyToString(m["image_policy"]),
	}
	if rawFields := m["fields"]; rawFields != nil {
		out.Fields = extractNoticeFieldsRaw(rawFields)
	}
	if rawBlocks := m["blocks"]; rawBlocks != nil {
		out.Blocks = extractNoticeBlocksRaw(rawBlocks)
	}
	if rawLinks := m["links"]; rawLinks != nil {
		out.Links = extractNoticeLinksRaw(rawLinks)
	}
	return out
}

func extractNoticeFieldsRaw(v any) []pluginsdk.NotificationField {
	switch x := v.(type) {
	case []pluginsdk.NotificationField:
		limit := min(len(x), noticeContentMaxFieldScan)
		return append([]pluginsdk.NotificationField(nil), x[:limit]...)
	case []domain.NotificationField:
		limit := min(len(x), noticeContentMaxFieldScan)
		out := make([]pluginsdk.NotificationField, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, pluginsdk.NotificationField{
				Label:  x[i].Label,
				Value:  x[i].Value,
				Short:  x[i].Short,
				Inline: x[i].Inline,
			})
		}
		return out
	case []map[string]any:
		limit := min(len(x), noticeContentMaxFieldScan)
		out := make([]pluginsdk.NotificationField, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, mapToNoticeField(x[i]))
		}
		return out
	case []any:
		limit := min(len(x), noticeContentMaxFieldScan)
		out := make([]pluginsdk.NotificationField, 0, limit)
		for i := 0; i < limit; i++ {
			switch item := x[i].(type) {
			case map[string]any:
				out = append(out, mapToNoticeField(item))
			case pluginsdk.NotificationField:
				out = append(out, item)
			case *pluginsdk.NotificationField:
				if item != nil {
					out = append(out, *item)
				}
			case domain.NotificationField:
				out = append(out, pluginsdk.NotificationField{
					Label:  item.Label,
					Value:  item.Value,
					Short:  item.Short,
					Inline: item.Inline,
				})
			case *domain.NotificationField:
				if item != nil {
					out = append(out, pluginsdk.NotificationField{
						Label:  item.Label,
						Value:  item.Value,
						Short:  item.Short,
						Inline: item.Inline,
					})
				}
			}
		}
		return out
	default:
		return nil
	}
}

func mapToNoticeField(m map[string]any) pluginsdk.NotificationField {
	if m == nil {
		return pluginsdk.NotificationField{}
	}
	return pluginsdk.NotificationField{
		Label:  anyToString(m["label"]),
		Value:  anyToString(m["value"]),
		Short:  anyToBoolDefault(m["short"], false),
		Inline: anyToBoolDefault(m["inline"], false),
	}
}

func extractNoticeBlocksRaw(v any) []pluginsdk.NotificationBlock {
	switch x := v.(type) {
	case []pluginsdk.NotificationBlock:
		limit := min(len(x), noticeContentMaxBlockScan)
		return append([]pluginsdk.NotificationBlock(nil), x[:limit]...)
	case []domain.NotificationBlock:
		limit := min(len(x), noticeContentMaxBlockScan)
		out := make([]pluginsdk.NotificationBlock, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, pluginsdk.NotificationBlock{
				Title:     x[i].Title,
				Text:      x[i].Text,
				Lines:     append([]string(nil), x[i].Lines...),
				Collapsed: x[i].Collapsed,
				MaxLines:  x[i].MaxLines,
				MaxChars:  x[i].MaxChars,
			})
		}
		return out
	case []map[string]any:
		limit := min(len(x), noticeContentMaxBlockScan)
		out := make([]pluginsdk.NotificationBlock, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, mapToNoticeBlock(x[i]))
		}
		return out
	case []any:
		limit := min(len(x), noticeContentMaxBlockScan)
		out := make([]pluginsdk.NotificationBlock, 0, limit)
		for i := 0; i < limit; i++ {
			switch item := x[i].(type) {
			case map[string]any:
				out = append(out, mapToNoticeBlock(item))
			case pluginsdk.NotificationBlock:
				out = append(out, item)
			case *pluginsdk.NotificationBlock:
				if item != nil {
					out = append(out, *item)
				}
			case domain.NotificationBlock:
				out = append(out, pluginsdk.NotificationBlock{
					Title:     item.Title,
					Text:      item.Text,
					Lines:     append([]string(nil), item.Lines...),
					Collapsed: item.Collapsed,
					MaxLines:  item.MaxLines,
					MaxChars:  item.MaxChars,
				})
			case *domain.NotificationBlock:
				if item != nil {
					out = append(out, pluginsdk.NotificationBlock{
						Title:     item.Title,
						Text:      item.Text,
						Lines:     append([]string(nil), item.Lines...),
						Collapsed: item.Collapsed,
						MaxLines:  item.MaxLines,
						MaxChars:  item.MaxChars,
					})
				}
			}
		}
		return out
	default:
		return nil
	}
}

func mapToNoticeBlock(m map[string]any) pluginsdk.NotificationBlock {
	if m == nil {
		return pluginsdk.NotificationBlock{}
	}
	var lines []string
	switch lv := m["lines"].(type) {
	case []string:
		lines = append([]string(nil), lv...)
	case []any:
		lines = make([]string, 0, min(len(lv), noticeContentMaxBlockLines*4))
		for i := 0; i < len(lv) && i < noticeContentMaxBlockLines*4; i++ {
			if lv[i] != nil {
				lines = append(lines, anyToString(lv[i]))
			}
		}
	}
	return pluginsdk.NotificationBlock{
		Title:     anyToString(m["title"]),
		Text:      anyToString(m["text"]),
		Lines:     lines,
		Collapsed: anyToBoolDefault(m["collapsed"], false),
		MaxLines:  anyToNonNegativeInt(m["max_lines"]),
		MaxChars:  anyToNonNegativeInt(m["max_chars"]),
	}
}

func extractNoticeLinksRaw(v any) []pluginsdk.NotificationLink {
	switch x := v.(type) {
	case []pluginsdk.NotificationLink:
		limit := min(len(x), noticeContentMaxLinkScan)
		return append([]pluginsdk.NotificationLink(nil), x[:limit]...)
	case []domain.NotificationLink:
		limit := min(len(x), noticeContentMaxLinkScan)
		out := make([]pluginsdk.NotificationLink, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, pluginsdk.NotificationLink{
				Label: x[i].Label,
				URL:   x[i].URL,
			})
		}
		return out
	case []map[string]any:
		limit := min(len(x), noticeContentMaxLinkScan)
		out := make([]pluginsdk.NotificationLink, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, mapToNoticeLink(x[i]))
		}
		return out
	case []any:
		limit := min(len(x), noticeContentMaxLinkScan)
		out := make([]pluginsdk.NotificationLink, 0, limit)
		for i := 0; i < limit; i++ {
			switch item := x[i].(type) {
			case map[string]any:
				out = append(out, mapToNoticeLink(item))
			case pluginsdk.NotificationLink:
				out = append(out, item)
			case *pluginsdk.NotificationLink:
				if item != nil {
					out = append(out, *item)
				}
			case domain.NotificationLink:
				out = append(out, pluginsdk.NotificationLink{
					Label: item.Label,
					URL:   item.URL,
				})
			case *domain.NotificationLink:
				if item != nil {
					out = append(out, pluginsdk.NotificationLink{
						Label: item.Label,
						URL:   item.URL,
					})
				}
			}
		}
		return out
	default:
		return nil
	}
}

func mapToNoticeLink(m map[string]any) pluginsdk.NotificationLink {
	if m == nil {
		return pluginsdk.NotificationLink{}
	}
	return pluginsdk.NotificationLink{
		Label: anyToString(m["label"]),
		URL:   anyToString(m["url"]),
	}
}

func sanitizeExtractedNoticeContent(in *pluginsdk.NotificationContent) *pluginsdk.NotificationContent {
	if in == nil {
		return nil
	}
	rawPolicy := normalizeNoticeImagePolicyRaw(in.ImagePolicy)
	out := &pluginsdk.NotificationContent{
		Title:    sanitizeNoticeSingleLineText(in.Title, noticeContentMaxTitleRunes),
		Subtitle: sanitizeNoticeMultiLineText(in.Subtitle, noticeContentMaxSubtitleRunes),
		Summary:  sanitizeNoticeMultiLineText(in.Summary, noticeContentMaxSubtitleRunes),
		Footer:   sanitizeNoticeSingleLineText(in.Footer, noticeContentMaxFooterRunes),
	}

	if len(in.Fields) > 0 {
		fields := make([]pluginsdk.NotificationField, 0, min(len(in.Fields), noticeContentMaxFields))
		for _, f := range in.Fields {
			if len(fields) >= noticeContentMaxFields {
				break
			}
			label := sanitizeNoticeSingleLineText(f.Label, noticeContentMaxFieldLabelRunes)
			val := sanitizeNoticeMultiLineText(f.Value, noticeContentMaxFieldValueRunes)
			if label == "" && val == "" {
				continue
			}
			fields = append(fields, pluginsdk.NotificationField{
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
		blocks := make([]pluginsdk.NotificationBlock, 0, min(len(in.Blocks), noticeContentMaxBlocks))
		for _, blk := range in.Blocks {
			if len(blocks) >= noticeContentMaxBlocks {
				break
			}
			blkTitle := sanitizeNoticeSingleLineText(blk.Title, noticeContentMaxTitleRunes)
			maxLines := noticeContentMaxBlockLines
			if blk.MaxLines > 0 && blk.MaxLines < maxLines {
				maxLines = blk.MaxLines
			}
			maxChars := noticeContentMaxBlockChars
			if blk.MaxChars > 0 && blk.MaxChars < maxChars {
				maxChars = blk.MaxChars
			}

			maxLineCollect := maxLines + 2
			var textLines []string
			if t := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(blk.Text, "\r\n", "\n"), "\r", "\n")); t != "" {
				for _, ln := range strings.Split(t, "\n") {
					if len(textLines) >= maxLineCollect {
						break
					}
					if s := sanitizeNoticeSingleLineText(ln, noticeContentMaxBlockChars); s != "" {
						textLines = append(textLines, s)
					}
				}
			}
			var explicitLines []string
			for _, ln := range blk.Lines {
				if len(explicitLines) >= maxLineCollect {
					break
				}
				normLn := strings.ReplaceAll(strings.ReplaceAll(ln, "\r\n", "\n"), "\r", "\n")
				for _, sub := range strings.Split(normLn, "\n") {
					if len(explicitLines) >= maxLineCollect {
						break
					}
					if s := sanitizeNoticeSingleLineText(sub, noticeContentMaxBlockChars); s != "" {
						explicitLines = append(explicitLines, s)
					}
				}
			}

			var rawLines []string
			switch {
			case len(textLines) > 0 && len(explicitLines) > 0 && slices.Equal(textLines, explicitLines):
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
				joined = truncateNoticeRunesEllipsis(joined, maxChars)
			}
			if blkTitle == "" && joined == "" {
				continue
			}
			var finalLines []string
			if joined != "" {
				finalLines = strings.Split(joined, "\n")
			}
			blocks = append(blocks, pluginsdk.NotificationBlock{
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
		links := make([]pluginsdk.NotificationLink, 0, min(len(in.Links), noticeContentMaxLinks))
		for _, lk := range in.Links {
			if len(links) >= noticeContentMaxLinks {
				break
			}
			safeURL := sanitizeSafeNoticeURL(lk.URL)
			if safeURL == "" {
				continue
			}
			label := sanitizeNoticeSingleLineText(lk.Label, noticeContentMaxLinkLabelRunes)
			if label == "" {
				label = "查看链接"
			}
			links = append(links, pluginsdk.NotificationLink{
				Label: label,
				URL:   safeURL,
			})
		}
		if len(links) > 0 {
			out.Links = links
		}
	}

	hasContent := out.Title != "" ||
		out.Subtitle != "" ||
		out.Summary != "" ||
		len(out.Fields) > 0 ||
		len(out.Blocks) > 0 ||
		len(out.Links) > 0 ||
		out.Footer != ""
	if !hasContent {
		if rawPolicy == pluginsdk.NotificationImagePolicyOmit || rawPolicy == pluginsdk.NotificationImagePolicyPrefer {
			out.ImagePolicy = rawPolicy
			return out
		}
		return nil
	}
	if rawPolicy == pluginsdk.NotificationImagePolicyOmit || rawPolicy == pluginsdk.NotificationImagePolicyPrefer {
		out.ImagePolicy = rawPolicy
	} else {
		out.ImagePolicy = pluginsdk.NotificationImagePolicyAuto
	}
	return out
}

type rawNoticeButton struct {
	Text  string
	URL   string
	Style string
}

// sanitizeNoticeButtons 从 notice.message 事件的 buttons 字段中按严格白名单提取安全只读展示摘要：
// 仅保留清洗后的 text、通过 http/https 安全校验的 url 与白名单 style，绝不透传 callback_data/token 等内部交互字段；
// 同时强制限制行数、每行按钮数、总按钮数与文案长度，清洗后为空则返回 nil。
func sanitizeNoticeButtons(v any) [][]pluginsdk.NoticeMessageButton {
	rawRows := extractNoticeButtonsRaw(v)
	if len(rawRows) == 0 {
		return nil
	}
	var out [][]pluginsdk.NoticeMessageButton
	total := 0
	for _, row := range rawRows {
		if len(out) >= maxNoticeButtonRows || total >= maxNoticeButtonsTotal {
			break
		}
		var cleanRow []pluginsdk.NoticeMessageButton
		for _, btn := range row {
			if len(cleanRow) >= maxNoticeButtonsPerRow || total >= maxNoticeButtonsTotal {
				break
			}
			text := sanitizeNoticeSingleLineText(btn.Text, maxNoticeButtonTextRunes)
			if text == "" {
				continue
			}
			cleanBtn := pluginsdk.NoticeMessageButton{
				Text:  text,
				URL:   sanitizeSafeNoticeURL(btn.URL),
				Style: sanitizeNoticeButtonStyle(btn.Style),
			}
			cleanRow = append(cleanRow, cleanBtn)
			total++
		}
		if len(cleanRow) > 0 {
			out = append(out, cleanRow)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractNoticeButtonsRaw(v any) [][]rawNoticeButton {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case [][]domain.ActionButton:
		rowLimit := min(len(x), noticeButtonMaxRowScan)
		rows := make([][]rawNoticeButton, 0, rowLimit)
		for i := 0; i < rowLimit; i++ {
			itemLimit := min(len(x[i]), noticeButtonMaxItemScan)
			row := make([]rawNoticeButton, 0, itemLimit)
			for j := 0; j < itemLimit; j++ {
				b := x[i][j]
				row = append(row, rawNoticeButton{Text: b.Text, URL: b.URL, Style: b.Style})
			}
			rows = append(rows, row)
		}
		return rows
	case [][]pluginsdk.NoticeMessageButton:
		rowLimit := min(len(x), noticeButtonMaxRowScan)
		rows := make([][]rawNoticeButton, 0, rowLimit)
		for i := 0; i < rowLimit; i++ {
			itemLimit := min(len(x[i]), noticeButtonMaxItemScan)
			row := make([]rawNoticeButton, 0, itemLimit)
			for j := 0; j < itemLimit; j++ {
				b := x[i][j]
				row = append(row, rawNoticeButton{Text: b.Text, URL: b.URL, Style: b.Style})
			}
			rows = append(rows, row)
		}
		return rows
	case [][]pluginsdk.NotifyButton:
		rowLimit := min(len(x), noticeButtonMaxRowScan)
		rows := make([][]rawNoticeButton, 0, rowLimit)
		for i := 0; i < rowLimit; i++ {
			itemLimit := min(len(x[i]), noticeButtonMaxItemScan)
			row := make([]rawNoticeButton, 0, itemLimit)
			for j := 0; j < itemLimit; j++ {
				b := x[i][j]
				row = append(row, rawNoticeButton{Text: b.Text, URL: b.URL})
			}
			rows = append(rows, row)
		}
		return rows
	case []any:
		rowLimit := min(len(x), noticeButtonMaxRowScan)
		rows := make([][]rawNoticeButton, 0, rowLimit)
		var flatRow []rawNoticeButton
		for i := 0; i < rowLimit; i++ {
			if row := extractNoticeButtonRowRaw(x[i]); len(row) > 0 {
				rows = append(rows, row)
				continue
			}
			if btn, ok := extractSingleNoticeButtonRaw(x[i]); ok && len(flatRow) < noticeButtonMaxItemScan {
				flatRow = append(flatRow, btn)
			}
		}
		if len(rows) == 0 && len(flatRow) > 0 {
			rows = append(rows, flatRow)
		}
		return rows
	case []map[string]any:
		itemLimit := min(len(x), noticeButtonMaxItemScan)
		row := make([]rawNoticeButton, 0, itemLimit)
		for i := 0; i < itemLimit; i++ {
			if btn, ok := extractSingleNoticeButtonRaw(x[i]); ok {
				row = append(row, btn)
			}
		}
		if len(row) == 0 {
			return nil
		}
		return [][]rawNoticeButton{row}
	default:
		rawBytes, err := json.Marshal(v)
		if err != nil || len(rawBytes) == 0 {
			return nil
		}
		dec := json.NewDecoder(bytes.NewReader(rawBytes))
		dec.UseNumber()
		var decoded []any
		if err := dec.Decode(&decoded); err != nil || len(decoded) == 0 {
			return nil
		}
		return extractNoticeButtonsRaw(decoded)
	}
}

func extractNoticeButtonRowRaw(v any) []rawNoticeButton {
	switch r := v.(type) {
	case []domain.ActionButton:
		limit := min(len(r), noticeButtonMaxItemScan)
		out := make([]rawNoticeButton, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, rawNoticeButton{Text: r[i].Text, URL: r[i].URL, Style: r[i].Style})
		}
		return out
	case []pluginsdk.NoticeMessageButton:
		limit := min(len(r), noticeButtonMaxItemScan)
		out := make([]rawNoticeButton, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, rawNoticeButton{Text: r[i].Text, URL: r[i].URL, Style: r[i].Style})
		}
		return out
	case []pluginsdk.NotifyButton:
		limit := min(len(r), noticeButtonMaxItemScan)
		out := make([]rawNoticeButton, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, rawNoticeButton{Text: r[i].Text, URL: r[i].URL})
		}
		return out
	case []map[string]any:
		limit := min(len(r), noticeButtonMaxItemScan)
		out := make([]rawNoticeButton, 0, limit)
		for i := 0; i < limit; i++ {
			if btn, ok := extractSingleNoticeButtonRaw(r[i]); ok {
				out = append(out, btn)
			}
		}
		return out
	case []any:
		limit := min(len(r), noticeButtonMaxItemScan)
		out := make([]rawNoticeButton, 0, limit)
		for i := 0; i < limit; i++ {
			if btn, ok := extractSingleNoticeButtonRaw(r[i]); ok {
				out = append(out, btn)
			}
		}
		return out
	default:
		return nil
	}
}

func extractSingleNoticeButtonRaw(v any) (rawNoticeButton, bool) {
	switch b := v.(type) {
	case domain.ActionButton:
		return rawNoticeButton{Text: b.Text, URL: b.URL, Style: b.Style}, true
	case *domain.ActionButton:
		if b == nil {
			return rawNoticeButton{}, false
		}
		return rawNoticeButton{Text: b.Text, URL: b.URL, Style: b.Style}, true
	case pluginsdk.NoticeMessageButton:
		return rawNoticeButton{Text: b.Text, URL: b.URL, Style: b.Style}, true
	case *pluginsdk.NoticeMessageButton:
		if b == nil {
			return rawNoticeButton{}, false
		}
		return rawNoticeButton{Text: b.Text, URL: b.URL, Style: b.Style}, true
	case pluginsdk.NotifyButton:
		return rawNoticeButton{Text: b.Text, URL: b.URL}, true
	case *pluginsdk.NotifyButton:
		if b == nil {
			return rawNoticeButton{}, false
		}
		return rawNoticeButton{Text: b.Text, URL: b.URL}, true
	case map[string]any:
		if len(b) == 0 {
			return rawNoticeButton{}, false
		}
		return rawNoticeButton{
			Text:  anyToString(b["text"]),
			URL:   anyToString(b["url"]),
			Style: anyToString(b["style"]),
		}, true
	default:
		return rawNoticeButton{}, false
	}
}
