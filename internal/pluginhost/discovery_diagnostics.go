package pluginhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// 插件发现阶段诊断分类码（脱敏、通用，不绑定任何第三方生态品牌名）。
const (
	DiagnosticCodeIncompatibleManifest = "incompatible_manifest"
	DiagnosticCodeMissingManifest      = "missing_manifest"
	DiagnosticCodeInvalidManifest      = "invalid_manifest"
	DiagnosticCodeManifestUnsafePath   = "unsafe_manifest_path"
	DiagnosticCodeNamespaceConflict    = "namespace_conflict"

	expectedNeoGoManifestContract = "manifest.yaml (Neo-Go Plugin API v1 binary manifest)"

	// 探测未知清单文件时的严格字节上限，防止恶意大文件触发 OOM。
	maxDiscoveryProbeFileBytes int64 = 64 << 10  // 64 KiB（manifest.json 等不兼容清单探测）
	maxPluginManifestYAMLBytes int64 = 256 << 10 // 256 KiB（manifest.yaml 合法清单读取上限）
	maxDiagnosticReasonBytes         = 512
)

// DiscoveryDiagnostic 描述单次插件发现过程中被拒绝或跳过的插件目录诊断信息。
// 所有字段仅保留插件目录名与通用原因，严禁暴露宿主机绝对路径或敏感凭据。
type DiscoveryDiagnostic struct {
	Directory  string   `json:"directory"`
	Code       string   `json:"code"`
	Expected   string   `json:"expected"`
	Detected   []string `json:"detected,omitempty"`
	Reason     string   `json:"reason"`
	Suggestion string   `json:"suggestion,omitempty"`
	DetectedAt string   `json:"detected_at,omitempty"`
}

// ListDiscoveryDiagnostics 返回最近一次 Discover 收集到的异常/不兼容插件目录诊断快照（按目录名稳定排序的深拷贝）。
func (m *Manager) ListDiscoveryDiagnostics() []DiscoveryDiagnostic {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	src := m.discoveryDiagnostics
	if len(src) == 0 {
		m.mu.RUnlock()
		return nil
	}
	out := make([]DiscoveryDiagnostic, len(src))
	for i, item := range src {
		cp := item
		if len(item.Detected) > 0 {
			cp.Detected = append([]string(nil), item.Detected...)
		}
		out[i] = cp
	}
	m.mu.RUnlock()
	return out
}

func (m *Manager) setDiscoveryDiagnostics(diags []DiscoveryDiagnostic) {
	if len(diags) > 1 {
		sort.Slice(diags, func(i, j int) bool {
			if diags[i].Directory != diags[j].Directory {
				return diags[i].Directory < diags[j].Directory
			}
			return diags[i].Code < diags[j].Code
		})
	}
	m.mu.Lock()
	if len(diags) == 0 {
		m.discoveryDiagnostics = nil
	} else {
		cp := make([]DiscoveryDiagnostic, len(diags))
		for i, item := range diags {
			c := item
			if len(item.Detected) > 0 {
				c.Detected = append([]string(nil), item.Detected...)
			}
			cp[i] = c
		}
		m.discoveryDiagnostics = cp
	}
	m.mu.Unlock()
}

func (m *Manager) logDiscoveryDiagnostic(diag DiscoveryDiagnostic) {
	fields := map[string]any{
		"dir":      diag.Directory,
		"code":     diag.Code,
		"expected": diag.Expected,
	}
	if len(diag.Detected) > 0 {
		fields["detected"] = append([]string(nil), diag.Detected...)
	}
	m.logHost("WARN", "plugin", diag.Reason, fields)
}

// isIgnoredHostPluginSubdir 过滤宿主自用保留目录与常见非插件元目录，防止误报。
func isIgnoredHostPluginSubdir(entryName, entryPath, runDir, pidDir string) bool {
	if strings.HasPrefix(entryName, ".") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(entryName)) {
	case "plugin_data", "plugin_tmp", "plugin_backups", "__pycache__":
		return true
	}
	cleanEntry := filepath.Clean(entryPath)
	if runDir != "" && cleanEntry == filepath.Clean(runDir) {
		return true
	}
	if pidDir != "" && cleanEntry == filepath.Clean(pidDir) {
		return true
	}
	return false
}

// isStrictSubpath 判断 target 是否严格位于 root 子树下（不含等于 root 本身，且不含 .. 逃逸）。
func isStrictSubpath(target, root string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(root) == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	if cleanTarget == cleanRoot {
		return false
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "" || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveRealDirPath(p string) string {
	if realPath, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(realPath)
	}
	if absPath, err := filepath.Abs(p); err == nil {
		return filepath.Clean(absPath)
	}
	return filepath.Clean(p)
}

type probeFileStatus int

const (
	probeFileNotFound probeFileStatus = iota
	probeFileOK
	probeFileTruncated
	probeFileUnsafeSymlink
	probeFileNotRegular
	probeFileReadError
)

// safeReadFileWithinDir 在确认目标文件不通过符号链接逃逸出 dirReal 的前提下，按 maxBytes 限流读取普通文件内容。
func safeReadFileWithinDir(dirReal, dirPath, fileName string, maxBytes int64) ([]byte, probeFileStatus) {
	candidate := filepath.Join(dirPath, fileName)
	linfo, lerr := os.Lstat(candidate)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, probeFileNotFound
		}
		return nil, probeFileReadError
	}

	// 符号链接必须先解析并验证不逃逸插件目录，拒绝外部 symlink 泄露宿主机文件。
	realTarget, evalErr := filepath.EvalSymlinks(candidate)
	if evalErr != nil || !isStrictSubpath(realTarget, dirReal) {
		return nil, probeFileUnsafeSymlink
	}

	// 在 os.Open 之前先校验普通文件类型，避免 FIFO/设备/目录导致阻塞或异常读取。
	if linfo.Mode()&os.ModeSymlink == 0 {
		if !linfo.Mode().IsRegular() {
			return nil, probeFileNotRegular
		}
	} else {
		tinfo, terr := os.Stat(realTarget)
		if terr != nil {
			return nil, probeFileReadError
		}
		if !tinfo.Mode().IsRegular() {
			return nil, probeFileNotRegular
		}
	}

	f, err := os.Open(realTarget)
	if err != nil {
		return nil, probeFileReadError
	}
	defer f.Close()

	st, serr := f.Stat()
	if serr != nil {
		return nil, probeFileReadError
	}
	if !st.Mode().IsRegular() {
		return nil, probeFileNotRegular
	}

	data, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if rerr != nil {
		return nil, probeFileReadError
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], probeFileTruncated
	}
	return data, probeFileOK
}

var (
	validSimpleVersionRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,16}$`)
	pythonModuleEntryRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*:[A-Za-z_][A-Za-z0-9_]*$`)
	diagnosticHostPathUnix  = regexp.MustCompile(`/(?:Users|home|var|tmp|private|etc|opt|srv|mnt|root|proc|sys|Volumes)/[^\s"'()\[\],;:]+`)
	diagnosticHostPathWin   = regexp.MustCompile(`[A-Za-z]:\\[^\s"'()\[\],;:]+`)
	nonBinaryRuntimeMarkers = map[string]struct{}{
		"python": {}, "python3": {}, "py": {},
		"node": {}, "nodejs": {}, "javascript": {}, "js": {}, "typescript": {}, "ts": {},
		"wasm": {}, "shell": {}, "bash": {}, "sh": {}, "script": {},
		"ruby": {}, "php": {}, "java": {}, "dotnet": {}, "lua": {},
	}
)

func sanitizeDiagnosticText(raw string, sensitivePaths ...string) string {
	out := SanitizeLogText(strings.TrimSpace(raw))
	for _, p := range sensitivePaths {
		clean := strings.TrimSpace(p)
		if clean == "" {
			continue
		}
		out = strings.ReplaceAll(out, clean, "<plugin_dir>")
		if cleaned := filepath.Clean(clean); cleaned != clean {
			out = strings.ReplaceAll(out, cleaned, "<plugin_dir>")
		}
	}
	out = diagnosticHostPathUnix.ReplaceAllString(out, "<host_path>")
	out = diagnosticHostPathWin.ReplaceAllString(out, "<host_path>")
	if len(out) > maxDiagnosticReasonBytes {
		out = out[:maxDiagnosticReasonBytes] + "..."
	}
	return out
}

// extractIncompatibleManifestSignals 从解析后的通用对象映射中提取非 Neo-Go 特征（纯通用字段，无第三方品牌硬编码）。
func extractIncompatibleManifestSignals(obj map[string]any) []string {
	if len(obj) == 0 {
		return nil
	}
	var signals []string
	seen := make(map[string]struct{}, 6)
	add := func(sig string) {
		if sig == "" {
			return
		}
		if _, ok := seen[sig]; ok {
			return
		}
		seen[sig] = struct{}{}
		signals = append(signals, sig)
	}

	// 1. api_version / apiVersion
	for _, key := range []string{"api_version", "apiVersion"} {
		if val, ok := obj[key]; ok && val != nil {
			if ver := formatSimpleAPIVersion(val); ver != "" && ver != strconv.Itoa(pluginsdk.CurrentAPIVersion) {
				add("api_version=" + ver)
			}
			break
		}
	}

	// 2. runtime / language
	detectedPythonRuntime := false
	for _, key := range []string{"runtime", "language"} {
		if s, ok := obj[key].(string); ok {
			rt := strings.ToLower(strings.TrimSpace(s))
			if rt == "" || rt == pluginsdk.RuntimeBinary {
				continue
			}
			if _, known := nonBinaryRuntimeMarkers[rt]; known {
				add("runtime=" + rt)
				if rt == "python" || rt == "python3" || rt == "py" {
					detectedPythonRuntime = true
				}
			}
			break
		}
	}

	// 3. entrypoint / entry_point / main
	for _, key := range []string{"entrypoint", "entry_point", "main"} {
		if s, ok := obj[key].(string); ok {
			ep := strings.TrimSpace(s)
			if ep == "" {
				continue
			}
			lower := strings.ToLower(ep)
			switch {
			case detectedPythonRuntime ||
				strings.HasSuffix(lower, ".py") ||
				strings.Contains(lower, ".py:") ||
				strings.Contains(lower, "python") ||
				pythonModuleEntryRe.MatchString(ep):
				add("python_entrypoint")
			case strings.HasSuffix(lower, ".js") ||
				strings.HasSuffix(lower, ".mjs") ||
				strings.HasSuffix(lower, ".cjs") ||
				strings.HasSuffix(lower, ".ts") ||
				strings.HasSuffix(lower, ".sh"):
				add("script_entrypoint")
			default:
				add("entrypoint")
			}
			break
		}
	}

	// 4. frontend_module / frontend / ui_module
	for _, key := range []string{"frontend_module", "ui_module", "frontend"} {
		if val, ok := obj[key]; ok && isNonEmptyManifestValue(val) {
			add("frontend_module")
			break
		}
	}

	return signals
}

func formatSimpleAPIVersion(v any) string {
	switch x := v.(type) {
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		s := strconv.FormatFloat(x, 'f', -1, 64)
		if validSimpleVersionRe.MatchString(s) {
			return s
		}
	case string:
		s := strings.TrimSpace(x)
		if validSimpleVersionRe.MatchString(s) {
			return s
		}
	}
	return ""
}

func isNonEmptyManifestValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return strings.TrimSpace(x) != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

// diagnoseMissingManifestYAML 对缺失 manifest.yaml 的插件目录执行只读安全探测，区分不兼容 manifest.json 与缺失清单目录。
func diagnoseMissingManifestYAML(dirName, dirReal, dirPath string, now string) DiscoveryDiagnostic {
	jsonBytes, status := safeReadFileWithinDir(dirReal, dirPath, "manifest.json", maxDiscoveryProbeFileBytes)
	switch status {
	case probeFileUnsafeSymlink:
		return DiscoveryDiagnostic{
			Directory:  dirName,
			Code:       DiagnosticCodeManifestUnsafePath,
			Expected:   expectedNeoGoManifestContract,
			Detected:   []string{"manifest.json", "symlink_outside_plugin_dir"},
			Reason:     "检测到指向插件目录之外的 manifest.json 符号链接，已出于安全原因拒绝读取与加载",
			Suggestion: "请移除该目录或不安全的符号链接，并安装符合 Neo-Go Plugin API v1 的 manifest.yaml 二进制插件。",
			DetectedAt: now,
		}
	case probeFileTruncated:
		return DiscoveryDiagnostic{
			Directory:  dirName,
			Code:       DiagnosticCodeIncompatibleManifest,
			Expected:   expectedNeoGoManifestContract,
			Detected:   []string{"manifest.json", "manifest.json_oversized"},
			Reason:     "检测到超过 64 KiB 大小上限的 manifest.json，已出于安全原因停止解析并拒绝加载；Neo-Go 仅支持 Plugin API v1 的 manifest.yaml 二进制插件",
			Suggestion: "请移除不兼容插件目录，或安装提供标准 manifest.yaml（api_version: 1, runtime: binary）的 Neo-Go 插件。",
			DetectedAt: now,
		}
	case probeFileOK:
		detected := []string{"manifest.json"}
		var obj map[string]any
		var extra []string
		if err := json.Unmarshal(jsonBytes, &obj); err == nil && len(obj) > 0 {
			extra = extractIncompatibleManifestSignals(obj)
			detected = append(detected, extra...)
		}
		reason := "检测到不兼容的插件清单 manifest.json；Neo-Go 仅支持 Plugin API v1 的 manifest.yaml 二进制插件，已拒绝加载"
		if len(extra) > 0 {
			reason = fmt.Sprintf("检测到不兼容的插件清单 manifest.json（特征：%s）；Neo-Go 仅支持 Plugin API v1 的 manifest.yaml 二进制插件，已拒绝加载", strings.Join(extra, ", "))
		}
		return DiscoveryDiagnostic{
			Directory:  dirName,
			Code:       DiagnosticCodeIncompatibleManifest,
			Expected:   expectedNeoGoManifestContract,
			Detected:   detected,
			Reason:     reason,
			Suggestion: "请移除不兼容插件目录，或安装提供标准 manifest.yaml（api_version: 1, runtime: binary）的 Neo-Go 插件。",
			DetectedAt: now,
		}
	case probeFileNotRegular, probeFileReadError:
		return DiscoveryDiagnostic{
			Directory:  dirName,
			Code:       DiagnosticCodeIncompatibleManifest,
			Expected:   expectedNeoGoManifestContract,
			Detected:   []string{"manifest.json"},
			Reason:     "检测到不可读取或非普通文件的 manifest.json，且缺少 manifest.yaml；Neo-Go 仅支持 Plugin API v1 的 manifest.yaml 二进制插件，已拒绝加载",
			Suggestion: "请移除不兼容插件目录，或安装提供标准 manifest.yaml（api_version: 1, runtime: binary）的 Neo-Go 插件。",
			DetectedAt: now,
		}
	}

	// 缺少 manifest.yaml 且无 manifest.json：标记为缺失清单的畸形/空目录。
	return DiscoveryDiagnostic{
		Directory:  dirName,
		Code:       DiagnosticCodeMissingManifest,
		Expected:   expectedNeoGoManifestContract,
		Detected:   []string{"missing_manifest_yaml"},
		Reason:     "插件目录缺少 manifest.yaml，无法按 Neo-Go Plugin API v1 二进制插件契约加载，已跳过",
		Suggestion: "请确认该目录是否为合法的 Neo-Go 插件（根目录需包含 manifest.yaml），或将其移出 plugins 目录。",
		DetectedAt: now,
	}
}

// diagnoseInvalidManifestYAML 为解析或校验失败的 manifest.yaml 生成脱敏诊断条目（同时提取常见不兼容字段特征）。
func diagnoseInvalidManifestYAML(dirName string, raw []byte, parseErr error, now string, sensitivePaths ...string) DiscoveryDiagnostic {
	detected := []string{"manifest.yaml"}
	if len(raw) > 0 {
		var obj map[string]any
		if err := yaml.Unmarshal(raw, &obj); err == nil && len(obj) > 0 {
			detected = append(detected, extractIncompatibleManifestSignals(obj)...)
		}
	}
	cleanErr := sanitizeDiagnosticText(parseErr.Error(), sensitivePaths...)
	return DiscoveryDiagnostic{
		Directory:  dirName,
		Code:       DiagnosticCodeInvalidManifest,
		Expected:   expectedNeoGoManifestContract,
		Detected:   detected,
		Reason:     fmt.Sprintf("manifest.yaml 解析或校验失败：%s", cleanErr),
		Suggestion: "请修正 manifest.yaml 以符合 Neo-Go Plugin API v1（api_version: 1, runtime: binary）契约，或移除不兼容插件目录。",
		DetectedAt: now,
	}
}

func currentDiagnosticTimestamp() string {
	return time.Now().UTC().Format(time.RFC3339)
}
