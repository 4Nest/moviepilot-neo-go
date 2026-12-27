package notify

import (
	"encoding/json"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// TemplateVarsMaxDepth 限制插件模板变量最大嵌套深度。
	TemplateVarsMaxDepth = 4
	// TemplateVarsMaxKeys 限制单层映射最大键数量。
	TemplateVarsMaxKeys = 64
	// TemplateVarsMaxSliceLen 限制切片最大元素数量。
	TemplateVarsMaxSliceLen = 64
	// TemplateVarsMaxStringRunes 限制单字符串最大长度。
	TemplateVarsMaxStringRunes = 4096
)

// reservedTemplateVarNames 定义禁止插件传入模板上下文的保留字与敏感凭据键。
var reservedTemplateVarNames = map[string]struct{}{
	"__proto__":       {},
	"constructor":     {},
	"prototype":       {},
	"__class__":       {},
	"__globals__":     {},
	"__builtins__":    {},
	"__mro__":         {},
	"__subclasses__":  {},
	"__init__":        {},
	"__dict__":        {},
	"__import__":      {},
	"__bases__":       {},
	"config":          {},
	"request":         {},
	"self":            {},
	"globals":         {},
	"locals":          {},
	"eval":            {},
	"exec":            {},
	"secret":          {},
	"token":           {},
	"cookie":          {},
	"passkey":         {},
	"password":        {},
	"passwd":          {},
	"pwd":             {},
	"authkey":         {},
	"rsskey":          {},
	"apikey":          {},
	"authorization":   {},
	"credential":      {},
	"privatekey":      {},
	"accesskey":       {},
	"accesstoken":     {},
	"refreshtoken":    {},
	"bottoken":        {},
	"sessiontoken":    {},
	"apitoken":        {},
}

func isBlockedTemplateVarKey(raw string) bool {
	key := strings.TrimSpace(raw)
	if key == "" || strings.HasPrefix(key, "_") {
		return true
	}
	lower := strings.ToLower(key)
	if _, bad := reservedTemplateVarNames[lower]; bad {
		return true
	}
	compact := strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(lower)
	if _, bad := reservedTemplateVarNames[compact]; bad {
		return true
	}
	for _, frag := range []string{
		"secret", "cookie", "passkey", "password", "passwd",
		"apikey", "authkey", "rsskey", "bottoken", "apitoken",
		"accesstoken", "refreshtoken", "privatekey", "authorization", "credential",
	} {
		if strings.Contains(compact, frag) {
			return true
		}
	}
	for _, tok := range splitTemplateVarKeyTokens(key) {
		switch tok {
		case "token", "tokens", "secret", "secrets", "password", "passwd", "pwd", "cookie", "cookies", "passkey":
			return true
		}
	}
	return false
}

func splitTemplateVarKeyTokens(key string) []string {
	var tokens []string
	var cur []rune
	runes := []rune(key)
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(cur) > 0 {
			prev := runes[i-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextIsLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

// SanitizeTemplateVars 按严格白名单清洗插件传入的 template_vars：
// 1. 过滤保留字/内部下划线键/危险凭据键（__proto__/constructor/prototype/__class__/config/secret/token/cookie/passkey/password 等）；
// 2. 限制最大嵌套深度（4）、总键数（64）与单字符串长度（4096）；
// 3. 仅允许基础 JSON 类型（string/bool/有限整数与有限浮点/安全切片与映射），明确拒绝 NaN / ±Inf 与函数/结构体等非法类型。
func SanitizeTemplateVars(vars map[string]any) map[string]any {
	return sanitizeTemplateVarMap(vars, 0)
}

func sanitizeTemplateVarMap(in map[string]any, depth int) map[string]any {
	out := make(map[string]any)
	if len(in) == 0 || depth >= TemplateVarsMaxDepth {
		return out
	}
	count := 0
	for k, v := range in {
		if count >= TemplateVarsMaxKeys {
			break
		}
		key := strings.TrimSpace(k)
		if isBlockedTemplateVarKey(key) {
			continue
		}
		cleanVal, ok := sanitizeTemplateVarValue(v, depth+1)
		if !ok {
			continue
		}
		out[key] = cleanVal
		count++
	}
	return out
}

func sanitizeTemplateVarValue(v any, depth int) (any, bool) {
	if v == nil {
		return nil, true
	}
	switch x := v.(type) {
	case string:
		if utf8.RuneCountInString(x) > TemplateVarsMaxStringRunes {
			rs := []rune(x)
			return string(rs[:TemplateVarsMaxStringRunes]), true
		}
		return x, true
	case bool:
		return x, true
	case int:
		return x, true
	case int8:
		return int(x), true
	case int16:
		return int(x), true
	case int32:
		return int(x), true
	case int64:
		return x, true
	case uint:
		return int64(x), true
	case uint8:
		return int(x), true
	case uint16:
		return int(x), true
	case uint32:
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return nil, false
		}
		return int64(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return f, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		return x, true
	case json.Number:
		if iv, err := x.Int64(); err == nil {
			return iv, true
		}
		if fv, err := x.Float64(); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
			return fv, true
		}
		return nil, false
	case map[string]any:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		return sanitizeTemplateVarMap(x, depth), true
	case map[string]string:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		out := make(map[string]any, min(len(x), TemplateVarsMaxKeys))
		count := 0
		for k, val := range x {
			if count >= TemplateVarsMaxKeys {
				break
			}
			key := strings.TrimSpace(k)
			if isBlockedTemplateVarKey(key) {
				continue
			}
			sv, _ := sanitizeTemplateVarValue(val, depth+1)
			out[key] = sv
			count++
		}
		return out, true
	case []any:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), TemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			if sv, ok := sanitizeTemplateVarValue(x[i], depth+1); ok {
				arr = append(arr, sv)
			}
		}
		return arr, true
	case []string:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), TemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			sv, _ := sanitizeTemplateVarValue(x[i], depth+1)
			arr = append(arr, sv)
		}
		return arr, true
	case []int:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), TemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			arr = append(arr, x[i])
		}
		return arr, true
	case []int64:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), TemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			arr = append(arr, x[i])
		}
		return arr, true
	case []float64:
		if depth >= TemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), TemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			if math.IsNaN(x[i]) || math.IsInf(x[i], 0) {
				continue
			}
			arr = append(arr, x[i])
		}
		return arr, true
	default:
		return nil, false
	}
}
