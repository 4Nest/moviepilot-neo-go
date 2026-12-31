package cloudgdrive

import (
	"context"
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

	if fileID == "" && strings.TrimSpace(req.CloudPath) != "" {
		it, err := c.GetItemStrict(ctx, req.CloudPath)
		if err != nil {
			return nil, err
		}
		if it.IsDir {
			return nil, fmt.Errorf("目标路径 %s 是目录，无法播放", req.CloudPath)
		}
		fileID = it.FileID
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

	if cached, ok := c.linkCache.Get(cacheKey, startCredGen, false); ok {
		return cached, nil
	}

	sfKey := fmt.Sprintf("link:%d:%s", startCredGen, cacheKey)
	val, err := cloudkit.DoSingleflightDetached(ctx, &c.linkSF, sfKey, 25*time.Second, func(sfCtx context.Context) (any, error) {
		if cached, ok := c.linkCache.Get(cacheKey, startCredGen, false); ok {
			return cached, nil
		}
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
			workerURL, werr := BuildWorkerRedirectURL(cred.WorkerURLTemplate, cred.WorkerSignSecret, fileID, fileName, exp)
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

		// 默认 proxy_stream 模式：签发有效 Bearer Token 供服务端流式透传
		token, _, tokenGen, _, terr := c.acquireAccessToken(sfCtx, false)
		if terr != nil {
			return nil, terr
		}
		if tokenGen != startCredGen {
			startCredGen = tokenGen
		}
		mediaURL := fmt.Sprintf("%s/drive/v3/files/%s?alt=media&supportsAllDrives=true&acknowledgeAbuse=true",
			c.apiBaseURL, url.PathEscape(fileID))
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
		if strings.TrimSpace(resp.NextPageToken) == "" {
			break
		}
		pageToken = strings.TrimSpace(resp.NextPageToken)
	}

	// 建立全量索引与去重表（同时保留目标文件元信息供 Shortcut 回填 size/md5）
	byID := make(map[string]driveFileDTO, len(allDTOs))
	dirsByID := make(map[string]driveFileDTO, len(allDTOs)/8+16)
	for _, d := range allDTOs {
		id := strings.TrimSpace(d.ID)
		if id == "" || d.Trashed {
			continue
		}
		if _, dup := byID[id]; dup {
			continue
		}
		byID[id] = d
		if d.MimeType == FolderMimeType {
			dirsByID[id] = d
		}
	}

	// 记忆化解析目录相对路径 + 环检测 + 子树外剪枝
	const (
		stUnvisited = 0
		stVisiting  = 1
		stResolved  = 2
		stOutside   = 3
	)
	dirState := make(map[string]int, len(dirsByID))
	dirPath := make(map[string]string, len(dirsByID))

	var resolveDir func(id string) (string, bool)
	resolveDir = func(id string) (string, bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return "", false
		}
		if id == targetRootID || (actualRootID != "" && id == actualRootID) {
			return normTargetRoot, true
		}
		switch dirState[id] {
		case stResolved:
			return dirPath[id], true
		case stVisiting, stOutside:
			return "", false
		}
		dirState[id] = stVisiting
		d, ok := dirsByID[id]
		if !ok || len(d.Parents) == 0 {
			dirState[id] = stOutside
			return "", false
		}
		for _, pid := range d.Parents {
			if pp, ok := resolveDir(pid); ok {
				full := joinCloudPath(pp, d.Name)
				dirPath[id] = full
				dirState[id] = stResolved
				return full, true
			}
		}
		dirState[id] = stOutside
		return "", false
	}

	// 按父路径分组后执行同目录重名确定性消歧
	byParent := make(map[string][]FileItem, len(dirsByID)+1)
	for _, d := range byID {
		id := strings.TrimSpace(d.ID)
		if id == targetRootID || (actualRootID != "" && id == actualRootID) {
			continue
		}
		if len(d.Parents) == 0 {
			continue
		}
		var parentPath string
		var matchedParentID string
		for _, pid := range d.Parents {
			if pp, ok := resolveDir(pid); ok {
				parentPath = pp
				matchedParentID = strings.TrimSpace(pid)
				break
			}
		}
		if parentPath == "" {
			continue
		}
		it, ok := dtoToFileItem(d, parentPath, resolveSC)
		if !ok {
			continue
		}
		it.ParentID = matchedParentID
		// 若是快捷方式，从全量索引补齐目标文件 size/md5
		if it.IsShortcut && !it.IsDir && it.Size == 0 {
			if target, exists := byID[it.FileID]; exists && !target.Trashed {
				if sz, _ := strconv.ParseInt(strings.TrimSpace(target.Size), 10, 64); sz > 0 {
					it.Size = sz
				}
				if it.MD5 == "" {
					it.MD5 = strings.TrimSpace(target.MD5Checksum)
				}
			}
		}
		byParent[parentPath] = append(byParent[parentPath], it)
	}

	parentKeys := make([]string, 0, len(byParent))
	for k := range byParent {
		parentKeys = append(parentKeys, k)
	}
	sort.Strings(parentKeys)

	out := make([]domain.CloudItem, 0, len(byID))
	for _, pk := range parentKeys {
		for _, it := range deduplicateSiblingItems(byParent[pk]) {
			out = append(out, toDomainItem(it))
		}
	}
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
			changes = append(changes, domain.CloudChangeEvent{
				Storage:    StorageSlug,
				FileID:     it.FileID,
				ParentID:   it.ParentID,
				Name:       it.Name,
				Size:       it.Size,
				IsDir:      it.IsDir,
				ModifyTime: modTS,
			})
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

// PollCloudChanges 实现 domain.CloudIncrementalSyncer（将整数 cursor 与 Drive changes pageToken 桥接，零变更 1 次请求短路）。
func (c *Client) PollCloudChanges(ctx context.Context, cursor int64) ([]domain.CloudChangeEvent, int64, bool, error) {
	if !c.HasAuth() {
		return nil, cursor, false, ErrNotConfigured
	}
	curTok := strings.TrimSpace(c.SnapshotCredential().ChangesPageToken)
	if cursor > 0 && curTok == "" {
		curTok = strconv.FormatInt(cursor, 10)
	}
	changes, nextTok, needFull, err := c.PollCloudChangesByToken(ctx, curTok)
	if err != nil {
		return nil, cursor, false, err
	}
	nextCursor := cursor
	if parsed, perr := strconv.ParseInt(nextTok, 10, 64); perr == nil && parsed > 0 {
		nextCursor = parsed
	} else if !needFull {
		nextCursor = c.now().Unix()
	}
	if !needFull && nextTok != "" && nextTok != curTok {
		var persistCred *Credential
		c.credMu.Lock()
		c.cred.ChangesPageToken = nextTok
		cp := c.cred.Clone()
		persistCred = &cp
		c.credMu.Unlock()
		if persistCred != nil && c.onTokenRefreshed != nil {
			c.onTokenRefreshed(*persistCred)
		}
	}
	return changes, nextCursor, needFull, nil
}
