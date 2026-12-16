package main

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"sync"

	"github.com/flosch/pongo2/v6"
)

var (
	pongoOnce sync.Once
	pongoSet  *pongo2.TemplateSet

	reJinjaZfill    = regexp.MustCompile(`\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*\|\s*string\s*\)\.zfill\(\s*(\d+)\s*\)`)
	reJinjaReplace  = regexp.MustCompile(`\|\s*replace\(\s*['"]([^'"]*)['"]\s*,\s*['"]([^'"]*)['"]\s*\)`)
	rePongoReplPair = regexp.MustCompile(`\|\s*replace:\s*['"]([^'"]*)['"]\s*,\s*['"]([^'"]*)['"]`)
	reTernaryExpr   = regexp.MustCompile(`\{\{\s*(['"][^'"]*['"]|[A-Za-z_][A-Za-z0-9_]*)\s+if\s+([A-Za-z_][A-Za-z0-9_]*)\s+else\s+(['"][^'"]*['"]|[A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
)

type noopTemplateLoader struct{}

func (noopTemplateLoader) Abs(base, name string) string { return name }
func (noopTemplateLoader) Get(path string) (io.Reader, error) {
	return nil, fmt.Errorf("安全沙盒禁止模板加载外部文件: %s", path)
}

func getSafeTemplateSet() *pongo2.TemplateSet {
	pongoOnce.Do(func() {
		_ = pongo2.RegisterFilter("zfill", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
			s := in.String()
			width := param.Integer()
			if width <= len(s) {
				return pongo2.AsValue(s), nil
			}
			return pongo2.AsValue(strings.Repeat("0", width-len(s)) + s), nil
		})
		_ = pongo2.RegisterFilter("replace", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
			raw := param.String()
			parts := strings.SplitN(raw, "=>", 2)
			if len(parts) != 2 {
				return in, nil
			}
			return pongo2.AsValue(strings.ReplaceAll(in.String(), parts[0], parts[1])), nil
		})
		set := pongo2.NewSet("smartrename-sandbox", noopTemplateLoader{})
		for _, badTag := range []string{"include", "extends", "import", "ssi", "macro"} {
			_ = set.BanTag(badTag)
		}
		pongoSet = set
	})
	return pongoSet
}

// normalizeTemplateToPongo 将 MoviePilot 常见 Jinja2 模板写法转换为受限 Pongo2 语法。
func normalizeTemplateToPongo(tpl string) string {
	out := strings.ReplaceAll(tpl, `\'`, `'`)
	out = strings.ReplaceAll(out, `\"`, `"`)
	out = reJinjaZfill.ReplaceAllString(out, "$1|zfill:$2")
	out = reJinjaReplace.ReplaceAllString(out, "|replace:'$1=>$2'")
	out = rePongoReplPair.ReplaceAllString(out, "|replace:'$1=>$2'")
	out = reTernaryExpr.ReplaceAllString(out, "{% if $2 %}{{ $1 }}{% else %}{{ $3 }}{% endif %}")
	return out
}

// RenderRenameTemplate 使用受限 Pongo2 沙盒渲染模板，禁止读取外部文件或执行危险标签。
func RenderRenameTemplate(templateStr string, renameDict map[string]any) (string, error) {
	trimmed := strings.TrimSpace(templateStr)
	if trimmed == "" {
		return "", fmt.Errorf("模板内容为空")
	}
	pongoTpl := normalizeTemplateToPongo(trimmed)
	tpl, err := getSafeTemplateSet().FromString(pongoTpl)
	if err != nil {
		return "", fmt.Errorf("模板语法无效: %w", err)
	}
	safeCtx := make(pongo2.Context, len(renameDict))
	for k, v := range renameDict {
		if strings.HasPrefix(k, "_") {
			continue
		}
		// JSON 跨进程解码会将整数字段（如 season / episode）变为 float64，归一为 int64 防止 pongo2 渲染为 1.000000
		if f, ok := v.(float64); ok && !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) {
			safeCtx[k] = int64(f)
			continue
		}
		safeCtx[k] = v
	}
	out, err := tpl.Execute(safeCtx)
	if err != nil {
		return "", fmt.Errorf("模板执行失败: %w", err)
	}
	return strings.TrimSpace(out), nil
}
