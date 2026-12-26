package indexer

import (
	"log/slog"
	"regexp"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	maxSiteFilterRegexLen   = 1024
	maxSiteFilterCacheItems = 256
)

type cachedSiteRegex struct {
	re  *regexp.Regexp
	err error
}

var (
	siteFilterRegexMu    sync.RWMutex
	siteFilterRegexCache = make(map[string]cachedSiteRegex)
)

// compileSiteFilterRegex 编译并缓存站点级过滤正则（使用 RE2 线性引擎并限制长度防异常输入）。
func compileSiteFilterRegex(pattern string) (*regexp.Regexp, error) {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > maxSiteFilterRegexLen {
		return nil, &siteFilterRegexTooLongError{length: len(trimmed), limit: maxSiteFilterRegexLen}
	}

	siteFilterRegexMu.RLock()
	if cached, ok := siteFilterRegexCache[trimmed]; ok {
		siteFilterRegexMu.RUnlock()
		return cached.re, cached.err
	}
	siteFilterRegexMu.RUnlock()

	re, err := regexp.Compile(trimmed)
	siteFilterRegexMu.Lock()
	if len(siteFilterRegexCache) >= maxSiteFilterCacheItems {
		clear(siteFilterRegexCache)
	}
	siteFilterRegexCache[trimmed] = cachedSiteRegex{re: re, err: err}
	siteFilterRegexMu.Unlock()
	return re, err
}

type siteFilterRegexTooLongError struct {
	length int
	limit  int
}

func (e *siteFilterRegexTooLongError) Error() string {
	return "site filter regex exceeds maximum allowed length"
}

// FilterTorrentsBySiteRegex 按站点配置的过滤正则（Runtime.Filter）筛选种子列表。
// 语义为包含匹配（命中标题或简介的条目保留）；正则为空、过长或语法无效时安全降级返回原列表，不阻断搜索/RSS。
func FilterTorrentsBySiteRegex(torrents []domain.TorrentInfo, filterPattern string, logger *slog.Logger, siteName string) ([]domain.TorrentInfo, int) {
	trimmed := strings.TrimSpace(filterPattern)
	if trimmed == "" || len(torrents) == 0 {
		return torrents, 0
	}
	re, err := compileSiteFilterRegex(trimmed)
	if err != nil {
		if logger != nil {
			logger.Warn("站点过滤正则无效，已跳过站点级正则过滤",
				"site", siteName,
				"error", err.Error(),
			)
		}
		return torrents, 0
	}
	if re == nil {
		return torrents, 0
	}
	kept := make([]domain.TorrentInfo, 0, len(torrents))
	dropped := 0
	for _, tor := range torrents {
		if re.MatchString(tor.Title) || (tor.Description != "" && re.MatchString(tor.Description)) {
			kept = append(kept, tor)
		} else {
			dropped++
		}
	}
	return kept, dropped
}
