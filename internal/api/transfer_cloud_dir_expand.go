package api

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudgdrive"
	"github.com/4Nest/moviepilot-neo-go/internal/cloudguangya"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	maxCloudTransferExpandDepth = 12
	maxCloudTransferExpandFiles = 2000
)

type manualTransferFileItem struct {
	Storage    string `json:"storage"`
	Path       string `json:"path"`
	FileID     string `json:"fileid"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	IsDir      bool   `json:"is_dir"`
	Size       int64  `json:"size"`
	SearchRoot string `json:"-"`
}

type cloudDirExpandResult struct {
	Expanded         bool
	Items            []manualTransferFileItem
	PreloadedU115    map[string][]cloud115.FileItem
	PreloadedU139    map[string][]cloud139.FileItem
	PreloadedGuangya map[string][]cloudguangya.FileItem
	PreloadedGDrive  map[string][]cloudgdrive.FileItem
	SkippedBlurays   int
	ExcludedByWords  int
}

func isExplicitManualDirItem(it manualTransferFileItem) bool {
	return it.IsDir || strings.EqualFold(strings.TrimSpace(it.Type), "dir")
}

// expandCloudManualTransferItem 判定云盘（u115 / u139）手动整理入参是否为目录，
// 若为目录则安全递归展开其中的全部正片视频文件（跳过 BDMV 碎流、隐藏项及 Sample/Menu/NCOP 等噪音），
// 同时缓存各子目录文件列表供伴生字幕迁移复用；严禁将云盘目录降级为单文件整理。
func (s *Server) expandCloudManualTransferItem(
	ctx context.Context,
	storageSlug string,
	it manualTransferFileItem,
) (*cloudDirExpandResult, error) {
	normStor := NormalizeCloudStorageSlug(storageSlug)
	normPath := cleanCloudDisplayPath(it.Path)
	explicitDir := isExplicitManualDirItem(it)
	hasVideoExt := chain.IsSupportedLocalVideoExt(path.Ext(normPath))

	res := &cloudDirExpandResult{
		PreloadedU115:    make(map[string][]cloud115.FileItem),
		PreloadedU139:    make(map[string][]cloud139.FileItem),
		PreloadedGuangya: make(map[string][]cloudguangya.FileItem),
		PreloadedGDrive:  make(map[string][]cloudgdrive.FileItem),
	}

	switch normStor {
	case "u115":
		if s.deps.Cloud115 == nil {
			if explicitDir || !hasVideoExt {
				return nil, fmt.Errorf("115 云盘未就绪，无法展开目录 %s（已阻止按单文件整理）", normPath)
			}
			return res, nil
		}
		dirID := strings.TrimSpace(it.FileID)
		isDir := explicitDir
		// 即使路径带 .mkv 等后缀（例如历史被误改名的假 .mkv 目录），只要可查到真实元数据也做 IsDir 校验
		if !isDir || dirID == "" {
			qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			statItem, err := s.deps.Cloud115.GetItemStrict(qCtx, normPath)
			cancel()
			if err != nil || statItem == nil {
				if explicitDir {
					if dirID == "" {
						return nil, fmt.Errorf("无法读取 115 目录 %s 元数据（已阻止按单文件整理）: %v", normPath, err)
					}
				} else if !hasVideoExt {
					return nil, fmt.Errorf("无法确认 115 路径 %s 是文件还是文件夹（已阻止按单文件整理）: %v", normPath, err)
				} else {
					// 已明确带视频扩展名且非显式目录，查询失败时按单文件交给下游处理
					return res, nil
				}
			} else {
				isDir = statItem.IsDir
				if dirID == "" {
					dirID = strings.TrimSpace(statItem.FileID)
				}
			}
		}
		if !isDir {
			return res, nil
		}
		if dirID == "" {
			if normPath == "/" {
				dirID = "0"
			} else {
				return nil, fmt.Errorf("115 目录 %s 缺少目录 ID，无法展开整理", normPath)
			}
		}

		res.Expanded = true
		collected, skippedBD, err := s.walkCloud115VideoFiles(ctx, dirID, normPath, res.PreloadedU115)
		if err != nil {
			return nil, fmt.Errorf("遍历 115 目录 %s 失败: %w", normPath, err)
		}
		res.SkippedBlurays = skippedBD
		matcher := chain.LoadTransferExcludeMatcher(ctx, s.deps.DB)
		res.Items, res.ExcludedByWords = filterAndBuildCloudManualItems("u115", normPath, collected, matcher)
		return res, nil

	case "u139":
		if s.deps.Cloud139 == nil {
			if explicitDir || !hasVideoExt {
				return nil, fmt.Errorf("移动云盘未就绪，无法展开目录 %s（已阻止按单文件整理）", normPath)
			}
			return res, nil
		}
		dirID := strings.TrimSpace(it.FileID)
		isDir := explicitDir
		if !isDir || dirID == "" {
			qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			statItem, err := s.deps.Cloud139.GetItemStrict(qCtx, normPath)
			cancel()
			if err != nil || statItem == nil {
				if explicitDir {
					if dirID == "" {
						return nil, fmt.Errorf("无法读取移动云盘目录 %s 元数据（已阻止按单文件整理）: %v", normPath, err)
					}
				} else if !hasVideoExt {
					return nil, fmt.Errorf("无法确认移动云盘路径 %s 是文件还是文件夹（已阻止按单文件整理）: %v", normPath, err)
				} else {
					return res, nil
				}
			} else {
				isDir = statItem.IsDir
				if dirID == "" {
					dirID = strings.TrimSpace(statItem.FileID)
				}
			}
		}
		if !isDir {
			return res, nil
		}

		res.Expanded = true
		collected, skippedBD, err := s.walkCloud139VideoFiles(ctx, dirID, normPath, res.PreloadedU139)
		if err != nil {
			return nil, fmt.Errorf("遍历移动云盘目录 %s 失败: %w", normPath, err)
		}
		res.SkippedBlurays = skippedBD
		matcher := chain.LoadTransferExcludeMatcher(ctx, s.deps.DB)
		res.Items, res.ExcludedByWords = filterAndBuildCloudManualItems("u139", normPath, collected, matcher)
		return res, nil

	case "guangya":
		if s.deps.CloudGuangya == nil {
			if explicitDir || !hasVideoExt {
				return nil, fmt.Errorf("光鸭云盘未就绪，无法展开目录 %s（已阻止按单文件整理）", normPath)
			}
			return res, nil
		}
		dirID := strings.TrimSpace(it.FileID)
		isDir := explicitDir
		if !isDir || dirID == "" {
			qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			statItem, err := s.deps.CloudGuangya.GetItemStrict(qCtx, normPath)
			cancel()
			if err != nil || statItem == nil {
				if explicitDir {
					if dirID == "" {
						return nil, fmt.Errorf("无法读取光鸭云盘目录 %s 元数据（已阻止按单文件整理）: %v", normPath, err)
					}
				} else if !hasVideoExt {
					return nil, fmt.Errorf("无法确认光鸭云盘路径 %s 是文件还是文件夹（已阻止按单文件整理）: %v", normPath, err)
				} else {
					return res, nil
				}
			} else {
				isDir = statItem.IsDir
				if dirID == "" {
					dirID = strings.TrimSpace(statItem.FileID)
				}
			}
		}
		if !isDir {
			return res, nil
		}

		res.Expanded = true
		collected, skippedBD, err := s.walkCloudGuangyaVideoFiles(ctx, dirID, normPath, res.PreloadedGuangya)
		if err != nil {
			return nil, fmt.Errorf("遍历光鸭云盘目录 %s 失败: %w", normPath, err)
		}
		res.SkippedBlurays = skippedBD
		matcher := chain.LoadTransferExcludeMatcher(ctx, s.deps.DB)
		res.Items, res.ExcludedByWords = filterAndBuildCloudManualItems("guangya", normPath, collected, matcher)
		return res, nil

	case "gdrive":
		if s.deps.CloudGDrive == nil {
			if explicitDir || !hasVideoExt {
				return nil, fmt.Errorf("Google Drive 未就绪，无法展开目录 %s（已阻止按单文件整理）", normPath)
			}
			return res, nil
		}
		dirID := strings.TrimSpace(it.FileID)
		isDir := explicitDir
		if !isDir || dirID == "" {
			qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			statItem, err := s.deps.CloudGDrive.GetItemStrict(qCtx, normPath)
			cancel()
			if err != nil || statItem == nil {
				if explicitDir {
					if dirID == "" {
						return nil, fmt.Errorf("无法读取 Google Drive 目录 %s 元数据（已阻止按单文件整理）: %v", normPath, err)
					}
				} else if !hasVideoExt {
					return nil, fmt.Errorf("无法确认 Google Drive 路径 %s 是文件还是文件夹（已阻止按单文件整理）: %v", normPath, err)
				} else {
					return res, nil
				}
			} else {
				isDir = statItem.IsDir
				if dirID == "" {
					dirID = strings.TrimSpace(statItem.FileID)
				}
			}
		}
		if !isDir {
			return res, nil
		}

		res.Expanded = true
		collected, skippedBD, err := s.walkCloudGDriveVideoFiles(ctx, dirID, normPath, res.PreloadedGDrive)
		if err != nil {
			return nil, fmt.Errorf("遍历 Google Drive 目录 %s 失败: %w", normPath, err)
		}
		res.SkippedBlurays = skippedBD
		matcher := chain.LoadTransferExcludeMatcher(ctx, s.deps.DB)
		res.Items, res.ExcludedByWords = filterAndBuildCloudManualItems("gdrive", normPath, collected, matcher)
		return res, nil

	default:
		if explicitDir {
			return nil, fmt.Errorf("存储 %s 暂不支持直接整理整个目录，请进入目录选择视频文件", storageSlug)
		}
		return res, nil
	}
}

type rawCloudVideoCandidate struct {
	FileID string
	Path   string
	Name   string
	Size   int64
}

func (s *Server) walkCloud115VideoFiles(
	ctx context.Context,
	rootID, rootPath string,
	cache map[string][]cloud115.FileItem,
) ([]rawCloudVideoCandidate, int, error) {
	var out []rawCloudVideoCandidate
	skippedBlurays := 0
	visitedDirs := make(map[string]bool)

	var walk func(dirID, dirPath string, depth int) error
	walk = func(dirID, dirPath string, depth int) error {
		if depth > maxCloudTransferExpandDepth || len(out) >= maxCloudTransferExpandFiles || ctx.Err() != nil {
			return ctx.Err()
		}
		normDir := cleanCloudDisplayPath(dirPath)
		visitKey := dirID + "|" + normDir
		if visitedDirs[visitKey] {
			return nil
		}
		visitedDirs[visitKey] = true

		qCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		entries, err := s.deps.Cloud115.ListDirLimited(qCtx, domain.QoSP1Transfer, dirID, normDir, maxCloudTransferExpandFiles)
		cancel()
		if err != nil {
			return err
		}
		if cache != nil {
			cache[normDir] = entries
		}

		// 若当前目录直接构成蓝光 BDMV 原盘结构，不拆碎内部 m2ts 流文件
		for _, ent := range entries {
			if ent.IsDir && strings.EqualFold(strings.TrimSpace(ent.Name), "BDMV") {
				skippedBlurays++
				return nil
			}
		}

		var subDirs []cloud115.FileItem
		for _, ent := range entries {
			name := strings.TrimSpace(ent.Name)
			if name == "" {
				name = path.Base(cleanCloudDisplayPath(ent.Path))
			}
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			entPath := cleanCloudDisplayPath(ent.Path)
			if entPath == "/" || entPath == "" || path.Base(entPath) != name {
				entPath = path.Join(normDir, name)
			}
			if ent.IsDir {
				if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
					continue
				}
				subDirs = append(subDirs, cloud115.FileItem{
					FileID: strings.TrimSpace(ent.FileID),
					Name:   name,
					Path:   entPath,
					IsDir:  true,
				})
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(name)) {
				continue
			}
			out = append(out, rawCloudVideoCandidate{
				FileID: strings.TrimSpace(ent.FileID),
				Path:   entPath,
				Name:   name,
				Size:   ent.Size,
			})
			if len(out) >= maxCloudTransferExpandFiles {
				return nil
			}
		}
		sort.Slice(subDirs, func(i, j int) bool { return subDirs[i].Path < subDirs[j].Path })
		for _, d := range subDirs {
			if err := walk(d.FileID, d.Path, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(rootID, rootPath, 0); err != nil {
		return nil, skippedBlurays, err
	}
	return out, skippedBlurays, nil
}

func (s *Server) walkCloud139VideoFiles(
	ctx context.Context,
	rootID, rootPath string,
	cache map[string][]cloud139.FileItem,
) ([]rawCloudVideoCandidate, int, error) {
	var out []rawCloudVideoCandidate
	skippedBlurays := 0
	visitedDirs := make(map[string]bool)

	var walk func(dirID, dirPath string, depth int) error
	walk = func(dirID, dirPath string, depth int) error {
		if depth > maxCloudTransferExpandDepth || len(out) >= maxCloudTransferExpandFiles || ctx.Err() != nil {
			return ctx.Err()
		}
		normDir := cleanCloudDisplayPath(dirPath)
		visitKey := dirID + "|" + normDir
		if visitedDirs[visitKey] {
			return nil
		}
		visitedDirs[visitKey] = true

		qCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		entries, err := s.deps.Cloud139.ListDir(qCtx, dirID, normDir)
		cancel()
		if err != nil {
			return err
		}
		if cache != nil {
			cache[normDir] = entries
		}

		for _, ent := range entries {
			if ent.IsDir && strings.EqualFold(strings.TrimSpace(ent.Name), "BDMV") {
				skippedBlurays++
				return nil
			}
		}

		var subDirs []cloud139.FileItem
		for _, ent := range entries {
			name := strings.TrimSpace(ent.Name)
			if name == "" {
				name = path.Base(cleanCloudDisplayPath(ent.Path))
			}
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			entPath := cleanCloudDisplayPath(ent.Path)
			if entPath == "/" || entPath == "" || path.Base(entPath) != name {
				entPath = path.Join(normDir, name)
			}
			if ent.IsDir {
				if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
					continue
				}
				subDirs = append(subDirs, cloud139.FileItem{
					FileID: strings.TrimSpace(ent.FileID),
					Name:   name,
					Path:   entPath,
					IsDir:  true,
				})
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(name)) {
				continue
			}
			out = append(out, rawCloudVideoCandidate{
				FileID: strings.TrimSpace(ent.FileID),
				Path:   entPath,
				Name:   name,
				Size:   ent.Size,
			})
			if len(out) >= maxCloudTransferExpandFiles {
				return nil
			}
		}
		sort.Slice(subDirs, func(i, j int) bool { return subDirs[i].Path < subDirs[j].Path })
		for _, d := range subDirs {
			if err := walk(d.FileID, d.Path, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(rootID, rootPath, 0); err != nil {
		return nil, skippedBlurays, err
	}
	return out, skippedBlurays, nil
}

func (s *Server) walkCloudGuangyaVideoFiles(
	ctx context.Context,
	rootID, rootPath string,
	cache map[string][]cloudguangya.FileItem,
) ([]rawCloudVideoCandidate, int, error) {
	var out []rawCloudVideoCandidate
	skippedBlurays := 0
	visitedDirs := make(map[string]bool)

	var walk func(dirID, dirPath string, depth int) error
	walk = func(dirID, dirPath string, depth int) error {
		if depth > maxCloudTransferExpandDepth || len(out) >= maxCloudTransferExpandFiles || ctx.Err() != nil {
			return ctx.Err()
		}
		normDir := cleanCloudDisplayPath(dirPath)
		visitKey := dirID + "|" + normDir
		if visitedDirs[visitKey] {
			return nil
		}
		visitedDirs[visitKey] = true

		qCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		entries, err := s.deps.CloudGuangya.ListDir(qCtx, dirID, normDir)
		cancel()
		if err != nil {
			return err
		}
		if cache != nil {
			cache[normDir] = entries
		}

		for _, ent := range entries {
			if ent.IsDir && strings.EqualFold(strings.TrimSpace(ent.Name), "BDMV") {
				skippedBlurays++
				return nil
			}
		}

		var subDirs []cloudguangya.FileItem
		for _, ent := range entries {
			name := strings.TrimSpace(ent.Name)
			if name == "" {
				name = path.Base(cleanCloudDisplayPath(ent.Path))
			}
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			entPath := cleanCloudDisplayPath(ent.Path)
			if entPath == "/" || entPath == "" || path.Base(entPath) != name {
				entPath = path.Join(normDir, name)
			}
			if ent.IsDir {
				if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
					continue
				}
				subDirs = append(subDirs, cloudguangya.FileItem{
					FileID: strings.TrimSpace(ent.FileID),
					Name:   name,
					Path:   entPath,
					IsDir:  true,
				})
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(name)) {
				continue
			}
			out = append(out, rawCloudVideoCandidate{
				FileID: strings.TrimSpace(ent.FileID),
				Path:   entPath,
				Name:   name,
				Size:   ent.Size,
			})
			if len(out) >= maxCloudTransferExpandFiles {
				return nil
			}
		}
		sort.Slice(subDirs, func(i, j int) bool { return subDirs[i].Path < subDirs[j].Path })
		for _, d := range subDirs {
			if err := walk(d.FileID, d.Path, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(rootID, rootPath, 0); err != nil {
		return nil, skippedBlurays, err
	}
	return out, skippedBlurays, nil
}

func (s *Server) walkCloudGDriveVideoFiles(
	ctx context.Context,
	rootID, rootPath string,
	cache map[string][]cloudgdrive.FileItem,
) ([]rawCloudVideoCandidate, int, error) {
	var out []rawCloudVideoCandidate
	skippedBlurays := 0
	visitedDirs := make(map[string]bool)

	var walk func(dirID, dirPath string, depth int) error
	walk = func(dirID, dirPath string, depth int) error {
		if depth > maxCloudTransferExpandDepth || len(out) >= maxCloudTransferExpandFiles || ctx.Err() != nil {
			return ctx.Err()
		}
		normDir := cleanCloudDisplayPath(dirPath)
		visitKey := dirID + "|" + normDir
		if visitedDirs[visitKey] {
			return nil
		}
		visitedDirs[visitKey] = true

		qCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		entries, err := s.deps.CloudGDrive.ListDir(qCtx, dirID, normDir)
		cancel()
		if err != nil {
			return err
		}
		if cache != nil {
			cache[normDir] = entries
		}

		for _, ent := range entries {
			if ent.IsDir && strings.EqualFold(strings.TrimSpace(ent.Name), "BDMV") {
				skippedBlurays++
				return nil
			}
		}

		var subDirs []cloudgdrive.FileItem
		for _, ent := range entries {
			name := strings.TrimSpace(ent.Name)
			if name == "" {
				name = path.Base(cleanCloudDisplayPath(ent.Path))
			}
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			entPath := cleanCloudDisplayPath(ent.Path)
			if entPath == "/" || entPath == "" || path.Base(entPath) != name {
				entPath = path.Join(normDir, name)
			}
			if ent.IsDir {
				if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "CERTIFICATE") {
					continue
				}
				subDirs = append(subDirs, cloudgdrive.FileItem{
					FileID: strings.TrimSpace(ent.FileID),
					Name:   name,
					Path:   entPath,
					IsDir:  true,
				})
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(name)) {
				continue
			}
			out = append(out, rawCloudVideoCandidate{
				FileID: strings.TrimSpace(ent.FileID),
				Path:   entPath,
				Name:   name,
				Size:   ent.Size,
			})
			if len(out) >= maxCloudTransferExpandFiles {
				return nil
			}
		}
		sort.Slice(subDirs, func(i, j int) bool { return subDirs[i].Path < subDirs[j].Path })
		for _, d := range subDirs {
			if err := walk(d.FileID, d.Path, depth+1); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(rootID, rootPath, 0); err != nil {
		return nil, skippedBlurays, err
	}
	return out, skippedBlurays, nil
}

// filterAndBuildCloudManualItems 复用 TransferChain 正片除杂逻辑与整理屏蔽词匹配器，剔除云端目录中的噪音及屏蔽文件并按路径排序。
func filterAndBuildCloudManualItems(storageSlug, rootPath string, raw []rawCloudVideoCandidate, excludeMatcher *chain.TransferExcludeMatcher) ([]manualTransferFileItem, int) {
	if len(raw) == 0 {
		return nil, 0
	}
	byPath := make(map[string]rawCloudVideoCandidate, len(raw))
	paths := make([]string, 0, len(raw))
	for _, c := range raw {
		if _, dup := byPath[c.Path]; dup {
			continue
		}
		byPath[c.Path] = c
		paths = append(paths, c.Path)
	}
	sort.Strings(paths)
	keptPaths := chain.FilterFeatureVideoFiles(paths, rootPath)
	excludedCount := 0
	if excludeMatcher != nil && !excludeMatcher.IsEmpty() {
		var excluded []chain.ExcludedTransferPath
		keptPaths, excluded = excludeMatcher.FilterPaths(keptPaths, rootPath)
		excludedCount = len(excluded)
	}
	out := make([]manualTransferFileItem, 0, len(keptPaths))
	for _, p := range keptPaths {
		c, ok := byPath[p]
		if !ok {
			continue
		}
		out = append(out, manualTransferFileItem{
			Storage:    storageSlug,
			Path:       c.Path,
			FileID:     c.FileID,
			Name:       c.Name,
			Type:       "file",
			IsDir:      false,
			Size:       c.Size,
			SearchRoot: rootPath,
		})
	}
	return out, excludedCount
}
