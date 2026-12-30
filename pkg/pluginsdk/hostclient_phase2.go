package pluginsdk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ---------------- #8：订阅缺集口径只读查询 ----------------

// ResolveSubscribeMissing 调用宿主真实缺集口径计算订阅或显式媒体的缺失集与洗版达标状态（需 subscribe:read 权限）。
// 严格区分「媒体库查询失败」与「未找到/缺集」；当 raise_on_query_failure=true 且查询失败时返回错误。
func (c *HostClient) ResolveSubscribeMissing(ctx context.Context, req ResolveSubscribeMissingRequest) (*ResolveSubscribeMissingResponse, error) {
	var out ResolveSubscribeMissingResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/resolve-missing", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- #9：订阅受控读写与历史/配置只读 SDK ----------------

// GetSubscribe 查询单条订阅的完整只读摘要（含 best_version_satisfied* 字段，需 subscribe:read 权限）。
func (c *HostClient) GetSubscribe(ctx context.Context, id int64) (*SubscribeItem, error) {
	if id <= 0 {
		return nil, errors.New("subscribe_id 必须为正整数")
	}
	var out SubscribeItem
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/host/v1/subscribes/%d", id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateSubscribe 请求宿主受控创建或克隆订阅（持 SubLock 落盘并发布 subscribe.added，需 subscribe:write 权限）。
func (c *HostClient) CreateSubscribe(ctx context.Context, req CreateSubscribeRequest) (*CreateSubscribeResponse, error) {
	var out CreateSubscribeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateSubscribe 请求宿主受控更新订阅白名单配置字段（严禁篡改 username 或受保护运行态字段，需 subscribe:write 权限）。
func (c *HostClient) UpdateSubscribe(ctx context.Context, req UpdateSubscribeRequest) (*UpdateSubscribeResponse, error) {
	if req.ID <= 0 {
		return nil, errors.New("subscribe id 必须为正整数")
	}
	var out UpdateSubscribeResponse
	if err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("/host/v1/subscribes/%d", req.ID), req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ForceSearchSubscribe 触发单条订阅强制搜索（需 subscribe:write 权限）。
func (c *HostClient) ForceSearchSubscribe(ctx context.Context, id int64) (*ForceSearchSubscribeResponse, error) {
	if id <= 0 {
		return nil, errors.New("subscribe_id 必须为正整数")
	}
	var out ForceSearchSubscribeResponse
	if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/host/v1/subscribes/%d/force-search", id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSubscribeDecisions 返回指定订阅的同源脱敏决策摘要（需 subscribe:read 权限）。
func (c *HostClient) GetSubscribeDecisions(ctx context.Context, id int64) (*SubscribeDecisionsResponse, error) {
	if id <= 0 {
		return nil, errors.New("subscribe_id 必须为正整数")
	}
	var out SubscribeDecisionsResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/host/v1/subscribes/%d/decisions", id), nil, &out); err != nil {
		return nil, err
	}
	if out.Rounds == nil {
		out.Rounds = []SubscribeDecisionRound{}
	}
	return &out, nil
}

// ListSubscribeHistoryPage 按媒体类型与分页查询订阅完成历史脱敏列表（需 subscribe:read 权限）。
func (c *HostClient) ListSubscribeHistoryPage(ctx context.Context, req ListSubscribeHistoryRequest) (*SubscribeHistoryPage, error) {
	q := url.Values{}
	if t := strings.TrimSpace(req.Type); t != "" {
		q.Set("type", t)
	}
	if req.Page > 0 {
		q.Set("page", strconv.Itoa(req.Page))
	}
	if req.Count > 0 {
		q.Set("count", strconv.Itoa(req.Count))
	}
	path := "/host/v1/subscribes/history"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out SubscribeHistoryPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []SubscribeHistoryItem{}
	}
	return &out, nil
}

// ListDownloadHistory 查询下载历史脱敏列表（不含站点凭据或 passkey URL，需 downloader:read 权限）。
func (c *HostClient) ListDownloadHistory(ctx context.Context, req ListDownloadHistoryRequest) (*DownloadHistoryPage, error) {
	q := url.Values{}
	if req.Page > 0 {
		q.Set("page", strconv.Itoa(req.Page))
	}
	if req.Count > 0 {
		q.Set("count", strconv.Itoa(req.Count))
	}
	if req.SubscribeID > 0 {
		q.Set("subscribe_id", strconv.FormatInt(req.SubscribeID, 10))
	}
	if h := strings.TrimSpace(req.DownloadHash); h != "" {
		q.Set("download_hash", h)
	}
	if t := strings.TrimSpace(req.Type); t != "" {
		q.Set("type", t)
	}
	path := "/host/v1/download/history"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out DownloadHistoryPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []DownloadHistoryItem{}
	}
	return &out, nil
}

// ListTransferHistory 按游标或 subscribe_id / download_hash / status / title / media_source / media_id / tmdbid / type 等过滤条件查询整理历史（需 transfer:read 权限）。
func (c *HostClient) ListTransferHistory(ctx context.Context, req ListTransferHistoryRequest) (*TransferHistoryPage, error) {
	q := url.Values{}
	if req.SinceID > 0 {
		q.Set("since_id", strconv.FormatInt(req.SinceID, 10))
	}
	if req.Limit > 0 {
		q.Set("limit", strconv.Itoa(req.Limit))
	}
	if req.SubscribeID > 0 {
		q.Set("subscribe_id", strconv.FormatInt(req.SubscribeID, 10))
	}
	if h := strings.TrimSpace(req.DownloadHash); h != "" {
		q.Set("download_hash", h)
	}
	if req.Status != nil {
		q.Set("status", strconv.FormatBool(*req.Status))
	}
	if title := strings.TrimSpace(req.Title); title != "" {
		q.Set("title", title)
	}
	if ms := strings.TrimSpace(req.MediaSource); ms != "" {
		q.Set("media_source", ms)
	}
	if mid := strings.TrimSpace(req.MediaID); mid != "" {
		q.Set("media_id", mid)
	}
	if req.TMDBID != 0 {
		q.Set("tmdbid", strconv.Itoa(req.TMDBID))
	}
	if mtype := strings.TrimSpace(req.Type); mtype != "" {
		q.Set("type", mtype)
	}
	if req.Page > 0 {
		q.Set("page", strconv.Itoa(req.Page))
	}
	if req.Count > 0 {
		q.Set("count", strconv.Itoa(req.Count))
	}
	path := "/host/v1/transfer/history"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TransferHistoryPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []TransferHistoryEntry{}
	}
	return &out, nil
}

// GetDefaultTVSubscribeConfig 读取宿主默认电视剧订阅配置 DefaultTvSubscribeConfig（需 subscribe:read 权限）。
func (c *HostClient) GetDefaultTVSubscribeConfig(ctx context.Context) (*DefaultTVSubscribeConfigResponse, error) {
	var out DefaultTVSubscribeConfigResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/subscribes/default-tv-config", nil, &out); err != nil {
		return nil, err
	}
	if out.Config == nil {
		out.Config = map[string]any{}
	}
	return &out, nil
}

// GetLastSearchResults 读取严格脱敏的最近搜索结果摘要（剔除任何 passkey/cookie/鉴权下载链，需 subscribe:read 权限）。
func (c *HostClient) GetLastSearchResults(ctx context.Context) (*LastSearchResultsResponse, error) {
	var out LastSearchResultsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/search/last", nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []LastSearchResultItem{}
	}
	return &out, nil
}

// ---------------- #10：高危受控存储删除与整理记录联动删除 ----------------

// DeleteStorageFile 请求宿主删除已授权根目录内的单个文件（需高危 storage:delete 权限）。
func (c *HostClient) DeleteStorageFile(ctx context.Context, req DeleteStorageFileRequest) (*StorageDeleteResponse, error) {
	var out StorageDeleteResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/storage/delete-file", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteStorageDirectory 请求宿主删除已授权根目录内的目录（需高危 storage:delete 权限；递归删除须传 recursive=true 与 confirm_token）。
func (c *HostClient) DeleteStorageDirectory(ctx context.Context, req DeleteStorageDirectoryRequest) (*StorageDeleteResponse, error) {
	var out StorageDeleteResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/storage/delete-dir", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteTransferHistory 请求宿主删除指定整理历史记录，并按需联动删除源文件、目标文件或关联 STRM 与广播 download.file_deleted。
// 需 transfer:write 权限；当 delete_src=true、delete_dest=true 或 delete_strm=true 时必须同时具备 storage:delete 权限。
//
// 旧宿主 fail-closed 保护：当 req.DeleteSrc || req.DeleteSTRM 为真时，会先探测宿主是否宣告 HostFeatureTransferHistoryDeleteGuard：
// 旧宿主会在 delete_src=true 时隐式联动删种或静默忽略 delete_strm=true，因此不支持或探测失败时直接返回错误且绝不发出删除请求；
// 当 delete_src=false && delete_strm=false 时不探测该能力位，保持与旧宿主完全向后兼容。
func (c *HostClient) DeleteTransferHistory(ctx context.Context, req DeleteTransferHistoryRequest) (*DeleteTransferHistoryResponse, error) {
	if req.ID <= 0 {
		return nil, errors.New("transfer history id 必须为正整数")
	}
	if req.DeleteSrc || req.DeleteSTRM {
		if err := c.requireHostFeature(ctx, HostFeatureTransferHistoryDeleteGuard, "整理历史安全删除"); err != nil {
			return nil, err
		}
	}
	var out DeleteTransferHistoryResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/transfer/history/delete", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- #11：站点候选证据只读摘要 ----------------

// ListSubscribeCandidateEvidence 查询与指定订阅相关的严格脱敏站点候选证据列表（需 subscribe:read 权限）。
func (c *HostClient) ListSubscribeCandidateEvidence(ctx context.Context, subscribeID int64) (*SubscribeCandidateEvidenceResponse, error) {
	if subscribeID <= 0 {
		return nil, errors.New("subscribe_id 必须为正整数")
	}
	var out SubscribeCandidateEvidenceResponse
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/host/v1/subscribes/%d/candidate-evidence", subscribeID), nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []SubscribeCandidateEvidenceItem{}
	}
	return &out, nil
}
