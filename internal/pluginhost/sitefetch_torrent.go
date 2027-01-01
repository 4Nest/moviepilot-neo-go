package pluginhost

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	defaultSiteFetchTorrentTimeout = 20 * time.Second
	maxSiteFetchTorrentTimeout     = 60 * time.Second
	maxSiteFetchTorrentBytes       = 16 << 20 // 16 MiB（Base64 编码后约 21.3 MiB，低于 SDK 24 MiB 单次响应上限）
	maxMTorrentExchangeRespBytes   = 2 << 20  // 2 MiB
)

var (
	// validSiteTorrentIDRe 仅允许安全种子 ID 字符集，严防路径穿越、查询注入或换行头注入。
	validSiteTorrentIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	// reUnit3DRSSPathKey 匹配 UNIT3D 等通用框架 RSS URL 中的 /rss/<uid>.<rsskey> 路径模式。
	reUnit3DRSSPathKey = regexp.MustCompile(`(?i)/rss/\d+\.([A-Za-z0-9_-]{6,})`)
	// reUnit3DDownloadPath 匹配 /torrents/download/<id>（无 .rsskey 后缀）路径形态。
	reUnit3DDownloadPath = regexp.MustCompile(`(?i)^(/torrents/download/\d+)/?$`)
)

// siteDerivedSecrets 保存从宿主站点配置（含 RSS URL）在内存提取出的通用下载密钥（严禁序列化或暴露给插件）。
type siteDerivedSecrets struct {
	rssKey      string
	passkey     string
	authKey     string
	torrentPass string
}

func (s siteDerivedSecrets) list() []string {
	var out []string
	for _, v := range []string{s.rssKey, s.passkey, s.authKey, s.torrentPass} {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// extractSiteDerivedSecrets 仅在宿主内存中从站点配置（Passkey / RSS URL）按通用模式提取下载凭据。
func extractSiteDerivedSecrets(profile *SiteFetchProfile) siteDerivedSecrets {
	var out siteDerivedSecrets
	if profile == nil {
		return out
	}
	out.passkey = strings.TrimSpace(profile.Passkey)
	rawRSS := strings.TrimSpace(profile.RSS)
	if rawRSS == "" {
		return out
	}
	u, err := url.Parse(rawRSS)
	if err != nil || u == nil {
		return out
	}
	if m := reUnit3DRSSPathKey.FindStringSubmatch(u.Path); len(m) == 2 {
		out.rssKey = strings.TrimSpace(m[1])
	}
	for k, vals := range u.Query() {
		if len(vals) == 0 {
			continue
		}
		v := strings.TrimSpace(vals[0])
		if v == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "rsskey":
			if out.rssKey == "" {
				out.rssKey = v
			}
		case "passkey":
			if out.passkey == "" {
				out.passkey = v
			}
		case "torrent_pass":
			if out.torrentPass == "" {
				out.torrentPass = v
			}
			if out.passkey == "" {
				out.passkey = v
			}
		case "authkey":
			if out.authKey == "" {
				out.authKey = v
			}
		}
	}
	return out
}

func executeSiteFetchTorrent(ctx context.Context, provider SiteProfileProvider, req pluginsdk.SiteFetchTorrentRequest) (*pluginsdk.SiteFetchTorrentResponse, error) {
	if provider == nil {
		return nil, &siteFetchError{status: http.StatusServiceUnavailable, msg: "站点代发网关未配置"}
	}
	if req.SiteID <= 0 {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "site_id 必须为正整数"}
	}

	torrentID := strings.TrimSpace(req.TorrentID)
	downloadURL := strings.TrimSpace(req.DownloadURL)
	if torrentID == "" && downloadURL == "" {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "torrent_id 与 download_url 至少提供一个"}
	}
	if torrentID != "" && !validSiteTorrentIDRe.MatchString(torrentID) {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "torrent_id 包含非法字符"}
	}

	profile, err := provider.GetSiteFetchProfile(ctx, req.SiteID)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusInternalServerError, msg: fmt.Sprintf("查询站点配置失败: %v", err)}
	}
	if profile == nil {
		return nil, &siteFetchError{status: http.StatusNotFound, msg: fmt.Sprintf("站点 %d 不存在", req.SiteID)}
	}
	if !profile.Enabled {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("站点 %d 已禁用，拒绝代取种子", req.SiteID)}
	}

	secrets := extractSiteDerivedSecrets(profile)
	secretList := secrets.list()

	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 && profile.Timeout > 0 {
		timeout = time.Duration(profile.Timeout) * time.Second
	}
	if timeout <= 0 {
		timeout = defaultSiteFetchTorrentTimeout
	}
	if timeout > maxSiteFetchTorrentTimeout {
		timeout = maxSiteFetchTorrentTimeout
	}

	ua := strings.TrimSpace(profile.UA)
	if ua == "" {
		ua = defaultSiteFetchUA
	}

	limiter, _ := provider.(SiteRateLimiter)

	schemaLower := strings.ToLower(strings.TrimSpace(profile.Schema))

	// 分支 1：MTorrent 等 API 换票协议站点（服务端换取一次性下载链接并直接拉取 .torrent，绝不向插件暴露临时链接）
	if schemaLower == "mtorrent" && (downloadURL == "" || isMTorrentGenDlTokenPath(downloadURL)) {
		return executeMTorrentSiteFetchTorrent(ctx, limiter, profile, torrentID, downloadURL, timeout, ua, secretList)
	}
	// 分支 1b：实验室 API 站点：下载端点仅接受 POST JSON 换票，返回的一次性签名地址再匿名 GET 拉取 .torrent。
	// 与 mtorrent 保持一致：未显式提供 download_url 且已配置可信 API 基址时按 torrent_id 换票，
	// 或 download_url 明确命中 /torrents/{id}/download-link；普通 Web 下载地址保持通用流程，
	// 避免把可直取的种子误送换票接口。
	if schemaLower == "piggo" {
		piggoHasAPI := strings.TrimSpace(profile.APIURL) != ""
		piggoDownloadLink := false
		if raw := strings.TrimSpace(downloadURL); raw != "" {
			if parsed, perr := url.Parse(raw); perr == nil && parsed != nil {
				if _, ok := extractPiggoDownloadLinkID(parsed.Path); ok {
					piggoDownloadLink = true
				}
			}
		}
		if (piggoHasAPI && downloadURL == "") || piggoDownloadLink {
			return executePiggoSiteFetchTorrent(ctx, limiter, profile, torrentID, downloadURL, timeout, ua, secretList)
		}
	}

	// 解析站点 Web 主基址（以及可选的可信 API 基址）
	webBase, err := parseValidatedSiteBaseURL(ctx, profile, false)
	if err != nil {
		return nil, err
	}
	var apiBase *url.URL
	if SchemaSupportsAPI(profile.Schema) && strings.TrimSpace(profile.APIURL) != "" {
		if parsedAPI, apiErr := parseValidatedSiteBaseURL(ctx, profile, true); apiErr == nil {
			apiBase = parsedAPI
		}
	}

	var targetURL *url.URL
	var useAPIAuth bool
	var apiAuthHeader, apiAuthValue string

	if downloadURL != "" {
		// 分支 2：显式提供 download_url（相对路径或同站完整 URL，严格同站 host 校验防越站滥用）
		var resolved *url.URL
		resolved, useAPIAuth, err = resolveTorrentDownloadURL(webBase, apiBase, downloadURL)
		if err != nil {
			return nil, err
		}
		if useAPIAuth {
			var authErr *siteFetchError
			apiAuthHeader, apiAuthValue, authErr = resolveSiteAPIAuth(profile)
			if authErr != nil {
				return nil, authErr
			}
		} else {
			enrichTorrentDownloadURL(resolved, schemaLower, secrets)
		}
		targetURL = resolved
	} else {
		// 分支 3：仅提供 torrent_id，按通用站点 Schema + 宿主站点配置构造下载 URL（零单站硬编码）
		built, bUseAPI, bErr := buildTorrentDownloadURLBySchema(ctx, webBase, apiBase, schemaLower, torrentID, profile, secrets)
		if bErr != nil {
			return nil, bErr
		}
		if bUseAPI {
			var authErr *siteFetchError
			apiAuthHeader, apiAuthValue, authErr = resolveSiteAPIAuth(profile)
			if authErr != nil {
				return nil, authErr
			}
			useAPIAuth = true
		}
		targetURL = built
	}

	if !siteFetchAllowLoopbackForTest {
		if verr := validateExternalFetchURLOpts(ctx, targetURL.String(), siteProfileUsesProxy(profile)); verr != nil {
			status := http.StatusBadGateway
			if isSameSiteOrSSRFError(verr) {
				status = http.StatusForbidden
			}
			return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(verr.Error(), profile, secretList...)}
		}
	}

	authCfg := torrentFetchAuthConfig{
		originURL:       targetURL,
		ua:              ua,
		useAPIAuth:      useAPIAuth,
		apiAuthHeader:   apiAuthHeader,
		apiAuthValue:    apiAuthValue,
		cookie:          strings.TrimSpace(profile.Cookie),
		referer:         webBase.Scheme + "://" + webBase.Host + "/",
		deferDNSToProxy: siteProfileUsesProxy(profile),
	}
	return downloadAndValidateSiteTorrent(ctx, limiter, profile, targetURL, torrentID, timeout, authCfg, secretList)
}

func isMTorrentGenDlTokenPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u == nil {
		return false
	}
	cleanPath := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Path)), "/")
	return strings.HasSuffix(cleanPath, "/torrent/gendltoken")
}

func parseValidatedSiteBaseURL(ctx context.Context, profile *SiteFetchProfile, isAPI bool) (*url.URL, error) {
	baseRaw := ""
	if isAPI {
		baseRaw = strings.TrimSpace(profile.APIURL)
		if baseRaw == "" {
			return nil, &siteFetchError{status: http.StatusForbidden, msg: "同域校验拦截：该站点未配置可信 API 基址，无法执行 API 通道取种"}
		}
	} else {
		baseRaw = strings.TrimSpace(profile.URL)
		if baseRaw == "" && strings.TrimSpace(profile.Domain) != "" {
			dom := strings.TrimSpace(profile.Domain)
			if strings.Contains(dom, "://") {
				baseRaw = dom
			} else {
				baseRaw = "https://" + dom
			}
		}
	}
	if baseRaw == "" {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "站点未配置有效地址"}
	}
	u, err := url.Parse(baseRaw)
	if err != nil || u == nil || u.Hostname() == "" {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "站点主地址配置无效"}
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("站点主地址协议不受支持: %q", u.Scheme)}
	}
	if isAPI && !siteFetchAllowLoopbackForTest && scheme != "https" && !isExplicitlyAllowedPrivateAPIHTTP(ctx, u) {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: "同域校验拦截：API 通道仅允许使用 HTTPS 协议"}
	}
	if u.User != nil {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止站点 URL 内嵌用户名/密码凭据"}
	}
	return u, nil
}

func resolveTorrentDownloadURL(webBase, apiBase *url.URL, rawDownloadURL string) (*url.URL, bool, error) {
	trimmed := strings.TrimSpace(rawDownloadURL)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return nil, false, &siteFetchError{status: http.StatusBadRequest, msg: "download_url 格式无效"}
	}
	if parsed.Scheme == "" {
		if parsed.Host != "" || parsed.User != nil || strings.HasPrefix(trimmed, "//") {
			return nil, false, &siteFetchError{status: http.StatusForbidden, msg: "禁止使用协议相对 URL 跨站取种"}
		}
		resolved := webBase.ResolveReference(parsed)
		if err := validateSameSiteTarget(webBase, resolved); err != nil {
			return nil, false, &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
		}
		return resolved, false, nil
	}
	if err := validateSameSiteTarget(webBase, parsed); err == nil {
		return parsed, false, nil
	}
	if apiBase != nil {
		if err := validateSameSiteTarget(apiBase, parsed); err == nil {
			if apiPrefix := normalizeAPIPathPrefix(apiBase.Path); apiPrefix != "" {
				if perr := validateAPIPathPrefix(apiPrefix, parsed); perr != nil {
					return nil, false, &siteFetchError{status: http.StatusForbidden, msg: perr.Error()}
				}
			}
			return parsed, true, nil
		}
	}
	return nil, false, &siteFetchError{status: http.StatusForbidden, msg: validateSameSiteTarget(webBase, parsed).Error()}
}

func urlHasAuthQueryParam(u *url.URL) bool {
	if u == nil || u.RawQuery == "" {
		return false
	}
	for k, vals := range u.Query() {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "passkey", "rsskey", "torrent_pass", "authkey", "sign", "downhash", "token", "apikey", "api_key", "key":
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

func enrichTorrentDownloadURL(u *url.URL, schemaLower string, secrets siteDerivedSecrets) {
	if u == nil || urlHasAuthQueryParam(u) {
		return
	}
	// UNIT3D 通用框架（含未命中内置表的无 Schema 自定义站）：若为 /torrents/download/<id> 且宿主有 rsskey，自动补全 .<rsskey> 后缀
	if (schemaLower == "unit3d" || schemaLower == "") && secrets.rssKey != "" {
		if m := reUnit3DDownloadPath.FindStringSubmatch(u.Path); len(m) == 2 {
			u.Path = m[1] + "." + secrets.rssKey
			u.RawPath = ""
			return
		}
	}
	// Gazelle 通用框架：若为 torrents.php 且有 authkey / torrent_pass，补全缺失查询参数
	if schemaLower == "gazelle" && strings.Contains(strings.ToLower(u.Path), "torrents.php") {
		q := u.Query()
		changed := false
		if secrets.authKey != "" && q.Get("authkey") == "" {
			q.Set("authkey", secrets.authKey)
			changed = true
		}
		tp := secrets.torrentPass
		if tp == "" {
			tp = secrets.passkey
		}
		if tp != "" && q.Get("torrent_pass") == "" {
			q.Set("torrent_pass", tp)
			changed = true
		}
		if changed {
			u.RawQuery = q.Encode()
		}
		return
	}
	// 通用 NexusPHP / download.php 站点：若 URL 未带认证参数且宿主有 passkey，自动补全 passkey
	lowPath := strings.ToLower(u.Path)
	if secrets.passkey != "" && (schemaLower == "" || schemaLower == "nexusphp" || strings.Contains(lowPath, "download.php")) {
		q := u.Query()
		q.Set("passkey", secrets.passkey)
		u.RawQuery = q.Encode()
	}
}

func buildTorrentDownloadURLBySchema(
	ctx context.Context,
	webBase *url.URL,
	apiBase *url.URL,
	schemaLower string,
	torrentID string,
	profile *SiteFetchProfile,
	secrets siteDerivedSecrets,
) (*url.URL, bool, error) {
	baseCopy := *webBase
	baseCopy.RawQuery = ""
	baseCopy.Fragment = ""
	baseCopy.RawPath = ""
	basePrefix := strings.TrimRight(baseCopy.Path, "/")

	switch schemaLower {
	case "unit3d":
		if secrets.rssKey != "" {
			baseCopy.Path = basePrefix + "/torrents/download/" + torrentID + "." + secrets.rssKey
			return &baseCopy, false, nil
		}
		if strings.TrimSpace(profile.Cookie) != "" {
			baseCopy.Path = basePrefix + "/torrents/download/" + torrentID
			return &baseCopy, false, nil
		}
		return nil, false, &siteFetchError{
			status: http.StatusBadRequest,
			msg:    "UNIT3D 站点缺少 RSS 密钥或 Cookie，请在站点设置中配置 RSS 地址或 Cookie",
		}

	case "gazelle":
		baseCopy.Path = basePrefix + "/torrents.php"
		q := url.Values{}
		q.Set("action", "download")
		q.Set("id", torrentID)
		if secrets.authKey != "" {
			q.Set("authkey", secrets.authKey)
		}
		tp := secrets.torrentPass
		if tp == "" {
			tp = secrets.passkey
		}
		if tp != "" {
			q.Set("torrent_pass", tp)
		}
		baseCopy.RawQuery = q.Encode()
		// 若无 Cookie/torrent_pass 但配置了 API Key，仅当目标与可信 API 基址严格同源（且非测试模式下必须为 HTTPS 或显式白名单私网 HTTP）时才允许通过 API Authorization 头下载，
		// 严禁在 webBase 与 apiBase 不同源或未授权明文 HTTP 时将 API Key 发送给非预期目标。
		useAPI := strings.TrimSpace(profile.Cookie) == "" && tp == "" &&
			(strings.TrimSpace(profile.APIKey) != "" || strings.TrimSpace(profile.Token) != "") &&
			apiBase != nil &&
			validateSameSiteTarget(apiBase, &baseCopy) == nil &&
			(siteFetchAllowLoopbackForTest || strings.EqualFold(baseCopy.Scheme, "https") || isExplicitlyAllowedPrivateAPIHTTP(ctx, &baseCopy))
		return &baseCopy, useAPI, nil

	case "torrentleech":
		baseCopy.Path = basePrefix + "/download/" + torrentID + "/" + torrentID + ".torrent"
		return &baseCopy, false, nil

	default:
		// 未命中内置站点表的无 Schema 自定义站：若配置了 UNIT3D 通用形态 RSS 密钥且无 passkey，走通用 /torrents/download/<id>.<rsskey>
		if schemaLower == "" && secrets.rssKey != "" && secrets.passkey == "" {
			baseCopy.Path = basePrefix + "/torrents/download/" + torrentID + "." + secrets.rssKey
			return &baseCopy, false, nil
		}
		// 通用 NexusPHP 及其他标准 PT 站点模板：/download.php?id=<torrentID>[&passkey=<passkey>]
		baseCopy.Path = basePrefix + "/download.php"
		q := url.Values{}
		q.Set("id", torrentID)
		if secrets.passkey != "" {
			q.Set("passkey", secrets.passkey)
		}
		baseCopy.RawQuery = q.Encode()
		return &baseCopy, false, nil
	}
}

func executeMTorrentSiteFetchTorrent(
	ctx context.Context,
	limiter SiteRateLimiter,
	profile *SiteFetchProfile,
	torrentID string,
	downloadURL string,
	timeout time.Duration,
	ua string,
	secretList []string,
) (*pluginsdk.SiteFetchTorrentResponse, error) {
	apiAuthHeader, apiAuthValue, authErr := resolveSiteAPIAuth(profile)
	if authErr != nil {
		return nil, authErr
	}
	apiBase, err := parseValidatedSiteBaseURL(ctx, profile, true)
	if err != nil {
		return nil, err
	}

	// 构造或校验换票端点 /torrent/genDlToken
	var genEndpoint *url.URL
	if downloadURL != "" {
		parsed, perr := url.Parse(downloadURL)
		if perr != nil || parsed == nil {
			return nil, &siteFetchError{status: http.StatusBadRequest, msg: "download_url 格式无效"}
		}
		if parsed.Scheme == "" {
			if parsed.Host != "" || parsed.User != nil || strings.HasPrefix(downloadURL, "//") {
				return nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止使用协议相对 URL 跨站取种"}
			}
			apiPrefix := normalizeAPIPathPrefix(apiBase.Path)
			relPath := parsed.Path
			if relPath != "" && !strings.HasPrefix(relPath, "/") {
				relPath = "/" + relPath
			}
			joinedPath := relPath
			if apiPrefix != "" && relPath != apiPrefix && !strings.HasPrefix(relPath, apiPrefix+"/") {
				joinedPath = apiPrefix + "/" + strings.TrimLeft(relPath, "/")
			}
			cp := *apiBase
			cp.Path = path.Clean("/" + joinedPath)
			cp.RawPath = ""
			cp.RawQuery = parsed.RawQuery
			cp.Fragment = ""
			genEndpoint = &cp
		} else {
			if serr := validateSameSiteTarget(apiBase, parsed); serr != nil {
				return nil, &siteFetchError{status: http.StatusForbidden, msg: serr.Error()}
			}
			if apiPrefix := normalizeAPIPathPrefix(apiBase.Path); apiPrefix != "" {
				if perr := validateAPIPathPrefix(apiPrefix, parsed); perr != nil {
					return nil, &siteFetchError{status: http.StatusForbidden, msg: perr.Error()}
				}
			}
			genEndpoint = parsed
		}
		if torrentID == "" {
			for k, vals := range genEndpoint.Query() {
				if strings.EqualFold(k, "id") && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
					torrentID = strings.TrimSpace(vals[0])
					break
				}
			}
		}
		genEndpoint.RawQuery = ""
		genEndpoint.Fragment = ""
	} else {
		cp := *apiBase
		cp.Path = strings.TrimRight(cp.Path, "/") + "/torrent/genDlToken"
		cp.RawPath = ""
		cp.RawQuery = ""
		cp.Fragment = ""
		genEndpoint = &cp
	}

	if torrentID == "" || !validSiteTorrentIDRe.MatchString(torrentID) {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "API 换票取种缺少有效的 torrent_id"}
	}

	if !siteFetchAllowLoopbackForTest {
		if verr := validateExternalFetchURLOpts(ctx, genEndpoint.String(), siteProfileUsesProxy(profile)); verr != nil {
			status := http.StatusBadGateway
			if isSameSiteOrSSRFError(verr) {
				status = http.StatusForbidden
			}
			return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(verr.Error(), profile, secretList...)}
		}
	}

	// Step 1: POST /torrent/genDlToken（仅发 API 鉴权头，不发 Cookie；跨 Host 重定向强制剥离全部凭据）
	step1Auth := torrentFetchAuthConfig{
		originURL:       genEndpoint,
		ua:              ua,
		useAPIAuth:      true,
		apiAuthHeader:   apiAuthHeader,
		apiAuthValue:    apiAuthValue,
		deferDNSToProxy: siteProfileUsesProxy(profile),
	}
	cli1, closeIdle1 := buildSiteFetchHTTPClient(timeout, profile, buildTorrentRedirectChecker(step1Auth))
	if closeIdle1 != nil {
		defer closeIdle1()
	}

	formBody := url.Values{"id": {torrentID}}.Encode()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, genEndpoint.String(), strings.NewReader(formBody))
	if err != nil {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: sanitizeSiteFetchErrMsg(err.Error(), profile, secretList...)}
	}
	hreq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hreq.Header.Set("Accept", "application/json, text/plain, */*")
	hreq.Header.Set("User-Agent", ua)
	hreq.Header.Set(apiAuthHeader, apiAuthValue)

	if rlErr := waitSiteRateLimitBeforeRequest(ctx, limiter, profile, genEndpoint, timeout); rlErr != nil {
		return nil, rlErr
	}

	resp, err := cli1.Do(hreq)
	if err != nil {
		status := http.StatusBadGateway
		if isSameSiteOrSSRFError(err) {
			status = http.StatusForbidden
		}
		return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("换取种子下载链接失败: %v", err), profile, secretList...)}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		sec := recordUpstreamSiteRateLimit(ctx, limiter, profile, genEndpoint, resp, "插件 FetchSiteTorrent 换票上游返回 HTTP 429 限流")
		msg := "换取种子下载链接触发站点 HTTP 429 限流"
		if sec > 0 {
			msg = fmt.Sprintf("%s，请在 %d 秒后重试", msg, sec)
		}
		return nil, &siteFetchError{
			status:        http.StatusTooManyRequests,
			code:          pluginsdk.HostErrorCodeRateLimited,
			retryAfterSec: sec,
			msg:           msg,
		}
	}

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxMTorrentExchangeRespBytes+1))
	if rerr != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("读取换票响应失败: %v", rerr), profile, secretList...)}
	}
	if len(raw) > maxMTorrentExchangeRespBytes {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "换票响应体超过大小上限"}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接鉴权失败 (HTTP %d)，请检查站点 API Key", resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接失败 (HTTP %d)", resp.StatusCode)}
	}

	dlURLStr, parseErr := parseMTorrentExchangeResponse(raw, profile, secretList)
	if parseErr != nil {
		return nil, parseErr
	}

	// 将一次性下载链接加入脱敏敏感词列表，确保任何后续错误均绝不泄露临时 token URL
	allSecrets := append(append([]string(nil), secretList...), dlURLStr)

	dlParsed, perr := url.Parse(dlURLStr)
	if perr != nil || dlParsed == nil || dlParsed.Hostname() == "" {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "换取到的种子下载链接格式无效"}
	}
	dlScheme := strings.ToLower(strings.TrimSpace(dlParsed.Scheme))
	if dlScheme != "http" && dlScheme != "https" {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("换票下载链接协议不受支持: %q", dlParsed.Scheme)}
	}
	if dlParsed.User != nil {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止换票下载链接内嵌凭据"}
	}
	if strings.EqualFold(genEndpoint.Scheme, "https") && dlScheme != "https" {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止换票下载链接从 HTTPS 降级为明文 HTTP"}
	}
	if !siteFetchAllowLoopbackForTest {
		if verr := validateExternalFetchURLOpts(ctx, dlParsed.String(), siteProfileUsesProxy(profile)); verr != nil {
			status := http.StatusBadGateway
			if isSameSiteOrSSRFError(verr) {
				status = http.StatusForbidden
			}
			return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(verr.Error(), profile, allSecrets...)}
		}
	}

	// Step 2: GET 一次性下载链接（严禁携带 API Key / Cookie / Authorization）
	step2Auth := torrentFetchAuthConfig{
		originURL:       dlParsed,
		ua:              ua,
		noAuth:          true,
		deferDNSToProxy: siteProfileUsesProxy(profile),
	}
	return downloadAndValidateSiteTorrent(ctx, limiter, profile, dlParsed, torrentID, timeout, step2Auth, allSecrets)
}

// executePiggoSiteFetchTorrent 处理 Piggo 实验室 API 站点的取种：
// 1) 向 /v1/api/torrents/{id}/download-link 发起 POST JSON（仅携带 Authorization: Bearer API 令牌）；
// 2) 解析响应 data.url（站点域名的一次性签名下载地址）；
// 3) 匿名 GET 该地址拉取 .torrent（不复用换票凭据，临时链接与令牌均纳入脱敏列表）。
func executePiggoSiteFetchTorrent(
	ctx context.Context,
	limiter SiteRateLimiter,
	profile *SiteFetchProfile,
	torrentID string,
	downloadURL string,
	timeout time.Duration,
	ua string,
	secretList []string,
) (*pluginsdk.SiteFetchTorrentResponse, error) {
	apiAuthHeader, apiAuthValue, authErr := resolveSiteAPIAuth(profile)
	if authErr != nil {
		return nil, authErr
	}
	apiBase, err := parseValidatedSiteBaseURL(ctx, profile, true)
	if err != nil {
		return nil, err
	}
	genEndpoint, resolvedID, endpointErr := buildPiggoDownloadLinkEndpoint(apiBase, downloadURL, torrentID)
	if endpointErr != nil {
		return nil, endpointErr
	}
	if !siteFetchAllowLoopbackForTest {
		if verr := validateExternalFetchURLOpts(ctx, genEndpoint.String(), siteProfileUsesProxy(profile)); verr != nil {
			status := http.StatusBadGateway
			if isSameSiteOrSSRFError(verr) {
				status = http.StatusForbidden
			}
			return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(verr.Error(), profile, secretList...)}
		}
	}

	// Step 1: POST /torrents/{id}/download-link（仅发 API 鉴权头，不发 Cookie）
	step1Auth := torrentFetchAuthConfig{
		originURL:       genEndpoint,
		ua:              ua,
		useAPIAuth:      true,
		apiAuthHeader:   apiAuthHeader,
		apiAuthValue:    apiAuthValue,
		deferDNSToProxy: siteProfileUsesProxy(profile),
	}
	cli1, closeIdle1 := buildSiteFetchHTTPClient(timeout, profile, buildTorrentRedirectChecker(step1Auth))
	if closeIdle1 != nil {
		defer closeIdle1()
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, genEndpoint.String(), strings.NewReader("{}"))
	if err != nil {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: sanitizeSiteFetchErrMsg(err.Error(), profile, secretList...)}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	hreq.Header.Set("User-Agent", ua)
	hreq.Header.Set(apiAuthHeader, apiAuthValue)

	if rlErr := waitSiteRateLimitBeforeRequest(ctx, limiter, profile, genEndpoint, timeout); rlErr != nil {
		return nil, rlErr
	}
	resp, err := cli1.Do(hreq)
	if err != nil {
		status := http.StatusBadGateway
		if isSameSiteOrSSRFError(err) {
			status = http.StatusForbidden
		}
		return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("换取种子下载链接失败: %v", err), profile, secretList...)}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		sec := recordUpstreamSiteRateLimit(ctx, limiter, profile, genEndpoint, resp, "插件 FetchSiteTorrent 下载上游返回 HTTP 429 限流")
		msg := "换取种子下载链接触发站点 HTTP 429 限流"
		if sec > 0 {
			msg = fmt.Sprintf("%s，请在 %d 秒后重试", msg, sec)
		}
		return nil, &siteFetchError{
			status:        http.StatusTooManyRequests,
			code:          pluginsdk.HostErrorCodeRateLimited,
			retryAfterSec: sec,
			msg:           msg,
		}
	}

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxMTorrentExchangeRespBytes+1))
	if rerr != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("读取换票响应失败: %v", rerr), profile, secretList...)}
	}
	if len(raw) > maxMTorrentExchangeRespBytes {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "换票响应体超过大小上限"}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接鉴权失败 (HTTP %d)，请检查站点 API Key", resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接失败 (HTTP %d)", resp.StatusCode)}
	}
	dlURLStr, parseErr := parsePiggoDownloadLinkExchangeResponse(raw, profile, secretList)
	if parseErr != nil {
		return nil, parseErr
	}

	// 将一次性下载链接加入脱敏敏感词列表，确保任何后续错误均绝不泄露临时 token URL
	allSecrets := append(append([]string(nil), secretList...), dlURLStr)
	dlParsed, perr := url.Parse(dlURLStr)
	if perr != nil || dlParsed == nil || dlParsed.Hostname() == "" {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "换取到的种子下载链接格式无效"}
	}
	dlScheme := strings.ToLower(strings.TrimSpace(dlParsed.Scheme))
	if dlScheme != "http" && dlScheme != "https" {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("换票下载链接协议不受支持: %q", dlParsed.Scheme)}
	}
	if dlParsed.User != nil {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止换票下载链接内嵌凭据"}
	}
	if strings.EqualFold(genEndpoint.Scheme, "https") && dlScheme != "https" {
		return nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止换票下载链接从 HTTPS 降级为明文 HTTP"}
	}
	if !siteFetchAllowLoopbackForTest {
		if verr := validateExternalFetchURLOpts(ctx, dlParsed.String(), siteProfileUsesProxy(profile)); verr != nil {
			status := http.StatusBadGateway
			if isSameSiteOrSSRFError(verr) {
				status = http.StatusForbidden
			}
			return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(verr.Error(), profile, allSecrets...)}
		}
	}

	// Step 2: GET 一次性下载链接（严禁携带 API Key / Cookie / Authorization）
	step2Auth := torrentFetchAuthConfig{
		originURL:       dlParsed,
		ua:              ua,
		noAuth:          true,
		deferDNSToProxy: siteProfileUsesProxy(profile),
	}
	return downloadAndValidateSiteTorrent(ctx, limiter, profile, dlParsed, resolvedID, timeout, step2Auth, allSecrets)
}

// buildPiggoDownloadLinkEndpoint 解析或构造 Piggo 实验室 API 换票端点（.../torrents/{id}/download-link）。
// 优先使用移动票据/票据解析出的 download-link URL；若 URL 不是换票端点，则按 torrent_id 用可信 API 基址构造。
func buildPiggoDownloadLinkEndpoint(apiBase *url.URL, rawDownloadURL, torrentID string) (*url.URL, string, *siteFetchError) {
	apiPrefix := normalizeAPIPathPrefix(apiBase.Path)
	if raw := strings.TrimSpace(rawDownloadURL); raw != "" {
		parsed, perr := url.Parse(raw)
		if perr != nil || parsed == nil {
			return nil, "", &siteFetchError{status: http.StatusBadRequest, msg: "download_url 格式无效"}
		}
		if id, ok := extractPiggoDownloadLinkID(parsed.Path); ok {
			if parsed.Scheme == "" {
				if parsed.Host != "" || parsed.User != nil || strings.HasPrefix(raw, "//") {
					return nil, "", &siteFetchError{status: http.StatusForbidden, msg: "禁止使用协议相对 URL 跨站取种"}
				}
				cp := *apiBase
				rel := parsed.Path
				if rel == "" || !strings.HasPrefix(rel, "/") {
					rel = "/" + rel
				}
				if apiPrefix != "" && rel != apiPrefix && !strings.HasPrefix(rel, apiPrefix+"/") {
					rel = apiPrefix + "/" + strings.TrimLeft(rel, "/")
				}
				cp.Path = path.Clean("/" + rel)
				cp.RawPath = ""
				cp.RawQuery = ""
				cp.Fragment = ""
				return &cp, id, nil
			}
			if serr := validateSameSiteTarget(apiBase, parsed); serr != nil {
				return nil, "", &siteFetchError{status: http.StatusForbidden, msg: serr.Error()}
			}
			if apiPrefix != "" {
				if perr := validateAPIPathPrefix(apiPrefix, parsed); perr != nil {
					return nil, "", &siteFetchError{status: http.StatusForbidden, msg: perr.Error()}
				}
			}
			cp := *parsed
			cp.RawQuery = ""
			cp.Fragment = ""
			return &cp, id, nil
		}
	}
	id := strings.TrimSpace(torrentID)
	if id == "" || !validSiteTorrentIDRe.MatchString(id) {
		return nil, "", &siteFetchError{status: http.StatusBadRequest, msg: "实验室 API 取种缺少有效的 torrent_id"}
	}
	cp := *apiBase
	cp.Path = path.Clean("/" + strings.TrimRight(cp.Path, "/") + "/torrents/" + id + "/download-link")
	cp.RawPath = ""
	cp.RawQuery = ""
	cp.Fragment = ""
	return &cp, id, nil
}

// extractPiggoDownloadLinkID 识别 .../torrents/{id}/download-link 路径并提取数字种子 ID。
func extractPiggoDownloadLinkID(rawPath string) (string, bool) {
	p := strings.TrimRight(strings.TrimSpace(rawPath), "/")
	lower := strings.ToLower(p)
	const suffix = "/download-link"
	if !strings.HasSuffix(lower, suffix) {
		return "", false
	}
	before := p[:len(p)-len(suffix)]
	idx := strings.LastIndex(before, "/")
	if idx < 0 {
		return "", false
	}
	id := strings.TrimSpace(before[idx+1:])
	prefixLower := strings.ToLower(strings.TrimRight(before[:idx], "/"))
	segment := prefixLower
	if slash := strings.LastIndex(prefixLower, "/"); slash >= 0 {
		segment = prefixLower[slash+1:]
	}
	if id == "" || segment != "torrents" {
		return "", false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return id, true
}

// parsePiggoDownloadLinkExchangeResponse 解析 Piggo 实验室 API 换票响应（{code, msg, data:{url}}）。
func parsePiggoDownloadLinkExchangeResponse(raw []byte, profile *SiteFetchProfile, secretList []string) (string, *siteFetchError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口返回空响应"}
	}
	lowPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowPrefix, "<!doctype") || strings.HasPrefix(lowPrefix, "<html") || strings.HasPrefix(lowPrefix, "<?xml") {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口返回拦截页面而非 JSON"}
	}

	var parsed struct {
		Code    any             `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口响应不是合法 JSON"}
	}

	codeStr := normalizeExchangeCode(parsed.Code)
	msg := strings.TrimSpace(parsed.Msg)
	if msg == "" {
		msg = strings.TrimSpace(parsed.Message)
	}
	safeMsg := sanitizeSiteFetchErrMsg(msg, profile, secretList...)
	if len([]rune(safeMsg)) > 120 {
		safeMsg = string([]rune(safeMsg)[:120]) + "..."
	}
	if codeStr != "" && codeStr != "0" {
		if codeStr == "401" || codeStr == "403" {
			return "", &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接鉴权失败 (业务码 %s)", codeStr)}
		}
		if safeMsg != "" {
			return "", &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接失败 (业务码 %s: %s)", codeStr, safeMsg)}
		}
		return "", &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接失败 (业务码 %s)", codeStr)}
	}

	dlURL := extractExchangeDataURL(parsed.Data)
	if dlURL == "" {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口未返回有效下载地址"}
	}
	return dlURL, nil
}

func parseMTorrentExchangeResponse(raw []byte, profile *SiteFetchProfile, secretList []string) (string, *siteFetchError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口返回空响应"}
	}
	lowPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowPrefix, "<!doctype") || strings.HasPrefix(lowPrefix, "<html") || strings.HasPrefix(lowPrefix, "<?xml") {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口返回拦截页面而非 JSON"}
	}

	var parsed struct {
		Code    any             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口响应不是合法 JSON"}
	}

	codeStr := normalizeExchangeCode(parsed.Code)
	safeMsg := sanitizeSiteFetchErrMsg(strings.TrimSpace(parsed.Message), profile, secretList...)
	if len([]rune(safeMsg)) > 120 {
		safeMsg = string([]rune(safeMsg)[:120]) + "..."
	}
	if codeStr != "" && codeStr != "0" {
		if codeStr == "401" || codeStr == "403" {
			return "", &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接鉴权失败 (业务码 %s)", codeStr)}
		}
		if safeMsg != "" {
			return "", &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接失败 (业务码 %s: %s)", codeStr, safeMsg)}
		}
		return "", &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("换取种子下载链接失败 (业务码 %s)", codeStr)}
	}

	dlURL := extractExchangeDataURL(parsed.Data)
	if dlURL == "" {
		return "", &siteFetchError{status: http.StatusBadGateway, msg: "换票接口未返回有效下载地址"}
	}
	return dlURL, nil
}

func normalizeExchangeCode(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func extractExchangeDataURL(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var direct string
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		return strings.TrimSpace(direct)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		for _, k := range []string{"url", "dlUrl", "dl_url", "downloadUrl", "download_url"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

type torrentFetchAuthConfig struct {
	originURL       *url.URL
	ua              string
	noAuth          bool
	useAPIAuth      bool
	apiAuthHeader   string
	apiAuthValue    string
	cookie          string
	referer         string
	deferDNSToProxy bool
}

func buildTorrentRedirectChecker(authCfg torrentFetchAuthConfig) func(r *http.Request, via []*http.Request) error {
	return func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("超过最大允许重定向次数 (5)")
		}
		if r == nil || r.URL == nil {
			return fmt.Errorf("%w：禁止重定向至空地址", errSameSitePolicyBlocked)
		}
		scheme := strings.ToLower(strings.TrimSpace(r.URL.Scheme))
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("%w：仅允许 http/https 协议，拒绝 %q", errSameSitePolicyBlocked, r.URL.Scheme)
		}
		if r.URL.User != nil {
			return fmt.Errorf("%w：禁止重定向目标内嵌用户名/密码凭据", errSameSitePolicyBlocked)
		}
		for _, prev := range via {
			if prev != nil && prev.URL != nil && strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
				return fmt.Errorf("%w：禁止从 HTTPS 降级重定向为明文 HTTP", errSameSitePolicyBlocked)
			}
		}
		if !siteFetchAllowLoopbackForTest {
			if err := validateExternalFetchURLOpts(r.Context(), r.URL.String(), authCfg.deferDNSToProxy); err != nil {
				return err
			}
		}

		r.Header.Set("User-Agent", authCfg.ua)

		sameOrigin := authCfg.originURL != nil &&
			strings.EqualFold(r.URL.Scheme, authCfg.originURL.Scheme) &&
			normalizeSiteHost(r.URL.Hostname()) == normalizeSiteHost(authCfg.originURL.Hostname()) &&
			effectivePort(r.URL) == effectivePort(authCfg.originURL)

		// 跨不同 Host / 端口 / 协议重定向或换票直链模式，严禁携带原站点 Cookie / API Key / Authorization / Referer
		if authCfg.noAuth || !sameOrigin {
			stripAllAuthHeaders(r.Header)
			r.Header.Del("Referer")
			return nil
		}

		// 同源重定向：严格重放对应通道的合法认证头，剥离多余凭据头
		stripAllAuthHeaders(r.Header)
		if authCfg.useAPIAuth {
			if authCfg.apiAuthHeader != "" && authCfg.apiAuthValue != "" {
				r.Header.Set(authCfg.apiAuthHeader, authCfg.apiAuthValue)
			}
		} else if authCfg.cookie != "" {
			r.Header.Set("Cookie", authCfg.cookie)
		}
		return nil
	}
}

func stripAllAuthHeaders(h http.Header) {
	if h == nil {
		return
	}
	h.Del("Cookie")
	h.Del("Cookie2")
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("X-API-Key")
}

func downloadAndValidateSiteTorrent(
	ctx context.Context,
	limiter SiteRateLimiter,
	profile *SiteFetchProfile,
	targetURL *url.URL,
	torrentID string,
	timeout time.Duration,
	authCfg torrentFetchAuthConfig,
	secretList []string,
) (*pluginsdk.SiteFetchTorrentResponse, error) {
	cli, closeIdle := buildSiteFetchHTTPClient(timeout, profile, buildTorrentRedirectChecker(authCfg))
	if closeIdle != nil {
		defer closeIdle()
	}

	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: sanitizeSiteFetchErrMsg(err.Error(), profile, secretList...)}
	}
	hreq.Header.Set("User-Agent", authCfg.ua)
	hreq.Header.Set("Accept", "application/x-bittorrent, application/octet-stream, */*")
	if !authCfg.noAuth {
		if authCfg.useAPIAuth {
			if authCfg.apiAuthHeader != "" && authCfg.apiAuthValue != "" {
				hreq.Header.Set(authCfg.apiAuthHeader, authCfg.apiAuthValue)
			}
		} else {
			if authCfg.cookie != "" {
				hreq.Header.Set("Cookie", authCfg.cookie)
			}
			if authCfg.referer != "" {
				hreq.Header.Set("Referer", authCfg.referer)
			}
		}
	}

	if rlErr := waitSiteRateLimitBeforeRequest(ctx, limiter, profile, targetURL, timeout); rlErr != nil {
		return nil, rlErr
	}

	resp, err := cli.Do(hreq)
	if err != nil {
		status := http.StatusBadGateway
		if isSameSiteOrSSRFError(err) {
			status = http.StatusForbidden
		}
		return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("抓取种子失败: %v", err), profile, secretList...)}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		sec := recordUpstreamSiteRateLimit(ctx, limiter, profile, targetURL, resp, "插件 FetchSiteTorrent 下载上游返回 HTTP 429 限流")
		msg := "站点返回 HTTP 429 限流，无法获取种子文件"
		if sec > 0 {
			msg = fmt.Sprintf("%s，请在 %d 秒后重试", msg, sec)
		}
		return nil, &siteFetchError{
			status:        http.StatusTooManyRequests,
			code:          pluginsdk.HostErrorCodeRateLimited,
			retryAfterSec: sec,
			msg:           msg,
		}
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("站点拒绝种子下载请求 (HTTP %d)，请检查站点认证配置", resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("站点返回 HTTP %d，无法获取种子文件", resp.StatusCode)}
	}

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxSiteFetchTorrentBytes+1))
	if rerr != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("读取种子内容失败: %v", rerr), profile, secretList...)}
	}
	if len(raw) > maxSiteFetchTorrentBytes {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("种子响应体超过最大限制 (%d MiB)", maxSiteFetchTorrentBytes>>20)}
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "站点返回空内容，非有效 .torrent 文件"}
	}
	lowerPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowerPrefix, "<!doctype") || strings.HasPrefix(lowerPrefix, "<html") || strings.HasPrefix(lowerPrefix, "<?xml") {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "站点返回登录或拦截页面（HTML/XML），而非有效 .torrent 文件，请检查站点认证状态"}
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: "站点返回 JSON 响应而非有效 .torrent 文件"}
	}
	if err := domain.ValidateTorrentBencode(trimmed); err != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("站点返回内容不是有效的 .torrent 文件: %s", sanitizeSiteFetchErrMsg(err.Error(), profile, secretList...))}
	}

	filename := extractSafeTorrentFilename(resp, torrentID, profile, secretList)
	return &pluginsdk.SiteFetchTorrentResponse{
		DataBase64:  base64.StdEncoding.EncodeToString(trimmed),
		Filename:    filename,
		ContentType: strings.TrimSpace(resp.Header.Get("Content-Type")),
		StatusCode:  resp.StatusCode,
	}, nil
}

func extractSafeTorrentFilename(resp *http.Response, torrentID string, profile *SiteFetchProfile, secretList []string) string {
	if resp != nil {
		if cd := strings.TrimSpace(resp.Header.Get("Content-Disposition")); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				if name := sanitizeSafeFilename(params["filename"], profile, secretList); name != "" {
					return name
				}
			}
		}
		if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
			if _, params, err := mime.ParseMediaType(ct); err == nil {
				if name := sanitizeSafeFilename(params["name"], profile, secretList); name != "" {
					return name
				}
			}
		}
		if resp.Request != nil && resp.Request.URL != nil {
			base := path.Base(resp.Request.URL.Path)
			if strings.HasSuffix(strings.ToLower(base), ".torrent") {
				if name := sanitizeSafeFilename(base, profile, secretList); name != "" {
					return name
				}
			}
		}
	}
	if torrentID != "" && validSiteTorrentIDRe.MatchString(torrentID) {
		return torrentID + ".torrent"
	}
	return ""
}

func sanitizeSafeFilename(raw string, profile *SiteFetchProfile, secretList []string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.TrimSpace(strings.Trim(name, `"'`))
	if name == "" || name == "." || name == ".." || strings.Contains(name, "..") {
		return ""
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	// 严防文件名夹带任何站点凭据或敏感参数
	if reSensitiveKVInText.MatchString(name) || reTorrentPassKVInText.MatchString(name) {
		return ""
	}
	if profile != nil {
		for _, sec := range []string{profile.Cookie, profile.APIKey, profile.Token, profile.Passkey} {
			if s := strings.TrimSpace(sec); s != "" && strings.Contains(name, s) {
				return ""
			}
		}
	}
	for _, sec := range secretList {
		if s := strings.TrimSpace(sec); s != "" && strings.Contains(name, s) {
			return ""
		}
	}
	if len(name) > 255 {
		return ""
	}
	return name
}
