package strm

import (
	"fmt"
	"regexp"
	"strings"
)

const maxStrmFilterRules = 200
const maxStrmFilterSizeMB = int64(1<<43 - 1)

// StrmFilterConfig 控制 STRM 扫描生成时的文件名/路径与体积过滤。
// 语义：exclude_words 为不区分大小写的子串；blacklist/whitelist 为正则（空 whitelist 表示不启用白名单）；
// min_size_mb / max_size_mb 以 MB 为单位，0 表示不限制。
type StrmFilterConfig struct {
	ExcludeWords []string `json:"exclude_words,omitempty"`
	Blacklist    []string `json:"blacklist,omitempty"`
	Whitelist    []string `json:"whitelist,omitempty"`
	MinSizeMB    int64    `json:"min_size_mb,omitempty"`
	MaxSizeMB    int64    `json:"max_size_mb,omitempty"`
}

func normalizeStrmFilterStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
		if len(out) >= maxStrmFilterRules {
			break
		}
	}
	return out
}

// NormalizeStrmFilterConfig 规范化并校验 STRM 过滤配置（含正则语法校验）。
func NormalizeStrmFilterConfig(in StrmFilterConfig) (StrmFilterConfig, error) {
	out := StrmFilterConfig{
		ExcludeWords: normalizeStrmFilterStrings(in.ExcludeWords),
		Blacklist:    normalizeStrmFilterStrings(in.Blacklist),
		Whitelist:    normalizeStrmFilterStrings(in.Whitelist),
		MinSizeMB:    in.MinSizeMB,
		MaxSizeMB:    in.MaxSizeMB,
	}
	if out.MinSizeMB < 0 {
		return StrmFilterConfig{}, fmt.Errorf("strm_filter.min_size_mb 不能为负数")
	}
	if out.MaxSizeMB < 0 {
		return StrmFilterConfig{}, fmt.Errorf("strm_filter.max_size_mb 不能为负数")
	}
	if out.MaxSizeMB > 0 && out.MinSizeMB > 0 && out.MaxSizeMB < out.MinSizeMB {
		return StrmFilterConfig{}, fmt.Errorf("strm_filter.max_size_mb 不能小于 min_size_mb")
	}
	if out.MinSizeMB > maxStrmFilterSizeMB || out.MaxSizeMB > maxStrmFilterSizeMB {
		return StrmFilterConfig{}, fmt.Errorf("strm_filter 体积上限过大（最大 %d MB）", maxStrmFilterSizeMB)
	}
	for _, p := range append(append([]string(nil), out.Blacklist...), out.Whitelist...) {
		if _, err := regexp.Compile(p); err != nil {
			return StrmFilterConfig{}, fmt.Errorf("strm_filter 正则无效 %q: %w", p, err)
		}
	}
	return out, nil
}

type compiledStrmFilter struct {
	excludeWords []string
	blacklist    []*regexp.Regexp
	whitelist    []*regexp.Regexp
	minBytes     int64
	maxBytes     int64
}

func newCompiledStrmFilter(cfg StrmFilterConfig) (*compiledStrmFilter, error) {
	norm, err := NormalizeStrmFilterConfig(cfg)
	if err != nil {
		return nil, err
	}
	out := &compiledStrmFilter{
		excludeWords: make([]string, 0, len(norm.ExcludeWords)),
		minBytes:     norm.MinSizeMB * 1024 * 1024,
		maxBytes:     norm.MaxSizeMB * 1024 * 1024,
	}
	for _, w := range norm.ExcludeWords {
		out.excludeWords = append(out.excludeWords, strings.ToLower(w))
	}
	for _, p := range norm.Blacklist {
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return nil, fmt.Errorf("strm_filter 黑名单正则无效 %q: %w", p, err)
		}
		out.blacklist = append(out.blacklist, re)
	}
	for _, p := range norm.Whitelist {
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return nil, fmt.Errorf("strm_filter 白名单正则无效 %q: %w", p, err)
		}
		out.whitelist = append(out.whitelist, re)
	}
	return out, nil
}

// allow 返回 true 表示该云端文件应生成 STRM。nil filter 直接放行。
func (f *compiledStrmFilter) allow(name, cloudPath string, size int64) bool {
	if f == nil {
		return true
	}
	lowName := strings.ToLower(name)
	lowPath := strings.ToLower(cloudPath)
	for _, w := range f.excludeWords {
		if strings.Contains(lowName, w) || strings.Contains(lowPath, w) {
			return false
		}
	}
	for _, re := range f.blacklist {
		if re.MatchString(name) || re.MatchString(cloudPath) {
			return false
		}
	}
	if len(f.whitelist) > 0 {
		matched := false
		for _, re := range f.whitelist {
			if re.MatchString(name) || re.MatchString(cloudPath) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if f.minBytes > 0 && size < f.minBytes {
		return false
	}
	if f.maxBytes > 0 && size > f.maxBytes {
		return false
	}
	return true
}
