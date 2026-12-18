package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	defaultSiteFetchUA      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	defaultSiteFetchTimeout = 18 * time.Second
	maxSiteFetchTimeout     = 30 * time.Second
	maxSiteFetchBodyBytes   = 8 << 20 // 8 MiB
)

// siteFetchAllowLoopbackForTest 仅用于包内单元测试连接 httptest.NewServer，生产路径始终为 false。
var siteFetchAllowLoopbackForTest bool

type siteFetchError struct {
	status int
	msg    string
}

func (e *siteFetchError) Error() string {
	return e.msg
}

func executeSiteFetch(ctx context.Context, provider SiteProfileProvider, req pluginsdk.SiteFetchRequest) (*pluginsdk.SiteFetchResponse, error) {
	if provider == nil {
		return nil, &siteFetchError{status: http.StatusServiceUnavailable, msg: "站点代发网关未配置"}
	}
	if req.SiteID <= 0 {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "site_id 必须为正整数"}
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("仅支持 GET/POST 方法，拒绝 %s", method)}
	}

	profile, err := provider.GetSiteFetchProfile(ctx, req.SiteID)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusInternalServerError, msg: fmt.Sprintf("查询站点配置失败: %v", err)}
	}
	if profile == nil {
		return nil, &siteFetchError{status: http.StatusNotFound, msg: fmt.Sprintf("站点 %d 不存在", req.SiteID)}
	}

	baseParsed, targetParsed, err := resolveAndValidateSiteURL(ctx, profile, req.URL)
	if err != nil {
		return nil, err
	}

	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 && profile.Timeout > 0 {
		timeout = time.Duration(profile.Timeout) * time.Second
	}
	if timeout <= 0 {
		timeout = defaultSiteFetchTimeout
	}
	if timeout > maxSiteFetchTimeout {
		timeout = maxSiteFetchTimeout
	}

	ua := strings.TrimSpace(profile.UA)
	if ua == "" {
		ua = defaultSiteFetchUA
	}

	checkRedirect := func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("超过最大允许重定向次数 (5)")
		}
		if err := validateSameSiteTarget(baseParsed, r.URL); err != nil {
			return err
		}
		if !siteFetchAllowLoopbackForTest {
			if err := validateExternalFetchURL(r.Context(), r.URL.String()); err != nil {
				return err
			}
		}
		r.Header.Set("User-Agent", ua)
		if profile.Cookie != "" {
			r.Header.Set("Cookie", profile.Cookie)
		} else {
			r.Header.Del("Cookie")
		}
		return nil
	}

	cli, closeIdle := buildSiteFetchHTTPClient(timeout, profile, checkRedirect)
	if closeIdle != nil {
		defer closeIdle()
	}

	var bodyReader io.Reader
	if method == http.MethodPost && req.Body != "" {
		bodyReader = strings.NewReader(req.Body)
	}
	hreq, err := http.NewRequestWithContext(ctx, method, targetParsed.String(), bodyReader)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: sanitizeSiteFetchErrMsg(err.Error(), profile)}
	}

	// 允许非敏感自定义请求头，宿主强制覆盖保护 Cookie / User-Agent / Host
	for k, v := range req.Headers {
		kl := strings.ToLower(strings.TrimSpace(k))
		if kl == "" || kl == "host" || kl == "content-length" || kl == "cookie" || kl == "user-agent" {
			continue
		}
		hreq.Header.Set(k, v)
	}
	hreq.Header.Set("User-Agent", ua)
	if profile.Cookie != "" {
		hreq.Header.Set("Cookie", profile.Cookie)
	}

	resp, err := cli.Do(hreq)
	if err != nil {
		status := http.StatusBadGateway
		if isSameSiteOrSSRFError(err) {
			status = http.StatusForbidden
		}
		return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(err.Error(), profile)}
	}
	defer resp.Body.Close()

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxSiteFetchBodyBytes+1))
	if rerr != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("读取站点响应失败: %v", rerr), profile)}
	}
	if len(raw) > maxSiteFetchBodyBytes {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("站点响应体超过最大限制 (%d MiB)", maxSiteFetchBodyBytes>>20)}
	}

	// 严格响应头白名单投影：剥离 Set-Cookie / Set-Cookie2 等敏感响应头
	outHeaders := make(map[string]string)
	for _, k := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Retry-After", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			outHeaders[k] = v
		}
	}

	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		u := *resp.Request.URL
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		finalURL = u.String()
	}

	return &pluginsdk.SiteFetchResponse{
		StatusCode:  resp.StatusCode,
		FinalURL:    finalURL,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     outHeaders,
		Body:        string(raw),
	}, nil
}

func resolveAndValidateSiteURL(ctx context.Context, profile *SiteFetchProfile, rawTarget string) (baseParsed *url.URL, targetParsed *url.URL, err error) {
	baseRaw := strings.TrimSpace(profile.URL)
	if baseRaw == "" && strings.TrimSpace(profile.Domain) != "" {
		dom := strings.TrimSpace(profile.Domain)
		if strings.Contains(dom, "://") {
			baseRaw = dom
		} else {
			baseRaw = "https://" + dom
		}
	}
	if baseRaw == "" {
		return nil, nil, &siteFetchError{status: http.StatusBadRequest, msg: "站点未配置有效地址"}
	}

	baseParsed, err = url.Parse(baseRaw)
	if err != nil || baseParsed.Hostname() == "" {
		return nil, nil, &siteFetchError{status: http.StatusBadRequest, msg: "站点主地址配置无效"}
	}
	baseScheme := strings.ToLower(strings.TrimSpace(baseParsed.Scheme))
	if baseScheme != "http" && baseScheme != "https" {
		return nil, nil, &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("站点主地址协议不受支持: %q", baseParsed.Scheme)}
	}
	if baseParsed.User != nil {
		return nil, nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止站点 URL 内嵌用户名/密码凭据"}
	}

	trimmedTarget := strings.TrimSpace(rawTarget)
	if trimmedTarget == "" {
		targetParsed = baseParsed
	} else {
		parsed, perr := url.Parse(trimmedTarget)
		if perr != nil {
			return nil, nil, &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("无效目标 URL: %v", perr)}
		}
		if parsed.Scheme == "" {
			if parsed.Host != "" {
				return nil, nil, &siteFetchError{status: http.StatusForbidden, msg: "禁止使用协议相对 URL 跨站访问"}
			}
			targetParsed = baseParsed.ResolveReference(parsed)
		} else {
			targetParsed = parsed
		}
	}

	if err := validateSameSiteTarget(baseParsed, targetParsed); err != nil {
		return nil, nil, &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
	}
	if !siteFetchAllowLoopbackForTest {
		if err := validateExternalFetchURL(ctx, targetParsed.String()); err != nil {
			return nil, nil, &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
		}
	}
	return baseParsed, targetParsed, nil
}

func validateSameSiteTarget(baseParsed, targetParsed *url.URL) error {
	if targetParsed == nil {
		return errors.New("目标 URL 不能为空")
	}
	scheme := strings.ToLower(strings.TrimSpace(targetParsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("仅允许 http/https 协议，拒绝 %q", targetParsed.Scheme)
	}
	if targetParsed.User != nil {
		return errors.New("禁止 URL 内嵌用户名/密码凭据")
	}
	baseScheme := strings.ToLower(strings.TrimSpace(baseParsed.Scheme))
	if baseScheme == "https" && scheme != "https" {
		return errors.New("同域校验拦截：禁止从 HTTPS 站点降级为明文 HTTP")
	}
	baseHost := normalizeSiteHost(baseParsed.Hostname())
	targetHost := normalizeSiteHost(targetParsed.Hostname())
	if baseHost == "" || targetHost == "" || baseHost != targetHost {
		return fmt.Errorf("同域校验拦截：目标域名 %q 与站点配置域名 %q 不一致", targetHost, baseHost)
	}
	if effectivePort(baseParsed) != effectivePort(targetParsed) {
		return fmt.Errorf("同域校验拦截：目标端口与站点配置端口不一致")
	}
	return nil
}

func normalizeSiteHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func buildSiteFetchHTTPClient(timeout time.Duration, profile *SiteFetchProfile, checkRedirect func(*http.Request, []*http.Request) error) (*http.Client, func()) {
	if profile.Proxy && strings.TrimSpace(profile.ProxyURL) != "" {
		rawProxy := strings.TrimSpace(profile.ProxyURL)
		if !strings.Contains(rawProxy, "://") {
			rawProxy = "http://" + rawProxy
		}
		if pu, err := url.Parse(rawProxy); err == nil && pu.Host != "" {
			tr := &http.Transport{
				Proxy:                 http.ProxyURL(pu),
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          10,
				IdleConnTimeout:       30 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: timeout,
			}
			return &http.Client{
				Transport:     tr,
				Timeout:       timeout,
				CheckRedirect: checkRedirect,
			}, tr.CloseIdleConnections
		}
	}

	if siteFetchAllowLoopbackForTest {
		tr := &http.Transport{
			Proxy:                 nil,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
		}
		return &http.Client{
			Transport:     tr,
			Timeout:       timeout,
			CheckRedirect: checkRedirect,
		}, tr.CloseIdleConnections
	}

	cli := newSSRFSafeHTTPClient(timeout)
	cli.CheckRedirect = checkRedirect
	var closeIdle func()
	if tr, ok := cli.Transport.(*http.Transport); ok && tr != nil {
		closeIdle = tr.CloseIdleConnections
	}
	return cli, closeIdle
}

func isSameSiteOrSSRFError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "同域校验拦截") ||
		strings.Contains(msg, "SSRF") ||
		strings.Contains(msg, "禁止") ||
		strings.Contains(msg, "拦截跨站")
}

func sanitizeSiteFetchErrMsg(msg string, profile *SiteFetchProfile) string {
	out := msg
	if profile != nil {
		if profile.Cookie != "" && strings.Contains(out, profile.Cookie) {
			out = strings.ReplaceAll(out, profile.Cookie, "[REDACTED]")
		}
		if profile.ProxyURL != "" && strings.Contains(out, profile.ProxyURL) {
			out = strings.ReplaceAll(out, profile.ProxyURL, "[REDACTED_PROXY]")
		}
	}
	return out
}
