package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	AppPushProviderBark     = "bark"
	AppPushProviderWebhook  = "webhook"
	AppPushProviderGotify   = "gotify"
	AppPushProviderPushPlus = "pushplus"

	defaultBarkServer     = "https://api.day.app"
	defaultPushPlusServer = "https://www.pushplus.plus/send"
)

var (
	// ErrSSRFBlocked 表示目标地址命中 SSRF 安全拦截规则。
	ErrSSRFBlocked = errors.New("目标地址被 SSRF 安全策略拦截")
)

// SetAllowedPrivateRangesResolver 注入运行期私网/FakeIP 白名单读取器（例如读取 systemconfig / app.env 中的 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）。
func SetAllowedPrivateRangesResolver(fn func(context.Context) []string) {
	domain.SetAllowedPrivateRangesResolver(fn)
}

// ExtractAllowedPrivateRangeTokens 解析 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES（支持 JSON 数组、逗号/空白分隔 CIDR 或字符串切片）。
func ExtractAllowedPrivateRangeTokens(raw any) []string {
	return domain.ExtractAllowedPrivateRangeTokens(raw)
}

func isAllowedPrivateIP(ctx context.Context, ip net.IP) bool {
	return domain.IsAllowedPrivateIP(ctx, ip)
}

func isBlockedExternalIP(ctx context.Context, ip net.IP) bool {
	return domain.IsBlockedExternalIP(ctx, ip)
}

// IsRestrictedIP 判断 IP 是否属于回环、内网私网、链路本地、云元数据、CGNAT 或未指定地址。
func IsRestrictedIP(ip net.IP) bool {
	return domain.IsRestrictedIP(ip)
}

func isNonCanonicalNumericIPv4Host(lowHost string) bool {
	return domain.IsNonCanonicalNumericIPv4Host(lowHost)
}

// ValidateExternalURL 校验推送目标 URL 合法性并阻断内网/元数据/回环 SSRF 目标。
func ValidateExternalURL(ctx context.Context, rawURL string, allowPrivate bool) error {
	return validateExternalURL(ctx, rawURL, allowPrivate, false)
}

// ValidateExternalURLDeferDNS 与 ValidateExternalURL 相同，但对域名目标跳过本地 DNS 解析。
// 供 NetFetch 在 UseProxy=true 且将走显式代理时使用：字面私网/回环 IP、localhost 族域名与
// 非规范数字 IP 仍拦截，域名解析交给远端代理，避免本地 DNS 污染或失败误杀代理请求；
// 同时仅放行协议默认端口或显式 80/443 端口。
func ValidateExternalURLDeferDNS(ctx context.Context, rawURL string, allowPrivate bool) error {
	return validateExternalURL(ctx, rawURL, allowPrivate, true)
}

// checkProxyDeferredPort 限制代理远端解析路径的目标端口：仅放行协议默认端口（未显式指定）或显式 80/443。
func checkProxyDeferredPort(u *url.URL) error {
	switch u.Port() {
	case "", "80", "443":
		return nil
	}
	return fmt.Errorf("%w: 代理请求仅允许默认端口或 80/443，拒绝端口 %s", ErrSSRFBlocked, u.Port())
}

func validateExternalURL(ctx context.Context, rawURL string, allowPrivate bool, deferDNSToProxy bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("推送目标 URL 不能为空")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("无效 URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 仅允许 http/https 协议", ErrSSRFBlocked)
	}
	if u.User != nil {
		return fmt.Errorf("%w: 禁止 URL 内嵌用户名/密码凭据", ErrSSRFBlocked)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: 缺少主机名", ErrSSRFBlocked)
	}
	if allowPrivate {
		return nil
	}

	if deferDNSToProxy {
		// 代理路径由远端代理解析域名：仅放行协议默认端口或显式 80/443，拒绝非标端口（含字面 IP），收敛经本机代理探测宿主机非标服务的风险。
		if err := checkProxyDeferredPort(u); err != nil {
			return err
		}
	}

	lowHost := strings.ToLower(strings.TrimRight(host, "."))
	if lowHost == "" || lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") || strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
		return fmt.Errorf("%w: 禁止访问本机或内网域名 %q", ErrSSRFBlocked, host)
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		unmapped := addr.Unmap()
		if isBlockedExternalIP(ctx, net.IP(unmapped.AsSlice())) {
			return fmt.Errorf("%w: 禁止访问受限 IP %s", ErrSSRFBlocked, unmapped.String())
		}
		return nil
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedExternalIP(ctx, ip) {
			return fmt.Errorf("%w: 禁止访问受限 IP %s", ErrSSRFBlocked, ip.String())
		}
		return nil
	}
	// 显式阻断八进制/十六进制/十进制整数等非规范 IPv4 字面量（如 0177.0.0.1、2130706433、0x7f000001、127.1）
	if isNonCanonicalNumericIPv4Host(lowHost) {
		return fmt.Errorf("%w: 禁止非规范数字 IP 主机名 %q", ErrSSRFBlocked, host)
	}

	if deferDNSToProxy {
		return nil
	}

	// DNS 解析后逐一校验全部返回 IP

	resolver := net.DefaultResolver
	addrs, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("解析推送目标域名失败: %s", host)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("%w: 域名 %q 无可用解析记录", ErrSSRFBlocked, host)
	}
	for _, a := range addrs {
		if isBlockedExternalIP(ctx, a.IP) {
			return fmt.Errorf("%w: 域名 %q 解析到受限 IP", ErrSSRFBlocked, host)
		}
	}
	return nil
}

// NewSSRFSafeHTTPClient 构造在建连阶段复检解析 IP（防 DNS Rebinding）的直连安全 HTTP 客户端。
// 显式将 Proxy 设为 nil，避免宿主机 HTTP_PROXY/HTTPS_PROXY 指向本机回环或私网代理时触发 DialContext 的 SSRF 自拦截；
// 需走显式代理的链路应由调用方自行构造带 http.ProxyURL 与 CheckRedirect 外网校验的客户端。
func NewSSRFSafeHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if !allowPrivate {
				if ip := net.ParseIP(host); ip != nil {
					if isBlockedExternalIP(ctx, ip) {
						return nil, fmt.Errorf("%w: 拒绝连接受限 IP %s", ErrSSRFBlocked, ip.String())
					}
					return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				}
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				var safeIP net.IP
				for _, item := range ips {
					if isBlockedExternalIP(ctx, item.IP) {
						return nil, fmt.Errorf("%w: 域名解析包含受限地址", ErrSSRFBlocked)
					}
					if safeIP == nil {
						safeIP = item.IP
					}
				}
				if safeIP == nil {
					return nil, fmt.Errorf("%w: 无可用公网 IP", ErrSSRFBlocked)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			return ValidateExternalURL(req.Context(), req.URL.String(), allowPrivate)
		},
	}
}

// AppPushConfig 配置 Bark / Webhook / Gotify / PushPlus 通用推送适配器。
type AppPushConfig struct {
	Name                string
	Provider            string // bark | webhook | gotify | pushplus
	ServerURL           string
	Method              string // Webhook HTTP 方法（默认 POST，仅允许 GET / POST / PUT / PATCH）
	TokenOrKey          string // Bark Key / Gotify App Token / PushPlus Token / Webhook Bearer
	Headers             map[string]string
	Group               string
	Template            string // PushPlus template (html/txt/markdown)
	Priority            int    // Gotify priority
	AllowPrivateNetwork bool   // 默认 false 严防 SSRF；仅内网自建或单元测试显式放行
	HTTPClient          *http.Client
}

// NormalizeWebhookMethod 校验并归一化 Webhook HTTP 请求方法（默认 POST，白名单 GET/POST/PUT/PATCH）。
func NormalizeWebhookMethod(raw string) (string, error) {
	m := strings.ToUpper(strings.TrimSpace(raw))
	if m == "" {
		return http.MethodPost, nil
	}
	switch m {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch:
		return m, nil
	default:
		return "", fmt.Errorf("不支持的 Webhook 请求方法: %s（仅支持 GET/POST/PUT/PATCH）", m)
	}
}

func isValidHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func isSafeHTTPHeaderValue(val string) bool {
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c == '\r' || c == '\n' || c == 0 {
			return false
		}
		if c < 0x20 && c != '\t' {
			return false
		}
		if c == 0x7f {
			return false
		}
	}
	return true
}

func isBlockedWebhookHeader(canonKey string) bool {
	switch strings.ToLower(strings.TrimSpace(canonKey)) {
	case "host", "content-length", "transfer-encoding", "connection",
		"proxy-authorization", "proxy-connection", "te", "trailer", "upgrade":
		return true
	default:
		return false
	}
}

func sanitizeWebhookHeaderEntry(rawKey, rawVal string) (string, string, bool) {
	k := strings.TrimSpace(rawKey)
	if !isValidHTTPHeaderName(k) {
		return "", "", false
	}
	canonKey := http.CanonicalHeaderKey(k)
	if isBlockedWebhookHeader(canonKey) {
		return "", "", false
	}
	v := strings.TrimSpace(rawVal)
	if !isSafeHTTPHeaderValue(v) {
		return "", "", false
	}
	return canonKey, v, true
}

// ParseWebhookHeaders 解析配置中的 WEBHOOK_HEADERS（支持多行 "Key: Value" 文本、JSON 对象字符串或 map），
// 并过滤非法 Header 名、CRLF/控制字符及危险逐跳头（Host/Content-Length/Transfer-Encoding 等）。
func ParseWebhookHeaders(raw any) map[string]string {
	if raw == nil {
		return nil
	}
	out := make(map[string]string)
	addPair := func(k, v string) {
		if canonKey, cleanVal, ok := sanitizeWebhookHeaderEntry(k, v); ok {
			out[canonKey] = cleanVal
		}
	}
	switch x := raw.(type) {
	case map[string]string:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			addPair(k, x[k])
		}
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if x[k] == nil {
				continue
			}
			addPair(k, fmt.Sprint(x[k]))
		}
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return nil
		}
		if strings.HasPrefix(trimmed, "{") {
			var m map[string]any
			if err := json.Unmarshal([]byte(trimmed), &m); err == nil && len(m) > 0 {
				return ParseWebhookHeaders(m)
			}
		}
		for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			idx := strings.IndexByte(line, ':')
			if idx <= 0 {
				continue
			}
			addPair(line[:idx], line[idx+1:])
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AppPushClient 实现通用多后端 AppPush 通知发送驱动（含 SSRF 校验）。
type AppPushClient struct {
	cfg    AppPushConfig
	name   string
	client *http.Client
}

var _ ChannelDriver = (*AppPushClient)(nil)

// NewAppPushClient 构造 AppPush 通用推送客户端。
func NewAppPushClient(cfg AppPushConfig) *AppPushClient {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = firstNonEmpty(strings.ToLower(strings.TrimSpace(cfg.Provider)), "apppush")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = NewSSRFSafeHTTPClient(15*time.Second, cfg.AllowPrivateNetwork)
	}
	return &AppPushClient{
		cfg:    cfg,
		name:   name,
		client: hc,
	}
}

func (a *AppPushClient) Name() string { return a.name }

// CloseIdleConnections 释放 AppPush 底层 HTTP 空闲连接池（不影响在途请求）。
func (a *AppPushClient) CloseIdleConnections() {
	if a != nil && a.client != nil {
		a.client.CloseIdleConnections()
	}
}

// Send 按配置的 provider 分发到 Bark / Webhook / Gotify / PushPlus，发送前强制通过 SSRF 校验。
func (a *AppPushClient) Send(ctx context.Context, msg domain.NotificationMessage) (string, error) {
	if msg.AdminOnly {
		return "", nonRetryableNotifyError("公共推送渠道不支持仅管理员定向通知（Fail-Closed）")
	}
	var rendered *RenderedNotificationContent
	if msg.Content != nil {
		msg, rendered = applyStructuredContentToMessage(msg)
	}
	provider := strings.ToLower(strings.TrimSpace(a.cfg.Provider))
	switch provider {
	case AppPushProviderBark:
		return a.sendBark(ctx, msg)
	case AppPushProviderWebhook:
		return a.sendWebhook(ctx, msg, rendered)
	case AppPushProviderGotify:
		return a.sendGotify(ctx, msg)
	case AppPushProviderPushPlus:
		return a.sendPushPlus(ctx, msg, rendered)
	default:
		return "", fmt.Errorf("不支持的 AppPush 推送类型: %s", a.cfg.Provider)
	}
}

// Edit 通用单向推送渠道不支持原地更新。
func (a *AppPushClient) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return fmt.Errorf("推送渠道 %s 不支持原地编辑", a.cfg.Provider)
}

func (a *AppPushClient) sendBark(ctx context.Context, msg domain.NotificationMessage) (string, error) {
	server := strings.TrimRight(firstNonEmpty(a.cfg.ServerURL, defaultBarkServer), "/")
	key := strings.TrimSpace(a.cfg.TokenOrKey)
	if key == "" {
		return "", errors.New("Bark device_key 未配置")
	}
	endpoint := server + "/push"
	if err := ValidateExternalURL(ctx, endpoint, a.cfg.AllowPrivateNetwork); err != nil {
		return "", err
	}
	payload := map[string]any{
		"device_key": key,
		"title":      firstNonEmpty(msg.Title, "MoviePilot"),
		"body":       firstNonEmpty(msg.Text, msg.Title),
	}
	if a.cfg.Group != "" {
		payload["group"] = a.cfg.Group
	}
	if isSafeHTTPURL(msg.Link) {
		payload["url"] = strings.TrimSpace(msg.Link)
	}
	if isSafeHTTPURL(msg.Image) {
		payload["icon"] = strings.TrimSpace(msg.Image)
	}
	return a.doJSONPost(ctx, endpoint, payload, nil)
}

func (a *AppPushClient) sendWebhook(ctx context.Context, msg domain.NotificationMessage, rendered *RenderedNotificationContent) (string, error) {
	endpoint := strings.TrimSpace(a.cfg.ServerURL)
	if err := ValidateExternalURL(ctx, endpoint, a.cfg.AllowPrivateNetwork); err != nil {
		return "", err
	}
	method, err := NormalizeWebhookMethod(a.cfg.Method)
	if err != nil {
		return "", err
	}
	sentAt := time.Now().UTC().Format(time.RFC3339)
	payload := map[string]any{
		"channel":  a.name,
		"mtype":    msg.MType,
		"title":    msg.Title,
		"text":     msg.Text,
		"image":    msg.Image,
		"link":     msg.Link,
		"userid":   msg.UserID,
		"username": msg.Username,
		"sent_at":  sentAt,
	}
	if strings.TrimSpace(msg.NoticeType) != "" {
		payload["notice_type"] = strings.TrimSpace(msg.NoticeType)
	}
	if rendered != nil && len(rendered.WebhookJSON) > 0 {
		payload["content"] = rendered.WebhookJSON
	} else if msg.Content != nil {
		if structured := RenderNotificationWebhookJSON(msg.Content); len(structured) > 0 {
			payload["content"] = structured
		}
	}
	headers := make(map[string]string, len(a.cfg.Headers)+1)
	hasCustomAuth := false
	keys := make([]string, 0, len(a.cfg.Headers))
	for k := range a.cfg.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		canonKey, cleanVal, ok := sanitizeWebhookHeaderEntry(k, a.cfg.Headers[k])
		if !ok {
			continue
		}
		if strings.EqualFold(canonKey, "Authorization") {
			if cleanVal != "" {
				hasCustomAuth = true
				headers[canonKey] = cleanVal
			}
			continue
		}
		headers[canonKey] = cleanVal
	}
	if tok := strings.TrimSpace(a.cfg.TokenOrKey); tok != "" && !hasCustomAuth {
		headers["Authorization"] = "Bearer " + tok
	}
	if method == http.MethodGet {
		u, parseErr := url.Parse(endpoint)
		if parseErr != nil {
			return "", fmt.Errorf("无效 URL: %w", parseErr)
		}
		q := u.Query()
		setIfNonEmpty := func(k, v string) {
			if strings.TrimSpace(v) != "" {
				q.Set(k, v)
			}
		}
		setIfNonEmpty("channel", a.name)
		setIfNonEmpty("mtype", msg.MType)
		setIfNonEmpty("title", msg.Title)
		setIfNonEmpty("text", msg.Text)
		setIfNonEmpty("image", msg.Image)
		setIfNonEmpty("link", msg.Link)
		setIfNonEmpty("userid", msg.UserID)
		setIfNonEmpty("username", msg.Username)
		setIfNonEmpty("sent_at", sentAt)
		u.RawQuery = q.Encode()
		return a.doRequestWithID(ctx, http.MethodGet, u.String(), nil, headers)
	}
	return a.doRequestWithID(ctx, method, endpoint, payload, headers)
}

func (a *AppPushClient) sendGotify(ctx context.Context, msg domain.NotificationMessage) (string, error) {
	server := strings.TrimRight(strings.TrimSpace(a.cfg.ServerURL), "/")
	if server == "" {
		return "", errors.New("Gotify server_url 未配置")
	}
	tok := strings.TrimSpace(a.cfg.TokenOrKey)
	if tok == "" {
		return "", errors.New("Gotify app token 未配置")
	}
	endpoint := server + "/message"
	if err := ValidateExternalURL(ctx, endpoint, a.cfg.AllowPrivateNetwork); err != nil {
		return "", err
	}
	prio := a.cfg.Priority
	if prio <= 0 {
		prio = 5
	}
	payload := map[string]any{
		"title":    firstNonEmpty(msg.Title, "MoviePilot"),
		"message":  firstNonEmpty(msg.Text, msg.Title),
		"priority": prio,
	}
	return a.doJSONPost(ctx, endpoint, payload, map[string]string{
		"X-Gotify-Key": tok,
	})
}

func (a *AppPushClient) sendPushPlus(ctx context.Context, msg domain.NotificationMessage, rendered *RenderedNotificationContent) (string, error) {
	endpoint := firstNonEmpty(a.cfg.ServerURL, defaultPushPlusServer)
	tok := strings.TrimSpace(a.cfg.TokenOrKey)
	if tok == "" {
		return "", errors.New("PushPlus token 未配置")
	}
	if err := ValidateExternalURL(ctx, endpoint, a.cfg.AllowPrivateNetwork); err != nil {
		return "", err
	}
	tpl := firstNonEmpty(a.cfg.Template, "txt")
	bodyText := firstNonEmpty(msg.Text, msg.Title)
	if strings.EqualFold(tpl, "markdown") {
		if rendered != nil && rendered.Markdown != "" {
			bodyText = rendered.Markdown
		} else if msg.Content != nil {
			if md := RenderNotificationMarkdown(msg.Content); md != "" {
				bodyText = md
			}
		}
	}
	payload := map[string]any{
		"token":    tok,
		"title":    firstNonEmpty(msg.Title, "MoviePilot"),
		"content":  bodyText,
		"template": tpl,
	}
	body, err := a.doJSONPostRaw(ctx, endpoint, payload, nil)
	if err != nil {
		return "", err
	}
	var ppResp struct {
		Code json.RawMessage `json:"code"`
		Msg  string          `json:"msg"`
		Data any             `json:"data"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &ppResp); err != nil {
			return "", fmt.Errorf("PushPlus 响应 JSON 解析失败: %w", err)
		}
		codeVal, ok := parsePushPlusBizCode(ppResp.Code)
		if !ok {
			return "", &HTTPStatusError{
				Channel:    a.name,
				StatusCode: http.StatusBadGateway,
				Body:       "pushplus 响应缺少有效业务状态码",
			}
		}
		if codeVal != 200 {
			errMsg := strings.TrimSpace(ppResp.Msg)
			if tok != "" {
				errMsg = strings.ReplaceAll(errMsg, tok, "***REDACTED***")
			}
			statusCode := classifyPushPlusBizStatus(codeVal, errMsg)
			return "", &HTTPStatusError{
				Channel:    a.name,
				StatusCode: statusCode,
				Body:       fmt.Sprintf("pushplus code=%d %s", codeVal, errMsg),
			}
		}
		if ppResp.Data != nil {
			if s := strings.TrimSpace(fmt.Sprint(ppResp.Data)); s != "" && s != "<nil>" {
				return s, nil
			}
		}
	}
	return "", nil
}

func parsePushPlusBizCode(raw json.RawMessage) (int, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	trimmed = strings.Trim(trimmed, `"`)
	n, err := strconv.Atoi(strings.TrimSpace(trimmed))
	if err != nil {
		return 0, false
	}
	return n, true
}

func classifyPushPlusBizStatus(code int, msg string) int {
	lowerMsg := strings.ToLower(msg)
	if code == http.StatusTooManyRequests || code == 903 ||
		strings.Contains(lowerMsg, "rate limit") || strings.Contains(lowerMsg, "too many") ||
		strings.Contains(msg, "频繁") || strings.Contains(msg, "频率") {
		return http.StatusTooManyRequests
	}
	if (code >= 500 && code < 600) || code == 999 {
		return http.StatusBadGateway
	}
	return http.StatusBadRequest
}

func (a *AppPushClient) doJSONPost(ctx context.Context, endpoint string, payload any, extraHeaders map[string]string) (string, error) {
	return a.doRequestWithID(ctx, http.MethodPost, endpoint, payload, extraHeaders)
}

func (a *AppPushClient) doRequestWithID(ctx context.Context, method, endpoint string, payload any, extraHeaders map[string]string) (string, error) {
	body, err := a.doRequestRaw(ctx, method, endpoint, payload, extraHeaders)
	if err != nil {
		return "", err
	}
	var idResp struct {
		ID any `json:"id"`
	}
	if json.Unmarshal(body, &idResp) == nil && idResp.ID != nil {
		return fmt.Sprint(idResp.ID), nil
	}
	return "", nil
}

func (a *AppPushClient) doJSONPostRaw(ctx context.Context, endpoint string, payload any, extraHeaders map[string]string) ([]byte, error) {
	return a.doRequestRaw(ctx, http.MethodPost, endpoint, payload, extraHeaders)
}

func (a *AppPushClient) doRequestRaw(ctx context.Context, method, endpoint string, payload any, extraHeaders map[string]string) ([]byte, error) {
	var bodyReader io.Reader
	hasJSONBody := payload != nil && method != http.MethodGet
	if hasJSONBody {
		rawReq, err := json.Marshal(payload)
		if err != nil {
			return nil, errors.New("推送载荷序列化失败")
		}
		bodyReader = bytes.NewReader(rawReq)
	}
	var wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wroteRequest.Store(true)
			}
		},
	}
	tracedCtx := httptrace.WithClientTrace(ctx, trace)
	req, err := http.NewRequestWithContext(tracedCtx, method, endpoint, bodyReader)
	if err != nil {
		return nil, errors.New("构造推送请求失败")
	}
	if hasJSONBody {
		req.Header.Set("Content-Type", "application/json")
	}
	if len(extraHeaders) > 0 {
		hdrKeys := make([]string, 0, len(extraHeaders))
		for k := range extraHeaders {
			hdrKeys = append(hdrKeys, k)
		}
		sort.Strings(hdrKeys)
		for _, k := range hdrKeys {
			if canonKey, cleanVal, ok := sanitizeWebhookHeaderEntry(k, extraHeaders[k]); ok {
				req.Header.Set(canonKey, cleanVal)
			}
		}
	}
	resp, err := a.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrSSRFBlocked) {
			return nil, err
		}
		sanitized := unwrapSanitizedNetErr(err, a.cfg.TokenOrKey)
		if wroteRequest.Load() {
			return nil, &AmbiguousDeliveryError{
				Channel: a.name,
				Method:  method,
				Err:     sanitized,
			}
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("推送通道 %s 网络请求取消: %w", a.name, ctx.Err())
		}
		return nil, fmt.Errorf("推送通道 %s 网络请求失败: %w", a.name, sanitized)
	}
	defer resp.Body.Close()

	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		sanitized := unwrapSanitizedNetErr(rerr, a.cfg.TokenOrKey)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if wroteRequest.Load() {
				return nil, &AmbiguousDeliveryError{
					Channel: a.name,
					Method:  method,
					Err:     sanitized,
				}
			}
			return nil, fmt.Errorf("推送通道 %s 读取响应失败: %w", a.name, sanitized)
		}
		return nil, &HTTPStatusError{
			Channel:    a.name,
			StatusCode: resp.StatusCode,
			Body:       fmt.Sprintf("读取响应失败: %v", sanitized),
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyStr := strings.TrimSpace(string(body))
		if tok := strings.TrimSpace(a.cfg.TokenOrKey); tok != "" {
			bodyStr = strings.ReplaceAll(bodyStr, tok, "***REDACTED***")
		}
		return nil, &HTTPStatusError{
			Channel:    a.name,
			StatusCode: resp.StatusCode,
			Body:       bodyStr,
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	return body, nil
}
