package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

const (
	U115StrmConfigKey    = "U115StrmConfig"
	CloudSuiteEnabledKey = "CloudSuiteEnabled"

	MPPublicURLConfigKey = "MP_PUBLIC_URL"

	RedirectBaseSourceTemplate    = "template"
	RedirectBaseSourceMPPublicURL = "mp_public_url"
	RedirectBaseSourcePublicURL   = "public_url"
	RedirectBaseSourceAppDomain   = "app_domain"
	RedirectBaseSourceFallback    = "fallback"
)

// RedirectBaseResolution 描述当前生效的 STRM {{redirect_base}} 及其来源。
type RedirectBaseResolution struct {
	BaseURL    string `json:"effective_redirect_base"`
	Source     string `json:"redirect_base_source"`
	IsFallback bool   `json:"is_fallback"`
}

// IsCloudSuiteEnabled 读取「云盘与 STRM」整套链路总开关。
// 未显式配置时默认返回 true，确保已有云盘/STRM 用户无感升级；显式设为 false 时关闭后台巡检、离线同步、LifeEvent、302 反代与同步删除联动。
func IsCloudSuiteEnabled(ctx context.Context, database *db.DB) bool {
	if database == nil {
		return true
	}
	raw, ok, err := database.GetConfig(ctx, CloudSuiteEnabledKey)
	if err != nil || !ok || raw == nil {
		return true
	}
	if b, ok := coerceFlexBool(raw); ok {
		return b
	}
	return true
}

// StrmRuntimeConfig 聚合全局 U115StrmConfig 与自动继承自 Directories 的 115 目录同步映射。
type StrmRuntimeConfig struct {
	StrmOutputDir            string                    `json:"strm_output_dir"`
	StrmURLTemplate          string                    `json:"strm_url_template"`
	PublicURL                string                    `json:"public_url"`
	EffectiveRedirectURL     string                    `json:"effective_redirect_url"`
	EffectiveRedirectBase    string                    `json:"effective_redirect_base"`
	RedirectBaseSource       string                    `json:"redirect_base_source"`
	StrmFollowSubtitles      bool                      `json:"strm_follow_subtitles"`
	StrmSyncMode             string                    `json:"strm_sync_mode"`
	StrmNumThreads           int                       `json:"strm_num_threads"`
	StrmMetadataCopyerMode   string                    `json:"strm_metadata_copyer_mode"`
	StrmMetadataExt          string                    `json:"strm_metadata_ext"`
	StrmMetadataCovered      bool                      `json:"strm_metadata_covered"`
	LifeEventIntervalSec     int                       `json:"lifeevent_interval_sec"`
	Audit12LibsCron          string                    `json:"audit_12libs_cron"`
	StagingPrefixes          []string                  `json:"staging_prefixes"`
	StrmFilter               strm.StrmFilterConfig     `json:"strm_filter"`
	StrmDeleteFuse           strm.StrmDeleteFuseConfig `json:"strm_delete_fuse"`
	MultiPlayback            bool                      `json:"multi_playback"`
	MultiPlaybackTempDir     string                    `json:"multi_playback_temp_dir"`
	MultiPlaybackDeleteDelay int                       `json:"multi_playback_delete_delay"`
	CustomMappings           []strm.SyncMapping        `json:"custom_mappings"`
	EffectiveMappings        []strm.SyncMapping        `json:"effective_mappings"`
	DefaultEmbyServer        string                    `json:"default_emby_server,omitempty"`
	EmbyServers              []StrmEmbyServerOption    `json:"emby_servers,omitempty"`
}

// StrmEmbyServerOption 描述可用于 STRM 生成/巡检刷新目标的 Emby/Jellyfin/绿联实例。
type StrmEmbyServerOption struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Enabled  bool   `json:"enabled"`
	StrmOnly bool   `json:"strm_only"`
}

// DefaultStagingPrefixes 定义严禁生成 STRM 的 115 中转与多端播放临时目录前缀。
var DefaultStagingPrefixes = []string{"/BT", "/AnimeBT", "/Offline", "/云下载", "/TempStream"}

// LoadStrmRuntimeConfig 从数据库动态组装统一 STRM 配置，并自动同步「目录设置 Directories」中目标存储为 115 的目录规则。
func LoadStrmRuntimeConfig(ctx context.Context, database *db.DB, defaultStrmRoot, fallbackRedirectBaseURL string) StrmRuntimeConfig {
	cfg := StrmRuntimeConfig{
		StrmOutputDir:            strings.TrimSpace(defaultStrmRoot),
		StrmFollowSubtitles:      true,
		StrmSyncMode:             string(strm.GenerateModeIncremental),
		StrmNumThreads:           8,
		StrmMetadataCopyerMode:   "下载模式",
		StrmMetadataExt:          ".nfo;.jpg;jpeg;.png;.svg;.ass;.srt;.sup;.mp3;.flac;.wav;.aac;mka",
		StrmMetadataCovered:      false,
		LifeEventIntervalSec:     120,
		Audit12LibsCron:          "0 4 * * *",
		StrmDeleteFuse:           strm.DefaultStrmDeleteFuseConfig(),
		StagingPrefixes:          append([]string(nil), DefaultStagingPrefixes...),
		MultiPlayback:            true,
		MultiPlaybackTempDir:     "/TempStream",
		MultiPlaybackDeleteDelay: 0,
	}
	if cfg.StrmOutputDir == "" {
		cfg.StrmOutputDir = "/media/strm"
	}

	var rawMap map[string]any
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
			if m, ok := raw.(map[string]any); ok {
				rawMap = m
			} else if b, merr := json.Marshal(raw); merr == nil {
				_ = json.Unmarshal(b, &rawMap)
			}
		}
	}
	if rawMap != nil {
		if s := firstNonEmptyMapStr(rawMap, "strm_output_dir", "dir_strm_output"); s != "" {
			cfg.StrmOutputDir = s
		}
		if s := firstNonEmptyMapStr(rawMap, "strm_url_template", "dir_strm_template"); s != "" {
			cfg.StrmURLTemplate = s
		}
		if v, exists := rawMap["strm_follow_subtitles"]; exists {
			if b, ok := coerceFlexBool(v); ok {
				cfg.StrmFollowSubtitles = b
			}
		}
		if s := firstNonEmptyMapStr(rawMap, "strm_sync_mode"); s != "" {
			cfg.StrmSyncMode = s
		}
		if n := toIntAnyLocal(rawMap["strm_num_threads"]); n > 0 {
			if n > 64 {
				n = 64
			}
			cfg.StrmNumThreads = n
		}
		if s := firstNonEmptyMapStr(rawMap, "strm_metadata_copyer_mode"); s != "" {
			cfg.StrmMetadataCopyerMode = s
		}
		if s := firstNonEmptyMapStr(rawMap, "strm_metadata_ext"); s != "" {
			cfg.StrmMetadataExt = s
		}
		if v, exists := rawMap["strm_metadata_covered"]; exists {
			if b, ok := coerceFlexBool(v); ok {
				cfg.StrmMetadataCovered = b
			}
		}
		if n := toIntAnyLocal(rawMap["lifeevent_interval_sec"]); n >= 30 {
			cfg.LifeEventIntervalSec = n
		}
		if s := firstNonEmptyMapStr(rawMap, "audit_12libs_cron"); s != "" {
			cfg.Audit12LibsCron = s
		}
		explicitEmptyStaging := false
		if rawStaging, exists := rawMap["staging_prefixes"]; exists && rawStaging != nil {
			sp := parseStringSliceAny(rawStaging)
			if sp == nil {
				sp = []string{}
			}
			cfg.StagingPrefixes = sp
			if len(sp) == 0 {
				explicitEmptyStaging = true
			}
		}
		if sfRaw, exists := rawMap["strm_filter"]; exists && sfRaw != nil {
			if b, merr := json.Marshal(sfRaw); merr == nil {
				var sf strm.StrmFilterConfig
				if json.Unmarshal(b, &sf) == nil {
					if norm, nerr := strm.NormalizeStrmFilterConfig(sf); nerr == nil {
						sf = norm
					}
					cfg.StrmFilter = sf
				}
			}
		}
		if dfRaw, exists := rawMap["strm_delete_fuse"]; exists && dfRaw != nil {
			if b, merr := json.Marshal(dfRaw); merr == nil {
				var df strm.StrmDeleteFuseConfig
				if json.Unmarshal(b, &df) == nil {
					if norm, nerr := strm.NormalizeStrmDeleteFuseConfig(df); nerr == nil {
						df = norm
					}
					cfg.StrmDeleteFuse = df
				}
			}
		}
		if v, exists := rawMap["multi_playback"]; exists {
			if b, ok := coerceFlexBool(v); ok {
				cfg.MultiPlayback = b
			}
		}
		if s := firstNonEmptyMapStr(rawMap, "multi_playback_temp_dir"); s != "" {
			cfg.MultiPlaybackTempDir = normalizeCloudDir(s)
		}
		if v, exists := rawMap["multi_playback_delete_delay"]; exists {
			if n := toIntAnyLocal(v); n >= 0 {
				if n > 1440 {
					n = 1440
				}
				cfg.MultiPlaybackDeleteDelay = n
			}
		}
		// 仅当用户未显式清空 staging_prefixes 时，确保多端播放临时目录处于中转屏蔽前缀中
		if cfg.MultiPlaybackTempDir != "" && !explicitEmptyStaging {
			hasTemp := false
			for _, p := range cfg.StagingPrefixes {
				if strings.EqualFold(normalizeCloudDir(p), normalizeCloudDir(cfg.MultiPlaybackTempDir)) {
					hasTemp = true
					break
				}
			}
			if !hasTemp {
				cfg.StagingPrefixes = append(cfg.StagingPrefixes, cfg.MultiPlaybackTempDir)
			}
		}
		if cmRaw, exists := rawMap["custom_mappings"]; exists && cmRaw != nil {
			if b, merr := json.Marshal(cmRaw); merr == nil {
				var custom []strm.SyncMapping
				if json.Unmarshal(b, &custom) == nil {
					for i := range custom {
						custom[i].Source = "custom"
						if strings.TrimSpace(custom[i].StorageSlug) == "" {
							custom[i].StorageSlug = "u115"
						}
						custom[i].CloudDir = normalizeCloudDir(custom[i].CloudDir)
						if strings.TrimSpace(custom[i].StrmDir) == "" {
							custom[i].StrmDir = DeriveMirrorStrmDir(cfg.StrmOutputDir, "/media", custom[i].CloudDir)
						}
						if strings.TrimSpace(custom[i].ID) == "" {
							custom[i].ID = fmt.Sprintf("custom-%d", i+1)
						}
						if strings.TrimSpace(custom[i].Name) == "" {
							custom[i].Name = custom[i].CloudDir
						}
					}
					cfg.CustomMappings = custom
				}
			}
		}
	}

	// 计算完整可达 HTTP RedirectBaseURL（优先显式 URL 模板前缀 / MP_PUBLIC_URL / PUBLIC_URL / APP_DOMAIN / 运行时兜底）
	cfg.PublicURL = LoadConfiguredPublicURL(ctx, database)
	resolved := ResolveEffectiveRedirectBaseURLWithSource(ctx, database, cfg.StrmURLTemplate, fallbackRedirectBaseURL)
	cfg.EffectiveRedirectURL = resolved.BaseURL
	cfg.EffectiveRedirectBase = resolved.BaseURL
	cfg.RedirectBaseSource = resolved.Source

	// 自动同步「目录设置 Directories」中目标存储为云盘（115 / 移动云盘）的目录规则
	dirMappings := extractCloudMappingsFromDirectories(ctx, database, cfg.StrmOutputDir)

	// 合并目录继承映射 + 用户自定义补充映射（按 StorageSlug + CloudDir 联合去重，允许多云存在同名路径）
	seenCloud := make(map[string]bool)
	effective := make([]strm.SyncMapping, 0, len(dirMappings)+len(cfg.CustomMappings))
	for _, cm := range cfg.CustomMappings {
		if cm.CloudDir == "" {
			continue
		}
		slug := NormalizeCloudStorageSlug(cm.StorageSlug)
		if slug == "" {
			slug = "u115"
		}
		cm.StorageSlug = slug
		seenCloud[slug+":"+strings.ToLower(cm.CloudDir)] = true
		effective = append(effective, cm)
	}
	for _, dm := range dirMappings {
		if dm.CloudDir == "" {
			continue
		}
		slug := NormalizeCloudStorageSlug(dm.StorageSlug)
		if slug == "" {
			slug = "u115"
		}
		dm.StorageSlug = slug
		key := slug + ":" + strings.ToLower(dm.CloudDir)
		if seenCloud[key] {
			continue
		}
		seenCloud[key] = true
		effective = append(effective, dm)
	}
	// 若目录设置和自定义均未配置任何 115 目录，提供默认 /media -> StrmOutputDir 兜底映射
	if len(effective) == 0 {
		effective = append(effective, strm.SyncMapping{
			ID:          "default-media",
			Name:        "默认 115 媒体库",
			Source:      "directory",
			StorageSlug: "u115",
			CloudDir:    "/media",
			StrmDir:     cfg.StrmOutputDir,
			Enabled:     true,
			AutoSync:    true,
		})
	}
	cfg.EffectiveMappings = effective
	cfg.EmbyServers, cfg.DefaultEmbyServer = loadStrmEmbyServers(ctx, database)
	return cfg
}

// loadStrmEmbyServers 读取 MediaServers 配置中的 Emby/Jellyfin/绿联实例（保持配置顺序），
// 并把首台启用的非 strm_only 实例作为未显式指定 emby_server 的 STRM 映射默认目标。
func loadStrmEmbyServers(ctx context.Context, database *db.DB) ([]StrmEmbyServerOption, string) {
	if database == nil {
		return nil, ""
	}
	raw, ok, err := database.GetConfig(ctx, "MediaServers")
	if err != nil || !ok || raw == nil {
		return nil, ""
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, ""
	}
	var arr []map[string]any
	if err := json.Unmarshal(b, &arr); err != nil {
		return nil, ""
	}
	out := make([]StrmEmbyServerOption, 0, len(arr))
	defaultServer := ""
	for _, m := range arr {
		if m == nil {
			continue
		}
		enabled := true
		if v, exists := m["enabled"]; exists {
			if b, ok := coerceFlexBool(v); ok {
				enabled = b
			}
		}
		if !enabled {
			continue
		}
		name := strings.TrimSpace(firstNonEmptyMapStr(m, "name"))
		tp := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(m, "type")))
		if name == "" || (tp != "emby" && tp != "jellyfin" && tp != "ugreen") {
			continue
		}
		strmOnly := false
		if v, exists := m["strm_only"]; exists {
			if b, ok := coerceFlexBool(v); ok {
				strmOnly = b
			}
		}
		if cfgMap, ok := m["config"].(map[string]any); ok {
			if v, exists := cfgMap["strm_only"]; exists {
				if b, ok := coerceFlexBool(v); ok {
					strmOnly = b
				}
			}
		}
		out = append(out, StrmEmbyServerOption{Name: name, Type: tp, Enabled: true, StrmOnly: strmOnly})
		if defaultServer == "" && !strmOnly {
			defaultServer = name
		}
	}
	if defaultServer == "" && len(out) > 0 {
		defaultServer = out[0].Name
	}
	return out, defaultServer
}

// StrmOnlyMappingRoots 返回显式归属 strm_only 媒体服务器的 STRM 映射根目录（已规范化去重）。
func StrmOnlyMappingRoots(cfg StrmRuntimeConfig) []string {
	only := make(map[string]struct{})
	for _, s := range cfg.EmbyServers {
		if s.StrmOnly && strings.TrimSpace(s.Name) != "" {
			only[strings.ToLower(strings.TrimSpace(s.Name))] = struct{}{}
		}
	}
	if len(only) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, m := range cfg.EffectiveMappings {
		if !m.Enabled {
			continue
		}
		if _, ok := only[strings.ToLower(strings.TrimSpace(m.EmbyServer))]; !ok {
			continue
		}
		dir := strings.TrimRight(strings.TrimSpace(m.StrmDir), "/")
		if dir == "" {
			continue
		}
		if _, dup := seen[dir]; dup {
			continue
		}
		seen[dir] = struct{}{}
		out = append(out, dir)
	}
	return out
}

// ValidatePublicBaseURL 校验对外访问基址 URL（仅允许合法 http:// 或 https://，拒绝控制字符、空白、userinfo 凭据与 query/fragment），返回去除尾随斜杠的规范基址。
func ValidatePublicBaseURL(raw string) (string, error) {
	if strm.HasControlChars(raw) {
		return "", fmt.Errorf("对外访问地址禁止包含换行或控制字符")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("对外访问地址不能为空")
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("对外访问地址不能包含空白字符")
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("对外访问地址 URL 格式无效")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("对外访问地址仅支持 http:// 或 https:// 协议")
	}
	if u.User != nil {
		return "", fmt.Errorf("对外访问地址禁止包含用户名或密码凭据")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("对外访问地址缺少有效的主机名或域名")
	}
	if p := u.Port(); p != "" {
		n, perr := strconv.Atoi(p)
		if perr != nil || n <= 0 || n > 65535 {
			return "", fmt.Errorf("对外访问地址端口无效")
		}
	}
	if u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(trimmed, "?#") {
		return "", fmt.Errorf("对外访问地址请填写根地址，不要包含查询参数或 # 锚点")
	}
	return strings.TrimRight(trimmed, "/"), nil
}

func appendRedirectPath(base string) string {
	clean := strings.TrimRight(strings.TrimSpace(base), "/")
	if clean == "" {
		return "http://127.0.0.1:3801/redirect"
	}
	if strings.HasSuffix(strings.ToLower(clean), "/redirect") {
		return clean
	}
	return clean + "/redirect"
}

func resolveValidConfigBaseURL(ctx context.Context, database *db.DB, keys []string, osEnvName string) (string, bool) {
	dbKeySeen := false
	if database != nil {
		for _, k := range keys {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok {
				dbKeySeen = true
				if s, isStr := raw.(string); isStr {
					if clean, verr := ValidatePublicBaseURL(s); verr == nil {
						return clean, true
					}
				}
			}
		}
	}
	if !dbKeySeen && osEnvName != "" {
		if clean, verr := ValidatePublicBaseURL(os.Getenv(osEnvName)); verr == nil {
			return clean, true
		}
	}
	return "", false
}

// LoadConfiguredPublicURL 读取当前已配置的 MP_PUBLIC_URL 原值（去尾随 /，未配置或已清空返回空串）。
func LoadConfiguredPublicURL(ctx context.Context, database *db.DB) string {
	if clean, ok := resolveValidConfigBaseURL(ctx, database, []string{"Env:MP_PUBLIC_URL", MPPublicURLConfigKey}, MPPublicURLConfigKey); ok {
		return clean
	}
	return ""
}

// ValidateOptionalPublicBaseURL 校验可选对外访问基址（允许空串清空回退，但严禁包含任何控制字符）。
func ValidateOptionalPublicBaseURL(raw string) (string, error) {
	if strm.HasControlChars(raw) {
		return "", fmt.Errorf("对外访问地址禁止包含换行或控制字符")
	}
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return ValidatePublicBaseURL(raw)
}

// SaveConfiguredPublicURL 校验并持久化 MP_PUBLIC_URL（空串表示清空回退），同步更新 Env:MP_PUBLIC_URL 消除双键阴影。
func SaveConfiguredPublicURL(ctx context.Context, database *db.DB, raw string) (string, error) {
	if database == nil {
		return "", fmt.Errorf("数据库未初始化")
	}
	clean, err := ValidateOptionalPublicBaseURL(raw)
	if err != nil {
		return "", err
	}
	if err := database.SetConfig(ctx, MPPublicURLConfigKey, clean); err != nil {
		return "", err
	}
	if err := database.SetConfig(ctx, "Env:"+MPPublicURLConfigKey, clean); err != nil {
		return "", err
	}
	return clean, nil
}

// ResolveEffectiveRedirectBaseURLWithSource 推导完整可达 HTTP 重定向基址及生效来源：
// 1. 显式 strm_url_template 为纯 http(s)://... 前缀（source="template"）；
// 2. MP_PUBLIC_URL（含 Env:MP_PUBLIC_URL 与进程环境变量兜底，source="mp_public_url"）；
// 3. PUBLIC_URL（含 Env:PUBLIC_URL 与进程环境变量兜底，source="public_url"）；
// 4. APP_DOMAIN（含 Env:APP_DOMAIN 与进程环境变量兜底，source="app_domain"）；
// 5. 运行时兜底 fallbackBase（source="fallback"）。
func ResolveEffectiveRedirectBaseURLWithSource(ctx context.Context, database *db.DB, urlTemplate, fallbackBase string) RedirectBaseResolution {
	return ResolveEffectiveRedirectBaseURLWithOverride(ctx, database, urlTemplate, nil, fallbackBase)
}

// ResolveEffectiveRedirectBaseURLWithOverride 支持按请求临时覆写 public_url 草稿（用于实时预览，不写库）。
func ResolveEffectiveRedirectBaseURLWithOverride(ctx context.Context, database *db.DB, urlTemplate string, publicURLOverride *string, fallbackBase string) RedirectBaseResolution {
	if !strm.HasControlChars(urlTemplate) {
		tpl := strings.TrimSpace(urlTemplate)
		if tpl != "" && !strings.Contains(tpl, "{{") {
			if cleanTpl, err := ValidatePublicBaseURL(urlTemplate); err == nil {
				return RedirectBaseResolution{
					BaseURL:    cleanTpl,
					Source:     RedirectBaseSourceTemplate,
					IsFallback: false,
				}
			}
		}
	}
	if publicURLOverride != nil {
		if clean, err := ValidatePublicBaseURL(*publicURLOverride); err == nil {
			return RedirectBaseResolution{
				BaseURL:    appendRedirectPath(clean),
				Source:     RedirectBaseSourceMPPublicURL,
				IsFallback: false,
			}
		}
	} else if clean, ok := resolveValidConfigBaseURL(ctx, database, []string{"Env:MP_PUBLIC_URL", MPPublicURLConfigKey}, MPPublicURLConfigKey); ok {
		return RedirectBaseResolution{
			BaseURL:    appendRedirectPath(clean),
			Source:     RedirectBaseSourceMPPublicURL,
			IsFallback: false,
		}
	}
	if clean, ok := resolveValidConfigBaseURL(ctx, database, []string{"Env:PUBLIC_URL", "PUBLIC_URL"}, "PUBLIC_URL"); ok {
		return RedirectBaseResolution{
			BaseURL:    appendRedirectPath(clean),
			Source:     RedirectBaseSourcePublicURL,
			IsFallback: false,
		}
	}
	if clean, ok := resolveValidConfigBaseURL(ctx, database, []string{"Env:APP_DOMAIN", "APP_DOMAIN"}, "APP_DOMAIN"); ok {
		return RedirectBaseResolution{
			BaseURL:    appendRedirectPath(clean),
			Source:     RedirectBaseSourceAppDomain,
			IsFallback: false,
		}
	}
	fb := strings.TrimRight(strings.TrimSpace(fallbackBase), "/")
	if fb != "" {
		return RedirectBaseResolution{
			BaseURL:    appendRedirectPath(fb),
			Source:     RedirectBaseSourceFallback,
			IsFallback: true,
		}
	}
	return RedirectBaseResolution{
		BaseURL:    "http://127.0.0.1:3801/redirect",
		Source:     RedirectBaseSourceFallback,
		IsFallback: true,
	}
}

// ResolveEffectiveRedirectBaseURL 推导完整可达 HTTP 重定向基址，确保写入 .strm 的地址可被 Emby/Infuse/Kodi 直接播放。
func ResolveEffectiveRedirectBaseURL(ctx context.Context, database *db.DB, urlTemplate, fallbackBase string) string {
	return ResolveEffectiveRedirectBaseURLWithSource(ctx, database, urlTemplate, fallbackBase).BaseURL
}

// DeriveMirrorStrmDir 根据全局 STRM 根目录和云盘目录自动推导镜像本地 STRM 目录。
func DeriveMirrorStrmDir(globalStrmRoot, baseCloudRoot, cloudDir string) string {
	strmRoot := strings.TrimSpace(globalStrmRoot)
	if strmRoot == "" {
		strmRoot = "/media/strm"
	}
	normCloud := normalizeCloudDir(cloudDir)
	normBase := normalizeCloudDir(baseCloudRoot)
	if normCloud == "/" || normCloud == normBase {
		return filepath.Clean(strmRoot)
	}
	sub := strings.TrimLeft(normCloud, "/")
	if normBase != "/" && strings.HasPrefix(normCloud, normBase+"/") {
		sub = strings.TrimLeft(strings.TrimPrefix(normCloud, normBase), "/")
	}
	if sub == "" {
		return filepath.Clean(strmRoot)
	}
	return filepath.Join(filepath.Clean(strmRoot), filepath.FromSlash(sub))
}

func extractCloudMappingsFromDirectories(ctx context.Context, database *db.DB, globalStrmRoot string) []strm.SyncMapping {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]strm.SyncMapping, 0, len(arr))
	for idx, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		libStorage := NormalizeCloudStorageSlug(firstNonEmptyMapStr(m, "library_storage", "dir_dest_storage"))
		if !IsSupportedCloudStorage(libStorage) {
			continue
		}
		cloudDir := normalizeCloudDir(firstNonEmptyMapStr(m, "library_path", "dir_dest_path"))
		if cloudDir == "" {
			continue
		}
		dirName := firstNonEmptyMapStr(m, "name", "media_category", "media_type")
		if dirName == "" {
			dirName = cloudDir
		}
		explicitStrmDir := firstNonEmptyMapStr(m, "strm_output_dir", "strm_dir", "strm_path")
		if explicitStrmDir == "" {
			explicitStrmDir = DeriveMirrorStrmDir(globalStrmRoot, "/media", cloudDir)
		}
		enabled := true
		if v, exists := m["enabled"]; exists {
			if b, ok := coerceFlexBool(v); ok {
				enabled = b
			}
		}
		out = append(out, strm.SyncMapping{
			ID:            fmt.Sprintf("dir-%d", idx+1),
			Name:          dirName,
			Source:        "directory",
			StorageSlug:   libStorage,
			CloudDir:      cloudDir,
			StrmDir:       explicitStrmDir,
			Enabled:       enabled,
			AutoSync:      true,
			DirectoryName: dirName,
			EmbyServer:    strings.TrimSpace(firstNonEmptyMapStr(m, "emby_server", "strm_emby_server")),
		})
	}
	return out
}

// ResolveStrmPathForCloud 根据统一映射表推导云盘文件路径对应的本地 .strm 物理路径，无命中时回退至默认 PathProjector。
func ResolveStrmPathForCloud(cloudPath string, rel domain.MediaRelPath, cfg StrmRuntimeConfig, fallbackProj domain.PathProjector) string {
	return ResolveStrmPathForCloudForStorage("", cloudPath, rel, cfg, fallbackProj)
}

// ResolveStrmPathForCloudForStorage 按 storageSlug 隔离过滤统一映射表后推导云盘文件对应的本地 .strm 物理路径，
// 杜绝多云（如 u115 与 u139）配置相同 cloud_dir 时跨盘串写本地 STRM 目录；storageSlug 为空时退化为全局匹配。
func ResolveStrmPathForCloudForStorage(storageSlug, cloudPath string, rel domain.MediaRelPath, cfg StrmRuntimeConfig, fallbackProj domain.PathProjector) string {
	if p, _, _, ok := strm.MatchMappingForCloudPathForStorage(storageSlug, cloudPath, cfg.EffectiveMappings, fallbackProj); ok && p != "" {
		return p
	}
	return fallbackProj.StrmPath(rel)
}

func normalizeCloudDir(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if s == "" {
		return ""
	}
	return path.Clean("/" + strings.TrimLeft(s, "/"))
}

func firstNonEmptyMapStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, exists := m[k]; exists && v != nil {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func toIntAnyLocal(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return 0
}

func parseStringSliceAny(v any) []string {
	switch x := v.(type) {
	case []string:
		out := make([]string, 0, len(x))
		for _, s := range x {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(x))
		for _, it := range x {
			if s, ok := it.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		out := make([]string, 0)
		for _, part := range strings.Split(x, ",") {
			if t := strings.TrimSpace(part); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}
