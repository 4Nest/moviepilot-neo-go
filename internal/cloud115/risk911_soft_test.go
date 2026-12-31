package cloud115

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestResolveViaCookieWebAPI911SoftAlertWithoutFreezeAndThrottle(t *testing.T) {
	cli, _, cleanup := newCookieLinkTestClient(t, AppTV,
		`{"state":false,"code":590031,"error":"服务异常"}`,
		`{"state":false,"code":911,"error":"账号异常，请登录手机App验证激活。"}`,
	)
	defer cleanup()

	notifier := &enqueuingNotifier{}
	cli.qos.notifier = notifier
	req := domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc-soft-alert",
		Priority:    domain.QoSP2Backfill,
	}
	if _, err := cli.ResolveDirectLink(context.Background(), req); err == nil {
		t.Fatal("期望直链解析失败")
	}
	if notifier.enqueueCalls.Load() != 1 {
		t.Fatalf("proapi 失败 + webapi 911 应发送 1 条软告警，实际 %d", notifier.enqueueCalls.Load())
	}
	if cli.GuardState(context.Background(), "u115").Risk911 {
		t.Fatal("软告警不应置全局 911 冻结态")
	}
	if _, err := cli.ResolveDirectLink(context.Background(), req); err == nil {
		t.Fatal("第二次解析期望失败")
	}
	if notifier.enqueueCalls.Load() != 1 {
		t.Fatalf("30 分钟节流内不应重复发送软告警，实际 %d", notifier.enqueueCalls.Load())
	}
}
