package domain

import (
	"strconv"
	"strings"
)

// NormalizeMonitorType 规范化目录规则的 monitor_type 字段。
func NormalizeMonitorType(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsDirectoryRuleEnabledForTransfer 判断目录规则是否允许参与整理目标策略解析（最长 download_path 前缀与媒体类型路由）。
// 除显式禁用/关闭值（disabled / off / none）外，""（旧配置兼容）、downloader、monitor、all、manual 均应参与目标目录匹配，避免串库落入默认库。
func IsDirectoryRuleEnabledForTransfer(monitorType string) bool {
	switch NormalizeMonitorType(monitorType) {
	case "disabled", "off", "none":
		return false
	default:
		return true
	}
}

// IsDownloaderMonitorType 判断目录规则是否允许作为下载器自动监控 / 订阅自动下载回填目标目录。
// 排除 manual（仅手动整理）及禁用/关闭状态（disabled / off / none）。
func IsDownloaderMonitorType(monitorType string) bool {
	switch NormalizeMonitorType(monitorType) {
	case "manual", "disabled", "off", "none":
		return false
	default:
		return true
	}
}

// IsDirectoryMonitorScanEnabled 判断目录规则是否启用了「目录监控」定时轮询扫描。
// 仅 monitor 与 all 启用；downloader、manual、""（不整理）、disabled、off、none 均不扫描。
func IsDirectoryMonitorScanEnabled(monitorType string) bool {
	switch NormalizeMonitorType(monitorType) {
	case "monitor", "all":
		return true
	default:
		return false
	}
}

// IsDirectoryMonitorType 是 IsDirectoryMonitorScanEnabled 的语义别名，判断目录是否属于目录监控模式。
func IsDirectoryMonitorType(monitorType string) bool {
	return IsDirectoryMonitorScanEnabled(monitorType)
}

// IsManualMonitorType 判断目录规则是否显式配置为仅手动整理（manual）。
// 禁用/关闭状态（disabled / off / none）均返回 false。
func IsManualMonitorType(monitorType string) bool {
	return NormalizeMonitorType(monitorType) == "manual"
}

// AppendDownloadSubdirs 按 download_type_folder / download_category_folder 开关向 downloadPath 追加安全子目录。
// 规则：
//   - 两个开关均为 false 或无可追加合法目录段时，原样返回去首尾空白后的 downloadPath（零破坏性）；
//   - 媒体类型段仅接受归一化后的白名单类型（电影 / 电视剧），非法或未知类型不追加；
//   - 二级分类段复用 ValidateCategoryPath 严格校验（兼容 Issue #270 合法多级分类，拒绝 ..、.、反斜杠、前导/尾随斜杠、空段、控制字符、盘符及非法字符）；
//   - 若二级分类首段已与媒体类型同名，或 downloadPath 末尾已包含待追加前缀段，自动去重避免重复子目录；
//   - 兼顾 POSIX (/) 与 Windows (\) 路径分隔符，并保证最终路径严格落在 downloadPath 之下。
func AppendDownloadSubdirs(downloadPath string, mediaType MediaType, mediaCategory string, useTypeFolder, useCategoryFolder bool) string {
	base := strings.TrimSpace(downloadPath)
	if base == "" || (!useTypeFolder && !useCategoryFolder) {
		return base
	}

	var typeSeg string
	if useTypeFolder {
		switch NormalizeMediaType(string(mediaType)) {
		case MediaTypeMovie:
			typeSeg = string(MediaTypeMovie)
		case MediaTypeTV:
			typeSeg = string(MediaTypeTV)
		}
	}

	var catSegs []string
	if useCategoryFolder && strings.TrimSpace(mediaCategory) != "" {
		if _, segs, err := ValidateCategoryPath(mediaCategory); err == nil && len(segs) > 0 {
			catSegs = segs
		}
	}

	appendSegs := make([]string, 0, 1+len(catSegs))
	if typeSeg != "" {
		appendSegs = append(appendSegs, typeSeg)
	}
	for i, seg := range catSegs {
		// 兼容嵌套分类以媒体类型开头（如 电影/华语电影），与 download_type_folder 同开时不重复叠加类型层
		if i == 0 && typeSeg != "" && strings.EqualFold(seg, typeSeg) {
			continue
		}
		if !isSafeSingleDownloadPathSegment(seg) {
			return base
		}
		appendSegs = append(appendSegs, seg)
	}
	if len(appendSegs) == 0 {
		return base
	}

	// 检测 base 末尾与 appendSegs 前缀的最长重叠段，避免 download_path 末尾已含对应子目录时重复拼接
	baseSegs := splitDownloadPathSegments(base)
	overlap := longestSuffixPrefixOverlap(baseSegs, appendSegs)
	remaining := appendSegs[overlap:]
	if len(remaining) == 0 {
		return base
	}

	return joinDownloadPathSegments(base, remaining)
}

func isSafeSingleDownloadPathSegment(seg string) bool {
	if seg == "" || seg != strings.TrimSpace(seg) {
		return false
	}
	if seg == "." || seg == ".." || strings.Trim(seg, ".") == "" {
		return false
	}
	for _, r := range seg {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return !strings.ContainsAny(seg, `/\:*?"<>|`)
}

func splitDownloadPathSegments(p string) []string {
	norm := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	raw := strings.Split(norm, "/")
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" {
			continue
		}
		// 跳过 Windows 盘符段（如 "C:"）
		if len(out) == 0 && len(seg) == 2 && seg[1] == ':' {
			continue
		}
		out = append(out, seg)
	}
	return out
}

func longestSuffixPrefixOverlap(baseSegs, appendSegs []string) int {
	maxK := len(baseSegs)
	if len(appendSegs) < maxK {
		maxK = len(appendSegs)
	}
	for k := maxK; k >= 1; k-- {
		match := true
		for i := 0; i < k; i++ {
			if !strings.EqualFold(baseSegs[len(baseSegs)-k+i], appendSegs[i]) {
				match = false
				break
			}
		}
		if match {
			return k
		}
	}
	return 0
}

func isWindowsBackslashStylePath(p string) bool {
	return strings.Contains(p, "\\") && !strings.Contains(p, "/")
}

func joinDownloadPathSegments(base string, segs []string) string {
	if len(segs) == 0 {
		return base
	}
	if isWindowsBackslashStylePath(base) {
		trimmed := base
		// 保留盘符根（如 D:\）或 UNC 根前缀，移除其余尾随反斜杠
		for len(trimmed) > 1 && strings.HasSuffix(trimmed, "\\") {
			if len(trimmed) == 3 && trimmed[1] == ':' {
				break
			}
			if trimmed == `\\` {
				break
			}
			trimmed = strings.TrimSuffix(trimmed, "\\")
		}
		joined := strings.Join(segs, "\\")
		if strings.HasSuffix(trimmed, "\\") {
			return trimmed + joined
		}
		return trimmed + "\\" + joined
	}

	trimmed := base
	for len(trimmed) > 1 && strings.HasSuffix(trimmed, "/") {
		trimmed = strings.TrimSuffix(trimmed, "/")
	}
	joined := strings.Join(segs, "/")
	if trimmed == "/" {
		return "/" + joined
	}
	return trimmed + "/" + joined
}

// MatchDirectoryRuleMedia 判断单条 Directories 规则与媒体类型、二级分类的匹配结果。
// 返回值供下载侧与整理侧共用：
//   - ok: 规则与显式传入的媒体类型/二级分类不存在冲突；
//   - spec: 精准命中特异度分值（媒体类型 +2，二级分类 +4）；
//   - unmatched: 规则限定了条件但入参为空的未满足项数（用于在同 spec 下惩罚限定规则，使通配规则优先，避免空分类媒体被排在前面的限定规则截胡）。
func MatchDirectoryRuleMedia(rule map[string]any, mediaType MediaType, mediaCategory string) (ok bool, spec int, unmatched int) {
	mt := strings.TrimSpace(string(mediaType))
	if mt == string(MediaTypeUnknown) {
		mt = ""
	}
	mc := strings.TrimSpace(mediaCategory)
	return directoryRuleMatchesMediaTypeAndCategory(rule, mt, mc)
}

// IsBetterDirectoryRuleCandidate 判断新候选规则在 (spec 降序, unmatched 升序, priority 升序) 上是否严格优于当前最优候选。
func IsBetterDirectoryRuleCandidate(hasCurrent bool, spec, unmatched, prio, bestSpec, bestUnmatched, bestPrio int) bool {
	if !hasCurrent {
		return true
	}
	if spec != bestSpec {
		return spec > bestSpec
	}
	if unmatched != bestUnmatched {
		return unmatched < bestUnmatched
	}
	return prio < bestPrio
}

// ResolveDownloadDirFromRules 按媒体类型与二级分类从 Directories 配置项中匹配最优下载规则，
// 并按命中规则的 download_type_folder / download_category_folder 开关（默认均为 false）追加安全子目录。
// 当 mediaType 为空或未知（MediaTypeUnknown）时，仅匹配未声明 media_type 的通用规则，
// 避免按 priority 跨类型误选带有 media_type 限制的目录；无匹配通用规则时返回空字符串。
func ResolveDownloadDirFromRules(rules []any, mediaType MediaType, mediaCategory string) string {
	if len(rules) == 0 {
		return ""
	}
	mt := strings.TrimSpace(string(mediaType))
	if mt == string(MediaTypeUnknown) || strings.EqualFold(mt, "unknown") {
		mt = ""
	}
	mc := strings.TrimSpace(mediaCategory)

	var (
		bestEntry     map[string]any
		bestPath      string
		bestSpec      = -1
		bestUnmatched = 0
		bestPrio      = 0
	)
	for _, item := range rules {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		if !IsDownloaderMonitorType(directoryRuleMapString(m, "monitor_type")) {
			continue
		}
		dlPath := directoryRuleMapString(m, "download_path", "dir_src_path")
		if dlPath == "" {
			continue
		}
		// 未知媒体类型时不得按 priority 跨类型匹配限定了 media_type 的规则，仅允许匹配通用规则
		if mt == "" && directoryRuleMapString(m, "media_type") != "" {
			continue
		}
		mediaOK, spec, unmatched := MatchDirectoryRuleMedia(m, MediaType(mt), mc)
		if !mediaOK {
			continue
		}
		prio := directoryRulePriority(m["priority"])
		if IsBetterDirectoryRuleCandidate(bestEntry != nil, spec, unmatched, prio, bestSpec, bestUnmatched, bestPrio) {
			bestEntry = m
			bestPath = dlPath
			bestSpec = spec
			bestUnmatched = unmatched
			bestPrio = prio
		}
	}
	if bestEntry == nil || bestPath == "" {
		return ""
	}
	useType := directoryRuleBoolDefaultFalse(bestEntry, "download_type_folder")
	useCat := directoryRuleBoolDefaultFalse(bestEntry, "download_category_folder")
	return AppendDownloadSubdirs(bestPath, MediaType(mt), mc, useType, useCat)
}

func directoryRuleMatchesMediaTypeAndCategory(m map[string]any, mt, mc string) (ok bool, spec int, unmatched int) {
	ruleType := directoryRuleMapString(m, "media_type")
	ruleCat := directoryRuleMapString(m, "media_category")
	if ruleType != "" {
		if mt != "" {
			normRule := NormalizeMediaType(ruleType)
			normMT := NormalizeMediaType(mt)
			var matched bool
			if normRule != MediaTypeUnknown && normMT != MediaTypeUnknown {
				matched = normRule == normMT
			} else {
				matched = strings.EqualFold(ruleType, mt)
			}
			if !matched {
				return false, 0, 0
			}
			spec += 2
		} else {
			unmatched++
		}
	}
	if ruleCat != "" {
		if mc != "" {
			if !strings.EqualFold(ruleCat, mc) {
				return false, 0, 0
			}
			spec += 4
		} else {
			unmatched++
		}
	}
	return true, spec, unmatched
}

func directoryRuleMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, okStr := v.(string); okStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func directoryRulePriority(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func directoryRuleBoolDefaultFalse(m map[string]any, key string) bool {
	v, exists := m[key]
	if !exists || v == nil {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}
