package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// MaxStorageMoveItems 限制单次 /host/v1/storage/move 请求的最大条目数。
	MaxStorageMoveItems = 500
	// storageMoveTempPrefix 标识宿主跨盘复制时在目标父目录内创建的受控隐藏临时产物前缀。
	storageMoveTempPrefix = ".neo-move-tmp-"
	// storageMoveCopyBufSize 跨盘流式复制缓冲区大小（1 MiB）。
	storageMoveCopyBufSize = 1 << 20
)

var (
	errStorageMoveBadRequest   = errors.New("存储移动请求参数无效")
	errStorageMoveTargetExists = errors.New("目标路径已存在（拒绝覆盖）")
)

// storageMoveHooks 仅供包内测试注入跨盘 EXDEV、复制故障、校验损坏、删源失败与空父目录删除钩子，生产环境为 nil。
type storageMoveHooks struct {
	rename         func(oldpath, newpath string) error
	copyFileHook   func(src, dst string) error
	afterCopyHook  func(tmpPath string) error
	removeSource   func(path string, isDir bool) error
	removeEmptyDir func(dir string) error
}

// hasStorageMoveRootSource 判断宿主是否已装配至少一个本地白名单目录来源（目录配置/下载器本地根/存储桥），
// 决定是否在 HostFeatures 中宣告 storage.move.v1。
func (m *Manager) hasStorageMoveRootSource() bool {
	if m.caps.Directories != nil || m.caps.Storage != nil {
		return true
	}
	if _, ok := m.caps.Downloader.(DownloaderLocalRootProvider); ok {
		return true
	}
	return false
}

// storageMoveBlockedSegments 与 storageMoveBlockedFileNames 对齐 domain PathGuard 的敏感段与敏感文件红线。
var storageMoveBlockedSegments = map[string]struct{}{
	".ssh":   {},
	".gnupg": {},
	".aws":   {},
	".kube":  {},
	".git":   {},
}

var storageMoveBlockedFileNames = map[string]struct{}{
	"user.db":                 {},
	"user.db-wal":             {},
	"user.db-shm":             {},
	"app.env":                 {},
	".env":                    {},
	".initial_admin_password": {},
	".htpasswd":               {},
	".netrc":                  {},
	"passwd":                  {},
	"shadow":                  {},
	"sudoers":                 {},
	"id_rsa":                  {},
	"id_ed25519":              {},
	"id_ecdsa":                {},
	"authorized_keys":         {},
	"known_hosts":             {},
	"credentials":             {},
}

func hasStorageMoveSensitiveSegmentOrName(cleanAbs string) bool {
	slash := filepath.ToSlash(filepath.Clean(cleanAbs))
	if slash == "/" || slash == "." || slash == "" {
		return true
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == "" {
			continue
		}
		if _, blocked := storageMoveBlockedSegments[strings.ToLower(seg)]; blocked {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(cleanAbs))
	if _, blocked := storageMoveBlockedFileNames[base]; blocked {
		return true
	}
	if strings.HasSuffix(base, ".db") ||
		strings.HasSuffix(base, ".sqlite") ||
		strings.HasSuffix(base, ".sqlite3") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") {
		return true
	}
	return false
}

// isForbiddenLocalStoragePath 校验本地存储路径是否命中根目录、系统敏感目录、宿主配置/数据库目录、插件工作/数据目录或敏感文件名。
func (m *Manager) isForbiddenLocalStoragePath(cleanAbs string) error {
	slash := filepath.ToSlash(filepath.Clean(cleanAbs))
	if slash == "/" || slash == "." || slash == "" {
		return fmt.Errorf("%w: 禁止操作根目录", ErrStoragePolicyDenied)
	}
	lowSlash := strings.ToLower(slash)
	for _, pref := range systemSensitiveDeletePrefixes {
		lowPref := strings.ToLower(pref)
		if lowSlash == lowPref || strings.HasPrefix(lowSlash, lowPref+"/") {
			return fmt.Errorf("%w: 禁止访问系统敏感目录路径 %s", ErrStoragePolicyDenied, slash)
		}
	}
	if hasStorageMoveSensitiveSegmentOrName(cleanAbs) {
		return fmt.Errorf("%w: 禁止访问敏感系统、凭据或数据库路径", ErrStoragePolicyDenied)
	}

	// 保护宿主 ConfigDir（含数据库、app.env、plugin_data、plugin_tmp、plugins）与自定义 PluginsDir
	protectedDirs := make([]string, 0, 4)
	if cd := strings.TrimSpace(m.cfg.ConfigDir); cd != "" {
		protectedDirs = append(protectedDirs, cd)
	}
	if pd := strings.TrimSpace(m.cfg.PluginsDir); pd != "" {
		protectedDirs = append(protectedDirs, pd)
	}
	if rd := strings.TrimSpace(m.runDir); rd != "" {
		protectedDirs = append(protectedDirs, rd)
	}
	for _, rawDir := range protectedDirs {
		cleanDir := strings.ToLower(filepath.ToSlash(filepath.Clean(rawDir)))
		if cleanDir != "/" && cleanDir != "." && (lowSlash == cleanDir || strings.HasPrefix(lowSlash, cleanDir+"/")) {
			return fmt.Errorf("%w: 禁止访问宿主配置、数据库或插件目录内路径", ErrStoragePolicyDenied)
		}
		if realDir, err := filepath.EvalSymlinks(rawDir); err == nil {
			realSlash := strings.ToLower(filepath.ToSlash(filepath.Clean(realDir)))
			if realSlash != "/" && realSlash != "." && (lowSlash == realSlash || strings.HasPrefix(lowSlash, realSlash+"/")) {
				return fmt.Errorf("%w: 禁止访问宿主配置、数据库或插件目录内路径", ErrStoragePolicyDenied)
			}
		}
	}
	return nil
}

// isForbiddenStorageMovePath 保留给 storage/move 路径守卫的兼容别名，统一复用 isForbiddenLocalStoragePath。
func (m *Manager) isForbiddenStorageMovePath(cleanAbs string) error {
	return m.isForbiddenLocalStoragePath(cleanAbs)
}

func stripStorageMoveLocalPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 6 && strings.EqualFold(trimmed[:6], "local:") {
		trimmed = strings.TrimSpace(trimmed[6:])
	}
	// 排除带其他存储前缀（如 u115:/...、cloud139:/...）的路径
	if idx := strings.IndexByte(trimmed, ':'); idx > 1 {
		prefix := trimmed[:idx]
		if !strings.ContainsAny(prefix, `/\`) {
			return ""
		}
	}
	return trimmed
}

// normalizeAllowedLocalRoot 对单个本地白名单候选根目录执行安全过滤：
// 剥离 local: 前缀，拒绝空路径/控制字符/NUL/..、相对路径、根目录 "/"、系统/配置/数据库/插件敏感路径及符号链接逃逸。
func (m *Manager) normalizeAllowedLocalRoot(raw string) (realRoot, cleanRoot string, ok bool) {
	p := stripStorageMoveLocalPrefix(raw)
	if p == "" {
		return "", "", false
	}
	if strings.ContainsAny(p, "\r\n") {
		return "", "", false
	}
	if err := rejectUnsafePath(p); err != nil {
		return "", "", false
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) || clean == "/" {
		return "", "", false
	}
	if err := m.isForbiddenLocalStoragePath(clean); err != nil {
		return "", "", false
	}
	resolved, err := resolvePathForRootCheck(clean, false)
	if err != nil {
		return "", "", false
	}
	resolved = filepath.Clean(resolved)
	if !filepath.IsAbs(resolved) || resolved == "/" {
		return "", "", false
	}
	if err := m.isForbiddenLocalStoragePath(resolved); err != nil {
		return "", "", false
	}
	return resolved, clean, true
}

// collectDownloaderLocalRoots 收集宿主已启用下载器配置的宿主机本地根路径（优先通过 DownloaderLocalRootProvider，回退 SystemConfig["Downloaders"]）。
func (m *Manager) collectDownloaderLocalRoots(ctx context.Context) ([]string, error) {
	if provider, ok := m.caps.Downloader.(DownloaderLocalRootProvider); ok && provider != nil {
		return provider.ListDownloaderLocalRoots(ctx)
	}
	if m.caps.SystemConfig != nil {
		return extractDownloadersConfigLocalRoots(ctx, m.caps.SystemConfig), nil
	}
	return nil, nil
}

// collectReadableLocalAllowedRoots 共享收集宿主本地可读根目录白名单（供 /host/v1/storage/list、/host/v1/storage/read、/host/v1/storage/move、/host/v1/storage/delete-file 与 /host/v1/storage/delete-dir 共用）：
// 1) Directories 配置中的已启用本地下载/监控源目录（DownloadPath）、本地整理目标/媒体库目录（LibraryPath）与 STRM 目录（StrmPath）；
// 2) 宿主已启用下载器的本地下载根目录（复用 DownloaderLocalRootProvider / extractDownloadersConfigLocalRoots）。
// 任何候选根在构造阶段即执行非根目录、非系统/配置/数据库/插件目录及 realpath 安全过滤；若结果为空，调用方必须 fail-closed 拒绝。
func (m *Manager) collectReadableLocalAllowedRoots(ctx context.Context) ([]string, error) {
	seen := make(map[string]struct{})
	var roots []string

	addCandidateRoot := func(raw string) {
		realRoot, _, ok := m.normalizeAllowedLocalRoot(raw)
		if !ok {
			return
		}
		if _, dup := seen[realRoot]; !dup {
			seen[realRoot] = struct{}{}
			roots = append(roots, realRoot)
		}
	}

	// 1. 宿主整理与监控目录配置（Directories）
	dirs, err := m.listConfiguredDirectories(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range dirs {
		if d.Storage == "" || strings.EqualFold(strings.TrimSpace(d.Storage), "local") {
			addCandidateRoot(d.DownloadPath)
		}
		if d.LibraryStorage == "" || strings.EqualFold(strings.TrimSpace(d.LibraryStorage), "local") {
			addCandidateRoot(d.LibraryPath)
		}
		addCandidateRoot(d.StrmPath)
	}

	// 2. 宿主已启用下载器配置的本地下载根目录
	dlRoots, dlErr := m.collectDownloaderLocalRoots(ctx)
	if dlErr != nil {
		return nil, dlErr
	}
	for _, r := range dlRoots {
		addCandidateRoot(r)
	}

	return roots, nil
}

// collectStorageMoveAllowedRoots 复用共享的本地可读根目录白名单构造助手。
func (m *Manager) collectStorageMoveAllowedRoots(ctx context.Context) ([]string, error) {
	return m.collectReadableLocalAllowedRoots(ctx)
}

// listReadablePluginDirectories 返回插件视角的受控目录列表（供 GET /host/v1/directories 使用）：
// 1) 对 Directories 中的本地根路径执行严格过滤（剔除 "/" 与系统/配置/数据库/插件敏感根，不修改原始配置）；
// 2) 补充暴露经安全过滤且尚未被覆盖的已启用下载器本地 save_path 为只读下载目录项（不伪造 library_path/strm_path/monitor_type）。
func (m *Manager) listReadablePluginDirectories(ctx context.Context) ([]pluginsdk.DirectoryMapping, error) {
	dirs, err := m.listConfiguredDirectories(ctx)
	if err != nil {
		return nil, err
	}
	seenLocal := make(map[string]struct{}, len(dirs)*2)
	markLocalSeen := func(cleanRoot, realRoot string) {
		if cleanRoot != "" {
			seenLocal[cleanRoot] = struct{}{}
		}
		if realRoot != "" {
			seenLocal[realRoot] = struct{}{}
		}
	}

	out := make([]pluginsdk.DirectoryMapping, 0, len(dirs))
	for _, d := range dirs {
		item := d
		if item.Storage == "" || strings.EqualFold(strings.TrimSpace(item.Storage), "local") {
			if strings.TrimSpace(item.DownloadPath) != "" {
				if realRoot, cleanRoot, ok := m.normalizeAllowedLocalRoot(item.DownloadPath); ok {
					item.DownloadPath = cleanRoot
					markLocalSeen(cleanRoot, realRoot)
				} else {
					item.DownloadPath = ""
				}
			}
		}
		if item.LibraryStorage == "" || strings.EqualFold(strings.TrimSpace(item.LibraryStorage), "local") {
			if strings.TrimSpace(item.LibraryPath) != "" {
				if realRoot, cleanRoot, ok := m.normalizeAllowedLocalRoot(item.LibraryPath); ok {
					item.LibraryPath = cleanRoot
					markLocalSeen(cleanRoot, realRoot)
				} else {
					item.LibraryPath = ""
				}
			}
		}
		if strings.TrimSpace(item.StrmPath) != "" {
			if realRoot, cleanRoot, ok := m.normalizeAllowedLocalRoot(item.StrmPath); ok {
				item.StrmPath = cleanRoot
				markLocalSeen(cleanRoot, realRoot)
			} else {
				item.StrmPath = ""
			}
		}
		if strings.TrimSpace(item.DownloadPath) == "" && strings.TrimSpace(item.LibraryPath) == "" && strings.TrimSpace(item.StrmPath) == "" {
			continue
		}
		out = append(out, item)
	}

	dlRoots, dlErr := m.collectDownloaderLocalRoots(ctx)
	if dlErr != nil {
		return nil, dlErr
	}
	for _, raw := range dlRoots {
		realRoot, cleanRoot, ok := m.normalizeAllowedLocalRoot(raw)
		if !ok {
			continue
		}
		if _, dupClean := seenLocal[cleanRoot]; dupClean {
			continue
		}
		if _, dupReal := seenLocal[realRoot]; dupReal {
			continue
		}
		markLocalSeen(cleanRoot, realRoot)
		out = append(out, pluginsdk.DirectoryMapping{
			Name:         "downloader",
			Storage:      "local",
			DownloadPath: cleanRoot,
		})
	}
	return out, nil
}

func extractDownloadersConfigLocalRoots(ctx context.Context, sysCfg interface {
	GetConfig(ctx context.Context, key string) (any, bool, error)
}) []string {
	if sysCfg == nil {
		return nil
	}
	rawDLs, ok, err := sysCfg.GetConfig(ctx, "Downloaders")
	if err != nil || !ok || rawDLs == nil {
		return nil
	}
	var arr []any
	switch typed := rawDLs.(type) {
	case []any:
		arr = typed
	default:
		if b, merr := json.Marshal(rawDLs); merr == nil {
			_ = json.Unmarshal(b, &arr)
		}
	}
	var out []string
	strField := func(m map[string]any, key string) string {
		if v, ok := m[key].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	appendMappingLocal := func(raw any) {
		parseLine := func(line string) {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				return
			}
			searchStart := 0
			if len(trimmed) >= 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
				searchStart = 2
			}
			relIdx := strings.IndexByte(trimmed[searchStart:], ':')
			if relIdx <= 0 {
				return
			}
			out = append(out, strings.TrimSpace(trimmed[searchStart+relIdx+1:]))
		}
		parseText := func(text string) {
			for _, seg := range strings.FieldsFunc(text, func(r rune) bool {
				return r == '\n' || r == '\r' || r == ';'
			}) {
				parseLine(seg)
			}
		}
		switch v := raw.(type) {
		case string:
			parseText(v)
		case []string:
			for _, s := range v {
				parseText(s)
			}
		case []any:
			for _, item := range v {
				switch it := item.(type) {
				case []any:
					if len(it) >= 2 {
						if l, ok := it[1].(string); ok {
							out = append(out, l)
						}
					}
				case map[string]any:
					for _, k := range []string{"local_prefix", "local", "to", "local_path"} {
						if s := strField(it, k); s != "" {
							out = append(out, s)
							break
						}
					}
				case string:
					parseText(it)
				}
			}
		}
	}

	for _, it := range arr {
		entry, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if enabled, exists := entry["enabled"].(bool); exists && !enabled {
			continue
		}
		cfgMap, _ := entry["config"].(map[string]any)
		for _, k := range []string{"save_path", "bt_save_path", "download_root"} {
			if s := strField(entry, k); s != "" {
				out = append(out, s)
			}
			if cfgMap != nil {
				if s := strField(cfgMap, k); s != "" {
					out = append(out, s)
				}
			}
		}
		appendMappingLocal(entry["path_mapping"])
		appendMappingLocal(entry["path_mappings"])
		if cfgMap != nil {
			appendMappingLocal(cfgMap["path_mapping"])
			appendMappingLocal(cfgMap["path_mappings"])
		}
	}
	return out
}

func isPathSameOrUnderRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func isStrictSubpathOfRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func isPathSameOrUnderAnyRoot(target string, roots []string) bool {
	for _, root := range roots {
		if isPathSameOrUnderRoot(target, root) {
			return true
		}
	}
	return false
}

func isStrictSubpathOfAnyRoot(target string, roots []string) bool {
	for _, root := range roots {
		if isStrictSubpathOfRoot(target, root) {
			return true
		}
	}
	return false
}

// validateSingleLevelMoveName 严格校验单级文件名，拒绝路径分隔符、相对段、控制字符、NUL、临时前缀及敏感文件名。
func validateSingleLevelMoveName(name string) error {
	if name == "" || strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: 文件名不能为空", errStorageMoveBadRequest)
	}
	if strings.ContainsRune(name, 0) || strings.ContainsAny(name, "/\\\r\n") {
		return fmt.Errorf("%w: item.name 仅允许单级安全文件名，禁止包含 '/', '\\', NUL 或换行", errStorageMoveBadRequest)
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "." || trimmed == ".." {
		return fmt.Errorf("%w: item.name 禁止为 '.' 或 '..'", errStorageMoveBadRequest)
	}
	if strings.HasPrefix(trimmed, storageMoveTempPrefix) {
		return fmt.Errorf("%w: item.name 禁止使用宿主保留临时前缀", errStorageMoveBadRequest)
	}
	low := strings.ToLower(trimmed)
	if _, blocked := storageMoveBlockedSegments[low]; blocked {
		return fmt.Errorf("%w: 禁止使用敏感目录名 %q", ErrStoragePolicyDenied, trimmed)
	}
	if _, blocked := storageMoveBlockedFileNames[low]; blocked {
		return fmt.Errorf("%w: 禁止使用敏感文件名 %q", ErrStoragePolicyDenied, trimmed)
	}
	if strings.HasSuffix(low, ".db") ||
		strings.HasSuffix(low, ".sqlite") ||
		strings.HasSuffix(low, ".sqlite3") ||
		strings.HasSuffix(low, ".pem") ||
		strings.HasSuffix(low, ".key") {
		return fmt.Errorf("%w: 禁止使用受保护扩展名 %q", ErrStoragePolicyDenied, trimmed)
	}
	return nil
}

// resolveMoveDirectoryPath 校验并解析目录路径（用于 target_path 与可选 source_root）：
// 必须为绝对路径、无不安全字符/穿越、不触碰禁止目录、非符号链接、若存在须为目录，且真实路径必须落在白名单根目录内。
func (m *Manager) resolveMoveDirectoryPath(rawPath string, allowedRoots []string, fieldName string) (string, error) {
	if err := rejectUnsafePath(rawPath); err != nil {
		return "", fmt.Errorf("%w: %s 无效: %v", ErrStoragePolicyDenied, fieldName, err)
	}
	clean := filepath.Clean(strings.TrimSpace(rawPath))
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("%w: %s 必须为绝对路径", ErrStoragePolicyDenied, fieldName)
	}
	if err := m.isForbiddenStorageMovePath(clean); err != nil {
		return "", err
	}

	if linfo, lerr := os.Lstat(clean); lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: %s 禁止指向符号链接", ErrStoragePolicyDenied, fieldName)
		}
		if !linfo.IsDir() {
			return "", fmt.Errorf("%w: %s 已存在且不是目录", ErrStoragePolicyDenied, fieldName)
		}
	} else if !os.IsNotExist(lerr) {
		return "", fmt.Errorf("%w: 无法访问 %s: %v", ErrStoragePolicyDenied, fieldName, lerr)
	}

	realDir, err := resolvePathForRootCheck(clean, false)
	if err != nil {
		return "", fmt.Errorf("%w: 解析 %s 真实路径失败: %v", ErrStoragePolicyDenied, fieldName, err)
	}
	realDir = filepath.Clean(realDir)
	if err := m.isForbiddenStorageMovePath(realDir); err != nil {
		return "", err
	}
	if !isPathSameOrUnderAnyRoot(realDir, allowedRoots) {
		return "", fmt.Errorf("%w: %s (%q) 不在宿主已配置的下载/整理/监控根目录白名单内", ErrStoragePolicyDenied, fieldName, rawPath)
	}
	return realDir, nil
}

// validateSourceDirTree 对目录源做递归安全扫描，拒绝符号链接（防逃逸）、特殊文件与敏感路径。
func (m *Manager) validateSourceDirTree(rootDir string, allowedRoots []string) error {
	return filepath.WalkDir(rootDir, func(cur string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("%w: 遍历源目录失败: %v", ErrStoragePolicyDenied, walkErr)
		}
		if cur == rootDir {
			return nil
		}
		if err := m.isForbiddenStorageMovePath(cur); err != nil {
			return err
		}
		typ := d.Type()
		if typ&os.ModeSymlink != 0 {
			// 显式检查符号链接逃逸，并统一拒绝目录内符号链接以杜绝跨盘跟随或逃逸风险
			linkTarget, rerr := os.Readlink(cur)
			if rerr == nil {
				resolved := linkTarget
				if !filepath.IsAbs(resolved) {
					resolved = filepath.Join(filepath.Dir(cur), resolved)
				}
				if evalPath, eErr := resolvePathForRootCheck(resolved, false); eErr != nil || !isPathSameOrUnderAnyRoot(filepath.Clean(evalPath), allowedRoots) || m.isForbiddenStorageMovePath(filepath.Clean(evalPath)) != nil {
					return fmt.Errorf("%w: 源目录包含逃逸出白名单的符号链接 %q", ErrStoragePolicyDenied, filepath.Base(cur))
				}
			}
			return fmt.Errorf("%w: 源目录禁止包含符号链接 %q（防符号链接逃逸）", ErrStoragePolicyDenied, filepath.Base(cur))
		}
		if !typ.IsRegular() && !typ.IsDir() {
			return fmt.Errorf("%w: 源目录包含不支持的特殊文件类型 %q", ErrStoragePolicyDenied, filepath.Base(cur))
		}
		return nil
	})
}

type storageMovePlan struct {
	rawSource       string
	cleanSrc        string
	realSrc         string
	srcInfo         os.FileInfo
	targetDir       string
	finalDest       string
	conflict        bool
	cleanSourceRoot string
	boundaryRoots   []string
}

// validateAndCollectPreserveDirs 校验 preserve_dirs 的每一项输入（fail-closed 返回 400），
// 并构建同时包含 clean 绝对路径与存在/可解析真实路径的受保护集合。
func validateAndCollectPreserveDirs(rawDirs []string) ([]string, error) {
	if len(rawDirs) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(rawDirs)*2)
	out := make([]string, 0, len(rawDirs)*2)
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || p == "." {
			return
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for idx, raw := range rawDirs {
		if err := rejectUnsafePath(raw); err != nil {
			return nil, fmt.Errorf("%w: preserve_dirs[%d] 无效: %v", errStorageMoveBadRequest, idx, err)
		}
		clean := filepath.Clean(strings.TrimSpace(raw))
		if !filepath.IsAbs(clean) {
			return nil, fmt.Errorf("%w: preserve_dirs[%d] 必须为绝对路径", errStorageMoveBadRequest, idx)
		}
		add(clean)
		if realPath, err := filepath.EvalSymlinks(clean); err == nil {
			add(realPath)
		} else if resolved, rErr := resolvePathForRootCheck(clean, false); rErr == nil {
			add(resolved)
		}
	}
	return out, nil
}

func (m *Manager) buildStorageMovePlans(
	ctx context.Context,
	req pluginsdk.StorageMoveRequest,
) (realTargetDir string, allowedRoots []string, preservedDirs []string, plans []storageMovePlan, err error) {
	preservedDirs, err = validateAndCollectPreserveDirs(req.PreserveDirs)
	if err != nil {
		return "", nil, nil, nil, err
	}

	allowedRoots, err = m.collectStorageMoveAllowedRoots(ctx)
	if err != nil {
		return "", nil, nil, nil, err
	}
	if len(allowedRoots) == 0 {
		return "", nil, nil, nil, fmt.Errorf("%w: 宿主未配置任何有效的本地下载、整理或监控白名单根目录（fail-closed）", ErrStoragePolicyDenied)
	}

	realTargetDir, err = m.resolveMoveDirectoryPath(req.TargetPath, allowedRoots, "target_path")
	if err != nil {
		return "", nil, nil, nil, err
	}

	var cleanSourceRoot, realSourceRoot string
	if strings.TrimSpace(req.SourceRoot) != "" {
		cleanSourceRoot = filepath.Clean(strings.TrimSpace(req.SourceRoot))
		realSourceRoot, err = m.resolveMoveDirectoryPath(req.SourceRoot, allowedRoots, "source_root")
		if err != nil {
			return "", nil, nil, nil, err
		}
	}

	plans = make([]storageMovePlan, 0, len(req.Items))
	seenDest := make(map[string]int, len(req.Items))

	for idx, item := range req.Items {
		if err := rejectUnsafePath(item.Path); err != nil {
			return "", nil, nil, nil, fmt.Errorf("%w: items[%d].path 无效: %v", ErrStoragePolicyDenied, idx, err)
		}
		cleanSrc := filepath.Clean(strings.TrimSpace(item.Path))
		if !filepath.IsAbs(cleanSrc) {
			return "", nil, nil, nil, fmt.Errorf("%w: items[%d].path 必须为绝对路径", ErrStoragePolicyDenied, idx)
		}
		if err := m.isForbiddenStorageMovePath(cleanSrc); err != nil {
			return "", nil, nil, nil, err
		}

		// 先按最近已存在祖先解析白名单边界，防止通过 404/403 差异探测白名单根目录外文件是否存在
		preResolvedSrc, preErr := resolvePathForRootCheck(cleanSrc, false)
		if preErr != nil {
			return "", nil, nil, nil, fmt.Errorf("%w: 解析源路径失败: %v", ErrStoragePolicyDenied, preErr)
		}
		preResolvedSrc = filepath.Clean(preResolvedSrc)
		if err := m.isForbiddenStorageMovePath(preResolvedSrc); err != nil {
			return "", nil, nil, nil, err
		}
		if !isStrictSubpathOfAnyRoot(preResolvedSrc, allowedRoots) {
			return "", nil, nil, nil, fmt.Errorf("%w: 源路径 %q 必须位于宿主已配置下载/整理/监控根目录的严格子路径内", ErrStoragePolicyDenied, item.Path)
		}

		// Lstat 源本身，严禁移动符号链接或特殊设备文件
		linfo, lerr := os.Lstat(cleanSrc)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				return "", nil, nil, nil, fmt.Errorf("%w: %s", ErrStorageNotFound, cleanSrc)
			}
			return "", nil, nil, nil, fmt.Errorf("%w: 无法访问源路径: %v", ErrStoragePolicyDenied, lerr)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", nil, nil, nil, fmt.Errorf("%w: 禁止移动符号链接 %q", ErrStoragePolicyDenied, item.Path)
		}
		if !linfo.Mode().IsRegular() && !linfo.IsDir() {
			return "", nil, nil, nil, fmt.Errorf("%w: 仅支持移动普通文件或目录 %q", ErrStoragePolicyDenied, item.Path)
		}

		// 对源父目录与源本身执行 EvalSymlinks 防逃逸
		realParent, perr := filepath.EvalSymlinks(filepath.Dir(cleanSrc))
		if perr != nil {
			return "", nil, nil, nil, fmt.Errorf("%w: 解析源父目录真实路径失败: %v", ErrStoragePolicyDenied, perr)
		}
		realSrc := filepath.Clean(filepath.Join(realParent, filepath.Base(cleanSrc)))
		if evalSrc, terr := filepath.EvalSymlinks(cleanSrc); terr == nil {
			realSrc = filepath.Clean(evalSrc)
		}
		if err := m.isForbiddenStorageMovePath(realSrc); err != nil {
			return "", nil, nil, nil, err
		}
		if !isStrictSubpathOfAnyRoot(realSrc, allowedRoots) {
			return "", nil, nil, nil, fmt.Errorf("%w: 源路径 %q 必须位于宿主已配置下载/整理/监控根目录的严格子路径内", ErrStoragePolicyDenied, item.Path)
		}
		if realSourceRoot != "" && !isStrictSubpathOfRoot(realSrc, realSourceRoot) {
			return "", nil, nil, nil, fmt.Errorf("%w: 源路径 %q 不在指定 source_root 范围内", ErrStoragePolicyDenied, item.Path)
		}

		// 校验目标文件名（未传 item.Name 时默认取源基名）
		destName := item.Name
		if destName == "" {
			destName = filepath.Base(realSrc)
		}
		if err := validateSingleLevelMoveName(destName); err != nil {
			return "", nil, nil, nil, err
		}

		finalDest := filepath.Clean(filepath.Join(realTargetDir, destName))
		if err := m.isForbiddenStorageMovePath(finalDest); err != nil {
			return "", nil, nil, nil, err
		}
		if !isStrictSubpathOfAnyRoot(finalDest, allowedRoots) {
			return "", nil, nil, nil, fmt.Errorf("%w: 最终目标路径 %q 必须位于白名单根目录的严格子路径内", ErrStoragePolicyDenied, finalDest)
		}

		// 禁止源与目标相同、禁止源与目标互为包含关系（含目标目录位于源目录内）
		if realSrc == finalDest {
			return "", nil, nil, nil, fmt.Errorf("%w: 源路径与目标路径相同", ErrStoragePolicyDenied)
		}
		if isPathSameOrUnderRoot(finalDest, realSrc) || isPathSameOrUnderRoot(realTargetDir, realSrc) {
			return "", nil, nil, nil, fmt.Errorf("%w: 目标路径不能位于源目录之内", ErrStoragePolicyDenied)
		}
		if isPathSameOrUnderRoot(realSrc, finalDest) {
			return "", nil, nil, nil, fmt.Errorf("%w: 源路径不能位于目标路径之内", ErrStoragePolicyDenied)
		}

		// 检查目标是否已存在（含物理同源与 symlink 逃逸检查）
		conflict := false
		if dInfo, derr := os.Lstat(finalDest); derr == nil {
			if os.SameFile(linfo, dInfo) {
				return "", nil, nil, nil, fmt.Errorf("%w: 源路径与目标路径指向同一物理对象", ErrStoragePolicyDenied)
			}
			if dInfo.Mode()&os.ModeSymlink != 0 {
				if evalDest, eErr := filepath.EvalSymlinks(finalDest); eErr != nil || !isPathSameOrUnderAnyRoot(filepath.Clean(evalDest), allowedRoots) || m.isForbiddenStorageMovePath(filepath.Clean(evalDest)) != nil {
					return "", nil, nil, nil, fmt.Errorf("%w: 目标位置存在指向白名单外的符号链接", ErrStoragePolicyDenied)
				}
			}
			conflict = true
		} else if !os.IsNotExist(derr) {
			return "", nil, nil, nil, fmt.Errorf("%w: 无法检查目标路径: %v", ErrStoragePolicyDenied, derr)
		}

		// 目录源前置安全扫描（阻断目录内逃逸 symlink、敏感文件与特殊文件）
		if linfo.IsDir() {
			if err := m.validateSourceDirTree(realSrc, allowedRoots); err != nil {
				return "", nil, nil, nil, err
			}
		}

		// 同批次多 item 目标路径碰撞检测（fail-closed）
		if prevIdx, dup := seenDest[finalDest]; dup {
			return "", nil, nil, nil, fmt.Errorf("%w: 批次中第 %d 项与第 %d 项映射到同一目标路径 %q（fail-closed 拒绝）", errStorageMoveBadRequest, prevIdx, idx, destName)
		}
		seenDest[finalDest] = idx

		// 记录本次源路径命中的白名单边界根（含显式 source_root），用于空父目录回收的严格子目录硬边界
		boundaryRoots := make([]string, 0, 2)
		for _, root := range allowedRoots {
			if isStrictSubpathOfRoot(realSrc, root) {
				boundaryRoots = append(boundaryRoots, root)
			}
		}
		if realSourceRoot != "" && !slices.Contains(boundaryRoots, realSourceRoot) {
			boundaryRoots = append(boundaryRoots, realSourceRoot)
		}

		plans = append(plans, storageMovePlan{
			rawSource:       item.Path,
			cleanSrc:        cleanSrc,
			realSrc:         realSrc,
			srcInfo:         linfo,
			targetDir:       realTargetDir,
			finalDest:       finalDest,
			conflict:        conflict,
			cleanSourceRoot: cleanSourceRoot,
			boundaryRoots:   boundaryRoots,
		})
	}

	return realTargetDir, allowedRoots, preservedDirs, plans, nil
}

func isEXDEV(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

func isHardLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EMLINK) ||
		errors.Is(err, syscall.EINVAL)
}

func syncDirBestEffort(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

func (m *Manager) removeMoveSource(src string, isDir bool) error {
	if m.storageMoveHooks != nil && m.storageMoveHooks.removeSource != nil {
		return m.storageMoveHooks.removeSource(src, isDir)
	}
	if isDir {
		return os.RemoveAll(src)
	}
	return os.Remove(src)
}

func (m *Manager) removeEmptyParentDir(dir string) error {
	if m.storageMoveHooks != nil && m.storageMoveHooks.removeEmptyDir != nil {
		return m.storageMoveHooks.removeEmptyDir(dir)
	}
	return os.Remove(dir)
}

func isDirNotEmptyOrMissing(err error) bool {
	if err == nil {
		return false
	}
	return os.IsNotExist(err) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOTEMPTY) ||
		errors.Is(err, syscall.EEXIST)
}

func formatEmptyParentCleanupWarning(prefix string, err error) string {
	if err == nil {
		return sanitizePluginReadText(sanitizeBridgeErrorText(prefix))
	}
	detail := err.Error()
	var pe *os.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		detail = pe.Err.Error()
	}
	return sanitizePluginReadText(sanitizeBridgeErrorText(fmt.Sprintf("%s: %s", prefix, detail)))
}

func isPreservedOrAncestor(candidate string, preservedDirs []string) bool {
	for _, p := range preservedDirs {
		if isPathSameOrUnderRoot(p, candidate) {
			return true
		}
	}
	return false
}

func isAllowedRootOrAncestor(candidate string, allowedRoots []string) bool {
	for _, root := range allowedRoots {
		if isPathSameOrUnderRoot(root, candidate) {
			return true
		}
	}
	return false
}

func isStrictSubpathOfAllRoots(candidate string, roots []string) bool {
	if len(roots) == 0 {
		return false
	}
	for _, root := range roots {
		if !isStrictSubpathOfRoot(candidate, root) {
			return false
		}
	}
	return true
}

// cleanupEmptySourceParents 在单条移动实际移除源路径后，从直接父目录起向上逐级原子回收严格为空的真实父目录。
// 严格止步于命中的 source_root / 白名单根目录、敏感目录、preserve_dirs（及其祖先）与符号链接；
// 清理遇到非空或不存在静默停止，权限等异常仅记录脱敏告警且绝不改变已成功的 moved 状态。
func (m *Manager) cleanupEmptySourceParents(
	plan storageMovePlan,
	allowedRoots []string,
	preservedDirs []string,
) (cleaned int, warnings []string) {
	if len(plan.boundaryRoots) == 0 {
		return 0, nil
	}

	cur := filepath.Clean(filepath.Dir(plan.cleanSrc))
	for depth := 0; depth < 128; depth++ {
		if cur == "" || cur == "." || cur == "/" {
			break
		}
		// 1. clean 路径前置安全与硬边界检查（在任何符号链接跟随前）
		if m.isForbiddenStorageMovePath(cur) != nil {
			break
		}
		if plan.cleanSourceRoot != "" && isPathSameOrUnderRoot(plan.cleanSourceRoot, cur) {
			break
		}
		if isAllowedRootOrAncestor(cur, allowedRoots) {
			break
		}
		if isPreservedOrAncestor(cur, preservedDirs) {
			break
		}

		// 2. Lstat 确认是真实目录而非符号链接
		linfo, lerr := os.Lstat(cur)
		if lerr != nil {
			if !os.IsNotExist(lerr) {
				warnings = append(warnings, formatEmptyParentCleanupWarning("跳过空父目录清理（状态检查失败）", lerr))
			}
			break
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			warnings = append(warnings, "跳过空父目录清理：检测到符号链接父目录")
			break
		}
		if !linfo.IsDir() {
			break
		}

		// 3. EvalSymlinks 二次确认真实目录严格位于命中的 source_root 之下且未命中任何受保护目录
		realDir, eerr := filepath.EvalSymlinks(cur)
		if eerr != nil {
			if !os.IsNotExist(eerr) {
				warnings = append(warnings, formatEmptyParentCleanupWarning("跳过空父目录清理（真实路径校验失败）", eerr))
			}
			break
		}
		realDir = filepath.Clean(realDir)
		if !isStrictSubpathOfAllRoots(realDir, plan.boundaryRoots) {
			break
		}
		if m.isForbiddenStorageMovePath(realDir) != nil {
			break
		}
		if isAllowedRootOrAncestor(realDir, allowedRoots) {
			break
		}
		if isPreservedOrAncestor(realDir, preservedDirs) {
			break
		}

		// 4. 直接调用原子级 os.Remove 删除严格为空的目录（严禁 RemoveAll 或先 ReadDir 再强删）
		if rmErr := m.removeEmptyParentDir(realDir); rmErr != nil {
			if !isDirNotEmptyOrMissing(rmErr) {
				warnings = append(warnings, formatEmptyParentCleanupWarning("清理空父目录失败", rmErr))
			}
			break
		}
		cleaned++

		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return cleaned, warnings
}

// placeFileNoReplace 将同文件系统上的临时文件原子落位到 finalDest，绝不覆盖既有目标。
func (m *Manager) placeFileNoReplace(tmpPath, finalDest string) error {
	m.storageMoveMu.Lock()
	defer m.storageMoveMu.Unlock()

	if _, err := os.Lstat(finalDest); err == nil {
		return errStorageMoveTargetExists
	} else if !os.IsNotExist(err) {
		return err
	}

	// 优先使用 POSIX link(2)：目标已存在时由内核原子返回 EEXIST，绝不静默覆盖
	if err := os.Link(tmpPath, finalDest); err == nil {
		syncDirBestEffort(filepath.Dir(finalDest))
		_ = os.Remove(tmpPath)
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return errStorageMoveTargetExists
	} else if !isHardLinkUnsupported(err) {
		return err
	}

	// 不支持硬链接的文件系统（如 exFAT/SMB）：在锁内复检不存在后原子 rename
	if _, err := os.Lstat(finalDest); err == nil {
		return errStorageMoveTargetExists
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(tmpPath, finalDest); err != nil {
		return err
	}
	syncDirBestEffort(filepath.Dir(finalDest))
	return nil
}

// placeDirNoReplace 将同文件系统上的临时目录原子落位到 finalDest，绝不覆盖既有目标。
func (m *Manager) placeDirNoReplace(tmpDir, finalDest string) error {
	m.storageMoveMu.Lock()
	defer m.storageMoveMu.Unlock()

	if _, err := os.Lstat(finalDest); err == nil {
		return errStorageMoveTargetExists
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(tmpDir, finalDest); err != nil {
		return err
	}
	syncDirBestEffort(filepath.Dir(finalDest))
	return nil
}

type copiedFileDigest struct {
	size   int64
	sha256 [sha256.Size]byte
}

func copyStreamWithContextAndHash(ctx context.Context, dst io.Writer, src io.Reader) (copiedFileDigest, error) {
	h := sha256.New()
	mw := io.MultiWriter(dst, h)
	buf := make([]byte, storageMoveCopyBufSize)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return copiedFileDigest{}, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := mw.Write(buf[:nr])
			total += int64(nw)
			if werr != nil {
				return copiedFileDigest{}, werr
			}
			if nw != nr {
				return copiedFileDigest{}, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return copiedFileDigest{}, rerr
		}
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return copiedFileDigest{size: total, sha256: sum}, nil
}

func verifyFileDigestOnDisk(ctx context.Context, filePath string, expected copiedFileDigest) error {
	info, err := os.Lstat(filePath)
	if err != nil {
		return fmt.Errorf("校验临时文件状态失败: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("校验失败：临时目标不是普通文件")
	}
	if info.Size() != expected.size {
		return fmt.Errorf("完整性校验失败：文件大小不匹配（期望 %d，实际 %d）", expected.size, info.Size())
	}
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("重读临时文件校验失败: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, storageMoveCopyBufSize)
	var actual int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		nr, rerr := f.Read(buf)
		if nr > 0 {
			_, _ = h.Write(buf[:nr])
			actual += int64(nr)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return fmt.Errorf("读取临时文件校验和失败: %w", rerr)
		}
	}
	if actual != expected.size {
		return fmt.Errorf("完整性校验失败：读取字节数不匹配（期望 %d，实际 %d）", expected.size, actual)
	}
	var got [sha256.Size]byte
	copy(got[:], h.Sum(nil))
	if got != expected.sha256 {
		return errors.New("完整性校验失败：SHA-256 校验和不匹配")
	}
	return nil
}

func (m *Manager) copySingleFileToTemp(ctx context.Context, srcPath, dstPath string, mode os.FileMode) (copiedFileDigest, error) {
	if m.storageMoveHooks != nil && m.storageMoveHooks.copyFileHook != nil {
		if err := m.storageMoveHooks.copyFileHook(srcPath, dstPath); err != nil {
			return copiedFileDigest{}, err
		}
	}
	srcFile, err := os.Open(srcPath)
	if err != nil {
		return copiedFileDigest{}, err
	}
	defer srcFile.Close()

	srcInfo, err := srcFile.Stat()
	if err != nil {
		return copiedFileDigest{}, err
	}
	if !srcInfo.Mode().IsRegular() {
		return copiedFileDigest{}, errors.New("源文件不是普通文件")
	}

	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	// 确保写完后宿主可读以便校验
	openPerm := perm | 0o600
	dstFile, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, openPerm)
	if err != nil {
		return copiedFileDigest{}, err
	}

	digest, copyErr := copyStreamWithContextAndHash(ctx, dstFile, srcFile)
	if copyErr != nil {
		_ = dstFile.Close()
		return copiedFileDigest{}, copyErr
	}
	if syncErr := dstFile.Sync(); syncErr != nil {
		_ = dstFile.Close()
		return copiedFileDigest{}, fmt.Errorf("同步临时文件落盘失败: %w", syncErr)
	}
	if closeErr := dstFile.Close(); closeErr != nil {
		return copiedFileDigest{}, closeErr
	}
	// 确认复制期间源文件大小未发生意外变化
	if afterInfo, serr := os.Lstat(srcPath); serr == nil && afterInfo.Size() != digest.size {
		return copiedFileDigest{}, errors.New("复制期间源文件体积发生变化，已中止替换")
	}
	_ = os.Chtimes(dstPath, srcInfo.ModTime(), srcInfo.ModTime())
	return digest, nil
}

func (m *Manager) executeCrossDeviceFileMove(ctx context.Context, plan storageMovePlan) pluginsdk.StorageMoveItemResult {
	res := pluginsdk.StorageMoveItemResult{
		SourcePath: plan.realSrc,
		TargetPath: plan.finalDest,
		Method:     pluginsdk.StorageMoveMethodCopyDelete,
	}

	tmpFile, err := os.CreateTemp(plan.targetDir, storageMoveTempPrefix)
	if err != nil {
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(fmt.Sprintf("创建目标临时文件失败: %v", err))
		return res
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()

	placed := false
	defer func() {
		if !placed {
			_ = os.Remove(tmpPath)
		}
	}()

	digest, err := m.copySingleFileToTemp(ctx, plan.realSrc, tmpPath, plan.srcInfo.Mode())
	if err != nil {
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(err.Error())
		return res
	}
	if m.storageMoveHooks != nil && m.storageMoveHooks.afterCopyHook != nil {
		if herr := m.storageMoveHooks.afterCopyHook(tmpPath); herr != nil {
			res.Status = pluginsdk.StorageMoveStatusError
			res.Error = sanitizeBridgeErrorText(herr.Error())
			return res
		}
	}
	if err := verifyFileDigestOnDisk(ctx, tmpPath, digest); err != nil {
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(err.Error())
		return res
	}
	if perm := plan.srcInfo.Mode().Perm(); perm != 0 {
		_ = os.Chmod(tmpPath, perm)
	}

	if err := m.placeFileNoReplace(tmpPath, plan.finalDest); err != nil {
		if errors.Is(err, errStorageMoveTargetExists) {
			res.Status = pluginsdk.StorageMoveStatusConflict
			res.Error = errStorageMoveTargetExists.Error()
			return res
		}
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(fmt.Sprintf("目标原子落位失败: %v", err))
		return res
	}
	placed = true

	if rmErr := m.removeMoveSource(plan.realSrc, false); rmErr != nil {
		res.Status = pluginsdk.StorageMoveStatusSourceRemaining
		res.SourceRemaining = true
		res.Error = sanitizeBridgeErrorText(fmt.Sprintf("目标已落位，但删除源文件失败: %v", rmErr))
		return res
	}

	res.Status = pluginsdk.StorageMoveStatusMoved
	return res
}

func (m *Manager) executeCrossDeviceDirMove(ctx context.Context, plan storageMovePlan, allowedRoots []string) pluginsdk.StorageMoveItemResult {
	res := pluginsdk.StorageMoveItemResult{
		SourcePath: plan.realSrc,
		TargetPath: plan.finalDest,
		Method:     pluginsdk.StorageMoveMethodCopyDelete,
	}

	tmpDir, err := os.MkdirTemp(plan.targetDir, storageMoveTempPrefix)
	if err != nil {
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(fmt.Sprintf("创建目标临时目录失败: %v", err))
		return res
	}
	placed := false
	defer func() {
		if !placed {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	expectedFiles := make(map[string]copiedFileDigest)
	filePerms := make(map[string]os.FileMode)

	walkErr := filepath.WalkDir(plan.realSrc, func(cur string, d fs.DirEntry, wErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(plan.realSrc, cur)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if err := m.isForbiddenStorageMovePath(cur); err != nil {
			return err
		}
		typ := d.Type()
		if typ&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: 复制过程中拦截目录内符号链接 %q", ErrStoragePolicyDenied, rel)
		}
		if !typ.IsRegular() && !typ.IsDir() {
			return fmt.Errorf("%w: 目录包含不支持的特殊文件 %q", ErrStoragePolicyDenied, rel)
		}

		dstPath := filepath.Join(tmpDir, rel)
		if typ.IsDir() {
			info, ierr := d.Info()
			perm := os.FileMode(0o755)
			if ierr == nil && info.Mode().Perm() != 0 {
				perm = info.Mode().Perm() | 0o700
			}
			return os.MkdirAll(dstPath, perm)
		}

		// 二次 Lstat 防止遍历到打开之间被替换为符号链接
		linfo, lerr := os.Lstat(cur)
		if lerr != nil {
			return lerr
		}
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			return fmt.Errorf("%w: 复制时检测到非普通文件或符号链接 %q", ErrStoragePolicyDenied, rel)
		}
		// 确认真实路径仍在白名单根目录内
		if evalCur, eErr := filepath.EvalSymlinks(cur); eErr != nil || !isStrictSubpathOfAnyRoot(filepath.Clean(evalCur), allowedRoots) {
			return fmt.Errorf("%w: 目录条目 %q 逃逸出白名单根目录", ErrStoragePolicyDenied, rel)
		}

		digest, cerr := m.copySingleFileToTemp(ctx, cur, dstPath, linfo.Mode())
		if cerr != nil {
			return cerr
		}
		expectedFiles[rel] = digest
		filePerms[rel] = linfo.Mode().Perm()
		return nil
	})
	if walkErr != nil {
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(walkErr.Error())
		return res
	}

	if m.storageMoveHooks != nil && m.storageMoveHooks.afterCopyHook != nil {
		if herr := m.storageMoveHooks.afterCopyHook(tmpDir); herr != nil {
			res.Status = pluginsdk.StorageMoveStatusError
			res.Error = sanitizeBridgeErrorText(herr.Error())
			return res
		}
	}

	// 递归校验所有复制落盘文件的大小与 SHA-256
	for rel, expected := range expectedFiles {
		dstFile := filepath.Join(tmpDir, rel)
		if verr := verifyFileDigestOnDisk(ctx, dstFile, expected); verr != nil {
			res.Status = pluginsdk.StorageMoveStatusError
			res.Error = sanitizeBridgeErrorText(fmt.Sprintf("文件 %s %v", rel, verr))
			return res
		}
		if perm := filePerms[rel]; perm != 0 {
			_ = os.Chmod(dstFile, perm)
		}
	}
	syncDirBestEffort(tmpDir)
	if perm := plan.srcInfo.Mode().Perm(); perm != 0 {
		_ = os.Chmod(tmpDir, perm)
	}

	if err := m.placeDirNoReplace(tmpDir, plan.finalDest); err != nil {
		if errors.Is(err, errStorageMoveTargetExists) {
			res.Status = pluginsdk.StorageMoveStatusConflict
			res.Error = errStorageMoveTargetExists.Error()
			return res
		}
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = sanitizeBridgeErrorText(fmt.Sprintf("目标目录原子落位失败: %v", err))
		return res
	}
	placed = true

	if rmErr := m.removeMoveSource(plan.realSrc, true); rmErr != nil {
		res.Status = pluginsdk.StorageMoveStatusSourceRemaining
		res.SourceRemaining = true
		res.Error = sanitizeBridgeErrorText(fmt.Sprintf("目标目录已落位，但删除源目录失败: %v", rmErr))
		return res
	}

	res.Status = pluginsdk.StorageMoveStatusMoved
	return res
}

func (m *Manager) executeSingleStorageMove(
	ctx context.Context,
	plan storageMovePlan,
	allowedRoots []string,
	onConflict string,
) pluginsdk.StorageMoveItemResult {
	res := pluginsdk.StorageMoveItemResult{
		SourcePath: plan.realSrc,
		TargetPath: plan.finalDest,
	}

	// 阶段 1：尝试同文件系统防覆盖移动
	var (
		needCrossDevice bool
		sameFSResult    *pluginsdk.StorageMoveItemResult
	)

	func() {
		m.storageMoveMu.Lock()
		defer m.storageMoveMu.Unlock()

		// 锁内复检目标不存在（防止并发覆盖）
		if _, err := os.Lstat(plan.finalDest); err == nil {
			r := res
			if onConflict == pluginsdk.StorageMoveConflictSkip {
				r.Status = pluginsdk.StorageMoveStatusSkipped
			} else {
				r.Status = pluginsdk.StorageMoveStatusConflict
				r.Error = errStorageMoveTargetExists.Error()
			}
			sameFSResult = &r
			return
		} else if !os.IsNotExist(err) {
			r := res
			r.Status = pluginsdk.StorageMoveStatusError
			r.Error = sanitizeBridgeErrorText(err.Error())
			sameFSResult = &r
			return
		}

		// 若测试注入了 rename hook，优先通过 hook 执行（用于稳定触发 syscall.EXDEV）
		if m.storageMoveHooks != nil && m.storageMoveHooks.rename != nil {
			err := m.storageMoveHooks.rename(plan.realSrc, plan.finalDest)
			if err == nil {
				syncDirBestEffort(plan.targetDir)
				r := res
				r.Status = pluginsdk.StorageMoveStatusMoved
				r.Method = pluginsdk.StorageMoveMethodRename
				sameFSResult = &r
				return
			}
			if isEXDEV(err) {
				needCrossDevice = true
				return
			}
			r := res
			r.Status = pluginsdk.StorageMoveStatusError
			r.Error = sanitizeBridgeErrorText(err.Error())
			sameFSResult = &r
			return
		}

		// 默认生产路径：普通文件优先 POSIX link(2) 内核级防覆盖，成功后再删源；目录在锁内复检后 rename
		if !plan.srcInfo.IsDir() {
			linkErr := os.Link(plan.realSrc, plan.finalDest)
			if linkErr == nil {
				syncDirBestEffort(plan.targetDir)
				r := res
				r.Method = pluginsdk.StorageMoveMethodRename
				if rmErr := m.removeMoveSource(plan.realSrc, false); rmErr != nil {
					r.Status = pluginsdk.StorageMoveStatusSourceRemaining
					r.SourceRemaining = true
					r.Error = sanitizeBridgeErrorText(fmt.Sprintf("目标已落位，但删除源文件失败: %v", rmErr))
				} else {
					r.Status = pluginsdk.StorageMoveStatusMoved
				}
				sameFSResult = &r
				return
			}
			if errors.Is(linkErr, os.ErrExist) {
				r := res
				if onConflict == pluginsdk.StorageMoveConflictSkip {
					r.Status = pluginsdk.StorageMoveStatusSkipped
				} else {
					r.Status = pluginsdk.StorageMoveStatusConflict
					r.Error = errStorageMoveTargetExists.Error()
				}
				sameFSResult = &r
				return
			}
			if isEXDEV(linkErr) {
				needCrossDevice = true
				return
			}
			if !isHardLinkUnsupported(linkErr) {
				r := res
				r.Status = pluginsdk.StorageMoveStatusError
				r.Error = sanitizeBridgeErrorText(linkErr.Error())
				sameFSResult = &r
				return
			}
		}

		// 目录移动或不支持硬链接的文件系统：锁内已确认目标不存在，执行 rename
		renErr := os.Rename(plan.realSrc, plan.finalDest)
		if renErr == nil {
			syncDirBestEffort(plan.targetDir)
			r := res
			r.Status = pluginsdk.StorageMoveStatusMoved
			r.Method = pluginsdk.StorageMoveMethodRename
			sameFSResult = &r
			return
		}
		if isEXDEV(renErr) {
			needCrossDevice = true
			return
		}
		r := res
		r.Status = pluginsdk.StorageMoveStatusError
		r.Error = sanitizeBridgeErrorText(renErr.Error())
		sameFSResult = &r
	}()

	if sameFSResult != nil {
		return *sameFSResult
	}
	if !needCrossDevice {
		res.Status = pluginsdk.StorageMoveStatusError
		res.Error = "未知移动状态"
		return res
	}

	// 阶段 2：跨文件系统（EXDEV）流式复制 + SHA-256 校验 + 防覆盖原子落位 + 删源
	var crossRes pluginsdk.StorageMoveItemResult
	if plan.srcInfo.IsDir() {
		crossRes = m.executeCrossDeviceDirMove(ctx, plan, allowedRoots)
	} else {
		crossRes = m.executeCrossDeviceFileMove(ctx, plan)
	}
	if crossRes.Status == pluginsdk.StorageMoveStatusConflict && onConflict == pluginsdk.StorageMoveConflictSkip {
		crossRes.Status = pluginsdk.StorageMoveStatusSkipped
		crossRes.Error = ""
	}
	return crossRes
}

func summarizeMoveSourcesForAudit(items []pluginsdk.StorageMoveItem) []string {
	const maxAuditSources = 10
	n := len(items)
	if n > maxAuditSources {
		n = maxAuditSources
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, sanitizePluginReadText(sanitizeBridgeErrorText(items[i].Path)))
	}
	return out
}

func (m *Manager) handleHostStorageMove(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
	if r.Method != http.MethodPost {
		writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
		return
	}
	var req pluginsdk.StorageMoveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "请求体解析失败: " + sanitizeBridgeErrorText(err.Error())})
		return
	}

	pluginID := mp.getManifest().ID
	rawStorage := strings.ToLower(strings.TrimSpace(req.Storage))
	if rawStorage != "" && rawStorage != "local" {
		m.logHost("WARN", "plugin:"+pluginID, "拒绝不支持的 storage:move 存储类型", map[string]any{
			"plugin_id": pluginID,
			"action":    "move_storage",
			"storage":   sanitizeBridgeErrorText(rawStorage),
			"dry_run":   req.DryRun,
			"result":    "rejected_bad_request",
		})
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
			Success: false,
			Message: "首版 storage:move 仅支持本地存储 local",
		})
		return
	}

	onConflict := strings.ToLower(strings.TrimSpace(req.OnConflict))
	if onConflict == "" {
		onConflict = pluginsdk.StorageMoveConflictError
	}
	if onConflict != pluginsdk.StorageMoveConflictError && onConflict != pluginsdk.StorageMoveConflictSkip {
		m.logHost("WARN", "plugin:"+pluginID, "拒绝非法的 storage:move 冲突策略", map[string]any{
			"plugin_id":   pluginID,
			"action":      "move_storage",
			"on_conflict": sanitizeBridgeErrorText(onConflict),
			"dry_run":     req.DryRun,
			"result":      "rejected_bad_request",
		})
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
			Success: false,
			Message: "on_conflict 仅支持 error 或 skip",
		})
		return
	}

	if len(req.Items) == 0 {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
			Success: false,
			Message: "items 不能为空",
		})
		return
	}
	if len(req.Items) > MaxStorageMoveItems {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
			Success: false,
			Message: fmt.Sprintf("单次移动条目数不能超过 %d", MaxStorageMoveItems),
		})
		return
	}

	realTargetDir, allowedRoots, preservedDirs, plans, err := m.buildStorageMovePlans(r.Context(), req)
	if err != nil {
		cleanErr := sanitizePluginReadText(sanitizeBridgeErrorText(err.Error()))
		m.logHost("WARN", "plugin:"+pluginID, "安全拦截插件存储移动请求", map[string]any{
			"plugin_id":             pluginID,
			"action":                "move_storage",
			"storage":               "local",
			"dry_run":               req.DryRun,
			"on_conflict":           onConflict,
			"cleanup_empty_parents": req.CleanupEmptyParents,
			"cleaned_empty_dirs":    0,
			"target_path":           sanitizePluginReadText(sanitizeBridgeErrorText(req.TargetPath)),
			"source_count":          len(req.Items),
			"sources":               summarizeMoveSourcesForAudit(req.Items),
			"result":                "blocked",
			"error":                 cleanErr,
		})
		switch {
		case errors.Is(err, errStorageMoveBadRequest):
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: cleanErr})
		case errors.Is(err, ErrStorageNotFound):
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: cleanErr})
		case errors.Is(err, ErrStoragePolicyDenied):
			writeBridgePolicyDenied(w, cleanErr)
		default:
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: cleanErr})
		}
		return
	}

	resp := pluginsdk.StorageMoveResponse{
		Storage:    "local",
		DryRun:     req.DryRun,
		TargetPath: realTargetDir,
		Items:      make([]pluginsdk.StorageMoveItemResult, 0, len(plans)),
		Total:      len(plans),
	}

	// Dry-Run 模式：返回完整规划与冲突检测结果，绝不对文件系统做任何写删改
	if req.DryRun {
		for _, plan := range plans {
			itemRes := pluginsdk.StorageMoveItemResult{
				SourcePath: plan.realSrc,
				TargetPath: plan.finalDest,
				Method:     pluginsdk.StorageMoveMethodDryRun,
			}
			if plan.conflict {
				if onConflict == pluginsdk.StorageMoveConflictSkip {
					itemRes.Status = pluginsdk.StorageMoveStatusSkipped
					resp.SkippedCount++
				} else {
					itemRes.Status = pluginsdk.StorageMoveStatusConflict
					itemRes.Error = errStorageMoveTargetExists.Error()
					resp.ConflictCount++
				}
			} else {
				itemRes.Status = pluginsdk.StorageMoveStatusPlanned
				resp.PlannedCount++
			}
			resp.Items = append(resp.Items, itemRes)
		}
		resp.Success = resp.ConflictCount == 0 && resp.ErrorCount == 0
		if resp.ConflictCount > 0 {
			resp.Message = fmt.Sprintf("dry-run 检测到 %d 项同名目标冲突（绝不覆盖）", resp.ConflictCount)
		}
		m.logHost("INFO", "plugin:"+pluginID, "插件受控存储移动 dry-run 完成", map[string]any{
			"plugin_id":             pluginID,
			"action":                "move_storage",
			"storage":               "local",
			"dry_run":               true,
			"on_conflict":           onConflict,
			"cleanup_empty_parents": req.CleanupEmptyParents,
			"cleaned_empty_dirs":    0,
			"target_path":           sanitizePluginReadText(realTargetDir),
			"source_count":          len(plans),
			"sources":               summarizeMoveSourcesForAudit(req.Items),
			"planned_count":         resp.PlannedCount,
			"skipped_count":         resp.SkippedCount,
			"conflict_count":        resp.ConflictCount,
			"result":                "dry_run",
		})
		writeBridgeJSON(w, http.StatusOK, resp)
		return
	}

	// 实操前置同名冲突检查：on_conflict=error 时整批 fail-closed 拒绝，零文件系统变动
	if onConflict == pluginsdk.StorageMoveConflictError {
		hasConflict := false
		for _, plan := range plans {
			if plan.conflict {
				hasConflict = true
				break
			}
		}
		if hasConflict {
			for _, plan := range plans {
				itemRes := pluginsdk.StorageMoveItemResult{
					SourcePath: plan.realSrc,
					TargetPath: plan.finalDest,
				}
				if plan.conflict {
					itemRes.Status = pluginsdk.StorageMoveStatusConflict
					itemRes.Error = errStorageMoveTargetExists.Error()
					resp.ConflictCount++
				} else {
					itemRes.Status = pluginsdk.StorageMoveStatusSkipped
					resp.SkippedCount++
				}
				resp.Items = append(resp.Items, itemRes)
			}
			resp.Success = false
			resp.Message = fmt.Sprintf("存在 %d 项同名目标冲突，已按 fail-closed 策略拒绝移动（不覆盖既有目标）", resp.ConflictCount)
			m.logHost("WARN", "plugin:"+pluginID, "插件受控存储移动命中同名冲突（fail-closed 拒绝）", map[string]any{
				"plugin_id":             pluginID,
				"action":                "move_storage",
				"storage":               "local",
				"dry_run":               false,
				"on_conflict":           onConflict,
				"cleanup_empty_parents": req.CleanupEmptyParents,
				"cleaned_empty_dirs":    0,
				"target_path":           sanitizePluginReadText(realTargetDir),
				"source_count":          len(plans),
				"sources":               summarizeMoveSourcesForAudit(req.Items),
				"conflict_count":        resp.ConflictCount,
				"result":                "conflict",
			})
			writeBridgeJSON(w, http.StatusConflict, resp)
			return
		}
	}

	// 仅当至少存在一项非跳过移动任务时，才按需创建目标父目录并做创建后符号链接二次校验
	needCreateTarget := false
	for _, plan := range plans {
		if !plan.conflict {
			needCreateTarget = true
			break
		}
	}
	if needCreateTarget {
		if err := os.MkdirAll(realTargetDir, 0o755); err != nil {
			cleanErr := sanitizeBridgeErrorText(fmt.Sprintf("创建目标目录失败: %v", err))
			m.logHost("WARN", "plugin:"+pluginID, "插件受控存储移动创建目标目录失败", map[string]any{
				"plugin_id":   pluginID,
				"action":      "move_storage",
				"storage":     "local",
				"target_path": sanitizePluginReadText(realTargetDir),
				"result":      "error",
				"error":       cleanErr,
			})
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: cleanErr})
			return
		}
		// 创建后二次校验真实路径仍在白名单内且非敏感目录
		evalAfter, evalErr := filepath.EvalSymlinks(realTargetDir)
		if evalErr != nil || m.isForbiddenStorageMovePath(filepath.Clean(evalAfter)) != nil || !isPathSameOrUnderAnyRoot(filepath.Clean(evalAfter), allowedRoots) {
			writeBridgePolicyDenied(w, "目标目录创建后校验未通过白名单边界")
			return
		}
	}

	for _, plan := range plans {
		if plan.conflict {
			resp.Items = append(resp.Items, pluginsdk.StorageMoveItemResult{
				SourcePath: plan.realSrc,
				TargetPath: plan.finalDest,
				Status:     pluginsdk.StorageMoveStatusSkipped,
			})
			resp.SkippedCount++
			continue
		}
		itemRes := m.executeSingleStorageMove(r.Context(), plan, allowedRoots, onConflict)
		if req.CleanupEmptyParents && itemRes.Status == pluginsdk.StorageMoveStatusMoved && !itemRes.SourceRemaining {
			cleaned, warnings := m.cleanupEmptySourceParents(plan, allowedRoots, preservedDirs)
			itemRes.CleanedEmptyDirs = cleaned
			itemRes.CleanupWarnings = warnings
			resp.CleanedEmptyDirs += cleaned
		}
		switch itemRes.Status {
		case pluginsdk.StorageMoveStatusMoved:
			resp.MovedCount++
		case pluginsdk.StorageMoveStatusSkipped:
			resp.SkippedCount++
		case pluginsdk.StorageMoveStatusConflict:
			resp.ConflictCount++
		case pluginsdk.StorageMoveStatusSourceRemaining:
			resp.SourceRemainingCount++
		default:
			resp.ErrorCount++
		}
		resp.Items = append(resp.Items, itemRes)
	}

	resp.Success = resp.ConflictCount == 0 && resp.SourceRemainingCount == 0 && resp.ErrorCount == 0
	resultTag := "moved"
	logLevel := "INFO"
	switch {
	case resp.SourceRemainingCount > 0:
		resultTag = "source_remaining"
		logLevel = "WARN"
		resp.Message = fmt.Sprintf("部分条目目标已落位但源清理失败（source_remaining=%d）", resp.SourceRemainingCount)
	case resp.ConflictCount > 0:
		resultTag = "conflict"
		logLevel = "WARN"
		resp.Message = fmt.Sprintf("执行期间检测到 %d 项同名目标冲突（拒绝覆盖）", resp.ConflictCount)
	case resp.ErrorCount > 0:
		resultTag = "error"
		logLevel = "WARN"
		resp.Message = fmt.Sprintf("移动失败（error=%d）", resp.ErrorCount)
	}

	m.logHost(logLevel, "plugin:"+pluginID, "插件受控存储移动完成", map[string]any{
		"plugin_id":              pluginID,
		"action":                 "move_storage",
		"storage":                "local",
		"dry_run":                false,
		"on_conflict":            onConflict,
		"cleanup_empty_parents":  req.CleanupEmptyParents,
		"cleaned_empty_dirs":     resp.CleanedEmptyDirs,
		"target_path":            sanitizePluginReadText(realTargetDir),
		"source_count":           len(plans),
		"sources":                summarizeMoveSourcesForAudit(req.Items),
		"moved_count":            resp.MovedCount,
		"skipped_count":          resp.SkippedCount,
		"conflict_count":         resp.ConflictCount,
		"source_remaining_count": resp.SourceRemainingCount,
		"error_count":            resp.ErrorCount,
		"result":                 resultTag,
	})

	if onConflict == pluginsdk.StorageMoveConflictError && resp.ConflictCount > 0 && resp.MovedCount == 0 && resp.SourceRemainingCount == 0 {
		writeBridgeJSON(w, http.StatusConflict, resp)
		return
	}
	writeBridgeJSON(w, http.StatusOK, resp)
}
