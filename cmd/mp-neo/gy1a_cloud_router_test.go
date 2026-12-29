package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestGY1A_GY58_CloudRouterRejectsUnknownAndNonCloudSlugs 验证 multiCloudLinkResolver：
// 1) 仅对显式空 slug 或 u115/115/cloud115 路由至 115；
// 2) 对 guangya 及其官方别名路由至光鸭；
// 3) 对未知或非云 StorageSlug（local/webdav/guangya_pan/光鸭/unknown_cloud）在 ResolveDirectLink/PrewarmDirectLink
//    显式报错拒绝，在 GuardState 返回空结构体，绝不静默回退至 115。
func TestGY1A_GY58_CloudRouterRejectsUnknownAndNonCloudSlugs(t *testing.T) {
	ctx := context.Background()

	cGuangya := cloudguangya.NewClient(cloudguangya.Config{})
	c115 := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	c115.QoS().TripGuard(ctx, "115-risk-control", time.Minute)

	// 场景 A：c115=nil, cGuangya!=nil —— 校验未知 slug 绝不触发 "115 客户端未初始化"
	routerNo115 := &multiCloudLinkResolver{
		c115:     nil,
		cGuangya: cGuangya,
	}

	// 空 slug 与 115 别名兼容历史路由至 115
	for _, slug := range []string{"", "   ", "u115", "115", "cloud115", "U115"} {
		_, err := routerNo115.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: slug})
		if err == nil || !strings.Contains(err.Error(), "115 客户端未初始化") {
			t.Fatalf("slug=%q 应路由至 115，实际 err=%v", slug, err)
		}
		err = routerNo115.PrewarmDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: slug})
		if err == nil || !strings.Contains(err.Error(), "115 客户端未初始化") {
			t.Fatalf("Prewarm slug=%q 应路由至 115，实际 err=%v", slug, err)
		}
	}

	// 光鸭及其官方别名路由至光鸭客户端（未配置凭据返回光鸭错误而非 115 错误）
	for _, slug := range []string{"guangya", "GuangYa", " GUANGYA ", "guangyapan", "uguangya", "gyp", "gy"} {
		_, err := routerNo115.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: slug})
		if err == nil || strings.Contains(err.Error(), "115") || strings.Contains(err.Error(), "不支持的云盘存储类型") {
			t.Fatalf("slug=%q 应路由至光鸭客户端，实际 err=%v", slug, err)
		}
	}

	// 未知与非云 slug 必须 Fail-Closed 报错，绝不回落 115
	unknownSlugs := []string{"local", "webdav", "guangya_pan", "光鸭", "unknown_cloud", "alipan"}
	for _, slug := range unknownSlugs {
		_, err := routerNo115.ResolveDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: slug})
		if err == nil || !strings.Contains(err.Error(), "不支持的云盘存储类型") {
			t.Fatalf("ResolveDirectLink slug=%q 应返回不支持存储错误，实际 err=%v", slug, err)
		}
		if strings.Contains(err.Error(), "115") {
			t.Fatalf("ResolveDirectLink slug=%q 不得回退 115，实际 err=%v", slug, err)
		}

		err = routerNo115.PrewarmDirectLink(ctx, domain.CloudLinkRequest{StorageSlug: slug})
		if err == nil || !strings.Contains(err.Error(), "不支持的云盘存储类型") {
			t.Fatalf("PrewarmDirectLink slug=%q 应返回不支持存储错误，实际 err=%v", slug, err)
		}
	}

	// 场景 B：c115 处于风控状态时，未知/非云 slug 调用 GuardState 必须返回空结构体，不得串出 115 风控状态
	routerWith115 := &multiCloudLinkResolver{
		c115:     c115,
		cGuangya: cGuangya,
	}
	if gs := routerWith115.GuardState(ctx, "u115"); !gs.Tripped {
		t.Fatalf("预期 u115 GuardState 为 Tripped，实际=%+v", gs)
	}
	if gs := routerWith115.GuardState(ctx, ""); !gs.Tripped {
		t.Fatalf("预期空 slug 兼容查询 115 GuardState 为 Tripped，实际=%+v", gs)
	}
	for _, slug := range unknownSlugs {
		if gs := routerWith115.GuardState(ctx, slug); gs.Tripped || gs.Reason != "" || gs.FrozenP1P2 {
			t.Fatalf("未知/非云 slug=%q 的 GuardState 必须为空结构体，实际=%+v", slug, gs)
		}
	}
}
