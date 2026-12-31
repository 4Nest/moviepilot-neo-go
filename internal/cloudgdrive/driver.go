package cloudgdrive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	stdpath "path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	_ domain.CloudDriver            = (*Client)(nil)
	_ domain.CloudDetailByIDer      = (*Client)(nil)
	_ domain.CloudTreeExporter      = (*Client)(nil)
	_ domain.CloudIncrementalSyncer = (*Client)(nil)
)

func toDomainItem(it FileItem) domain.CloudItem {
	var modTS int64
	if !it.ModifiedAt.IsZero() {
		modTS = it.ModifiedAt.Unix()
	}
	ext := ""
	if !it.IsDir {
		ext = strings.TrimPrefix(stdpath.Ext(it.Name), ".")
	}
	return domain.CloudItem{
		Storage:    StorageSlug,
		FileID:     it.FileID,
		ParentID:   it.ParentID,
		Name:       it.Name,
		Path:       it.Path,
		Extension:  ext,
		Size:       it.Size,
		IsDir:      it.IsDir,
		ModifyTime: modTS,
		CreatedAt:  it.CreatedAt,
		MD5:        it.MD5,
		SHA1:       it.SHA1,
		SHA256:     it.SHA256,
	}
}

// Slug 实现 domain.CloudDriver。
func (c *Client) Slug() string { return StorageSlug }

// QuotaSummary 实现 domain.CloudDriver。
func (c *Client) QuotaSummary(ctx context.Context) (*domain.CloudQuota, error) {
	if !c.HasAuth() {
		return &domain.CloudQuota{Configured: false, Storage: StorageSlug}, nil
	}
	q, err := c.QuotaCached(ctx)
	if err != nil {
		return nil, err
	}
	return &domain.CloudQuota{
		Configured: true,
		Storage:    StorageSlug,
		UserID:     MaskEmail(q.UserEmail),
		UserName:   q.UserDisplayName,
		TotalBytes: q.TotalBytes,
		UsedBytes:  q.UsedBytes,
		FreeBytes:  q.FreeBytes,
	}, nil
}

// ListCloudDir 实现 domain.CloudDriver。
func (c *Client) ListCloudDir(ctx context.Context, parentID, parentPath string) ([]domain.CloudItem, error) {
	items, err := c.ListDir(ctx, parentID, parentPath)
	if err != nil {
		return nil, err
	}
	out := make([]domain.CloudItem, 0, len(items))
	for _, it := range items {
		out = append(out, toDomainItem(it))
	}
	return out, nil
}

// GetCloudItem 实现 domain.CloudDriver（先检查 45s TTL 路径索引，未命中或过期则强一致回源）。
func (c *Client) GetCloudItem(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	if cached, ok := c.lookupCachedItemByPath(cloudPath); ok {
		d := toDomainItem(cached)
		return &d, nil
	}
	return c.GetCloudItemStrict(ctx, cloudPath)
}

// GetCloudItemStrict 实现 domain.CloudDriver。
func (c *Client) GetCloudItemStrict(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	it, err := c.GetItemStrict(ctx, cloudPath)
	if err != nil {
		return nil, err
	}
	d := toDomainItem(*it)
	return &d, nil
}

// EnsureCloudFolder 实现 domain.CloudDriver。
func (c *Client) EnsureCloudFolder(ctx context.Context, cloudDir string) (*domain.CloudItem, error) {
	it, err := c.EnsureFolder(ctx, cloudDir)
	if err != nil {
		return nil, err
	}
	d := toDomainItem(*it)
	return &d, nil
}

// DeleteCloudIDs 实现 domain.CloudDriver（移入回收站）。
func (c *Client) DeleteCloudIDs(ctx context.Context, fileIDs []string) error {
	return c.Trash(ctx, fileIDs)
}

// MoveCloudIDs 实现 domain.CloudDriver。
func (c *Client) MoveCloudIDs(ctx context.Context, fileIDs []string, targetDirID string) error {
	return c.Move(ctx, fileIDs, targetDirID)
}

// GetCloudDetailByID 实现 domain.CloudDetailByIDer（O(1) 核验存在性与相对路径）。
func (c *Client) GetCloudDetailByID(ctx context.Context, fileID string) (*domain.CloudItem, error) {
	it, err := c.GetFileDetail(ctx, fileID)
	if err != nil {
		return nil, err
	}
	d := toDomainItem(*it)
	return &d, nil
}

// ResolveDirectLink 实现 domain.CloudLinkResolver：
// - proxy_stream 模式（默认）：返回 Google Drive media 端点 + Bearer Token Header，并置 ProxyStream=true，
//   由 /redirect 与 Neo-Warp 在服务端零缓冲流式转发，绝不向客户端暴露 OAuth Token；
// - worker_302 模式：按外部受控 Cloudflare Worker 模板生成带 HMAC 时效签名的 302 地址（ProxyStream=false）。
func (c *Client) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	fileID := strings.TrimSpace(req.RemoteFileID)
	if fileID == "" {
		fileID = strings.TrimSpace(req.PickCode)
	}
	var fileName string
	var fileSize int64
	var mimeType string
	var targetFileID string

	if fileID == "" && strings.TrimSpace(req.CloudPath) != "" {
		it, err := c.GetItemStrict(ctx, req.CloudPath)
		if err != nil {
			return nil, err
		}
		if it.IsDir {
			return nil, fmt.Errorf("目标路径 %s 是目录，无法播放", req.CloudPath)
		}
		fileID = it.FileID
		targetFileID = it.EffectiveContentID()
		fileName = it.Name
		fileSize = it.Size
		mimeType = it.MimeType
	}
	if fileID == "" {
		return nil, ErrNotFound
	}

	cred := c.SnapshotCredential()
	startCredGen := c.credGen.Load()
	delivery := cred.NormalizedDeliveryMode()
	cacheKey := string(delivery) + ":" + fileID

	if !req.ForceRefresh {
		if cached, ok := c.linkCache.Get(cacheKey, startCredGen, false); ok {
			return cached, nil
		}
	}

	sfKey := fmt.Sprintf("link:%d:%s:%t", startCredGen, cacheKey, req.ForceRefresh)
	val, err := cloudkit.DoSingleflightDetached(ctx, &c.linkSF, sfKey, 25*time.Second, func(sfCtx context.Context) (any, error) {
		if !req.ForceRefresh {
			if cached, ok := c.linkCache.Get(cacheKey, startCredGen, false); ok {
				return cached, nil
			}
		}
		contentID := targetFileID
		if cachedItem, ok := c.LookupCachedItemByID(fileID); ok {
			if fileName == "" {
				fileName = cachedItem.Name
			}
			if fileSize == 0 {
				fileSize = cachedItem.Size
			}
			if mimeType == "" {
				mimeType = cachedItem.MimeType
			}
			if contentID == "" {
				if cachedItem.IsShortcut && cachedItem.TargetFileID != "" {
					contentID = cachedItem.TargetFileID
				} else if !cachedItem.IsShortcut {
					contentID = fileID
				}
			}
		}
		if contentID == "" && !cred.ShouldResolveShortcuts() {
			contentID = fileID
		}
		// 若尚未确认是否为快捷方式，先做一次轻量元数据解引用（保障通过快捷方式自身 FileID 播放时读取真实目标流，且拦截回收站目标）
		if contentID == "" {
			if rawDTO, gerr := c.getRawFileByID(sfCtx, fileID); gerr == nil && rawDTO != nil {
				if rawDTO.MimeType == ShortcutMimeType && rawDTO.ShortcutDetails != nil && strings.TrimSpace(rawDTO.ShortcutDetails.TargetID) != "" {
					if !cred.ShouldResolveShortcuts() {
						return nil, ErrNotFound
					}
					tid := strings.TrimSpace(rawDTO.ShortcutDetails.TargetID)
					if tDTO, terr := c.getRawFileByID(sfCtx, tid); terr != nil || tDTO == nil || tDTO.Trashed {
						return nil, ErrNotFound
					} else {
						contentID = tid
						if fileSize == 0 {
							fileSize, _ = strconv.ParseInt(strings.TrimSpace(tDTO.Size), 10, 64)
						}
						if mimeType == "" {
							mimeType = strings.TrimSpace(tDTO.MimeType)
						}
					}
				} else {
					contentID = fileID
					if fileSize == 0 {
						fileSize, _ = strconv.ParseInt(strings.TrimSpace(rawDTO.Size), 10, 64)
					}
					if mimeType == "" {
						mimeType = strings.TrimSpace(rawDTO.MimeType)
					}
				}
			} else if errors.Is(gerr, ErrNotFound) {
				return nil, ErrNotFound
			} else {
				contentID = fileID
			}
		} else if contentID != fileID {
			if tDTO, terr := c.getRawFileByID(sfCtx, contentID); terr != nil || tDTO == nil || tDTO.Trashed {
				return nil, ErrNotFound
			} else if fileSize == 0 {
				fileSize, _ = strconv.ParseInt(strings.TrimSpace(tDTO.Size), 10, 64)
			}
		}
		if fileName == "" {
			if cachedItem, ok := c.LookupCachedItemByID(fileID); ok {
				fileName = cachedItem.Name
			}
		}

		now := c.now()
		if delivery == DeliveryModeWorker302 {
			if err := ValidateWorkerURLTemplate(cred.WorkerURLTemplate, c.allowAnyHost); err != nil {
				return nil, err
			}
			if !c.allowAnyHost {
				if err := ValidateWorkerResolvedIPs(sfCtx, cred.WorkerURLTemplate, nil); err != nil {
					return nil, err
				}
			}
			exp := now.Add(defaultLinkCacheTTL)
			workerURL, werr := BuildWorkerRedirectURL(cred.WorkerURLTemplate, cred.WorkerSignSecret, contentID, fileName, exp)
			if werr != nil {
				return nil, werr
			}
			link := domain.CloudDirectLink{
				URL:         workerURL,
				ProxyStream: false,
				FileSize:    fileSize,
				FileName:    fileName,
				MimeType:    mimeType,
				ExpiresAt:   exp,
				Channel:     "gdrive_worker",
				ResolvedAt:  now,
			}
			if c.credGen.Load() == startCredGen {
				c.linkCache.Put(cacheKey, startCredGen, link)
			}
			return &link, nil
		}

		// 默认 proxy_stream 模式：签发有效 Bearer Token 供服务端流式透传（严禁回退 startCredGen，防跨号泄露）
		token, _, tokenGen, _, terr := c.acquireAccessToken(sfCtx, req.ForceRefresh)
		if terr != nil {
			return nil, terr
		}
		if tokenGen != startCredGen || c.credGen.Load() != startCredGen {
			return nil, ErrAuthExpired
		}
		mediaURL := fmt.Sprintf("%s/drive/v3/files/%s?alt=media&supportsAllDrives=true&acknowledgeAbuse=true",
			c.apiBaseURL, url.PathEscape(contentID))
		if err := ValidateTrustedGoogleURL(mediaURL, c.allowAnyHost); err != nil {
			return nil, err
		}
		exp := now.Add(20 * time.Minute)
		if cred.NormalizedAuthMode() == AuthModeOAuth2 && cred.TokenExpiry > 0 {
			if tExp := time.Unix(cred.TokenExpiry, 0).Add(-tokenRefreshLeadTime); tExp.After(now) && tExp.Before(exp) {
				exp = tExp
			}
		}
		link := domain.CloudDirectLink{
			URL: mediaURL,
			Headers: map[string]string{
				"Authorization": "Bearer " + token,
			},
			ProxyStream: true,
			FileSize:    fileSize,
			FileName:    fileName,
			MimeType:    mimeType,
			ExpiresAt:   exp,
			Channel:     "gdrive_proxy",
			ResolvedAt:  now,
		}
		if c.credGen.Load() == startCredGen {
			c.linkCache.Put(cacheKey, startCredGen, link)
		}
		return &link, nil
	})
	if err != nil {
		return nil, err
	}
	res := *(val.(*domain.CloudDirectLink))
	if res.Headers != nil {
		hdrCopy := make(map[string]string, len(res.Headers))
		for k, v := range res.Headers {
			hdrCopy[k] = v
		}
		res.Headers = hdrCopy
	}
	return &res, nil
}

// PrewarmDirectLink 预热直链或 Token 缓存。
func (c *Client) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := c.ResolveDirectLink(ctx, req)
	return err
}

// GuardState 返回 Google Drive 通道运行保护态（当 SA 池全部冷却时向调度层暴露熔断信号）。
func (c *Client) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	total, avail, cooling := c.PoolStatus()
	if total > 0 && avail == 0 && cooling > 0 {
		return domain.CloudGuardState{
			Tripped: true,
			Reason:  "Google Drive 所有 Service Account 均在配额冷却期",
		}
	}
	return domain.CloudGuardState{}
}

// ExportCloudTree 实现 domain.CloudTreeExporter：
// 使用 Drive API v3 扁平全盘分页拉取（pageSize=1000）并在本地记忆化拼装目录树，
// 严格按目标 rootID/rootPath 子树剪枝、剔除无父链悬空共享文件、防父子环并确定性消歧重名。
func (c *Client) ExportCloudTree(ctx context.Context, rootID, rootPath string) ([]domain.CloudItem, error) {
	if !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	cfgRootID := cred.EffectiveRootID()
	driveID := strings.TrimSpace(cred.DriveID)
	normTargetRoot := normalizeCloudPath(rootPath)

	targetRootID := strings.TrimSpace(rootID)
	if targetRootID == "" || targetRootID == "0" || targetRootID == "/" || strings.EqualFold(targetRootID, "root") {
		targetRootID = cfgRootID
	}
	if targetRootID == cfgRootID && normTargetRoot != "/" {
		it, err := c.GetItemStrict(ctx, normTargetRoot)
		if err != nil {
			return nil, err
		}
		if !it.IsDir {
			return nil, fmt.Errorf("Google Drive 目录树导出目标不是目录: %s", normTargetRoot)
		}
		targetRootID = it.FileID
	}
	// 将逻辑 "root" 解析为真实根 Folder ID，确保 parents[0] 精确匹配
	actualRootID := targetRootID
	if actualRootID == "root" {
		if rdto, err := c.getRawFileByID(ctx, "root"); err == nil && rdto != nil && strings.TrimSpace(rdto.ID) != "" {
			actualRootID = strings.TrimSpace(rdto.ID)
		}
	}

	resolveSC := cred.ShouldResolveShortcuts()
	allDTOs := make([]driveFileDTO, 0, 1024)
	pageToken := ""
	const maxExportPages = 400
	truncated := false
	for page := 0; page < maxExportPages; page++ {
		q := url.Values{}
		q.Set("q", "trashed = false")
		q.Set("pageSize", "1000")
		q.Set("supportsAllDrives", "true")
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("fields", "nextPageToken,files("+driveFileFields+")")
		if driveID != "" {
			q.Set("corpora", "drive")
			q.Set("driveId", driveID)
		} else {
			// 个人盘默认只拉取用户空间与目标树，避免拉入陌生共享孤儿
			q.Set("corpora", "user")
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		var resp struct {
			NextPageToken string         `json:"nextPageToken"`
			Files         []driveFileDTO `json:"files"`
		}
		if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/files", q, nil, &resp); err != nil {
			return nil, err
		}
		allDTOs = append(allDTOs, resp.Files...)
		nextTok := strings.TrimSpace(resp.NextPageToken)
		if nextTok == "" {
			break
		}
		pageToken = nextTok
		if page == maxExportPages-1 {
			truncated = true
		}
	}
	// GD-42：达到全盘导出最大页上限且仍有 nextPageToken 时明确报错，严禁静默截断尾部文件触发 sync_clean 误删
	if truncated {
		return nil, fmt.Errorf("Google Drive 全盘目录树导出超过最大分页上限(%d 页)，已中止以防数据不完整", maxExportPages)
	}

	// 建立全量索引与父子邻接表（GD-21/22/23：自顶向下 DFS 支持目录快捷方式展开、防环、并核验快捷方式目标存活）
	byID := make(map[string]driveFileDTO, len(allDTOs))
	childrenByParent := make(map[string][]driveFileDTO, len(allDTOs)/4+16)
	for _, d := range allDTOs {
		id := strings.TrimSpace(d.ID)
		if id == "" || d.Trashed {
			continue
		}
		if _, dup := byID[id]; dup {
			continue
		}
		byID[id] = d
		for _, pid := range d.Parents {
			p := strings.TrimSpace(pid)
			if p != "" {
				childrenByParent[p] = append(childrenByParent[p], d)
			}
		}
	}

	// 记忆化校验全量索引外的快捷方式目标是否存活（剔除已进回收站/已删除目标，防止死链快捷方式穿透导出）
	type targetProbeRes struct {
		alive bool
		dto   *driveFileDTO
	}
	targetProbeCache := make(map[string]targetProbeRes)
	probeShortcutTarget := func(targetID string) (bool, *driveFileDTO) {
		tid := strings.TrimSpace(targetID)
		if tid == "" {
			return false, nil
		}
		if dto, exists := byID[tid]; exists {
			if dto.Trashed {
				return false, nil
			}
			cp := dto
			return true, &cp
		}
		if res, cached := targetProbeCache[tid]; cached {
			return res.alive, res.dto
		}
		dto, perr := c.getRawFileByID(ctx, tid)
		if perr != nil || dto == nil || dto.Trashed {
			targetProbeCache[tid] = targetProbeRes{alive: false}
			return false, nil
		}
		targetProbeCache[tid] = targetProbeRes{alive: true, dto: dto}
		return true, dto
	}

	byParent := make(map[string][]FileItem, len(childrenByParent)+1)
	ancestors := make(map[string]bool, 32)
	const maxTreeDepth = 64

	var walkDir func(nodeID, curPath string, depth int)
	walkDir = func(nodeID, curPath string, depth int) {
		if depth > maxTreeDepth || nodeID == "" || ancestors[nodeID] {
			return
		}
		ancestors[nodeID] = true
		defer delete(ancestors, nodeID)

		rawChildren := childrenByParent[nodeID]
		if nodeID == targetRootID && actualRootID != "" && actualRootID != targetRootID {
			combined := make([]driveFileDTO, 0, len(rawChildren)+len(childrenByParent[actualRootID]))
			combined = append(combined, rawChildren...)
			combined = append(combined, childrenByParent[actualRootID]...)
			rawChildren = combined
		}

		// 先按当前层做候选转化与同目录去重，再对胜出目录/目录快捷方式递归下行
		candidates := make([]FileItem, 0, len(rawChildren))
		seenNodeInLayer := make(map[string]struct{}, len(rawChildren))
		for _, d := range rawChildren {
			id := strings.TrimSpace(d.ID)
			if id == "" || id == targetRootID || (actualRootID != "" && id == actualRootID) {
				continue
			}
			if _, dup := seenNodeInLayer[id]; dup {
				continue
			}
			seenNodeInLayer[id] = struct{}{}

			it, ok := dtoToFileItem(d, curPath, resolveSC)
			if !ok {
				continue
			}
			it.ParentID = nodeID
			if it.IsShortcut {
				alive, tDTO := probeShortcutTarget(it.TargetFileID)
				if !alive {
					// 指向已删或回收站目标的悬空快捷方式不导出为 STRM
					continue
				}
				if !it.IsDir && tDTO != nil {
					if it.Size == 0 {
						if sz, _ := strconv.ParseInt(strings.TrimSpace(tDTO.Size), 10, 64); sz > 0 {
							it.Size = sz
						}
					}
					if it.MD5 == "" {
						it.MD5 = strings.TrimSpace(tDTO.MD5Checksum)
					}
				}
			}
			candidates = append(candidates, it)
		}

		deduped := deduplicateSiblingItems(candidates)
		if len(deduped) > 0 {
			byParent[curPath] = append(byParent[curPath], deduped...)
		}
		for _, it := range deduped {
			if !it.IsDir {
				continue
			}
			nextDirID := it.FileID
			if it.IsShortcut && it.TargetFileID != "" {
				nextDirID = it.TargetFileID
			}
			walkDir(nextDirID, it.Path, depth+1)
		}
	}

	walkDir(targetRootID, normTargetRoot, 0)

	parentKeys := make([]string, 0, len(byParent))
	for k := range byParent {
		parentKeys = append(parentKeys, k)
	}
	sort.Strings(parentKeys)

	out := make([]domain.CloudItem, 0, len(byID))
	// 同步把已确认归属子树内的目录节点回填到 idIndex（受 credGen + TTL 保护），供后续 RootID 增量变更零开销 O(1) 判定子树归属
	curGen := c.credGen.Load()
	exp := c.now().Add(defaultDirCacheTTL)
	meta := indexMeta{credGen: curGen, rootID: cfgRootID, driveID: driveID, expiresAt: exp}
	c.cacheMu.Lock()
	for _, pk := range parentKeys {
		for _, it := range byParent[pk] {
			if it.IsDir && it.FileID != "" && c.credGen.Load() == curGen {
				c.idIndex[it.FileID] = it
				c.idMeta[it.FileID] = meta
				if it.Path != "" {
					c.pathIndex[it.Path] = it
					c.pathMeta[it.Path] = meta
				}
			}
			out = append(out, toDomainItem(it))
		}
	}
	c.cacheMu.Unlock()
	return out, nil
}

// GetStartPageToken 获取 Google Drive changes API 初始增量游标令牌。
func (c *Client) GetStartPageToken(ctx context.Context) (string, error) {
	if !c.HasAuth() {
		return "", ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	q := url.Values{}
	q.Set("supportsAllDrives", "true")
	if driveID := strings.TrimSpace(cred.DriveID); driveID != "" {
		q.Set("driveId", driveID)
	}
	var resp struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/changes/startPageToken", q, nil, &resp); err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.StartPageToken), nil
}

// PollCloudChangesByToken 使用 Google Drive 原生 changes.list pageToken 拉取全量增量变更。
// 铁律：仅在拉完所有增量页拿到 newStartPageToken 后才前推游标；中途报错或超过页上限截断时保持原游标且置 needFullResync=true。
func (c *Client) PollCloudChangesByToken(ctx context.Context, pageToken string) (changes []domain.CloudChangeEvent, nextToken string, needFullResync bool, err error) {
	if !c.HasAuth() {
		return nil, pageToken, false, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	tok := strings.TrimSpace(pageToken)
	if tok == "" {
		startTok, serr := c.GetStartPageToken(ctx)
		if serr != nil {
			return nil, pageToken, false, serr
		}
		return nil, startTok, false, nil
	}

	driveID := strings.TrimSpace(cred.DriveID)
	resolveSC := cred.ShouldResolveShortcuts()
	// 若配置了自定义子目录 RootID（非整盘根），需检测单文件是否移出 RootID 子树（GD-38）
	customRootID := ""
	if rid := strings.TrimSpace(cred.RootID); rid != "" && rid != "/" && rid != "0" && !strings.EqualFold(rid, "root") && rid != driveID {
		customRootID = rid
	}
	parentScopeCache := make(map[string]bool)
	checkInCustomRoot := func(parentID, leafName string) (inScope bool, checkErr error) {
		pid := strings.TrimSpace(parentID)
		if pid == "" {
			return false, nil
		}
		if pid == customRootID {
			return true, nil
		}
		if v, ok := parentScopeCache[pid]; ok {
			return v, nil
		}
		if cached, ok := c.LookupCachedItemByID(pid); ok && cached.Path != "" {
			parentScopeCache[pid] = true
			return true, nil
		}
		_, in, rerr := c.resolveRelativePathToRoot(ctx, pid, leafName, customRootID)
		if rerr != nil {
			return false, rerr
		}
		parentScopeCache[pid] = in
		return in, nil
	}

	curTok := tok
	const maxChangePages = 20

	for page := 0; page < maxChangePages; page++ {
		q := url.Values{}
		q.Set("pageToken", curTok)
		q.Set("pageSize", "1000")
		q.Set("supportsAllDrives", "true")
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("includeRemoved", "true")
		q.Set("fields", "nextPageToken,newStartPageToken,changes(fileId,removed,time,file("+driveFileFields+"))")
		if driveID != "" {
			q.Set("driveId", driveID)
		}
		var resp struct {
			NextPageToken     string `json:"nextPageToken"`
			NewStartPageToken string `json:"newStartPageToken"`
			Changes           []struct {
				FileID  string        `json:"fileId"`
				Removed bool          `json:"removed"`
				Time    string        `json:"time"`
				File    *driveFileDTO `json:"file"`
			} `json:"changes"`
		}
		if err := c.doAPIJSON(ctx, "api", http.MethodGet, "/drive/v3/changes", q, nil, &resp); err != nil {
			// GD-38：遇到 400 invalidPageToken（例如跨 DriveID/切号残留过期游标）自动清空粘滞游标并重获最新 startPageToken 触发全量对账自愈
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
				lowReason := strings.ToLower(apiErr.Reason + " " + apiErr.Message)
				if strings.Contains(lowReason, "pagetoken") || strings.Contains(lowReason, "invalid") {
					c.clearStaleChangesPageToken(cred.IdentityFingerprint())
					freshTok, ferr := c.GetStartPageToken(ctx)
					if ferr == nil && freshTok != "" {
						return nil, freshTok, true, nil
					}
					return nil, "", true, nil
				}
			}
			// 中途任一页失败：绝不前推游标，原样返回初始 pageToken
			return nil, pageToken, false, err
		}
		for _, ch := range resp.Changes {
			fid := strings.TrimSpace(ch.FileID)
			if fid == "" {
				continue
			}
			chTime, _ := time.Parse(time.RFC3339, strings.TrimSpace(ch.Time))
			if ch.Removed || ch.File == nil || ch.File.Trashed {
				isDir := ch.File != nil && ch.File.MimeType == FolderMimeType
				if isDir {
					needFullResync = true
				}
				changes = append(changes, domain.CloudChangeEvent{
					Storage:    StorageSlug,
					FileID:     fid,
					Name:       func() string { if ch.File != nil { return ch.File.Name }; return "" }(),
					IsDir:      isDir,
					ModifyTime: chTime.Unix(),
					Deleted:    true,
				})
				continue
			}
			it, ok := dtoToFileItem(*ch.File, "", resolveSC)
			if !ok {
				continue
			}
			if it.IsDir {
				needFullResync = true
			}
			modTS := chTime.Unix()
			if !it.ModifiedAt.IsZero() {
				modTS = it.ModifiedAt.Unix()
			}
			ev := domain.CloudChangeEvent{
				Storage:    StorageSlug,
				FileID:     it.FileID,
				ParentID:   it.ParentID,
				Name:       it.Name,
				Size:       it.Size,
				IsDir:      it.IsDir,
				ModifyTime: modTS,
			}
			// GD-38：在配置了自定义 RootID 时核验节点父链归属；若已移出 RootID 子树则标为 Deleted 防止静默漏检
			if customRootID != "" {
				inScope, cerr := checkInCustomRoot(it.ParentID, it.Name)
				if cerr != nil {
					needFullResync = true
				} else if !inScope {
					ev.Deleted = true
				}
			}
			changes = append(changes, ev)
		}

		if nt := strings.TrimSpace(resp.NewStartPageToken); nt != "" {
			return changes, nt, needFullResync, nil
		}
		nextPage := strings.TrimSpace(resp.NextPageToken)
		if nextPage == "" {
			return changes, curTok, needFullResync, nil
		}
		curTok = nextPage
	}
	// 超过页上限发生截断：保持原游标不前推并通知上层走全量对账，防永久漏检（CK-08 铁律）
	return changes, pageToken, true, nil
}

func (c *Client) clearStaleChangesPageToken(expectedFP string) {
	c.credMu.Lock()
	if c.cred.IdentityFingerprint() == expectedFP && c.cred.ChangesPageToken != "" {
		c.lastChangesTokSeen = strings.TrimSpace(c.cred.ChangesPageToken)
		c.cred.ChangesPageToken = ""
	}
	c.credMu.Unlock()
}

// CommitChangesPageToken 由上层消费方在安全落盘增量变更或完成全量对账后显式提交并持久化 Drive changes 游标（GD-38）。
func (c *Client) CommitChangesPageToken(nextToken string) {
	if c == nil {
		return
	}
	nt := strings.TrimSpace(nextToken)
	if nt == "" {
		return
	}
	var persistCred *Credential
	var gen uint64
	c.credMu.Lock()
	gen = c.credGen.Load()
	c.lastChangesTokSeen = nt
	if c.cred.ChangesPageToken != nt {
		c.cred.ChangesPageToken = nt
		cp := c.cred.Clone()
		persistCred = &cp
	}
	c.credMu.Unlock()
	if persistCred != nil && c.onTokenRefreshed != nil {
		c.persistMu.Lock()
		if c.credGen.Load() == gen {
			c.onTokenRefreshed(*persistCred)
		}
		c.persistMu.Unlock()
	}
}

// PollCloudChanges 实现 domain.CloudIncrementalSyncer（将整数 cursor 与 Drive changes pageToken 桥接，零变更 1 次请求短路）。
// GD-38：
// 1. 绝不在消费方确认落盘前提前持久化 ChangesPageToken（防中途失败永久丢变更）；
// 2. 尊重消费方传入的最新 cursor，避免 needFullResync 后被停滞旧 ChangesPageToken 卡进死循环。
func (c *Client) PollCloudChanges(ctx context.Context, cursor int64) ([]domain.CloudChangeEvent, int64, bool, error) {
	if !c.HasAuth() {
		return nil, cursor, false, ErrNotConfigured
	}
	storedTok := strings.TrimSpace(c.SnapshotCredential().ChangesPageToken)
	curTok := storedTok
	if cursor > 0 {
		cursorStr := strconv.FormatInt(cursor, 10)
		if curTok == "" {
			curTok = cursorStr
		} else if storedNum, perr := strconv.ParseInt(curTok, 10, 64); perr == nil && cursor > storedNum {
			// 调用方传入了更新的游标（如完成 needFullResync 全量对账后），优先采用新 cursor 打破死循环
			curTok = cursorStr
		}
	}
	changes, nextTok, needFull, err := c.PollCloudChangesByToken(ctx, curTok)
	if err != nil {
		return nil, cursor, false, err
	}
	nextCursor := cursor
	if parsed, perr := strconv.ParseInt(nextTok, 10, 64); perr == nil && parsed > 0 {
		nextCursor = parsed
	} else if !needFull && nextTok != "" {
		nextCursor = c.now().Unix()
	}
	return changes, nextCursor, needFull, nil
}
