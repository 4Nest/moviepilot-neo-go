package cloud115

import (
	"context"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// is115Risk911Code 判定 115 返回是否属于 911 风控验证（账号被要求人工验证）。
// 115 常见表现：JSON errno/errNo=911、文案 captcha_911，或「验证账号弹窗被拦截」。
func is115Risk911Code(code, msg string) bool {
	if strings.TrimSpace(code) == "911" {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(msg))
	if strings.Contains(low, "captcha_911") || strings.Contains(low, "captcha 911") {
		return true
	}
	if strings.Contains(low, "验证账号弹窗被拦截") || strings.Contains(low, "账号弹窗被拦截") {
		return true
	}
	return strings.Contains(low, "911") &&
		(strings.Contains(low, "风控") || strings.Contains(low, "验证") || strings.Contains(low, "verify"))
}

// note115Risk911 在任意 115 请求错误处识别 911 并立即进入全局 911 风控态 + 发卡片告警。
func (c *Client) note115Risk911(ctx context.Context, code, msg string) {
	if c == nil || c.qos == nil || !is115Risk911Code(code, msg) {
		return
	}
	c.qos.TripGuard911(ctx, "code="+strings.TrimSpace(code))
}

// notify115Risk911Soft 在 proapi 失败且 webapi 返回 911 时发送软告警（不冻结）。
func (c *Client) notify115Risk911Soft(ctx context.Context, code, msg string, proapiErr error) {
	if c == nil || c.qos == nil || !is115Risk911Code(code, msg) {
		return
	}
	detail := "code=" + strings.TrimSpace(code)
	if proapiErr != nil {
		detail = proapiErr.Error() + "; " + detail
	}
	c.qos.NotifyRisk911Observed(ctx, detail)
}

// notify115CookieAuthExpired 首次进入 Cookie 确定性失效态时发 115风控 分类告警。
func (c *Client) notify115CookieAuthExpired(code, msg string) {
	if c == nil || c.qos == nil {
		return
	}
	reason := sanitizeCookieAuthError(code, msg)
	c.qos.sendNotificationAsync(domain.NotificationMessage{
		MType:   "115风控",
		Title:   "⚠️ 115 Cookie 失效 · 115",
		Text:    "📌 状态：115 Cookie 已失效，自动任务已暂停\n💡 建议：请打开 115 App 重新扫码登录，或更新 115 Cookie 后重试\n原因：" + reason,
	})
}
