package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func normalizeCloudStorageSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "115", "u115", "cloud115":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return "u139"
	case "guangya", "guangyapan", "uguangya", "gyp", "gy":
		return "guangya"
	default:
		return s
	}
}

// multiCloudLinkResolver 在 L4 统一实现 domain.CloudLinkResolver，按 StorageSlug 路由至 115 / 移动云盘 / 光鸭云盘，
// 保持 L2 internal/cloud115、internal/cloud139、internal/cloudguangya、internal/strm、internal/mediaproxy 严格零互导。
type multiCloudLinkResolver struct {
	c115    *cloud115.Client
	c139    *cloud139.Client
	cGuangya *cloudguangya.Client
}

var _ domain.CloudLinkResolver = (*multiCloudLinkResolver)(nil)

func (r *multiCloudLinkResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	if r == nil {
		return nil, errors.New("cloud link resolver 未初始化")
	}
	switch normalizeCloudStorageSlug(req.StorageSlug) {
	case "u139":
		if r.c139 == nil {
			return nil, errors.New("移动云盘客户端未初始化")
		}
		return r.c139.ResolveDirectLink(ctx, req)
	case "guangya":
		if r.cGuangya == nil {
			return nil, errors.New("光鸭云盘客户端未初始化")
		}
		return r.cGuangya.ResolveDirectLink(ctx, req)
	case "", "u115":
		// 显式空 slug 兼容历史未填 storage_slug 的 115 调用；未知或非云存储一律 Fail-Closed 拒绝。
		if r.c115 == nil {
			return nil, errors.New("115 客户端未初始化")
		}
		return r.c115.ResolveDirectLink(ctx, req)
	default:
		return nil, fmt.Errorf("不支持的云盘存储类型: %s", strings.TrimSpace(req.StorageSlug))
	}
}

func (r *multiCloudLinkResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	if r == nil {
		return errors.New("cloud link resolver 未初始化")
	}
	switch normalizeCloudStorageSlug(req.StorageSlug) {
	case "u139":
		if r.c139 == nil {
			return errors.New("移动云盘客户端未初始化")
		}
		return r.c139.PrewarmDirectLink(ctx, req)
	case "guangya":
		if r.cGuangya == nil {
			return errors.New("光鸭云盘客户端未初始化")
		}
		return r.cGuangya.PrewarmDirectLink(ctx, req)
	case "", "u115":
		if r.c115 == nil {
			return errors.New("115 客户端未初始化")
		}
		return r.c115.PrewarmDirectLink(ctx, req)
	default:
		return fmt.Errorf("不支持的云盘存储类型: %s", strings.TrimSpace(req.StorageSlug))
	}
}

func (r *multiCloudLinkResolver) GuardState(ctx context.Context, storageSlug string) domain.CloudGuardState {
	if r == nil {
		return domain.CloudGuardState{}
	}
	switch normalizeCloudStorageSlug(storageSlug) {
	case "u139":
		if r.c139 != nil {
			return r.c139.GuardState(ctx, storageSlug)
		}
		return domain.CloudGuardState{}
	case "guangya":
		if r.cGuangya != nil {
			return r.cGuangya.GuardState(ctx, storageSlug)
		}
		return domain.CloudGuardState{}
	case "", "u115":
		if r.c115 != nil {
			return r.c115.GuardState(ctx, storageSlug)
		}
		return domain.CloudGuardState{}
	default:
		return domain.CloudGuardState{}
	}
}

// MultiPlaybackEnabled 透传 115 多端分身播放开关给 mediaproxy.LinkCache。
func (r *multiCloudLinkResolver) MultiPlaybackEnabled() bool {
	if r == nil || r.c115 == nil {
		return false
	}
	return r.c115.MultiPlaybackEnabled()
}
