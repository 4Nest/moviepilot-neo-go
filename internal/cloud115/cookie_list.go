package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const defaultNatsortFilesURL = "https://aps.115.com/natsort/files.php"

// shouldFallbackToCookieRead 判断 OpenAPI 失败时是否应无缝回退至健康的多端 Cookie 通道执行只读列目录/查项。
func (c *Client) shouldFallbackToCookieRead(err error) bool {
	if err == nil || c.channelPriority() == PriorityOpenAPIOnly || !c.HasHealthyCookieChannel() {
		return false
	}
	if errors.Is(err, ErrNotAuthenticated) || errors.Is(err, ErrCloudGuardTripped) || errors.Is(err, ErrCloudGuardFrozen) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "40140125") ||
		strings.Contains(msg, "40140126") ||
		strings.Contains(msg, "40140123") ||
		strings.Contains(msg, "40140119") ||
		strings.Contains(msg, "40140120") ||
		strings.Contains(msg, "access_token") ||
		strings.Contains(msg, "refresh_token")
}

func (c *Client) cookieNatsortEndpoint() string {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" || strings.EqualFold(base, DefaultWebAPIBaseURL) {
		return defaultNatsortFilesURL
	}
	return base + "/natsort/files.php"
}

type cookieFilesResp struct {
	State   flexBool        `json:"state"`
	ErrNo   flexInt64       `json:"errNo"`
	Errno   flexInt64       `json:"errno"`
	Code    flexInt64       `json:"code"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (r *cookieFilesResp) errCode() int64 {
	if r.ErrNo != 0 {
		return int64(r.ErrNo)
	}
	if r.Errno != 0 {
		return int64(r.Errno)
	}
	return int64(r.Code)
}

func (r *cookieFilesResp) errMsg() string {
	return firstNonEmptyTip(r.Error, r.Message, "115 Cookie 列目录接口返回错误")
}

type cookieFileEntry struct {
	FID flexString `json:"fid"` // 文件 ID（目录为空）
	CID flexString `json:"cid"` // 目录时为自身 ID，文件时为父目录 ID
	PID flexString `json:"pid"` // 目录时为父目录 ID
	N   string     `json:"n"`   // 文件/目录名
	S   any        `json:"s"`   // 文件大小
	PC  string     `json:"pc"`  // pick_code
	SHA string     `json:"sha"` // sha1
	ICO string     `json:"ico"` // 扩展名
	TE  any        `json:"te"`  // 修改时间戳
	T   any        `json:"t"`   // 兼容时间戳
}

func (c *Client) fetchCookieDirPage(ctx context.Context, priority domain.QoSPriority, ck *CookieCredential, endpoint string, q url.Values) (*cookieFilesResp, error) {
	if err := c.qos.Acquire(ctx, priority, BucketCookieAPI); err != nil {
		return nil, err
	}
	reqURL := endpoint
	if len(q) > 0 {
		reqURL += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", ck.Cookie)
	req.Header.Set("User-Agent", DefaultOpenAPIUA)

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
		return nil, fmt.Errorf("cloud115 cookie files HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	var parsed cookieFilesResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("cloud115 cookie files 响应非 JSON: %w", err)
	}
	return &parsed, nil
}

// listDirCookieUncached 通过 115 多端 Cookie（含 TV/Web/Android/小程序）分页列出目录直属子项。
// 遇到 115 排序切换码 20130827 或非 Web 端受限码 99 时，自动透明切换至 aps.115.com/natsort/files.php。
func (c *Client) listDirCookieUncached(ctx context.Context, priority domain.QoSPriority, cid string, normDir string, maxItems int) ([]FileItem, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, ErrChannelUnavailable
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	primaryURL := base + "/files"
	natsortURL := c.cookieNatsortEndpoint()
	useNatsort := false

	var all []FileItem
	offset := 0
	for {
		pageLimit := 1150
		if maxItems > 0 {
			remain := maxItems - len(all)
			if remain <= 0 {
				break
			}
			if remain < pageLimit {
				pageLimit = remain
			}
		}

		buildQuery := func(natsort bool) url.Values {
			q := url.Values{}
			q.Set("aid", "1")
			q.Set("cid", cid)
			if natsort {
				q.Set("o", "file_name")
				q.Set("asc", "1")
			} else {
				q.Set("o", "user_ptime")
				q.Set("asc", "0")
			}
			q.Set("offset", strconv.Itoa(offset))
			q.Set("show_dir", "1")
			q.Set("limit", strconv.Itoa(pageLimit))
			q.Set("snap", "0")
			q.Set("record_open_time", "0")
			q.Set("format", "json")
			q.Set("fc_mix", "0")
			return q
		}

		endpoint := primaryURL
		if useNatsort {
			endpoint = natsortURL
		}
		parsed, err := c.fetchCookieDirPage(ctx, priority, ck, endpoint, buildQuery(useNatsort))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrStorageQuery, err)
		}
		if !bool(parsed.State) {
			code := parsed.errCode()
			// 20130827：115 要求切换到 natsort/files.php；99：非 Web 端 Cookie 在 webapi 受限时回退 natsort
			if !useNatsort && (code == 20130827 || code == 99) {
				useNatsort = true
				parsed, err = c.fetchCookieDirPage(ctx, priority, ck, natsortURL, buildQuery(true))
				if err != nil {
					return nil, fmt.Errorf("%w: %w", ErrStorageQuery, err)
				}
			}
			if !bool(parsed.State) {
				finalCode := parsed.errCode()
				finalMsg := parsed.errMsg()
				codeStr := strconv.FormatInt(finalCode, 10)
				c.note115Risk911(ctx, codeStr, finalMsg)
				if isCookieAuthExpiredCode(codeStr, finalMsg) {
					c.RecordCookieAuthExpired(ctx, codeStr, finalMsg)
					return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, finalCode, finalMsg)
				}
				if isCookieRateLimitCode(codeStr, finalMsg) {
					c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
					return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCloudGuardTripped, finalCode, finalMsg)
				}
				return nil, fmt.Errorf("%w: cloud115 cookie files 业务错误 code=%d msg=%s", ErrStorageQuery, finalCode, finalMsg)
			}
		}
		c.RecordCookieAuthSuccess()

		trimmed := strings.TrimSpace(string(parsed.Data))
		if trimmed == "" || trimmed == "null" || trimmed == "{}" || trimmed == "[]" {
			break
		}
		var entries []cookieFileEntry
		if err := json.Unmarshal(parsed.Data, &entries); err != nil {
			return nil, fmt.Errorf("%w: 解析 115 Cookie 目录条目失败: %v", ErrStorageQuery, err)
		}
		if len(entries) == 0 {
			break
		}

		for _, entry := range entries {
			name := strings.TrimSpace(entry.N)
			if name == "" {
				continue
			}
			fid := strings.TrimSpace(entry.FID.String())
			isDir := fid == ""
			fileID := fid
			parentID := cid
			if isDir {
				fileID = strings.TrimSpace(entry.CID.String())
				if p := strings.TrimSpace(entry.PID.String()); p != "" {
					parentID = p
				}
			}
			if fileID == "" {
				continue
			}
			childPath := path.Join(normDir, name)
			ext := strings.TrimSpace(entry.ICO)
			if !isDir && ext == "" {
				ext = strings.TrimPrefix(path.Ext(name), ".")
			}
			modTime := parseAnyInt64(entry.TE)
			if modTime <= 0 {
				modTime = parseAnyInt64(entry.T)
			}
			all = append(all, FileItem{
				Storage:    c.cfg.StorageSlug,
				FileID:     fileID,
				ParentCID:  parentID,
				PickCode:   strings.TrimSpace(entry.PC),
				Name:       name,
				Path:       normalizeCloudPath(childPath, isDir),
				Size:       parseAnyInt64(entry.S),
				SHA1:       strings.TrimSpace(entry.SHA),
				IsDir:      isDir,
				Extension:  ext,
				ModifyTime: modTime,
			})
		}

		if len(entries) < pageLimit {
			break
		}
		offset += len(entries)
	}
	return all, nil
}

// ListDirByCookiePath 通过 115 Cookie 通道列出云端目录直属子项：
// CD2 模式优先用 CD2 Stat 解析目录 ID，否则回退 Cookie /files/getid，再由 Cookie /files 分页列出。
// 供 115 export_dir 目录树中未命中本地缓存的条目按父目录批量补全 file_id / pick_code。
func (c *Client) ListDirByCookiePath(ctx context.Context, cloudDir string) ([]FileItem, error) {
	if c == nil || !c.HasHealthyCookieChannel() {
		return nil, ErrChannelUnavailable
	}
	norm := normalizeCloudPath(cloudDir, true)
	cid := ""
	if b, on, berr := c.cd2BackendBranch(); on && berr == nil && b != nil {
		if e, serr := b.Stat(ctx, norm); serr == nil && e != nil {
			cid = strings.TrimSpace(e.ID)
		}
	}
	if cid == "" {
		dir, err := c.getItemStrictCookie(ctx, norm)
		if err != nil {
			return nil, err
		}
		if dir == nil || !dir.IsDir {
			return nil, nil
		}
		cid = strings.TrimSpace(dir.FileID)
	}
	return c.listDirCookieUncached(ctx, domain.QoSP2Backfill, cid, norm, 0)
}

// getItemStrictCookie 通过 Cookie 通道解析任意 115 云端路径（优先 /files/getid，未命中或文件场景自动逐层向下查项）。
func (c *Client) getItemStrictCookie(ctx context.Context, norm string) (*FileItem, error) {
	if norm == "/" || norm == "" {
		return &FileItem{
			Storage:    c.cfg.StorageSlug,
			FileID:     "0",
			ParentCID:  "0",
			Name:       "/",
			Path:       "/",
			IsDir:      true,
			ModifyTime: time.Now().Unix(),
		}, nil
	}
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, ErrChannelUnavailable)
	}

	// 1. 优先尝试 /files/getid 快速解析目录 ID（单次请求，零逐层遍历）
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	if err := c.qos.Acquire(ctx, domain.QoSP1Transfer, BucketCookieAPI); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, err)
	}
	q := url.Values{}
	q.Set("path", norm)
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, base+"/files/getid?"+q.Encode(), nil)
	if rerr == nil {
		req.Header.Set("Cookie", ck.Cookie)
		req.Header.Set("User-Agent", DefaultOpenAPIUA)
		if resp, derr := c.httpClient.Do(req); derr == nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusTooManyRequests:
				c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
				return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCloudGuardTripped)
			case http.StatusUnauthorized:
				c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
				return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCookieAuthExpired)
			case http.StatusForbidden:
				return nil, fmt.Errorf("%w: cloud115 /files/getid HTTP 403", ErrStorageQuery)
			case http.StatusOK:
				var parsed struct {
					State   flexBool   `json:"state"`
					ID      flexString `json:"id"`
					ErrNo   flexInt64  `json:"errNo"`
					Errno   flexInt64  `json:"errno"`
					Code    flexInt64  `json:"code"`
					Error   string     `json:"error"`
					Message string     `json:"message"`
				}
				if json.Unmarshal(raw, &parsed) == nil {
					if bool(parsed.State) {
						c.RecordCookieAuthSuccess()
						if id := strings.TrimSpace(parsed.ID.String()); id != "" && id != "0" {
							item := &FileItem{
								Storage: c.cfg.StorageSlug,
								FileID:  id,
								Name:    path.Base(norm),
								Path:    normalizeCloudPath(norm, true),
								IsDir:   true,
							}
							c.putCachedFolder(item)
							return item, nil
						}
					} else {
						code := int64(parsed.ErrNo)
						if code == 0 {
							code = int64(parsed.Errno)
						}
						if code == 0 {
							code = int64(parsed.Code)
						}
						codeStr := ""
						if code != 0 {
							codeStr = strconv.FormatInt(code, 10)
						}
						msg := firstNonEmptyTip(parsed.Error, parsed.Message, "")
						c.note115Risk911(ctx, codeStr, msg)
						if isCookieAuthExpiredCode(codeStr, msg) {
							c.RecordCookieAuthExpired(ctx, codeStr, msg)
							return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, code, msg)
						}
						if isCookieRateLimitCode(codeStr, msg) {
							c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
							return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCloudGuardTripped)
						}
					}
				}
			}
		} else if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ctx.Err())
		}
	}

	// 2. 回退按路径段逐级走 listDirCookieUncached 精确匹配（兼容文件与非 web 端 Cookie）
	segs := strings.Split(strings.Trim(norm, "/"), "/")
	curCID := "0"
	curPath := "/"
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		children, err := c.listDirCookieUncached(ctx, domain.QoSP1Transfer, curCID, curPath, 0)
		if err != nil {
			return nil, err
		}
		var matched *FileItem
		for idx := range children {
			if children[idx].Name == seg {
				cp := children[idx]
				matched = &cp
				break
			}
		}
		if matched == nil {
			c.invalidateFolderCache(norm)
			return nil, nil
		}
		if matched.IsDir {
			c.putCachedFolder(matched)
		}
		if i == len(segs)-1 {
			return matched, nil
		}
		if !matched.IsDir {
			return nil, nil
		}
		curCID = matched.FileID
		curPath = matched.Path
	}
	return nil, nil
}

// createFolderViaCookie 通过 115 WebAPI Cookie 通道（/files/add）在父目录 CID 下创建单个子目录，
// 支持纯 Cookie 模式或 OpenAPI 冷却期下的建目录与 MultiPlayback 分身复制。
func (c *Client) createFolderViaCookie(ctx context.Context, parentCID, parentPath, name string) (*FileItem, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, c.cookieChannelUnavailableErr()
	}
	if err := c.qos.Acquire(ctx, domain.QoSP1Transfer, BucketCookieAPI); err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	ua := strings.TrimSpace(ck.UserAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}
	newPath := normalizeCloudPath(path.Join(normalizeCloudPath(parentPath, true), name), true)

	form := url.Values{}
	form.Set("pid", parentCID)
	form.Set("cname", name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/files/add", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", ck.Cookie)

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
		return nil, fmt.Errorf("cloud115 cookie 创建目录 HTTP %d: %s", resp.StatusCode, newPath)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		State   flexBool        `json:"state"`
		CID     flexString      `json:"cid"`
		FileID  flexString      `json:"file_id"`
		ErrNo   flexInt64       `json:"errNo"`
		Errno   flexInt64       `json:"errno"`
		Code    flexInt64       `json:"code"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("cloud115 cookie 创建目录响应非 JSON: %w", err)
	}
	if !bool(parsed.State) {
		code := int64(parsed.ErrNo)
		if code == 0 {
			code = int64(parsed.Errno)
		}
		if code == 0 {
			code = int64(parsed.Code)
		}
		msg := firstNonEmptyTip(parsed.Error, parsed.Message, "115 Cookie 创建目录失败")
		codeStr := ""
		if code != 0 {
			codeStr = strconv.FormatInt(code, 10)
		}
		if code == 20004 {
			existing, gerr := c.getItemStrictCookie(ctx, newPath)
			if gerr != nil {
				return nil, gerr
			}
			if existing != nil && !existing.IsDir {
				return nil, fmt.Errorf("cloud115 目标路径已存在同名文件: %s", newPath)
			}
			if existing != nil {
				if existing.ParentCID == "" {
					existing.ParentCID = parentCID
				}
				c.putCachedFolder(existing)
				return existing, nil
			}
		}
		c.note115Risk911(ctx, codeStr, msg)
		if isCookieAuthExpiredCode(codeStr, msg) {
			c.RecordCookieAuthExpired(ctx, codeStr, msg)
			return nil, fmt.Errorf("%w (code=%d msg=%s)", ErrCookieAuthExpired, code, msg)
		}
		if isCookieRateLimitCode(codeStr, msg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return nil, fmt.Errorf("%w (code=%d msg=%s)", ErrCloudGuardTripped, code, msg)
		}
		return nil, fmt.Errorf("cloud115 cookie 创建目录失败 (%d): %s %s", code, newPath, msg)
	}

	c.RecordCookieAuthSuccess()
	cid := strings.TrimSpace(parsed.CID.String())
	if cid == "" {
		cid = strings.TrimSpace(parsed.FileID.String())
	}
	if cid == "" && len(parsed.Data) > 0 {
		var data struct {
			CID    flexString `json:"cid"`
			FileID flexString `json:"file_id"`
		}
		if unmarshalObjectOrEmpty(parsed.Data, &data) == nil {
			cid = strings.TrimSpace(data.CID.String())
			if cid == "" {
				cid = strings.TrimSpace(data.FileID.String())
			}
		}
	}
	if cid == "" || cid == "0" {
		// 极少数 WebAPI 变体返回 state=true 但省略 cid，通过 /files/getid 查回权威 CID
		if existing, gerr := c.getItemStrictCookie(ctx, newPath); gerr == nil && existing != nil && existing.IsDir && existing.FileID != "" {
			if existing.ParentCID == "" {
				existing.ParentCID = parentCID
			}
			c.putCachedFolder(existing)
			return existing, nil
		}
		return nil, fmt.Errorf("cloud115 cookie 创建目录未返回有效 CID: %s", newPath)
	}
	item := &FileItem{
		Storage:    c.cfg.StorageSlug,
		FileID:     cid,
		ParentCID:  parentCID,
		Name:       name,
		Path:       newPath,
		IsDir:      true,
		ModifyTime: time.Now().Unix(),
	}
	c.putCachedFolder(item)
	return item, nil
}

// getInfoByIDCookie 通过 115 Cookie 通道按目录/文件 ID 回查元数据与祖先路径链（供纯 Cookie 模式或 OpenAPI 降级单点自愈使用）。
// 优先调用 /category/get（单次轻量获取文件名、pick_code 与完整 paths 祖先链），未返回路径链时回退 /files?cid=<id>&limit=1 解析顶层 path 数组。
func (c *Client) getInfoByIDCookie(ctx context.Context, priority domain.QoSPriority, fileID string) (*folderInfoData, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil, nil
	}
	if fileID == "0" {
		return &folderInfoData{
			FileID:       "0",
			FileName:     "/",
			FileCategory: "0",
		}, nil
	}
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, c.cookieChannelUnavailableErr())
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	ua := strings.TrimSpace(ck.UserAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}

	// 1. 优先尝试 /category/get?aid=1&cid=<fileID>
	if err := c.qos.Acquire(ctx, priority, BucketCookieAPI); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, err)
	}
	q := url.Values{}
	q.Set("aid", "1")
	q.Set("cid", fileID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/category/get?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", ck.Cookie)
	req.Header.Set("User-Agent", ua)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, readErr)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCloudGuardTripped)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCookieAuthExpired)
	}

	var categoryErr error
	if resp.StatusCode == http.StatusOK {
		var cat struct {
			State        *flexBool  `json:"state"`
			ErrNo        flexInt64  `json:"errNo"`
			Errno        flexInt64  `json:"errno"`
			Code         flexInt64  `json:"code"`
			Error        string     `json:"error"`
			Message      string     `json:"message"`
			FileID       flexString `json:"file_id"`
			CID          flexString `json:"cid"`
			FileName     string     `json:"file_name"`
			FileCategory flexString `json:"file_category"`
			PickCode     string     `json:"pick_code"`
			SizeByte     any        `json:"size_byte"`
			Size         any        `json:"size"`
			Utime        any        `json:"utime"`
			SHA1         string     `json:"sha1"`
			Paths        []struct {
				FileID flexString `json:"file_id"`
				CID    flexString `json:"cid"`
				Name   string     `json:"file_name"`
				Alt    string     `json:"name"`
			} `json:"paths"`
			Path []struct {
				FileID flexString `json:"file_id"`
				CID    flexString `json:"cid"`
				Name   string     `json:"file_name"`
				Alt    string     `json:"name"`
			} `json:"path"`
		}
		if jerr := json.Unmarshal(raw, &cat); jerr == nil {
			code := int64(cat.ErrNo)
			if code == 0 {
				code = int64(cat.Errno)
			}
			if code == 0 {
				code = int64(cat.Code)
			}
			msg := firstNonEmptyTip(cat.Error, cat.Message, "")
			codeStr := ""
			if code != 0 {
				codeStr = strconv.FormatInt(code, 10)
			}
			if cat.State != nil && !bool(*cat.State) {
				c.note115Risk911(ctx, codeStr, msg)
				if isCookieAuthExpiredCode(codeStr, msg) {
					c.RecordCookieAuthExpired(ctx, codeStr, msg)
					return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, code, msg)
				}
				if isCookieRateLimitCode(codeStr, msg) {
					c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
					return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCloudGuardTripped, code, msg)
				}
				if code == 50003 || code == 430004 || code == 990009 {
					return nil, nil
				}
				categoryErr = fmt.Errorf("cloud115 cookie /category/get 错误 code=%d msg=%s", code, msg)
			} else if strings.TrimSpace(cat.FileName) != "" {
				c.RecordCookieAuthSuccess()
				info := &folderInfoData{
					FileID:       flexString(firstNonEmptyTip(strings.TrimSpace(cat.FileID.String()), strings.TrimSpace(cat.CID.String()), fileID)),
					FileName:     strings.TrimSpace(cat.FileName),
					FileCategory: flexString(firstNonEmptyTip(strings.TrimSpace(cat.FileCategory.String()), "0")),
					PickCode:     strings.TrimSpace(cat.PickCode),
					SizeByte:     cat.SizeByte,
					Size:         cat.Size,
					Utime:        cat.Utime,
					SHA1:         strings.TrimSpace(cat.SHA1),
				}
				rawPaths := cat.Paths
				if len(rawPaths) == 0 {
					rawPaths = cat.Path
				}
				for _, p := range rawPaths {
					pid := strings.TrimSpace(firstNonEmptyTip(p.FileID.String(), p.CID.String()))
					pname := strings.TrimSpace(firstNonEmptyTip(p.Name, p.Alt))
					if pid == fileID {
						continue
					}
					if pid != "" || pname != "" {
						info.Paths = append(info.Paths, struct {
							FileID flexString `json:"file_id"`
							Name   string     `json:"file_name"`
						}{
							FileID: flexString(pid),
							Name:   pname,
						})
					}
				}
				return info, nil
			}
		} else {
			categoryErr = fmt.Errorf("cloud115 cookie /category/get 响应非 JSON: %w", jerr)
		}
	} else if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
		categoryErr = fmt.Errorf("cloud115 cookie /category/get HTTP %d", resp.StatusCode)
	}

	// 2. 回退通过 /files?aid=1&cid=<fileID>&limit=1 解析顶层 path 祖先链（兼容非 Web Cookie 与 natsort）
	buildFilesQuery := func(natsort bool) url.Values {
		fq := url.Values{}
		fq.Set("aid", "1")
		fq.Set("cid", fileID)
		if natsort {
			fq.Set("o", "file_name")
			fq.Set("asc", "1")
		} else {
			fq.Set("o", "user_ptime")
			fq.Set("asc", "0")
		}
		fq.Set("offset", "0")
		fq.Set("show_dir", "1")
		fq.Set("limit", "1")
		fq.Set("snap", "0")
		fq.Set("format", "json")
		fq.Set("fc_mix", "0")
		return fq
	}

	fetchPathFromFiles := func(endpoint string, fq url.Values) (*folderInfoData, int64, string, bool, error) {
		if err := c.qos.Acquire(ctx, priority, BucketCookieAPI); err != nil {
			return nil, 0, "", false, fmt.Errorf("%w: %w", ErrStorageQuery, err)
		}
		fReq, ferr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+fq.Encode(), nil)
		if ferr != nil {
			return nil, 0, "", false, ferr
		}
		fReq.Header.Set("Cookie", ck.Cookie)
		fReq.Header.Set("User-Agent", ua)
		fResp, derr := c.httpClient.Do(fReq)
		if derr != nil {
			return nil, 0, "", false, fmt.Errorf("%w: %w", ErrStorageQuery, derr)
		}
		fRaw, rerr := io.ReadAll(io.LimitReader(fResp.Body, 4<<20))
		fResp.Body.Close()
		if rerr != nil {
			return nil, 0, "", false, fmt.Errorf("%w: %w", ErrStorageQuery, rerr)
		}
		if fResp.StatusCode == http.StatusTooManyRequests {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return nil, 429, "HTTP 429", false, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCloudGuardTripped)
		}
		if fResp.StatusCode == http.StatusUnauthorized {
			c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
			return nil, 401, "HTTP 401", false, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCookieAuthExpired)
		}
		if fResp.StatusCode != http.StatusOK {
			return nil, int64(fResp.StatusCode), fmt.Sprintf("HTTP %d", fResp.StatusCode), false, fmt.Errorf("%w: cloud115 cookie files HTTP %d", ErrStorageQuery, fResp.StatusCode)
		}
		var parsed struct {
			State   flexBool  `json:"state"`
			ErrNo   flexInt64 `json:"errNo"`
			Errno   flexInt64 `json:"errno"`
			Code    flexInt64 `json:"code"`
			Error   string    `json:"error"`
			Message string    `json:"message"`
			Path    []struct {
				CID    flexString `json:"cid"`
				FileID flexString `json:"file_id"`
				Name   string     `json:"name"`
				Alt    string     `json:"file_name"`
			} `json:"path"`
		}
		if jerr := json.Unmarshal(fRaw, &parsed); jerr != nil {
			return nil, 0, "", false, fmt.Errorf("%w: cloud115 cookie files 响应非 JSON: %w", ErrStorageQuery, jerr)
		}
		code := int64(parsed.ErrNo)
		if code == 0 {
			code = int64(parsed.Errno)
		}
		if code == 0 {
			code = int64(parsed.Code)
		}
		msg := firstNonEmptyTip(parsed.Error, parsed.Message, "")
		if !bool(parsed.State) {
			return nil, code, msg, false, nil
		}
		c.RecordCookieAuthSuccess()
		if len(parsed.Path) == 0 {
			return nil, 0, "", true, nil
		}
		last := parsed.Path[len(parsed.Path)-1]
		lastCID := strings.TrimSpace(firstNonEmptyTip(last.CID.String(), last.FileID.String()))
		lastName := strings.TrimSpace(firstNonEmptyTip(last.Name, last.Alt))
		if lastCID != fileID || lastName == "" {
			return nil, 0, "", true, nil
		}
		info := &folderInfoData{
			FileID:       flexString(fileID),
			FileName:     lastName,
			FileCategory: "0",
		}
		for _, anc := range parsed.Path[:len(parsed.Path)-1] {
			aid := strings.TrimSpace(firstNonEmptyTip(anc.CID.String(), anc.FileID.String()))
			aname := strings.TrimSpace(firstNonEmptyTip(anc.Name, anc.Alt))
			info.Paths = append(info.Paths, struct {
				FileID flexString `json:"file_id"`
				Name   string     `json:"file_name"`
			}{
				FileID: flexString(aid),
				Name:   aname,
			})
		}
		return info, 0, "", true, nil
	}

	info, code, msg, okState, ferr := fetchPathFromFiles(base+"/files", buildFilesQuery(false))
	if ferr != nil {
		return nil, ferr
	}
	if !okState && (code == 20130827 || code == 99) {
		info, code, msg, okState, ferr = fetchPathFromFiles(c.cookieNatsortEndpoint(), buildFilesQuery(true))
		if ferr != nil {
			return nil, ferr
		}
	}
	if !okState {
		codeStr := ""
		if code != 0 {
			codeStr = strconv.FormatInt(code, 10)
		}
		c.note115Risk911(ctx, codeStr, msg)
		if isCookieAuthExpiredCode(codeStr, msg) {
			c.RecordCookieAuthExpired(ctx, codeStr, msg)
			return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, code, msg)
		}
		if isCookieRateLimitCode(codeStr, msg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCloudGuardTripped, code, msg)
		}
		if code == 50003 || code == 430004 || code == 990009 {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: cloud115 cookie files 查目录信息失败 code=%d msg=%s", ErrStorageQuery, code, msg)
	}
	if info != nil {
		return info, nil
	}
	if categoryErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, categoryErr)
	}
	return nil, nil
}
