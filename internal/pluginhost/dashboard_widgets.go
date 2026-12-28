package pluginhost

import (
	"context"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// DashboardWidgetEntry 是宿主向前端主仪表盘聚合返回的单个可用插件仪表盘组件描述。
type DashboardWidgetEntry struct {
	Key                string                              `json:"key"`
	PluginID           string                              `json:"plugin_id"`
	PluginName         string                              `json:"plugin_name"`
	PluginVersion      string                              `json:"plugin_version"`
	PluginIcon         string                              `json:"plugin_icon,omitempty"`
	TrustLevel         string                              `json:"trust_level"`
	WidgetID           string                              `json:"widget_id"`
	Title              string                              `json:"title"`
	Description        string                              `json:"description,omitempty"`
	Icon               string                              `json:"icon,omitempty"`
	Mode               string                              `json:"mode"` // json_schema | esm
	DataAction         string                              `json:"data_action,omitempty"`
	RefreshIntervalSec int                                 `json:"refresh_interval_sec"`
	Cols               int                                 `json:"cols"`
	Order              int                                 `json:"order"`
	DefaultEnabled     bool                                `json:"default_enabled"`
	Cards              []pluginsdk.DashboardWidgetCardSpec `json:"cards,omitempty"`
	ESMEntry           string                              `json:"esm_entry,omitempty"`
	ESMCSS             string                              `json:"esm_css,omitempty"`
	IframeEntry        string                              `json:"iframe_entry,omitempty"`
	ExportName         string                              `json:"export_name,omitempty"`
	MountProtocol      string                              `json:"mount_protocol,omitempty"`
	AssetsVersion      string                              `json:"assets_version,omitempty"`
	UIESMAuthorized    bool                                `json:"ui_esm_authorized,omitempty"`

	pluginOrder int
}

// GetDashboardWidgets 聚合当前已安装、已启动且已启用插件向主仪表盘注册的组件。
// 安全守卫：
//   - 非超管直接返回空切片（与插件动作代理权限一致）；
//   - 已禁用、已停止、崩溃或已卸载插件绝不暴露；
//   - 声明 enabled_config_key 时按插件持久化配置布尔值严格判定；
//   - 声明式 data_action 经 ValidateDashboardActionPath + SanitizePluginActionPath 双重校验；
//   - 自定义 ESM / iframe 视图强制校验 ui:esm 权限授权、插件目录内真实文件存在性与防 symlink 逃逸。
func (m *Manager) GetDashboardWidgets(ctx context.Context, isSuperuser bool) []DashboardWidgetEntry {
	out := make([]DashboardWidgetEntry, 0)
	if m == nil || !isSuperuser {
		return out
	}

	m.mu.RLock()
	list := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		list = append(list, mp)
	}
	m.mu.RUnlock()

	for _, mp := range list {
		mp.mu.RLock()
		manifest := mp.manifest
		state := mp.state
		enabled := mp.enabled
		uninstalled := mp.uninstalled
		pluginDir := mp.dir
		meta := mp.meta
		mp.mu.RUnlock()

		if uninstalled || state != StateRunning || !enabled {
			continue
		}

		specs := manifest.EffectiveDashboardWidgets()
		if len(specs) == 0 {
			continue
		}

		// 仅当存在声明了 enabled_config_key 的组件时才读取该插件持久化配置，避免无谓 I/O。
		var (
			cfgLoaded bool
			cfg       map[string]any
			cfgErr    error
		)
		needsCfg := false
		for _, spec := range specs {
			if strings.TrimSpace(spec.EnabledConfigKey) != "" {
				needsCfg = true
				break
			}
		}
		if needsCfg {
			cfg, cfgErr = m.getConfig(ctx, manifest.StorageNamespace)
			cfgLoaded = cfgErr == nil
		}

		uiESMAuthorized := m.hasUIESMAccess(mp)
		_, defaultESMEntry, defaultESMCSS, defaultIframeEntry, defaultAssetsVer, icon := resolvePluginAssetsCached(mp)
		trustLevel := resolveEffectivePluginTrustLevel(manifest.ID, meta)

		for _, w := range specs {
			allowed, defaultEnabled := evaluateWidgetConfigVisibility(w, cfg, cfgLoaded)
			if !allowed {
				continue
			}

			entry := DashboardWidgetEntry{
				Key:                "plugin:" + manifest.ID + ":" + w.ID,
				PluginID:           manifest.ID,
				PluginName:         manifest.Name,
				PluginVersion:      manifest.Version,
				PluginIcon:         icon,
				TrustLevel:         trustLevel,
				WidgetID:           w.ID,
				Title:              w.Title,
				Description:        w.Description,
				Icon:               w.Icon,
				Mode:               w.Mode,
				RefreshIntervalSec: pluginsdk.NormalizeDashboardWidgetRefreshSec(w.RefreshIntervalSec),
				Cols:               pluginsdk.NormalizeDashboardWidgetCols(w.Cols, w.Size, widgetHasWideBlock(w)),
				Order:              w.Order,
				DefaultEnabled:     defaultEnabled,
				pluginOrder:        manifest.Order,
			}

			switch w.Mode {
			case pluginsdk.DashboardWidgetModeDeclarative:
				if w.DataAction != "" {
					cleanAction, err := sanitizeDashboardWidgetAction(w.DataAction)
					if err != nil {
						continue
					}
					entry.DataAction = cleanAction
				}
				safeCards := filterSafeDashboardCards(w.Cards)
				if len(safeCards) == 0 {
					continue
				}
				if dashboardCardsRequireAction(safeCards) && entry.DataAction == "" {
					continue
				}
				entry.Cards = safeCards
				out = append(out, entry)

			case pluginsdk.DashboardWidgetModeESM:
				// Fail-Closed：未获 ui:esm 权限授权绝不向主仪表盘暴露自定义前端视图
				if !uiESMAuthorized {
					continue
				}
				if w.DataAction != "" {
					cleanAction, err := sanitizeDashboardWidgetAction(w.DataAction)
					if err != nil {
						continue
					}
					entry.DataAction = cleanAction
				}
				mountProtocol := resolveWidgetMountProtocol(manifest, w, trustLevel)
				useIframe := trustLevel == pluginsdk.TrustLevelCommunity || mountProtocol == pluginsdk.MountProtocolIframe

				if useIframe {
					iframeURL, iframeRel := resolveWidgetAssetURL(pluginDir, manifest, w.IframeEntry, defaultIframeEntry, true)
					if iframeURL == "" {
						continue
					}
					entry.IframeEntry = iframeURL
					entry.MountProtocol = pluginsdk.MountProtocolIframe
					entry.ExportName = w.ExportName
					entry.UIESMAuthorized = true
					if iframeRel != "" {
						entry.AssetsVersion = ComputePluginAssetsVersion(pluginDir, manifest.Version, "", "", iframeRel)
					} else {
						entry.AssetsVersion = defaultAssetsVer
					}
					out = append(out, entry)
					continue
				}

				esmURL, esmRel := resolveWidgetAssetURL(pluginDir, manifest, w.ESMEntry, defaultESMEntry, false)
				if esmURL == "" {
					continue
				}
				cssURL, cssRel := resolveWidgetAssetURL(pluginDir, manifest, w.ESMCSS, defaultESMCSS, false)
				entry.ESMEntry = esmURL
				entry.ESMCSS = cssURL
				entry.ExportName = w.ExportName
				entry.MountProtocol = mountProtocol
				entry.UIESMAuthorized = true
				if esmRel != "" || cssRel != "" {
					effESM := esmRel
					if effESM == "" {
						effESM = manifest.UI.ESMEntry
					}
					effCSS := cssRel
					if effCSS == "" {
						effCSS = manifest.UI.ESMCSS
					}
					entry.AssetsVersion = ComputePluginAssetsVersion(pluginDir, manifest.Version, effESM, effCSS)
				} else {
					entry.AssetsVersion = defaultAssetsVer
				}
				out = append(out, entry)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].pluginOrder != out[j].pluginOrder {
			return out[i].pluginOrder < out[j].pluginOrder
		}
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		if out[i].PluginID != out[j].PluginID {
			return out[i].PluginID < out[j].PluginID
		}
		return out[i].WidgetID < out[j].WidgetID
	})
	return out
}

func resolveEffectivePluginTrustLevel(pluginID string, meta InstalledPluginMeta) string {
	trustLevel := meta.TrustLevel
	if shouldPromoteBuiltinOfficialMeta(pluginID, &meta) {
		return pluginsdk.TrustLevelOfficial
	}
	if trustLevel == "" {
		if isBuiltinOfficialPlugin(pluginID) {
			return pluginsdk.TrustLevelOfficial
		}
		return pluginsdk.TrustLevelCommunity
	}
	return trustLevel
}

func resolveWidgetMountProtocol(manifest pluginsdk.Manifest, w pluginsdk.DashboardWidgetSpec, trustLevel string) string {
	if trustLevel == pluginsdk.TrustLevelCommunity {
		return pluginsdk.MountProtocolIframe
	}
	if p := strings.ToLower(strings.TrimSpace(w.MountProtocol)); p != "" {
		return p
	}
	if p := strings.ToLower(strings.TrimSpace(manifest.UI.MountProtocol)); p != "" {
		return p
	}
	if isBuiltinOfficialPlugin(manifest.ID) {
		return pluginsdk.MountProtocolLegacyReact
	}
	return pluginsdk.MountProtocolMount
}

// evaluateWidgetConfigVisibility 判定组件是否应对外暴露及其默认画布显隐语义。
// 规则：
//   - 若声明 enabled_config_key：
//     - 读取配置失败时 Fail-Closed 不暴露；
//     - 配置中存在该键时严格按布尔值决定（true 暴露且默认显示，false 过滤不暴露）；
//     - 配置中未设置该键时遵循 default_enabled（显式 true 才暴露，否则不暴露，确保需勾选开关的插件克制不打扰）。
//   - 若未声明 enabled_config_key：
//     - 始终暴露；default_enabled 缺省为 true，显式 false 时由前端收纳到「添加卡片」按需添加。
func evaluateWidgetConfigVisibility(w pluginsdk.DashboardWidgetSpec, cfg map[string]any, cfgLoaded bool) (expose bool, defaultEnabled bool) {
	key := strings.TrimSpace(w.EnabledConfigKey)
	if key == "" {
		if w.DefaultEnabled != nil {
			return true, *w.DefaultEnabled
		}
		return true, true
	}
	if !cfgLoaded {
		return false, false
	}
	raw, exists := lookupSafeConfigPath(cfg, key)
	if exists {
		on, ok := parseConfigBoolValue(raw)
		if !ok {
			return false, false
		}
		return on, on
	}
	if w.DefaultEnabled != nil && *w.DefaultEnabled {
		return true, true
	}
	return false, false
}

func lookupSafeConfigPath(cfg map[string]any, key string) (any, bool) {
	if len(cfg) == 0 || !pluginsdk.IsSafeDataPath(key) {
		return nil, false
	}
	if v, ok := cfg[key]; ok {
		return v, true
	}
	parts := strings.Split(key, ".")
	var cur any = cfg
	for _, seg := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func parseConfigBoolValue(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case int:
		return v != 0, true
	case int64:
		return v != 0, true
	case float64:
		return v != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off", "":
			return false, true
		default:
			if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				return n != 0, true
			}
			return false, false
		}
	default:
		return false, false
	}
}

func sanitizeDashboardWidgetAction(raw string) (string, error) {
	norm, err := pluginsdk.ValidateDashboardActionPath(raw)
	if err != nil {
		return "", err
	}
	return SanitizePluginActionPath(norm)
}

func widgetHasWideBlock(w pluginsdk.DashboardWidgetSpec) bool {
	for _, c := range w.Cards {
		if c.Type == "table" {
			return true
		}
	}
	return false
}

func filterSafeDashboardCards(cards []pluginsdk.DashboardWidgetCardSpec) []pluginsdk.DashboardWidgetCardSpec {
	if len(cards) == 0 {
		return nil
	}
	out := make([]pluginsdk.DashboardWidgetCardSpec, 0, len(cards))
	for _, c := range cards {
		if c.DataPath != "" && !pluginsdk.IsSafeDataPath(c.DataPath) {
			continue
		}
		if c.MaxPath != "" && !pluginsdk.IsSafeDataPath(c.MaxPath) {
			continue
		}
		if len(c.Items) > 0 {
			safeItems := make([]pluginsdk.DashboardWidgetKVItem, 0, len(c.Items))
			for _, it := range c.Items {
				if it.DataPath != "" && !pluginsdk.IsSafeDataPath(it.DataPath) {
					continue
				}
				safeItems = append(safeItems, it)
			}
			c.Items = safeItems
		}
		out = append(out, c)
	}
	return out
}

func dashboardCardsRequireAction(cards []pluginsdk.DashboardWidgetCardSpec) bool {
	for _, c := range cards {
		if c.DataPath != "" || c.MaxPath != "" || c.Type == "list" || c.Type == "table" {
			return true
		}
		for _, it := range c.Items {
			if it.DataPath != "" {
				return true
			}
		}
	}
	return false
}

// resolveWidgetAssetURL 校验并构建插件目录内的安全资产路由 URL，防目录穿越、symlink 逃逸、二进制与 manifest 泄露。
func resolveWidgetAssetURL(pluginDir string, manifest pluginsdk.Manifest, widgetRel, fallbackURL string, htmlOnly bool) (assetURL string, resolvedRel string) {
	rel := strings.TrimSpace(widgetRel)
	if rel == "" {
		if fallbackURL == "" {
			return "", ""
		}
		if htmlOnly {
			low := strings.ToLower(fallbackURL)
			if !strings.HasSuffix(low, ".html") && !strings.HasSuffix(low, ".htm") {
				return "", ""
			}
		}
		return fallbackURL, ""
	}
	if strings.Contains(rel, "..") || strings.HasPrefix(rel, "/") || strings.Contains(rel, `\`) || strings.Contains(rel, "://") {
		return "", ""
	}
	cleanRel := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(rel)), "/")
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "..") {
		return "", ""
	}
	cleanBin := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(strings.TrimSpace(manifest.Binary))), "/")
	if cleanRel == "manifest.yaml" || cleanRel == "plugin.json" ||
		cleanRel == "bin" || strings.HasPrefix(cleanRel, "bin/") ||
		(cleanBin != "" && cleanBin != "." && cleanRel == cleanBin) {
		return "", ""
	}
	if htmlOnly {
		ext := strings.ToLower(path.Ext(cleanRel))
		if ext != ".html" && ext != ".htm" {
			return "", ""
		}
	}

	if strings.TrimSpace(pluginDir) == "" {
		return "", ""
	}
	baseReal, err := filepath.EvalSymlinks(pluginDir)
	if err != nil {
		return "", ""
	}
	targetPath := filepath.Join(baseReal, filepath.FromSlash(cleanRel))
	realFile, err := filepath.EvalSymlinks(targetPath)
	if err != nil {
		return "", ""
	}
	if realFile != baseReal && !strings.HasPrefix(realFile, baseReal+string(os.PathSeparator)) {
		return "", ""
	}
	st, err := os.Stat(realFile)
	if err != nil || !st.Mode().IsRegular() {
		return "", ""
	}

	rawSegs := strings.Split(cleanRel, "/")
	escapedSegs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg != "" {
			escapedSegs = append(escapedSegs, url.PathEscape(seg))
		}
	}
	return "/api/v1/plugin/assets/" + url.PathEscape(manifest.ID) + "/" + strings.Join(escapedSegs, "/"), cleanRel
}
