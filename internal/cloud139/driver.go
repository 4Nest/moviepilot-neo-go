package cloud139

import (
	"context"
	"path"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var _ domain.CloudDriver = (*Client)(nil)

func toDomainCloudItem(it FileItem) domain.CloudItem {
	return domain.CloudItem{
		Storage:    domain.CloudSlug139,
		FileID:     it.FileID,
		ParentID:   it.ParentID,
		Name:       it.Name,
		Path:       it.Path,
		Extension:  it.Extension,
		Size:       it.Size,
		IsDir:      it.IsDir,
		ModifyTime: it.ModifyTime,
		SHA256:     it.SHA256,
	}
}

// Slug 实现 domain.CloudDriver。
func (c *Client) Slug() string {
	return domain.CloudSlug139
}

// QuotaSummary 实现 domain.CloudDriver。
func (c *Client) QuotaSummary(ctx context.Context) (*domain.CloudQuota, error) {
	q, err := c.Quota(ctx)
	if err != nil {
		return nil, err
	}
	return &domain.CloudQuota{
		Configured: q.Configured,
		Storage:    domain.CloudSlug139,
		UserID:     q.PhoneMasked,
		UserName:   q.PhoneMasked,
		TotalBytes: q.Total,
		UsedBytes:  q.Used,
		FreeBytes:  q.Available,
	}, nil
}

// ListCloudDir 实现 domain.CloudDriver。
func (c *Client) ListCloudDir(ctx context.Context, parentID, parentPath string) ([]domain.CloudItem, error) {
	normPath := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(parentPath), "/"))
	if strings.TrimSpace(parentID) == "0" && normPath == "/" {
		parentID = ""
	}
	items, err := c.ListDir(ctx, parentID, parentPath)
	if err != nil {
		return nil, err
	}
	out := make([]domain.CloudItem, 0, len(items))
	for _, it := range items {
		out = append(out, toDomainCloudItem(it))
	}
	return out, nil
}

// GetCloudItem 实现 domain.CloudDriver（优先命中缓存，未命中再回源）。
func (c *Client) GetCloudItem(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	norm := normalizeCloudPath(cloudPath)
	c.cacheMu.RLock()
	if it, ok := c.pathIndex[norm]; ok {
		c.cacheMu.RUnlock()
		d := toDomainCloudItem(it)
		return &d, nil
	}
	c.cacheMu.RUnlock()
	return c.GetCloudItemStrict(ctx, norm)
}

// GetCloudItemStrict 实现 domain.CloudDriver。
func (c *Client) GetCloudItemStrict(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	it, err := c.GetItemStrict(ctx, cloudPath)
	if err != nil || it == nil {
		return nil, err
	}
	d := toDomainCloudItem(*it)
	return &d, nil
}

// EnsureCloudFolder 实现 domain.CloudDriver。
func (c *Client) EnsureCloudFolder(ctx context.Context, cloudDir string) (*domain.CloudItem, error) {
	it, err := c.EnsureFolder(ctx, cloudDir)
	if err != nil || it == nil {
		return nil, err
	}
	d := toDomainCloudItem(*it)
	return &d, nil
}

// DeleteCloudIDs 实现 domain.CloudDriver（安全移入回收站）。
func (c *Client) DeleteCloudIDs(ctx context.Context, fileIDs []string) error {
	return c.Trash(ctx, fileIDs, false)
}

// MoveCloudIDs 实现 domain.CloudDriver。
func (c *Client) MoveCloudIDs(ctx context.Context, fileIDs []string, targetDirID string) error {
	return c.Move(ctx, fileIDs, targetDirID)
}
