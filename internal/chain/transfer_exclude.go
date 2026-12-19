package chain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// TransferExcludeConfigReader 抽象整理屏蔽词所需的最小 systemconfig 只读接口（*db.DB 与 domain.SystemConfigStore 均直接满足）。
type TransferExcludeConfigReader interface {
	GetConfig(ctx context.Context, key string) (any, bool, error)
}

type compiledExcludeRule struct {
	raw        string
	re         *regexp.Regexp
	literalLow string
}

// TransferExcludeMatcher 统一封装整理屏蔽词（TransferExcludeWords）的编译态规则匹配器。
type TransferExcludeMatcher struct {
	rules []compiledExcludeRule
}

// ExcludedTransferPath 记录被整理屏蔽词拦截的路径与命中规则，供调用方输出高信噪比日志。
type ExcludedTransferPath struct {
	Path string
	Rule string
}

const maxTransferExcludeCacheEntries = 64

var (
	transferExcludeCacheMu sync.RWMutex
	transferExcludeCache   = make(map[string]*TransferExcludeMatcher)
)

// IsEmpty 判断当前屏蔽词匹配器是否不含任何有效规则。
func (m *TransferExcludeMatcher) IsEmpty() bool {
	return m == nil || len(m.rules) == 0
}

// RuleCount 返回已编译的有效整理屏蔽词规则数量。
func (m *TransferExcludeMatcher) RuleCount() int {
	if m == nil {
		return 0
	}
	return len(m.rules)
}

// ParseTransferExcludeWords 将多种形态的屏蔽词配置解析为去重保序的规则切片：
// - 支持 []string、[]any；
// - 支持多行字符串（每行一条，保留正则内部逗号如 `{1,3}`）；
// - 支持单行逗号/中文逗号分隔字符串（自动跳过位于 `{}`/`[]`/`()` 内部的逗号）；
// - 自动去除首尾空白并忽略空行与 `#` 注释行。
func ParseTransferExcludeWords(raw any) []string {
	if raw == nil {
		return nil
	}
	var rawLines []string
	switch v := raw.(type) {
	case string:
		rawLines = splitTransferExcludeString(v)
	case []string:
		for _, item := range v {
			rawLines = append(rawLines, splitTransferExcludeString(item)...)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				rawLines = append(rawLines, splitTransferExcludeString(s)...)
			}
		}
	default:
		return nil
	}
	if len(rawLines) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawLines))
	out := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func splitTransferExcludeString(s string) []string {
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if strings.TrimSpace(normalized) == "" {
		return nil
	}
	if strings.Contains(normalized, "\n") {
		return strings.Split(normalized, "\n")
	}
	// 单行字符串兼容逗号/中文逗号分隔，但跳过正则量词/字符组/分组内的逗号（如 `foo{1,3}`）
	var (
		parts   []string
		cur     strings.Builder
		brace   int
		bracket int
		paren   int
		escaped bool
	)
	for _, r := range normalized {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			cur.WriteRune(r)
			escaped = true
			continue
		}
		switch r {
		case '{':
			brace++
			cur.WriteRune(r)
		case '}':
			if brace > 0 {
				brace--
			}
			cur.WriteRune(r)
		case '[':
			bracket++
			cur.WriteRune(r)
		case ']':
			if bracket > 0 {
				bracket--
			}
			cur.WriteRune(r)
		case '(':
			paren++
			cur.WriteRune(r)
		case ')':
			if paren > 0 {
				paren--
			}
			cur.WriteRune(r)
		case ',', '，':
			if brace == 0 && bracket == 0 && paren == 0 {
				parts = append(parts, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	parts = append(parts, cur.String())
	return parts
}

// CompileTransferExcludeMatcher 编译整理屏蔽词规则列表：
// 每条规则优先按大小写不敏感正则 `(?i)` 编译；若正则语法非法，安全降级为大小写不敏感字面量子串匹配并记录 Warn 日志。
func CompileTransferExcludeMatcher(rules []string, logger *slog.Logger) *TransferExcludeMatcher {
	cleaned := ParseTransferExcludeWords(rules)
	if len(cleaned) == 0 {
		return &TransferExcludeMatcher{}
	}
	compiled := make([]compiledExcludeRule, 0, len(cleaned))
	for _, rawRule := range cleaned {
		re, err := regexp.Compile("(?i)" + rawRule)
		if err != nil {
			if logger != nil {
				logger.Warn("整理屏蔽词正则语法无效，已降级为大小写不敏感关键字匹配",
					"rule", rawRule,
					"error", err.Error(),
				)
			}
			compiled = append(compiled, compiledExcludeRule{
				raw:        rawRule,
				literalLow: strings.ToLower(rawRule),
			})
			continue
		}
		compiled = append(compiled, compiledExcludeRule{
			raw: rawRule,
			re:  re,
		})
	}
	return &TransferExcludeMatcher{rules: compiled}
}

// Match 检测目标路径是否命中整理屏蔽词：
// 同时检查目标基名 filepath.Base/path.Base（兼容普通文件与 BDMV 原盘根目录名）、
// 相对 rootPath 的 POSIX 路径（如 `Sample/movie.mkv` / `Extras/bonus.mkv`）及其各个相对路径段，
// 避免因 rootPath 本身前缀（如 `/mnt/media/Download/Movie`）产生误匹配。
func (m *TransferExcludeMatcher) Match(fullPath, rootPath string) (bool, string) {
	if m.IsEmpty() {
		return false, ""
	}
	normFull := normalizeSlashPathForExclude(fullPath)
	if normFull == "" || normFull == "." || normFull == "/" {
		return false, ""
	}
	base := path.Base(normFull)

	targets := make([]string, 0, 6)
	seenTarget := make(map[string]struct{}, 6)
	addTarget := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || t == "." || t == "/" {
			return
		}
		if _, exists := seenTarget[t]; exists {
			return
		}
		seenTarget[t] = struct{}{}
		targets = append(targets, t)
	}

	addTarget(base)

	normRoot := normalizeSlashPathForExclude(rootPath)
	if normRoot != "" && normRoot != "." {
		rel := computeRelativePosixPath(normRoot, normFull)
		if rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
			addTarget(rel)
			for _, seg := range strings.Split(rel, "/") {
				addTarget(seg)
			}
		}
	}

	for _, rule := range m.rules {
		for _, target := range targets {
			if rule.re != nil {
				if rule.re.MatchString(target) {
					return true, rule.raw
				}
			} else if rule.literalLow != "" {
				if strings.Contains(strings.ToLower(target), rule.literalLow) {
					return true, rule.raw
				}
			}
		}
	}
	return false, ""
}

// FilterPaths 批量过滤候选路径列表，返回保留路径与命中屏蔽词的明细列表。
func (m *TransferExcludeMatcher) FilterPaths(paths []string, rootPath string) ([]string, []ExcludedTransferPath) {
	if len(paths) == 0 {
		return nil, nil
	}
	if m.IsEmpty() {
		out := make([]string, len(paths))
		copy(out, paths)
		return out, nil
	}
	kept := make([]string, 0, len(paths))
	var excluded []ExcludedTransferPath
	for _, p := range paths {
		if matched, rule := m.Match(p, rootPath); matched {
			excluded = append(excluded, ExcludedTransferPath{Path: p, Rule: rule})
			continue
		}
		kept = append(kept, p)
	}
	return kept, excluded
}

// LoadTransferExcludeMatcher 从 systemconfig["TransferExcludeWords"]、环境变量 TRANSFER_EXCLUDE_WORDS
// 以及已启用且 tables 包含 excludeWords 的 WordsSyncSources 合并加载整理屏蔽词，
// 并按规则集合的内容 SHA-256 哈希缓存编译结果（配置修改即失效，零重启生效）。
func LoadTransferExcludeMatcher(ctx context.Context, cfgReader TransferExcludeConfigReader, loggers ...*slog.Logger) *TransferExcludeMatcher {
	var logger *slog.Logger
	for _, l := range loggers {
		if l != nil {
			logger = l
			break
		}
	}

	var combined []string
	if !isNilExcludeConfigReader(cfgReader) {
		for _, key := range []string{"TransferExcludeWords", "Env:TRANSFER_EXCLUDE_WORDS", "TRANSFER_EXCLUDE_WORDS"} {
			if raw, ok, err := cfgReader.GetConfig(ctx, key); err == nil && ok && raw != nil {
				combined = append(combined, ParseTransferExcludeWords(raw)...)
			}
		}
		if rawSync, ok, err := cfgReader.GetConfig(ctx, "WordsSyncSources"); err == nil && ok && rawSync != nil {
			combined = append(combined, extractExcludeWordsFromSyncSources(rawSync)...)
		}
	}
	if envRaw := strings.TrimSpace(os.Getenv("TRANSFER_EXCLUDE_WORDS")); envRaw != "" {
		combined = append(combined, ParseTransferExcludeWords(envRaw)...)
	}

	normalized := ParseTransferExcludeWords(combined)
	if len(normalized) == 0 {
		return &TransferExcludeMatcher{}
	}

	cacheKey := hashTransferExcludeRules(normalized)
	transferExcludeCacheMu.RLock()
	if cached, ok := transferExcludeCache[cacheKey]; ok && cached != nil {
		transferExcludeCacheMu.RUnlock()
		return cached
	}
	transferExcludeCacheMu.RUnlock()

	matcher := CompileTransferExcludeMatcher(normalized, logger)
	transferExcludeCacheMu.Lock()
	if len(transferExcludeCache) >= maxTransferExcludeCacheEntries {
		clear(transferExcludeCache)
	}
	transferExcludeCache[cacheKey] = matcher
	transferExcludeCacheMu.Unlock()
	return matcher
}

func isNilExcludeConfigReader(r TransferExcludeConfigReader) bool {
	if r == nil {
		return true
	}
	v := reflect.ValueOf(r)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

func extractExcludeWordsFromSyncSources(raw any) []string {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var sources []metainfo.WordsSyncSource
	if err := json.Unmarshal(b, &sources); err != nil || len(sources) == 0 {
		return nil
	}
	var out []string
	for _, src := range sources {
		if !src.Enabled || len(src.Words) == 0 || !src.IncludesExcludeWords() {
			continue
		}
		out = append(out, src.Words...)
	}
	return out
}

func hashTransferExcludeRules(rules []string) string {
	h := sha256.New()
	for _, r := range rules {
		_, _ = h.Write([]byte(r))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func normalizeSlashPathForExclude(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	slash := strings.ReplaceAll(trimmed, "\\", "/")
	return path.Clean(slash)
}

func computeRelativePosixPath(normRoot, normFull string) string {
	if normFull == normRoot {
		return ""
	}
	if normRoot == "/" {
		return strings.TrimPrefix(normFull, "/")
	}
	prefix := strings.TrimSuffix(normRoot, "/") + "/"
	if strings.HasPrefix(normFull, prefix) {
		return strings.TrimPrefix(normFull, prefix)
	}
	// 兼容大小写或系统 filepath.Rel 形态
	if rel, err := filepath.Rel(filepath.FromSlash(normRoot), filepath.FromSlash(normFull)); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return ""
}
