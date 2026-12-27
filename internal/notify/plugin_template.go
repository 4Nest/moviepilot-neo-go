package notify

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const pluginNoticeTypePrefix = "plugin:"

var (
	rePluginNoticePluginID  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{1,63}$`)
	rePluginNoticeShortType = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,47}$`)
)

// PluginNoticeVarMeta 描述单个插件通知模板变量的元信息。
type PluginNoticeVarMeta struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Example     any    `json:"example,omitempty"`
}

// PluginNoticeTypeMeta 描述由已启用插件注册的自定义通知类型元信息（纯 L2 数据结构，零依赖 pluginhost）。
type PluginNoticeTypeMeta struct {
	FullType      string                      `json:"type"`
	ShortType     string                      `json:"short_type"`
	PluginID      string                      `json:"plugin_id"`
	PluginName    string                      `json:"plugin_name"`
	Name          string                      `json:"name"`
	Description   string                      `json:"description,omitempty"`
	Variables     []PluginNoticeVarMeta       `json:"variables,omitempty"`
	SampleTitle   string                      `json:"sample_title,omitempty"`
	SampleText    string                      `json:"sample_text,omitempty"`
	SampleContent *domain.NotificationContent `json:"sample_content,omitempty"`
}

// IsPluginNoticeTypeKey 判断模板键是否属于规范化插件通知类型（plugin:<plugin_id>:<type>），绝不与内置 4 套模板冲突。
func IsPluginNoticeTypeKey(templateType string) bool {
	s := strings.TrimSpace(templateType)
	if !strings.HasPrefix(s, pluginNoticeTypePrefix) {
		return false
	}
	rest := strings.TrimPrefix(s, pluginNoticeTypePrefix)
	idx := strings.IndexByte(rest, ':')
	if idx <= 0 || idx >= len(rest)-1 {
		return false
	}
	pid := strings.TrimSpace(rest[:idx])
	st := strings.TrimSpace(rest[idx+1:])
	if strings.Contains(st, "..") {
		return false
	}
	return rePluginNoticePluginID.MatchString(pid) && rePluginNoticeShortType.MatchString(st)
}

// RenderPluginNoticeTypeSample 渲染插件声明的示例通知内容，产出标题、规整纯文本与 Telegram Rich HTML。
func RenderPluginNoticeTypeSample(meta PluginNoticeTypeMeta) (sampleTitle, samplePlainText, sampleRichHTML string) {
	if meta.SampleContent != nil {
		rendered := RenderNotificationContent(meta.SampleContent)
		if rendered != nil {
			sampleTitle = rendered.Title
			samplePlainText = rendered.PlainText
			sampleRichHTML = rendered.RichHTML
		}
	}
	if strings.TrimSpace(sampleTitle) == "" {
		sampleTitle = strings.TrimSpace(meta.SampleTitle)
	}
	if strings.TrimSpace(sampleTitle) == "" {
		label := strings.TrimSpace(meta.Name)
		if label == "" {
			label = strings.TrimSpace(meta.ShortType)
		}
		sampleTitle = fmt.Sprintf("[%s] %s", firstNonEmpty(meta.PluginName, meta.PluginID, "插件"), firstNonEmpty(label, "自定义通知"))
	}
	if strings.TrimSpace(samplePlainText) == "" {
		samplePlainText = strings.TrimSpace(meta.SampleText)
	}
	if strings.TrimSpace(samplePlainText) == "" && len(meta.Variables) > 0 {
		lines := make([]string, 0, len(meta.Variables))
		for _, v := range meta.Variables {
			if v.Example == nil {
				continue
			}
			label := firstNonEmpty(v.Description, v.Name)
			lines = append(lines, fmt.Sprintf("%s：%v", label, v.Example))
		}
		samplePlainText = strings.Join(lines, "\n")
	}
	if strings.TrimSpace(sampleRichHTML) == "" {
		sampleRichHTML = BuildRichHTMLCard(sampleTitle, samplePlainText, RichRenderOptions{})
	}
	return sampleTitle, samplePlainText, sampleRichHTML
}

// BuildPluginDefaultTemplate 为插件自定义通知类型生成默认的 Python 字典字面量模板。
func BuildPluginDefaultTemplate(meta PluginNoticeTypeMeta) string {
	sampleTitle, samplePlainText, _ := RenderPluginNoticeTypeSample(meta)
	titleTpl := sampleTitle
	textTpl := samplePlainText

	// 若插件声明了变量且未提供显式样例模板，按声明变量自动拼接清晰可用的默认 Jinja2 模板
	if meta.SampleContent == nil && strings.TrimSpace(meta.SampleTitle) == "" && strings.TrimSpace(meta.SampleText) == "" && len(meta.Variables) > 0 {
		var lines []string
		for _, v := range meta.Variables {
			if strings.TrimSpace(v.Name) == "" {
				continue
			}
			label := firstNonEmpty(v.Description, v.Name)
			lines = append(lines, fmt.Sprintf("{%% if %s %%}%s：{{ %s }}\n{%% endif %%}", v.Name, label, v.Name))
		}
		if len(lines) > 0 {
			textTpl = strings.TrimRight(strings.Join(lines, ""), "\n")
		}
	}

	return FormatPythonTemplateDict([]string{"title", "text"}, map[string]any{
		"title": titleTpl,
		"text":  textTpl,
	})
}

// BuildPluginTemplateSampleContext 基于插件声明的 variables 示例值与安全基础字段构造严格清洗后的预览上下文。
func BuildPluginTemplateSampleContext(meta PluginNoticeTypeMeta) map[string]any {
	sampleTitle, samplePlainText, _ := RenderPluginNoticeTypeSample(meta)
	raw := map[string]any{
		"plugin_id":    meta.PluginID,
		"plugin_name":  firstNonEmpty(meta.PluginName, meta.PluginID),
		"notice_type":  meta.FullType,
		"notice_name":  firstNonEmpty(meta.Name, meta.ShortType),
		"title":        sampleTitle,
		"text":         samplePlainText,
		"current_time": time.Now().Format("2006-01-02 15:04:05"),
	}
	for _, v := range meta.Variables {
		name := strings.TrimSpace(v.Name)
		if name == "" {
			continue
		}
		if v.Example != nil {
			raw[name] = v.Example
		} else {
			raw[name] = "示例" + firstNonEmpty(v.Description, name)
		}
	}
	return SanitizeTemplateVars(raw)
}

// ValidatePluginNotificationTemplateDraft 使用插件声明的示例变量和示例结构化内容校验并渲染自定义通知模板草稿。
func ValidatePluginNotificationTemplateDraft(
	meta PluginNoticeTypeMeta,
	plainTemplate, richHTML string,
) TemplateValidationResult {
	sampleCtx := BuildPluginTemplateSampleContext(meta)
	sampleTitle, samplePlainText, sampleRichHTML := RenderPluginNoticeTypeSample(meta)
	sampleLabel := firstNonEmpty(meta.Name, meta.ShortType, "插件通知示例")
	if meta.PluginName != "" {
		sampleLabel = meta.PluginName + " · " + sampleLabel
	}

	sample := TemplateTestSample{
		MediaKind:   "plugin",
		SampleLabel: sampleLabel,
		Context:     sampleCtx,
	}
	samples := []TemplateTestSample{sample}

	plainErrors := make([]TemplateDiagnostic, 0)
	richErrors := make([]TemplateDiagnostic, 0)
	warnings := make([]TemplateDiagnostic, 0)
	plainRendered := make(map[string]string)
	richRendered := make(map[string]string)

	plainTrimmed := strings.TrimSpace(plainTemplate)
	plainLineCount := strings.Count(plainTemplate, "\n") + 1
	hasPlainSafetyOrSyntaxErr := false

	if plainTrimmed == "" {
		plainErrors = append(plainErrors, makeDiagnostic(1, 1, "普通模板不能为空", "error", ""))
	} else if len(plainTemplate) > TemplateMaxLength {
		l, c := offsetToLineCol(plainTemplate, TemplateMaxLength)
		plainErrors = append(plainErrors, makeDiagnostic(l, c, fmt.Sprintf("普通模板长度超过上限（%d 字符）", TemplateMaxLength), "error", ""))
	} else {
		parsed, perr := ParseTemplateDictLiteral(plainTemplate)
		if perr != nil {
			l := min(max(1, perr.line), plainLineCount)
			plainErrors = append(plainErrors, makeDiagnostic(l, max(1, perr.col), perr.msg, "error", ""))
		} else {
			for _, dup := range parsed.DuplicateKeys {
				warnings = append(warnings, makeDiagnostic(
					dup.Line, dup.Col,
					fmt.Sprintf("模板字段 '%s' 重复定义，后面的值将覆盖前面的值", dup.Key),
					"warning", "plain",
				))
			}
			for _, nsk := range parsed.NonStringKeys {
				plainErrors = append(plainErrors, makeDiagnostic(nsk.Line, nsk.Col, "模板字典的键必须为字符串", "error", ""))
			}

			allowedNames := make([]string, 0, len(allTemplateFields))
			for k := range allTemplateFields {
				allowedNames = append(allowedNames, k)
			}
			sort.Strings(allowedNames)
			allowedList := strings.Join(allowedNames, ", ")

			for _, k := range parsed.OrderedKeys {
				v := parsed.Values[k]
				span := parsed.Spans[k]
				if !allTemplateFields[k] {
					plainErrors = append(plainErrors, makeDiagnostic(
						span.KeyLine, span.KeyCol,
						fmt.Sprintf("包含未知模板字段 '%s'，仅支持：%s", k, allowedList),
						"error", "",
					))
					continue
				}
				if v != nil {
					if _, isStr := v.(string); !isStr {
						plainErrors = append(plainErrors, makeDiagnostic(
							span.ValLine, span.KeyCol,
							fmt.Sprintf("模板字段 '%s' 的值必须为字符串", k),
							"error", "",
						))
					}
				}
			}

			seenPlainKeys := make(map[string]bool)
			for _, e := range plainErrors {
				seenPlainKeys[normalizeDiagKey(e.Message)] = true
			}
			for _, k := range parsed.OrderedKeys {
				if !allTemplateFields[k] {
					continue
				}
				sv, ok := parsed.Values[k].(string)
				if !ok {
					continue
				}
				span := parsed.Spans[k]
				for _, fd := range AuditJinjaTemplate(sv) {
					hasPlainSafetyOrSyntaxErr = true
					dk := normalizeDiagKey(fd.Message)
					if seenPlainKeys[dk] {
						continue
					}
					seenPlainKeys[dk] = true
					mappedLine := min(span.ValLine+max(0, fd.Line-1), max(span.ValLine, span.ValEndLine))
					plainErrors = append(plainErrors, makeDiagnostic(
						mappedLine, fd.Column,
						fmt.Sprintf("字段 '%s' %s", k, fd.Message),
						"error", "",
					))
				}
			}

			if len(plainErrors) == 0 && !hasPlainSafetyOrSyntaxErr {
				for _, k := range parsed.OrderedKeys {
					sv, ok := parsed.Values[k].(string)
					if !ok {
						continue
					}
					span := parsed.Spans[k]
					out, rerr := RenderJinjaTemplate(sv, sampleCtx)
					if rerr != nil {
						plainErrors = append(plainErrors, makeDiagnostic(
							span.ValLine, 1,
							fmt.Sprintf("字段 '%s' 渲染异常（%s）：%s", k, sampleLabel, rerr.Error()),
							"error", "",
						))
						continue
					}
					plainRendered[k] = out
				}
				if len(plainErrors) == 0 && strings.TrimSpace(plainRendered["title"]) == "" && strings.TrimSpace(plainRendered["text"]) == "" {
					warnings = append(warnings, makeDiagnostic(
						1, 1,
						"模板渲染后 title 与 text 均为空，发送通知时可能无内容",
						"warning", "plain",
					))
				}
			}

			if strings.TrimSpace(richHTML) == "" && !hasPlainSafetyOrSyntaxErr {
				if emb, ok := parsed.Values["telegram_rich_html"].(string); ok && strings.TrimSpace(emb) != "" {
					span := parsed.Spans["telegram_rich_html"]
					ee, ew := validateRichHTMLBlock(emb, "plain", samples, span.ValLine, span.ValEndLine, richRendered)
					plainErrors = append(plainErrors, ee...)
					warnings = append(warnings, ew...)
				}
			}
		}
	}

	if strings.TrimSpace(richHTML) != "" {
		re, rw := validateRichHTMLBlock(richHTML, "rich", samples, 1, strings.Count(richHTML, "\n")+1, richRendered)
		richErrors = append(richErrors, re...)
		warnings = append(warnings, rw...)
	}

	outTitle := strings.TrimSpace(plainRendered["title"])
	outText := strings.TrimSpace(plainRendered["text"])
	if len(plainErrors) == 0 && outTitle == "" && outText == "" {
		outTitle = sampleTitle
		outText = samplePlainText
	}
	outRich := strings.TrimSpace(richRendered["plugin"])
	if outRich == "" {
		if plainRichMD := strings.TrimSpace(plainRendered["telegram_rich_markdown"]); plainRichMD != "" {
			outRich = RenderMarkdownToSafeRichHTML(plainRichMD)
		} else if outTitle != "" || outText != "" {
			outRich = BuildRichHTMLCard(outTitle, outText, RichRenderOptions{
				ExplicitHTML: strings.EqualFold(strings.TrimSpace(plainRendered["parse_mode"]), "html"),
			})
		} else {
			outRich = sampleRichHTML
		}
	}

	preview := TemplateSamplePreview{
		SampleLabel: sampleLabel,
		Image:       strings.TrimSpace(plainRendered["image"]),
		PlainTitle:  outTitle,
		PlainText:   outText,
		RichHTML:    outRich,
	}

	return TemplateValidationResult{
		Valid:       len(plainErrors) == 0 && len(richErrors) == 0,
		PlainErrors: plainErrors,
		RichErrors:  richErrors,
		Warnings:    warnings,
		Previews: map[string]TemplateSamplePreview{
			"plugin": preview,
			"movie":  preview,
			"tv":     preview,
		},
	}
}
