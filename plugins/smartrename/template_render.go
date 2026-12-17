package main

import (
	"fmt"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// RenderRenameTemplate 复用宿主 L0 公共纯 Go 安全沙盒 Jinja2 引擎（pluginsdk.RenderJinjaTemplate），
// 完整支持 MoviePilot 真实重命名模板语法（{% set %}、三元 if/else、[list]|select|join、~、.zfill()、.isdigit() 等），
// 并强制拦截 include/extends/import/macro/from/ssi 等危险标签与 "_" 前缀内部属性。
func RenderRenameTemplate(templateStr string, renameDict map[string]any) (string, error) {
	trimmed := strings.TrimSpace(templateStr)
	if trimmed == "" {
		return "", fmt.Errorf("模板内容为空")
	}
	out, err := pluginsdk.RenderJinjaTemplate(trimmed, renameDict)
	if err != nil {
		return "", fmt.Errorf("模板语法无效: %w", err)
	}
	return strings.TrimSpace(out), nil
}
