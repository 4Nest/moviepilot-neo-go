package cloud115

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// DefaultMultiPlaybackTempDir 为多端同时播放同一文件时在 115 服务端秒复制临时副本的根目录（与 Muvyo 对齐）。
	DefaultMultiPlaybackTempDir = "/TempStream"
	// DefaultMultiPlaybackSessionTTL 定义同一文件被判定为多端并发播放的活跃会话窗口。
	DefaultMultiPlaybackSessionTTL = 30 * time.Minute
	// DefaultMultiPlaybackImmediateDelay 当 delete_delay=0 时，签发独立直链后等待的安全延迟，避免 302 瞬间删档抖动。
	DefaultMultiPlaybackImmediateDelay = 60 * time.Second
	// defaultMultiPlaybackOrphanMaxAge 定时巡检清理 /TempStream 下因重启遗留子目录的超时阈值。
	defaultMultiPlaybackOrphanMaxAge = 2 * time.Hour
	multiPlaybackSubdirPrefix        = "mp-"
)

// MultiPlaybackPolicy 控制 115 多端同时播放同一文件的分身独立直链策略（参考 Muvyo multi_playback）。
type MultiPlaybackPolicy struct {
	Enabled        bool          `json:"enabled"`
	TempDir        string        `json:"temp_dir"`
	DeleteDelayMin int           `json:"delete_delay_min"` // 分钟；0 表示签发后延迟 60s 异步清理
	SessionTTL     time.Duration `json:"-"`
	ImmediateDelay time.Duration `json:"-"` // 供测试缩短 0 分钟对应的安全延迟
}

// DefaultMultiPlaybackPolicy 返回默认启用的多端分身直链策略。
func DefaultMultiPlaybackPolicy() MultiPlaybackPolicy {
	return MultiPlaybackPolicy{
		Enabled:        true,
		TempDir:        DefaultMultiPlaybackTempDir,
		DeleteDelayMin: 0,
		SessionTTL:     DefaultMultiPlaybackSessionTTL,
		ImmediateDelay: DefaultMultiPlaybackImmediateDelay,
	}
}

func (p MultiPlaybackPolicy) normalized() MultiPlaybackPolicy {
	out := p
	out.TempDir = normalizeMultiPlaybackTempDir(out.TempDir)
	if out.DeleteDelayMin < 0 {
		out.DeleteDelayMin = 0
	}
	if out.DeleteDelayMin > 1440 {
		out.DeleteDelayMin = 1440
	}
	if out.SessionTTL <= 0 {
		out.SessionTTL = DefaultMultiPlaybackSessionTTL
	}
	if out.ImmediateDelay <= 0 {
		out.ImmediateDelay = DefaultMultiPlaybackImmediateDelay
	}
	return out
}

func (p MultiPlaybackPolicy) effectiveDeleteDelay() time.Duration {
	if p.DeleteDelayMin > 0 {
		return time.Duration(p.DeleteDelayMin) * time.Minute
	}
	if p.ImmediateDelay > 0 {
		return p.ImmediateDelay
	}
	return DefaultMultiPlaybackImmediateDelay
}

func normalizeMultiPlaybackTempDir(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" || s == "/" || s == "." {
		return DefaultMultiPlaybackTempDir
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	cleaned := path.Clean(s)
	if cleaned == "/" || cleaned == "." || strings.Contains(cleaned, "..") {
		return DefaultMultiPlaybackTempDir
	}
	return cleaned
}

// MultiPlaybackStatus 暴露多端分身直链的实时运行指标（供 /api/v1/cloud/status 展示）。
type MultiPlaybackStatus struct {
	Enabled        bool   `json:"enabled"`
	TempDir        string `json:"temp_dir"`
	DeleteDelayMin int    `json:"delete_delay_min"`
	ActiveFiles    int    `json:"active_files"`
	ActiveCopies   int    `json:"active_copies"`
	CopiesCreated  int64  `json:"copies_created"`
	CopiesDeleted  int64  `json:"copies_deleted"`
}

type multiPlaybackCopyEntry struct {
	CopyPickCode  string
	CopyFileID    string
	CopyCloudPath string
	SubDirCID     string
	SubDirName    string
	CreatedAt     time.Time
	LastActive    time.Time
	DeleteAt      time.Time
	CleanupTimer  *time.Timer
	Deleted       bool
}

type multiPlaybackFileState struct {
	PrimaryClient     string
	PrimaryLastActive time.Time
	Copies            map[string]*multiPlaybackCopyEntry // clientKey -> copy
}

type multiPlaybackManager struct {
	mu       sync.Mutex
	policy   MultiPlaybackPolicy
	files    map[string]*multiPlaybackFileState // origPickCode -> state
	sf       singleflight.Group
	tempPath string
	tempCID  string

	copiesCreated atomic.Int64
	copiesDeleted atomic.Int64
}

func newMultiPlaybackManager(p MultiPlaybackPolicy) *multiPlaybackManager {
	return &multiPlaybackManager{
		policy: p.normalized(),
		files:  make(map[string]*multiPlaybackFileState),
	}
}

// SetMultiPlaybackPolicy 热更新多端分身直链策略。
func (c *Client) SetMultiPlaybackPolicy(p MultiPlaybackPolicy) {
	if c == nil || c.multiPlay == nil {
		return
	}
	norm := p.normalized()
	c.multiPlay.mu.Lock()
	if c.multiPlay.tempPath != norm.TempDir {
		c.multiPlay.tempPath = ""
		c.multiPlay.tempCID = ""
	}
	c.multiPlay.policy = norm
	c.multiPlay.mu.Unlock()
}

// MultiPlaybackPolicy 返回当前多端分身直链策略副本。
func (c *Client) MultiPlaybackPolicy() MultiPlaybackPolicy {
	if c == nil || c.multiPlay == nil {
		return DefaultMultiPlaybackPolicy()
	}
	c.multiPlay.mu.Lock()
	defer c.multiPlay.mu.Unlock()
	return c.multiPlay.policy
}

// MultiPlaybackEnabled 实现 mediaproxy 可选检测接口，指示底层是否启用了多端独立直链。
func (c *Client) MultiPlaybackEnabled() bool {
	if c == nil || c.multiPlay == nil {
		return false
	}
	c.multiPlay.mu.Lock()
	defer c.multiPlay.mu.Unlock()
	return c.multiPlay.policy.Enabled
}

// MultiPlaybackStatus 返回当前多端分身直链运行快照。
func (c *Client) MultiPlaybackStatus() MultiPlaybackStatus {
	if c == nil || c.multiPlay == nil {
		return MultiPlaybackStatus{}
	}
	now := time.Now()
	c.multiPlay.mu.Lock()
	defer c.multiPlay.mu.Unlock()
	p := c.multiPlay.policy
	activeFiles := 0
	activeCopies := 0
	for _, st := range c.multiPlay.files {
		fileAlive := st.PrimaryClient != "" && now.Sub(st.PrimaryLastActive) <= p.SessionTTL
		for _, cp := range st.Copies {
			if cp != nil && !cp.Deleted && now.Sub(cp.LastActive) <= p.SessionTTL {
				activeCopies++
				fileAlive = true
			}
		}
		if fileAlive {
			activeFiles++
		}
	}
	return MultiPlaybackStatus{
		Enabled:        p.Enabled,
		TempDir:        p.TempDir,
		DeleteDelayMin: p.DeleteDelayMin,
		ActiveFiles:    activeFiles,
		ActiveCopies:   activeCopies,
		CopiesCreated:  c.multiPlay.copiesCreated.Load(),
		CopiesDeleted:  c.multiPlay.copiesDeleted.Load(),
	}
}

// CopyFiles 批量在 115 云端秒级复制文件至目标目录 destCID（优先 OpenAPI /open/ufile/copy，冷却或未登录时自动回退 Cookie /files/copy）。
func (c *Client) CopyFiles(ctx context.Context, fileIDs []string, destCID string, priority domain.QoSPriority) error {
	cleanIDs := make([]string, 0, len(fileIDs))
	for _, id := range fileIDs {
		if s := strings.TrimSpace(id); s != "" {
			cleanIDs = append(cleanIDs, s)
		}
	}
	destCID = strings.TrimSpace(destCID)
	if len(cleanIDs) == 0 || destCID == "" {
		return ErrInvalidPath
	}
	if b, on, berr := c.cd2BackendBranch(); on {
		if berr != nil {
			return berr
		}
		destPath, derr := c.resolveCD2PathByID(ctx, b, destCID, "")
		if derr != nil {
			return derr
		}
		paths := make([]string, 0, len(cleanIDs))
		for _, id := range cleanIDs {
			p, perr := c.resolveCD2PathByID(ctx, b, id, "")
			if perr != nil {
				return perr
			}
			paths = append(paths, p)
		}
		return b.Copy(ctx, paths, destPath)
	}

	var openErr error
	priorityMode := c.channelPriority()
	if priorityMode != PriorityCookieOnly && c.HasOpenAPIChannel() && !c.qos.IsChannelCooling("openapi") {
		form := url.Values{}
		form.Set("file_id", strings.Join(cleanIDs, ","))
		form.Set("pid", destCID)
		raw, err := c.doOpenAPIRequest(ctx, priority, BucketAPI, http.MethodPost, "/open/ufile/copy", nil, form, "", defaultAcceptedCodes)
		if err == nil {
			var parsed struct {
				State   flexBool `json:"state"`
				Message string   `json:"message"`
			}
			if uErr := json.Unmarshal(raw, &parsed); uErr == nil && bool(parsed.State) {
				return nil
			} else if uErr != nil {
				openErr = uErr
			} else {
				openErr = fmt.Errorf("cloud115 OpenAPI 复制未确认成功: %s", strings.TrimSpace(parsed.Message))
			}
		} else {
			openErr = err
		}
	}

	// OpenAPI 不可用、失败或处于仅 Cookie 策略时走 Cookie 通道（/files/copy）
	if priorityMode != PriorityOpenAPIOnly {
		if ck, ok := c.pickCookieHealthy(); ok {
			if err := c.copyFilesViaCookie(ctx, ck, cleanIDs, destCID, priority); err == nil {
				return nil
			} else if openErr != nil {
				return fmt.Errorf("openapi: %v; cookie: %w", openErr, err)
			} else {
				return err
			}
		}
		if priorityMode == PriorityCookieOnly {
			return c.cookieChannelUnavailableErr()
		}
	}
	if openErr != nil {
		return openErr
	}
	return ErrChannelUnavailable
}

func (c *Client) copyFilesViaCookie(ctx context.Context, ck *CookieCredential, fileIDs []string, destCID string, priority domain.QoSPriority) error {
	if err := c.qos.Acquire(ctx, priority, BucketCookieAPI); err != nil {
		return err
	}
	baseURL := strings.TrimRight(c.cfg.WebAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultWebAPIBaseURL
	}
	ua := strings.TrimSpace(ck.UserAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}
	form := url.Values{}
	form.Set("pid", destCID)
	for i, fid := range fileIDs {
		form.Set(fmt.Sprintf("fid[%d]", i), fid)
	}
	endpoints := []string{baseURL + "/files/copy", baseURL + "/rb/copy"}
	var lastErr error
	for _, ep := range endpoints {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, strings.NewReader(form.Encode()))
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Cookie", ck.Cookie)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, rErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if rErr != nil {
			lastErr = rErr
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			c.tripCookieDownURLGuard(ctx, ck, "Cookie 复制接口触发 429 限流")
			return fmt.Errorf("cookie(%s) copy HTTP 429", ck.App)
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("cookie(%s) copy HTTP %d", ck.App, resp.StatusCode)
			continue
		}
		var parsed struct {
			State flexBool `json:"state"`
			Error string   `json:"error"`
			Msg   string   `json:"msg"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			lastErr = err
			continue
		}
		if bool(parsed.State) {
			return nil
		}
		msg := strings.TrimSpace(parsed.Error)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Msg)
		}
		lastErr = fmt.Errorf("cookie(%s) copy 失败: %s", ck.App, msg)
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("cookie copy 未确认成功")
}

func buildPlaybackClientKey(clientIP, deviceID, userAgent string) string {
	dev := strings.TrimSpace(deviceID)
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}
	// 设备 ID 非空时以其作为主身份键，避免同设备 Wi-Fi/5G 切网或双栈换 IP 触发自我分身复制
	if dev != "" {
		return "dev:" + dev + "|" + ua
	}
	ip := normalizePlaybackClientIP(clientIP)
	return ip + "|" + ua
}

func normalizePlaybackClientIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "egress" {
		return "local"
	}
	if idx := strings.Index(s, ","); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		s = host
	}
	s = strings.Trim(s, "[]")
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	return s
}

func randomShortHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// routeMultiPlayback 在多端同时播放同一个 115 文件（同一 pick_code）时，
// 首位播放端走原 pick_code，第 2+ 台异端自动在 115 /TempStream 下秒复制独立副本并返回新 pick_code，
// 避免多端共享同一条直链导致互踢断流或触发单文件并发风控；同端 Range/拖拽直接复用会话零复制。
func (c *Client) routeMultiPlayback(ctx context.Context, req domain.CloudLinkRequest) (effectiveReq domain.CloudLinkRequest, isCopy bool) {
	effectiveReq = req
	if c == nil || c.multiPlay == nil {
		return effectiveReq, false
	}
	if req.IsPrewarm || req.ShareCode != "" {
		return effectiveReq, false
	}
	origPick := strings.TrimSpace(req.PickCode)
	if origPick == "" {
		return effectiveReq, false
	}

	m := c.multiPlay
	now := time.Now()
	clientKey := buildPlaybackClientKey(req.ClientIP, req.DeviceID, req.UserAgent)

	m.mu.Lock()
	policy := m.policy
	if !policy.Enabled {
		m.mu.Unlock()
		return effectiveReq, false
	}
	// 惰性淘汰过期文件状态，防止内存无限增长
	if len(m.files) > 512 {
		m.pruneExpiredLocked(now, policy.SessionTTL)
	}

	st := m.files[origPick]
	if st == nil {
		st = &multiPlaybackFileState{
			PrimaryClient:     clientKey,
			PrimaryLastActive: now,
			Copies:            make(map[string]*multiPlaybackCopyEntry),
		}
		m.files[origPick] = st
		m.mu.Unlock()
		return effectiveReq, false
	}

	// 主端已超活跃窗口，或正是主端本身（拖拽/多线程 Range）-> 直接复用原 pick_code
	if st.PrimaryClient == "" || now.Sub(st.PrimaryLastActive) > policy.SessionTTL || st.PrimaryClient == clientKey {
		st.PrimaryClient = clientKey
		st.PrimaryLastActive = now
		m.mu.Unlock()
		return effectiveReq, false
	}

	// 异端已有未删除的活跃副本 -> 复用同一副本 pick_code（刷新活跃时间与延时清理）
	if existing := st.Copies[clientKey]; existing != nil && !existing.Deleted && now.Sub(existing.LastActive) <= policy.SessionTTL {
		existing.LastActive = now
		if policy.DeleteDelayMin > 0 {
			existing.DeleteAt = now.Add(policy.effectiveDeleteDelay())
			if existing.CleanupTimer != nil {
				existing.CleanupTimer.Reset(policy.effectiveDeleteDelay())
			}
		}
		effectiveReq.PickCode = existing.CopyPickCode
		effectiveReq.RemoteFileID = existing.CopyFileID
		if strings.TrimSpace(existing.CopyCloudPath) != "" {
			effectiveReq.CloudPath = existing.CopyCloudPath
		}
		m.mu.Unlock()
		return effectiveReq, true
	}
	m.mu.Unlock()

	// 全局风控冷却中不发起额外写操作，降级复用原 pick_code 保障播放
	if c.qos.IsGlobalGuardActive() {
		return effectiveReq, false
	}

	// 第 2+ 台异端并发 Range 折叠：同一 (origPick, clientKey) 仅复制 1 次
	sfKey := origPick + "|" + clientKey
	val, err, _ := m.sf.Do(sfKey, func() (any, error) {
		return c.createTempPlaybackCopy(ctx, origPick, req, clientKey, policy)
	})
	if err != nil {
		if logger := c.Logger(); logger != nil {
			logger.WarnContext(ctx, "115 多端分身副本创建失败，已自动降级复用原直链",
				"pick_code", origPick, "client_ip", normalizePlaybackClientIP(req.ClientIP),
				"temp_dir", policy.TempDir, "error", err.Error())
		}
		return effectiveReq, false
	}
	cpEntry := val.(*multiPlaybackCopyEntry)
	effectiveReq.PickCode = cpEntry.CopyPickCode
	effectiveReq.RemoteFileID = cpEntry.CopyFileID
	if strings.TrimSpace(cpEntry.CopyCloudPath) != "" {
		effectiveReq.CloudPath = cpEntry.CopyCloudPath
	}
	return effectiveReq, true
}

func (m *multiPlaybackManager) pruneExpiredLocked(now time.Time, ttl time.Duration) {
	for pick, st := range m.files {
		for ck, cp := range st.Copies {
			if cp == nil || cp.Deleted || now.Sub(cp.LastActive) > ttl*2 {
				delete(st.Copies, ck)
			}
		}
		if (st.PrimaryClient == "" || now.Sub(st.PrimaryLastActive) > ttl) && len(st.Copies) == 0 {
			delete(m.files, pick)
		}
	}
}

func (c *Client) ensureTempStreamDirCID(ctx context.Context, tempDir string) (string, error) {
	m := c.multiPlay
	m.mu.Lock()
	if m.tempPath == tempDir && m.tempCID != "" {
		cid := m.tempCID
		m.mu.Unlock()
		return cid, nil
	}
	m.mu.Unlock()

	folder, err := c.EnsureFolder(ctx, tempDir)
	if err != nil {
		return "", err
	}
	if folder == nil || strings.TrimSpace(folder.FileID) == "" {
		return "", fmt.Errorf("无法解析临时目录 %s 的目录 ID", tempDir)
	}
	m.mu.Lock()
	m.tempPath = tempDir
	m.tempCID = folder.FileID
	m.mu.Unlock()
	return folder.FileID, nil
}

func (c *Client) resolveSourceFileIDForCopy(ctx context.Context, req domain.CloudLinkRequest) (string, error) {
	if fid := strings.TrimSpace(req.RemoteFileID); fid != "" {
		return fid, nil
	}
	if cloudPath := strings.TrimSpace(req.CloudPath); cloudPath != "" {
		if c.treeStore != nil {
			if node, err := c.treeStore.GetByPath(ctx, c.cfg.StorageSlug, cloudPath); err == nil && node != nil && strings.TrimSpace(node.RemoteFileID) != "" {
				return strings.TrimSpace(node.RemoteFileID), nil
			}
		}
		if item, err := c.GetItem(ctx, cloudPath); err == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
			return strings.TrimSpace(item.FileID), nil
		}
	}
	return "", errors.New("缺少源文件 file_id 且无法通过云端路径反查")
}

func (c *Client) createTempPlaybackCopy(
	ctx context.Context,
	origPick string,
	req domain.CloudLinkRequest,
	clientKey string,
	policy MultiPlaybackPolicy,
) (*multiPlaybackCopyEntry, error) {
	m := c.multiPlay
	now := time.Now()
	// 二次检查，防止 singleflight 排队唤醒后重复复制
	m.mu.Lock()
	if st := m.files[origPick]; st != nil {
		if existing := st.Copies[clientKey]; existing != nil && !existing.Deleted && now.Sub(existing.LastActive) <= policy.SessionTTL {
			existing.LastActive = now
			m.mu.Unlock()
			return existing, nil
		}
	}
	m.mu.Unlock()

	srcFileID, err := c.resolveSourceFileIDForCopy(ctx, req)
	if err != nil {
		return nil, err
	}
	tempRootCID, err := c.ensureTempStreamDirCID(ctx, policy.TempDir)
	if err != nil {
		return nil, err
	}

	subDirName := multiPlaybackSubdirPrefix + randomShortHex(4)
	subDir, err := c.CreateFolder(ctx, tempRootCID, policy.TempDir, subDirName)
	if err != nil || subDir == nil || strings.TrimSpace(subDir.FileID) == "" {
		if err == nil {
			err = errors.New("创建临时播放子目录未返回有效 CID")
		}
		return nil, err
	}

	if err := c.CopyFiles(ctx, []string{srcFileID}, subDir.FileID, domain.QoSP0Realtime); err != nil {
		// 复制失败时尽力清理空子目录
		go c.cleanupTempCopyDir(subDir.FileID, origPick, clientKey, subDirName)
		return nil, err
	}

	// 从专属子目录查出新副本的独立 pick_code（最多 2 次轻短重试应对 115 最终一致性）
	var copiedFile *FileItem
	for attempt := 0; attempt < 2; attempt++ {
		var children []FileItem
		var lErr error
		if c.CD2Enabled() {
			// CD2 列目录不返回 pick_code；临时副本的独立 pick_code 必须走 115 Cookie 列目录补回。
			children, lErr = c.listDirCookieUncached(ctx, domain.QoSP0Realtime, strings.TrimSpace(subDir.FileID), normalizeCloudPath(subDir.Path, true), 0)
		} else {
			children, lErr = c.ListDir(ctx, domain.QoSP0Realtime, subDir.FileID, subDir.Path)
		}
		if lErr == nil {
			for i := range children {
				if !children[i].IsDir && strings.TrimSpace(children[i].PickCode) != "" {
					copiedFile = &children[i]
					break
				}
			}
		}
		if copiedFile != nil {
			break
		}
		if attempt == 0 {
			select {
			case <-ctx.Done():
				go c.cleanupTempCopyDir(subDir.FileID, origPick, clientKey, subDirName)
				return nil, ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
	if copiedFile == nil {
		go c.cleanupTempCopyDir(subDir.FileID, origPick, clientKey, subDirName)
		return nil, errors.New("复制完成但未能读取到临时副本 pick_code")
	}

	copyName := strings.TrimSpace(copiedFile.Name)
	if copyName == "" {
		copyName = path.Base(normalizeCloudPath(req.CloudPath, false))
	}
	copyCloudPath := normalizeCloudPath(path.Join(subDir.Path, copyName), false)
	if strings.TrimSpace(subDir.Path) == "" {
		copyCloudPath = normalizeCloudPath(path.Join(policy.TempDir, subDirName, copyName), false)
	}
	delay := policy.effectiveDeleteDelay()
	entry := &multiPlaybackCopyEntry{
		CopyPickCode:  strings.TrimSpace(copiedFile.PickCode),
		CopyFileID:    strings.TrimSpace(copiedFile.FileID),
		CopyCloudPath: copyCloudPath,
		SubDirCID:     subDir.FileID,
		SubDirName:    subDirName,
		CreatedAt:     now,
		LastActive:    now,
		DeleteAt:      now.Add(delay),
	}
	entry.CleanupTimer = time.AfterFunc(delay, func() {
		c.cleanupTempCopyDir(subDir.FileID, origPick, clientKey, subDirName)
	})

	m.mu.Lock()
	st := m.files[origPick]
	if st == nil {
		st = &multiPlaybackFileState{Copies: make(map[string]*multiPlaybackCopyEntry)}
		m.files[origPick] = st
	}
	if st.Copies == nil {
		st.Copies = make(map[string]*multiPlaybackCopyEntry)
	}
	st.Copies[clientKey] = entry
	m.mu.Unlock()
	m.copiesCreated.Add(1)

	if logger := c.Logger(); logger != nil {
		logger.InfoContext(ctx, "115 多端并发播放已创建独立分身直链副本",
			"orig_pick_code", origPick,
			"copy_pick_code", entry.CopyPickCode,
			"temp_dir", path.Join(policy.TempDir, subDirName),
			"client_ip", normalizePlaybackClientIP(req.ClientIP),
			"delete_delay_sec", int(delay.Seconds()))
	}
	return entry, nil
}

func (c *Client) cleanupTempCopyDir(subDirCID, origPick, clientKey, subDirName string) {
	if c == nil || c.multiPlay == nil || strings.TrimSpace(subDirCID) == "" {
		return
	}
	m := c.multiPlay
	m.mu.Lock()
	if st := m.files[origPick]; st != nil {
		if cp := st.Copies[clientKey]; cp != nil && cp.SubDirCID == subDirCID {
			cp.Deleted = true
			delete(st.Copies, clientKey)
		}
	}
	m.mu.Unlock()

	delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.deleteTempDirAuto(delCtx, subDirCID); err != nil {
		if logger := c.Logger(); logger != nil {
			logger.WarnContext(delCtx, "清理 115 多端播放临时副本目录失败（待巡检兜底清理）",
				"subdir", subDirName, "cid", subDirCID, "error", err.Error())
		}
		return
	}
	m.copiesDeleted.Add(1)
	if logger := c.Logger(); logger != nil {
		logger.DebugContext(delCtx, "已自动清理 115 多端播放临时副本目录", "subdir", subDirName, "cid", subDirCID)
	}
}

func (c *Client) deleteTempDirAuto(ctx context.Context, dirCID string) error {
	var openErr error
	priorityMode := c.channelPriority()
	// CD2 模式下 c.Delete 会优先走 CD2；未启用 CD2 时保持原 OpenAPI/Cookie 逻辑。
	canUsePrimary := c.CD2Enabled() || (priorityMode != PriorityCookieOnly && c.HasOpenAPIChannel() && !c.qos.IsChannelCooling("openapi"))
	if canUsePrimary {
		if err := c.Delete(ctx, FileItem{FileID: dirCID}); err == nil {
			return nil
		} else {
			openErr = err
		}
	}
	if priorityMode != PriorityOpenAPIOnly {
		if ck, ok := c.pickCookieHealthy(); ok {
			if err := c.deleteTempDirViaCookie(ctx, ck, dirCID); err == nil {
				return nil
			} else if openErr != nil {
				return fmt.Errorf("openapi: %v; cookie: %w", openErr, err)
			} else {
				return err
			}
		}
		if priorityMode == PriorityCookieOnly {
			return c.cookieChannelUnavailableErr()
		}
	}
	if openErr != nil {
		return openErr
	}
	return ErrChannelUnavailable
}

func (c *Client) getTempDirIDViaCookie(ctx context.Context, ck *CookieCredential, dirPath string) (string, error) {
	if err := c.qos.Acquire(ctx, domain.QoSP2Backfill, BucketCookieAPI); err != nil {
		return "", err
	}
	baseURL := strings.TrimRight(c.cfg.WebAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultWebAPIBaseURL
	}
	ua := strings.TrimSpace(ck.UserAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}
	u := fmt.Sprintf("%s/files/getid?path=%s", baseURL, url.QueryEscape(dirPath))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", ck.Cookie)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		c.tripCookieDownURLGuard(ctx, ck, "Cookie 查询临时目录触发 429 限流")
		return "", fmt.Errorf("cookie(%s) getid HTTP 429", ck.App)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cookie(%s) getid HTTP %d", ck.App, resp.StatusCode)
	}
	var parsed struct {
		State flexBool   `json:"state"`
		ID    flexString `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", err
	}
	id := strings.TrimSpace(parsed.ID.String())
	if !bool(parsed.State) || id == "" || id == "0" {
		return "", ErrNotFound
	}
	return id, nil
}

func (c *Client) listTempSubdirsViaCookie(ctx context.Context, ck *CookieCredential, parentCID, parentPath string) ([]FileItem, error) {
	if err := c.qos.Acquire(ctx, domain.QoSP2Backfill, BucketCookieAPI); err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(c.cfg.WebAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultWebAPIBaseURL
	}
	ua := strings.TrimSpace(ck.UserAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}
	u := fmt.Sprintf("%s/files?aid=1&cid=%s&o=user_ptime&asc=0&offset=0&show_dir=1&limit=200", baseURL, url.QueryEscape(parentCID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", ck.Cookie)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		c.tripCookieDownURLGuard(ctx, ck, "Cookie 列举临时目录触发 429 限流")
		return nil, fmt.Errorf("cookie(%s) files HTTP 429", ck.App)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cookie(%s) files HTTP %d", ck.App, resp.StatusCode)
	}
	var parsed struct {
		State flexBool `json:"state"`
		Data  []struct {
			CID  flexString `json:"cid"`
			FID  flexString `json:"fid"`
			PID  flexString `json:"pid"`
			Name string     `json:"n"`
			TE   any        `json:"te"`
			TP   any        `json:"tp"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&parsed); err != nil {
		return nil, err
	}
	if !bool(parsed.State) {
		return nil, errors.New("cookie 列举临时目录失败")
	}
	out := make([]FileItem, 0, len(parsed.Data))
	for _, d := range parsed.Data {
		// 115 WebAPI 目录条目有 cid 且无 fid
		fid := strings.TrimSpace(d.FID.String())
		cid := strings.TrimSpace(d.CID.String())
		isDir := fid == "" && cid != ""
		id := fid
		if isDir {
			id = cid
		}
		if id == "" || d.Name == "" {
			continue
		}
		modTime := parseAnyInt64(d.TE)
		if modTime == 0 {
			modTime = parseAnyInt64(d.TP)
		}
		out = append(out, FileItem{
			Storage:    c.cfg.StorageSlug,
			FileID:     id,
			ParentCID:  parentCID,
			Name:       d.Name,
			Path:       path.Join(parentPath, d.Name),
			IsDir:      isDir,
			ModifyTime: modTime,
		})
	}
	return out, nil
}

func (c *Client) deleteTempDirViaCookie(ctx context.Context, ck *CookieCredential, dirCID string) error {
	if err := c.qos.Acquire(ctx, domain.QoSP2Backfill, BucketCookieAPI); err != nil {
		return err
	}
	baseURL := strings.TrimRight(c.cfg.WebAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultWebAPIBaseURL
	}
	ua := strings.TrimSpace(ck.UserAgent)
	if ua == "" {
		ua = DefaultOpenAPIUA
	}
	form := url.Values{}
	form.Set("fid[0]", dirCID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/rb/delete", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Cookie", ck.Cookie)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		c.tripCookieDownURLGuard(ctx, ck, "Cookie 删除临时目录触发 429 限流")
		return fmt.Errorf("cookie(%s) delete HTTP 429", ck.App)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cookie(%s) delete HTTP %d", ck.App, resp.StatusCode)
	}
	var parsed struct {
		State flexBool `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return err
	}
	if !bool(parsed.State) {
		return errors.New("cookie 删除临时目录未确认成功")
	}
	return nil
}

// CleanupExpiredTempStreams 扫描临时目录（默认 /TempStream），兜底清理服务重启后遗留的超龄 mp-* 临时副本目录（支持 OpenAPI 与纯 Cookie 双通道）。
func (c *Client) CleanupExpiredTempStreams(ctx context.Context, maxAge time.Duration) (int, error) {
	if c == nil || c.multiPlay == nil {
		return 0, nil
	}
	if maxAge <= 0 {
		maxAge = defaultMultiPlaybackOrphanMaxAge
	}
	policy := c.MultiPlaybackPolicy()
	hasCD2 := c.CD2Enabled()
	hasOpenAPI := c.channelPriority() != PriorityCookieOnly && c.HasOpenAPIChannel() && !c.qos.IsChannelCooling("openapi")
	hasCookie := c.channelPriority() != PriorityOpenAPIOnly && c.HasHealthyCookieChannel()
	if !policy.Enabled || c.qos.IsGlobalGuardActive() || (!hasCD2 && !hasOpenAPI && !hasCookie) {
		return 0, nil
	}
	var children []FileItem
	if hasCD2 || hasOpenAPI {
		folder, err := c.GetItem(ctx, policy.TempDir)
		if err == nil && folder != nil && strings.TrimSpace(folder.FileID) != "" {
			if list, lerr := c.ListDir(ctx, domain.QoSP2Backfill, folder.FileID, policy.TempDir); lerr == nil {
				children = list
			}
		}
	}
	if len(children) == 0 && !hasCD2 && !hasOpenAPI {
		ck, ok := c.pickCookieHealthy()
		if !ok {
			return 0, nil
		}
		dirID, err := c.getTempDirIDViaCookie(ctx, ck, policy.TempDir)
		if err != nil || dirID == "" {
			return 0, nil
		}
		list, err := c.listTempSubdirsViaCookie(ctx, ck, dirID, policy.TempDir)
		if err != nil {
			return 0, err
		}
		children = list
	}
	if len(children) == 0 {
		return 0, nil
	}
	// 收集当前仍在活跃追踪中的子目录 CID，避免误删正在播放的分身
	activeCIDs := make(map[string]struct{})
	c.multiPlay.mu.Lock()
	for _, st := range c.multiPlay.files {
		for _, cp := range st.Copies {
			if cp != nil && !cp.Deleted && cp.SubDirCID != "" {
				activeCIDs[cp.SubDirCID] = struct{}{}
			}
		}
	}
	c.multiPlay.mu.Unlock()

	cutoff := time.Now().Add(-maxAge).Unix()
	cleaned := 0
	for _, ch := range children {
		if !ch.IsDir || !strings.HasPrefix(ch.Name, multiPlaybackSubdirPrefix) {
			continue
		}
		if _, active := activeCIDs[ch.FileID]; active {
			continue
		}
		if ch.ModifyTime > 0 && ch.ModifyTime > cutoff {
			continue
		}
		if err := c.deleteTempDirAuto(ctx, ch.FileID); err == nil {
			cleaned++
			c.multiPlay.copiesDeleted.Add(1)
		}
	}
	if cleaned > 0 {
		if logger := c.Logger(); logger != nil {
			logger.InfoContext(ctx, fmt.Sprintf("115 多端播放临时目录巡检已清理 %d 个过期遗留副本", cleaned),
				"temp_dir", policy.TempDir, "cleaned", cleaned)
		}
	}
	return cleaned, nil
}
