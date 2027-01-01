package cloudgdrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type resumableSessionRecord struct {
	SessionURI     string    `json:"session_uri"`
	ExistingFileID string    `json:"existing_file_id,omitempty"`
	ParentID       string    `json:"parent_id"`
	FileName       string    `json:"file_name"`
	FileSize       int64     `json:"file_size"`
	SAIndex        int       `json:"sa_index"`
	CreatedAt      time.Time `json:"created_at"`
}

func (c *Client) sessionStorePath() string {
	if c.sessionDir == "" {
		return ""
	}
	return filepath.Join(c.sessionDir, "gdrive_resumable_sessions.json")
}

// ClearPersistedUploadSessions 清除所有本地持久化的断点续传会话文件（切号或断开连接时调用）。
func (c *Client) ClearPersistedUploadSessions() {
	if c == nil {
		return
	}
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	p := c.sessionStorePath()
	if p != "" {
		_ = os.Remove(p)
		_ = os.Remove(p + ".tmp")
	}
}

func buildSessionKey(credFP, parentID, fileName, localPath, localMD5 string, size, mtimeNano int64) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%s|%d|%d", credFP, parentID, fileName, localPath, strings.ToLower(strings.TrimSpace(localMD5)), size, mtimeNano)
	return hex.EncodeToString(h.Sum(nil))
}

func (c *Client) loadSessionLocked() map[string]resumableSessionRecord {
	path := c.sessionStorePath()
	if path == "" {
		return map[string]resumableSessionRecord{}
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return map[string]resumableSessionRecord{}
	}
	var m map[string]resumableSessionRecord
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]resumableSessionRecord{}
	}
	now := c.now()
	for k, v := range m {
		if v.SessionURI == "" || now.Sub(v.CreatedAt) > defaultSessionMaxAge {
			delete(m, k)
		}
	}
	return m
}

func (c *Client) saveSessionLocked(m map[string]resumableSessionRecord) {
	path := c.sessionStorePath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (c *Client) getResumableSession(key string) (resumableSessionRecord, bool) {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	m := c.loadSessionLocked()
	rec, ok := m[key]
	return rec, ok
}

func (c *Client) putResumableSession(key string, rec resumableSessionRecord) {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	m := c.loadSessionLocked()
	m[key] = rec
	c.saveSessionLocked(m)
}

func (c *Client) deleteResumableSession(key string) {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	m := c.loadSessionLocked()
	if _, exists := m[key]; exists {
		delete(m, key)
		c.saveSessionLocked(m)
	}
}

// ClearPersistedSessions 清空本地持久化的断点续传会话文件（断连或切换账号时调用）。
func (c *Client) ClearPersistedSessions() {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	if p := c.sessionStorePath(); p != "" {
		_ = os.Remove(p)
	}
}

func computeLocalMD5(localPath string) (string, int64, int64, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, 0, err
	}
	if fi.IsDir() {
		return "", 0, 0, errors.New("不能上传目录")
	}
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), fi.Size(), fi.ModTime().UnixNano(), nil
}

// UploadWithOptions 将本地文件通过 Google Drive Resumable Upload 上传至目标父目录：
// - 支持 7 天持久化断点续传（308 Resume Incomplete 精确恢复偏移）；
// - 支持同名文件覆盖原地 PATCH 更新（保持原 FileID 不变，绝不产生重名幽灵副本）；
// - 支持多 Service Account 池在 750GB 日限额 403 时自动轮换续传；
// - 上传完成后校验远端 size 与 MD5 一致性并清理断点会话与父目录缓存。
func (c *Client) UploadWithOptions(ctx context.Context, parent FileItem, localPath, remoteName string, opts UploadOptions) (*UploadResult, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cleanName := strings.TrimSpace(remoteName)
	if cleanName == "" {
		cleanName = filepath.Base(localPath)
	}
	if cleanName == "" || cleanName == "." || cleanName == "/" || strings.ContainsAny(cleanName, `/\`) {
		return nil, fmt.Errorf("无效的目标文件名: %q", remoteName)
	}

	localMD5, fileSize, mtimeNano, err := computeLocalMD5(localPath)
	if err != nil {
		return nil, err
	}

	cred := c.SnapshotCredential()
	parentID := strings.TrimSpace(parent.FileID)
	if parentID == "" || parentID == "/" || parentID == "0" {
		parentID = cred.EffectiveRootID()
	}
	parentPath := normalizeCloudPath(parent.Path)

	// 1. 强一致检查父目录下是否已存在同名未删除项（防同名目录冲突 & 支持 PATCH 原地洗版覆盖）
	// GD-21: 若同名项为快捷方式，绝不原地 PATCH 目标外部原片；Overwrite=true 时先将快捷方式本体移入回收站再新建上传。
	existingFileID := ""
	existingShortcutID := ""
	matches, err := c.findDirectChildStrict(ctx, cred, parentID, parentPath, cleanName)
	if err != nil {
		return nil, err
	}
	for _, m := range matches {
		if m.IsDir {
			return nil, fmt.Errorf("目标目录已存在同名文件夹 %q，无法上传同名文件", joinCloudPath(parentPath, cleanName))
		}
		if m.IsShortcut {
			existingShortcutID = m.FileID
			break
		}
		existingFileID = m.FileID
		break
	}
	if (existingFileID != "" || existingShortcutID != "") && !opts.Overwrite {
		return nil, fmt.Errorf("%w: %s", ErrFileExists, joinCloudPath(parentPath, cleanName))
	}
	if existingShortcutID != "" && opts.Overwrite {
		if err := c.Trash(ctx, []string{existingShortcutID}); err != nil {
			return nil, fmt.Errorf("覆盖快捷方式前移入回收站失败: %w", err)
		}
	}

	// 2. 空文件（0 字节）快捷上传
	if fileSize == 0 {
		dto, err := c.uploadEmptyFile(ctx, parentID, existingFileID, cleanName)
		if err != nil {
			return nil, err
		}
		c.invalidateDirAndSubtree([]string{parentID}, []string{dto.ID})
		c.quotaCache.Invalidate()
		return &UploadResult{
			FileID:         dto.ID,
			FileName:       cleanName,
			CloudPath:      joinCloudPath(parentPath, cleanName),
			Size:           0,
			MD5:            localMD5,
			UpdatedInPlace: existingFileID != "",
		}, nil
	}

	sessKey := buildSessionKey(cred.IdentityFingerprint(), parentID, cleanName, localPath, localMD5, fileSize, mtimeNano)
	maxRotations := 4
	if cred.NormalizedAuthMode() == AuthModeServiceAccount {
		if len(cred.ServiceAccounts) > 1 {
			// GD-31：允许遍历全部 SA 池成员，不再硬编码截断为 6
			maxRotations = len(cred.ServiceAccounts) + 1
		} else {
			maxRotations = 2
		}
	}
	oauthRateRetries := 0
	var lastErr error

	for rot := 0; rot < maxRotations; rot++ {
		if err := c.limiter.Wait(ctx, "upload"); err != nil {
			return nil, err
		}
		token, curCred, credGen, saIdx, err := c.acquireAccessToken(ctx, false)
		if err != nil {
			return nil, err
		}

		// 3. 尝试复用持久化 Resumable Session（查询 308 精确偏移）
		var (
			sessionURI string
			offset     int64
			resumed    bool
		)
		if saved, ok := c.getResumableSession(sessKey); ok && saved.SessionURI != "" && saved.ExistingFileID == existingFileID {
			if saved.SAIndex == saIdx || saIdx < 0 {
				off, probeStatus, completedDTO, perr := c.probeResumableOffset(ctx, curCred, token, saved.SessionURI, fileSize)
				switch {
				case perr != nil:
					// GD-28：网络瞬时故障或 ctx 取消严禁删除本地断点会话
					return nil, perr
				case probeStatus == http.StatusPermanentRedirect:
					if off >= fileSize {
						// GD-26：异常越界偏移禁止静默回绕重传，清除无效会话并重开
						c.deleteResumableSession(sessKey)
					} else {
						sessionURI = saved.SessionURI
						offset = off
						resumed = off > 0
					}
				case probeStatus == http.StatusOK || probeStatus == http.StatusCreated:
					// GD-27：200/201 必须直接强校验探测响应体元数据（ID / Size / MD5），严禁按同名列表拿旧文件冒充成功
					c.deleteResumableSession(sessKey)
					if completedDTO != nil && strings.TrimSpace(completedDTO.ID) != "" {
						dtoID := strings.TrimSpace(completedDTO.ID)
						rSize, sizeErr := strconv.ParseInt(strings.TrimSpace(completedDTO.Size), 10, 64)
						rMD5 := strings.ToLower(strings.TrimSpace(completedDTO.MD5Checksum))
						idMatch := existingFileID == "" || dtoID == existingFileID
						sizeMatch := sizeErr == nil && rSize == fileSize
						md5Match := rMD5 != "" && rMD5 == strings.ToLower(localMD5)
						if idMatch && sizeMatch && md5Match {
							c.invalidateDirAndSubtree([]string{parentID}, []string{dtoID})
							c.quotaCache.Invalidate()
							return &UploadResult{
								FileID:         dtoID,
								FileName:       cleanName,
								CloudPath:      joinCloudPath(parentPath, cleanName),
								Size:           rSize,
								MD5:            rMD5,
								UpdatedInPlace: existingFileID != "",
								Resumed:        true,
							}, nil
						}
					}
					// 校验未通过（如文件内容已被替换为新版本或响应体缺失校验值）：安全重开新会话上传真实新内容
				case probeStatus == http.StatusNotFound || probeStatus == http.StatusGone:
					// 仅 404/410 确认远端会话已过期失效时才删除本地断点并重开
					c.deleteResumableSession(sessKey)
				case probeStatus == http.StatusUnauthorized:
					// GD-28：401 瞬时鉴权失效不删会话，刷新 Token 后进入下一轮重试
					lastErr = &APIError{StatusCode: probeStatus, Message: "探测断点上传进度鉴权失效"}
					_, _, _, _, _ = c.acquireAccessToken(ctx, true)
					continue
				case probeStatus == http.StatusForbidden && curCred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0:
					// SA 403 限流保留原会话不误删，轮换新 SA 重试
					if c.markSACooldownAndRotate(credGen, saIdx, "probe_403") {
						continue
					}
					return nil, &APIError{StatusCode: probeStatus, Message: "探测断点上传进度被拒绝"}
				default:
					// GD-28：5xx / 429 等瞬时服务端错误保留本地断点会话并返回错误待下次重试
					return nil, &APIError{StatusCode: probeStatus, Message: fmt.Sprintf("探测断点上传进度失败 (HTTP %d)", probeStatus)}
				}
			}
		}

		if sessionURI == "" {
			uri, ierr := c.initResumableSession(ctx, curCred, token, parentID, existingFileID, cleanName, fileSize)
			if ierr != nil {
				lastErr = ierr
				var apiErr *APIError
				if errors.As(ierr, &apiErr) {
					if apiErr.IsAuthError() {
						_, _, _, _, _ = c.acquireAccessToken(ctx, true)
						continue
					}
					if apiErr.IsQuotaOrRateLimit() {
						c.limiter.RecordThrottle("upload", c.rateLimitThrottleCooldown())
						if curCred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0 {
							if c.markSACooldownAndRotate(credGen, saIdx, apiErr.Reason) {
								continue
							}
						} else if apiErr.IsTransientRateLimit() && rot < maxRotations-1 && oauthRateRetries < 3 {
							if serr := sleepWithContext(ctx, c.rateLimitBackoff(oauthRateRetries)); serr != nil {
								return nil, serr
							}
							oauthRateRetries++
							continue
						}
					}
				}
				return nil, ierr
			}
			c.limiter.RecordSuccess("upload")
			sessionURI = uri
			offset = 0
			c.putResumableSession(sessKey, resumableSessionRecord{
				SessionURI:     sessionURI,
				ExistingFileID: existingFileID,
				ParentID:       parentID,
				FileName:       cleanName,
				FileSize:       fileSize,
				SAIndex:        saIdx,
				CreatedAt:      c.now(),
			})
		}

		// 4. 按 16 MiB 对齐块流式上传至 Google Drive
		dto, uerr := c.uploadChunksToSession(ctx, curCred, token, sessionURI, localPath, fileSize, offset, opts.OnProgress)
		if uerr != nil {
			lastErr = uerr
			var apiErr *APIError
			if errors.As(uerr, &apiErr) {
				if apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusGone {
					c.deleteResumableSession(sessKey)
					continue
				}
				if apiErr.IsQuotaOrRateLimit() && curCred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0 {
					c.deleteResumableSession(sessKey)
					if c.markSACooldownAndRotate(credGen, saIdx, apiErr.Reason) {
						continue
					}
				}
			}
			// 保留持久化 sessionURI 以便下一次任务/重启直接从 308 精确偏移续传
			return nil, uerr
		}

		// 5. 校验远端文件大小与 MD5 一致性，清理断点会话与缓存（GD-26：严格要求 remoteSize == fileSize 且拒绝空 Size 放行）
		c.deleteResumableSession(sessKey)
		remoteSize, sizeErr := strconv.ParseInt(strings.TrimSpace(dto.Size), 10, 64)
		if sizeErr != nil || remoteSize != fileSize {
			return nil, fmt.Errorf("Google Drive 上传校验失败：远端大小(%q)与本地大小(%d)不一致", dto.Size, fileSize)
		}
		if rmd5 := strings.ToLower(strings.TrimSpace(dto.MD5Checksum)); rmd5 != "" && rmd5 != strings.ToLower(localMD5) {
			return nil, fmt.Errorf("Google Drive 上传校验失败：远端 MD5(%s)与本地 MD5(%s)不一致", rmd5, localMD5)
		}
		c.invalidateDirAndSubtree([]string{parentID}, []string{dto.ID})
		c.quotaCache.Invalidate()
		return &UploadResult{
			FileID:         strings.TrimSpace(dto.ID),
			FileName:       cleanName,
			CloudPath:      joinCloudPath(parentPath, cleanName),
			Size:           fileSize,
			MD5:            localMD5,
			UpdatedInPlace: existingFileID != "",
			Resumed:        resumed,
		}, nil
	}
	if cred.NormalizedAuthMode() != AuthModeServiceAccount && lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrAllServiceAccountsExhausted
}

// uploadEmptyFile 创建或原地清空 0 字节文件：
// GD-25：当 existingFileID != "" 时必须向上传端点 PATCH /upload/drive/v3/files/{id}?uploadType=media 发送空请求体，
// 真正清空远端旧文件内容，严禁仅调元数据端点导致旧字节残留。
func (c *Client) uploadEmptyFile(ctx context.Context, parentID, existingFileID, name string) (*driveFileDTO, error) {
	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	q.Set("fields", driveFileFields)
	if existingFileID != "" {
		q.Set("uploadType", "media")
		fullURL := c.uploadBaseURL + "/upload/drive/v3/files/" + url.PathEscape(existingFileID) + "?" + q.Encode()
		if err := ValidateTrustedGoogleURL(fullURL, c.allowAnyHost); err != nil {
			return nil, err
		}
		cred := c.SnapshotCredential()
		maxRotations := 4
		if cred.NormalizedAuthMode() == AuthModeServiceAccount {
			if len(cred.ServiceAccounts) > 1 {
				maxRotations = len(cred.ServiceAccounts) + 1
			} else {
				maxRotations = 2
			}
		}
		oauthRateRetries := 0
		var lastErr error
		for rot := 0; rot < maxRotations; rot++ {
			if err := c.limiter.Wait(ctx, "upload"); err != nil {
				return nil, err
			}
			token, curCred, credGen, saIdx, err := c.acquireAccessToken(ctx, false)
			if err != nil {
				return nil, err
			}
			hc, err := c.httpClientFor(ctx, curCred, 30*time.Second, true)
			if err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fullURL, bytes.NewReader(nil))
			if err != nil {
				return nil, err
			}
			req.ContentLength = 0
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var dto driveFileDTO
				if err := json.Unmarshal(rawBody, &dto); err != nil || strings.TrimSpace(dto.ID) == "" {
					return nil, fmt.Errorf("解析 Google Drive 0 字节覆盖响应失败: %w", err)
				}
				return &dto, nil
			}
			apiErr := parseGoogleAPIError(resp.StatusCode, rawBody)
			lastErr = apiErr
			if apiErr.IsAuthError() && rot == 0 {
				_, _, _, _, _ = c.acquireAccessToken(ctx, true)
				continue
			}
			if apiErr.IsQuotaOrRateLimit() {
				c.limiter.RecordThrottle("upload", c.rateLimitThrottleCooldown())
				if curCred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0 {
					if c.markSACooldownAndRotate(credGen, saIdx, apiErr.Reason) {
						continue
					}
				} else if apiErr.IsTransientRateLimit() && rot < maxRotations-1 && oauthRateRetries < 3 {
					if serr := sleepWithContext(ctx, c.rateLimitBackoff(oauthRateRetries)); serr != nil {
						return nil, serr
					}
					oauthRateRetries++
					continue
				}
			}
			return nil, apiErr
		}
		if cred.NormalizedAuthMode() != AuthModeServiceAccount && lastErr != nil {
			return nil, lastErr
		}
		return nil, ErrAllServiceAccountsExhausted
	}
	var dto driveFileDTO
	if err := c.doAPIJSON(ctx, "upload", http.MethodPost, "/drive/v3/files", q, map[string]any{
		"name":    name,
		"parents": []string{parentID},
	}, &dto); err != nil {
		return nil, err
	}
	return &dto, nil
}

func (c *Client) initResumableSession(ctx context.Context, cred Credential, token, parentID, existingFileID, fileName string, totalSize int64) (string, error) {
	q := url.Values{}
	q.Set("uploadType", "resumable")
	q.Set("supportsAllDrives", "true")
	q.Set("fields", driveFileFields)

	method := http.MethodPost
	endpoint := "/upload/drive/v3/files"
	meta := map[string]any{"name": fileName}
	if existingFileID != "" {
		method = http.MethodPatch
		endpoint = "/upload/drive/v3/files/" + url.PathEscape(existingFileID)
	} else {
		meta["parents"] = []string{parentID}
	}

	fullURL := c.uploadBaseURL + endpoint + "?" + q.Encode()
	if err := ValidateTrustedGoogleURL(fullURL, c.allowAnyHost); err != nil {
		return "", err
	}
	hc, err := c.httpClientFor(ctx, cred, 30*time.Second, true)
	if err != nil {
		return "", err
	}
	bodyBytes, _ := json.Marshal(meta)
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("X-Upload-Content-Type", "application/octet-stream")
	req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(totalSize, 10))

	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", parseGoogleAPIError(resp.StatusCode, rawBody)
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	if loc == "" {
		return "", errors.New("Google Drive 初始化断点上传会话未返回 Location URI")
	}
	if err := ValidateTrustedGoogleURL(loc, c.allowAnyHost); err != nil {
		return "", fmt.Errorf("Google Drive 返回的断点上传会话 URI 不在官方白名单中: %w", err)
	}
	return loc, nil
}

func (c *Client) probeResumableOffset(ctx context.Context, cred Credential, token, sessionURI string, totalSize int64) (int64, int, *driveFileDTO, error) {
	if err := ValidateTrustedGoogleURL(sessionURI, c.allowAnyHost); err != nil {
		return 0, 0, nil, err
	}
	hc, err := c.httpClientFor(ctx, cred, 20*time.Second, true)
	if err != nil {
		return 0, 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, nil)
	if err != nil {
		return 0, 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Length", "0")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))

	resp, err := hc.Do(req)
	if err != nil {
		return 0, 0, nil, err
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusPermanentRedirect { // 308 Resume Incomplete
		off, _ := parseGoogleUploadedRangeOffsetStrict(resp.Header.Get("Range"))
		return off, resp.StatusCode, nil, nil
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		var dto driveFileDTO
		if json.Unmarshal(rawBody, &dto) == nil && strings.TrimSpace(dto.ID) != "" {
			return totalSize, resp.StatusCode, &dto, nil
		}
		return totalSize, resp.StatusCode, nil, nil
	}
	return 0, resp.StatusCode, nil, nil
}

func parseGoogleUploadedRangeOffsetStrict(rangeHdr string) (int64, bool) {
	// Google 返回格式：Range: bytes=0-16777215
	s := strings.TrimSpace(rangeHdr)
	if !strings.HasPrefix(strings.ToLower(s), "bytes=") {
		return 0, false
	}
	parts := strings.Split(s[len("bytes="):], "-")
	if len(parts) != 2 {
		return 0, false
	}
	startByte, err1 := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	endByte, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err1 != nil || err2 != nil || startByte != 0 || endByte < 0 {
		return 0, false
	}
	return endByte + 1, true
}

func (c *Client) uploadChunksToSession(
	ctx context.Context,
	cred Credential,
	token string,
	sessionURI string,
	localPath string,
	totalSize int64,
	startOffset int64,
	onProgress func(uploaded, total int64),
) (*driveFileDTO, error) {
	if err := ValidateTrustedGoogleURL(sessionURI, c.allowAnyHost); err != nil {
		return nil, err
	}
	// GD-26：拒绝负偏移或 >= totalSize 的越界续传偏移，严禁静默回绕为 0 重复覆盖
	if startOffset < 0 || startOffset >= totalSize {
		return nil, fmt.Errorf("Google Drive 续传偏移异常: startOffset=%d totalSize=%d", startOffset, totalSize)
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	hc, err := c.httpClientFor(ctx, cred, 10*time.Minute, true)
	if err != nil {
		return nil, err
	}

	offset := startOffset
	if offset > 0 && onProgress != nil {
		onProgress(offset, totalSize)
	}
	chunkSize := c.uploadChunkSize
	buf := make([]byte, chunkSize)

	for offset < totalSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remain := totalSize - offset
		n := chunkSize
		if remain < n {
			n = remain
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
		readN, rerr := io.ReadFull(f, buf[:n])
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return nil, rerr
		}
		if readN <= 0 {
			break
		}
		endByte := offset + int64(readN) - 1

		var (
			resp    *http.Response
			rawBody []byte
			reqErr  error
		)
		const maxChunkTries = 4
		for try := 0; try < maxChunkTries; try++ {
			if err := c.limiter.Wait(ctx, "upload"); err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(buf[:readN]))
			if err != nil {
				return nil, err
			}
			req.ContentLength = int64(readN)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, endByte, totalSize))

			resp, reqErr = hc.Do(req)
			if reqErr != nil {
				if try < maxChunkTries-1 && ctx.Err() == nil {
					if serr := sleepWithContext(ctx, time.Duration(try+1)*500*time.Millisecond); serr != nil {
						return nil, serr
					}
					continue
				}
				return nil, reqErr
			}
			rawBody, _ = io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusUnauthorized && try == 0 {
				if freshTok, _, _, _, terr := c.acquireAccessToken(ctx, true); terr == nil {
					token = freshTok
					continue
				}
			}
			if resp.StatusCode >= 500 && try < maxChunkTries-1 {
				if serr := sleepWithContext(ctx, c.rateLimitBackoff(try)); serr != nil {
					return nil, serr
				}
				continue
			}
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
				apiErr := parseGoogleAPIError(resp.StatusCode, rawBody)
				if apiErr.IsQuotaOrRateLimit() {
					c.limiter.RecordThrottle("upload", c.rateLimitThrottleCooldown())
				}
				// OAuth2 模式下遇瞬时速率限流（429 / 403 userRateLimitExceeded / rateLimitExceeded）执行可取消指数退避重试；
				// SA 池模式保持立即上抛给外层 UploadWithOptions 切换健康 SA。
				if cred.NormalizedAuthMode() != AuthModeServiceAccount && apiErr.IsTransientRateLimit() && try < maxChunkTries-1 {
					if serr := sleepWithContext(ctx, c.rateLimitBackoff(try)); serr != nil {
						return nil, serr
					}
					continue
				}
			}
			break
		}

		switch resp.StatusCode {
		case http.StatusPermanentRedirect: // 308 Resume Incomplete
			c.limiter.RecordSuccess("upload")
			// GD-26：必须校验远端 308 确认的 Range 严格前推，严禁未确认增长时强行推进 offset 产生零空洞
			rangeHdr := strings.TrimSpace(resp.Header.Get("Range"))
			nextOff, parsedOK := parseGoogleUploadedRangeOffsetStrict(rangeHdr)
			if !parsedOK || nextOff <= offset {
				return nil, fmt.Errorf("Google Drive 308 响应 Range 偏移未推进 (offset=%d, range=%q)", offset, rangeHdr)
			}
			if nextOff > endByte+1 {
				return nil, fmt.Errorf("Google Drive 308 响应 Range 偏移越界 (next=%d, sentEnd=%d)", nextOff, endByte+1)
			}
			offset = nextOff
			if onProgress != nil {
				onProgress(offset, totalSize)
			}
		case http.StatusOK, http.StatusCreated:
			c.limiter.RecordSuccess("upload")
			if onProgress != nil {
				onProgress(totalSize, totalSize)
			}
			var dto driveFileDTO
			if err := json.Unmarshal(rawBody, &dto); err != nil || strings.TrimSpace(dto.ID) == "" {
				return nil, fmt.Errorf("解析 Google Drive 上传完成响应失败: %w", err)
			}
			return &dto, nil
		default:
			return nil, parseGoogleAPIError(resp.StatusCode, rawBody)
		}
	}
	return nil, errors.New("Google Drive 分片上传循环异常结束且未收到完成确认")
}
