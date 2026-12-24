package indexer

import (
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

const (
	defaultSearchBaseBrowserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	moviePilotUAProductPrefix  = "MoviePilot-Neo"
)

// MoviePilotUserAgentToken 返回带构建版本号的 MoviePilot-Neo 专属 UA 产品令牌（如 MoviePilot-Neo/v1.0.12）。
func MoviePilotUserAgentToken() string {
	ver := strings.TrimSpace(config.AppVersion)
	if ver == "" {
		ver = "dev"
	}
	return moviePilotUAProductPrefix + "/" + ver
}

// BuildSearchUserAgent 为 HTML 爬虫、RSS 抓取、详情页补抓与种子下载统一构造带 MoviePilot-Neo 专属标识的 User-Agent。
// 若站点未配置自定义 UA，则在标准浏览器 UA 后追加 MoviePilot-Neo/<ver>；
// 若站点已配置自定义 UA（如 CookieCloud 同步的浏览器 UA），在其末尾幂等追加 MoviePilot-Neo/<ver>，
// 便于 MatchRouter/代理日志与站点侧精准溯源；调用方在遇到严格 Cloudflare UA 绑定质询时可回退原始 siteUA 重试。
func BuildSearchUserAgent(siteUA string) string {
	token := MoviePilotUserAgentToken()
	raw := SanitizeHTTPHeaderValue(siteUA)
	if raw == "" {
		return defaultSearchBaseBrowserUA + " " + token
	}
	if strings.Contains(strings.ToLower(raw), strings.ToLower(moviePilotUAProductPrefix)) {
		return raw
	}
	return raw + " " + token
}

// BuildAPIUserAgent 为 JSON/XML API 型站点（M-Team/SunnyPT/Torznab/Jackett/Prowlarr 等）构造专属 User-Agent。
func BuildAPIUserAgent(siteUA string) string {
	token := MoviePilotUserAgentToken()
	raw := SanitizeHTTPHeaderValue(siteUA)
	if raw == "" {
		return token
	}
	if strings.Contains(strings.ToLower(raw), strings.ToLower(moviePilotUAProductPrefix)) {
		return raw
	}
	return raw + " " + token
}
