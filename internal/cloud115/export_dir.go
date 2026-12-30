package cloud115

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type exportDirResp struct {
	State   flexBool        `json:"state"`
	ErrNo   flexInt64       `json:"errNo"`
	Errno   flexInt64       `json:"errno"`
	Code    flexInt64       `json:"code"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (r *exportDirResp) errCode() int64 {
	if r.ErrNo != 0 {
		return int64(r.ErrNo)
	}
	if r.Errno != 0 {
		return int64(r.Errno)
	}
	return int64(r.Code)
}

func (r *exportDirResp) errMsg() string {
	return firstNonEmptyTip(r.Error, r.Message, "115 Cookie 目录树导出接口返回错误")
}

// exportDirRequest 通过 115 Cookie WebAPI /files/export_dir 发起目录树导出或轮询导出状态。
// priority 固定 P2（后台巡检级），与 ListDir 共享 CloudGuard 与 QPS 预算。
func (c *Client) exportDirRequest(ctx context.Context, priority domain.QoSPriority, method string, form url.Values) (json.RawMessage, error) {
	if c == nil {
		return nil, ErrNotAuthenticated
	}
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, ErrChannelUnavailable
	}
	if err := c.qos.Acquire(ctx, priority, BucketCookieAPI); err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	endpoint := base + "/files/export_dir"
	var body io.Reader
	if method == http.MethodGet {
		endpoint += "?" + form.Encode()
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", ck.Cookie)
	req.Header.Set("User-Agent", DefaultOpenAPIUA)
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
		return nil, ErrCloudGuardTripped
	}
	if resp.StatusCode == http.StatusUnauthorized {
		c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
		return nil, ErrCookieAuthExpired
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloud115 export_dir HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	var parsed exportDirResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("cloud115 export_dir 响应非 JSON: %w", err)
	}
	if !bool(parsed.State) {
		code := parsed.errCode()
		msg := parsed.errMsg()
		codeStr := strconv.FormatInt(code, 10)
		c.note115Risk911(ctx, codeStr, msg)
		if isCookieAuthExpiredCode(codeStr, msg) {
			c.RecordCookieAuthExpired(ctx, codeStr, msg)
			return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, code, msg)
		}
		if isCookieRateLimitCode(codeStr, msg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCloudGuardTripped, code, msg)
		}
		return nil, fmt.Errorf("%w: export_dir 业务错误 code=%d msg=%s", ErrStorageQuery, code, msg)
	}
	c.RecordCookieAuthSuccess()
	return parsed.Data, nil
}

// ExportDirTree 通过 115 官方「导出目录树」接口一次性取回指定目录的完整路径树。
// 返回的路径为相对导出根目录的路径（不含“根目录”节点），例如 "动漫原创/xxx.mkv"。
// 限制：同一时刻只允许一个导出任务，导出任务不可中止；空目录不导出；导出文件不产生 LifeEvent。
func (c *Client) ExportDirTree(ctx context.Context, cid string) ([]string, error) {
	if strings.TrimSpace(cid) == "" {
		cid = "0"
	}
	start := url.Values{}
	start.Set("file_ids", cid)
	start.Set("target", "U_1_0")
	data, err := c.exportDirRequest(ctx, domain.QoSP2Backfill, http.MethodPost, start)
	if err != nil {
		return nil, err
	}
	var startObj struct {
		ExportID flexString `json:"export_id"`
	}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &startObj)
	}
	exportID := strings.TrimSpace(startObj.ExportID.String())
	if exportID == "" {
		return nil, fmt.Errorf("115 export_dir 未返回 export_id: %s", strings.TrimSpace(string(data)))
	}
	if l := c.Logger(); l != nil {
		l.InfoContext(ctx, "115 export_dir 导出任务已提交", "export_id", exportID)
	}

	poll := url.Values{}
	poll.Set("export_id", exportID)
	pollTicker := time.NewTicker(2 * time.Second)
	defer pollTicker.Stop()
	deadlineCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	var fileID, pickCode string
	for {
		pdata, perr := c.exportDirRequest(deadlineCtx, domain.QoSP2Backfill, http.MethodGet, poll)
		if perr != nil {
			return nil, perr
		}
		if len(pdata) > 0 && strings.TrimSpace(string(pdata)) != "{}" && strings.TrimSpace(string(pdata)) != "null" {
			var obj struct {
				FileID   flexString `json:"file_id"`
				PickCode string     `json:"pick_code"`
			}
			if json.Unmarshal(pdata, &obj) == nil && obj.FileID.String() != "" {
				fileID = strings.TrimSpace(obj.FileID.String())
				pickCode = strings.TrimSpace(obj.PickCode)
				if l := c.Logger(); l != nil {
					l.InfoContext(ctx, "115 export_dir 导出完成", "file_id", fileID, "pick_code_len", len(pickCode))
				}
				break
			}
		}
		select {
		case <-deadlineCtx.Done():
			return nil, fmt.Errorf("115 export_dir 等待导出完成超时: %w", deadlineCtx.Err())
		case <-pollTicker.C:
		}
	}

	if fileID != "" {
		cleanupID := fileID
		defer func() {
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer dcancel()
			if derr := c.DeleteIDs(dctx, []string{cleanupID}); derr != nil {
				if l := c.Logger(); l != nil {
					l.WarnContext(ctx, "115 export_dir 临时导出文件清理失败", "file_id", cleanupID, "error", derr.Error())
				}
			}
		}()
	}
	slug := strings.TrimSpace(c.cfg.StorageSlug)
	if slug == "" {
		slug = "u115"
	}
	if l := c.Logger(); l != nil {
		l.InfoContext(ctx, "115 export_dir 开始解析导出文件直链", "file_id", fileID)
	}
	dl, err := c.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug: slug, PickCode: pickCode, RemoteFileID: fileID, Priority: domain.QoSP2Backfill,
	})
	if err != nil {
		return nil, err
	}
	if l := c.Logger(); l != nil {
		l.InfoContext(ctx, "115 export_dir 导出文件直链解析成功", "file_id", fileID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.URL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range dl.Headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", DefaultOpenAPIUA)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("115 export_dir 下载导出文件 HTTP %d", resp.StatusCode)
	}
	const maxExportDirBytes = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxExportDirBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxExportDirBytes {
		return nil, fmt.Errorf("115 export_dir 导出文件超过 %d 字节上限", maxExportDirBytes)
	}
	text := decodeExportDirUTF16(raw)
	paths := parseExportDirTreePaths(text)
	if len(paths) == 0 {
		return nil, fmt.Errorf("115 export_dir 导出树为空")
	}
	if l := c.Logger(); l != nil {
		sample := ""
		if len(paths) > 0 {
			sample = paths[0]
		}
		l.InfoContext(ctx, "115 export_dir 目录树解析完成", "paths", len(paths), "first_path", sample, "raw_bytes", len(raw))
	}
	return paths, nil
}

// decodeExportDirUTF16 解码 115 导出目录树文件（UTF-16，可能带 BOM）。
func decodeExportDirUTF16(raw []byte) string {
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return string(raw[3:])
	}
	b := raw
	var order binary.ByteOrder = binary.LittleEndian
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		b = raw[2:]
	} else if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		b = raw[2:]
		order = binary.BigEndian
	}
	if len(b)%2 != 0 {
		b = b[:len(b)-1]
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, order.Uint16(b[i:i+2]))
	}
	return string(utf16.Decode(u))
}

// parseExportDirTreePaths 解析 115 导出的层级文本（树形缩进 + 名称），返回不带顶层“根目录”的完整路径列表。
func parseExportDirTreePaths(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	var out []string
	var stack []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		i := strings.IndexAny(line, "-—–")
		if i < 0 {
			continue
		}
		depth := strings.Count(line[:i], "| ")
		rest := line[i:]
		if strings.HasPrefix(rest, "—") || strings.HasPrefix(rest, "–") {
			rest = strings.TrimLeft(rest, "—–")
		} else if strings.HasPrefix(rest, "- ") {
			rest = rest[2:]
		} else if strings.HasPrefix(rest, "-") {
			rest = rest[1:]
		}
		name := strings.TrimSpace(rest)
		if name == "" {
			continue
		}
		if name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.ContainsRune(name, 0) {
			continue
		}
		if depth == 0 && (name == "根目录" || strings.EqualFold(name, "root")) {
			stack = stack[:0]
			continue
		}
		if depth < len(stack) {
			stack = stack[:depth]
		} else {
			for len(stack) < depth {
				stack = append(stack, "")
			}
		}
		stack = append(stack, name)
		out = append(out, path.Join(stack...))
	}
	return out
}
