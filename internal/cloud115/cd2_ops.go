package cloud115

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	cd2 "github.com/4Nest/moviepilot-neo-go/internal/cloud115/cd2"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// cd2BackendBranch 返回 CD2 后端；未启用返回 (nil,false,nil)，启用但初始化失败返回 (nil,true,err)。
func (c *Client) cd2BackendBranch() (CD2Backend, bool, error) {
	if c == nil {
		return nil, false, nil
	}
	b, err := c.cd2Backend()
	if b == nil && err == nil {
		return nil, false, nil
	}
	return b, true, err
}

// listDirCD2 用 CD2 GetSubFiles 列出目录（替代原 115 OpenAPI /open/ufile/files）。
func (c *Client) listDirCD2(ctx context.Context, b CD2Backend, cid, normDir string, maxItems int) ([]FileItem, error) {
	dirPath := normalizeCloudPath(normDir, true)
	if strings.TrimSpace(normDir) == "" && strings.TrimSpace(cid) != "" && strings.TrimSpace(cid) != "0" {
		if p, err := c.resolveCD2PathByID(ctx, b, cid, ""); err == nil {
			dirPath = normalizeCloudPath(p, true)
		}
	}
	entries, err := b.List(ctx, dirPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
	}
	out := make([]FileItem, 0, len(entries))
	for _, e := range entries {
		item := cd2EntryToFileItem(c.cfg.StorageSlug, cid, dirPath, e)
		if item.FileID == "" {
			continue
		}
		out = append(out, item)
		if maxItems > 0 && len(out) >= maxItems {
			break
		}
	}
	return out, nil
}

// getItemStrictCD2 用 CD2 FindFileByPath 查询指定云端路径（替代原 115 OpenAPI /open/folder/get_info）。
func (c *Client) getItemStrictCD2(ctx context.Context, b CD2Backend, normPath string) (*FileItem, error) {
	p := normalizeCloudPath(normPath, false)
	e, err := b.Stat(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
	}
	if e == nil || strings.TrimSpace(e.ID) == "" {
		c.invalidateFolderCache(p)
		return nil, nil
	}
	item := cd2EntryToFileItem(c.cfg.StorageSlug, "", p, *e)
	item.Path = normalizeCloudPath(p, item.IsDir)
	if item.Name == "" {
		item.Name = path.Base(strings.TrimSuffix(p, "/"))
	}
	if item.IsDir {
		c.putCachedFolder(&item)
	}
	return &item, nil
}

// getInfoByIDCD2 用 CD2 查询 file_id 对应元数据，并合成 115 folderInfoData（祖先链依据解析出的云盘路径）。
func (c *Client) getInfoByIDCD2(ctx context.Context, b CD2Backend, fileID string) (*folderInfoData, error) {
	p, err := c.resolveCD2PathByID(ctx, b, fileID, "")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
	}
	e, err := b.Stat(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
	}
	if e == nil || strings.TrimSpace(e.ID) == "" {
		return nil, nil
	}
	info := &folderInfoData{
		FileID:       flexString(e.ID),
		FileName:     e.Name,
		FileCategory: flexString(fileCategoryForCD2(e.IsDir)),
		SizeByte:     e.Size,
		Size:         e.Size,
		Utime:        e.ModifyTime,
		SHA1:         strings.ToUpper(strings.TrimSpace(e.SHA1)),
	}
	if info.FileName == "" {
		info.FileName = path.Base(strings.TrimSuffix(p, "/"))
	}
	// 祖先链：从云盘路径逐级构造；最近一级父目录尽量回填真实 CID（供 folderCache 联动与 tree sync 自愈）。
	rel := strings.Trim(normalizeCloudPath(p, e.IsDir), "/")
	if rel != "" {
		segs := strings.Split(rel, "/")
		parentCID := ""
		parentPath := path.Dir("/" + rel)
		if parentPath != "/" {
			if pe, perr := b.Stat(ctx, parentPath); perr == nil && pe != nil {
				parentCID = pe.ID
			}
		}
		for i := 0; i < len(segs)-1; i++ {
			ancID := flexString("")
			if i == len(segs)-2 && parentCID != "" {
				ancID = flexString(parentCID)
			}
			info.Paths = append(info.Paths, struct {
				FileID flexString `json:"file_id"`
				Name   string     `json:"file_name"`
			}{FileID: ancID, Name: segs[i]})
		}
	}
	if info.PickCode == "" {
		info.PickCode = c.pickCodeViaCookieForPath(ctx, p)
	}
	return info, nil
}

func fileCategoryForCD2(isDir bool) string {
	if isDir {
		return "0"
	}
	return "1"
}

// createFolderCD2 用 CD2 CreateFolder 创建目录。
func (c *Client) createFolderCD2(ctx context.Context, b CD2Backend, parentCID, parentPath, name string) (*FileItem, error) {
	parent := normalizeCloudPath(parentPath, true)
	if strings.TrimSpace(parentPath) == "" {
		if strings.TrimSpace(parentCID) != "" && strings.TrimSpace(parentCID) != "0" {
			p, err := c.resolveCD2PathByID(ctx, b, parentCID, "")
			if err != nil {
				return nil, err
			}
			parent = p
		} else {
			parent = "/"
		}
	}
	e, err := b.CreateFolder(ctx, parent, name)
	if err != nil {
		return nil, fmt.Errorf("%s 创建目录失败: %w", c.cfg.StorageSlug, err)
	}
	if e == nil || strings.TrimSpace(e.ID) == "" {
		return nil, fmt.Errorf("%s 创建目录未返回元数据: %s", c.cfg.StorageSlug, path.Join(parent, name))
	}
	item := cd2EntryToFileItem(c.cfg.StorageSlug, parentCID, parent, *e)
	item.IsDir = true
	item.Path = normalizeCloudPath(path.Join(parent, name), true)
	if item.Name == "" {
		item.Name = name
	}
	c.putCachedFolder(&item)
	return &item, nil
}

// renameCD2 用 CD2 RenameFile 重命名。
func (c *Client) renameCD2(ctx context.Context, b CD2Backend, fileID, newName string) error {
	p, err := c.resolveCD2PathByID(ctx, b, fileID, "")
	if err != nil {
		return err
	}
	if err := b.Rename(ctx, p, newName); err != nil {
		return err
	}
	c.invalidateFolderCacheByIDs(true, fileID)
	return nil
}

// moveWithResultCD2 用 CD2 MoveFile 批量移动。
func (c *Client) moveWithResultCD2(ctx context.Context, b CD2Backend, cleanIDs []string, destCID string) ([]string, error) {
	destPath, err := c.resolveCD2PathByID(ctx, b, destCID, "")
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(cleanIDs))
	for _, id := range cleanIDs {
		p, perr := c.resolveCD2PathByID(ctx, b, id, "")
		if perr != nil {
			return nil, perr
		}
		paths = append(paths, p)
	}
	if err := b.Move(ctx, paths, destPath); err != nil {
		if len(cleanIDs) > 0 {
			c.invalidateFolderCacheByIDs(true, cleanIDs...)
		}
		return nil, err
	}
	c.invalidateFolderCacheByIDs(true, cleanIDs...)
	return cleanIDs, nil
}

// deleteItemCD2 用 CD2 DeleteFiles 删除单个文件/目录（item.Path 已知时直接按路径，否则按 file_id 解析路径）。
func (c *Client) deleteItemCD2(ctx context.Context, b CD2Backend, item FileItem) error {
	p := strings.TrimSpace(item.Path)
	if p == "" {
		var err error
		p, err = c.resolveCD2PathByID(ctx, b, item.FileID, "")
		if err != nil {
			return err
		}
	}
	p = normalizeCloudPath(p, false)
	if err := b.Delete(ctx, []string{p}); err != nil {
		if errors.Is(err, cd2.ErrNotFound) {
			return fmt.Errorf("%w: %v", ErrNotFound, err)
		}
		return err
	}
	c.invalidateFolderCache(p)
	c.invalidateFolderCacheByIDs(item.IsDir && item.Path == "", item.FileID)
	return nil
}

// deleteIDsCD2 用 CD2 DeleteFiles 批量删除。
func (c *Client) deleteIDsCD2(ctx context.Context, b CD2Backend, cleanIDs []string) ([]string, error) {
	paths := make([]string, 0, len(cleanIDs))
	for _, id := range cleanIDs {
		p, err := c.resolveCD2PathByID(ctx, b, id, "")
		if err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	if err := b.Delete(ctx, paths); err != nil {
		if len(cleanIDs) > 0 {
			c.invalidateFolderCacheByIDs(true, cleanIDs...)
		}
		return nil, err
	}
	c.invalidateFolderCacheByIDs(true, cleanIDs...)
	return cleanIDs, nil
}

// pickCodeViaCookieForPath 在 CD2 模式下为直链解析补回 115 pick_code：
// CD2 不暴露 pick_code，但 Cookie 直链链路（保持原样）需要它；此处在需要时通过既有 Cookie 列目录接口补全。
func (c *Client) pickCodeViaCookieForPath(ctx context.Context, cloudPath string) string {
	if !c.HasHealthyCookieChannel() {
		return ""
	}
	b, err := c.cd2Backend()
	if err != nil || b == nil {
		return ""
	}
	p := normalizeCloudPath(cloudPath, false)
	e, serr := b.Stat(ctx, p)
	if serr != nil || e == nil || strings.TrimSpace(e.ID) == "" {
		return ""
	}
	parentPath := path.Dir(p)
	if parentPath == "." || parentPath == "" {
		parentPath = "/"
	}
	parentCID := "0"
	if pe, perr := b.Stat(ctx, parentPath); perr == nil && pe != nil && strings.TrimSpace(pe.ID) != "" {
		parentCID = pe.ID
	}
	items, lerr := c.listDirCookieUncached(ctx, domain.QoSP2Backfill, parentCID, parentPath, 0)
	if lerr != nil || len(items) == 0 {
		return ""
	}
	for _, it := range items {
		if strings.TrimSpace(it.FileID) == strings.TrimSpace(e.ID) && strings.TrimSpace(it.PickCode) != "" {
			return strings.TrimSpace(it.PickCode)
		}
	}
	name := strings.TrimSpace(e.Name)
	if name == "" {
		name = path.Base(p)
	}
	for _, it := range items {
		if strings.TrimSpace(it.Name) == name && strings.TrimSpace(it.PickCode) != "" {
			return strings.TrimSpace(it.PickCode)
		}
	}
	return ""
}

// resolveCD2DirectLink 用 CD2 HTTP static 地址签发直链（直链走 CD2，不经 115 pick_code）。
func (c *Client) resolveCD2DirectLink(ctx context.Context, b CD2Backend, cloudPath string) (*domain.CloudDirectLink, error) {
	p := normalizeCloudPath(cloudPath, false)
	rawURL, exp, headers, err := b.DirectURL(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
	}
	now := time.Now()
	if exp.IsZero() || exp.Before(now) {
		exp = now.Add(30 * time.Minute)
	}
	return &domain.CloudDirectLink{
		URL:        rawURL,
		Headers:    headers,
		ExpiresAt:  exp,
		Channel:    "cd2",
		ResolvedAt: now,
	}, nil
}
