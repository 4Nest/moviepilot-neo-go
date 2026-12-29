package cloudguangya

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	stdpath "path"
	"strings"
)

// ResolveOfflineResource 调用 /cloudcollection/v1/resolve_res 解析磁力/ed2k/HTTP 离线资源元数据。
func (c *Client) ResolveOfflineResource(ctx context.Context, rawURL string) (*OfflineResolveResult, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	link := strings.TrimSpace(rawURL)
	if link == "" {
		return nil, errors.New("离线链接不能为空")
	}

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			ResType   int    `json:"resType"`
			URL       string `json:"url"`
			BTResInfo *struct {
				InfoHash string `json:"infoHash"`
				FileName string `json:"fileName"`
				FileSize int64  `json:"fileSize"`
				Subfiles []struct {
					FileName  string `json:"fileName"`
					FileIndex *int   `json:"fileIndex"`
					FileSize  int64  `json:"fileSize"`
				} `json:"subfiles"`
			} `json:"btResInfo"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v1/resolve_res", map[string]any{
		"url": link,
	}, &resp); err != nil {
		return nil, err
	}
	if !isSuccessMsg(resp.Msg) {
		return nil, fmt.Errorf("解析光鸭离线链接失败: %s", strings.TrimSpace(resp.Msg))
	}

	out := &OfflineResolveResult{
		URL:     firstNonEmpty(resp.Data.URL, link),
		ResType: resp.Data.ResType,
	}
	if resp.Data.BTResInfo != nil {
		out.InfoHash = strings.TrimSpace(resp.Data.BTResInfo.InfoHash)
		out.FileName = strings.TrimSpace(resp.Data.BTResInfo.FileName)
		out.FileSize = resp.Data.BTResInfo.FileSize
		out.Subfiles = make([]OfflineSubfile, 0, len(resp.Data.BTResInfo.Subfiles))
		for i, sf := range resp.Data.BTResInfo.Subfiles {
			idx := i
			if sf.FileIndex != nil {
				idx = *sf.FileIndex
			}
			out.Subfiles = append(out.Subfiles, OfflineSubfile{
				FileName:  sf.FileName,
				FileIndex: idx,
				FileSize:  sf.FileSize,
			})
		}
	}
	if out.FileName == "" {
		out.FileName = defaultOfflineName(out.URL)
	}
	return out, nil
}

// CreateOfflineTask 解析并提交光鸭云添加离线任务（支持指定目标目录 ID 与可选任务名）。
func (c *Client) CreateOfflineTask(ctx context.Context, rawURL, parentID, customName string) (*OfflineTask, error) {
	resolved, err := c.ResolveOfflineResource(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	taskURL := firstNonEmpty(resolved.URL, strings.TrimSpace(rawURL))
	name := firstNonEmpty(strings.TrimSpace(customName), resolved.FileName, defaultOfflineName(taskURL))

	body := map[string]any{
		"url":      taskURL,
		"parentId": strings.TrimSpace(parentID),
		"newName":  name,
	}
	if len(resolved.Subfiles) > 0 {
		indexes := make([]int, 0, len(resolved.Subfiles))
		for _, sf := range resolved.Subfiles {
			indexes = append(indexes, sf.FileIndex)
		}
		body["fileIndexes"] = indexes
	}

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			TaskID string `json:"taskId"`
			URL    string `json:"url"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v1/create_task", body, &resp); err != nil {
		return nil, err
	}
	if !isSuccessMsg(resp.Msg) {
		return nil, fmt.Errorf("提交光鸭云添加任务失败: %s", strings.TrimSpace(resp.Msg))
	}
	taskID := strings.TrimSpace(resp.Data.TaskID)
	if taskID == "" {
		return nil, errors.New("光鸭云添加未返回 taskId")
	}
	return &OfflineTask{
		TaskID:     taskID,
		FileName:   name,
		TotalSize:  resolved.FileSize,
		Status:     0,
		StatusText: offlineStatusLabel(0),
		URL:        firstNonEmpty(resp.Data.URL, taskURL),
	}, nil
}

// ListOfflineTasks 列举光鸭云添加离线任务列表。
func (c *Client) ListOfflineTasks(ctx context.Context, page, pageSize int, statuses []int) ([]OfflineTask, int, error) {
	if c == nil || !c.HasAuth() {
		return nil, 0, ErrNotConfigured
	}
	if page < 0 {
		page = 0
	}
	if pageSize <= 0 {
		pageSize = 50
	}
	body := map[string]any{
		"page":     page,
		"pageSize": pageSize,
	}
	if len(statuses) > 0 {
		body["status"] = statuses
	}

	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Total int `json:"total"`
			List  []struct {
				TaskID     string `json:"taskId"`
				FileName   string `json:"fileName"`
				TotalSize  int64  `json:"totalSize"`
				Status     int    `json:"status"`
				CreateTime int64  `json:"createTime"`
				Res        string `json:"res"`
				Progress   int    `json:"progress"`
				FileID     string `json:"fileId"`
				IsDir      bool   `json:"isDir"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v1/list_task", body, &resp); err != nil {
		return nil, 0, err
	}
	if !isSuccessMsg(resp.Msg) {
		return nil, 0, fmt.Errorf("查询光鸭离线任务列表失败: %s", strings.TrimSpace(resp.Msg))
	}
	out := make([]OfflineTask, 0, len(resp.Data.List))
	for _, it := range resp.Data.List {
		out = append(out, OfflineTask{
			TaskID:     strings.TrimSpace(it.TaskID),
			FileName:   strings.TrimSpace(it.FileName),
			TotalSize:  it.TotalSize,
			Status:     it.Status,
			StatusText: offlineStatusLabel(it.Status),
			Progress:   it.Progress,
			FileID:     strings.TrimSpace(it.FileID),
			IsDir:      it.IsDir,
			URL:        strings.TrimSpace(it.Res),
			CreateTime: it.CreateTime,
		})
	}
	return out, resp.Data.Total, nil
}

// RetryOfflineTasks 重试指定状态的光鸭离线任务。
func (c *Client) RetryOfflineTasks(ctx context.Context, statuses []int) error {
	if c == nil || !c.HasAuth() {
		return ErrNotConfigured
	}
	if len(statuses) == 0 {
		statuses = []int{3, 4}
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v2/retry_task", map[string]any{
		"status": statuses,
	}, &resp); err != nil {
		return err
	}
	if !isSuccessMsg(resp.Msg) {
		return fmt.Errorf("重试光鸭离线任务失败: %s", strings.TrimSpace(resp.Msg))
	}
	return nil
}

// DeleteOfflineTasks 删除一个或多个光鸭离线任务（可选是否连带删除云端已落盘文件）。
func (c *Client) DeleteOfflineTasks(ctx context.Context, taskIDs []string, deleteFile bool) error {
	if c == nil || !c.HasAuth() {
		return ErrNotConfigured
	}
	clean := cleanNonEmptyIDs(taskIDs)
	if len(clean) == 0 {
		return errors.New("离线任务 ID 不能为空")
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v2/delete_task", map[string]any{
		"taskIds":    clean,
		"deleteFile": deleteFile,
	}, &resp); err != nil {
		return err
	}
	if !isSuccessMsg(resp.Msg) {
		return fmt.Errorf("删除光鸭离线任务失败: %s", strings.TrimSpace(resp.Msg))
	}
	return nil
}

func offlineStatusLabel(status int) string {
	switch status {
	case 0:
		return "排队中"
	case 1:
		return "下载中"
	case 2:
		return "已完成"
	case 3, 4, -1:
		return "失败"
	default:
		return fmt.Sprintf("状态 %d", status)
	}
}

func defaultOfflineName(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && u != nil {
		if dn := strings.TrimSpace(u.Query().Get("dn")); dn != "" {
			return dn
		}
		if base := strings.TrimSpace(stdpath.Base(u.Path)); base != "" && base != "." && base != "/" {
			if decoded, derr := url.PathUnescape(base); derr == nil {
				return decoded
			}
			return base
		}
	}
	return "offline_task"
}
