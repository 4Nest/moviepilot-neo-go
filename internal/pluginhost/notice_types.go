package pluginhost

import (
	"encoding/json"
	"math"
	"net/url"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	pluginTemplateVarsMaxDepth       = 4
	pluginTemplateVarsMaxKeys        = 64
	pluginTemplateVarsMaxSliceLen    = 64
	pluginTemplateVarsMaxStringRunes = 4096
)

// RegisteredPluginNoticeType 描述已启用运行中插件在宿主注册的自定义通知类型。
type RegisteredPluginNoticeType struct {
	FullType    string                              `json:"type"` // 宿主唯一规范化键：plugin:<plugin_id>:<short_type>
	ShortType   string                              `json:"short_type"`
	PluginID    string                              `json:"plugin_id"`
	PluginName  string                              `json:"plugin_name"`
	Name        string                              `json:"name"`
	Description string                              `json:"description,omitempty"`
	Variables   []pluginsdk.PluginNoticeVariableSpec `json:"variables,omitempty"`
	Sample      *pluginsdk.PluginNoticeSampleSpec   `json:"sample,omitempty"`
	Running     bool                                `json:"running"`
	Enabled     bool                                `json:"enabled"`
}

// ListPluginNoticeTypes 返回所有已启用且运行中插件声明的自定义通知类型列表（按插件顺序与类型名稳定排序）。
func (m *Manager) ListPluginNoticeTypes() []RegisteredPluginNoticeType {
	if m == nil {
		return nil
	}
	snaps := m.listPluginRuntimeSnapshots()
	var out []RegisteredPluginNoticeType
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled || len(s.noticeTypes) == 0 {
			continue
		}
		for _, spec := range s.noticeTypes {
			if !pluginsdk.IsValidPluginNoticeShortType(spec.Type) {
				continue
			}
			fullType := pluginsdk.FormatPluginNoticeType(s.id, spec.Type)
			if fullType == "" {
				continue
			}
			varsCopy := append([]pluginsdk.PluginNoticeVariableSpec(nil), spec.Variables...)
			var sampleCopy *pluginsdk.PluginNoticeSampleSpec
			if spec.Sample != nil {
				cp := *spec.Sample
				if spec.Sample.Content != nil {
					cc := *spec.Sample.Content
					cc.Fields = append([]pluginsdk.NotificationField(nil), spec.Sample.Content.Fields...)
					cc.Blocks = append([]pluginsdk.NotificationBlock(nil), spec.Sample.Content.Blocks...)
					cc.Links = append([]pluginsdk.NotificationLink(nil), spec.Sample.Content.Links...)
					cp.Content = &cc
				}
				sampleCopy = &cp
			}
			name := strings.TrimSpace(spec.Name)
			if name == "" {
				name = spec.Type
			}
			out = append(out, RegisteredPluginNoticeType{
				FullType:    fullType,
				ShortType:   spec.Type,
				PluginID:    s.id,
				PluginName:  s.name,
				Name:        name,
				Description: strings.TrimSpace(spec.Description),
				Variables:   varsCopy,
				Sample:      sampleCopy,
				Running:     true,
				Enabled:     true,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].PluginID != out[j].PluginID {
			return out[i].PluginID < out[j].PluginID
		}
		return out[i].ShortType < out[j].ShortType
	})
	return out
}

// ResolvePluginNoticeType 根据完整标识（plugin:<plugin_id>:<type>）查找已注册的插件通知类型。
func (m *Manager) ResolvePluginNoticeType(fullType string) (*RegisteredPluginNoticeType, bool) {
	if m == nil {
		return nil, false
	}
	want := strings.TrimSpace(fullType)
	if want == "" {
		return nil, false
	}
	for _, item := range m.ListPluginNoticeTypes() {
		if item.FullType == want {
			cp := item
			return &cp, true
		}
	}
	return nil, false
}

// NormalizePluginNoticeTypeForCaller 将插件发送通知时携带的 notice_type 规范化为宿主唯一键 plugin:<plugin_id>:<type>：
// - 支持短名自动补全当前调用插件归属；
// - 若传入带前缀完整键，校验其 plugin_id 必须归属当前调用插件（防止跨插件冒充）；
// - 明确拒绝覆盖核心内置系统通知模板类型。
func NormalizePluginNoticeTypeForCaller(callerPluginID, rawType string) (string, bool) {
	raw := strings.TrimSpace(rawType)
	if raw == "" {
		return "", false
	}
	caller := strings.TrimSpace(callerPluginID)
	if pid, shortType, ok := pluginsdk.ParsePluginNoticeType(raw); ok {
		if caller != "" && pid != caller {
			return "", false
		}
		return pluginsdk.FormatPluginNoticeType(pid, shortType), true
	}
	if caller == "" {
		return "", false
	}
	if !pluginsdk.IsValidPluginNoticeShortType(raw) {
		return "", false
	}
	return pluginsdk.FormatPluginNoticeType(caller, raw), true
}

// reservedPluginTemplateVarKeys 定义禁止传入模板变量的保留字与危险凭据键。
var reservedPluginTemplateVarKeys = map[string]struct{}{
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

func isBlockedPluginTemplateVarKey(raw string) bool {
	key := strings.TrimSpace(raw)
	if key == "" || strings.HasPrefix(key, "_") {
		return true
	}
	lower := strings.ToLower(key)
	if _, bad := reservedPluginTemplateVarKeys[lower]; bad {
		return true
	}
	compact := strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(lower)
	if _, bad := reservedPluginTemplateVarKeys[compact]; bad {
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
	for _, tok := range splitKeyTokens(key) {
		switch tok {
		case "token", "tokens", "secret", "secrets", "password", "passwd", "pwd", "cookie", "cookies", "passkey":
			return true
		}
	}
	return false
}

// SanitizeTemplateVars 按白名单严格清洗插件通知模板变量：
// - 过滤全部保留字/下划线内部键/凭据敏感键；
// - 限制最大嵌套深度 4、每层最多 64 键、切片最多 64 项、单字符串最长 4096 字符；
// - 仅允许基础 JSON 类型，明确拒绝 NaN / ±Inf 与函数/结构体等非法类型。
func SanitizeTemplateVars(vars map[string]any) map[string]any {
	return sanitizePluginTemplateVarMap(vars, 0)
}

func sanitizePluginTemplateVarMap(in map[string]any, depth int) map[string]any {
	out := make(map[string]any)
	if len(in) == 0 || depth >= pluginTemplateVarsMaxDepth {
		return out
	}
	count := 0
	for k, v := range in {
		if count >= pluginTemplateVarsMaxKeys {
			break
		}
		key := strings.TrimSpace(k)
		if isBlockedPluginTemplateVarKey(key) {
			continue
		}
		sv, ok := sanitizePluginTemplateVarValue(v, depth+1)
		if !ok {
			continue
		}
		out[key] = sv
		count++
	}
	return out
}

func sanitizePluginTemplateVarValue(v any, depth int) (any, bool) {
	if v == nil {
		return nil, true
	}
	switch x := v.(type) {
	case string:
		if utf8.RuneCountInString(x) > pluginTemplateVarsMaxStringRunes {
			return truncateRunes(x, pluginTemplateVarsMaxStringRunes), true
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
		if depth >= pluginTemplateVarsMaxDepth {
			return nil, false
		}
		return sanitizePluginTemplateVarMap(x, depth), true
	case map[string]string:
		if depth >= pluginTemplateVarsMaxDepth {
			return nil, false
		}
		out := make(map[string]any, min(len(x), pluginTemplateVarsMaxKeys))
		count := 0
		for k, val := range x {
			if count >= pluginTemplateVarsMaxKeys {
				break
			}
			key := strings.TrimSpace(k)
			if isBlockedPluginTemplateVarKey(key) {
				continue
			}
			sv, _ := sanitizePluginTemplateVarValue(val, depth+1)
			out[key] = sv
			count++
		}
		return out, true
	case []any:
		if depth >= pluginTemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), pluginTemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			if sv, ok := sanitizePluginTemplateVarValue(x[i], depth+1); ok {
				arr = append(arr, sv)
			}
		}
		return arr, true
	case []string:
		if depth >= pluginTemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), pluginTemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			sv, _ := sanitizePluginTemplateVarValue(x[i], depth+1)
			arr = append(arr, sv)
		}
		return arr, true
	case []int:
		if depth >= pluginTemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), pluginTemplateVarsMaxSliceLen)
		arr := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			arr = append(arr, x[i])
		}
		return arr, true
	case []float64:
		if depth >= pluginTemplateVarsMaxDepth {
			return nil, false
		}
		limit := min(len(x), pluginTemplateVarsMaxSliceLen)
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

func isSafeHTTPNotificationLink(raw string) bool {
	cleaned := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw))
	if cleaned == "" {
		return false
	}
	u, err := url.Parse(cleaned)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

// ConvertPluginNotificationContent 将 pluginsdk.NotificationContent 转换为安全的 L0 domain.NotificationContent（过滤危险链接协议）。
func ConvertPluginNotificationContent(in *pluginsdk.NotificationContent) *domain.NotificationContent {
	if in == nil {
		return nil
	}
	out := &domain.NotificationContent{
		Title:       strings.TrimSpace(in.Title),
		Subtitle:    strings.TrimSpace(in.Subtitle),
		Summary:     strings.TrimSpace(in.Summary),
		Footer:      strings.TrimSpace(in.Footer),
		ImagePolicy: strings.ToLower(strings.TrimSpace(in.ImagePolicy)),
	}
	if len(in.Fields) > 0 {
		out.Fields = make([]domain.NotificationField, 0, len(in.Fields))
		for _, f := range in.Fields {
			out.Fields = append(out.Fields, domain.NotificationField{
				Label:  strings.TrimSpace(f.Label),
				Value:  strings.TrimSpace(f.Value),
				Short:  f.Short,
				Inline: f.Inline,
			})
		}
	}
	if len(in.Blocks) > 0 {
		out.Blocks = make([]domain.NotificationBlock, 0, len(in.Blocks))
		for _, b := range in.Blocks {
			out.Blocks = append(out.Blocks, domain.NotificationBlock{
				Title:     strings.TrimSpace(b.Title),
				Text:      b.Text,
				Lines:     append([]string(nil), b.Lines...),
				Collapsed: b.Collapsed,
				MaxLines:  b.MaxLines,
				MaxChars:  b.MaxChars,
			})
		}
	}
	if len(in.Links) > 0 {
		out.Links = make([]domain.NotificationLink, 0, len(in.Links))
		for _, lk := range in.Links {
			if !isSafeHTTPNotificationLink(lk.URL) {
				continue
			}
			out.Links = append(out.Links, domain.NotificationLink{
				Label: strings.TrimSpace(lk.Label),
				URL:   strings.TrimSpace(lk.URL),
			})
		}
	}
	return out
}
