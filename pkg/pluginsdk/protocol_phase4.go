package pluginsdk

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// ---------------- Phase 4：插件命令注册、结构化通知内容与自定义通知类型 DTO（#7 / #12 / #13 / #14） ----------------

// Phase 4 新增宿主运行时能力特性标识（通过 InitRequest.HostFeatures 与 GET /host/v1/capabilities 暴露）。
const (
	HostFeaturePluginCommands    = "plugin.commands.v1"
	HostFeatureStructuredNotify  = "notify.structured.v1"
	HostFeaturePluginNoticeTypes = "notify.plugin_types.v1"
)

// NotificationContent 图片策略常量。
const (
	NotificationImagePolicyAuto   = "auto"
	NotificationImagePolicyOmit   = "omit"
	NotificationImagePolicyPrefer = "prefer"
)

// PluginNoticeTypePrefix 是插件自定义通知类型在宿主中的唯一命名空间前缀（格式：plugin:<plugin_id>:<type>）。
const PluginNoticeTypePrefix = "plugin:"

var (
	// validPluginCommandRe 仅允许 / 开头 + 1~48 位小写字母、数字、下划线、冒号或连字符。
	validPluginCommandRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9_:-]{0,47}$`)
	// validPluginNoticeTypeRe 仅允许字母开头，1~48 位字母、数字、下划线、点或连字符。
	validPluginNoticeTypeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,47}$`)
	// validNoticeVarNameRe 限制模板变量名为合法标识符（禁止下划线开头内部键）。
	validNoticeVarNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

	// reservedHostCommands 为核心内置保留命令，任何插件均不得覆盖或碰撞。
	reservedHostCommands = map[string]struct{}{
		"/start":            {},
		"/help":             {},
		"/subscribe":        {},
		"/subscribes":       {},
		"/subs":             {},
		"/search":           {},
		"/transfer":         {},
		"/downloading":      {},
		"/download":         {},
		"/dl":               {},
		"/sites":            {},
		"/site":             {},
		"/cookiecloud":      {},
		"/mediaserver_sync": {},
		"/clear_cache":      {},
		"/version":          {},
	}

	// reservedBuiltinNoticeTypes 为宿主核心内置通知模板键，插件通知类型短名不得覆盖。
	reservedBuiltinNoticeTypes = map[string]struct{}{
		"downloadadded":     {},
		"organizesuccess":   {},
		"subscribeadded":    {},
		"subscribecomplete": {},
	}
)

// IsReservedHostCommand 判断给定命令（可带或不带前导斜杠）是否属于宿主内置保留命令。
func IsReservedHostCommand(cmd string) bool {
	norm := strings.ToLower(strings.TrimSpace(cmd))
	if norm == "" {
		return false
	}
	if !strings.HasPrefix(norm, "/") {
		norm = "/" + norm
	}
	_, ok := reservedHostCommands[norm]
	return ok
}

// NormalizePluginCommand 规范化插件命令为 `/<name>` 小写形式，并严格校验字符白名单与内置命令防碰撞。
func NormalizePluginCommand(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", fmt.Errorf("命令不能为空")
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	if !validPluginCommandRe.MatchString(s) {
		return "", fmt.Errorf("非法命令格式 %q（仅允许 / 开头的小写字母、数字与 _ : -，最长 48 字符）", raw)
	}
	if IsReservedHostCommand(s) {
		return "", fmt.Errorf("命令 %q 属于宿主内置保留命令，禁止插件覆盖", s)
	}
	return s, nil
}

// IsValidPluginNoticeShortType 判断插件自定义通知类型短名是否合法且不与核心模板名碰撞。
func IsValidPluginNoticeShortType(shortType string) bool {
	s := strings.TrimSpace(shortType)
	if !validPluginNoticeTypeRe.MatchString(s) {
		return false
	}
	if strings.Contains(s, "..") {
		return false
	}
	_, reserved := reservedBuiltinNoticeTypes[strings.ToLower(s)]
	return !reserved
}

// FormatPluginNoticeType 生成宿主唯一规范化的插件通知类型标识：plugin:<plugin_id>:<type>。
func FormatPluginNoticeType(pluginID, shortType string) string {
	pid := strings.TrimSpace(pluginID)
	st := strings.TrimSpace(shortType)
	if pid == "" || st == "" {
		return ""
	}
	return PluginNoticeTypePrefix + pid + ":" + st
}

// ParsePluginNoticeType 解析规范化插件通知类型标识 plugin:<plugin_id>:<type>。
func ParsePluginNoticeType(raw string) (pluginID string, shortType string, ok bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, PluginNoticeTypePrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(s, PluginNoticeTypePrefix)
	idx := strings.IndexByte(rest, ':')
	if idx <= 0 || idx >= len(rest)-1 {
		return "", "", false
	}
	pid := strings.TrimSpace(rest[:idx])
	st := strings.TrimSpace(rest[idx+1:])
	if !validPluginIDRe.MatchString(pid) || !IsValidPluginNoticeShortType(st) {
		return "", "", false
	}
	return pid, st, true
}

// PluginCommandSpec 描述插件在 manifest.yaml 中声明的远程 IM 命令。
type PluginCommandSpec struct {
	Cmd      string         `yaml:"cmd" json:"cmd"`                               // 如 /subscribe_toggle
	Action   string         `yaml:"action,omitempty" json:"action,omitempty"`     // 动作标识（缺省取去掉 / 的 cmd）
	Title    string         `yaml:"title,omitempty" json:"title,omitempty"`       // 简短显示名
	Desc     string         `yaml:"desc,omitempty" json:"desc,omitempty"`         // 命令说明（用于 help / Telegram setMyCommands）
	Data     map[string]any `yaml:"data,omitempty" json:"data,omitempty"`         // 可选默认负载
	Category string         `yaml:"category,omitempty" json:"category,omitempty"` // 可选分组
}

// NotificationField 表示结构化通知中的单个键值字段。
type NotificationField struct {
	Label  string `yaml:"label" json:"label"`
	Value  string `yaml:"value" json:"value"`
	Short  bool   `yaml:"short,omitempty" json:"short,omitempty"`
	Inline bool   `yaml:"inline,omitempty" json:"inline,omitempty"`
}

// IsShort 判断字段是否为短字段（short 或 inline 任一为 true）。
func (f NotificationField) IsShort() bool {
	return f.Short || f.Inline
}

// NotificationBlock 表示结构化通知中的内容块（支持折叠诊断明细与截断上限）。
type NotificationBlock struct {
	Title     string   `yaml:"title,omitempty" json:"title,omitempty"`
	Text      string   `yaml:"text,omitempty" json:"text,omitempty"`
	Lines     []string `yaml:"lines,omitempty" json:"lines,omitempty"`
	Collapsed bool     `yaml:"collapsed,omitempty" json:"collapsed,omitempty"`
	MaxLines  int      `yaml:"max_lines,omitempty" json:"max_lines,omitempty"`
	MaxChars  int      `yaml:"max_chars,omitempty" json:"max_chars,omitempty"`
}

// NotificationLink 表示结构化通知中的外链条目（仅允许 http:// 与 https://）。
type NotificationLink struct {
	Label string `yaml:"label" json:"label"`
	URL   string `yaml:"url" json:"url"`
}

// IsSafeNotificationURL 严格校验通知链接仅允许 http:// 或 https:// 协议。
func IsSafeNotificationURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

// NotificationContent 描述结构化通知内容，支持字段、内容块/折叠诊断明细、链接列表、页脚与图片策略。
type NotificationContent struct {
	Title       string              `yaml:"title,omitempty" json:"title,omitempty"`
	Subtitle    string              `yaml:"subtitle,omitempty" json:"subtitle,omitempty"`
	Summary     string              `yaml:"summary,omitempty" json:"summary,omitempty"`
	Fields      []NotificationField `yaml:"fields,omitempty" json:"fields,omitempty"`
	Blocks      []NotificationBlock `yaml:"blocks,omitempty" json:"blocks,omitempty"`
	Links       []NotificationLink  `yaml:"links,omitempty" json:"links,omitempty"`
	Footer      string              `yaml:"footer,omitempty" json:"footer,omitempty"`
	ImagePolicy string              `yaml:"image_policy,omitempty" json:"image_policy,omitempty"` // auto | omit | prefer
}

// PlainText 将结构化通知内容转换为清晰规整的纯文本回退（自动过滤非 http/https 链接）。
func (c *NotificationContent) PlainText() string {
	if c == nil {
		return ""
	}
	var sections []string
	if sub := strings.TrimSpace(c.Subtitle); sub != "" {
		sections = append(sections, sub)
	}
	if sum := strings.TrimSpace(c.Summary); sum != "" && sum != strings.TrimSpace(c.Subtitle) {
		sections = append(sections, sum)
	}
	if len(c.Fields) > 0 {
		var fieldLines []string
		for _, f := range c.Fields {
			label := strings.TrimSpace(f.Label)
			val := strings.TrimSpace(f.Value)
			if label == "" && val == "" {
				continue
			}
			if label != "" && val != "" {
				fieldLines = append(fieldLines, label+"："+val)
			} else if label != "" {
				fieldLines = append(fieldLines, label)
			} else {
				fieldLines = append(fieldLines, val)
			}
		}
		if len(fieldLines) > 0 {
			sections = append(sections, strings.Join(fieldLines, "\n"))
		}
	}
	for _, blk := range c.Blocks {
		var bodyLines []string
		if t := strings.TrimSpace(blk.Text); t != "" {
			bodyLines = append(bodyLines, strings.Split(strings.ReplaceAll(t, "\r\n", "\n"), "\n")...)
		}
		for _, ln := range blk.Lines {
			if s := strings.TrimSpace(ln); s != "" {
				bodyLines = append(bodyLines, s)
			}
		}
		if blk.MaxLines > 0 && len(bodyLines) > blk.MaxLines {
			bodyLines = append(bodyLines[:blk.MaxLines], "…")
		}
		body := strings.TrimSpace(strings.Join(bodyLines, "\n"))
		if blk.MaxChars > 0 {
			rs := []rune(body)
			if len(rs) > blk.MaxChars {
				body = string(rs[:blk.MaxChars]) + "…"
			}
		}
		blkTitle := strings.TrimSpace(blk.Title)
		if blkTitle == "" && body == "" {
			continue
		}
		if blkTitle != "" && body != "" {
			sections = append(sections, blkTitle+"\n"+body)
		} else if blkTitle != "" {
			sections = append(sections, blkTitle)
		} else {
			sections = append(sections, body)
		}
	}
	if len(c.Links) > 0 {
		var linkLines []string
		for _, lk := range c.Links {
			if !IsSafeNotificationURL(lk.URL) {
				continue
			}
			label := strings.TrimSpace(lk.Label)
			u := strings.TrimSpace(lk.URL)
			if label != "" {
				linkLines = append(linkLines, label+"："+u)
			} else {
				linkLines = append(linkLines, u)
			}
		}
		if len(linkLines) > 0 {
			sections = append(sections, strings.Join(linkLines, "\n"))
		}
	}
	if footer := strings.TrimSpace(c.Footer); footer != "" {
		sections = append(sections, footer)
	}
	return strings.TrimSpace(strings.Join(sections, "\n\n"))
}

// PluginNoticeVariableSpec 描述插件通知类型可用的单个模板变量元信息。
type PluginNoticeVariableSpec struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Example     any    `yaml:"example,omitempty" json:"example,omitempty"`
}

// PluginNoticeSampleSpec 描述插件通知类型的示例内容（支持结构化 content 或纯文本 title/text）。
type PluginNoticeSampleSpec struct {
	Title   string               `yaml:"title,omitempty" json:"title,omitempty"`
	Text    string               `yaml:"text,omitempty" json:"text,omitempty"`
	Content *NotificationContent `yaml:"content,omitempty" json:"content,omitempty"`
}

// PluginNoticeTypeSpec 描述插件在 manifest.yaml 中声明的自定义通知类型。
type PluginNoticeTypeSpec struct {
	Type        string                     `yaml:"type" json:"type"`
	Name        string                     `yaml:"name,omitempty" json:"name,omitempty"`
	Description string                     `yaml:"description,omitempty" json:"description,omitempty"`
	Sample      *PluginNoticeSampleSpec    `yaml:"sample,omitempty" json:"sample,omitempty"`
	Variables   []PluginNoticeVariableSpec `yaml:"variables,omitempty" json:"variables,omitempty"`
}
