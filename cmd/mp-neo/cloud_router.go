package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func normalizeCloudStorageSlug(raw string) string {
	return domain.NormalizeCloudStorageSlug(raw)
}

// multiCloudLinkResolver 在 L4 统一充当 CloudRegistry 与 domain.CloudLinkResolver，
// 按规范 StorageSlug 路由至 115 / 移动云盘 / 光鸭云盘及后续注册的 domain.CloudDriver，
// 保持 L2 internal/cloud115、internal/cloud139、internal/cloudguangya、internal/strm、internal/mediaproxy 严格零互导。
type multiCloudLinkResolver struct {
	c115     *cloud115.Client
	c139     *cloud139.Client
	cGuangya *cloudguangya.Client
	cGDrive  *cloudgdrive.Client
	extra    map[string]domain.CloudDriver
}

var _ domain.CloudLinkResolver = (*multiCloudLinkResolver)(nil)

// Driver 返回对应存储标识的统一 domain.CloudDriver，集中收敛所有多云分支调度。
func (r *multiCloudLinkResolver) Driver(storageSlug string) (domain.CloudDriver, error) {
	if r == nil {
		return nil, errors.New("cloud registry 未初始化")
	}
	slug := normalizeCloudStorageSlug(storageSlug)
	if r.extra != nil {
		if drv, ok := r.extra[slug]; ok && drv != nil {
			return drv, nil
		}
	}
	switch slug {
	case domain.CloudSlug139:
		if r.c139 == nil {
			return nil, errors.New("移动云盘客户端未初始化")
		}
		return r.c139, nil
	case domain.CloudSlugGuangya:
		if r.cGuangya == nil {
			return nil, errors.New("光鸭云盘客户端未初始化")
		}
		return r.cGuangya, nil
	case domain.CloudSlugGDrive:
		if r.cGDrive == nil {
			return nil, errors.New("Google Drive 客户端未初始化")
		}
		return r.cGDrive, nil
	case "", domain.CloudSlug115:
		// 显式空 slug 兼容历史未填 storage_slug 的 115 调用；未知或非云存储一律 Fail-Closed 拒绝。
		if r.c115 == nil {
			return nil, errors.New("115 客户端未初始化")
		}
		return r.c115, nil
	default:
		return nil, fmt.Errorf("不支持的云盘存储类型: %s", strings.TrimSpace(storageSlug))
	}
}

// Register 允许动态注册额外云盘驱动（如未来 123/夸克），L4 路由零复制粘贴。
func (r *multiCloudLinkResolver) Register(drv domain.CloudDriver) {
	if r == nil || drv == nil {
		return
	}
	slug := normalizeCloudStorageSlug(drv.Slug())
	if slug == "" {
		return
	}
	if r.extra == nil {
		r.extra = make(map[string]domain.CloudDriver)
	}
	r.extra[slug] = drv
}

func (r *multiCloudLinkResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	drv, err := r.Driver(req.StorageSlug)
	if err != nil {
		return nil, err
	}
	return drv.ResolveDirectLink(ctx, req)
}

func (r *multiCloudLinkResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	drv, err := r.Driver(req.StorageSlug)
	if err != nil {
		return err
	}
	return drv.PrewarmDirectLink(ctx, req)
}

func (r *multiCloudLinkResolver) GuardState(ctx context.Context, storageSlug string) domain.CloudGuardState {
	drv, err := r.Driver(storageSlug)
	if err != nil {
		return domain.CloudGuardState{}
	}
	return drv.GuardState(ctx, storageSlug)
}

// MultiPlaybackEnabled 透传 115 多端分身播放开关给 mediaproxy.LinkCache。
func (r *multiCloudLinkResolver) MultiPlaybackEnabled() bool {
	if r == nil || r.c115 == nil {
		return false
	}
	return r.c115.MultiPlaybackEnabled()
}
