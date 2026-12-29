package cloudguangya

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	stdpath "path"
	"strconv"
	"strings"
)

const (
	// MaxOfflineBatchSize 单次离线提交批量链接上限。
	MaxOfflineBatchSize = 50
	// MaxOfflineURLLength 单条离线链接最大长度（字节）。
	MaxOfflineURLLength = 4096

	// 光鸭云添加离线任务上游协议状态枚举（唯一真源）：
	// 0=排队中(queued), 1=下载中(running), 2=已完成(completed),
	// 3=失败(failed), 4=已取消(cancelled), 5=部分完成(partial)
	OfflineStatusQueued    = 0
	OfflineStatusRunning   = 1
	OfflineStatusCompleted = 2
	OfflineStatusFailed    = 3
	OfflineStatusCancelled = 4
	OfflineStatusPartial   = 5
)

// flexJSONInt 兼容上游 JSON 返回数字或字符串形式的业务码。
type flexJSONInt int

func (f *flexJSONInt) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		*f = 0
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexJSONInt(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("无效业务码 %q: %w", s, err)
		}
		*f = flexJSONInt(v)
		return nil
	}
	return fmt.Errorf("无法解析业务码: %s", raw)
}

// flexJSONString 兼容上游 JSON 返回字符串或数字形式的 taskId。
type flexJSONString string

func (f *flexJSONString) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexJSONString(strings.TrimSpace(s))
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexJSONString(strings.TrimSpace(n.String()))
		return nil
	}
	return fmt.Errorf("无法解析字符串字段: %s", raw)
}

func checkOfflineAPIResponse(action string, code flexJSONInt, msg string) error {
	c := int(code)
	trimmedMsg := strings.TrimSpace(msg)
	if c != 0 {
		if trimmedMsg == "" {
			trimmedMsg = "上游返回业务错误"
		}
		return fmt.Errorf("%s失败 (code=%d): %s", action, c, trimmedMsg)
	}
	if trimmedMsg != "" && !isSuccessMsg(trimmedMsg) {
		return fmt.Errorf("%s失败: %s", action, trimmedMsg)
	}
	return nil
}

// ValidateOfflineURL 校验光鸭云添加离线链接协议白名单与长度合法性。
// 仅放行 magnet: / ed2k:// / http:// / https:// / thunder://，拒绝 file:// / ftp:// / 裸字符串及控制字符。
func ValidateOfflineURL(rawURL string) (string, error) {
	link := strings.TrimSpace(rawURL)
	if link == "" {
		return "", errors.New("离线链接不能为空")
	}
	if len(link) > MaxOfflineURLLength {
		return "", fmt.Errorf("离线链接长度超过上限（最多 %d 字节）", MaxOfflineURLLength)
	}
	if strings.ContainsAny(link, "\r\n\x00") {
		return "", errors.New("离线链接包含非法控制字符")
	}
	lower := strings.ToLower(link)
	switch {
	case strings.HasPrefix(lower, "magnet:"):
		if !strings.HasPrefix(lower, "magnet:?") || len(link) <= len("magnet:?") {
			return "", errors.New("无效的 magnet 磁力链接")
		}
		u, err := url.Parse(link)
		if err != nil || strings.TrimSpace(u.RawQuery) == "" {
			return "", errors.New("无效的 magnet 磁力链接")
		}
		return link, nil
	case strings.HasPrefix(lower, "ed2k://"):
		if len(strings.TrimSpace(link[len("ed2k://"):])) == 0 {
			return "", errors.New("无效的 ed2k 链接")
		}
		return link, nil
	case strings.HasPrefix(lower, "thunder://"):
		if len(strings.TrimSpace(link[len("thunder://"):])) == 0 {
			return "", errors.New("无效的 thunder 链接")
		}
		return link, nil
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		u, err := url.ParseRequestURI(link)
		if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
			return "", errors.New("无效的 HTTP/HTTPS 离线链接")
		}
		return link, nil
	default:
		return "", errors.New("不支持的离线链接协议（仅支持 magnet / ed2k / http / https / thunder）")
	}
}

// ResolveOfflineResource 调用 /cloudcollection/v1/resolve_res 解析磁力/ed2k/HTTP 离线资源元数据。
func (c *Client) ResolveOfflineResource(ctx context.Context, rawURL string) (*OfflineResolveResult, error) {
	res, _, err := c.resolveOfflineResourceDetail(ctx, rawURL)
	return res, err
}

func (c *Client) resolveOfflineResourceDetail(ctx context.Context, rawURL string) (*OfflineResolveResult, bool, error) {
	if c == nil || !c.HasAuth() {
		return nil, false, ErrNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	link, err := ValidateOfflineURL(rawURL)
	if err != nil {
		return nil, false, err
	}

	var resp struct {
		Code flexJSONInt `json:"code"`
		Msg  string      `json:"msg"`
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
			URLResInfo *struct {
				URL      string `json:"url"`
				FileName string `json:"fileName"`
				FileSize int64  `json:"fileSize"`
			} `json:"urlResInfo"`
			EmuleResInfo *struct {
				FileName string `json:"fileName"`
				FileSize int64  `json:"fileSize"`
			} `json:"emuleResInfo"`
			TorrentResInfo *struct {
				InfoHash string `json:"infoHash"`
				FileName string `json:"fileName"`
				FileSize int64  `json:"fileSize"`
			} `json:"torrentResInfo"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v1/resolve_res", map[string]any{
		"url": link,
	}, &resp); err != nil {
		return nil, false, err
	}
	if err := checkOfflineAPIResponse("解析光鸭离线链接", resp.Code, resp.Msg); err != nil {
		return nil, false, err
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
	if resp.Data.URLResInfo != nil {
		if out.URL == "" || out.URL == link {
			if u := strings.TrimSpace(resp.Data.URLResInfo.URL); u != "" {
				out.URL = u
			}
		}
		if out.FileName == "" {
			out.FileName = strings.TrimSpace(resp.Data.URLResInfo.FileName)
		}
		if out.FileSize <= 0 && resp.Data.URLResInfo.FileSize > 0 {
			out.FileSize = resp.Data.URLResInfo.FileSize
		}
	}
	if resp.Data.EmuleResInfo != nil {
		if out.FileName == "" {
			out.FileName = strings.TrimSpace(resp.Data.EmuleResInfo.FileName)
		}
		if out.FileSize <= 0 && resp.Data.EmuleResInfo.FileSize > 0 {
			out.FileSize = resp.Data.EmuleResInfo.FileSize
		}
	}
	if resp.Data.TorrentResInfo != nil {
		if out.InfoHash == "" {
			out.InfoHash = strings.TrimSpace(resp.Data.TorrentResInfo.InfoHash)
		}
		if out.FileName == "" {
			out.FileName = strings.TrimSpace(resp.Data.TorrentResInfo.FileName)
		}
		if out.FileSize <= 0 && resp.Data.TorrentResInfo.FileSize > 0 {
			out.FileSize = resp.Data.TorrentResInfo.FileSize
		}
	}

	hasResolvedName := out.FileName != ""
	if out.FileName == "" {
		out.FileName = defaultOfflineName(out.URL)
	}
	return out, hasResolvedName, nil
}

// CreateOfflineTask 解析并提交光鸭云添加离线任务（支持指定目标目录 ID 与可选任务名）。
func (c *Client) CreateOfflineTask(ctx context.Context, rawURL, parentID, customName string) (*OfflineTask, error) {
	resolved, hasResolvedName, err := c.resolveOfflineResourceDetail(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	taskURL := firstNonEmpty(resolved.URL, strings.TrimSpace(rawURL))
	trimmedCustom := strings.TrimSpace(customName)
	displayName := firstNonEmpty(trimmedCustom, resolved.FileName, defaultOfflineName(taskURL))

	body := map[string]any{
		"url":      taskURL,
		"parentId": strings.TrimSpace(parentID),
	}
	// 仅在调用方显式指定自定义名称或上游解析出真实文件名时下发 newName，
	// 绝不把兜底占位名（如 offline_task / 目录段名）当作强制重命名发给上游。
	if trimmedCustom != "" {
		body["newName"] = trimmedCustom
	} else if hasResolvedName && strings.TrimSpace(resolved.FileName) != "" {
		body["newName"] = strings.TrimSpace(resolved.FileName)
	}
	if len(resolved.Subfiles) > 0 {
		indexes := make([]int, 0, len(resolved.Subfiles))
		for _, sf := range resolved.Subfiles {
			indexes = append(indexes, sf.FileIndex)
		}
		body["fileIndexes"] = indexes
	}

	var resp struct {
		Code flexJSONInt `json:"code"`
		Msg  string      `json:"msg"`
		Data struct {
			TaskID flexJSONString `json:"taskId"`
			URL    string         `json:"url"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v1/create_task", body, &resp); err != nil {
		return nil, err
	}
	if err := checkOfflineAPIResponse("提交光鸭云添加任务", resp.Code, resp.Msg); err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(string(resp.Data.TaskID))
	if taskID == "" {
		return nil, errors.New("光鸭云添加未返回 taskId")
	}
	return &OfflineTask{
		TaskID:     taskID,
		FileName:   displayName,
		TotalSize:  resolved.FileSize,
		Status:     OfflineStatusQueued,
		StatusText: offlineStatusLabel(OfflineStatusQueued),
		URL:        firstNonEmpty(resp.Data.URL, taskURL),
	}, nil
}

// ListOfflineTasks 列举光鸭云添加离线任务列表（page 为 0-based 索引）。
func (c *Client) ListOfflineTasks(ctx context.Context, page, pageSize int, statuses []int) ([]OfflineTask, int, error) {
	if c == nil || !c.HasAuth() {
		return nil, 0, ErrNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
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
		Code flexJSONInt `json:"code"`
		Msg  string      `json:"msg"`
		Data struct {
			Total int `json:"total"`
			List  []struct {
				TaskID     flexJSONString `json:"taskId"`
				FileName   string         `json:"fileName"`
				TotalSize  int64          `json:"totalSize"`
				Status     int            `json:"status"`
				CreateTime int64          `json:"createTime"`
				Res        string         `json:"res"`
				Progress   int            `json:"progress"`
				FileID     flexJSONString `json:"fileId"`
				IsDir      bool           `json:"isDir"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v1/list_task", body, &resp); err != nil {
		return nil, 0, err
	}
	if err := checkOfflineAPIResponse("查询光鸭离线任务列表", resp.Code, resp.Msg); err != nil {
		return nil, 0, err
	}
	out := make([]OfflineTask, 0, len(resp.Data.List))
	for _, it := range resp.Data.List {
		out = append(out, OfflineTask{
			TaskID:     strings.TrimSpace(string(it.TaskID)),
			FileName:   strings.TrimSpace(it.FileName),
			TotalSize:  it.TotalSize,
			Status:     it.Status,
			StatusText: offlineStatusLabel(it.Status),
			Progress:   it.Progress,
			FileID:     strings.TrimSpace(string(it.FileID)),
			IsDir:      it.IsDir,
			URL:        strings.TrimSpace(it.Res),
			CreateTime: it.CreateTime,
		})
	}
	return out, resp.Data.Total, nil
}

// RetryOfflineTasks 按指定的任务 ID 列表向 /cloudcollection/v2/retry_task 发起重试。
func (c *Client) RetryOfflineTasks(ctx context.Context, taskIDs []string) error {
	if c == nil || !c.HasAuth() {
		return ErrNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	clean := cleanNonEmptyIDs(taskIDs)
	if len(clean) == 0 {
		return errors.New("离线任务 ID 不能为空")
	}
	for start := 0; start < len(clean); start += MaxOfflineBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + MaxOfflineBatchSize
		if end > len(clean) {
			end = len(clean)
		}
		var resp struct {
			Code flexJSONInt `json:"code"`
			Msg  string      `json:"msg"`
		}
		if err := c.postAPI(ctx, "/cloudcollection/v2/retry_task", map[string]any{
			"taskIds": clean[start:end],
		}, &resp); err != nil {
			return err
		}
		if err := checkOfflineAPIResponse("重试光鸭离线任务", resp.Code, resp.Msg); err != nil {
			return err
		}
	}
	return nil
}

// RetryOfflineTasksByStatuses 查询指定失败状态（默认 [3=失败, 5=部分完成]）的离线任务并按 taskIds 触发重试。
func (c *Client) RetryOfflineTasksByStatuses(ctx context.Context, statuses []int) (int, error) {
	if c == nil || !c.HasAuth() {
		return 0, ErrNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	targetStatuses := statuses
	if len(targetStatuses) == 0 {
		targetStatuses = []int{OfflineStatusFailed, OfflineStatusPartial}
	}
	allowed := make(map[int]struct{}, len(targetStatuses))
	for _, st := range targetStatuses {
		allowed[st] = struct{}{}
	}

	const (
		pageSize = 50
		maxPages = 20
	)
	seen := make(map[string]struct{})
	taskIDs := make([]string, 0)
	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		tasks, total, err := c.ListOfflineTasks(ctx, page, pageSize, targetStatuses)
		if err != nil {
			return 0, err
		}
		for _, t := range tasks {
			tid := strings.TrimSpace(t.TaskID)
			if tid == "" {
				continue
			}
			// 二次按状态过滤，防止上游忽略 status 查询条件而误重试已完成或已取消任务
			if _, ok := allowed[t.Status]; !ok {
				continue
			}
			if _, dup := seen[tid]; dup {
				continue
			}
			seen[tid] = struct{}{}
			taskIDs = append(taskIDs, tid)
		}
		if len(tasks) < pageSize {
			break
		}
		if total > 0 && (page+1)*pageSize >= total {
			break
		}
	}
	if len(taskIDs) == 0 {
		return 0, nil
	}
	if err := c.RetryOfflineTasks(ctx, taskIDs); err != nil {
		return 0, err
	}
	return len(taskIDs), nil
}

// DeleteOfflineTasks 删除一个或多个光鸭离线任务（可选是否连带删除云端已落盘文件）。
func (c *Client) DeleteOfflineTasks(ctx context.Context, taskIDs []string, deleteFile bool) error {
	if c == nil || !c.HasAuth() {
		return ErrNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	clean := cleanNonEmptyIDs(taskIDs)
	if len(clean) == 0 {
		return errors.New("离线任务 ID 不能为空")
	}
	var resp struct {
		Code flexJSONInt `json:"code"`
		Msg  string      `json:"msg"`
	}
	if err := c.postAPI(ctx, "/cloudcollection/v2/delete_task", map[string]any{
		"taskIds":    clean,
		"deleteFile": deleteFile,
	}, &resp); err != nil {
		return err
	}
	if err := checkOfflineAPIResponse("删除光鸭离线任务", resp.Code, resp.Msg); err != nil {
		return err
	}
	return nil
}

// OfflineStatusLabel 返回光鸭离线任务状态码对应的统一中文展示标签。
func OfflineStatusLabel(status int) string {
	switch status {
	case OfflineStatusQueued:
		return "排队中"
	case OfflineStatusRunning:
		return "下载中"
	case OfflineStatusCompleted:
		return "已完成"
	case OfflineStatusFailed, -1:
		return "失败"
	case OfflineStatusCancelled:
		return "已取消"
	case OfflineStatusPartial:
		return "部分完成"
	default:
		return fmt.Sprintf("状态 %d", status)
	}
}

// OfflineStatusState 返回光鸭离线任务状态码对应的规范化语义枚举：
// queued | running | completed | failed | cancelled | partial | unknown。
func OfflineStatusState(status int) string {
	switch status {
	case OfflineStatusQueued:
		return "queued"
	case OfflineStatusRunning:
		return "running"
	case OfflineStatusCompleted:
		return "completed"
	case OfflineStatusFailed, -1:
		return "failed"
	case OfflineStatusCancelled:
		return "cancelled"
	case OfflineStatusPartial:
		return "partial"
	default:
		return "unknown"
	}
}

// OfflineStatusRetryable 判断任务状态是否属于可重试的失败/部分完成态（3 / 5 / -1）。
func OfflineStatusRetryable(status int) bool {
	return status == OfflineStatusFailed || status == OfflineStatusPartial || status == -1
}

func offlineStatusLabel(status int) string {
	return OfflineStatusLabel(status)
}

func defaultOfflineName(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	// ed2k://|file|<filename>|<size>|<hash>|/
	if strings.HasPrefix(strings.ToLower(trimmed), "ed2k://") {
		parts := strings.Split(trimmed, "|")
		if len(parts) >= 4 && strings.EqualFold(parts[1], "file") {
			if name := strings.TrimSpace(parts[2]); name != "" {
				if decoded, derr := url.PathUnescape(name); derr == nil && strings.TrimSpace(decoded) != "" {
					return strings.TrimSpace(decoded)
				}
				return name
			}
		}
	}
	u, err := url.Parse(trimmed)
	if err == nil && u != nil {
		if dn := strings.TrimSpace(u.Query().Get("dn")); dn != "" {
			return dn
		}
		if p := u.Path; p != "" && !strings.HasSuffix(p, "/") {
			if base := strings.TrimSpace(stdpath.Base(p)); base != "" && base != "." && base != "/" {
				if decoded, derr := url.PathUnescape(base); derr == nil && strings.TrimSpace(decoded) != "" {
					return strings.TrimSpace(decoded)
				}
				return base
			}
		}
	}
	return "offline_task"
}
