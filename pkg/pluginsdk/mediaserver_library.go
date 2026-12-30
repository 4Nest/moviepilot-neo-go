package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxMediaServerItemImageBytes 为宿主条目图片原始字节代理单次允许读取的最大字节数（8 MiB）。
	MaxMediaServerItemImageBytes int64 = 8 << 20
	// MaxMediaServerLibraryPrimaryImageBytes 为宿主媒体库主封面上传单次允许接收的最大字节数（20 MiB）。
	MaxMediaServerLibraryPrimaryImageBytes int64 = 20 << 20

	mediaServerArtworkUploadMinTimeout = 60 * time.Second
)

// MediaServerSummary 表示宿主已配置的 Emby/Jellyfin 媒体服务器脱敏摘要（严禁包含地址、API Key、Cookie 或凭据）。
type MediaServerSummary struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"` // emby | jellyfin
	Enabled bool   `json:"enabled"`
}

// MediaServerLibrary 表示媒体服务器的脱敏媒体库目录项（严禁包含物理路径）。
type MediaServerLibrary struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	CollectionType string `json:"collection_type"` // movies | tvshows | boxsets | music | musicvideos | homevideos | playlists | mixed
	Type           string `json:"type"`            // 保留上游原始类型字段便于诊断
}

// MediaServerLibraryItemsQuery 描述媒体库条目分页、类型过滤与排序参数。
type MediaServerLibraryItemsQuery struct {
	Start        int      `json:"start,omitempty"`
	Limit        int      `json:"limit,omitempty"`
	IncludeTypes []string `json:"include_types,omitempty"`
	SortBy       string   `json:"sort_by,omitempty"` // Random | DateCreated | PremiereDate
}

// MediaServerLibraryItem 表示媒体库内单个脱敏条目的图片素材摘要（严禁包含物理路径）。
type MediaServerLibraryItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	HasPrimary    bool   `json:"has_primary"`
	PrimaryTag    string `json:"primary_tag,omitempty"`
	BackdropCount int    `json:"backdrop_count"`
	BackdropTag   string `json:"backdrop_tag,omitempty"`
}

// MediaServerLibraryItemsResponse 表示媒体库条目列表响应。
type MediaServerLibraryItemsResponse struct {
	LibraryID string                   `json:"library_id"`
	Total     int                      `json:"total"`
	SortBy    string                   `json:"sort_by"`
	Items     []MediaServerLibraryItem `json:"items"`
}

// MediaServerItemImageQuery 描述拉取媒体服务器条目图片原始字节的可选参数。
type MediaServerItemImageQuery struct {
	Type     string `json:"type,omitempty"`      // Primary | Backdrop | Thumb（缺省 Primary）
	Tag      string `json:"tag,omitempty"`       // 可选上游图片标签
	MaxWidth int    `json:"max_width,omitempty"` // 0 表示不缩放，正数须 <= 4096
}

// MediaServerItemImageResponse 表示从宿主媒体服务器桥读取到的原始位图图片字节与规范安全 MIME 类型。
type MediaServerItemImageResponse struct {
	Data        []byte
	ContentType string
}

// SetMediaServerLibraryPrimaryImageResponse 表示上传并设置媒体库主封面的结果。
type SetMediaServerLibraryPrimaryImageResponse struct {
	Success     bool   `json:"success"`
	Server      string `json:"server,omitempty"`
	LibraryID   string `json:"library_id,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	Message     string `json:"message,omitempty"`
}

// ListMediaServers 列出宿主已配置的 Emby/Jellyfin 媒体服务器脱敏摘要（能力位 mediaserver.library_media.v1，需 mediaserver:read）。
func (c *HostClient) ListMediaServers(ctx context.Context) ([]MediaServerSummary, error) {
	var out struct {
		Servers []MediaServerSummary `json:"servers"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/mediaserver/servers", nil, &out); err != nil {
		return nil, err
	}
	if out.Servers == nil {
		return []MediaServerSummary{}, nil
	}
	return out.Servers, nil
}

// ListMediaServerLibraries 列出指定已启用 Emby/Jellyfin 服务器的脱敏媒体库列表（能力位 mediaserver.library_media.v1，需 mediaserver:read）。
func (c *HostClient) ListMediaServerLibraries(ctx context.Context, server string) ([]MediaServerLibrary, error) {
	sv := strings.TrimSpace(server)
	if sv == "" {
		return nil, errors.New("server 不能为空")
	}
	var out struct {
		Items []MediaServerLibrary `json:"items"`
	}
	path := "/host/v1/mediaserver/servers/" + url.PathEscape(sv) + "/libraries"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		return []MediaServerLibrary{}, nil
	}
	return out.Items, nil
}

// ListMediaServerLibraryItems 分页读取指定媒体库内的脱敏条目与图片标签摘要（能力位 mediaserver.library_media.v1，需 mediaserver:read）。
func (c *HostClient) ListMediaServerLibraryItems(ctx context.Context, server, libraryID string, query MediaServerLibraryItemsQuery) (*MediaServerLibraryItemsResponse, error) {
	sv := strings.TrimSpace(server)
	lib := strings.TrimSpace(libraryID)
	if sv == "" || lib == "" {
		return nil, errors.New("server 与 library_id 不能为空")
	}
	q := url.Values{}
	if query.Start != 0 {
		q.Set("start", strconv.Itoa(query.Start))
	}
	if query.Limit != 0 {
		q.Set("limit", strconv.Itoa(query.Limit))
	}
	if len(query.IncludeTypes) > 0 {
		cleaned := make([]string, 0, len(query.IncludeTypes))
		for _, t := range query.IncludeTypes {
			if s := strings.TrimSpace(t); s != "" {
				cleaned = append(cleaned, s)
			}
		}
		if len(cleaned) > 0 {
			q.Set("include_types", strings.Join(cleaned, ","))
		}
	}
	if s := strings.TrimSpace(query.SortBy); s != "" {
		q.Set("sort_by", s)
	}
	path := "/host/v1/mediaserver/servers/" + url.PathEscape(sv) + "/libraries/" + url.PathEscape(lib) + "/items"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out MediaServerLibraryItemsResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []MediaServerLibraryItem{}
	}
	return &out, nil
}

// GetMediaServerItemImage 读取指定 Emby/Jellyfin 媒体条目的原始位图图片字节（单图上限 8 MiB，能力位 mediaserver.library_media.v1，需 mediaserver:read）。
func (c *HostClient) GetMediaServerItemImage(ctx context.Context, server, itemID string, query MediaServerItemImageQuery) (*MediaServerItemImageResponse, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	sv := strings.TrimSpace(server)
	item := strings.TrimSpace(itemID)
	if sv == "" || item == "" {
		return nil, errors.New("server 与 item_id 不能为空")
	}
	q := url.Values{}
	if t := strings.TrimSpace(query.Type); t != "" {
		q.Set("type", t)
	}
	if tag := strings.TrimSpace(query.Tag); tag != "" {
		q.Set("tag", tag)
	}
	if query.MaxWidth != 0 {
		q.Set("max_width", strconv.Itoa(query.MaxWidth))
	}
	reqPath := "/host/v1/mediaserver/servers/" + url.PathEscape(sv) + "/items/" + url.PathEscape(item) + "/image"
	if enc := q.Encode(); enc != "" {
		reqPath += "?" + enc
	}

	cli, reqCtx, cancel := c.requestClientAndContext(ctx, c.effectiveTimeout())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://plugin-host"+reqPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)

	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用宿主 %s %s 失败: %w", http.MethodGet, reqPath, err)
	}
	defer resp.Body.Close()

	limit := MaxMediaServerItemImageBytes
	if cfgLimit := c.responseByteLimit(); cfgLimit > 0 && cfgLimit < limit {
		limit = cfgLimit
	}
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("读取宿主图片响应失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, formatHostForbiddenError(resp, rawResp)
	}
	if resp.StatusCode >= 400 {
		return nil, formatHostStatusError(http.MethodGet, reqPath, resp, rawResp)
	}
	if int64(len(rawResp)) > limit {
		return nil, fmt.Errorf("%w: %s %s 响应体超过上限 %d 字节", ErrResponseTooLarge, http.MethodGet, reqPath, limit)
	}
	return &MediaServerItemImageResponse{
		Data:        rawResp,
		ContentType: strings.TrimSpace(resp.Header.Get("Content-Type")),
	}, nil
}

// SetMediaServerLibraryPrimaryImage 上传静态/动态位图图片作为指定 Emby/Jellyfin 媒体库的主封面
// （上限 20 MiB，支持 image/jpeg|image/png|image/webp|image/gif，能力位 mediaserver.library_artwork.write.v1，复用 mediaserver:write）。
func (c *HostClient) SetMediaServerLibraryPrimaryImage(ctx context.Context, server, libraryID string, data []byte, contentType string) (*SetMediaServerLibraryPrimaryImageResponse, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	sv := strings.TrimSpace(server)
	lib := strings.TrimSpace(libraryID)
	if sv == "" || lib == "" {
		return nil, errors.New("server 与 library_id 不能为空")
	}
	reqPath := "/host/v1/mediaserver/servers/" + url.PathEscape(sv) + "/libraries/" + url.PathEscape(lib) + "/primary-image"

	timeout := c.effectiveTimeout()
	if timeout < mediaServerArtworkUploadMinTimeout {
		timeout = mediaServerArtworkUploadMinTimeout
	}
	cli, reqCtx, cancel := c.requestClientAndContext(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://plugin-host"+reqPath, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	if ct := strings.TrimSpace(contentType); ct != "" {
		req.Header.Set("Content-Type", ct)
	}

	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用宿主 %s %s 失败: %w", http.MethodPost, reqPath, err)
	}
	defer resp.Body.Close()

	limit := c.responseByteLimit()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("读取宿主响应失败: %w", err)
	}
	if int64(len(rawResp)) > limit {
		return nil, fmt.Errorf("%w: %s %s 响应体超过上限 %d 字节", ErrResponseTooLarge, http.MethodPost, reqPath, limit)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, formatHostForbiddenError(resp, rawResp)
	}
	if resp.StatusCode >= 400 {
		return nil, formatHostStatusError(http.MethodPost, reqPath, resp, rawResp)
	}
	var out SetMediaServerLibraryPrimaryImageResponse
	if len(rawResp) > 0 {
		if err := json.Unmarshal(rawResp, &out); err != nil {
			return nil, fmt.Errorf("解码宿主响应 %s 失败: %w", reqPath, err)
		}
	}
	return &out, nil
}
