package cloudguangya

import (
	"context"
	"errors"
	"fmt"
	stdpath "path"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	_ domain.CloudDriver            = (*Client)(nil)
	_ domain.CloudDetailByIDer      = (*Client)(nil)
	_ domain.CloudTreeExporter      = (*Client)(nil)
	_ domain.CloudIncrementalSyncer = (*Client)(nil)
)

// FileDetail 描述 /userres/v1/file/get_file_detail 返回的单节点完整元数据（含祖先路径与目录统计大小）。
type FileDetail struct {
	FileItem
	GCID        string
	Location    string
	SubtreeSize int64
}

type fileDetailResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		FileID        string `json:"fileId"`
		ParentID      string `json:"parentId"`
		FileName      string `json:"fileName"`
		FileSize      int64  `json:"fileSize"`
		ResType       *int   `json:"resType"`
		IsFolder      *bool  `json:"isFolder"`
		IsDir         *bool  `json:"isDir"`
		CTime         int64  `json:"ctime"`
		UTime         int64  `json:"utime"`
		GCID          string `json:"gcid"`
		Location      string `json:"location"`
		FullParentIDs string `json:"fullParentIds"`
		SizeInfo      *struct {
			TotalSize int64 `json:"totalSize"`
			FileSize  int64 `json:"fileSize"`
			Size      int64 `json:"size"`
		} `json:"sizeInfo"`
		FileInfo *struct {
			FileID        string `json:"fileId"`
			ParentID      string `json:"parentId"`
			FileName      string `json:"fileName"`
			FileSize      int64  `json:"fileSize"`
			ResType       *int   `json:"resType"`
			IsFolder      *bool  `json:"isFolder"`
			IsDir         *bool  `json:"isDir"`
			CTime         int64  `json:"ctime"`
			UTime         int64  `json:"utime"`
			GCID          string `json:"gcid"`
			FullParentIDs string `json:"fullParentIds"`
		} `json:"fileInfo"`
	} `json:"data"`
}

// GetFileDetail 调用光鸭 /userres/v1/file/get_file_detail（自动兼容旧网关与 get_info_by_file_id）
// O(1) 获取单文件或目录的完整元数据、location 云端路径、目录 sizeInfo 及 gcid。
func (c *Client) GetFileDetail(ctx context.Context, fileID string) (*FileDetail, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	fid := strings.TrimSpace(fileID)
	if fid == "" {
		return nil, ErrNotFound
	}
	endpoints := []string{
		"/userres/v1/file/get_file_detail",
		"/nd.bizuserres.s/v1/file/get_file_detail",
		"/userres/v1/file/get_info_by_file_id",
	}
	var (
		resp    fileDetailResp
		lastErr error
		ok      bool
	)
	for _, ep := range endpoints {
		resp = fileDetailResp{}
		err := c.postAPI(ctx, ep, map[string]any{"fileId": fid}, &resp)
		if err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "HTTP 404") {
				continue
			}
			return nil, err
		}
		ok = true
		break
	}
	if !ok {
		return nil, lastErr
	}
	if resp.Code == 404 || resp.Code == 10004 || strings.Contains(strings.ToLower(resp.Msg), "not found") || strings.Contains(resp.Msg, "不存在") {
		return nil, ErrNotFound
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return nil, fmt.Errorf("查询光鸭文件详情失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}

	dto := fileListItemDTO{
		FileID:   resp.Data.FileID,
		ParentID: resp.Data.ParentID,
		FileName: resp.Data.FileName,
		FileSize: resp.Data.FileSize,
		ResType:  resp.Data.ResType,
		IsFolder: resp.Data.IsFolder,
		IsDir:    resp.Data.IsDir,
		CTime:    resp.Data.CTime,
		UTime:    resp.Data.UTime,
	}
	gcid := strings.TrimSpace(resp.Data.GCID)
	if resp.Data.FileInfo != nil {
		fi := resp.Data.FileInfo
		if strings.TrimSpace(fi.FileID) != "" {
			dto.FileID = fi.FileID
		}
		if strings.TrimSpace(fi.ParentID) != "" {
			dto.ParentID = fi.ParentID
		}
		if strings.TrimSpace(fi.FileName) != "" {
			dto.FileName = fi.FileName
		}
		if fi.FileSize > 0 {
			dto.FileSize = fi.FileSize
		}
		if fi.ResType != nil {
			dto.ResType = fi.ResType
		}
		if fi.IsFolder != nil {
			dto.IsFolder = fi.IsFolder
		}
		if fi.IsDir != nil {
			dto.IsDir = fi.IsDir
		}
		if fi.CTime > 0 {
			dto.CTime = fi.CTime
		}
		if fi.UTime > 0 {
			dto.UTime = fi.UTime
		}
		if gcid == "" {
			gcid = strings.TrimSpace(fi.GCID)
		}
	}
	if strings.TrimSpace(dto.FileID) == "" {
		return nil, ErrNotFound
	}

	fullParentIDs := strings.TrimSpace(resp.Data.FullParentIDs)
	if fullParentIDs == "" && resp.Data.FileInfo != nil {
		fullParentIDs = strings.TrimSpace(resp.Data.FileInfo.FullParentIDs)
	}
	loc := strings.TrimSpace(resp.Data.Location)
	fullPath := ""
	if loc != "" {
		normLoc := normalizeCloudPath(loc)
		if dto.FileName == "" {
			fullPath = normLoc
		} else {
			// CK-09: 光鸭 get_file_detail 的 location 语义是父目录路径，不能仅凭后缀匹配 fileName 跳过拼接，
			// 否则父子同名（如 /Movies/Avatar/Avatar）会被误截断。
			// 仅当同时存在 fullParentIds 且 normLoc 段数恰等于父级段数+1 且末段等于 fileName 时，才判定已含自身。
			alreadyIncludesSelf := false
			if fullParentIDs != "" {
				parentDepth := countParentIDSegments(fullParentIDs)
				locDepth := countCloudPathSegments(normLoc)
				if locDepth == parentDepth+1 && (strings.HasSuffix(normLoc, "/"+dto.FileName) || normLoc == "/"+dto.FileName) {
					alreadyIncludesSelf = true
				}
			}
			if alreadyIncludesSelf {
				fullPath = normLoc
			} else {
				fullPath = joinCloudPath(normLoc, dto.FileName)
			}
		}
	}
	var subtreeSize int64
	if resp.Data.SizeInfo != nil {
		subtreeSize = resp.Data.SizeInfo.TotalSize
		if subtreeSize <= 0 {
			subtreeSize = resp.Data.SizeInfo.FileSize
		}
		if subtreeSize <= 0 {
			subtreeSize = resp.Data.SizeInfo.Size
		}
	}

	return &FileDetail{
		FileItem: FileItem{
			FileID:     strings.TrimSpace(dto.FileID),
			ParentID:   strings.TrimSpace(dto.ParentID),
			Name:       dto.FileName,
			Path:       fullPath,
			IsDir:      dto.isDir(),
			Size:       dto.FileSize,
			ModifiedAt: unixOrZero(dto.UTime),
			CreatedAt:  unixOrZero(dto.CTime),
		},
		GCID:        gcid,
		Location:    loc,
		SubtreeSize: subtreeSize,
	}, nil
}

// resolveVodFallbackURL 在 get_res_download_url 遇非 VIP 大文件 code=254 拒绝时，
// 先通过 GetFileDetail 提取 gcid，再请求 /userres/v1/file/get_vod_download_url 签发 VOD 播放直链。
func (c *Client) resolveVodFallbackURL(ctx context.Context, fileID string) (string, error) {
	detail, err := c.GetFileDetail(ctx, fileID)
	if err != nil || detail == nil || strings.TrimSpace(detail.GCID) == "" {
		return "", errors.New("光鸭大文件 VOD 兜底缺少 gcid")
	}
	var vodResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			SignedURL   string `json:"signedURL"`
			DownloadURL string `json:"downloadUrl"`
			URL         string `json:"url"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/userres/v1/file/get_vod_download_url", map[string]any{
		"fileId": fileID,
		"gcid":   detail.GCID,
	}, &vodResp); err != nil {
		return "", err
	}
	if !isBizSuccess(vodResp.Code, vodResp.Msg) {
		return "", fmt.Errorf("光鸭 VOD 直链签发失败: code=%d msg=%s", vodResp.Code, strings.TrimSpace(vodResp.Msg))
	}
	dl := firstNonEmpty(vodResp.Data.SignedURL, vodResp.Data.DownloadURL, vodResp.Data.URL)
	if dl == "" {
		return "", errors.New("光鸭 VOD 直链为空")
	}
	return dl, nil
}

type flatListPage struct {
	Total int
	Items []fileListItemDTO
}

func (c *Client) fetchFlatListPage(ctx context.Context, parentID string, page, pageSize, orderBy, sortType, resType int) (flatListPage, error) {
	body := map[string]any{
		"parentId": parentID,
		"page":     page,
		"pageSize": pageSize,
		"orderBy":  orderBy,
		"sortType": sortType,
	}
	if resType > 0 {
		body["resType"] = resType
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Total int               `json:"total"`
			List  []fileListItemDTO `json:"list"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/userres/v1/file/get_file_list", body, &resp); err != nil {
		return flatListPage{}, err
	}
	if !isBizSuccess(resp.Code, resp.Msg) {
		return flatListPage{}, fmt.Errorf("光鸭全盘列表请求失败: code=%d msg=%s", resp.Code, strings.TrimSpace(resp.Msg))
	}
	return flatListPage{
		Total: resp.Data.Total,
		Items: resp.Data.List,
	}, nil
}

// ExportCloudTree 使用光鸭 parentId="*" + pageSize=500 + 4 并发分页拉取全盘条目并在本地安全拼装目录树。
// 严格遵循 RootID 与目标 rootID/rootPath 子树剪枝隔离，并安全跳过悬空父节点或环引用，绝不泄露根外或保险箱文件。
func (c *Client) ExportCloudTree(ctx context.Context, rootID, rootPath string) ([]domain.CloudItem, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cred := c.SnapshotCredential()
	isRootAnchor := func(id string) bool {
		id = strings.TrimSpace(id)
		return id == "" || id == "0" || id == "/" || strings.EqualFold(id, "root")
	}
	cfgRootID := strings.TrimSpace(cred.RootID)
	if isRootAnchor(cfgRootID) {
		cfgRootID = ""
	}
	normTargetRoot := normalizeCloudPath(rootPath)
	targetRootID := strings.TrimSpace(rootID)
	if isRootAnchor(targetRootID) {
		targetRootID = cfgRootID
	}
	if targetRootID == "" && normTargetRoot != "/" {
		item, err := c.GetItemStrict(ctx, normTargetRoot)
		if err != nil {
			return nil, err
		}
		if item == nil || !item.IsDir {
			return nil, fmt.Errorf("光鸭目录树导出目标不是目录: %s", normTargetRoot)
		}
		targetRootID = strings.TrimSpace(item.FileID)
	}
	if targetRootID == "" {
		targetRootID = cfgRootID
	}

	// CK-06: 兼容严格 1-based 分页网关（page=0 返回空但 total>0）以及 page=0/1 重复首页的网关
	first, err := c.fetchFlatListPage(ctx, "*", 0, exportPageSize, 3, 1, 0)
	if err != nil {
		return nil, err
	}
	oneBased := false
	if len(first.Items) == 0 && first.Total > 0 {
		oneBased = true
		first, err = c.fetchFlatListPage(ctx, "*", 1, exportPageSize, 3, 1, 0)
		if err != nil {
			return nil, err
		}
	}
	rawAll := make([]fileListItemDTO, 0, max(len(first.Items), first.Total))
	rawAll = append(rawAll, first.Items...)

	effPageSize := len(first.Items)
	if effPageSize <= 0 {
		effPageSize = exportPageSize
	}
	const maxExportPages = 400
	if first.Total > len(first.Items) {
		totalPages := (first.Total + effPageSize - 1) / effPageSize
		if totalPages > maxExportPages {
			totalPages = maxExportPages
		}
		startPage := 1
		endPageExclusive := totalPages
		if oneBased {
			// 1-based 有效页为 1..totalPages，第 1 页已拉取，剩余页为 [2, totalPages+1)
			startPage = 2
			endPageExclusive = totalPages + 1
		}
		if startPage < endPageExclusive {
			restPages, ferr := cloudkit.FetchRemainingPagesConcurrent(ctx, startPage, endPageExclusive, 4, func(pCtx context.Context, p int) ([]fileListItemDTO, error) {
				pg, perr := c.fetchFlatListPage(pCtx, "*", p, exportPageSize, 3, 1, 0)
				if perr != nil {
					return nil, perr
				}
				return pg.Items, nil
			})
			if ferr != nil {
				return nil, ferr
			}
			for _, pg := range restPages {
				rawAll = append(rawAll, pg...)
			}
		}
	} else if first.Total == 0 && len(first.Items) >= defaultPageSize {
		// 若服务端未返回 total 且首页达到标准页容量（含服务端截断 pageSize 的情况），顺序翻页至短页/空页为止
		seenFirst := make(map[string]struct{}, len(first.Items))
		for _, it := range first.Items {
			if fid := strings.TrimSpace(it.FileID); fid != "" {
				seenFirst[fid] = struct{}{}
			}
		}
		startP := 1
		if oneBased {
			startP = 2
		}
		for p := startP; p < maxExportPages; p++ {
			pg, perr := c.fetchFlatListPage(ctx, "*", p, exportPageSize, 3, 1, 0)
			if perr != nil {
				return nil, perr
			}
			if len(pg.Items) == 0 {
				break
			}
			newInPage := 0
			for _, it := range pg.Items {
				if fid := strings.TrimSpace(it.FileID); fid != "" {
					if _, dup := seenFirst[fid]; !dup {
						seenFirst[fid] = struct{}{}
						newInPage++
					}
				}
			}
			rawAll = append(rawAll, pg.Items...)
			if newInPage == 0 {
				if p == 1 && !oneBased && len(pg.Items) == len(first.Items) {
					oneBased = true
					continue
				}
				break
			}
			if len(pg.Items) < effPageSize {
				break
			}
		}
	}

	// 去重并拆分目录表与文件表，按 targetRootID 为锚点还原相对/绝对路径（防越界泄露 & 防环）
	dirsByID := make(map[string]fileListItemDTO, len(rawAll)/8+16)
	uniqueItems := make([]fileListItemDTO, 0, len(rawAll))
	seen := make(map[string]struct{}, len(rawAll))
	for _, it := range rawAll {
		fid := strings.TrimSpace(it.FileID)
		if fid == "" || strings.TrimSpace(it.FileName) == "" {
			continue
		}
		if _, dup := seen[fid]; dup {
			continue
		}
		seen[fid] = struct{}{}
		uniqueItems = append(uniqueItems, it)
		if it.isDir() {
			dirsByID[fid] = it
		}
	}

	// 解析每个目录相对于 targetRootID 的安全完整路径（记忆化 + 环检测）
	const (
		stateUnvisited = 0
		stateVisiting  = 1
		stateResolved  = 2
		stateOutside   = 3
	)
	dirState := make(map[string]int, len(dirsByID))
	dirFullPath := make(map[string]string, len(dirsByID))

	var resolveDir func(id string) (string, bool)
	resolveDir = func(id string) (string, bool) {
		id = strings.TrimSpace(id)
		if targetRootID == "" {
			if isRootAnchor(id) {
				return normTargetRoot, true
			}
		} else if id == targetRootID {
			return normTargetRoot, true
		}
		if isRootAnchor(id) {
			// 已触达云盘最顶层但 targetRootID 非空：说明该节点不在目标子树内
			return "", false
		}
		if st := dirState[id]; st == stateResolved {
			return dirFullPath[id], true
		} else if st == stateOutside || st == stateVisiting {
			return "", false
		}
		dirState[id] = stateVisiting
		d, ok := dirsByID[id]
		if !ok {
			dirState[id] = stateOutside
			return "", false
		}
		parentPath, ok := resolveDir(strings.TrimSpace(d.ParentID))
		if !ok {
			dirState[id] = stateOutside
			return "", false
		}
		full := joinCloudPath(parentPath, d.FileName)
		dirFullPath[id] = full
		dirState[id] = stateResolved
		return full, true
	}

	out := make([]domain.CloudItem, 0, len(uniqueItems))
	for _, it := range uniqueItems {
		fid := strings.TrimSpace(it.FileID)
		pid := strings.TrimSpace(it.ParentID)
		if fid == targetRootID {
			continue
		}
		parentPath, inScope := resolveDir(pid)
		if !inScope {
			continue
		}
		fullPath := joinCloudPath(parentPath, it.FileName)
		isDir := it.isDir()
		ext := ""
		if !isDir {
			ext = strings.TrimPrefix(stdpath.Ext(it.FileName), ".")
		}
		var modTS int64
		if t := unixOrZero(it.UTime); !t.IsZero() {
			modTS = t.Unix()
		}
		out = append(out, domain.CloudItem{
			Storage:    StorageSlug,
			FileID:     fid,
			ParentID:   pid,
			Name:       it.FileName,
			Path:       fullPath,
			Extension:  ext,
			Size:       it.FileSize,
			IsDir:      isDir,
			ModifyTime: modTS,
			CreatedAt:  unixOrZero(it.CTime),
		})
	}
	return out, nil
}

// PollCloudChanges 实现 domain.CloudIncrementalSyncer：
// 通过 parentId="*" 按 utime 降序拉取首页，零变更仅需 1 次 API 请求直接短路；
// 有变更时继续翻页至触达 cursor - 15s（时钟抖动回退窗口），超过页上限或发现目录变更时标记 needFullResync=true。
func (c *Client) PollCloudChanges(ctx context.Context, cursor int64) ([]domain.CloudChangeEvent, int64, bool, error) {
	if c == nil || !c.HasAuth() {
		return nil, cursor, false, ErrNotConfigured
	}
	const (
		incPageSize = 100
		maxIncPages = 8
		skewSec     = 15
	)
	cutoff := cursor - skewSec
	if cutoff < 0 {
		cutoff = 0
	}

	var (
		changes         []domain.CloudChangeEvent
		maxTS           = cursor
		needFullResync  bool
		seen            = make(map[string]struct{})
		shiftedOneBased bool
		firstPageCount  int
		nonEmptyPages   int
	)
	// CK-07: 同时兼容 (1) 严格 1-based 分页（page=0 空但 total>0）与 page=0/1 重复首页；
	// (2) 服务端“文件夹置顶”导致前几页满页均为旧目录时绝不因 matchedInPage==0 提前 break，
	// 仅在到达末页或已越过置顶目录区见到普通文件且整页无匹配时才短路停止。
	for page := 0; nonEmptyPages < maxIncPages; page++ {
		pg, err := c.fetchFlatListPage(ctx, "*", page, incPageSize, 3, 1, 0)
		if err != nil {
			return nil, cursor, false, err
		}
		if len(pg.Items) == 0 {
			if page == 0 && pg.Total > 0 {
				shiftedOneBased = true
				continue
			}
			break
		}
		newInPage := 0
		matchedInPage := 0
		nonDirCount := 0
		for _, it := range pg.Items {
			fid := strings.TrimSpace(it.FileID)
			if fid == "" {
				continue
			}
			if _, dup := seen[fid]; dup {
				continue
			}
			seen[fid] = struct{}{}
			newInPage++

			isDir := it.isDir()
			if !isDir {
				nonDirCount++
			}

			var ut int64
			if t := unixOrZero(it.UTime); !t.IsZero() {
				ut = t.Unix()
			}
			if ut > maxTS {
				maxTS = ut
			}
			// 免疫服务端“文件夹置顶”导致的页内非严格单调：完整扫描本页，跳过老条目而不提前 break
			if cursor > 0 && ut > 0 && ut <= cutoff {
				continue
			}
			matchedInPage++
			if isDir {
				// 父目录重命名或移动可能不刷新子文件 utime，提醒上层做子树/全量对账
				needFullResync = true
			}
			changes = append(changes, domain.CloudChangeEvent{
				Storage:    StorageSlug,
				FileID:     fid,
				ParentID:   strings.TrimSpace(it.ParentID),
				Name:       it.FileName,
				Size:       it.FileSize,
				IsDir:      isDir,
				ModifyTime: ut,
			})
		}
		if page == 0 {
			firstPageCount = newInPage
		}
		if newInPage == 0 {
			// 兼容 1-based 服务端：page=0 与 page=1 返回相同首页数据时跳过重复并继续拉 page=2
			if page == 1 && !shiftedOneBased && firstPageCount > 0 && len(pg.Items) == firstPageCount {
				shiftedOneBased = true
				if len(pg.Items) < incPageSize {
					break
				}
				continue
			}
			break
		}
		nonEmptyPages++

		// 到达末页（不满页），立即结束
		if len(pg.Items) < incPageSize {
			break
		}
		// 仅当本页已出现普通文件（越过置顶目录区）且本页无任何新变动条目时，才安全短路停止翻页；
		// 若整页满页均为旧目录（nonDirCount==0），必须继续翻页检查后续页面中的新文件。
		if nonDirCount > 0 && matchedInPage == 0 {
			break
		}
		if nonEmptyPages >= maxIncPages {
			needFullResync = true
		}
	}
	return changes, maxTS, needFullResync, nil
}

func countParentIDSegments(raw string) int {
	n := 0
	for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == ',' }) {
		s := strings.TrimSpace(seg)
		if s == "" || s == "0" || strings.EqualFold(s, "root") {
			continue
		}
		n++
	}
	return n
}

func countCloudPathSegments(normPath string) int {
	trimmed := strings.Trim(normPath, "/")
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "/"))
}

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
	}
}

// Slug 实现 domain.CloudDriver。
func (c *Client) Slug() string {
	return StorageSlug
}

// QuotaSummary 实现 domain.CloudDriver（走 60s TTL + singleflight 配额缓存）。
func (c *Client) QuotaSummary(ctx context.Context) (*domain.CloudQuota, error) {
	q, err := c.QuotaCached(ctx)
	if err != nil {
		return nil, err
	}
	return &domain.CloudQuota{
		Configured: true,
		Storage:    StorageSlug,
		UserID:     q.UserID,
		UserName:   q.UserName,
		TotalBytes: q.TotalBytes,
		UsedBytes:  q.UsedBytes,
		FreeBytes:  q.FreeBytes,
	}, nil
}

// ListCloudDir 实现 domain.CloudDriver。
func (c *Client) ListCloudDir(ctx context.Context, parentID, parentPath string) ([]domain.CloudItem, error) {
	normPath := stdpath.Clean("/" + strings.TrimLeft(strings.TrimSpace(parentPath), "/"))
	if strings.TrimSpace(parentID) == "0" && normPath == "/" {
		parentID = ""
	}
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

// GetCloudItem 实现 domain.CloudDriver（优先查内存索引，未命中再回源）。
func (c *Client) GetCloudItem(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	norm := normalizeCloudPath(cloudPath)
	if norm == "/" {
		return &domain.CloudItem{
			Storage: StorageSlug,
			FileID:  c.SnapshotCredential().RootID,
			Name:    "/",
			Path:    "/",
			IsDir:   true,
		}, nil
	}
	parent := normalizeCloudPath(stdpath.Dir(norm))
	base := stdpath.Base(norm)
	if entries, ok := c.getCachedDir(dirCacheKey("", parent), parent); ok {
		for _, it := range entries {
			if it.Name == base {
				d := toDomainItem(it)
				return &d, nil
			}
		}
	}
	return c.GetCloudItemStrict(ctx, norm)
}

// GetCloudItemStrict 实现 domain.CloudDriver。
func (c *Client) GetCloudItemStrict(ctx context.Context, cloudPath string) (*domain.CloudItem, error) {
	it, err := c.GetItemStrict(ctx, cloudPath)
	if err != nil || it == nil {
		return nil, err
	}
	d := toDomainItem(*it)
	return &d, nil
}

// GetCloudDetailByID 实现 domain.CloudDetailByIDer。
func (c *Client) GetCloudDetailByID(ctx context.Context, fileID string) (*domain.CloudItem, error) {
	det, err := c.GetFileDetail(ctx, fileID)
	if err != nil || det == nil {
		return nil, err
	}
	d := toDomainItem(det.FileItem)
	d.GCID = det.GCID
	d.SubtreeSize = det.SubtreeSize
	return &d, nil
}

// EnsureCloudFolder 实现 domain.CloudDriver。
func (c *Client) EnsureCloudFolder(ctx context.Context, cloudDir string) (*domain.CloudItem, error) {
	it, err := c.EnsureFolder(ctx, cloudDir)
	if err != nil || it == nil {
		return nil, err
	}
	d := toDomainItem(*it)
	return &d, nil
}

// DeleteCloudIDs 实现 domain.CloudDriver。
func (c *Client) DeleteCloudIDs(ctx context.Context, fileIDs []string) error {
	return c.Delete(ctx, fileIDs)
}

// MoveCloudIDs 实现 domain.CloudDriver。
func (c *Client) MoveCloudIDs(ctx context.Context, fileIDs []string, targetDirID string) error {
	return c.Move(ctx, fileIDs, targetDirID)
}
