package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FeishuMessage 表示待渲染发送给飞书的统一消息模型。
type FeishuMessage struct {
	EventType string `json:"event_type"`
	MType     string `json:"mtype,omitempty"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	Image     string `json:"image,omitempty"`
	Link      string `json:"link,omitempty"`
	Username  string `json:"username,omitempty"`
	Channel   string `json:"channel,omitempty"`
	Timestamp time.Time
}

// FeishuSendResult 记录单次飞书 Webhook 投递结果。
type FeishuSendResult struct {
	Success    bool   `json:"success"`
	HTTPStatus int    `json:"http_status"`
	Code       int    `json:"code"`
	Msg        string `json:"msg,omitempty"`
	LatencyMs  int64  `json:"latency_ms"`
}

// FeishuClient 负责构造飞书签名、渲染卡片/富文本/纯文本载荷并执行受 SSRF 防护与禁重定向保护的 HTTP 投递。
type FeishuClient struct {
	HTTPClient *http.Client
	NowFunc    func() time.Time

	initOnce  sync.Once
	pooledCli *http.Client
}

func forbidFeishuRedirect(_ *http.Request, _ []*http.Request) error {
	return errors.New("飞书 Webhook 请求禁止重定向")
}

func safeFeishuDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, errors.New("无效的飞书 Webhook 目标地址")
	}
	dialer := &net.Dialer{
		Timeout:   8 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if ipAddr, perr := netip.ParseAddr(host); perr == nil {
		if isBlockedFeishuIP(ipAddr) {
			return nil, fmt.Errorf("禁止连接回环、链路本地或云元数据地址: %s", ipAddr.String())
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.String(), port))
	}

	resolved, rerr := net.DefaultResolver.LookupIPAddr(ctx, host)
	if rerr != nil || len(resolved) == 0 {
		return nil, errors.New("解析飞书 Webhook 主机失败")
	}
	var allowed []netip.Addr
	for _, r := range resolved {
		if a, ok := netip.AddrFromSlice(r.IP); ok {
			if isBlockedFeishuIP(a) {
				return nil, fmt.Errorf("飞书 Webhook 域名解析至受限地址: %s", a.Unmap().String())
			}
			allowed = append(allowed, a.Unmap())
		}
	}
	if len(allowed) == 0 {
		return nil, errors.New("飞书 Webhook 主机无可用连接地址")
	}
	var lastErr error
	for _, a := range allowed {
		conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(a.String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	return nil, lastErr
}

func (c *FeishuClient) client() *http.Client {
	c.initOnce.Do(func() {
		if c.HTTPClient != nil {
			cli := *c.HTTPClient
			cli.CheckRedirect = forbidFeishuRedirect
			c.pooledCli = &cli
			return
		}
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           safeFeishuDialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 12 * time.Second,
		}
		c.pooledCli = &http.Client{
			Transport:     tr,
			Timeout:       15 * time.Second,
			CheckRedirect: forbidFeishuRedirect,
		}
	})
	return c.pooledCli
}

func (c *FeishuClient) now() time.Time {
	if c != nil && c.NowFunc != nil {
		return c.NowFunc()
	}
	return time.Now()
}

// GenFeishuSign 按飞书自定义机器人 v2 官方规范计算 HMAC-SHA256 签名：
// stringToSign = fmt.Sprintf("%d\n%s", timestamp, secret)
// 以 stringToSign 作为 HMAC-SHA256 的 key，对空内容计算摘要再 Base64 编码。
func GenFeishuSign(secret string, timestamp int64) string {
	stringToSign := fmt.Sprintf("%d\n%s", timestamp, secret)
	mac := hmac.New(sha256.New, []byte(stringToSign))
	_, _ = mac.Write(nil)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// BuildFeishuPayload 根据机器人格式与消息内容构建飞书 Webhook JSON 载荷。
func BuildFeishuPayload(bot BotConfig, msg FeishuMessage, webBaseURL string, now time.Time) map[string]any {
	title := strings.TrimSpace(msg.Title)
	if title == "" {
		title = "MoviePilot 通知"
	}
	body := strings.TrimSpace(msg.Text)
	if bot.KeywordHint != "" && !strings.Contains(title, bot.KeywordHint) && !strings.Contains(body, bot.KeywordHint) {
		if body != "" {
			body += "\n"
		}
		body += bot.KeywordHint
	}

	linkURL := strings.TrimSpace(msg.Link)
	if linkURL == "" && bot.ShowLinkBtn && strings.TrimSpace(webBaseURL) != "" {
		linkURL = strings.TrimRight(strings.TrimSpace(webBaseURL), "/")
	}

	var payload map[string]any
	switch bot.MsgFormat {
	case "text":
		payload = buildTextPayload(bot, title, body, linkURL)
	case "post":
		payload = buildPostPayload(bot, title, body, linkURL)
	default:
		payload = buildInteractiveCardPayload(bot, msg, title, body, linkURL, now)
	}

	if strings.TrimSpace(bot.Secret) != "" {
		ts := now.Unix()
		payload["timestamp"] = strconv.FormatInt(ts, 10)
		payload["sign"] = GenFeishuSign(bot.Secret, ts)
	}
	return payload
}

func parseAtUsers(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	})
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func formatAtTags(bot BotConfig) string {
	var parts []string
	if bot.AtAll {
		parts = append(parts, `<at id="all"></at>`)
	}
	for _, uid := range parseAtUsers(bot.AtUserIDs) {
		parts = append(parts, fmt.Sprintf(`<at id="%s"></at>`, uid))
	}
	return strings.Join(parts, " ")
}

func formatTextAtTags(bot BotConfig) string {
	var parts []string
	if bot.AtAll {
		parts = append(parts, `<at user_id="all">所有人</at>`)
	}
	for _, uid := range parseAtUsers(bot.AtUserIDs) {
		parts = append(parts, fmt.Sprintf(`<at user_id="%s"></at>`, uid))
	}
	return strings.Join(parts, " ")
}

func buildTextPayload(bot BotConfig, title, body, linkURL string) map[string]any {
	var sb strings.Builder
	if at := formatTextAtTags(bot); at != "" {
		sb.WriteString(at)
		sb.WriteString("\n")
	}
	sb.WriteString("【")
	sb.WriteString(title)
	sb.WriteString("】")
	if body != "" {
		sb.WriteString("\n")
		sb.WriteString(body)
	}
	if linkURL != "" {
		sb.WriteString("\n详情链接: ")
		sb.WriteString(linkURL)
	}
	return map[string]any{
		"msg_type": "text",
		"content": map[string]any{
			"text": sb.String(),
		},
	}
}

func buildPostPayload(bot BotConfig, title, body, linkURL string) map[string]any {
	lines := make([][]map[string]any, 0, 8)
	if bot.AtAll {
		lines = append(lines, []map[string]any{{"tag": "at", "user_id": "all"}})
	} else if users := parseAtUsers(bot.AtUserIDs); len(users) > 0 {
		row := make([]map[string]any, 0, len(users))
		for _, uid := range users {
			row = append(row, map[string]any{"tag": "at", "user_id": uid})
		}
		lines = append(lines, row)
	}
	if body != "" {
		for _, ln := range strings.Split(body, "\n") {
			lines = append(lines, []map[string]any{{"tag": "text", "text": ln}})
		}
	}
	if linkURL != "" {
		lines = append(lines, []map[string]any{
			{"tag": "a", "text": "打开 MoviePilot 查看详情", "href": linkURL},
		})
	}
	return map[string]any{
		"msg_type": "post",
		"content": map[string]any{
			"post": map[string]any{
				"zh_cn": map[string]any{
					"title":   title,
					"content": lines,
				},
			},
		},
	}
}

func pickCardTemplate(bot BotConfig, msg FeishuMessage) string {
	if bot.CardTemplate != "" && bot.CardTemplate != "auto" {
		return bot.CardTemplate
	}
	combined := strings.ToLower(msg.EventType + " " + msg.MType + " " + msg.Title)
	switch {
	case strings.Contains(combined, "失败") || strings.Contains(combined, "异常") || strings.Contains(combined, "错误") || strings.Contains(combined, "error"):
		return "red"
	case strings.Contains(combined, "入库") || strings.Contains(combined, "transfer.complete") || strings.Contains(combined, "完成"):
		return "green"
	case strings.Contains(combined, "订阅") || strings.Contains(combined, "subscribe") || strings.Contains(combined, "求片") || strings.Contains(combined, "审批"):
		return "purple"
	case strings.Contains(combined, "下载") || strings.Contains(combined, "download"):
		return "blue"
	case strings.Contains(combined, "测试") || strings.Contains(combined, "test"):
		return "indigo"
	default:
		return "wathet"
	}
}

func eventLabel(evType string) string {
	switch evType {
	case "transfer.complete":
		return "整理入库"
	case "download.added":
		return "新增下载"
	case "subscribe.matched":
		return "订阅命中"
	case "notice.message":
		return "系统通知"
	case "workflow":
		return "工作流推送"
	case "mcp":
		return "MCP 推送"
	case "test":
		return "连通测试"
	default:
		if evType == "" {
			return "系统通知"
		}
		return evType
	}
}

func buildInteractiveCardPayload(bot BotConfig, msg FeishuMessage, title, body, linkURL string, now time.Time) map[string]any {
	elements := make([]map[string]any, 0, 5)

	var mdParts []string
	if at := formatAtTags(bot); at != "" {
		mdParts = append(mdParts, at)
	}
	if body != "" {
		mdParts = append(mdParts, body)
	}
	if len(mdParts) > 0 {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": strings.Join(mdParts, "\n"),
		})
	}

	if linkURL != "" {
		elements = append(elements, map[string]any{
			"tag": "action",
			"actions": []map[string]any{
				{
					"tag": "button",
					"text": map[string]any{
						"tag":     "plain_text",
						"content": "打开 MoviePilot 查看",
					},
					"type": "primary",
					"url":  linkURL,
				},
			},
		})
	}

	metaParts := []string{"MoviePilot-Neo", eventLabel(msg.EventType)}
	if msg.MType != "" {
		metaParts = append(metaParts, msg.MType)
	}
	if msg.Username != "" {
		metaParts = append(metaParts, "用户: "+msg.Username)
	}
	metaParts = append(metaParts, now.Format("2006-01-02 15:04:05"))

	elements = append(elements, map[string]any{
		"tag": "hr",
	})
	elements = append(elements, map[string]any{
		"tag": "note",
		"elements": []map[string]any{
			{
				"tag":     "plain_text",
				"content": strings.Join(metaParts, " · "),
			},
		},
	})

	return map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"config": map[string]any{
				"wide_screen_mode": true,
				"enable_forward":   true,
			},
			"header": map[string]any{
				"template": pickCardTemplate(bot, msg),
				"title": map[string]any{
					"tag":     "plain_text",
					"content": title,
				},
			},
			"elements": elements,
		},
	}
}

// Send 执行飞书 Webhook 投递，并在网络/5xx 瞬时异常时按配置重试。
func (c *FeishuClient) Send(ctx context.Context, bot BotConfig, msg FeishuMessage, webBaseURL string, timeoutSec, maxRetries int) FeishuSendResult {
	if timeoutSec <= 0 {
		timeoutSec = 10
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	httpCli := c.client()

	start := time.Now()
	var lastRes FeishuSendResult

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt*400) * time.Millisecond
			select {
			case <-ctx.Done():
				lastRes.Msg = "发送被取消: " + ctx.Err().Error()
				lastRes.LatencyMs = time.Since(start).Milliseconds()
				return lastRes
			case <-time.After(backoff):
			}
		}

		payload := BuildFeishuPayload(bot, msg, webBaseURL, c.now())
		rawBody, err := json.Marshal(payload)
		if err != nil {
			return FeishuSendResult{
				Success:   false,
				Msg:       "序列化飞书消息失败: " + err.Error(),
				LatencyMs: time.Since(start).Milliseconds(),
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, bot.WebhookURL, bytes.NewReader(rawBody))
		if err != nil {
			cancel()
			return FeishuSendResult{
				Success:   false,
				Msg:       "构造请求失败: " + err.Error(),
				LatencyMs: time.Since(start).Milliseconds(),
			}
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", "MoviePilot-Neo-FeishuWebhook/"+pluginVersion)

		resp, err := httpCli.Do(req)
		if err != nil {
			cancel()
			lastRes = FeishuSendResult{
				Success:   false,
				Msg:       "请求飞书 Webhook 失败: " + err.Error(),
				LatencyMs: time.Since(start).Milliseconds(),
			}
			continue
		}

		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		cancel()

		lastRes = parseFeishuResponse(resp.StatusCode, respBytes, time.Since(start).Milliseconds())
		if lastRes.Success {
			return lastRes
		}
		// 仅对 5xx 或频控 9499/429 重试；参数/签名/关键词错误不重试
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && lastRes.Code != 9499 {
			return lastRes
		}
	}
	return lastRes
}

func parseFeishuResponse(httpStatus int, body []byte, latencyMs int64) FeishuSendResult {
	res := FeishuSendResult{
		HTTPStatus: httpStatus,
		LatencyMs:  latencyMs,
	}
	var parsed struct {
		Code       int    `json:"code"`
		StatusCode int    `json:"StatusCode"`
		Msg        string `json:"msg"`
		StatusMsg  string `json:"StatusMessage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		if httpStatus >= 200 && httpStatus < 300 {
			res.Success = true
			res.Msg = "ok"
			return res
		}
		res.Success = false
		res.Msg = fmt.Sprintf("HTTP %d: %s", httpStatus, strings.TrimSpace(string(body)))
		return res
	}

	code := parsed.Code
	if code == 0 && parsed.StatusCode != 0 {
		code = parsed.StatusCode
	}
	msg := parsed.Msg
	if msg == "" {
		msg = parsed.StatusMsg
	}
	res.Code = code

	if httpStatus >= 200 && httpStatus < 300 && code == 0 {
		res.Success = true
		if msg == "" {
			msg = "ok"
		}
		res.Msg = msg
		return res
	}

	res.Success = false
	hint := diagnoseFeishuErrorCode(code)
	if hint != "" {
		res.Msg = fmt.Sprintf("飞书返回错误(%d): %s（%s）", code, msg, hint)
	} else {
		res.Msg = fmt.Sprintf("飞书返回错误(HTTP %d / code %d): %s", httpStatus, code, msg)
	}
	return res
}

func diagnoseFeishuErrorCode(code int) string {
	switch code {
	case 19021:
		return "签名校验失败，请检查群机器人安全设置中的签名密钥是否一致"
	case 19022:
		return "IP 白名单限制，请将 NAS 出口 IP 加入飞书机器人白名单"
	case 19024:
		return "未命中自定义关键词，请在机器人配置中填写「关键词提示」或在飞书关闭关键词限制"
	case 9499:
		return "触发飞书频控或请求参数异常"
	default:
		return ""
	}
}
