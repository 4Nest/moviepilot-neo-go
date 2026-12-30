package api

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// strmServerScope 描述按媒体服务器过滤后的 STRM 映射、根目录与审计分区。
type strmServerScope struct {
	Server     string
	All        bool
	Mappings   []strm.SyncMapping
	Roots      []string
	Partitions []string
}

// resolveStrmServerScope 将请求中的 server 参数解析为映射/根目录/分区作用域。
// server 为空表示全部服务器；未显式标记 emby_server 的映射归属 DefaultEmbyServer。
func resolveStrmServerScope(rtCfg StrmRuntimeConfig, rawServer string) strmServerScope {
	server := strings.TrimSpace(rawServer)
	if server == "" {
		return strmServerScope{All: true}
	}
	scope := strmServerScope{Server: server}
	seenIDs := make(map[string]struct{})
	for _, m := range rtCfg.EffectiveMappings {
		target := strings.TrimSpace(m.EmbyServer)
		if target == "" {
			target = strings.TrimSpace(rtCfg.DefaultEmbyServer)
		}
		if !strings.EqualFold(target, server) {
			continue
		}
		scope.Mappings = append(scope.Mappings, m)
		if id := strings.TrimSpace(m.ID); id != "" {
			seenIDs[id] = struct{}{}
		}
	}
	if len(scope.Mappings) == 0 {
		return scope
	}

	scopeDirs := make([]string, 0, len(scope.Mappings))
	for _, m := range scope.Mappings {
		dir := strings.TrimSpace(m.StrmDir)
		if dir == "" {
			dir = strings.TrimSpace(rtCfg.StrmOutputDir)
		}
		if dir == "" {
			continue
		}
		scopeDirs = append(scopeDirs, filepath.Clean(dir))
	}
	scopeDirs = uniqueSortedPaths(scopeDirs)
	if len(scopeDirs) == 0 {
		return scope
	}

	defaultRoot := ""
	if strings.TrimSpace(rtCfg.StrmOutputDir) != "" {
		defaultRoot = filepath.Clean(rtCfg.StrmOutputDir)
	}
	rootAllowed := func(candidate string) bool {
		candidate = strings.TrimSpace(candidate)
		return candidate != "" && !candidateTooBroadForScope(candidate, rtCfg.EffectiveMappings, seenIDs)
	}
	root := ""
	if defaultRoot != "" {
		allUnderDefault := true
		for _, dir := range scopeDirs {
			if !domain.PathSameOrUnder(dir, defaultRoot) {
				allUnderDefault = false
				break
			}
		}
		if allUnderDefault && rootAllowed(defaultRoot) {
			root = defaultRoot
		}
	}
	if root == "" && len(scopeDirs) == 1 && rootAllowed(scopeDirs[0]) {
		root = scopeDirs[0]
	}
	if root == "" {
		candidate := commonParentPath(scopeDirs)
		if rootAllowed(candidate) {
			root = candidate
		}
	}
	if root != "" {
		scope.Roots = []string{root}
	} else {
		scope.Roots = append([]string(nil), scopeDirs...)
	}

	partitions := make([]string, 0, len(scopeDirs)+1)
	if defaultRoot != "" && len(scope.Roots) == 1 && filepath.Clean(scope.Roots[0]) == defaultRoot {
		partitions = append(partitions, strm.DefaultLibraryPartitions...)
	} else {
		seen := make(map[string]struct{})
		for _, dir := range scopeDirs {
			rel := ""
			for _, r := range scope.Roots {
				if domain.PathSameOrUnder(dir, r) {
					if rr, err := filepath.Rel(r, dir); err == nil {
						if rr == "." {
							rel = filepath.Base(dir)
						} else {
							rel = filepath.ToSlash(rr)
						}
						break
					}
				}
			}
			if rel == "" {
				rel = filepath.Base(dir)
			}
			if rel != "" {
				if _, dup := seen[rel]; !dup {
					seen[rel] = struct{}{}
					partitions = append(partitions, rel)
				}
			}
		}
		sort.Strings(partitions)
	}
	if len(partitions) == 0 {
		partitions = []string{"其他"}
	} else if len(partitions) > 1 && partitions[len(partitions)-1] != "其他" {
		partitions = append(partitions, "其他")
	}
	scope.Partitions = partitions
	return scope
}

func uniqueSortedPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "." {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func commonParentPath(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	common := filepath.Clean(paths[0])
	for _, p := range paths[1:] {
		p = filepath.Clean(p)
		for {
			if p == common || strings.HasPrefix(p, common+string(filepath.Separator)) {
				break
			}
			parent := filepath.Dir(common)
			if parent == common {
				return ""
			}
			common = parent
		}
	}
	if common == "." || common == string(filepath.Separator) || common == "" {
		return ""
	}
	return common
}

func candidateTooBroadForScope(candidate string, allMappings []strm.SyncMapping, scopeIDs map[string]struct{}) bool {
	cleanCandidate := filepath.Clean(candidate)
	for _, m := range allMappings {
		if _, inScope := scopeIDs[strings.TrimSpace(m.ID)]; inScope {
			continue
		}
		dir := strings.TrimSpace(m.StrmDir)
		if dir == "" {
			continue
		}
		dir = filepath.Clean(dir)
		if domain.PathSameOrUnder(dir, cleanCandidate) {
			return true
		}
	}
	return false
}
