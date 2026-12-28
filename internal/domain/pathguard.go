package domain

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HTTP 状态码语义常量（保持 L0 零 net/http 导入依赖）。
const (
	PathStatusOK          = 0
	PathStatusBadRequest  = 400
	PathStatusForbidden   = 403
	PathStatusNotFound    = 404
)

var (
	blockedSystemPrefixes = []string{
		"/etc", "/private/etc", "/proc", "/sys", "/dev", "/boot",
		"/sbin", "/usr/sbin", "/usr/bin", "/bin", "/lib", "/lib64",
		"/var/run", "/run", "/var/log", "/var/lib", "/root", "/app",
		"/config",
	}
	// hardBlockedSystemPrefixes 定义下载器 save_path 永不豁免的核心系统目录，
	// 即使配置或下载器快照中存在异常条目也绝不允许放行。
	hardBlockedSystemPrefixes = []string{
		"/etc", "/private/etc", "/proc", "/sys", "/dev", "/boot",
		"/sbin", "/usr/sbin", "/usr/bin", "/bin", "/lib", "/lib64",
		"/root",
	}
	blockedPathSegments = map[string]bool{
		".ssh": true, ".gnupg": true, ".aws": true, ".kube": true, ".git": true,
	}
	blockedFileNames = map[string]bool{
		"user.db": true, "user.db-wal": true, "user.db-shm": true,
		"app.env": true, ".env": true, ".initial_admin_password": true,
		".htpasswd": true, ".netrc": true, "passwd": true, "shadow": true,
		"sudoers": true, "id_rsa": true, "id_ed25519": true, "id_ecdsa": true,
		"authorized_keys": true, "known_hosts": true, "credentials": true,
	}
)

// PathGuardOptions 配置本地路径安全校验的动态保护目录、保护文件与豁免子目录（如默认 STRM 子目录）。
type PathGuardOptions struct {
	AllowRootList   bool
	MustExist       bool
	ProtectedDirs   []string
	ProtectedFiles  []string
	AllowedSubtrees []string
}

// HasDotDotSegment 检查原始路径是否包含 ".." 穿越段（兼容正反斜杠）。
func HasDotDotSegment(raw string) bool {
	if !strings.Contains(raw, "..") {
		return false
	}
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == '/' || raw[i] == '\\' {
			if i-start == 2 && raw[start] == '.' && raw[start+1] == '.' {
				return true
			}
			start = i + 1
		}
	}
	return false
}

const (
	maxSymlinkEvalHops        = 40
	maxDirGuardCacheEntries   = 4096
)

func normalizeLowerSlashClean(p string) string {
	return strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
}

func pathSameOrUnderNormalized(candNorm, rootNorm string) bool {
	if rootNorm == "" || rootNorm == "/" || rootNorm == "." {
		return false
	}
	if len(candNorm) < len(rootNorm) || !strings.HasPrefix(candNorm, rootNorm) {
		return false
	}
	return len(candNorm) == len(rootNorm) || candNorm[len(rootNorm)] == '/'
}

func joinCleanChild(dir, name string) string {
	sep := string(os.PathSeparator)
	if dir == sep || strings.HasSuffix(dir, sep) {
		return dir + name
	}
	return dir + sep + name
}

// hasBlockedSegmentOrName 仅基于词法路径段与文件名判断敏感路径（零系统调用、零切片分配）。
func hasBlockedSegmentOrName(clean string) bool {
	if clean == "/" || clean == "." {
		return true
	}
	slashed := filepath.ToSlash(clean)
	start := 0
	for i := 0; i <= len(slashed); i++ {
		if i == len(slashed) || slashed[i] == '/' {
			if i > start {
				seg := slashed[start:i]
				if seg[0] == '.' && blockedPathSegments[strings.ToLower(seg)] {
					return true
				}
			}
			start = i + 1
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	return blockedFileNames[base] ||
		strings.HasSuffix(base, ".db") ||
		strings.HasSuffix(base, ".sqlite") ||
		strings.HasSuffix(base, ".sqlite3") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key")
}

func matchesBlockedSystemPrefixNormalized(candNorm string) bool {
	for _, pref := range blockedSystemPrefixes {
		if pathSameOrUnderNormalized(candNorm, pref) {
			return true
		}
	}
	return false
}

func appendNormalizedVariants(dst []string, rawPaths []string) []string {
	if len(rawPaths) == 0 {
		return dst
	}
	seen := make(map[string]struct{}, len(rawPaths)*2)
	for _, existing := range dst {
		seen[existing] = struct{}{}
	}
	for _, raw := range rawPaths {
		for _, v := range NormalizePathVariants(raw) {
			norm := normalizeLowerSlashClean(v)
			if norm == "" || norm == "/" || norm == "." {
				continue
			}
			if _, ok := seen[norm]; ok {
				continue
			}
			seen[norm] = struct{}{}
			dst = append(dst, norm)
		}
	}
	return dst
}

// CompiledPathGuard 预编译 PathGuardOptions 中稳定不变的保护目录、保护文件与豁免子树规范路径。
// 适合在单次请求作用域内对大量路径/目录项复用，避免重复展开配置路径与符号链接。
type CompiledPathGuard struct {
	allowRootList   bool
	mustExist       bool
	protectedDirs   []string
	protectedFiles  []string
	allowedSubtrees []string
}

// CompilePathGuard 一次性规范化配置中的保护路径与豁免子树，生成只读预编译护栏。
func CompilePathGuard(opts PathGuardOptions) *CompiledPathGuard {
	return &CompiledPathGuard{
		allowRootList:   opts.AllowRootList,
		mustExist:       opts.MustExist,
		protectedDirs:   appendNormalizedVariants(nil, opts.ProtectedDirs),
		protectedFiles:  appendNormalizedVariants(nil, opts.ProtectedFiles),
		allowedSubtrees: appendNormalizedVariants(nil, opts.AllowedSubtrees),
	}
}

// WithOptions 返回共享预编译规则但覆盖 AllowRootList / MustExist 标志的轻量副本。
func (g *CompiledPathGuard) WithOptions(allowRootList, mustExist bool) *CompiledPathGuard {
	if g == nil {
		return &CompiledPathGuard{allowRootList: allowRootList, mustExist: mustExist}
	}
	cp := *g
	cp.allowRootList = allowRootList
	cp.mustExist = mustExist
	return &cp
}

func (g *CompiledPathGuard) isWithinAllowedNormalized(candNorms ...string) bool {
	if g == nil || len(g.allowedSubtrees) == 0 || len(candNorms) == 0 {
		return false
	}
	// 所有候选变体（含符号链接目标）均必须落在允许豁免的子树之内
	for _, cand := range candNorms {
		matched := false
		for _, allow := range g.allowedSubtrees {
			if pathSameOrUnderNormalized(cand, allow) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (g *CompiledPathGuard) isSingleNormBlocked(candNorm string) bool {
	if matchesBlockedSystemPrefixNormalized(candNorm) {
		return true
	}
	if g == nil {
		return false
	}
	for _, dir := range g.protectedDirs {
		if pathSameOrUnderNormalized(candNorm, dir) {
			return true
		}
	}
	for _, f := range g.protectedFiles {
		if pathSameOrUnderNormalized(candNorm, f) {
			return true
		}
	}
	return false
}

func (g *CompiledPathGuard) isBlockedByRulesNormalized(candA, candB string) bool {
	if candB != "" && candB != candA {
		if g.isWithinAllowedNormalized(candA, candB) {
			return false
		}
		return g.isSingleNormBlocked(candA) || g.isSingleNormBlocked(candB)
	}
	if g.isWithinAllowedNormalized(candA) {
		return false
	}
	return g.isSingleNormBlocked(candA)
}

func (g *CompiledPathGuard) isBlockedByRules(cleanPath, realPath string) bool {
	absClean := cleanPath
	if !filepath.IsAbs(absClean) {
		if abs, err := filepath.Abs(cleanPath); err == nil {
			absClean = filepath.Clean(abs)
		}
	}
	candA := normalizeLowerSlashClean(absClean)
	candB := ""
	if realPath != "" && realPath != absClean {
		candB = normalizeLowerSlashClean(realPath)
	}
	return g.isBlockedByRulesNormalized(candA, candB)
}

// ValidateSafeLocalPath 使用预编译规则校验本地路径，对同一路径仅执行一次符号链接展开。
func (g *CompiledPathGuard) ValidateSafeLocalPath(rawPath string) (string, int, string) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		if g != nil && g.allowRootList {
			return "/", PathStatusOK, ""
		}
		return "", PathStatusBadRequest, "缺少有效路径"
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", PathStatusBadRequest, "非法路径"
	}
	if HasDotDotSegment(trimmed) {
		return "", PathStatusForbidden, "非法路径：禁止路径穿越"
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return "", PathStatusBadRequest, "仅支持绝对路径"
	}
	if clean == "/" {
		if g != nil && g.allowRootList {
			return "/", PathStatusOK, ""
		}
		return "", PathStatusBadRequest, "禁止对根目录执行写删改操作"
	}
	if hasBlockedSegmentOrName(clean) {
		return "", PathStatusForbidden, "禁止访问或操作敏感路径"
	}
	realTarget, err := EvalNearestExistingSymlinks(clean)
	if err != nil {
		return "", PathStatusForbidden, "禁止访问或操作敏感路径"
	}
	realTarget = filepath.Clean(realTarget)
	if realTarget == "/" && (g == nil || !g.allowRootList) {
		return "", PathStatusForbidden, "禁止通过符号链接操作根目录"
	}
	if g.isBlockedByRules(clean, realTarget) {
		return "", PathStatusForbidden, "禁止访问或操作敏感路径"
	}
	if g != nil && g.mustExist {
		if _, lerr := os.Lstat(clean); lerr != nil {
			if os.IsNotExist(lerr) {
				return "", PathStatusNotFound, "路径不存在"
			}
			return "", PathStatusForbidden, "无法访问目标路径"
		}
	}
	if realTarget != "/" && hasBlockedSegmentOrName(realTarget) {
		return "", PathStatusForbidden, "禁止通过符号链接操作敏感路径"
	}
	return clean, PathStatusOK, ""
}

type cachedRealDir struct {
	realPath string
	info     os.FileInfo
	hops     int
}

type cachedSymlinkOutcome struct {
	realTarget     string
	realTargetNorm string
	targetInfo     os.FileInfo
	evalErr        error
	targetBlocked  bool
}

// LocalDirPathGuard 为单次目录列表请求提供作用域内的路径安全校验与软链接目标解析上下文。
// 仅限单次请求生命周期内使用，严禁跨请求复用，以避免过期缓存或跨请求 TOCTOU 风险。
type LocalDirPathGuard struct {
	guard         *CompiledPathGuard
	parentClean   string
	parentReal    string
	parentHops    int
	parentRealErr error
	parentReady   bool
	dirRealCache  map[string]cachedRealDir
	firstHopCache map[string]cachedSymlinkOutcome
}

// NewLocalDirPathGuard 基于预编译护栏为单个已校验目录构造单次请求作用域的子项软链接校验器。
func (g *CompiledPathGuard) NewLocalDirPathGuard(parentDir string) *LocalDirPathGuard {
	return &LocalDirPathGuard{
		guard:       g.WithOptions(false, true),
		parentClean: filepath.Clean(parentDir),
	}
}

func (d *LocalDirPathGuard) ensureParentResolved() error {
	if d.parentReady {
		return d.parentRealErr
	}
	d.parentReady = true
	d.dirRealCache = make(map[string]cachedRealDir, 16)
	d.firstHopCache = make(map[string]cachedSymlinkOutcome, 16)
	realParent, info, hops, err := d.evalPathWithInfo(d.parentClean, 0)
	if err != nil {
		d.parentRealErr = err
		return err
	}
	d.parentReal = filepath.Clean(realParent)
	d.parentHops = hops
	if info != nil && info.IsDir() {
		d.cacheDir(d.parentReal, cachedRealDir{realPath: d.parentReal, info: info, hops: 0})
		if d.parentClean != d.parentReal {
			d.cacheDir(d.parentClean, cachedRealDir{realPath: d.parentReal, info: info, hops: hops})
		}
	}
	return nil
}

func (d *LocalDirPathGuard) cacheDir(key string, val cachedRealDir) {
	if len(d.dirRealCache) >= maxDirGuardCacheEntries {
		return
	}
	d.dirRealCache[key] = val
}

func (d *LocalDirPathGuard) lookupLongestCachedDir(cleanAbs string) (prefix string, entry cachedRealDir, ok bool) {
	if len(d.dirRealCache) == 0 {
		return "", cachedRealDir{}, false
	}
	cur := cleanAbs
	for {
		if e, hit := d.dirRealCache[cur]; hit {
			return cur, e, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", cachedRealDir{}, false
		}
		cur = parent
	}
}

func (d *LocalDirPathGuard) evalPathWithInfo(startPath string, initHops int) (string, os.FileInfo, int, error) {
	curPath := filepath.Clean(startPath)
	hops := initHops
	sep := string(os.PathSeparator)

	for {
		if curPath == sep {
			if e, hit := d.dirRealCache[sep]; hit {
				return sep, e.info, hops, nil
			}
			st, err := os.Lstat(sep)
			if err != nil {
				return "", nil, hops, err
			}
			d.cacheDir(sep, cachedRealDir{realPath: sep, info: st, hops: 0})
			return sep, st, hops, nil
		}

		// 若完整路径直接命中目录缓存且跳数合法，直接返回
		if e, hit := d.dirRealCache[curPath]; hit {
			if hops+e.hops > maxSymlinkEvalHops {
				return "", nil, hops + e.hops, fmt.Errorf("符号链接层级过深或存在循环: %s", startPath)
			}
			return e.realPath, e.info, hops + e.hops, nil
		}

		resolved := filepath.VolumeName(curPath) + sep
		restPath := strings.TrimPrefix(curPath, resolved)
		var lastInfo os.FileInfo

		// 最长已解析目录前缀复用，避免对公共父目录（如 /var -> /private/var 或共享媒体目录）重复逐段 Lstat
		if prefix, cached, hit := d.lookupLongestCachedDir(curPath); hit && prefix != sep {
			if hops+cached.hops > maxSymlinkEvalHops {
				return "", nil, hops + cached.hops, fmt.Errorf("符号链接层级过深或存在循环: %s", startPath)
			}
			resolved = cached.realPath
			lastInfo = cached.info
			hops += cached.hops
			restPath = strings.TrimPrefix(curPath, prefix)
			restPath = strings.TrimPrefix(restPath, sep)
		}

		if restPath == "" {
			return filepath.Clean(resolved), lastInfo, hops, nil
		}

		rawSegs := strings.Split(restPath, sep)
		restarted := false
		for i, seg := range rawSegs {
			if seg == "" || seg == "." {
				continue
			}
			next := joinCleanChild(resolved, seg)
			info, err := os.Lstat(next)
			if err != nil {
				if os.IsNotExist(err) {
					tail := make([]string, 0, 1+len(rawSegs)-i)
					tail = append(tail, resolved)
					for _, rem := range rawSegs[i:] {
						if rem != "" && rem != "." {
							tail = append(tail, rem)
						}
					}
					return filepath.Clean(filepath.Join(tail...)), nil, hops, nil
				}
				return "", nil, hops, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > maxSymlinkEvalHops {
					return "", nil, hops, fmt.Errorf("符号链接层级过深或存在循环: %s", startPath)
				}
				target, rerr := os.Readlink(next)
				if rerr != nil {
					return "", nil, hops, rerr
				}
				var baseTarget string
				if filepath.IsAbs(target) {
					baseTarget = filepath.Clean(target)
				} else {
					baseTarget = filepath.Clean(filepath.Join(resolved, target))
				}
				if i+1 < len(rawSegs) {
					parts := make([]string, 0, 1+len(rawSegs)-(i+1))
					parts = append(parts, baseTarget)
					for _, rem := range rawSegs[i+1:] {
						if rem != "" && rem != "." {
							parts = append(parts, rem)
						}
					}
					curPath = filepath.Clean(filepath.Join(parts...))
				} else {
					curPath = baseTarget
				}
				restarted = true
				break
			}
			resolved = next
			lastInfo = info
			if info.IsDir() {
				d.cacheDir(resolved, cachedRealDir{realPath: resolved, info: info, hops: 0})
			}
		}
		if !restarted {
			cleanResolved := filepath.Clean(resolved)
			if lastInfo != nil && lastInfo.IsDir() && startPath != cleanResolved {
				d.cacheDir(filepath.Clean(startPath), cachedRealDir{
					realPath: cleanResolved,
					info:     lastInfo,
					hops:     hops - initHops,
				})
			}
			return cleanResolved, lastInfo, hops, nil
		}
	}
}

func (d *LocalDirPathGuard) resolveTargetWithDirCache(firstHop string, initHops int) (string, os.FileInfo, int, error) {
	curPath := filepath.Clean(firstHop)
	hops := initHops
	sep := string(os.PathSeparator)
	requireDir := false

	for {
		if curPath == sep {
			return d.evalPathWithInfo(sep, hops)
		}
		dir := filepath.Dir(curPath)
		base := filepath.Base(curPath)
		if dir == curPath || base == "" || base == "." || base == sep {
			return d.evalPathWithInfo(curPath, hops)
		}

		// 优先复用父目录真实路径缓存，使同一目标目录下的大量不同文件软链接各自仅需 1 次 Lstat
		realDir, dirInfo, dirHops, derr := d.evalPathWithInfo(dir, hops)
		if derr != nil {
			return "", nil, dirHops, derr
		}
		candidate := joinCleanChild(realDir, base)
		if dirInfo == nil {
			// 父目录本身不存在（悬空软链），直接返回展开后的悬空路径用于敏感路径校验
			return filepath.Clean(candidate), nil, dirHops, nil
		}
		if !dirInfo.IsDir() {
			// 父路径是普通文件而非目录，由 OS 返回真实 ENOTDIR 并 Fail-Closed
			_, lerr := os.Lstat(candidate)
			if lerr == nil {
				return "", nil, dirHops, fmt.Errorf("父路径不是目录: %s", realDir)
			}
			return "", nil, dirHops, lerr
		}

		st, lerr := os.Lstat(candidate)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				return filepath.Clean(candidate), nil, dirHops, nil
			}
			return "", nil, dirHops, lerr
		}
		if st.Mode()&os.ModeSymlink == 0 {
			cleanCandidate := filepath.Clean(candidate)
			if st.IsDir() {
				d.cacheDir(cleanCandidate, cachedRealDir{realPath: cleanCandidate, info: st, hops: 0})
				if curPath != cleanCandidate {
					d.cacheDir(curPath, cachedRealDir{realPath: cleanCandidate, info: st, hops: dirHops - hops})
				}
			} else if requireDir {
				// 链式软链接中途含尾部目录斜杠，但最终目标是普通文件（POSIX ENOTDIR），判为断链
				return cleanCandidate, nil, dirHops, nil
			}
			return cleanCandidate, st, dirHops, nil
		}

		// 多级链式软链接：沿 os.Readlink 继续展开下一跳，严格计入跳数上限
		hops = dirHops + 1
		if hops > maxSymlinkEvalHops {
			return "", nil, hops, fmt.Errorf("符号链接层级过深或存在循环: %s", firstHop)
		}
		nextTarget, rerr := os.Readlink(candidate)
		if rerr != nil {
			return "", nil, hops, rerr
		}
		if nextTarget == "" {
			return "", nil, hops, fmt.Errorf("符号链接目标为空: %s", candidate)
		}
		if len(nextTarget) > 1 && strings.HasSuffix(nextTarget, sep) {
			requireDir = true
		}
		if filepath.IsAbs(nextTarget) {
			curPath = filepath.Clean(nextTarget)
		} else {
			curPath = filepath.Clean(filepath.Join(realDir, nextTarget))
		}
	}
}

// InspectSymlinkEntry 在单次目录列表请求内安全解析并校验单个符号链接条目。
// 返回 (目标 FileInfo, true) 表示该软链接本身及真实目标均通过完整安全校验且目标有效存在；
// 返回 (nil, false) 表示该软链接为断链、循环链接、指向敏感/受保护路径或越界逃逸，调用方应标记 broken_symlink 并回退链接自身元数据。
func (d *LocalDirPathGuard) InspectSymlinkEntry(entryPath string) (os.FileInfo, bool) {
	if d == nil || d.guard == nil {
		return nil, false
	}
	trimmed := strings.TrimSpace(entryPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || HasDotDotSegment(trimmed) {
		return nil, false
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) || clean == "/" {
		return nil, false
	}
	if hasBlockedSegmentOrName(clean) {
		return nil, false
	}
	if err := d.ensureParentResolved(); err != nil {
		return nil, false
	}
	linkTarget, rerr := os.Readlink(clean)
	if rerr != nil || linkTarget == "" {
		return nil, false
	}
	sep := string(os.PathSeparator)
	requireDir := len(linkTarget) > 1 && strings.HasSuffix(linkTarget, sep)

	var firstHop string
	if filepath.IsAbs(linkTarget) {
		firstHop = filepath.Clean(linkTarget)
	} else {
		baseParent := d.parentReal
		if entryDir := filepath.Dir(clean); entryDir != d.parentClean {
			realDir, _, _, derr := d.evalPathWithInfo(entryDir, 0)
			if derr != nil {
				return nil, false
			}
			baseParent = filepath.Clean(realDir)
		}
		firstHop = filepath.Clean(filepath.Join(baseParent, linkTarget))
	}

	outcome, hit := d.firstHopCache[firstHop]
	if !hit {
		realTarget, info, _, evalErr := d.resolveTargetWithDirCache(firstHop, 1+d.parentHops)
		realTargetNorm := ""
		if evalErr == nil {
			realTarget = filepath.Clean(realTarget)
			realTargetNorm = strings.ToLower(filepath.ToSlash(realTarget))
		}
		targetBlocked := evalErr != nil ||
			(realTarget == "/" && !d.guard.allowRootList) ||
			(realTarget != "/" && hasBlockedSegmentOrName(realTarget)) ||
			(len(d.guard.allowedSubtrees) == 0 && d.guard.isSingleNormBlocked(realTargetNorm))
		outcome = cachedSymlinkOutcome{
			realTarget:     realTarget,
			realTargetNorm: realTargetNorm,
			targetInfo:     info,
			evalErr:        evalErr,
			targetBlocked:  targetBlocked,
		}
		if len(d.firstHopCache) < maxDirGuardCacheEntries {
			d.firstHopCache[firstHop] = outcome
		}
	}

	if outcome.evalErr != nil || outcome.targetBlocked {
		return nil, false
	}
	cleanNorm := strings.ToLower(filepath.ToSlash(clean))
	if len(d.guard.allowedSubtrees) == 0 {
		// targetBlocked 已确认 outcome.realTargetNorm 未命中任何系统/保护规则，仅需校核当前软链接自身路径
		if d.guard.isSingleNormBlocked(cleanNorm) {
			return nil, false
		}
	} else if d.guard.isBlockedByRulesNormalized(cleanNorm, outcome.realTargetNorm) {
		return nil, false
	}
	if outcome.targetInfo == nil {
		return nil, false
	}
	if requireDir && !outcome.targetInfo.IsDir() {
		return nil, false
	}
	return outcome.targetInfo, true
}

// EvalNearestExistingSymlinks 解析路径或其最近已存在祖先目录的符号链接真实路径。
// 遇到悬空符号链接（dangling symlink，指向不存在的目标文件或目录）时，仍沿 os.Readlink 逐跳展开真实目标并拼接剩余后缀；
// 遇到符号链接循环或不可解析错误时 Fail-Closed 返回 error。
func EvalNearestExistingSymlinks(clean string) (string, error) {
	trimmed := strings.TrimSpace(clean)
	if trimmed == "" {
		return "", nil
	}
	curPath := filepath.Clean(trimmed)
	if !filepath.IsAbs(curPath) {
		if resolved, err := filepath.EvalSymlinks(curPath); err == nil {
			return filepath.Clean(resolved), nil
		}
		absPath, err := filepath.Abs(curPath)
		if err != nil {
			return "", err
		}
		curPath = filepath.Clean(absPath)
	}

	hops := 0
	for {
		vol := filepath.VolumeName(curPath)
		rest := strings.TrimPrefix(curPath, vol)
		sep := string(os.PathSeparator)
		prefix := vol + sep
		rawSegs := strings.Split(strings.TrimPrefix(rest, sep), sep)
		segs := make([]string, 0, len(rawSegs))
		for _, s := range rawSegs {
			if s != "" && s != "." {
				segs = append(segs, s)
			}
		}

		resolved := prefix
		restarted := false
		for i, seg := range segs {
			next := filepath.Join(resolved, seg)
			info, err := os.Lstat(next)
			if err != nil {
				if os.IsNotExist(err) {
					tail := append([]string{resolved}, segs[i:]...)
					return filepath.Clean(filepath.Join(tail...)), nil
				}
				return "", err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > maxSymlinkEvalHops {
					return "", fmt.Errorf("符号链接层级过深或存在循环: %s", clean)
				}
				target, rerr := os.Readlink(next)
				if rerr != nil {
					return "", rerr
				}
				var baseTarget string
				if filepath.IsAbs(target) {
					baseTarget = filepath.Clean(target)
				} else {
					baseTarget = filepath.Clean(filepath.Join(resolved, target))
				}
				if i+1 < len(segs) {
					parts := append([]string{baseTarget}, segs[i+1:]...)
					curPath = filepath.Clean(filepath.Join(parts...))
				} else {
					curPath = baseTarget
				}
				restarted = true
				break
			}
			resolved = next
		}
		if !restarted {
			return filepath.Clean(resolved), nil
		}
	}
}

func normalizePathVariantsStrict(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		absPath = filepath.Clean(trimmed)
	}
	absClean := filepath.Clean(absPath)
	out := []string{absClean}
	realPath, rerr := EvalNearestExistingSymlinks(absClean)
	if rerr != nil {
		return out, rerr
	}
	realClean := filepath.Clean(realPath)
	if realClean != "" && realClean != absClean {
		out = append(out, realClean)
	}
	return out, nil
}

// NormalizePathVariants 返回目标路径的绝对 Clean 形式与符号链接解析后的真实路径变体。
func NormalizePathVariants(raw string) []string {
	out, _ := normalizePathVariantsStrict(raw)
	return out
}

// PathSameOrUnder 判断 candidate 是否等于 root 或位于 root 子目录内（大小写不敏感、规范化斜杠）。
func PathSameOrUnder(candidate, root string) bool {
	c := strings.ToLower(filepath.ToSlash(filepath.Clean(candidate)))
	p := strings.ToLower(filepath.ToSlash(filepath.Clean(root)))
	if p == "" || p == "/" || p == "." {
		return false
	}
	return c == p || strings.HasPrefix(c, p+"/")
}

func isWithinAllowedSubtrees(candVariants []string, allowedSubtrees []string) bool {
	if len(allowedSubtrees) == 0 || len(candVariants) == 0 {
		return false
	}
	var allowedVariants []string
	for _, sub := range allowedSubtrees {
		allowedVariants = append(allowedVariants, NormalizePathVariants(sub)...)
	}
	if len(allowedVariants) == 0 {
		return false
	}
	// 所有候选变体（含符号链接目标）均必须落在允许豁免的子树之内，且不得命中敏感文件名或隐藏凭证段
	for _, cand := range candVariants {
		matched := false
		for _, allow := range allowedVariants {
			if PathSameOrUnder(cand, allow) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// IsBlockedSensitivePath 判断目标路径是否命中系统敏感目录、敏感文件名或动态配置的 ConfigDir / DB 文件。
func IsBlockedSensitivePath(p string, opts PathGuardOptions) bool {
	clean := filepath.Clean(p)
	if hasBlockedSegmentOrName(clean) {
		return true
	}
	absClean := clean
	if !filepath.IsAbs(absClean) {
		if abs, err := filepath.Abs(clean); err == nil {
			absClean = filepath.Clean(abs)
		}
	}
	realTarget, verr := EvalNearestExistingSymlinks(absClean)
	if verr != nil {
		return true
	}
	return CompilePathGuard(opts).isBlockedByRules(absClean, filepath.Clean(realTarget))
}

// IsProtectedOrAncestorPath 判断目标路径本身或其子树是否包含任何系统敏感目录、ConfigDir 或数据库文件。
func IsProtectedOrAncestorPath(rawPath string, opts PathGuardOptions) bool {
	clean := filepath.Clean(rawPath)
	if clean == "/" || clean == "." {
		return true
	}
	if IsBlockedSensitivePath(clean, opts) {
		return true
	}
	candVariants, verr := normalizePathVariantsStrict(clean)
	if verr != nil {
		return true
	}
	if isWithinAllowedSubtrees(candVariants, opts.AllowedSubtrees) {
		return false
	}
	protected := make([]string, 0, len(blockedSystemPrefixes)+len(opts.ProtectedDirs)+len(opts.ProtectedFiles))
	protected = append(protected, blockedSystemPrefixes...)
	for _, d := range opts.ProtectedDirs {
		protected = append(protected, NormalizePathVariants(d)...)
	}
	for _, f := range opts.ProtectedFiles {
		protected = append(protected, NormalizePathVariants(f)...)
	}
	for _, cand := range candVariants {
		for _, prot := range protected {
			if PathSameOrUnder(cand, prot) || PathSameOrUnder(prot, cand) {
				return true
			}
		}
	}
	return false
}

// ValidateSafeLocalPath 校验本地路径：必须是绝对路径、无 NUL/.. 路径穿越、不命中敏感目录（含符号链接真实目标）。
func ValidateSafeLocalPath(rawPath string, opts PathGuardOptions) (string, int, string) {
	return CompilePathGuard(opts).ValidateSafeLocalPath(rawPath)
}

// ValidatePathStrictlyUnderRoots 校验 targetPath 为合法绝对路径（不含 ..），且（解析符号链接后）严格位于至少一个允许根目录的子路径下（不等于根目录本身）。
func ValidatePathStrictlyUnderRoots(targetPath string, allowedRoots ...string) (string, error) {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("目标路径为空或包含非法字符")
	}
	if HasDotDotSegment(trimmed) {
		return "", errors.New("目标路径禁止包含路径穿越段(..)")
	}
	cleanTarget := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleanTarget) {
		return "", errors.New("目标路径必须为绝对路径")
	}
	realTarget, err := EvalNearestExistingSymlinks(cleanTarget)
	if err != nil {
		return "", fmt.Errorf("解析目标路径符号链接失败: %w", err)
	}
	realTarget = filepath.Clean(realTarget)

	matched := false
	for _, rawRoot := range allowedRoots {
		rTrim := strings.TrimSpace(rawRoot)
		if rTrim == "" || HasDotDotSegment(rTrim) {
			continue
		}
		cleanRoot := filepath.Clean(rTrim)
		if !filepath.IsAbs(cleanRoot) || cleanRoot == "/" {
			continue
		}
		realRoot, rerr := EvalNearestExistingSymlinks(cleanRoot)
		if rerr != nil {
			continue
		}
		realRoot = filepath.Clean(realRoot)

		// 必须严格位于根目录内部（不等于根目录自身）
		if isStrictlyUnder(cleanTarget, cleanRoot) && isStrictlyUnder(realTarget, realRoot) {
			matched = true
			break
		}
	}
	if !matched {
		return "", fmt.Errorf("目标路径 %s 不在允许的根目录范围内", cleanTarget)
	}
	return cleanTarget, nil
}

func isStrictlyUnder(child, root string) bool {
	c := strings.ToLower(filepath.ToSlash(filepath.Clean(child)))
	r := strings.ToLower(filepath.ToSlash(filepath.Clean(root)))
	if r == "" || r == "/" || r == "." {
		return false
	}
	return c != r && strings.HasPrefix(c, r+"/")
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isRootOrDriveRoot(clean string) bool {
	if clean == "" || clean == "/" || clean == "." {
		return true
	}
	if filepath.Dir(clean) == clean {
		return true
	}
	// 兼容 POSIX 下传入类似 "C:\" 或 "C:/" 的 Windows 盘符根
	slashed := filepath.ToSlash(clean)
	if len(slashed) == 2 && ((slashed[0] >= 'A' && slashed[0] <= 'Z') || (slashed[0] >= 'a' && slashed[0] <= 'z')) && slashed[1] == ':' {
		return true
	}
	if len(slashed) == 3 && ((slashed[0] >= 'A' && slashed[0] <= 'Z') || (slashed[0] >= 'a' && slashed[0] <= 'z')) && slashed[1] == ':' && slashed[2] == '/' {
		return true
	}
	return false
}

func matchesHardBlockedSystemPrefixNormalized(candNorm string) bool {
	for _, pref := range hardBlockedSystemPrefixes {
		if pathSameOrUnderNormalized(candNorm, pref) {
			return true
		}
	}
	return false
}

// DownloaderHardGuardOptions 定义下载器 save_path 永不豁免的硬安全底线保护目标。
type DownloaderHardGuardOptions struct {
	// ExactBlockedDirs 精确禁止等于该目录本身的路径（如宿主 ConfigDir 本身，
	// 允许白名单命中其下独立下载子目录，但绝不允许 save_path == ConfigDir）。
	ExactBlockedDirs []string
	// BlockedSubtrees 禁止等于或位于其子树下的目录（如 PluginsDir 及其子目录）。
	BlockedSubtrees []string
	// BlockedFiles 禁止等于或位于其下的受保护文件（如 DBSQLitePath 及其 -wal/-shm、app.env、.secret_key）。
	BlockedFiles []string
}

// ValidateDownloaderSavePathLexical 对下载器 save_path 执行基础词法安全校验：
// 空串返回 OK；拒绝控制字符/NUL、.. 路径穿越段、非绝对路径、根目录/盘符根、
// 敏感隐藏路径段（.ssh/.gnupg/.aws/.kube/.git）、敏感文件名以及核心系统目录。
func ValidateDownloaderSavePathLexical(rawPath string) (string, int, string) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", PathStatusOK, ""
	}
	if hasControlChars(trimmed) {
		return "", PathStatusBadRequest, "非法路径：包含控制字符"
	}
	if HasDotDotSegment(trimmed) {
		return "", PathStatusForbidden, "非法路径：禁止路径穿越"
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return "", PathStatusBadRequest, "仅支持绝对路径"
	}
	if isRootOrDriveRoot(clean) {
		return "", PathStatusBadRequest, "禁止将根目录设为 save_path"
	}
	if hasBlockedSegmentOrName(clean) {
		return "", PathStatusForbidden, "禁止访问或操作敏感路径"
	}
	if matchesHardBlockedSystemPrefixNormalized(normalizeLowerSlashClean(clean)) {
		return "", PathStatusForbidden, "禁止将核心系统目录设为 save_path"
	}
	return clean, PathStatusOK, ""
}

// ValidateDownloaderSavePathHardBaseline 对下载器 save_path 执行永不豁免的硬安全底线校验：
// 包含基础词法校验、本地符号链接防逃逸展开、核心系统目录拦截，以及对宿主 ConfigDir 本身、
// PluginsDir 子树与 SQLite DB/敏感配置文件的硬性拦截。
func ValidateDownloaderSavePathHardBaseline(rawPath string, opts DownloaderHardGuardOptions) (string, int, string) {
	clean, status, msg := ValidateDownloaderSavePathLexical(rawPath)
	if status != PathStatusOK || clean == "" {
		return clean, status, msg
	}

	realTarget, err := EvalNearestExistingSymlinks(clean)
	if err != nil {
		return "", PathStatusForbidden, "禁止访问或操作敏感路径"
	}
	realTarget = filepath.Clean(realTarget)
	if isRootOrDriveRoot(realTarget) {
		return "", PathStatusForbidden, "禁止通过符号链接操作根目录"
	}
	if hasBlockedSegmentOrName(realTarget) {
		return "", PathStatusForbidden, "禁止通过符号链接操作敏感路径"
	}

	candNorms := make([]string, 0, 2)
	cleanNorm := normalizeLowerSlashClean(clean)
	candNorms = append(candNorms, cleanNorm)
	realNorm := normalizeLowerSlashClean(realTarget)
	if realNorm != "" && realNorm != cleanNorm {
		candNorms = append(candNorms, realNorm)
	}

	exactBlocked := appendNormalizedVariants(nil, opts.ExactBlockedDirs)
	blockedSubtrees := appendNormalizedVariants(nil, opts.BlockedSubtrees)
	blockedFiles := appendNormalizedVariants(nil, opts.BlockedFiles)

	for _, cand := range candNorms {
		if matchesHardBlockedSystemPrefixNormalized(cand) {
			return "", PathStatusForbidden, "禁止将核心系统目录设为 save_path"
		}
		for _, exact := range exactBlocked {
			if cand == exact {
				return "", PathStatusForbidden, "禁止将宿主配置目录设为 save_path"
			}
		}
		for _, sub := range blockedSubtrees {
			if pathSameOrUnderNormalized(cand, sub) {
				return "", PathStatusForbidden, "禁止将插件目录或受保护子树设为 save_path"
			}
		}
		for _, f := range blockedFiles {
			if pathSameOrUnderNormalized(cand, f) {
				return "", PathStatusForbidden, "禁止将数据库或敏感配置文件设为 save_path"
			}
		}
	}
	return clean, PathStatusOK, ""
}

// MatchDownloaderWhitelistPath 判断已通过硬底线校验的 candidate 是否命中下载器白名单：
//   - allowedRoots：允许精确匹配或其合法子目录（同时校核本地符号链接真实目标 containment，
//     且若某白名单根为 antiInfiltrationDirs 中宿主配置目录的严格祖先，禁止经由该祖先根反渗进入配置目录子树）；
//   - allowedExact：仅允许精确匹配（用于下载器现有种子 SavePath 或转种源种子 SavePath）。
func MatchDownloaderWhitelistPath(candidate string, allowedRoots, allowedExact, antiInfiltrationDirs []string) bool {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" || hasControlChars(trimmed) || HasDotDotSegment(trimmed) {
		return false
	}
	cleanCand := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleanCand) || isRootOrDriveRoot(cleanCand) {
		return false
	}
	realCand, err := EvalNearestExistingSymlinks(cleanCand)
	if err != nil {
		return false
	}
	realCand = filepath.Clean(realCand)
	if isRootOrDriveRoot(realCand) {
		return false
	}
	cleanCandNorm := normalizeLowerSlashClean(cleanCand)
	realCandNorm := normalizeLowerSlashClean(realCand)

	// 收集候选路径落入的防反渗保护目录（如 ConfigDir）
	antiDirs := appendNormalizedVariants(nil, antiInfiltrationDirs)
	var hitAntiDirs []string
	for _, prot := range antiDirs {
		if pathSameOrUnderNormalized(cleanCandNorm, prot) || pathSameOrUnderNormalized(realCandNorm, prot) {
			hitAntiDirs = append(hitAntiDirs, prot)
		}
	}

	// 1. 匹配白名单根（允许根本身或其合法子目录）
	for _, rawRoot := range allowedRoots {
		rTrim := strings.TrimSpace(rawRoot)
		if rTrim == "" || hasControlChars(rTrim) || HasDotDotSegment(rTrim) {
			continue
		}
		cleanRoot := filepath.Clean(rTrim)
		if !filepath.IsAbs(cleanRoot) || isRootOrDriveRoot(cleanRoot) {
			continue
		}
		realRoot, rerr := EvalNearestExistingSymlinks(cleanRoot)
		if rerr != nil {
			continue
		}
		realRoot = filepath.Clean(realRoot)
		if isRootOrDriveRoot(realRoot) {
			continue
		}
		cleanRootNorm := normalizeLowerSlashClean(cleanRoot)
		realRootNorm := normalizeLowerSlashClean(realRoot)

		// 本地符号链接真实目标必须落在真实白名单根内，防止软链逃逸
		if !pathSameOrUnderNormalized(realCandNorm, realRootNorm) {
			continue
		}
		if !pathSameOrUnderNormalized(cleanCandNorm, cleanRootNorm) && !pathSameOrUnderNormalized(cleanCandNorm, realRootNorm) {
			continue
		}
		// 防反渗：若该白名单根等于宿主 ConfigDir 本身或是其祖先目录，禁止借此匹配 ConfigDir 内部任何子目录
		infiltrated := false
		for _, prot := range hitAntiDirs {
			if pathSameOrUnderNormalized(prot, cleanRootNorm) || pathSameOrUnderNormalized(prot, realRootNorm) {
				infiltrated = true
				break
			}
		}
		if infiltrated {
			continue
		}
		return true
	}

	// 2. 精确匹配白名单（仅允许精确相等，禁止子目录扩散）
	for _, rawExact := range allowedExact {
		eTrim := strings.TrimSpace(rawExact)
		if eTrim == "" || hasControlChars(eTrim) || HasDotDotSegment(eTrim) {
			continue
		}
		cleanExact := filepath.Clean(eTrim)
		if !filepath.IsAbs(cleanExact) || isRootOrDriveRoot(cleanExact) {
			continue
		}
		realExact, rerr := EvalNearestExistingSymlinks(cleanExact)
		if rerr != nil {
			continue
		}
		realExact = filepath.Clean(realExact)
		if isRootOrDriveRoot(realExact) {
			continue
		}
		cleanExactNorm := normalizeLowerSlashClean(cleanExact)
		realExactNorm := normalizeLowerSlashClean(realExact)

		if realCandNorm == realExactNorm && (cleanCandNorm == cleanExactNorm || cleanCandNorm == realExactNorm) {
			return true
		}
	}

	return false
}
