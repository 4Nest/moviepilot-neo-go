package pluginsdk

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// 插件仪表盘组件模式与宿主安全限额常量。
const (
	DashboardWidgetModeDeclarative = "json_schema" // 声明式卡片视图（默认）
	DashboardWidgetModeESM         = "esm"         // 自定义 ESM / 沙箱 iframe 前端视图
	DashboardWidgetModeCustom      = "custom"      // esm 的兼容别名（归一化为 esm）

	MinDashboardWidgetRefreshSec     = 10
	DefaultDashboardWidgetRefreshSec = 60
	MaxDashboardWidgetRefreshSec     = 3600
	MaxDashboardWidgetsPerPlugin     = 8
	MaxDashboardWidgetCards          = 24
	DefaultDashboardWidgetMaxItems   = 5
	MaxDashboardWidgetMaxItems       = 20
	maxDashboardDataPathDepth        = 12
	maxDashboardDataPathLength       = 128
)

var (
	validDashboardConfigKeyRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	validDashboardExportRe    = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]{0,63}$`)
	validDashboardPathSegRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	validDashboardIconRe      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,47}$`)
	urlSchemePrefixRe         = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

	knownDashboardCardTypes = map[string]struct{}{
		"metric":   {},
		"status":   {},
		"kv":       {},
		"progress": {},
		"badge":    {},
		"list":     {},
		"table":    {},
	}

	knownDashboardFormats = map[string]struct{}{
		"":         {},
		"text":     {},
		"number":   {},
		"bytes":    {},
		"percent":  {},
		"duration": {},
		"datetime": {},
		"boolean":  {},
	}

	knownDashboardTones = map[string]struct{}{
		"":        {},
		"neutral": {},
		"info":    {},
		"ok":      {},
		"success": {},
		"warn":    {},
		"warning": {},
		"err":     {},
		"danger":  {},
		"accent":  {},
	}

	forbiddenJSProtoNames = map[string]struct{}{
		"__proto__":   {},
		"prototype":   {},
		"constructor": {},
	}
)

// DashboardWidgetKVItem 描述声明式 kv 区块内的单项键值条目。
type DashboardWidgetKVItem struct {
	Label    string `yaml:"label" json:"label"`
	DataPath string `yaml:"data_path,omitempty" json:"data_path,omitempty"`
	Value    string `yaml:"value,omitempty" json:"value,omitempty"`
	Format   string `yaml:"format,omitempty" json:"format,omitempty"`
	Tone     string `yaml:"tone,omitempty" json:"tone,omitempty"`
}

// DashboardWidgetCardSpec 描述声明式仪表盘组件中的单个内容块。
type DashboardWidgetCardSpec struct {
	ID         string                  `yaml:"id,omitempty" json:"id,omitempty"`
	Type       string                  `yaml:"type" json:"type"` // metric | status | kv | progress | badge | list | table
	Label      string                  `yaml:"label,omitempty" json:"label,omitempty"`
	DataPath   string                  `yaml:"data_path,omitempty" json:"data_path,omitempty"`
	Unit       string                  `yaml:"unit,omitempty" json:"unit,omitempty"`
	Format     string                  `yaml:"format,omitempty" json:"format,omitempty"`
	Tone       string                  `yaml:"tone,omitempty" json:"tone,omitempty"`
	TrueLabel  string                  `yaml:"true_label,omitempty" json:"true_label,omitempty"`
	FalseLabel string                  `yaml:"false_label,omitempty" json:"false_label,omitempty"`
	Hint       string                  `yaml:"hint,omitempty" json:"hint,omitempty"`
	Max        float64                 `yaml:"max,omitempty" json:"max,omitempty"`
	MaxPath    string                  `yaml:"max_path,omitempty" json:"max_path,omitempty"`
	Items      []DashboardWidgetKVItem `yaml:"items,omitempty" json:"items,omitempty"`
	Columns    []UITableColumn         `yaml:"columns,omitempty" json:"columns,omitempty"`
	MaxItems   int                     `yaml:"max_items,omitempty" json:"max_items,omitempty"`
	EmptyText  string                  `yaml:"empty_text,omitempty" json:"empty_text,omitempty"`
	ColSpan    int                     `yaml:"col_span,omitempty" json:"col_span,omitempty"` // 1 或 2
}

// DashboardWidgetSpec 描述插件向宿主主仪表盘注册的单个仪表盘组件（支持声明式卡片与自定义 ESM 视图）。
type DashboardWidgetSpec struct {
	ID                 string                    `yaml:"id,omitempty" json:"id,omitempty"`
	Title              string                    `yaml:"title" json:"title"`
	Description        string                    `yaml:"description,omitempty" json:"description,omitempty"`
	Icon               string                    `yaml:"icon,omitempty" json:"icon,omitempty"`
	Mode               string                    `yaml:"mode,omitempty" json:"mode,omitempty"`                                 // json_schema（默认）| esm（兼容 custom）
	DataAction         string                    `yaml:"data_action,omitempty" json:"data_action,omitempty"`                   // 声明式数据动作路径，如 /state
	RefreshIntervalSec int                       `yaml:"refresh_interval_sec,omitempty" json:"refresh_interval_sec,omitempty"` // 自动刷新间隔（秒，宿主强制 >= 10s）
	Size               string                    `yaml:"size,omitempty" json:"size,omitempty"`                                 // compact | normal | wide | full
	Cols               int                       `yaml:"cols,omitempty" json:"cols,omitempty"`                                 // 12 列网格推荐跨度：4 | 6 | 8 | 12
	Order              int                       `yaml:"order,omitempty" json:"order,omitempty"`
	EnabledConfigKey   string                    `yaml:"enabled_config_key,omitempty" json:"enabled_config_key,omitempty"`     // 联动插件持久化配置布尔键（如 dashboard_widget）
	DefaultEnabled     *bool                     `yaml:"default_enabled,omitempty" json:"default_enabled,omitempty"`           // 缺省启用语义
	Cards              []DashboardWidgetCardSpec `yaml:"cards,omitempty" json:"cards,omitempty"`
	// 自定义 ESM / 沙箱 iframe 视图字段（受 ui:esm 权限门禁保护）
	Entry         string `yaml:"entry,omitempty" json:"entry,omitempty"`
	ESMEntry      string `yaml:"esm_entry,omitempty" json:"esm_entry,omitempty"`
	ESMCSS        string `yaml:"esm_css,omitempty" json:"esm_css,omitempty"`
	IframeEntry   string `yaml:"iframe_entry,omitempty" json:"iframe_entry,omitempty"`
	ExportName    string `yaml:"export_name,omitempty" json:"export_name,omitempty"`
	Component     string `yaml:"component,omitempty" json:"component,omitempty"`
	MountProtocol string `yaml:"mount_protocol,omitempty" json:"mount_protocol,omitempty"`
}

// NormalizeDashboardWidgetCols 将 size/cols 归一化为宿主 12 列 Bento 网格支持的有效跨度（4 | 6 | 8 | 12）。
func NormalizeDashboardWidgetCols(cols int, size string, hasWideBlock bool) int {
	switch cols {
	case 4, 6, 8, 12:
		return cols
	}
	if cols > 0 {
		switch {
		case cols <= 4:
			return 4
		case cols <= 6:
			return 6
		case cols <= 8:
			return 8
		default:
			return 12
		}
	}
	switch strings.ToLower(strings.TrimSpace(size)) {
	case "compact", "sm", "small", "third":
		return 4
	case "normal", "md", "medium", "half":
		return 6
	case "wide", "lg", "large", "two_thirds":
		return 8
	case "full", "xl", "banner":
		return 12
	}
	if hasWideBlock {
		return 6
	}
	return 4
}

// NormalizeDashboardWidgetRefreshSec 将刷新周期归一化并施加宿主安全下限（>= 10s）与上限（<= 3600s）。
func NormalizeDashboardWidgetRefreshSec(sec int) int {
	if sec == 0 {
		return DefaultDashboardWidgetRefreshSec
	}
	if sec < MinDashboardWidgetRefreshSec {
		return MinDashboardWidgetRefreshSec
	}
	if sec > MaxDashboardWidgetRefreshSec {
		return MaxDashboardWidgetRefreshSec
	}
	return sec
}

// IsSafeDataPath 校验点路径是否安全（仅允许字母/数字/下划线/连字符分段，严格拒绝原型链污染关键词与超深路径）。
func IsSafeDataPath(raw string) bool {
	p := strings.TrimSpace(raw)
	if p == "" || len(p) > maxDashboardDataPathLength {
		return false
	}
	segs := strings.Split(p, ".")
	if len(segs) > maxDashboardDataPathDepth {
		return false
	}
	for _, seg := range segs {
		if seg == "" || !validDashboardPathSegRe.MatchString(seg) {
			return false
		}
		if _, bad := forbiddenJSProtoNames[strings.ToLower(seg)]; bad {
			return false
		}
	}
	return true
}

// ValidateDashboardActionPath 严格校验并归一化仪表盘组件声明的插件自身动作路径。
// 拒绝绝对 URL、协议相对地址、路径穿越、编码穿越、控制字符、跨插件 /api/* 路径以及 _internal/_proxy 内部端点。
func ValidateDashboardActionPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return "", errors.New("data_action 不能为空或根路径")
	}
	if urlSchemePrefixRe.MatchString(trimmed) || strings.HasPrefix(trimmed, "//") {
		return "", fmt.Errorf("data_action 禁止使用外部或协议 URL: %q", raw)
	}
	if strings.ContainsAny(trimmed, "\\?#\x00\r\n") {
		return "", fmt.Errorf("data_action 包含禁止字符: %q", raw)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", fmt.Errorf("data_action 包含控制字符: %q", raw)
		}
	}
	lowRaw := strings.ToLower(trimmed)
	if strings.Contains(lowRaw, "%2e") || strings.Contains(lowRaw, "%2f") || strings.Contains(lowRaw, "%5c") || strings.Contains(lowRaw, "%00") {
		return "", fmt.Errorf("data_action 禁止编码路径穿越或编码分隔符: %q", raw)
	}
	if unescaped, err := url.PathUnescape(trimmed); err != nil {
		return "", fmt.Errorf("data_action URL 编码无效: %q", raw)
	} else {
		if strings.ContainsAny(unescaped, "\\?#\x00\r\n") {
			return "", fmt.Errorf("data_action 解码后包含禁止字符: %q", raw)
		}
		for _, seg := range strings.Split(unescaped, "/") {
			if seg == "." || seg == ".." {
				return "", fmt.Errorf("data_action 禁止路径穿越段: %q", raw)
			}
		}
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("data_action 禁止路径穿越段: %q", raw)
		}
	}
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	if clean == "/" || !strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return "", fmt.Errorf("data_action 路径无效: %q", raw)
	}
	firstSeg := strings.TrimPrefix(clean, "/")
	if idx := strings.IndexByte(firstSeg, '/'); idx >= 0 {
		firstSeg = firstSeg[:idx]
	}
	switch strings.ToLower(firstSeg) {
	case "_internal", "_proxy", "api":
		return "", fmt.Errorf("data_action 禁止访问宿主或插件内部端点: %q", raw)
	}
	return clean, nil
}

func validateDashboardAssetRelPath(raw, fieldName string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return fmt.Errorf("%s 包含控制字符: %q", fieldName, raw)
		}
	}
	if urlSchemePrefixRe.MatchString(v) || strings.HasPrefix(v, "//") || strings.HasPrefix(v, "/") ||
		strings.Contains(v, `\`) || strings.Contains(v, "://") || strings.Contains(v, "..") ||
		strings.ContainsAny(v, "?#") {
		return fmt.Errorf("%s 路径不安全: %q", fieldName, raw)
	}
	clean := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(v)), "/")
	if clean == "" || clean == "." || strings.HasPrefix(clean, "..") ||
		clean == "manifest.yaml" || clean == "plugin.json" ||
		clean == "bin" || strings.HasPrefix(clean, "bin/") {
		return fmt.Errorf("%s 指向受保护路径: %q", fieldName, raw)
	}
	return nil
}

func normalizeDashboardAssetRelPath(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	// 保留非法路径特征（前导 /、反斜杠、://、..）以便 Validate() 精确拦截，不静默清洗掩盖越界配置。
	if strings.HasPrefix(v, "/") || strings.Contains(v, `\`) || strings.Contains(v, "://") || strings.Contains(v, "..") || urlSchemePrefixRe.MatchString(v) {
		return v
	}
	return strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(v)), "/")
}

func (m *Manifest) normalizeDashboardWidgetSpec(w *DashboardWidgetSpec, defaultID string) {
	if w == nil {
		return
	}
	w.ID = strings.TrimSpace(w.ID)
	if w.ID == "" {
		w.ID = defaultID
	}
	w.Title = strings.TrimSpace(w.Title)
	if w.Title == "" {
		if strings.TrimSpace(m.Name) != "" {
			w.Title = strings.TrimSpace(m.Name)
		} else {
			w.Title = m.ID
		}
	}
	w.Description = strings.TrimSpace(w.Description)
	w.Icon = strings.TrimSpace(w.Icon)
	w.Size = strings.ToLower(strings.TrimSpace(w.Size))
	w.EnabledConfigKey = strings.TrimSpace(w.EnabledConfigKey)

	w.Entry = normalizeDashboardAssetRelPath(w.Entry)
	w.ESMEntry = normalizeDashboardAssetRelPath(w.ESMEntry)
	if w.ESMEntry == "" && w.Entry != "" {
		w.ESMEntry = w.Entry
	}
	w.ESMCSS = normalizeDashboardAssetRelPath(w.ESMCSS)
	w.IframeEntry = normalizeDashboardAssetRelPath(w.IframeEntry)
	w.ExportName = strings.TrimSpace(w.ExportName)
	w.Component = strings.TrimSpace(w.Component)
	if w.ExportName == "" && w.Component != "" {
		w.ExportName = w.Component
	}
	w.MountProtocol = strings.ToLower(strings.TrimSpace(w.MountProtocol))

	mode := strings.ToLower(strings.TrimSpace(w.Mode))
	switch mode {
	case "":
		if len(w.Cards) == 0 && (w.ESMEntry != "" || w.IframeEntry != "" || w.ExportName != "") {
			mode = DashboardWidgetModeESM
		} else {
			mode = DashboardWidgetModeDeclarative
		}
	case DashboardWidgetModeCustom:
		mode = DashboardWidgetModeESM
	}
	w.Mode = mode

	if da := strings.TrimSpace(w.DataAction); da != "" {
		// 若是合法普通相对动作路径（不含协议/穿越/控制字符），补齐前导 "/"；非法值原样保留给 Validate() 报错。
		if norm, err := ValidateDashboardActionPath(da); err == nil {
			w.DataAction = norm
		} else {
			w.DataAction = da
		}
	}

	if w.RefreshIntervalSec >= 0 {
		w.RefreshIntervalSec = NormalizeDashboardWidgetRefreshSec(w.RefreshIntervalSec)
	}

	hasWideBlock := false
	for i := range w.Cards {
		c := &w.Cards[i]
		c.ID = strings.TrimSpace(c.ID)
		c.Type = strings.ToLower(strings.TrimSpace(c.Type))
		c.Label = strings.TrimSpace(c.Label)
		c.DataPath = strings.TrimSpace(c.DataPath)
		c.Unit = strings.TrimSpace(c.Unit)
		c.Format = strings.ToLower(strings.TrimSpace(c.Format))
		c.Tone = strings.ToLower(strings.TrimSpace(c.Tone))
		c.TrueLabel = strings.TrimSpace(c.TrueLabel)
		c.FalseLabel = strings.TrimSpace(c.FalseLabel)
		c.Hint = strings.TrimSpace(c.Hint)
		c.MaxPath = strings.TrimSpace(c.MaxPath)
		c.EmptyText = strings.TrimSpace(c.EmptyText)
		if c.Type == "table" || c.Type == "list" {
			if c.MaxItems <= 0 {
				c.MaxItems = DefaultDashboardWidgetMaxItems
			} else if c.MaxItems > MaxDashboardWidgetMaxItems {
				c.MaxItems = MaxDashboardWidgetMaxItems
			}
			if c.Type == "table" {
				hasWideBlock = true
			}
		}
		for j := range c.Items {
			c.Items[j].Label = strings.TrimSpace(c.Items[j].Label)
			c.Items[j].DataPath = strings.TrimSpace(c.Items[j].DataPath)
			c.Items[j].Value = strings.TrimSpace(c.Items[j].Value)
			c.Items[j].Format = strings.ToLower(strings.TrimSpace(c.Items[j].Format))
			c.Items[j].Tone = strings.ToLower(strings.TrimSpace(c.Items[j].Tone))
		}
	}

	w.Cols = NormalizeDashboardWidgetCols(w.Cols, w.Size, hasWideBlock)
}

func (m *Manifest) normalizeDashboardWidgets() {
	if m.UI.DashboardWidget != nil {
		m.normalizeDashboardWidgetSpec(m.UI.DashboardWidget, "default")
	}
	for i := range m.UI.DashboardWidgets {
		defaultID := fmt.Sprintf("widget-%d", i+1)
		if m.UI.DashboardWidget == nil && len(m.UI.DashboardWidgets) == 1 {
			defaultID = "default"
		}
		m.normalizeDashboardWidgetSpec(&m.UI.DashboardWidgets[i], defaultID)
	}
}

// EffectiveDashboardWidgets 将单数 dashboard_widget 与复数 dashboard_widgets 合并归一化为有序列表（返回副本）。
func (m *Manifest) EffectiveDashboardWidgets() []DashboardWidgetSpec {
	if m == nil {
		return nil
	}
	total := len(m.UI.DashboardWidgets)
	if m.UI.DashboardWidget != nil {
		total++
	}
	if total == 0 {
		return nil
	}
	out := make([]DashboardWidgetSpec, 0, total)
	if m.UI.DashboardWidget != nil {
		out = append(out, cloneDashboardWidgetSpec(*m.UI.DashboardWidget))
	}
	for _, w := range m.UI.DashboardWidgets {
		out = append(out, cloneDashboardWidgetSpec(w))
	}
	return out
}

func cloneDashboardWidgetSpec(src DashboardWidgetSpec) DashboardWidgetSpec {
	cp := src
	if src.DefaultEnabled != nil {
		v := *src.DefaultEnabled
		cp.DefaultEnabled = &v
	}
	if len(src.Cards) > 0 {
		cp.Cards = make([]DashboardWidgetCardSpec, len(src.Cards))
		for i, c := range src.Cards {
			cc := c
			if len(c.Items) > 0 {
				cc.Items = append([]DashboardWidgetKVItem(nil), c.Items...)
			}
			if len(c.Columns) > 0 {
				cc.Columns = append([]UITableColumn(nil), c.Columns...)
			}
			cp.Cards[i] = cc
		}
	}
	return cp
}

// HasCustomDashboardWidget 判断清单是否声明了任意自定义 ESM / iframe 模式的仪表盘组件。
func (m *Manifest) HasCustomDashboardWidget() bool {
	for _, w := range m.EffectiveDashboardWidgets() {
		if w.Mode == DashboardWidgetModeESM || w.ESMEntry != "" || w.Entry != "" || w.IframeEntry != "" {
			return true
		}
	}
	return false
}

func (m *Manifest) validateDashboardWidgets() error {
	widgets := m.EffectiveDashboardWidgets()
	if len(widgets) == 0 {
		return nil
	}
	if len(widgets) > MaxDashboardWidgetsPerPlugin {
		return fmt.Errorf("插件 %s 声明的仪表盘组件数量超过上限 (%d): %d", m.ID, MaxDashboardWidgetsPerPlugin, len(widgets))
	}

	seenIDs := make(map[string]struct{}, len(widgets))
	for _, w := range widgets {
		if !validIdentifierRe.MatchString(w.ID) {
			return fmt.Errorf("插件 %s 声明了非法仪表盘组件 id: %q", m.ID, w.ID)
		}
		if _, dup := seenIDs[w.ID]; dup {
			return fmt.Errorf("插件 %s 存在重复的仪表盘组件 id: %q", m.ID, w.ID)
		}
		seenIDs[w.ID] = struct{}{}

		if w.Icon != "" && !validDashboardIconRe.MatchString(w.Icon) {
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 包含非法 icon 名称: %q", m.ID, w.ID, w.Icon)
		}
		if w.RefreshIntervalSec < 0 {
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 的 refresh_interval_sec 不能为负数: %d", m.ID, w.ID, w.RefreshIntervalSec)
		}
		if w.EnabledConfigKey != "" {
			if !validDashboardConfigKeyRe.MatchString(w.EnabledConfigKey) || !IsSafeDataPath(w.EnabledConfigKey) {
				return fmt.Errorf("插件 %s 的仪表盘组件 %s 包含非法 enabled_config_key: %q", m.ID, w.ID, w.EnabledConfigKey)
			}
		}

		// 无论模式均先校验所有可能存在的资源路径与导出名，防止配置绕过
		if err := validateDashboardAssetRelPath(w.Entry, "entry"); err != nil {
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 配置非法: %w", m.ID, w.ID, err)
		}
		if err := validateDashboardAssetRelPath(w.ESMEntry, "esm_entry"); err != nil {
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 配置非法: %w", m.ID, w.ID, err)
		}
		if err := validateDashboardAssetRelPath(w.ESMCSS, "esm_css"); err != nil {
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 配置非法: %w", m.ID, w.ID, err)
		}
		if err := validateDashboardAssetRelPath(w.IframeEntry, "iframe_entry"); err != nil {
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 配置非法: %w", m.ID, w.ID, err)
		}
		if w.ExportName != "" {
			if !validDashboardExportRe.MatchString(w.ExportName) {
				return fmt.Errorf("插件 %s 的仪表盘组件 %s 包含非法 export_name: %q", m.ID, w.ID, w.ExportName)
			}
			if _, bad := forbiddenJSProtoNames[strings.ToLower(w.ExportName)]; bad {
				return fmt.Errorf("插件 %s 的仪表盘组件 %s 禁止使用保留名作为 export_name: %q", m.ID, w.ID, w.ExportName)
			}
		}
		if w.Component != "" {
			if !validDashboardExportRe.MatchString(w.Component) {
				return fmt.Errorf("插件 %s 的仪表盘组件 %s 包含非法 component: %q", m.ID, w.ID, w.Component)
			}
			if _, bad := forbiddenJSProtoNames[strings.ToLower(w.Component)]; bad {
				return fmt.Errorf("插件 %s 的仪表盘组件 %s 禁止使用保留名作为 component: %q", m.ID, w.ID, w.Component)
			}
		}
		switch w.MountProtocol {
		case "", MountProtocolMount, MountProtocolLegacyReact, MountProtocolIframe:
		default:
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 的 mount_protocol 无效: %q", m.ID, w.ID, w.MountProtocol)
		}

		switch w.Mode {
		case DashboardWidgetModeDeclarative:
			if w.DataAction != "" {
				if _, err := ValidateDashboardActionPath(w.DataAction); err != nil {
					return fmt.Errorf("插件 %s 的仪表盘组件 %s 校验失败: %w", m.ID, w.ID, err)
				}
			}
			if len(w.Cards) == 0 {
				return fmt.Errorf("插件 %s 的声明式仪表盘组件 %s 至少需要声明 1 个 cards 区块", m.ID, w.ID)
			}
			if len(w.Cards) > MaxDashboardWidgetCards {
				return fmt.Errorf("插件 %s 的仪表盘组件 %s 的 cards 数量超过上限 (%d): %d", m.ID, w.ID, MaxDashboardWidgetCards, len(w.Cards))
			}
			needsAction := false
			for idx, c := range w.Cards {
				if _, ok := knownDashboardCardTypes[c.Type]; !ok {
					return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个卡片类型无效: %q", m.ID, w.ID, idx+1, c.Type)
				}
				if _, ok := knownDashboardFormats[c.Format]; !ok {
					return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个卡片 format 无效: %q", m.ID, w.ID, idx+1, c.Format)
				}
				if _, ok := knownDashboardTones[c.Tone]; !ok {
					return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个卡片 tone 无效: %q", m.ID, w.ID, idx+1, c.Tone)
				}
				if c.DataPath != "" {
					if !IsSafeDataPath(c.DataPath) {
						return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个卡片 data_path 不安全: %q", m.ID, w.ID, idx+1, c.DataPath)
					}
					needsAction = true
				}
				if c.MaxPath != "" {
					if !IsSafeDataPath(c.MaxPath) {
						return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个卡片 max_path 不安全: %q", m.ID, w.ID, idx+1, c.MaxPath)
					}
					needsAction = true
				}
				if c.Type == "metric" || c.Type == "status" || c.Type == "progress" || c.Type == "badge" {
					if c.DataPath == "" {
						return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个 %s 卡片缺少 data_path", m.ID, w.ID, idx+1, c.Type)
					}
				}
				if c.Type == "table" && len(c.Columns) == 0 {
					return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个 table 卡片缺少 columns 定义", m.ID, w.ID, idx+1)
				}
				if c.Type == "list" || c.Type == "table" {
					needsAction = true
				}
				for j, item := range c.Items {
					if item.DataPath != "" {
						if !IsSafeDataPath(item.DataPath) {
							return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个 kv 卡片第 %d 项 data_path 不安全: %q", m.ID, w.ID, idx+1, j+1, item.DataPath)
						}
						needsAction = true
					}
					if _, ok := knownDashboardFormats[item.Format]; !ok {
						return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个 kv 卡片第 %d 项 format 无效: %q", m.ID, w.ID, idx+1, j+1, item.Format)
					}
					if _, ok := knownDashboardTones[item.Tone]; !ok {
						return fmt.Errorf("插件 %s 的仪表盘组件 %s 第 %d 个 kv 卡片第 %d 项 tone 无效: %q", m.ID, w.ID, idx+1, j+1, item.Tone)
					}
				}
			}
			if needsAction && w.DataAction == "" {
				return fmt.Errorf("插件 %s 的声明式仪表盘组件 %s 使用了动态数据块但未声明 data_action", m.ID, w.ID)
			}

		case DashboardWidgetModeESM:
			if w.DataAction != "" {
				if _, err := ValidateDashboardActionPath(w.DataAction); err != nil {
					return fmt.Errorf("插件 %s 的仪表盘组件 %s 校验失败: %w", m.ID, w.ID, err)
				}
			}
			// ESM 模式允许显式声明 entry/esm_entry/iframe_entry，或继承插件顶层 ui.esm_entry / ui.iframe_entry
			hasEntry := w.ESMEntry != "" || w.IframeEntry != "" || m.UI.ESMEntry != "" || m.UI.IframeEntry != ""
			if !hasEntry {
				return fmt.Errorf("插件 %s 的自定义仪表盘组件 %s 缺少有效的 esm_entry / entry / iframe_entry", m.ID, w.ID)
			}

		default:
			return fmt.Errorf("插件 %s 的仪表盘组件 %s 的 mode 无效: %q（仅支持 json_schema 或 esm）", m.ID, w.ID, w.Mode)
		}
	}

	return nil
}
