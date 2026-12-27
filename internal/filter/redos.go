// Package filter 实现 MoviePilot-Neo-Go 单一现代「L1 硬门槛 + L2 品质分档 + L3 特征权重打分」
// 三层过滤洗版引擎、两阶段零回溯 DV Profile 判别器、静态 ReDoS 守卫与存量规则组无损迁移器。
// 遵循 L2 架构铁律：仅依赖 L0 domain 与标准库/regexp2，严禁跨导入其他 L2 包。
package filter

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

const (
	MaxRegexPatternLength = 2000
	MaxExplicitRepeat     = 100
	MaxUnboundedWildcards = 4
	RegexEvalTimeout      = 50 * time.Millisecond
	maxRegexCacheSize     = 8192
)

// SafeRegex 表示经静态 ReDoS 守卫校验后的统一安全正则匹配接口。
// 不含 PCRE 回溯特性的常规正则优先使用 Go 原生线性时间 RE2；含前瞻/后顾/反向引用时回退带超时保护的 regexp2。
type SafeRegex interface {
	MatchString(content string) (bool, error)
	FindString(content string) (string, bool, error)
}

type re2SafeRegex struct {
	re         *regexp.Regexp
	fastLits   *asciiFoldSet // 若非空，表示任意正则命中必然包含集合中至少一个 ASCII 词元
	fastExact  bool          // true 表示 fastLits 与正则语义 100% 等价（可跳过 RE2 状态机，除 K/ſ 特殊 Unicode 折叠回退）
	hasFoldKS  bool          // fastLits 中是否含 'k' 或 's'（可能与 K U+212A / ſ U+017F 折叠）
}

// MatchString 执行零回溯线性时间 RE2 正则匹配，并对纯字面量分支与固定词干自动启用单遍零分配快筛。
func (r *re2SafeRegex) MatchString(content string) (bool, error) {
	if r.fastLits != nil {
		if r.fastLits.matchFold(content) {
			if r.fastExact {
				return true, nil
			}
			return r.re.MatchString(content), nil
		}
		// 仅当关键词含 k/s 且原文含极罕见的 Unicode 折叠符 K/ſ 时，才交由原生 RE2 兜底判定
		if !r.hasFoldKS || !containsUnicodeKSFold(content) {
			return false, nil
		}
	}
	return r.re.MatchString(content), nil
}

// FindString 返回首个命中的实际文本片段（用于诊断与拦截原因展示，不干扰 MatchString 热路径）。
func (r *re2SafeRegex) FindString(content string) (string, bool, error) {
	if r.fastLits != nil && !r.fastLits.matchFold(content) {
		if !r.hasFoldKS || !containsUnicodeKSFold(content) {
			return "", false, nil
		}
	}
	loc := r.re.FindStringIndex(content)
	if loc == nil {
		return "", false, nil
	}
	return content[loc[0]:loc[1]], true, nil
}

type pcreSafeRegex struct {
	re *regexp2.Regexp
}

// MatchString 执行带超时保护的 PCRE 兼容正则匹配。
func (r *pcreSafeRegex) MatchString(content string) (bool, error) {
	return r.re.MatchString(content)
}

// FindString 返回带超时保护的首个 PCRE 命中文本片段。
func (r *pcreSafeRegex) FindString(content string) (string, bool, error) {
	m, err := r.re.FindStringMatch(content)
	if err != nil || m == nil {
		return "", false, err
	}
	return m.String(), true, nil
}

type regexCacheEntry struct {
	matcher SafeRegex
	err     error
}

var (
	regexCache       sync.Map // string -> regexCacheEntry（只读热路径零锁访问）
	regexCompileMu   sync.Mutex
	regexCacheRing   []string
	regexCacheCursor int
)

// HasReDoSRisk 基于 Go regexp/syntax AST 静态分析正则是否存在灾难性回溯（ReDoS）风险：
// 1. 超长正则（>2000 字符）或超大显式重复计数（>100）；
// 2. 嵌套可变/歧义重复（如 (a+)+、([a-z]+)*、(a?)+）；
// 3. 大/无界重复包裹的重叠或非常量分支（如 (a|aa)+、(\w|\d)+）；
// 4. 连续 4 个及以上无界通配重复（如 .*.*.*.*a）。
func HasReDoSRisk(pattern string) bool {
	if len(pattern) > MaxRegexPatternLength {
		return true
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// 含 PCRE 扩展（如 lookaround）时采用栈式词法静态扫描
		return hasPCREQuickReDoSRisk(pattern)
	}
	return walkASTForReDoS(parsed, false)
}

type pcreBranchFirst struct {
	set     bool
	exact   bool
	literal rune
}

type pcreQuantifierInfo struct {
	hasQuant   bool
	min        int
	max        int // -1 表示无上界
	unbounded  bool
	ambiguous  bool
	varOrAmbig bool
	tooLarge   bool
}

type pcreGroupFrame struct {
	isLookaround           bool
	hasVarOrAmbigQuant     bool
	hasAmbigAlt            bool
	branchCount            int
	altMayOverlap          bool
	hasFirstBranchRune     bool
	firstBranchRune        rune
	seenFirstRunes         map[rune]struct{}
	curFirst               pcreBranchFirst
	wildcardRun            int
	onlyUnboundedWildcards bool
	hasBranchAtom          bool
}

func newPCREGroupFrame(isLookaround bool) pcreGroupFrame {
	return pcreGroupFrame{
		isLookaround:           isLookaround,
		branchCount:            1,
		onlyUnboundedWildcards: true,
	}
}

func finalizePCREBranch(f *pcreGroupFrame) {
	if !f.curFirst.set || !f.curFirst.exact {
		f.altMayOverlap = true
		return
	}
	r := f.curFirst.literal
	if !f.hasFirstBranchRune {
		f.hasFirstBranchRune = true
		f.firstBranchRune = r
		return
	}
	if f.seenFirstRunes == nil {
		if r == f.firstBranchRune {
			f.altMayOverlap = true
			return
		}
		f.seenFirstRunes = map[rune]struct{}{
			f.firstBranchRune: {},
			r:                 {},
		}
		return
	}
	if _, dup := f.seenFirstRunes[r]; dup {
		f.altMayOverlap = true
		return
	}
	f.seenFirstRunes[r] = struct{}{}
}

// hasPCREQuickReDoSRisk 对含 PCRE 扩展特性（如前瞻/后顾）的正则执行 O(N) 栈式静态扫描：
// 1. 拦截超大显式重复计数（> MaxExplicitRepeat）；
// 2. 拦截任意嵌套深度括号包囊的可变/歧义量词（如 ((?:a+))+(?=!)）；
// 3. 拦截任意嵌套深度重复包囊的歧义/重叠交替（如 (a|a)+(?=!)、(\w|\d)+(?=!)）；
// 4. 按分组/分支局部检查连续 4 个及以上无界通配链（如 .*.*.*.*(?=!)），避免误杀合法多前瞻与非连续安全量词。
func hasPCREQuickReDoSRisk(pattern string) bool {
	n := len(pattern)
	stack := make([]pcreGroupFrame, 1, 8)
	stack[0] = newPCREGroupFrame(false)

	i := 0
	for i < n {
		ch := pattern[i]
		top := &stack[len(stack)-1]

		switch ch {
		case '|':
			finalizePCREBranch(top)
			top.branchCount++
			top.curFirst = pcreBranchFirst{}
			top.wildcardRun = 0
			top.onlyUnboundedWildcards = false
			top.hasBranchAtom = false
			i++
			continue

		case '(':
			nextIdx, isLookaround, isSkippedGroup := parsePCREGroupOpen(pattern, i)
			i = nextIdx
			if isSkippedGroup {
				continue
			}
			stack = append(stack, newPCREGroupFrame(isLookaround))
			continue

		case ')':
			i++
			if len(stack) <= 1 {
				continue
			}
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			parent := &stack[len(stack)-1]

			finalizePCREBranch(&frame)
			if frame.branchCount > 1 && frame.altMayOverlap {
				frame.hasAmbigAlt = true
			}

			q, nextIdx := parsePCREQuantifier(pattern, i)
			i = nextIdx
			if q.tooLarge {
				return true
			}
			if q.ambiguous && (frame.hasVarOrAmbigQuant || frame.hasAmbigAlt) {
				return true
			}

			parent.hasVarOrAmbigQuant = parent.hasVarOrAmbigQuant || frame.hasVarOrAmbigQuant || q.varOrAmbig
			parent.hasAmbigAlt = parent.hasAmbigAlt || frame.hasAmbigAlt

			if frame.isLookaround {
				// Lookaround 零宽断言独立作用域，不与外层拼接连续通配链
				parent.wildcardRun = 0
				parent.onlyUnboundedWildcards = false
				continue
			}

			if !parent.curFirst.set {
				if frame.branchCount == 1 && frame.curFirst.set && frame.curFirst.exact && (!q.hasQuant || q.min >= 1) {
					parent.curFirst = frame.curFirst
				} else if frame.hasBranchAtom || frame.branchCount > 1 {
					parent.curFirst = pcreBranchFirst{set: true, exact: false}
				}
			}

			if frame.branchCount == 1 && frame.hasBranchAtom && frame.onlyUnboundedWildcards && !q.hasQuant {
				parent.hasBranchAtom = true
				parent.wildcardRun += frame.wildcardRun
				if parent.wildcardRun >= MaxUnboundedWildcards {
					return true
				}
			} else {
				if frame.hasBranchAtom || frame.branchCount > 1 {
					parent.hasBranchAtom = true
				}
				parent.wildcardRun = 0
				parent.onlyUnboundedWildcards = false
			}
			continue

		case '^', '$':
			top.wildcardRun = 0
			top.onlyUnboundedWildcards = false
			i++
			continue
		}

		// 解析单个原子（字符类、点通配、转义或字面量）
		var (
			atomEnd            int
			atomIsWildcardBase bool
			atomIsAnchor       bool
			atomExactLiteral   bool
			atomRune           rune
		)
		switch ch {
		case '[':
			atomEnd = skipPCRECharClass(pattern, i)
			atomIsWildcardBase = true
		case '.':
			atomEnd = i + 1
			atomIsWildcardBase = true
		case '\\':
			atomEnd, atomIsWildcardBase, atomIsAnchor, atomExactLiteral, atomRune = parsePCREEscapeAtom(pattern, i)
		default:
			r, size := utf8.DecodeRuneInString(pattern[i:])
			atomEnd = i + size
			atomExactLiteral = true
			atomRune = r
		}
		i = atomEnd

		if atomIsAnchor {
			top.wildcardRun = 0
			top.onlyUnboundedWildcards = false
			continue
		}

		q, nextIdx := parsePCREQuantifier(pattern, i)
		i = nextIdx
		if q.tooLarge {
			return true
		}
		if q.varOrAmbig {
			top.hasVarOrAmbigQuant = true
		}

		if !top.curFirst.set {
			if atomExactLiteral && (!q.hasQuant || q.min >= 1) {
				top.curFirst = pcreBranchFirst{set: true, exact: true, literal: unicode.ToLower(atomRune)}
			} else {
				top.curFirst = pcreBranchFirst{set: true, exact: false}
			}
		}

		top.hasBranchAtom = true
		if atomIsWildcardBase && q.unbounded {
			top.wildcardRun++
			if top.wildcardRun >= MaxUnboundedWildcards {
				return true
			}
		} else {
			top.wildcardRun = 0
			top.onlyUnboundedWildcards = false
		}
	}

	return false
}

func parsePCREGroupOpen(pattern string, start int) (nextIdx int, isLookaround bool, isSkipped bool) {
	n := len(pattern)
	if start+1 >= n || pattern[start+1] != '?' {
		return start + 1, false, false
	}
	if start+2 >= n {
		return start + 2, false, false
	}
	switch pattern[start+2] {
	case ':':
		return start + 3, false, false
	case '=', '!':
		return start + 3, true, false
	case '>':
		return start + 3, false, false
	case '<':
		if start+3 < n && (pattern[start+3] == '=' || pattern[start+3] == '!') {
			return start + 4, true, false
		}
		// 命名捕获组 (?<name>...)
		if gt := strings.IndexByte(pattern[start+3:], '>'); gt >= 0 {
			return start + 3 + gt + 1, false, false
		}
		return start + 3, false, false
	case 'P':
		if start+3 < n && pattern[start+3] == '<' {
			if gt := strings.IndexByte(pattern[start+4:], '>'); gt >= 0 {
				return start + 4 + gt + 1, false, false
			}
		}
		return start + 3, false, false
	case '#':
		// PCRE 注释组 (?#...)
		j := start + 3
		for j < n {
			if pattern[j] == '\\' && j+1 < n {
				j += 2
				continue
			}
			if pattern[j] == ')' {
				return j + 1, false, true
			}
			j++
		}
		return n, false, true
	default:
		// 内联修饰标志 (?i) 或 (?i:...)
		j := start + 2
		for j < n {
			c := pattern[j]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' {
				j++
				continue
			}
			if c == ')' {
				return j + 1, false, true
			}
			if c == ':' {
				return j + 1, false, false
			}
			break
		}
		return start + 2, false, false
	}
}

func skipPCRECharClass(pattern string, start int) int {
	n := len(pattern)
	j := start + 1
	if j < n && pattern[j] == '^' {
		j++
	}
	if j < n && pattern[j] == ']' {
		j++
	}
	for j < n {
		if pattern[j] == '\\' && j+1 < n {
			j += 2
			continue
		}
		if pattern[j] == ']' {
			return j + 1
		}
		j++
	}
	return n
}

func parsePCREEscapeAtom(pattern string, start int) (nextIdx int, isWildcardBase, isAnchor, isLiteral bool, litRune rune) {
	n := len(pattern)
	if start+1 >= n {
		return n, false, false, true, '\\'
	}
	c := pattern[start+1]
	switch c {
	case 'w', 'W', 's', 'S', 'd', 'D':
		return start + 2, true, false, false, 0
	case 'b', 'B', 'A', 'z', 'Z', 'G':
		return start + 2, false, true, false, 0
	case 'p', 'P':
		if start+2 < n && pattern[start+2] == '{' {
			if closeIdx := strings.IndexByte(pattern[start+3:], '}'); closeIdx >= 0 {
				return start + 3 + closeIdx + 1, true, false, false, 0
			}
		}
		return start + 2, true, false, false, 0
	case 'x':
		if start+2 < n && pattern[start+2] == '{' {
			if closeIdx := strings.IndexByte(pattern[start+3:], '}'); closeIdx >= 0 {
				return start + 3 + closeIdx + 1, false, false, false, 0
			}
		}
		end := start + 2
		for k := 0; k < 2 && end < n && isHexByte(pattern[end]); k++ {
			end++
		}
		return end, false, false, false, 0
	case 'u':
		end := start + 2
		for k := 0; k < 4 && end < n && isHexByte(pattern[end]); k++ {
			end++
		}
		return end, false, false, false, 0
	case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		// 反向引用或八进制转义，保守视为非确定字面量
		return start + 2, false, false, false, 0
	case 'n':
		return start + 2, false, false, true, '\n'
	case 'r':
		return start + 2, false, false, true, '\r'
	case 't':
		return start + 2, false, false, true, '\t'
	default:
		r, size := utf8.DecodeRuneInString(pattern[start+1:])
		return start + 1 + size, false, false, true, r
	}
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func parsePCREQuantifier(pattern string, start int) (pcreQuantifierInfo, int) {
	n := len(pattern)
	if start >= n {
		return pcreQuantifierInfo{}, start
	}
	var q pcreQuantifierInfo
	next := start
	switch pattern[start] {
	case '*':
		q = pcreQuantifierInfo{hasQuant: true, min: 0, max: -1, unbounded: true, ambiguous: true, varOrAmbig: true}
		next = start + 1
	case '+':
		q = pcreQuantifierInfo{hasQuant: true, min: 1, max: -1, unbounded: true, ambiguous: true, varOrAmbig: true}
		next = start + 1
	case '?':
		q = pcreQuantifierInfo{hasQuant: true, min: 0, max: 1, varOrAmbig: true}
		next = start + 1
	case '{':
		parsed, endIdx, ok := parsePCREBraceQuantifier(pattern, start)
		if !ok {
			return pcreQuantifierInfo{}, start
		}
		q = parsed
		next = endIdx
	default:
		return pcreQuantifierInfo{}, start
	}
	// 跳过懒惰 (?) 或占有 (+) 量词修饰符
	if next < n && (pattern[next] == '?' || pattern[next] == '+') {
		next++
	}
	return q, next
}

func parsePCREBraceQuantifier(pattern string, start int) (pcreQuantifierInfo, int, bool) {
	n := len(pattern)
	j := start + 1
	minVal := 0
	hasMin := false
	for j < n && pattern[j] >= '0' && pattern[j] <= '9' {
		hasMin = true
		if minVal <= MaxExplicitRepeat+1 {
			minVal = minVal*10 + int(pattern[j]-'0')
		}
		j++
	}
	if j >= n {
		return pcreQuantifierInfo{}, start, false
	}
	if pattern[j] == '}' {
		if !hasMin {
			return pcreQuantifierInfo{}, start, false
		}
		q := pcreQuantifierInfo{
			hasQuant:   true,
			min:        minVal,
			max:        minVal,
			tooLarge:   minVal > MaxExplicitRepeat,
			ambiguous:  minVal >= 20,
			varOrAmbig: minVal >= 20,
		}
		return q, j + 1, true
	}
	if pattern[j] != ',' {
		return pcreQuantifierInfo{}, start, false
	}
	j++
	maxVal := 0
	hasMax := false
	for j < n && pattern[j] >= '0' && pattern[j] <= '9' {
		hasMax = true
		if maxVal <= MaxExplicitRepeat+1 {
			maxVal = maxVal*10 + int(pattern[j]-'0')
		}
		j++
	}
	if j >= n || pattern[j] != '}' || (!hasMin && !hasMax) {
		return pcreQuantifierInfo{}, start, false
	}
	if !hasMax {
		q := pcreQuantifierInfo{
			hasQuant:   true,
			min:        minVal,
			max:        -1,
			unbounded:  true,
			ambiguous:  true,
			varOrAmbig: true,
			tooLarge:   minVal > MaxExplicitRepeat,
		}
		return q, j + 1, true
	}
	ambig := (maxVal > minVal && maxVal > 1) || maxVal >= 20
	varOrAmbig := maxVal != minVal || maxVal >= 20
	q := pcreQuantifierInfo{
		hasQuant:   true,
		min:        minVal,
		max:        maxVal,
		ambiguous:  ambig,
		varOrAmbig: varOrAmbig,
		tooLarge:   minVal > MaxExplicitRepeat || maxVal > MaxExplicitRepeat,
	}
	return q, j + 1, true
}

func walkASTForReDoS(re *syntax.Regexp, insideRepeat bool) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpConcat:
		wildcards := 0
		for _, sub := range re.Sub {
			if isUnboundedWildcardNode(sub) {
				wildcards++
				if wildcards >= MaxUnboundedWildcards {
					return true
				}
			} else {
				wildcards = 0
			}
			if walkASTForReDoS(sub, insideRepeat) {
				return true
			}
		}
		return false
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		minRep, maxRep := nodeRepeatBounds(re)
		if maxRep > 0 && maxRep > MaxExplicitRepeat {
			return true
		}
		ambiguous := maxRep < 0 || (maxRep > minRep && maxRep > 1) || maxRep >= 20
		variable := maxRep < 0 || maxRep != minRep
		if insideRepeat && (ambiguous || variable) {
			return true
		}
		for _, sub := range re.Sub {
			if walkASTForReDoS(sub, insideRepeat || ambiguous) {
				return true
			}
		}
		return false
	case syntax.OpAlternate:
		if insideRepeat && len(re.Sub) > 1 && branchesMayOverlap(re.Sub) {
			return true
		}
		for _, sub := range re.Sub {
			if walkASTForReDoS(sub, insideRepeat) {
				return true
			}
		}
		return false
	default:
		for _, sub := range re.Sub {
			if walkASTForReDoS(sub, insideRepeat) {
				return true
			}
		}
		return false
	}
}

func nodeRepeatBounds(re *syntax.Regexp) (int, int) {
	switch re.Op {
	case syntax.OpStar:
		return 0, -1
	case syntax.OpPlus:
		return 1, -1
	case syntax.OpQuest:
		return 0, 1
	case syntax.OpRepeat:
		return re.Min, re.Max
	default:
		return 1, 1
	}
}

func isUnboundedWildcardNode(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	if re.Op != syntax.OpStar && re.Op != syntax.OpPlus && !(re.Op == syntax.OpRepeat && re.Max < 0) {
		return false
	}
	if len(re.Sub) != 1 {
		return false
	}
	sub := re.Sub[0]
	return sub.Op == syntax.OpAnyChar || sub.Op == syntax.OpAnyCharNotNL || sub.Op == syntax.OpCharClass
}

func branchesMayOverlap(subs []*syntax.Regexp) bool {
	seen := make(map[rune]struct{}, len(subs))
	for _, s := range subs {
		r, ok := firstLiteralRune(s)
		if !ok {
			return true
		}
		if _, dup := seen[r]; dup {
			return true
		}
		seen[r] = struct{}{}
	}
	return false
}

func firstLiteralRune(re *syntax.Regexp) (rune, bool) {
	if re == nil {
		return 0, false
	}
	switch re.Op {
	case syntax.OpLiteral:
		if len(re.Rune) > 0 {
			return unicode.ToLower(re.Rune[0]), true
		}
		return 0, false
	case syntax.OpConcat, syntax.OpCapture:
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpEmptyMatch || sub.Op == syntax.OpBeginLine || sub.Op == syntax.OpBeginText || sub.Op == syntax.OpWordBoundary {
				continue
			}
			return firstLiteralRune(sub)
		}
	}
	return 0, false
}

// CompileSafeRegex 先查无锁缓存，仅在 Cache Miss 时执行 ReDoS 静态守卫与编译（优先原生 RE2，必要时回退带 50ms 超时的 regexp2）。
func CompileSafeRegex(pattern string) (SafeRegex, error) {
	if pattern == "" {
		return nil, fmt.Errorf("空正则")
	}
	if v, ok := regexCache.Load(pattern); ok {
		entry := v.(regexCacheEntry)
		return entry.matcher, entry.err
	}

	regexCompileMu.Lock()
	defer regexCompileMu.Unlock()
	if v, ok := regexCache.Load(pattern); ok {
		entry := v.(regexCacheEntry)
		return entry.matcher, entry.err
	}

	entry := compileSafeRegexUncached(pattern)
	storeRegexCacheLocked(pattern, entry)
	return entry.matcher, entry.err
}

func compileSafeRegexUncached(pattern string) regexCacheEntry {
	if len(pattern) > MaxRegexPatternLength {
		return regexCacheEntry{err: fmt.Errorf("正则触发静态 ReDoS 安全守卫: %s", pattern)}
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err == nil {
		if walkASTForReDoS(parsed, false) {
			return regexCacheEntry{err: fmt.Errorf("正则触发静态 ReDoS 安全守卫: %s", pattern)}
		}
		// 不含 PCRE 扩展特性时优先编译为 Go 原生线性时间 RE2，速度提升 5-10x 且天然免疫 ReDoS
		wrapped := "(?i:" + pattern + ")"
		if re2, rerr := regexp.Compile(wrapped); rerr == nil {
			m := &re2SafeRegex{re: re2}
			if wrappedAST, werr := syntax.Parse(wrapped, syntax.Perl); werr == nil {
				m.initFastLiterals(wrappedAST)
			}
			return regexCacheEntry{matcher: m}
		}
	} else if hasPCREQuickReDoSRisk(pattern) {
		return regexCacheEntry{err: fmt.Errorf("正则触发静态 ReDoS 安全守卫: %s", pattern)}
	}

	re, r2err := regexp2.Compile(pattern, regexp2.IgnoreCase)
	if r2err != nil {
		return regexCacheEntry{err: fmt.Errorf("正则语法错误: %w", r2err)}
	}
	re.MatchTimeout = RegexEvalTimeout
	return regexCacheEntry{matcher: &pcreSafeRegex{re: re}}
}

func storeRegexCacheLocked(pattern string, entry regexCacheEntry) {
	if regexCacheRing == nil {
		regexCacheRing = make([]string, 0, maxRegexCacheSize)
	}
	if len(regexCacheRing) < maxRegexCacheSize {
		regexCacheRing = append(regexCacheRing, pattern)
	} else {
		evictKey := regexCacheRing[regexCacheCursor]
		regexCache.Delete(evictKey)
		regexCacheRing[regexCacheCursor] = pattern
		regexCacheCursor++
		if regexCacheCursor >= maxRegexCacheSize {
			regexCacheCursor = 0
		}
	}
	regexCache.Store(pattern, entry)
}

// MatchSafeRegex 执行带 50ms 超时保护的安全正则匹配，高危或超时正则安全返回 false。
func MatchSafeRegex(pattern, content string) (bool, error) {
	re, err := CompileSafeRegex(pattern)
	if err != nil {
		return false, err
	}
	matched, err := re.MatchString(content)
	if err != nil {
		return false, err
	}
	return matched, nil
}

// =========================================================================
// RE2 AST 字面量提取与单遍零分配多分支匹配器（消除常规分支正则的 tryBacktrack 开销）
// =========================================================================

type asciiFoldSet struct {
	firstMask [256]uint8
	lits      []string // 全部为小写 ASCII
	minLen    int
}

func newASCIIFoldSet(lits []string) *asciiFoldSet {
	if len(lits) == 0 {
		return nil
	}
	s := &asciiFoldSet{lits: lits, minLen: len(lits[0])}
	for idx, lit := range lits {
		if len(lit) == 0 {
			return nil
		}
		if len(lit) < s.minLen {
			s.minLen = len(lit)
		}
		c := lit[0]
		bit := uint8(1 << (uint(idx) & 7))
		s.firstMask[c] |= bit
		if c >= 'a' && c <= 'z' {
			s.firstMask[c-'a'+'A'] |= bit
		}
	}
	return s
}

func (s *asciiFoldSet) matchFold(content string) bool {
	n := len(content)
	if n < s.minLen {
		return false
	}
	for i := 0; i <= n-s.minLen; i++ {
		mask := s.firstMask[content[i]]
		if mask == 0 {
			continue
		}
		rem := n - i
		for idx, lit := range s.lits {
			if (mask&uint8(1<<(uint(idx)&7))) == 0 || len(lit) > rem {
				continue
			}
			ok := true
			for j := 0; j < len(lit); j++ {
				b := content[i+j]
				if b >= 'A' && b <= 'Z' {
					b += 'a' - 'A'
				}
				if b != lit[j] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func containsUnicodeKSFold(s string) bool {
	// 快速检测极罕见的 Unicode Fold 字符：K (U+212A) 或 ſ (U+017F)
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == 0xC5 && i+1 < len(s) && s[i+1] == 0xBF {
			return true
		}
		if b == 0xE2 && i+2 < len(s) && s[i+1] == 0x84 && s[i+2] == 0xAA {
			return true
		}
	}
	return false
}

func (m *re2SafeRegex) initFastLiterals(ast *syntax.Regexp) {
	lits, exact := extractDisjunctiveASCIIFoldLits(ast)
	if len(lits) == 0 || len(lits) > 64 {
		return
	}
	if !exact {
		// 非精确预筛模式下，至少保证最长或最短分支长度 >= 2，避免单字符过早失效
		minL := len(lits[0])
		for _, l := range lits[1:] {
			if len(l) < minL {
				minL = len(l)
			}
		}
		if minL < 2 {
			return
		}
	}
	set := newASCIIFoldSet(lits)
	if set == nil {
		return
	}
	hasKS := false
	for _, l := range lits {
		for i := 0; i < len(l); i++ {
			if l[i] == 'k' || l[i] == 's' {
				hasKS = true
				break
			}
		}
		if hasKS {
			break
		}
	}
	m.fastLits = set
	m.fastExact = exact
	m.hasFoldKS = hasKS
}

// extractDisjunctiveASCIIFoldLits 从 RE2 AST 提取「任一命中必含」的 ASCII 词元列表；
// exact 为 true 表示该析取列表与原正则在 ASCII Fold 语义下完全等价。
func extractDisjunctiveASCIIFoldLits(re *syntax.Regexp) ([]string, bool) {
	if re == nil {
		return nil, false
	}
	switch re.Op {
	case syntax.OpLiteral:
		if len(re.Rune) == 0 {
			return nil, false
		}
		buf := make([]byte, len(re.Rune))
		for i, r := range re.Rune {
			if r < 0x20 || r > 0x7E {
				return nil, false
			}
			b := byte(r)
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		exact := (re.Flags & syntax.FoldCase) != 0
		return []string{string(buf)}, exact

	case syntax.OpCapture:
		if len(re.Sub) != 1 {
			return nil, false
		}
		return extractDisjunctiveASCIIFoldLits(re.Sub[0])

	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return nil, false
		}
		var out []string
		allExact := true
		for _, sub := range re.Sub {
			subLits, subExact := extractDisjunctiveASCIIFoldLits(sub)
			if len(subLits) == 0 || len(out)+len(subLits) > 64 {
				return nil, false
			}
			out = append(out, subLits...)
			if !subExact {
				allExact = false
			}
		}
		return out, allExact

	case syntax.OpConcat:
		// 先尝试将相邻纯字面量串接为完整准确词（仅在全部子节点均 exact 时成立）
		allExact := len(re.Sub) > 0
		acc := []string{""}
		for _, sub := range re.Sub {
			subLits, subExact := extractDisjunctiveASCIIFoldLits(sub)
			if !subExact || len(subLits) == 0 || len(acc)*len(subLits) > 16 {
				allExact = false
				break
			}
			next := make([]string, 0, len(acc)*len(subLits))
			for _, a := range acc {
				for _, b := range subLits {
					next = append(next, a+b)
				}
			}
			acc = next
		}
		if allExact && len(acc) > 0 && acc[0] != "" {
			return acc, true
		}
		// 否则作为必要性预筛，选取必需字符数最长（最小分支长度最大）的子节点
		var best []string
		bestScore := 0
		for _, sub := range re.Sub {
			subLits, _ := extractDisjunctiveASCIIFoldLits(sub)
			if len(subLits) == 0 {
				continue
			}
			minLen := len(subLits[0])
			for _, l := range subLits[1:] {
				if len(l) < minLen {
					minLen = len(l)
				}
			}
			if minLen > bestScore {
				bestScore = minLen
				best = subLits
			}
		}
		return best, false

	case syntax.OpPlus:
		if len(re.Sub) != 1 {
			return nil, false
		}
		subLits, _ := extractDisjunctiveASCIIFoldLits(re.Sub[0])
		return subLits, false

	case syntax.OpRepeat:
		if re.Min >= 1 && len(re.Sub) == 1 {
			subLits, _ := extractDisjunctiveASCIIFoldLits(re.Sub[0])
			return subLits, false
		}
		return nil, false

	default:
		return nil, false
	}
}
