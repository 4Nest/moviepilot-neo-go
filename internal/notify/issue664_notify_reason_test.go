package notify

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type issue664PlainDriver struct {
	name string
}

func (d *issue664PlainDriver) Name() string { return d.name }
func (d *issue664PlainDriver) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	return "ok-plain", nil
}
func (d *issue664PlainDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }

type issue664AdminDriver struct {
	name   string
	admins []string
}

func (d *issue664AdminDriver) Name() string { return d.name }
func (d *issue664AdminDriver) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	return "ok-admin", nil
}
func (d *issue664AdminDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }
func (d *issue664AdminDriver) ResolveAdminTargets(_ AdminRecipients) []string           { return d.admins }

func TestIssue664_SendWithOutcomeFailureReasons(t *testing.T) {
	ctx := context.Background()

	t.Run("scope_off", func(t *testing.T) {
		disp := NewDispatcher(QueueOptions{})
		scopes := DefaultGlobalNotificationScopes()
		scopes["订阅"] = NotificationScopeOff
		disp.ReplaceAllWithScopes(nil, scopes)

		outcome, err := disp.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "订阅",
			Title: "关闭分类",
		})
		if err != nil {
			t.Fatalf("scope=off 不应返回硬错误，实际 err=%v", err)
		}
		if outcome.Delivered != 0 || outcome.NoticeDispatchable || outcome.Reason != domain.NotifyReasonScopeOff {
			t.Fatalf("scope=off 结果异常: %+v", outcome)
		}
		if !strings.Contains(outcome.Message, "通知分类「订阅」") || !strings.Contains(outcome.Message, "已") || !strings.Contains(outcome.Message, "关闭") {
			t.Fatalf("scope=off 应明确提示分类已关闭，实际=%q", outcome.Message)
		}
	})

	t.Run("admin_no_channel_without_any_driver", func(t *testing.T) {
		disp := NewDispatcher(QueueOptions{})
		disp.ReplaceAllWithScopes(nil, DefaultGlobalNotificationScopes())

		outcome, err := disp.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "站点",
			Title: "站点汇总",
		})
		if !errors.Is(err, ErrChannelNotFound) || !errors.Is(err, domain.ErrNotifyChannelNotFound) {
			t.Fatalf("无内置渠道时应兼容 ErrChannelNotFound 哨兵，实际 err=%v", err)
		}
		if outcome.Delivered != 0 || outcome.NoticeDispatchable || outcome.Reason != domain.NotifyReasonAdminNoChannel {
			t.Fatalf("admin 无内置渠道结果异常: %+v", outcome)
		}
		for _, kw := range []string{"通知分类「站点」", "仅管理员", "notice.message", "内置通知渠道"} {
			if !strings.Contains(err.Error(), kw) {
				t.Fatalf("admin 无内置渠道错误信息应包含 %q，实际=%q", kw, err.Error())
			}
		}

		// 消息级 AdminOnly 且未指定 MType：文案不应出现空「」
		outcomeEmpty, errEmpty := disp.SendWithOutcome(ctx, domain.NotificationMessage{
			AdminOnly: true,
			Title:     "无分类仅管理员",
		})
		if !errors.Is(errEmpty, ErrChannelNotFound) || outcomeEmpty.Reason != domain.NotifyReasonAdminNoChannel {
			t.Fatalf("AdminOnly 空分类无渠道结果异常: outcome=%+v err=%v", outcomeEmpty, errEmpty)
		}
		if strings.Contains(errEmpty.Error(), "「」") || !strings.Contains(errEmpty.Error(), "当前通知作用域为「仅管理员」") {
			t.Fatalf("AdminOnly 空分类文案格式异常: %q", errEmpty.Error())
		}
	})

	t.Run("admin_channel_filtered", func(t *testing.T) {
		disp := NewDispatcher(QueueOptions{})
		disp.ReplaceAllWithScopes(
			[]ChannelRegistration{{
				Driver:   &issue664AdminDriver{name: "tg-main", admins: []string{"10001"}},
				Type:     "telegram",
				Switches: []string{"订阅"},
			}},
			DefaultGlobalNotificationScopes(),
		)

		outcome, err := disp.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "站点",
			Title: "被渠道开关过滤的管理员分类",
		})
		if err != nil {
			t.Fatalf("渠道开关过滤不应返回硬错误，实际 err=%v", err)
		}
		if outcome.Delivered != 0 || outcome.NoticeDispatchable || outcome.Reason != domain.NotifyReasonAdminNoChannel {
			t.Fatalf("admin 渠道开关过滤结果异常: %+v", outcome)
		}
		for _, kw := range []string{"通知分类「站点」", "仅管理员", "notice.message", "未勾选"} {
			if !strings.Contains(outcome.Message, kw) {
				t.Fatalf("admin 渠道开关过滤文案应包含 %q，实际=%q", kw, outcome.Message)
			}
		}
	})

	t.Run("admin_no_target_variants", func(t *testing.T) {
		// 1. 内置渠道不支持管理员定向（如广播 Webhook）
		dispUnsupported := NewDispatcher(QueueOptions{})
		dispUnsupported.ReplaceAllWithScopes(
			[]ChannelRegistration{{Driver: &issue664PlainDriver{name: "webhook-main"}, Type: "webhook"}},
			DefaultGlobalNotificationScopes(),
		)
		outUnsupported, err := dispUnsupported.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "站点",
			Title: "公共渠道不支持管理员定向",
		})
		if err != nil || outUnsupported.Delivered != 0 || outUnsupported.NoticeDispatchable || outUnsupported.Reason != domain.NotifyReasonAdminNoTarget {
			t.Fatalf("不支持管理员定向渠道结果异常: outcome=%+v err=%v", outUnsupported, err)
		}
		for _, kw := range []string{"通知分类「站点」", "仅管理员", "notice.message", "不支持管理员定向"} {
			if !strings.Contains(outUnsupported.Message, kw) {
				t.Fatalf("不支持管理员定向文案应包含 %q，实际=%q", kw, outUnsupported.Message)
			}
		}

		// 2. 支持管理员定向但未配置有效管理员接收目标
		dispNoTarget := NewDispatcher(QueueOptions{})
		dispNoTarget.ReplaceAllWithScopes(
			[]ChannelRegistration{{Driver: &issue664AdminDriver{name: "tg-main", admins: nil}, Type: "telegram"}},
			DefaultGlobalNotificationScopes(),
		)
		outNoTarget, err := dispNoTarget.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "站点",
			Title: "缺少管理员目标",
		})
		if err != nil || outNoTarget.Delivered != 0 || outNoTarget.NoticeDispatchable || outNoTarget.Reason != domain.NotifyReasonAdminNoTarget {
			t.Fatalf("缺少管理员目标结果异常: outcome=%+v err=%v", outNoTarget, err)
		}
		for _, kw := range []string{"通知分类「站点」", "仅管理员", "notice.message", "管理员接收目标"} {
			if !strings.Contains(outNoTarget.Message, kw) {
				t.Fatalf("缺少管理员目标文案应包含 %q，实际=%q", kw, outNoTarget.Message)
			}
		}

		// 3. 显式指定了非管理员 UserID
		dispNonAdmin := NewDispatcher(QueueOptions{})
		dispNonAdmin.ReplaceAllWithScopes(
			[]ChannelRegistration{{Driver: &issue664AdminDriver{name: "tg-main", admins: []string{"10001"}}, Type: "telegram"}},
			DefaultGlobalNotificationScopes(),
		)
		outNonAdmin, err := dispNonAdmin.SendWithOutcome(ctx, domain.NotificationMessage{
			MType:  "站点",
			UserID: "99999",
			Title:  "非管理员目标",
		})
		if err != nil || outNonAdmin.Delivered != 0 || outNonAdmin.NoticeDispatchable || outNonAdmin.Reason != domain.NotifyReasonAdminNoTarget {
			t.Fatalf("非管理员目标结果异常: outcome=%+v err=%v", outNonAdmin, err)
		}
		if !strings.Contains(outNonAdmin.Message, "不是有效管理员") {
			t.Fatalf("非管理员目标文案异常: %q", outNonAdmin.Message)
		}
	})

	t.Run("all_scope_no_channel_vs_explicit_not_found_vs_filtered", func(t *testing.T) {
		// 1. 未配置任何内置渠道（all 分类）：NoticeDispatchable=true，供上层外部转发兜底判断
		dispEmpty := NewDispatcher(QueueOptions{})
		dispEmpty.ReplaceAllWithScopes(nil, DefaultGlobalNotificationScopes())

		outNoCh, errNoCh := dispEmpty.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "订阅",
			Title: "无内置渠道",
		})
		if !errors.Is(errNoCh, ErrChannelNotFound) || outNoCh.Reason != domain.NotifyReasonNoChannel || !outNoCh.NoticeDispatchable {
			t.Fatalf("all 分类无内置渠道结果异常: outcome=%+v err=%v", outNoCh, errNoCh)
		}
		if !strings.Contains(errNoCh.Error(), "未配置可用内置通知渠道") {
			t.Fatalf("无内置渠道错误文案异常: %q", errNoCh.Error())
		}

		// 2. 显式指定未注册渠道
		outExplicit, errExplicit := dispEmpty.SendWithOutcome(ctx, domain.NotificationMessage{
			Channel: "telegram",
			MType:   "订阅",
			Title:   "指定未注册渠道",
		})
		if !errors.Is(errExplicit, ErrChannelNotFound) || outExplicit.Reason != domain.NotifyReasonExplicitChannelNotFound || outExplicit.NoticeDispatchable {
			t.Fatalf("显式指定未注册渠道结果异常: outcome=%+v err=%v", outExplicit, errExplicit)
		}
		if !strings.Contains(errExplicit.Error(), "指定通知渠道「telegram」未注册或未启用") {
			t.Fatalf("显式指定未注册渠道文案异常: %q", errExplicit.Error())
		}

		// 3. 已配置内置渠道但全部未勾选该分类开关
		dispFiltered := NewDispatcher(QueueOptions{})
		dispFiltered.ReplaceAllWithScopes(
			[]ChannelRegistration{{
				Driver:   &issue664PlainDriver{name: "tg-main"},
				Type:     "telegram",
				Switches: []string{"整理入库"},
			}},
			DefaultGlobalNotificationScopes(),
		)
		outFiltered, errFiltered := dispFiltered.SendWithOutcome(ctx, domain.NotificationMessage{
			MType: "订阅",
			Title: "分类被渠道开关过滤",
		})
		if errFiltered != nil || outFiltered.Delivered != 0 || outFiltered.Reason != domain.NotifyReasonChannelFiltered || !outFiltered.NoticeDispatchable {
			t.Fatalf("内置渠道开关过滤结果异常: outcome=%+v err=%v", outFiltered, errFiltered)
		}
		for _, kw := range []string{"没有匹配的可发送通知渠道", "未勾选「订阅」分类开关"} {
			if !strings.Contains(outFiltered.Message, kw) {
				t.Fatalf("内置渠道开关过滤文案应包含 %q，实际=%q", kw, outFiltered.Message)
			}
		}

		// 4. 显式指定已注册渠道但该渠道未勾选分类开关
		outExplicitFiltered, errExplicitFiltered := dispFiltered.SendWithOutcome(ctx, domain.NotificationMessage{
			Channel: "tg-main",
			MType:   "订阅",
			Title:   "指定渠道未勾选分类",
		})
		if errExplicitFiltered != nil || outExplicitFiltered.Delivered != 0 || outExplicitFiltered.Reason != domain.NotifyReasonChannelFiltered {
			t.Fatalf("指定渠道开关过滤结果异常: outcome=%+v err=%v", outExplicitFiltered, errExplicitFiltered)
		}
		if !strings.Contains(outExplicitFiltered.Message, "指定内置通知渠道「tg-main」未启用或未勾选「订阅」分类开关") {
			t.Fatalf("指定渠道开关过滤文案异常: %q", outExplicitFiltered.Message)
		}
	})
}
