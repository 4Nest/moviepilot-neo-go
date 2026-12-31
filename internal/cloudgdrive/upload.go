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

func buildSessionKey(credFP, parentID, fileName, localPath string, size, mtimeNano int64) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%d|%d", credFP, parentID, fileName, localPath, size, mtimeNano)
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
	existingFileID := ""
	matches, err := c.findDirectChildStrict(ctx, cred, parentID, parentPath, cleanName)
	if err != nil {
		return nil, err
	}
	for _, m := range matches {
		if m.IsDir {
			return nil, fmt.Errorf("目标目录已存在同名文件夹 %q，无法上传同名文件", joinCloudPath(parentPath, cleanName))
		}
		existingFileID = m.FileID
		break
	}
	if existingFileID != "" && !opts.Overwrite {
		return nil, fmt.Errorf("%w: %s", ErrFileExists, joinCloudPath(parentPath, cleanName))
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

	sessKey := buildSessionKey(cred.IdentityFingerprint(), parentID, cleanName, localPath, fileSize, mtimeNano)
	maxRotations := 2
	if cred.NormalizedAuthMode() == AuthModeServiceAccount && len(cred.ServiceAccounts) > 1 {
		maxRotations = min(len(cred.ServiceAccounts)+1, 6)
	}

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
				off, probeStatus, perr := c.probeResumableOffset(ctx, curCred, token, saved.SessionURI, fileSize)
				if perr == nil && probeStatus == http.StatusPermanentRedirect {
					sessionURI = saved.SessionURI
					offset = off
					resumed = off > 0
				} else if probeStatus == http.StatusOK || probeStatus == http.StatusCreated {
					// 已在上次请求落盘完成，补查校验
					c.deleteResumableSession(sessKey)
					if fresh, ferr := c.findDirectChildStrict(ctx, curCred, parentID, parentPath, cleanName); ferr == nil && len(fresh) > 0 && !fresh[0].IsDir {
						c.invalidateDirAndSubtree([]string{parentID}, []string{fresh[0].FileID})
						c.quotaCache.Invalidate()
						return &UploadResult{
							FileID:         fresh[0].FileID,
							FileName:       cleanName,
							CloudPath:      joinCloudPath(parentPath, cleanName),
							Size:           fresh[0].Size,
							MD5:            fresh[0].MD5,
							UpdatedInPlace: existingFileID != "",
							Resumed:        true,
						}, nil
					}
				} else {
					// 404/410 会话过期或失效，清除并重开新会话
					c.deleteResumableSession(sessKey)
				}
			}
		}

		if sessionURI == "" {
			uri, ierr := c.initResumableSession(ctx, curCred, token, parentID, existingFileID, cleanName, fileSize)
			if ierr != nil {
				var apiErr *APIError
				if errors.As(ierr, &apiErr) {
					if apiErr.IsAuthError() {
						_, _, _, _, _ = c.acquireAccessToken(ctx, true)
						continue
					}
					if apiErr.IsQuotaOrRateLimit() && curCred.NormalizedAuthMode() == AuthModeServiceAccount && saIdx >= 0 {
						if c.markSACooldownAndRotate(credGen, saIdx, apiErr.Reason) {
							continue
						}
					}
				}
				return nil, ierr
			}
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

		// 5. 校验远端文件大小与 MD5 一致性，清理断点会话与缓存
		c.deleteResumableSession(sessKey)
		remoteSize, _ := strconv.ParseInt(strings.TrimSpace(dto.Size), 10, 64)
		if remoteSize > 0 && remoteSize != fileSize {
			return nil, fmt.Errorf("Google Drive 上传校验失败：远端大小(%d)与本地大小(%d)不一致", remoteSize, fileSize)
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
	return nil, ErrAllServiceAccountsExhausted
}

func (c *Client) uploadEmptyFile(ctx context.Context, parentID, existingFileID, name string) (*driveFileDTO, error) {
	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	q.Set("fields", driveFileFields)
	if existingFileID != "" {
		var dto driveFileDTO
		if err := c.doAPIJSON(ctx, "upload", http.MethodPatch, "/drive/v3/files/"+url.PathEscape(existingFileID), q, map[string]any{
			"name": name,
		}, &dto); err != nil {
			return nil, err
		}
		return &dto, nil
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

func (c *Client) probeResumableOffset(ctx context.Context, cred Credential, token, sessionURI string, totalSize int64) (int64, int, error) {
	if err := ValidateTrustedGoogleURL(sessionURI, c.allowAnyHost); err != nil {
		return 0, 0, err
	}
	hc, err := c.httpClientFor(ctx, cred, 20*time.Second, true)
	if err != nil {
		return 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Length", "0")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))

	resp, err := hc.Do(req)
	if err != nil {
		return 0, 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusPermanentRedirect { // 308 Resume Incomplete
		off := parseGoogleUploadedRangeOffset(resp.Header.Get("Range"))
		return off, resp.StatusCode, nil
	}
	return 0, resp.StatusCode, nil
}

func parseGoogleUploadedRangeOffset(rangeHdr string) int64 {
	// Google 返回格式：Range: bytes=0-16777215
	s := strings.TrimSpace(rangeHdr)
	if !strings.HasPrefix(strings.ToLower(s), "bytes=") {
		return 0
	}
	parts := strings.Split(s[len("bytes="):], "-")
	if len(parts) != 2 {
		return 0
	}
	endByte, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || endByte < 0 {
		return 0
	}
	return endByte + 1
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
	if offset < 0 || offset >= totalSize {
		offset = 0
	}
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
		for try := 0; try < 3; try++ {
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
				if try < 2 && ctx.Err() == nil {
					time.Sleep(time.Duration(try+1) * 500 * time.Millisecond)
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
			if (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) && try < 2 {
				time.Sleep(time.Duration(try+1) * time.Second)
				continue
			}
			break
		}

		switch resp.StatusCode {
		case http.StatusPermanentRedirect: // 308 Resume Incomplete
			nextOff := parseGoogleUploadedRangeOffset(resp.Header.Get("Range"))
			if nextOff > offset {
				offset = nextOff
			} else {
				offset = endByte + 1
			}
			if onProgress != nil {
				onProgress(offset, totalSize)
			}
		case http.StatusOK, http.StatusCreated:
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
