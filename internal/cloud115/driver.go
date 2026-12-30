package cloud115

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	_ domain.CloudDriver            = (*Client)(nil)
	_ domain.CloudDetailByIDer      = (*Client)(nil)
	_ domain.CloudIncrementalSyncer = (*Client)(nil)
)

func toDomain115Item(it FileItem) domain.CloudItem {
	return domain.CloudItem{
		Storage:    domain.CloudSlug115,
		FileID:     it.FileID,
		ParentID:   it.ParentCID,
		PickCode:   it.PickCode,
		Name:       it.Name,
		Path:       it.Path,
		Extension:  it.Extension,
		Size:       it.Size,
		IsDir:      it.IsDir,
		ModifyTime: it.ModifyTime,
		SHA1:       it.SHA1,
	}
}

// Slug 实现 domain.CloudDriver。
func (c *Client) Slug() string {
	return domain.CloudSlug115
}

// HasAuth 判断 115 是否至少配置了 OpenAPI 或 Cookie 通道之一。
func (c *Client) HasAuth() bool {
	if c == nil {
		return false
	}
	return c.HasOpenAPIChannel() || c.HasCookieChannel()
}

// QuotaSummary 实现 domain.CloudDriver（复用内置 usageCache）。
func (c *Client) QuotaSummary(ctx context.Context) (*domain.CloudQuota, error) {
	u, err := c.Usage(ctx)
	if err != nil {
		return nil, err
	}
	return &domain.CloudQuota{
		Configured: c.HasAuth(),
		Storage:    domain.CloudSlug115,
		TotalBytes: u.Total,
		UsedBytes:  u.Used,
		FreeBytes:  u.Available,
	}, nil
}

// ListCloudDir 实现 domain.CloudDriver。
func (c *Client) ListCloudDir(ctx context.Context, parentID, parentPath string) ([]domain.CloudItem, error) {
	items, err := c.ListDir(ctx, domain.QoSP2Backfill, parentID, parentPath)
	if err != nil {
		return nil, err
	}
	out := make([]domain.CloudItem, 0, len(items))
	for _, it := range items {
		out = append(out, toDomain115Item(it))
	}
	return out, nil
}

// GetCloudItem 实现 domain.CloudDriver（仅在受短 TTL 约束的 folderCache 命中时复用，绝不读无 TTL treeStore，CK-02）。
func (c *Client) GetCloudItem(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	norm := normalizeCloudPath(cloudPath, false)
	if cached, ok := c.getCachedFolder(norm); ok && cached != nil {
		d := toDomain115Item(*cached)
		return &d, nil
	}
	return c.GetCloudItemStrict(ctx, cloudPath)
}

// GetCloudItemStrict 实现 domain.CloudDriver。
func (c *Client) GetCloudItemStrict(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	it, err := c.GetItemStrict(ctx, cloudPath)
	if err != nil || it == nil {
		return nil, err
	}
	d := toDomain115Item(*it)
	return &d, nil
}

// GetCloudDetailByID 实现 domain.CloudDetailByIDer（委托 O(1) GetInfoByID）。
func (c *Client) GetCloudDetailByID(ctx context.Context, fileID string) (*domain.CloudItem, error) {
	info, err := c.GetInfoByID(ctx, domain.QoSP2Backfill, fileID)
	if err != nil || info == nil {
		return nil, err
	}
	full := info.FullCloudPath()
	it := info.toFileItem(c.cfg.StorageSlug, full, 0)
	if it == nil {
		return nil, ErrNotFound
	}
	d := toDomain115Item(*it)
	return &d, nil
}

// EnsureCloudFolder 实现 domain.CloudDriver。
func (c *Client) EnsureCloudFolder(ctx context.Context, cloudDir string) (*domain.CloudItem, error) {
	it, err := c.EnsureFolder(ctx, cloudDir)
	if err != nil || it == nil {
		return nil, err
	}
	d := toDomain115Item(*it)
	return &d, nil
}

// DeleteCloudIDs 实现 domain.CloudDriver。
func (c *Client) DeleteCloudIDs(ctx context.Context, fileIDs []string) error {
	return c.DeleteIDs(ctx, fileIDs)
}

// MoveCloudIDs 实现 domain.CloudDriver。
func (c *Client) MoveCloudIDs(ctx context.Context, fileIDs []string, targetDirID string) error {
	return c.Move(ctx, fileIDs, targetDirID)
}

// ListFlatRecentFiles 通过 115 OpenAPI show_dir=0&cur=0&o=user_utime&asc=0 高速扁平拉取指定目录树下最近变更文件。
// 零变更场景仅需 1 次 API 请求即可短路整棵子树，相比逐目录递归 ListDir 减少 95%+ 请求数。
func (c *Client) ListFlatRecentFiles(ctx context.Context, rootCID string, sinceTS int64, maxPages int) ([]FileItem, int64, bool, error) {
	if c == nil || !c.HasOpenAPIChannel() {
		return nil, sinceTS, false, ErrChannelUnavailable
	}
	if strings.TrimSpace(rootCID) == "" {
		rootCID = "0"
	}
	if maxPages <= 0 {
		maxPages = 5
	}
	const (
		pageSize = 200
		skewSec  = 15
	)
	cutoff := sinceTS - skewSec
	if cutoff < 0 {
		cutoff = 0
	}

	var (
		out         []FileItem
		maxTS       = sinceTS
		truncated   bool
		seen        = make(map[string]struct{})
		offset      = 0
	)
	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("cid", rootCID)
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("offset", strconv.Itoa(offset))
		q.Set("cur", "0")
		q.Set("show_dir", "0")
		q.Set("o", "user_utime")
		q.Set("asc", "0")

		raw, err := c.doOpenAPIRequest(ctx, domain.QoSP2Backfill, BucketAPI, http.MethodGet, "/open/ufile/files", q, nil, "", defaultAcceptedCodes)
		if err != nil {
			return nil, sinceTS, false, fmt.Errorf("%w: %v", ErrStorageQuery, err)
		}
		var parsed struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, sinceTS, false, err
		}
		trimmed := strings.TrimSpace(string(parsed.Data))
		if trimmed == "" || trimmed == "null" || trimmed == "{}" {
			break
		}
		var entries []struct {
			FID  flexString `json:"fid"`
			PID  flexString `json:"pid"`
			FN   string     `json:"fn"`
			FC   flexString `json:"fc"`
			FS   any        `json:"fs"`
			ICO  string     `json:"ico"`
			UPT  any        `json:"upt"`
			PC   string     `json:"pc"`
			SHA1 string     `json:"sha1"`
		}
		if err := json.Unmarshal(parsed.Data, &entries); err != nil {
			return nil, sinceTS, false, err
		}
		if len(entries) == 0 {
			break
		}

		matchedInPage := 0
		for _, entry := range entries {
			fid := strings.TrimSpace(entry.FID.String())
			if fid == "" {
				continue
			}
			if _, dup := seen[fid]; dup {
				continue
			}
			seen[fid] = struct{}{}

			upt := parseAnyInt64(entry.UPT)
			if upt > maxTS {
				maxTS = upt
			}
			// CK-08: 页内不因单条 upt <= cutoff 提前 break（防止 user_utime 与 upt 轻微失序漏检同页及后续页新文件）
			if sinceTS > 0 && upt > 0 && upt <= cutoff {
				continue
			}
			matchedInPage++
			isDir := entry.FC.String() == "0"
			ext := strings.TrimSpace(entry.ICO)
			if !isDir && ext == "" {
				ext = strings.TrimPrefix(path.Ext(entry.FN), ".")
			}
			out = append(out, FileItem{
				Storage:    c.cfg.StorageSlug,
				FileID:     fid,
				ParentCID:  strings.TrimSpace(entry.PID.String()),
				PickCode:   entry.PC,
				Name:       entry.FN,
				Size:       parseAnyInt64(entry.FS),
				SHA1:       entry.SHA1,
				IsDir:      isDir,
				Extension:  ext,
				ModifyTime: upt,
			})
		}
		if matchedInPage == 0 || len(entries) < pageSize {
			break
		}
		offset += len(entries)
		if page == maxPages-1 {
			truncated = true
		}
	}
	// CK-08: 发生分页截断时严禁前推游标越过未扫描页，保持旧游标并交由上层触发全量对账
	if truncated {
		maxTS = sinceTS
	}
	return out, maxTS, truncated, nil
}

// PollCloudChanges 实现 domain.CloudIncrementalSyncer（通过 OpenAPI show_dir=0 扁平增量拉取全盘最近变动）。
func (c *Client) PollCloudChanges(ctx context.Context, cursor int64) ([]domain.CloudChangeEvent, int64, bool, error) {
	items, nextCursor, truncated, err := c.ListFlatRecentFiles(ctx, "0", cursor, 5)
	if err != nil {
		return nil, cursor, false, err
	}
	events := make([]domain.CloudChangeEvent, 0, len(items))
	for _, it := range items {
		events = append(events, domain.CloudChangeEvent{
			Storage:    domain.CloudSlug115,
			FileID:     it.FileID,
			ParentID:   it.ParentCID,
			PickCode:   it.PickCode,
			Name:       it.Name,
			Path:       it.Path,
			Size:       it.Size,
			IsDir:      it.IsDir,
			ModifyTime: it.ModifyTime,
		})
	}
	return events, nextCursor, truncated, nil
}
