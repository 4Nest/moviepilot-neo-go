package metainfo

import "github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"

// RenderJinjaTemplate 委托至 L0 公共沙盒引擎 pluginsdk.RenderJinjaTemplate，
// 保证主程序重命名与外挂插件（如 SmartRename）使用同一套纯 Go 安全沙盒 Jinja2 语义与 AST 缓存。
func RenderJinjaTemplate(templateStr string, ctx map[string]any) (string, error) {
	return pluginsdk.RenderJinjaTemplate(templateStr, ctx)
}

// unescapeLegacyTemplateQuotes 兼容早期 app.env 单引号读取遗留的 `\'` 转义。
func unescapeLegacyTemplateQuotes(tpl string) string {
	return pluginsdk.UnescapeLegacyTemplateQuotes(tpl)
}
