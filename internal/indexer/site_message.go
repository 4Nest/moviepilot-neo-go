package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxSiteMessageContentRunes 单条站内信详情正文最大保留字符数（防通知超长）。
	MaxSiteMessageContentRunes = 600
	// MaxSiteMessageListPerSite 单站单次巡检最多解析的未读消息条数。
	MaxSiteMessageListPerSite = 50
)

// SiteMessage 表示从站点收件箱提取的一条未读站内信。
type SiteMessage struct {
	ID       string    `json:"id,omitempty"`
	Domain   string    `json:"domain"`
	SiteName string    `json:"site_name"`
	Title    string    `json:"title"`
	Sender   string    `json:"sender,omitempty"`
	Time     string    `json:"time,omitempty"`
	Content  string    `json:"content,omitempty"`
	URL      string    `json:"url,omitempty"`
	SentAt   time.Time `json:"-"`
}

// Fingerprint 返回用于去重持久化的稳定指纹：优先站点原生消息 ID，无 ID 时按规范化标题与时间哈希。
func (m SiteMessage) Fingerprint() string {
	dom := NormalizeDomain(m.Domain)
	if id := strings.TrimSpace(m.ID); id != "" {
		return "id:" + dom + ":" + id
	}
	sum := sha256.Sum256([]byte(
		dom + "\x00" +
			strings.TrimSpace(m.Title) + "\x00" +
			strings.TrimSpace(m.Sender) + "\x00" +
			strings.TrimSpace(m.Time),
	))
	return "hash:" + dom + ":" + hex.EncodeToString(sum[:8])
}

// SiteMessageFetchResult 表示单站未读站内信列表只读抓取结果。
type SiteMessageFetchResult struct {
	Messages    []SiteMessage `json:"messages"`
	TotalUnread int           `json:"total_unread"`
	AuthFailed  bool          `json:"auth_failed,omitempty"`
	Unsupported bool          `json:"unsupported,omitempty"`
	SkipReason  string        `json:"skip_reason,omitempty"`
	InboxURL    string        `json:"inbox_url,omitempty"`
}

var (
	reHTMLTableRow         = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr>`)
	reHTMLTableCell        = regexp.MustCompile(`(?is)<t[dh]\b[^>]*>(.*?)</t[dh]>`)
	reHTMLAnchor           = regexp.MustCompile(`(?is)<a\b[^>]*href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reViewMessageID        = regexp.MustCompile(`(?i)(?:messages\.php[^"']*?(?:action=viewmessage|pm)[^"']*?\bid=|viewmessage\.php\?[^"']*?\bid=|inbox\.php[^"']*?action=viewconv[^"']*?\bid=|notifications/(\d+)|messages/(\d+))(\d*)`)
	rePMQueryID            = regexp.MustCompile(`(?i)[?&](?:id|pmid|convid)=(\d+)`)
	rePMCheckboxID         = regexp.MustCompile(`(?i)<input\b[^>]*type=["']checkbox["'][^>]*value=["'](\d+)["']`)
	reHTMLUnreadMarker     = regexp.MustCompile(`(?i)(?:unreadpm|pm_unread|mail_new|new_pm|unread\.(?:gif|png|jpg|svg|webp)|class=["'][^"']*\bunread\b[^"']*["']|(?:title|alt)=["'][^"']*(?:未读|未讀|unread|new\s*message)[^"']*["'])`)
	reHTMLReadMarker       = regexp.MustCompile(`(?i)(?:readpm|pm_read|\bread\.(?:gif|png|jpg|svg|webp)|(?:title|alt)=["'][^"']*(?:已读|已讀|\bread\b)[^"']*["'])`)
	reHTMLDateTime         = regexp.MustCompile(`\b(20\d{2}[-/]\d{1,2}[-/]\d{1,2}(?:[T\s]\d{1,2}:\d{2}(?::\d{2})?)?)\b`)
	reHTMLFormBlock        = regexp.MustCompile(`(?is)<form\b[^>]*>.*?</form>`)
	reHTMLNavHeaderFooter  = regexp.MustCompile(`(?is)<(?:nav|header|footer|aside)\b[^>]*>.*?</(?:nav|header|footer|aside)>`)
	reSiteMsgBlockBreak    = regexp.MustCompile(`(?is)</?(?:br|p|div|li|tr|h[1-6]|blockquote|hr)\b[^>]*>`)
	reDetailTextCell       = regexp.MustCompile(`(?is)<td\b[^>]*class=["'][^"']*\btext\b[^"']*["'][^>]*>(.*?)</td>`)
	reDetailBodyDiv        = regexp.MustCompile(`(?is)<div\b[^>]*class=["'][^"']*(?:message[-_]?body|pm[-_]?content|msg[-_]?content|mail[-_]?body)[^"']*["'][^>]*>(.*?)</div>`)
	reBBCodeURLWithLabel   = regexp.MustCompile(`(?is)\[url=([^\]]+)\](.*?)\[/url\]`)
	reBBCodeSimpleTag      = regexp.MustCompile(`(?is)\[/?(?:b|i|u|s|color|size|font|center|left|right|quote|code|spoiler|img|url)(?:=[^\]]*)?\]`)
	reMultiBlankLines      = regexp.MustCompile(`\n{3,}`)
	reSensitiveQueryKV     = regexp.MustCompile(`(?i)([?&](?:passkey|authkey|token|apikey|api_key|cookie|sign|secret|key|torrent_pass|rsskey|downhash)=)[^&\s"'<>]+`)
	reSensitiveHeaderLine  = regexp.MustCompile(`(?i)\b(cookie|authorization|x-api-key)\s*[:=]\s*[^\r\n,;]+`)
	reInlineBoldTag        = regexp.MustCompile(`(?is)<(?:b|strong)\b[^>]*>.*?</(?:b|strong)>`)
	reNoUnreadMessagesHint = regexp.MustCompile(`(?i)(?:没有短讯|沒有短訊|没有未读|沒有未讀|暂无消息|暫無消息|no\s+unread\s+messages?|no\s+messages?\s+found|收件箱为空|收件箱為空)`)
)

// SanitizeSiteURL 脱敏站点链接中的敏感查询参数（如 passkey / token / apikey）。
func SanitizeSiteURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return reSensitiveQueryKV.ReplaceAllString(s, "$1***")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	q := u.Query()
	changed := false
	for k := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "passkey", "authkey", "token", "apikey", "api_key", "cookie", "sign", "secret", "key", "torrent_pass", "rsskey", "downhash":
			q.Del(k)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// SanitizeSiteAlertText 脱敏站点错误原因或消息文本中的敏感 URL 参数与凭据头。
func SanitizeSiteAlertText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reSensitiveQueryKV.ReplaceAllString(s, "$1***")
	s = reSensitiveHeaderLine.ReplaceAllString(s, "$1: ***")
	return s
}

// FetchUnreadMessages 以只读方式抓取单个站点的未读站内信列表（绝不在此阶段请求 viewmessage 标已读）。
func (e *UserDataEngine) FetchUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	if site == nil {
		return nil, fmt.Errorf("站点配置为空")
	}
	if site.Def.Public {
		return &SiteMessageFetchResult{}, nil
	}
	if strings.TrimSpace(site.Runtime.Cookie) == "" &&
		strings.TrimSpace(site.Runtime.APIKey) == "" &&
		strings.TrimSpace(site.Runtime.Token) == "" {
		return &SiteMessageFetchResult{}, nil
	}
	if cli == nil {
		cli = e.httpClient
	}
	if cli == nil {
		cli = &http.Client{Timeout: 15 * time.Second}
	}

	schema := strings.ToLower(strings.TrimSpace(firstNonEmpty(site.Def.Schema, "NexusPhp")))
	switch schema {
	case "mtorrent":
		return e.fetchMTeamUnreadMessages(ctx, cli, site)
	case "gazelle":
		return e.fetchGazelleUnreadMessages(ctx, cli, site)
	case "unit3d":
		return e.fetchUnit3DUnreadMessages(ctx, cli, site)
	case "rousipro", "sunnypt", "hdarea", "piggo", "fluxtorrent", "colapt":
		if res, ok, err := e.tryFetchJSONAPIUnreadMessages(ctx, cli, site); ok {
			return res, err
		}
		if strings.TrimSpace(site.Runtime.Cookie) == "" {
			return &SiteMessageFetchResult{}, nil
		}
		return e.fetchNexusPHPUnreadMessages(ctx, cli, site)
	default:
		return e.fetchNexusPHPUnreadMessages(ctx, cli, site)
	}
}

// FetchMessageDetail 拉取单条站内信的正文详情（仅应对确认要推送的新增未读消息调用）。
func (e *UserDataEngine) FetchMessageDetail(ctx context.Context, cli *http.Client, site *ResolvedSite, msg SiteMessage) (string, error) {
	if strings.TrimSpace(msg.Content) != "" {
		return sanitizeMessageContent(msg.Content), nil
	}
	if site == nil || strings.TrimSpace(msg.URL) == "" {
		return "", nil
	}
	if cli == nil {
		cli = e.httpClient
	}
	if cli == nil {
		cli = &http.Client{Timeout: 15 * time.Second}
	}

	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	schema := strings.ToLower(strings.TrimSpace(firstNonEmpty(site.Def.Schema, "NexusPhp")))

	if schema == "gazelle" && strings.TrimSpace(msg.ID) != "" && base != "" {
		convURL := base + "/ajax.php?action=inbox&type=viewconv&id=" + url.QueryEscape(strings.TrimSpace(msg.ID))
		return e.fetchGazelleConvDetail(ctx, cli, site, convURL)
	}

	if !isSameSiteMessageURL(base, dom, msg.URL) {
		return "", fmt.Errorf("站内信详情链接与站点域名不匹配，已拒绝访问")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, msg.URL, nil)
	if err != nil {
		return "", err
	}
	applySiteMessageHeaders(req, site, false)
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return "", rerr
	}
	if resp.StatusCode != http.StatusOK ||
		(resp.Request != nil && IsLoginRedirectURL(resp.Request.URL)) ||
		looksLikeLoginRedirect(string(body)) {
		return "", nil
	}
	return ExtractNexusPHPMessageDetail(body), nil
}

func (e *UserDataEngine) fetchMTeamUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	apiKey := strings.TrimSpace(firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token))
	if apiKey == "" {
		return &SiteMessageFetchResult{}, nil
	}
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	siteBase := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	apiBase := strings.TrimRight(firstNonEmpty(site.Def.APIURL, "https://api."+dom+"/api"), "/")
	endpoint := apiBase + "/msg/search"
	inboxURL := ""
	if siteBase != "" {
		inboxURL = siteBase + "/message"
	}

	payloads := []map[string]any{
		{"pageNumber": 1, "pageSize": 20, "type": "INBOX"},
		{"pageNumber": 1, "pageSize": 20},
	}
	var lastErr error
	for _, pl := range payloads {
		rawBody, _ := json.Marshal(pl)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("User-Agent", firstNonEmpty(site.Runtime.UA, "MoviePilot-Neo-Go/2.0"))

		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if e.verifyMTeamAPIKeyHealthy(ctx, cli, site, apiBase, apiKey) {
				return &SiteMessageFetchResult{
					Unsupported: true,
					SkipReason:  "M-Team API Key 无站内信接口权限，已跳过",
					InboxURL:    inboxURL,
				}, nil
			}
			return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("M-Team 鉴权失效（HTTP %d）", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			return &SiteMessageFetchResult{
				Unsupported: true,
				SkipReason:  "站点未开放站内信接口",
				InboxURL:    inboxURL,
			}, nil
		}
		if resp.StatusCode >= 400 {
			lastErr = fmt.Errorf("M-Team 站内信接口返回 HTTP %d", resp.StatusCode)
			continue
		}
		msgs, code, perr := ParseMTeamMessagesJSON(body, dom, siteName, inboxURL)
		if perr != nil {
			lastErr = perr
			continue
		}
		if code != "" && code != "0" {
			if code == "401" || code == "403" {
				// M-Team 开放 API Key 默认仅授权种子与个人资料接口，调用 /msg/search 会返回 code=401 Access Denied；
				// 交叉探测 /member/profile 确认 API Key 有效时视为接口不支持而非凭据失效，严防误熔断！
				if e.verifyMTeamAPIKeyHealthy(ctx, cli, site, apiBase, apiKey) {
					return &SiteMessageFetchResult{
						Unsupported: true,
						SkipReason:  "M-Team API Key 无站内信接口权限，已跳过",
						InboxURL:    inboxURL,
					}, nil
				}
				return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("M-Team 返回鉴权错误码 %s", code)
			}
			lastErr = fmt.Errorf("M-Team 返回业务码 %s", code)
			continue
		}
		return &SiteMessageFetchResult{
			Messages:    msgs,
			TotalUnread: len(msgs),
			InboxURL:    inboxURL,
		}, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &SiteMessageFetchResult{InboxURL: inboxURL}, nil
}

// verifyMTeamAPIKeyHealthy 通过 /member/profile 交叉验证 M-Team API Key 是否仍然有效，
// 用于区分「开放 API Key 不支持 /msg/search」与「API Key 真失效」，避免误熔断。
func (e *UserDataEngine) verifyMTeamAPIKeyHealthy(ctx context.Context, cli *http.Client, site *ResolvedSite, apiBase, apiKey string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/member/profile", nil)
	if err != nil {
		return false
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", firstNonEmpty(site.Runtime.UA, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"))
	resp, err := cli.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if rerr != nil {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	return jsonStr(root, "code") == "0"
}

// ParseMTeamMessagesJSON 解析 M-Team /api/msg/search 返回 JSON 并仅筛选未读消息。
func ParseMTeamMessagesJSON(body []byte, dom, siteName, inboxURL string) ([]SiteMessage, string, error) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, "", err
	}
	code := jsonStr(root, "code")
	if code != "" && code != "0" {
		return nil, code, nil
	}
	var items []any
	switch d := root["data"].(type) {
	case map[string]any:
		if arr, ok := d["data"].([]any); ok {
			items = arr
		} else if arr, ok := d["list"].([]any); ok {
			items = arr
		} else if arr, ok := d["records"].([]any); ok {
			items = arr
		}
	case []any:
		items = d
	}
	out := make([]SiteMessage, 0)
	for _, it := range items {
		row, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if !isJSONMessageUnread(row) {
			continue
		}
		title := strings.TrimSpace(jsonStr(row, "title", "subject"))
		content := sanitizeMessageContent(jsonStr(row, "context", "content", "body", "message"))
		if title == "" && content == "" {
			continue
		}
		if title == "" {
			title = truncateRunes(content, 40)
		}
		timeStr := strings.TrimSpace(jsonStr(row, "createdDate", "created_at", "added", "time"))
		sender := strings.TrimSpace(jsonStr(row, "senderUsername", "senderName", "sender", "from"))
		if sender == "0" {
			sender = "系统"
		}
		id := strings.TrimSpace(jsonStr(row, "id", "msgId"))
		out = append(out, SiteMessage{
			ID:       id,
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			Content:  content,
			URL:      SanitizeSiteURL(inboxURL),
			SentAt:   parseSiteMessageTime(timeStr),
		})
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return out, code, nil
}

func (e *UserDataEngine) fetchGazelleUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return &SiteMessageFetchResult{}, nil
	}
	inboxURL := base + "/inbox.php"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/ajax.php?action=inbox&type=inbox&sort=unread", nil)
	if err != nil {
		return nil, err
	}
	applySiteMessageHeaders(req, site, true)
	if site.Runtime.APIKey != "" {
		req.Header.Set("Authorization", site.Runtime.APIKey)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return nil, rerr
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Gazelle 站内信接口返回 HTTP %d", resp.StatusCode)
	}
	var root struct {
		Status   string `json:"status"`
		Response struct {
			Messages []map[string]any `json:"messages"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	out := make([]SiteMessage, 0)
	for _, row := range root.Response.Messages {
		if !isJSONMessageUnread(row) {
			continue
		}
		convID := strings.TrimSpace(jsonStr(row, "convId", "id"))
		title := strings.TrimSpace(html.UnescapeString(jsonStr(row, "subject", "title")))
		sender := strings.TrimSpace(jsonStr(row, "username", "sender"))
		timeStr := strings.TrimSpace(jsonStr(row, "date", "created_at"))
		msgURL := inboxURL
		if convID != "" {
			msgURL = base + "/inbox.php?action=viewconv&id=" + url.QueryEscape(convID)
		}
		if title == "" {
			title = "新站内信"
		}
		out = append(out, SiteMessage{
			ID:       convID,
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			URL:      SanitizeSiteURL(msgURL),
			SentAt:   parseSiteMessageTime(timeStr),
		})
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return &SiteMessageFetchResult{
		Messages:    out,
		TotalUnread: len(out),
		InboxURL:    inboxURL,
	}, nil
}

func (e *UserDataEngine) fetchGazelleConvDetail(ctx context.Context, cli *http.Client, site *ResolvedSite, convURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, convURL, nil)
	if err != nil {
		return "", err
	}
	applySiteMessageHeaders(req, site, true)
	if site.Runtime.APIKey != "" {
		req.Header.Set("Authorization", site.Runtime.APIKey)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil || resp.StatusCode != http.StatusOK {
		return "", rerr
	}
	var root struct {
		Response struct {
			Messages []map[string]any `json:"messages"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &root); err != nil || len(root.Response.Messages) == 0 {
		return "", nil
	}
	last := root.Response.Messages[len(root.Response.Messages)-1]
	return sanitizeMessageContent(jsonStr(last, "body", "bbBody", "content")), nil
}

func (e *UserDataEngine) fetchUnit3DUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return &SiteMessageFetchResult{}, nil
	}
	inboxURL := base + "/notifications"
	tok := strings.TrimSpace(firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token))
	if tok != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/notifications", nil)
		if err == nil {
			applySiteMessageHeaders(req, site, true)
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := cli.Do(req)
			if err == nil {
				body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
				}
				if rerr == nil && resp.StatusCode == http.StatusOK && strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
					msgs := parseGenericJSONMessages(body, dom, siteName, inboxURL)
					return &SiteMessageFetchResult{Messages: msgs, TotalUnread: len(msgs), InboxURL: inboxURL}, nil
				}
			}
		}
	}
	return &SiteMessageFetchResult{InboxURL: inboxURL}, nil
}

func (e *UserDataEngine) tryFetchJSONAPIUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, bool, error) {
	tok := strings.TrimSpace(firstNonEmpty(site.Runtime.Token, site.Runtime.APIKey))
	if tok == "" {
		return nil, false, nil
	}
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	apiBase := strings.TrimRight(firstNonEmpty(site.Def.APIURL, base), "/")
	if apiBase == "" {
		return nil, false, nil
	}
	endpoint := apiBase + "/api/v1/messages"
	if strings.HasSuffix(apiBase, "/api/v1") || strings.HasSuffix(apiBase, "/v1/api") {
		endpoint = apiBase + "/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?unread=1", nil)
	if err != nil {
		return nil, false, nil
	}
	applySiteMessageHeaders(req, site, true)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-API-Key", tok)
	resp, err := cli.Do(req)
	if err != nil {
		return nil, false, nil
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		return nil, false, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &SiteMessageFetchResult{AuthFailed: true, InboxURL: base}, true, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
	}
	trimmed := strings.TrimSpace(string(body))
	if resp.StatusCode != http.StatusOK || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) {
		return nil, false, nil
	}
	msgs := parseGenericJSONMessages(body, dom, siteName, base)
	return &SiteMessageFetchResult{Messages: msgs, TotalUnread: len(msgs), InboxURL: base}, true, nil
}

func parseGenericJSONMessages(body []byte, dom, siteName, inboxURL string) []SiteMessage {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	var items []any
	switch x := raw.(type) {
	case []any:
		items = x
	case map[string]any:
		for _, k := range []string{"data", "messages", "notifications", "items", "list"} {
			if arr, ok := x[k].([]any); ok {
				items = arr
				break
			}
			if sub, ok := x[k].(map[string]any); ok {
				for _, sk := range []string{"data", "items", "list", "messages"} {
					if arr, ok2 := sub[sk].([]any); ok2 {
						items = arr
						break
					}
				}
			}
		}
	}
	out := make([]SiteMessage, 0)
	for _, it := range items {
		row, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if !isJSONMessageUnread(row) {
			continue
		}
		dataNode := row
		if nested, ok := row["data"].(map[string]any); ok {
			dataNode = nested
		}
		title := strings.TrimSpace(firstNonEmpty(
			jsonStr(row, "title", "subject"),
			jsonStr(dataNode, "title", "subject", "heading"),
		))
		content := sanitizeMessageContent(firstNonEmpty(
			jsonStr(row, "content", "body", "message", "context"),
			jsonStr(dataNode, "body", "message", "content", "text"),
		))
		if title == "" && content == "" {
			continue
		}
		if title == "" {
			title = truncateRunes(content, 40)
		}
		timeStr := strings.TrimSpace(jsonStr(row, "created_at", "createdDate", "time", "date"))
		sender := strings.TrimSpace(firstNonEmpty(
			jsonStr(row, "sender", "sender_name", "from", "username"),
			jsonStr(dataNode, "sender", "from"),
		))
		msgURL := strings.TrimSpace(firstNonEmpty(jsonStr(row, "url", "link"), jsonStr(dataNode, "url", "link"), inboxURL))
		out = append(out, SiteMessage{
			ID:       strings.TrimSpace(jsonStr(row, "id", "uuid")),
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			Content:  content,
			URL:      SanitizeSiteURL(msgURL),
			SentAt:   parseSiteMessageTime(timeStr),
		})
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return out
}

func (e *UserDataEngine) fetchNexusPHPUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return &SiteMessageFetchResult{}, nil
	}
	if strings.TrimSpace(site.Runtime.Cookie) == "" {
		return &SiteMessageFetchResult{}, nil
	}

	inboxURL := base + "/messages.php"
	candidates := []struct {
		url             string
		strictOnlyMark  bool
	}{
		{url: base + "/messages.php?action=viewmailbox&box=1&unread=yes", strictOnlyMark: false},
		{url: base + "/messages.php", strictOnlyMark: true},
	}

	var lastErr error
	for idx, cand := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cand.url, nil)
		if err != nil {
			return nil, err
		}
		applySiteMessageHeaders(req, site, false)
		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		finalURL := resp.Request.URL
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			if idx == 0 {
				continue
			}
			return &SiteMessageFetchResult{
				Unsupported: true,
				SkipReason:  "站点未提供标准 messages.php 站内信页",
				InboxURL:    inboxURL,
			}, nil
		}
		if resp.StatusCode >= 400 {
			lastErr = fmt.Errorf("站点站内信页面返回 HTTP %d", resp.StatusCode)
			continue
		}
		if IsLoginRedirectURL(finalURL) || looksLikeLoginRedirect(string(body)) {
			return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点返回登录页，Cookie 可能已失效")
		}
		msgs := ParseNexusPHPUnreadMessagesHTML(body, base, dom, siteName, cand.strictOnlyMark)
		if len(msgs) > 0 || idx == len(candidates)-1 || reNoUnreadMessagesHint.Match(body) || strings.Contains(strings.ToLower(string(body)), "viewmailbox") {
			return &SiteMessageFetchResult{
				Messages:    msgs,
				TotalUnread: len(msgs),
				InboxURL:    inboxURL,
			}, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &SiteMessageFetchResult{InboxURL: inboxURL}, nil
}

// ParseNexusPHPUnreadMessagesHTML 解析 NexusPHP/TTG/U2 等收件箱 HTML，提取未读站内信列表。
// 当页面混杂已读标记（站点忽略 unread=yes 参数）或 strictOnlyMark=true 时，严格仅保留带未读标记的行，避免误推历史已读消息。
func ParseNexusPHPUnreadMessagesHTML(body []byte, baseURL, dom, siteName string, strictOnlyMark bool) []SiteMessage {
	cleanHTML := reScriptStyle.ReplaceAllString(string(body), " ")
	rows := reHTMLTableRow.FindAllStringSubmatch(cleanHTML, -1)
	if len(rows) == 0 {
		return nil
	}

	type parsedRow struct {
		msg        SiteMessage
		hasUnread  bool
		hasRead    bool
		boldAnchor bool
	}
	var candidates []parsedRow
	anyReadMark := false
	anyUnreadMark := false

	for _, rm := range rows {
		rowHTML := rm[1]
		if !strings.Contains(strings.ToLower(rowHTML), "viewmessage") &&
			!strings.Contains(strings.ToLower(rowHTML), "messages.php") {
			continue
		}
		cells := reHTMLTableCell.FindAllStringSubmatch(rowHTML, -1)
		if len(cells) < 2 {
			continue
		}

		// 查找站内信标题链接
		var (
			msgID      string
			title      string
			href       string
			boldAnchor bool
		)
		anchors := reHTMLAnchor.FindAllStringSubmatch(rowHTML, -1)
		for _, am := range anchors {
			h := html.UnescapeString(strings.TrimSpace(am[1]))
			hl := strings.ToLower(h)
			if !strings.Contains(hl, "viewmessage") && !strings.Contains(hl, "action=viewconv") {
				continue
			}
			rawInner := am[2]
			txt := strings.TrimSpace(htmlToReadablePlain(rawInner))
			if txt == "" {
				continue
			}
			href = h
			title = txt
			boldAnchor = reInlineBoldTag.MatchString(rawInner)
			if pm := rePMQueryID.FindStringSubmatch(h); len(pm) > 1 {
				msgID = pm[1]
			}
			break
		}
		if title == "" {
			continue
		}
		if msgID == "" {
			if cm := rePMCheckboxID.FindStringSubmatch(rowHTML); len(cm) > 1 {
				msgID = cm[1]
			}
		}

		rowLower := strings.ToLower(rm[0])
		hasUnread := reHTMLUnreadMarker.MatchString(rm[0])
		hasRead := !hasUnread && reHTMLReadMarker.MatchString(rm[0])
		// 部分站用 <tr class="unread"> 或标题 <b> 且无 read 图标标记未读
		if !hasUnread && !hasRead && (strings.Contains(rowLower, "font-weight:bold") || strings.Contains(rowLower, "font-weight: bold") || boldAnchor) {
			hasUnread = true
		}
		if hasRead {
			anyReadMark = true
		}
		if hasUnread {
			anyUnreadMark = true
		}

		// 提取发件人与时间
		var sender, timeStr string
		for _, cm := range cells {
			cellHTML := cm[1]
			cellPlain := strings.TrimSpace(htmlToReadablePlain(cellHTML))
			if cellPlain == "" || cellPlain == title || strings.Contains(cellPlain, title) {
				continue
			}
			if timeStr == "" {
				if dm := reHTMLDateTime.FindStringSubmatch(cellHTML); len(dm) > 1 {
					timeStr = strings.TrimSpace(dm[1])
					continue
				}
				if dm := reHTMLDateTime.FindStringSubmatch(cellPlain); len(dm) > 1 {
					timeStr = strings.TrimSpace(dm[1])
					continue
				}
			}
			if sender == "" && len([]rune(cellPlain)) <= 40 &&
				!strings.EqualFold(cellPlain, "unread") &&
				!strings.EqualFold(cellPlain, "read") &&
				cellPlain != "未读" && cellPlain != "未讀" && cellPlain != "已读" && cellPlain != "已讀" {
				if strings.Contains(strings.ToLower(cellHTML), "userdetails.php") ||
					strings.Contains(cellPlain, "系统") || strings.Contains(cellPlain, "系統") ||
					strings.EqualFold(cellPlain, "system") {
					sender = cellPlain
				}
			}
		}

		fullURL := resolveRelativeSiteURL(baseURL, href)
		candidates = append(candidates, parsedRow{
			msg: SiteMessage{
				ID:       msgID,
				Domain:   NormalizeDomain(dom),
				SiteName: siteName,
				Title:    title,
				Sender:   sender,
				Time:     timeStr,
				URL:      SanitizeSiteURL(fullURL),
				SentAt:   parseSiteMessageTime(timeStr),
			},
			hasUnread:  hasUnread,
			hasRead:    hasRead,
			boldAnchor: boldAnchor,
		})
	}

	requireExplicitUnread := strictOnlyMark || anyReadMark || anyUnreadMark
	out := make([]SiteMessage, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c.hasRead {
			continue
		}
		if requireExplicitUnread && !c.hasUnread {
			continue
		}
		fp := c.msg.Fingerprint()
		if seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, c.msg)
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return out
}

// ExtractNexusPHPMessageDetail 从 NexusPHP 站内信详情页 HTML 提取清洗后的纯文本正文。
func ExtractNexusPHPMessageDetail(body []byte) string {
	clean := reScriptStyle.ReplaceAllString(string(body), " ")
	clean = reHTMLFormBlock.ReplaceAllString(clean, " ")
	clean = reHTMLNavHeaderFooter.ReplaceAllString(clean, " ")

	var picked string
	if m := reDetailBodyDiv.FindStringSubmatch(clean); len(m) > 1 {
		picked = htmlBlockToReadableText(m[1])
	}
	if picked == "" {
		matches := reDetailTextCell.FindAllStringSubmatch(clean, -1)
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			cand := htmlBlockToReadableText(m[1])
			if len([]rune(cand)) > len([]rune(picked)) {
				picked = cand
			}
		}
	}
	return sanitizeMessageContent(picked)
}

func htmlBlockToReadableText(fragment string) string {
	s := reSiteMsgBlockBreak.ReplaceAllString(fragment, "\n")
	s = reHTMLTags.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, "\n")
}

func sanitizeMessageContent(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "<") && strings.Contains(s, ">") {
		s = htmlBlockToReadableText(s)
	}
	s = reBBCodeURLWithLabel.ReplaceAllString(s, "$2")
	s = reBBCodeSimpleTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = reMultiBlankLines.ReplaceAllString(s, "\n\n")
	s = SanitizeSiteAlertText(s)
	return truncateRunes(strings.TrimSpace(s), MaxSiteMessageContentRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(rs[:maxRunes])) + "…"
}

func isJSONMessageUnread(row map[string]any) bool {
	if v, ok := row["unread"]; ok && v != nil {
		return parseJSONTruth(v)
	}
	if v, ok := row["isUnread"]; ok && v != nil {
		return parseJSONTruth(v)
	}
	if v, ok := row["read_at"]; ok {
		return v == nil || strings.TrimSpace(fmt.Sprintf("%v", v)) == ""
	}
	if v, ok := row["readAt"]; ok {
		return v == nil || strings.TrimSpace(fmt.Sprintf("%v", v)) == ""
	}
	if v, ok := row["isRead"]; ok && v != nil {
		return !parseJSONTruth(v)
	}
	if v, ok := row["read"]; ok && v != nil {
		return !parseJSONTruth(v)
	}
	if v, ok := row["status"]; ok && v != nil {
		st := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", v)))
		if st == "unread" || st == "new" || st == "0" {
			return true
		}
		if st == "read" || st == "1" {
			return false
		}
	}
	// 无明确已读字段时默认视为未读（上游已按 unread 过滤）
	return true
}

func parseJSONTruth(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "1" || s == "yes" || s == "unread"
	default:
		return false
	}
}

func parseSiteMessageTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	s = strings.ReplaceAll(s, "/", "-")
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func applySiteMessageHeaders(req *http.Request, site *ResolvedSite, preferJSON bool) {
	ua := firstNonEmpty(site.Runtime.UA, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("User-Agent", ua)
	if preferJSON {
		req.Header.Set("Accept", "application/json,text/plain,*/*")
	} else {
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	}
	if ck := strings.TrimSpace(site.Runtime.Cookie); ck != "" {
		req.Header.Set("Cookie", ck)
	}
}

func resolveRelativeSiteURL(baseURL, href string) string {
	h := strings.TrimSpace(href)
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "http://") || strings.HasPrefix(h, "https://") {
		return h
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return ""
	}
	ref, err := url.Parse(h)
	if err != nil {
		return ""
	}
	return base.ResolveReference(ref).String()
}

func isSameSiteMessageURL(baseURL, domainHint, targetURL string) bool {
	tu, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || tu.Host == "" {
		return false
	}
	scheme := strings.ToLower(tu.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	targetNorm := NormalizeDomain(tu.Hostname())
	if targetNorm == "" {
		return false
	}
	if domNorm := NormalizeDomain(domainHint); domNorm != "" && (targetNorm == domNorm || strings.HasSuffix(targetNorm, "."+domNorm)) {
		return true
	}
	if bu, err := url.Parse(strings.TrimSpace(baseURL)); err == nil && bu.Host != "" {
		baseNorm := NormalizeDomain(bu.Hostname())
		if baseNorm != "" && (targetNorm == baseNorm || strings.HasSuffix(targetNorm, "."+baseNorm)) {
			return true
		}
	}
	return false
}
